"""Offline contract checks. No database, AWS access or credentials required."""
import argparse
from contextlib import redirect_stderr
from datetime import timedelta
import io
import json
import os
from pathlib import Path
import unittest
from unittest.mock import Mock, patch

import qualify_rds as q
import rds


class QualificationTest(unittest.TestCase):
    def setUp(self):
        self.args = argparse.Namespace(writer="writer", reader="reader", region="test", profile="test",
                                       min_minutes=2, target_tps=80, max_e2e_ms=500, max_decision_ms=400,
                                       max_pool_wait_ms=20, max_queue_s=30, max_cpu=75,
                                       min_memory_mib=500, min_storage_gib=10, max_lag_s=2,
                                       writer_connections=80, reader_connections=10,
                                       summary=Mock(), database_url_file=Path("writer.uri"),
                                       timeout_s=90, max_gap_s=4)
        self.summary = dict(started_at="2026-12-16T09:00:01Z", ended_at="2026-12-16T09:03:30Z",
                            errors=0, requests=18000, tps=90, samples=90, decision_p95_ms=140, e2e_p95_ms=200,
                            replicas={"api1": dict(empty_acquires=5, pool_wait_ms=10)},
                            queues={"rollup": dict(peak_age_s=2)}, last_sample_due=[dict(due=0)], gaps=[])
        self.summary["endpoint_sha256"] = q.hashlib.sha256(b"writer.example:5432").hexdigest()
        self.args.summary.read_text.side_effect = lambda **kw: json.dumps(self.summary)
        self.db = dict(DBInstanceIdentifier="writer", DbiResourceId="db-test", Engine="postgres",
                       DBInstanceStatus="available", MultiAZ=True, BackupRetentionPeriod=1,
                       AvailabilityZone="az1", Endpoint=dict(Address="writer.example", Port=5432))
        self.reader = dict(self.db, DBInstanceIdentifier="reader", ReadReplicaSourceDBInstanceIdentifier="writer")
        self.missing = False

    def aws(self, args, service, command, flag, value, *rest):
        if (service, command) == ("rds", "describe-db-instances"):
            return {"DBInstances": [self.db if value == "writer" else self.reader]}
        self.assertEqual((service, command), ("cloudwatch", "get-metric-data"))
        self.assertEqual(q.utc(rest[1]), q.utc("2026-12-16T09:01:00Z"))
        self.assertEqual(q.utc(rest[3]), q.utc(rest[1])+timedelta(minutes=2))
        data = []
        for query in json.loads(value):
            metric = query["MetricStat"]["Metric"]["MetricName"]
            number = {"FreeableMemory": 1 << 30, "FreeStorageSpace": 12 << 30}.get(metric, 1)
            data.append(dict(Id="m"+metric, StatusCode="Complete", Values=[number, number],
                             Timestamps=[rest[1], "2026-12-16T09:02:00Z"]))
        if self.missing:
            data[0]["Values"].pop()
        return {"MetricDataResults": data}

    def test_size_and_thresholds(self):
        with patch.object(q, "aws", self.aws):
            self.assertTrue(q.size(self.args)["bounds_met"])
            with patch.dict(self.summary, dict(queues={}, last_sample_due=[])):
                self.assertTrue(q.size(self.args)["bounds_met"])
            for key in ("errors", "decision_p95_ms", "e2e_p95_ms"):
                with patch.dict(self.summary, {key: 999}):
                    self.assertFalse(q.size(self.args)["bounds_met"])
            self.args.target_tps = 95
            self.assertFalse(q.size(self.args)["bounds_met"])

    def test_reject_unrelated_reader_missing_coverage_and_single_az(self):
        with patch.object(q, "aws", self.aws):
            for obj, change in [(self.reader, dict(ReadReplicaSourceDBInstanceIdentifier="other")),
                                (self.db, dict(MultiAZ=False)), (self.summary, dict(gaps=["missing"])),
                                (self.summary, dict(samples=1)), (self.summary, dict(endpoint_sha256="wrong")),
                                (self.summary, dict(ended_at="2026-12-16T09:02:59Z"))]:
                with patch.dict(obj, change), self.assertRaises(ValueError):
                    q.size(self.args)
            self.missing = True
            with self.assertRaises(ValueError):
                q.size(self.args)

    def watch(self, after_zone, max_gap):
        self.args.max_gap_s = max_gap
        params = ("writer.example", 5432, "db", "user", "secret", "ca", {})
        changed = dict(self.db, AvailabilityZone=after_zone)
        with patch.object(q, "read_private_url"), patch.object(q, "connection", return_value=params), \
                patch.object(q, "probe", side_effect=["a", None, "b", "b"]), \
                patch.object(q, "aws", side_effect=[{"DBInstances": [self.db]}, {"DBInstances": [changed]}]), \
                patch.object(q.time, "sleep"), patch.object(q.time, "monotonic", side_effect=[0, 0, 1, 1, 3, 3, 100]), \
                redirect_stderr(io.StringIO()):
            return q.watch(self.args, None)

    def test_same_instance_requires_zone_change_and_recovery(self):
        self.assertTrue(self.watch("az2", 4)["bounds_met"])
        self.assertFalse(self.watch("az2", 2)["bounds_met"])
        with self.assertRaises(ValueError):
            self.watch("az1", 4)

    def launch(self, reader=None, budget=None):
        argv = ["rds.py", "check", "--database-url-file", "writer"]
        if reader:
            argv.extend(["--reporting-database-url-file", "reader"])
        if budget:
            argv.extend(["--reporting-connection-budget", budget])
        uris = ["postgres://app:test@writer.example/fraud?sslrootcert=ca.pem", reader]
        with patch("sys.argv", argv), patch.object(rds, "read_private_url", side_effect=uris), \
                patch.object(Path, "is_file", return_value=True), patch.object(os, "execvpe") as launch, \
                patch.dict(os.environ, FRAUD_REPORTING_URL="unexpected"), redirect_stderr(io.StringIO()):
            rds.main()
            return launch.call_args.args[2]

    def test_reader_requires_distinct_endpoint_role_and_budget(self):
        self.assertFalse(self.launch()["FRAUD_REPORTING_URL"])
        uri = "postgres://reports:test@reader.example/fraud?pool_max_conns=3"
        env = self.launch(uri, "6")
        self.assertIn("@reader.example:5432/fraud?", env["FRAUD_REPORTING_URL"])
        self.assertIn("sslmode=verify-full", env["FRAUD_REPORTING_URL"])
        self.assertEqual(env["FRAUD_REPORTING_MAX_CONNS"], "3")
        self.assertEqual(env["EC2_REPORTING_CONNECTION_BUDGET"], "6")
        for invalid in (uri.replace("reader", "writer"), uri.replace("fraud", "other"),
                        uri.replace("reports", "app"), uri+"&sslmode=disable", uri.replace("=3", "=0")):
            with self.assertRaises(SystemExit):
                self.launch(invalid, "6")
        with self.assertRaises(SystemExit):
            self.launch(uri)


if __name__ == "__main__":
    unittest.main()
