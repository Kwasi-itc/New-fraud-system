"""OpenRouter chat completions (OpenAI-compatible HTTPS API).

Request: system = instructions, user = evidence bundle (+ correction).
Structured output: `response_format` {type: json_schema, json_schema: {name,
strict: true, schema}} with provider routing `require_parameters: true` by
default, so only endpoints that support the parameter are used. Output is still
validated strictly by the runner; violations enter the correction loop.
See docs/AI_ASSIST_MODEL_PROVIDERS.md for the documentation used.
"""
from __future__ import annotations

import json
import os
import socket
import time
import urllib.error
import urllib.request

from .base import (GenerationResult, MalformedOutput, TruncatedOutput, Provider, ProviderAuthError, ProviderConfigurationError,
                   ProviderRateLimited, ProviderRefusal, ProviderTimeout, ProviderTransportError, ResponseTooLarge,
                   RetryPolicy, call_with_retries, compose_user_content, parse_retry_after, redact,
                   run_with_heartbeat, write_artifact)
from .settings import read_secret_file

# JSON escaping can expand content; bound the envelope separately from content.
ENVELOPE_FACTOR, ENVELOPE_OVERHEAD = 4, 65536


class OpenRouterProvider(Provider):
    name = "openrouter"

    def __init__(self, settings, retry, log=None, opener=None, sleep=time.sleep):
        super().__init__(settings.model)
        self.settings, self.policy, self.log = settings, RetryPolicy(**vars(retry)), log
        self.opener = opener or urllib.request.urlopen
        self.sleep = sleep
        self._key = None

    def api_key(self):
        if self._key is None:
            if self.settings.api_key_file:
                try:
                    self._key = read_secret_file(self.settings.api_key_file)
                except ValueError as error:
                    raise ProviderConfigurationError(str(error)) from None
            else:
                self._key = os.environ.get(self.settings.api_key_env, "").strip()
            if not self._key:
                raise ProviderConfigurationError(
                    f"OpenRouter API key missing: set {self.settings.api_key_env} or openrouter.api_key_file")
        return self._key

    def _secrets(self):
        return [self._key] if self._key else []

    def body(self, request):
        settings = self.settings
        body = {"model": settings.model, "messages": [
            {"role": "system", "content": request.instructions},
            {"role": "user", "content": compose_user_content(request.bundle, request.correction, request.correction_footer)}]}
        if settings.structured_output == "json_schema":
            body["response_format"] = {"type": "json_schema", "json_schema": {
                "name": request.schema_name, "strict": True, "schema": request.schema}}
        if settings.max_tokens is not None:
            body["max_tokens"] = settings.max_tokens
        if settings.temperature is not None:
            body["temperature"] = settings.temperature
        if settings.provider_routing:
            body["provider"] = dict(settings.provider_routing)
        return body

    def headers(self):
        headers = {"Authorization": "Bearer " + self.api_key(), "Content-Type": "application/json", "Accept": "application/json"}
        if self.settings.app_title:
            headers["X-OpenRouter-Title"] = self.settings.app_title
        if self.settings.app_referer:
            headers["HTTP-Referer"] = self.settings.app_referer
        return headers

    def _post(self, payload, timeout, envelope_limit, directory):
        http = urllib.request.Request(self.settings.base_url.rstrip("/") + "/chat/completions", data=payload,
                                      headers=self.headers(), method="POST")
        try:
            with self.opener(http, timeout=timeout) as response:
                raw = response.read(envelope_limit + 1)
                status = getattr(response, "status", 200)
        except urllib.error.HTTPError as error:
            try:
                raw = error.read(65536) if error.fp is not None else b""
            finally:
                error.close()
            self._raise_http(error.code, raw, error.headers.get("Retry-After") if error.headers else None, directory)
        except (socket.timeout, TimeoutError) as error:
            raise ProviderTimeout("OpenRouter request timed out") from None
        except urllib.error.URLError as error:
            if isinstance(getattr(error, "reason", None), (socket.timeout, TimeoutError)):
                raise ProviderTimeout("OpenRouter request timed out") from None
            raise ProviderTransportError("OpenRouter connection failed: " + type(getattr(error, "reason", error)).__name__,
                                         retryable=True) from None
        except (ConnectionError, OSError) as error:
            raise ProviderTransportError("OpenRouter connection failed: " + type(error).__name__, retryable=True) from None
        if len(raw) > envelope_limit:
            raise ResponseTooLarge("OpenRouter response exceeds the response budget")
        return status, raw

    def _raise_http(self, status, raw, retry_after, directory):
        detail = self._error_detail(raw)
        write_artifact(directory, "provider-error.json", redact(json.dumps({"status": status, **detail}), self._secrets()))
        kind = detail.get("error_type") or ""
        message = f"OpenRouter HTTP {status}" + (f" ({kind})" if kind else "")
        retry_after = parse_retry_after(retry_after)
        if status == 401:
            raise ProviderAuthError(message + ": API key rejected")
        if status == 402:
            raise ProviderAuthError(message + ": insufficient credits or budget", retry_after=retry_after)
        if status == 403:
            if kind in ("refusal", "content_policy_violation") or "moderation" in kind:
                raise ProviderRefusal(message + ": request declined by a content policy")
            raise ProviderAuthError(message + ": forbidden")
        if status == 408:
            raise ProviderTimeout(message)
        if status == 429:
            raise ProviderRateLimited(message, retry_after=retry_after)
        if status in (500, 502, 503, 504):
            raise ProviderTransportError(message, retry_after=retry_after, retryable=True)
        raise ProviderConfigurationError(message + ": request rejected; check the model id, structured-output support and routing settings")

    @staticmethod
    def _error_detail(raw):
        """Only codes and types; messages/metadata may quote the tenant's input."""
        try:
            value = json.loads(raw or b"{}")
        except ValueError:
            return {}
        error = value.get("error") if isinstance(value, dict) else None
        if not isinstance(error, dict):
            return {}
        metadata = error.get("metadata") if isinstance(error.get("metadata"), dict) else {}
        kind = metadata.get("error_type") or error.get("error_type")
        return {"code": error.get("code") if isinstance(error.get("code"), (int, str)) else None,
                "error_type": kind if isinstance(kind, str) and len(kind) <= 64 else None}

    def generate(self, request):
        body = self.body(request)
        write_artifact(request.directory, "request.json", body)  # no headers, so no key
        payload = json.dumps(body, ensure_ascii=False).encode("utf-8")
        envelope_limit = request.max_response_bytes * ENVELOPE_FACTOR + ENVELOPE_OVERHEAD
        self.api_key()
        started = time.monotonic()

        def attempt():
            status, raw = run_with_heartbeat(
                lambda: self._post(payload, request.timeout_seconds, envelope_limit, request.directory),
                request.timeout_seconds + self.settings.connect_timeout_seconds, request.heartbeat)
            return self._parse(raw, request)

        (text, usage, details), retries = call_with_retries(attempt, self.policy, request.heartbeat, self.log, self.sleep)
        latency = round((time.monotonic() - started) * 1000)
        return GenerationResult(text=text, provider=self.name, model=self.model, latency_ms=latency, usage=usage,
                                retries=retries, details=details)

    def _parse(self, raw, request):
        try:
            value = json.loads(raw)
        except ValueError:
            raise ProviderTransportError("OpenRouter returned a non-JSON envelope", retryable=True) from None
        write_artifact(request.directory, "provider-response.json", redact(raw.decode("utf-8", "replace"), self._secrets()))
        if not isinstance(value, dict):
            raise ProviderTransportError("OpenRouter returned an unexpected envelope", retryable=True)
        usage = self._usage(value.get("usage"))
        details = {key: value[key] for key in ("id", "model", "provider") if isinstance(value.get(key), str)}
        generation = {"provider": self.name, "model": self.model, "usage": usage, "details": details}
        if isinstance(value.get("error"), dict):
            raise self._body_error(value["error"], generation)
        choices = value.get("choices")
        if not isinstance(choices, list) or not choices or not isinstance(choices[0], dict):
            raise MalformedOutput("OpenRouter response has no choices", generation=generation)
        choice = choices[0]
        if isinstance(choice.get("error"), dict):
            raise self._body_error(choice["error"], generation)
        message = choice.get("message") if isinstance(choice.get("message"), dict) else {}
        finish = choice.get("finish_reason")
        if finish == "content_filter" or message.get("refusal"):
            raise ProviderRefusal("the model declined to answer (content filter or refusal)", generation=generation)
        content = message.get("content")
        if isinstance(content, list):
            content = "".join(part.get("text", "") for part in content if isinstance(part, dict))
        if not isinstance(content, str) or not content.strip():
            raise MalformedOutput("the model returned no content", generation=generation)
        if len(content.encode("utf-8")) > request.max_response_bytes:
            raise ResponseTooLarge("model response exceeds max_response_bytes", generation=generation)
        if finish == "length":
            raise TruncatedOutput("the response was truncated at max_tokens; return a complete but more concise response",
                                  text=content, generation=generation)
        return content.strip(), usage, details

    def _body_error(self, error, generation):
        code = error.get("code")
        detail = self._error_detail(json.dumps({"error": error}).encode())
        kind = detail.get("error_type") or ""
        if code in (429, "429") or "rate" in kind:
            return ProviderRateLimited("OpenRouter rate limited", generation=generation)
        if kind in ("refusal", "content_policy_violation"):
            return ProviderRefusal("request declined by a content policy", generation=generation)
        return ProviderTransportError(f"OpenRouter provider error {code if isinstance(code, int) else ''}".strip(),
                                      generation=generation, retryable=True)

    @staticmethod
    def _usage(usage):
        if not isinstance(usage, dict):
            return {}
        result = {}
        for source, target in (("prompt_tokens", "input_tokens"), ("completion_tokens", "output_tokens"), ("total_tokens", "total_tokens")):
            if type(usage.get(source)) is int:
                result[target] = usage[source]
        prompt = usage.get("prompt_tokens_details") if isinstance(usage.get("prompt_tokens_details"), dict) else {}
        if type(prompt.get("cached_tokens")) is int:
            result["cached_input_tokens"] = prompt["cached_tokens"]
        completion = usage.get("completion_tokens_details") if isinstance(usage.get("completion_tokens_details"), dict) else {}
        if type(completion.get("reasoning_tokens")) is int:
            result["reasoning_output_tokens"] = completion["reasoning_tokens"]
        if type(usage.get("cost")) in (int, float):
            result["cost_usd"] = usage["cost"]
        return result
