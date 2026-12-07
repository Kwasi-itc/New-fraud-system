from __future__ import annotations

import json
from jsonschema import ValidationError

from .schema import (canonical, candidates, digest, observation_response, combine_responses,
                     PUBLISHED_RESPONSE_SCHEMA)
from .evidence import materialize_response
from .logging import NullLog, stage
from .reporting import export_review, write_json


class ValidationExhausted(RuntimeError):
    pass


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
                "response_schema_version": 4, "review_workflow": "observations_then_proposals",
                "max_attempts_per_agent": config.max_attempts,
                "codex_total_timeout_seconds": config.codex_total_timeout_seconds,
                "scoring_policy": config.scoring_policy,
                "window": bundle.get("window", {}), "coverage": bundle.get("coverage", {}),
                "sample_counts": {name: len(bundle.get(name, [])) for name in ("decisions", "ingestion_examples", "rule_executions", "investigator_reviews", "feedback", "prior_proposals", "active_scenarios", "active_rules")},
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
    observation_stage = run_agent(store, processes, config, bundle, initial_contract, "observations", log=log)
    proposal_stage = run_agent(store, processes, config, bundle, initial_contract, "proposals",
                               observations=observation_stage["response"], offset=observation_stage["attempts"], log=log)
    published, validation = proposal_stage["published"], proposal_stage["validation"]
    agent_attempts = {"observations": observation_stage["attempts"], "proposals": proposal_stage["attempts"]}
    usage_by_agent = {"observations": observation_stage["usage"], "proposals": proposal_stage["usage"]}
    total_usage = {}
    for usage in usage_by_agent.values():
        for key, value in usage.items():
            total_usage[key] = total_usage.get(key, 0) + value
    validation.update(agent_attempts=agent_attempts, usage_by_agent=usage_by_agent, total_usage=total_usage)
    write_json(processes.root / "response.json", published)
    write_json(processes.root / "published-response.schema.json", PUBLISHED_RESPONSE_SCHEMA)
    write_json(processes.root / "observations.json", published["observations"])
    write_json(processes.root / "scoring_analysis.json", validation["scoring_analysis"])
    with stage(log, "persistence"):
        stored = store.finish(published, validation["results"])
    result = {"status": "completed", "run_id": store.run_id, "response_schema_version": 4,
              "observations_returned": len(published["observations"]), "proposals_returned": len(published["proposals"]),
              "attempts": sum(agent_attempts.values()), "agent_attempts": agent_attempts, "usage": total_usage,
              "validation_warning_count": validation["warning_count"], **(stored or {})}
    log.emit("observation_details.attached", observations=len(published["observations"]),
             evidence_records=sum(len(row["evidence"]) for row in published["observations"]),
             published_bytes=len(canonical(published).encode()))
    with stage(log, "report_export"):
        result = export_review(processes.root, store.tenant, store.run_id, bundle, published, validation, result)
    write_json(processes.root / "result.json", result)
    log.emit("review.completed", **result)
    return result


def run_agent(store, processes, config, bundle, initial_contract, agent, *, observations=None, offset=0, log=None):
    """Retry only this role's output; subprocess and model-contract failures abort."""
    log = log or NullLog()
    correction, usage = None, {}
    for stage_attempt in range(1, config.max_attempts + 1):
        attempt = offset + stage_attempt
        with stage(log, "codex_attempt", attempt=attempt, agent=agent, stage_attempt=stage_attempt):
            raw = processes.codex(bundle, correction, attempt, agent=agent, observations=observations)
        response, published = None, None
        scoring_analyses = []
        try:
            decoded = json.loads(raw)
            if len(canonical(decoded).encode()) > config.max_response_bytes:
                raise ValueError("agent response exceeds max_response_bytes")
            response = decoded
            if agent == "observations":
                observation_response(response, bundle)
                # Detect excessive evidence attachment here, while this agent can
                # still reduce its citations. No proposals or revision outcomes yet.
                materialize_response({**response, "proposals": [], "revision_responses": []},
                                     bundle, config.max_published_bytes)
                definitions = None
            else:
                combined = combine_responses(observations, response)
                if len(canonical(combined).encode()) > config.max_response_bytes:
                    raise ValueError("combined response exceeds max_response_bytes; reduce proposals or commentary")
                definitions = candidates(combined, bundle, scoring_analyses=scoring_analyses)
                published = materialize_response(combined, bundle, config.max_published_bytes)
        except (ValueError, TypeError, KeyError, RecursionError, ValidationError) as error:
            message = error.message if isinstance(error, ValidationError) else str(error)
            validation = {"valid": False, "errors": [message[:2000]]}
        else:
            if agent == "observations":
                validation = {"valid": True, "observations_verified": len(response["observations"])}
            else:
                with stage(log, "backend_validation", attempt=attempt, agent=agent, proposals=len(definitions)):
                    checked = processes.contract(store.tenant, definitions)
                if digest(checked["model"]) != digest(initial_contract["model"]) or checked["aggregate_policy"] != initial_contract["aggregate_policy"]:
                    raise ValueError("tenant model or aggregate policy changed during review; rerun with fresh evidence")
                results = checked["validations"]
                if len(results) != len(definitions):
                    raise ValueError("backend returned an incomplete validation response")
                validation = {"valid": all(result["valid"] for result in results), "results": results,
                              "model_hash": digest(checked["model"]), "model_revision": checked["model"].get("RevisionID"),
                              "scoring_analysis": scoring_analyses, "observations_verified": len(observations["observations"])}
                for result, analysis in zip(results, scoring_analyses, strict=True):
                    result["scoring_analysis"] = analysis
        last_usage = dict(getattr(processes, "last_usage", {}))
        for key, value in last_usage.items():
            usage[key] = usage.get(key, 0) + value
        warning_count = len({warning for result in validation.get("results", []) for warning in (result.get("warnings") or [])})
        validation.update(agent=agent, stage_attempt=stage_attempt, usage=last_usage, warning_count=warning_count)
        saved = response if response is not None else {"unparseable_response": raw}
        attempt_directory = processes.root / f"attempt-{attempt}"
        attempt_directory.mkdir(exist_ok=True, mode=0o700)
        write_json(attempt_directory / "validation.json", validation)
        store.attempt(attempt, saved, validation)
        log.emit("validation.verdict", attempt=attempt, agent=agent, stage_attempt=stage_attempt, valid=validation["valid"],
                 invalid_proposals=sum(not r["valid"] for r in validation.get("results", [])),
                 output_error_count=len(validation.get("errors", [])), warning_count=warning_count, usage=last_usage)
        if validation["valid"]:
            log.emit("agent.completed", agent=agent, attempts=stage_attempt, usage=usage)
            return {"response": response, "published": published, "validation": validation, "attempts": stage_attempt, "usage": usage}
        correction = {"previous_response": saved, "backend_validation": validation, "attempt": attempt, "agent": agent}
        log.emit("correction.queued", attempt=attempt, agent=agent, attempts_remaining=config.max_attempts-stage_attempt)
    raise ValidationExhausted(f"Codex {agent} still invalid after configured correction attempts")
