import gzip

import pytest

from incident_log_loader.mapping import InputSpec, RowRejected
from incident_log_loader.readers import read_records


def collect(path, spec):
    return [(n, r.code if isinstance(r, RowRejected) else r) for n, r in read_records(path, spec)]


def test_jsonl_counts_records_not_blank_lines(tmp_path):
    path = tmp_path / "a.jsonl"
    path.write_text('{"a": 1}\n\n[1, 2]\nnot json\n{"b": {"c": 2}}\n')
    assert collect(path, InputSpec("jsonl")) == [
        (1, {"a": 1}), (2, "not_an_object"), (3, "invalid_json"), (4, {"b": {"c": 2}})]


def test_jsonl_gzip_and_no_trailing_newline(tmp_path):
    path = tmp_path / "a.jsonl.gz"
    with gzip.open(path, "wt", encoding="utf-8") as handle:
        handle.write('{"a": 1}\n{"a": 2}')
    assert [r for _, r in collect(path, InputSpec("jsonl"))] == [{"a": 1}, {"a": 2}]


def test_jsonl_oversized_line_is_rejected_and_skipped(tmp_path, monkeypatch):
    import incident_log_loader.readers as readers
    monkeypatch.setattr(readers, "MAX_RECORD_BYTES", 32)
    path = tmp_path / "a.jsonl"
    path.write_text('{"a": "' + "x" * 100 + '"}\n{"a": 1}\n')
    assert collect(path, InputSpec("jsonl")) == [(1, "record_too_large"), (2, {"a": 1})]


def test_csv_quoting_empty_values_bom_and_column_count(tmp_path):
    path = tmp_path / "a.csv"
    path.write_bytes('﻿id,ua,n\n1,"curl/8.4.0, (x)",\n2,a\n3,"multi\nline",4\n'.encode("utf-8"))
    assert collect(path, InputSpec("csv")) == [
        (1, {"id": "1", "ua": "curl/8.4.0, (x)", "n": None}), (2, "csv_column_count"),
        (3, {"id": "3", "ua": "multi\nline", "n": "4"})]
    assert collect(path, InputSpec("csv", empty_as_null=False))[0][1]["n"] == ""


def test_csv_semicolon_delimiter_and_bad_header(tmp_path):
    path = tmp_path / "a.csv"
    path.write_text("id;v\n1;2\n")
    assert collect(path, InputSpec("csv", delimiter=";")) == [(1, {"id": "1", "v": "2"})]
    bad = tmp_path / "b.csv"
    bad.write_text("id,id\n1,2\n")
    with pytest.raises(ValueError, match="duplicate"):
        collect(bad, InputSpec("csv"))
