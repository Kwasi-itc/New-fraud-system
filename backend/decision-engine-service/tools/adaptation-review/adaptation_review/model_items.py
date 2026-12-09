"""Per-item handling of model output, shared by the tenant setup assistant
(setup_runner / setup_schema) and the hourly review (runner / review_schema).

Both modes validate a model response item by item, keep the valid items, ask
the model to replace only the failing ones, drop what still fails after the
last attempt and retry a truncated response with smaller caps. This module
holds the pieces both modes use unchanged: the error and dropped-item
records, JSON decoding with a position and snippet, JSON Schema findings, the
stored canonical AST string, one model call with repairable output failures
captured, and the per-attempt record. The item models themselves (which items
exist, how they are merged and what depends on what) stay with each mode.
"""
from __future__ import annotations

from dataclasses import dataclass
import json

from .logging import stage
from .schema import canonical
from .store import ModelCallsDisabledDuringRun


def error(item_id, code, message, source="local"):
    """One validation finding about an item (``item_id`` "response" for the
    response as a whole). ``source`` names the check that produced it."""
    return {"item_id": item_id, "source": source, "code": code, "message": str(message)[:2000]}


def dropped_item(item_id, section, reasons, cause, name=None):
    """An item removed during validation. cause: invalid (still failing after
    the last attempt), dependency (depends on a dropped item), cap (beyond the
    per-response item cap) or withdrawn (withdrawn by the model)."""
    out = {"item_id": item_id, "section": section, "cause": cause, "reasons": reasons}
    if name:
        out["name"] = name
    return out


def schema_messages(schema, value, limit=10):
    """Up to ``limit`` JSON Schema findings, each prefixed with its path."""
    from jsonschema import Draft202012Validator
    found = sorted(Draft202012Validator(schema).iter_errors(value), key=lambda e: list(e.absolute_path))
    return [f"{'/'.join(map(str, e.absolute_path)) or 'item'}: {e.message}"[:500] for e in found[:limit]]


def decode_json(raw, what):
    """(value, None) or (None, error): a decoding failure names the character
    position and a snippet around it."""
    from .expression_text import snippet
    try:
        return json.loads(raw), None
    except (ValueError, TypeError) as failure:
        position = getattr(failure, "pos", None)
        detail = f"{what} is not JSON: {getattr(failure, 'msg', failure)}"
        if position is not None and isinstance(raw, str):
            detail += f" (character {position + 1}); near: {snippet(raw, position)}"
        return None, error("response", "unparseable", detail)


def expression_error(item_id, key, failure):
    """An ExpressionError (expression_text) as an item finding; the message
    carries the position and snippet."""
    return error(item_id, failure.code, f"{key}: {failure}")


def ast_json(value):
    """Stored canonical AST JSON string (compact, node keys in rule-editor order)."""
    return json.dumps(value, separators=(",", ":"), ensure_ascii=False, allow_nan=False)


def require_model_calls(store):
    """Opt-in is rechecked before every model call: a tenant switched off
    after the claim fails with model_calls_disabled before data is sent."""
    if not store.model_calls_allowed():
        raise ModelCallsDisabledDuringRun("model calls were disabled for this tenant during the run")


@dataclass(frozen=True)
class ModelReply:
    """One model call. ``output_error`` is set (and ``raw`` holds whatever
    text came back) when the provider answered without usable structured
    output; ``truncated`` when that answer stopped at the output-token limit."""
    raw: str | None
    output_error: str | None
    truncated: bool
    generator: dict | None


def call_model(processes, log, *, instructions, bundle, schema, schema_name, correction, attempt, footer=None,
               stage_name="model_attempt", **metadata):
    """Call the configured provider once. Repairable output failures
    (MalformedOutput, including TruncatedOutput) become an unusable reply that
    enters the correction loop; every other provider error propagates."""
    from .providers.base import MalformedOutput
    output_error, truncated = None, False
    with stage(log, stage_name, attempt=attempt, **metadata):
        try:
            arguments = {"instructions": instructions, "bundle": bundle, "schema": schema, "schema_name": schema_name,
                         "correction": correction, "attempt": attempt}
            if footer is not None:
                arguments["correction_footer"] = footer
            raw = processes.generate(**arguments)
        except MalformedOutput as failure:
            if not failure.repairable:
                raise
            raw, output_error, truncated = failure.text, str(failure), failure.truncated
    return ModelReply(raw, output_error, truncated, getattr(processes, "last_generation", None))


def record_attempt(processes, store, attempt, saved, validation, generator):
    """Persist one attempt: the restricted artifact validation.json and the
    immutable core.adaptation_attempts row."""
    directory = processes.root / f"attempt-{attempt}"
    directory.mkdir(exist_ok=True, mode=0o700)
    (directory / "validation.json").write_text(canonical(validation), encoding="utf-8")
    store.attempt(attempt, saved, validation, generator=generator)
