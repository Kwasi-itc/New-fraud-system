"""Hourly review response contracts, per-item validation, correction merging
and the stored form.

Model-facing schemas (docs/RUNNING_AND_UNDERSTANDING_THE_REVIEWER.md,
"Response format"):

- ``adaptation_review_v5`` (full response, schema_version 5): every rule
  ``formula`` and every scenario ``trigger_formula`` is a string in the
  compact expression text of expression_text.py.
- ``adaptation_review_correction_v5``: replacements for the failing items
  only, keyed by their index, plus withdrawals.
- ``adaptation_review_v4`` (schema_version 4, ``formula_json`` /
  ``trigger_formula_json`` canonical AST JSON strings) is still accepted, for
  replay files, stored attempts and any provider still answering in it.

Both versions are normalised to the internal form (version-5 keys). The same
parser (expression_text.parse_expression) turns every expression into the
canonical AST; the Go adaptation-contract then validates the candidates
exactly as before. The stored run result and proposal content keep the
version-4 format the Go approve path and the UI read (``schema_version`` 4,
``formula_json`` / ``trigger_formula_json``), plus the model-written compact
text (``formula_text`` / ``trigger_formula_text``), the answer's
``response_schema_version`` and the ``dropped_items``. Fingerprints are
computed from the canonical ASTs, so the same definition has the same
fingerprint whichever version it arrived in.

Items: ``proposal-<index>``, ``observation-<index>`` and
``revision_responses`` (the list as a whole). Indexes are positions in the
current working response; they change only when items are removed.
"""
from __future__ import annotations

from copy import deepcopy

from .evidence import materialize_response, validate_observations
from .expression_text import ExpressionError, parse_expression
from .model_items import ast_json, decode_json, dropped_item, error, expression_error, schema_messages
from .schema import (MAX_PROPOSALS, OBSERVATION, REVISION_RESPONSE, ProposalContext, check_proposal,
                     check_revision_responses, obj, proposal_schemas, response_schema)

SCHEMA_VERSION = 5
SCHEMA_NAME = "adaptation_review_v5"
CORRECTION_SCHEMA_NAME = "adaptation_review_correction_v5"
V4_SCHEMA_NAME = "adaptation_review_v4"
STORED_SCHEMA_VERSION = 4
# Hard limit of evidence.validate_observations.
MAX_OBSERVATIONS = 20
# Per-response caps the model is asked for (instructions.txt) and that are
# enforced: proposals and observations beyond a cap are dropped in response
# order; a proposal adding more new rules than the cap fails validation (its
# outcome examples index its rules, so rules cannot be cut). New rules are
# rules whose stable_rule_id is not a rule identity of the revised baseline
# (every rule of a new scenario). REDUCED applies after a full response was
# truncated at the output-token limit.
DEFAULT_CAPS = {"proposals": 3, "observations": 12, "new_rules": 10}
REDUCED_CAPS = {"proposals": 1, "observations": 6, "new_rules": 6}
assert DEFAULT_CAPS["proposals"] <= MAX_PROPOSALS and DEFAULT_CAPS["observations"] <= MAX_OBSERVATIONS

RULE_V5, DEFINITION_V5, PROPOSAL_V5 = proposal_schemas(5)
RESPONSE_SCHEMA_V5 = response_schema(5)
INDEX = {"type": "integer", "minimum": 0, "maximum": 1000}
# Strict-mode compatible (closed objects, every property required, no unions
# beyond the proposal's nullable ids): accepted by the Codex CLI output
# schema, OpenRouter json_schema strict and Bedrock's strict subset.
CORRECTION_SCHEMA = obj({
    "schema_version": {"type": "integer", "enum": [SCHEMA_VERSION]},
    "proposals": {"type": "array", "items": obj({"proposal_index": INDEX, "proposal": PROPOSAL_V5})},
    "observations": {"type": "array", "items": obj({"observation_index": INDEX, "observation": OBSERVATION})},
    "revision_responses": {"type": "array", "items": REVISION_RESPONSE},
    "withdraw_proposal_indexes": {"type": "array", "items": INDEX},
    "withdraw_observation_indexes": {"type": "array", "items": INDEX},
})
_OBJECTS = {"type": "array", "items": {"type": "object"}}
_TOP = obj({"schema_version": {"type": "integer"}, "summary": {"type": "string"}, "limitations": {"type": "array", "items": {"type": "string"}},
            "revision_responses": _OBJECTS, "proposals": _OBJECTS, "observations": _OBJECTS})
_CORRECTION_TOP = obj({"schema_version": {"type": "integer", "enum": [SCHEMA_VERSION]}, "proposals": _OBJECTS, "observations": _OBJECTS,
                       "revision_responses": _OBJECTS, "withdraw_proposal_indexes": {"type": "array", "items": INDEX},
                       "withdraw_observation_indexes": {"type": "array", "items": INDEX}})
THRESHOLDS = ("score_review_threshold", "score_block_and_review_threshold", "score_decline_threshold")


# --- Decoding and the internal form --------------------------------------------------------------


def decode_full(raw):
    """(internal response, response-level errors). The response is None when
    it cannot be used at all (not JSON, wrong envelope or schema_version)."""
    value, failure = decode_json(raw, "response")
    if failure:
        return None, [failure]
    if not isinstance(value, dict):
        return None, [error("response", "schema", "response must be a JSON object")]
    version = value.get("schema_version")
    if type(version) is not int or version not in (4, 5):
        return None, [error("response", "schema", f"schema_version must be {SCHEMA_VERSION} (or 4 for canonical AST JSON strings)")]
    problems = schema_messages(_TOP, value)
    if problems:
        return None, [error("response", "schema", message) for message in problems]
    return normalise(value, version), []


def normalise(value, version):
    """Internal (version-5 keyed) copy; ``schema_version`` keeps the answer's version."""
    response = deepcopy(value)
    if version == 4:
        for proposal in response["proposals"]:
            definition = proposal.get("definition")
            if not isinstance(definition, dict):
                continue
            if "trigger_formula_json" in definition:
                definition["trigger_formula"] = definition.pop("trigger_formula_json")
            for rule in definition.get("rules") or []:
                if isinstance(rule, dict) and "formula_json" in rule:
                    rule["formula"] = rule.pop("formula_json")
    return response


def decode_correction(raw):
    value, failure = decode_json(raw, "correction")
    if failure:
        return None, [failure]
    if not isinstance(value, dict):
        return None, [error("response", "schema", "correction must be a JSON object")]
    problems = schema_messages(_CORRECTION_TOP, value)
    if problems:
        return None, [error("response", "schema", message) for message in problems]
    return value, []


def proposal_id(index):
    return f"proposal-{index}"


def observation_id(index):
    return f"observation-{index}"


def items(response):
    """(item_id, section, payload, index) in correction order: observations
    first (proposals reference them), then the revision responses, then the
    proposals."""
    out = [(observation_id(i), "observation", o, i) for i, o in enumerate(response["observations"])]
    out.append(("revision_responses", "revision_responses", response["revision_responses"], None))
    out += [(proposal_id(i), "proposal", p, i) for i, p in enumerate(response["proposals"])]
    return out


def item_name(section, payload):
    if section == "proposal" and isinstance(payload, dict):
        return payload.get("title") if isinstance(payload.get("title"), str) else None
    if section == "observation" and isinstance(payload, dict):
        title, key = payload.get("title"), payload.get("observation_id")
        return title if isinstance(title, str) and title else key if isinstance(key, str) else None
    return None


def counts(response):
    response = response or {"proposals": [], "observations": []}
    return {"proposals": len(response["proposals"]), "observations": len(response["observations"])}


# --- Validation ------------------------------------------------------------------------------------


def parse_expressions(item_id, proposal):
    """(trigger AST, [rule ASTs], errors) of a schema-valid internal proposal."""
    definition, errors = proposal["definition"], []
    try:
        trigger = parse_expression(definition["trigger_formula"])
    except ExpressionError as failure:
        trigger = None
        errors.append(expression_error(item_id, "definition.trigger_formula", failure))
    formulas = []
    for position, rule in enumerate(definition["rules"]):
        try:
            formulas.append(parse_expression(rule["formula"]))
        except ExpressionError as failure:
            formulas.append(None)
            errors.append(expression_error(item_id, f"definition.rules[{position}].formula ({rule['name']!r})", failure))
    return trigger, formulas, errors


def new_rule_count(proposal, bundle):
    baseline = proposal.get("baseline_iteration_id")
    existing = {r["stable_rule_id"] or r["id"] for r in bundle.get("active_rules", []) if r.get("iteration_id") == baseline} \
        if proposal.get("kind") == "revise_scenario" else set()
    return sum(1 for rule in proposal["definition"]["rules"] if not rule["stable_rule_id"] or rule["stable_rule_id"] not in existing)


def _expression(value, ast_value):
    """Stored (version-4) form of one expression: canonical AST JSON, kept
    verbatim when the model wrote canonical JSON, plus the compact text."""
    if isinstance(value, str) and value.lstrip().startswith("{"):
        return value, None
    return ast_json(ast_value), value


def stored_proposal(proposal, trigger, formulas):
    """The version-4 form of an internal proposal (expression keys
    formula_json / trigger_formula_json; compact text kept as *_text)."""
    out = {}
    for key, value in proposal.items():
        if key != "definition":
            out[key] = deepcopy(value)
            continue
        definition = {}
        for name, item in value.items():
            if name == "trigger_formula":
                definition["trigger_formula_json"], text = _expression(item, trigger)
                if text is not None:
                    definition["trigger_formula_text"] = text
            elif name == "rules":
                rules = []
                for rule, formula in zip(item, formulas, strict=True):
                    stored = {}
                    for rule_key, rule_value in rule.items():
                        if rule_key == "formula":
                            stored["formula_json"], text = _expression(rule_value, formula)
                            if text is not None:
                                stored["formula_text"] = text
                        else:
                            stored[rule_key] = deepcopy(rule_value)
                    rules.append(stored)
                definition["rules"] = rules
            else:
                definition[name] = deepcopy(item)
        out["definition"] = definition
    return out


def backend_messages(result):
    """Readable findings of one adaptation-contract validation result."""
    messages = list(result.get("errors") or [])
    messages += [f"trigger: {m}" for m in result.get("trigger_errors") or []]
    for position, rule in enumerate(result.get("rule_results") or []):
        messages += [f"rule {position} ({rule.get('name') or ''}): {m}" for m in rule.get("errors") or []]
    unique = list(dict.fromkeys(str(m) for m in messages))
    return unique or ["backend validation rejected the proposal"]


def validate_items(response, bundle, caps, check_backend, open_feedback=frozenset(), max_published_bytes=None, dropped=()):
    """Validate every item of an internal response.

    ``check_backend(candidates)`` runs the Go adaptation-contract on the
    locally valid proposals and returns one result per candidate; operational
    failures raise. Model mistakes become item errors. Returns (validation,
    parsed) where parsed maps a proposal index to (trigger AST, rule ASTs).

    validation: {valid, errors, items: {item_id: {section, index, status,
    warnings}}, results: [contract result or None per proposal],
    scoring_analysis, observations_verified, warning_count}.
    """
    errors, per_item, parsed = [], {}, {}
    for item_id, section, _, index in items(response):
        per_item[item_id] = {"section": section, "index": index, "warnings": []}
    seen, present = {}, set()
    for index, observation in enumerate(response["observations"]):
        item_id = observation_id(index)
        problems = schema_messages(OBSERVATION, observation)
        errors += [error(item_id, "schema", message) for message in problems]
        key = observation.get("observation_id")
        if isinstance(key, str):
            present.add(key)
            if key in seen:
                errors.append(error(item_id, "duplicate_observation_id", f"observation_id {key!r} is already used by {seen[key]}"))
            else:
                seen[key] = item_id
        if not problems:
            try:
                validate_observations([observation], bundle)
            except (ValueError, TypeError, KeyError) as failure:
                errors.append(error(item_id, "invalid_observation", failure, "evidence_validation"))
    revisions = response["revision_responses"]
    problems = [m for entry in revisions for m in schema_messages(REVISION_RESPONSE, entry)]
    if problems:
        errors += [error("revision_responses", "schema", m) for m in problems]
    else:
        listed = [p if isinstance(p, dict) and isinstance(p.get("prior_feedback_ids"), list) else {"prior_feedback_ids": []}
                  for p in response["proposals"]]
        try:
            check_revision_responses(revisions, listed, bundle, open_feedback)
        except ValueError as failure:
            errors.append(error("revision_responses", "invalid_revision_response", failure, "revision_validation"))
    context = ProposalContext(bundle, present)
    candidates, positions, analyses = [], [], {}
    for index, proposal in enumerate(response["proposals"]):
        item_id = proposal_id(index)
        problems = schema_messages(PROPOSAL_V5, proposal)
        if problems:
            errors += [error(item_id, "schema", message) for message in problems]
            continue
        trigger, formulas, expression_errors = parse_expressions(item_id, proposal)
        if expression_errors:
            errors += expression_errors
            continue
        added = new_rule_count(proposal, bundle)
        if added > caps["new_rules"]:
            errors.append(error(item_id, "too_many_rules", f"the proposal adds {added} new rules; at most {caps['new_rules']} new rules per proposal"))
            continue
        try:
            candidate, analysis = check_proposal(stored_proposal(proposal, trigger, formulas), context, trigger, formulas)
        except (ValueError, TypeError, KeyError) as failure:
            errors.append(error(item_id, "invalid_proposal", failure, "proposal_validation"))
            continue
        parsed[index] = (trigger, formulas)
        candidates.append(candidate)
        positions.append(index)
        analyses[index] = analysis
    results = [None] * len(response["proposals"])
    if candidates:
        checked = check_backend(candidates)
        if len(checked) != len(candidates):
            raise ValueError("backend returned an incomplete validation response")
        for index, result in zip(positions, checked, strict=True):
            result["scoring_analysis"] = analyses[index]
            results[index] = result
            per_item[proposal_id(index)]["warnings"] = sorted(set(result.get("warnings") or []))
            if not result.get("valid"):
                errors += [error(proposal_id(index), "invalid_definition", m, "backend_validation") for m in backend_messages(result)]
    if not errors and max_published_bytes is not None:
        try:
            materialize_response(stored_response(response, parsed, dropped), bundle, max_published_bytes)
        except ValueError as failure:
            errors += [error(observation_id(i), "published_too_large", failure, "publication") for i in range(len(response["observations"]))]
    failed = {e["item_id"] for e in errors}
    for item_id, value in per_item.items():
        value["status"] = "failed" if item_id in failed else "valid"
    warning_count = len({w for result in results if result for w in (result.get("warnings") or [])})
    validation = {"valid": not errors, "errors": errors, "items": per_item, "results": results,
                  "scoring_analysis": [analyses[i] for i in sorted(analyses)],
                  "observations_verified": sum(1 for i in range(len(response["observations"])) if observation_id(i) not in failed),
                  "warning_count": warning_count}
    return validation, parsed


def status_counts(validation, response):
    """Valid / failing counts per section (progress events and the UI)."""
    out = {"items_valid": 0, "items_failing": 0, "proposals_failing": 0, "observations_failing": 0}
    for value in ((validation or {}).get("items") or {}).values():
        if value["section"] == "revision_responses" and not (response or {}).get("revision_responses") and value["status"] == "valid":
            continue
        failed = value["status"] == "failed"
        out["items_failing" if failed else "items_valid"] += 1
        if failed and value["section"] in ("proposal", "observation"):
            out[value["section"] + "s_failing"] += 1
    return out


# --- Removal, caps and corrections ---------------------------------------------------------------


def remove_items(response, removed):
    """Copy of ``response`` without the item_ids in ``removed``. Revision
    responses are re-pointed to the new proposal indexes; one linked to a
    removed proposal is removed too and its request stays open. Returns
    (response, dropped revision-response entries, feedback ids left open)."""
    out = deepcopy(response)
    kept = [i for i in range(len(response["proposals"])) if proposal_id(i) not in removed]
    remap = {old: new for new, old in enumerate(kept)}
    out["proposals"] = [out["proposals"][i] for i in kept]
    out["observations"] = [o for i, o in enumerate(out["observations"]) if observation_id(i) not in removed]
    cascade, opened = [], set()
    if "revision_responses" in removed:
        opened |= {r.get("feedback_id") for r in out["revision_responses"] if isinstance(r, dict)}
        out["revision_responses"] = []
        return out, cascade, opened
    revisions = []
    for entry in out["revision_responses"]:
        index = entry.get("proposal_index") if isinstance(entry, dict) else None
        if not isinstance(entry, dict) or index is None or type(index) is not int or index >= len(response["proposals"]):
            revisions.append(entry)
        elif index in remap:
            revisions.append({**entry, "proposal_index": remap[index]})
        else:
            opened.add(entry.get("feedback_id"))
            cascade.append(dropped_item("revision_responses", "revision_responses",
                                        [f"revision response for feedback {entry.get('feedback_id')} removed: its proposal "
                                         f"(index {index}) was dropped; the revision request stays open for a later run"],
                                        "dependency"))
    out["revision_responses"] = revisions
    return out, cascade, opened


def apply_caps(response, caps):
    """(capped response, dropped entries, feedback ids left open): proposals
    and observations beyond the caps, in response order."""
    removed, dropped = set(), []
    for section, key, cap, make_id in (("proposal", "proposals", caps["proposals"], proposal_id),
                                       ("observation", "observations", caps["observations"], observation_id)):
        for index in range(cap, len(response[key])):
            removed.add(make_id(index))
            dropped.append(dropped_item(make_id(index), section, [f"exceeds the cap of {cap} {key} per response"], "cap",
                                        item_name(section, response[key][index])))
    if not removed:
        return response, [], set()
    capped, cascade, opened = remove_items(response, removed)
    return capped, dropped + cascade, opened


def reasons_by_item(validation, detailed=False):
    reasons = {}
    for e in validation["errors"]:
        value = {"source": e["source"], "code": e["code"], "message": e["message"]} if detailed else f"{e['source']}/{e['code']}: {e['message']}"
        reasons.setdefault(e["item_id"], []).append(value)
    return reasons


def removal_plan(response, validation):
    """Items to drop after the last attempt: every failing item, and every
    proposal that references an observation_id only a dropped observation
    carried. Returns {item_id: dropped entry}."""
    notes, reasons = validation["items"], reasons_by_item(validation)
    removed = {}
    for item_id, section, payload, _ in items(response):
        if notes.get(item_id, {}).get("status") == "failed":
            removed[item_id] = dropped_item(item_id, section, reasons.get(item_id) or ["failed validation"], "invalid", item_name(section, payload))
    kept_ids = {o.get("observation_id") for i, o in enumerate(response["observations"]) if observation_id(i) not in removed}
    gone = {o.get("observation_id") for i, o in enumerate(response["observations"]) if observation_id(i) in removed} - kept_ids
    for index, proposal in enumerate(response["proposals"]):
        item_id = proposal_id(index)
        if item_id in removed or not isinstance(proposal.get("observation_ids"), list):
            continue
        lost = sorted(str(key) for key in set(proposal["observation_ids"]) & gone)
        if lost:
            removed[item_id] = dropped_item(item_id, "proposal", [f"references dropped observation(s) {', '.join(lost)}"], "dependency",
                                            item_name("proposal", proposal))
    return removed


def correction_request(response, validation, limit=None):
    """(correction context, replaceable {item_id: section}) for the failing items."""
    notes, reasons = validation["items"], reasons_by_item(validation, detailed=True)
    listed = items(response)
    failing = [entry for entry in listed if notes.get(entry[0], {}).get("status") == "failed"]
    if limit is not None:
        failing = failing[:limit]
    replaceable = {item_id: section for item_id, section, _, _ in failing}
    context = {
        "task": "replace_failing_items",
        "failing_items": [{"item_id": item_id, "section": section, "index": index, "item": payload, "errors": reasons.get(item_id, [])}
                          for item_id, section, payload, index in failing],
        "replaceable_item_ids": sorted(replaceable),
        "kept_items": [{"item_id": item_id, "section": section, "index": index, "name": item_name(section, payload)}
                       for item_id, section, payload, index in listed if item_id not in replaceable and section != "revision_responses"],
        "observation_ids": [o.get("observation_id") for o in response["observations"] if isinstance(o.get("observation_id"), str)],
    }
    return context, replaceable


def correction_footer(limit_note=None):
    text = (f"Return one {CORRECTION_SCHEMA_NAME} object. Give a replacement only for the items in replaceable_item_ids, "
            "using the index of the failing item: proposals as {\"proposal_index\", \"proposal\"} and observations as "
            "{\"observation_index\", \"observation\"}. Return revision_responses (the complete corrected list) only when "
            "\"revision_responses\" is listed, otherwise []. Put an index in withdraw_proposal_indexes or "
            "withdraw_observation_indexes instead when the item cannot be fixed. Items not listed are kept as they are: "
            "do not return them. Write every formula and trigger_formula in the compact expression form.")
    if limit_note:
        text += "\n" + limit_note
    return text


def budget_note(caps):
    return ("\n\nOUTPUT BUDGET FOR THIS ATTEMPT\nThe previous attempt was cut off at the output-token limit, so nothing could be kept. "
            f"Return a smaller response: at most {caps['proposals']} proposal(s), {caps['observations']} observations and "
            f"{caps['new_rules']} new rules per proposal; cite at most three evidence records per observation and keep every "
            "explanation, rationale and limitation to at most two short sentences. Items beyond these caps are dropped.\n")


def merge_correction(response, correction, replaceable):
    """Apply replacements by index in place of the failing items
    (deterministic; response order is kept). Only items in ``replaceable``
    are applied. Returns (merged, withdrawn item_ids, notes)."""
    merged, notes, applied = deepcopy(response), [], set()
    for key, section, index_key, payload_key, make_id in (
            ("proposals", "proposal", "proposal_index", "proposal", proposal_id),
            ("observations", "observation", "observation_index", "observation", observation_id)):
        for entry in correction.get(key, []):
            index = entry.get(index_key)
            item_id = make_id(index) if type(index) is int else None
            if item_id is None or replaceable.get(item_id) != section:
                notes.append(f"ignored a {section} replacement for index {index!r}: it was not requested")
            elif item_id in applied:
                notes.append(f"ignored a second replacement for {item_id}")
            elif not isinstance(entry.get(payload_key), dict):
                notes.append(f"ignored the replacement for {item_id}: {payload_key} is not an object")
            else:
                applied.add(item_id)
                merged[key][index] = entry[payload_key]
    revisions = correction.get("revision_responses", [])
    if "revision_responses" in replaceable:
        merged["revision_responses"] = revisions
    elif revisions:
        notes.append("ignored revision_responses: they were not requested")
    withdrawn = []
    for key, make_id in (("withdraw_proposal_indexes", proposal_id), ("withdraw_observation_indexes", observation_id)):
        for index in dict.fromkeys(correction.get(key, [])):
            if make_id(index) in replaceable:
                withdrawn.append(make_id(index))
            else:
                notes.append(f"ignored withdrawal of {make_id(index)}: it was not requested")
    return merged, withdrawn, notes


# --- Stored form -----------------------------------------------------------------------------------


def stored_response(response, parsed, dropped=()):
    """The stored (version-4 keyed) run result of a fully validated internal
    response, with the items dropped during validation listed (and named in
    the limitations)."""
    limitations = list(response["limitations"])
    if dropped:
        limitations.append(dropped_limitation(dropped))
    return {"schema_version": STORED_SCHEMA_VERSION, "response_schema_version": response["schema_version"],
            "summary": response["summary"], "limitations": limitations,
            "revision_responses": deepcopy(response["revision_responses"]),
            "proposals": [stored_proposal(p, *parsed[i]) for i, p in enumerate(response["proposals"])],
            "observations": deepcopy(response["observations"]), "dropped_items": list(dropped)}


def dropped_limitation(dropped):
    listed = ", ".join(f"{d['item_id']}" + (f" ({d['name']})" if d.get("name") else "") for d in dropped)
    return (f"Dropped during validation: {len(dropped)} item(s) ({listed}) are not part of this result; "
            "dropped_items lists each one with its reasons.")
