"""Strict parsing of per-provider settings from the worker JSON config.

Secrets are never accepted here: the config file may be committed or copied.
Keys come from the environment or from a protected key file.
"""
from __future__ import annotations

from dataclasses import dataclass, field, fields
import os
from pathlib import Path
import re
import stat

PROVIDERS = ("codex_cli", "bedrock", "openrouter", "replay")
_SECRET_KEY = re.compile(r"(api_?key|secret|token|password|credential|access_key)", re.I)
_ALLOWED_SECRET_LIKE = {"api_key_env", "api_key_file", "max_tokens"}
_ENV_NAME = re.compile(r"^[A-Z_][A-Z0-9_]{0,127}$")


def _check(name, value, allowed):
    if value is None:
        return {}
    if not isinstance(value, dict):
        raise ValueError(f"{name} settings must be an object")
    for key in value:
        if _SECRET_KEY.search(key) and key not in _ALLOWED_SECRET_LIKE:
            raise ValueError(f"{name}.{key}: secrets are not accepted in the config file; use the environment or api_key_file")
    unknown = set(value) - set(allowed)
    if unknown:
        raise ValueError(f"unknown {name} settings: {sorted(unknown)}")
    return value


def _positive_int(name, value, maximum):
    if type(value) is not int or not 0 < value <= maximum:
        raise ValueError(f"{name} must be an integer between 1 and {maximum}")
    return value


def _optional_number(name, value, low, high):
    if value is None:
        return None
    if type(value) not in (int, float) or not low <= value <= high:
        raise ValueError(f"{name} must be a number between {low} and {high}")
    return float(value)


def _string_list(name, value):
    if value is None:
        return None
    if not isinstance(value, list) or not all(isinstance(item, str) and item for item in value) or len(value) > 32:
        raise ValueError(f"{name} must be a list of provider slugs")
    return list(value)


@dataclass(frozen=True)
class RetrySettings:
    max_retries: int = 3
    base_backoff_seconds: float = 2.0
    max_backoff_seconds: float = 30.0
    max_retry_after_seconds: float = 120.0

    @classmethod
    def parse(cls, value):
        value = _check("retry", value, [f.name for f in fields(cls)])
        result = cls(**value)
        if type(result.max_retries) is not int or not 0 <= result.max_retries <= 6:
            raise ValueError("retry.max_retries must be an integer between 0 and 6")
        for name, high in (("base_backoff_seconds", 60), ("max_backoff_seconds", 300), ("max_retry_after_seconds", 600)):
            _optional_number("retry." + name, getattr(result, name), 0, high)
        if result.base_backoff_seconds > result.max_backoff_seconds:
            raise ValueError("retry.base_backoff_seconds must not exceed max_backoff_seconds")
        return result


BEDROCK_MODES = ("tool", "tool_strict", "json_schema")


@dataclass(frozen=True)
class BedrockSettings:
    model_id: str
    region: str | None = None
    role_arn: str | None = None
    role_session_name: str = "adaptation-review"
    role_duration_seconds: int = 3600
    max_tokens: int = 16000
    temperature: float | None = None
    connect_timeout_seconds: int = 10
    structured_output: str = "tool"

    @classmethod
    def parse(cls, value):
        value = _check("bedrock", value, [f.name for f in fields(cls)])
        if not isinstance(value.get("model_id"), str) or not value["model_id"].strip():
            raise ValueError("bedrock.model_id is required (a model id, inference profile id or ARN); there is no default model")
        result = cls(**value)
        if result.region is not None and not re.fullmatch(r"[a-z]{2}(-[a-z]+)+-\d", result.region):
            raise ValueError("bedrock.region must be an AWS region code such as us-east-1")
        if result.role_arn is not None and not re.fullmatch(r"arn:aws[a-z-]*:iam::\d{12}:role/[\w+=,.@/-]+", result.role_arn):
            raise ValueError("bedrock.role_arn must be an IAM role ARN")
        if not re.fullmatch(r"[\w+=,.@-]{2,64}", result.role_session_name):
            raise ValueError("bedrock.role_session_name must be 2-64 characters of [A-Za-z0-9_+=,.@-]")
        if type(result.role_duration_seconds) is not int or not 900 <= result.role_duration_seconds <= 43200:
            raise ValueError("bedrock.role_duration_seconds must be 900..43200")
        _positive_int("bedrock.max_tokens", result.max_tokens, 200000)
        _optional_number("bedrock.temperature", result.temperature, 0, 1)
        _positive_int("bedrock.connect_timeout_seconds", result.connect_timeout_seconds, 120)
        if result.structured_output not in BEDROCK_MODES:
            raise ValueError(f"bedrock.structured_output must be one of {BEDROCK_MODES}")
        return result


ROUTING_KEYS = ("order", "only", "ignore", "allow_fallbacks", "require_parameters", "data_collection", "zdr", "sort")
OPENROUTER_MODES = ("json_schema", "none")


@dataclass(frozen=True)
class OpenRouterSettings:
    model: str
    base_url: str = "https://openrouter.ai/api/v1"
    api_key_env: str = "OPENROUTER_API_KEY"
    api_key_file: str | None = None
    # Reasoning models count hidden reasoning against max_tokens: a live tenant
    # setup attempt used ~14k completion tokens, ~8k of them reasoning, and one
    # attempt was cut off at 16000 (docs/AI_ASSIST_MODEL_PROVIDERS.md).
    max_tokens: int | None = 32000
    temperature: float | None = None
    structured_output: str = "json_schema"
    # Defaults protect tenant evidence: only providers that do not collect data,
    # and only endpoints that honour every requested parameter (response_format).
    provider_routing: dict = field(default_factory=lambda: {"data_collection": "deny", "require_parameters": True})
    app_title: str | None = "fraud-adaptation-review"
    app_referer: str | None = None
    connect_timeout_seconds: int = 10

    @classmethod
    def parse(cls, value):
        value = _check("openrouter", value, [f.name for f in fields(cls)])
        if not isinstance(value.get("model"), str) or not value["model"].strip():
            raise ValueError("openrouter.model is required (for example a provider/model slug); there is no default model")
        result = cls(**value)
        if not re.fullmatch(r"https://[^\s]+", result.base_url):
            raise ValueError("openrouter.base_url must be an https URL")
        if not _ENV_NAME.fullmatch(result.api_key_env):
            raise ValueError("openrouter.api_key_env must be an environment variable name")
        if result.api_key_file is not None and not Path(result.api_key_file).is_absolute():
            raise ValueError("openrouter.api_key_file must be an absolute path")
        if result.max_tokens is not None:
            _positive_int("openrouter.max_tokens", result.max_tokens, 200000)
        _optional_number("openrouter.temperature", result.temperature, 0, 2)
        if result.structured_output not in OPENROUTER_MODES:
            raise ValueError(f"openrouter.structured_output must be one of {OPENROUTER_MODES}")
        routing = result.provider_routing
        if not isinstance(routing, dict) or set(routing) - set(ROUTING_KEYS):
            raise ValueError(f"openrouter.provider_routing accepts only {ROUTING_KEYS}")
        for key in ("order", "only", "ignore"):
            _string_list("openrouter.provider_routing." + key, routing.get(key))
        for key in ("allow_fallbacks", "require_parameters", "zdr"):
            if key in routing and type(routing[key]) is not bool:
                raise ValueError(f"openrouter.provider_routing.{key} must be a boolean")
        if "data_collection" in routing and routing["data_collection"] not in ("allow", "deny"):
            raise ValueError("openrouter.provider_routing.data_collection must be allow or deny")
        if "sort" in routing and routing["sort"] not in ("price", "throughput", "latency"):
            raise ValueError("openrouter.provider_routing.sort must be price, throughput or latency")
        for name in ("app_title", "app_referer"):
            text = getattr(result, name)
            if text is not None and (not isinstance(text, str) or len(text) > 200 or not text.isprintable()):
                raise ValueError(f"openrouter.{name} must be printable text up to 200 characters")
        _positive_int("openrouter.connect_timeout_seconds", result.connect_timeout_seconds, 120)
        return result


@dataclass(frozen=True)
class ReplaySettings:
    """Test/demo only: returns canned responses in attempt order.

    ``responses_by_schema`` maps a request's schema name (for example
    adaptation_review_v5, adaptation_review_correction_v5, tenant_setup_v2,
    tenant_setup_correction_v2) to its own file list; ``responses`` is the
    fallback for schema names without an entry. At least one is required."""
    responses: tuple
    model: str = "replay"
    responses_by_schema: tuple = ()

    @staticmethod
    def _paths(name, value):
        if not isinstance(value, list) or not value or not all(isinstance(p, str) and Path(p).is_absolute() for p in value):
            raise ValueError(f"{name} must be a nonempty list of absolute file paths")
        return tuple(value)

    @classmethod
    def parse(cls, value):
        value = _check("replay", value, ["responses", "responses_by_schema", "model"])
        by_schema = value.get("responses_by_schema")
        if by_schema is not None:
            if not isinstance(by_schema, dict) or not by_schema or not all(
                    isinstance(k, str) and re.fullmatch(r"[A-Za-z0-9_.-]{1,64}", k) for k in by_schema):
                raise ValueError("replay.responses_by_schema must map schema names to file lists")
            by_schema = tuple((name, cls._paths(f"replay.responses_by_schema.{name}", paths)) for name, paths in sorted(by_schema.items()))
        responses = value.get("responses")
        if responses is None and not by_schema:
            raise ValueError("replay.responses must be a nonempty list of absolute file paths")
        responses = cls._paths("replay.responses", responses) if responses is not None else ()
        model = value.get("model", "replay")
        if not isinstance(model, str) or not model.strip():
            raise ValueError("replay.model must be a nonempty string")
        return cls(responses, model, by_schema or ())

    def files_for(self, schema_name):
        """The file list a request with this schema name reads from (may be empty)."""
        return dict(self.responses_by_schema).get(schema_name, self.responses)

    def all_files(self):
        return tuple(dict.fromkeys([*self.responses, *(p for _, paths in self.responses_by_schema for p in paths)]))


def read_secret_file(path):
    """Read a key file only when it is private to the worker account."""
    target = Path(path)
    try:
        info = target.lstat()
    except OSError as error:
        raise ValueError("API key file is not readable") from error
    if not stat.S_ISREG(info.st_mode):
        raise ValueError("API key file must be a regular file (not a link or directory)")
    if os.name != "nt":
        if info.st_mode & (stat.S_IRWXG | stat.S_IRWXO):
            raise ValueError("API key file must not be accessible by group or others (use chmod 600)")
        if info.st_uid != os.getuid():
            raise ValueError("API key file must be owned by the worker account")
    value = target.read_text(encoding="utf-8").strip()
    if not value or "\n" in value:
        raise ValueError("API key file must contain exactly one key")
    return value
