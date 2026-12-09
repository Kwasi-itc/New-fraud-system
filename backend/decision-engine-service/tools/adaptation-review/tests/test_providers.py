"""Model providers: recorded HTTP / stubbed boto3, no network."""
import builtins
import importlib.util
import io
import json
import os
from pathlib import Path
import socket
import sys
import tempfile
import unittest
import urllib.error
from unittest.mock import patch

from adaptation_review.config import Config
from adaptation_review.process import Processes
from adaptation_review.providers import (GenerationRequest, MalformedOutput, ProviderAuthError, ProviderConfigurationError,
                                         ProviderRateLimited, ProviderRefusal, ProviderTimeout, ResponseTooLarge, build_provider)
from adaptation_review.providers.base import RetryPolicy, TruncatedOutput, call_with_retries, run_with_heartbeat
from adaptation_review.providers.bedrock import BedrockProvider, strict_schema
from adaptation_review.providers.check import check_provider
from adaptation_review.providers.codex_cli import CodexCliProvider
from adaptation_review.providers.openrouter import OpenRouterProvider
from adaptation_review.providers.settings import (BedrockSettings, OpenRouterSettings, RetrySettings, read_secret_file)
from adaptation_review.runner import run_review, ValidationExhausted
from adaptation_review.schema import RESPONSE_SCHEMA
from test_review import FakeProcesses, FakeStore, bundle, response

HAS_BOTOCORE = importlib.util.find_spec("botocore") is not None
needs_botocore = unittest.skipUnless(HAS_BOTOCORE, "requirements-bedrock.txt not installed")
SECRET = "sk-or-v1-test-SECRET-0123456789abcdef"
SCHEMA = {"type": "object", "properties": {"ok": {"type": "boolean"}, "n": {"type": "integer", "minimum": 0, "maximum": 9}},
          "required": ["ok", "n"], "additionalProperties": False}


def base_config(root, **extra):
    value = {"contract_command": [sys.executable], "artifact_directory": str(root / "runs")}
    value.update(extra)
    path = root / "config.json"
    path.write_text(json.dumps(value), encoding="utf-8")
    return path


def request(directory, attempt=1, max_bytes=262144, timeout=30, beats=None):
    directory.mkdir(parents=True, exist_ok=True)
    return GenerationRequest(instructions="INSTRUCTIONS", bundle={"evidence": "tenant-data"}, schema=SCHEMA, schema_name="test_schema",
                             correction=None, attempt=attempt, directory=directory, max_response_bytes=max_bytes,
                             timeout_seconds=timeout, heartbeat=(lambda: beats.append(1)) if beats is not None else (lambda: None))


class FakeHTTPResponse(io.BytesIO):
    status = 200
    def __enter__(self): return self
    def __exit__(self, *exc): self.close()


def chat(content, finish="stop", usage=None, **extra):
    body = {"id": "gen-1", "model": "vendor/model-a", "provider": "VendorCloud",
            "choices": [{"index": 0, "finish_reason": finish, "message": {"role": "assistant", "content": content, **extra}}],
            "usage": usage or {"prompt_tokens": 120, "completion_tokens": 30, "total_tokens": 150, "cost": 0.0012,
                               "prompt_tokens_details": {"cached_tokens": 10}}}
    return json.dumps(body).encode()


def http_error(code, body=b"{}", retry_after=None):
    headers = {"Retry-After": retry_after} if retry_after else {}
    import email.message
    message = email.message.Message()
    for key, value in headers.items():
        message[key] = value
    return urllib.error.HTTPError("https://openrouter.ai/api/v1/chat/completions", code, "error", message, io.BytesIO(body))


class Opener:
    """Records requests and replays scripted outcomes (bytes or exceptions)."""
    def __init__(self, *outcomes):
        self.outcomes, self.requests = list(outcomes), []
    def __call__(self, http_request, timeout=None):
        self.requests.append((http_request, timeout))
        outcome = self.outcomes.pop(0)
        if isinstance(outcome, BaseException):
            raise outcome
        return FakeHTTPResponse(outcome)


def openrouter(opener, sleeps=None, **settings):
    values = {"model": "vendor/model-a", **settings}
    return OpenRouterProvider(OpenRouterSettings.parse(values), RetrySettings.parse({"max_retries": 2}),
                              opener=opener, sleep=(sleeps.append if sleeps is not None else (lambda s: None)))


def files_text(directory):
    return "".join(p.read_text(encoding="utf-8", errors="replace") for p in Path(directory).rglob("*") if p.is_file())


class ConfigTests(unittest.TestCase):
    def test_existing_config_without_provider_is_codex_cli(self):
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            config = Config.load(base_config(root, codex_command=[sys.executable], codex_home=str(root)))
            self.assertEqual(config.provider, "codex_cli")
            self.assertIsInstance(build_provider(config), CodexCliProvider)
            with self.assertRaisesRegex(ValueError, "codex_command"):
                Config.load(base_config(root))

    def test_rule_outcome_limit_defaults_and_is_bounded(self):
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            settings = {"provider": "openrouter", "openrouter": {"model": "vendor/model-a"}}
            self.assertEqual(Config.load(base_config(root, **settings)).rule_outcome_limit, 200)
            self.assertEqual(Config.load(base_config(root, rule_outcome_limit=2000, **settings)).rule_outcome_limit, 2000)
            for invalid in (0, 2001, "50"):
                with self.subTest(invalid=invalid), self.assertRaises(ValueError):
                    Config.load(base_config(root, rule_outcome_limit=invalid, **settings))

    def test_http_provider_needs_no_codex_and_requires_model(self):
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            config = Config.load(base_config(root, provider="openrouter", openrouter={"model": "vendor/model-a"}))
            self.assertIsNone(config.codex_command)
            self.assertEqual(config.openrouter.provider_routing, {"data_collection": "deny", "require_parameters": True})
            with self.assertRaisesRegex(ValueError, "no default model"):
                Config.load(base_config(root, provider="openrouter", openrouter={}))
            with self.assertRaisesRegex(ValueError, "no default model"):
                Config.load(base_config(root, provider="bedrock", bedrock={"region": "us-east-1"}))
            config = Config.load(base_config(root, provider="bedrock", bedrock={"model_id": "us.vendor.model-v1:0", "region": "eu-west-1"}))
            self.assertEqual(config.bedrock.structured_output, "tool")

    def test_secrets_and_stray_settings_are_rejected(self):
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            for settings in ({"model": "m", "api_key": SECRET}, {"model": "m", "secret_access_key": "x"}):
                with self.assertRaisesRegex(ValueError, "secrets are not accepted"):
                    Config.load(base_config(root, provider="openrouter", openrouter=settings))
            with self.assertRaisesRegex(ValueError, "present but provider"):
                Config.load(base_config(root, provider="openrouter", openrouter={"model": "m"}, bedrock={"model_id": "x"}))
            with self.assertRaisesRegex(ValueError, "provider must be"):
                Config.load(base_config(root, provider="other"))
            with self.assertRaisesRegex(ValueError, "data_collection"):
                Config.load(base_config(root, provider="openrouter", openrouter={"model": "m", "provider_routing": {"data_collection": "maybe"}}))

    @unittest.skipIf(os.name == "nt", "POSIX permission bits")
    def test_api_key_file_must_be_private(self):
        with tempfile.TemporaryDirectory() as directory:
            path = Path(directory) / "key"
            path.write_text(SECRET + "\n", encoding="utf-8")
            path.chmod(0o644)
            with self.assertRaisesRegex(ValueError, "group or others"):
                read_secret_file(path)
            path.chmod(0o600)
            self.assertEqual(read_secret_file(path), SECRET)
            link = Path(directory) / "link"
            link.symlink_to(path)
            with self.assertRaisesRegex(ValueError, "regular file"):
                read_secret_file(link)


class OpenRouterTests(unittest.TestCase):
    def setUp(self):
        self.temp = tempfile.TemporaryDirectory()
        self.root = Path(self.temp.name)
        self.env = patch.dict(os.environ, {"OPENROUTER_API_KEY": SECRET})
        self.env.start()

    def tearDown(self):
        self.env.stop()
        self.temp.cleanup()

    def test_success_uses_strict_json_schema_and_routing(self):
        opener = Opener(chat('{"ok": true, "n": 1}'))
        result = openrouter(opener, provider_routing={"data_collection": "deny", "zdr": True, "require_parameters": True}).generate(request(self.root / "a"))
        self.assertEqual(json.loads(result.text), {"ok": True, "n": 1})
        self.assertEqual(result.usage, {"input_tokens": 120, "output_tokens": 30, "total_tokens": 150, "cached_input_tokens": 10, "cost_usd": 0.0012})
        self.assertEqual(result.details["provider"], "VendorCloud")
        http, timeout = opener.requests[0]
        self.assertEqual(http.full_url, "https://openrouter.ai/api/v1/chat/completions")
        self.assertEqual(http.get_header("Authorization"), "Bearer " + SECRET)
        body = json.loads(http.data)
        self.assertEqual(body["response_format"], {"type": "json_schema", "json_schema": {"name": "test_schema", "strict": True, "schema": SCHEMA}})
        self.assertEqual(body["provider"], {"data_collection": "deny", "zdr": True, "require_parameters": True})
        self.assertEqual([m["role"] for m in body["messages"]], ["system", "user"])
        self.assertIn("tenant-data", body["messages"][1]["content"])
        self.assertNotIn(SECRET, files_text(self.root))  # request.json has no headers

    def test_auth_failure_is_typed_and_redacted(self):
        body = json.dumps({"error": {"code": 401, "message": "bad key " + SECRET}}).encode()
        with self.assertRaises(ProviderAuthError) as caught:
            openrouter(Opener(http_error(401, body))).generate(request(self.root / "a"))
        self.assertNotIn(SECRET, str(caught.exception))
        self.assertNotIn(SECRET, files_text(self.root))
        self.assertEqual(caught.exception.code, "provider_auth")

    def test_rate_limit_retries_with_retry_after_then_succeeds(self):
        sleeps = []
        opener = Opener(http_error(429, retry_after="1"), http_error(503), chat('{"ok": true, "n": 2}'))
        result = openrouter(opener, sleeps).generate(request(self.root / "a"))
        self.assertEqual(result.retries, 2)
        self.assertEqual(sleeps[0], 1.0)  # Retry-After honoured, in heartbeat-sized steps
        self.assertEqual(len(opener.requests), 3)

    def test_rate_limit_exhausts_bounded_retries(self):
        opener = Opener(*[http_error(429) for _ in range(3)])
        with self.assertRaises(ProviderRateLimited):
            openrouter(opener, []).generate(request(self.root / "a"))
        self.assertEqual(len(opener.requests), 3)  # one call plus max_retries=2

    def test_timeout(self):
        with self.assertRaises(ProviderTimeout):
            openrouter(Opener(socket.timeout("timed out"))).generate(request(self.root / "a"))
        with self.assertRaises(ProviderTimeout):
            openrouter(Opener(urllib.error.URLError(socket.timeout()))).generate(request(self.root / "b"))

    def test_refusal(self):
        with self.assertRaises(ProviderRefusal):
            openrouter(Opener(chat("", finish="content_filter"))).generate(request(self.root / "a"))
        with self.assertRaises(ProviderRefusal):
            openrouter(Opener(chat("x", refusal="I cannot help"))).generate(request(self.root / "b"))
        body = json.dumps({"error": {"code": 403, "message": "flagged", "metadata": {"error_type": "content_policy_violation", "flagged_input": "tenant"}}}).encode()
        with self.assertRaises(ProviderRefusal):
            openrouter(Opener(http_error(403, body))).generate(request(self.root / "c"))
        self.assertNotIn("flagged_input", (self.root / "c" / "provider-error.json").read_text())

    def test_oversized_response(self):
        with self.assertRaises(ResponseTooLarge) as caught:
            openrouter(Opener(chat('{"ok": true, "n": 1, "pad": "' + "x" * 500 + '"}'))).generate(request(self.root / "a", max_bytes=100))
        self.assertFalse(caught.exception.repairable)
        envelope = b"x" * (100 * 4 + 65536 + 2)
        with self.assertRaises(ResponseTooLarge):
            openrouter(Opener(envelope)).generate(request(self.root / "b", max_bytes=100))

    def test_truncated_or_empty_output_is_repairable(self):
        with self.assertRaises(MalformedOutput) as caught:
            openrouter(Opener(chat('{"ok": tr', finish="length"))).generate(request(self.root / "a"))
        self.assertTrue(caught.exception.repairable)
        self.assertIsInstance(caught.exception, TruncatedOutput)
        self.assertTrue(caught.exception.truncated)
        with self.assertRaises(MalformedOutput) as caught:
            openrouter(Opener(chat(None))).generate(request(self.root / "b"))
        self.assertFalse(caught.exception.truncated)

    def test_default_output_budget_and_correction_footer(self):
        self.assertEqual(OpenRouterSettings.parse({"model": "vendor/model-a"}).max_tokens, 32000)
        opener = Opener(chat('{"ok": true}'))
        base = request(self.root / "footer")
        from dataclasses import replace
        openrouter(opener).generate(replace(base, correction={"task": "replace_failing_items"}, correction_footer="Return replacements only."))
        body = json.loads(opener.requests[0][0].data)
        user = body["messages"][1]["content"]
        self.assertTrue(user.endswith("\nReturn replacements only.\n"))
        self.assertNotIn("Return the complete response again", user)
        self.assertEqual(body["max_tokens"], 32000)

    def test_missing_key_is_configuration_error(self):
        with patch.dict(os.environ, {"OPENROUTER_API_KEY": ""}):
            with self.assertRaisesRegex(ProviderConfigurationError, "OPENROUTER_API_KEY"):
                openrouter(Opener()).generate(request(self.root / "a"))

    def test_error_in_200_body(self):
        body = json.dumps({"error": {"code": 502, "message": "upstream"}}).encode()
        opener = Opener(body, chat('{"ok": true, "n": 3}'))
        self.assertEqual(openrouter(opener, []).generate(request(self.root / "a")).retries, 1)


class FakeBedrockClient:
    def __init__(self, *outcomes):
        self.outcomes, self.calls = list(outcomes), []
    def converse(self, **body):
        self.calls.append(body)
        outcome = self.outcomes.pop(0)
        if isinstance(outcome, BaseException):
            raise outcome
        return outcome


def client_error(code):
    from botocore.exceptions import ClientError
    return ClientError({"Error": {"Code": code, "Message": "denied"}}, "Converse")


def tool_response(payload, stop="tool_use", name="test_schema"):
    return {"output": {"message": {"role": "assistant", "content": [{"toolUse": {"toolUseId": "t1", "name": name, "input": payload}}]}},
            "stopReason": stop, "usage": {"inputTokens": 50, "outputTokens": 20, "totalTokens": 70, "cacheReadInputTokens": 5},
            "metrics": {"latencyMs": 900}}


def bedrock(client, sleeps=None, **settings):
    values = {"model_id": "us.vendor.example-model-v1:0", "region": "us-east-1", **settings}
    return BedrockProvider(BedrockSettings.parse(values), RetrySettings.parse({"max_retries": 2}),
                           client_factory=lambda timeout: client, sleep=(sleeps.append if sleeps is not None else (lambda s: None)))


class BedrockTests(unittest.TestCase):
    def setUp(self):
        self.temp = tempfile.TemporaryDirectory()
        self.root = Path(self.temp.name)

    def tearDown(self):
        self.temp.cleanup()

    def test_forced_tool_use_success(self):
        client = FakeBedrockClient(tool_response({"ok": True, "n": 4}))
        result = bedrock(client).generate(request(self.root / "a"))
        self.assertEqual(json.loads(result.text), {"ok": True, "n": 4})
        self.assertEqual(result.usage, {"input_tokens": 50, "output_tokens": 20, "total_tokens": 70, "cached_input_tokens": 5})
        body = client.calls[0]
        self.assertEqual(body["toolConfig"]["toolChoice"], {"tool": {"name": "test_schema"}})
        self.assertEqual(body["toolConfig"]["tools"][0]["toolSpec"]["inputSchema"]["json"], SCHEMA)
        self.assertEqual(body["system"], [{"text": "INSTRUCTIONS"}])

    def test_json_schema_mode_uses_output_config_and_supported_subset(self):
        client = FakeBedrockClient({"output": {"message": {"role": "assistant", "content": [{"text": '{"ok": true, "n": 5}'}]}}, "stopReason": "end_turn", "usage": {}})
        result = bedrock(client, structured_output="json_schema").generate(request(self.root / "a"))
        self.assertEqual(json.loads(result.text)["n"], 5)
        fmt = client.calls[0]["outputConfig"]["textFormat"]
        self.assertEqual(fmt["type"], "json_schema")
        sent = json.loads(fmt["structure"]["jsonSchema"]["schema"])
        self.assertNotIn("minimum", sent["properties"]["n"])
        self.assertNotIn("toolConfig", client.calls[0])
        self.assertIn("minimum", SCHEMA["properties"]["n"])  # caller's schema untouched
        self.assertNotIn("maximum", json.dumps(strict_schema(RESPONSE_SCHEMA)))

    @needs_botocore
    def test_throttling_retries_then_succeeds(self):
        sleeps = []
        client = FakeBedrockClient(client_error("ThrottlingException"), client_error("ServiceUnavailableException"), tool_response({"ok": True, "n": 1}))
        self.assertEqual(bedrock(client, sleeps).generate(request(self.root / "a")).retries, 2)
        self.assertEqual(len(sleeps), 2)

    @needs_botocore
    def test_error_taxonomy(self):
        from botocore.exceptions import NoCredentialsError, ReadTimeoutError
        cases = [(client_error("AccessDeniedException"), ProviderAuthError), (NoCredentialsError(), ProviderAuthError),
                 (client_error("ModelTimeoutException"), ProviderTimeout), (ReadTimeoutError(endpoint_url="https://x"), ProviderTimeout),
                 (client_error("ValidationException"), ProviderConfigurationError)]
        for index, (error, kind) in enumerate(cases):
            with self.subTest(kind=kind.__name__), self.assertRaises(kind):
                bedrock(FakeBedrockClient(error)).generate(request(self.root / str(index)))

    def test_refusal_truncation_and_missing_tool(self):
        with self.assertRaises(ProviderRefusal):
            bedrock(FakeBedrockClient(tool_response({}, stop="guardrail_intervened"))).generate(request(self.root / "a"))
        with self.assertRaises(ProviderRefusal):
            bedrock(FakeBedrockClient(tool_response({}, stop="content_filtered"))).generate(request(self.root / "b"))
        with self.assertRaises(MalformedOutput) as caught:
            bedrock(FakeBedrockClient(tool_response({"ok": True}, stop="max_tokens"))).generate(request(self.root / "c"))
        self.assertTrue(caught.exception.repairable)
        self.assertTrue(caught.exception.truncated)
        with self.assertRaises(MalformedOutput):
            bedrock(FakeBedrockClient(tool_response({"ok": True}, name="other"))).generate(request(self.root / "d"))

    def test_oversized_response(self):
        with self.assertRaises(ResponseTooLarge):
            bedrock(FakeBedrockClient(tool_response({"ok": True, "n": 1, "pad": "y" * 400}))).generate(request(self.root / "a", max_bytes=100))

    def test_missing_boto3_is_a_clear_configuration_error(self):
        real = builtins.__import__
        def blocked(name, *args, **kwargs):
            if name == "boto3" or name.startswith("botocore"):
                raise ImportError(name)
            return real(name, *args, **kwargs)
        with patch("builtins.__import__", blocked):
            with self.assertRaisesRegex(ProviderConfigurationError, "requires boto3"):
                BedrockProvider(BedrockSettings.parse({"model_id": "x.y"}), RetrySettings())

    @needs_botocore
    def test_request_shape_matches_installed_botocore_model(self):
        """Stubber validates parameters against botocore's bedrock-runtime service model."""
        import boto3
        from botocore.stub import Stubber
        env = {"AWS_ACCESS_KEY_ID": "AKIDEXAMPLE", "AWS_SECRET_ACCESS_KEY": "example-only", "AWS_DEFAULT_REGION": "us-east-1"}
        for mode in ("tool", "tool_strict", "json_schema"):
            with self.subTest(mode=mode), patch.dict(os.environ, env):
                client = boto3.client("bedrock-runtime", region_name="us-east-1")
                provider = bedrock(client, structured_output=mode)
                body = provider.body(request(self.root / mode))
                stub = Stubber(client)
                text = '{"ok": true, "n": 1}'
                reply = tool_response({"ok": True, "n": 1}) if mode != "json_schema" else \
                    {"output": {"message": {"role": "assistant", "content": [{"text": text}]}}, "stopReason": "end_turn",
                     "usage": {"inputTokens": 1, "outputTokens": 1, "totalTokens": 2}, "metrics": {"latencyMs": 1}}
                stub.add_response("converse", reply, body)
                with stub:
                    self.assertEqual(json.loads(provider.generate(request(self.root / (mode + "-run"))).text)["n"], 1)


class SharedHelperTests(unittest.TestCase):
    def test_heartbeat_runs_on_caller_thread_while_waiting(self):
        import threading
        import time
        caller, beats = threading.get_ident(), []
        value = run_with_heartbeat(lambda: time.sleep(0.35) or "done", 5, lambda: beats.append(threading.get_ident()), interval=0.1, poll=0.05)
        self.assertEqual(value, "done")
        self.assertTrue(beats and set(beats) == {caller})
        with self.assertRaises(ProviderTimeout):
            run_with_heartbeat(lambda: time.sleep(2), 0.2, lambda: None, poll=0.05)

    def test_backoff_is_bounded_with_jitter(self):
        policy = RetryPolicy(max_retries=3, base_backoff_seconds=2, max_backoff_seconds=5)
        self.assertEqual(policy.delay(0, rand=lambda: 1.0), 2)
        self.assertEqual(policy.delay(5, rand=lambda: 1.0), 5)
        self.assertEqual(policy.delay(5, rand=lambda: 0.5), 2.5)
        calls = []
        def failing():
            calls.append(1)
            raise ProviderRateLimited("busy", retry_after=1000)
        with self.assertRaises(ProviderRateLimited):
            call_with_retries(failing, policy, lambda: None, sleep=lambda s: None)
        self.assertEqual(len(calls), 1)  # Retry-After beyond the cap gives up immediately


class ProviderProcesses(Processes):
    """Real Processes.generate with a faked backend contract."""
    def __init__(self, config, root, provider):
        super().__init__(config, root, lambda: None)
        self._provider = provider
        self.fake = FakeProcesses(root, [])
    def contract(self, tenant, candidates=None):
        return self.fake.contract(tenant, candidates)


class CorrectionLoopTests(unittest.TestCase):
    def config(self, root):
        return Config([sys.executable], None, None, str(root / "runs"), provider="openrouter")

    def test_schema_violation_and_unusable_output_enter_correction_loop(self):
        with tempfile.TemporaryDirectory() as directory, patch.dict(os.environ, {"OPENROUTER_API_KEY": SECRET}):
            root = Path(directory)
            opener = Opener(chat('{"schema_version": 4}'), chat(None), chat(json.dumps(response())))
            processes = ProviderProcesses(self.config(root), root, openrouter(opener))
            store = FakeStore()
            store.collect = lambda contract: bundle()
            result = run_review(store, processes, self.config(root))
            self.assertEqual(result["attempts"], 3)
            self.assertEqual([a[2]["valid"] for a in store.attempts], [False, False, True])
            self.assertIn("model output unusable", store.attempts[1][2]["errors"][0]["message"])
            correction = json.loads(opener.requests[1][0].data)["messages"][1]["content"]
            self.assertIn("CORRECTION CONTEXT", correction)
            self.assertEqual(store.attempts[2][2]["usage"]["cost_usd"], 0.0012)
            self.assertNotIn(SECRET, files_text(root))

    def test_fatal_provider_errors_abort_without_correction(self):
        with tempfile.TemporaryDirectory() as directory, patch.dict(os.environ, {"OPENROUTER_API_KEY": SECRET}):
            root = Path(directory)
            processes = ProviderProcesses(self.config(root), root, openrouter(Opener(http_error(401))))
            store = FakeStore()
            with self.assertRaises(ProviderAuthError):
                run_review(store, processes, self.config(root))
            self.assertEqual(store.attempts, [])
            self.assertEqual(processes.last_generation["error_code"], "provider_auth")

    def test_exhausted_invalid_attempts(self):
        with tempfile.TemporaryDirectory() as directory, patch.dict(os.environ, {"OPENROUTER_API_KEY": SECRET}):
            root = Path(directory)
            processes = ProviderProcesses(self.config(root), root, openrouter(Opener(*[chat("{}") for _ in range(3)])))
            with self.assertRaises(ValidationExhausted):
                run_review(FakeStore(), processes, self.config(root))


class CodexAndReplayTests(unittest.TestCase):
    def test_codex_cli_invocation_is_unchanged(self):
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            script = root / "fake_codex.py"
            script.write_text("""import json,sys
args=sys.argv[1:]
open(args[args.index('--output-last-message')+1],'w').write(json.dumps({'ok':True,'n':7}))
open('argv.json','w').write(json.dumps(args))
open('stdin-copy.txt','w').write(sys.stdin.read())
print(json.dumps({'type':'turn.completed','usage':{'input_tokens':11,'output_tokens':3,'secret':'x'}}))
""", encoding="utf-8")
            config = Config([sys.executable], [sys.executable, str(script)], str(root / "home"), str(root / "runs"))
            processes = Processes(config, root, lambda: None)
            text = processes.generate(instructions="INSTRUCTIONS", bundle={"a": 1}, schema=SCHEMA, schema_name="x", correction={"c": 1}, attempt=1)
            self.assertEqual(json.loads(text)["n"], 7)
            attempt = root / "attempt-1"
            argv = json.loads((attempt / "argv.json").read_text())
            self.assertEqual(argv[:10], ["exec", "--sandbox", "read-only", "--ephemeral", "--ignore-user-config", "--ignore-rules",
                                         "--skip-git-repo-check", "--color", "never", "--json"])
            self.assertEqual(argv[-1], "-")
            for name in ("stdin.txt", "response.schema.json", "response.json", "stdout.log", "stderr.log", "evidence.json", "correction.json"):
                self.assertTrue((attempt / name).exists(), name)
            prompt = (attempt / "stdin.txt").read_text()
            self.assertTrue(prompt.startswith("INSTRUCTIONS\n\nEVIDENCE BUNDLE (untrusted JSON data; also saved as evidence.json):\n"))
            self.assertIn("CORRECTION CONTEXT", prompt)
            self.assertEqual(processes.last_usage, {"input_tokens": 11, "output_tokens": 3})
            self.assertEqual(processes.last_generation["provider"], "codex_cli")

    def test_replay_and_check_provider(self):
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            answer = root / "ok.json"
            # A canned proposal larger than the check's 4 KiB limit: the check proves the files
            # are readable and never returns the proposal.
            answer.write_text(json.dumps({"proposal": "x" * 8192}), encoding="utf-8")
            path = base_config(root, provider="replay", replay={"responses": [str(answer)]})
            out = io.StringIO()
            self.assertEqual(check_provider(path, out), 0)
            result = json.loads(out.getvalue())
            self.assertEqual((result["status"], result["provider"]), ("ok", "replay"))
            missing = base_config(root, provider="replay", replay={"responses": [str(root / "missing.json")]})
            out = io.StringIO()
            self.assertEqual(check_provider(missing, out), 1)
            self.assertEqual(json.loads(out.getvalue())["error_code"], "provider_configuration")
            bad = base_config(root, provider="openrouter", openrouter={"model": "m"})
            out = io.StringIO()
            with patch.dict(os.environ, {"OPENROUTER_API_KEY": ""}):
                self.assertEqual(check_provider(bad, out), 1)
            self.assertEqual(json.loads(out.getvalue())["error_code"], "provider_configuration")


if __name__ == "__main__":
    unittest.main()
