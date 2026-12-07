"""Response schema and strict conversion to the existing Go AST contract."""
import hashlib
import json
from copy import deepcopy

from jsonschema import Draft202012Validator
from .evidence import evidence_index, validate_observations
from .scoring import validate_scoring


def obj(properties):
    return {"type": "object", "properties": properties, "required": list(properties), "additionalProperties": False}


TEXT = {"type": "string"}
TEXTS = {"type": "array", "items": TEXT}
INTEGER = {"type": "integer", "minimum": -2147483648, "maximum": 2147483647}
OUTCOME = {"type": "string", "enum": ["approve", "review", "block_and_review", "decline"]}
CALIBRATION = {"type": "string", "enum": ["provisional", "aligned_with_existing_scale", "unchanged_existing"]}
SCORE_JUSTIFICATION = obj({"rationale": TEXT, "evidence_ids": TEXTS, "reference_rule_ids": TEXTS,
                           "relative_weight_explanation": TEXT, "standalone_outcome": OUTCOME,
                           "calibration_status": CALIBRATION, "limitations": TEXTS})
RULE = obj({"name": TEXT, "description": TEXT, "stable_rule_id": TEXT, "formula_json": TEXT,
            "score_modifier": INTEGER, "score_justification": SCORE_JUSTIFICATION})
BOUNDARY_JUSTIFICATION = obj({"rationale": TEXT, "evidence_ids": TEXTS, "operational_effect": TEXT})
OUTCOME_EXAMPLE = obj({"matched_rule_indexes": {"type": "array", "items": INTEGER},
                       "total_score": INTEGER, "expected_outcome": OUTCOME, "explanation": TEXT})
DEFINITION = obj({
    "trigger_formula_json": TEXT,
    "score_review_threshold": INTEGER,
    "score_block_and_review_threshold": INTEGER,
    "score_decline_threshold": INTEGER,
    "rules": {"type": "array", "items": RULE},
    "outcome_justifications": obj({action: BOUNDARY_JUSTIFICATION for action in ("approve", "review", "block_and_review", "decline")}),
    "scoring_calibration": obj({"status": CALIBRATION, "reference_scenario_ids": TEXTS, "limitations": TEXTS}),
    "outcome_examples": {"type": "array", "items": OUTCOME_EXAMPLE},
})
PROPOSAL = obj({
    "kind": {"type": "string", "enum": ["new_scenario", "revise_scenario"]},
    "title": TEXT, "object_type": TEXT, "scenario_id": {"type": ["string", "null"]},
    "baseline_iteration_id": {"type": ["string", "null"]},
    "rationale": TEXT, "evidence_ids": TEXTS, "observation_ids": TEXTS, "prior_feedback_ids": TEXTS,
    "feedback_response": TEXT, "expected_impact": TEXT, "limitations": TEXTS,
    "validation_plan": TEXTS, "definition": DEFINITION,
})
OBSERVATION = obj({
    "observation_id": TEXT, "title": TEXT,
    "category": {"type": "string", "enum": ["suspicious_pattern", "coverage_gap", "configuration_issue", "data_quality", "insufficient_evidence"]},
    "details": TEXT, "analysis": TEXT, "why_suspicious": TEXT,
    "confidence": {"type": "string", "enum": ["low", "medium", "high"]},
    "relevant_entities": {"type": "array", "items": obj({"entity_type": TEXT, "id": TEXT, "source_field": TEXT, "evidence_ids": TEXTS})},
    "evidence": {"type": "array", "items": obj({"evidence_id": TEXT, "explanation": TEXT})},
    "facts": {"type": "array", "items": obj({"evidence_id": TEXT, "field_path": TEXT, "value_json": TEXT})},
    "alternative_explanations": TEXTS, "limitations": TEXTS, "recommended_action": TEXT,
})
RESPONSE_SCHEMA = obj({"schema_version": {"type": "integer", "enum": [4]}, "summary": TEXT, "limitations": TEXTS,
                       "revision_responses": {"type":"array", "items":obj({"feedback_id":TEXT,"explanation":TEXT,"proposal_index":{"type":["integer","null"],"minimum":0}})},
                       "proposals": {"type": "array", "items": PROPOSAL}, "observations": {"type": "array", "items": OBSERVATION}})

# Separate generation contracts; the published response remains schema version 4.
OBSERVATION_RESPONSE_SCHEMA = obj({key: deepcopy(RESPONSE_SCHEMA["properties"][key])
                                   for key in ("schema_version", "summary", "limitations", "observations")})
PROPOSAL_RESPONSE_SCHEMA = obj({
    **{key: deepcopy(RESPONSE_SCHEMA["properties"][key])
       for key in ("schema_version", "summary", "limitations", "revision_responses", "proposals")},
    "observation_actions": {"type": "array", "items": obj({"observation_id": TEXT, "recommended_action": TEXT})},
})

# The model only supplies references and explanations. The worker attaches the
# actual record snapshots; flexible tenant fields are never model-authored.
PUBLISHED_RESPONSE_SCHEMA = deepcopy(RESPONSE_SCHEMA)
_published_evidence = PUBLISHED_RESPONSE_SCHEMA["properties"]["observations"]["items"]["properties"]["evidence"]["items"]
_published_evidence["properties"]["record"] = {"type": "object"}
_published_evidence["required"].append("record")


def canonical(value) -> str:
    return json.dumps(value, sort_keys=True, separators=(",", ":"), ensure_ascii=False, allow_nan=False)


def digest(value) -> str:
    return hashlib.sha256(canonical(value).encode()).hexdigest()


def observation_response(response, bundle):
    """Validate findings before they can become input to the proposal agent."""
    Draft202012Validator(OBSERVATION_RESPONSE_SCHEMA).validate(response)
    if not response["summary"].strip():
        raise ValueError("observation summary requires a nonempty explanation")
    validate_observations(response["observations"], bundle)
    return response


def combine_responses(observations, proposals):
    """Only next actions may change; the proposal agent cannot rewrite findings."""
    Draft202012Validator(PROPOSAL_RESPONSE_SCHEMA).validate(proposals)
    if not proposals["summary"].strip():
        raise ValueError("proposal summary requires a nonempty explanation")
    expected = {row["observation_id"] for row in observations["observations"]}
    actions = {}
    for row in proposals["observation_actions"]:
        identifier = row["observation_id"]
        if identifier not in expected or identifier in actions or not row["recommended_action"].strip():
            raise ValueError("observation_actions requires unique known observation IDs and nonempty next actions")
        actions[identifier] = row["recommended_action"]
    if actions.keys() != expected:
        raise ValueError("observation_actions must address every validated observation exactly once")
    result = {key: deepcopy(proposals[key]) for key in
              ("schema_version", "summary", "limitations", "revision_responses", "proposals")}
    result["limitations"] = list(dict.fromkeys(observations["limitations"] + proposals["limitations"]))
    result["observations"] = deepcopy(observations["observations"])
    for row in result["observations"]:
        row["recommended_action"] = actions[row["observation_id"]]
    return result


def ast(text):
    if len(text) > 32768:
        raise ValueError("AST exceeds 32768 characters")
    value = json.loads(text, parse_constant=lambda _: (_ for _ in ()).throw(ValueError("non-finite JSON number")))
    pending = [(value, 0)]
    count = 0
    while pending:
        node, depth = pending.pop()
        count += 1
        if depth > 32 or count > 1000:
            raise ValueError("AST exceeds depth/node limit")
        if not isinstance(node, dict) or set(node) - {"function", "constant", "children", "named_children"}:
            raise ValueError("AST node must contain only canonical node properties")
        if not isinstance(node.get("function", ""), str) or not (node.get("function") or "constant" in node):
            raise ValueError("AST node requires a function or constant")
        children = node.get("children", [])
        named = node.get("named_children", {})
        if not isinstance(children, list) or not isinstance(named, dict):
            raise ValueError("invalid AST children")
        pending.extend((child, depth + 1) for child in [*children, *named.values()])
    canonical(value)  # Reject overflowed/non-finite constants before Go decoding.
    return value


def candidates(response, bundle, scoring_analyses=None):
    Draft202012Validator(RESPONSE_SCHEMA).validate(response)
    proposals = response["proposals"]
    requests = {r['feedback_id']: r for r in bundle.get('revision_requests', [])}
    addressed=set()
    for item in response['revision_responses']:
        if item['feedback_id'] not in requests or item['feedback_id'] in addressed or not item['explanation'].strip():
            raise ValueError('revision response requires a unique exported request and explanation')
        addressed.add(item['feedback_id'])
        index=item['proposal_index']
        if index is not None and (index>=len(proposals) or item['feedback_id'] not in proposals[index]['prior_feedback_ids']):
            raise ValueError('revision proposal must cite its feedback and valid proposal index')
    if addressed != requests.keys(): raise ValueError('every exported revision request requires an explicit response')
    if len(proposals) > 3:
        raise ValueError("at most three proposals per run")
    observation_ids = validate_observations(response["observations"], bundle)
    evidence = evidence_index(bundle)
    evidence_ids = set(bundle["evidence_ids"]) & evidence.keys()
    feedback_ids = {row["id"] for row in bundle["feedback"]}
    live = {row["id"]: row for row in bundle["active_scenarios"]}
    result = []
    for proposal in proposals:
        if not proposal["title"].strip() or not proposal["rationale"].strip() or not proposal["validation_plan"]:
            raise ValueError("title, rationale and validation plan are required")
        if not proposal["evidence_ids"] or not set(proposal["evidence_ids"]) <= evidence_ids:
            raise ValueError("proposal references missing evidence")
        if not proposal["observation_ids"] or not set(proposal["observation_ids"]) <= observation_ids:
            raise ValueError("proposal must reference existing structured observation_ids")
        if not set(proposal["prior_feedback_ids"]) <= feedback_ids:
            raise ValueError("proposal references missing feedback")
        if proposal["prior_feedback_ids"] and not proposal["feedback_response"].strip():
            raise ValueError("referenced feedback requires a response")
        if proposal["kind"] == "new_scenario":
            if proposal["scenario_id"] is not None or proposal["baseline_iteration_id"] is not None:
                raise ValueError("new scenarios cannot identify an existing baseline")
        else:
            current = live.get(proposal["scenario_id"])
            if not current or current["live_iteration_id"] != proposal["baseline_iteration_id"] or current["trigger_object_type"] != proposal["object_type"]:
                raise ValueError("proposal baseline does not match an active scenario")
            old_rules = {r["stable_rule_id"] or r["id"] for r in bundle["active_rules"] if r["iteration_id"] == current["live_iteration_id"]}
            new_rules = {r["stable_rule_id"] for r in proposal["definition"]["rules"] if r["stable_rule_id"]}
            if not old_rules <= new_rules:
                raise ValueError("revision must preserve existing rule identities; removals require human editing")
        definition = proposal["definition"]
        if not 1 <= len(definition["rules"]) <= 100:
            raise ValueError("one to 100 rules required")
        scoring_analysis = validate_scoring(proposal, bundle, evidence)
        if scoring_analyses is not None:
            scoring_analyses.append(scoring_analysis)
        result.append({
            "object_type": proposal["object_type"], "trigger_formula": ast(definition["trigger_formula_json"]),
            **{key: definition[key] for key in ("score_review_threshold", "score_block_and_review_threshold", "score_decline_threshold")},
            "rules": [{"name": r["name"], "formula": ast(r["formula_json"]), "score_modifier": r["score_modifier"]} for r in definition["rules"]],
        })
    return result


def fingerprint(proposal):
    definition = proposal["definition"]
    return digest({"kind": proposal["kind"], "object_type": proposal["object_type"], "scenario_id": proposal["scenario_id"],
                   "definition": {**{key: definition[key] for key in ("score_review_threshold", "score_block_and_review_threshold", "score_decline_threshold")},
                                  "trigger_formula": ast(definition["trigger_formula_json"]),
                                  "rules": [{"stable_rule_id": r["stable_rule_id"], "formula": ast(r["formula_json"]), "score_modifier": r["score_modifier"]} for r in definition["rules"]]}})
