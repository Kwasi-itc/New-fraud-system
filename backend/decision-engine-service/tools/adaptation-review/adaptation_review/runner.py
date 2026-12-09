"""Hourly / manual review: one evidence window -> observations and proposals.

The model answers ``adaptation_review_v5`` (review_schema.py): rule formulas
and scenario triggers in the compact expression text, expanded by the same
parser as the setup assistant into the canonical AST the Go
adaptation-contract validates. Every attempt is validated item by item
(observations, the revision responses, each proposal: references, scoring,
expressions and the backend contract). Valid items are kept; a correction
attempt sends back only the failing items with their findings (position and
snippet for expression errors) and asks for replacements keyed by index
(``adaptation_review_correction_v5``); replacements are merged
deterministically and the whole set is validated again. After the last
attempt, items that still fail are dropped (with the proposals that cite a
dropped observation) and the remainder is stored with the dropped items
listed. A full response truncated at the output-token limit is retried with
reduced caps. See docs/RUNNING_AND_UNDERSTANDING_THE_REVIEWER.md.
"""
from __future__ import annotations

from dataclasses import dataclass, field
import json
from pathlib import Path

from .evidence import materialize_response
from .logging import NullLog, stage
from .model_items import call_model, decode_json, dropped_item, error, record_attempt, require_model_calls
from .reporting import export_review, write_json
from .review_schema import (CORRECTION_SCHEMA, CORRECTION_SCHEMA_NAME, DEFAULT_CAPS, REDUCED_CAPS, RESPONSE_SCHEMA_V5, SCHEMA_NAME,
                            SCHEMA_VERSION, apply_caps, budget_note, correction_footer, correction_request, counts, decode_correction,
                            decode_full, item_name, items, merge_correction, removal_plan, remove_items,
                            status_counts, stored_response, validate_items)
from .schema import canonical, digest, PUBLISHED_RESPONSE_SCHEMA
from .store import ModelCallsDisabledDuringRun  # noqa: F401 (re-exported)


INSTRUCTIONS = Path(__file__).with_name("instructions.txt")


class ValidationExhausted(RuntimeError):
    pass


@dataclass
class ReviewState:
    working: dict | None = None
    validation: dict | None = None
    parsed: dict = field(default_factory=dict)
    dropped: list = field(default_factory=list)
    notes: list = field(default_factory=list)
    caps: dict = field(default_factory=lambda: dict(DEFAULT_CAPS))
    retry_errors: list | None = None
    correction_limit: int | None = None
    # Revision requests whose response was removed with a dropped proposal
    # (or with an invalid revision_responses list): they stay open.
    open_feedback: set = field(default_factory=set)


def run_review(store, processes, config, collect_only=False, log=None):
    log = log or NullLog()
    with stage(log, "model_contract") as details:
        initial_contract = processes.contract(store.tenant)
        details.update(model_revision=initial_contract["model"].get("RevisionID"),
                       object_types=len(initial_contract["model"].get("Tables", {})),
                       supported_functions=len(initial_contract.get("rule_functions", [])))
    with stage(log, "evidence_collection"):
        bundle = store.collect(initial_contract)
    (processes.root / "evidence.json").write_text(canonical(bundle), encoding="utf-8")
    manifest = {"tenant_id": store.tenant, "run_id": store.run_id,
                "evidence_sha256": digest(bundle), "evidence_bytes": len(canonical(bundle).encode()),
                "model_revision": initial_contract["model"].get("RevisionID"),
                "response_schema_version": SCHEMA_VERSION, "scoring_policy": config.scoring_policy,
                "window": bundle.get("window", {}), "coverage": bundle.get("coverage", {}),
                "sample_counts": {name: len(bundle.get(name, [])) for name in ("decisions", "ingestion_examples", "rule_executions", "investigator_reviews", "monitor_signals", "feedback", "prior_proposals", "active_scenarios", "active_rules")},
                "statistic_groups": len(bundle.get("statistics", {}).get("groups", []))}
    (processes.root / "manifest.json").write_text(canonical(manifest), encoding="utf-8")
    log.emit("evidence.ready", **{key: value for key, value in manifest.items() if key not in ("tenant_id", "run_id")})
    if collect_only:
        collected_response = {"summary": "Evidence collected; review checkpoint unchanged", "proposals": []}
        with stage(log, "persistence"):
            stored = store.finish(collected_response, [], collected=True)
        result = {"status": "collected", "run_id": store.run_id, **(stored or {})}
        with stage(log, "report_export"):
            result = export_review(processes.root, store.tenant, store.run_id, bundle, collected_response, None, result)
        write_json(processes.root / "result.json", result)
        log.emit("review.collected", **result)
        return result
    backend = {"model_hash": digest(initial_contract["model"]), "model_revision": initial_contract["model"].get("RevisionID")}

    def check_backend(definitions):
        with stage(log, "backend_validation", proposals=len(definitions)):
            checked = processes.contract(store.tenant, definitions)
        if digest(checked["model"]) != backend["model_hash"] or checked["aggregate_policy"] != initial_contract["aggregate_policy"]:
            raise ValueError("tenant model or aggregate policy changed during review; rerun with fresh evidence")
        return checked["validations"]

    def validate(state):
        return validate_items(state.working, bundle, state.caps, check_backend, state.open_feedback,
                              config.max_published_bytes, state.dropped)

    instructions = INSTRUCTIONS.read_text(encoding="utf-8")
    state = ReviewState()
    generator = None
    attempt = 0
    for attempt in range(1, config.max_attempts + 1):
        require_model_calls(store)
        replaceable = {}
        if state.working is None:
            kind, schema, schema_name, footer = "full", RESPONSE_SCHEMA_V5, SCHEMA_NAME, None
            system = instructions + (budget_note(state.caps) if state.caps != DEFAULT_CAPS else "")
            correction = None if state.retry_errors is None else {"attempt": attempt - 1, "task": "full_response_again",
                                                                    "previous_errors": state.retry_errors}
            requested = state.caps["proposals"] + state.caps["observations"]
        else:
            kind, schema, schema_name, system = "correction", CORRECTION_SCHEMA, CORRECTION_SCHEMA_NAME, instructions
            correction, replaceable = correction_request(state.working, state.validation, state.correction_limit)
            correction["attempt"] = attempt - 1
            if state.retry_errors:
                correction["previous_attempt_errors"] = state.retry_errors
            limit_note = None
            if state.correction_limit is not None:
                limit_note = (f"The previous correction was cut off at the output-token limit: this time only "
                              f"{len(correction['failing_items'])} item(s) are requested; keep each explanation to at most two short sentences.")
            footer = correction_footer(limit_note)
            requested = len(replaceable)
        log.emit("review.attempt.started", attempt=attempt, attempt_kind=kind, items_requested=requested,
                 max_proposals=state.caps["proposals"], max_observations=state.caps["observations"], max_new_rules=state.caps["new_rules"])
        reply = call_model(processes, log, instructions=system, bundle=bundle, schema=schema, schema_name=schema_name,
                           correction=correction, attempt=attempt, footer=footer, stage_name="codex_attempt", attempt_kind=kind)
        raw, truncated, generator = reply.raw, reply.truncated, reply.generator
        attempt_errors, attempt_notes = [], []
        if reply.output_error is not None:
            attempt_errors = [error("response", "output_truncated" if truncated else "malformed_output",
                                    "model output unusable: " + reply.output_error)]
            saved = {"unparseable_response": raw}
        elif kind == "full":
            answer, _ = decode_json(raw, "response")
            saved = answer if answer is not None else {"unparseable_response": raw}
            response, attempt_errors = decode_full(raw)
            if response is not None:
                response, capped, opened = apply_caps(response, state.caps)
                state.dropped.extend(capped)
                state.open_feedback |= opened
                state.working = response
        else:
            value, attempt_errors = decode_correction(raw)
            saved = value if value is not None else {"unparseable_response": raw}
            if value is not None:
                merged, withdrawn, attempt_notes = merge_correction(state.working, value, replaceable)
                if withdrawn:
                    sections = {item_id: (section, payload) for item_id, section, payload, _ in items(merged)}
                    state.dropped.extend(dropped_item(item_id, sections[item_id][0], ["withdrawn by the model during correction"], "withdrawn",
                                                      item_name(*sections[item_id])) for item_id in withdrawn)
                    merged, cascade, opened = remove_items(merged, set(withdrawn))
                    state.dropped.extend(cascade)
                    state.open_feedback |= opened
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
            state.validation, state.parsed = validate(state)
        working_validation = state.validation or {"valid": False, "errors": [], "items": {}}
        validation = {**working_validation, "valid": not attempt_errors and working_validation["valid"],
                      "errors": attempt_errors + working_validation["errors"], **backend,
                      "attempt_kind": kind, "notes": attempt_notes, "usage": (generator or {}).get("usage", {}),
                      "response_schema_version": (state.working or {}).get("schema_version")}
        record_attempt(processes, store, attempt, saved, validation, generator)
        log.emit("validation.verdict", attempt=attempt, attempt_kind=kind, valid=validation["valid"],
                 invalid_proposals=status_counts(state.validation, state.working)["proposals_failing"],
                 output_error_count=len(validation["errors"]), warning_count=validation.get("warning_count", 0),
                 truncated=truncated, items_dropped=len(state.dropped), **status_counts(state.validation, state.working),
                 **counts(state.working), usage=validation["usage"])
        if validation["valid"]:
            return complete(store, processes, config, bundle, state, generator, attempt, log)
        log.emit("correction.queued", attempt=attempt, attempts_remaining=config.max_attempts - attempt)
    finalize_partial(state, bundle, validate, log)
    return complete(store, processes, config, bundle, state, generator, attempt, log)


def finalize_partial(state, bundle, validate, log):
    """After the last attempt: drop failing items (and proposals citing a
    dropped observation), re-validate the remainder; bounded, every round
    removes at least one item. Raises ValidationExhausted when the response
    never became usable or nothing valid remains."""
    if state.working is None or state.validation is None:
        raise ValidationExhausted("Model proposals still invalid after configured correction attempts")
    for _ in range(len(items(state.working)) + 1):
        if state.validation["valid"]:
            return
        removed = removal_plan(state.working, state.validation)
        if not removed:
            raise ValidationExhausted("review response invalid without an item that could be dropped")
        if "revision_responses" in removed:
            removed["revision_responses"]["reasons"].append("every exported revision request without a valid response stays open for a later run")
            state.open_feedback |= {r["feedback_id"] for r in bundle.get("revision_requests", [])}
        state.dropped.extend(removed.values())
        state.working, cascade, opened = remove_items(state.working, set(removed))
        state.dropped.extend(cascade)
        state.open_feedback |= opened
        log.emit("review.items_dropped", items_dropped=len(removed) + len(cascade), **counts(state.working))
        if not any(counts(state.working).values()):
            raise ValidationExhausted("no valid proposals or observations remain after the configured correction attempts")
        state.validation, state.parsed = validate(state)
    raise ValidationExhausted("review response did not converge while dropping invalid items")


def complete(store, processes, config, bundle, state, generator, attempts, log):
    if state.dropped and not any(counts(state.working).values()):
        raise ValidationExhausted("no valid proposals or observations remain after validation")
    validation = state.validation
    published = materialize_response(stored_response(state.working, state.parsed, state.dropped), bundle, config.max_published_bytes)
    results = []
    for result in validation["results"]:
        result = dict(result)
        if state.dropped:
            result["run_dropped_items"] = state.dropped
        results.append(result)
    scoring_analyses = validation["scoring_analysis"]
    (processes.root / "response.json").write_text(json.dumps(published, indent=2, ensure_ascii=False), encoding="utf-8")
    (processes.root / "published-response.schema.json").write_text(canonical(PUBLISHED_RESPONSE_SCHEMA), encoding="utf-8")
    (processes.root / "observations.json").write_text(json.dumps(published["observations"], indent=2, ensure_ascii=False), encoding="utf-8")
    (processes.root / "scoring_analysis.json").write_text(json.dumps(scoring_analyses, indent=2, ensure_ascii=False), encoding="utf-8")
    with stage(log, "persistence"):
        stored = store.finish(published, results, generator=generator)
    result = {"status": "completed", "run_id": store.run_id, "response_schema_version": state.working["schema_version"],
              "observations_returned": len(published["observations"]), "proposals_returned": len(published["proposals"]),
              "attempts": attempts, "validation_warning_count": validation["warning_count"], "dropped": len(state.dropped),
              **(stored or {})}
    log.emit("observation_details.attached", observations=len(published["observations"]),
             evidence_records=sum(len(row["evidence"]) for row in published["observations"]),
             published_bytes=len(canonical(published).encode()))
    final_validation = {**validation, "dropped_items": state.dropped, "notes": state.notes}
    with stage(log, "report_export"):
        result = export_review(processes.root, store.tenant, store.run_id, bundle, published, final_validation, result)
    write_json(processes.root / "result.json", result)
    log.emit("review.completed", **result)
    return result
