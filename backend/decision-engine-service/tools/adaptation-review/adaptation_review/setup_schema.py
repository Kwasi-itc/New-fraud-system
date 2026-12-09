"""Tenant setup response contracts, decoding, local checks and the conversion
of a response into the two validation contracts and the stored content.

Model-facing schemas (docs/AI_ASSIST_TENANT_SETUP.md):

- ``tenant_setup_v2`` (full response): expressions are strings in the compact
  form of expression_text.py, in ``expression`` / ``formula`` /
  ``trigger_formula``.
- ``tenant_setup_correction_v2``: replacements for failing items only, keyed
  by item_id, plus optional header fixes and withdrawals.
- ``tenant_setup_v1`` is still accepted (``expression_json`` / ``formula_json``
  / ``trigger_formula_json`` canonical AST JSON strings), for replay files and
  stored attempts.

Every response is normalised to the internal (v2-keyed) form. Stored proposal
content keeps the format the Go service and the frontend read: canonical AST
JSON strings in ``expression_json`` / ``formula_json`` /
``trigger_formula_json`` (stored ``schema_version`` stays 1), plus the
optional model-written ``*_text`` and ``dropped_items``.

Nothing here decides whether a proposal is effective: the checks establish
shape, internal consistency and (through the Go contracts) syntax and type
correctness only.
"""
from __future__ import annotations

from copy import deepcopy
import json
import re

from .expression_text import ExpressionError, parse_expression
from .model_items import ast_json, decode_json, dropped_item, error, expression_error, schema_messages
from .schema import canonical, digest

SCHEMA_NAME = "tenant_setup_v2"
SCHEMA_VERSION = 2
CORRECTION_SCHEMA_NAME = "tenant_setup_correction_v2"
V1_SCHEMA_NAME = "tenant_setup_v1"
STORED_CONTENT_VERSION = 1
# Hard outer bounds, shared with the Go service (MaxSetup* in setup.go).
MAX_DEFINITIONS = 10
MAX_FEATURES = 30
MAX_RULES = 25
# Per-response caps the model is asked for (setup_instructions.txt) and that
# are enforced: items beyond a cap are dropped, in response order. REDUCED
# applies after a full response was truncated at the output-token limit.
DEFAULT_CAPS = {"definitions": 4, "features": 12, "rules": 8}
REDUCED_CAPS = {"definitions": 2, "features": 6, "rules": 4}
MAX_TEXT = 4000
ITEM_ID = re.compile(r"^[a-z0-9_-]{1,64}$")
assert all(DEFAULT_CAPS[k] <= m for k, m in (("definitions", MAX_DEFINITIONS), ("features", MAX_FEATURES), ("rules", MAX_RULES)))


def obj(properties):
    return {"type": "object", "properties": properties, "required": list(properties), "additionalProperties": False}


def nullable(schema):
    return {"anyOf": [schema, {"type": "null"}]}


TEXT = {"type": "string"}
TEXTS = {"type": "array", "items": TEXT}
OPTIONAL_TEXT = {"type": ["string", "null"]}
OPTIONAL_INT = {"type": ["integer", "null"], "minimum": 1, "maximum": 100000}
INTEGER = {"type": "integer", "minimum": -2147483648, "maximum": 2147483647}

DEFINITION = obj({
    "item_id": TEXT,
    "kind": {"type": "string", "enum": ["profile", "seen_value_set"]},
    "name": TEXT, "table_name": TEXT, "entity_field": TEXT,
    "time_field": OPTIONAL_TEXT, "value_field": TEXT,
    "partition_field": OPTIONAL_TEXT, "segment_field": OPTIONAL_TEXT,
    "value_window_days": OPTIONAL_INT, "min_samples": OPTIONAL_INT,
    "cardinality_cap": OPTIONAL_INT, "retention_days": OPTIONAL_INT,
    "reason": TEXT, "fraud_pattern": TEXT,
})

# Expression keys per version: (feature, rule, scenario trigger).
EXPRESSION_KEYS = {1: ("expression_json", "formula_json", "trigger_formula_json"),
                   2: ("expression", "formula", "trigger_formula")}


def _schemas(version):
    feature_key, rule_key, trigger_key = EXPRESSION_KEYS[version]
    feature = obj({
        "item_id": TEXT, "name": TEXT,
        "kind": {"type": "string", "enum": ["numeric", "boolean", "categorical"]},
        feature_key: TEXT, "categories": TEXTS,
        "impute": {"type": "number"}, "missing_indicator": {"type": "boolean"},
        "reason": TEXT,
    })
    feature_set_header = {"item_id": TEXT, "name": TEXT, "object_type": TEXT, "description": TEXT, "reason": TEXT}
    rule = obj({
        "item_id": TEXT, "name": TEXT, "description": TEXT, rule_key: TEXT,
        "score_modifier": INTEGER, "reason": TEXT, "fraud_pattern": TEXT,
    })
    scenario_header = {
        "item_id": TEXT, "title": TEXT, "object_type": TEXT, "description": TEXT, trigger_key: TEXT,
        "score_review_threshold": INTEGER, "score_block_and_review_threshold": INTEGER,
        "score_decline_threshold": INTEGER, "threshold_reason": TEXT,
    }
    return {"feature": feature, "rule": rule, "definition": DEFINITION,
            "feature_set_header": obj(feature_set_header), "scenario_header": obj(scenario_header),
            "feature_set": obj({**feature_set_header, "features": {"type": "array", "items": feature}}),
            "scenario": obj({**scenario_header, "rules": {"type": "array", "items": rule}})}


V1 = _schemas(1)
V2 = _schemas(2)


def response_schema(version):
    parts = V1 if version == 1 else V2
    return obj({
        "schema_version": {"type": "integer", "enum": [version]},
        "summary": TEXT, "limitations": TEXTS,
        "definitions": {"type": "array", "items": DEFINITION},
        "feature_set": nullable(parts["feature_set"]),
        "scenario": nullable(parts["scenario"]),
    })


SETUP_RESPONSE_SCHEMA = response_schema(2)
SETUP_RESPONSE_SCHEMA_V1 = response_schema(1)
# Correction: replacements for the requested item_ids only. Headers are
# replaced without their item lists. Strict-mode compatible: closed objects,
# every property required, 9 union-typed properties (Bedrock allows 16).
CORRECTION_SCHEMA = obj({
    "schema_version": {"type": "integer", "enum": [SCHEMA_VERSION]},
    "definitions": {"type": "array", "items": DEFINITION},
    "features": {"type": "array", "items": V2["feature"]},
    "rules": {"type": "array", "items": V2["rule"]},
    "feature_set": nullable(V2["feature_set_header"]),
    "scenario": nullable(V2["scenario_header"]),
    "withdraw_item_ids": TEXTS,
})
_TOP = obj({"schema_version": {"type": "integer"}, "summary": TEXT, "limitations": TEXTS,
            "definitions": {"type": "array", "items": {"type": "object"}},
            "feature_set": {"type": ["object", "null"]}, "scenario": {"type": ["object", "null"]}})
_CORRECTION_TOP = obj({"schema_version": {"type": "integer", "enum": [SCHEMA_VERSION]},
                       **{key: {"type": "array", "items": {"type": "object"}} for key in ("definitions", "features", "rules")},
                       "feature_set": {"type": ["object", "null"]}, "scenario": {"type": ["object", "null"]},
                       "withdraw_item_ids": TEXTS})


_schema_messages = schema_messages
_json = decode_json


# --- Normalised (internal) form -----------------------------------------------------------------
#
# {"schema_version": 1|2, "summary", "limitations", "definitions": [...],
#  "feature_set": {header..., "features": [...]} | None,
#  "scenario": {header..., "rules": [...]} | None}
# with v2 expression keys. Items may be malformed (schema errors are found by
# validation, per item); item_ids are unique and well-formed after
# normalise() (see assign_item_ids).


def decode_full(raw):
    """(internal response, response-level errors, notes). The response is
    None when it cannot be used at all."""
    value, failure = _json(raw, "response")
    if failure:
        return None, [failure], []
    if not isinstance(value, dict):
        return None, [error("response", "schema", "response must be a JSON object")], []
    version = value.get("schema_version")
    if version not in (1, 2):
        return None, [error("response", "schema", f"schema_version must be {SCHEMA_VERSION} (or 1 for the legacy AST JSON form)")], []
    problems = _schema_messages(_TOP, value)
    if problems:
        return None, [error("response", "schema", message) for message in problems], []
    response, notes = normalise(value, version)
    return response, [], notes


def normalise(value, version):
    """Internal v2-keyed copy of a schema-version-1/2 response; renames
    invalid or duplicate item_ids deterministically (recorded in notes)."""
    response = deepcopy(value)
    if version == 1:
        old, new = EXPRESSION_KEYS[1], EXPRESSION_KEYS[2]
        for feature in (response.get("feature_set") or {}).get("features", []) or []:
            if isinstance(feature, dict) and old[0] in feature:
                feature[new[0]] = feature.pop(old[0])
        scenario = response.get("scenario")
        if isinstance(scenario, dict):
            if old[2] in scenario:
                scenario[new[2]] = scenario.pop(old[2])
            for rule in scenario.get("rules", []) or []:
                if isinstance(rule, dict) and old[1] in rule:
                    rule[new[1]] = rule.pop(old[1])
    response["schema_version"] = version
    notes = []
    for section, list_key in (("feature_set", "features"), ("scenario", "rules")):
        parent = response.get(section)
        if not isinstance(parent, dict):
            continue
        entries = parent.get(list_key)
        if not isinstance(entries, list):
            notes.append(f"{section}.{list_key} was not an array and was treated as empty")
            entries = []
        kept = [entry for entry in entries if isinstance(entry, dict)]
        if len(kept) != len(entries):
            notes.append(f"{len(entries) - len(kept)} non-object entries of {section}.{list_key} were ignored")
        parent[list_key] = kept
    return response, notes + assign_item_ids(response)


def assign_item_ids(response, taken=()):
    """Item ids are review keys only. A missing, malformed or duplicate id is
    replaced by ``<section>-<n>``; the headers are always "feature_set" and
    "scenario". Returns notes describing each rename."""
    notes, seen = [], set(taken)
    feature_set, scenario = response.get("feature_set"), response.get("scenario")
    if isinstance(feature_set, dict) and feature_set.get("item_id") != "feature_set":
        notes.append(f"feature set item_id {feature_set.get('item_id')!r} replaced by 'feature_set'")
        feature_set["item_id"] = "feature_set"
    if isinstance(scenario, dict) and scenario.get("item_id") != "scenario":
        notes.append(f"scenario item_id {scenario.get('item_id')!r} replaced by 'scenario'")
        scenario["item_id"] = "scenario"
    seen |= {"feature_set", "scenario"}
    groups = [("definition", response.get("definitions") or [])]
    if isinstance(feature_set, dict):
        groups.append(("feature", feature_set.get("features") or []))
    if isinstance(scenario, dict):
        groups.append(("rule", scenario.get("rules") or []))
    for section, payloads in groups:
        for index, payload in enumerate(payloads):
            if not isinstance(payload, dict):
                continue
            current = payload.get("item_id")
            if isinstance(current, str) and ITEM_ID.match(current) and current not in seen:
                seen.add(current)
                continue
            number = index + 1
            while f"{section}-{number}" in seen:
                number += 1
            payload["item_id"] = f"{section}-{number}"
            seen.add(payload["item_id"])
            notes.append(f"{section} item_id {current!r} replaced by {payload['item_id']!r} (item_ids must be unique and match ^[a-z0-9_-]{{1,64}}$)")
    return notes


def apply_caps(response, caps):
    """Drop items beyond the caps, in response order. Returns dropped entries."""
    dropped = []
    plan = [("definitions", "definition", response, "definitions")]
    if isinstance(response.get("feature_set"), dict):
        plan.append(("features", "feature", response["feature_set"], "features"))
    if isinstance(response.get("scenario"), dict):
        plan.append(("rules", "rule", response["scenario"], "rules"))
    for cap_key, section, parent, list_key in plan:
        payloads = parent.get(list_key)
        if isinstance(payloads, list) and len(payloads) > caps[cap_key]:
            for payload in payloads[caps[cap_key]:]:
                dropped.append(dropped_item(payload.get("item_id") if isinstance(payload, dict) else None, section,
                                            [f"exceeds the cap of {caps[cap_key]} {cap_key} per suggestion"], "cap"))
            parent[list_key] = payloads[:caps[cap_key]]
    return dropped


def items(response):
    """(item_id, section, payload) for every item, in display order. Payloads
    may be malformed; non-object entries are skipped."""
    out = [(d["item_id"], "definition", d) for d in response.get("definitions") or [] if isinstance(d, dict)]
    feature_set = response.get("feature_set")
    if isinstance(feature_set, dict):
        out.append((feature_set["item_id"], "feature_set", feature_set))
        out += [(f["item_id"], "feature", f) for f in feature_set.get("features") or [] if isinstance(f, dict)]
    scenario = response.get("scenario")
    if isinstance(scenario, dict):
        out.append((scenario["item_id"], "scenario", scenario))
        out += [(r["item_id"], "rule", r) for r in scenario.get("rules") or [] if isinstance(r, dict)]
    return out


def header(payload, section):
    """A feature set or scenario without its item list."""
    if section == "feature_set":
        return {k: v for k, v in payload.items() if k != "features"}
    if section == "scenario":
        return {k: v for k, v in payload.items() if k != "rules"}
    return payload


def item_schema(section):
    return {"definition": DEFINITION, "feature": V2["feature"], "rule": V2["rule"],
            "feature_set": V2["feature_set_header"], "scenario": V2["scenario_header"]}[section]


def schema_errors(response):
    """Per-item JSON Schema findings: {item_id: [error]} (item lists are
    arrays of objects after normalise)."""
    found = {}
    for item_id, section, payload in items(response):
        messages = _schema_messages(item_schema(section), header(payload, section))
        if messages:
            found[item_id] = [error(item_id, "schema", message) for message in messages]
    return found


def local_errors(response, bundle, policy, skip=frozenset()):
    """Checks that need no tenant service, on items not in ``skip`` (items
    with schema errors). Returns (errors, parsed): parsed maps item_id to the
    canonical AST of each parseable expression."""
    errors, parsed = [], {}
    tables = bundle.get("data_model", {}).get("object_types", {})
    for item_id, section, payload in items(response):
        if item_id in skip:
            continue
        for key in ("reason", "fraud_pattern", "threshold_reason", "description"):
            if key in payload and len(payload[key]) > MAX_TEXT:
                errors.append(error(item_id, "text_too_long", f"{key} exceeds {MAX_TEXT} characters"))
        if not (payload.get("reason") or payload.get("threshold_reason") or "").strip():
            errors.append(error(item_id, "missing_reason", "every item needs a plain-language reason"))
        if section in ("feature_set", "scenario") and payload["object_type"] not in tables:
            errors.append(error(item_id, "unknown_object_type", f"object type {payload['object_type']!r} is not an active object type of the data model"))
        if section == "feature_set" and not payload.get("features"):
            errors.append(error(item_id, "feature_count", "a feature set needs at least one feature"))
        if section == "scenario" and not payload.get("rules"):
            errors.append(error(item_id, "rule_count", "a scenario needs at least one rule"))
        key = {"feature": "expression", "rule": "formula", "scenario": "trigger_formula"}.get(section)
        if key is None:
            continue
        try:
            value = parse_expression(payload[key])
        except ExpressionError as failure:
            errors.append(expression_error(item_id, key, failure))
            value = None
        if value is not None:
            if section != "scenario" and not value.get("function"):
                errors.append(error(item_id, "constant_expression", f"{key} must be a function call, not a constant"))
            parsed[item_id] = value
        if section == "rule" and payload["score_modifier"] < policy["minimum_positive_rule_score"]:
            errors.append(error(item_id, "score_below_minimum",
                                f"score_modifier must be at least {policy['minimum_positive_rule_score']} (scoring policy {policy['policy_id']}); starter rules add risk only"))
        if section == "scenario":
            review, block, decline = (payload[k] for k in ("score_review_threshold", "score_block_and_review_threshold", "score_decline_threshold"))
            if not review < block < decline:
                errors.append(error(item_id, "threshold_order", "thresholds must be strictly increasing: review < block_and_review < decline"))
            if review < policy["minimum_review_threshold"]:
                errors.append(error(item_id, "threshold_below_minimum", f"score_review_threshold must be at least {policy['minimum_review_threshold']}"))
    return errors, parsed


def _optional(value):
    return value if value is not None else ""


def definition_payload(definition):
    """Ingestion definition-contract request item (nulls omitted)."""
    out = {"kind": definition["kind"], "name": definition["name"], "table_name": definition["table_name"],
           "entity_field": definition["entity_field"], "value_field": definition["value_field"],
           "time_field": _optional(definition["time_field"]), "partition_field": _optional(definition["partition_field"]),
           "segment_field": _optional(definition["segment_field"])}
    for key in ("value_window_days", "min_samples", "cardinality_cap", "retention_days"):
        if definition[key] is not None:
            out[key] = definition[key]
    return out


def existing_definitions(bundle):
    """Existing definitions in the decision contract's overlay format."""
    out = []
    for row in bundle.get("existing", {}).get("statistical_definitions", []):
        out.append({"kind": row["kind"], "name": row["name"], "status": row.get("status") or "",
                    "table_name": row.get("table_name") or "", "entity_field": row.get("entity_field") or "",
                    "value_field": row.get("value_field") or "", "value_type": row.get("value_type") or "",
                    "partition_field": row.get("partition_field") or "", "segment_field": row.get("segment_field") or ""})
    return out


def proposed_definition(definition, value_type):
    """A proposed definition ingestion accepted, in the overlay format."""
    return {"kind": definition["kind"], "name": definition["name"], "status": "",
            "table_name": definition["table_name"], "entity_field": definition["entity_field"],
            "value_field": definition["value_field"], "value_type": value_type or "",
            "partition_field": _optional(definition["partition_field"]),
            "segment_field": _optional(definition["segment_field"])}


def feature_contract(feature, expression):
    """The decision engine's anomaly.Feature shape."""
    out = {"name": feature["name"], "kind": feature["kind"], "expression": expression,
           "null_policy": {"impute": feature["impute"], "missing_indicator": feature["missing_indicator"]}}
    if feature["categories"]:
        out["categories"] = feature["categories"]
    return out


def stored_content(response, parsed):
    """Content in the stored (version-1 key) format for a fully validated
    internal response. Model-written compact text is kept as ``*_text``."""
    def expression(payload, key, stored_key, item_id):
        source = payload[key]
        out = {stored_key: ast_json(parsed[item_id])}
        if isinstance(source, str) and not source.lstrip().startswith("{"):
            out[stored_key.replace("_json", "_text")] = source
        return out

    content = {"schema_version": STORED_CONTENT_VERSION, "response_schema_version": response["schema_version"],
               "summary": response["summary"], "limitations": list(response["limitations"]),
               "definitions": [dict(d) for d in response["definitions"]], "feature_set": None, "scenario": None}
    feature_set = response.get("feature_set")
    if feature_set:
        features = []
        for f in feature_set["features"]:
            stored = {"item_id": f["item_id"], "name": f["name"], "kind": f["kind"],
                      **expression(f, "expression", "expression_json", f["item_id"]),
                      "categories": f["categories"], "impute": f["impute"], "missing_indicator": f["missing_indicator"],
                      "reason": f["reason"]}
            features.append(stored)
        content["feature_set"] = {**header(feature_set, "feature_set"), "features": features}
    scenario = response.get("scenario")
    if scenario:
        head = {k: v for k, v in header(scenario, "scenario").items() if k != "trigger_formula"}
        trigger = expression(scenario, "trigger_formula", "trigger_formula_json", scenario["item_id"])
        rules = [{"item_id": r["item_id"], "name": r["name"], "description": r["description"],
                  **expression(r, "formula", "formula_json", r["item_id"]),
                  "score_modifier": r["score_modifier"], "reason": r["reason"], "fraud_pattern": r["fraud_pattern"]}
                 for r in scenario["rules"]]
        ordered = {}
        for key, value in head.items():
            ordered[key] = value
            if key == "description":
                ordered.update(trigger)
        content["scenario"] = {**ordered, "rules": rules}
    return content


def setup_fingerprint(content):
    """Exact-configuration identity of a setup suggestion (explanations excluded)."""
    definitions = [{k: v for k, v in d.items() if k not in ("item_id", "reason", "fraud_pattern")} for d in content["definitions"]]
    feature_set = content["feature_set"]
    scenario = content["scenario"]
    return digest({"kind": "tenant_setup", "definitions": definitions,
                   "feature_set": None if not feature_set else {"name": feature_set["name"], "object_type": feature_set["object_type"],
                       "features": [{"name": f["name"], "kind": f["kind"], "expression": json.loads(f["expression_json"]),
                                     "categories": f["categories"], "impute": f["impute"], "missing_indicator": f["missing_indicator"]}
                                    for f in feature_set["features"]]},
                   "scenario": None if not scenario else {"object_type": scenario["object_type"],
                       "trigger": json.loads(scenario["trigger_formula_json"]),
                       "thresholds": [scenario[k] for k in ("score_review_threshold", "score_block_and_review_threshold", "score_decline_threshold")],
                       "rules": [{"formula": json.loads(r["formula_json"]), "score_modifier": r["score_modifier"]} for r in scenario["rules"]]}})


# --- Corrections ----------------------------------------------------------------------------------


def decode_correction(raw):
    """(correction value, response-level errors)."""
    value, failure = _json(raw, "correction")
    if failure:
        return None, [failure]
    if not isinstance(value, dict):
        return None, [error("response", "schema", "correction must be a JSON object")]
    problems = _schema_messages(_CORRECTION_TOP, value)
    if problems:
        return None, [error("response", "schema", message) for message in problems]
    return value, []


def merge_correction(response, correction, replaceable):
    """Replace items by item_id in place (deterministic; response order is
    kept). Only ids in ``replaceable`` ({item_id: section}) are applied.
    Returns (merged response, withdrawn [(item_id, section)], notes)."""
    merged = deepcopy(response)
    notes, applied = [], set()
    by_id = {item_id: (section, payload) for item_id, section, payload in items(merged)}

    def accept(candidate, section):
        item_id = candidate.get("item_id") if isinstance(candidate, dict) else None
        if not isinstance(item_id, str) or replaceable.get(item_id) != section:
            notes.append(f"ignored a {section} replacement for {item_id!r}: it was not requested")
            return None
        if item_id in applied:
            notes.append(f"ignored a second replacement for {item_id!r}")
            return None
        applied.add(item_id)
        return item_id

    for item in correction.get("definitions", []):
        item_id = accept(item, "definition")
        if item_id:
            merged["definitions"][merged["definitions"].index(by_id[item_id][1])] = item
    for key, section, parent_key, list_key in (("features", "feature", "feature_set", "features"), ("rules", "rule", "scenario", "rules")):
        for item in correction.get(key, []):
            item_id = accept(item, section)
            if item_id:
                payloads = merged[parent_key][list_key]
                payloads[payloads.index(by_id[item_id][1])] = item
    for section in ("feature_set", "scenario"):
        replacement = correction.get(section)
        if replacement is None:
            continue
        if not isinstance(replacement, dict) or replaceable.get(section) != section:
            notes.append(f"ignored a {section} header replacement: it was not requested")
            continue
        list_key = "features" if section == "feature_set" else "rules"
        merged[section] = {**{k: v for k, v in replacement.items() if k != list_key}, "item_id": section,
                           list_key: merged[section][list_key]}
    withdrawn = []
    for item_id in dict.fromkeys(correction.get("withdraw_item_ids", [])):
        section = replaceable.get(item_id)
        if section is None:
            notes.append(f"ignored withdrawal of {item_id!r}: it was not requested")
            continue
        withdrawn.append((item_id, section))
    return merged, withdrawn, notes


def remove_items(response, removed):
    """Copy of ``response`` without the item_ids in ``removed`` (headers take
    their item lists with them; empty sections become null)."""
    out = deepcopy(response)
    out["definitions"] = [d for d in out["definitions"] if not (isinstance(d, dict) and d.get("item_id") in removed)]
    for section, list_key in (("feature_set", "features"), ("scenario", "rules")):
        parent = out.get(section)
        if not isinstance(parent, dict):
            continue
        if section in removed:
            out[section] = None
            continue
        parent[list_key] = [p for p in parent.get(list_key) or [] if not (isinstance(p, dict) and p.get("item_id") in removed)]
        if not parent[list_key]:
            out[section] = None
    return out


def counts(response):
    response = response or {}
    return {"definitions": len([d for d in response.get("definitions") or [] if isinstance(d, dict)]),
            "features": len(((response.get("feature_set") or {}).get("features")) or []),
            "rules": len(((response.get("scenario") or {}).get("rules")) or [])}


__all__ = ["SETUP_RESPONSE_SCHEMA", "CORRECTION_SCHEMA", "SCHEMA_NAME", "CORRECTION_SCHEMA_NAME", "local_errors", "items", "canonical"]
