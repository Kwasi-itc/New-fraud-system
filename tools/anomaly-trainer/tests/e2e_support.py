"""Disposable shared-schema database and a real decision-engine API process.

Mirrors backend/platform-auth/authtest (SharedDatabase, ApplyIdentity,
StartAPIWithSigner): a fresh database whose name contains "test" on a
throwaway PostgreSQL server, every service's migrations applied in the
documented order, and the decision-engine server binary started with its own
signing key and a trusted key ring that also holds a test anomaly-trainer key.
Nothing here touches an application database: the admin DSN must point at a
disposable server and the created database is dropped afterwards.
"""
from __future__ import annotations

import json
import os
from pathlib import Path
import shutil
import socket
import subprocess
import tempfile
import time
import urllib.request
import uuid

from cryptography.hazmat.primitives import serialization
from cryptography.hazmat.primitives.asymmetric import rsa

REPO = Path(__file__).resolve().parents[3]
BACKEND = REPO / "backend"
OWNERS = ["data-model-service", "identity", "ingestion-service", "decision-engine-service", "screening-service",
          "case-manager-service"]
IDENTITY_FILES = ["schema.sql", "schema_v2.sql", "schema_v3.sql", "schema_v4.sql", "schema_v5.sql",
                  "schema_v5_seed.sql", "schema_v6.sql"]
SERVICES = json.loads((BACKEND / "platform-auth" / "services.json").read_text())


def admin_dsn() -> str | None:
    return os.environ.get("ANOMALY_TRAINER_TEST_DATABASE_URL")


def _with_database(dsn: str, name: str) -> str:
    from psycopg.conninfo import conninfo_to_dict, make_conninfo
    params = conninfo_to_dict(dsn)
    params["dbname"] = name
    return make_conninfo(**params)


class SharedDatabase:
    def __init__(self, admin: str):
        import psycopg
        self.admin = admin
        self.name = "anomaly_trainer_test_" + uuid.uuid4().hex
        with psycopg.connect(admin, autocommit=True) as conn:
            conn.execute(f'CREATE DATABASE "{self.name}"')
        self.dsn = _with_database(admin, self.name)
        try:
            self._migrate()
        except BaseException:
            self.drop()
            raise

    def _migrate(self):
        import psycopg
        with psycopg.connect(self.dsn, autocommit=True) as conn:
            (current,) = conn.execute("SELECT current_database()").fetchone()
            assert "test" in current, "refusing to migrate a database without a test marker"
            for owner in OWNERS:
                if owner == "identity":
                    files = [BACKEND / "auth-service" / "internal" / "platform" / f for f in IDENTITY_FILES]
                else:
                    files = sorted((BACKEND / owner / "internal" / "migrations" / "metadata").glob("*.up.sql"))
                assert files, owner
                for file in files:
                    conn.execute(file.read_text())

    def drop(self):
        import psycopg
        with psycopg.connect(self.admin, autocommit=True) as conn:
            conn.execute(f'DROP DATABASE IF EXISTS "{self.name}" WITH (FORCE)')

    def create_read_only_role(self) -> str:
        """The operator's documented role: LOGIN, SELECT on exactly the three views."""
        import psycopg
        from psycopg.conninfo import conninfo_to_dict, make_conninfo
        role = "anomaly_trainer_ro_" + uuid.uuid4().hex[:12]
        password = uuid.uuid4().hex
        with psycopg.connect(self.dsn, autocommit=True) as conn:
            conn.execute(f"CREATE ROLE {role} LOGIN PASSWORD '{password}' NOSUPERUSER NOCREATEDB NOCREATEROLE")
            conn.execute(f'GRANT CONNECT ON DATABASE "{self.name}" TO {role}')
            conn.execute(f"GRANT USAGE ON SCHEMA core TO {role}")
            conn.execute(f"GRANT SELECT ON core.anomaly_feature_log_v1, core.anomaly_feature_set_versions_v1, "
                         f"core.anomaly_training_queue_v1 TO {role}")
            conn.execute(f"ALTER ROLE {role} SET default_transaction_read_only = on")
        self.roles = getattr(self, "roles", []) + [role]
        params = conninfo_to_dict(self.dsn)
        params.update(user=role, password=password)
        return make_conninfo(**params)

    def drop_roles(self):
        import psycopg
        with psycopg.connect(self.admin, autocommit=True) as conn:
            for role in getattr(self, "roles", []):
                conn.execute(f"DROP ROLE IF EXISTS {role}")


def write_key(path: Path) -> rsa.RSAPrivateKey:
    key = rsa.generate_private_key(public_exponent=65537, key_size=2048)
    path.write_bytes(key.private_bytes(serialization.Encoding.PEM, serialization.PrivateFormat.PKCS8,
                                       serialization.NoEncryption()))
    path.chmod(0o600)
    return key


def public_pem(key: rsa.RSAPrivateKey) -> str:
    return key.public_key().public_bytes(serialization.Encoding.PEM,
                                         serialization.PublicFormat.SubjectPublicKeyInfo).decode()


def service_trust(service_id: str, kid: str, key: rsa.RSAPrivateKey) -> dict:
    profile = next(p for p in SERVICES if p["id"] == service_id)
    return {"kid": kid, "public_key_pem": public_pem(key), "issuer": "urn:fraud:service:" + service_id,
            "principal_types": ["service"], "service_id": service_id, "capabilities": profile["capabilities"],
            "audiences": profile["audiences"]}


def build_server(output: Path) -> Path:
    binary = os.environ.get("DECISION_ENGINE_SERVER_BINARY")
    if binary:
        return Path(binary)
    subprocess.run(["go", "build", "-o", str(output), "./cmd/server"], cwd=BACKEND / "decision-engine-service",
                   check=True, capture_output=True)
    return output


class DecisionEngineAPI:
    """The real decision-engine server binary on 127.0.0.1."""

    def __init__(self, binary: Path, dsn: str, workdir: Path, trainer_key: rsa.RSAPrivateKey, trainer_kid: str,
                 extra_env: dict | None = None):
        self.workdir = workdir
        engine_key = write_key(workdir / "decision-engine-service.pem")
        ring = {"keys": [service_trust("decision-engine-service", "test-decision-engine-service", engine_key),
                         service_trust("anomaly-trainer", trainer_kid, trainer_key)]}
        (workdir / "public-keys.json").write_text(json.dumps(ring))
        with socket.socket() as s:
            s.bind(("127.0.0.1", 0))
            self.port = s.getsockname()[1]
        from psycopg.conninfo import conninfo_to_dict
        params = conninfo_to_dict(dsn)
        url = (f"postgres://{params['user']}:{params.get('password', '')}@{params.get('host', '127.0.0.1')}:"
               f"{params.get('port', 5432)}/{params['dbname']}?sslmode=disable")
        env = {k: v for k, v in os.environ.items() if not k.startswith(("PLATFORM_AUTH_", "DATABASE_URL"))}
        env.update({"PORT": str(self.port), "GIN_MODE": "release", "DATABASE_URL": url,
                    "DATA_MODEL_SERVICE_URL": "http://127.0.0.1:1", "INGESTION_SERVICE_URL": "http://127.0.0.1:1",
                    "PLATFORM_AUTH_KEYS_FILE": str(workdir / "public-keys.json"),
                    "PLATFORM_AUTH_AUDIENCE": "urn:fraud:decision-engine-service",
                    "PLATFORM_AUTH_SIGNING_KEY_FILE": str(workdir / "decision-engine-service.pem"),
                    "PLATFORM_AUTH_SIGNING_KEY_ID": "test-decision-engine-service",
                    "PLATFORM_AUTH_SERVICE_ID": "decision-engine-service", "LOG_LEVEL": "warn",
                    "GEOIP_MMDB_PATH": "", **(extra_env or {})})
        self.log_path = workdir / "decision-engine.log"
        self._log = open(self.log_path, "wb")
        self.process = subprocess.Popen([str(binary)], cwd=workdir, env=env, stdout=self._log, stderr=self._log)
        self.url = f"http://127.0.0.1:{self.port}"
        deadline = time.monotonic() + 30
        while True:
            try:
                with urllib.request.urlopen(self.url + "/healthz", timeout=1) as response:
                    if response.status == 200:
                        break
            except OSError:
                pass
            if self.process.poll() is not None or time.monotonic() > deadline:
                self.stop()
                raise RuntimeError("decision-engine API did not start:\n" + self.log_path.read_text()[-4000:])
            time.sleep(0.1)

    def stop(self):
        if self.process.poll() is None:
            self.process.terminate()
            try:
                self.process.wait(timeout=10)
            except subprocess.TimeoutExpired:
                self.process.kill()
                self.process.wait()
        self._log.close()

    def log_tail(self) -> str:
        return self.log_path.read_text(errors="replace")[-4000:]


def tempdir() -> Path:
    return Path(tempfile.mkdtemp(prefix="anomaly-trainer-e2e-"))


def cleanup(path: Path):
    shutil.rmtree(path, ignore_errors=True)
