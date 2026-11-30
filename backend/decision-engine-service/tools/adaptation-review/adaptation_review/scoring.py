"""Proposal scoring guardrails and deterministic outcome arithmetic.

These checks establish internal consistency, not fraud calibration or precision.
They do not change the decision engine's runtime score semantics.
"""
import json

from .evidence import require_citations, require_text


DEFAULT_SCORING_POLICY = {
    "policy_id": "reviewer-guardrails-v1",
    "minimum_positive_rule_score": 10,
    "minimum_review_threshold": 10,
    "preserve_unchanged_legacy_values": True,
}


def scoring_policy(value):
    if not isinstance(value, dict) or set(value) - DEFAULT_SCORING_POLICY.keys():
        raise ValueError("unknown or invalid scoring_policy settings")
    policy = {**DEFAULT_SCORING_POLICY, **value}
    require_text(policy["policy_id"], "scoring policy_id")
    for name in ("minimum_positive_rule_score", "minimum_review_threshold"):
        if type(policy[name]) is not int or not 1 <= policy[name] <= 2147483647:
            raise ValueError(f"scoring_policy.{name} must be a positive 32-bit integer")
    if type(policy["preserve_unchanged_legacy_values"]) is not bool:
        raise ValueError("preserve_unchanged_legacy_values must be boolean")
    return policy


def outcome(score, definition):
    # Match Go outcomeFromScore: decline, block_and_review, review, approve.
    for name, field in (("decline", "score_decline_threshold"), ("block_and_review", "score_block_and_review_threshold"), ("review", "score_review_threshold")):
        if score >= definition[field]:
            return name
    return "approve"


def analyze_scoring(proposal):
    definition = proposal["definition"]
    scores = [rule["score_modifier"] for rule in definition["rules"]]
    review, block, decline = (definition[key] for key in ("score_review_threshold", "score_block_and_review_threshold", "score_decline_threshold"))
    return {
        "minimum_theoretical_score": sum(min(0, score) for score in scores),
        "maximum_theoretical_score": sum(max(0, score) for score in scores),
        "no_rules_match": {"score": 0, "outcome": outcome(0, definition)},
        "all_rules_match": {"score": sum(scores), "outcome": outcome(sum(scores), definition)},
        "rule_impacts": [{"rule_index": index, "rule_name": rule["name"], "score_modifier": rule["score_modifier"],
                          "standalone_outcome": outcome(rule["score_modifier"], definition)} for index, rule in enumerate(definition["rules"])],
        "outcome_bands": {"approve": {"lower_inclusive": None, "upper_exclusive": review},
                          "review": {"lower_inclusive": review, "upper_exclusive": block},
                          "block_and_review": {"lower_inclusive": block, "upper_exclusive": decline},
                          "decline": {"lower_inclusive": decline, "upper_exclusive": None}},
        "limitation": "Arithmetic assumes the scenario triggered and listed rule hits are independent and not snoozed or skipped. It is not a replay, prediction of hit combinations, or empirical fraud calibration.",
    }


def validate_scoring(proposal, bundle, evidence):
    policy = scoring_policy(bundle.get("scoring_policy", {}))
    definition = proposal["definition"]
    references = {rule["id"]: rule for name in ("active_rules", "historical_rules") for rule in bundle.get(name, [])}
    scenarios = {row["id"] for row in bundle.get("active_scenarios", [])} | {row["scenario_id"] for row in bundle.get("historical_iterations", [])}
    current = next((row for row in bundle.get("active_scenarios", []) if row["id"] == proposal["scenario_id"]), None)
    current_rules = {rule["stable_rule_id"] or rule["id"]: rule for rule in bundle.get("active_rules", [])
                     if current and rule["iteration_id"] == current["live_iteration_id"]}
    thresholds = ("score_review_threshold", "score_block_and_review_threshold", "score_decline_threshold")
    unchanged_boundaries = bool(current and all(current.get(key) == definition[key] for key in thresholds))
    legacy = policy["preserve_unchanged_legacy_values"]
    if definition["score_review_threshold"] < policy["minimum_review_threshold"] and not (legacy and unchanged_boundaries):
        raise ValueError("review threshold is below the configured scoring_policy minimum")
    review, block, decline = (definition[key] for key in thresholds)
    if not review <= block <= decline or (not unchanged_boundaries and not review < block < decline):
        raise ValueError("new outcome boundaries must be strictly ordered; existing equal boundaries may only be preserved")
    for index, rule in enumerate(definition["rules"]):
        justification = rule["score_justification"]
        for name in ("rationale", "relative_weight_explanation"):
            require_text(justification[name], "rule score " + name)
        require_citations(justification["evidence_ids"], evidence, "rule score justification")
        if not set(justification["reference_rule_ids"]) <= references.keys():
            raise ValueError("rule score justification references an unavailable rule")
        if justification["calibration_status"] == "aligned_with_existing_scale" and not justification["reference_rule_ids"]:
            raise ValueError("aligned score justification requires reference_rule_ids")
        if not justification["limitations"]:
            raise ValueError("score justification must state calibration limitations")
        old = current_rules.get(rule["stable_rule_id"])
        unchanged = bool(old and old["score_modifier"] == rule["score_modifier"] and json.loads(rule["formula_json"]) == old["formula"])
        if 0 < rule["score_modifier"] < policy["minimum_positive_rule_score"] and not (legacy and unchanged):
            raise ValueError("positive rule score is below the configured scoring_policy minimum")
        if rule["score_modifier"] == 0 and not (legacy and unchanged):
            raise ValueError("new or changed rules require a nonzero justified score contribution")
        if justification["calibration_status"] == "unchanged_existing" and not unchanged:
            raise ValueError("unchanged_existing score claim does not match the baseline rule")
        if justification["standalone_outcome"] != outcome(rule["score_modifier"], definition):
            raise ValueError("rule standalone_outcome disagrees with its score and scenario thresholds")
    for action in ("approve", "review", "block_and_review", "decline"):
        justification = definition["outcome_justifications"][action]
        require_text(justification["rationale"], action + " boundary rationale")
        require_text(justification["operational_effect"], action + " operational effect")
        require_citations(justification["evidence_ids"], evidence, action + " threshold justification")
    calibration = definition["scoring_calibration"]
    if not set(calibration["reference_scenario_ids"]) <= scenarios:
        raise ValueError("threshold calibration references an unavailable scenario")
    if calibration["status"] == "aligned_with_existing_scale" and not calibration["reference_scenario_ids"]:
        raise ValueError("aligned threshold calibration requires reference_scenario_ids")
    if calibration["status"] == "unchanged_existing" and not unchanged_boundaries:
        raise ValueError("unchanged_existing boundary claim does not match the baseline")
    if not calibration["limitations"]:
        raise ValueError("threshold calibration must state its limitations")
    examples = definition["outcome_examples"]
    if not 2 <= len(examples) <= 20:
        raise ValueError("provide two to 20 outcome_examples, including no-hit and all-hit cases")
    combinations = set()
    for example in examples:
        indexes = example["matched_rule_indexes"]
        if len(indexes) != len(set(indexes)) or any(type(index) is not int or not 0 <= index < len(definition["rules"]) for index in indexes):
            raise ValueError("outcome example references duplicate or unavailable rule indexes")
        score = sum(definition["rules"][index]["score_modifier"] for index in indexes)
        if example["total_score"] != score or example["expected_outcome"] != outcome(score, definition):
            raise ValueError("outcome example arithmetic or expected_outcome is incorrect")
        require_text(example["explanation"], "outcome example explanation")
        combinations.add(tuple(sorted(indexes)))
    if () not in combinations or tuple(range(len(definition["rules"]))) not in combinations:
        raise ValueError("outcome_examples must include no-hit and all-hit cases")
    analysis = analyze_scoring(proposal)
    analysis["guardrail_policy"] = policy
    analysis["calibration_status"] = calibration["status"]
    if analysis["maximum_theoretical_score"] > 2147483647 or analysis["minimum_theoretical_score"] < -2147483648:
        raise ValueError("combined rule scores exceed decision storage's 32-bit integer range")
    if analysis["maximum_theoretical_score"] < review:
        raise ValueError("proposed rule scores cannot reach the review threshold")
    return analysis
