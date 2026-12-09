"""Service access tokens, faithful to backend/platform-auth (Go).

The Go library has no Python counterpart, so this module reproduces
Signer.Sign (signer.go) and the claims layout (claims.go) exactly:

header  {"alg":"RS256","kid":<key id>,"typ":"at+jwt"}
claims  iss "urn:fraud:service:<service id>", sub <service id>,
        aud [<audience>] (one element), exp = iat + 60 s (auth.ServiceTTL),
        iat (whole seconds), jti (random UUID), principal_type "service",
        tenant_id, capabilities, service_id, sid (nil UUID: Go always encodes
        it), orig_type "service", orig_id <service id> (the service is its
        own originator when no persisted origin is propagated).

RSASSA-PKCS1-v1_5 with SHA-256 over base64url(header).base64url(claims),
key at least 2048 bits (LoadSigner). Receivers verify with the public key
ring (verifier.go): the kid must be a service key bound to this service id,
issuer, capabilities and audiences. The trainer's tenant is the claim
tenant_id, which must equal the path tenant of every /internal route.

Tests compare these tokens with a token produced by the Go Signer
(tests/testdata/go_service_token.json) and the end-to-end test has the real
decision-engine binary verify them.
"""
from __future__ import annotations

import base64
import json
from pathlib import Path
import threading
import time
import uuid

from cryptography.hazmat.primitives import hashes, serialization
from cryptography.hazmat.primitives.asymmetric import padding, rsa

SERVICE_TTL_SECONDS = 60
NIL_UUID = "00000000-0000-0000-0000-000000000000"
DECISION_ENGINE_AUDIENCE = "urn:fraud:decision-engine-service"


def _b64(data: bytes) -> str:
    return base64.urlsafe_b64encode(data).rstrip(b"=").decode("ascii")


class SigningConfigurationError(ValueError):
    pass


class ServiceSigner:
    def __init__(self, private_key: rsa.RSAPrivateKey, key_id: str, service_id: str, clock=time.time):
        if not isinstance(private_key, rsa.RSAPrivateKey) or private_key.key_size < 2048:
            raise SigningConfigurationError("the service signing key must be an RSA key of at least 2048 bits")
        if not key_id or not service_id:
            raise SigningConfigurationError("signing key id and service id are required")
        self._key, self.key_id, self.service_id, self._clock = private_key, key_id, service_id, clock
        self._lock = threading.Lock()

    @classmethod
    def from_file(cls, path: str | Path, key_id: str, service_id: str) -> "ServiceSigner":
        try:
            data = Path(path).read_bytes()
        except OSError as error:
            raise SigningConfigurationError(f"cannot read the signing key file ({type(error).__name__})") from None
        try:
            key = serialization.load_pem_private_key(data, password=None)
        except (ValueError, TypeError):
            raise SigningConfigurationError("the signing key file is not an unencrypted PEM private key") from None
        if not isinstance(key, rsa.RSAPrivateKey):
            raise SigningConfigurationError("the signing key must be RSA")
        return cls(key, key_id, service_id)

    def public_key_pem(self) -> str:
        return self._key.public_key().public_bytes(serialization.Encoding.PEM,
                                                   serialization.PublicFormat.SubjectPublicKeyInfo).decode()

    def claims(self, tenant_id: str, audience: str, capabilities: list[str]) -> dict:
        tenant = str(uuid.UUID(tenant_id))
        if tenant == NIL_UUID:
            raise SigningConfigurationError("a tenant is required for these capabilities")
        if not audience or not capabilities:
            raise SigningConfigurationError("audience and capabilities are required")
        now = int(self._clock())
        return {
            "iss": "urn:fraud:service:" + self.service_id,
            "sub": self.service_id,
            "aud": [audience],
            "exp": now + SERVICE_TTL_SECONDS,
            "iat": now,
            "jti": str(uuid.uuid4()),
            "principal_type": "service",
            "tenant_id": tenant,
            "capabilities": list(capabilities),
            "service_id": self.service_id,
            "sid": NIL_UUID,
            "orig_type": "service",
            "orig_id": self.service_id,
        }

    def sign(self, tenant_id: str, audience: str, capabilities: list[str]) -> str:
        header = {"alg": "RS256", "kid": self.key_id, "typ": "at+jwt"}
        signing_input = (_b64(json.dumps(header, separators=(",", ":")).encode()) + "." +
                         _b64(json.dumps(self.claims(tenant_id, audience, capabilities), separators=(",", ":")).encode()))
        with self._lock:
            signature = self._key.sign(signing_input.encode("ascii"), padding.PKCS1v15(), hashes.SHA256())
        return signing_input + "." + _b64(signature)
