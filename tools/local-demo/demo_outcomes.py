"""`demo.sh outcomes`: close a bounded, deterministic sample of open demo cases with investigator outcomes.

Rule performance (decision-engine README "Rule performance") and the AI reviewer's `rule_outcomes` evidence
measure rules by the outcomes investigators record when they close cases. A fresh demo has none, so this
step plays the investigator, through the real case close action (`POST /api/cases/tenants/{t}/cases/{id}/close`
with `{"outcome", "comment"}`, the BFF route of case-manager `POST /v1/tenants/{t}/cases/{id}/close`), signed
in as each tenant's case investigator:

- cases holding a decision of the attack generator (`demo.sh attack`): 85% `confirmed_risk`, the rest
  `valuable_alert`;
- cases of normal traffic (`demo.sh history` / `live`): 30% `false_positive`; the other 70% stay open (still
  unlabelled), as in a real queue.

Which decisions are attacks is read from the decision's evaluated request body (decision-engine
`GET /v1/tenants/{t}/decisions/{id}`, through the BFF) with the generator's own markers (demo_traffic.py), never
from stored ids:

- wallet-api: a `source_ip` in the attacker range 192.0.2.0/24 (stolen-key, multi-key-source,
  probe-then-payout), or a payout from a merchant the population marks dormant (dormant-merchant; normal
  live traffic never uses it);
- disbursements: a line approved by its own initiator (oversized-batch), or a line above the largest
  amount a normal line can have (float-drain).

Sampling is deterministic: a case's share comes from a hash of its id, so a re-run makes the same choice.
Re-running is safe: only open cases (`pending`, `investigating`) are listed, a case closed meanwhile (409) is
skipped, and nothing is ever reopened. Per tenant at most `--max-cases` cases are closed (the cap is split
between attack and false-positive closures in proportion, ordered by a second, independent hash) and at most `--scan-limit` open cases are inspected. `--dry-run` prints the plan without closing.

Run it after the stack is rebuilt with the decision-engine rule performance migration and with the case
training-state feed enabled (case-manager CASE_TRAINING_STATE_DECISION_ENGINE_URL, set by bootstrap.mjs), so
the outcomes reach the decision engine. Rule performance shows them once the hourly rollup has folded the
decisions' hours: up to RULE_PERFORMANCE_ROLLUP_LAG (default 10 minutes) after the end of the hour.
"""

from __future__ import annotations

import hashlib
import ipaddress
import urllib.parse
from dataclasses import dataclass, field
from typing import Any, Callable, Protocol

import demo_traffic as traffic
from demo_http import DemoError, HttpError

# demo_traffic.attacker_ip: attackers use only this documentation range; normal callers never do.
ATTACKER_NETWORK = ipaddress.ip_network("192.0.2.0/24")
# DisbursementGenerator.line caps a normal line at this amount; float-drain lines are far above it.
NORMAL_LINE_MAX = 8000.0
CONFIRMED_SHARE = 0.85
FALSE_POSITIVE_SHARE = 0.30
DEFAULT_MAX_CASES = 60
DEFAULT_SCAN_LIMIT = 300
MAX_DECISIONS_PER_CASE = 10
OPEN_STATUSES = ("pending", "investigating")
PAGE_LIMIT = 100
SALT = "demo-outcomes-v1"
# Orders cases within the cap. Independent of SALT: ordering by the outcome hash would keep only the
# lowest shares, i.e. only confirmed_risk attack cases, whenever the cap truncates.
ORDER_SALT = "demo-outcomes-order-v1"


class NoReadableDecision(DemoError):
    """The case lists no decision this session can read."""


class Session(Protocol):
    def call(self, method: str, path: str, body: Any = None, expected: Any = (200, 201)) -> Any: ...


def dormant_merchants() -> frozenset[str]:
    return frozenset(m.merchant_id for m in traffic.wallet_population() if m.dormant)


DORMANT_MERCHANTS = dormant_merchants()


def attack_kind(slug: str, fields: dict[str, Any]) -> str | None:
    """The attack a decision's evaluated fields come from, or None for normal traffic."""
    if slug == "wallet-api":
        try:
            if ipaddress.ip_address(str(fields.get("source_ip", ""))) in ATTACKER_NETWORK:
                return "attacker-ip"
        except ValueError:
            pass
        if fields.get("merchant_id") in DORMANT_MERCHANTS and fields.get("txn_type") == "payout":
            return "dormant-merchant"
        return None
    if slug == "disbursements":
        if fields.get("initiated_by") and fields.get("initiated_by") == fields.get("approved_by"):
            return "self-approved-batch"
        try:
            if float(fields.get("amount", 0)) > NORMAL_LINE_MAX:
                return "float-drain"
        except (TypeError, ValueError):
            pass
        return None
    raise DemoError(f"no attack markers known for tenant {slug!r}")


def share(case_id: str, salt: str = SALT) -> float:
    """A stable number in [0, 1) for the case: the same case always gets the same decision."""
    digest = hashlib.sha256(f"{salt}:{case_id}".encode()).digest()
    return int.from_bytes(digest[:8], "big") / 2**64


def order_key(case_id: str) -> float:
    """Position of the case within its group when the cap truncates (independent of its outcome)."""
    return share(case_id, ORDER_SALT)


def cap_plan(attack_plan: list, normal_plan: list, max_cases: int) -> list:
    """Keep at most max_cases, split between attack and normal (false-positive) closures in proportion to
    their planned counts, so a capped run keeps the outcome mix. Each group is ordered by order_key; a group
    with fewer planned cases than its quota leaves the rest to the other. Deterministic for the same cases."""
    attack_plan = sorted(attack_plan, key=lambda item: (order_key(item[0]), item[0]))
    normal_plan = sorted(normal_plan, key=lambda item: (order_key(item[0]), item[0]))
    total = len(attack_plan) + len(normal_plan)
    if total <= max_cases:
        return attack_plan + normal_plan
    normal_quota = round(max_cases * len(normal_plan) / total)
    if normal_plan and max_cases >= 2:
        normal_quota = max(1, normal_quota)
    normal_quota = min(normal_quota, len(normal_plan))
    attack_quota = min(max_cases - normal_quota, len(attack_plan))
    normal_quota = min(len(normal_plan), max_cases - attack_quota)
    return attack_plan[:attack_quota] + normal_plan[:normal_quota]


def planned_outcome(case_id: str, attack: str | None) -> str | None:
    """The outcome to close the case with, or None to leave it open."""
    value = share(case_id)
    if attack:
        return "confirmed_risk" if value < CONFIRMED_SHARE else "valuable_alert"
    return "false_positive" if value < FALSE_POSITIVE_SHARE else None


def comment(outcome: str, attack: str | None) -> str:
    if attack:
        return (f"Demo investigator finding (demo.sh outcomes): the case holds attack-generator traffic ({attack}); "
                f"closed as {outcome}.")
    return "Demo investigator finding (demo.sh outcomes): normal generated traffic, no fraud found; closed as false_positive."


@dataclass
class Target:
    """One tenant: `reader` lists cases and reads decisions (tenant administrator), `closer` closes cases (case
    investigator: cases:write, inbox member)."""
    slug: str
    tenant_id: str
    reader: Session
    closer: Session


@dataclass
class TenantResult:
    slug: str
    inspected: int = 0
    attack_cases: int = 0
    normal_cases: int = 0
    skipped: int = 0  # not decision cases, or decisions unreadable
    closed: dict[str, int] = field(default_factory=dict)
    planned: dict[str, int] = field(default_factory=dict)
    left_open: int = 0
    over_cap: int = 0
    already_closed: int = 0
    scan_truncated: bool = False


def open_cases(session: Session, tenant_id: str, scan_limit: int) -> tuple[list[dict[str, Any]], bool]:
    """Open cases, newest first, at most scan_limit; True when more exist."""
    cases: list[dict[str, Any]] = []
    cursor = ""
    while len(cases) < scan_limit:
        query = [("status", s) for s in OPEN_STATUSES] + [("limit", str(min(PAGE_LIMIT, scan_limit - len(cases))))]
        if cursor:
            query.append(("cursor", cursor))
        page = session.call("GET", f"/api/cases/tenants/{tenant_id}/case-queue?{urllib.parse.urlencode(query)}")
        batch = page.get("cases") or []
        cases.extend(case for case in batch if case.get("status") in OPEN_STATUSES)
        cursor = page.get("next_cursor") or ""
        if not cursor or not batch:
            return cases[:scan_limit], False
    return cases[:scan_limit], bool(cursor)


def case_attack(session: Session, slug: str, tenant_id: str, case_id: str) -> tuple[str | None, int]:
    """(attack marker of the first attack decision, decisions read). Raises DemoError when no decision is readable."""
    detail = session.call("GET", f"/api/cases/tenants/{tenant_id}/cases/{case_id}").get("case") or {}
    links = (detail.get("decisions") or [])[:MAX_DECISIONS_PER_CASE]
    read = 0
    for link in links:
        decision_id = link.get("decision_id")
        if not decision_id:
            continue
        try:
            payload = session.call("GET", f"/api/decisions/tenants/{tenant_id}/decisions/{decision_id}")
        except HttpError as exc:
            if exc.status == 404:
                continue
            raise
        read += 1
        fields = ((payload.get("decision") or {}).get("request_body") or {}).get("fields") or {}
        kind = attack_kind(slug, fields)
        if kind:
            return kind, read
    if read == 0:
        raise NoReadableDecision(f"case {case_id} has no readable decision")
    return None, read


def run_tenant(target: Target, max_cases: int, scan_limit: int, dry_run: bool,
               log: Callable[[str], None]) -> TenantResult:
    result = TenantResult(target.slug)
    cases, result.scan_truncated = open_cases(target.reader, target.tenant_id, scan_limit)
    attack_plan: list[tuple[str, str, str | None]] = []
    normal_plan: list[tuple[str, str, str | None]] = []
    for case in cases:
        if case.get("type") != "decision":
            result.skipped += 1
            continue
        result.inspected += 1
        try:
            attack, _ = case_attack(target.reader, target.slug, target.tenant_id, case["id"])
        except NoReadableDecision:
            result.skipped += 1
            continue
        except HttpError as exc:
            if exc.status not in (403, 404):  # the case left the inbox or was removed meanwhile
                raise
            result.skipped += 1
            continue
        if attack:
            result.attack_cases += 1
        else:
            result.normal_cases += 1
        outcome = planned_outcome(case["id"], attack)
        if outcome is None:
            result.left_open += 1
            continue
        (attack_plan if attack else normal_plan).append((case["id"], outcome, attack))
    plan = cap_plan(attack_plan, normal_plan, max_cases)
    result.over_cap = len(attack_plan) + len(normal_plan) - len(plan)
    for case_id, outcome, attack in plan:
        result.planned[outcome] = result.planned.get(outcome, 0) + 1
        if dry_run:
            continue
        try:
            target.closer.call("POST", f"/api/cases/tenants/{target.tenant_id}/cases/{case_id}/close",
                               {"outcome": outcome, "comment": comment(outcome, attack)}, expected=(200,))
        except HttpError as exc:
            if exc.status in (404, 409):  # closed or moved meanwhile: never reopened or retried
                result.already_closed += 1
                continue
            raise
        result.closed[outcome] = result.closed.get(outcome, 0) + 1
    log(f"{target.slug}: {describe(result, dry_run)}")
    return result


def run(targets: list[Target], max_cases: int = DEFAULT_MAX_CASES, scan_limit: int = DEFAULT_SCAN_LIMIT,
        dry_run: bool = False, log: Callable[[str], None] = print) -> list[TenantResult]:
    if max_cases < 1 or scan_limit < 1:
        raise DemoError("--max-cases and --scan-limit must be at least 1")
    return [run_tenant(target, max_cases, scan_limit, dry_run, log) for target in targets]


def describe(result: TenantResult, dry_run: bool = False) -> str:
    done = result.planned if dry_run else result.closed
    outcomes = ", ".join(f"{name} {count}" for name, count in sorted(done.items())) or "none"
    text = (f"{'would close' if dry_run else 'closed'} {sum(done.values())} case(s) ({outcomes}); inspected "
            f"{result.inspected} open decision case(s): {result.attack_cases} with attack traffic, {result.normal_cases} "
            f"normal; {result.left_open} normal case(s) left open by the sample")
    if result.over_cap:
        text += f"; {result.over_cap} more over --max-cases (a re-run closes them)"
    if result.already_closed:
        text += f"; {result.already_closed} closed by someone else meanwhile"
    if result.skipped:
        text += f"; {result.skipped} skipped (not decision cases or no readable decision)"
    if result.scan_truncated:
        text += "; more open cases exist beyond --scan-limit"
    return text
