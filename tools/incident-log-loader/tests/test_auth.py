import base64
import io
import json
import sys
import urllib.parse

import pytest
from cryptography.hazmat.primitives import hashes
from cryptography.hazmat.primitives.asymmetric import padding

from conftest import CLIENT_ID, TENANT
from incident_log_loader.auth import AuthError, ClientCredentials, CommandToken, StaticToken

TOKEN_URL = "https://gateway.example/oauth/token"


def b64d(text):
    return base64.urlsafe_b64decode(text + "=" * (-len(text) % 4))


class TokenOpener:
    def __init__(self, expires_in=300):
        self.forms = []
        self.expires_in = expires_in

    def __call__(self, request, timeout):
        self.forms.append(dict(urllib.parse.parse_qsl(request.data.decode())))
        body = json.dumps({"access_token": f"tok{len(self.forms)}", "token_type": "Bearer",
                           "expires_in": self.expires_in}).encode()

        class R(io.BytesIO):
            def __enter__(self):
                return self

            def __exit__(self, *a):
                return False
        return R(body)


def test_client_assertion_matches_client_proof_contract(key_dir, client_key):
    now = [1_800_000_000.0]
    opener = TokenOpener()
    source = ClientCredentials(key_dir, CLIENT_ID.upper(), TOKEN_URL, clock=lambda: now[0], opener=opener)
    assert source.token() == "tok1"
    form = opener.forms[0]
    assert form["grant_type"] == "client_credentials" and form["client_id"] == CLIENT_ID
    assert form["audience"] == "urn:fraud:system" and form["scope"] == "ingest:write"
    assert form["client_assertion_type"] == "urn:ietf:params:oauth:client-assertion-type:jwt-bearer"
    header_b64, claims_b64, sig_b64 = form["client_assertion"].split(".")
    header, claims = json.loads(b64d(header_b64)), json.loads(b64d(claims_b64))
    assert header == {"alg": "RS256", "typ": "JWT", "kid": "client-test-key"}
    assert claims["iss"] == claims["sub"] == CLIENT_ID and claims["aud"] == TOKEN_URL
    assert claims["exp"] - claims["iat"] == 60 and claims["jti"]
    client_key.public_key().verify(b64d(sig_b64), f"{header_b64}.{claims_b64}".encode(),
                                   padding.PKCS1v15(), hashes.SHA256())
    # Cached until expires_in - min(120, expires_in / 10) = 270 s.
    now[0] += 269
    assert source.token() == "tok1"
    now[0] += 2
    assert source.token() == "tok2"
    source.invalidate()
    assert source.token() == "tok3"


@pytest.mark.parametrize("client_id,url", [("not-a-uuid", TOKEN_URL),
                                           ("00000000-0000-0000-0000-000000000000", TOKEN_URL),
                                           (CLIENT_ID, "https://x/oauth/token?x=1"), (CLIENT_ID, "ftp://x")])
def test_client_credentials_validation(key_dir, client_id, url):
    with pytest.raises(AuthError):
        ClientCredentials(key_dir, client_id, url)


def test_mismatched_public_key_is_refused(key_dir, tmp_path):
    from cryptography.hazmat.primitives import serialization
    from cryptography.hazmat.primitives.asymmetric import rsa
    other = rsa.generate_private_key(public_exponent=65537, key_size=2048)
    (key_dir / "public.pem").write_bytes(other.public_key().public_bytes(
        serialization.Encoding.PEM, serialization.PublicFormat.SubjectPublicKeyInfo))
    with pytest.raises(AuthError, match="does not match"):
        ClientCredentials(key_dir, CLIENT_ID, TOKEN_URL)


def test_invalid_token_response(key_dir):
    with pytest.raises(AuthError, match="invalid token response"):
        ClientCredentials(key_dir, CLIENT_ID, TOKEN_URL, opener=TokenOpener(expires_in=0)).token()


def test_static_token_from_environment_only():
    assert StaticToken({"INCIDENT_LOADER_TOKEN": " abc "}).token() == "abc"
    with pytest.raises(AuthError):
        StaticToken({})


def test_command_token_passes_kind_and_tenant(tmp_path):
    script = tmp_path / "tok.py"
    script.write_text("import sys; print('T-' + sys.argv[1] + '-' + sys.argv[2])")
    clock = [0.0]
    source = CommandToken(f"{sys.executable} {script}", TENANT, refresh_seconds=10, clock=lambda: clock[0])
    assert source.token() == f"T-client-{TENANT}"
    failing = tmp_path / "fail.py"
    failing.write_text("import sys; sys.exit(3)")
    with pytest.raises(AuthError, match="exit code 3"):
        CommandToken(f"{sys.executable} {failing}", TENANT).token()
