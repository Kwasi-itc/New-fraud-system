from datetime import datetime, timezone
import hashlib
import hmac

import pytest

from conftest import EXAMPLES, PSEUDONYM_KEY
from incident_log_loader.mapping import (
    MappingError, RowRejected, load_mapping, parse_mapping, parse_rfc3339_utc)
from incident_log_loader.pseudonym import PseudonymKeyError, Pseudonymiser


def mapping_doc(**overrides):
    doc = {
        "object_type": "api_requests",
        "timezone": "UTC",
        "event_time_field": "at",
        "object_id": {"from_field": "rid"},
        "fields": {
            "rid": {"source": "id", "type": "string", "required": True},
            "at": {"source": "ts", "type": "timestamp", "required": True},
        },
    }
    doc.update(overrides)
    return doc


def field_mapping(spec, **top):
    doc = mapping_doc(**top)
    doc["fields"] = {**doc["fields"], "v": spec}
    m = parse_mapping(doc)
    m.bind_pseudonymiser(None)
    return m


def value_of(spec, raw_value, **top):
    m = field_mapping(spec, **top)
    return m.transform({"id": "r1", "ts": "2026-11-27T00:00:00Z", "x": raw_value}).record["v"]


@pytest.mark.parametrize("kind,raw,expected", [
    ("string", 12, "12"), ("string", 12.0, "12"), ("string", True, "true"), ("string", {"b": 1, "a": 2}, '{"a":2,"b":1}'),
    ("int", "42", 42), ("int", 42.0, 42), ("int", " -7 ", -7),
    ("float", "1.5", 1.5), ("float", 3, 3.0),
    ("bool", "yes", True), ("bool", "0", False), ("bool", False, False),
    ("ip_address", " 2001:DB8:0:0::1 ", "2001:db8::1"), ("ip_address", "192.0.2.1", "192.0.2.1"),
])
def test_coercion(kind, raw, expected):
    assert value_of({"source": "x", "type": kind}, raw) == expected


@pytest.mark.parametrize("kind,raw,code", [
    ("int", "4.2", "invalid_int"), ("int", True, "invalid_int"), ("int", 4.5, "invalid_int"),
    ("float", "nan", "invalid_float"), ("float", "abc", "invalid_float"),
    ("bool", "maybe", "invalid_bool"), ("ip_address", "192.0.2.300", "invalid_ip_address"),
])
def test_coercion_rejections(kind, raw, code):
    with pytest.raises(RowRejected) as caught:
        value_of({"source": "x", "type": kind}, raw)
    assert caught.value.code == f"{code}:v"


def test_timestamps_formats_and_explicit_timezone():
    spec = {"source": "x", "type": "timestamp"}
    assert value_of(spec, "2026-11-28T23:05:00+01:00") == "2026-11-28T22:05:00Z"
    assert value_of(spec, "2026-11-28T23:05:00.5Z") == "2026-11-28T23:05:00.500000Z"
    # No offset: interpreted in the mapping's timezone (Berlin is UTC+1 in November).
    assert value_of(spec, "2026-11-28T23:05:00", timezone="Europe/Berlin") == "2026-11-28T22:05:00Z"
    # A per-field timezone overrides the mapping's.
    assert value_of({**spec, "timezone": "America/New_York"}, "2026-11-28 07:00:00") == "2026-11-28T12:00:00Z"
    assert value_of({**spec, "format": "epoch_s"}, 1795737600) == "2026-11-27T00:00:00Z"
    assert value_of({**spec, "format": "epoch_ms"}, "1795737600250") == "2026-11-27T00:00:00.250000Z"
    assert value_of({**spec, "format": "clf"}, "[27/Nov/2026:08:00:01 +0200]") == "2026-11-27T06:00:01Z"
    assert value_of({**spec, "format": "%d.%m.%Y %H:%M"}, "27.11.2026 08:00",
                    timezone="Africa/Accra") == "2026-11-27T08:00:00Z"
    with pytest.raises(RowRejected) as caught:
        value_of(spec, "27/11/2026")
    assert caught.value.code == "invalid_timestamp:v"


def test_required_default_values_constant_paths_and_coalesce():
    doc = mapping_doc()
    doc["fields"].update({
        "a": {"source": ["missing", "nested.inner"], "type": "string", "required": True},
        "b": {"source": "absent", "type": "int", "default": 7},
        "c": {"source": "status", "type": "string", "values": {"ok": "success", "*": "other"}},
        "d": {"value": "production", "type": "string"},
        "e": {"source": "absent", "type": "string"},
        "f": {"source": "dotted.key", "type": "string", "lowercase": True},
    })
    m = parse_mapping(doc)
    m.bind_pseudonymiser(None)
    row = m.transform({"id": "r1", "ts": "2026-11-27T00:00:00Z", "nested": {"inner": "x"}, "status": "weird",
                       "dotted.key": "ABC"})
    assert row.record["a"] == "x" and row.record["b"] == 7 and row.record["c"] == "other"
    assert row.record["d"] == "production" and row.record["e"] is None and row.record["f"] == "abc"
    assert row.event_time == datetime(2026, 11, 27, tzinfo=timezone.utc)
    with pytest.raises(RowRejected) as caught:
        m.transform({"id": "r1", "ts": "2026-11-27T00:00:00Z", "nested": {"inner": "  "}})
    assert caught.value.code == "missing_required:a"


def test_unmapped_value_without_wildcard_is_rejected():
    with pytest.raises(RowRejected) as caught:
        value_of({"source": "x", "type": "string", "values": {"ok": "success"}}, "nope")
    assert caught.value.code == "unmapped_value:v"


def test_max_length():
    with pytest.raises(RowRejected):
        value_of({"source": "x", "type": "string", "max_length": 3}, "abcd")


@pytest.mark.parametrize("change,message", [
    ({"timezone": None}, "timezone is required"),
    ({"timezone": "Mars/Base"}, "unknown timezone"),
    ({"object_id": {"from_field": "rid", "hash_fields": ["rid"]}}, "exactly one"),
    ({"object_id": {"from_field": "nope"}}, "not a mapped field"),
    ({"surprise": 1}, "unknown keys"),
    ({"event_time_field": "rid"}, "type timestamp"),
    ({"input": {"format": "xml"}}, "input.format"),
])
def test_invalid_mappings(change, message):
    doc = mapping_doc(**change)
    if change.get("timezone", "x") is None:
        del doc["timezone"]
    with pytest.raises(MappingError, match=message):
        parse_mapping(doc)


def test_pseudonymise_only_strings_and_needs_key():
    doc = mapping_doc()
    doc["fields"]["ip"] = {"source": "ip", "type": "ip_address", "pseudonymise": True}
    with pytest.raises(MappingError, match="only string fields"):
        parse_mapping(doc)
    doc["fields"]["ip"] = {"source": "ip", "type": "string", "pseudonymise": True}
    m = parse_mapping(doc)
    with pytest.raises(MappingError, match="INCIDENT_LOADER_PSEUDONYM_KEY"):
        m.bind_pseudonymiser(None)
    with pytest.raises(PseudonymKeyError):
        Pseudonymiser.from_env("INCIDENT_LOADER_PSEUDONYM_KEY", "p_", 32, environ={})
    with pytest.raises(PseudonymKeyError, match="at least 32"):
        Pseudonymiser(b"short")


def test_pseudonym_is_keyed_hmac_per_field():
    p = Pseudonymiser(PSEUDONYM_KEY.encode(), "p_", 32)
    expected = "p_" + hmac.new(PSEUDONYM_KEY.encode(), b"client_ip\x00192.0.2.10", hashlib.sha256).hexdigest()[:32]
    assert p.pseudonymise("client_ip", "192.0.2.10") == expected
    assert p.pseudonymise("key_id", "192.0.2.10") != expected
    other = Pseudonymiser(b"another-test-key-another-test-key-00", "p_", 32)
    assert other.pseudonymise("client_ip", "192.0.2.10") != expected
    assert p.fingerprint() != other.fingerprint() and PSEUDONYM_KEY not in p.fingerprint()


def hash_mapping(**oid):
    doc = mapping_doc(object_id={"hash_fields": ["at", "ip", "n"], **oid})
    doc["fields"].update({"ip": {"source": "ip", "type": "ip_address"}, "n": {"source": "n", "type": "int"}})
    m = parse_mapping(doc)
    m.bind_pseudonymiser(None)
    return m


def test_hashed_object_id_is_deterministic_and_normalised():
    m = hash_mapping(prefix="log-")
    a = m.transform({"id": "1", "ts": "2026-11-27T01:00:00+01:00", "ip": "2001:DB8::0:1", "n": "5"})
    b = m.transform({"n": 5, "ip": "2001:db8::1", "ts": "2026-11-27T00:00:00Z", "id": "other"})
    assert a.object_id == b.object_id and a.object_id.startswith("log-") and len(a.object_id) == 36
    c = m.transform({"id": "1", "ts": "2026-11-27T00:00:00Z", "ip": "2001:db8::1", "n": 6})
    assert c.object_id != a.object_id
    assert a.record["object_id"] == a.object_id


def test_source_position_disambiguates_identical_lines():
    m = hash_mapping(include_source_position=True)
    raw = {"id": "1", "ts": "2026-11-27T00:00:00Z", "ip": "192.0.2.1", "n": 1}
    assert m.transform(raw, "a.jsonl:1").object_id != m.transform(raw, "a.jsonl:2").object_id
    assert m.transform(raw, "a.jsonl:1").object_id == m.transform(raw, "a.jsonl:1").object_id


def test_object_id_from_pseudonymised_field_uses_the_pseudonym():
    doc = mapping_doc(object_id={"from_field": "rid", "prefix": "x-"})
    doc["fields"]["rid"]["pseudonymise"] = True
    m = parse_mapping(doc)
    m.bind_pseudonymiser(Pseudonymiser(PSEUDONYM_KEY.encode()))
    row = m.transform({"id": "secret-request-id", "ts": "2026-11-27T00:00:00Z"})
    assert "secret-request-id" not in row.object_id and row.object_id.startswith("x-p_")


def test_example_mappings_load():
    yaml_mapping = load_mapping(EXAMPLES / "api_requests.mapping.yaml")
    json_mapping = load_mapping(EXAMPLES / "api_requests.csv.mapping.json")
    assert yaml_mapping.object_type == json_mapping.object_type == "api_requests"
    assert set(yaml_mapping.pseudonymised_fields) == {"key_id", "client_ip"}
    assert len(yaml_mapping.sha256) == 64


def test_period_parsing_requires_offset():
    assert parse_rfc3339_utc("2026-11-27T00:00:00+02:00") == datetime(2026, 11, 26, 22, tzinfo=timezone.utc)
    with pytest.raises(ValueError):
        parse_rfc3339_utc("2026-11-27T00:00:00")
