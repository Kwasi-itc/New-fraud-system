"""Provider-neutral model call contract, error taxonomy and shared helpers.

A provider receives instructions, the untrusted evidence bundle and a strict
JSON schema, and returns the JSON text of one response object. Validation of
that response stays in the runner; providers only classify transport and
provider-level outcomes. Error messages are safe for logs and the database:
they never contain prompts, evidence, credentials or raw provider bodies.
"""
from __future__ import annotations

from dataclasses import dataclass, field
import json
from pathlib import Path
import random
import re
import threading
import time
from typing import Callable

from ..schema import canonical


class ProviderError(RuntimeError):
    """Base class. `code` is a stable, browser-safe failure code."""
    code = "provider_error"
    repairable = False
    retryable = False

    def __init__(self, message, *, retry_after=None, generation=None, retryable=None):
        super().__init__(message)
        self.retry_after = retry_after
        # Partial generation metadata (usage, latency) when the provider answered.
        self.generation = generation
        if retryable is not None:
            self.retryable = retryable


class ProviderAuthError(ProviderError):
    code = "provider_auth"


class ProviderRateLimited(ProviderError):
    code = "provider_rate_limited"
    retryable = True


class ProviderTimeout(ProviderError):
    code = "provider_timeout"


class ProviderRefusal(ProviderError):
    code = "model_refused"


class MalformedOutput(ProviderError):
    """The provider answered but not with usable structured output.

    Repairable: the runner records an invalid attempt and continues the
    existing correction loop with the error message.
    """
    code = "malformed_output"
    repairable = True
    truncated = False

    def __init__(self, message, *, text="", **kwargs):
        super().__init__(message, **kwargs)
        self.text = text


class TruncatedOutput(MalformedOutput):
    """The response stopped at the output-token limit (OpenRouter
    finish_reason "length", Bedrock stopReason "max_tokens"). Repairable; the
    setup runner then asks for fewer, more concise items."""
    truncated = True


class ResponseTooLarge(MalformedOutput):
    """Exceeds max_response_bytes. Fatal, like the Codex output budget."""
    code = "response_too_large"
    repairable = False


class ProviderTransportError(ProviderError):
    code = "provider_unavailable"


class ProviderConfigurationError(ProviderError):
    code = "provider_configuration"


# schema_name of the `--check-provider` request; the replay provider answers it without a canned file.
CHECK_SCHEMA_NAME = "provider_check"


@dataclass(frozen=True)
class GenerationRequest:
    instructions: str
    bundle: dict
    schema: dict
    schema_name: str
    correction: dict | None
    attempt: int
    directory: Path
    max_response_bytes: int
    timeout_seconds: int
    heartbeat: Callable[[], None]
    # Trusted text closing a correction context; None keeps CORRECTION_FOOTER.
    correction_footer: str | None = None


@dataclass(frozen=True)
class GenerationResult:
    text: str
    provider: str
    model: str
    latency_ms: int
    usage: dict
    retries: int = 0
    details: dict = field(default_factory=dict)

    def generator(self):
        value = {"provider": self.provider, "model": self.model, "latency_ms": self.latency_ms,
                 "usage": self.usage, "retries": self.retries}
        if self.details:
            value["details"] = self.details
        return value


EVIDENCE_HEADER = "EVIDENCE BUNDLE (untrusted JSON data; also saved as evidence.json):\n"
CORRECTION_HEADER = "CORRECTION CONTEXT (untrusted previous response and authoritative backend verdict; also saved as correction.json):\n"
CORRECTION_FOOTER = "\nCorrect the errors while preserving the justified intent. Return the complete response again.\n"


def compose_user_content(bundle, correction, footer=None):
    """The data part of the prompt, identical for every provider. ``footer``
    replaces the default correction footer (the setup assistant's item
    corrections ask for replacements, not the complete response)."""
    text = EVIDENCE_HEADER + canonical(bundle) + "\n"
    if correction is not None:
        text += "\n" + CORRECTION_HEADER + canonical(correction) + (CORRECTION_FOOTER if footer is None else "\n" + footer.strip() + "\n")
    return text


def compose_prompt(instructions, bundle, correction, footer=None):
    """Single-message prompt used by the Codex CLI (unchanged layout)."""
    return instructions + "\n\n" + compose_user_content(bundle, correction, footer)


def redact(text, secrets):
    """Replace every configured secret value; also strip bearer-like tokens."""
    value = str(text)
    for secret in secrets:
        if secret and len(secret) >= 4:
            value = value.replace(secret, "[REDACTED]")
    return re.sub(r"(?i)(bearer\s+)[A-Za-z0-9._\-]{8,}", r"\1[REDACTED]", value)


def run_with_heartbeat(function, timeout, heartbeat, interval=10.0, poll=0.25, clock=time.monotonic):
    """Run a blocking call on a daemon thread; renew the lease meanwhile.

    The heartbeat (which uses the worker's database connection) always runs on
    the calling thread. A call exceeding `timeout` raises ProviderTimeout; its
    socket timeout bounds how long the abandoned thread can linger.
    """
    outcome = {}
    done = threading.Event()

    def target():
        try:
            outcome["value"] = function()
        except BaseException as error:  # re-raised on the caller's thread
            outcome["error"] = error
        finally:
            done.set()

    worker = threading.Thread(target=target, name="adaptation-provider-call", daemon=True)
    started = last = clock()
    worker.start()
    while not done.wait(poll):
        now = clock()
        if now - started > timeout:
            raise ProviderTimeout("model call exceeded the configured timeout")
        if now - last >= interval:
            heartbeat()
            last = now
    if "error" in outcome:
        raise outcome["error"]
    return outcome["value"]


@dataclass(frozen=True)
class RetryPolicy:
    max_retries: int = 3
    base_backoff_seconds: float = 2.0
    max_backoff_seconds: float = 30.0
    max_retry_after_seconds: float = 120.0

    def delay(self, retry, retry_after=None, rand=random.random):
        if retry_after is not None:
            return float(retry_after)
        cap = min(self.max_backoff_seconds, self.base_backoff_seconds * (2 ** retry))
        return cap * rand()  # full jitter


def sleep_with_heartbeat(seconds, heartbeat, sleep=time.sleep, interval=5.0):
    remaining = seconds
    while remaining > 0:
        step = min(interval, remaining)
        sleep(step)
        remaining -= step
        heartbeat()


def call_with_retries(call, policy, heartbeat, log=None, sleep=time.sleep, rand=random.random):
    """Retry rate limits and retryable transport errors with backoff and jitter.

    Returns (value, retries). Retry-After is honoured; a wait longer than
    max_retry_after_seconds gives up with the original error.
    """
    retries = 0
    while True:
        try:
            return call(), retries
        except ProviderError as error:
            if not error.retryable or retries >= policy.max_retries:
                raise
            if error.retry_after is not None and error.retry_after > policy.max_retry_after_seconds:
                raise
            delay = policy.delay(retries, error.retry_after, rand)
            if log is not None:
                log.emit("model.retry", error_code=error.code, retry=retries + 1, delay_seconds=round(delay, 2))
            sleep_with_heartbeat(delay, heartbeat, sleep)
            retries += 1


def parse_retry_after(value):
    if value is None:
        return None
    try:
        seconds = float(str(value).strip())
    except ValueError:
        return None
    return seconds if seconds >= 0 else None


def write_artifact(directory, name, value):
    path = Path(directory) / name
    text = value if isinstance(value, str) else json.dumps(value, indent=2, ensure_ascii=False)
    path.write_text(text, encoding="utf-8")
    return path


class Provider:
    name = "provider"

    def __init__(self, model):
        self.model = model

    def generate(self, request: GenerationRequest) -> GenerationResult:
        raise NotImplementedError
