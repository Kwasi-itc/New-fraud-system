"""Investigator-labelled rule outcomes for the review evidence (`rule_outcomes`).

Reads the decision-engine rule performance read models (decision-engine
migration *_rule_performance, README "Rule performance") with the counting rule of the
decision-engine `ruleperf` package, so the reviewer and the rule performance
API agree:

- executions, hits, skipped, snoozed and the outcomes of the decisions a rule
  hit are sums of core.rule_performance_hourly buckets;
- case outcomes come from core.case_decision_facts joined to
  core.case_training_states (case-manager investigator labels: confirmed_risk,
  false_positive, valuable_alert). Within one scenario a case's state is the
  newest state among its window decisions, and each case counts once for every
  rule (or anomaly alias band) that hit at least one of its decisions;
- precision = confirmed_risk / (confirmed_risk + false_positive), withheld
  (null) below MIN_RESOLVED_FOR_PRECISION resolved cases.

The window is the review's analysis period [end - analysis_days, end), capped
at the tenant's rollup watermark (core.rule_performance_rollup_state
.rolled_up_to) so execution counts and case outcomes cover the same decisions.
Every statement is tenant-scoped and bounded by metadata_limit; exported rows
are bounded by rule_outcome_limit.
"""
from __future__ import annotations

from datetime import datetime

MIN_RESOLVED_FOR_PRECISION = 20
OUTCOMES = ("confirmed_risk", "false_positive", "valuable_alert")
CASE_FIELDS = ("decisions_in_cases", "cases", "open", "closed", "confirmed_risk", "false_positive",
               "valuable_alert", "closed_without_outcome", "resolved")
LIMITATIONS = [
    "rule_outcomes case outcomes are case-manager investigator labels (confirmed_risk, false_positive, valuable_alert) "
    "of the cases linked to the window's decisions; open cases are unlabelled and valuable_alert or closures without an "
    "outcome are not in the precision denominator.",
    "rule_outcomes counts each case once for every rule that hit at least one of its decisions in the window: when "
    "several rules hit the same case each receives its full outcome, so per-rule outcomes overlap and do not prove which "
    "rule caused the case.",
    "rule_outcomes precision is null unless at least 20 cases are resolved (confirmed_risk + false_positive); small "
    "samples remain uncertain even above that.",
    "rule_outcomes cover decisions up to the rule performance rollup watermark (window.to); missing rows, a missing "
    "rollup or a disabled case training-state feed mean unknown, not zero.",
]


def _iso(value):
    return value.isoformat() if isinstance(value, datetime) else value


def case_outcomes(row=None):
    """The ruleperf CaseOutcomes shape, with precision withheld below the minimum."""
    row = row or {}
    counts = {name: int(row.get(name) or 0) for name in ("decisions_in_cases", "cases", "open", "confirmed_risk",
                                                         "false_positive", "valuable_alert", "closed_without_outcome")}
    counts["closed"] = counts["cases"] - counts["open"]
    counts["resolved"] = counts["confirmed_risk"] + counts["false_positive"]
    if counts["resolved"] == 0:
        precision, status = None, "no_resolved_cases"
    elif counts["resolved"] < MIN_RESOLVED_FOR_PRECISION:
        precision, status = None, "insufficient_sample"
    else:
        precision, status = round(counts["confirmed_risk"] / counts["resolved"], 4), "ok"
    return {name: counts[name] for name in CASE_FIELDS} | {"precision": precision, "precision_status": status}


def window(analysis_start, end, state):
    """Covered window: [analysis_start, min(end, rolled_up_to)); empty before the first fold."""
    to = analysis_start
    if state is not None and state["rolled_up_to"] > analysis_start:
        to = min(end, state["rolled_up_to"])
    covered_from = state["covered_from"] if state else None
    # Read from the later of the analysis start and the rollup coverage start,
    # as the decision-engine API does (ruleperf.Window.ReadFrom), so case
    # outcomes never include decisions whose executions are not counted.
    read_from = covered_from if covered_from is not None and covered_from > analysis_start else analysis_start
    if to < read_from:
        to = read_from
    return {
        "requested_from": analysis_start, "requested_to": end, "from": read_from, "to": to,
        "covered_from": covered_from, "rolled_up_to": state["rolled_up_to"] if state else None,
        # The rollup covers the whole requested analysis period.
        "complete": state is not None and covered_from <= analysis_start and to >= end,
        "status": "rollup_not_started" if state is None else ("ok" if to > analysis_start else "no_rolled_up_hours"),
    }


# Hourly buckets of the window, one row per (scenario, rule), most hits first.
# Reads the (tenant_id, scenario_id, rule_id, bucket_start) primary key range
# of the tenant; buckets older than the rollup retention are pruned. Rule
# metadata is a primary-key probe per returned row.
RULE_COUNTS_SQL = """
    WITH h AS (
        SELECT scenario_id,rule_id,sum(executions)::bigint AS executions,sum(hits)::bigint AS hits,
            sum(skipped)::bigint AS skipped,sum(snoozed)::bigint AS snoozed,sum(hit_approve)::bigint AS hit_approve,
            sum(hit_review)::bigint AS hit_review,sum(hit_block_and_review)::bigint AS hit_block_and_review,
            sum(hit_decline)::bigint AS hit_decline
        FROM core.rule_performance_hourly
        WHERE tenant_id=%s AND bucket_start>=%s AND bucket_start<%s
        GROUP BY scenario_id,rule_id
        ORDER BY sum(hits) DESC,scenario_id,rule_id LIMIT %s)
    SELECT scenario_id::text AS scenario_id,rule_id::text AS rule_id,executions,hits,skipped,snoozed,
        hit_approve,hit_review,hit_block_and_review,hit_decline
    FROM h ORDER BY hits DESC,h.scenario_id,h.rule_id
"""

# Counting rule of decision-engine ruleperf, for every scenario of the tenant
# at once: facts by case_decision_facts_scenario_created_idx per scenario
# (nested loop over the tenant's scenarios), current case state by the
# case_training_states primary key. A case's state is the newest state among
# its window decisions of that scenario; each case counts once per key that hit
# at least one of those decisions. One row per key with the outcome counts, so
# a LIMIT never splits a key's counts.
CASE_OUTCOMES_SQL = """
    WITH f AS (
        SELECT f.scenario_id,f.decision_id,f.hit_rule_ids,f.anomaly_scores,s.case_id,s.case_status,s.outcome,s.updated_at,s.last_sequence
        FROM core.scenarios sc
        JOIN core.case_decision_facts f ON f.tenant_id=sc.tenant_id AND f.scenario_id=sc.id
            AND f.decision_created_at>=%s AND f.decision_created_at<%s
        JOIN core.case_training_states s ON s.tenant_id=f.tenant_id AND s.decision_id=f.decision_id
        WHERE sc.tenant_id=%s AND s.case_status IS NOT NULL
    ), cs AS (
        SELECT DISTINCT ON (scenario_id,case_id) scenario_id,case_id,case_status,coalesce(outcome,'') AS outcome
        FROM f ORDER BY scenario_id,case_id,updated_at DESC,last_sequence DESC
    ), keyed AS (
        SELECT 'scenario' AS kind,f.scenario_id,'' AS rule_id,'' AS alias,'' AS band,f.case_id FROM f
        UNION ALL
        SELECT 'rule',f.scenario_id,r.rule_id::text,'','',f.case_id
        FROM f CROSS JOIN LATERAL unnest(f.hit_rule_ids) AS r(rule_id)
        UNION ALL
        SELECT 'anomaly',f.scenario_id,'',a.key,core.rule_performance_score_band(
                CASE WHEN jsonb_typeof(a.value)='number' THEN (a.value#>>'{}')::numeric END),f.case_id
        FROM f CROSS JOIN LATERAL jsonb_each(CASE WHEN jsonb_typeof(f.anomaly_scores)='object' THEN f.anomaly_scores ELSE '{}'::jsonb END) a
    ), per_case AS (
        SELECT kind,scenario_id,rule_id,alias,band,case_id,count(*) AS decisions
        FROM keyed GROUP BY kind,scenario_id,rule_id,alias,band,case_id
    ), totals AS (
        SELECT p.kind,p.scenario_id,p.rule_id,p.alias,p.band,
            sum(p.decisions)::bigint AS decisions_in_cases,count(*)::bigint AS cases,
            count(*) FILTER (WHERE cs.case_status='open')::bigint AS open,
            count(*) FILTER (WHERE cs.case_status<>'open' AND cs.outcome='confirmed_risk')::bigint AS confirmed_risk,
            count(*) FILTER (WHERE cs.case_status<>'open' AND cs.outcome='false_positive')::bigint AS false_positive,
            count(*) FILTER (WHERE cs.case_status<>'open' AND cs.outcome='valuable_alert')::bigint AS valuable_alert,
            count(*) FILTER (WHERE cs.case_status<>'open' AND cs.outcome NOT IN ('confirmed_risk','false_positive','valuable_alert'))::bigint AS closed_without_outcome
        FROM per_case p JOIN cs ON cs.scenario_id=p.scenario_id AND cs.case_id=p.case_id
        GROUP BY p.kind,p.scenario_id,p.rule_id,p.alias,p.band)
    SELECT kind,scenario_id::text AS scenario_id,rule_id,alias,band,decisions_in_cases,cases,open,confirmed_risk,
        false_positive,valuable_alert,closed_without_outcome
    FROM totals
    ORDER BY CASE kind WHEN 'scenario' THEN 0 WHEN 'rule' THEN 1 ELSE 2 END,
        confirmed_risk+false_positive DESC,cases DESC,scenario_id,rule_id,alias,band
    LIMIT %s
"""

RULE_METADATA_SQL = """
    SELECT r.id::text AS rule_id,r.name,r.iteration_id::text,i.version AS iteration_version,r.stable_rule_id,
        (s.live_iteration_id IS NOT NULL AND s.live_iteration_id=r.iteration_id) AS live
    FROM core.rules r JOIN core.scenario_iterations i ON i.tenant_id=r.tenant_id AND i.id=r.iteration_id
    JOIN core.scenarios s ON s.tenant_id=i.tenant_id AND s.id=i.scenario_id
    WHERE r.tenant_id=%s AND r.id=ANY(%s::uuid[]) ORDER BY r.id LIMIT %s
"""


def _rank(row):
    cases = row["cases"]
    return (-cases["resolved"], -cases["cases"], -row.get("hits", 0))


def collect(store, analysis_start, end):
    """Return (rule_outcomes section, truncated flag) for the store's tenant."""
    config = store.config
    scan_limit = config.metadata_limit + 1
    states = store.rows("SELECT covered_from,rolled_up_to FROM core.rule_performance_rollup_state WHERE tenant_id=%s",
                        (store.tenant,), 1)
    state = None
    if states:
        state = {key: datetime.fromisoformat(value) for key, value in states[0].items()}
    period = window(analysis_start, end, state)
    counts, outcomes = [], []
    if period["to"] > period["from"]:
        counts = store.rows(RULE_COUNTS_SQL, (store.tenant, period["from"], period["to"], scan_limit), scan_limit)
        outcomes = store.rows(CASE_OUTCOMES_SQL, (period["from"], period["to"], store.tenant, scan_limit), scan_limit)
    truncated = len(counts) > config.metadata_limit or len(outcomes) > config.metadata_limit
    counts, outcomes = counts[:config.metadata_limit], outcomes[:config.metadata_limit]

    rules = {}
    for row in counts:
        rules[(row["scenario_id"], row["rule_id"])] = {
            "executions": row["executions"], "hits": row["hits"], "skipped": row["skipped"], "snoozed": row["snoozed"],
            "hit_decisions": {"approve": row["hit_approve"], "review": row["hit_review"],
                              "block_and_review": row["hit_block_and_review"], "decline": row["hit_decline"]}}
    rule_cases, bands, scenarios = {}, [], []
    for row in outcomes:
        cases = case_outcomes(row)
        if row["kind"] == "rule":
            rule_cases[(row["scenario_id"], row["rule_id"])] = cases
        elif row["kind"] == "anomaly":
            bands.append({"evidence_id": f"anomaly_outcome:{row['scenario_id']}:{row['alias']}:{row['band']}",
                          "scenario_id": row["scenario_id"], "alias": row["alias"], "band": row["band"], "cases": cases})
        else:
            scenarios.append({"evidence_id": "scenario_outcome:" + row["scenario_id"], "scenario_id": row["scenario_id"],
                              "cases": cases})
    empty = {"executions": 0, "hits": 0, "skipped": 0, "snoozed": 0,
             "hit_decisions": {"approve": 0, "review": 0, "block_and_review": 0, "decline": 0}}
    merged = []
    for key in rules.keys() | rule_cases.keys():
        merged.append({"evidence_id": f"rule_outcome:{key[0]}:{key[1]}", "scenario_id": key[0], "rule_id": key[1],
                       **rules.get(key, empty), "cases": rule_cases.get(key) or case_outcomes()})
    limit = config.rule_outcome_limit
    merged.sort(key=lambda row: (*_rank(row), row["scenario_id"], row["rule_id"]))
    bands.sort(key=lambda row: (*_rank(row), row["scenario_id"], row["alias"], row["band"]))
    scenarios.sort(key=lambda row: (*_rank(row), row["scenario_id"]))
    truncated = truncated or len(merged) > limit or len(bands) > limit or len(scenarios) > limit
    merged, bands, scenarios = merged[:limit], bands[:limit], scenarios[:limit]
    if merged:
        metadata = {row["rule_id"]: row for row in store.rows(
            RULE_METADATA_SQL, (store.tenant, sorted({row["rule_id"] for row in merged}), limit), limit)}
        for row in merged:
            meta = metadata.get(row["rule_id"], {})
            row.update({"rule_name": meta.get("name"), "iteration_id": meta.get("iteration_id"),
                        "iteration_version": meta.get("iteration_version"),
                        "stable_rule_id": meta.get("stable_rule_id"), "live": meta.get("live", False)})
    section = {
        "window": {key: _iso(value) for key, value in period.items()},
        "counting": {"min_resolved_for_precision": MIN_RESOLVED_FOR_PRECISION, "attribution": "case_once_per_rule",
                     "precision": "confirmed_risk / (confirmed_risk + false_positive)",
                     "labels": list(OUTCOMES), "source": "case-manager case outcomes (investigator labels)"},
        "rules": merged, "anomaly_bands": bands, "scenarios": scenarios,
    }
    return section, truncated
