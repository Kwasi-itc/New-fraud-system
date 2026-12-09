"""Live provider smoke tests: skipped unless the operator supplies credentials.

OpenRouter: OPENROUTER_API_KEY and ADAPTATION_LIVE_OPENROUTER_MODEL.
Bedrock:    AWS credentials (standard chain), AWS_REGION and ADAPTATION_LIVE_BEDROCK_MODEL_ID;
            optional ADAPTATION_LIVE_BEDROCK_STRUCTURED_OUTPUT (tool | tool_strict | json_schema).
Each test sends one tiny synthetic prompt (no tenant data) and validates the
structured reply. See docs/AI_ASSIST_MODEL_PROVIDERS.md.
"""
import json
import os
from pathlib import Path
import tempfile
import unittest

import jsonschema

from adaptation_review.providers import GenerationRequest
from adaptation_review.providers.settings import BedrockSettings, OpenRouterSettings, RetrySettings

SCHEMA = {"type": "object", "properties": {"ok": {"type": "boolean"}, "word": {"type": "string"}},
          "required": ["ok", "word"], "additionalProperties": False}


def smoke_request(directory):
    return GenerationRequest(
        instructions="You are a connectivity check. Reply with ok=true and word set to the single word 'ready'.",
        bundle={"check": "synthetic"}, schema=SCHEMA, schema_name="connectivity_check", correction=None, attempt=1,
        directory=Path(directory), max_response_bytes=4096, timeout_seconds=180, heartbeat=lambda: None)


class LiveProviderTests(unittest.TestCase):
    @unittest.skipUnless(os.environ.get("OPENROUTER_API_KEY") and os.environ.get("ADAPTATION_LIVE_OPENROUTER_MODEL"),
                         "set OPENROUTER_API_KEY and ADAPTATION_LIVE_OPENROUTER_MODEL")
    def test_openrouter(self):
        from adaptation_review.providers.openrouter import OpenRouterProvider
        settings = OpenRouterSettings.parse({"model": os.environ["ADAPTATION_LIVE_OPENROUTER_MODEL"], "max_tokens": 512})
        with tempfile.TemporaryDirectory() as directory:
            result = OpenRouterProvider(settings, RetrySettings()).generate(smoke_request(directory))
            jsonschema.validate(json.loads(result.text), SCHEMA)
            self.assertGreater(result.usage.get("input_tokens", 0), 0)

    @unittest.skipUnless(os.environ.get("ADAPTATION_LIVE_BEDROCK_MODEL_ID") and (os.environ.get("AWS_REGION") or os.environ.get("AWS_DEFAULT_REGION")),
                         "set ADAPTATION_LIVE_BEDROCK_MODEL_ID, AWS_REGION and AWS credentials")
    def test_bedrock(self):
        from adaptation_review.providers.bedrock import BedrockProvider
        settings = BedrockSettings.parse({
            "model_id": os.environ["ADAPTATION_LIVE_BEDROCK_MODEL_ID"], "max_tokens": 512,
            "structured_output": os.environ.get("ADAPTATION_LIVE_BEDROCK_STRUCTURED_OUTPUT", "tool")})
        with tempfile.TemporaryDirectory() as directory:
            result = BedrockProvider(settings, RetrySettings()).generate(smoke_request(directory))
            jsonschema.validate(json.loads(result.text), SCHEMA)
            self.assertGreater(result.usage.get("input_tokens", 0), 0)


if __name__ == "__main__":
    unittest.main()
