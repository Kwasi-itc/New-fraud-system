"""Mapping files: log fields -> one target object type's fields.

A mapping is a JSON or YAML document (schema in README.md "Mapping file").
`Mapping.transform` turns one raw log record (a dict of source values) into an
ingestion record, or raises `RowRejected` with a stable reason code. Reason
codes name fields, never values, so reports never repeat log content.

Coercion targets the ingestion contract types (`string`, `int`, `float`,
`bool`, `timestamp`, `ip_address`; see ingestion-service
internal/domain/ingestion/validation.go). Timestamps are sent as RFC 3339 in
UTC; a source value without an offset is interpreted in the mapping's
mandatory `timezone`.
"""
from __future__ import annotations

from dataclasses import dataclass, field
from datetime import datetime, timedelta, timezone
import hashlib
import ipaddress
import json
import math
from pathlib import Path
import re
from typing import Any, Mapping as TMapping
from zoneinfo import ZoneInfo, ZoneInfoNotFoundError

from .pseudonym import Pseudonymiser

TARGET_TYPES = ("string", "int", "float", "bool", "timestamp", "ip_address")
TIMESTAMP_FORMATS = ("rfc3339", "epoch_s", "epoch_ms", "clf")
INPUT_FORMATS = ("jsonl", "csv")
MAX_OBJECT_ID_LENGTH = 200
_TRUE = {"true", "1", "yes", "y", "t"}
_FALSE = {"false", "0", "no", "n", "f"}
_INT_RE = re.compile(r"^[+-]?\d+$")
_NAME_RE = re.compile(r"^[A-Za-z_][A-Za-z0-9_]{0,62}$")
_RFC3339_RE = re.compile(
    r"^(\d{4})-(\d{2})-(\d{2})[Tt ](\d{2}):(\d{2}):(\d{2})(\.\d{1,9})?([Zz]|[+-]\d{2}:?\d{2})?$")


class MappingError(ValueError):
    """The mapping file is invalid. Raised before any input is read."""


class RowRejected(Exception):
    """One input row cannot be turned into a valid record."""

    def __init__(self, reason: str, field_name: str | None = None) -> None:
        super().__init__(reason if field_name is None else f"{reason}:{field_name}")
        self.reason = reason
        self.field_name = field_name

    @property
    def code(self) -> str:
        return self.reason if self.field_name is None else f"{self.reason}:{self.field_name}"


@dataclass(frozen=True)
class FieldSpec:
    target: str
    type: str
    source: tuple[str, ...] = ()
    value: Any = None
    has_value: bool = False
    required: bool = False
    default: Any = None
    has_default: bool = False
    format: str | None = None
    timezone: str | None = None
    values: TMapping[str, Any] | None = None
    lowercase: bool = False
    max_length: int | None = None
    pseudonymise: bool = False


@dataclass(frozen=True)
class ObjectIdSpec:
    target_field: str = "object_id"
    from_field: str | None = None
    hash_fields: tuple[str, ...] = ()
    prefix: str = ""
    include_source_position: bool = False


@dataclass(frozen=True)
class InputSpec:
    format: str = "jsonl"
    delimiter: str = ","
    empty_as_null: bool = True


@dataclass
class TransformedRow:
    record: dict[str, Any]
    object_id: str
    event_time: datetime | None


@dataclass
class Mapping:
    object_type: str
    timezone: str
    fields: tuple[FieldSpec, ...]
    object_id: ObjectIdSpec
    input: InputSpec = field(default_factory=InputSpec)
    event_time_field: str | None = None
    pseudonym_key_env: str = "INCIDENT_LOADER_PSEUDONYM_KEY"
    pseudonym_prefix: str = "p_"
    pseudonym_length: int = 32
    sha256: str = ""
    _zone: ZoneInfo | timezone | None = None
    _pseudonymiser: Pseudonymiser | None = None

    @property
    def pseudonymised_fields(self) -> list[str]:
        return [spec.target for spec in self.fields if spec.pseudonymise]

    def bind_pseudonymiser(self, pseudonymiser: Pseudonymiser | None) -> None:
        if self.pseudonymised_fields and pseudonymiser is None:
            raise MappingError(
                f"fields {self.pseudonymised_fields} are marked pseudonymise; set {self.pseudonym_key_env}")
        self._pseudonymiser = pseudonymiser

    # --- transformation ---------------------------------------------------------------------

    def transform(self, raw: TMapping[str, Any], source_position: str | None = None) -> TransformedRow:
        if self.pseudonymised_fields and self._pseudonymiser is None:
            raise MappingError("bind_pseudonymiser must be called before transform")
        record: dict[str, Any] = {}
        for spec in self.fields:
            value = self._source_value(spec, raw)
            if value is None:
                if spec.has_default:
                    value = spec.default
                elif spec.required:
                    raise RowRejected("missing_required", spec.target)
                else:
                    record[spec.target] = None
                    continue
            if spec.values is not None:
                key = str(value).strip()
                if key in spec.values:
                    value = spec.values[key]
                elif "*" in spec.values:
                    value = spec.values["*"]
                else:
                    raise RowRejected("unmapped_value", spec.target)
                if value is None:
                    if spec.required:
                        raise RowRejected("missing_required", spec.target)
                    record[spec.target] = None
                    continue
            coerced = coerce(value, spec, self._zone_for(spec))
            if spec.pseudonymise:
                coerced = self._pseudonymiser.pseudonymise(spec.target, coerced)  # type: ignore[union-attr]
            record[spec.target] = coerced
        object_id = self._object_id(record, raw, source_position)
        record[self.object_id.target_field] = object_id
        event_time = None
        if self.event_time_field is not None and record.get(self.event_time_field) is not None:
            event_time = parse_rfc3339_utc(record[self.event_time_field])
        return TransformedRow(record=record, object_id=object_id, event_time=event_time)

    def _zone_for(self, spec: FieldSpec):
        if spec.timezone is not None:
            return load_zone(spec.timezone)
        return self._zone

    @staticmethod
    def _source_value(spec: FieldSpec, raw: TMapping[str, Any]) -> Any:
        if spec.has_value:
            return spec.value
        for path in spec.source:
            value = lookup(raw, path)
            if value is not None and not (isinstance(value, str) and value.strip() == ""):
                return value
        return None

    def _object_id(self, record: dict[str, Any], raw: TMapping[str, Any], position: str | None) -> str:
        spec = self.object_id
        if spec.from_field is not None:
            value = record.get(spec.from_field)
            if value is None:
                raise RowRejected("missing_object_id", spec.from_field)
            text = canonical_text(value).strip()
            if not text:
                raise RowRejected("missing_object_id", spec.from_field)
            object_id = spec.prefix + text
        else:
            parts: list[Any] = [self.object_type, [record.get(name) for name in spec.hash_fields]]
            if spec.include_source_position:
                if position is None:
                    raise MappingError("include_source_position needs a source position")
                parts.append(position)
            digest = hashlib.sha256(json.dumps(parts, sort_keys=True, separators=(",", ":"),
                                               ensure_ascii=False, default=str).encode()).hexdigest()
            object_id = spec.prefix + digest[:32]
        if len(object_id) > MAX_OBJECT_ID_LENGTH:
            raise RowRejected("object_id_too_long", spec.target_field)
        return object_id


# --- coercion -----------------------------------------------------------------------------------


def coerce(value: Any, spec: FieldSpec, zone) -> Any:
    kind = spec.type
    if kind == "string":
        if isinstance(value, (dict, list)):
            text = json.dumps(value, sort_keys=True, separators=(",", ":"), ensure_ascii=False)
        else:
            text = canonical_text(value)
        if spec.lowercase:
            text = text.lower()
        if spec.max_length is not None and len(text) > spec.max_length:
            raise RowRejected("too_long", spec.target)
        return text
    if kind == "int":
        if isinstance(value, bool):
            raise RowRejected("invalid_int", spec.target)
        if isinstance(value, int):
            return value
        if isinstance(value, float):
            if value.is_integer():
                return int(value)
            raise RowRejected("invalid_int", spec.target)
        text = str(value).strip()
        if _INT_RE.match(text):
            return int(text)
        raise RowRejected("invalid_int", spec.target)
    if kind == "float":
        if isinstance(value, bool):
            raise RowRejected("invalid_float", spec.target)
        try:
            number = float(value) if isinstance(value, (int, float)) else float(str(value).strip())
        except ValueError:
            raise RowRejected("invalid_float", spec.target) from None
        if not math.isfinite(number):
            raise RowRejected("invalid_float", spec.target)
        return number
    if kind == "bool":
        if isinstance(value, bool):
            return value
        text = str(value).strip().lower()
        if text in _TRUE:
            return True
        if text in _FALSE:
            return False
        raise RowRejected("invalid_bool", spec.target)
    if kind == "ip_address":
        try:
            return ipaddress.ip_address(str(value).strip()).compressed
        except ValueError:
            raise RowRejected("invalid_ip_address", spec.target) from None
    if kind == "timestamp":
        return format_rfc3339_utc(parse_timestamp(value, spec.format or "rfc3339", zone, spec.target))
    raise MappingError(f"unsupported type {kind}")


def parse_timestamp(value: Any, fmt: str, zone, field_name: str) -> datetime:
    try:
        if fmt in ("epoch_s", "epoch_ms"):
            if isinstance(value, bool):
                raise ValueError
            number = float(value) if isinstance(value, (int, float)) else float(str(value).strip())
            if not math.isfinite(number):
                raise ValueError
            seconds = number / 1000.0 if fmt == "epoch_ms" else number
            return datetime(1970, 1, 1, tzinfo=timezone.utc) + timedelta(seconds=seconds)
        text = str(value).strip()
        if fmt == "rfc3339":
            parsed = _parse_rfc3339(text)
        elif fmt == "clf":
            parsed = datetime.strptime(text.strip("[]"), "%d/%b/%Y:%H:%M:%S %z")
        else:
            parsed = datetime.strptime(text, fmt)
    except (ValueError, OverflowError):
        raise RowRejected("invalid_timestamp", field_name) from None
    if parsed.tzinfo is None:
        if zone is None:
            raise RowRejected("timestamp_without_timezone", field_name)
        parsed = parsed.replace(tzinfo=zone)
    return parsed.astimezone(timezone.utc)


def _parse_rfc3339(text: str) -> datetime:
    match = _RFC3339_RE.match(text)
    if not match:
        raise ValueError(text)
    year, month, day, hour, minute, second = (int(match.group(i)) for i in range(1, 7))
    fraction = match.group(7)
    micro = int((fraction[1:] + "000000")[:6]) if fraction else 0
    offset = match.group(8)
    tz = None
    if offset:
        if offset in ("Z", "z"):
            tz = timezone.utc
        else:
            digits = offset[1:].replace(":", "")
            delta = timedelta(hours=int(digits[:2]), minutes=int(digits[2:]))
            tz = timezone(delta if offset[0] == "+" else -delta)
    return datetime(year, month, day, hour, minute, second, micro, tzinfo=tz)


def format_rfc3339_utc(moment: datetime) -> str:
    moment = moment.astimezone(timezone.utc)
    if moment.microsecond:
        return moment.strftime("%Y-%m-%dT%H:%M:%S.%fZ")
    return moment.strftime("%Y-%m-%dT%H:%M:%SZ")


def parse_rfc3339_utc(text: str) -> datetime:
    """Parse an RFC 3339 string that must carry an offset (CLI periods, emitted timestamps)."""
    parsed = _parse_rfc3339(text.strip())
    if parsed.tzinfo is None:
        raise ValueError("timestamp needs an explicit offset or Z")
    return parsed.astimezone(timezone.utc)


def canonical_text(value: Any) -> str:
    if isinstance(value, bool):
        return "true" if value else "false"
    if isinstance(value, float) and value.is_integer():
        return str(int(value))
    return str(value)


def lookup(raw: TMapping[str, Any], path: str) -> Any:
    """A dotted path into nested objects; an exact key match wins over a nested one."""
    if path in raw:
        return raw[path]
    node: Any = raw
    for part in path.split("."):
        if not isinstance(node, dict) or part not in node:
            return None
        node = node[part]
    return node


def load_zone(name: str):
    if name.upper() == "UTC":
        return timezone.utc
    try:
        return ZoneInfo(name)
    except (ZoneInfoNotFoundError, ValueError):
        raise MappingError(f"unknown timezone {name!r} (use an IANA name such as Africa/Accra, or UTC)") from None


# --- loading ------------------------------------------------------------------------------------


def load_mapping(path: str | Path) -> Mapping:
    data_bytes = Path(path).read_bytes()
    text = data_bytes.decode("utf-8")
    suffix = Path(path).suffix.lower()
    if suffix in (".yaml", ".yml"):
        try:
            import yaml  # PyYAML, pinned in requirements.txt
        except ImportError:  # pragma: no cover - the requirement is pinned
            raise MappingError("YAML mappings need PyYAML (pip install -r requirements.txt); or use JSON") from None
        try:
            document = yaml.safe_load(text)
        except yaml.YAMLError as error:
            raise MappingError(f"mapping is not valid YAML: {error}") from None
    else:
        try:
            document = json.loads(text)
        except json.JSONDecodeError as error:
            raise MappingError(f"mapping is not valid JSON: {error}") from None
    mapping = parse_mapping(document)
    mapping.sha256 = hashlib.sha256(data_bytes).hexdigest()
    return mapping


_TOP_KEYS = {"object_type", "timezone", "event_time_field", "input", "object_id", "fields", "pseudonymisation",
             "description"}
_FIELD_KEYS = {"source", "value", "type", "required", "default", "format", "timezone", "values", "lowercase",
               "max_length", "pseudonymise", "description"}


def parse_mapping(document: Any) -> Mapping:
    if not isinstance(document, dict):
        raise MappingError("mapping must be an object")
    _no_unknown(document, _TOP_KEYS, "mapping")
    object_type = _name(document.get("object_type"), "object_type")
    zone_name = document.get("timezone")
    if not isinstance(zone_name, str) or not zone_name.strip():
        raise MappingError("timezone is required (IANA name or UTC); it applies to timestamps without an offset")
    zone = load_zone(zone_name)

    input_doc = document.get("input", {}) or {}
    if not isinstance(input_doc, dict):
        raise MappingError("input must be an object")
    _no_unknown(input_doc, {"format", "delimiter", "empty_as_null"}, "input")
    input_spec = InputSpec(
        format=input_doc.get("format", "jsonl"),
        delimiter=input_doc.get("delimiter", ","),
        empty_as_null=bool(input_doc.get("empty_as_null", True)),
    )
    if input_spec.format not in INPUT_FORMATS:
        raise MappingError(f"input.format must be one of {INPUT_FORMATS}")
    if not isinstance(input_spec.delimiter, str) or len(input_spec.delimiter) != 1:
        raise MappingError("input.delimiter must be one character")

    fields_doc = document.get("fields")
    if not isinstance(fields_doc, dict) or not fields_doc:
        raise MappingError("fields must be a non-empty object of target field -> spec")
    fields = tuple(_parse_field(target, spec) for target, spec in fields_doc.items())
    names = {spec.target for spec in fields}

    oid_doc = document.get("object_id")
    if not isinstance(oid_doc, dict):
        raise MappingError("object_id is required: {from_field: <target field>} or {hash_fields: [...]}")
    _no_unknown(oid_doc, {"target_field", "from_field", "hash_fields", "prefix", "include_source_position"},
                "object_id")
    target_field = _name(oid_doc.get("target_field", "object_id"), "object_id.target_field")
    if target_field in names:
        raise MappingError(f"object_id.target_field {target_field} must not also be a mapped field")
    from_field = oid_doc.get("from_field")
    hash_fields = oid_doc.get("hash_fields")
    if (from_field is None) == (hash_fields is None):
        raise MappingError("object_id needs exactly one of from_field or hash_fields")
    if from_field is not None and from_field not in names:
        raise MappingError(f"object_id.from_field {from_field!r} is not a mapped field")
    if hash_fields is not None:
        if not isinstance(hash_fields, list) or not hash_fields or any(h not in names for h in hash_fields):
            raise MappingError("object_id.hash_fields must be a non-empty list of mapped fields")
    prefix = oid_doc.get("prefix", "")
    if not isinstance(prefix, str) or len(prefix) > 64:
        raise MappingError("object_id.prefix must be a string of at most 64 characters")
    object_id = ObjectIdSpec(target_field=target_field, from_field=from_field,
                             hash_fields=tuple(hash_fields or ()), prefix=prefix,
                             include_source_position=bool(oid_doc.get("include_source_position", False)))

    event_time_field = document.get("event_time_field")
    if event_time_field is not None:
        matches = [spec for spec in fields if spec.target == event_time_field]
        if not matches or matches[0].type != "timestamp":
            raise MappingError("event_time_field must name a mapped field of type timestamp")

    pseudo = document.get("pseudonymisation", {}) or {}
    if not isinstance(pseudo, dict):
        raise MappingError("pseudonymisation must be an object")
    _no_unknown(pseudo, {"key_env", "prefix", "length"}, "pseudonymisation")
    key_env = pseudo.get("key_env", "INCIDENT_LOADER_PSEUDONYM_KEY")
    if not isinstance(key_env, str) or not re.match(r"^[A-Z_][A-Z0-9_]*$", key_env):
        raise MappingError("pseudonymisation.key_env must be an environment variable name")
    length = pseudo.get("length", 32)
    if not isinstance(length, int) or isinstance(length, bool) or not 16 <= length <= 64:
        raise MappingError("pseudonymisation.length must be an integer from 16 to 64 (hex characters)")
    p_prefix = pseudo.get("prefix", "p_")
    if not isinstance(p_prefix, str) or len(p_prefix) > 16:
        raise MappingError("pseudonymisation.prefix must be a string of at most 16 characters")

    return Mapping(object_type=object_type, timezone=zone_name, fields=fields, object_id=object_id,
                   input=input_spec, event_time_field=event_time_field, pseudonym_key_env=key_env,
                   pseudonym_prefix=p_prefix, pseudonym_length=length, _zone=zone)


def _parse_field(target: str, spec: Any) -> FieldSpec:
    _name(target, "field name")
    if not isinstance(spec, dict):
        raise MappingError(f"field {target}: spec must be an object")
    _no_unknown(spec, _FIELD_KEYS, f"field {target}")
    kind = spec.get("type")
    if kind not in TARGET_TYPES:
        raise MappingError(f"field {target}: type must be one of {TARGET_TYPES}")
    has_value = "value" in spec
    source = spec.get("source")
    if has_value and source is not None:
        raise MappingError(f"field {target}: use either source or value, not both")
    if not has_value:
        if source is None:
            source = target
        if isinstance(source, str):
            source = [source]
        if not isinstance(source, list) or not source or not all(isinstance(s, str) and s for s in source):
            raise MappingError(f"field {target}: source must be a field path or a list of paths (first present wins)")
    fmt = spec.get("format")
    if fmt is not None:
        if kind != "timestamp":
            raise MappingError(f"field {target}: format applies to timestamp fields only")
        if not isinstance(fmt, str) or not (fmt in TIMESTAMP_FORMATS or "%" in fmt):
            raise MappingError(f"field {target}: format must be one of {TIMESTAMP_FORMATS} or a strptime pattern")
    zone = spec.get("timezone")
    if zone is not None:
        if kind != "timestamp":
            raise MappingError(f"field {target}: timezone applies to timestamp fields only")
        load_zone(zone)
    values = spec.get("values")
    if values is not None and (not isinstance(values, dict) or not all(isinstance(k, str) for k in values)):
        raise MappingError(f"field {target}: values must map source strings to target values")
    max_length = spec.get("max_length")
    if max_length is not None and (not isinstance(max_length, int) or isinstance(max_length, bool) or max_length < 1):
        raise MappingError(f"field {target}: max_length must be a positive integer")
    pseudonymise = bool(spec.get("pseudonymise", False))
    if pseudonymise and kind != "string":
        raise MappingError(f"field {target}: only string fields can be pseudonymised (a pseudonym is not a valid "
                           f"{kind}); map the value into a string field")
    if spec.get("lowercase") and kind != "string":
        raise MappingError(f"field {target}: lowercase applies to string fields only")
    return FieldSpec(
        target=target, type=kind, source=tuple(source or ()), value=spec.get("value"), has_value=has_value,
        required=bool(spec.get("required", False)), default=spec.get("default"), has_default="default" in spec,
        format=fmt, timezone=zone, values=values, lowercase=bool(spec.get("lowercase", False)),
        max_length=max_length, pseudonymise=pseudonymise)


def _name(value: Any, what: str) -> str:
    if not isinstance(value, str) or not _NAME_RE.match(value):
        raise MappingError(f"{what} must be an identifier (letters, digits, underscore; at most 63)")
    return value


def _no_unknown(document: dict, allowed: set[str], where: str) -> None:
    unknown = sorted(set(document) - allowed)
    if unknown:
        raise MappingError(f"{where}: unknown keys {unknown}")
