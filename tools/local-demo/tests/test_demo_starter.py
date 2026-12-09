"""Unit tests of the starter tenant helpers (pure functions and the demo.env update).

Run from the repository root:
    python3 -B -m unittest discover -s tools/local-demo/tests -v
"""

from __future__ import annotations

import contextlib
import ipaddress
import os
import stat
import sys
import tempfile
import unittest
from datetime import datetime, timezone
from pathlib import Path

sys.dont_write_bytecode = True
sys.path.insert(0, str(Path(__file__).resolve().parents[1]))

import demo_starter as starter  # noqa: E402

NOW = datetime(2026, 12, 7, 17, 10, tzinfo=timezone.utc)
DOC_RANGES = [ipaddress.ip_network(n) for n in ("192.0.2.0/24", "198.51.100.0/24", "203.0.113.0/24")]


def preview(blocking: list[str] | None = None) -> dict:
    return {
        "plan": {
            "pack_id": "p", "pack_version": 3, "object_type": "payments",
            "roles": [{"id": "api_key", "label": "API key", "field": "api_key_id"}, {"id": "callback_url", "label": "Callback URL", "field": ""}],
            "rules": [
                {"id": "a", "name": "Rule A", "available": True, "selected": True},
                {"id": "b", "name": "Rule B", "available": False, "selected": True, "unavailable_reason": "Needs a field for: Callback URL."},
            ],
            "definitions": [{"name": "rpk_key_ips", "kind": "seen_value_set", "source": "proposed"}],
            "lists": [{"name": "rpk_revoked_api_keys"}],
        },
        "validation": {"waiting": []},
        "importable": not blocking,
        "blocking": blocking or [],
    }


class EnvTest(unittest.TestCase):
    def test_additions_fill_only_missing_keys_with_a_unique_password(self) -> None:
        tokens = iter(["Demo-taken", "Demo-fresh"])
        added = starter.env_additions({"DEMO_ADMIN_A_PASSWORD": "Demo-taken"}, token=lambda: next(tokens))
        self.assertEqual(added, {starter.EMAIL_KEY: starter.DEFAULT_EMAIL, starter.PASSWORD_KEY: "Demo-fresh"})
        self.assertEqual(starter.env_additions({starter.EMAIL_KEY: "x@demo.local", starter.PASSWORD_KEY: "Demo-1"}), {})

    def test_ensure_env_appends_once_and_keeps_the_file_private(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            path = Path(tmp) / "demo.env"
            path.write_text("# header\nDEMO_PORT=8098\nDEMO_ADMIN_A_PASSWORD=Demo-a\n", encoding="utf-8")
            os.chmod(path, 0o600)
            added = starter.ensure_env(path)
            self.assertEqual(added, [starter.EMAIL_KEY, starter.PASSWORD_KEY])
            text = path.read_text(encoding="utf-8")
            self.assertTrue(text.startswith("# header\nDEMO_PORT=8098\nDEMO_ADMIN_A_PASSWORD=Demo-a\n"))
            self.assertEqual(stat.S_IMODE(path.stat().st_mode), 0o600)
            self.assertEqual(starter.ensure_env(path), [])
            self.assertEqual(path.read_text(encoding="utf-8"), text)

    def test_users_and_password(self) -> None:
        env = {starter.EMAIL_KEY: "Admin.Starter@demo.local", starter.PASSWORD_KEY: "Demo-s"}
        self.assertEqual(starter.users(env), [("Admin.Starter@demo.local", "Starter payments Admin", "tenant_admin")])
        self.assertEqual(starter.password(env, "admin.starter@demo.local"), "Demo-s")
        self.assertIsNone(starter.password(env, "someone@demo.local"))
        with self.assertRaises(starter.DemoError):
            starter.users({})


class TrafficTest(unittest.TestCase):
    def test_records_match_the_data_model_and_use_documentation_addresses(self) -> None:
        fields = {f.name for f in starter.SPEC.tables[0].fields}
        traffic = starter.Traffic(seed=3)
        for record in traffic.recent(NOW, 50):
            self.assertEqual(set(record) - {"object_id"}, fields)
            self.assertTrue(any(ipaddress.ip_address(record["client_ip"]) in n for n in DOC_RANGES))
            self.assertGreater(record["amount"], 0)
            self.assertEqual(record["beneficiary_account"] is None, record["transaction_type"] == "collection")
        times = [r["created_at"] for r in starter.Traffic(seed=3).recent(NOW, 10)]
        self.assertEqual(times, sorted(times))

    def test_deterministic_per_seed(self) -> None:
        self.assertEqual(starter.Traffic(seed=9).recent(NOW, 5), starter.Traffic(seed=9).recent(NOW, 5))

    def test_due_carries_fractions_at_the_configured_rate(self) -> None:
        traffic = starter.Traffic(seed=1, rate=0.2)
        counts = [len(traffic.due(NOW, 0.5)) for _ in range(40)]
        self.assertEqual(sum(counts), 4)
        self.assertTrue(all(c <= 1 for c in counts))

    def test_spec_has_no_rules_or_statistics(self) -> None:
        self.assertFalse(hasattr(starter.SPEC, "rules"))
        self.assertEqual(starter.SPEC.links, [])
        self.assertEqual(starter.SPEC.trigger, starter.TABLE)


class ImportTest(unittest.TestCase):
    def test_import_body_takes_the_mapping_and_available_rules(self) -> None:
        self.assertEqual(starter.import_body(preview()), {
            "pack_version": 3, "object_type": "payments",
            "roles": {"api_key": "api_key_id", "callback_url": ""}, "rules": [{"id": "a"}]})

    def test_import_key_is_stable_per_tenant_and_command(self) -> None:
        body = starter.import_body(preview())
        key = starter.import_key("t1", body)
        self.assertEqual(key, starter.import_key("t1", dict(reversed(list(body.items())))))
        self.assertNotEqual(key, starter.import_key("t2", body))
        self.assertNotEqual(key, starter.import_key("t1", {**body, "rules": []}))

    def test_plan_summary_names_unavailable_rules_and_blockers(self) -> None:
        lines = starter.plan_summary(preview(["Rule A does not validate"]))
        text = "\n".join(lines)
        self.assertIn("Callback URL             -> (not mapped)", text)
        self.assertIn("Rule B: unavailable (Needs a field for: Callback URL.)", text)
        self.assertIn("rules: 1 available, 1 unavailable", text)
        self.assertIn("list rpk_revoked_api_keys: created empty at apply", text)
        self.assertIn("blocking: Rule A does not validate", text)

    def test_cli_requires_a_pack(self) -> None:
        with self.assertRaises(SystemExit):
            with open(os.devnull, "w") as sink, contextlib.redirect_stderr(sink):
                starter.main([])


if __name__ == "__main__":
    unittest.main()
