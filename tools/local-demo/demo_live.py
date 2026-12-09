"""Outage handling, status file and pid file of `demo.sh live` (standard library only).

Why this exists: on 2026-12-07 the generator stopped after 13 consecutive `POST /oauth/token 401`.
The client assertion is signed on the HOST (backend/auth-service/scripts/client-proof.mjs: iat = host
now, exp = iat + 60 s) and verified inside the Docker VM with a 5 s leeway
(backend/platform-auth/client_keys.go, VerifyClientAssertion). After the laptop slept, the host clock
ran minutes ahead of the Docker VM clock, so every proof was refused with `invalid_client` (the token
endpoint answers that for every denial cause). The old loop stopped after 20 failed decisions. Now an
outage is a degraded state: new submissions pause, a retry is attempted with exponential backoff,
the clock difference read from the gateway's Date header is reported, and the generator gives up
only after a configurable period of continuous failure or on an error that retrying cannot fix.

States:
  running   every generated record is submitted (bounded by MAX_IN_FLIGHT; extra records are dropped).
  degraded  generated records are dropped, not queued, so no backlog builds up and nothing replays a
            burst after recovery; one record at a time is let through as a retry ("probe") when the
            backoff delay has passed. Backoff: 1 s doubling to a cap of 60 s, each delay jittered
            down to half (so several generators do not retry in lockstep).
  stopped   Ctrl-C / SIGTERM, --duration reached, or give-up.

Give-up: immediately on a non-healable failure (see `classify`), otherwise when the generator has been
degraded continuously for --give-up-after minutes (0 = never).
"""

from __future__ import annotations

import json
import os
import random
import subprocess
import threading
import time
from dataclasses import dataclass
from datetime import datetime, timezone
from pathlib import Path
from typing import Any, Callable

from demo_http import ClientConfigError, DemoError, HttpError, TokenExchangeError, TransportError

UTC = timezone.utc
BACKOFF_BASE_SECONDS = 1.0
BACKOFF_CAP_SECONDS = 60.0
REMIND_EVERY_SECONDS = 300.0
MAX_IN_FLIGHT = 64
STATUS_MIN_INTERVAL_SECONDS = 2.0


# --- classification ----------------------------------------------------------------------------

@dataclass(frozen=True)
class Failure:
    kind: str
    healable: bool
    summary: str

    def line(self) -> str:
        return f"{self.kind}: {self.summary}"


def _short(text: str, limit: int = 300) -> str:
    text = " ".join(text.split())
    return text if len(text) <= limit else text[:limit] + "..."


def classify(exc: BaseException) -> Failure:
    """Healable: the same request can succeed later without anyone changing the demo's configuration.

    Non-healable (the generator gives up at once):
      * ClientConfigError: the client key directory or its files are missing, or the proof script fails.
      * token endpoint 400 (invalid_scope / invalid_request): the client asks for something it is not allowed.
      * service 403: the token lacks a scope for the call, or the tenant is not permitted (an authorization
        decision, not an outage).
      * service 404: the tenant, table or route does not exist (nginx answers 404 for unknown /services/
        paths from its static config; a restarting upstream gives 502 instead).
      * service 400/422 and other 4xx not listed below: the API rejects the request the generator built,
        which it would build the same way again.
      * any non-DemoError exception: a bug in the generator.
    Healable (degraded state, backoff, give-up only after --give-up-after):
      * token endpoint 401 invalid_client: clock skew (named when the Date header shows it), or a client or
        key deactivated by an administrator (cannot be told apart from the response; seed re-registers keys).
      * service 401 after one re-authentication.
      * 408, 409, 425, 429 and every 5xx, from the token endpoint or a service.
      * TransportError: connection refused/reset, timeout, broken response (a container being recreated).
      * other DemoError (for example a proof script timeout).
    Missing tenant state in .local/demo/state.json is detected before the loop starts and stops the
    command with the seed hint."""
    if isinstance(exc, ClientConfigError):
        return Failure("client_configuration", False, _short(str(exc)))
    if isinstance(exc, TokenExchangeError):
        detail = _short(exc.body, 200)
        if exc.status == 401:
            cause = exc.skew_note or "clock skew beyond 5 s, or the client or its key was deactivated"
            return Failure("token_rejected", True, f"token endpoint refused the client proof (HTTP 401 {detail}); {cause}")
        if exc.status in (408, 409, 425, 429) or exc.status >= 500:
            return Failure("token_endpoint_unavailable", True, f"token endpoint HTTP {exc.status} {detail}")
        return Failure("token_request_invalid", False, f"token endpoint HTTP {exc.status} {detail}")
    if isinstance(exc, HttpError):
        if exc.status == 401:
            return Failure("unauthorized", True, _short(str(exc)))
        if exc.status == 403:
            return Failure("forbidden", False, _short(str(exc)))
        if exc.status == 404:
            return Failure("not_found", False, _short(str(exc)))
        if exc.status in (408, 409, 425, 429) or exc.status >= 500:
            return Failure("service_unavailable", True, _short(str(exc)))
        return Failure("request_rejected", False, _short(str(exc)))
    if isinstance(exc, TransportError):
        return Failure("connection", True, _short(str(exc)))
    if isinstance(exc, DemoError):
        return Failure("error", True, _short(str(exc)))
    return Failure("generator_bug", False, _short(f"{type(exc).__name__}: {exc}"))


# --- backoff -------------------------------------------------------------------------------------

def backoff_ceiling(attempt: int, base: float = BACKOFF_BASE_SECONDS, cap: float = BACKOFF_CAP_SECONDS) -> float:
    """The longest wait before retry number `attempt` (0-based): base, 2*base, 4*base, ... capped."""
    return min(cap, base * (2 ** min(attempt, 32)))


def backoff_delay(attempt: int, rng: random.Random, base: float = BACKOFF_BASE_SECONDS,
                  cap: float = BACKOFF_CAP_SECONDS) -> float:
    ceiling = backoff_ceiling(attempt, base, cap)
    return ceiling * (0.5 + 0.5 * rng.random())


def format_duration(seconds: float) -> str:
    seconds = int(max(0, seconds))
    hours, rest = divmod(seconds, 3600)
    minutes, secs = divmod(rest, 60)
    return f"{hours}h{minutes:02d}m{secs:02d}s" if hours else f"{minutes}m{secs:02d}s"


# --- the state machine ---------------------------------------------------------------------------

@dataclass(frozen=True)
class Ticket:
    """Permission to submit one record. `probe` marks the single retry let through while degraded."""
    probe: bool


class LiveController:
    """Thread-safe degraded-state machine. Workers report each submission's outcome with the ticket
    they were admitted with; the generation loop calls `admit` per record and `tick` per loop turn.
    `emit` prints one line; `clock` is monotonic seconds; `wall` is epoch seconds (status file only)."""

    def __init__(self, give_up_after: float, emit: Callable[[str], None], clock: Callable[[], float] = time.monotonic,
                 wall: Callable[[], float] = time.time, rng: random.Random | None = None,
                 skew_note: Callable[[], str | None] = lambda: None, skew_seconds: Callable[[], float | None] = lambda: None,
                 remind_every: float = REMIND_EVERY_SECONDS, max_in_flight: int = MAX_IN_FLIGHT) -> None:
        self.give_up_after = give_up_after
        self.emit = emit
        self.clock = clock
        self.wall = wall
        self.rng = rng or random.Random()
        self.skew_note = skew_note
        self.skew_seconds = skew_seconds
        self.remind_every = remind_every
        self.max_in_flight = max_in_flight
        self._lock = threading.Lock()
        self.state = "running"
        self.since_wall = wall()
        self.started_wall = self.since_wall
        self.stop_reason: str | None = None
        self.decisions = 0
        self.failures = 0
        self.skipped_total = 0
        self.dropped_overload = 0
        self.last_decision_wall: float | None = None
        self.last_error: str | None = None
        self.in_flight = 0
        self.transitions = 0
        # Current degraded episode.
        self._first_failure: Failure | None = None
        self._degraded_at = 0.0
        self._attempt = 0
        self._next_probe_at = 0.0
        self._probe_in_flight = False
        self._episode_skipped = 0
        self._episode_failed = 0
        self._last_remind = 0.0

    # Generation side --------------------------------------------------------------------------
    def admit(self) -> Ticket | None:
        with self._lock:
            if self.stop_reason:
                return None
            if self.state == "running":
                if self.in_flight >= self.max_in_flight:
                    self.dropped_overload += 1
                    return None
                self.in_flight += 1
                return Ticket(probe=False)
            now = self.clock()
            if self._probe_in_flight or now < self._next_probe_at:
                self._episode_skipped += 1
                self.skipped_total += 1
                return None
            self._probe_in_flight = True
            self.in_flight += 1
            return Ticket(probe=True)

    def tick(self) -> None:
        with self._lock:
            if self.state != "degraded" or self.stop_reason:
                return
            now = self.clock()
            if self.give_up_after > 0 and now - self._degraded_at >= self.give_up_after:
                self._give_up(f"failing continuously for {format_duration(now - self._degraded_at)} "
                              f"(--give-up-after {self.give_up_after / 60:g} min); first error {self._first_failure.line()}")
                return
            if now - self._last_remind >= self.remind_every:
                self._last_remind = now
                wait = max(0.0, self._next_probe_at - now)
                self.emit(f"STILL DEGRADED for {format_duration(now - self._degraded_at)}: {self._first_failure.kind}; "
                          f"{self._attempt} retries failed, next in {wait:.0f} s; {self._episode_skipped} generated "
                          f"records skipped{self._skew_suffix()}")

    # Worker side ------------------------------------------------------------------------------
    def succeeded(self, ticket: Ticket) -> None:
        with self._lock:
            self.in_flight -= 1
            self.decisions += 1
            self.last_decision_wall = self.wall()
            if self.state == "degraded":
                duration = self.clock() - self._degraded_at
                self.emit(f"RECOVERED after {format_duration(duration)}: {self._attempt} failed retries, "
                          f"{self._episode_failed} failed requests in total, {self._episode_skipped} generated "
                          f"records skipped while degraded")
                self.state = "running"
                self.since_wall = self.wall()
                self.transitions += 1

    def failed(self, ticket: Ticket, exc: BaseException) -> Failure:
        failure = classify(exc)
        with self._lock:
            self.in_flight -= 1
            self.failures += 1
            self.last_error = failure.line()
            if not failure.healable:
                self._give_up(f"non-healable error, retrying cannot fix it: {failure.line()}")
                return failure
            now = self.clock()
            if self.state == "running":
                self.state = "degraded"
                self.since_wall = self.wall()
                self.transitions += 1
                self._first_failure = failure
                self._degraded_at = now
                self._last_remind = now
                self._attempt = 0
                self._episode_skipped = 0
                self._episode_failed = 1
                self._probe_in_flight = False
                self._next_probe_at = now + backoff_delay(0, self.rng)
                limit = f"giving up after {self.give_up_after / 60:g} min" if self.give_up_after > 0 else "never giving up"
                self.emit(f"DEGRADED: {failure.line()}{self._skew_suffix()}; pausing new submissions, retrying with "
                          f"backoff ({BACKOFF_BASE_SECONDS:g} s doubling to {BACKOFF_CAP_SECONDS:g} s), {limit}")
                return failure
            self._episode_failed += 1
            if ticket.probe:
                # Only a failed retry lengthens the wait; requests already in flight when the outage began
                # fail on their own schedule and say nothing new.
                self._probe_in_flight = False
                self._attempt += 1
                self._next_probe_at = now + backoff_delay(self._attempt, self.rng)
            return failure

    # Shared -----------------------------------------------------------------------------------
    def stop(self, reason: str) -> None:
        with self._lock:
            if not self.stop_reason:
                self.stop_reason = reason

    def _give_up(self, reason: str) -> None:
        if not self.stop_reason:
            self.stop_reason = f"giving up: {reason}"
            self.state = "stopped"
            self.since_wall = self.wall()
            self.transitions += 1
            self.emit(f"GIVING UP: {reason}")

    def _skew_suffix(self) -> str:
        note = self.skew_note()
        return f"; {note}" if note else ""

    def snapshot(self) -> dict[str, Any]:
        with self._lock:
            skew = self.skew_seconds()
            return {"pid": os.getpid(), "state": self.state, "since": _iso(self.since_wall),
                    "started_at": _iso(self.started_wall), "last_decision_at": _iso(self.last_decision_wall),
                    "decisions": self.decisions, "failures": self.failures, "skipped_while_degraded": self.skipped_total,
                    "dropped_overload": self.dropped_overload, "in_flight": self.in_flight,
                    "skew_seconds": None if skew is None else round(skew, 1), "last_error": self.last_error,
                    "stop_reason": self.stop_reason, "give_up_after_minutes": self.give_up_after / 60,
                    "updated_at": _iso(self.wall())}


def _iso(epoch: float | None) -> str | None:
    if epoch is None:
        return None
    return datetime.fromtimestamp(epoch, UTC).isoformat(timespec="seconds").replace("+00:00", "Z")


# --- status and pid files ------------------------------------------------------------------------

class StatusFile:
    """A small JSON file the generator rewrites atomically at most every few seconds (and on every state
    change), read by `demo.sh live-status`."""

    def __init__(self, path: Path, clock: Callable[[], float] = time.monotonic,
                 min_interval: float = STATUS_MIN_INTERVAL_SECONDS) -> None:
        self.path = path
        self.clock = clock
        self.min_interval = min_interval
        self._last_write: float | None = None
        self._last_transitions = -1

    def maybe_write(self, controller: LiveController) -> bool:
        now = self.clock()
        if (self._last_write is not None and controller.transitions == self._last_transitions
                and now - self._last_write < self.min_interval):
            return False
        self.write(controller.snapshot())
        self._last_write, self._last_transitions = now, controller.transitions
        return True

    def write(self, snapshot: dict[str, Any]) -> None:
        self.path.parent.mkdir(parents=True, exist_ok=True)
        temp = self.path.with_name(f".{self.path.name}.{os.getpid()}.tmp")
        temp.write_text(json.dumps(snapshot, indent=2, sort_keys=True) + "\n", encoding="utf-8")
        os.replace(temp, self.path)


def process_command(pid: int) -> str | None:
    """The command line of a live process, or None when no such process exists."""
    try:
        os.kill(pid, 0)
    except ProcessLookupError:
        return None
    except PermissionError:
        pass
    result = subprocess.run(["ps", "-p", str(pid), "-o", "command="], capture_output=True, text=True, check=False)
    command = result.stdout.strip()
    return command or None


def is_generator(command: str | None) -> bool:
    """True for `... demo.py live [options]` (not `live-status` or any other subcommand)."""
    if not command or "demo.py" not in command:
        return False
    args = command.split("demo.py", 1)[1].split()
    return bool(args) and args[0] == "live"


def running_generator_pid(pid_file: Path) -> int | None:
    """The pid recorded in the pid file when that process is alive and is a live generator."""
    try:
        pid = int(pid_file.read_text().strip())
    except (OSError, ValueError):
        return None
    return pid if is_generator(process_command(pid)) else None


def find_generators() -> list[int]:
    """Every running live generator, pid file or not (for example one started by an older version)."""
    result = subprocess.run(["ps", "-axo", "pid=,command="], capture_output=True, text=True, check=False)
    pids = []
    for line in result.stdout.splitlines():
        pid, _, command = line.strip().partition(" ")
        if pid.isdigit() and int(pid) != os.getpid() and is_generator(command):
            pids.append(int(pid))
    return pids


class PidFile:
    """Records the generator's pid for `live-status` / `live-stop`; refuses a second generator."""

    def __init__(self, path: Path) -> None:
        self.path = path
        self.pid = os.getpid()

    def __enter__(self) -> "PidFile":
        others = sorted({p for p in [running_generator_pid(self.path), *find_generators()] if p and p != self.pid})
        if others:
            raise DemoError(f"a live generator is already running (pid {', '.join(map(str, others))}); stop it with "
                            "`tools/local-demo/demo.sh live-stop` (or `kill PID` for one without a pid file) first")
        self.path.parent.mkdir(parents=True, exist_ok=True)
        temp = self.path.with_name(f".{self.path.name}.{self.pid}.tmp")
        temp.write_text(f"{self.pid}\n", encoding="utf-8")
        os.replace(temp, self.path)
        return self

    def __exit__(self, *exc: Any) -> None:
        try:
            if self.path.read_text().strip() == str(self.pid):
                self.path.unlink()
        except OSError:
            pass


def stdout_path(pid: int) -> str | None:
    """Where the process's stdout goes, when it is a regular file (macOS and Linux, via lsof)."""
    try:
        result = subprocess.run(["lsof", "-a", "-p", str(pid), "-d", "1", "-Fn"], capture_output=True, text=True,
                                check=False, timeout=10)
    except (OSError, subprocess.TimeoutExpired):
        return None
    for line in result.stdout.splitlines():
        if line.startswith("n/") and not line.startswith("n/dev/"):
            return line[1:]
    return None
