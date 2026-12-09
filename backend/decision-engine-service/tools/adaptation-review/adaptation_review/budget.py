"""Deterministic fitting of a review evidence bundle to max_bundle_bytes.

Row-count limits (sample_limit, history_limit, metadata_limit) bound how many
rows each query returns, but not how many bytes those rows take: rule
executions grow with sampled decisions x rules per scenario, and JSON payloads
(monitor signal evidence, proposal content) have no fixed size. fit_bundle
trims optional content, lowest priority first, until the canonical bundle fits.

Priority (trimmed first -> trimmed last), see docs/RUNNING_AND_UNDERSTANDING_THE_REVIEWER.md
"Evidence byte budget":

1. rule_executions: no_hit results first, then the executions of the
   lowest-ranked decisions.
2. oversized per-row payloads (monitor signal evidence, prior/feedback proposal
   content) replaced by an omission marker.
3. ingestion_examples down to 12 rows, oldest first.
4. decisions down to 12 rows, round-robin across outcomes (decline,
   block_and_review, review, approve), oldest first within an outcome.
5. history: investigator_reviews, prior_proposals, monitor_signals down to 10
   rows each, feedback down to 10 rows (requested-revision feedback is kept).
6. statistics.groups: baseline groups before analysis groups, then from the end.
7. rule_outcomes.anomaly_bands down to 10 rows and rule_outcomes.rules down to
   20 rows, least-labelled rows first (the collector ranks rows by resolved
   cases, then cases, then hits).
8. every remaining optional row (ingestion_examples, decisions, history).
9. rule_outcomes: anomaly_bands, then rules, then scenarios, to zero.

rule_outcomes is small, aggregated evidence of investigator case outcomes per
rule (the labels behind any precision claim), so its best-labelled rows are
trimmed last: only its long tail goes before the raw examples and history are
emptied.

Each step keeps the largest row count that fits (binary search; size grows
monotonically with the rows kept). Space freed by a coarse step (a floor or the
payload omission) is then refilled, highest-priority section first.

Mandatory content is never trimmed: identity, window, contract, scoring
policy, coverage, revision_requests (with the feedback rows they answer),
active_scenarios, active_rules, statistics.hourly_totals and the rule_outcomes
window and counting notes. If that alone
exceeds the budget, BundleTooLarge is raised.

References stay consistent: rule executions, historical iterations and rules
follow the decisions kept; feedback_proposals follow the feedback kept; and
evidence_ids is recomputed from the rows that remain. The bundle records what
was trimmed in coverage.budget and adds a limitation, so the model, the stored
run evidence (shown with the run) and the run artifacts all see it.
"""
from __future__ import annotations

from .evidence import evidence_index
from .schema import canonical

OUTCOME_PRIORITY = ("decline", "block_and_review", "review", "approve")
PAYLOAD_THRESHOLD_BYTES = 4096
PAYLOADS = (("monitor_signals", "evidence"), ("prior_proposals", "content"), ("feedback_proposals", "content"))
TRIM_LIMITATION = ("Evidence was trimmed to fit max_bundle_bytes, lowest-priority content first; "
                   "coverage.budget lists every section reduced and payload omitted. Trimmed rows are not evidence of absence.")
PRIORITY_ORDER = ["rule_executions", "oversized_payloads", "ingestion_examples", "decisions",
                  "investigator_reviews", "prior_proposals", "monitor_signals", "feedback", "statistics.groups",
                  "rule_outcomes.anomaly_bands", "rule_outcomes.rules", "rule_outcomes.scenarios"]


class BundleTooLarge(ValueError):
    pass


def _path(name):
    """(section, nested list key or None): "statistics.groups" -> ("statistics", "groups")."""
    parent, _, child = name.partition(".")
    return parent, child or None


def size(value):
    return len(canonical(value).encode())


def _ranked(rows, key):
    """Row indices, highest priority first."""
    return sorted(range(len(rows)), key=lambda index: (key(rows[index], index), index))


class _Fitter:
    def __init__(self, bundle, max_bytes):
        self.source, self.max_bytes = bundle, max_bytes
        decisions = bundle.get("decisions", [])
        position, seen = {}, {}
        for index, row in enumerate(decisions):
            # Round-robin across outcomes; within one outcome the collector's
            # order (most recent first) is kept.
            nth = seen.get(row.get("outcome"), 0)
            seen[row.get("outcome")] = nth + 1
            outcome = OUTCOME_PRIORITY.index(row["outcome"]) if row.get("outcome") in OUTCOME_PRIORITY else len(OUTCOME_PRIORITY)
            position[index] = (nth, outcome)
        decision_rank = {row["id"]: rank for rank, row in enumerate(decisions[i] for i in _ranked(decisions, lambda r, i: position[i]))}
        self.decision_rank = decision_rank
        groups = bundle.get("statistics", {}).get("groups", [])
        history = lambda row, index: 0  # collector order: most recent first
        self.order = {
            "rule_executions": _ranked(bundle.get("rule_executions", []), lambda row, index: (
                row.get("outcome") == "no_hit", decision_rank.get(row.get("decision_id"), len(decision_rank)))),
            "ingestion_examples": _ranked(bundle.get("ingestion_examples", []), history),
            "decisions": _ranked(decisions, lambda row, index: position[index]),
            "investigator_reviews": _ranked(bundle.get("investigator_reviews", []), history),
            "prior_proposals": _ranked(bundle.get("prior_proposals", []), history),
            "monitor_signals": _ranked(bundle.get("monitor_signals", []), history),
            # Requested-revision feedback rows lead the list and must be answered.
            "feedback": _ranked(bundle.get("feedback", []), history),
            "statistics.groups": _ranked(groups, lambda row, index: row.get("period") != "analysis"),
        }
        outcomes = bundle.get("rule_outcomes") or {}
        for key in ("anomaly_bands", "rules", "scenarios"):
            # Collector order: most resolved cases, then cases, then hits.
            self.order["rule_outcomes." + key] = _ranked(outcomes.get(key, []), history)
        self.collected = {name: len(order) for name, order in self.order.items()}
        self.keep = dict(self.collected)
        requested = {row.get("feedback_id") for row in bundle.get("revision_requests", [])}
        self.minimum = {name: 0 for name in self.order}
        self.minimum["feedback"] = sum(1 for row in bundle.get("feedback", []) if row.get("id") in requested)
        self.omit_payloads = False
        self.collected_bytes = size(self.source)

    def rows(self, name):
        parent, child = _path(name)
        if child:
            return (self.source.get(parent) or {}).get(child, [])
        return self.source.get(name, [])

    def kept(self, name):
        keep = set(self.order[name][:self.keep[name]])
        return [row for index, row in enumerate(self.rows(name)) if index in keep]

    def _omit(self, rows, field, omitted):
        result = []
        for row in rows:
            if field in row and size(row[field]) > PAYLOAD_THRESHOLD_BYTES:
                omitted.append(size(row[field]))
                row = {**row, field: {"omitted": True, "reason": "evidence budget", "bytes": size(row[field])}}
            result.append(row)
        return result

    def build(self):
        bundle = dict(self.source)
        for name in self.order:
            parent, child = _path(name)
            if parent not in bundle:
                continue
            if child:
                bundle[parent] = {**bundle[parent], child: self.kept(name)}
            else:
                bundle[name] = self.kept(name)
        decisions = {row["id"] for row in bundle.get("decisions", [])}
        if "rule_executions" in bundle:
            bundle["rule_executions"] = [row for row in bundle["rule_executions"] if row.get("decision_id") in decisions]
        if "historical_iterations" in bundle:
            used = {row.get("scenario_iteration_id") for row in bundle.get("decisions", [])}
            bundle["historical_iterations"] = [row for row in bundle["historical_iterations"] if row["id"] in used]
            iterations = {row["id"] for row in bundle["historical_iterations"]}
            bundle["historical_rules"] = [row for row in bundle.get("historical_rules", []) if row.get("iteration_id") in iterations]
        if "feedback_proposals" in bundle:
            referenced = {(row.get("proposal_id"), row.get("revision")) for row in bundle.get("feedback", [])}
            bundle["feedback_proposals"] = [row for row in bundle["feedback_proposals"] if (row.get("proposal_id"), row.get("revision")) in referenced]
        omitted = []
        if self.omit_payloads:
            for name, field in PAYLOADS:
                counts = []
                if name in bundle:
                    bundle[name] = self._omit(bundle[name], field, counts)
                if counts:
                    omitted.append({"section": name, "field": field, "rows": len(counts), "bytes": sum(counts),
                                    "threshold_bytes": PAYLOAD_THRESHOLD_BYTES})
        sections = []
        for name in PRIORITY_ORDER:
            if name == "oversized_payloads":
                continue
            parent, child = _path(name)
            final = len((bundle.get(parent) or {}).get(child, [])) if child else len(bundle.get(name, []))
            if final != self.collected[name]:
                sections.append({"section": name, "collected": self.collected[name], "kept": final})
        trimmed = bool(sections or omitted)
        coverage = dict(bundle.get("coverage", {}))
        coverage["budget"] = {"max_bundle_bytes": self.max_bytes, "collected_bytes": self.collected_bytes, "trimmed": trimmed,
                              "priority_order": PRIORITY_ORDER, "sections": sections, "payloads_omitted": omitted}
        if trimmed:
            coverage["limitations"] = [*coverage.get("limitations", []), TRIM_LIMITATION]
        bundle["coverage"] = coverage
        bundle.pop("evidence_ids", None)
        bundle["evidence_ids"] = sorted(evidence_index(bundle, annotate=True))
        return bundle

    def fits(self):
        bundle = self.build()
        return size(bundle) <= self.max_bytes, bundle

    def reduce(self, name, floor):
        """Keep the largest row count >= floor that fits (size is monotonic in it)."""
        floor = max(floor, self.minimum[name])
        if self.keep[name] <= floor:
            return False
        high = self.keep[name]
        self.keep[name] = floor
        if not self.fits()[0]:
            return False
        low = floor  # fits at low; did not fit at the original high
        while high - low > 1:
            middle = (low + high) // 2
            self.keep[name] = middle
            if self.fits()[0]:
                low = middle
            else:
                high = middle
        self.keep[name] = low
        return True

    def grow(self, name):
        """Refill freed space: keep the largest row count that still fits."""
        low, high = self.keep[name], self.collected[name] + 1  # fits at low
        while high - low > 1:
            middle = (low + high) // 2
            self.keep[name] = middle
            if self.fits()[0]:
                low = middle
            else:
                high = middle
        self.keep[name] = low


def fit_bundle(bundle, max_bytes):
    """Return (bundle within max_bytes, budget note). Deterministic for equal input."""
    fitter = _Fitter(bundle, max_bytes)
    fits, result = fitter.fits()
    if fits:
        return result, result["coverage"]["budget"]
    history = ("investigator_reviews", "prior_proposals", "monitor_signals", "feedback")
    outcomes = ("rule_outcomes.anomaly_bands", "rule_outcomes.rules", "rule_outcomes.scenarios")
    phases = [("rule_executions", 0), "payloads", ("ingestion_examples", 12), ("decisions", 12),
              *((name, 10) for name in history), ("statistics.groups", 0),
              ("rule_outcomes.anomaly_bands", 10), ("rule_outcomes.rules", 20),
              ("ingestion_examples", 0), ("decisions", 0), *((name, 0) for name in history),
              *((name, 0) for name in outcomes)]
    for phase in phases:
        if phase == "payloads":
            fitter.omit_payloads = True
            if fitter.fits()[0]:
                break
            continue
        if fitter.reduce(*phase):
            break
    fits, result = fitter.fits()
    if fits:
        # A coarse step (a floor, or omitting payloads) can free more space
        # than needed; refill it, highest-priority section first.
        for name in reversed(PRIORITY_ORDER):
            if name in fitter.keep and fitter.keep[name] < fitter.collected[name]:
                fitter.grow(name)
        fits, result = fitter.fits()
    if not fits:
        raise BundleTooLarge(f"evidence bundle exceeds max_bundle_bytes ({max_bytes}) after trimming all optional content: "
                             f"the mandatory content (contract, active scenarios and rules, revision requests and the feedback they "
                             f"answer, statistics totals) needs {size(result)} bytes; raise max_bundle_bytes")
    return result, result["coverage"]["budget"]
