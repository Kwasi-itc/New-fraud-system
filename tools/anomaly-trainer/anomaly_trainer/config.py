"""Configuration: identity and connections from the environment, behaviour
from an optional JSON settings file (the adaptation-review worker's split).

Environment (required):
  DATABASE_URL                    read-only role (SELECT on the three v1 views)
  DECISION_ENGINE_URL             e.g. http://decision-engine-service:8082
  PLATFORM_AUTH_SERVICE_ID        anomaly-trainer
  PLATFORM_AUTH_SIGNING_KEY_FILE  PEM private key of that service identity
  PLATFORM_AUTH_SIGNING_KEY_ID    its kid in the trusted key ring

Settings file (--service-config, or ANOMALY_TRAINER_SERVICE_CONFIG): every key
optional, unknown keys and out-of-range values refused at startup.
"""
from __future__ import annotations

from dataclasses import asdict, dataclass, fields
import json
import os
from pathlib import Path

from . import SERVICE_NAME

LIMITS = {
    "max_concurrent_jobs": (1, 8),
    "poll_seconds": (1, 300),
    "discovery_page_size": (1, 1000),
    "batch_rows": (100, 5000),
    "http_timeout_seconds": (1, 300),
    "sql_timeout_seconds": (1, 600),
    "max_artifact_bytes": (1024, 16 << 20),
    "shutdown_grace_seconds": (1, 600),
}


@dataclass(frozen=True)
class ServiceConfig:
    max_concurrent_jobs: int = 1
    poll_seconds: int = 15
    discovery_page_size: int = 100
    batch_rows: int = 5000
    # None: use the request's parameters.lease_seconds.
    lease_seconds: int | None = None
    http_timeout_seconds: int = 30
    sql_timeout_seconds: int = 60
    max_artifact_bytes: int = 16 << 20
    shutdown_grace_seconds: int = 60
    listen: bool = True
    state_directory: str = "/tmp/anomaly-trainer"

    @classmethod
    def load(cls, path: str | Path | None) -> "ServiceConfig":
        value = json.loads(Path(path).read_text(encoding="utf-8-sig")) if path else {}
        if not isinstance(value, dict) or set(value) - {f.name for f in fields(cls)}:
            raise ValueError("unknown or invalid service settings")
        result = cls(**value)
        for name, (lo, hi) in LIMITS.items():
            v = getattr(result, name)
            if type(v) is not int or not lo <= v <= hi:
                raise ValueError(f"invalid service setting {name}: must be an integer from {lo} to {hi}")
        if result.lease_seconds is not None and (type(result.lease_seconds) is not int or not 60 <= result.lease_seconds <= 86400):
            raise ValueError("invalid service setting lease_seconds: null or 60 to 86400")
        if not isinstance(result.listen, bool):
            raise ValueError("invalid service setting listen: must be a boolean")
        if not isinstance(result.state_directory, str) or not Path(result.state_directory).is_absolute():
            raise ValueError("invalid service setting state_directory: must be an absolute path")
        return result

    def as_dict(self) -> dict:
        return asdict(self)


@dataclass(frozen=True)
class Environment:
    database_url: str
    decision_engine_url: str
    service_id: str
    signing_key_file: str
    signing_key_id: str

    @classmethod
    def load(cls, env=os.environ) -> "Environment":
        names = {"database_url": "DATABASE_URL", "decision_engine_url": "DECISION_ENGINE_URL",
                 "service_id": "PLATFORM_AUTH_SERVICE_ID", "signing_key_file": "PLATFORM_AUTH_SIGNING_KEY_FILE",
                 "signing_key_id": "PLATFORM_AUTH_SIGNING_KEY_ID"}
        missing = [v for v in names.values() if not env.get(v)]
        if missing:
            raise ValueError(f"missing environment: {', '.join(missing)}")
        result = cls(**{k: env[v] for k, v in names.items()})
        if result.service_id != SERVICE_NAME:
            raise ValueError(f"PLATFORM_AUTH_SERVICE_ID must be {SERVICE_NAME!r} (the identity granted anomaly-models:submit)")
        return result
