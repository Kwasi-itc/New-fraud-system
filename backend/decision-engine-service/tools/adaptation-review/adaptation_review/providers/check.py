"""`--check-provider`: one minimal call that proves credentials and model access.

No tenant data and no database are involved. Output is safe JSON: status,
provider, model, latency and reported usage, or an error code and message.
"""
from __future__ import annotations

import json
from pathlib import Path
import sys
from uuid import uuid4

from . import GenerationRequest, ProviderError, build_provider
from .base import CHECK_SCHEMA_NAME

CHECK_SCHEMA = {"type": "object", "properties": {"ok": {"type": "boolean"}}, "required": ["ok"], "additionalProperties": False}
CHECK_INSTRUCTIONS = "This is a connectivity check. Return exactly the JSON object {\"ok\": true} and nothing else."


def check_provider(config_path, out=sys.stdout):
    from ..config import Config
    result = {"status": "failed"}
    try:
        config = Config.load(Path(config_path))
        provider = build_provider(config)
        result.update(provider=provider.name, model=provider.model)
        directory = Path(config.artifact_directory).resolve() / "provider-checks" / str(uuid4())
        directory.mkdir(parents=True, mode=0o700)
        result["artifacts"] = str(directory)
        request = GenerationRequest(instructions=CHECK_INSTRUCTIONS, bundle={"check": True}, schema=CHECK_SCHEMA,
                                    schema_name=CHECK_SCHEMA_NAME, correction=None, attempt=1, directory=directory,
                                    max_response_bytes=4096, timeout_seconds=min(config.codex_timeout_seconds, 180),
                                    heartbeat=lambda: None)
        generated = provider.generate(request)
        value = json.loads(generated.text)
        if value != {"ok": True}:
            result.update(error_code="malformed_output", message="the model answered but not with the expected check object")
        else:
            result.update(status="ok")
        result.update(latency_ms=generated.latency_ms, usage=generated.usage, retries=generated.retries)
    except ProviderError as error:
        result.update(error_code=error.code, message=str(error))
    except (ValueError, OSError) as error:
        result.update(error_code="configuration", message=str(error)[:500])
    print(json.dumps(result), file=out)
    return 0 if result["status"] == "ok" else 1
