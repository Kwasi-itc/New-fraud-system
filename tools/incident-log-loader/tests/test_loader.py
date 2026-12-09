"""Loader unit tests: batching, idempotency keys, 422 isolation, checkpoint and resume (stub client)."""
import io
import json

import pytest

from conftest import TENANT
from incident_log_loader import checkpoint as cp
from incident_log_loader.client import BatchOutcome, FatalIngestError, RetriesExhausted
from incident_log_loader.loader import Loader, LoaderOptions, idempotency_key
from incident_log_loader.mapping import parse_mapping, parse_rfc3339_utc

MAPPING = {
    "object_type": "events",
    "timezone": "UTC",
    "event_time_field": "at",
    "object_id": {"from_field": "rid"},
    "fields": {"rid": {"source": "id", "type": "string", "required": True},
               "at": {"source": "ts", "type": "timestamp", "required": True},
               "n": {"source": "n", "type": "int"}},
}


class StubClient:
    """Upserts by object_id, replays idempotency keys, can fail on chosen calls or reject ids."""

    def __init__(self, fail_on_calls=(), reject_ids=(), anonymous_reject=()):
        self.store: dict[str, dict] = {}
        self.keys: dict[str, list] = {}
        self.calls = 0
        self.batches: list[list[str]] = []
        self.fail_on_calls = set(fail_on_calls)
        self.reject_ids = set(reject_ids)
        self.anonymous_reject = set(anonymous_reject)

    def post_batch(self, records, key):
        self.calls += 1
        if self.calls in self.fail_on_calls:
            raise RetriesExhausted("stub outage")
        ids = [r["object_id"] for r in records]
        assert len(ids) == len(set(ids)), "loader must never send a duplicate object_id in one batch"
        assert key == idempotency_key(TENANT, "events", records)
        errors = [{"object_id": i, "field": "n", "code": "invalid_value", "message": "x"}
                  for i in ids if i in self.reject_ids]
        errors += [{"field": "n", "code": "invalid_value", "message": "x"} for i in ids if i in self.anonymous_reject]
        if errors:
            return BatchOutcome(status=422, validation_errors=errors)
        self.batches.append(ids)
        if key in self.keys:
            return BatchOutcome(status=200, results=[{**r, "replayed": True} for r in self.keys[key]])
        results = []
        for record in records:
            action = "updated" if record["object_id"] in self.store else "created"
            self.store[record["object_id"]] = record
            results.append({"object_id": record["object_id"], "action": action, "revision_id": "r"})
        self.keys[key] = results
        return BatchOutcome(status=200, results=results)


def write_lines(path, rows):
    path.write_text("".join(json.dumps(r) + "\n" for r in rows))
    return path


def rows(start, count, day=27):
    return [{"id": f"e{i}", "ts": f"2026-11-{day}T00:00:{i % 60:02d}Z", "n": i} for i in range(start, start + count)]


def make_loader(tmp_path, inputs, client, **kw):
    mapping = parse_mapping(MAPPING)
    mapping.sha256 = "m" * 64
    mapping.bind_pseudonymiser(None)
    options = LoaderOptions(inputs=inputs, tenant_id=TENANT, ingestion_url="http://ingestion.test",
                            checkpoint_path=tmp_path / "ckpt.json", **kw)
    return Loader(mapping, options, client, log=io.StringIO(), out=io.StringIO())


def test_batches_and_counts(tmp_path):
    path = write_lines(tmp_path / "a.jsonl", rows(0, 7))
    client = StubClient()
    report = make_loader(tmp_path, [path], client, batch_size=3).run()
    assert report.status == "completed"
    assert [len(b) for b in client.batches] == [3, 3, 1]
    assert (report.rows_read, report.rows_sent, report.created) == (7, 7, 7)
    assert report.event_time_min == "2026-11-27T00:00:00Z" and report.event_time_max == "2026-11-27T00:00:06Z"
    saved = json.loads((tmp_path / "ckpt.json").read_text())
    assert saved["completed"] and saved["file_index"] == 1


def test_idempotency_key_is_deterministic_and_payload_bound():
    a = idempotency_key(TENANT, "events", [{"object_id": "1", "n": 1}])
    assert a == idempotency_key(TENANT, "events", [{"n": 1, "object_id": "1"}])
    assert a != idempotency_key(TENANT, "events", [{"object_id": "1", "n": 2}])
    assert a != idempotency_key(TENANT, "other", [{"object_id": "1", "n": 1}])
    assert 1 <= len(a) <= 128 and a.isascii()


def test_rerun_with_restart_is_idempotent(tmp_path):
    path = write_lines(tmp_path / "a.jsonl", rows(0, 5))
    client = StubClient()
    make_loader(tmp_path, [path], client, batch_size=2).run()
    again = make_loader(tmp_path, [path], client, batch_size=2, restart=True).run()
    assert again.replayed == 5 and again.created == 0 and len(client.store) == 5
    # Different batching: no replay, but upserts leave the same 5 records.
    third = make_loader(tmp_path, [path], client, batch_size=4, restart=True).run()
    # The final one-record batch [e4] is byte-identical to the earlier run's, so it is replayed.
    assert third.updated == 4 and third.replayed == 1 and len(client.store) == 5


def test_resume_after_abort_sends_each_record_once(tmp_path):
    first = write_lines(tmp_path / "a.jsonl", rows(0, 5))
    second = write_lines(tmp_path / "b.jsonl", rows(5, 4))
    client = StubClient(fail_on_calls={4})
    report = make_loader(tmp_path, [first, second], client, batch_size=2).run()
    assert report.status == "aborted" and "stub outage" in report.error
    saved = cp.load(tmp_path / "ckpt.json", make_loader(tmp_path, [first, second], client).identity())
    # Batches 1-3 cover file a (2 + 2 + 1, flushed at end of file); the outage hit file b's first batch.
    assert (saved.file_index, saved.records_done, saved.completed) == (1, 0, False)
    sent_before = sum(len(b) for b in client.batches)
    resumed = make_loader(tmp_path, [first, second], client, batch_size=2).run()
    assert resumed.status == "completed" and resumed.resumed_from == {"file_index": 1, "records_done": 0}
    assert sum(len(b) for b in client.batches) - sent_before == 4
    assert resumed.rows_read == 9 and resumed.rows_sent == 9 and resumed.created == 9
    assert sorted(client.store) == sorted(f"e{i}" for i in range(9))
    done = make_loader(tmp_path, [first, second], client, batch_size=2).run()
    assert done.status == "already_completed"


def test_resume_mid_file(tmp_path):
    path = write_lines(tmp_path / "a.jsonl", rows(0, 6))
    client = StubClient(fail_on_calls={2})
    make_loader(tmp_path, [path], client, batch_size=2).run()
    saved = json.loads((tmp_path / "ckpt.json").read_text())
    assert (saved["file_index"], saved["records_done"]) == (0, 2)
    resumed = make_loader(tmp_path, [path], client, batch_size=2).run()
    assert resumed.rows_read == 6 and resumed.rows_sent == 6 and len(client.store) == 6


def test_checkpoint_refuses_a_changed_input_or_period(tmp_path):
    path = write_lines(tmp_path / "a.jsonl", rows(0, 4))
    client = StubClient(fail_on_calls={2})
    make_loader(tmp_path, [path], client, batch_size=2).run()
    write_lines(path, rows(0, 5))
    with pytest.raises(cp.CheckpointMismatch, match="inputs"):
        make_loader(tmp_path, [path], client, batch_size=2).run()
    with pytest.raises(cp.CheckpointMismatch, match="period_from"):
        make_loader(tmp_path, [path], client, batch_size=2,
                    period_from=parse_rfc3339_utc("2026-11-27T00:00:00Z")).run()


def test_checkpoint_write_is_atomic(tmp_path, monkeypatch):
    target = tmp_path / "ckpt.json"
    cp.save(target, cp.Checkpoint(identity={"a": 1}, records_done=1))
    original = target.read_text()

    def boom(*args, **kwargs):
        raise OSError("disk full")
    monkeypatch.setattr(cp.os, "replace", boom)
    with pytest.raises(OSError):
        cp.save(target, cp.Checkpoint(identity={"a": 1}, records_done=2))
    assert target.read_text() == original
    assert [p.name for p in tmp_path.iterdir()] == ["ckpt.json"]


def test_server_rejections_are_isolated(tmp_path):
    path = write_lines(tmp_path / "a.jsonl", rows(0, 6))
    client = StubClient(reject_ids={"e1"}, anonymous_reject={"e4"})
    report = make_loader(tmp_path, [path], client, batch_size=6).run()
    assert report.status == "completed"
    assert report.rejected_server == {"invalid_value:n": 2}
    assert sorted(client.store) == ["e0", "e2", "e3", "e5"]
    assert {s["record"] for s in report.samples} == {2, 5}


def test_request_level_validation_error_is_fatal(tmp_path):
    class Unknown(StubClient):
        def post_batch(self, records, key):
            return BatchOutcome(status=422, validation_errors=[
                {"field": "object_type", "code": "unknown_object_type", "message": "x"}])
    path = write_lines(tmp_path / "a.jsonl", rows(0, 2))
    report = make_loader(tmp_path, [path], Unknown()).run()
    assert report.status == "aborted" and "unknown_object_type" in report.error


def test_duplicate_object_id_flushes_and_upserts(tmp_path):
    data = rows(0, 3) + [{"id": "e1", "ts": "2026-11-27T00:01:00Z", "n": 99}] + rows(3, 1)
    path = write_lines(tmp_path / "a.jsonl", data)
    client = StubClient()
    report = make_loader(tmp_path, [path], client, batch_size=10).run()
    assert report.duplicate_object_ids == 1
    assert [len(b) for b in client.batches] == [3, 2]
    assert client.store["e1"]["n"] == 99 and report.updated == 1 and report.created == 4


def test_period_filter_and_local_rejections(tmp_path):
    data = rows(0, 2, day=26) + rows(2, 2, day=27) + [{"id": "bad", "ts": "nope"}, {"ts": "2026-11-27T00:00:00Z"}]
    path = write_lines(tmp_path / "a.jsonl", data)
    client = StubClient()
    report = make_loader(tmp_path, [path], client, period_from=parse_rfc3339_utc("2026-11-27T00:00:00Z"),
                         period_to=parse_rfc3339_utc("2026-12-01T00:00:00Z")).run()
    assert report.skipped_outside_period == 2 and report.rows_sent == 2
    assert report.rejected_local == {"invalid_timestamp:at": 1, "missing_required:rid": 1}
    assert report.rows_read == 6


def test_dry_run_sends_nothing_and_writes_no_checkpoint(tmp_path):
    path = write_lines(tmp_path / "a.jsonl", rows(0, 3))
    loader = make_loader(tmp_path, [path], None, dry_run=True, show_records=2)
    report = loader.run()
    assert report.mode == "dry_run" and report.rows_valid == 3 and report.rows_sent == 0
    assert not (tmp_path / "ckpt.json").exists()
    assert len(loader.out.getvalue().splitlines()) == 2


def test_fatal_contract_mismatch_on_wrong_result_ids(tmp_path):
    class Wrong(StubClient):
        def post_batch(self, records, key):
            return BatchOutcome(status=200, results=[{"object_id": "zzz", "action": "created"} for _ in records])
    path = write_lines(tmp_path / "a.jsonl", rows(0, 2))
    report = make_loader(tmp_path, [path], Wrong()).run()
    assert report.status == "aborted" and "contract mismatch" in report.error
    assert isinstance(FatalIngestError("x"), RuntimeError)
