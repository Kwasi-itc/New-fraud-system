import json
from pathlib import Path
import sys

import pytest

ROOT = Path(__file__).resolve().parents[1]
sys.path.insert(0, str(ROOT))
sys.path.insert(0, str(Path(__file__).resolve().parent))

from cryptography.hazmat.primitives import serialization  # noqa: E402
from cryptography.hazmat.primitives.asymmetric import rsa  # noqa: E402

from fake_ingestion import FakeIngestion  # noqa: E402

TENANT = "11111111-2222-4333-8444-555555555555"
CLIENT_ID = "aaaaaaaa-bbbb-4ccc-8ddd-eeeeeeeeeeee"
PSEUDONYM_KEY = "test-only-pseudonym-key-0123456789abcdef"
EXAMPLES = ROOT / "examples"


@pytest.fixture(scope="session")
def client_key():
    return rsa.generate_private_key(public_exponent=65537, key_size=2048)


@pytest.fixture
def key_dir(tmp_path, client_key):
    directory = tmp_path / "client-auth"
    directory.mkdir()
    (directory / "private.pem").write_bytes(client_key.private_bytes(
        serialization.Encoding.PEM, serialization.PrivateFormat.PKCS8, serialization.NoEncryption()))
    (directory / "public.pem").write_bytes(client_key.public_key().public_bytes(
        serialization.Encoding.PEM, serialization.PublicFormat.SubjectPublicKeyInfo))
    (directory / "key.json").write_text(json.dumps({"alg": "RS256", "kid": "client-test-key"}))
    return directory


@pytest.fixture
def fake(client_key):
    server = FakeIngestion(TENANT, client_id=CLIENT_ID, client_public_key=client_key.public_key())
    server.base_url = server.start()
    yield server
    server.stop()
