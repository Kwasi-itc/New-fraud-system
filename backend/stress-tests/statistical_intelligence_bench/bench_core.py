"""Pure logic for the statistical-intelligence benchmark harness.

Everything in this module is deterministic and free of network or database
access so that it can be unit tested without a running stack: the disposable
database guard, percentile and confidence-interval maths, the before/after
comparison verdict, schedules and report rendering.
"""

from __future__ import annotations

import hashlib
import json
import math
import re
import statistics
from dataclasses import asdict, dataclass, field
from typing import Any, Iterable, Sequence
from urllib.parse import unquote, urlsplit

# Same marker set as high_load_aggregates/run_benchmark.py (kept in sync by a
# unit test). This harness applies the markers more strictly: a marker must be a
# whole token of the *database name* (split on non-alphanumerics), not a
# substring anywhere in the URL. "latest", "contest" or a password of "test" do
# not qualify.
DISPOSABLE_MARKERS = ("disposable", "bench", "test", "tmp")

# Default added-latency budget from STATISTICAL_INTELLIGENCE_PLAN.md §1. It is a
# product-owner default that has not been agreed yet; reports label it as such.
DEFAULT_ADDED_P99_BUDGET_MS = 5.0

SCHEMA_VERSION = 1


class DisposableTargetError(SystemExit):
    """Raised when the target database is not provably disposable."""

    def __init__(self, message: str) -> None:
        super().__init__(f"REFUSING TO RUN: {message}")
        self.reason = message


def database_name_from_url(database_url: str) -> str:
    """Return the database name from a postgres:// or postgresql:// URL."""
    if not database_url or not database_url.strip():
        raise DisposableTargetError("no --database-url given; the harness needs the disposable database the services use")
    parts = urlsplit(database_url.strip())
    if parts.scheme not in ("postgres", "postgresql"):
        raise DisposableTargetError(
            f"database URL scheme '{parts.scheme or '(none)'}' is not postgres:// or postgresql://; "
            "key=value DSNs are not accepted because the database name must be unambiguous"
        )
    name = unquote(parts.path.lstrip("/"))
    if not name or "/" in name:
        raise DisposableTargetError("database URL has no single database name in its path")
    return name


def disposable_marker_in(db_name: str) -> str | None:
    tokens = [token for token in re.split(r"[^a-z0-9]+", db_name.lower()) if token]
    for marker in DISPOSABLE_MARKERS:
        if marker in tokens:
            return marker
    return None


def assert_disposable_database(database_url: str) -> str:
    """Validate the target and return its database name, or raise."""
    name = database_name_from_url(database_url)
    if disposable_marker_in(name) is None:
        raise DisposableTargetError(
            f"database '{name}' does not carry a disposable marker token "
            f"({', '.join(DISPOSABLE_MARKERS)}) in its name. Never run against the application database."
        )
    return name


def assert_connected_database_matches(expected_name: str, connected_name: str) -> None:
    """Guard against PGDATABASE overrides, poolers or aliases."""
    if connected_name.strip() != expected_name:
        raise DisposableTargetError(
            f"connected to database '{connected_name.strip()}' but the validated target is '{expected_name}'"
        )


def binding_preflight_verdict(api_tenant_ids: Iterable[str], db_tenant_ids: Iterable[str]) -> str:
    """Compare the data-model service's tenant list with core.tenants in the target DB.

    Returns "match" (non-empty and identical), "empty_ambiguous" (both empty; the
    binding is re-verified after the first write) or "mismatch" (refuse).
    """
    api_set = {item.strip().lower() for item in api_tenant_ids}
    db_set = {item.strip().lower() for item in db_tenant_ids}
    if api_set != db_set:
        return "mismatch"
    if not api_set:
        return "empty_ambiguous"
    return "match"


def percentile(sorted_values: Sequence[float], pct: float) -> float | None:
    """Linear-interpolation percentile (same definition as the existing harnesses)."""
    if not sorted_values:
        return None
    if not 0.0 <= pct <= 100.0:
        raise ValueError("pct must be within [0, 100]")
    position = (len(sorted_values) - 1) * (pct / 100.0)
    lower = math.floor(position)
    upper = math.ceil(position)
    if lower == upper:
        return float(sorted_values[lower])
    weight = position - lower
    return float(sorted_values[lower] + (sorted_values[upper] - sorted_values[lower]) * weight)


@dataclass(frozen=True)
class LatencySummary:
    count: int
    min_ms: float | None
    mean_ms: float | None
    p50_ms: float | None
    p95_ms: float | None
    p99_ms: float | None
    max_ms: float | None

    @classmethod
    def from_samples(cls, samples: Iterable[float]) -> "LatencySummary":
        ordered = sorted(samples)
        if not ordered:
            return cls(0, None, None, None, None, None, None)
        return cls(
            count=len(ordered),
            min_ms=round(ordered[0], 3),
            mean_ms=round(statistics.fmean(ordered), 3),
            p50_ms=round(percentile(ordered, 50), 3),
            p95_ms=round(percentile(ordered, 95), 3),
            p99_ms=round(percentile(ordered, 99), 3),
            max_ms=round(ordered[-1], 3),
        )


def quantile_confidence_interval(
    sorted_values: Sequence[float], q: float, confidence: float = 0.975
) -> tuple[float, float] | None:
    """Distribution-free confidence interval for the q-quantile.

    Uses the normal approximation to the binomial distribution of the rank of
    the true quantile. Returns None when the sample is too small for the
    approximation (n*q*(1-q) < 5), so callers report "insufficient samples"
    instead of a misleading interval.
    """
    n = len(sorted_values)
    if not 0.0 < q < 1.0:
        raise ValueError("q must be in (0, 1)")
    if n == 0 or n * q * (1.0 - q) < 5.0:
        return None
    z = statistics.NormalDist().inv_cdf(0.5 + confidence / 2.0)
    spread = z * math.sqrt(n * q * (1.0 - q))
    lo_rank = max(1, math.floor(n * q - spread))
    hi_rank = min(n, math.ceil(n * q + spread))
    return float(sorted_values[lo_rank - 1]), float(sorted_values[hi_rank - 1])


@dataclass(frozen=True)
class ArmComparison:
    baseline_label: str
    candidate_label: str
    baseline: LatencySummary
    candidate: LatencySummary
    delta_p50_ms: float | None
    delta_p95_ms: float | None
    delta_p99_ms: float | None
    delta_p99_ci_ms: tuple[float, float] | None
    budget_p99_ms: float
    budget_status: str
    verdict: str
    note: str


def _delta(a: float | None, b: float | None) -> float | None:
    if a is None or b is None:
        return None
    return round(b - a, 3)


def compare_arms(
    baseline_samples: Iterable[float],
    candidate_samples: Iterable[float],
    budget_p99_ms: float,
    baseline_label: str = "baseline",
    candidate_label: str = "candidate",
    budget_status: str = "default_not_agreed",
) -> ArmComparison:
    """Compare two latency samples and judge the p99 delta against a budget.

    The p99 delta interval is conservative: each arm gets a 97.5% quantile
    interval, so the difference interval has at least 95% joint coverage.

    Verdicts:
      within_budget        upper bound of the p99 delta <= budget
      exceeds_budget       lower bound of the p99 delta > budget
      inconclusive         the interval straddles the budget; run longer
      insufficient_samples too few samples for a p99 interval
    """
    base_sorted = sorted(baseline_samples)
    cand_sorted = sorted(candidate_samples)
    base = LatencySummary.from_samples(base_sorted)
    cand = LatencySummary.from_samples(cand_sorted)
    base_ci = quantile_confidence_interval(base_sorted, 0.99)
    cand_ci = quantile_confidence_interval(cand_sorted, 0.99)
    if base_ci is None or cand_ci is None:
        delta_ci = None
        verdict = "insufficient_samples"
        note = "Each arm needs at least 506 samples for a p99 interval; run longer or at higher concurrency."
    else:
        delta_ci = (round(cand_ci[0] - base_ci[1], 3), round(cand_ci[1] - base_ci[0], 3))
        if delta_ci[1] <= budget_p99_ms:
            verdict = "within_budget"
            note = "The whole p99-delta interval is at or below the budget."
        elif delta_ci[0] > budget_p99_ms:
            verdict = "exceeds_budget"
            note = "The whole p99-delta interval is above the budget."
        else:
            verdict = "inconclusive"
            note = "The p99-delta interval straddles the budget; collect more samples or reduce noise."
    return ArmComparison(
        baseline_label=baseline_label,
        candidate_label=candidate_label,
        baseline=base,
        candidate=cand,
        delta_p50_ms=_delta(base.p50_ms, cand.p50_ms),
        delta_p95_ms=_delta(base.p95_ms, cand.p95_ms),
        delta_p99_ms=_delta(base.p99_ms, cand.p99_ms),
        delta_p99_ci_ms=delta_ci,
        budget_p99_ms=budget_p99_ms,
        budget_status=budget_status,
        verdict=verdict,
        note=note,
    )


def comparison_to_dict(comparison: ArmComparison) -> dict[str, Any]:
    payload = asdict(comparison)
    if comparison.delta_p99_ci_ms is not None:
        payload["delta_p99_ci_ms"] = list(comparison.delta_p99_ci_ms)
    return payload


def interleaved_schedule(rounds: int) -> list[str]:
    """ABBA ordering repeated `rounds` times; cancels linear drift between arms."""
    if rounds <= 0:
        raise ValueError("rounds must be positive")
    return ["baseline", "candidate", "candidate", "baseline"] * rounds


def arrival_offsets(rate_per_second: float, duration_seconds: float) -> list[float]:
    """Open-loop arrival times (seconds from start) for a constant request rate."""
    if rate_per_second <= 0:
        raise ValueError("rate must be positive")
    if duration_seconds <= 0:
        raise ValueError("duration must be positive")
    total = int(math.floor(rate_per_second * duration_seconds))
    return [index / rate_per_second for index in range(total)]


# Evidence keys written per skipped execution (api.skipped_evidence_key): "skipped[<rule>]=<cause>".
SKIPPED_EVIDENCE = re.compile(r"^skipped\[(?P<rule>.*)\]=(?P<cause>.+)$")
# Legacy evidence keys (api before evaluation-semantics v3): "result[<rule>|<function>]=value|null".
# Only read from old result files; current runs do not write them.
RESULT_EVIDENCE = re.compile(r"^result\[(?P<rule>.*)\|(?P<function>[^|\]]+)\]=(?P<answer>value|null)$")


def is_rule_evidence_key(key: str) -> bool:
    """True for per-rule evidence keys (current skipped[...] or legacy result[...]), as opposed to detail counts."""
    return bool(SKIPPED_EVIDENCE.match(key) or RESULT_EVIDENCE.match(key))


def rule_evaluation_summary(rule_outcomes: dict[str, int], rule_names: Iterable[str],
                            evidence: dict[str, int] | None = None) -> dict[str, dict[str, Any]]:
    """Per rule: how many decisions evaluated it (hit or no_hit) versus skipped it on a null.

    `rule_outcomes` maps "<rule name>:<outcome>" to a count, as the workloads record them. A
    statistical rule that is mostly skipped mostly does not compare anything, so its latency is not
    the cost of the function: callers report `evaluated_fraction` beside every delta.

    Scenario iterations created by the harness are evaluation-semantics v3 drafts: a comparison on a
    statistic that answered null (missing history) is null and the rule is recorded `skipped` with
    the null's stored reason. With `evidence` (see api.skipped_evidence_key), `skipped_null_reasons`
    breaks the skipped count down by that reason, e.g. {"z_score:insufficient_history": 12}.

    Evidence from result files written before v3 carries "result[...]" keys instead (a comparison
    with a null operand answered false then, so the rule recorded no_hit); for those the legacy
    `function_results` / `value_fraction` breakdown is still produced so old files stay readable.
    """
    skipped_reasons: dict[str, dict[str, int]] = {}
    legacy: dict[str, dict[str, dict[str, int]]] = {}
    for key, count in (evidence or {}).items():
        match = SKIPPED_EVIDENCE.match(key)
        if match:
            per_rule = skipped_reasons.setdefault(match["rule"], {})
            per_rule[match["cause"]] = per_rule.get(match["cause"], 0) + int(count)
            continue
        match = RESULT_EVIDENCE.match(key)
        if match:
            per_function = legacy.setdefault(match["rule"], {}).setdefault(match["function"], {"value": 0, "null": 0})
            per_function[match["answer"]] += int(count)
    summary: dict[str, dict[str, Any]] = {}
    for name in rule_names:
        counts: dict[str, int] = {}
        for key, count in rule_outcomes.items():
            rule, _, outcome = key.rpartition(":")
            if rule == name:
                counts[outcome] = counts.get(outcome, 0) + int(count)
        total = sum(counts.values())
        evaluated = counts.get("hit", 0) + counts.get("no_hit", 0)
        skipped = counts.get("skipped", 0)
        summary[name] = {
            "decisions": total,
            "evaluated": evaluated,
            "hit": counts.get("hit", 0),
            "skipped": skipped,
            "other": {k: v for k, v in counts.items() if k not in ("hit", "no_hit", "skipped")},
            "evaluated_fraction": round(evaluated / total, 4) if total else None,
            "skipped_fraction": round(skipped / total, 4) if total else None,
        }
        if evidence is not None and (skipped or name in skipped_reasons):
            summary[name]["skipped_null_reasons"] = dict(sorted(skipped_reasons.get(name, {}).items()))
        if name in legacy:
            summary[name]["function_results"] = {
                function: {**answers, "value_fraction": round(answers["value"] / total, 4) if total else None}
                for function, answers in sorted(legacy[name].items())
            }
    return summary


def paired_round_deltas(blocks: Sequence[dict[str, Any]]) -> list[float | None]:
    """Per ABBA round, mean candidate block p99 minus mean baseline block p99 (ms).

    The pooled-sample interval of compare_arms understates block-to-block noise; the paired rounds
    show it. A round with a block that has no p99 yields None.
    """
    deltas: list[float | None] = []
    for start in range(0, len(blocks) - len(blocks) % 4, 4):
        arms: dict[str, list[float]] = {"baseline": [], "candidate": []}
        complete = True
        for block in blocks[start:start + 4]:
            value = block.get("p99_ms")
            if not isinstance(value, (int, float)) or block.get("arm") not in arms:
                complete = False
                break
            arms[block["arm"]].append(float(value))
        if not complete or not arms["baseline"] or not arms["candidate"]:
            deltas.append(None)
            continue
        deltas.append(round(statistics.fmean(arms["candidate"]) - statistics.fmean(arms["baseline"]), 3))
    return deltas


def budget_verdict(harness_verdict: str | None, paired_deltas: Sequence[float | None], budget_ms: float) -> str:
    """The Phase 3 verdict rule (results/phase3/SUMMARY.md "Verdict rule") for one comparison level.

    met: the harness Δp99 interval is within budget and every paired round is within budget;
    not_met: the whole harness interval is above the budget; not_determinable: anything else.
    """
    if harness_verdict == "exceeds_budget":
        return "not_met"
    if (harness_verdict == "within_budget" and paired_deltas
            and all(delta is not None and delta <= budget_ms for delta in paired_deltas)):
        return "met"
    return "not_determinable"


def combined_budget_verdict(verdicts: Sequence[str]) -> str:
    """Across repetitions: met / not_met only when every repetition agrees."""
    if verdicts and all(item == "met" for item in verdicts):
        return "met"
    if verdicts and all(item == "not_met" for item in verdicts):
        return "not_met"
    return "not_determinable"


def parse_positive_int_list(raw: str, option: str) -> list[int]:
    values: list[int] = []
    for part in raw.split(","):
        part = part.strip()
        if not part:
            continue
        try:
            value = int(part)
        except ValueError as exc:
            raise ValueError(f"{option}: '{part}' is not an integer") from exc
        if value <= 0:
            raise ValueError(f"{option}: values must be positive, got {value}")
        values.append(value)
    if not values:
        raise ValueError(f"{option}: at least one value is required")
    return values


def parse_feature_flags(items: Iterable[str]) -> dict[str, str]:
    flags: dict[str, str] = {}
    for item in items:
        if "=" not in item:
            raise ValueError(f"--feature-flag expects NAME=VALUE, got '{item}'")
        name, value = item.split("=", 1)
        name = name.strip()
        if not re.fullmatch(r"[A-Za-z_][A-Za-z0-9_.-]*", name):
            raise ValueError(f"--feature-flag name '{name}' is not a valid identifier")
        flags[name] = value.strip()
    return flags


class LocalPathRedactor:
    """Removes machine-identifying values from documents before they are written.

    Result files are committed, so they must not carry the operator's home directory, user name or
    host name. Absolute locations are rewritten to placeholders that keep what helps reproduction:
    paths inside the repository become ``<repo>/<relative path>`` and anything else under the home
    directory becomes ``<home>/<relative path>``. A path under a temporary/scratch root becomes
    ``<scratch>/<last component>``: the directories in between are session- and machine-specific
    (they can embed a mangled project path or a uid) and do not help reproduce a run. Remaining
    whole-word occurrences of the user or host name become ``<user>`` / ``<host>``.

    Pure: the caller supplies the machine values (see ``run_bench.local_path_redactor``), so the
    behaviour is unit tested without depending on the machine running the tests.
    """

    # A prefix only counts when it starts a path: at the start of the string or after a separator
    # (whitespace, '=', ':', quotes, brackets, ','), and ends at a path boundary. This keeps "/tmp"
    # from matching inside "/home/x/tmpdir" or "<home>/work/tmp".
    _BEFORE = r"(?:^|(?<=[\s=:'\"(\[,]))"
    _AFTER = r"(?=/|$|[\s'\"),\]:;])"
    _REST = r"(?:/[^\s'\"(),\[\]:;]*)?"

    def __init__(self, *, repo_root: str | None, scratch_dirs: Iterable[str] = (), home: str | None = None,
                 user_names: Iterable[str] = (), host_names: Iterable[str] = ()) -> None:
        prefixes: dict[str, str] = {}
        for path in scratch_dirs:
            self._add_prefix(prefixes, path, "<scratch>")
        if home:
            self._add_prefix(prefixes, home, "<home>")
        # Added last so it wins when the repository itself is a scratch or home directory.
        if repo_root:
            self._add_prefix(prefixes, repo_root, "<repo>")
        # Longest prefix first, so the most specific location is used (a repository under the home
        # directory becomes <repo>/..., not <home>/...).
        self._prefixes: list[tuple[re.Pattern[str], Any]] = []
        for prefix, placeholder in sorted(prefixes.items(), key=lambda item: len(item[0]), reverse=True):
            if placeholder == "<scratch>":
                pattern = re.compile(self._BEFORE + re.escape(prefix) + self._REST + self._AFTER)
                self._prefixes.append((pattern, self._scratch_replacement(len(prefix))))
            else:
                self._prefixes.append((re.compile(self._BEFORE + re.escape(prefix) + self._AFTER), placeholder))
        names: list[tuple[str, str]] = []
        for name in user_names:
            if name and len(name) >= 3:
                names.append((name, "<user>"))
        for name in host_names:
            if name and len(name) >= 3:
                names.append((name, "<host>"))
        names.sort(key=lambda item: len(item[0]), reverse=True)
        self._names = [(re.compile(r"(?<![A-Za-z0-9_])" + re.escape(name) + r"(?![A-Za-z0-9_])", re.IGNORECASE), placeholder)
                       for name, placeholder in names]

    @staticmethod
    def _scratch_replacement(prefix_length: int) -> Any:
        def replace(match: re.Match[str]) -> str:
            rest = match.group(0)[prefix_length:].strip("/")
            return "<scratch>/" + rest.rsplit("/", 1)[-1] if rest else "<scratch>"
        return replace

    @staticmethod
    def _add_prefix(prefixes: dict[str, str], path: str, placeholder: str) -> None:
        cleaned = path.rstrip("/")
        # Never treat "/" (or an empty value) as a prefix: it would rewrite every absolute path.
        if cleaned and cleaned != "/" and cleaned.startswith("/"):
            prefixes[cleaned] = placeholder

    def redact_text(self, text: str) -> str:
        for pattern, placeholder in self._prefixes:
            text = pattern.sub(placeholder, text)
        for pattern, placeholder in self._names:
            text = pattern.sub(placeholder, text)
        return text

    def redact(self, value: Any) -> Any:
        """Return a copy of a JSON-like value with every string (keys included) redacted; order is kept."""
        if isinstance(value, str):
            return self.redact_text(value)
        if isinstance(value, dict):
            return {self.redact(key) if isinstance(key, str) else key: self.redact(item) for key, item in value.items()}
        if isinstance(value, (list, tuple)):
            return [self.redact(item) for item in value]
        return value


def fingerprint(payload: Any) -> str:
    encoded = json.dumps(payload, sort_keys=True, separators=(",", ":"), default=str).encode("utf-8")
    return hashlib.sha256(encoded).hexdigest()[:16]


# Version of the comparable-config fingerprint written as `comparable_config_fingerprint_version`.
#   1 (files without the field): included the rule formulas with the run's randomly named table
#     (api_requests_<random>), so two runs of the same configuration on fresh tenants never matched
#     (false "mixes fingerprints" warnings). Recorded values are kept as they are.
#   2: formulas use the ${object_type} placeholder instead of the table name, and every workload,
#     variant and run-profile parameter that changes what is measured is included.
FINGERPRINT_VERSION = 2


def fingerprint_version(doc: dict[str, Any]) -> int:
    return int(doc.get("comparable_config_fingerprint_version") or 1)


def fingerprint_warnings(group: str, docs: Sequence[dict[str, Any]]) -> list[str]:
    """Warnings for one aggregate group whose runs do not share one comparable configuration."""
    prints = sorted({str(doc.get("comparable_config_fingerprint")) for doc in docs})
    if len(prints) <= 1:
        return []
    versions = sorted({fingerprint_version(doc) for doc in docs})
    if versions == [1]:
        return [f"group {group}: fingerprints {prints} were recorded before fingerprint version 2; version 1 "
                "included the per-run random table name, so repeated runs on fresh tenants never match. "
                "Compare the recorded commands (environment.command) instead."]
    if len(versions) > 1:
        return [f"group {group} mixes fingerprint versions {versions} ({prints}); version 1 fingerprints cannot "
                "match version 2 ones. Compare the recorded commands (environment.command) instead."]
    return [f"group {group} mixes comparable-config fingerprints {prints}"]


@dataclass
class ErrorTally:
    """Counts failures by category and keeps a few examples. Nothing is dropped silently."""

    counts: dict[str, int] = field(default_factory=dict)
    examples: list[str] = field(default_factory=list)
    max_examples: int = 10

    def add(self, category: str, detail: str) -> None:
        self.counts[category] = self.counts.get(category, 0) + 1
        if len(self.examples) < self.max_examples:
            self.examples.append(f"{category}: {detail[:500]}")

    @property
    def total(self) -> int:
        return sum(self.counts.values())

    def merge(self, other: "ErrorTally") -> None:
        for key, value in other.counts.items():
            self.counts[key] = self.counts.get(key, 0) + value
        for example in other.examples:
            if len(self.examples) < self.max_examples:
                self.examples.append(example)

    def to_dict(self) -> dict[str, Any]:
        return {"total": self.total, "by_category": dict(sorted(self.counts.items())), "examples": list(self.examples)}


def _fmt(value: Any) -> str:
    if value is None:
        return "n/a"
    if isinstance(value, float):
        return f"{value:.2f}"
    return str(value)


def render_markdown_summary(results: dict[str, Any]) -> str:
    """Short human summary of a results document (the JSON stays authoritative)."""
    env = results.get("environment", {})
    db = env.get("database", {})
    lines = [
        f"# Statistical Intelligence Benchmark — {results.get('run_label', 'run')}",
        "",
        f"- Generated: `{results.get('generated_at')}`",
        f"- Git: `{env.get('git_sha')}` (uncommitted files under service dirs in the working tree: {len(env.get('dirty_service_paths') or [])}); "
        f"service build label: `{env.get('service_build_label')}`",
        f"- Auth: `{env.get('auth', {}).get('mode')}`; hot-path principal `{env.get('auth', {}).get('hot_path_principal')}`",
        f"- Database: `{db.get('name')}` — PostgreSQL `{db.get('server_version')}`, size `{db.get('size_pretty')}`, "
        f"`max_connections={db.get('max_connections')}`, `shared_buffers={db.get('shared_buffers')}`",
        f"- Tenant table rows at start: `{results.get('dataset', {}).get('rows_at_start')}`; feature flags: `{env.get('feature_flags') or {}}`",
        f"- Client: `{env.get('platform')}`, {env.get('cpu_count')} CPUs, Python `{env.get('python_version')}`",
        f"- Added-latency budget: p99 ≤ `{results.get('budget', {}).get('added_p99_ms')}` ms "
        f"({results.get('budget', {}).get('status')})",
        "",
    ]
    workloads = results.get("workloads", {})
    decision = workloads.get("decision_path")
    if decision:
        lines += [
            "## Decision path (closed loop)",
            "",
            "| Concurrency | OK | Errors | Throughput (dec/s) | p50 | p95 | p99 | max | Client CPU % |",
            "| ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: |",
        ]
        for level in decision.get("levels", []):
            lat = level["latency_ms"]
            lines.append(
                f"| {level['concurrency']} | {level['successes']} | {level['errors']['total']} | {_fmt(level['throughput_per_s'])} | "
                f"{_fmt(lat['p50_ms'])} | {_fmt(lat['p95_ms'])} | {_fmt(lat['p99_ms'])} | {_fmt(lat['max_ms'])} | {_fmt(level.get('client_cpu_pct'))} |"
            )
        lines.append("")
    ingest = workloads.get("batch_ingest")
    if ingest:
        lines += [
            "## Batch ingest",
            "",
            "| Concurrency | Batch size | Rows accepted | Errors | Rows/s | Batch p50 | Batch p95 | Batch p99 |",
            "| ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: |",
        ]
        for level in ingest.get("levels", []):
            lat = level["batch_latency_ms"]
            lines.append(
                f"| {level['concurrency']} | {level['batch_size']} | {level['rows_accepted']} | {level['errors']['total']} | "
                f"{_fmt(level['rows_per_s'])} | {_fmt(lat['p50_ms'])} | {_fmt(lat['p95_ms'])} | {_fmt(lat['p99_ms'])} |"
            )
        lines.append("")
        backlog_levels = [level for level in ingest.get("levels", []) if "worker_backlog" in level]
        if backlog_levels:
            lines += [
                "Worker backlog after each level (rollup deltas not yet applied, dirty profile entities not yet refreshed):",
                "",
                "| Concurrency | Initial backlog | Drained | Seconds to drain |",
                "| ---: | :--- | :--- | ---: |",
            ]
            for level in backlog_levels:
                backlog = level["worker_backlog"]
                lines.append(f"| {level['concurrency']} | `{backlog['initial']}` | {backlog['drained']} | {_fmt(backlog['drain_seconds'])} |")
            lines.append("")
    request_level = workloads.get("request_level")
    if request_level:
        lines += [
            "## Request-level scenario (open loop, one decision per API request)",
            "",
            "| Target rate/s | Achieved dec/s | Attempted | OK | Errors | Dropped | Decision p50 | p95 | p99 | Ingest p99 | End-to-end p99 |",
            "| ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: |",
        ]
        for level in request_level.get("levels", []):
            dec = level["decision_latency_ms"]
            lines.append(
                f"| {_fmt(level['target_rate_per_s'])} | {_fmt(level['achieved_decisions_per_s'])} | {level['attempted']} | {level['successes']} | "
                f"{level['errors']['total']} | {level['dropped']} | {_fmt(dec['p50_ms'])} | {_fmt(dec['p95_ms'])} | {_fmt(dec['p99_ms'])} | "
                f"{_fmt(level['ingest_latency_ms']['p99_ms'])} | {_fmt(level['end_to_end_latency_ms']['p99_ms'])} |"
            )
        lines.append("")
    tier1 = workloads.get("tier1_compare")
    if tier1:
        lines += [
            f"## Tier-1 point read comparison — variant `{tier1.get('variant', {}).get('name')}`",
            "",
            "| Concurrency | Baseline p99 | Candidate p99 | Δp50 | Δp95 | Δp99 | Δp99 interval | Verdict |",
            "| ---: | ---: | ---: | ---: | ---: | ---: | :--- | :--- |",
        ]
        for level in tier1.get("levels", []):
            cmp = level["comparison"]
            ci = cmp.get("delta_p99_ci_ms")
            ci_text = f"[{_fmt(ci[0])}, {_fmt(ci[1])}]" if ci else "n/a"
            lines.append(
                f"| {level['concurrency']} | {_fmt(cmp['baseline']['p99_ms'])} | {_fmt(cmp['candidate']['p99_ms'])} | "
                f"{_fmt(cmp['delta_p50_ms'])} | {_fmt(cmp['delta_p95_ms'])} | {_fmt(cmp['delta_p99_ms'])} | {ci_text} | `{cmp['verdict']}` |"
            )
        lines.append("")
    for entry in (workloads.get("variant_compare") or {}).get("variants", []):
        lines += _render_comparison_section(entry)
    explains = results.get("explains", [])
    if explains:
        lines += [
            "## EXPLAIN (ANALYZE, BUFFERS)",
            "",
            "| Phase | Query | Sample | Plan nodes | Exec ms | Shared hit | Shared read |",
            "| :--- | :--- | :--- | :--- | ---: | ---: | ---: |",
        ]
        for item in explains:
            if item.get("error"):
                lines.append(f"| {item.get('phase')} | `{item.get('name')}` | {item.get('sample')} | error: {item['error'][:80]} | | | |")
                continue
            lines.append(
                f"| {item.get('phase')} | `{item.get('name')}` | {item.get('sample')} | {' → '.join(item.get('node_types', [])[:4])} | "
                f"{_fmt(item.get('execution_time_ms'))} | {item.get('shared_hit_blocks')} | {item.get('shared_read_blocks')} |"
            )
        lines.append("")
    warnings = results.get("warnings") or []
    if warnings:
        lines += ["## Warnings", ""] + [f"- {warning}" for warning in warnings] + [""]
    return "\n".join(lines) + "\n"


# (workload, level field, [(metric name, path into the level)])
_AGGREGATE_METRICS: list[tuple[str, str, list[tuple[str, tuple[str, ...]]]]] = [
    ("decision_path", "concurrency", [
        ("throughput_per_s", ("throughput_per_s",)), ("p50_ms", ("latency_ms", "p50_ms")),
        ("p95_ms", ("latency_ms", "p95_ms")), ("p99_ms", ("latency_ms", "p99_ms")), ("errors", ("errors", "total")),
    ]),
    ("request_level", "target_rate_per_s", [
        ("achieved_decisions_per_s", ("achieved_decisions_per_s",)), ("dropped", ("dropped",)),
        ("decision_p50_ms", ("decision_latency_ms", "p50_ms")), ("decision_p95_ms", ("decision_latency_ms", "p95_ms")),
        ("decision_p99_ms", ("decision_latency_ms", "p99_ms")), ("end_to_end_p99_ms", ("end_to_end_latency_ms", "p99_ms")),
        ("errors", ("errors", "total")),
    ]),
    ("batch_ingest", "concurrency", [
        ("rows_per_s", ("rows_per_s",)), ("batch_p50_ms", ("batch_latency_ms", "p50_ms")),
        ("batch_p99_ms", ("batch_latency_ms", "p99_ms")), ("errors", ("errors", "total")),
        ("rows_accepted", ("rows_accepted",)),
    ]),
]


def _dig(value: Any, path: tuple[str, ...]) -> Any:
    for key in path:
        if not isinstance(value, dict) or key not in value:
            return None
        value = value[key]
    return value


def comparison_entries(doc: dict[str, Any]) -> list[dict[str, Any]]:
    """Every rule-variant comparison in a result file (`tier1_compare`, or `variant_compare` with several)."""
    workloads = doc.get("workloads", {}) or {}
    entries = [workloads["tier1_compare"]] if workloads.get("tier1_compare") else []
    entries += list((workloads.get("variant_compare") or {}).get("variants", []))
    return entries


def _comparison_level_metrics(level: dict[str, Any]) -> dict[str, float]:
    cmp = level.get("comparison") or {}
    metrics: dict[str, Any] = {
        "baseline_p99_ms": _dig(cmp, ("baseline", "p99_ms")), "candidate_p99_ms": _dig(cmp, ("candidate", "p99_ms")),
        "delta_p50_ms": cmp.get("delta_p50_ms"), "delta_p99_ms": cmp.get("delta_p99_ms"),
    }
    ci = cmp.get("delta_p99_ci_ms")
    if isinstance(ci, list) and len(ci) == 2:
        metrics["delta_p99_ci_low_ms"], metrics["delta_p99_ci_high_ms"] = ci
    paired = [d for d in paired_round_deltas(level.get("blocks") or []) if d is not None]
    if paired:
        metrics["paired_round_delta_p99_max_ms"] = max(paired)
    errors = level.get("errors") or {}
    metrics["errors"] = sum(int((errors.get(arm) or {}).get("total", 0)) for arm in ("baseline", "candidate"))
    fractions = [item.get("evaluated_fraction") for item in ((level.get("slot_rule_evaluation") or {}).get("candidate") or {}).values()]
    fractions = [f for f in fractions if isinstance(f, (int, float))]
    if fractions:
        metrics["candidate_slot_min_evaluated_fraction"] = min(fractions)
    return {key: float(value) for key, value in metrics.items() if isinstance(value, (int, float))}


def aggregate_runs(groups: dict[str, list[dict[str, Any]]]) -> dict[str, Any]:
    """Median and range of each headline metric across repeated runs, per group (e.g. per build).

    Laptop runs are noisy; a single run is not evidence. Each metric lists every run's value so the
    spread is visible, plus median, min and max. Metrics missing from a run are left out of its list.

    Rule-variant comparisons appear as workload "tier1_compare:<variant>" and also get `verdicts`:
    per level, each run's budget_verdict (Phase 3 verdict rule) and the combined verdict.
    """
    out: dict[str, Any] = {}
    for group, docs in groups.items():
        values: dict[tuple[str, Any, str], list[float]] = {}
        verdicts: dict[tuple[str, Any], list[str]] = {}
        budgets: set[float] = set()
        for doc in docs:
            for workload, level_key, metrics in _AGGREGATE_METRICS:
                for level in (doc.get("workloads", {}).get(workload) or {}).get("levels", []):
                    for metric, path in metrics:
                        value = _dig(level, path)
                        if isinstance(value, (int, float)):
                            values.setdefault((workload, level.get(level_key), metric), []).append(float(value))
            budget = float(_dig(doc, ("budget", "added_p99_ms")) or DEFAULT_ADDED_P99_BUDGET_MS)
            for entry in comparison_entries(doc):
                workload = f"tier1_compare:{(entry.get('variant') or {}).get('name')}"
                for level in entry.get("levels", []):
                    for metric, value in _comparison_level_metrics(level).items():
                        values.setdefault((workload, level.get("concurrency"), metric), []).append(value)
                    harness = (level.get("comparison") or {}).get("verdict")
                    verdicts.setdefault((workload, level.get("concurrency")), []).append(
                        budget_verdict(harness, paired_round_deltas(level.get("blocks") or []), budget))
                    budgets.add(budget)
        rows = []
        for (workload, level, metric), items in values.items():
            rows.append({"workload": workload, "level": level, "metric": metric, "values": items, "runs": len(items),
                         "median": round(statistics.median(items), 3), "min": round(min(items), 3), "max": round(max(items), 3)})
        out[group] = {"runs": [doc.get("run_label") for doc in docs],
                      "git_shas": sorted({str(doc.get("environment", {}).get("service_build_label")) for doc in docs}),
                      "fingerprints": sorted({str(doc.get("comparable_config_fingerprint")) for doc in docs}),
                      "fingerprint_versions": sorted({fingerprint_version(doc) for doc in docs}),
                      "metrics": rows}
        if verdicts:
            out[group]["budget_p99_ms"] = sorted(budgets)
            out[group]["verdicts"] = [{"workload": workload, "level": level, "per_run": items,
                                       "combined": combined_budget_verdict(items)}
                                      for (workload, level), items in verdicts.items()]
    return {"schema_version": SCHEMA_VERSION, "harness": "statistical_intelligence_bench", "aggregate": out}


def render_aggregate_markdown(result: dict[str, Any]) -> str:
    groups = list(result["aggregate"])
    keys: list[tuple[str, Any, str]] = []
    cells: dict[tuple[str, Any, str, str], dict[str, Any]] = {}
    for group in groups:
        for row in result["aggregate"][group]["metrics"]:
            key = (row["workload"], row["level"], row["metric"])
            if key not in keys:
                keys.append(key)
            cells[(*key, group)] = row
    lines = ["# Aggregate of repeated runs (median [min – max], n runs)", ""]
    for group in groups:
        lines.append(f"- `{group}`: {', '.join(str(r) for r in result['aggregate'][group]['runs'])}")
    lines += ["", "| Workload | Level | Metric | " + " | ".join(groups) + " |", "| :--- | ---: | :--- |" + " ---: |" * len(groups)]
    for key in keys:
        row_cells = []
        for group in groups:
            item = cells.get((*key, group))
            row_cells.append(f"{_fmt(item['median'])} [{_fmt(item['min'])} – {_fmt(item['max'])}], n={item['runs']}" if item else "n/a")
        lines.append(f"| {key[0]} | {_fmt(key[1])} | {key[2]} | " + " | ".join(row_cells) + " |")
    verdict_rows = [(group, item) for group in groups for item in result["aggregate"][group].get("verdicts", [])]
    if verdict_rows:
        lines += ["", "## Budget verdicts (Phase 3 rule: harness interval and every paired round within budget)", "",
                  "| Group | Comparison | Level | Per run | Combined |", "| :--- | :--- | ---: | :--- | :--- |"]
        for group, item in verdict_rows:
            lines.append(f"| {group} | {item['workload']} | {_fmt(item['level'])} | {', '.join(item['per_run'])} | "
                         f"**{item['combined']}** |")
    return "\n".join(lines) + "\n"


def _render_comparison_section(entry: dict[str, Any]) -> list[str]:
    variant = entry.get("variant", {})
    lines = [
        f"## Variant comparison — `{variant.get('name')}` ({entry.get('evaluation_mode', 'inline')} evaluation)",
        "",
        "| Concurrency | Baseline p50 / p95 / p99 | Candidate p50 / p95 / p99 | Δp50 | Δp95 | Δp99 | Δp99 interval | Verdict | Slot rule evaluated (candidate) |",
        "| ---: | :--- | :--- | ---: | ---: | ---: | :--- | :--- | :--- |",
    ]
    for level in entry.get("levels", []):
        cmp = level["comparison"]
        ci = cmp.get("delta_p99_ci_ms")
        ci_text = f"[{_fmt(ci[0])}, {_fmt(ci[1])}]" if ci else "n/a"
        b, c = cmp["baseline"], cmp["candidate"]
        evaluation = (level.get("slot_rule_evaluation") or {}).get("candidate", {})
        eval_text = "; ".join(
            f"{name}: {_fmt(item.get('evaluated_fraction'))}"
            + "".join(f", skipped {reason} ×{count}" for reason, count in (item.get("skipped_null_reasons") or {}).items())
            # Result files written before evaluation-semantics v3 carry function_results instead.
            + "".join(f", {function} valued {_fmt(answers.get('value_fraction'))}"
                      for function, answers in (item.get("function_results") or {}).items())
            for name, item in evaluation.items()) or "n/a"
        lines.append(
            f"| {level['concurrency']} | {_fmt(b['p50_ms'])} / {_fmt(b['p95_ms'])} / {_fmt(b['p99_ms'])} | "
            f"{_fmt(c['p50_ms'])} / {_fmt(c['p95_ms'])} / {_fmt(c['p99_ms'])} | {_fmt(cmp['delta_p50_ms'])} | "
            f"{_fmt(cmp['delta_p95_ms'])} | {_fmt(cmp['delta_p99_ms'])} | {ci_text} | `{cmp['verdict']}` | {eval_text} |"
        )
    lines.append("")
    for level in entry.get("levels", []):
        evidence = (level.get("evidence") or {}).get("candidate")
        details = {key: count for key, count in (evidence or {}).items() if not is_rule_evidence_key(key)}
        if details:
            lines.append(f"- c={level['concurrency']} candidate evidence details: `{details}`")
    lines.append("")
    return lines


def summarize_explain_plan(payload: dict[str, Any]) -> dict[str, Any]:
    """Extract comparable figures from one EXPLAIN (FORMAT JSON) document."""
    plan = payload["Plan"]
    node_types: list[str] = []
    heap_fetches = 0
    stack = [plan]
    while stack:
        node = stack.pop(0)
        node_types.append(node.get("Node Type", "Unknown"))
        heap_fetches += int(node.get("Heap Fetches", 0) or 0)
        stack.extend(node.get("Plans", []))
    return {
        "node_types": node_types,
        "index_names": sorted({n for n in _collect(plan, "Index Name")}),
        "execution_time_ms": round(float(payload.get("Execution Time", 0.0)), 3),
        "planning_time_ms": round(float(payload.get("Planning Time", 0.0)), 3),
        "heap_fetches": heap_fetches,
        # The top node already carries cumulative buffer counts for its subtree.
        "shared_hit_blocks": int(plan.get("Shared Hit Blocks", 0) or 0),
        "shared_read_blocks": int(plan.get("Shared Read Blocks", 0) or 0),
        "actual_rows": plan.get("Actual Rows"),
    }


def _collect(plan: dict[str, Any], key: str) -> list[str]:
    found: list[str] = []
    if key in plan:
        found.append(str(plan[key]))
    for child in plan.get("Plans", []):
        found.extend(_collect(child, key))
    return found
