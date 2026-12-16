#!/usr/bin/env python3
"""`demo.sh dashboard-check`: prove the live dashboard shows live data, read-only.

For each demo tenant it signs in as the tenant administrator through the frontend BFF (as the browser
does) and reads the three dashboard sections:

  GET /api/decisions/tenants/{t}/dashboard/decision-activity?window=15m   (decisions:read)
  GET /api/decisions/tenants/{t}/monitor-signals/summary                   (monitors:read)
  GET /api/cases/tenants/{t}/case-counts                                   (cases:read)

It then reports whether decision activity is live:
  - the last decision is recent;
  - the 15-minute window counted decisions;
  - the rollup is not behind.

It writes nothing and seeds nothing. Run it while `demo.sh live` sends traffic. Without traffic, it
reports the tenant as quiet rather than failing.
"""

from __future__ import annotations

import sys
from dataclasses import dataclass, field
from datetime import datetime, timezone
from pathlib import Path
from typing import Any, Callable

sys.path.insert(0, str(Path(__file__).resolve().parent))

from demo_http import DemoError, HttpError  # noqa: E402

WINDOW = "15m"
# A decision older than this means the tenant is not receiving traffic now.
RECENT_SECONDS = 120
# Rollup delay beyond which the dashboard warns (frontend live-operations.tsx uses the same 2 minutes).
ROLLUP_LAG_SECONDS = 120
OUTCOMES = ("approve", "review", "block_and_review", "decline")


def parse_time(value: str) -> datetime:
    return datetime.fromisoformat(value.replace("Z", "+00:00"))


@dataclass
class Verdict:
    slug: str
    live: bool
    lines: list[str] = field(default_factory=list)
    problems: list[str] = field(default_factory=list)


def assess_activity(slug: str, activity: dict[str, Any], now: datetime) -> Verdict:
    """Judges one decision-activity response. Shape errors are problems; quiet traffic is not."""
    verdict = Verdict(slug, live=False)
    try:
        buckets = activity["buckets"]
        totals = activity["totals"]
        expected = {"15m": 15, "1h": 30, "24h": 48}.get(activity["window"])
        if expected is None or len(buckets) != expected:
            verdict.problems.append(f"window {activity['window']!r} returned {len(buckets)} buckets, expected {expected}")
        summed = sum(b["total"] for b in buckets)
        if summed != totals["total"]:
            verdict.problems.append(f"bucket totals {summed} differ from totals.total {totals['total']}")
        if any(sum(b[o] for o in OUTCOMES) != b["total"] for b in buckets):
            verdict.problems.append("a bucket's outcomes do not add up to its total")
        if activity.get("latency_recorded") is not False:
            verdict.problems.append("latency_recorded should be false (latency is not recorded per decision)")
        last = activity.get("last_decision_at")
        drained = activity.get("drained_through")
        as_of = parse_time(activity["as_of"])
    except (KeyError, TypeError, ValueError) as exc:
        verdict.problems.append(f"unexpected response shape: {exc!r}")
        return verdict

    outcome_text = ", ".join(f"{o}={totals[o]}" for o in OUTCOMES)
    verdict.lines.append(f"last {activity['window']}: {totals['total']} decisions ({outcome_text})")
    top = activity.get("top_rules") or []
    if top:
        verdict.lines.append("top rules: " + "; ".join(f"{r['rule_name'] or r['rule_key']}={r['hits']}" for r in top[:3]))
    scored = activity.get("anomaly_scores", {}).get("scored_decisions", 0)
    verdict.lines.append(f"anomaly-scored decisions: {scored}")
    if last is None:
        verdict.lines.append("no decision recorded since counting began "
                             f"({activity.get('coverage_from')}); start `demo.sh live`")
        return verdict
    age = max(0.0, (now - parse_time(last)).total_seconds())  # host clock slightly behind the server
    verdict.lines.append(f"last decision {age:.0f} s ago ({last})")
    if drained is None:
        verdict.lines.append("rollup has not caught up yet (drained_through is null)")
    else:
        lag = (as_of - parse_time(drained)).total_seconds()
        verdict.lines.append(f"rollup drained through {lag:.0f} s before as_of")
        if lag > ROLLUP_LAG_SECONDS:
            verdict.problems.append(f"rollup is {lag:.0f} s behind; is the decision-engine worker running?")
    verdict.live = age <= RECENT_SECONDS and totals["total"] > 0 and not verdict.problems
    if not verdict.live and age > RECENT_SECONDS:
        verdict.lines.append("tenant is quiet; start `demo.sh live` for live traffic")
    return verdict


def read_sections(slug: str, tenant_id: str, session: Any, now: Callable[[], datetime]) -> Verdict:
    """Reads the dashboard's sections through the BFF; an absent endpoint is a problem, not a crash."""
    try:
        activity = session.call("GET", f"/api/decisions/tenants/{tenant_id}/dashboard/decision-activity?window={WINDOW}")
    except HttpError as exc:
        verdict = Verdict(slug, live=False)
        hint = " (rebuild decision-engine migrate, api and worker)" if exc.status in (404, 503) else ""
        verdict.problems.append(f"decision activity: HTTP {exc.status}{hint}")
        return verdict
    verdict = assess_activity(slug, activity, now())
    for label, path, describe in (
        ("open monitor signals", f"/api/decisions/tenants/{tenant_id}/monitor-signals/summary",
         lambda s: f"{s['open_detection']} detection, {s['open_operational']} operational{' (capped)' if s['capped'] else ''}"),
        ("open cases", f"/api/cases/tenants/{tenant_id}/case-counts",
         lambda c: f"{c['open']} open, {c['unassigned']} unassigned{' (capped)' if c['capped'] else ''}"),
    ):
        try:
            verdict.lines.append(f"{label}: {describe(session.call('GET', path))}")
        except HttpError as exc:
            hint = " (rebuild case-manager)" if label == "open cases" and exc.status == 404 else ""
            verdict.problems.append(f"{label}: HTTP {exc.status}{hint}")
        except (KeyError, TypeError) as exc:
            verdict.problems.append(f"{label}: unexpected response shape {exc!r}")
    return verdict


def check(cfg: Any, demo: Any) -> None:
    """Entry point from demo.py; `demo` is the demo module (load_state, tenant_state, ROLE_ADMIN, log)."""
    state = demo.load_state()
    verdicts = []
    for spec in cfg.tenants:
        admin = next((email for email, _, role in cfg.users(spec) if role == demo.ROLE_ADMIN), None)
        if admin is None:
            continue
        session = cfg.session(admin)
        session.select_workspace()
        tenant_id = demo.tenant_state(state, spec.slug)["tenant_id"]
        verdict = read_sections(spec.slug, tenant_id, session, lambda: datetime.now(timezone.utc))
        verdicts.append(verdict)
        print(f"{spec.slug}: {'LIVE' if verdict.live else 'not live'}")
        for line in verdict.lines:
            print(f"    {line}")
        for problem in verdict.problems:
            print(f"    PROBLEM: {problem}")
    problems = [f"{v.slug}: {p}" for v in verdicts for p in v.problems]
    if problems:
        raise DemoError("dashboard check found problems:\n  " + "\n  ".join(problems))
    if not any(v.live for v in verdicts):
        print("No tenant shows live decisions; run `tools/local-demo/demo.sh live` and check again.")
