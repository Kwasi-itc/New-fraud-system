from __future__ import annotations

from dataclasses import dataclass, field, fields
from datetime import datetime, timedelta, timezone
import json
from pathlib import Path
from .scoring import DEFAULT_SCORING_POLICY, scoring_policy


@dataclass(frozen=True)
class Config:
    contract_command: list[str]
    codex_command: list[str]
    codex_home: str
    artifact_directory: str
    interval_minutes: int = 60
    ingestion_delay_minutes: int = 5
    overlap_hours: int = 2
    analysis_days: int = 7
    baseline_days: int = 28
    sample_limit: int = 120
    history_limit: int = 50
    metadata_limit: int = 2000
    # Rows of each rule_outcomes list (rules, anomaly_bands, scenarios) in the
    # evidence (adaptation_review/rule_outcomes.py); 1..2000.
    rule_outcome_limit: int = 200
    max_bundle_bytes: int = 524288
    max_response_bytes: int = 262144
    max_published_bytes: int = 1048576
    max_log_bytes: int = 4194304
    max_attempts: int = 3
    codex_timeout_seconds: int = 300
    sql_timeout_seconds: int = 30
    max_catchup_windows: int = 3
    evidence_fields: dict[str, list[str]] = field(default_factory=dict)
    scoring_policy: dict = field(default_factory=lambda: dict(DEFAULT_SCORING_POLICY))
    # Tenant setup assistant (docs/AI_ASSIST_TENANT_SETUP.md). The ingestion
    # definition-contract binary is required only to run setup requests.
    definition_contract_command: list[str] | None = None
    setup_sample_days: int = 7
    setup_sample_limit: int = 5000
    # Model provider, one per deployment (docs/AI_ASSIST_MODEL_PROVIDERS.md).
    # Absent means the original Codex CLI. codex_timeout_seconds is the
    # per-attempt model-call timeout for every provider. Settings objects are
    # parsed into frozen dataclasses by load(); secrets are never accepted here.
    provider: str = "codex_cli"
    bedrock: object = None
    openrouter: object = None
    replay: object = None
    retry: object = None

    @classmethod
    def load(cls, path: Path) -> Config:
        from .providers.settings import PROVIDERS, BedrockSettings, OpenRouterSettings, ReplaySettings, RetrySettings
        value = json.loads(path.read_text(encoding="utf-8"))
        unknown = set(value) - {f.name for f in fields(cls)}
        if unknown:
            raise ValueError(f"unknown configuration keys: {sorted(unknown)}")
        value["scoring_policy"] = scoring_policy(value.get("scoring_policy", {}))
        provider = value.setdefault("provider", "codex_cli")
        if provider not in PROVIDERS:
            raise ValueError(f"provider must be one of {PROVIDERS}")
        settings = {"bedrock": BedrockSettings, "openrouter": OpenRouterSettings, "replay": ReplaySettings}
        for name, kind in settings.items():
            if name == provider:
                value[name] = kind.parse(value.get(name))
            elif value.get(name) is not None:
                raise ValueError(f"{name} settings are present but provider is {provider}")
        value["retry"] = RetrySettings.parse(value.get("retry"))
        # Absent Codex settings are validated below: required only for codex_cli.
        value.setdefault("codex_command", None)
        value.setdefault("codex_home", None)
        result = cls(**value)
        commands = ("contract_command", "codex_command") if provider == "codex_cli" else ("contract_command",)
        if provider != "codex_cli" and result.codex_command is not None:
            commands += ("codex_command",)
        for name in commands:
            command = getattr(result, name)
            if not isinstance(command, list) or not command or not all(isinstance(x, str) and x for x in command):
                raise ValueError(f"{name} must be a nonempty argument list")
            if not Path(command[0]).is_absolute():
                raise ValueError(f"{name} executable must be an absolute path")
        for name in ("codex_home", "artifact_directory"):
            if name == "codex_home" and provider != "codex_cli" and result.codex_home is None:
                continue
            if not isinstance(getattr(result, name), str) or not Path(getattr(result, name)).is_absolute():
                raise ValueError(f"{name} must be an absolute path")
        positive = ("interval_minutes", "analysis_days", "baseline_days", "sample_limit", "history_limit", "metadata_limit", "rule_outcome_limit", "max_bundle_bytes", "max_response_bytes", "max_published_bytes", "max_log_bytes", "max_attempts", "codex_timeout_seconds", "sql_timeout_seconds", "max_catchup_windows")
        for name in positive:
            if type(getattr(result, name)) is not int or getattr(result, name) <= 0:
                raise ValueError(f"{name} must be a positive integer")
        if result.interval_minutes != 60:
            raise ValueError("this version requires 60-minute windows; cron controls invocation cadence")
        if type(result.ingestion_delay_minutes) is not int or type(result.overlap_hours) is not int or not 0 <= result.ingestion_delay_minutes <= 1440 or not 1 <= result.overlap_hours <= 168:
            raise ValueError("delay must be 0..1440 minutes and overlap 1..168 hours")
        if result.analysis_days + result.baseline_days > 90 or result.sample_limit > 1000 or result.metadata_limit > 10000 or result.history_limit > 200 or result.rule_outcome_limit > 2000:
            raise ValueError("configured history or evidence limits exceed supported bounds")
        if result.max_attempts > 5 or result.max_catchup_windows > 24 or result.codex_timeout_seconds > 1800:
            raise ValueError("attempt, catch-up or subprocess timeout limit exceeded")
        if not isinstance(result.evidence_fields, dict) or not all(isinstance(k, str) and isinstance(v, list) and all(isinstance(f, str) for f in v) for k, v in result.evidence_fields.items()):
            raise ValueError("evidence_fields must map object types to field-name lists")
        validate_setup_settings(result)
        return result


def validate_setup_settings(result) -> None:
    command = result.definition_contract_command
    if command is not None:
        if not isinstance(command, list) or not command or not all(isinstance(x, str) and x for x in command):
            raise ValueError("definition_contract_command must be a nonempty argument list")
        if not Path(command[0]).is_absolute():
            raise ValueError("definition_contract_command executable must be an absolute path")
    if type(result.setup_sample_days) is not int or not 1 <= result.setup_sample_days <= 35:
        raise ValueError("setup_sample_days must be 1..35")
    if type(result.setup_sample_limit) is not int or not 1 <= result.setup_sample_limit <= 20000:
        raise ValueError("setup_sample_limit must be 1..20000")


def cutoff(now: datetime, delay_minutes: int) -> datetime:
    if now.tzinfo is None:
        raise ValueError("time must include a timezone")
    return (now.astimezone(timezone.utc) - timedelta(minutes=delay_minutes)).replace(minute=0, second=0, microsecond=0)


def window(now: datetime, previous: datetime | None, delay_minutes: int) -> tuple[datetime, datetime] | None:
    end = cutoff(now, delay_minutes)
    if previous is not None and previous.tzinfo is None:
        raise ValueError("checkpoint time must include a timezone")
    start = previous.astimezone(timezone.utc) if previous is not None else end - timedelta(hours=1)
    if start.minute or start.second or start.microsecond:
        raise ValueError("checkpoint must be an exact UTC hour")
    if start >= end:
        return None
    return start, min(end, start + timedelta(hours=1))
