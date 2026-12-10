#!/usr/bin/env python3
"""The demo's third tenant, `starter`: an empty payments tenant for importing starter rule packs.

`demo.sh seed` creates it with one administrator, a small payments data model and an API client; it has
no rules, scenario, statistical definitions or models. `demo.sh live` sends it a little traffic (its
decisions have no scenario yet, so they return no outcome). `demo.sh starter-import PACK` imports one
starter rule pack through the decision engine's API, exactly as the Detection > Starter rule packs page
does: preview with the suggested field mapping, then import every available rule for review. Review and
apply stay in the browser (the import is a pending suggestion; nothing is published).

Display name: DEMO_TENANT_C_NAME in .local/demo/demo.env (default "Starter payments"). The administrator's
sign-in is DEMO_ADMIN_C_EMAIL / DEMO_ADMIN_C_PASSWORD there; missing values are added once (never rotated).
All accounts, keys, addresses and narrations are synthetic (IPs from the documentation ranges).
"""

from __future__ import annotations

import argparse
import json
import math
import os
import random
import secrets
import sys
import uuid
from dataclasses import dataclass, field
from datetime import datetime, timedelta, timezone
from pathlib import Path
from typing import Any

sys.path.insert(0, str(Path(__file__).resolve().parent))

import demo_specs as specs  # noqa: E402
from demo_http import DEMO_DIR, DemoError, HttpError, read_env  # noqa: E402

SLUG = "starter"
NAME_ENV = "DEMO_TENANT_C_NAME"
DEFAULT_NAME = "Starter payments"
EMAIL_KEY = "DEMO_ADMIN_C_EMAIL"
PASSWORD_KEY = "DEMO_ADMIN_C_PASSWORD"
DEFAULT_EMAIL = "admin.starter@demo.local"
ROLE_ADMIN = "tenant_admin"
TABLE = "payments"
UTC = timezone.utc
NAMESPACE = uuid.UUID("0f6f3c62-3c2e-4b8e-9d0a-6f1d2b3c4d5e")
# Requests per second of live traffic; low on purpose: the tenant only needs some recent records.
LIVE_RATE = 0.2
SEED_RECORDS = 40


@dataclass(frozen=True)
class StarterSpec:
    """The parts of a demo tenant spec that seeding the identity, data model and API client read."""

    slug: str = SLUG
    default_name: str = DEFAULT_NAME
    name_env: str = NAME_ENV
    trigger: str = TABLE
    time_field: str = "created_at"
    tables: list[specs.TableSpec] = field(default_factory=list)
    links: list[specs.LinkSpec] = field(default_factory=list)


def payments_table() -> specs.TableSpec:
    F = specs.FieldSpec
    return specs.TableSpec(TABLE, "Payments", "Payment API requests of the starter tenant.", "event", [
        F("created_at", "timestamp", "When the request was received"),
        F("account_id", "string", "Merchant account that sent the request"),
        F("api_key_id", "string", "API key used"),
        F("client_ip", "ip_address", "Caller address", nullable=True),
        F("user_agent", "string", "HTTP user agent", nullable=True),
        F("endpoint", "string", "API route called"),
        F("transaction_type", "string", "collection or payout"),
        F("amount", "float", "Amount"),
        F("narration", "string", "Free-text reference", nullable=True),
        F("beneficiary_account", "string", "Destination account", nullable=True),
        F("product_code", "string", "Product the request belongs to", nullable=True),
        F("response_status", "string", "API response status", nullable=True),
    ])


SPEC = StarterSpec(tables=[payments_table()])


# --- configuration -------------------------------------------------------------------------------

def env_additions(env: dict[str, str], token: Any = None) -> dict[str, str]:
    """demo.env keys the starter tenant still needs: the administrator's email (default) and its own
    generated password. Existing values are never changed; the password differs from every other one."""
    token = token or (lambda: f"Demo-{secrets.token_hex(9)}")
    added: dict[str, str] = {}
    if not env.get(EMAIL_KEY):
        added[EMAIL_KEY] = DEFAULT_EMAIL
    if not env.get(PASSWORD_KEY):
        taken = {v for k, v in env.items() if k.endswith("_PASSWORD")}
        value = token()
        while value in taken:
            value = token()
        added[PASSWORD_KEY] = value
    return added


def ensure_env(path: Path = DEMO_DIR / "demo.env") -> list[str]:
    """Appends the missing starter keys to demo.env (owner-only, atomic, every other line unchanged)."""
    env = read_env(path)
    if not env:
        raise DemoError("missing .local/demo/demo.env; run `tools/local-demo/demo.sh up` first")
    added = env_additions(env)
    if added:
        lines = path.read_text(encoding="utf-8").splitlines() + [f"{k}={v}" for k, v in added.items()]
        temp = path.with_name(f".{path.name}.{os.getpid()}.tmp")
        fd = os.open(temp, os.O_WRONLY | os.O_CREAT | os.O_EXCL, 0o600)
        with os.fdopen(fd, "w", encoding="utf-8") as handle:
            handle.write("\n".join(lines) + "\n")
        os.replace(temp, path)
    return list(added)


def users(env: dict[str, str]) -> list[tuple[str, str, str]]:
    """(email, display name, role) of the starter tenant's only account, its administrator."""
    if not env.get(EMAIL_KEY):
        raise DemoError(f"demo.env has no {EMAIL_KEY}; run `tools/local-demo/demo.sh seed` (it adds the starter keys)")
    return [(env[EMAIL_KEY], f"{DEFAULT_NAME} Admin", ROLE_ADMIN)]


def password(env: dict[str, str], email: str) -> str | None:
    if env.get(EMAIL_KEY, "").lower() == email.lower() and env.get(PASSWORD_KEY):
        return env[PASSWORD_KEY]
    return None


# --- traffic -------------------------------------------------------------------------------------

USER_AGENTS = ["payments-sdk/2.4 (java)", "payments-sdk/3.1 (node)", "shop-plugin/1.9", "erp-connector/5.0"]
NARRATIONS = ["invoice payment", "supplier settlement", "monthly subscription", "order checkout", "refund", "salary advance"]
PRODUCTS = ["checkout", "payouts", "subscriptions"]


@dataclass
class Account:
    account_id: str
    key_id: str
    ip: str
    user_agent: str
    median: float
    payout_share: float


class Traffic:
    """Ordinary payment requests from a handful of synthetic merchant accounts (deterministic per seed)."""

    def __init__(self, seed: int, rate: float = LIVE_RATE) -> None:
        self.rng = random.Random(seed)
        self.rate = rate
        prefixes = ["192.0.2", "198.51.100", "203.0.113"]
        self.accounts = [Account(f"acct-{i:04d}", f"key-{i:04d}-{self.rng.randrange(16**6):06x}",
                                 f"{prefixes[i % 3]}.{10 + i}", USER_AGENTS[i % len(USER_AGENTS)],
                                 median=self.rng.choice([80.0, 150.0, 400.0, 1200.0]), payout_share=self.rng.choice([0.1, 0.3, 0.6]))
                         for i in range(1, 7)]
        self.beneficiaries = [f"bene-{i:05d}" for i in range(1, 60)]
        self._carry = 0.0

    def record(self, ts: datetime) -> dict[str, Any]:
        a = self.rng.choice(self.accounts)
        payout = self.rng.random() < a.payout_share
        amount = round(max(1.0, math.exp(self.rng.gauss(math.log(a.median), 0.7))), 2)
        return {
            "object_id": f"stp-{uuid.UUID(int=self.rng.getrandbits(128)).hex[:20]}",
            "created_at": ts.astimezone(UTC).strftime("%Y-%m-%dT%H:%M:%S.%f")[:-3] + "Z",
            "account_id": a.account_id, "api_key_id": a.key_id, "client_ip": a.ip, "user_agent": a.user_agent,
            "endpoint": "/v1/payouts" if payout else "/v1/collections",
            "transaction_type": "payout" if payout else "collection", "amount": amount,
            "narration": self.rng.choice(NARRATIONS), "beneficiary_account": self.rng.choice(self.beneficiaries) if payout else None,
            "product_code": self.rng.choice(PRODUCTS),
            "response_status": self.rng.choices(["success", "failed"], weights=[96, 4])[0],
        }

    def due(self, now: datetime, seconds: float) -> list[dict[str, Any]]:
        """Records for the next `seconds` of wall clock at the configured rate (fractions carry over)."""
        self._carry += self.rate * seconds
        count = int(self._carry + 1e-9)  # tolerate float accumulation (ten 0.1 steps sum to 0.999...)
        self._carry = max(0.0, self._carry - count)
        return [self.record(now) for _ in range(count)]

    def recent(self, now: datetime, count: int) -> list[dict[str, Any]]:
        """`count` records spread over the last hour, oldest first."""
        times = sorted(now - timedelta(seconds=self.rng.uniform(60, 3600)) for _ in range(count))
        return [self.record(ts) for ts in times]


# --- seed and live (called from demo.py, which passes itself as `demo`) ---------------------------

def seed(cfg: Any, state: dict[str, Any], demo: Any) -> None:
    """Identity, data model, API client and a few recent records. No rules, scenario or models."""
    env_path = cfg.demo_dir / "demo.env"
    if not cfg.project:
        added = ensure_env(env_path)
        if added:
            demo.log(f"{SLUG}: added {', '.join(added)} to {env_path}")
            cfg = demo.Config()
    state_path = cfg.demo_dir / "state.json"
    demo.seed_tenant_identity(cfg, state, SPEC)
    demo.save_state(state, state_path)
    ts = demo.tenant_state(state, SLUG)
    email = users(cfg.env)[0][0]
    demo.log(f"== {SLUG}: signing in as {email} through the BFF")
    session = cfg.session(email)
    session.login()
    demo.seed_data_model(session, ts, SPEC)
    demo.seed_api_client(session, ts, SPEC, cfg.demo_dir)
    demo.save_state(state, state_path)
    if not ts.get("seed_records"):
        api = demo.client_api(cfg, state, SLUG)
        demo.ingest_batch(api, SLUG, TABLE, Traffic(seed=5).recent(datetime.now(UTC), SEED_RECORDS))
        ts["seed_records"] = SEED_RECORDS
        demo.save_state(state, state_path)
    hint = "" if cfg.project else "; import a pack with `tools/local-demo/demo.sh starter-import PACK`"
    demo.log(f"{SLUG}: starter tenant ready (no rules){hint}")


def live_source(cfg: Any, state: dict[str, Any], demo: Any) -> tuple[Any, Traffic] | None:
    """(decider, traffic) for `demo.sh live`, or None while the starter tenant is not seeded."""
    if not demo.tenant_state(state, SLUG).get("client_id"):
        return None
    return demo.Decider(demo.client_api(cfg, state, SLUG), SPEC), Traffic(seed=int(datetime.now(UTC).timestamp()) + 2)


# --- rule-pack import ----------------------------------------------------------------------------

def import_body(preview: dict[str, Any]) -> dict[str, Any]:
    """The import command for a preview: its table, its (suggested) mapping and every available rule."""
    plan = preview["plan"]
    return {"pack_version": plan["pack_version"], "object_type": plan["object_type"],
            "roles": {r["id"]: r.get("field", "") for r in plan["roles"]},
            "rules": [{"id": r["id"]} for r in plan["rules"] if r.get("available")]}


def import_key(tenant_id: str, body: dict[str, Any]) -> str:
    """Deterministic per tenant and command, so running the import again replays it."""
    return str(uuid.uuid5(NAMESPACE, f"{tenant_id}:{json.dumps(body, sort_keys=True)}"))


def plan_summary(preview: dict[str, Any]) -> list[str]:
    plan = preview["plan"]
    lines = [f"table {plan['object_type']}; field mapping:"]
    lines += [f"  {r['label']:24} -> {r.get('field') or '(not mapped)'}" for r in plan["roles"]]
    available = [r for r in plan["rules"] if r.get("available")]
    lines.append(f"rules: {len(available)} available, {len(plan['rules']) - len(available)} unavailable")
    lines += [f"  - {r['name']}: unavailable ({r.get('unavailable_reason', '')})" for r in plan["rules"] if not r.get("available")]
    for d in plan.get("definitions") or []:
        lines.append(f"definition {d['name']} ({d['kind']}): {'reuses an existing one' if d['source'] == 'existing' else 'to be created at apply'}")
    for item in plan.get("lists") or []:
        lines.append(f"list {item['name']}: created empty at apply")
    lines += [f"waiting: {m}" for m in preview["validation"].get("waiting") or []]
    lines += [f"blocking: {m}" for m in preview.get("blocking") or []]
    return lines


def import_pack(pack_id: str, object_type: str | None = None) -> None:
    import demo
    cfg = demo.Config()
    state = demo.load_state()
    ts = demo.tenant_state(state, SLUG)
    if not ts.get("tenant_id"):
        raise DemoError("the starter tenant does not exist yet; run `tools/local-demo/demo.sh seed` first")
    email = users(cfg.env)[0][0]
    session = cfg.session(email)
    session.login()
    base = f"/api/decisions/tenants/{ts['tenant_id']}/rule-packs"
    packs = [p["id"] for p in session.call("GET", base).get("items", [])]
    if pack_id not in packs:
        raise DemoError(f"unknown pack {pack_id}; available: {', '.join(packs)}")
    preview = session.call("POST", f"{base}/{pack_id}/preview", {"object_type": object_type} if object_type else {}, expected=(200,))
    for line in plan_summary(preview):
        demo.log(f"{SLUG}: {line}")
    if not preview.get("importable"):
        raise DemoError(f"{pack_id} cannot be imported as previewed: {'; '.join(preview.get('blocking') or [])}")
    body = import_body(preview)
    try:
        result = session.call("POST", f"{base}/{pack_id}/imports", body, expected=(200, 201),
                              headers={"Idempotency-Key": import_key(ts["tenant_id"], body)})
    except HttpError as exc:
        raise DemoError(f"import of {pack_id} refused: {exc}") from exc
    imports = ts.setdefault("rule_pack_imports", {})
    imports[pack_id] = result["proposal_id"]
    demo.save_state(state)
    verb = "already imported" if result.get("_replayed") else "imported"
    demo.log(f"{SLUG}: {pack_id} {verb}: {result['rules']} rule(s), {result['definitions']} definition(s) and "
             f"{result['lists']} list(s) to review at {cfg.origin}{result['review_path']} (sign in as {email})")
    others = [p for p in packs if p not in imports]
    if others:
        demo.log(f"{SLUG}: not imported: {', '.join(others)} (Detection > Starter rule packs)")


def main(argv: list[str] | None = None) -> int:
    parser = argparse.ArgumentParser(prog="demo.sh starter-import", description="Import one starter rule pack into the starter tenant.")
    parser.add_argument("pack", help="pack id, for example payments-api-key-misuse")
    parser.add_argument("--object-type", help="table to bind (default: the best-ranked table)")
    args = parser.parse_args(argv)
    try:
        import_pack(args.pack, args.object_type)
    except DemoError as exc:
        print(f"\nFAILED: {exc}", file=sys.stderr)
        return 1
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
