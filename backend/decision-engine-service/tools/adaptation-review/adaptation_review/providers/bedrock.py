"""Amazon Bedrock Converse API (boto3 `bedrock-runtime`).

Credentials come from the standard AWS chain (environment, shared profile,
container/instance role), optionally followed by sts:AssumeRole. Structured
output modes (bedrock.structured_output):

- `tool` (default): one tool whose input schema is the response schema, forced
  with toolChoice {tool: {name}}; the tool input is the response. Works with
  schemas outside Bedrock's strict JSON-schema subset; not grammar-enforced.
- `tool_strict`: the same tool with `strict: true` (grammar-constrained).
- `json_schema`: outputConfig.textFormat json_schema (grammar-constrained).
The strict modes send a copy of the schema without keywords Bedrock does not
support (numeric/length bounds, minItems > 1); the runner still validates the
full schema, so the correction loop enforces them.
"""
from __future__ import annotations

import copy
from datetime import datetime, timedelta, timezone
import json
import time

from .base import (GenerationResult, MalformedOutput, TruncatedOutput, Provider, ProviderAuthError, ProviderConfigurationError,
                   ProviderRateLimited, ProviderRefusal, ProviderTimeout, ProviderTransportError, ResponseTooLarge,
                   RetryPolicy, call_with_retries, compose_user_content, redact, run_with_heartbeat, write_artifact)

AUTH_CODES = {"AccessDeniedException", "UnrecognizedClientException", "InvalidSignatureException",
              "ExpiredTokenException", "ExpiredToken", "IncompleteSignature", "MissingAuthenticationToken"}
RATE_CODES = {"ThrottlingException", "ModelNotReadyException", "TooManyRequestsException", "ServiceQuotaExceededException"}
RETRY_CODES = {"InternalServerException", "ServiceUnavailableException", "ModelErrorException", "InternalFailure"}
UNSUPPORTED_STRICT = ("minimum", "maximum", "exclusiveMinimum", "exclusiveMaximum", "multipleOf", "minLength", "maxLength")


def strict_schema(schema):
    """Copy of `schema` limited to the subset Bedrock structured outputs accept."""
    value = copy.deepcopy(schema)

    def walk(node):
        if isinstance(node, dict):
            for key in UNSUPPORTED_STRICT:
                node.pop(key, None)
            if isinstance(node.get("minItems"), int) and node["minItems"] > 1:
                node["minItems"] = 1
            node.pop("maxItems", None)
            for child in node.values():
                walk(child)
        elif isinstance(node, list):
            for child in node:
                walk(child)
    walk(value)
    return value


def load_boto3():
    try:
        import boto3
        import botocore.config
        import botocore.exceptions
    except ImportError:
        raise ProviderConfigurationError(
            "provider bedrock requires boto3; install requirements-bedrock.txt (or build the image with bedrock extras)") from None
    return boto3, botocore


class BedrockProvider(Provider):
    name = "bedrock"

    def __init__(self, settings, retry, log=None, client_factory=None, sleep=time.sleep):
        super().__init__(settings.model_id)
        self.settings, self.policy, self.log, self.sleep = settings, RetryPolicy(**vars(retry)), log, sleep
        self.client_factory = client_factory
        if client_factory is None:
            self.boto3, self.botocore = load_boto3()
        self._client, self._expires = None, None

    def client(self, read_timeout):
        now = datetime.now(timezone.utc)
        if self._client is not None and (self._expires is None or now < self._expires):
            return self._client
        if self.client_factory is not None:
            self._client = self.client_factory(read_timeout)
            return self._client
        boto3, botocore = self.boto3, self.botocore
        try:
            session = boto3.session.Session(region_name=self.settings.region)
            if self.settings.role_arn:
                sts = session.client("sts")
                assumed = sts.assume_role(RoleArn=self.settings.role_arn, RoleSessionName=self.settings.role_session_name,
                                          DurationSeconds=self.settings.role_duration_seconds)["Credentials"]
                session = boto3.session.Session(aws_access_key_id=assumed["AccessKeyId"], aws_secret_access_key=assumed["SecretAccessKey"],
                                                aws_session_token=assumed["SessionToken"], region_name=self.settings.region)
                self._expires = assumed["Expiration"] - timedelta(minutes=5)
            if not session.region_name:
                raise ProviderConfigurationError("no AWS region: set bedrock.region or AWS_REGION")
            config = botocore.config.Config(connect_timeout=self.settings.connect_timeout_seconds, read_timeout=read_timeout,
                                            retries={"total_max_attempts": 1, "mode": "standard"})
            self._client = session.client("bedrock-runtime", config=config)
        except ProviderConfigurationError:
            raise
        except Exception as error:
            raise self.classify(error) from None
        return self._client

    def body(self, request):
        settings = self.settings
        body = {"modelId": settings.model_id, "system": [{"text": request.instructions}],
                "messages": [{"role": "user", "content": [{"text": compose_user_content(request.bundle, request.correction, request.correction_footer)}]}],
                "inferenceConfig": {"maxTokens": settings.max_tokens}}
        if settings.temperature is not None:
            body["inferenceConfig"]["temperature"] = settings.temperature
        name = request.schema_name
        if settings.structured_output == "json_schema":
            body["outputConfig"] = {"textFormat": {"type": "json_schema", "structure": {"jsonSchema": {
                "schema": json.dumps(strict_schema(request.schema)), "name": name,
                "description": "Complete response object for this task"}}}}
        else:
            spec = {"name": name, "description": "Return the complete response object for this task as the tool input.",
                    "inputSchema": {"json": request.schema}}
            if settings.structured_output == "tool_strict":
                spec["strict"] = True
                spec["inputSchema"] = {"json": strict_schema(request.schema)}
            body["toolConfig"] = {"tools": [{"toolSpec": spec}], "toolChoice": {"tool": {"name": name}}}
        return body

    def classify(self, error):
        name = type(error).__name__
        code = ""
        response = getattr(error, "response", None)
        if isinstance(response, dict):
            code = str(response.get("Error", {}).get("Code", ""))
        label = code or name
        if code in AUTH_CODES or name in ("NoCredentialsError", "PartialCredentialsError", "CredentialRetrievalError"):
            return ProviderAuthError(f"Bedrock authentication or authorization failed ({label})")
        if code in RATE_CODES:
            return ProviderRateLimited(f"Bedrock throttled the request ({label})")
        if code == "ModelTimeoutException" or name in ("ReadTimeoutError", "ConnectTimeoutError"):
            return ProviderTimeout(f"Bedrock request timed out ({label})")
        if code in RETRY_CODES or name in ("EndpointConnectionError", "ConnectionClosedError"):
            return ProviderTransportError(f"Bedrock is unavailable ({label})", retryable=True)
        if code in ("ValidationException", "ResourceNotFoundException"):
            return ProviderConfigurationError(f"Bedrock rejected the request ({label}); check the model id, region access and structured-output mode")
        return ProviderTransportError(f"Bedrock call failed ({label})")

    def generate(self, request):
        body = self.body(request)
        write_artifact(request.directory, "request.json", body)
        started = time.monotonic()

        def attempt():
            client = self.client(request.timeout_seconds)

            def call():
                try:
                    return client.converse(**body)
                except Exception as error:
                    raise self.classify(error) from None
            response = run_with_heartbeat(call, request.timeout_seconds + self.settings.connect_timeout_seconds, request.heartbeat)
            return self._parse(response, request)

        (text, usage, details), retries = call_with_retries(attempt, self.policy, request.heartbeat, self.log, self.sleep)
        return GenerationResult(text=text, provider=self.name, model=self.model, latency_ms=round((time.monotonic() - started) * 1000),
                                usage=usage, retries=retries, details=details)

    def _parse(self, response, request):
        response = dict(response or {})
        response.pop("ResponseMetadata", None)
        envelope = json.dumps(response, default=str, ensure_ascii=False)
        write_artifact(request.directory, "provider-response.json", redact(envelope, []))
        usage = self._usage(response.get("usage"))
        details = {"stop_reason": response.get("stopReason")}
        if isinstance(response.get("metrics"), dict) and type(response["metrics"].get("latencyMs")) is int:
            details["provider_latency_ms"] = response["metrics"]["latencyMs"]
        generation = {"provider": self.name, "model": self.model, "usage": usage, "details": details}
        stop = response.get("stopReason")
        if stop in ("guardrail_intervened", "content_filtered"):
            raise ProviderRefusal(f"Bedrock stopped the response ({stop})", generation=generation)
        if stop == "model_context_window_exceeded":
            raise ProviderConfigurationError("the request exceeds the model context window; reduce max_bundle_bytes", generation=generation)
        content = (((response.get("output") or {}).get("message") or {}).get("content")) or []
        text = None
        if self.settings.structured_output == "json_schema":
            parts = [block["text"] for block in content if isinstance(block, dict) and isinstance(block.get("text"), str)]
            text = "".join(parts).strip() or None
        else:
            for block in content:
                use = block.get("toolUse") if isinstance(block, dict) else None
                if isinstance(use, dict) and use.get("name") == request.schema_name:
                    payload = use.get("input")
                    text = json.dumps(payload, ensure_ascii=False) if isinstance(payload, dict) else payload if isinstance(payload, str) else None
                    break
        if text is not None and len(text.encode("utf-8")) > request.max_response_bytes:
            raise ResponseTooLarge("model response exceeds max_response_bytes", generation=generation)
        if stop == "max_tokens":
            raise TruncatedOutput("the response was truncated at maxTokens; return a complete but more concise response",
                                  text=text or "", generation=generation)
        if stop in ("malformed_model_output", "malformed_tool_use"):
            raise MalformedOutput(f"the model produced malformed structured output ({stop})", text=text or "", generation=generation)
        if not text:
            raise MalformedOutput("the model returned no structured response", generation=generation)
        return text, usage, details

    @staticmethod
    def _usage(usage):
        if not isinstance(usage, dict):
            return {}
        mapping = (("inputTokens", "input_tokens"), ("outputTokens", "output_tokens"), ("totalTokens", "total_tokens"),
                   ("cacheReadInputTokens", "cached_input_tokens"), ("cacheWriteInputTokens", "cache_write_input_tokens"))
        return {target: usage[source] for source, target in mapping if type(usage.get(source)) is int}
