"""Service tokens against a token produced by the Go platform-auth Signer.

tests/testdata/go_service_token.json was written by tests/go/token_vectors
(Signer.Sign from backend/platform-auth, key generated in memory and
discarded). The end-to-end test additionally has the real decision-engine
binary verify the Python tokens.
"""
import base64
import json
from pathlib import Path

from cryptography.hazmat.primitives import hashes, serialization
from cryptography.hazmat.primitives.asymmetric import padding, rsa
import pytest

from anomaly_trainer.auth import SERVICE_TTL_SECONDS, ServiceSigner, SigningConfigurationError

GO = json.loads((Path(__file__).parent / "testdata" / "go_service_token.json").read_text())


def decode(part: str) -> dict:
    return json.loads(base64.urlsafe_b64decode(part + "=" * (-len(part) % 4)))


def verify(token: str, public_key) -> tuple[dict, dict]:
    header, claims, signature = token.split(".")
    public_key.verify(base64.urlsafe_b64decode(signature + "=" * (-len(signature) % 4)),
                      f"{header}.{claims}".encode(), padding.PKCS1v15(), hashes.SHA256())
    return decode(header), decode(claims)


@pytest.fixture(scope="module")
def key():
    return rsa.generate_private_key(public_exponent=65537, key_size=2048)


def test_go_token_vector_verifies_with_its_public_key():
    public = serialization.load_pem_public_key(GO["public_key_pem"].encode())
    header, claims = verify(GO["token"], public)
    assert header == {"alg": "RS256", "kid": GO["key_id"], "typ": "at+jwt"}
    assert claims["exp"] - claims["iat"] == GO["service_ttl_seconds"] == SERVICE_TTL_SECONDS


def test_python_token_matches_go_layout(key):
    signer = ServiceSigner(key, GO["key_id"], GO["service_id"], clock=lambda: 1_800_000_000.7)
    token = signer.sign(GO["tenant_id"], GO["audience"], GO["capabilities"])
    header, claims = verify(token, key.public_key())
    go_header = decode(GO["token"].split(".")[0])
    go_claims = decode(GO["token"].split(".")[1])
    assert header == go_header
    # Same keys in the same order; identical values except the per-token ones.
    assert list(claims) == list(go_claims)
    for name in ("jti", "iat", "exp"):
        go_claims.pop(name), claims.pop(name)
    assert claims == go_claims
    # Encoding details that Go produces: one-element audience array, nil sid.
    assert claims["aud"] == [GO["audience"]] and claims["sid"] == "00000000-0000-0000-0000-000000000000"


def test_times_and_unique_ids(key):
    signer = ServiceSigner(key, "kid", "anomaly-trainer", clock=lambda: 1_800_000_000.9)
    a = decode(signer.sign("3f1b9a52-6c4d-4e8f-9a0b-1c2d3e4f5a6b", "aud", ["anomaly-models:submit"]).split(".")[1])
    b = decode(signer.sign("3f1b9a52-6c4d-4e8f-9a0b-1c2d3e4f5a6b", "aud", ["anomaly-models:submit"]).split(".")[1])
    assert a["iat"] == 1_800_000_000 and a["exp"] == 1_800_000_060
    assert a["jti"] != b["jti"]


def test_refuses_bad_configuration(key, tmp_path):
    small = rsa.generate_private_key(public_exponent=65537, key_size=1024)
    with pytest.raises(SigningConfigurationError):
        ServiceSigner(small, "kid", "anomaly-trainer")
    with pytest.raises(SigningConfigurationError):
        ServiceSigner(key, "", "anomaly-trainer")
    signer = ServiceSigner(key, "kid", "anomaly-trainer")
    with pytest.raises(SigningConfigurationError):
        signer.sign("00000000-0000-0000-0000-000000000000", "aud", ["anomaly-models:submit"])
    with pytest.raises(ValueError):
        signer.sign("not-a-uuid", "aud", ["anomaly-models:submit"])
    path = tmp_path / "key.pem"
    path.write_bytes(key.private_bytes(serialization.Encoding.PEM, serialization.PrivateFormat.PKCS8,
                                       serialization.NoEncryption()))
    assert ServiceSigner.from_file(path, "kid", "anomaly-trainer").public_key_pem() == signer.public_key_pem()
    (tmp_path / "bad.pem").write_text("not a key")
    with pytest.raises(SigningConfigurationError):
        ServiceSigner.from_file(tmp_path / "bad.pem", "kid", "anomaly-trainer")
