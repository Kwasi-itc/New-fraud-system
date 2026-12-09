#!/usr/bin/env python3
"""Statistical-intelligence Phase 0 benchmark harness.

Subcommands:
  check-target  validate that a database URL is disposable (no connection made)
  run           bootstrap a fresh tenant on a disposable stack and run workloads
  compare       compare two `run` result files (feature-flag before/after across restarts)
  aggregate     median and range of headline metrics over repeated runs (e.g. per build)
  matrix        the full Phase 3 matrix (item 1, statistical variants, ingest overhead), repeated,
                against an existing stack, followed by the per-group aggregates and verdicts

See README.md in this directory.
"""

from __future__ import annotations

import argparse
import asyncio
import getpass
import json
import os
import platform
import socket
import subprocess
import sys
import tempfile
import time
import uuid
from datetime import datetime, timedelta, timezone
from pathlib import Path
from typing import Any

HERE = Path(__file__).resolve().parent
sys.path.insert(0, str(HERE))

from bench_core import (  # noqa: E402
    DEFAULT_ADDED_P99_BUDGET_MS,
    FINGERPRINT_VERSION,
    SCHEMA_VERSION,
    DisposableTargetError,
    LocalPathRedactor,
    aggregate_runs,
    assert_disposable_database,
    binding_preflight_verdict,
    compare_arms,
    comparison_to_dict,
    fingerprint,
    fingerprint_version,
    fingerprint_warnings,
    parse_feature_flags,
    parse_positive_int_list,
    render_aggregate_markdown,
    render_markdown_summary,
)
from scenario_a import (  # noqa: E402
    FAKE_KEY,
    Variant,
    TrafficModel,
    VariantError,
    builtin_explain_queries,
    load_variant,
    rule_set_fingerprint_payload,
)

WORKLOADS = ("decision_path", "tier1_compare", "request_level", "batch_ingest")
DEFAULT_VARIANT = HERE / "variants" / "tier1_placeholder.json"
REPO_ROOT = HERE.parents[2]

# Run profiles: default values of `run` options; an option given explicitly always wins. `laptop` is
# the original defaults (Phase 0 and the recorded laptop runs). `server` measures longer, at every
# Phase 3 concurrency level (c=1/50/200), with longer timeouts, for representative hardware where the
# load generator does not share CPUs with the services. The profile is recorded in the environment;
# the values it sets are part of the comparable-config fingerprint like any other option.
RUN_PROFILES: dict[str, dict[str, Any]] = {
    "laptop": {},
    "server": {
        "duration": 60.0, "warmup": 10.0, "decision_concurrency": "1,50,200",
        "request_rate": "50,200", "request_duration": 60.0,
        "ingest_concurrency": "1,4,50,200", "ingest_batches": 400,
        "compare_concurrency": "1,50,200", "compare_rounds": 2, "compare_block": 20.0, "compare_block_warmup": 3.0,
        "timeout": 60.0, "fixture_timeout": 1800.0, "backlog_timeout": 600.0,
    },
}
DEFAULT_RUN_PROFILE = "laptop"

# Placeholder used for the benchmark table in fingerprinted rule formulas (the real name is random per run).
OBJECT_TYPE_PLACEHOLDER = "${object_type}"


def selected_run_profile(argv: list[str] | None) -> str:
    """The --run-profile value (or SI_BENCH_RUN_PROFILE), read before the full parser is built."""
    pre = argparse.ArgumentParser(add_help=False)
    pre.add_argument("--run-profile", default=os.getenv("SI_BENCH_RUN_PROFILE", DEFAULT_RUN_PROFILE))
    known, _ = pre.parse_known_args(argv)
    if known.run_profile not in RUN_PROFILES:
        raise SystemExit(f"--run-profile: unknown profile '{known.run_profile}'; choose from {', '.join(RUN_PROFILES)}")
    return known.run_profile


def build_parser(run_profile: str = DEFAULT_RUN_PROFILE) -> argparse.ArgumentParser:
    parser = argparse.ArgumentParser(description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter)
    sub = parser.add_subparsers(dest="command", required=True)

    check = sub.add_parser("check-target", help="Validate the disposable marker of a database URL and exit.")
    check.add_argument("--database-url", default=os.getenv("SI_BENCH_DATABASE_URL"))

    run = sub.add_parser("run", help="Run workloads against a disposable stack.")
    run.add_argument("--database-url", default=os.getenv("SI_BENCH_DATABASE_URL"),
                     help="URL of the disposable database the services under test use (name must carry a disposable marker).")
    run.add_argument("--psql-container", default=os.getenv("SI_BENCH_PSQL_CONTAINER"),
                     help="Run psql through `docker exec` in this disposable PostgreSQL container instead of a local psql.")
    run.add_argument("--psql-bin", default="psql")
    run.add_argument("--data-model-url", default=os.getenv("DATA_MODEL_URL", "http://127.0.0.1:8080"))
    run.add_argument("--ingestion-url", default=os.getenv("INGESTION_URL", "http://127.0.0.1:8081"))
    run.add_argument("--decision-engine-url", default=os.getenv("DECISION_ENGINE_URL", "http://127.0.0.1:8082"))
    run.add_argument("--auth-token", default=os.getenv("PLATFORM_ACCESS_TOKEN"),
                     help="Static typed access token used for every call (SERVICE_AUTH_TOKEN is retired). "
                          "Human/service tokens live 60 s, so prefer --token-command for full runs.")
    run.add_argument("--token-command", default=os.getenv("SI_BENCH_TOKEN_COMMAND"),
                     help="Command printing a token; invoked as `<command> KIND TENANT` (see benchauth/fixture.sh).")
    run.add_argument("--tenant-setup-command", default=os.getenv("SI_BENCH_TENANT_SETUP_COMMAND"),
                     help="Command run as `<command> TENANT` after tenant creation (e.g. provision a benchmark user).")
    run.add_argument("--workloads", default=",".join(WORKLOADS), help=f"Comma-separated subset of {', '.join(WORKLOADS)}.")
    run.add_argument("--label", default="baseline", help="Run label used in file names and reports.")
    run.add_argument("--output-dir", default=str(HERE / "runs"))
    run.add_argument("--service-build", default=os.getenv("SI_BENCH_SERVICE_BUILD", "unspecified"),
                     help="How the services were built, e.g. 'HEAD 1a2b3c via git archive' or 'working tree'.")
    run.add_argument("--feature-flag", action="append", default=[], metavar="NAME=VALUE",
                     help="Record a service feature flag state for this run (repeatable). Used by `compare`.")
    run.add_argument("--seed", type=int, default=20261203)
    run.add_argument("--keys", type=int, default=2000, help="Distinct merchant API keys in the synthetic traffic.")
    run.add_argument("--history-rows", type=int, default=100_000, help="API-request rows seeded before measuring.")
    run.add_argument("--history-days", type=float, default=30.0)
    run.add_argument("--seed-batch-size", type=int, default=500)
    run.add_argument("--seed-concurrency", type=int, default=4)
    run.add_argument("--list-entries", type=int, default=200, help="Entries per benchmark custom list.")
    run.add_argument("--decision-concurrency", default="1,50,200")
    run.add_argument("--duration", type=float, default=30.0, help="Measured seconds per decision_path level.")
    run.add_argument("--warmup", type=float, default=5.0)
    run.add_argument("--ingest-concurrency", default="1,4")
    run.add_argument("--ingest-batches", type=int, default=40)
    run.add_argument("--ingest-batch-size", type=int, default=500)
    run.add_argument("--request-rate", default="50",
                     help="Comma-separated target request rates (req/s) for request_level. The real peak is not yet known.")
    run.add_argument("--request-duration", type=float, default=30.0)
    run.add_argument("--request-max-in-flight", type=int, default=200)
    run.add_argument("--variant", action="append", default=None,
                     help="Rule-variant file for tier1_compare (repeatable; default: the tier-1 placeholder). With several "
                          "variants each is compared in turn and results go to workloads.variant_compare.")
    run.add_argument("--compare-concurrency", default="1,50")
    run.add_argument("--compare-rounds", type=int, default=2, help="ABBA rounds (each round = 4 blocks).")
    run.add_argument("--compare-block", type=float, default=15.0, help="Seconds per block.")
    run.add_argument("--compare-block-warmup", type=float, default=2.0)
    run.add_argument("--budget-ms", type=float, default=DEFAULT_ADDED_P99_BUDGET_MS)
    run.add_argument("--budget-status", default="default_not_agreed",
                     help="Set to e.g. 'agreed_<date>' once the product owner agrees the budget.")
    run.add_argument("--timeout", type=float, default=30.0, help="Per-request timeout in seconds.")
    run.add_argument("--keep-samples", action=argparse.BooleanOptionalAction, default=True,
                     help="Store raw latency samples (needed by `compare`).")
    stat = run.add_argument_group("statistical fixtures (Phase 3; all off by default so Phase 0 runs are unchanged)")
    stat.add_argument("--extended-fields", action="store_true",
                      help="Add the numeric response_bytes field to the api_requests table and traffic.")
    stat.add_argument("--profile", action="store_true",
                      help="Create the si_bench_key_bytes profile (needs --extended-fields and ENABLE_ROLLUP_AGGREGATES=true on "
                           "the ingestion worker) and wait until it is ready with rows.")
    stat.add_argument("--profile-min-samples", type=int, default=30)
    stat.add_argument("--seen-set", action="store_true", help="Create the si_bench_key_ips seen-value set before seeding history.")
    stat.add_argument("--risk-signal-subjects", type=int, default=0,
                      help="Write ip and api_key risk signals for this many keys through a seeder scenario's workflow.")
    stat.add_argument("--fixture-timeout", type=float, default=900.0,
                      help="Seconds to wait for the profile to become ready and its rows to be refreshed.")
    stat.add_argument("--background-tenants", type=int, default=0,
                      help="Extra tenants with the same table, definitions and signals, so shared indexes hold other tenants' rows.")
    stat.add_argument("--background-history-rows", type=int, default=20_000)
    stat.add_argument("--measure-worker-backlog", action="store_true",
                      help="After each batch_ingest level, wait for unapplied rollup deltas and dirty profile entities "
                           "of the tenant to drain and record how long it took.")
    stat.add_argument("--backlog-timeout", type=float, default=300.0)
    run.add_argument("--setup-file", default=None,
                     help="JSON file holding a prepared tenant (tenant, table, fixtures, published scenarios). With "
                          "--setup-only the run prepares and writes it and measures nothing; without, the run reuses it "
                          "instead of preparing a new tenant, so long comparisons can be split into short runs.")
    run.add_argument("--setup-only", action="store_true")
    run.add_argument("--run-profile", choices=sorted(RUN_PROFILES), default=run_profile,
                     help="Default values for the options above (explicit options win): laptop (original defaults) or "
                          "server (longer measurement, c=1/50/200 everywhere). Env: SI_BENCH_RUN_PROFILE.")
    run.set_defaults(**RUN_PROFILES[run_profile])

    agg = sub.add_parser("aggregate", help="Median and range of headline metrics over repeated runs, per group.")
    agg.add_argument("--group", action="append", required=True, metavar="NAME=FILE[,FILE...]",
                     help="A named group of result files (e.g. one build); repeatable.")
    agg.add_argument("--output", required=True, help="Path of the aggregate JSON; a .md table is written beside it.")

    cmp = sub.add_parser("compare", help="Compare the same workload between two result files.")
    cmp.add_argument("--baseline", required=True)
    cmp.add_argument("--candidate", required=True)
    cmp.add_argument("--workload", default="decision_path", choices=("decision_path",))
    cmp.add_argument("--budget-ms", type=float, default=DEFAULT_ADDED_P99_BUDGET_MS)
    cmp.add_argument("--budget-status", default="default_not_agreed")
    cmp.add_argument("--allow-config-mismatch", action="store_true",
                     help="Compare even when the comparable-config fingerprints differ (reported as a warning).")
    cmp.add_argument("--output", required=True, help="Path of the comparison JSON; a .md summary is written beside it.")

    from matrix import add_matrix_arguments  # local module; no third-party imports

    add_matrix_arguments(sub.add_parser("matrix", help="Run the full Phase 3 matrix against an existing stack (see README)."))
    return parser


def validate_run_args(args: argparse.Namespace) -> dict[str, Any]:
    """Validate everything before any network or database access."""
    db_name = assert_disposable_database(args.database_url or "")
    workloads = [item.strip() for item in args.workloads.split(",") if item.strip()]
    unknown = sorted(set(workloads) - set(WORKLOADS))
    if unknown or not workloads:
        raise SystemExit(f"--workloads: unknown or empty selection {unknown}; choose from {', '.join(WORKLOADS)}")
    try:
        parsed = {
            "db_name": db_name,
            "workloads": workloads,
            "decision_levels": parse_positive_int_list(args.decision_concurrency, "--decision-concurrency"),
            "ingest_levels": parse_positive_int_list(args.ingest_concurrency, "--ingest-concurrency"),
            "compare_levels": parse_positive_int_list(args.compare_concurrency, "--compare-concurrency"),
            "request_rates": [float(x) for x in parse_positive_int_list(args.request_rate, "--request-rate")],
            "feature_flags": parse_feature_flags(args.feature_flag),
        }
    except ValueError as exc:
        raise SystemExit(str(exc)) from exc
    for name in ("duration", "request_duration", "compare_block", "timeout", "history_days"):
        if getattr(args, name) <= 0:
            raise SystemExit(f"--{name.replace('_', '-')} must be positive")
    for name in ("warmup", "compare_block_warmup", "history_rows", "risk_signal_subjects", "background_tenants"):
        if getattr(args, name) < 0:
            raise SystemExit(f"--{name.replace('_', '-')} must not be negative")
    for name in ("keys", "seed_batch_size", "seed_concurrency", "ingest_batches", "ingest_batch_size",
                 "request_max_in_flight", "compare_rounds", "list_entries", "profile_min_samples", "fixture_timeout",
                 "background_history_rows", "backlog_timeout"):
        if getattr(args, name) <= 0:
            raise SystemExit(f"--{name.replace('_', '-')} must be positive")
    if args.budget_ms <= 0:
        raise SystemExit("--budget-ms must be positive")
    if not args.label.replace("-", "_").isidentifier():
        raise SystemExit("--label must contain only letters, digits, '-' and '_'")
    try:
        parsed["variants"] = [load_variant(path) for path in (args.variant or [str(DEFAULT_VARIANT)])]
    except VariantError as exc:
        raise SystemExit(f"--variant: {exc}") from exc
    if len({variant.name for variant in parsed["variants"]}) != len(parsed["variants"]):
        raise SystemExit("--variant: variant names must be unique")
    parsed["variant"] = parsed["variants"][0]
    if args.setup_only and not args.setup_file:
        raise SystemExit("--setup-only needs --setup-file")
    if args.profile and not args.extended_fields:
        raise SystemExit("--profile needs --extended-fields (the profile's value field is response_bytes)")
    enabled = enabled_fixtures(args)
    if "tier1_compare" in workloads:
        for variant in parsed["variants"]:
            missing = sorted(set(variant.requires) - enabled)
            if missing:
                raise SystemExit(f"variant {variant.name} requires fixtures {missing}; enable them "
                                 "(--extended-fields, --profile, --seen-set, --risk-signal-subjects N)")
    return parsed


# Arguments that shape a prepared setup; a run reusing it must pass the same values.
SETUP_ARGS = ("keys", "seed", "history_rows", "history_days", "list_entries", "extended_fields", "profile",
              "profile_min_samples", "seen_set", "risk_signal_subjects", "background_tenants", "background_history_rows")


def comparable_config(args: argparse.Namespace, workloads: list[str], variants: list[Variant]) -> dict[str, Any]:
    """What must be equal for two runs' numbers to be comparable (fingerprint version 2).

    Rule formulas are rendered with OBJECT_TYPE_PLACEHOLDER instead of the run's randomly named table,
    so repeated runs of one configuration on fresh tenants share a fingerprint. Service builds and
    feature flags are deliberately absent: comparing them is what `compare` and `aggregate` are for.
    """
    params = ("duration", "warmup", "decision_concurrency", "history_rows", "history_days", "keys", "seed",
              "list_entries", "request_rate", "request_duration", "request_max_in_flight", "ingest_concurrency",
              "ingest_batches", "ingest_batch_size", "seed_batch_size", "seed_concurrency", "compare_concurrency",
              "compare_rounds", "compare_block", "compare_block_warmup", "timeout")
    config: dict[str, Any] = {
        "fingerprint_version": FINGERPRINT_VERSION,
        "workloads": sorted(workloads),
        "workload_params": {name: getattr(args, name) for name in params},
        "rule_set": rule_set_fingerprint_payload(variants[0].rules(OBJECT_TYPE_PLACEHOLDER, "baseline")),
        "fake_key": FAKE_KEY,
    }
    if "tier1_compare" in workloads:
        config["variants"] = [{
            "name": item.name, "evaluation_mode": item.evaluation_mode,
            "baseline": rule_set_fingerprint_payload(item.rules(OBJECT_TYPE_PLACEHOLDER, "baseline")),
            "candidate": rule_set_fingerprint_payload(item.rules(OBJECT_TYPE_PLACEHOLDER, "candidate")),
        } for item in variants]
    if "batch_ingest" in workloads:
        config["measure_worker_backlog"] = bool(args.measure_worker_backlog)
    if enabled_fixtures(args) or args.background_tenants:
        config["statistical_fixtures"] = {
            "fixtures": sorted(enabled_fixtures(args)), "profile_min_samples": args.profile_min_samples,
            "risk_signal_subjects": args.risk_signal_subjects, "background_tenants": args.background_tenants,
            "background_history_rows": args.background_history_rows,
        }
    return config


def semantics_warnings(semantics: dict[str, str | None]) -> list[str]:
    """Skipped counts mean "null on missing data" only for evaluation-semantics v3 iterations."""
    other = sorted({str(value) for value in semantics.values() if value != "v3"})
    if not other:
        return []
    return [f"published iterations use evaluation semantics {other}, not v3: a statistical comparison on missing "
            "history answers false (no_hit) there instead of skipped, so skipped counts understate nulls"]


def save_setup(path: str, state: dict[str, Any]) -> None:
    Path(path).parent.mkdir(parents=True, exist_ok=True)
    Path(path).write_text(json.dumps(state, indent=2, default=str) + "\n", encoding="utf-8")


def load_setup(path: str) -> dict[str, Any]:
    try:
        return json.loads(Path(path).read_text(encoding="utf-8"))
    except (OSError, json.JSONDecodeError) as exc:
        raise SystemExit(f"--setup-file: cannot read {path}: {exc}") from exc


def check_setup_compatible(state: dict[str, Any], args: argparse.Namespace) -> None:
    """Refuse to reuse a setup prepared with different data or fixtures (the comparison would be mislabelled)."""
    recorded = state.get("args", {})
    differing = sorted(name for name in SETUP_ARGS if recorded.get(name) != getattr(args, name))
    if differing:
        raise SystemExit(f"--setup-file was prepared with different {', '.join(differing)}; pass the same values")


def enabled_fixtures(args: argparse.Namespace) -> set[str]:
    enabled = set()
    if args.extended_fields:
        enabled.add("extended_fields")
    if args.profile:
        enabled.add("profile")
    if args.seen_set:
        enabled.add("seen_set")
    if args.risk_signal_subjects > 0:
        enabled.add("risk_signals")
    return enabled


def _git(args: list[str], strip: bool = True) -> str | None:
    try:
        out = subprocess.run(["git", *args], cwd=REPO_ROOT, capture_output=True, text=True, timeout=10, check=False)
    except (OSError, subprocess.SubprocessError):
        return None
    if out.returncode != 0:
        return None
    return out.stdout.strip() if strip else out.stdout


def _machine_names() -> tuple[set[str], set[str]]:
    """The operator's user names and this machine's host names, as they could appear in recorded text."""
    users = {os.environ.get(name, "") for name in ("USER", "LOGNAME", "USERNAME")} | {Path.home().name}
    try:
        users.add(getpass.getuser())
    except (KeyError, OSError):  # no passwd entry / login name; the environment values above remain
        pass
    hosts = {socket.gethostname(), platform.node()}
    hosts |= {name.split(".", 1)[0] for name in set(hosts)}
    if sys.platform == "darwin":
        # macOS also has a user-visible computer name (e.g. "Someone's MacBook") and a Bonjour name.
        for key in ("ComputerName", "LocalHostName"):
            try:
                out = subprocess.run(["scutil", "--get", key], capture_output=True, text=True, timeout=5, check=False)
            except (OSError, subprocess.SubprocessError):
                continue
            if out.returncode == 0:
                hosts.add(out.stdout.strip())
    return {name for name in users if name}, {name for name in hosts if name}


def local_path_redactor() -> LocalPathRedactor:
    """Redactor for this machine: repository root, temp roots, home directory, user and host names."""
    scratch = {"/tmp", "/private/tmp", "/var/folders", "/private/var/folders", tempfile.gettempdir()}
    if os.environ.get("TMPDIR"):
        scratch.add(os.environ["TMPDIR"])
    scratch |= {os.path.realpath(path) for path in set(scratch)}
    home = str(Path.home())
    repo = str(REPO_ROOT)
    users, hosts = _machine_names()
    return LocalPathRedactor(repo_root=repo, scratch_dirs=sorted(scratch), home=home, user_names=sorted(users),
                             host_names=sorted(hosts))


def environment_description(args: argparse.Namespace, flags: dict[str, str]) -> dict[str, Any]:
    dirty = _git(["status", "--porcelain", "--", "backend/decision-engine-service", "backend/ingestion-service",
                  "backend/data-model-service"], strip=False)
    return {
        "git_sha": _git(["rev-parse", "HEAD"]),
        "git_branch": _git(["rev-parse", "--abbrev-ref", "HEAD"]),
        # Porcelain lines are "XY path"; the working tree may differ from the build that is running.
        "dirty_service_paths": [line[3:] for line in (dirty or "").splitlines() if len(line) > 3][:50],
        "service_build_label": args.service_build,
        "feature_flags": flags,
        "service_urls": {"data_model": args.data_model_url, "ingestion": args.ingestion_url, "decision_engine": args.decision_engine_url},
        "platform": platform.platform(),
        "machine": platform.machine(),
        "cpu_count": os.cpu_count(),
        "python_version": platform.python_version(),
        "run_profile": getattr(args, "run_profile", DEFAULT_RUN_PROFILE),
        # Redacted with the rest of the document when written (see write_results): repository paths
        # become <repo>/..., scratch paths <scratch>/..., and no user or host name is kept.
        "command": sys.argv,
    }


async def execute_run(args: argparse.Namespace, parsed: dict[str, Any]) -> dict[str, Any]:
    # Imported here so `check-target`, `compare` and the unit tests do not need httpx.
    from api import BenchApi, ServiceUrls, TokenProvider
    from db import BenchDatabase, PsqlRunner, capture_explains
    from statistical import (
        PROFILE_NAME,
        SEEN_SET_NAME,
        FixtureReport,
        create_definitions,
        seed_risk_signals,
        statistical_explain_literals,
        statistical_explain_queries,
        wait_until,
    )
    from workloads import RowFactory, run_batch_ingest, run_decision_path, run_request_level, run_tier1_compare

    variants = parsed["variants"]
    variant = variants[0]
    warnings: list[str] = []
    database = BenchDatabase(PsqlRunner(args.database_url, container=args.psql_container, psql_bin=args.psql_bin))
    database.verify_identity()

    max_conn = max(parsed["decision_levels"] + parsed["compare_levels"] + [args.request_max_in_flight, 50]) * 2
    tokens = TokenProvider(args.auth_token, args.token_command, args.tenant_setup_command)
    urls = ServiceUrls(args.data_model_url, args.ingestion_url, args.decision_engine_url)
    api = BenchApi(urls, tokens, args.timeout, max_conn)
    run_id = uuid.uuid4().hex[:10]
    traffic = TrafficModel(seed=args.seed, keys=args.keys, extended_fields=args.extended_fields)
    fixtures = FixtureReport()
    background: list[dict[str, Any]] = []
    try:
        await api.wait_ready()
        verdict = binding_preflight_verdict(await api.list_tenant_ids(), database.tenant_ids())
        if verdict == "mismatch":
            raise DisposableTargetError("the data-model service's tenants differ from core.tenants in the disposable database; "
                                        "the services are not using the target database")
        if verdict == "empty_ambiguous":
            warnings.append("Binding pre-flight was ambiguous (no tenants on either side); binding was verified after tenant creation.")

        reused = load_setup(args.setup_file) if args.setup_file and not args.setup_only else None
        if reused is None:
            for index in range(args.background_tenants):
                background.append(await provision_background_tenant(args, urls, tokens, run_id, index))

            tenant_id = await api.create_tenant(f"{args.label}_{run_id}")
            schema = "tenant_" + tenant_id.replace("-", "")
            if not database.tenant_schema_exists(schema):
                raise DisposableTargetError(f"tenant schema {schema} created through the API is absent from the disposable database")
            object_type = await api.create_api_request_table(args.extended_fields)
            print(f"tenant={tenant_id} object_type={object_type}", flush=True)

            await api.seed_lists(
                compromised=[traffic.key_id(args.keys + i) for i in range(args.list_entries - 1)] + [traffic.key_id(args.keys - 1)],
                revoked=[traffic.key_id(args.keys * 2 + i) for i in range(args.list_entries)],
                blocked_ips=[traffic.attacker_ip(i) for i in range(min(5, traffic.attacker_ips))]
                + [f"203.0.113.{i % 256}" for i in range(args.list_entries)],
            )

            baseline_rules = variant.rules(object_type, "baseline")
            baseline_scenario = await api.publish_scenario(f"si_bench_scenario_a_baseline_{run_id}", baseline_rules)
            if not database.scenario_exists(baseline_scenario):
                raise DisposableTargetError("the decision-engine service is not writing to the disposable database")

            # Definitions before history, so the seen-value set's coverage includes the seeded history.
            if args.profile or args.seen_set:
                created = await create_definitions(api, args.profile, args.seen_set, args.profile_min_samples)
                fixtures.profile = created.get("profile")
                fixtures.seen_set = created.get("seen_set")

            # Seed history through the real batch ingest path.
            print(f"seeding {args.history_rows} history rows", flush=True)
            now = datetime.now(timezone.utc)
            history = list(traffic.history(run_id, args.history_rows, now, timedelta(days=args.history_days)))
            batches = [history[i:i + args.seed_batch_size] for i in range(0, len(history), args.seed_batch_size)]
            seed_started = asyncio.get_running_loop().time()
            semaphore = asyncio.Semaphore(args.seed_concurrency)

            async def seed(batch: list[dict[str, Any]]) -> None:
                async with semaphore:
                    await api.ingest_batch(batch)

            await asyncio.gather(*(seed(batch) for batch in batches))
            seed_seconds = asyncio.get_running_loop().time() - seed_started
            rows_at_start = database.table_rows(schema, object_type)
            if rows_at_start < args.history_rows:
                raise DisposableTargetError(f"ingested {args.history_rows} rows but the disposable table holds {rows_at_start}; "
                                            "the ingestion service is not writing to the target database")

            if args.risk_signal_subjects > 0:
                print(f"seeding risk signals for {args.risk_signal_subjects} subjects", flush=True)
                fixtures.risk_signals = await seed_risk_signals(api, traffic, run_id, args.risk_signal_subjects)
                written = database.risk_signal_count(tenant_id)
                fixtures.risk_signals["active_rows_in_tenant"] = written
                if written < fixtures.risk_signals["subjects"]:
                    raise RuntimeError(f"risk-signal seeding wrote {written} active rows for {fixtures.risk_signals['subjects']} "
                                       "subjects; the set_risk_signal workflow did not run as expected")

            fixtures.readiness = await wait_for_fixtures(args, database, tenant_id, wait_until)

            def seed_context(index: int) -> dict[str, str]:
                key_index = index % args.keys
                return {"tenant_id": tenant_id, "object_type": object_type, "i": str(index),
                        "home_ip_i": traffic.home_ip(key_index, index % 2), "key_id_i": traffic.key_id(key_index)}

            seeded_calls = 0
            for item in variants:
                if item.seed_calls:
                    seeded_calls += await api.run_seed_calls(item.seed_calls, seed_context)

            # Comparison scenarios are published after seeding: validation refuses a profile that is not ready yet.
            comparisons: list[tuple[Any, str, str]] = []
            if "tier1_compare" in parsed["workloads"]:
                published: dict[str, str] = {fingerprint(rule_set_fingerprint_payload(baseline_rules)): baseline_scenario}
                for item in variants:
                    ids = []
                    for arm in ("baseline", "candidate"):
                        rules = item.rules(object_type, arm)
                        key = fingerprint(rule_set_fingerprint_payload(rules))
                        if key not in published:
                            published[key] = await api.publish_scenario(f"si_bench_scenario_a_{item.name}_{arm}_{run_id}", rules)
                        ids.append(published[key])
                    comparisons.append((item, ids[0], ids[1]))

            setup_state = {
                "run_id": run_id, "tenant_id": tenant_id, "schema": schema, "object_type": object_type,
                "baseline_scenario": baseline_scenario, "published": published if "tier1_compare" in parsed["workloads"] else {
                    fingerprint(rule_set_fingerprint_payload(baseline_rules)): baseline_scenario},
                "now": now.isoformat(), "seed_seconds": seed_seconds, "rows_at_start": rows_at_start,
                "seeded_calls": seeded_calls, "fixtures": fixtures.to_dict(), "background": background,
                "evaluation_semantics": dict(api.evaluation_semantics),
                "args": {k: getattr(args, k) for k in SETUP_ARGS},
            }
            if args.setup_file:
                save_setup(args.setup_file, setup_state)
        else:
            check_setup_compatible(reused, args)
            tenant_id, schema, object_type = reused["tenant_id"], reused["schema"], reused["object_type"]
            api.tenant_id, api.object_type = tenant_id, object_type
            if not database.tenant_schema_exists(schema):
                raise DisposableTargetError(f"setup file names tenant schema {schema}, which is absent from the target database")
            print(f"reusing setup {args.setup_file}: tenant={tenant_id} object_type={object_type}", flush=True)
            baseline_rules = variant.rules(object_type, "baseline")
            baseline_scenario = reused["baseline_scenario"]
            now = datetime.fromisoformat(reused["now"])
            seed_seconds, rows_at_start, seeded_calls = reused["seed_seconds"], reused["rows_at_start"], reused["seeded_calls"]
            fixtures = FixtureReport(**reused["fixtures"])
            background = reused["background"]
            # Re-check readiness: earlier measurements may have left rollup work pending.
            fixtures.readiness = await wait_for_fixtures(args, database, tenant_id, wait_until)
            published = dict(reused["published"])
            # Setup files written before this field existed do not record it (None = unknown).
            api.evaluation_semantics.update(reused.get("evaluation_semantics") or {})
            comparisons = []
            if "tier1_compare" in parsed["workloads"]:
                for item in variants:
                    ids = []
                    for arm in ("baseline", "candidate"):
                        rules = item.rules(object_type, arm)
                        key = fingerprint(rule_set_fingerprint_payload(rules))
                        if key not in published:
                            published[key] = await api.publish_scenario(f"si_bench_scenario_a_{item.name}_{arm}_{run_id}", rules)
                        ids.append(published[key])
                    comparisons.append((item, ids[0], ids[1]))

        literals = {
            "table": f'"{schema}"."{object_type}"',
            "tenant_id": f"'{tenant_id}'",
            "since_24h": f"'{(now - timedelta(days=1)).isoformat()}'::timestamptz",
            "since_10m": f"'{(now - timedelta(minutes=10)).isoformat()}'::timestamptz",
        }
        profile_definition = (fixtures.readiness or {}).get("profile", {}).get("observed", {}).get("definition_id")
        set_definition = (fixtures.seen_set or {}).get("definition_id")
        literals.update(statistical_explain_literals(profile_definition, set_definition))
        explain_queries = builtin_explain_queries() + [q for item in variants for q in item.explain_queries]
        explain_queries += statistical_explain_queries(args.profile, args.seen_set, args.risk_signal_subjects > 0)
        explains = capture_explains(database, "after_seed", explain_queries, traffic.sample_entities(3), literals)
        stats_at_start = database.table_stats(schema, object_type, tenant_id)
        env = environment_description(args, parsed["feature_flags"])
        env["auth"] = {"mode": tokens.mode, "hot_path_principal": "client" if tokens.mode == "token_command" else tokens.mode,
                       "setup_principal": "human (tenant_admin) + control-plane service" if tokens.mode == "token_command" else tokens.mode}
        env["database"] = database.environment()
        statistical_rows_at_start = database.statistical_totals() if enabled_fixtures(args) - {"extended_fields"} else None

        live_traffic = TrafficModel(seed=args.seed + 1, keys=args.keys, extended_fields=args.extended_fields)
        rows = RowFactory(live_traffic, run_id, "live")
        workloads: dict[str, Any] = {}
        for workload in ([] if args.setup_only else parsed["workloads"]):
            if workload == "decision_path":
                workloads[workload] = await run_decision_path(api, baseline_scenario, rows, parsed["decision_levels"],
                                                              args.duration, args.warmup, args.keep_samples)
            elif workload == "tier1_compare":
                results = []
                for item, base_id, cand_id in comparisons:
                    results.append(await run_tier1_compare(
                        api, base_id, cand_id, rows, parsed["compare_levels"], args.compare_rounds,
                        args.compare_block, args.compare_block_warmup, args.budget_ms, args.budget_status,
                        {"name": item.name, "description": item.description, "source": item.source_path,
                         "baseline_formula": item.baseline_formula, "candidate_formula": item.candidate_formula,
                         "slots": [slot.__dict__ for slot in item.slots], "requires": list(item.requires),
                         "seed_calls_executed": seeded_calls},
                        args.keep_samples, item.evaluation_mode, [slot.name for slot in item.slots]))
                if len(results) == 1:
                    workloads[workload] = results[0]
                else:
                    workloads["variant_compare"] = {"variants": results}
            elif workload == "request_level":
                workloads[workload] = await run_request_level(api, baseline_scenario, rows, parsed["request_rates"],
                                                              args.request_duration, args.warmup, args.request_max_in_flight)
            elif workload == "batch_ingest":
                probe = None
                if args.measure_worker_backlog:
                    async def probe() -> dict[str, int]:
                        return await asyncio.to_thread(database.rollup_backlog, tenant_id)
                workloads[workload] = await run_batch_ingest(api, rows, parsed["ingest_levels"], args.ingest_batches,
                                                             args.ingest_batch_size, probe, args.backlog_timeout)
            target = "variant_compare" if workload == "tier1_compare" and "variant_compare" in workloads else workload
            workloads[target]["table_rows_after"] = database.table_rows(schema, object_type)

        explains += capture_explains(database, "after_workloads", explain_queries, traffic.sample_entities(3), literals)
        try:
            runtime_metrics = await api.runtime_metrics()
        except Exception as exc:  # recorded, never hidden
            runtime_metrics = {"error": str(exc)}
            warnings.append(f"runtime-metrics snapshot failed: {exc}")
        stats_at_end = database.table_stats(schema, object_type, tenant_id)
        env["database_at_end"] = database.environment()
        if fixtures.profile:
            fixtures.profile["state_at_end"] = database.profile_state(tenant_id, PROFILE_NAME)
        if fixtures.seen_set:
            fixtures.seen_set["state_at_end"] = database.seen_set_state(tenant_id, SEEN_SET_NAME)
    finally:
        await api.close()

    comparable = comparable_config(args, parsed["workloads"], variants)
    used = {scenario for _, b, c in comparisons for scenario in (b, c)} | {baseline_scenario}
    warnings.extend(semantics_warnings({sid: value for sid, value in api.evaluation_semantics.items() if sid in used}))
    for workload_name, payload in workloads.items():
        level_sets = [payload.get("levels", [])] + [entry.get("levels", []) for entry in payload.get("variants", [])]
        for levels in level_sets:
            for level in levels:
                errs = level.get("errors", {})
                total = errs.get("total") if "total" in errs else sum(v.get("total", 0) for v in errs.values())
                if total:
                    warnings.append(f"{workload_name} level {level.get('concurrency', level.get('target_rate_per_s'))}: {total} errors")
                if level.get("dropped"):
                    warnings.append(f"{workload_name} rate {level['target_rate_per_s']}/s: {level['dropped']} requests dropped (offered load not sustained)")
                for name, item in ((level.get("slot_rule_evaluation") or {}).get("candidate") or {}).items():
                    if item.get("evaluated_fraction") is not None and item["evaluated_fraction"] < 0.5:
                        warnings.append(f"{workload_name} level {level.get('concurrency')}: slot rule '{name}' evaluated in only "
                                        f"{item['evaluated_fraction']:.0%} of candidate decisions (null operand otherwise)")
                if level.get("worker_backlog") and not level["worker_backlog"].get("drained"):
                    warnings.append(f"{workload_name} level {level.get('concurrency')}: worker backlog did not drain within "
                                    f"{level['worker_backlog'].get('timeout_s')} s")
    if fixtures.readiness and not all(item.get("done") for item in fixtures.readiness.values()):
        warnings.append(f"statistical fixtures not ready within --fixture-timeout: {fixtures.readiness}")
    if any("error" in item for item in explains):
        warnings.append("one or more EXPLAIN captures failed; see explains[].error")
    return {
        "schema_version": SCHEMA_VERSION,
        "harness": "statistical_intelligence_bench",
        "run_label": args.label,
        "run_id": run_id,
        "generated_at": datetime.now(timezone.utc).isoformat(),
        "indicative_only": True,
        "environment": env,
        "budget": {"added_p99_ms": args.budget_ms, "status": args.budget_status},
        "setup": {"tenant_id": tenant_id, "object_type": object_type, "baseline_scenario_id": baseline_scenario,
                  "candidate_scenario_id": comparisons[0][2] if comparisons else None,
                  "comparison_scenarios": [{"variant": item.name, "baseline": b, "candidate": c} for item, b, c in comparisons],
                  "variant": variant.name, "variants": [item.name for item in variants],
                  "evaluation_semantics": dict(api.evaluation_semantics),
                  "rules": [{"id": r.stable_id, "name": r.name, "score": r.score, "tier": r.tier} for r in baseline_rules],
                  "statistical_fixtures": fixtures.to_dict(), "background_tenants": background},
        "dataset": {"history_rows_requested": args.history_rows, "rows_at_start": rows_at_start,
                    "seed_seconds": round(seed_seconds, 2),
                    "seed_rows_per_s": round(args.history_rows / seed_seconds, 1) if seed_seconds > 0 else None,
                    "seed_concurrency": args.seed_concurrency, "table_at_start": stats_at_start, "table_at_end": stats_at_end,
                    "statistical_rows_at_start": statistical_rows_at_start},
        "comparable_config_fingerprint": fingerprint(comparable),
        "comparable_config_fingerprint_version": FINGERPRINT_VERSION,
        "comparable_config": comparable,
        "workloads": workloads,
        "explains": explains,
        "runtime_metrics_at_end": runtime_metrics,
        "warnings": warnings,
    }


async def wait_for_fixtures(args: argparse.Namespace, database: Any, tenant_id: str, wait_until: Any) -> dict[str, Any] | None:
    """Wait until the statistical definitions can answer; refuse to measure if they cannot.

    profile: `ready`, at least one row, and no unapplied deltas or dirty entities left (so the rows
    reflect the seeded history). seen set: sightings recorded. A timeout raises: measuring rules that
    are skipped on null would report the cost of nothing.
    """
    from statistical import PROFILE_NAME, SEEN_SET_NAME

    readiness: dict[str, Any] = {}
    if args.profile:
        async def profile_probe() -> tuple[bool, dict[str, Any]]:
            state = await asyncio.to_thread(database.profile_state, tenant_id, PROFILE_NAME)
            backlog = await asyncio.to_thread(database.rollup_backlog, tenant_id)
            observed = {**state, **backlog}
            done = state.get("status") == "ready" and state.get("rows", 0) > 0 and not any(backlog.values())
            return done, observed

        print("waiting for the profile to become ready and refreshed", flush=True)
        readiness["profile"] = await wait_until(profile_probe, args.fixture_timeout, 5.0)
        if not readiness["profile"]["done"]:
            raise RuntimeError(f"profile {PROFILE_NAME} not ready within {args.fixture_timeout}s: {readiness['profile']['observed']}. "
                               "Is the ingestion worker running with ENABLE_ROLLUP_AGGREGATES=true?")
    if args.seen_set:
        async def set_probe() -> tuple[bool, dict[str, Any]]:
            state = await asyncio.to_thread(database.seen_set_state, tenant_id, SEEN_SET_NAME)
            return state.get("status") == "active" and state.get("sightings", 0) > 0, state

        readiness["seen_set"] = await wait_until(set_probe, args.fixture_timeout, 2.0)
        if not readiness["seen_set"]["done"]:
            raise RuntimeError(f"seen-value set {SEEN_SET_NAME} has no sightings: {readiness['seen_set']['observed']}")
    if readiness:
        # The decision engine caches definition lookups (including misses) for 10 s per process.
        await asyncio.sleep(11)
    return readiness or None


async def provision_background_tenant(args: argparse.Namespace, urls: Any, tokens: Any, run_id: str, index: int) -> dict[str, Any]:
    """A further tenant with the same table, definitions and signals, so shared tables hold other tenants' rows."""
    from api import BenchApi
    from statistical import create_definitions, seed_risk_signals

    api = BenchApi(urls, tokens, args.timeout, 32)
    started = time.perf_counter()
    try:
        tenant_id = await api.create_tenant(f"{args.label}_{run_id}_bg{index}")
        await api.create_api_request_table(args.extended_fields)
        traffic = TrafficModel(seed=args.seed + 100 + index, keys=args.keys, extended_fields=args.extended_fields)
        if args.profile or args.seen_set:
            await create_definitions(api, args.profile, args.seen_set, args.profile_min_samples)
        now = datetime.now(timezone.utc)
        history = list(traffic.history(f"{run_id}bg{index}", args.background_history_rows, now, timedelta(days=args.history_days)))
        semaphore = asyncio.Semaphore(args.seed_concurrency)

        async def seed(batch: list[dict[str, Any]]) -> None:
            async with semaphore:
                await api.ingest_batch(batch)

        await asyncio.gather(*(seed(history[i:i + args.seed_batch_size]) for i in range(0, len(history), args.seed_batch_size)))
        signals = None
        if args.risk_signal_subjects > 0:
            signals = await seed_risk_signals(api, traffic, f"{run_id}bg{index}", args.risk_signal_subjects)
    finally:
        await api.close()
    print(f"background tenant {index + 1}/{args.background_tenants} ready ({time.perf_counter() - started:.0f}s)", flush=True)
    return {"tenant_id": tenant_id, "history_rows": args.background_history_rows, "risk_signals": signals,
            "seconds": round(time.perf_counter() - started, 1)}


def write_results(results: dict[str, Any], output_dir: Path, stem: str,
                  redactor: LocalPathRedactor | None = None) -> tuple[Path, Path]:
    """Write the JSON document and its Markdown summary, both free of local paths and machine names."""
    results = (redactor or local_path_redactor()).redact(results)
    output_dir.mkdir(parents=True, exist_ok=True)
    json_path = output_dir / f"{stem}.json"
    md_path = output_dir / f"{stem}.md"
    json_path.write_text(json.dumps(results, indent=2, default=str) + "\n", encoding="utf-8")
    md_path.write_text(render_markdown_summary(results), encoding="utf-8")
    return json_path, md_path


def compare_result_files(baseline: dict[str, Any], candidate: dict[str, Any], workload: str, budget_ms: float,
                         budget_status: str, allow_mismatch: bool) -> dict[str, Any]:
    warnings = []
    if baseline.get("comparable_config_fingerprint") != candidate.get("comparable_config_fingerprint"):
        message = "comparable-config fingerprints differ (workload parameters, data volume or rule set changed)"
        if 1 in {fingerprint_version(baseline), fingerprint_version(candidate)}:
            message += ("; a file recorded before fingerprint version 2 has a fingerprint that includes its random table "
                        "name, so check the recorded commands (environment.command) and override if they match")
        if not allow_mismatch:
            raise SystemExit(f"REFUSING TO COMPARE: {message}. Pass --allow-config-mismatch to override.")
        warnings.append(message)
    base_levels = {lvl["concurrency"]: lvl for lvl in baseline.get("workloads", {}).get(workload, {}).get("levels", [])}
    cand_levels = {lvl["concurrency"]: lvl for lvl in candidate.get("workloads", {}).get(workload, {}).get("levels", [])}
    common = sorted(set(base_levels) & set(cand_levels))
    if not common:
        raise SystemExit(f"no common concurrency levels for workload {workload}")
    levels = []
    for concurrency in common:
        b, c = base_levels[concurrency], cand_levels[concurrency]
        if "samples_ms" not in b or "samples_ms" not in c:
            raise SystemExit(f"workload {workload} level {concurrency}: raw samples missing; rerun with --keep-samples")
        comparison = compare_arms(b["samples_ms"], c["samples_ms"], budget_ms, baseline.get("run_label", "baseline"),
                                  candidate.get("run_label", "candidate"), budget_status)
        levels.append({"concurrency": concurrency, "comparison": comparison_to_dict(comparison),
                       "errors": {"baseline": b["errors"], "candidate": c["errors"]},
                       "throughput_per_s": {"baseline": b["throughput_per_s"], "candidate": c["throughput_per_s"]}})
    return {
        "schema_version": SCHEMA_VERSION,
        "harness": "statistical_intelligence_bench",
        "run_label": f"compare_{baseline.get('run_label')}_vs_{candidate.get('run_label')}",
        "generated_at": datetime.now(timezone.utc).isoformat(),
        "budget": {"added_p99_ms": budget_ms, "status": budget_status},
        "environment": candidate.get("environment", {}),
        "baseline_flags": baseline.get("environment", {}).get("feature_flags"),
        "candidate_flags": candidate.get("environment", {}).get("feature_flags"),
        "workloads": {"tier1_compare": {"variant": {"name": f"{workload}: run-to-run"}, "levels": levels}},
        "warnings": warnings + ["Run-to-run comparison across service restarts carries more noise than the in-process ABBA comparison."],
    }


def main(argv: list[str] | None = None) -> int:
    args = build_parser(selected_run_profile(argv)).parse_args(argv)
    if args.command == "check-target":
        name = assert_disposable_database(args.database_url or "")
        print(f"OK: database '{name}' carries a disposable marker")
        return 0
    if args.command == "aggregate":
        groups: dict[str, list[dict[str, Any]]] = {}
        for item in args.group:
            name, _, files = item.partition("=")
            if not name or not files:
                raise SystemExit(f"--group expects NAME=FILE[,FILE...], got '{item}'")
            groups[name] = [json.loads(Path(f).read_text(encoding="utf-8")) for f in files.split(",") if f]
        result = local_path_redactor().redact(aggregate_runs(groups))
        for name, docs in groups.items():
            for warning in fingerprint_warnings(name, docs):
                print(f"WARNING: {warning}", file=sys.stderr)
        output = Path(args.output)
        output.parent.mkdir(parents=True, exist_ok=True)
        output.write_text(json.dumps(result, indent=2) + "\n", encoding="utf-8")
        output.with_suffix(".md").write_text(render_aggregate_markdown(result), encoding="utf-8")
        print(render_aggregate_markdown(result))
        return 0
    if args.command == "matrix":
        from matrix import run_matrix

        return run_matrix(args)
    if args.command == "compare":
        baseline = json.loads(Path(args.baseline).read_text(encoding="utf-8"))
        candidate = json.loads(Path(args.candidate).read_text(encoding="utf-8"))
        result = compare_result_files(baseline, candidate, args.workload, args.budget_ms, args.budget_status, args.allow_config_mismatch)
        output = Path(args.output)
        json_path, md_path = write_results(result, output.parent, output.stem)
        print(render_markdown_summary(result))
        print(f"wrote {json_path} and {md_path}")
        return 0
    parsed = validate_run_args(args)
    results = asyncio.run(execute_run(args, parsed))
    stamp = datetime.now(timezone.utc).strftime("%Y%m%dT%H%M%SZ")
    json_path, md_path = write_results(results, Path(args.output_dir), f"{stamp}-{args.label}")
    print(render_markdown_summary(results))
    print(f"wrote {json_path} and {md_path}")
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
