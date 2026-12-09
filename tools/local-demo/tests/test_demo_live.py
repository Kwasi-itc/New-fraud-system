"""Unit tests of the live generator's outage handling (no network, no Docker).

Run from the repository root (-B: no bytecode caches in the tracked tooling directory):
    python3 -B -m unittest discover -s tools/local-demo/tests -v
"""

from __future__ import annotations

import json
import random
import sys
import tempfile
import unittest
from email.utils import formatdate
from pathlib import Path

sys.dont_write_bytecode = True
sys.path.insert(0, str(Path(__file__).resolve().parents[1]))

import demo_live as live  # noqa: E402
from demo_http import (ClientApi, ClientConfigError, DemoError, HttpError, TokenExchangeError,  # noqa: E402
                       TransportError, clock_skew_seconds, describe_skew)


class FakeClock:
    def __init__(self, start: float = 1000.0) -> None:
        self.now = start

    def __call__(self) -> float:
        return self.now

    def advance(self, seconds: float) -> None:
        self.now += seconds


class FixedRandom(random.Random):
    """random() always 1.0 - epsilon, so a jittered delay equals its ceiling (almost)."""

    def __init__(self, value: float) -> None:
        super().__init__(0)
        self.value = value

    def random(self) -> float:
        return self.value


def controller(clock: FakeClock, lines: list[str], give_up_minutes: float = 30, rng_value: float = 1.0,
               skew_note=lambda: None) -> live.LiveController:
    return live.LiveController(give_up_after=give_up_minutes * 60, emit=lines.append, clock=clock, wall=clock,
                               rng=FixedRandom(rng_value), skew_note=skew_note)


def outage() -> TransportError:
    return TransportError("POST http://localhost/services/decisions/...: [Errno 61] Connection refused")


class BackoffTest(unittest.TestCase):
    def test_ceiling_doubles_from_one_second_to_the_cap(self) -> None:
        self.assertEqual([live.backoff_ceiling(n) for n in range(9)], [1, 2, 4, 8, 16, 32, 60, 60, 60])
        self.assertEqual(live.backoff_ceiling(10_000), 60)

    def test_jitter_stays_between_half_and_the_ceiling(self) -> None:
        rng = random.Random(42)
        for attempt in range(12):
            ceiling = live.backoff_ceiling(attempt)
            for _ in range(50):
                delay = live.backoff_delay(attempt, rng)
                self.assertGreaterEqual(delay, ceiling / 2)
                self.assertLessEqual(delay, ceiling)

    def test_probes_follow_the_backoff_while_failing(self) -> None:
        clock, lines = FakeClock(), []
        c = controller(clock, lines)
        c.failed(c.admit(), outage())
        waits = []
        for _ in range(9):
            start = clock.now
            while (ticket := c.admit()) is None:
                clock.advance(0.5)
            waits.append(clock.now - start)
            c.failed(ticket, outage())
        # First wait follows the entry delay (1 s); then 2, 4, ... up to the 60 s cap.
        self.assertEqual(waits, [1, 2, 4, 8, 16, 32, 60, 60, 60])


class DegradedStateTest(unittest.TestCase):
    def test_enter_and_recover_print_exactly_one_line_each(self) -> None:
        clock, lines = FakeClock(), []
        c = controller(clock, lines)
        in_flight = [c.admit() for _ in range(8)]
        for ticket in in_flight:  # every request in flight fails at once
            c.failed(ticket, outage())
        self.assertEqual(c.state, "degraded")
        self.assertEqual(len(lines), 1)
        self.assertTrue(lines[0].startswith("DEGRADED: connection: "), lines[0])
        skipped = 0
        for _ in range(5):  # records generated before the retry is due are dropped, not queued
            self.assertIsNone(c.admit())
            skipped += 1
        clock.advance(1.0)
        probe = c.admit()
        self.assertTrue(probe.probe)
        self.assertIsNone(c.admit(), "only one retry in flight at a time")
        skipped += 1
        c.failed(probe, outage())
        clock.advance(2.0)
        probe = c.admit()
        clock.advance(4.0)
        c.succeeded(probe)
        self.assertEqual(c.state, "running")
        self.assertEqual(len(lines), 2)
        self.assertEqual(lines[1], f"RECOVERED after 0m07s: 1 failed retries, 9 failed requests in total, "
                                   f"{skipped} generated records skipped while degraded")
        self.assertIsNotNone(c.admit())
        self.assertEqual(c.in_flight, 1)
        self.assertEqual((c.decisions, c.failures), (1, 9))

    def test_reminder_every_five_minutes_while_degraded(self) -> None:
        clock, lines = FakeClock(), []
        c = controller(clock, lines)
        c.failed(c.admit(), outage())
        for _ in range(3000):  # 10 minutes in 0.2 s ticks, retries keep failing
            clock.advance(0.2)
            c.tick()
            if (ticket := c.admit()) is not None:
                c.failed(ticket, outage())
        reminders = [line for line in lines if line.startswith("STILL DEGRADED")]
        self.assertEqual(len(reminders), 2)
        self.assertTrue(reminders[0].startswith("STILL DEGRADED for 5m00s: connection;"), reminders[0])
        self.assertEqual(len([line for line in lines if line.startswith("DEGRADED")]), 1)

    def test_gives_up_after_the_configured_continuous_failure_period(self) -> None:
        clock, lines = FakeClock(), []
        c = controller(clock, lines, give_up_minutes=2)
        c.failed(c.admit(), outage())
        while c.stop_reason is None:
            clock.advance(0.5)
            c.tick()
            if (ticket := c.admit()) is not None:
                c.failed(ticket, outage())
        self.assertAlmostEqual(clock.now - 1000.0, 120.0, delta=0.5)
        self.assertIn("failing continuously for 2m00s", c.stop_reason)
        self.assertTrue(lines[-1].startswith("GIVING UP: "))
        self.assertIsNone(c.admit())

    def test_recovery_resets_the_give_up_clock(self) -> None:
        clock, lines = FakeClock(), []
        c = controller(clock, lines, give_up_minutes=1)
        c.failed(c.admit(), outage())
        clock.advance(50)
        c.succeeded(c.admit())
        c.failed(c.admit(), outage())
        clock.advance(50)
        c.tick()
        self.assertIsNone(c.stop_reason)
        self.assertEqual(c.state, "degraded")

    def test_zero_never_gives_up_on_healable_errors(self) -> None:
        clock, lines = FakeClock(), []
        c = controller(clock, lines, give_up_minutes=0)
        c.failed(c.admit(), outage())
        clock.advance(86400)
        c.tick()
        self.assertIsNone(c.stop_reason)

    def test_non_healable_error_gives_up_immediately(self) -> None:
        for exc in (HttpError("POST", "/services/ingestion/v1/tenants/x/ingest/t", 404, "tenant not found"),
                    HttpError("POST", "/services/decisions/v1/tenants/x/decisions/all", 403, "insufficient_scope"),
                    ClientConfigError("client key directory lacks private.pem")):
            clock, lines = FakeClock(), []
            c = controller(clock, lines)
            c.failed(c.admit(), exc)
            self.assertIsNotNone(c.stop_reason, exc)
            self.assertEqual(len(lines), 1)
            self.assertTrue(lines[0].startswith("GIVING UP: non-healable error"), lines[0])

    def test_skew_is_named_in_the_degraded_line(self) -> None:
        clock, lines = FakeClock(), []
        note = "host clock is 463 s ahead of the server; client proofs are rejected until clocks agree"
        c = controller(clock, lines, skew_note=lambda: note)
        c.failed(c.admit(), TokenExchangeError("/oauth/token", 401, '{"error":"invalid_client"}', note))
        self.assertEqual(len(lines), 1)
        self.assertIn("token_rejected", lines[0])
        self.assertIn("463 s ahead", lines[0])

    def test_overload_drops_records_instead_of_queueing(self) -> None:
        clock, lines = FakeClock(), []
        c = live.LiveController(give_up_after=60, emit=lines.append, clock=clock, wall=clock, max_in_flight=2)
        self.assertIsNotNone(c.admit())
        self.assertIsNotNone(c.admit())
        self.assertIsNone(c.admit())
        self.assertEqual(c.dropped_overload, 1)


class ClassifyTest(unittest.TestCase):
    def test_classification(self) -> None:
        cases = [
            (TokenExchangeError("/oauth/token", 401, '{"error":"invalid_client"}', None), "token_rejected", True),
            (TokenExchangeError("/oauth/token", 429, "", None), "token_endpoint_unavailable", True),
            (TokenExchangeError("/oauth/token", 502, "", None), "token_endpoint_unavailable", True),
            (TokenExchangeError("/oauth/token", 400, '{"error":"invalid_scope"}', None), "token_request_invalid", False),
            (HttpError("POST", "/services/decisions/x", 401, ""), "unauthorized", True),
            (HttpError("POST", "/services/decisions/x", 403, ""), "forbidden", False),
            (HttpError("POST", "/services/decisions/x", 404, ""), "not_found", False),
            (HttpError("POST", "/services/decisions/x", 503, ""), "service_unavailable", True),
            (HttpError("POST", "/services/decisions/x", 409, ""), "service_unavailable", True),
            (HttpError("POST", "/services/decisions/x", 422, ""), "request_rejected", False),
            (outage(), "connection", True),
            (ClientConfigError("missing key"), "client_configuration", False),
            (DemoError("client proof timed out after 30 s"), "error", True),
            (KeyError("outcome"), "generator_bug", False),
        ]
        for exc, kind, healable in cases:
            failure = live.classify(exc)
            self.assertEqual((failure.kind, failure.healable), (kind, healable), exc)


class FakeGateway:
    """Scripted (status, headers, body) answers; records every request."""

    def __init__(self, answers: list[tuple[int, dict[str, str], bytes]]) -> None:
        self.answers = list(answers)
        self.requests: list[tuple[str, str, dict[str, str]]] = []

    def __call__(self, method, url, body=None, headers=None, timeout=60.0):
        self.requests.append((method, url, dict(headers or {})))
        return self.answers.pop(0)


def token_answer(token: str, date: str | None = None) -> tuple[int, dict[str, str], bytes]:
    headers = {"Date": date} if date else {}
    return 200, headers, json.dumps({"access_token": token, "expires_in": 900}).encode()


class ClientApiTest(unittest.TestCase):
    def setUp(self) -> None:
        self.tmp = tempfile.TemporaryDirectory()
        self.key_dir = Path(self.tmp.name)
        for name in ClientApi.KEY_FILES:
            (self.key_dir / name).write_text("x")
        self.proofs = 0

    def tearDown(self) -> None:
        self.tmp.cleanup()

    def prover(self, token_url: str) -> str:
        self.proofs += 1
        return f"proof-{self.proofs}"

    def api(self, gateway: FakeGateway, clock=lambda: 1_000_000.0) -> ClientApi:
        return ClientApi("http://localhost:8098", "tenant", "client", self.key_dir, transport=gateway,
                         prover=self.prover, clock=clock)

    def test_401_drops_the_cached_token_and_reauthenticates_once(self) -> None:
        gateway = FakeGateway([token_answer("t1"), (200, {}, b"{}"), (401, {}, b""), token_answer("t2"), (200, {}, b"{}")])
        api = self.api(gateway)
        api.call("POST", "decisions", "/x")
        api.call("POST", "decisions", "/x")
        auth = [h.get("Authorization") for m, u, h in gateway.requests if "/services/" in u]
        self.assertEqual(auth, ["Bearer t1", "Bearer t1", "Bearer t2"])
        self.assertEqual(self.proofs, 2)

    def test_second_401_raises_and_leaves_no_cached_token(self) -> None:
        gateway = FakeGateway([token_answer("t1"), (401, {}, b""), token_answer("t2"), (401, {}, b"")])
        api = self.api(gateway)
        with self.assertRaises(HttpError) as raised:
            api.call("POST", "decisions", "/x")
        self.assertEqual(raised.exception.status, 401)
        gateway.answers = [token_answer("t3"), (200, {}, b"{}")]
        api.call("POST", "decisions", "/x")
        self.assertEqual(gateway.requests[-1][2]["Authorization"], "Bearer t3")

    def test_failed_exchange_caches_nothing_and_names_the_skew(self) -> None:
        server_now = 1_000_000.0
        gateway = FakeGateway([(401, {"Date": formatdate(server_now, usegmt=True)}, b'{"error":"invalid_client"}')])
        api = self.api(gateway, clock=lambda: server_now + 463)
        with self.assertRaises(TokenExchangeError) as raised:
            api.token()
        self.assertEqual(raised.exception.skew_note,
                         "host clock is 463 s ahead of the server; client proofs are rejected until clocks agree")
        failure = live.classify(raised.exception)
        self.assertTrue(failure.healable)
        self.assertIn("463 s ahead", failure.summary)
        gateway.answers = [token_answer("t1")]
        self.assertEqual(api.token(), "t1")
        self.assertEqual(self.proofs, 2, "a new proof is signed for every exchange")

    def test_missing_key_files_are_a_configuration_error(self) -> None:
        (self.key_dir / "private.pem").unlink()
        api = self.api(FakeGateway([]))
        with self.assertRaises(ClientConfigError):
            api.token()
        self.assertFalse(live.classify(ClientConfigError("x")).healable)


class SkewTest(unittest.TestCase):
    def test_skew_from_date_header(self) -> None:
        server = 1_765_000_000.0
        date = formatdate(server, usegmt=True)
        self.assertAlmostEqual(clock_skew_seconds(date, server + 463.2), 463.2, places=3)
        self.assertAlmostEqual(clock_skew_seconds(date, server - 120), -120, places=3)
        self.assertIsNone(clock_skew_seconds(None, server))
        self.assertIsNone(clock_skew_seconds("not a date", server))

    def test_describe_only_beyond_the_leeway(self) -> None:
        self.assertIsNone(describe_skew(None))
        self.assertIsNone(describe_skew(1.4))
        self.assertIsNone(describe_skew(-4.9))
        self.assertEqual(describe_skew(-90),
                         "host clock is 90 s behind the server; client proofs are rejected until clocks agree")


class FilesTest(unittest.TestCase):
    def test_status_file_is_rate_limited_but_written_on_transitions(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            clock, lines = FakeClock(), []
            c = controller(clock, lines)
            status = live.StatusFile(Path(tmp) / "live-status.json", clock=clock, min_interval=2)
            self.assertTrue(status.maybe_write(c))
            clock.advance(0.5)
            self.assertFalse(status.maybe_write(c))
            c.failed(c.admit(), outage())
            self.assertTrue(status.maybe_write(c), "a state change is written at once")
            data = json.loads((Path(tmp) / "live-status.json").read_text())
            self.assertEqual(data["state"], "degraded")
            self.assertEqual(data["failures"], 1)
            clock.advance(2)
            self.assertTrue(status.maybe_write(c))

    def test_generator_command_detection(self) -> None:
        self.assertTrue(live.is_generator("/usr/bin/python3 /repo/tools/local-demo/demo.py live --scale 1"))
        self.assertFalse(live.is_generator("/usr/bin/python3 /repo/tools/local-demo/demo.py live-status"))
        self.assertFalse(live.is_generator("bash tools/local-demo/demo.sh live"))
        self.assertFalse(live.is_generator(None))

    def test_pid_file_written_and_removed(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            path = Path(tmp) / "live.pid"
            original = live.find_generators
            live.find_generators = lambda: []
            try:
                with live.PidFile(path) as pid_file:
                    self.assertEqual(path.read_text().strip(), str(pid_file.pid))
                self.assertFalse(path.exists())
            finally:
                live.find_generators = original


if __name__ == "__main__":
    unittest.main()
