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
BOUNDARY_JUSTIFICATION = obj({"rationale": TEXT, "evidence_ids": TEXTS, "operational_effect": TEXT})
OUTCOME_EXAMPLE = obj({"matched_rule_indexes": {"type": "array", "items": INTEGER},
                       "total_score": INTEGER, "expected_outcome": OUTCOME, "explanation": TEXT})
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
REVISION_RESPONSE = obj({"feedback_id": TEXT, "explanation": TEXT, "proposal_index": {"type": ["integer", "null"], "minimum": 0}})

# Expression keys per model-facing response version: (rule, scenario trigger).
# Version 4 carries canonical AST JSON strings; version 5 the compact text of
# expression_text.py (review_schema.py). Stored proposals keep version-4 keys.
EXPRESSION_KEYS = {4: ("formula_json", "trigger_formula_json"), 5: ("formula", "trigger_formula")}


def proposal_schemas(version):
    """(RULE, DEFINITION, PROPOSAL) schemas with the version's expression keys."""
    rule_key, trigger_key = EXPRESSION_KEYS[version]
    rule = obj({"name": TEXT, "description": TEXT, "stable_rule_id": TEXT, rule_key: TEXT,
                "score_modifier": INTEGER, "score_justification": SCORE_JUSTIFICATION})
    definition = obj({
        trigger_key: TEXT,
        "score_review_threshold": INTEGER,
        "score_block_and_review_threshold": INTEGER,
        "score_decline_threshold": INTEGER,
        "rules": {"type": "array", "items": rule},
        "outcome_justifications": obj({action: BOUNDARY_JUSTIFICATION for action in ("approve", "review", "block_and_review", "decline")}),
        "scoring_calibration": obj({"status": CALIBRATION, "reference_scenario_ids": TEXTS, "limitations": TEXTS}),
        "outcome_examples": {"type": "array", "items": OUTCOME_EXAMPLE},
    })
    proposal = obj({
        "kind": {"type": "string", "enum": ["new_scenario", "revise_scenario"]},
        "title": TEXT, "object_type": TEXT, "scenario_id": {"type": ["string", "null"]},
        "baseline_iteration_id": {"type": ["string", "null"]},
        "rationale": TEXT, "evidence_ids": TEXTS, "observation_ids": TEXTS, "prior_feedback_ids": TEXTS,
        "feedback_response": TEXT, "expected_impact": TEXT, "limitations": TEXTS,
        "validation_plan": TEXTS, "definition": definition,
    })
    return rule, definition, proposal


def response_schema(version):
    proposal = proposal_schemas(version)[2]
    return obj({"schema_version": {"type": "integer", "enum": [version]}, "summary": TEXT, "limitations": TEXTS,
                "revision_responses": {"type": "array", "items": REVISION_RESPONSE},
                "proposals": {"type": "array", "items": proposal}, "observations": {"type": "array", "items": OBSERVATION}})


RULE, DEFINITION, PROPOSAL = proposal_schemas(4)
# The schema_version 4 response (canonical AST JSON strings). Still accepted;
# the model is asked for schema_version 5 (review_schema.RESPONSE_SCHEMA_V5).
RESPONSE_SCHEMA = response_schema(4)

# The stored run result and proposal content (the format the Go approve path
# and the UI read): version-4 expression keys; the worker attaches record
# snapshots, and a version-5 answer adds the model-written compact text
# (formula_text / trigger_formula_text), the answer's response_schema_version
# and the items dropped during validation. Flexible tenant fields are never
# model-authored.
PUBLISHED_RESPONSE_SCHEMA = deepcopy(RESPONSE_SCHEMA)
_published_evidence = PUBLISHED_RESPONSE_SCHEMA["properties"]["observations"]["items"]["properties"]["evidence"]["items"]
_published_evidence["properties"]["record"] = {"type": "object"}
_published_evidence["required"].append("record")
_published_proposal = PUBLISHED_RESPONSE_SCHEMA["properties"]["proposals"]["items"]
_published_proposal["properties"]["definition"]["properties"]["trigger_formula_text"] = TEXT
_published_proposal["properties"]["definition"]["properties"]["rules"]["items"]["properties"]["formula_text"] = TEXT
PUBLISHED_RESPONSE_SCHEMA["properties"]["response_schema_version"] = {"type": "integer", "enum": [4, 5]}
PUBLISHED_RESPONSE_SCHEMA["properties"]["dropped_items"] = {"type": "array", "items": obj({
    "item_id": {"type": ["string", "null"]}, "section": TEXT, "cause": {"type": "string", "enum": ["invalid", "dependency", "cap", "withdrawn"]},
    "reasons": TEXTS})}
PUBLISHED_RESPONSE_SCHEMA["properties"]["dropped_items"]["items"]["properties"]["name"] = TEXT
PUBLISHED_RESPONSE_SCHEMA["properties"]["dropped_items"]["items"]["required"].remove("item_id")


def canonical(value) -> str:
    return json.dumps(value, sort_keys=True, separators=(",", ":"), ensure_ascii=False, allow_nan=False)


def digest(value) -> str:
    return hashlib.sha256(canonical(value).encode()).hexdigest()


AST_MAX_CHARS, AST_MAX_DEPTH, AST_MAX_NODES = 32768, 32, 1000


def ast(text):
    if len(text) > AST_MAX_CHARS:
        raise ValueError(f"AST exceeds {AST_MAX_CHARS} characters")
    value = json.loads(text, parse_constant=lambda _: (_ for _ in ()).throw(ValueError("non-finite JSON number")))
    return check_ast(value)


def check_ast(value):
    """Shape and size checks of a decoded canonical AST (the bounds the Go
    decoder relies on). Returns the value unchanged."""
    pending = [(value, 0)]
    count = 0
    while pending:
        node, depth = pending.pop()
        count += 1
        if depth > AST_MAX_DEPTH or count > AST_MAX_NODES:
            raise ValueError(f"AST exceeds depth/node limit (depth {AST_MAX_DEPTH}, {AST_MAX_NODES} nodes)")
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


MAX_PROPOSALS = 3
MAX_RULES = 100


def check_revision_responses(responses, proposals, bundle, open_feedback=frozenset()):
    """Every exported revision request needs exactly one response with an
    explanation; a linked proposal must cite the feedback. Requests in
    ``open_feedback`` may be left without a response (their linked proposal
    was dropped during validation: the request stays open for a later run).
    Raises ValueError."""
    requests = {r['feedback_id']: r for r in bundle.get('revision_requests', [])}
    addressed = set()
    for item in responses:
        if item['feedback_id'] not in requests or item['feedback_id'] in addressed or not item['explanation'].strip():
            raise ValueError('revision response requires a unique exported request and explanation')
        addressed.add(item['feedback_id'])
        index = item['proposal_index']
        if index is not None and (index >= len(proposals) or item['feedback_id'] not in proposals[index]['prior_feedback_ids']):
            raise ValueError('revision proposal must cite its feedback and valid proposal index')
    if addressed | (set(open_feedback) & requests.keys()) != requests.keys():
        raise ValueError('every exported revision request requires an explicit response')


class ProposalContext:
    """Bundle-derived lookups shared by every proposal check of one response."""

    def __init__(self, bundle, observation_ids):
        self.bundle = bundle
        self.evidence = evidence_index(bundle)
        self.evidence_ids = set(bundle["evidence_ids"]) & self.evidence.keys()
        self.feedback_ids = {row["id"] for row in bundle["feedback"]}
        self.live = {row["id"]: row for row in bundle["active_scenarios"]}
        self.observation_ids = observation_ids


def check_proposal(proposal, context, trigger_formula=None, rule_formulas=None):
    """Local checks of one proposal in the version-4 form (formula_json /
    trigger_formula_json): references, baseline, rule identities and scoring.
    Returns (backend candidate definition, scoring analysis); raises
    ValueError. ``trigger_formula`` / ``rule_formulas`` are already parsed
    canonical ASTs; when absent the formula_json strings are decoded here."""
    bundle = context.bundle
    if not proposal["title"].strip() or not proposal["rationale"].strip() or not proposal["validation_plan"]:
        raise ValueError("title, rationale and validation plan are required")
    if not proposal["evidence_ids"] or not set(proposal["evidence_ids"]) <= context.evidence_ids:
        raise ValueError("proposal references missing evidence")
    if not proposal["observation_ids"] or not set(proposal["observation_ids"]) <= context.observation_ids:
        raise ValueError("proposal must reference existing structured observation_ids")
    if not set(proposal["prior_feedback_ids"]) <= context.feedback_ids:
        raise ValueError("proposal references missing feedback")
    if proposal["prior_feedback_ids"] and not proposal["feedback_response"].strip():
        raise ValueError("referenced feedback requires a response")
    if proposal["kind"] == "new_scenario":
        if proposal["scenario_id"] is not None or proposal["baseline_iteration_id"] is not None:
            raise ValueError("new scenarios cannot identify an existing baseline")
    else:
        current = context.live.get(proposal["scenario_id"])
        if not current or current["live_iteration_id"] != proposal["baseline_iteration_id"] or current["trigger_object_type"] != proposal["object_type"]:
            raise ValueError("proposal baseline does not match an active scenario")
        old_rules = {r["stable_rule_id"] or r["id"] for r in bundle["active_rules"] if r["iteration_id"] == current["live_iteration_id"]}
        new_rules = {r["stable_rule_id"] for r in proposal["definition"]["rules"] if r["stable_rule_id"]}
        if not old_rules <= new_rules:
            raise ValueError("revision must preserve existing rule identities; removals require human editing")
    definition = proposal["definition"]
    if not 1 <= len(definition["rules"]) <= MAX_RULES:
        raise ValueError("one to 100 rules required")
    scoring_analysis = validate_scoring(proposal, bundle, context.evidence)
    trigger = trigger_formula if trigger_formula is not None else ast(definition["trigger_formula_json"])
    formulas = rule_formulas if rule_formulas is not None else [ast(r["formula_json"]) for r in definition["rules"]]
    candidate = {
        "object_type": proposal["object_type"], "trigger_formula": trigger,
        **{key: definition[key] for key in ("score_review_threshold", "score_block_and_review_threshold", "score_decline_threshold")},
        "rules": [{"name": r["name"], "formula": formula, "score_modifier": r["score_modifier"]}
                  for r, formula in zip(definition["rules"], formulas, strict=True)],
    }
    return candidate, scoring_analysis


def candidates(response, bundle, scoring_analyses=None):
    """Strict whole-response check of a schema_version 4 response: the first
    problem raises ValueError (or jsonschema.ValidationError). The review
    runner validates item by item instead (review_schema.validate_items)."""
    Draft202012Validator(RESPONSE_SCHEMA).validate(response)
    proposals = response["proposals"]
    check_revision_responses(response['revision_responses'], proposals, bundle)
    if len(proposals) > MAX_PROPOSALS:
        raise ValueError("at most three proposals per run")
    context = ProposalContext(bundle, validate_observations(response["observations"], bundle))
    result = []
    for proposal in proposals:
        candidate, scoring_analysis = check_proposal(proposal, context)
        if scoring_analyses is not None:
            scoring_analyses.append(scoring_analysis)
        result.append(candidate)
    return result


def fingerprint(proposal):
    definition = proposal["definition"]
    return digest({"kind": proposal["kind"], "object_type": proposal["object_type"], "scenario_id": proposal["scenario_id"],
                   "definition": {**{key: definition[key] for key in ("score_review_threshold", "score_block_and_review_threshold", "score_decline_threshold")},
                                  "trigger_formula": ast(definition["trigger_formula_json"]),
                                  "rules": [{"stable_rule_id": r["stable_rule_id"], "formula": ast(r["formula_json"]), "score_modifier": r["score_modifier"]} for r in definition["rules"]]}})
