"""End to end: the CLI against the fake ingestion service and token endpoint over real HTTP."""
import json

import pytest

from conftest import CLIENT_ID, EXAMPLES, PSEUDONYM_KEY, TENANT
from incident_log_loader.cli import EXIT_ABORTED, EXIT_CONFIG, EXIT_OK, EXIT_REJECTED, main

ENV = {"INCIDENT_LOADER_PSEUDONYM_KEY": PSEUDONYM_KEY}
PERIOD = ["--from", "2026-11-27T00:00:00Z", "--to", "2026-12-01T00:00:00Z"]


def run(fake, key_dir, tmp_path, *extra, env=ENV, inputs=None, mapping="api_requests.mapping.yaml"):
    argv = ["--mapping", str(EXAMPLES / mapping), "--tenant-id", TENANT,
            "--ingestion-url", fake.base_url, "--confirm-write",
            "--auth", "client", "--client-id", CLIENT_ID, "--key-dir", str(key_dir),
            "--token-url", f"{fake.base_url}/oauth/token",
            "--checkpoint", str(tmp_path / "ckpt.json"), "--report", str(tmp_path / "report.json"),
            "--max-requests-per-second", "1000", "--max-rows-per-second", "100000",
            "--max-backoff", "0.02", "--timeout", "5"]
    for path in inputs or [EXAMPLES / "sample_access_log.jsonl"]:
        argv += ["--input", str(path)]
    code = main([*argv, *extra], environ=env)
    report = json.loads((tmp_path / "report.json").read_text()) if (tmp_path / "report.json").exists() else None
    return code, report


def test_load_example_log(fake, key_dir, tmp_path):
    code, report = run(fake, key_dir, tmp_path, *PERIOD, "--batch-size", "2")
    assert code == EXIT_OK and report["status"] == "completed"
    assert report["rows_read"] == 11 and report["rows_sent"] == 6 and report["created"] == 6
    assert report["skipped_outside_period"] == 2
    assert report["rejected_local"] == {"invalid_timestamp:requested_at": 1, "missing_required:key_id": 1,
                                        "invalid_json": 1}
    assert report["event_time_min"] == "2026-11-27T08:00:01Z" and report["event_time_max"] == "2026-11-30T09:45:01Z"
    stored = fake.records[("api_requests", "log-req-0003")]
    assert stored["auth_result"] == "invalid_credentials" and stored["response_status"] == 401
    assert stored["key_id"].startswith("p_") and stored["client_ip"].startswith("p_")
    # No raw identifier left the loader.
    sent = b"".join(r["body"] for r in fake.requests)
    for raw in (b"192.0.2.10", b"198.51.100.7", b"key-merchant-a-01", b"2001:db8::7"):
        assert raw not in sent
    assert len(fake.token_requests) == 1
    assert all(r["headers"]["Authorization"].startswith("Bearer client-token-") for r in fake.requests)


def test_rerun_is_idempotent_and_completed_run_is_noop(fake, key_dir, tmp_path):
    run(fake, key_dir, tmp_path, *PERIOD)
    writes = fake.writes
    code, report = run(fake, key_dir, tmp_path, *PERIOD)
    assert code == EXIT_OK and report["status"] == "already_completed" and fake.writes == writes
    code, report = run(fake, key_dir, tmp_path, *PERIOD, "--restart")
    assert report["replayed"] == 6 and report["created"] == 0 and fake.writes == writes
    assert len(fake.records) == 6


def test_retries_and_lost_response_do_not_duplicate(fake, key_dir, tmp_path):
    fake.script = [
        {"status": 429, "headers": {"Retry-After": "0"},
         "body": {"error": {"code": "write_path_overloaded", "message": "write path concurrency limit reached",
                            "category": "overloaded", "request_id": "r"}}},
        {"status": 503, "body": {"status": "unavailable", "error": "db"}},
        {"drop_after_commit": True},
    ]
    code, report = run(fake, key_dir, tmp_path, *PERIOD, "--batch-size", "3")
    assert code == EXIT_OK and report["rows_sent"] == 6
    assert report["retries"]["http_429"] == 1 and report["retries"]["http_503"] == 1
    assert sum(v for k, v in report["retries"].items() if k.startswith("transport_")) == 1
    # The batch whose response was lost was committed once and replayed on retry.
    assert report["replayed"] == 3 and report["created"] == 3
    assert fake.writes == 6 and len(fake.records) == 6


def test_abort_then_resume(fake, key_dir, tmp_path):
    outage = {"status": 502, "body": {"error": {"code": "dependency_failure", "message": "m",
                                                "category": "dependency_failure", "request_id": "r"}}}
    original_batch = fake._batch
    calls = {"n": 0}

    def flaky(path, headers, raw):
        calls["n"] += 1
        if calls["n"] >= 2:
            return outage["status"], outage["body"]
        return original_batch(path, headers, raw)
    fake._batch = flaky
    code, report = run(fake, key_dir, tmp_path, *PERIOD, "--batch-size", "2", "--max-attempts", "2")
    assert code == EXIT_ABORTED and report["status"] == "aborted" and report["rows_sent"] == 2
    saved = json.loads((tmp_path / "ckpt.json").read_text())
    assert not saved["completed"] and saved["records_done"] == 2
    fake._batch = original_batch
    code, report = run(fake, key_dir, tmp_path, *PERIOD, "--batch-size", "2")
    assert code == EXIT_OK and report["status"] == "completed" and report["rows_sent"] == 6
    assert report["resumed_from"] == {"file_index": 0, "records_done": 2}
    assert fake.writes == 6 and len(fake.records) == 6


def test_server_side_rejection_isolated(fake, key_dir, tmp_path):
    fake.tables["api_requests"] = {**fake.tables["api_requests"],
                                   "route": {"type": "string", "nullable": False,
                                             "enum": ["/v2/collections/debit", "/v2/transactions/status",
                                                      "/v2/payouts/credit", "/v2/accounts/balance"]}}
    code, report = run(fake, key_dir, tmp_path, *PERIOD, "--strict")
    assert code == EXIT_REJECTED
    assert report["rejected_server"] == {"invalid_value:route": 1}
    assert report["rows_sent"] == 5 and len(fake.records) == 5
    assert "log-req-0008" not in {oid for _, oid in fake.records}


def test_csv_mapping_with_hashed_ids(fake, key_dir, tmp_path):
    code, report = run(fake, key_dir, tmp_path, mapping="api_requests.csv.mapping.json",
                       inputs=[EXAMPLES / "sample_access_log.csv"])
    assert code == EXIT_OK and report["rows_sent"] == 3
    assert report["rejected_local"] == {"missing_required:key_id": 1, "invalid_int:response_status": 1}
    ids = [oid for _, oid in fake.records]
    assert len(set(ids)) == 3 and all(i.startswith("log-") for i in ids)


def test_missing_pseudonym_key_and_missing_confirm(fake, key_dir, tmp_path):
    code, _ = run(fake, key_dir, tmp_path, env={})
    assert code == EXIT_CONFIG and not fake.requests
    code = main(["--mapping", str(EXAMPLES / "api_requests.mapping.yaml"), "--tenant-id", TENANT,
                 "--input", str(EXAMPLES / "sample_access_log.jsonl"), "--ingestion-url", fake.base_url,
                 "--auth", "static"], environ={**ENV, "INCIDENT_LOADER_TOKEN": "static-test-token"})
    assert code == EXIT_CONFIG and not fake.requests


def test_static_token_and_bad_token(fake, key_dir, tmp_path):
    base = ["--mapping", str(EXAMPLES / "api_requests.mapping.yaml"), "--tenant-id", TENANT,
            "--input", str(EXAMPLES / "sample_access_log.jsonl"), "--ingestion-url", fake.base_url,
            "--confirm-write", "--auth", "static", "--checkpoint", str(tmp_path / "c.json"),
            "--max-requests-per-second", "1000", *PERIOD]
    assert main(base, environ={**ENV, "INCIDENT_LOADER_TOKEN": "static-test-token"}) == EXIT_OK
    assert len(fake.records) == 6
    code = main([*base, "--restart"], environ={**ENV, "INCIDENT_LOADER_TOKEN": "wrong"})
    assert code == EXIT_ABORTED


def test_dry_run_needs_no_server_or_token(tmp_path, capsys):
    code = main(["--mapping", str(EXAMPLES / "api_requests.mapping.yaml"), "--tenant-id", TENANT,
                 "--input", str(EXAMPLES / "sample_access_log.jsonl"), "--dry-run", "--show-records", "1",
                 "--report", str(tmp_path / "r.json"), *PERIOD], environ=ENV)
    assert code == EXIT_OK
    out = capsys.readouterr().out.strip().splitlines()
    assert len(out) == 1 and json.loads(out[0])["object_id"] == "log-req-0001"
    report = json.loads((tmp_path / "r.json").read_text())
    assert report["mode"] == "dry_run" and report["rows_valid"] == 6 and "checkpoint" not in report


@pytest.mark.parametrize("args", [["--from", "2026-11-27T00:00:00"], ["--batch-size", "501"],
                                  ["--tenant-id", "nope"]])
def test_config_errors(tmp_path, args):
    argv = ["--mapping", str(EXAMPLES / "api_requests.mapping.yaml"), "--tenant-id", TENANT,
            "--input", str(EXAMPLES / "sample_access_log.jsonl"), "--dry-run", *args]
    assert main(argv, environ=ENV) == EXIT_CONFIG
