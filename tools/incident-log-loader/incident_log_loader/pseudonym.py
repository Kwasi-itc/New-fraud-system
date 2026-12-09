"""Keyed pseudonyms: HMAC-SHA256(key, field name || 0x00 || value).

The key comes from an environment variable (never a file in the repository or
a command-line argument). Including the target field name keeps pseudonyms of
the same value in different fields unlinkable unless the operator wants them
linked (map both into one field name). The same key and value always give the
same pseudonym, so joins and distinct counts inside the test tenant still work,
and re-runs stay idempotent. Without the key a pseudonym cannot be reversed or
confirmed by guessing (unlike a plain hash of an IP address).
"""
from __future__ import annotations

import hashlib
import hmac
import os

MIN_KEY_BYTES = 32


class PseudonymKeyError(ValueError):
    pass


class Pseudonymiser:
    def __init__(self, key: bytes, prefix: str = "p_", length: int = 32) -> None:
        if len(key) < MIN_KEY_BYTES:
            raise PseudonymKeyError(f"the pseudonymisation key must be at least {MIN_KEY_BYTES} bytes")
        self._key = key
        self.prefix = prefix
        self.length = length

    @classmethod
    def from_env(cls, variable: str, prefix: str, length: int, environ=os.environ) -> "Pseudonymiser":
        value = environ.get(variable)
        if not value:
            raise PseudonymKeyError(f"{variable} is not set; it must hold the pseudonymisation key "
                                    f"(at least {MIN_KEY_BYTES} bytes, e.g. `openssl rand -hex 32`)")
        return cls(value.encode("utf-8"), prefix, length)

    def pseudonymise(self, field_name: str, value: str) -> str:
        digest = hmac.new(self._key, field_name.encode("utf-8") + b"\x00" + value.encode("utf-8"),
                          hashlib.sha256).hexdigest()
        return self.prefix + digest[: self.length]

    def fingerprint(self) -> str:
        """A key identifier for checkpoints (detects a resume with a different key); not the key."""
        return hmac.new(self._key, b"incident-log-loader key fingerprint", hashlib.sha256).hexdigest()[:16]
