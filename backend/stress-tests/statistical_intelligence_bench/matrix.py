"""The full Phase 3 benchmark matrix as one command, against an existing stack.

`run_bench.py matrix` plans and runs, in order, with N repetitions (default 3):

  item1  the Phase 0 workload (decision_path, request_level, batch_ingest) on a fresh tenant per run;
  item3  batch-ingest overhead of statistical definitions: a fresh tenant without definitions and
         one with the profile and seen-value set, alternating which goes first, with worker-backlog
         drain measurement;
  item2  every Phase 3 statistical variant as an ABBA tier1_compare at the profile's concurrency
         levels (server: c=1/50/200), all on one prepared tenant (one `--setup-only` step), the
         variant order rotated per repetition.

Each step is a separate `run_bench.py run` process (its own result JSON/Markdown, as when run by
hand). Afterwards the results are aggregated per group (item1; item2_<variant>; item3_without and
item3_with) with the Phase 3 verdict rule, and a manifest records every step's status.

Connection settings come from the environment, exactly as for `run`, and are passed to the child
processes through the environment only (never on their command lines, which are recorded in the
result files): SI_BENCH_DATABASE_URL, DATA_MODEL_URL, INGESTION_URL, DECISION_ENGINE_URL, and
SI_BENCH_TOKEN_COMMAND (+ SI_BENCH_TENANT_SETUP_COMMAND) or PLATFORM_ACCESS_TOKEN; optionally
SI_BENCH_PSQL_CONTAINER and SI_BENCH_SERVICE_BUILD.

Nothing here talks to the network or the database itself; `--dry-run` prints the plan only.
"""

from __future__ import annotations

import argparse
import json
import os
import subprocess
import sys
import time
from dataclasses import asdict, dataclass, field
from datetime import datetime, timezone
from pathlib import Path
from typing import Any, Iterable, Sequence

HERE = Path(__file__).resolve().parent

ITEMS = ("item1", "item2", "item3")
PHASE3_VARIANTS = (
    "phase3_risk_signals",
    "phase3_profile_zscore_percentile",
    "phase3_is_novel",
    "phase3_is_novel_ingested_first",
    "phase3_ratio_to_baseline",
    "phase3_ratio_to_baseline_isolated",
    "phase3_combined",
)
MIN_REPETITIONS_FOR_VERDICTS = 3

# Data shapes of the recorded laptop Phase 3 runs (results/phase3/SUMMARY.md), so server results
# line up with them item by item. Measurement lengths and levels come from the run profile.
ITEM1_ARGS = ("--workloads", "decision_path,request_level,batch_ingest", "--history-rows", "100000", "--keys", "2000")
ITEM2_SETUP_ARGS = ("--workloads", "tier1_compare", "--extended-fields", "--profile", "--seen-set",
                    "--risk-signal-subjects", "1000", "--background-tenants", "4", "--background-history-rows", "25000",
                    "--history-rows", "200000", "--keys", "5000")
ITEM3_ARGS = ("--workloads", "batch_ingest", "--history-rows", "100000", "--keys", "2000", "--extended-fields",
              "--measure-worker-backlog")
ITEM3_DEFINITIONS = ("--profile", "--seen-set")

CONNECTION_ENV = ("SI_BENCH_DATABASE_URL", "DATA_MODEL_URL", "INGESTION_URL", "DECISION_ENGINE_URL")
ROLLUP_FLAG = "ENABLE_ROLLUP_AGGREGATES"


@dataclass(frozen=True)
class Step:
    item: str
    label: str
    argv: tuple[str, ...]  # options after `run`
    output_dir: str  # relative to the matrix directory
    group: str | None = None  # aggregate group; None for the setup step
    depends_on: str | None = None  # label of a step that must have succeeded


@dataclass
class StepResult:
    label: str
    status: str  # succeeded | failed | skipped_dependency_failed | reused | planned
    result_file: str | None = None
    returncode: int | None = None
    seconds: float | None = None


@dataclass
class MatrixPlan:
    run_profile: str
    repetitions: int
    items: tuple[str, ...]
    variants: tuple[str, ...]
    steps: list[Step] = field(default_factory=list)


def short_variant(name: str) -> str:
    return name.removeprefix("phase3_")


def plan_matrix(*, run_profile: str, repetitions: int, items: Sequence[str], variants: Sequence[str],
                variants_dir: Path, feature_flags: Sequence[str], service_build: str | None) -> MatrixPlan:
    """The ordered steps of the matrix. Pure: labels and arguments are deterministic, so a resumed
    matrix finds the results of steps that already ran."""
    if repetitions < 1:
        raise ValueError("--repetitions must be at least 1")
    unknown = sorted(set(items) - set(ITEMS))
    if unknown or not items:
        raise ValueError(f"--items: unknown or empty selection {unknown}; choose from {', '.join(ITEMS)}")
    if "item2" in items and not variants:
        raise ValueError("--variants: at least one variant is needed for item2")
    common: list[str] = ["--run-profile", run_profile]
    for flag in feature_flags:
        common += ["--feature-flag", flag]
    if service_build:
        common += ["--service-build", service_build]
    plan = MatrixPlan(run_profile, repetitions, tuple(item for item in ITEMS if item in items), tuple(variants))

    def step(item: str, label: str, args: Iterable[str], output_dir: str, group: str | None, depends_on: str | None = None) -> None:
        plan.steps.append(Step(item, label, (*args, "--label", label, *common), output_dir, group, depends_on))

    for rep in range(1, repetitions + 1):
        if "item1" in items:
            step("item1", f"p3_item1_r{rep}", ITEM1_ARGS, "item1", "item1")
        if "item3" in items:
            arms = [("without", ITEM3_ARGS), ("with", (*ITEM3_ARGS, *ITEM3_DEFINITIONS))]
            if rep % 2 == 0:  # alternate the order so drift does not favour one arm
                arms.reverse()
            for arm, args in arms:
                step("item3", f"p3_ingest_{arm}_r{rep}", args, "item3", f"item3_{arm}")
    if "item2" in items:
        setup_file = "item2/setup.json"
        variant_args = [arg for name in variants for arg in ("--variant", str(variants_dir / f"{name}.json"))]
        step("item2", "p3_stat_setup", (*ITEM2_SETUP_ARGS, "--setup-only", "--setup-file", setup_file, *variant_args),
             "item2", None)
        for rep in range(1, repetitions + 1):
            offset = (rep - 1) % len(variants)
            for name in [*variants[offset:], *variants[:offset]]:  # rotate the order per repetition
                step("item2", f"p3_{short_variant(name)}_r{rep}",
                     (*ITEM2_SETUP_ARGS, "--setup-file", setup_file, "--variant", str(variants_dir / f"{name}.json")),
                     "item2", f"item2_{name}", depends_on="p3_stat_setup")
    return plan


def estimated_measured_seconds(plan: MatrixPlan) -> float:
    """Lower bound of the measured time (warm-ups included; seeding, fixture waits and drains not)."""
    from run_bench import build_parser
    from bench_core import parse_positive_int_list

    parser = build_parser(plan.run_profile)
    total = 0.0
    for step in plan.steps:
        args = parser.parse_args(["run", *step.argv])
        if args.setup_only:
            continue
        workloads = args.workloads.split(",")
        if "decision_path" in workloads:
            total += len(parse_positive_int_list(args.decision_concurrency, "c")) * (args.duration + args.warmup)
        if "request_level" in workloads:
            total += len(parse_positive_int_list(args.request_rate, "r")) * (args.request_duration + args.warmup)
        if "tier1_compare" in workloads:
            total += (len(parse_positive_int_list(args.compare_concurrency, "c")) * args.compare_rounds * 4
                      * (args.compare_block + args.compare_block_warmup))
    return total


def add_matrix_arguments(parser: argparse.ArgumentParser) -> None:
    parser.add_argument("--run-profile", default=os.getenv("SI_BENCH_RUN_PROFILE", "server"),
                        help="Run profile for every step (default: server; see run --run-profile).")
    parser.add_argument("--repetitions", type=int, default=int(os.getenv("SI_BENCH_REPETITIONS", "3")),
                        help=f"Repetitions per configuration (default 3; verdicts need at least {MIN_REPETITIONS_FOR_VERDICTS}).")
    parser.add_argument("--items", default=",".join(ITEMS), help=f"Comma-separated subset of {', '.join(ITEMS)}.")
    parser.add_argument("--variants", default=",".join(PHASE3_VARIANTS),
                        help="Comma-separated variant names from variants/ for item2.")
    parser.add_argument("--feature-flag", action="append", default=None, metavar="NAME=VALUE",
                        help="Service setting to record on every run (repeatable). Default: SI_BENCH_FEATURE_FLAGS "
                             f"(comma-separated NAME=VALUE). item2 and item3 need {ROLLUP_FLAG}=true declared.")
    parser.add_argument("--service-build", default=os.getenv("SI_BENCH_SERVICE_BUILD"),
                        help="How the services under test were built (recorded on every run).")
    parser.add_argument("--output-dir", default=os.getenv("SI_BENCH_OUTPUT_DIR", str(HERE / "runs")),
                        help="Parent directory; each matrix writes into a new <UTC stamp>-phase3-<profile> directory.")
    parser.add_argument("--resume-dir", default=None,
                        help="Continue a matrix directory: steps whose result file (or setup file) exists are reused.")
    parser.add_argument("--allow-fewer-repetitions", action="store_true",
                        help=f"Allow fewer than {MIN_REPETITIONS_FOR_VERDICTS} repetitions (smoke tests; verdicts are not meaningful).")
    parser.add_argument("--dry-run", action="store_true", help="Print the plan and exit; no network or database access.")


def resolve_feature_flags(given: list[str] | None) -> list[str]:
    if given is not None:
        return given
    return [item.strip() for item in os.getenv("SI_BENCH_FEATURE_FLAGS", "").split(",") if item.strip()]


def preflight(plan: MatrixPlan, feature_flags: Sequence[str], environ: dict[str, str],
              allow_fewer_repetitions: bool = False) -> list[str]:
    """Problems that would make the matrix fail late; empty when it may start. No I/O."""
    from bench_core import DisposableTargetError, assert_disposable_database, parse_feature_flags

    problems = []
    missing = [name for name in CONNECTION_ENV if not environ.get(name)]
    if missing:
        problems.append(f"set {', '.join(missing)} to the existing stack (the matrix never falls back to default URLs)")
    if environ.get("SI_BENCH_DATABASE_URL"):
        try:
            assert_disposable_database(environ["SI_BENCH_DATABASE_URL"])
        except DisposableTargetError as exc:
            problems.append(exc.reason)
    if not (environ.get("SI_BENCH_TOKEN_COMMAND") or environ.get("PLATFORM_ACCESS_TOKEN")):
        problems.append("set SI_BENCH_TOKEN_COMMAND (preferred; tokens live 60 s) or PLATFORM_ACCESS_TOKEN")
    try:
        flags = parse_feature_flags(feature_flags)
    except ValueError as exc:
        problems.append(str(exc))
        flags = {}
    if {"item2", "item3"} & set(plan.items) and flags.get(ROLLUP_FLAG, "").lower() != "true":
        problems.append(f"item2/item3 need the ingestion worker running with {ROLLUP_FLAG}=true; declare it with "
                        f"--feature-flag {ROLLUP_FLAG}=true (and a short PROFILE_REFRESH_INTERVAL, e.g. 30s, so "
                        "profiles become ready and dirty entities drain within a run)")
    if plan.repetitions < MIN_REPETITIONS_FOR_VERDICTS and not allow_fewer_repetitions:
        problems.append(f"--repetitions {plan.repetitions} < {MIN_REPETITIONS_FOR_VERDICTS}: too few for verdicts "
                        "(pass --allow-fewer-repetitions for a smoke test)")
    return problems


def find_result(matrix_dir: Path, step: Step) -> Path | None:
    if step.group is None:  # the setup step's product is its setup file
        setup = matrix_dir / step.argv[step.argv.index("--setup-file") + 1]
        return setup if setup.exists() else None
    found = sorted((matrix_dir / step.output_dir).glob(f"*-{step.label}.json"))
    return found[-1] if found else None


def execute_steps(plan: MatrixPlan, matrix_dir: Path, run_step: Any, resume: bool) -> list[StepResult]:
    """Run the steps in order. A failed step does not stop independent steps; steps depending on a
    failed one are skipped. `run_step(step, cwd) -> returncode` is injected (tests use a fake)."""
    results: list[StepResult] = []
    ok: set[str] = set()
    for step in plan.steps:
        if step.depends_on and step.depends_on not in ok:
            results.append(StepResult(step.label, "skipped_dependency_failed"))
            continue
        existing = find_result(matrix_dir, step) if resume else None
        if existing is not None:
            results.append(StepResult(step.label, "reused", str(existing.relative_to(matrix_dir))))
            ok.add(step.label)
            continue
        (matrix_dir / step.output_dir).mkdir(parents=True, exist_ok=True)
        print(f"[matrix] {len(results) + 1}/{len(plan.steps)} {step.label}", flush=True)
        started = time.monotonic()
        code = run_step(step, matrix_dir)
        produced = find_result(matrix_dir, step)
        seconds = round(time.monotonic() - started, 1)
        if code == 0 and produced is not None:
            results.append(StepResult(step.label, "succeeded", str(produced.relative_to(matrix_dir)), code, seconds))
            ok.add(step.label)
        else:
            results.append(StepResult(step.label, "failed", None, code, seconds))
            reason = f"exit {code}" if code != 0 else "exit 0 but no result file"
            print(f"[matrix] {step.label} failed ({reason}); continuing with independent steps", file=sys.stderr, flush=True)
    return results


def subprocess_step(environ: dict[str, str]) -> Any:
    def run(step: Step, matrix_dir: Path) -> int:
        argv = [sys.executable, str(HERE / "run_bench.py"), "run", *step.argv, "--output-dir", step.output_dir]
        return subprocess.run(argv, cwd=matrix_dir, env=environ, check=False).returncode
    return run


def group_documents(plan: MatrixPlan, results: Sequence[StepResult], matrix_dir: Path) -> dict[str, list[dict[str, Any]]]:
    by_label = {step.label: step for step in plan.steps}
    groups: dict[str, list[dict[str, Any]]] = {}
    for result in results:
        step = by_label[result.label]
        if step.group and result.result_file:
            groups.setdefault(step.group, []).append(json.loads((matrix_dir / result.result_file).read_text(encoding="utf-8")))
    return groups


def ingest_overhead(aggregate: dict[str, Any]) -> list[dict[str, Any]]:
    """Median rows/s and drain time with versus without definitions, per batch_ingest level."""
    def medians(group: str, metric: str) -> dict[Any, float]:
        rows = (aggregate.get(group) or {}).get("metrics", [])
        return {row["level"]: row["median"] for row in rows if row["workload"] == "batch_ingest" and row["metric"] == metric}

    without, with_ = medians("item3_without", "rows_per_s"), medians("item3_with", "rows_per_s")
    out = []
    for level in sorted(set(without) & set(with_)):
        change = round(100.0 * (with_[level] - without[level]) / without[level], 1) if without[level] else None
        out.append({"concurrency": level, "rows_per_s_without": without[level], "rows_per_s_with": with_[level],
                    "change_pct": change})
    return out


def render_summary(plan: MatrixPlan, results: Sequence[StepResult], aggregate_md: str,
                   overhead: Sequence[dict[str, Any]], warnings: Sequence[str]) -> str:
    counts: dict[str, int] = {}
    for item in results:
        counts[item.status] = counts.get(item.status, 0) + 1
    lines = [f"# Phase 3 matrix ({plan.run_profile} profile, {plan.repetitions} repetitions)", "",
             f"- Items: {', '.join(plan.items)}; variants: {', '.join(plan.variants) if 'item2' in plan.items else 'n/a'}",
             f"- Steps: {len(results)} ({', '.join(f'{k} {v}' for k, v in sorted(counts.items()))})", ""]
    if overhead:
        lines += ["## Ingest overhead of profile + seen-value definitions (median rows/s)", "",
                  "| Concurrency | Without | With | Change |", "| ---: | ---: | ---: | ---: |"]
        lines += [f"| {row['concurrency']} | {row['rows_per_s_without']} | {row['rows_per_s_with']} | {row['change_pct']} % |"
                  for row in overhead]
        lines.append("")
    failed = [item for item in results if item.status not in ("succeeded", "reused")]
    if failed:
        lines += ["## Steps without results", ""] + [f"- `{item.label}`: {item.status} (exit {item.returncode})" for item in failed] + [""]
    if warnings:
        lines += ["## Warnings", ""] + [f"- {warning}" for warning in warnings] + [""]
    return "\n".join(lines) + "\n" + aggregate_md


def run_matrix(args: argparse.Namespace) -> int:
    from bench_core import aggregate_runs, fingerprint_warnings, render_aggregate_markdown
    from run_bench import RUN_PROFILES, local_path_redactor

    if args.run_profile not in RUN_PROFILES:
        raise SystemExit(f"--run-profile: unknown profile '{args.run_profile}'; choose from {', '.join(RUN_PROFILES)}")
    flags = resolve_feature_flags(args.feature_flag)
    variants = tuple(item.strip() for item in args.variants.split(",") if item.strip())
    missing_variants = [name for name in variants if not (HERE / "variants" / f"{name}.json").exists()]
    if missing_variants:
        raise SystemExit(f"--variants: no such variant file(s) {missing_variants} in {HERE / 'variants'}")
    try:
        plan = plan_matrix(run_profile=args.run_profile, repetitions=args.repetitions,
                           items=[item.strip() for item in args.items.split(",") if item.strip()], variants=variants,
                           variants_dir=HERE / "variants", feature_flags=flags, service_build=args.service_build)
    except ValueError as exc:
        raise SystemExit(str(exc)) from exc
    estimate_h = estimated_measured_seconds(plan) / 3600.0
    if args.dry_run:
        for number, step in enumerate(plan.steps, start=1):
            after = f" (after {step.depends_on})" if step.depends_on else ""
            print(f"{number:3d}. [{step.item}] run {' '.join(step.argv)} --output-dir {step.output_dir}{after}")
        print(f"{len(plan.steps)} steps; measured time at least {estimate_h:.1f} h (seeding, fixture waits and drains extra)")
        return 0
    environ = dict(os.environ)
    problems = preflight(plan, flags, environ, args.allow_fewer_repetitions)
    if problems:
        raise SystemExit("REFUSING TO START THE MATRIX:\n- " + "\n- ".join(problems))
    if args.resume_dir:
        matrix_dir = Path(args.resume_dir).resolve()
        if not matrix_dir.is_dir():
            raise SystemExit(f"--resume-dir {matrix_dir} does not exist")
    else:
        stamp = datetime.now(timezone.utc).strftime("%Y%m%dT%H%M%SZ")
        matrix_dir = (Path(args.output_dir) / f"{stamp}-phase3-{args.run_profile}").resolve()
        matrix_dir.mkdir(parents=True, exist_ok=False)
    print(f"[matrix] {len(plan.steps)} steps into {matrix_dir}; measured time at least {estimate_h:.1f} h", flush=True)
    results = execute_steps(plan, matrix_dir, subprocess_step(environ), resume=bool(args.resume_dir))

    groups = group_documents(plan, results, matrix_dir)
    redactor = local_path_redactor()
    aggregate = redactor.redact(aggregate_runs(groups)) if groups else {"aggregate": {}}
    warnings = [warning for name, docs in groups.items() for warning in fingerprint_warnings(name, docs)]
    overhead = ingest_overhead(aggregate["aggregate"])
    aggregate_md = render_aggregate_markdown(aggregate) if groups else ""
    manifest = redactor.redact({
        "harness": "statistical_intelligence_bench", "kind": "phase3_matrix",
        "generated_at": datetime.now(timezone.utc).isoformat(), "run_profile": plan.run_profile,
        "repetitions": plan.repetitions, "items": list(plan.items), "variants": list(plan.variants),
        "feature_flags": flags, "service_build": args.service_build,
        "steps": [{**asdict(step), **asdict(result)} for step, result in zip(plan.steps, results)],
        "ingest_overhead": overhead, "warnings": warnings,
    })
    (matrix_dir / "matrix.json").write_text(json.dumps(manifest, indent=2, default=str) + "\n", encoding="utf-8")
    (matrix_dir / "aggregate.json").write_text(json.dumps(aggregate, indent=2) + "\n", encoding="utf-8")
    summary = render_summary(plan, results, aggregate_md, overhead, warnings)
    (matrix_dir / "SUMMARY.md").write_text(summary, encoding="utf-8")
    print(summary)
    print(f"wrote {matrix_dir / 'SUMMARY.md'}, matrix.json and aggregate.json")
    return 0 if all(item.status in ("succeeded", "reused") for item in results) else 1
