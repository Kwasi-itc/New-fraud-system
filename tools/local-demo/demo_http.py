"""HTTP plumbing of the local demo (standard library only).

Three kinds of caller, each using the product's real authentication:

* BffSession: a human signed in through the real OIDC flow (frontend BFF -> auth-service -> Keycloak).
  All authoring goes through the BFF proxies (/api/data-model, /api/ingestion, /api/decisions,
  /api/cases, /api/workflows, /api/identity), exactly as the frontend does.
* ClientApi: a tenant API client (client_credentials with a signed client assertion, RS256 key held
  locally) calling ingestion and decisions through the gateway, as a merchant integration would.
* admin_bearer(): the platform-admin-cli service identity, for tenant creation only (control plane).
"""

from __future__ import annotations

import email.utils
import html
import http.client
import http.cookiejar
import json
import re
import subprocess
import threading
import time
import urllib.error
import urllib.parse
import urllib.request
from pathlib import Path
from typing import Any, Iterable

ROOT = Path(__file__).resolve().parents[2]
DEMO_DIR = ROOT / ".local" / "demo"


class DemoError(RuntimeError):
    """A step failed; the message says which and why."""


class HttpError(DemoError):
    def __init__(self, method: str, url: str, status: int, body: str) -> None:
        super().__init__(f"{method} {url} -> HTTP {status}: {body[:1500]}")
        self.status = status
        self.body = body

    def json(self) -> Any:
        try:
            return json.loads(self.body)
        except ValueError:
            return None


class TransportError(DemoError):
    """No HTTP response at all: connection refused or reset, timeout, broken response (service restarting)."""


class ClientConfigError(DemoError):
    """The API client's local configuration is unusable (missing key files, proof script failure).
    Retrying cannot fix it."""


class TokenExchangeError(HttpError):
    """The token endpoint refused the client-credentials exchange. `skew_note` describes a host/server
    clock difference large enough to explain an `invalid_client` refusal, when one was observed."""

    def __init__(self, url: str, status: int, body: str, skew_note: str | None) -> None:
        super().__init__("POST", url, status, body)
        self.skew_note = skew_note
        if skew_note:
            self.args = (f"{self.args[0]} ({skew_note})",)


# A client assertion is valid for 60 s from its iat, which the HOST clock sets; the server accepts at
# most ClockLeeway (5 s, backend/platform-auth/verifier.go) of difference. Beyond that every proof
# is refused with invalid_client.
SKEW_WARN_SECONDS = 5.0


def header(headers: dict[str, str], name: str) -> str | None:
    wanted = name.lower()
    return next((value for key, value in headers.items() if key.lower() == wanted), None)


def clock_skew_seconds(date_header: str | None, host_now: float) -> float | None:
    """Host clock minus the server clock, from an HTTP Date header (1 s resolution, so the result
    over-reads by up to 1 s plus the response latency). None when the header is missing or invalid."""
    if not date_header:
        return None
    try:
        server = email.utils.parsedate_to_datetime(date_header)
    except (TypeError, ValueError, IndexError):
        return None
    if server is None or server.tzinfo is None:
        return None
    return host_now - server.timestamp()


def describe_skew(skew: float | None) -> str | None:
    """A one-line explanation when the observed skew is large enough to make client proofs fail."""
    if skew is None or abs(skew) < SKEW_WARN_SECONDS:
        return None
    direction = "ahead of" if skew > 0 else "behind"
    return (f"host clock is {abs(skew):.0f} s {direction} the server; "
            "client proofs are rejected until clocks agree")


class _NoRedirect(urllib.request.HTTPRedirectHandler):
    def redirect_request(self, req, fp, code, msg, headers, newurl):  # noqa: D401 - urllib hook
        return None


def _decode(raw: bytes) -> Any:
    if not raw:
        return {}
    try:
        return json.loads(raw)
    except ValueError:
        return {"_raw": raw.decode("utf-8", "replace")}


def raw_request(opener: urllib.request.OpenerDirector, method: str, url: str, body: bytes | None = None,
                headers: dict[str, str] | None = None, timeout: float = 60.0) -> tuple[int, dict[str, str], bytes]:
    request = urllib.request.Request(url, data=body, method=method, headers=headers or {})
    try:
        with opener.open(request, timeout=timeout) as response:
            return response.status, dict(response.headers.items()), response.read()
    except urllib.error.HTTPError as exc:
        return exc.code, dict(exc.headers.items()) if exc.headers else {}, exc.read() or b""
    except (urllib.error.URLError, TimeoutError, ConnectionError, http.client.HTTPException) as exc:
        raise TransportError(f"{method} {url}: {exc}") from exc


def read_env(path: Path) -> dict[str, str]:
    values: dict[str, str] = {}
    if not path.exists():
        return values
    for line in path.read_text(encoding="utf-8").splitlines():
        match = re.match(r"^([A-Z][A-Z0-9_]*)=(.*)$", line)
        if match:
            value = match.group(2).strip()
            if len(value) >= 2 and value[0] == value[-1] and value[0] in "'\"":
                value = value[1:-1]
            values[match.group(1)] = value
    return values


class _LoopbackSecureContextPolicy(http.cookiejar.DefaultCookiePolicy):
    """Browsers treat http://localhost as a secure context and send `Secure` cookies to it (the
    identity provider marks its login-session cookies Secure). Python's jar does not, so mirror the
    browser rule for loopback hosts only."""

    def return_ok_secure(self, cookie, request):  # noqa: D401 - cookiejar hook
        host = urllib.parse.urlsplit(request.get_full_url()).hostname or ""
        return host in ("localhost", "127.0.0.1", "::1") or super().return_ok_secure(cookie, request)


class PrivateHttpConnection(urllib.request.HTTPHandler):
    """Connect to a private bind address without changing the public URL or Host."""

    def __init__(self, origin: str, connect_host: str) -> None:
        super().__init__()
        self.host = urllib.parse.urlsplit(origin).netloc
        self.connect_host = connect_host

    def http_open(self, req):
        if req.host != self.host:
            raise DemoError("private HTTP request left the configured seed origin")
        port = urllib.parse.urlsplit(req.full_url).port or 80
        return self.do_open(lambda _host, **kwargs: http.client.HTTPConnection(self.connect_host, port, **kwargs), req)


def seed_http_handlers(origin: str, connect_host: str | None) -> list:
    if connect_host is None:
        return []
    return [urllib.request.ProxyHandler({}), PrivateHttpConnection(origin, connect_host)]


class BffSession:
    """A signed-in browser-equivalent session against the frontend BFF."""

    def __init__(self, origin: str, email: str, password: str, *, connect_host: str | None = None) -> None:
        self.origin = origin.rstrip("/")
        self.email = email
        self.password = password
        self.jar = http.cookiejar.CookieJar(policy=_LoopbackSecureContextPolicy())
        self.opener = urllib.request.build_opener(urllib.request.HTTPCookieProcessor(self.jar), _NoRedirect(),
                                                 *seed_http_handlers(origin, connect_host))
        self._lock = threading.Lock()

    # --- login -----------------------------------------------------------------------------
    def login(self) -> None:
        """Real authorization-code login: BFF start -> Keycloak form -> callback -> opaque session cookie."""
        self.jar.clear()
        status, headers, _ = raw_request(self.opener, "POST", f"{self.origin}/api/auth/start", b"",
                                         {"Origin": self.origin, "Content-Type": "application/x-www-form-urlencoded"})
        location = headers.get("Location") or headers.get("location")
        if status != 303 or not location:
            raise DemoError(f"login start for {self.email} failed: HTTP {status}")
        status, headers, page = raw_request(self.opener, "GET", self.login_url(location))
        if status != 200:
            raise DemoError(f"identity provider login page for {self.email}: HTTP {status}")
        match = re.search(r'<form[^>]*id="kc-form-login"[^>]*action="([^"]+)"', page.decode("utf-8", "replace"))
        if not match:
            raise DemoError("could not find the identity provider's login form")
        action = html.unescape(match.group(1))
        form = urllib.parse.urlencode({"username": self.email, "password": self.password, "credentialId": ""}).encode()
        status, headers, page = raw_request(self.opener, "POST", self.login_url(action), form, {"Content-Type": "application/x-www-form-urlencoded"})
        callback = headers.get("Location") or headers.get("location")
        if status not in (302, 303) or not callback or "/api/auth/callback" not in callback:
            text = re.sub(r"<[^>]+>", " ", page.decode("utf-8", "replace"))
            error = re.search(r"(Invalid username or password[^<\n]*|Account is not fully set up[^<\n]*)", text)
            raise DemoError(f"identity provider rejected {self.email}: HTTP {status} {error.group(1) if error else ''}".strip())
        status, headers, _ = raw_request(self.opener, "GET", self.login_url(callback))
        target = headers.get("Location") or headers.get("location") or ""
        if status != 303 or "/login" in target:
            raise DemoError(f"login callback for {self.email} was denied (HTTP {status} -> {target}); "
                            "is the user provisioned for an active tenant?")

    def login_url(self, location: str) -> str:
        url = urllib.parse.urljoin(f"{self.origin}/", location)
        target = urllib.parse.urlsplit(url)
        if f"{target.scheme}://{target.netloc}" != self.origin:
            raise DemoError("OIDC login left the configured application origin")
        return url

    # --- API calls ---------------------------------------------------------------------------
    def call(self, method: str, path: str, body: Any = None, expected: Iterable[int] = (200, 201),
             headers: dict[str, str] | None = None, retry_login: bool = True) -> Any:
        url = f"{self.origin}{path}"
        data = None if body is None else json.dumps(body).encode()
        hdrs = {"Accept": "application/json"}
        if method != "GET":
            hdrs["Origin"] = self.origin
            hdrs["Content-Type"] = "application/json"
        hdrs.update(headers or {})
        status, response_headers, raw = raw_request(self.opener, method, url, data if method != "GET" else None, hdrs)
        if status == 401 and retry_login:
            with self._lock:
                self.login()
            return self.call(method, path, body, expected, headers, retry_login=False)
        if status not in set(expected):
            raise HttpError(method, path, status, raw.decode("utf-8", "replace"))
        payload = _decode(raw)
        if isinstance(payload, dict):
            replay = response_headers.get("Idempotent-Replayed") or response_headers.get("idempotent-replayed")
            if replay:
                payload.setdefault("_replayed", replay)
        return payload

    def get_page(self, path: str) -> tuple[int, str]:
        status, _, raw = raw_request(self.opener, "GET", f"{self.origin}{path}", None, {"Accept": "text/html"})
        return status, raw.decode("utf-8", "replace")


class ClientApi:
    """A tenant API client: client_credentials with a locally held RS256 key, through the gateway.

    The access token is cached until shortly before it expires. A failed exchange leaves no token, and a
    401 from a service drops the cached one, so the next call signs a fresh proof (re-reading the key
    directory) and exchanges it again. Every gateway response's Date header updates `clock_skew`:
    proofs carry the host's iat, so a host clock more than 5 s off the server's makes every exchange
    fail with invalid_client, which `skew_note()` then names."""

    KEY_FILES = ("key.json", "private.pem", "public.pem")

    def __init__(self, origin: str, tenant_id: str, client_id: str, key_dir: Path,
                 transport: Any = None, prover: Any = None, clock: Any = time.time, *, connect_host: str | None = None) -> None:
        self.origin = origin.rstrip("/")
        self.tenant_id = tenant_id
        self.client_id = client_id
        self.key_dir = key_dir
        self.opener = urllib.request.build_opener(_NoRedirect(), *seed_http_handlers(origin, connect_host))
        self._transport = transport or (lambda *a, **kw: raw_request(self.opener, *a, **kw))
        self._prover = prover or self._node_proof
        self._clock = clock
        self._token = ""
        self._expires = 0.0
        self._lock = threading.Lock()
        self.clock_skew: float | None = None

    def check_configuration(self) -> None:
        missing = [name for name in self.KEY_FILES if not (self.key_dir / name).is_file()]
        if missing:
            raise ClientConfigError(f"client key directory {self.key_dir} lacks {', '.join(missing)}; "
                                    "run `demo.sh seed` to create and register the key")

    def skew_note(self) -> str | None:
        return describe_skew(self.clock_skew)

    def invalidate_token(self) -> None:
        with self._lock:
            self._token, self._expires = "", 0.0

    def _observe(self, headers: dict[str, str]) -> None:
        skew = clock_skew_seconds(header(headers, "Date"), self._clock())
        if skew is not None:
            self.clock_skew = skew

    def _node_proof(self, token_url: str) -> str:
        try:
            proof = subprocess.run(
                ["node", str(ROOT / "backend/auth-service/scripts/client-proof.mjs"), "proof", "--dir", str(self.key_dir),
                 "--client-id", self.client_id, "--token-url", token_url],
                capture_output=True, text=True, check=False, timeout=30)
        except subprocess.TimeoutExpired as exc:
            raise DemoError("client proof timed out after 30 s") from exc
        except OSError as exc:
            raise ClientConfigError(f"cannot run node for the client proof: {exc}") from exc
        if proof.returncode != 0:
            raise ClientConfigError(f"client proof failed: {proof.stderr.strip()[:500]}")
        return proof.stdout.strip()

    def token(self) -> str:
        with self._lock:
            if self._token and self._clock() < self._expires - 60:
                return self._token
            self._token, self._expires = "", 0.0
            self.check_configuration()
            token_url = f"{self.origin}/oauth/token"
            form = urllib.parse.urlencode({
                "grant_type": "client_credentials", "client_id": self.client_id,
                "client_assertion_type": "urn:ietf:params:oauth:client-assertion-type:jwt-bearer",
                "client_assertion": self._prover(token_url), "scope": "ingest:write decisions:evaluate decisions:read",
            }).encode()
            status, headers, raw = self._transport("POST", token_url, form, {"Content-Type": "application/x-www-form-urlencoded"})
            self._observe(headers)
            if status != 200:
                raise TokenExchangeError("/oauth/token", status, raw.decode("utf-8", "replace")[:500], self.skew_note())
            payload = json.loads(raw)
            self._token = payload["access_token"]
            self._expires = self._clock() + float(payload.get("expires_in", 900))
            return self._token

    def call(self, method: str, service: str, path: str, body: Any = None, expected: Iterable[int] = (200, 201, 202),
             headers: dict[str, str] | None = None, timeout: float = 60.0) -> Any:
        url = f"{self.origin}/services/{service}{path}"
        data = None if body is None else json.dumps(body).encode()
        for attempt in (1, 2):
            hdrs = {"Authorization": f"Bearer {self.token()}", "Accept": "application/json", "Content-Type": "application/json"}
            hdrs.update(headers or {})
            status, response_headers, raw = self._transport(method, url, data, hdrs, timeout)
            self._observe(response_headers)
            if status != 401:
                break
            # The gateway refused the token before the request reached the service (for example after
            # auth-service rotated its signing key), so re-authenticating and sending again once is safe.
            self.invalidate_token()
        if status not in set(expected):
            raise HttpError(method, f"/services/{service}{path}", status, raw.decode("utf-8", "replace"))
        return _decode(raw)


def admin_bearer(tenant: str | None = None, *, identity_dir: Path | None = None) -> str:
    args = ["node", str(ROOT / "tools/local-demo/sign.mjs"), "admin"] + ([tenant] if tenant else [])
    if identity_dir is not None:
        args += ["--identity-dir", str(identity_dir)]
    result = subprocess.run(args, capture_output=True, text=True, check=False, timeout=30)
    if result.returncode != 0:
        raise DemoError(f"service token signing failed: {result.stderr.strip()[:500]}")
    return result.stdout.strip()


def admin_call(origin: str, method: str, path: str, body: Any = None, tenant: str | None = None,
               expected: Iterable[int] = (200, 201), *, identity_dir: Path | None = None,
               connect_host: str | None = None) -> Any:
    opener = urllib.request.build_opener(_NoRedirect(), *seed_http_handlers(origin, connect_host))
    headers = {"Authorization": f"Bearer {admin_bearer(tenant, identity_dir=identity_dir)}", "Accept": "application/json", "Content-Type": "application/json"}
    status, _, raw = raw_request(opener, method, f"{origin.rstrip('/')}/services/data-model{path}",
                                 None if body is None else json.dumps(body).encode(), headers)
    if status not in set(expected):
        raise HttpError(method, f"/services/data-model{path}", status, raw.decode("utf-8", "replace"))
    return _decode(raw)


def compose_cmd() -> list[str]:
    return ["docker", "compose", "--env-file", str(DEMO_DIR / "compose.env"), "-p", "fraud-demo",
            "-f", str(ROOT / "docker-compose.yml"), "-f", str(ROOT / "docker-compose.gateway.yml"),
            "-f", str(ROOT / "docker-compose.anomaly-trainer.yml"), "-f", str(ROOT / "tools/local-demo/compose.demo.yml")]


def compose_exec(service: str, argv: list[str], stdin: str | None = None, env: dict[str, str] | None = None,
                 timeout: float = 120) -> str:
    cmd = compose_cmd() + ["exec", "-T"]
    for key, value in (env or {}).items():
        cmd += ["-e", f"{key}={value}"]
    cmd += [service, *argv]
    result = subprocess.run(cmd, input=stdin, capture_output=True, text=True, check=False, timeout=timeout)
    if result.returncode != 0:
        raise DemoError(f"{service} {' '.join(argv[:3])}... failed: {(result.stderr or result.stdout).strip()[:800]}")
    return result.stdout


def psql(sql: str) -> list[list[str]]:
    """Read-only inspection queries (status reporting only); never used to write service tables."""
    out = compose_exec("postgres", ["psql", "-U", "fraud", "-d", "fraud", "-At", "-F", "\t", "-v", "ON_ERROR_STOP=1",
                                    "-c", f"BEGIN READ ONLY; {sql}; COMMIT;"])
    rows = [line.split("\t") for line in out.splitlines() if line and line not in ("BEGIN", "COMMIT")]
    return rows
