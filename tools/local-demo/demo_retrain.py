"""`demo.sh retrain`: retrain the demo's anomaly models over an already active model, through the normal flow.

`demo.sh train` stops as soon as an alias serves a model, and nothing in the engine lets a person ask for a
training run directly: requests are raised only by the scheduler (River job `anomaly_training_schedule`).
With the demo's settings (`schedule.interval_hours` 24) and the gate's defaults, a retrain on the same data
would wait a day for its request and then be retired as `not_material` (unless the active model is older than
`promotion.stale_model_age_hours`). This command therefore changes two tenant training settings through the
settings API, for the duration of the run only:

- `schedule.interval_hours` = 1: the scheduler raises a request once the latest one is an hour old;
- `gate.min_rank_correlation` = 1: the rank-correlation test trips for any candidate whose shadow scores are
  not perfectly rank-correlated with the active model's, so the gate asks a person for approval
  (`material_difference`) instead of retiring a retrain that scores much like the active model. This works
  whatever the active model's age (a stale-age override cannot go below 1 hour).

Then it waits, per tenant, for: request -> trainer claim/submit -> candidate in shadow (needs live traffic for
`shadow.min_samples` scores: keep `demo.sh live` running) -> gate -> approval requested, and approves it as
the tenant administrator with `expected_revision` = the alias revision it read. Only a candidate produced by a
training request raised during this run is approved (matched through the request's `result_model_id`):
candidates left from earlier, for example trained before the trainer was rebuilt, are reported and left for a
person to review in the Models workspace. Afterwards it restores the settings it changed (only if nobody
edited them meanwhile).

Everything goes through the public BFF routes; nothing is written to the database directly.
"""

from __future__ import annotations

import copy
import json
import time
from dataclasses import dataclass, field
from datetime import datetime, timedelta, timezone
from typing import Any, Callable, Protocol

from demo_http import DemoError

RETRAIN_INTERVAL_HOURS = 1
# The rank-correlation test trips below this: 1 sends every non-identical candidate to a person.
RETRAIN_MIN_RANK_CORRELATION = 1.0
# Server timestamps are compared with the client clock; both run on this machine.
CLOCK_MARGIN = timedelta(seconds=30)
FAILED_CANDIDATE = {"not_material", "inconclusive", "rejected"}
FAILED_REQUEST = {"failed", "skipped", "cancelled"}


class Session(Protocol):
    def call(self, method: str, path: str, body: Any = None, expected: Any = (200, 201)) -> Any: ...


def parse_time(value: Any) -> datetime | None:
    if not isinstance(value, str) or not value:
        return None
    text = value.replace("Z", "+00:00")
    # Python < 3.11 accepts at most 6 fractional digits; the engine writes up to 9.
    if "." in text:
        head, _, rest = text.partition(".")
        digits = "".join(ch for ch in rest if ch.isdigit())
        text = f"{head}.{digits[:6]}{rest[len(digits):]}"
    try:
        parsed = datetime.fromisoformat(text)
    except ValueError:
        return None
    return parsed if parsed.tzinfo else parsed.replace(tzinfo=timezone.utc)


def list_of(payload: Any, key: str) -> list[Any]:
    if isinstance(payload, dict) and isinstance(payload.get(key), list):
        return payload[key]
    return payload if isinstance(payload, list) else []


def retrain_overrides(current: dict[str, Any] | None) -> dict[str, Any]:
    """The tenant overrides for the run: the current ones with the two retrain settings applied."""
    out = copy.deepcopy(current or {})
    out.setdefault("schedule", {})["interval_hours"] = RETRAIN_INTERVAL_HOURS
    out.setdefault("gate", {})["min_rank_correlation"] = RETRAIN_MIN_RANK_CORRELATION
    return out


@dataclass
class Target:
    """One tenant's alias being retrained."""
    slug: str
    tenant_id: str
    alias: str
    version_id: str
    started_at: datetime
    start_model_id: str = ""
    original_overrides: dict[str, Any] | None = None
    applied_overrides: dict[str, Any] | None = None
    approved: set[str] = field(default_factory=set)
    new_model_id: str = ""

    @property
    def base(self) -> str:
        return f"/api/decisions/tenants/{self.tenant_id}/anomaly"


def get_alias(session: Session, target: Target) -> dict[str, Any]:
    alias = session.call("GET", f"{target.base}/aliases/{target.alias}")
    return alias.get("alias", alias) if isinstance(alias, dict) else {}


def prepare(session: Session, target: Target, log: Callable[[str], None]) -> None:
    """Record the active model and apply the retrain settings."""
    alias = get_alias(session, target)
    target.start_model_id = alias.get("active_model_id") or ""
    if not target.start_model_id:
        raise DemoError(f"{target.slug}: alias {target.alias} has no active model; run `demo.sh train` for the first model")
    view = session.call("GET", f"{target.base}/training-settings")["training_settings"]
    target.original_overrides = copy.deepcopy(view.get("overrides") or {})
    wanted = retrain_overrides(target.original_overrides)
    target.applied_overrides = wanted
    if wanted != target.original_overrides:
        session.call("PUT", f"{target.base}/training-settings",
                     {"overrides": wanted, "expected_revision": view.get("revision", 0)})
    log(f"{target.slug}: alias {target.alias} serves {target.start_model_id}; training settings for the run: "
        f"schedule.interval_hours={RETRAIN_INTERVAL_HOURS}, gate.min_rank_correlation={RETRAIN_MIN_RANK_CORRELATION}")


def restore(session: Session, target: Target, log: Callable[[str], None]) -> None:
    """Put back the overrides the run replaced, unless someone changed them meanwhile."""
    if target.applied_overrides is None or target.applied_overrides == target.original_overrides:
        return
    view = session.call("GET", f"{target.base}/training-settings")["training_settings"]
    if (view.get("overrides") or {}) != target.applied_overrides:
        log(f"{target.slug}: training settings changed during the run; left as they are")
        return
    session.call("PUT", f"{target.base}/training-settings",
                 {"overrides": target.original_overrides, "expected_revision": view.get("revision", 0)})
    log(f"{target.slug}: training settings restored")


def step(session: Session, target: Target, now: datetime) -> tuple[bool, str]:
    """One poll. Returns (done, progress message); raises DemoError when the run cannot succeed."""
    alias = get_alias(session, target)
    active = alias.get("active_model_id") or ""
    if active and active != target.start_model_id:
        target.new_model_id = active
        return True, f"alias {target.alias} now serves {active} (was {target.start_model_id})"
    since = target.started_at - CLOCK_MARGIN
    requests = list_of(session.call("GET", f"{target.base}/feature-set-versions/{target.version_id}/training-requests"),
                       "training_requests")
    # Models trained for requests raised during this run: the only candidates this run may approve.
    run_models = {r["result_model_id"] for r in requests
                  if r.get("result_model_id") and (parse_time(r.get("requested_at")) or since - CLOCK_MARGIN) >= since}
    candidates = list_of(session.call("GET", f"{target.base}/aliases/{target.alias}/candidates"), "candidates")
    ignored: list[str] = []
    note = ""
    for cand in candidates:
        model, status = cand.get("model_id") or "", cand.get("status")
        if model == target.start_model_id:
            continue
        if model not in run_models:
            if status in ("approval_requested", "shadowing"):
                ignored.append(f"{model} ({status})")
            continue
        if status == "approval_requested" and cand.get("approval_id"):
            approval_id = cand["approval_id"]
            if approval_id in target.approved:
                return False, f"approval {approval_id} sent; waiting for the alias to move"
            revision = alias.get("revision")
            if not isinstance(revision, int):
                raise DemoError(f"{target.slug}: alias {target.alias} has no revision to approve against")
            session.call("POST", f"{target.base}/approvals/{approval_id}/approve",
                         {"note": "Retrained by the demo to record explanations; approved by the tenant administrator "
                                  "after reviewing the shadow comparison.", "expected_revision": revision})
            target.approved.add(approval_id)
            return False, (f"gate requested approval ({cand.get('outcome_reason')}) of {model}; "
                           f"approved at alias revision {revision}")
        if status == "shadowing":
            return False, (f"candidate {model} shadowing since {cand.get('shadow_started_at')}; the gate needs "
                           "shadow.min_samples scores from live traffic (keep `demo.sh live` running)")
        if status in FAILED_CANDIDATE:
            raise DemoError(f"{target.slug}: candidate {model} ended {status} ({cand.get('outcome_reason')}); "
                            "see the alias page's candidates in the Models workspace")
    if ignored:
        note = (f" [not approving {', '.join(sorted(ignored))}: not trained by a request of this run; review it in "
                "the Models workspace (a shadowing one delays the next training request)]")
    newest = max(requests, key=lambda r: parse_time(r.get("requested_at")) or datetime.min.replace(tzinfo=timezone.utc),
                 default=None)
    newest_at = parse_time(newest.get("requested_at")) if newest else None
    if newest and newest_at and newest_at >= since:
        status = newest.get("status")
        if status in FAILED_REQUEST:
            raise DemoError(f"{target.slug}: training request {newest.get('id')} {status}: "
                            f"{newest.get('outcome_code')} {newest.get('outcome_detail') or ''}".rstrip())
        return False, (f"training request {newest.get('id', '')[:8]} {status}"
                       f"{', model ' + newest['result_model_id'] if newest.get('result_model_id') else ''}{note}")
    if newest_at:
        eligible = newest_at + timedelta(hours=RETRAIN_INTERVAL_HOURS)
        if eligible > now:
            return False, (f"latest training request is from {newest_at.isoformat(timespec='seconds')}; the scheduler "
                           f"raises the next one after {eligible.isoformat(timespec='seconds')}{note}")
    return False, ("waiting for the scheduler to raise a training request (it also needs training.min_rows logged "
                   "vectors in the window)" + note)


def run(sessions: dict[str, Session], targets: list[Target], timeout: float, log: Callable[[str], None],
        keep_settings: bool = False, sleep: Callable[[float], None] = time.sleep,
        clock: Callable[[], float] = time.monotonic, now: Callable[[], datetime] = lambda: datetime.now(timezone.utc),
        interval: float = 10.0) -> dict[str, str]:
    """Retrain every target; returns {slug: new model id}."""
    prepared: list[Target] = []
    try:
        for target in targets:
            prepare(sessions[target.slug], target, log)
            prepared.append(target)
        pending = {t.slug: t for t in targets}
        last: dict[str, str] = {}
        deadline = clock() + timeout
        while pending:
            for slug, target in list(pending.items()):
                done, message = step(sessions[slug], target, now())
                if last.get(slug) != message:
                    log(f"{slug}: {message}")
                    last[slug] = message
                if done:
                    del pending[slug]
            if not pending:
                break
            if clock() > deadline:
                raise DemoError(f"no new model active after {timeout:.0f}s for {', '.join(pending)}; "
                                "see `demo.sh logs anomaly-trainer decision-engine-worker`")
            sleep(interval)
        return {t.slug: t.new_model_id for t in targets}
    finally:
        if keep_settings:
            if prepared:
                log("training settings left at the retrain values (--keep-settings)")
        else:
            for target in prepared:
                try:
                    restore(sessions[target.slug], target, log)
                except Exception as exc:  # noqa: BLE001 - report every tenant, then surface the run's own error
                    log(f"{target.slug}: could not restore training settings: {exc}")


def summary(result: dict[str, str]) -> str:
    return json.dumps(result, sort_keys=True)
