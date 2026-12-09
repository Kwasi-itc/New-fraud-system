"""Tenant setup assistant: one setup request -> one pending suggestion.

The model proposes statistical definitions, an anomaly feature set and a
starter scenario (``tenant_setup_v2``; expressions in the compact text form of
expression_text.py). Every attempt is checked by local rules, ingestion's
definition validation (definition-contract) and the decision engine's rule
and feature-set validation (adaptation-contract, with proposed definitions
overlaid on the existing ones), item by item.

Valid items are kept. A correction attempt sends back only the failing items
with their findings and asks for replacements keyed by item_id
(``tenant_setup_correction_v2``); replacements are merged deterministically
and the whole set is validated again, dependencies included. After the last
attempt, items that still fail are dropped together with the items that depend
on them; the remainder, if non-empty and valid, is stored with the dropped
items listed. A full response truncated at the output-token limit is retried
with reduced item caps. See docs/AI_ASSIST_TENANT_SETUP.md.

A valid suggestion is stored as one pending proposal of kind tenant_setup;
nothing is created, published, bound or trained.
"""
from __future__ import annotations

from dataclasses import dataclass, field
import json
from pathlib import Path

from .expression_text import HELPERS
from .logging import NullLog, stage
from .model_items import call_model, record_attempt, require_model_calls
from .reporting import write_json
from .runner import ValidationExhausted
from .schema import canonical, digest
from .setup_collect import collect_setup
from .setup_schema import (CORRECTION_SCHEMA, CORRECTION_SCHEMA_NAME, DEFAULT_CAPS, REDUCED_CAPS, SCHEMA_NAME,
                           SETUP_RESPONSE_SCHEMA, apply_caps, assign_item_ids, counts, decode_correction, decode_full,
                           definition_payload, dropped_item, error, existing_definitions, feature_contract, header, items,
                           local_errors, merge_correction, proposed_definition, remove_items, schema_errors, stored_content)
from .setup_store import finish_setup
from .store import ModelCallsDisabledDuringRun  # noqa: F401 (re-exported)

INSTRUCTIONS = Path(__file__).with_name("setup_instructions.txt")
TITLE = "Tenant setup suggestion"
NOTICE = ("Suggestions from a language model, validated for syntax and type correctness only, not for effectiveness. "
          "Nothing is created, published, bound to an alias or trained until a person reviews and applies it.")
EXPRESSION_SECTIONS = ("feature", "rule", "scenario")


def initial_contracts(store, processes):
    contract = processes.contract_request({"tenant_id": store.tenant, "candidates": [], "feature_sets": [],
                                           "statistical_definitions": {"existing": [], "proposed": []}})
    definitions = processes.definition_contract({"tenant_id": store.tenant, "definitions": [], "existing": []})
    return contract, definitions


def check_helper_names(contract):
    """The compact form reserves helper names; a catalogue function with the
    same name could not be called. Fail loudly rather than mis-expand."""
    names = {str(f.get("name", "")).lower() for f in contract.get("rule_functions", []) if isinstance(f, dict)}
    names |= {str(f).lower() for f in contract.get("feature_functions", [])}
    clash = sorted(names & set(HELPERS))
    if clash:
        raise ValueError(f"the rule catalogue defines {clash}, reserved as compact-expression helpers; update expression_text.HELPERS")


def reference_items(response):
    return {(d["kind"], d["name"]): d["item_id"] for d in response["definitions"]
            if isinstance(d, dict) and isinstance(d.get("kind"), str) and isinstance(d.get("name"), str)}


def dependencies(references, proposed_ids):
    return [{"kind": ref["kind"], "name": ref["name"], "source": ref["source"], "status": ref.get("status") or "",
             "item_id": proposed_ids.get((ref["kind"], ref["name"])) if ref["source"] == "proposed" else None}
            for ref in references]


def validate_working(store, processes, bundle, initial_contract, response, policy):
    """Validate every item of an internal response. Returns (validation,
    parsed). Operational failures (contract exit, incomplete contract output,
    model change during the run) raise; model mistakes become item errors.

    validation: {valid, errors, items: {item_id: {section, status, depends_on,
    warnings, value_type?}}, model_revision}. status is valid, failed or
    unverified (not checked by the decision contract because its feature set
    or scenario header could not be used)."""
    listed = items(response)
    per_item = {item_id: {"section": section, "depends_on": [], "warnings": []} for item_id, section, _ in listed}
    found = schema_errors(response)
    errors = [e for group in found.values() for e in group]
    broken = set(found)
    local, parsed = local_errors(response, bundle, policy, skip=broken)
    errors += local
    checked = set()
    proposed = []
    definitions = [d for d in response["definitions"] if isinstance(d, dict) and d["item_id"] not in broken]
    if definitions:
        # Identity fields let ingestion's contract refuse a profile equivalent to an existing one.
        existing = [{"kind": d["kind"], "name": d["name"], "status": d.get("status") or "",
                     **{key: d.get(key) or "" for key in ("table_name", "entity_field", "time_field", "value_field", "partition_field")}}
                    for d in bundle["existing"]["statistical_definitions"]]
        result = processes.definition_contract({"tenant_id": store.tenant, "existing": existing,
                                                "definitions": [definition_payload(d) for d in definitions]})
        results = result["results"]
        if len(results) != len(definitions):
            raise ValueError("definition contract returned an incomplete validation response")
        for definition, outcome in zip(definitions, results, strict=True):
            item_id = definition["item_id"]
            checked.add(item_id)
            per_item[item_id]["value_type"] = outcome.get("value_type") or None
            for message in outcome.get("errors") or []:
                errors.append(error(item_id, "invalid_definition", message, "ingestion_definition_validation"))
            # Rejected definitions are not overlaid, so their dependants fail as undefined.
            if outcome.get("valid"):
                proposed.append(proposed_definition(definition, outcome.get("value_type")))
    feature_set, scenario = response.get("feature_set"), response.get("scenario")
    features = rules = []
    if feature_set and "feature_set" not in broken:
        features = [f for f in feature_set["features"] if f["item_id"] in parsed]
    if scenario and "scenario" not in broken and "scenario" in parsed:
        rules = [r for r in scenario["rules"] if r["item_id"] in parsed]
    model_revision = initial_contract["model"].get("RevisionID")
    if features or rules:
        payload = {"tenant_id": store.tenant, "candidates": [], "feature_sets": [],
                   "statistical_definitions": {"existing": existing_definitions(bundle), "proposed": proposed}}
        if rules:
            payload["candidates"].append({
                "object_type": scenario["object_type"], "trigger_formula": parsed["scenario"],
                **{k: scenario[k] for k in ("score_review_threshold", "score_block_and_review_threshold", "score_decline_threshold")},
                "rules": [{"name": r["name"], "formula": parsed[r["item_id"]], "score_modifier": r["score_modifier"]} for r in rules]})
        if features:
            payload["feature_sets"].append({"name": feature_set["name"], "object_type": feature_set["object_type"],
                                            "features": [feature_contract(f, parsed[f["item_id"]]) for f in features]})
        result = processes.contract_request(payload)
        if digest(result["model"]) != digest(initial_contract["model"]) or result["aggregate_policy"] != initial_contract["aggregate_policy"]:
            raise ValueError("tenant model or aggregate policy changed during the setup run; rerun with fresh evidence")
        proposed_ids = reference_items(response)
        if rules:
            validations, references = result["validations"], result["candidate_references"]
            if len(validations) != 1 or len(validations[0].get("rule_results") or []) != len(rules) or len(references[0]) != len(rules) + 1:
                raise ValueError("decision contract returned an incomplete validation response")
            outcome = validations[0]
            checked |= {"scenario", *(r["item_id"] for r in rules)}
            for message in (outcome.get("errors") or []) + (outcome.get("trigger_errors") or []):
                errors.append(error("scenario", "invalid_scenario", message, "rule_validation"))
            per_item["scenario"]["depends_on"] = dependencies(references[0][0], proposed_ids)
            for index, rule in enumerate(rules):
                rule_result = outcome["rule_results"][index]
                for message in rule_result.get("errors") or []:
                    errors.append(error(rule["item_id"], "invalid_rule", message, "rule_validation"))
                per_item[rule["item_id"]]["warnings"] = sorted(set(rule_result.get("warnings") or []))
                per_item[rule["item_id"]]["depends_on"] = dependencies(references[0][index + 1], proposed_ids)
        if features:
            sets = result["feature_validations"]
            if len(sets) != 1 or len(sets[0]["features"]) != len(features):
                raise ValueError("decision contract returned an incomplete feature validation response")
            checked |= {"feature_set", *(f["item_id"] for f in features)}
            by_name = {}
            for feature, outcome in zip(features, sets[0]["features"], strict=True):
                by_name.setdefault(feature["name"], feature["item_id"])
                per_item[feature["item_id"]]["depends_on"] = dependencies(outcome["references"], proposed_ids)
            union = {}
            for feature in features:
                for dependency in per_item[feature["item_id"]]["depends_on"]:
                    union[(dependency["kind"], dependency["name"])] = dependency
            per_item["feature_set"]["depends_on"] = list(union.values())
            for detail in sets[0]["details"]:
                target = by_name.get(detail.get("feature") or "", "feature_set")
                errors.append(error(target, detail["code"], detail["message"], "feature_set_validation"))
    failed = {e["item_id"] for e in errors}
    for item_id, section, _ in listed:
        if item_id in failed:
            per_item[item_id]["status"] = "failed"
        elif item_id not in checked:
            per_item[item_id]["status"] = "unverified"
        else:
            per_item[item_id]["status"] = "valid"
    valid = not errors and all(v["status"] == "valid" for v in per_item.values()) and any(
        v["section"] in ("definition", "feature", "rule") for v in per_item.values())
    return {"valid": valid, "errors": errors, "items": per_item, "model_revision": model_revision}, parsed


def status_counts(validation):
    out = {"items_valid": 0, "items_failing": 0, "items_unverified": 0}
    for value in (validation or {}).get("items", {}).values():
        key = {"valid": "items_valid", "failed": "items_failing"}.get(value.get("status"), "items_unverified")
        out[key] += 1
    return out


def _name(payload):
    return payload.get("name") or payload.get("title") if isinstance(payload, dict) else None


def removal_plan(response, validation):
    """Items to drop after the last attempt: every failing or unverified item,
    then (to a fixpoint) items whose feature set or scenario is dropped,
    headers left without items, and items that depend on a dropped
    definition. Returns {item_id: dropped entry}."""
    listed = items(response)
    notes = validation["items"]
    reasons = {}
    for e in validation["errors"]:
        reasons.setdefault(e["item_id"], []).append(f"{e['source']}/{e['code']}: {e['message']}")
    removed = {}
    for item_id, section, payload in listed:
        if notes.get(item_id, {}).get("status") == "failed":
            removed[item_id] = dropped_item(item_id, section, reasons.get(item_id) or ["failed validation"], "invalid", _name(payload))
    definitions = {item_id: payload for item_id, section, payload in listed if section == "definition"}

    def cascade():
        changed = True
        while changed:
            changed = False
            dropped_names = {(definitions[i].get("kind"), definitions[i].get("name")): i for i in removed if i in definitions}
            for item_id, section, payload in listed:
                current = removed.get(item_id)
                if current is not None and current["cause"] != "invalid":
                    continue
                why = []
                if current is None and section == "feature" and "feature_set" in removed:
                    why.append("its feature set was dropped")
                if current is None and section == "rule" and "scenario" in removed:
                    why.append("its scenario was dropped")
                # A feature set's depends_on is the union of its features'; only
                # the items themselves (and the scenario trigger) depend directly.
                own_dependencies = [] if section == "feature_set" else notes.get(item_id, {}).get("depends_on", [])
                for dependency in own_dependencies:
                    source = dependency["source"]
                    origin = dependency.get("item_id") if source == "proposed" else dropped_names.get((dependency["kind"], dependency["name"])) if source == "missing" else None
                    if origin in removed:
                        why.append(f"depends on dropped {dependency['kind']} {dependency['name']} ({origin})")
                if current is None and section in ("feature_set", "scenario"):
                    children = payload.get("features" if section == "feature_set" else "rules") or []
                    if children and all(child["item_id"] in removed for child in children):
                        why.append("no valid " + ("features" if section == "feature_set" else "rules") + " remain")
                if why:
                    # An item that also failed on its own is labelled by its cause:
                    # the dropped item it depends on.
                    removed[item_id] = dropped_item(item_id, section, why + reasons.get(item_id, []), "dependency", _name(payload))
                    changed = changed or current is None

    # Unverified items (their feature set or scenario header could not be
    # used) are dropped only when nothing above explains them; children first.
    for headers in (False, True):
        cascade()
        for item_id, section, payload in listed:
            if (section in ("feature_set", "scenario")) == headers and item_id not in removed \
                    and notes.get(item_id, {}).get("status") == "unverified":
                removed[item_id] = dropped_item(item_id, section, ["could not be validated"], "invalid", _name(payload))
    cascade()
    return removed


def correction_request(response, validation, limit=None):
    """(correction context, replaceable {item_id: section}) for the failing
    items. Headers that fail make their items replaceable too (set-level
    findings such as the aggregator limit can only be fixed in the items)."""
    notes = validation["items"]
    reasons = {}
    for e in validation["errors"]:
        reasons.setdefault(e["item_id"], []).append({"source": e["source"], "code": e["code"], "message": e["message"]})
    listed = items(response)
    failing = [(i, s, p) for i, s, p in listed if notes.get(i, {}).get("status") == "failed"]
    if limit is not None:
        failing = failing[:limit]
    replaceable = {item_id: section for item_id, section, _ in failing}
    for item_id, section, payload in failing:
        if section in ("feature_set", "scenario"):
            for child in payload.get("features" if section == "feature_set" else "rules") or []:
                replaceable.setdefault(child["item_id"], "feature" if section == "feature_set" else "rule")
    kept_definitions = [p for i, s, p in listed if s == "definition" and i not in replaceable]
    context = {
        "task": "replace_failing_items",
        "failing_items": [{"item_id": i, "section": s, "item": header(p, s), "errors": reasons.get(i, [])} for i, s, p in failing],
        "replaceable_item_ids": sorted(replaceable),
        "kept_definitions": kept_definitions,
        "kept_items": [{"item_id": i, "section": s, "name": _name(p)} for i, s, p in listed
                       if s != "definition" and i not in replaceable],
    }
    return context, replaceable


def correction_footer(limit_note=None):
    text = (f"Return one {CORRECTION_SCHEMA_NAME} object. Give replacements only for the item_ids in replaceable_item_ids, "
            "each keeping its item_id, in definitions / features / rules; set feature_set or scenario to a corrected header only "
            "when \"feature_set\" or \"scenario\" is listed, otherwise null. Put an item_id in withdraw_item_ids instead when it "
            "cannot be fixed. Items not listed are kept as they are: do not return them.")
    if limit_note:
        text += "\n" + limit_note
    return text


def budget_note(caps):
    return ("\n\nOUTPUT BUDGET FOR THIS ATTEMPT\nThe previous attempt was cut off at the output-token limit, so nothing could be kept. "
            f"Return a smaller suggestion: at most {caps['definitions']} definitions, {caps['features']} features and "
            f"{caps['rules']} rules, and keep every reason, description and threshold_reason to at most two short sentences. "
            "Items beyond these caps are dropped.\n")


@dataclass
class SetupState:
    working: dict | None = None
    validation: dict | None = None
    parsed: dict = field(default_factory=dict)
    dropped: list = field(default_factory=list)
    notes: list = field(default_factory=list)
    caps: dict = field(default_factory=lambda: dict(DEFAULT_CAPS))
    retry_errors: list | None = None
    correction_limit: int | None = None


def publish(state, bundle, generator):
    """The stored proposal content: the validated items in the stored format,
    per-item dependencies and validation notes, dropped items and provenance."""
    content = stored_content(state.working, state.parsed)
    for item_id, section, payload in items(content):
        notes = state.validation["items"].get(item_id, {})
        payload["depends_on"] = notes.get("depends_on", [])
        payload["warnings"] = notes.get("warnings", [])
        if section == "definition":
            payload["value_type"] = notes.get("value_type")
    if state.dropped:
        listed = ", ".join(d["item_id"] or "?" for d in state.dropped)
        content["limitations"].append(f"Dropped during validation: {len(state.dropped)} item(s) ({listed}) are not part of this suggestion; "
                                      "dropped_items lists each one with its reasons.")
    scenario, feature_set = content["scenario"], content["feature_set"]
    content.update({"kind": "tenant_setup", "title": TITLE,
                    "object_type": (scenario or feature_set or {}).get("object_type", ""),
                    "scenario_id": None, "baseline_iteration_id": None,
                    "model_revision": state.validation.get("model_revision"),
                    "data_window": bundle["window"],
                    "generator": {"provider": (generator or {}).get("provider"), "model": (generator or {}).get("model")},
                    "dropped_items": state.dropped,
                    "notice": NOTICE})
    return content


def finalize_partial(store, processes, bundle, contract, policy, state, log):
    """After the last attempt: drop failing items and their dependants,
    re-validate the remainder (bounded: every round removes at least one
    item). Raises ValidationExhausted when nothing valid remains."""
    if state.working is None or state.validation is None:
        raise ValidationExhausted("setup suggestion still unusable after configured correction attempts")
    working, validation, parsed = state.working, state.validation, state.parsed
    if not any(counts(working).values()):
        raise ValidationExhausted("no setup items remain after the configured correction attempts")
    for _ in range(len(items(working)) + 1):
        if validation["valid"]:
            state.working, state.validation, state.parsed = working, validation, parsed
            return
        removed = removal_plan(working, validation)
        if not removed:
            raise ValidationExhausted("setup suggestion invalid without an item that could be dropped")
        state.dropped.extend(removed.values())
        working = remove_items(working, set(removed))
        log.emit("setup.items_dropped", items_dropped=len(removed), **counts(working))
        if not any(counts(working).values()):
            raise ValidationExhausted("no valid setup items remain after the configured correction attempts")
        with stage(log, "backend_validation", attempt=0):
            validation, parsed = validate_working(store, processes, bundle, contract, working, policy)
    raise ValidationExhausted("setup suggestion did not converge while dropping invalid items")


def run_setup(store, processes, config, log=None):
    log = log or NullLog()
    with stage(log, "model_contract") as details:
        contract, definition_contract = initial_contracts(store, processes)
        details.update(model_revision=contract["model"].get("RevisionID"), object_types=len(contract["model"].get("Tables", {})),
                       supported_functions=len(contract.get("rule_functions", [])))
    check_helper_names(contract)
    with stage(log, "evidence_collection"):
        bundle = collect_setup(store, contract, definition_contract.get("name_constraints", {}))
    (processes.root / "evidence.json").write_text(canonical(bundle), encoding="utf-8")
    manifest = {"tenant_id": store.tenant, "run_id": store.run_id, "mode": "setup", "evidence_sha256": digest(bundle),
                "evidence_bytes": len(canonical(bundle).encode()), "model_revision": contract["model"].get("RevisionID"),
                "response_schema": SCHEMA_NAME, "window": bundle["window"],
                "records_sampled": {name: row["records_sampled"] for name, row in bundle["sample"].items()},
                "existing_definitions": len(bundle["existing"]["statistical_definitions"]),
                "has_business_description": bool(bundle["business_description"])}
    (processes.root / "manifest.json").write_text(canonical(manifest), encoding="utf-8")
    log.emit("evidence.ready", **{k: v for k, v in manifest.items() if k not in ("tenant_id", "run_id")})
    instructions = INSTRUCTIONS.read_text(encoding="utf-8")
    policy = config.scoring_policy
    state = SetupState()
    for attempt in range(1, config.max_attempts + 1):
        require_model_calls(store)
        replaceable = {}
        if state.working is None:
            kind, schema, schema_name = "full", SETUP_RESPONSE_SCHEMA, SCHEMA_NAME
            system = instructions + (budget_note(state.caps) if state.caps != DEFAULT_CAPS else "")
            correction = None if state.retry_errors is None else {"attempt": attempt - 1, "task": "full_response_again",
                                                                    "previous_errors": state.retry_errors}
            footer = None
            requested = sum(state.caps.values())
        else:
            kind, schema, schema_name, system = "correction", CORRECTION_SCHEMA, CORRECTION_SCHEMA_NAME, instructions
            correction, replaceable = correction_request(state.working, state.validation, state.correction_limit)
            correction["attempt"] = attempt - 1
            if state.retry_errors:
                correction["previous_attempt_errors"] = state.retry_errors
            limit_note = None
            if state.correction_limit is not None:
                limit_note = (f"The previous correction was cut off at the output-token limit: this time only "
                              f"{len(correction['failing_items'])} item(s) are requested; keep each reason to at most two short sentences.")
            footer = correction_footer(limit_note)
            requested = len(replaceable)
        log.emit("setup.attempt.started", attempt=attempt, attempt_kind=kind, items_requested=requested,
                 max_definitions=state.caps["definitions"], max_features=state.caps["features"], max_rules=state.caps["rules"])
        reply = call_model(processes, log, instructions=system, bundle=bundle, schema=schema, schema_name=schema_name,
                           correction=correction, attempt=attempt, footer=footer, attempt_kind=kind)
        raw, output_error, truncated, generator = reply.raw, reply.output_error, reply.truncated, reply.generator
        attempt_errors, attempt_notes, saved = [], [], None
        if output_error is not None:
            attempt_errors = [error("response", "output_truncated" if truncated else "malformed_output", "model output unusable: " + output_error)]
            saved = {"unparseable_response": raw}
        elif kind == "full":
            response, attempt_errors, attempt_notes = decode_full(raw)
            saved = response if response is not None else {"unparseable_response": raw}
            if response is not None and not any(counts(response).values()):
                attempt_errors = [error("response", "empty_suggestion", "the suggestion has no definitions, features or rules")]
            elif response is not None:
                state.dropped.extend(apply_caps(response, state.caps))
                state.working = response
        else:
            value, attempt_errors = decode_correction(raw)
            saved = value if value is not None else {"unparseable_response": raw}
            if value is not None:
                merged, withdrawn, attempt_notes = merge_correction(state.working, value, replaceable)
                attempt_notes += assign_item_ids(merged)
                if withdrawn:
                    entries = {item_id: dropped_item(item_id, section, ["withdrawn by the model during correction"], "withdrawn",
                                                     _name(next((p for i, s, p in items(merged) if i == item_id), None)))
                               for item_id, section in withdrawn}
                    state.dropped.extend(entries.values())
                    merged = remove_items(merged, set(entries))
                state.working = merged
        state.notes += attempt_notes
        if attempt_errors:
            state.retry_errors = attempt_errors
            if truncated:
                if kind == "full":
                    state.caps = dict(REDUCED_CAPS)
                else:
                    state.correction_limit = max(1, len(replaceable) // 2)
        else:
            state.retry_errors, state.correction_limit = None, None
            with stage(log, "backend_validation", attempt=attempt):
                state.validation, state.parsed = validate_working(store, processes, bundle, contract, state.working, policy)
        working_validation = state.validation or {"valid": False, "errors": [], "items": {}}
        validation = {**working_validation, "valid": not attempt_errors and working_validation["valid"],
                      "errors": attempt_errors + working_validation["errors"],
                      "attempt_kind": kind, "notes": attempt_notes, "usage": (generator or {}).get("usage", {})}
        record_attempt(processes, store, attempt, saved, validation, generator)
        log.emit("validation.verdict", attempt=attempt, attempt_kind=kind, valid=validation["valid"], output_error_count=len(validation["errors"]),
                 truncated=truncated, items_dropped=len(state.dropped), **status_counts(state.validation), **counts(state.working),
                 usage=validation["usage"])
        if validation["valid"]:
            return complete(store, state, bundle, generator, attempt, log, processes)
        if state.working is not None and not any(counts(state.working).values()):
            break       # everything was withdrawn: nothing is left to correct
        log.emit("correction.queued", attempt=attempt, attempts_remaining=config.max_attempts - attempt)
    finalize_partial(store, processes, bundle, contract, policy, state, log)
    return complete(store, state, bundle, generator, attempt, log, processes)


def complete(store, state, bundle, generator, attempts, log, processes):
    content = publish(state, bundle, generator)
    validation = {**state.validation, "dropped_items": state.dropped, "notes": state.notes}
    (processes.root / "response.json").write_text(json.dumps(content, indent=2, ensure_ascii=False), encoding="utf-8")
    with stage(log, "persistence"):
        stored = finish_setup(store, content, validation, generator)
    item_counts = counts(content)
    result = {"status": "completed", "mode": "setup", "run_id": store.run_id, "attempts": attempts,
              **item_counts, "dropped": len(state.dropped), **stored}
    write_json(processes.root / "result.json", result)
    log.emit("review.completed", proposals_returned=1, attempts=attempts, checkpoint_advanced=False,
             items_dropped=len(state.dropped), **item_counts)
    return result
