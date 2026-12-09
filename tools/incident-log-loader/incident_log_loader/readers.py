"""Streaming readers: one record at a time, constant memory per file.

Each yielded item is `(record_number, raw)` where record_number counts every
record of the file from 1 (blank JSONL lines are not records) and raw is a
dict, or a `RowRejected` for a record that cannot be parsed. Files ending in
`.gz` are decompressed on the fly.
"""
from __future__ import annotations

import csv
import gzip
import io
import json
from pathlib import Path
from typing import Any, Iterator

from .mapping import InputSpec, RowRejected

# Upper bound for one CSV field / JSON line; protects memory against a corrupt file.
MAX_RECORD_BYTES = 1 << 20


def _open_text(path: Path) -> io.TextIOBase:
    if path.suffix == ".gz":
        return io.TextIOWrapper(gzip.open(path, "rb"), encoding="utf-8", errors="strict", newline="")
    return open(path, "r", encoding="utf-8", errors="strict", newline="")


def read_records(path: Path, spec: InputSpec) -> Iterator[tuple[int, Any]]:
    if spec.format == "jsonl":
        yield from _read_jsonl(path)
    elif spec.format == "csv":
        yield from _read_csv(path, spec)
    else:  # validated by the mapping parser
        raise ValueError(spec.format)


def _read_jsonl(path: Path) -> Iterator[tuple[int, Any]]:
    number = 0
    with _open_text(path) as handle:
        while True:
            try:
                line = handle.readline(MAX_RECORD_BYTES + 1)
            except UnicodeDecodeError:
                number += 1
                yield number, RowRejected("invalid_utf8")
                # The decoder state is unusable after an error; stop reading this file.
                return
            if not line:
                return
            if len(line) > MAX_RECORD_BYTES and not line.endswith("\n"):
                number += 1
                yield number, RowRejected("record_too_large")
                # Skip the remainder of the oversized line.
                while line and not line.endswith("\n"):
                    line = handle.readline(MAX_RECORD_BYTES)
                continue
            if not line.strip():
                continue
            number += 1
            try:
                value = json.loads(line)
            except json.JSONDecodeError:
                yield number, RowRejected("invalid_json")
                continue
            if not isinstance(value, dict):
                yield number, RowRejected("not_an_object")
                continue
            yield number, value


def _read_csv(path: Path, spec: InputSpec) -> Iterator[tuple[int, Any]]:
    csv.field_size_limit(MAX_RECORD_BYTES)
    with _open_text(path) as handle:
        reader = csv.reader(handle, delimiter=spec.delimiter)
        try:
            header = next(reader)
        except StopIteration:
            return
        header = [name.strip() for name in header]
        if header and header[0].startswith("﻿"):
            header[0] = header[0][1:]
        if len(set(header)) != len(header) or any(not name for name in header):
            raise ValueError(f"{path.name}: CSV header has empty or duplicate column names")
        number = 0
        while True:
            try:
                row = next(reader)
            except StopIteration:
                return
            except csv.Error:
                number += 1
                yield number, RowRejected("invalid_csv")
                continue
            except UnicodeDecodeError:
                number += 1
                yield number, RowRejected("invalid_utf8")
                return
            if not row:
                continue
            number += 1
            if len(row) != len(header):
                yield number, RowRejected("csv_column_count")
                continue
            record: dict[str, Any] = {}
            for name, value in zip(header, row):
                record[name] = None if (spec.empty_as_null and value == "") else value
            yield number, record
