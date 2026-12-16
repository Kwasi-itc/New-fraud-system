"""Open workspace and tenant-scoped gateway clients for the demo."""

from __future__ import annotations

import email.utils
import http.client
import http.cookiejar
import json
import re
import subprocess
import time
import urllib.error
import urllib.parse
import urllib.request
from pathlib import Path
from typing import Any, Iterable

ROOT = Path(__file__).resolve().parents[2]
DEMO_DIR = ROOT / ".local" / "demo-open"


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
    """The API client's local configuration is unusable (missing tenant).
    Retrying cannot fix it."""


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
    """A one-line explanation when the observed skew could affect event timestamps."""
    if skew is None or abs(skew) < SKEW_WARN_SECONDS:
        return None
    direction = "ahead of" if skew > 0 else "behind"
    return (f"host clock is {abs(skew):.0f} s {direction} the server; "
            "check timestamps before replaying demo traffic")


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
    """A browser workspace selection. No user account is created."""

    def __init__(self, origin: str, tenant_id: str, email: str, name: str, *, connect_host: str | None = None) -> None:
        self.origin = origin.rstrip("/")
        self.tenant_id, self.email, self.name = tenant_id, email, name
        self.jar = http.cookiejar.CookieJar()
        self.opener = urllib.request.build_opener(urllib.request.HTTPCookieProcessor(self.jar), _NoRedirect(),
                                                 *seed_http_handlers(origin, connect_host))

    def select_workspace(self) -> None:
        form = urllib.parse.urlencode({"tenant": self.tenant_id, "email": self.email, "name": self.name}).encode()
        status, headers, raw = raw_request(self.opener, "POST", self.origin + "/api/workspace", form, {
            "Origin": self.origin, "Content-Type": "application/x-www-form-urlencoded"})
        if status != 303 or header(headers, "Location") != "/dashboard":
            raise DemoError(f"could not select workspace {self.tenant_id} (HTTP {status})")

    def call(self, method: str, path: str, body: Any = None, expected: Iterable[int] = (200, 201),
             headers: dict[str, str] | None = None) -> Any:
        url = f"{self.origin}{path}"
        data = None if body is None else json.dumps(body).encode()
        hdrs = {"Accept": "application/json"}
        if method != "GET":
            hdrs["Origin"] = self.origin
            hdrs["Content-Type"] = "application/json"
        hdrs.update(headers or {})
        status, response_headers, raw = raw_request(self.opener, method, url, data if method != "GET" else None, hdrs)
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
    """Open API calls for one tenant."""

    def __init__(self, origin: str, tenant_id: str, *, connect_host: str | None = None) -> None:
        self.origin = origin.rstrip("/")
        self.tenant_id = tenant_id
        self.opener = urllib.request.build_opener(_NoRedirect(), *seed_http_handlers(origin, connect_host))
        self.clock_skew: float | None = None

    def check_configuration(self) -> None:
        if not self.tenant_id:
            raise ClientConfigError("Run demo.sh seed to create the tenant")

    def skew_note(self) -> str | None:
        return describe_skew(self.clock_skew)

    def _observe(self, headers: dict[str, str]) -> None:
        skew = clock_skew_seconds(header(headers, "Date"), time.time())
        if skew is not None:
            self.clock_skew = skew

    def call(self, method: str, service: str, path: str, body: Any = None, expected: Iterable[int] = (200, 201, 202),
             headers: dict[str, str] | None = None, timeout: float = 60.0) -> Any:
        self.check_configuration()
        url = f"{self.origin}/services/{service}{path}"
        data = None if body is None else json.dumps(body).encode()
        hdrs = {"X-Tenant-ID": self.tenant_id, "Accept": "application/json", "Content-Type": "application/json"}
        hdrs.update(headers or {})
        status, response_headers, raw = raw_request(self.opener, method, url, data, hdrs, timeout)
        self._observe(response_headers)
        if status not in set(expected):
            raise HttpError(method, f"/services/{service}{path}", status, raw.decode("utf-8", "replace"))
        return _decode(raw)


def admin_call(origin: str, method: str, path: str, body: Any = None, tenant: str | None = None,
               expected: Iterable[int] = (200, 201), *,
               connect_host: str | None = None) -> Any:
    opener = urllib.request.build_opener(_NoRedirect(), *seed_http_handlers(origin, connect_host))
    headers = {"Accept": "application/json", "Content-Type": "application/json"}
    status, _, raw = raw_request(opener, method, f"{origin.rstrip('/')}/services/data-model{path}",
                                 None if body is None else json.dumps(body).encode(), headers)
    if status not in set(expected):
        raise HttpError(method, f"/services/data-model{path}", status, raw.decode("utf-8", "replace"))
    return _decode(raw)


def compose_cmd() -> list[str]:
    return ["docker", "compose", "--env-file", str(DEMO_DIR / "compose.env"), "-p", "fraud-open-demo",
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
