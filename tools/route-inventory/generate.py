#!/usr/bin/env python3
"""Regenerate docs/authentication/route-inventory.json from the real route registrations.

Every backend API registers each route together with its authorization policy in a
platform-auth registry. Each service's route contract test passes that registry to
`authtest.ObserveRoutePolicies`, which writes `<service>.json` when the test-only
`AUTH_ROUTE_INVENTORY_DIR` environment variable is set. This script runs exactly those
tests, merges the six snapshots (adding a leading `service` field) and writes the
inventory. Nothing is hand-maintained, so the output cannot drift from the routers.

The tests build routers without a database. The decision engine's test uses an
unexported declaration mode. That mode also declares its database-backed route
groups (anomaly registry, monitors, workflow and screening authoring) with
their production policies and a 503 terminal handler, so those routes are in
the inventory too. Production `NewRouter` never declares routes it cannot serve.

Usage (from anywhere):

    python3 tools/route-inventory/generate.py            # rewrite the inventory
    python3 tools/route-inventory/generate.py --check    # exit 1 if it is stale
    python3 tools/route-inventory/generate.py --source-root /path/to/export

`--source-root` lets you generate from another checkout or a `git archive` export (for
example HEAD while the working tree has uncommitted router changes). Requires Go; runs
unit tests only (no database, no network beyond the Go module cache), with
`-mod=readonly` so no go.mod/go.sum is modified.
"""

from __future__ import annotations

import argparse
import json
import os
import subprocess
import sys
import tempfile
from collections import Counter
from pathlib import Path

REPO_ROOT = Path(__file__).resolve().parents[2]
DEFAULT_OUTPUT = REPO_ROOT / "docs" / "authentication" / "route-inventory.json"

# service -> (module directory under backend/, package, test name). The Gin APIs share one
# contract test; auth-service uses its own net/http registry test.
GIN_TEST = "^TestEveryRegisteredAPIRouteRequiresSignedIdentity$"
SERVICES: dict[str, tuple[str, str]] = {
    "auth-service": ("./internal/platform", "^TestAuthRoutePoliciesDenyRetiredCredentialsAndForeignTenants$"),
    "case-manager-service": ("./internal/httpapi", GIN_TEST),
    "data-model-service": ("./internal/httpapi", GIN_TEST),
    "decision-engine-service": ("./internal/httpapi", GIN_TEST),
    "ingestion-service": ("./internal/httpapi", GIN_TEST),
    "screening-service": ("./internal/httpapi", GIN_TEST),
}


def run_service_test(source_root: Path, service: str, out_dir: Path) -> None:
    package, test = SERVICES[service]
    module_dir = source_root / "backend" / service
    if not module_dir.is_dir():
        raise SystemExit(f"error: {module_dir} does not exist")
    env = dict(os.environ, AUTH_ROUTE_INVENTORY_DIR=str(out_dir), GOFLAGS="-mod=readonly")
    cmd = ["go", "test", "-count=1", "-run", test, package]
    result = subprocess.run(cmd, cwd=module_dir, env=env, capture_output=True, text=True)
    if result.returncode != 0:
        sys.stderr.write(result.stdout + result.stderr)
        raise SystemExit(f"error: route contract test failed for {service} ({' '.join(cmd)})")
    if not (out_dir / f"{service}.json").is_file():
        raise SystemExit(f"error: {service} test passed but wrote no inventory snapshot")


def merge(out_dir: Path) -> list[dict]:
    merged: list[dict] = []
    for service in sorted(SERVICES):
        routes = json.loads((out_dir / f"{service}.json").read_text(encoding="utf-8"))
        if not isinstance(routes, list) or not routes:
            raise SystemExit(f"error: empty or malformed snapshot for {service}")
        for route in routes:
            merged.append({"service": service, **route})
    return merged


def render(routes: list[dict]) -> str:
    return json.dumps(routes, indent=2, ensure_ascii=False) + "\n"


def main(argv: list[str] | None = None) -> int:
    parser = argparse.ArgumentParser(description=__doc__.split("\n\n")[0])
    parser.add_argument("--source-root", type=Path, default=REPO_ROOT,
                        help="repository root whose backend/ is tested (default: this checkout)")
    parser.add_argument("--output", type=Path, default=DEFAULT_OUTPUT)
    parser.add_argument("--check", action="store_true",
                        help="do not write; exit 1 when the committed inventory differs")
    parser.add_argument("--service", action="append", choices=sorted(SERVICES),
                        help="limit to these services (only with --check; a partial file is never written)")
    args = parser.parse_args(argv)
    if args.service and not args.check:
        parser.error("--service is only allowed with --check")

    services = sorted(set(args.service or SERVICES))
    with tempfile.TemporaryDirectory(prefix="route-inventory-") as tmp:
        out_dir = Path(tmp)
        for service in services:
            run_service_test(args.source_root.resolve(), service, out_dir)
        if args.service:
            current = [r for r in json.loads(args.output.read_text(encoding="utf-8")) if r["service"] in services]
            fresh = [{"service": s, **r} for s in services
                     for r in json.loads((out_dir / f"{s}.json").read_text(encoding="utf-8"))]
        else:
            current = json.loads(args.output.read_text(encoding="utf-8")) if args.output.exists() else []
            fresh = merge(out_dir)

    counts = Counter(r["service"] for r in fresh)
    summary = ", ".join(f"{s} {counts[s]}" for s in services)
    if args.check:
        if current != fresh:
            old = {(r["service"], r["method"], r["path"]) for r in current}
            new = {(r["service"], r["method"], r["path"]) for r in fresh}
            for key in sorted(new - old):
                print("added:   ", *key)
            for key in sorted(old - new):
                print("removed: ", *key)
            if old == new:
                print("policy fields changed on existing routes")
            print(f"stale: {args.output} ({summary})")
            return 1
        print(f"up to date: {len(fresh)} routes ({summary})")
        return 0

    args.output.write_text(render(fresh), encoding="utf-8")
    print(f"wrote {args.output}: {len(fresh)} routes ({summary})")
    return 0


if __name__ == "__main__":
    sys.exit(main())
