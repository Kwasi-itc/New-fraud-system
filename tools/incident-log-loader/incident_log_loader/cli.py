"""Command line. Exit codes: 0 completed (or already completed), 2 configuration error,
3 aborted (fatal response or retries exhausted; resume from the checkpoint),
4 completed but rows were rejected and --strict was given."""
from __future__ import annotations

import argparse
import glob
import json
import os
from pathlib import Path
import sys
import tempfile
import uuid
from typing import Sequence

from . import __version__
from .auth import AuthError, ClientCredentials, CommandToken, StaticToken, STATIC_TOKEN_ENV
from .checkpoint import CheckpointMismatch
from .client import MAX_BATCH_SIZE, IngestionClient, RetryPolicy, TokenBucket
from .loader import Loader, LoaderOptions, Report
from .mapping import MappingError, load_mapping, parse_rfc3339_utc
from .pseudonym import PseudonymKeyError, Pseudonymiser

EXIT_OK, EXIT_CONFIG, EXIT_ABORTED, EXIT_REJECTED = 0, 2, 3, 4

EPILOG = f"""
Authentication (non-dry runs):
  --auth client         API client private_key_jwt exchange (scope ingest:write); needs --client-id,
                        --key-dir (client-proof.mjs keygen layout) and --token-url.
  --auth token-command  `<command> client <tenant-id>` prints a bearer token (refreshed every 240 s).
  --auth static         Bearer token from ${STATIC_TOKEN_ENV} (not refreshed).

Pseudonymisation key: the environment variable named by the mapping's pseudonymisation.key_env
(default INCIDENT_LOADER_PSEUDONYM_KEY), at least 32 bytes. Keep the same key for re-runs.

Example:
  python -m incident_log_loader --mapping examples/api_requests.mapping.yaml \\
    --input 'logs/access-2026-11-2*.jsonl.gz' --tenant-id <uuid> \\
    --from 2026-11-27T00:00:00Z --to 2026-12-01T00:00:00Z --dry-run
"""


def build_parser() -> argparse.ArgumentParser:
    parser = argparse.ArgumentParser(
        prog="incident_log_loader", description="Load raw API/access logs through the ingestion batch API.",
        epilog=EPILOG, formatter_class=argparse.RawDescriptionHelpFormatter)
    parser.add_argument("--version", action="version", version=f"%(prog)s {__version__}")
    parser.add_argument("--mapping", required=True, help="mapping file (.json, .yaml or .yml)")
    parser.add_argument("--input", action="append", required=True, metavar="PATH_OR_GLOB",
                        help="input file(s); repeatable; globs are expanded and sorted; .gz is decompressed")
    parser.add_argument("--input-format", choices=("jsonl", "csv"), help="override the mapping's input.format")
    parser.add_argument("--tenant-id", required=True, help="target tenant UUID (use a test tenant)")
    parser.add_argument("--ingestion-url", help="ingestion base URL without /v1, e.g. "
                        "https://gateway.example/services/ingestion (required unless --dry-run)")
    parser.add_argument("--from", dest="period_from", help="load only events at or after this RFC 3339 time "
                        "(offset required), by the mapping's event_time_field")
    parser.add_argument("--to", dest="period_to", help="load only events before this RFC 3339 time")
    parser.add_argument("--dry-run", action="store_true", help="validate and report; send nothing, no token")
    parser.add_argument("--show-records", type=int, default=0, metavar="N",
                        help="dry run: print the first N mapped records (JSON lines) to stdout")
    parser.add_argument("--confirm-write", action="store_true",
                        help="required for non-dry runs: records persist in the tenant")
    parser.add_argument("--batch-size", type=int, default=MAX_BATCH_SIZE, help=f"1-{MAX_BATCH_SIZE} (default)")
    parser.add_argument("--checkpoint", help="checkpoint file (default: <report dir>/<mapping>.<tenant>.checkpoint.json)")
    parser.add_argument("--restart", action="store_true", help="ignore an existing checkpoint and start over")
    parser.add_argument("--report", help="write the JSON summary here (default: stderr only)")
    parser.add_argument("--strict", action="store_true", help="exit 4 when any row was rejected")
    parser.add_argument("--max-requests-per-second", type=float, default=5.0, help="default 5")
    parser.add_argument("--max-rows-per-second", type=float, default=1000.0, help="default 1000")
    parser.add_argument("--max-attempts", type=int, default=8, help="attempts per batch on 429/5xx/transport errors")
    parser.add_argument("--max-backoff", type=float, default=30.0, help="seconds; cap of the exponential backoff")
    parser.add_argument("--timeout", type=float, default=60.0, help="HTTP timeout in seconds")
    auth = parser.add_argument_group("authentication")
    auth.add_argument("--auth", choices=("client", "token-command", "static"), default="client")
    auth.add_argument("--client-id", help="registered API client UUID (--auth client)")
    auth.add_argument("--key-dir", default=".local/client-auth", help="client key directory (--auth client)")
    auth.add_argument("--token-url", help="exact public /oauth/token URL (--auth client)")
    auth.add_argument("--token-command", help="command printing a token (--auth token-command)")
    return parser


def expand_inputs(patterns: Sequence[str]) -> list[Path]:
    paths: list[Path] = []
    for pattern in patterns:
        matches = sorted(glob.glob(pattern)) if glob.has_magic(pattern) else [pattern]
        if not matches:
            raise FileNotFoundError(f"no input matches {pattern!r}")
        for match in matches:
            path = Path(match)
            if not path.is_file():
                raise FileNotFoundError(f"input {match!r} is not a file")
            if path not in paths:
                paths.append(path)
    return paths


def main(argv: Sequence[str] | None = None, environ=os.environ) -> int:
    args = build_parser().parse_args(argv)
    try:
        args.tenant_id = str(uuid.UUID(args.tenant_id))
        mapping = load_mapping(args.mapping)
        if args.input_format:
            mapping.input = type(mapping.input)(format=args.input_format, delimiter=mapping.input.delimiter,
                                                empty_as_null=mapping.input.empty_as_null)
        inputs = expand_inputs(args.input)
        period_from = parse_rfc3339_utc(args.period_from) if args.period_from else None
        period_to = parse_rfc3339_utc(args.period_to) if args.period_to else None
        pseudonymiser = None
        if mapping.pseudonymised_fields:
            pseudonymiser = Pseudonymiser.from_env(mapping.pseudonym_key_env, mapping.pseudonym_prefix,
                                                   mapping.pseudonym_length, environ)
        mapping.bind_pseudonymiser(pseudonymiser)
        if args.show_records and not args.dry_run:
            raise ValueError("--show-records is for --dry-run only")
        client = None
        checkpoint_path = None
        holder: list[Loader] = []
        if not args.dry_run:
            if not args.confirm_write:
                raise ValueError("this writes persistent records into the tenant; review the dry run, then pass --confirm-write")
            if not args.ingestion_url:
                raise ValueError("--ingestion-url is required unless --dry-run")
            tokens = _token_source(args, environ)
            client = IngestionClient(
                args.ingestion_url, args.tenant_id, mapping.object_type, tokens,
                retry=RetryPolicy(max_attempts=args.max_attempts, max_delay=args.max_backoff),
                timeout=args.timeout,
                request_limiter=TokenBucket(args.max_requests_per_second),
                row_limiter=TokenBucket(args.max_rows_per_second, capacity=max(args.max_rows_per_second, MAX_BATCH_SIZE)),
                on_retry=lambda reason, delay: holder[0].record_retry(reason, delay))
            checkpoint_path = Path(args.checkpoint) if args.checkpoint else _default_checkpoint(args)
        options = LoaderOptions(
            inputs=inputs, tenant_id=args.tenant_id, batch_size=args.batch_size, period_from=period_from,
            period_to=period_to, dry_run=args.dry_run, checkpoint_path=checkpoint_path, restart=args.restart,
            ingestion_url=args.ingestion_url or "", show_records=args.show_records,
            key_fingerprint=pseudonymiser.fingerprint() if pseudonymiser else None)
        loader = Loader(mapping, options, client)
        holder.append(loader)
        report = loader.run()
    except (MappingError, PseudonymKeyError, AuthError, CheckpointMismatch, ValueError, FileNotFoundError) as error:
        sys.stderr.write(f"incident_log_loader: {error}\n")
        return EXIT_CONFIG
    _emit(report, args.report, checkpoint_path)
    if report.status == "aborted":
        return EXIT_ABORTED
    if args.strict and report.rows_rejected:
        return EXIT_REJECTED
    return EXIT_OK


def _token_source(args, environ):
    if args.auth == "static":
        return StaticToken(environ)
    if args.auth == "token-command":
        if not args.token_command:
            raise ValueError("--auth token-command needs --token-command")
        return CommandToken(args.token_command, args.tenant_id)
    if not args.client_id or not args.token_url:
        raise ValueError("--auth client needs --client-id and --token-url")
    return ClientCredentials(args.key_dir, args.client_id, args.token_url)


def _default_checkpoint(args) -> Path:
    base = Path(args.report).parent if args.report else Path(".")
    return base / f"{Path(args.mapping).stem}.{args.tenant_id}.checkpoint.json"


def _emit(report: Report, report_path: str | None, checkpoint_path: Path | None) -> None:
    document = report.to_json()
    if checkpoint_path is not None:
        document["checkpoint"] = str(checkpoint_path)
    if report_path:
        path = Path(report_path)
        path.parent.mkdir(parents=True, exist_ok=True)
        fd, tmp = tempfile.mkstemp(prefix=f".{path.name}.", dir=str(path.parent))
        with os.fdopen(fd, "w", encoding="utf-8") as handle:
            json.dump(document, handle, indent=2, sort_keys=True)
            handle.write("\n")
        os.replace(tmp, path)
    lines = [
        f"status: {report.status} ({report.mode}, object type {report.object_type})",
        f"rows read {report.rows_read}, valid {report.rows_valid}, sent {report.rows_sent} "
        f"(created {report.created}, updated {report.updated}, replayed {report.replayed}), "
        f"rejected {report.rows_rejected}, outside period {report.skipped_outside_period}",
        f"event time range: {report.event_time_min or '-'} .. {report.event_time_max or '-'}",
    ]
    if report.duplicate_object_ids:
        lines.append(f"duplicate object_ids (sent as upserts): {report.duplicate_object_ids}")
    for title, counter in (("rejected (local)", report.rejected_local), ("rejected (ingestion)", report.rejected_server),
                           ("retries", report.retries)):
        if counter:
            lines.append(f"{title}: " + ", ".join(f"{k}={v}" for k, v in counter.most_common()))
    if report.error:
        lines.append(f"error: {report.error}")
    sys.stderr.write("\n".join(lines) + "\n")
