"""Resolve response citations and quoted facts against the exported tenant bundle."""
import re
import json
from copy import deepcopy
from decimal import Decimal


def transaction_coverage(decisions, ingestions, allowed_fields):
    """Describe exported samples, not schema fields or unique transaction totals."""
    result = {}
    for source, rows in (("decision", decisions), ("ingestion", ingestions)):
        for row in rows:
            object_type = row["object_type"]
            counts = result.setdefault(object_type, {
                "object_type": object_type, "decision_samples": 0, "ingestion_samples": 0,
                "decision_samples_with_fields": 0, "ingestion_samples_with_fields": 0,
                "fields_available": set(), "fields_allowed": sorted(allowed_fields.get(object_type, [])),
            })
            fields = row.get("fields", {})
            counts[source + "_samples"] += 1
            counts[source + "_samples_with_fields"] += bool(fields)
            counts["fields_available"].update(fields)
    return [counts | {"fields_available": sorted(counts["fields_available"])}
            for _, counts in sorted(result.items())]


def evidence_index(bundle, annotate=False):
    result = {}
    sources = (
        ("decisions", "decision", "id"), ("ingestion_examples", "ingestion", "id"),
        ("investigator_reviews", "review", "id"), ("feedback", "feedback", "id"),
        ("active_scenarios", "scenario", "id"), ("active_rules", "rule", "id"),
        ("historical_iterations", "historical_iteration", "id"),
        ("historical_rules", "historical_rule", "id"), ("prior_proposals", "proposal", "id"),
    )
    for collection, prefix, key in sources:
        for row in bundle.get(collection, []):
            identifier = row.get("evidence_id", f"{prefix}:{row[key]}")
            if annotate:
                row["evidence_id"] = identifier
            result[identifier] = row
    for row in bundle.get("statistics", {}).get("groups", []):
        result[row["evidence_id"]] = row
    for row in bundle.get("statistics", {}).get("requested_window", {}).get("groups", []):
        result[row["evidence_id"]] = row
    for row in bundle.get("feedback_proposals", []):
        identifier = f"proposal:{row['proposal_id']}:revision:{row['revision']}"
        if annotate:
            row["evidence_id"] = identifier
        result[identifier] = row
    policy = bundle.get("scoring_policy")
    if policy:
        result["scoring_policy:" + policy["policy_id"]] = policy
    return result


def require_text(value, name):
    if not isinstance(value, str) or not value.strip():
        raise ValueError(f"{name} requires a nonempty explanation")


def require_citations(ids, index, name):
    if not ids or len(ids) > 100 or len(set(ids)) != len(ids) or not set(ids) <= index.keys():
        raise ValueError(f"{name} references missing evidence or has empty/duplicate citations")


def field_value(row, path):
    if not isinstance(path, str) or not path or len(path) > 256:
        raise ValueError("invalid evidence field_path")
    value = row
    for component in path.split("."):
        if isinstance(value, dict) and component in value:
            value = value[component]
        elif isinstance(value, list) and component.isdecimal() and int(component) < len(value):
            value = value[int(component)]
        else:
            raise ValueError(f"evidence field_path {path!r} is unavailable")
    return value


def same_fact(value, expected):
    # JSON has one number type: 9000 and 9000.0 quote the same numeric fact,
    # whereas true and "9000" do not. Decimal avoids rounding large integers.
    if isinstance(value, Decimal):
        if type(expected) not in (int, float):
            return False
        other = Decimal(str(expected))
        return value.is_finite() and other.is_finite() and value == other
    if type(value) is not type(expected):
        return False
    if isinstance(value, dict):
        return value.keys() == expected.keys() and all(same_fact(item, expected[key]) for key, item in value.items())
    if isinstance(value, list):
        return len(value) == len(expected) and all(same_fact(left, right) for left, right in zip(value, expected))
    return value == expected


def validate_observations(observations, bundle):
    if len(observations) > 20:
        raise ValueError("at most 20 structured observations per run")
    index = evidence_index(bundle)
    identifiers = set()
    for observation in observations:
        identifier = observation["observation_id"]
        require_text(identifier, "observation_id")
        if not re.fullmatch(r'[A-Za-z0-9][A-Za-z0-9_.-]{0,127}',identifier): raise ValueError('observation_id must be a URL-safe slug of 1..128 ASCII characters')
        if identifier in identifiers:
            raise ValueError("duplicate observation_id")
        identifiers.add(identifier)
        for name in ("title", "details", "analysis", "why_suspicious", "recommended_action"):
            require_text(observation[name], "observation " + name)
        if not 1 <= len(observation["evidence"]) <= 100 or len(observation["relevant_entities"]) > 50 or len(observation["facts"]) > 50:
            raise ValueError("observation evidence/entity/fact budget exceeded or missing evidence")
        citations = [item["evidence_id"] for item in observation["evidence"]]
        require_citations(citations, index, "observation")
        for item in observation["evidence"]:
            require_text(item["explanation"], "observation evidence explanation")
        for entity in observation["relevant_entities"]:
            require_text(entity["entity_type"], "entity_type")
            require_text(entity["id"], "entity id")
            if len(entity['entity_type'].encode('utf-8'))>100 or len(entity['id'].encode('utf-8'))>512: raise ValueError('entity index field exceeds budget')
            require_citations(entity["evidence_ids"], index, "entity")
            if not set(entity["evidence_ids"]) <= set(citations):
                raise ValueError("entity citations must appear in the observation evidence")
            for source in entity["evidence_ids"]:
                value = field_value(index[source], entity["source_field"])
                if isinstance(value, (dict, list, bool)) or value is None or str(value) != entity["id"]:
                    raise ValueError("entity id does not match its cited source field")
        for fact in observation["facts"]:
            if fact["evidence_id"] not in citations:
                raise ValueError("fact must cite the observation's evidence")
            if len(fact["value_json"]) > 4096:
                raise ValueError("fact value_json exceeds budget")
            value = json.loads(fact["value_json"], parse_int=Decimal, parse_float=Decimal,
                               parse_constant=lambda _: (_ for _ in ()).throw(ValueError("non-finite fact value")))
            expected = field_value(index[fact["evidence_id"]], fact["field_path"])
            if not same_fact(value, expected):
                raise ValueError("observation fact does not match the exported evidence")
        if observation["category"] == "suspicious_pattern":
            if not observation["facts"] or not observation["alternative_explanations"]:
                raise ValueError("suspicious observations require verified facts and alternative explanations")
            if not any(key.startswith(("decision:", "ingestion:", "statistic:", "review:")) for key in citations):
                raise ValueError("suspicious observations require activity evidence")
            if (bundle.get("decisions") or bundle.get("ingestion_examples")) and not any(key.startswith(("decision:", "ingestion:")) for key in citations):
                raise ValueError("suspicious observations must cite representative exported transaction or decision records")
    return identifiers


def materialize_response(response, bundle, max_bytes):
    """Attach authoritative exported records after model/schema validation.

    Payloads are never reconstructed by the LLM or fetched from mutable current
    tenant records. Source fields have already passed the export allowlist.
    """
    result = deepcopy(response)
    size = lambda value: len(json.dumps(value, separators=(",", ":"), ensure_ascii=False, allow_nan=False).encode())
    published_bytes = size(result)
    if published_bytes > max_bytes:
        raise ValueError("published observation details exceed max_published_bytes; select fewer representative evidence records")
    index = evidence_index(bundle)
    executions = {}
    for row in bundle.get("rule_executions", []):
        exported = {key: deepcopy(row[key]) for key in ("id", "decision_id", "rule_id", "rule_name", "outcome", "score_modifier", "skip_reason") if key in row}
        executions.setdefault(row["decision_id"], []).append(exported)
    iterations = {row["id"]: row for row in bundle.get("historical_iterations", [])}
    for row in bundle.get("active_scenarios", []):
        if row.get("live_iteration_id"):
            iterations.setdefault(row["live_iteration_id"], row)
    for observation in result["observations"]:
        for item in observation["evidence"]:
            identifier = item["evidence_id"]
            row = index[identifier]
            kind = identifier.split(":", 1)[0]
            if kind == "decision":
                iteration = iterations.get(row.get("scenario_iteration_id"), {})
                item["record"] = {
                    "source_type": "decision", "decision_id": row["id"],
                    "transaction_id": row.get("object_id"), "object_type": row.get("object_type"),
                    "request_body": {"object_id": row.get("object_id"), "object_type": row.get("object_type"),
                                     "fields": deepcopy(row.get("fields", {})), "model_revision": row.get("model_revision")},
                    "request_body_scope": "Stored normalized evaluation input, projected to the exported field allowlist; not the original raw HTTP body.",
                    "request_body_available": row.get("request_body_available", "fields" in row),
                    "payload_omitted": row.get("payload_omitted", False),
                    "evaluation": {"outcome": row.get("outcome"), "score": row.get("score"), "evaluated_at": row.get("created_at"),
                                   "scenario_id": row.get("scenario_id"), "scenario_iteration_id": row.get("scenario_iteration_id"),
                                   "score_thresholds": {key: iteration.get(key) for key in ("score_review_threshold", "score_block_and_review_threshold", "score_decline_threshold")},
                                   "rule_executions": deepcopy(executions.get(row["id"], [])),
                                   "rule_results_scope": "Only rule execution results included in this evidence export are shown.",
                                   "evaluation_values_included": False},
                }
            elif kind == "ingestion":
                item["record"] = {
                    "source_type": "ingestion", "ingestion_id": row["id"],
                    "transaction_id": row.get("object_id"), "object_type": row.get("object_type"),
                    "request_body": deepcopy(row.get("fields", {})),
                    "request_body_scope": "Normalized ingestion audit fields projected to the export allowlist; PATCH payloads may be partial.",
                    "mode": row.get("mode"), "model_revision": row.get("revision_id"),
                    "ingested_at": row.get("created_at"), "payload_omitted": row.get("payload_omitted", False),
                    "evaluation": None,
                }
            else:
                item["record"] = {"source_type": kind, "details": deepcopy(row)}
            published_bytes += len(b',"record":') + size(item["record"])
            if published_bytes > max_bytes:
                raise ValueError("published observation details exceed max_published_bytes; select fewer representative evidence records")
    if size(result) > max_bytes:
        raise ValueError("published observation details exceed max_published_bytes; select fewer representative evidence records")
    return result
