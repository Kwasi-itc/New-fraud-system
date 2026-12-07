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
    max_bundle_bytes: int = 524288
    max_response_bytes: int = 262144
    max_published_bytes: int = 1048576
    max_log_bytes: int = 4194304
    max_prompt_bytes: int = 1572864
    max_attempts: int = 3
    codex_timeout_seconds: int = 300
    codex_total_timeout_seconds: int = 900
    sql_timeout_seconds: int = 30
    max_catchup_windows: int = 3
    evidence_fields: dict[str, list[str]] = field(default_factory=dict)
    scoring_policy: dict = field(default_factory=lambda: dict(DEFAULT_SCORING_POLICY))

    @classmethod
    def load(cls, path: Path) -> Config:
        value = json.loads(path.read_text(encoding="utf-8"))
        unknown = set(value) - {f.name for f in fields(cls)}
        if unknown:
            raise ValueError(f"unknown configuration keys: {sorted(unknown)}")
        value["scoring_policy"] = scoring_policy(value.get("scoring_policy", {}))
        result = cls(**value)
        for name in ("contract_command", "codex_command"):
            command = getattr(result, name)
            if not isinstance(command, list) or not command or not all(isinstance(x, str) and x for x in command):
                raise ValueError(f"{name} must be a nonempty argument list")
            if not Path(command[0]).is_absolute():
                raise ValueError(f"{name} executable must be an absolute path")
        for name in ("codex_home", "artifact_directory"):
            if not isinstance(getattr(result, name), str) or not Path(getattr(result, name)).is_absolute():
                raise ValueError(f"{name} must be an absolute path")
        positive = ("interval_minutes", "analysis_days", "baseline_days", "sample_limit", "history_limit", "metadata_limit", "max_bundle_bytes", "max_response_bytes", "max_published_bytes", "max_log_bytes", "max_prompt_bytes", "max_attempts", "codex_timeout_seconds", "codex_total_timeout_seconds", "sql_timeout_seconds", "max_catchup_windows")
        for name in positive:
            if type(getattr(result, name)) is not int or getattr(result, name) <= 0:
                raise ValueError(f"{name} must be a positive integer")
        if result.interval_minutes != 60:
            raise ValueError("this version requires 60-minute windows; cron controls invocation cadence")
        if type(result.ingestion_delay_minutes) is not int or type(result.overlap_hours) is not int or not 0 <= result.ingestion_delay_minutes <= 1440 or not 1 <= result.overlap_hours <= 168:
            raise ValueError("delay must be 0..1440 minutes and overlap 1..168 hours")
        if result.analysis_days + result.baseline_days > 90 or result.sample_limit > 1000 or result.metadata_limit > 10000 or result.history_limit > 200:
            raise ValueError("configured history or evidence limits exceed supported bounds")
        if result.max_attempts > 5 or result.max_catchup_windows > 24 or result.codex_timeout_seconds > 1800 or result.codex_total_timeout_seconds > 9000:
            raise ValueError("attempt, catch-up or subprocess timeout limit exceeded")
        if not isinstance(result.evidence_fields, dict) or not all(isinstance(k, str) and isinstance(v, list) and all(isinstance(f, str) for f in v) for k, v in result.evidence_fields.items()):
            raise ValueError("evidence_fields must map object types to field-name lists")
        return result


def cutoff(now: datetime, delay_minutes: int) -> datetime:
    if now.tzinfo is None:
        raise ValueError("time must include a timezone")
    return (now.astimezone(timezone.utc) - timedelta(minutes=delay_minutes)).replace(minute=0, second=0, microsecond=0)


def manual_cutoff(now: datetime, delay_minutes: int) -> datetime:
    if now.tzinfo is None:
        raise ValueError("time must include a timezone")
    return (now.astimezone(timezone.utc) - timedelta(minutes=delay_minutes)).replace(second=0, microsecond=0)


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
