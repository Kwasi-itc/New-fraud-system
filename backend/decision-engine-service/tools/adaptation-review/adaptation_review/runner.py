from __future__ import annotations

import json
from pathlib import Path

from .schema import canonical, candidates, digest, PUBLISHED_RESPONSE_SCHEMA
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
                "response_schema_version": 4, "scoring_policy": config.scoring_policy,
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
    correction = None
    for attempt in range(1, config.max_attempts + 1):
        with stage(log, "codex_attempt", attempt=attempt):
            raw = processes.codex(bundle, correction, attempt)
        response = None
        published = None
        scoring_analyses = []
        try:
            response = json.loads(raw)
            definitions = candidates(response, bundle, scoring_analyses=scoring_analyses)
            published = materialize_response(response, bundle, config.max_published_bytes)
        except (ValueError, TypeError, KeyError, RecursionError) as error:
            validation = {"valid": False, "errors": [str(error)[:2000]]}
        except Exception as error:
            # jsonschema validation is a repairable output error. Unexpected
            # process/database failures must propagate and retain checkpoints.
            from jsonschema import ValidationError
            if not isinstance(error, ValidationError):
                raise
            validation = {"valid": False, "errors": [error.message[:2000]]}
        else:
            with stage(log, "backend_validation", attempt=attempt, proposals=len(definitions)):
                checked = processes.contract(store.tenant, definitions)
            if digest(checked["model"]) != digest(initial_contract["model"]) or checked["aggregate_policy"] != initial_contract["aggregate_policy"]:
                raise ValueError("tenant model or aggregate policy changed during review; rerun with fresh evidence")
            results = checked["validations"]
            if len(results) != len(definitions):
                raise ValueError("backend returned an incomplete validation response")
            validation = {"valid": all(result["valid"] for result in results), "results": results,
                          "model_hash": digest(checked["model"]), "model_revision": checked["model"].get("RevisionID")}
            validation["scoring_analysis"] = scoring_analyses
            validation["observations_verified"] = len(response["observations"])
            for result, scoring_analysis in zip(results, scoring_analyses, strict=True):
                result["scoring_analysis"] = scoring_analysis
        validation["usage"] = getattr(processes, "last_usage", {})
        warning_count = len({warning for result in validation.get("results", []) for warning in (result.get("warnings") or [])})
        validation["warning_count"] = warning_count
        saved = response if response is not None else {"unparseable_response": raw}
        attempt_directory = processes.root / f"attempt-{attempt}"
        attempt_directory.mkdir(exist_ok=True, mode=0o700)
        (attempt_directory / "validation.json").write_text(canonical(validation), encoding="utf-8")
        store.attempt(attempt, saved, validation)
        log.emit("validation.verdict", attempt=attempt, valid=validation["valid"],
                 invalid_proposals=sum(not r["valid"] for r in validation.get("results", [])),
                 output_error_count=len(validation.get("errors", [])), warning_count=warning_count, usage=validation["usage"])
        if validation["valid"]:
            (processes.root / "response.json").write_text(json.dumps(published, indent=2, ensure_ascii=False), encoding="utf-8")
            (processes.root / "published-response.schema.json").write_text(canonical(PUBLISHED_RESPONSE_SCHEMA), encoding="utf-8")
            (processes.root / "observations.json").write_text(json.dumps(published["observations"], indent=2, ensure_ascii=False), encoding="utf-8")
            (processes.root / "scoring_analysis.json").write_text(json.dumps(scoring_analyses, indent=2, ensure_ascii=False), encoding="utf-8")
            with stage(log, "persistence"):
                stored = store.finish(published, validation["results"])
            result = {"status": "completed", "run_id": store.run_id, "response_schema_version": 4,
                      "observations_returned": len(response["observations"]), "proposals_returned": len(response["proposals"]),
                      "attempts": attempt, "validation_warning_count": warning_count, **(stored or {})}
            log.emit("observation_details.attached", observations=len(published["observations"]),
                     evidence_records=sum(len(row["evidence"]) for row in published["observations"]),
                     published_bytes=len(canonical(published).encode()))
            with stage(log, "report_export"):
                result = export_review(processes.root, store.tenant, store.run_id, bundle, published, validation, result)
            write_json(processes.root / "result.json", result)
            log.emit("review.completed", **result)
            return result
        correction = {"previous_response": saved, "backend_validation": validation, "attempt": attempt}
        log.emit("correction.queued", attempt=attempt, attempts_remaining=config.max_attempts-attempt)
    raise ValidationExhausted("Codex proposals still invalid after configured correction attempts")
