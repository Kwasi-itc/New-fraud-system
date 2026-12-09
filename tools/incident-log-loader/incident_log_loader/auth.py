"""Bearer tokens for the ingestion API.

Three sources, matching the existing loaders:

- `client` (recommended): a registered API client exchanges a private_key_jwt
  assertion at the public `/oauth/token` endpoint (client_credentials, audience
  `urn:fraud:system`, scope `ingest:write`), exactly as
  `backend/auth-service/scripts/client-proof.mjs` and
  `docker/test-fraud-scenarios-ec2.mjs` do. The key directory is the one
  `client-proof.mjs keygen` writes (`key.json`, `private.pem`, `public.pem`).
- `token-command`: `<command> client <tenant-id>` prints a token, as the
  statistical-intelligence benchmark harness (`--token-command`) does.
- `static`: a token in the environment variable INCIDENT_LOADER_TOKEN (never
  a command-line argument, so it does not reach shell history or `ps`). It is
  not refreshed; use it only for runs shorter than the token lifetime.
"""
from __future__ import annotations

import base64
import json
import os
from pathlib import Path
import re
import shlex
import subprocess
import threading
import time
from typing import Callable
import urllib.error
import urllib.parse
import urllib.request
import uuid

from cryptography.hazmat.primitives import hashes, serialization
from cryptography.hazmat.primitives.asymmetric import padding, rsa

STATIC_TOKEN_ENV = "INCIDENT_LOADER_TOKEN"
CLIENT_AUDIENCE = "urn:fraud:system"
CLIENT_SCOPES = ("ingest:write",)
_UUID_RE = re.compile(r"^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$", re.I)
_KID_RE = re.compile(r"^[A-Za-z0-9][A-Za-z0-9._-]{0,99}$")


class AuthError(RuntimeError):
    pass


def _b64(data: bytes) -> str:
    return base64.urlsafe_b64encode(data).rstrip(b"=").decode("ascii")


class TokenSource:
    def token(self) -> str:  # pragma: no cover - interface
        raise NotImplementedError

    def invalidate(self) -> None:
        """Called after a 401; the next token() fetches a fresh token where possible."""

    @property
    def refreshable(self) -> bool:
        return False


class StaticToken(TokenSource):
    def __init__(self, environ=os.environ) -> None:
        value = environ.get(STATIC_TOKEN_ENV, "").strip()
        if not value:
            raise AuthError(f"--auth static needs the token in {STATIC_TOKEN_ENV}")
        self._token = value

    def token(self) -> str:
        return self._token


class CommandToken(TokenSource):
    def __init__(self, command: str, tenant_id: str, refresh_seconds: float = 240.0,
                 clock: Callable[[], float] = time.monotonic) -> None:
        self._argv = shlex.split(command)
        if not self._argv:
            raise AuthError("--token-command is empty")
        self._tenant = tenant_id
        self._refresh = refresh_seconds
        self._clock = clock
        self._cached: tuple[str, float] | None = None
        self._lock = threading.Lock()

    @property
    def refreshable(self) -> bool:
        return True

    def token(self) -> str:
        with self._lock:
            if self._cached and self._clock() - self._cached[1] < self._refresh:
                return self._cached[0]
            result = subprocess.run([*self._argv, "client", self._tenant], capture_output=True, text=True,
                                    timeout=60, check=False)
            if result.returncode != 0:
                raise AuthError(f"token command failed with exit code {result.returncode}")
            value = result.stdout.strip()
            if not value:
                raise AuthError("token command printed no token")
            self._cached = (value, self._clock())
            return value

    def invalidate(self) -> None:
        with self._lock:
            self._cached = None


class ClientCredentials(TokenSource):
    """private_key_jwt client_credentials exchange; tokens refreshed before expiry."""

    def __init__(self, key_dir: str | Path, client_id: str, token_url: str, timeout: float = 20.0,
                 clock: Callable[[], float] = time.time, opener=urllib.request.urlopen) -> None:
        if not isinstance(client_id, str) or not _UUID_RE.match(client_id) or set(client_id) <= {"0", "-"}:
            raise AuthError("--client-id must be the registered API client UUID")
        parsed = urllib.parse.urlsplit(token_url or "")
        if parsed.scheme not in ("http", "https") or not parsed.netloc or parsed.username or parsed.password \
                or parsed.query or parsed.fragment:
            raise AuthError("--token-url must be the exact public token endpoint URL (http(s), no query)")
        self._client_id = client_id.lower()
        self._token_url = token_url
        self._timeout = timeout
        self._clock = clock
        self._opener = opener
        self._kid, self._key = self._load_key(Path(key_dir))
        self._token: str | None = None
        self._refresh_at = 0.0
        self._lock = threading.Lock()

    @property
    def refreshable(self) -> bool:
        return True

    @staticmethod
    def _load_key(directory: Path) -> tuple[str, rsa.RSAPrivateKey]:
        try:
            metadata = json.loads((directory / "key.json").read_text("utf-8"))
            private_bytes = (directory / "private.pem").read_bytes()
            public_bytes = (directory / "public.pem").read_bytes()
        except (OSError, json.JSONDecodeError) as error:
            raise AuthError(f"cannot read the client key directory ({type(error).__name__}); "
                            "create it with client-proof.mjs keygen") from None
        if not isinstance(metadata, dict) or metadata.get("alg") != "RS256" or \
                not isinstance(metadata.get("kid"), str) or not _KID_RE.match(metadata["kid"]):
            raise AuthError("key.json must have alg RS256 and a valid kid")
        try:
            key = serialization.load_pem_private_key(private_bytes, password=None)
            public = serialization.load_pem_public_key(public_bytes)
        except (ValueError, TypeError):
            raise AuthError("private.pem/public.pem are not unencrypted PEM keys") from None
        if not isinstance(key, rsa.RSAPrivateKey) or key.key_size < 2048:
            raise AuthError("the client key must be an RSA key of at least 2048 bits")
        der = serialization.Encoding.DER, serialization.PublicFormat.SubjectPublicKeyInfo
        if key.public_key().public_bytes(*der) != public.public_bytes(*der):
            raise AuthError("public.pem does not match private.pem")
        return metadata["kid"], key

    def assertion(self) -> str:
        now = int(self._clock())
        header = {"alg": "RS256", "typ": "JWT", "kid": self._kid}
        claims = {"iss": self._client_id, "sub": self._client_id, "aud": self._token_url,
                  "jti": str(uuid.uuid4()), "iat": now, "exp": now + 60}
        signing_input = f"{_b64(json.dumps(header, separators=(',', ':')).encode())}." \
                        f"{_b64(json.dumps(claims, separators=(',', ':')).encode())}"
        signature = self._key.sign(signing_input.encode("ascii"), padding.PKCS1v15(), hashes.SHA256())
        return f"{signing_input}.{_b64(signature)}"

    def token(self) -> str:
        with self._lock:
            if self._token is None or self._clock() >= self._refresh_at:
                self._exchange()
            return self._token  # type: ignore[return-value]

    def invalidate(self) -> None:
        with self._lock:
            self._token = None

    def _exchange(self) -> None:
        started = self._clock()
        body = urllib.parse.urlencode({
            "grant_type": "client_credentials",
            "client_id": self._client_id,
            "client_assertion_type": "urn:ietf:params:oauth:client-assertion-type:jwt-bearer",
            "client_assertion": self.assertion(),
            "audience": CLIENT_AUDIENCE,
            "scope": " ".join(CLIENT_SCOPES),
        }).encode("ascii")
        request = urllib.request.Request(self._token_url, data=body, method="POST", headers={
            "Content-Type": "application/x-www-form-urlencoded", "Accept": "application/json"})
        try:
            with self._opener(request, timeout=self._timeout) as response:
                document = json.loads(response.read().decode("utf-8"))
        except urllib.error.HTTPError as error:
            raise AuthError(f"client token exchange failed with HTTP {error.code}") from None
        except (urllib.error.URLError, OSError, json.JSONDecodeError, UnicodeDecodeError) as error:
            raise AuthError(f"client token exchange failed ({type(error).__name__})") from None
        token = document.get("access_token") if isinstance(document, dict) else None
        expires_in = document.get("expires_in") if isinstance(document, dict) else None
        if not isinstance(token, str) or not token or document.get("token_type") != "Bearer" or \
                not isinstance(expires_in, int) or isinstance(expires_in, bool) or expires_in <= 0:
            raise AuthError("client token exchange returned an invalid token response")
        self._token = token
        self._refresh_at = started + expires_in - min(120.0, expires_in / 10.0)
