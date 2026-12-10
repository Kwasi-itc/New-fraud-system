#!/usr/bin/env python3
"""Local demo driver: seed, history, train, live, attack, status, login-check, sync-passwords.

Run through tools/local-demo/demo.sh. Standard library only (Python 3.10+). Every write goes through
the product's public APIs with real identities:
  * tenant creation: the platform-admin-cli service identity (control plane);
  * platform users: the auth-service `admin -action provision` bootstrap and Keycloak's own admin CLI;
  * all tenant configuration: the tenant administrator, signed in through the frontend BFF;
  * traffic: a tenant API client (client_credentials with a locally held key) via the gateway.
State (ids) is kept in .local/demo/state.json; every step looks resources up by name first, so
re-running `seed` is safe.
"""

from __future__ import annotations

import argparse
import fcntl
import ipaddress
import json
import math
import os
import random
import re
import secrets
import signal
import subprocess
import sys
import tempfile
import threading
import time
import uuid
from urllib.parse import urlsplit
from concurrent.futures import ThreadPoolExecutor, as_completed
from contextlib import contextmanager
from datetime import datetime, timedelta, timezone
from pathlib import Path
from typing import Any, Callable

sys.path.insert(0, str(Path(__file__).resolve().parent))

import demo_dashboard as dashboard_mod  # noqa: E402
import demo_live as live_mod  # noqa: E402
import demo_novelty as novelty  # noqa: E402
import demo_outcomes as outcomes_mod  # noqa: E402
import demo_retrain as retrain_mod  # noqa: E402
import demo_specs as specs  # noqa: E402
import demo_starter as starter_mod  # noqa: E402
import demo_traffic as traffic  # noqa: E402
from demo_http import (DEMO_DIR, ROOT, BffSession, ClientApi, DemoError, HttpError, admin_call,  # noqa: E402
                       compose_exec, psql, read_env)

STATE_FILE = DEMO_DIR / "state.json"
UTC = timezone.utc
NAMESPACE = uuid.UUID("5b0e4c0e-6f8e-4d55-9a57-2f1d2d0f3a11")
ROLE_ADMIN = "tenant_admin"
ROLE_ANALYST = "case_investigator"


# --- configuration and state -------------------------------------------------------------------

class Config:
    def __init__(self, seed_args: argparse.Namespace | None = None) -> None:
        self.project = None
        self.demo_dir = DEMO_DIR
        self.identity_dir = DEMO_DIR / "auth-provider"
        self.connect_host = None
        self.containers: dict[str, str] = {}
        if seed_args and seed_args.compose_project:
            self.project = seed_args.compose_project
            self.connect_host = seed_args.connect_host
            self.identity_dir = seed_args.identity_dir.resolve()
            self.demo_dir = (seed_args.demo_dir or ROOT / ".local" / f"demo-seed-{self.project}").resolve()
            if self.demo_dir == DEMO_DIR.resolve() or self.demo_dir == self.identity_dir:
                raise DemoError("use a separate --demo-dir for the deployment's demo state")
            for name in ("keycloak.env", "platform-admin-cli.env", "platform-admin-cli-private.pem"):
                if not (self.identity_dir / name).is_file():
                    raise DemoError(f"missing {name} in --identity-dir")
            kc = read_env(self.identity_dir / "keycloak.env")
            if not all(kc.get(k) for k in ("KC_BOOTSTRAP_ADMIN_USERNAME", "KC_BOOTSTRAP_ADMIN_PASSWORD")):
                raise DemoError("--identity-dir lacks Keycloak bootstrap administrator credentials")
            self.origin = seed_args.origin
            self.check_containers(require_rollup_worker=seed_args.command == "history")
            if seed_args.command == "history" and not (self.demo_dir / "state.json").is_file():
                raise DemoError("deployment history requires seed to finish in this demo directory first")
            self.demo_dir.mkdir(mode=0o700, parents=True, exist_ok=True)
            if self.demo_dir.stat().st_mode & 0o077:
                raise DemoError("--demo-dir must be private (chmod 700)")
            env_path = self.demo_dir / "demo.env"
            if not env_path.exists():
                if seed_args.command == "history":
                    raise DemoError("deployment demo.env is missing; use the original seed directory")
                defaults = {
                    "DEMO_ADMIN_A_EMAIL": "admin.wallet@demo.local",
                    "DEMO_ANALYST_A_EMAIL": "analyst.wallet@demo.local",
                    "DEMO_ADMIN_B_EMAIL": "admin.disbursements@demo.local",
                    "DEMO_ANALYST_B_EMAIL": "analyst.disbursements@demo.local",
                }
                defaults.update({key: f"Demo-{secrets.token_hex(18)}" for key, _ in ACCOUNT_KEYS})
                defaults.update(starter_mod.env_additions(defaults))
                fd = os.open(env_path, os.O_WRONLY | os.O_CREAT | os.O_EXCL, 0o600)
                with os.fdopen(fd, "w", encoding="utf-8") as handle:
                    handle.writelines(f"{key}={value}\n" for key, value in defaults.items())
            elif env_path.is_symlink() or not env_path.is_file() or env_path.stat().st_mode & 0o077:
                raise DemoError("deployment demo.env must be a private regular file (chmod 600)")
        env = read_env(self.demo_dir / "demo.env")
        if not env:
            raise DemoError("missing .local/demo/demo.env; run `tools/local-demo/demo.sh up` first")
        self.env = env
        self.port = env.get("DEMO_PORT", "8098")
        if not self.project:
            self.origin = f"http://localhost:{self.port}"
        self.issuer = f"{self.origin}/identity/realms/fraud"
        self.passwords = account_passwords(env)
        # A fixed is_novel lookback when set; otherwise seed uses the longest one the seen-value sets'
        # coverage allows (demo_novelty.longest_valid_lookback) and rolls it out to the live scenarios.
        self.novelty_override = env.get("DEMO_NOVELTY_LOOKBACK", "").strip()
        self.tenants = specs.tenants(self.novelty_override or novelty.MIN_LOOKBACK)
        if self.project:
            required = [f"{prefix}_EMAIL" for _, prefix in ACCOUNT_KEYS] + [starter_mod.EMAIL_KEY, starter_mod.PASSWORD_KEY]
            if any(not env.get(key) for key in required):
                raise DemoError("deployment demo.env is missing demo account settings")
            emails = [email.lower() for spec in [*self.tenants, starter_mod.SPEC] for email, _, _ in self.users(spec)]
            if len(set(emails)) != len(emails) or any(not email.endswith("@demo.local") for email in emails):
                raise DemoError("deployment demo accounts must have distinct @demo.local addresses")

    def check_containers(self, *, require_rollup_worker: bool = False) -> None:
        services = ("keycloak", "auth-service", "api-gateway") if self.connect_host else ("keycloak", "auth-service")
        if require_rollup_worker:
            services += ("ingestion-worker",)
        for service in services:
            output = docker_output(["ps", "--filter", f"label=com.docker.compose.project={self.project}",
                                    "--filter", f"label=com.docker.compose.service={service}",
                                    "--filter", "label=com.docker.compose.oneoff=False", "--format", "{{.ID}}"])
            if len(output.splitlines()) != 1:
                raise DemoError(f"expected one running {service} container in Compose project {self.project}")
            self.containers[service] = output
        issuer = json.dumps(f"OIDC_ISSUER_URL={self.origin}/identity/realms/fraud")
        template = '{{range .Config.Env}}{{if eq . ' + issuer + '}}match{{end}}{{end}}'
        if docker_output(["inspect", "--format", template, self.containers["auth-service"]]) != "match":
            raise DemoError("--origin does not match the OIDC issuer configured in the target auth-service")
        if require_rollup_worker:
            template = '{{range .Config.Env}}{{if eq . "ENABLE_ROLLUP_AGGREGATES=true"}}match{{end}}{{end}}'
            if docker_output(["inspect", "--format", template, self.containers["ingestion-worker"]]) != "match":
                raise DemoError("deployment history requires ENABLE_ROLLUP_AGGREGATES=true in the running ingestion worker")
        if self.connect_host:
            bindings = json.loads(docker_output(["inspect", "--format", '{{json (index .NetworkSettings.Ports "8080/tcp")}}',
                                                 self.containers["api-gateway"]]))
            port = str(urlsplit(self.origin).port or 80)
            if {"HostIp": self.connect_host, "HostPort": port} not in (bindings or []):
                raise DemoError("--connect-host and the origin port do not match the target gateway's published bind")

    def exec(self, service: str, argv: list[str], env: dict[str, str] | None = None) -> str:
        if not self.project:
            return compose_exec(service, argv, env=env)
        flags = [part for key in (env or {}) for part in ("-e", key)]
        return docker_output(["exec", *flags, self.containers[service], *argv], env=env)

    def admin(self, method: str, path: str, *args: Any, **kwargs: Any) -> Any:
        return admin_call(self.origin, method, path, *args, **kwargs, identity_dir=self.identity_dir,
                          connect_host=self.connect_host)

    def display_name(self, spec: specs.TenantSpec) -> str:
        return self.env.get(spec.name_env) or spec.default_name

    def users(self, spec: specs.TenantSpec) -> list[tuple[str, str, str]]:
        """(email, display name, role) of the tenant's demo users."""
        if spec.slug == starter_mod.SLUG:
            return starter_mod.users(self.env)
        key = "A" if spec.slug == "wallet-api" else "B"
        return [(self.env[f"DEMO_ADMIN_{key}_EMAIL"], f"{spec.default_name} Admin", ROLE_ADMIN),
                (self.env[f"DEMO_ANALYST_{key}_EMAIL"], f"{spec.default_name} Analyst", ROLE_ANALYST)]

    def password(self, email: str) -> str:
        """The account's own sign-in password."""
        for key, prefix in ACCOUNT_KEYS:
            if self.env.get(f"{prefix}_EMAIL", "").lower() == email.lower():
                return self.passwords[key]
        starter = starter_mod.password(self.env, email)
        if starter:
            return starter
        raise DemoError(f"{email} is not one of the demo accounts in demo.env")

    def session(self, email: str) -> BffSession:
        return BffSession(self.origin, email, self.password(email), connect_host=self.connect_host)


def docker_output(args: list[str], env: dict[str, str] | None = None) -> str:
    try:
        result = subprocess.run(["docker", *args], env={**os.environ, **(env or {})}, capture_output=True,
                                text=True, timeout=120, check=False)
    except (OSError, subprocess.TimeoutExpired) as exc:
        raise DemoError(f"cannot complete docker {args[0]}") from exc
    if result.returncode != 0:
        raise DemoError(f"docker {args[0]} failed (exit {result.returncode}); check the target containers and credentials")
    return result.stdout.strip()


# demo.env keys of the four demo accounts: (password key, email/password prefix).
ACCOUNT_KEYS = [(f"{prefix}_PASSWORD", prefix) for prefix in
                ("DEMO_ADMIN_A", "DEMO_ANALYST_A", "DEMO_ADMIN_B", "DEMO_ANALYST_B")]


def account_passwords(env: dict[str, str]) -> dict[str, str]:
    """Each account's password; a demo.env written before per-account passwords existed falls back to the
    shared DEMO_USER_PASSWORD until `demo.sh sync-identity` (or `up`) generates the per-account values."""
    shared = env.get("DEMO_USER_PASSWORD", "")
    passwords = {key: env.get(key) or shared for key, _ in ACCOUNT_KEYS}
    missing = [key for key, value in passwords.items() if not value]
    if missing:
        raise DemoError(f"demo.env has no {', '.join(missing)} (and no DEMO_USER_PASSWORD fallback); "
                        "run `tools/local-demo/demo.sh sync-identity`")
    return passwords


def ensure_account_passwords() -> list[str]:
    """Adds a generated password to demo.env for every account without its own; never rotates one that exists.
    Returns the keys added. The file stays owner-only and keeps every other line unchanged."""
    path = DEMO_DIR / "demo.env"
    env = read_env(path)
    if not env:
        raise DemoError("missing .local/demo/demo.env; run `tools/local-demo/demo.sh up` first")
    taken = {env[key] for key, _ in ACCOUNT_KEYS if env.get(key)}
    added = []
    lines = [line for line in path.read_text(encoding="utf-8").splitlines()]
    for key, _ in ACCOUNT_KEYS:
        if env.get(key):
            continue
        value = f"Demo-{secrets.token_hex(9)}"
        while value in taken:
            value = f"Demo-{secrets.token_hex(9)}"
        taken.add(value)
        lines.append(f"{key}={value}")
        added.append(key)
    if added:
        temp = path.with_name(f".{path.name}.{os.getpid()}.tmp")
        fd = os.open(temp, os.O_WRONLY | os.O_CREAT | os.O_EXCL, 0o600)
        with os.fdopen(fd, "w", encoding="utf-8") as handle:
            handle.write("\n".join(lines) + "\n")
        os.replace(temp, path)
    return added


def load_state(path: Path = STATE_FILE) -> dict[str, Any]:
    return json.loads(path.read_text()) if path.exists() else {}


def save_state(state: dict[str, Any], path: Path = STATE_FILE) -> None:
    with tempfile.NamedTemporaryFile(mode="w", encoding="utf-8", dir=path.parent, delete=False) as handle:
        temporary = Path(handle.name)
        try:
            handle.write(json.dumps(state, indent=2, sort_keys=True) + "\n")
            handle.close()
            temporary.replace(path)
        finally:
            temporary.unlink(missing_ok=True)


def tenant_state(state: dict[str, Any], slug: str) -> dict[str, Any]:
    return state.setdefault("tenants", {}).setdefault(slug, {})


def log(message: str) -> None:
    print(f"[{datetime.now().strftime('%H:%M:%S')}] {message}", flush=True)


def items(payload: Any, *keys: str) -> list[Any]:
    """The list in a list response, under one of `keys` or the only list value."""
    if isinstance(payload, list):
        return payload
    if isinstance(payload, dict):
        for key in keys:
            if isinstance(payload.get(key), list):
                return payload[key]
        lists = [v for v in payload.values() if isinstance(v, list)]
        if len(lists) == 1:
            return lists[0]
    return []


def wait_for(description: str, check: Callable[[], Any], timeout: float, interval: float = 3.0) -> Any:
    deadline = time.monotonic() + timeout
    while True:
        result = check()
        if result:
            return result
        if time.monotonic() > deadline:
            raise DemoError(f"timed out after {timeout:.0f}s waiting for {description}")
        time.sleep(interval)


# --- identities ----------------------------------------------------------------------------------

def keycloak_admin_script(body: str) -> str:
    kcadm = "/opt/keycloak/bin/kcadm.sh"
    return f"""set -euo pipefail
cfgfile=$(mktemp /tmp/fraud-demo-kcadm.XXXXXX)
trap 'rm -f "$cfgfile"' EXIT
{kcadm} config credentials --config "$cfgfile" --server http://localhost:8080/identity --realm master \\
  --user "$KC_ADMIN_USER" --password "$KC_ADMIN_PASSWORD" >/dev/null
{body}"""


def set_keycloak_password(email: str, password: str) -> bool:
    """Sets an existing Keycloak user's password; False when the user does not exist yet (seed creates it).
    Existing application and identity-provider sessions are not ended."""
    kc = read_env(DEMO_DIR / "auth-provider" / "keycloak.env")
    kcadm = "/opt/keycloak/bin/kcadm.sh"
    script = keycloak_admin_script(f"""existing="$({kcadm} get users --config "$cfgfile" -r fraud -q exact=true -q username="$DEMO_EMAIL" --fields id | tr -d ' \\n')"
if [ -z "$existing" ] || [ "$existing" = "[]" ]; then echo absent; exit 0; fi
{kcadm} set-password --config "$cfgfile" -r fraud --username "$DEMO_EMAIL" --new-password "$DEMO_PASSWORD" >/dev/null
echo updated""")
    out = compose_exec("keycloak", ["bash", "-c", script], env={
        "KC_ADMIN_USER": kc["KC_BOOTSTRAP_ADMIN_USERNAME"], "KC_ADMIN_PASSWORD": kc["KC_BOOTSTRAP_ADMIN_PASSWORD"],
        "DEMO_EMAIL": email, "DEMO_PASSWORD": password})
    return out.strip().splitlines()[-1:] == ["updated"]


def sync_passwords(cfg: Config, args: argparse.Namespace) -> None:
    """Gives each demo account its own password (generated once into demo.env) and applies it to the
    existing Keycloak users. Run by `demo.sh sync-identity`; idempotent; no data or session is removed."""
    added = ensure_account_passwords() + starter_mod.ensure_env()
    if added:
        log(f"generated per-account passwords in .local/demo/demo.env: {', '.join(added)}")
        cfg = Config()
    for spec in [*cfg.tenants, starter_mod.SPEC]:
        for email, _, _ in cfg.users(spec):
            if set_keycloak_password(email, cfg.password(email)):
                log(f"{email}: Keycloak password set to its own demo.env value")
            else:
                log(f"{email}: no Keycloak user yet (`demo.sh seed` creates it)")


def keycloak_user(cfg: Config, email: str, display: str, known_subject: str = "") -> str:
    """Create a demo user; only the local workflow resets existing passwords."""
    kc = read_env(cfg.identity_dir / "keycloak.env")
    kcadm = "/opt/keycloak/bin/kcadm.sh"
    cfgfile = '"$cfgfile"'
    first, _, last = display.partition(" ")
    script = keycloak_admin_script(f"""
existing="$({kcadm} get users --config {cfgfile} -r fraud -q exact=true -q username="$DEMO_EMAIL" --fields id | tr -d ' \\n')"
if [ -z "$existing" ] || [ "$existing" = "[]" ]; then
  {kcadm} create users --config {cfgfile} -r fraud -s username="$DEMO_EMAIL" -s email="$DEMO_EMAIL" -s emailVerified=true \
    -s enabled=true -s firstName="$DEMO_FIRST" -s lastName="$DEMO_LAST" >/dev/null
  {kcadm} set-password --config {cfgfile} -r fraud --username "$DEMO_EMAIL" --new-password "$DEMO_PASSWORD" >/dev/null
  echo created-demo-user
elif [ "$DEMO_DEPLOYMENT" = 0 ]; then
  {kcadm} set-password --config {cfgfile} -r fraud --username "$DEMO_EMAIL" --new-password "$DEMO_PASSWORD" >/dev/null
fi
{kcadm} get users --config {cfgfile} -r fraud -q exact=true -q username="$DEMO_EMAIL" --fields id,username
""")
    out = cfg.exec("keycloak", ["bash", "-c", script], env={
        "KC_ADMIN_USER": kc["KC_BOOTSTRAP_ADMIN_USERNAME"], "KC_ADMIN_PASSWORD": kc["KC_BOOTSTRAP_ADMIN_PASSWORD"],
        "DEMO_EMAIL": email, "DEMO_PASSWORD": cfg.password(email), "DEMO_FIRST": first, "DEMO_LAST": last or "User",
        "DEMO_DEPLOYMENT": "1" if cfg.project else "0"})
    start = out.find("[")
    users = json.loads(out[start:]) if start >= 0 else []
    match = [u for u in users if u.get("username", "").lower() == email.lower()]
    if len(match) != 1:
        raise DemoError(f"Keycloak user {email} not found after creation: {out[:300]}")
    if cfg.project and "created-demo-user" not in out[:start].splitlines() and match[0]["id"] != known_subject:
        raise DemoError(f"refusing to use existing Keycloak account {email} not recorded in this demo state")
    return match[0]["id"]


def provision_platform_user(cfg: Config, tenant_id: str, subject: str, display: str, role: str) -> str:
    out = cfg.exec("auth-service", ["/app/admin", "-action", "provision", "-tenant", tenant_id, "-issuer", cfg.issuer,
                                        "-subject", subject, "-name", display, "-roles", role])
    for line in out.splitlines():
        if line.startswith("Platform user:"):
            return line.split(":", 1)[1].strip()
    raise DemoError(f"auth-service provision printed no user id: {out[:300]}")


def sessions(cfg: Config, state: dict[str, Any]) -> dict[str, BffSession]:
    out = {}
    for spec in cfg.tenants:
        email = cfg.users(spec)[0][0]
        session = cfg.session(email)
        session.login()
        out[spec.slug] = session
    return out


def client_api(cfg: Config, state: dict[str, Any], slug: str) -> ClientApi:
    ts = tenant_state(state, slug)
    if not ts.get("client_id"):
        raise DemoError(f"tenant {slug} has no API client yet; run `demo.sh seed` first")
    return ClientApi(cfg.origin, ts["tenant_id"], ts["client_id"], cfg.demo_dir / "client-keys" / slug,
                     connect_host=cfg.connect_host)


# --- seed ------------------------------------------------------------------------------------------

def seed(cfg: Config, args: argparse.Namespace) -> None:
    with demo_operation_lock(cfg):
        seed_data(cfg)


@contextmanager
def demo_operation_lock(cfg: Config):
    if not cfg.project:
        yield
        return
    with (cfg.demo_dir / "seed.lock").open("a") as lock:
        try:
            fcntl.flock(lock, fcntl.LOCK_EX | fcntl.LOCK_NB)
        except BlockingIOError as exc:
            raise DemoError("another seed or history operation is running in this demo directory") from exc
        yield


def seed_data(cfg: Config) -> None:
    path = cfg.demo_dir / "state.json"
    state = load_state(path)
    if cfg.project:
        target = {"origin": cfg.origin, "project": cfg.project}
        if state and state.get("target") != target:
            raise DemoError("demo state belongs to a different deployment; choose a separate --demo-dir")
        state["target"] = target
        response = cfg.admin("GET", "/v1/tenants")
        if not isinstance(response, dict) or not isinstance(response.get("tenants"), list):
            raise DemoError("deployment did not return a valid tenant list")
        existing = response["tenants"]
        for spec in [*cfg.tenants, starter_mod.SPEC]:
            for tenant in existing:
                if tenant.get("external_key") == spec.slug and tenant["id"] != tenant_state(state, spec.slug).get("tenant_id"):
                    raise DemoError(f"refusing to seed existing tenant {spec.slug} not recorded in this demo state")
        save_state(state, path)
    for spec in cfg.tenants:
        seed_tenant_identity(cfg, state, spec)
        save_state(state, path)
    for spec in cfg.tenants:
        ts = tenant_state(state, spec.slug)
        log(f"== {spec.slug}: signing in as {cfg.users(spec)[0][0]} through the BFF")
        session = cfg.session(cfg.users(spec)[0][0])
        session.login()
        seed_data_model(session, ts, spec)
        seed_api_client(session, ts, spec, cfg.demo_dir)
        seed_inbox(session, ts, spec)
        save_state(state, path)
        seed_statistics(session, ts, spec)
        save_state(state, path)
        seed_anomaly(session, ts, spec)
        save_state(state, path)
        lookback = novelty_lookback(cfg, session, ts, spec)
        scenario_spec = next(t for t in specs.tenants(lookback) if t.slug == spec.slug)
        if not seed_scenario(session, ts, scenario_spec):
            roll_out_novelty_lookback(session, ts, scenario_spec, lookback)
        save_state(state, path)
        seed_workflows(session, ts, spec)
        seed_monitors(session, ts, spec)
        save_state(state, path)
        seed_entities(cfg, state, spec)
    starter_mod.seed(cfg, state, sys.modules[__name__])  # the empty third tenant (demo_starter.py)
    state["seeded_at"] = datetime.now(UTC).isoformat()
    save_state(state, path)
    log("seed complete")


def seed_tenant_identity(cfg: Config, state: dict[str, Any], spec: specs.TenantSpec) -> None:
    ts = tenant_state(state, spec.slug)
    tenants = items(cfg.admin("GET", "/v1/tenants"), "tenants")
    tenant = next((t for t in tenants if t.get("external_key") == spec.slug), None)
    if tenant is None:
        tenant = cfg.admin("POST", "/v1/tenants", {"name": cfg.display_name(spec), "external_key": spec.slug})["tenant"]
        log(f"created tenant {spec.slug} ({tenant['id']})")
    elif cfg.project and tenant["id"] != ts.get("tenant_id"):
        raise DemoError(f"refusing to seed existing tenant {spec.slug} not recorded in this demo state")
    ts["tenant_id"] = tenant["id"]
    if cfg.project:
        save_state(state, cfg.demo_dir / "state.json")
    if tenant.get("status") != "active":
        cfg.admin("POST", f"/v1/tenants/{tenant['id']}/provision", {}, tenant=tenant["id"], expected=(200, 201, 202))
        wait_for(f"tenant {spec.slug} to become active", lambda: next(
            (t for t in items(cfg.admin("GET", "/v1/tenants"), "tenants")
             if t["id"] == tenant["id"] and t.get("status") == "active"), None), 120)
        log(f"provisioned tenant {spec.slug}")
    users = ts.setdefault("users", {})
    for email, display, role in cfg.users(spec):
        subject = keycloak_user(cfg, email, display, users.get(email, {}).get("subject", ""))
        users[email] = {"subject": subject, "role": role}
        if cfg.project:
            save_state(state, cfg.demo_dir / "state.json")
        users[email]["platform_user_id"] = provision_platform_user(cfg, tenant["id"], subject, display, role)
    log(f"{spec.slug}: users ready ({', '.join(users)})")


def seed_data_model(session: BffSession, ts: dict[str, Any], spec: specs.TenantSpec) -> None:
    tid = ts["tenant_id"]

    def current() -> dict[str, Any]:
        model = session.call("GET", f"/api/data-model/tenants/{tid}/data-model")["data_model"]
        tables = model.get("tables") or {}
        return tables if isinstance(tables, dict) else {t["name"]: t for t in tables}

    tables = current()
    for table in spec.tables:
        if table.name not in tables:
            session.call("POST", f"/api/data-model/tenants/{tid}/tables", {
                "name": table.name, "description": table.description, "alias": table.alias, "semantic_type": table.semantic_type})
            log(f"{spec.slug}: table {table.name}")
            tables = current()
        existing = tables[table.name].get("fields") or {}
        names = set(existing) if isinstance(existing, dict) else {f["name"] for f in existing}
        for fld in table.fields:
            if fld.name not in names:
                session.call("POST", f"/api/data-model/tables/{tables[table.name]['id']}/fields", fld.body())
    tables = current()
    links = {name for t in tables.values() for name in (t.get("links_to_single") or {})}
    for link in spec.links:
        if link.name in links:
            continue
        parent, child = tables[link.parent_table], tables[link.child_table]
        session.call("POST", f"/api/data-model/tenants/{tid}/links", {
            "name": link.name, "parent_table_id": parent["id"], "parent_field_id": field_id(parent, "object_id"),
            "child_table_id": child["id"], "child_field_id": field_id(child, link.child_field)})
    log(f"{spec.slug}: data model ready ({len(spec.tables)} tables, {len(spec.links)} links)")


def field_id(table: dict[str, Any], name: str) -> str:
    fields = table.get("fields") or {}
    found = fields.get(name) if isinstance(fields, dict) else next((f for f in fields if f["name"] == name), None)
    if not found:
        raise DemoError(f"field {name} not found on table {table.get('name')}")
    return found["id"]


def seed_api_client(session: BffSession, ts: dict[str, Any], spec: specs.TenantSpec, demo_dir: Path = DEMO_DIR) -> None:
    name = "demo-traffic-generator"
    clients = items(session.call("GET", "/api/identity/clients"), "clients")
    client = next((c for c in clients if c.get("name") == name), None)
    if client is None:
        client = session.call("POST", "/api/identity/clients", {
            "name": name, "scopes": ["ingest:write", "decisions:evaluate", "decisions:read"], "active": True, "version": 0})
        client = client.get("client", client)
        log(f"{spec.slug}: API client {client['id']}")
    ts["client_id"] = client["id"]
    key_dir = demo_dir / "client-keys" / spec.slug
    kid = f"demo-{spec.slug}-1"
    if not (key_dir / "private.pem").exists():
        key_dir.parent.mkdir(parents=True, exist_ok=True)
        result = subprocess.run(["node", str(ROOT / "backend/auth-service/scripts/client-proof.mjs"), "keygen", "--dir", str(key_dir),
                                 "--kid", kid], capture_output=True, text=True, check=False)
        if result.returncode != 0:
            raise DemoError(f"client keygen failed: {result.stderr[:400]}")
    keys = items(session.call("GET", f"/api/identity/client-keys?client_id={client['id']}"), "keys", "client_keys")
    if not any(k.get("kid") == kid and k.get("active", True) for k in keys):
        session.call("POST", "/api/identity/client-keys", {"client_id": client["id"], "kid": kid,
                                                            "public_key_pem": (key_dir / "public.pem").read_text(), "active": True},
                     expected=(200, 201))
        log(f"{spec.slug}: registered client key {kid}")


def seed_inbox(session: BffSession, ts: dict[str, Any], spec: specs.TenantSpec) -> None:
    tid = ts["tenant_id"]
    inboxes = items(session.call("GET", f"/api/cases/tenants/{tid}/inboxes"), "inboxes")
    inbox = next((i for i in inboxes if i.get("name") == spec.inbox_name), None)
    if inbox is None:
        inbox = session.call("POST", f"/api/cases/tenants/{tid}/inboxes", {"name": spec.inbox_name})["inbox"]
        log(f"{spec.slug}: inbox {spec.inbox_name}")
    ts["inbox_id"] = inbox["id"]
    for email, user in ts["users"].items():
        session.call("PUT", f"/api/cases/tenants/{tid}/inboxes/{inbox['id']}/users/{user['platform_user_id']}",
                     {"auto_assign_enabled": user["role"] == ROLE_ANALYST, "capacity": 50})
    log(f"{spec.slug}: inbox members set ({len(ts['users'])})")


def seed_statistics(session: BffSession, ts: dict[str, Any], spec: specs.TenantSpec) -> None:
    tid = ts["tenant_id"]
    base = f"/api/ingestion/tenants/{tid}"
    existing = {d["profile"]["name"] for d in items(session.call("GET", f"{base}/profiles"), "definitions")}
    for body in spec.profiles:
        if body["name"] not in existing:
            session.call("POST", f"{base}/profiles", body, headers={"Idempotency-Key": f"demo-profile-{body['name']}"})
            log(f"{spec.slug}: profile {body['name']}")
    sets = {d["name"] for d in items(session.call("GET", f"{base}/seen-value-sets"), "definitions", "seen_value_sets")}
    for body in spec.seen_sets:
        if body["name"] not in sets:
            session.call("POST", f"{base}/seen-value-sets", body, headers={"Idempotency-Key": f"demo-seen-{body['name']}"})
            log(f"{spec.slug}: seen-value set {body['name']}")

    def ready() -> dict[str, Any] | None:
        defs = items(session.call("GET", f"{base}/profiles"), "definitions")
        wanted = {p["name"] for p in spec.profiles}
        mine = [d for d in defs if d["profile"]["name"] in wanted]
        statuses = {f"{d['profile']['name']}/{d['profile'].get('scope')}": d["rollup"].get("status") for d in mine}
        if mine and all(s == "ready" for s in statuses.values()) and all(d["profile"].get("last_refreshed_at") for d in mine):
            return {d["profile"]["name"]: d for d in mine if d["profile"].get("scope") in (None, "entity")}
        log(f"{spec.slug}: waiting for profiles {statuses}")
        return None

    profiles = wait_for(f"{spec.slug} profiles to be ready", ready, 600, 10)
    ts["rollups"] = {name: d["rollup"]["id"] for name, d in profiles.items()}
    log(f"{spec.slug}: statistical definitions ready")


def seed_anomaly(session: BffSession, ts: dict[str, Any], spec: specs.TenantSpec) -> None:
    tid = ts["tenant_id"]
    base = f"/api/decisions/tenants/{tid}/anomaly"
    body = dict(spec.feature_set, status="serving")
    created = session.call("POST", f"{base}/feature-set-versions", body, expected=(200, 201))
    version = created["feature_set_version"]
    ts["feature_set_id"], ts["feature_set_version_id"] = version["feature_set_id"], version["id"]
    if version["status"] == "disabled":
        session.call("POST", f"{base}/feature-set-versions/{version['id']}/status", {"status": "serving"})
    aliases = items(session.call("GET", f"{base}/aliases"), "aliases")
    alias = next((a for a in aliases if a["name"] == spec.alias), None)
    if alias is None:
        alias = session.call("POST", f"{base}/aliases", {"name": spec.alias, "object_type": spec.trigger,
                                                          "description": f"Isolation Forest scoring of {spec.trigger} (demo)"},
                             expected=(200, 201))
        alias = alias.get("alias", alias)
        log(f"{spec.slug}: anomaly alias {spec.alias}")
    if alias.get("feature_set_id") != version["feature_set_id"]:
        session.call("POST", f"{base}/aliases/{spec.alias}/training-source", {"feature_set_id": version["feature_set_id"]})
    settings = session.call("GET", f"{base}/training-settings")["training_settings"]
    overrides = {"training": {"window_days": 7, "min_rows": 1200}, "schedule": {"interval_hours": 24},
                 "shadow": {"min_samples": 50, "min_hours": 0, "max_hours": 24, "max_gate_sample": 2000}}
    if settings.get("overrides") != overrides:
        session.call("PUT", f"{base}/training-settings", {"overrides": overrides, "expected_revision": settings.get("revision", 0)})
    log(f"{spec.slug}: feature set {spec.feature_set['name']} v{version['version']} ({version['status']}), alias bound, training settings set")


def novelty_lookback(cfg: Config, session: BffSession, ts: dict[str, Any], spec: specs.TenantSpec) -> str:
    """DEMO_NOVELTY_LOOKBACK when set, else the longest lookback the tenant's seen-value sets can answer
    (their coverage age, capped by retention; see demo_novelty.py)."""
    if cfg.novelty_override:
        return cfg.novelty_override
    wanted = {body["name"] for body in spec.seen_sets}
    sets = [d for d in items(session.call("GET", f"/api/ingestion/tenants/{ts['tenant_id']}/seen-value-sets?limit=1000"),
                             "definitions") if d.get("name") in wanted]
    if {d["name"] for d in sets} != wanted:
        raise DemoError(f"{spec.slug}: seen-value sets {sorted(wanted - {d['name'] for d in sets})} not found")
    lookback = novelty.longest_valid_lookback(
        [datetime.fromisoformat(d["coverage_start_at"].replace("Z", "+00:00")) for d in sets],
        [int(d["retention_days"]) for d in sets], datetime.now(UTC))
    log(f"{spec.slug}: is_novel lookback {lookback} (longest the seen-value sets' coverage allows; "
        f"coverage since {max(d['coverage_start_at'] for d in sets)})")
    return lookback


def publish_iteration(session: BffSession, base: str, sid: str, iid: str, slug: str) -> None:
    """Validate, commit, prepare and publish a draft iteration: the product's publication path."""
    it = f"{base}/{sid}/iterations/{iid}"
    validation = session.call("POST", f"{it}/validate", {})
    if validation.get("validation", {}).get("valid") is not True:
        raise DemoError(f"{slug}: scenario validation failed: {json.dumps(validation)[:3000]}")
    session.call("POST", f"{it}/commit", {})
    prep = f"{base}/{sid}/publications/preparation"

    def prepared() -> bool:
        p = session.call("GET", f"{prep}?iteration_id={iid}").get("preparation", {})
        return p.get("preparation_finished") is True and p.get("preparation_required") is not True

    if not prepared():
        session.call("POST", prep, {"iteration_id": iid}, expected=(200, 202))
        wait_for(f"{slug} publication preparation", prepared, 600, 3)
    session.call("POST", f"{base}/{sid}/publications", {"action": "publish", "iteration_id": iid})


def roll_out_novelty_lookback(session: BffSession, ts: dict[str, Any], spec: specs.TenantSpec, lookback: str) -> None:
    """Bring the live scenario's is_novel lookbacks to `lookback` through draft -> publish: a new iteration
    copied from the live one in which only the lookback constants (and the descriptions that name them)
    change. Nothing happens when the live iteration already has that lookback; a matching draft left by
    an interrupted run is resumed instead of copied again."""
    tid, sid = ts["tenant_id"], ts["scenario_id"]
    base = f"/api/decisions/tenants/{tid}/scenarios"
    scenario = next((s for s in items(session.call("GET", base), "scenarios") if s["id"] == sid), {})
    live_id = scenario.get("live_iteration_id")
    if not live_id:
        raise DemoError(f"{spec.slug}: scenario {sid} has no live iteration")
    live_rules = items(session.call("GET", f"{base}/{sid}/iterations/{live_id}/rules"), "rules")
    changes = novelty.plan_lookback_rollout(live_rules, lookback)
    if not changes:
        log(f"{spec.slug}: live scenario already uses is_novel lookback {lookback}")
        return
    draft_id = None
    for iteration in sorted(items(session.call("GET", f"{base}/{sid}/iterations"), "iterations"),
                            key=lambda i: i.get("version", 0), reverse=True):
        if iteration.get("status") != "draft":
            continue
        rules = items(session.call("GET", f"{base}/{sid}/iterations/{iteration['id']}/rules"), "rules")
        if novelty.same_rules_except_lookback(rules, live_rules, lookback):
            draft_id = iteration["id"]
            log(f"{spec.slug}: resuming lookback draft v{iteration.get('version')}")
        break
    if draft_id is None:
        draft = session.call("POST", f"{base}/{sid}/iterations/{live_id}/draft", {}, expected=(201,))["iteration"]
        draft_id = draft["id"]
        by_stable = {r["stable_rule_id"]: r for r in items(session.call("GET", f"{base}/{sid}/iterations/{draft_id}/rules"), "rules")}
        for change in changes:
            target = by_stable[change.rule["stable_rule_id"]]
            session.call("PUT", f"{base}/{sid}/iterations/{draft_id}/rules/{target['id']}", {
                "display_order": target["display_order"], "name": target["name"], "description": change.description,
                "formula": change.formula, "score_modifier": target["score_modifier"], "rule_group": target["rule_group"],
                "snooze_group_id": target.get("snooze_group_id"), "stable_rule_id": target["stable_rule_id"]})
        log(f"{spec.slug}: draft v{draft['version']} from the live iteration with is_novel lookback "
            f"{sorted(novelty.lookbacks(changes[0].rule['formula']))} -> {lookback} in {len(changes)} rule(s)")
    publish_iteration(session, base, sid, draft_id, spec.slug)
    log(f"{spec.slug}: published the is_novel lookback {lookback}")


def seed_scenario(session: BffSession, ts: dict[str, Any], spec: specs.TenantSpec) -> bool:
    """Creates and publishes the demo scenario; False (nothing done) when it is already live."""
    tid = ts["tenant_id"]
    base = f"/api/decisions/tenants/{tid}/scenarios"
    scenarios = items(session.call("GET", base), "scenarios")
    scenario = next((s for s in scenarios if s["name"] == spec.scenario_name), None)
    if scenario and scenario.get("live_iteration_id"):
        ts["scenario_id"] = scenario["id"]
        log(f"{spec.slug}: scenario already live ({scenario['id']})")
        return False
    if scenario is None:
        scenario = session.call("POST", base, {"name": spec.scenario_name, "description": spec.scenario_description,
                                               "trigger_object_type": spec.trigger}, expected=(201,))["scenario"]
    sid = ts["scenario_id"] = scenario["id"]
    wanted = [r.name for r in spec.rules]
    iid = None
    # Resume a draft left by an interrupted run when it already holds exactly the demo's rules.
    for iteration in sorted(items(session.call("GET", f"{base}/{sid}/iterations"), "iterations"),
                            key=lambda i: i.get("version", 0), reverse=True):
        if iteration.get("status") == "draft":
            rules = items(session.call("GET", f"{base}/{sid}/iterations/{iteration['id']}/rules"), "rules")
            if sorted(r["name"] for r in rules) == sorted(wanted):
                iid = iteration["id"]
                log(f"{spec.slug}: resuming draft iteration v{iteration.get('version')}")
            break
    it = f"{base}/{sid}/iterations/{{}}"
    if iid is None:
        iid = session.call("POST", f"{base}/{sid}/iterations", {}, expected=(201,))["iteration"]["id"]
        it = it.format(iid)
        session.call("PUT", it, {"trigger_formula": specs.eq(specs.const(1), 1), **specs.THRESHOLDS, "schedule": ""})
        for order, rule in enumerate(spec.rules, start=1):
            session.call("POST", f"{it}/rules", {"display_order": order, "name": rule.name, "description": rule.description,
                                                 "formula": rule.formula, "score_modifier": rule.score, "rule_group": rule.group,
                                                 "stable_rule_id": rule.stable_id}, expected=(201,))
    publish_iteration(session, base, sid, iid, spec.slug)
    log(f"{spec.slug}: scenario '{spec.scenario_name}' published with {len(spec.rules)} rules")
    return True


def seed_workflows(session: BffSession, ts: dict[str, Any], spec: specs.TenantSpec) -> None:
    tid, sid = ts["tenant_id"], ts["scenario_id"]
    page = session.call("GET", f"/api/workflows/scenarios/{sid}")
    have = {r["id"] for r in page.get("rules", [])}

    def wid(name: str) -> str:
        return str(uuid.uuid5(NAMESPACE, f"{tid}:{name}"))

    signals = [{"id": wid("signal-subject"), **spec.risk_signal_subject, "signal": specs.SIGNAL, "weight": 40, "ttl_seconds": 86400}]
    if spec.slug == "wallet-api":
        signals.append({"id": wid("signal-wallet"), "subject_type": "wallet", "subject_field": "customer_wallet",
                        "signal": specs.SIGNAL, "weight": 30, "ttl_seconds": 86400})
    rules = [
        {"id": wid("wf-flag"), "name": "Flag the subject of blocked or declined decisions", "enabled": True,
         "outcomes": ["block_and_review", "decline"], "action_type": "set_risk_signal", "inbox_id": "", "title": "",
         "tag_ids": [], "risk_signals": signals, "continue_evaluation": True},
        {"id": wid("wf-case"), "name": "Open a case for blocked or declined decisions", "enabled": True,
         "outcomes": ["block_and_review", "decline"], "action_type": "add_to_case_if_possible", "inbox_id": ts["inbox_id"],
         "title": f"{spec.default_name}: high-risk decision", "tag_ids": [], "risk_signals": []},
    ]
    for rule in rules:
        if rule["id"] not in have:
            session.call("PUT", f"/api/workflows/scenarios/{sid}/rules/{rule['id']}", rule)
            log(f"{spec.slug}: workflow '{rule['name']}'")
    log(f"{spec.slug}: workflows ready")


def seed_monitors(session: BffSession, ts: dict[str, Any], spec: specs.TenantSpec) -> None:
    tid = ts["tenant_id"]
    base = f"/api/decisions/tenants/{tid}/monitors"
    wanted = (specs.wallet_monitors(ts["inbox_id"]) if spec.slug == "wallet-api"
              else specs.disbursement_monitors(ts["inbox_id"], ts["rollups"]["db_float_amount"]))
    have = {m["name"]: m for m in items(session.call("GET", base), "monitors")}
    ids = {}
    for monitor in wanted:
        if monitor["name"] in have:
            existing = have[monitor["name"]]
            ids[monitor["name"]] = existing["id"]
            reconcile_monitor_population(session, base, spec, monitor, existing)
            continue
        created = session.call("POST", base, {**monitor, "enabled": True}, expected=(200, 201))
        ids[monitor["name"]] = created.get("monitor", created)["id"]
        log(f"{spec.slug}: monitor {monitor['name']}")
    ts["monitors"] = ids


def reconcile_monitor_population(session: BffSession, base: str, spec: specs.TenantSpec, wanted: dict[str, Any],
                                 existing: dict[str, Any]) -> None:
    """Apply the wanted source population to an existing rollup monitor. Only the population is changed;
    the rest of the stored definition is kept. Monitors created before populations existed were migrated
    to baseline_eligible, so re-running seed moves them to what the demo spec asks for."""
    want = wanted["spec"]["source"].get("population")
    stored = dict(existing.get("spec") or {})
    source = dict(stored.get("source") or {})
    if want is None or source.get("type") != "rollup" or source.get("population") == want:
        return
    source["population"] = want
    stored["source"] = source
    body = {"name": existing["name"], "description": existing.get("description", ""), "severity": existing["severity"],
            "spec": stored, "expected_version": existing["version"]}
    session.call("PUT", f"{base}/{existing['id']}", body)
    previous = (existing.get("spec") or {}).get("source", {}).get("population", "unset")
    log(f"{spec.slug}: monitor {existing['name']} population {previous} -> {want}")


def seed_entities(cfg: Config, state: dict[str, Any], spec: specs.TenantSpec) -> None:
    api = client_api(cfg, state, spec.slug)
    for table, rows in traffic.entity_rows(spec.slug, datetime.now(UTC)).items():
        ingest_batch(api, spec.slug, table, rows)
    log(f"{spec.slug}: reference entities ingested")


# --- traffic plumbing ---------------------------------------------------------------------------

def ingest_batch(api: ClientApi, slug: str, table: str, rows: list[dict[str, Any]]) -> None:
    result = api.call("POST", "ingestion", f"/v1/tenants/{api.tenant_id}/ingest/{table}/batch", rows, expected=(200,), timeout=180)
    if len(result.get("results", [])) != len(rows):
        raise DemoError(f"{slug}: batch into {table} returned {len(result.get('results', []))} results for {len(rows)} rows")


class Decider:
    """Ingest a record, then ask for the synchronous multi-scenario decision on the same object id."""

    def __init__(self, api: ClientApi, spec: specs.TenantSpec) -> None:
        self.api = api
        self.spec = spec

    def decide(self, record: dict[str, Any], ingest: bool = True) -> dict[str, Any]:
        tid = self.api.tenant_id
        if ingest:
            self.api.call("POST", "ingestion", f"/v1/tenants/{tid}/ingest/{self.spec.trigger}", record, expected=(200, 201, 202))
        fields = {k: v for k, v in record.items() if k != "object_id"}
        started = time.perf_counter()
        payload = self.api.call("POST", "decisions", f"/v1/tenants/{tid}/decisions/all",
                                {"object_id": record["object_id"], "object_type": self.spec.trigger, "fields": fields}, expected=(200,))
        latency = (time.perf_counter() - started) * 1000
        return summarise(payload, latency, self.spec)


def summarise(payload: dict[str, Any], latency_ms: float, spec: specs.TenantSpec) -> dict[str, Any]:
    results = payload.get("result", {}).get("results", [])
    decision = next((r.get("decision") for r in results if r.get("decision")), None) or {}
    executions = [e for r in results for e in (r.get("rule_executions") or [])]
    hits = sorted((e for e in executions if e.get("outcome") == "hit"), key=lambda e: -(e.get("score_modifier") or 0))
    anomaly = None
    for e in executions:
        anomaly = find_function_value(e.get("evaluation"), "anomaly_score")
        if anomaly is not None:
            break
    return {"outcome": decision.get("outcome", "none"), "score": decision.get("score"), "decision_id": decision.get("id"),
            "hits": [f"{e['rule_name']}(+{e.get('score_modifier', 0)})" for e in hits], "anomaly": anomaly, "latency_ms": latency_ms,
            "errors": [e["rule_name"] for e in executions if e.get("outcome") == "error"]}


def find_function_value(node: Any, function: str) -> Any:
    stack = [node]
    while stack:
        current = stack.pop()
        if isinstance(current, dict):
            if current.get("function") == function and current.get("return_value") is not None:
                return current["return_value"]
            stack.extend(v for v in current.values() if isinstance(v, (dict, list)))
        elif isinstance(current, list):
            stack.extend(current)
    return None


def entity_of(slug: str, record: dict[str, Any]) -> str:
    if slug == starter_mod.SLUG:
        return record["api_key_id"]
    return record["key_id"] if slug == "wallet-api" else f"{record['client_id']}/{record['batch_id']}"


def print_decision(slug: str, record: dict[str, Any], result: dict[str, Any], note: str = "") -> None:
    anomaly = "-" if result["anomaly"] is None else f"{float(result['anomaly']):5.1f}"
    score = "-" if result["score"] is None else str(result["score"])
    rules = ", ".join(result["hits"][:3]) or "-"
    line = (f"{datetime.now().strftime('%H:%M:%S')} {slug:13} {entity_of(slug, record):28} GHS {record['amount']:>10,.2f} "
            f"{result['outcome']:16} score={score:>4} anomaly={anomaly:>5} {result['latency_ms']:6.0f}ms  {rules}")
    if result["errors"]:
        line += f"  ERRORS: {','.join(result['errors'])}"
    if note:
        line += f"  <- {note}"
    print(line, flush=True)


class Stats:
    def __init__(self) -> None:
        self.lock = threading.Lock()
        self.latencies: list[float] = []
        self.outcomes: dict[str, dict[str, int]] = {}

    def add(self, slug: str, result: dict[str, Any]) -> None:
        with self.lock:
            self.latencies.append(result["latency_ms"])
            per = self.outcomes.setdefault(slug, {})
            per[result["outcome"]] = per.get(result["outcome"], 0) + 1

    def report(self) -> str:
        with self.lock:
            if not self.latencies:
                return "no decisions"
            values = sorted(self.latencies)
            p = lambda q: values[min(len(values) - 1, int(q * len(values)))]  # noqa: E731
            return (f"{len(values)} decisions, decide latency p50={p(0.5):.0f}ms p95={p(0.95):.0f}ms p99={p(0.99):.0f}ms; "
                    f"outcomes {json.dumps(self.outcomes, sort_keys=True)}")


# --- history ------------------------------------------------------------------------------------

def history(cfg: Config, args: argparse.Namespace) -> None:
    with demo_operation_lock(cfg):
        run_history(cfg, args)


def rds_rollup_pending(url_file: Path, tenant_id: str) -> bool:
    command = [sys.executable, str(ROOT / "tools/rds-demo/rds-demo.py"), "rollup-backlog",
               "--database-url-file", str(url_file), "--target-file", str(ROOT / ".local/ec2/rds-target"),
               "--tenant-id", tenant_id]
    try:
        result = subprocess.run(command, capture_output=True, text=True, timeout=15, check=False)
    except subprocess.TimeoutExpired as exc:
        raise DemoError("RDS rollup backlog check timed out") from exc
    if result.returncode:
        raise DemoError(f"RDS rollup backlog check failed: {result.stderr.strip()[-500:]}")
    try:
        payload = json.loads(result.stdout)
        if payload["tenant_id"] == tenant_id and type(payload["pending_rollup_deltas"]) is bool:
            return payload["pending_rollup_deltas"]
    except (ValueError, KeyError, TypeError):
        pass
    raise DemoError("RDS rollup backlog check returned an invalid response")


def history_preflight(cfg: Config, state: dict[str, Any], database_url_file: Path) -> None:
    if state.get("target") != {"origin": cfg.origin, "project": cfg.project} or not state.get("seeded_at"):
        raise DemoError("history requires completed seed state for this EC2 origin and Compose project")
    tenants = {t.get("external_key"): t for t in items(cfg.admin("GET", "/v1/tenants"), "tenants")}
    for spec in cfg.tenants:
        tenant = tenants.get(spec.slug, {})
        tenant_id = tenant_state(state, spec.slug).get("tenant_id")
        if not tenant_id or tenant_id != tenant.get("id") or tenant.get("status") != "active":
            raise DemoError(f"{spec.slug}: the seed state does not match an active demo tenant on this deployment")
        rds_rollup_pending(database_url_file, tenant_id)
        client_api(cfg, state, spec.slug).token()


def run_history(cfg: Config, args: argparse.Namespace) -> None:
    path = cfg.demo_dir / "state.json"
    state = load_state(path)
    if cfg.project:
        history_preflight(cfg, state, args.database_url_file)
    end = datetime.now(UTC) - timedelta(minutes=2)
    start = end - timedelta(days=args.days)
    sample_from = end - timedelta(days=7)
    generators = {"wallet-api": lambda: traffic.WalletGenerator(seed=7, scale=args.scale).history(start, end),
                  "disbursements": lambda: traffic.DisbursementGenerator(seed=8).history(start, end, scale=args.scale)}
    replay: dict[str, list[dict[str, Any]]] = {}
    for spec in cfg.tenants:
        api = client_api(cfg, state, spec.slug)
        log(f"{spec.slug}: streaming backdated records ({start:%Y-%m-%d %H:%M} .. {end:%Y-%m-%d %H:%M} UTC) in batches of 500")
        started = time.monotonic()
        sampler = random.Random(11)
        sample: list[dict[str, Any]] = []
        seen_recent = rows = 0
        in_flight: set[Any] = set()
        batch: list[dict[str, Any]] = []
        with ThreadPoolExecutor(max_workers=args.workers) as pool:
            def flush() -> None:
                nonlocal batch
                if batch:
                    in_flight.add(pool.submit(ingest_batch, api, spec.slug, spec.trigger, batch))
                    batch = []
                while len(in_flight) >= args.workers * 2:  # bounded memory: wait for the oldest work
                    done = next(as_completed(in_flight))
                    in_flight.discard(done)
                    done.result()

            for row in generators[spec.slug]():
                rows += 1
                batch.append(row)
                if row["created_at"] >= traffic.iso(sample_from):
                    # Reservoir sample over the last 7 days: the anomaly model learns every hour of day.
                    seen_recent += 1
                    if len(sample) < args.replay:
                        sample.append(row)
                    elif (j := sampler.randrange(seen_recent)) < args.replay:
                        sample[j] = row
                if len(batch) == 500:
                    flush()
                    if rows % 100_000 < 500:
                        log(f"{spec.slug}: {rows:,} records ingested ({rows / (time.monotonic() - started):,.0f}/s)")
            flush()
            for future in as_completed(in_flight):
                future.result()
        log(f"{spec.slug}: {rows:,} records ingested in {time.monotonic() - started:.0f}s")
        replay[spec.slug] = sample
        tenant_state(state, spec.slug)["history"] = {"rows": rows, "start": start.isoformat(), "end": end.isoformat(),
                                                     "loaded_at": datetime.now(UTC).isoformat()}
        save_state(state, path)
    log("waiting for the rollup applier and profile refresh to cover the history (event-time baselines)")
    for spec in cfg.tenants:
        wait_profiles_refreshed(cfg, state, spec, args.database_url_file)
    for spec in cfg.tenants:
        replay_for_training(cfg, state, spec, replay[spec.slug], args.workers)
    log("history complete" if cfg.project else "history complete; next: demo.sh train")


def wait_profiles_refreshed(cfg: Config, state: dict[str, Any], spec: specs.TenantSpec,
                            database_url_file: Path | None = None) -> None:
    """Ingest captures rollup deltas; the applier folds them into buckets (every 5 s) and the profile
    refresh recomputes dirty entities (every 30 s in the demo). Wait for both, in that order: no
    pending delta left for the tenant (read-only check of the documented monitor view
    core_ingestion.rollup_pending_deltas_v1), then a refresh pass that ended after that moment."""
    ts = tenant_state(state, spec.slug)
    session = cfg.session(cfg.users(spec)[0][0])
    session.login()
    tenant = ts["tenant_id"]
    uuid.UUID(tenant)  # interpolated into the read-only query below

    def applied() -> bool:
        if database_url_file is not None:
            return not rds_rollup_pending(database_url_file, tenant)
        rows = psql(f"SELECT EXISTS (SELECT 1 FROM core_ingestion.rollup_pending_deltas_v1 WHERE tenant_id = '{tenant}')")
        return rows == [["f"]]

    wait_for(f"{spec.slug} rollup deltas to be applied", applied, 600, 3)
    after = datetime.now(UTC)

    def refreshed() -> bool:
        defs = items(session.call("GET", f"/api/ingestion/tenants/{ts['tenant_id']}/profiles"), "definitions")
        wanted = {(p["name"], scope) for p in spec.profiles
                  for scope in (("entity", "peer_group") if p.get("segment_field") else ("entity",))}
        stamps = {(d["profile"]["name"], d["profile"].get("scope", "entity")): d["profile"].get("last_refreshed_at")
                  for d in defs if d["rollup"].get("status") == "ready"}
        return all((stamp := stamps.get(key)) and datetime.fromisoformat(stamp.replace("Z", "+00:00")) > after
                   for key in wanted)

    wait_for(f"{spec.slug} profile refresh", refreshed, 600, 10)
    log(f"{spec.slug}: profiles refreshed")


def replay_for_training(cfg: Config, state: dict[str, Any], spec: specs.TenantSpec, rows: list[dict[str, Any]], workers: int) -> None:
    """Decide the most recent history records again (already ingested) so the decision engine logs their
    feature vectors; the anomaly trainer learns from that log."""
    decider = Decider(client_api(cfg, state, spec.slug), spec)
    stats = Stats()
    log(f"{spec.slug}: deciding {len(rows)} history records sampled over the last 7 days to log anomaly feature vectors")
    with ThreadPoolExecutor(max_workers=workers) as pool:
        futures = [pool.submit(decider.decide, row, False) for row in rows]
        for n, future in enumerate(as_completed(futures), start=1):
            stats.add(spec.slug, future.result())
            if n % 200 == 0:
                log(f"{spec.slug}: {n}/{len(rows)} replayed")
    log(f"{spec.slug}: replay done: {stats.report()}")


# --- train --------------------------------------------------------------------------------------

def train(cfg: Config, args: argparse.Namespace) -> None:
    state = load_state()
    pending = {spec.slug: spec for spec in cfg.tenants}
    by_slug = {}
    for spec in cfg.tenants:
        session = cfg.session(cfg.users(spec)[0][0])
        session.login()
        by_slug[spec.slug] = session
    deadline = time.monotonic() + args.timeout
    last: dict[str, str] = {}
    while pending:
        for slug, spec in list(pending.items()):
            ts, session = tenant_state(state, slug), by_slug[slug]
            base = f"/api/decisions/tenants/{ts['tenant_id']}/anomaly"
            alias = session.call("GET", f"{base}/aliases/{spec.alias}")
            alias = alias.get("alias", alias)
            if alias.get("active_model_id"):
                log(f"{slug}: alias {spec.alias} serves model {alias['active_model_id']}")
                ts["active_model_id"] = alias["active_model_id"]
                save_state(state)
                del pending[slug]
                continue
            approvals = [a for a in items(session.call("GET", f"{base}/approvals"), "approvals")
                         if a.get("alias_id") == alias["id"] and a.get("status") == "requested"]
            if approvals:
                approval = approvals[0]
                detail = session.call("GET", f"{base}/approvals/{approval['id']}").get("approval", {})
                log(f"{slug}: gate requested approval ({approval['reason']}) of model {approval['model_id']}; "
                    f"comparison: {json.dumps(detail.get('comparison'))[:400]}")
                session.call("POST", f"{base}/approvals/{approval['id']}/approve",
                             {"note": "Approved by the demo tenant administrator after reviewing the shadow comparison."})
                log(f"{slug}: approved")
                continue
            requests = items(session.call("GET", f"{base}/feature-set-versions/{ts['feature_set_version_id']}/training-requests"),
                             "training_requests")
            models = items(session.call("GET", f"{base}/feature-set-versions/{ts['feature_set_version_id']}/models"), "models")
            summary = (f"training requests {[r.get('status') for r in requests[:3]]}, "
                       f"models {[(m.get('status'), m.get('id', '')[:8]) for m in models[:3]]}")
            if last.get(slug) != summary:
                log(f"{slug}: {summary}")
                last[slug] = summary
        if pending and time.monotonic() > deadline:
            raise DemoError(f"models not active after {args.timeout}s for {', '.join(pending)}; see `demo.sh logs anomaly-trainer`")
        if pending:
            time.sleep(10)
    log("anomaly models active for both tenants")


def retrain(cfg: Config, args: argparse.Namespace) -> None:
    """Retrain over the active models through the normal flow (demo_retrain.py explains how)."""
    state = load_state()
    sessions, targets = {}, []
    started = datetime.now(UTC)
    for spec in cfg.tenants:
        session = cfg.session(cfg.users(spec)[0][0])
        session.login()
        sessions[spec.slug] = session
        ts = tenant_state(state, spec.slug)
        targets.append(retrain_mod.Target(slug=spec.slug, tenant_id=ts["tenant_id"], alias=spec.alias,
                                          version_id=ts["feature_set_version_id"], started_at=started))
    result = retrain_mod.run(sessions, targets, args.timeout, log, keep_settings=args.keep_settings)
    for slug, model_id in result.items():
        tenant_state(state, slug)["active_model_id"] = model_id
    save_state(state)
    log(f"retrained anomaly models active: {retrain_mod.summary(result)}")


# --- live and attacks ---------------------------------------------------------------------------

LIVE_PID_FILE = DEMO_DIR / "live.pid"
LIVE_STATUS_FILE = DEMO_DIR / "live-status.json"
LIVE_LOG_HINT = ".local/demo/live.log"


def live(cfg: Config, args: argparse.Namespace) -> None:
    """Live traffic until stopped. Outages (token refusals, service restarts) put the generator in a
    degraded state instead of stopping it; see demo_live.py for states, backoff and give-up rules."""
    state = load_state()
    deciders = {spec.slug: Decider(client_api(cfg, state, spec.slug), spec) for spec in cfg.tenants}
    starter = starter_mod.live_source(cfg, state, sys.modules[__name__])  # None until seeded
    if starter:
        deciders[starter_mod.SLUG] = starter[0]
    apis = [d.api for d in deciders.values()]
    for api in apis:
        api.check_configuration()
    wallet = traffic.WalletGenerator(seed=int(time.time()))
    disb = traffic.DisbursementGenerator(seed=int(time.time()) + 1)
    stats = Stats()
    stop_at = time.monotonic() + args.duration if args.duration else None
    pending_lines: list[tuple[datetime, dict[str, Any]]] = []  # disbursement lines due at a wall-clock time
    tick = 0.1

    def skew_seconds() -> float | None:
        return next((a.clock_skew for a in apis if a.clock_skew is not None), None)

    def skew_note() -> str | None:
        return next((note for note in (a.skew_note() for a in apis) if note), None)

    controller = live_mod.LiveController(give_up_after=args.give_up_after * 60, emit=log,
                                         skew_note=skew_note, skew_seconds=skew_seconds)
    status_file = live_mod.StatusFile(LIVE_STATUS_FILE)

    def run(slug: str, record: dict[str, Any], ticket: live_mod.Ticket) -> None:
        try:
            result = deciders[slug].decide(record)
        except Exception as exc:  # noqa: BLE001 - every failure is classified; non-healable ones stop the loop
            controller.failed(ticket, exc)
            return
        controller.succeeded(ticket)
        stats.add(slug, result)
        print_decision(slug, record, result)

    def submit(slug: str, record: dict[str, Any]) -> None:
        ticket = controller.admit()
        if ticket is not None:  # None: degraded and not yet time to retry, or too much in flight; dropped
            pool.submit(run, slug, record, ticket)

    def terminate(signum: int, frame: Any) -> None:
        raise KeyboardInterrupt

    with live_mod.PidFile(LIVE_PID_FILE):
        previous = signal.signal(signal.SIGTERM, terminate)
        pool = ThreadPoolExecutor(max_workers=8)
        now = datetime.now(UTC)
        log(f"live traffic (Ctrl-C or `demo.sh live-stop` to stop; pid {os.getpid()}): same rate model as the history, "
            f"x{args.scale}; now about {traffic.wallet_rate(now, args.scale):.2f} wallet transactions/s and "
            f"{traffic.disb_batch_rate(now, len(disb.clients), args.scale) * 3600:.1f} disbursement batches/h; "
            f"outages pause submissions and retry, giving up after "
            f"{f'{args.give_up_after:g} min' if args.give_up_after > 0 else 'never'}")
        last_report = time.monotonic()
        try:
            status_file.maybe_write(controller)
            while stop_at is None or time.monotonic() < stop_at:
                now = datetime.now(UTC)
                for _ in range(traffic._poisson(wallet.rng, traffic.wallet_rate(now, args.scale) * tick)):
                    record = wallet.transaction(now)
                    if record:
                        submit("wallet-api", record)
                for _ in range(traffic._poisson(disb.rng, traffic.disb_batch_rate(now, len(disb.clients), args.scale) * tick)):
                    lines = disb.batch(disb.rng.choice(disb.clients), now)
                    pending_lines.extend((datetime.fromisoformat(r["created_at"].replace("Z", "+00:00")), r) for r in lines)
                    pending_lines.sort(key=lambda item: item[0])
                for record in starter[1].due(now, tick) if starter else []:
                    submit(starter_mod.SLUG, record)
                while pending_lines and pending_lines[0][0] <= now:
                    _, record = pending_lines.pop(0)
                    record["created_at"] = traffic.iso(now)
                    submit("disbursements", record)
                controller.tick()
                status_file.maybe_write(controller)
                if controller.stop_reason:
                    raise DemoError(controller.stop_reason)
                if time.monotonic() - last_report >= 60:
                    log(stats.report())
                    last_report = time.monotonic()
                time.sleep(tick)
        except KeyboardInterrupt:
            controller.stop("stopped by signal")
        finally:
            signal.signal(signal.SIGTERM, signal.SIG_IGN)  # let the cleanup below finish
            controller.stop("stopped")
            pool.shutdown(wait=True, cancel_futures=True)
            signal.signal(signal.SIGTERM, previous)
            snapshot = controller.snapshot()
            snapshot["state"] = "gave_up" if (controller.stop_reason or "").startswith("giving up") else "stopped"
            status_file.write(snapshot)
            log(stats.report())


def live_status(cfg: Config, args: argparse.Namespace) -> None:
    """Whether a generator is running, where it logs, its state and the last decision time."""
    pid = live_mod.running_generator_pid(LIVE_PID_FILE)
    status: dict[str, Any] = {}
    if LIVE_STATUS_FILE.exists():
        try:
            status = json.loads(LIVE_STATUS_FILE.read_text())
        except ValueError:
            status = {}
    now = datetime.now(UTC)

    def ago(stamp: str | None) -> str:
        if not stamp:
            return "never"
        moment = datetime.fromisoformat(stamp.replace("Z", "+00:00"))
        return f"{stamp} ({live_mod.format_duration((now - moment).total_seconds())} ago)"

    unmanaged = [p for p in live_mod.find_generators() if p != pid]
    for other in unmanaged:
        print(f"live generator without a pid file (older version?): pid {other}; stop it with `kill {other}`; "
              f"log: {live_mod.stdout_path(other) or 'unknown'}")
    if pid is None:
        stale = " (stale pid file removed)" if LIVE_PID_FILE.exists() else ""
        if LIVE_PID_FILE.exists():
            LIVE_PID_FILE.unlink()
        print(f"live generator: not running{stale}")
        print(f"  start it: nohup tools/local-demo/demo.sh live > {LIVE_LOG_HINT} 2>&1 &")
    else:
        print(f"live generator: running, pid {pid}, started {status.get('started_at') if status.get('pid') == pid else 'unknown'}")
        print(f"  log: {live_mod.stdout_path(pid) or 'stdout is not a file (started in a terminal?)'}")
    if status:
        current = pid is not None and status.get("pid") == pid
        label = "state" if current else "last recorded state (previous run)"
        print(f"  {label}: {status.get('state')} since {status.get('since')}; status written {ago(status.get('updated_at'))}")
        print(f"  decisions {status.get('decisions')}, failed requests {status.get('failures')}, "
              f"records skipped while degraded {status.get('skipped_while_degraded')}, "
              f"dropped for overload {status.get('dropped_overload')}")
        print(f"  last decision: {ago(status.get('last_decision_at'))}")
        skew = status.get("skew_seconds")
        if skew is not None:
            print(f"  host clock minus server clock (gateway Date header): {skew:+.0f} s"
                  f"{'  <- client proofs fail beyond 5 s' if abs(skew) >= 5 else ''}")
        if status.get("last_error"):
            print(f"  last error: {status['last_error']}")
        if status.get("stop_reason") and not current:
            print(f"  ended: {status['stop_reason']}")
    if pid is None or not status:
        state = load_state()
        for spec in cfg.tenants:
            tid = tenant_state(state, spec.slug).get("tenant_id")
            if not tid:
                continue
            uuid.UUID(tid)  # interpolated into the read-only query below
            rows = psql(f"SELECT max(created_at) FROM core.decisions WHERE tenant_id = '{tid}'")
            print(f"  {spec.slug}: last decision in core.decisions {rows[0][0] if rows and rows[0] and rows[0][0] else 'none'}")


def live_stop(cfg: Config, args: argparse.Namespace) -> None:
    """Stops the running generator with SIGTERM (it finishes in-flight requests, writes its final status)."""
    pid = live_mod.running_generator_pid(LIVE_PID_FILE)
    if pid is None:
        print("live generator: not running")
        return
    os.kill(pid, signal.SIGTERM)
    deadline = time.monotonic() + args.timeout
    while time.monotonic() < deadline:
        if live_mod.process_command(pid) is None:
            print(f"live generator pid {pid} stopped")
            return
        time.sleep(0.5)
    raise DemoError(f"live generator pid {pid} still running {args.timeout:g} s after SIGTERM")


def attack(cfg: Config, args: argparse.Namespace) -> None:
    state = load_state()
    deciders = {spec.slug: Decider(client_api(cfg, state, spec.slug), spec) for spec in cfg.tenants}
    names = traffic.ATTACKS if args.name == "all" else [args.name]
    wallet, disb = traffic.WalletGenerator(seed=int(time.time())), traffic.DisbursementGenerator(seed=int(time.time()) + 3)
    summary = []
    for name in names:
        stats = Stats()
        log(f"=== attack: {name}")
        for step in traffic.attack_steps(name, wallet, disb, datetime.now(UTC)):
            time.sleep(step.pause)
            step.record["created_at"] = traffic.iso(datetime.now(UTC))
            result = deciders[step.tenant].decide(step.record)
            stats.add(step.tenant, result)
            print_decision(step.tenant, step.record, result, step.note)
        log(f"{name}: {stats.report()}")
        summary.append((name, stats.outcomes))
        if name != names[-1]:
            time.sleep(args.gap)
    log("attack summary: " + "; ".join(f"{n}={json.dumps(o, sort_keys=True)}" for n, o in summary))


def outcomes(cfg: Config, args: argparse.Namespace) -> None:
    """Investigator outcomes on a sample of open cases (demo_outcomes.py explains which and why)."""
    state = load_state()
    targets = []
    for spec in cfg.tenants:
        (admin, _, _), (analyst, _, _) = cfg.users(spec)
        reader, closer = cfg.session(admin), cfg.session(analyst)
        reader.login()
        if not args.dry_run:
            closer.login()
        targets.append(outcomes_mod.Target(spec.slug, tenant_state(state, spec.slug)["tenant_id"], reader, closer))
    outcomes_mod.run(targets, max_cases=args.max_cases, scan_limit=args.scan_limit, dry_run=args.dry_run, log=log)


# --- status and login check ---------------------------------------------------------------------

def status(cfg: Config, args: argparse.Namespace) -> None:
    state = load_state()
    for spec in cfg.tenants:
        ts = tenant_state(state, spec.slug)
        session = cfg.session(cfg.users(spec)[0][0])
        session.login()
        tid = ts["tenant_id"]
        d = f"/api/decisions/tenants/{tid}"
        counts = {}
        for outcome in ("approve", "review", "block_and_review", "decline"):
            payload = session.call("GET", f"{d}/decisions/count?outcome={outcome}")
            counts[outcome] = payload.get("count", payload)
        alias = session.call("GET", f"{d}/anomaly/aliases/{spec.alias}")
        alias = alias.get("alias", alias)
        signals = items(session.call("GET", f"{d}/monitor-signals"), "signals", "monitor_signals")
        cases = session.call("GET", f"/api/cases/tenants/{tid}/cases?inbox_id={ts['inbox_id']}")
        case_list = items(cases, "cases", "items")
        anomaly_signals = items(session.call("GET", f"{d}/anomaly/signals?open=true"), "signals")
        print(f"\n{spec.slug} ({cfg.display_name(spec)}), tenant {tid}")
        print(f"  decisions by outcome: {json.dumps(counts)}")
        print(f"  anomaly alias {spec.alias}: active model {alias.get('active_model_id') or 'none'}; open anomaly-health signals {len(anomaly_signals)}")
        print(f"  cases in '{spec.inbox_name}': {len(case_list)}{'+' if (cases.get('pagination') or {}).get('has_more') or cases.get('next_cursor') else ''}")
        for case in case_list[:5]:
            print(f"    - {case.get('name') or case.get('title')} [{case.get('status')}]")
        detections = [s for s in signals if s.get("kind") == "detection"]
        print(f"  monitor signals: {len(detections)} detection, {len(signals) - len(detections)} operational")
        for signal in signals[:6]:
            if signal.get("kind") == "detection":
                print(f"    - {signal.get('monitor_name')} [{signal.get('state')}] {signal.get('group_key') or 'tenant-wide'}: "
                      f"observed {signal.get('peak_observed')} vs threshold {signal.get('threshold')} "
                      f"(first window {signal.get('first_window_start')}, {signal.get('windows_breached')} window(s) breached)")
            else:
                print(f"    - {signal.get('monitor_name')} [{signal.get('state')}] operational {signal.get('code')}: "
                      f"{(signal.get('detail') or {}).get('error', '')}")


def login_check(cfg: Config, args: argparse.Namespace) -> None:
    state = load_state()
    pages = ["/dashboard", "/your-data", "/statistical-definitions", "/detection", "/models", "/monitors", "/cases", "/cases/inboxes"]
    accounts = [email for spec in cfg.tenants for email, _, _ in cfg.users(spec)]
    if len({cfg.password(email) for email in accounts}) != len(accounts):
        raise DemoError("demo accounts share a password; run `tools/local-demo/demo.sh sync-identity` to give each its own")
    for spec in cfg.tenants:
        tid = tenant_state(state, spec.slug)["tenant_id"]
        for email, _, role in cfg.users(spec):
            # Another account's password must be refused. Checked before the real sign-in, whose success
            # clears the identity provider's failed-attempt count.
            other = accounts[(accounts.index(email) + 1) % len(accounts)]
            try:
                BffSession(cfg.origin, email, cfg.password(other)).login()
            except DemoError as exc:
                if "rejected" not in str(exc):
                    raise
                print(f"{spec.slug}: {email} refuses the password of {other}")
            else:
                raise DemoError(f"{email} accepted the password of {other}")
            session = cfg.session(email)
            session.login()
            me = session.call("GET", "/api/auth/profile")
            print(f"{spec.slug}: {email} ({role}) signed in through the BFF; profile {json.dumps(me)[:160]}")
            for page in pages:
                code, _ = session.get_page(page)
                print(f"    GET {page} -> {code}")
            checks = [f"/api/cases/tenants/{tid}/inboxes"]
            if role == ROLE_ADMIN:
                checks += [f"/api/decisions/tenants/{tid}/scenarios", f"/api/data-model/tenants/{tid}/tables",
                           f"/api/decisions/tenants/{tid}/decisions?limit=5"]
            for path in checks:
                try:
                    payload = session.call("GET", path)
                    print(f"    GET {path} -> 200 ({len(json.dumps(payload))} bytes)")
                except HttpError as exc:
                    print(f"    GET {path} -> {exc.status}")


# --- CLI ----------------------------------------------------------------------------------------

def validate_demo_target(parser: argparse.ArgumentParser, args: argparse.Namespace) -> None:
    if not any((args.origin, args.compose_project, args.demo_dir, args.connect_host, args.confirm_demo,
                args.identity_dir)):
        return
    if not (args.origin and args.compose_project and args.confirm_demo):
        parser.error(f"deployment {args.command} requires --origin, --compose-project and --confirm-demo")
    if not re.fullmatch(r"[a-z0-9][a-z0-9_-]*", args.compose_project):
        parser.error("invalid --compose-project")
    try:
        url = urlsplit(args.origin)
        if (url.scheme not in ("http", "https") or not url.hostname or url.username is not None or
                url.path not in ("", "/") or url.query or url.fragment or
                any(c.isspace() for c in args.origin) or (url.port is not None and url.port < 1) or
                url.netloc != url.netloc.lower()):
            raise ValueError
    except ValueError:
        parser.error("--origin must be the HTTP(S) application origin, without credentials, path, query or fragment")
    args.origin = f"{url.scheme}://{url.netloc}"
    if url.scheme == "http" and not args.connect_host:
        parser.error("deployment HTTP requires --connect-host with the private IPv4 bind address")
    if args.connect_host:
        try:
            ip = ipaddress.IPv4Address(args.connect_host)
        except ValueError:
            parser.error("--connect-host must be an RFC1918 IPv4 address")
        if url.scheme != "http" or not any(ip in ipaddress.IPv4Network(network) for network in
                                           ("10.0.0.0/8", "172.16.0.0/12", "192.168.0.0/16")):
            parser.error("--connect-host is only for HTTP and must be an RFC1918 IPv4 address")
    args.identity_dir = args.identity_dir or ROOT / ".local" / "auth-provider"


def add_demo_target_options(parser: argparse.ArgumentParser) -> None:
    parser.add_argument("--origin", help="deployment's configured client-facing origin")
    parser.add_argument("--connect-host", help="private IPv4 bind address for an HTTP deployment")
    parser.add_argument("--compose-project", help="running deployment's Docker Compose project")
    parser.add_argument("--identity-dir", type=Path, help="deployment identity files (default: .local/auth-provider)")
    parser.add_argument("--demo-dir", type=Path, help="private demo credentials and state directory (default: .local/demo-seed-PROJECT)")
    parser.add_argument("--confirm-demo", action="store_true", help="confirm that the deployment may receive synthetic demo users and data")


def main() -> int:
    parser = argparse.ArgumentParser(prog="demo.sh")
    sub = parser.add_subparsers(dest="command", required=True)
    s = sub.add_parser("seed", help="populate the local demo or an explicitly selected demo deployment")
    add_demo_target_options(s)
    h = sub.add_parser("history")
    add_demo_target_options(h)
    h.add_argument("--database-url-file", type=Path, help="EC2 RDS connection file, used only for read-only rollup checks")
    h.add_argument("--days", type=int, help="number of days (default: 21 locally; required for EC2)")
    h.add_argument("--scale", type=float, help="multiplier of the shared rate model (default: 1 locally; required for EC2)")
    h.add_argument("--replay", type=int, default=1500,
                   help="records per tenant, sampled over the last 7 days, decided again to log anomaly feature vectors")
    h.add_argument("--workers", type=int, default=4)
    t = sub.add_parser("train")
    t.add_argument("--timeout", type=int, default=900)
    rt = sub.add_parser("retrain", help="retrain over the active models (scheduler, trainer, shadow, gate, approval)")
    rt.add_argument("--timeout", type=int, default=2400)
    rt.add_argument("--keep-settings", action="store_true",
                    help="leave schedule.interval_hours=1 and gate.min_rank_correlation=1 afterwards")
    lv = sub.add_parser("live")
    lv.add_argument("--scale", type=float, default=1.0,
                    help="multiplier of the rate model the history used; well above 1 is a volume spike the baselines will flag")
    lv.add_argument("--duration", type=float, default=0, help="seconds (0 = until Ctrl-C)")
    lv.add_argument("--give-up-after", type=float, default=30.0,
                    help="minutes of continuous failure before stopping (0 = never); non-healable errors stop at once")
    sub.add_parser("live-status")
    ls = sub.add_parser("live-stop")
    ls.add_argument("--timeout", type=float, default=90.0, help="seconds to wait for the generator to exit")
    a = sub.add_parser("attack")
    a.add_argument("name", choices=traffic.ATTACKS + ["all"])
    a.add_argument("--gap", type=float, default=5.0, help="seconds between attacks with `all`")
    sub.add_parser("status")
    oc = sub.add_parser("outcomes", help="close a deterministic sample of open cases with investigator outcomes (demo_outcomes.py)")
    oc.add_argument("--max-cases", type=int, default=outcomes_mod.DEFAULT_MAX_CASES, help="cases closed per tenant at most")
    oc.add_argument("--scan-limit", type=int, default=outcomes_mod.DEFAULT_SCAN_LIMIT, help="open cases inspected per tenant at most")
    oc.add_argument("--dry-run", action="store_true", help="print the plan without closing any case")
    sub.add_parser("login-check")
    sub.add_parser("dashboard-check", help="read the live dashboard sections through the BFF, read-only (demo_dashboard.py)")
    sub.add_parser("sync-passwords", help="run by `demo.sh sync-identity`")
    args = parser.parse_args()
    if args.command in ("seed", "history"):
        validate_demo_target(s if args.command == "seed" else h, args)
    if args.command == "history":
        if args.compose_project:
            if args.compose_project != "fraud-ec2":
                h.error("RDS history requires the fraud-ec2 Compose project")
            if args.days is None or args.scale is None or args.database_url_file is None:
                h.error("EC2 history requires explicit --days, --scale and --database-url-file")
        else:
            if args.database_url_file is not None:
                h.error("--database-url-file is only for EC2 history; specify the deployment target")
            args.days = 21 if args.days is None else args.days
            args.scale = 1.0 if args.scale is None else args.scale
        if not 1 <= args.days <= 366 or not math.isfinite(args.scale) or args.scale <= 0 or args.workers < 1 or args.replay < 0:
            h.error("use 1–366 days, a finite positive scale, at least one worker, and a nonnegative replay count")
    handlers = {"seed": seed, "history": history, "train": train, "retrain": retrain, "live": live, "attack": attack, "status": status,
                "outcomes": outcomes, "login-check": login_check,
                "dashboard-check": lambda cfg, _args: dashboard_mod.check(cfg, sys.modules[__name__]), "sync-passwords": sync_passwords,
                "live-status": live_status, "live-stop": live_stop}
    try:
        handlers[args.command](Config(args if args.command in ("seed", "history") else None), args)
    except DemoError as exc:
        print(f"\nFAILED: {exc}", file=sys.stderr)
        return 1
    except OSError as exc:
        print(f"\nFAILED: {exc}", file=sys.stderr)
        return 1
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
