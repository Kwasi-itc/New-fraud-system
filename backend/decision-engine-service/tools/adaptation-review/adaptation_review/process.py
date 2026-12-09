"""Bounded child processes with credential separation and lease heartbeats."""
from __future__ import annotations

import json
import os
from pathlib import Path
import signal
import subprocess
import time

from .schema import canonical
from .logging import NullLog, stage


class ProcessFailure(RuntimeError):
    pass


def terminate_tree(process):
    if os.name == "nt":
        try:
            subprocess.run(["taskkill", "/PID", str(process.pid), "/T", "/F"], stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL, check=False, timeout=3)
        except (OSError, subprocess.TimeoutExpired):
            pass
        if process.poll() is None:
            process.kill()
    else:
        try:
            os.killpg(process.pid, signal.SIGKILL)
        except ProcessLookupError:
            pass
    process.wait(timeout=5)


def run_process(command, input_text, directory, environment, timeout, limit, heartbeat, output_path=None, log=None, kind="subprocess", log_limit=None):
    log = log or NullLog()
    directory = Path(directory)
    stdout_path, stderr_path = directory / "stdout.log", directory / "stderr.log"
    stdin_path = directory / "stdin.txt"
    stdin_path.write_text(input_text, encoding="utf-8")
    started = time.monotonic()
    last_heartbeat = started
    kwargs = {"start_new_session": True} if os.name != "nt" else {"creationflags": subprocess.CREATE_NO_WINDOW | subprocess.CREATE_NEW_PROCESS_GROUP}
    log.emit("process.started", kind=kind, executable=Path(command[0]).name, timeout_seconds=timeout,
             response_budget_bytes=limit, log_budget_bytes=log_limit or limit, artifacts=str(directory))
    with stdin_path.open("rb") as stdin, stdout_path.open("wb") as stdout, stderr_path.open("wb") as stderr:
        process = subprocess.Popen(command, stdin=stdin, stdout=stdout, stderr=stderr, cwd=directory, env=environment, shell=False, **kwargs)
        try:
            while process.poll() is None:
                now = time.monotonic()
                if now - started > timeout:
                    log.emit("process.timed_out", kind=kind, elapsed_seconds=round(now-started, 1))
                    raise ProcessFailure("subprocess timed out")
                if any(p.exists() and p.stat().st_size > (log_limit or limit) for p in (stdout_path, stderr_path)) or (output_path and output_path.exists() and output_path.stat().st_size > limit):
                    log.emit("process.output_budget_exceeded", kind=kind)
                    raise ProcessFailure("subprocess output budget exceeded")
                if now - last_heartbeat >= 10:
                    heartbeat()
                    log.emit("process.progress", kind=kind, elapsed_seconds=round(now-started, 1),
                             stdout_bytes=stdout_path.stat().st_size, stderr_bytes=stderr_path.stat().st_size)
                    last_heartbeat = now
                time.sleep(0.1)
        finally:
            if process.poll() is None:
                terminate_tree(process)
    if process.returncode:
        # stderr is retained in restricted artifacts; do not inject transport
        # diagnostics or environment details into model correction prompts.
        log.emit("process.exited", kind=kind, exit_code=process.returncode, elapsed_ms=round((time.monotonic()-started)*1000, 2))
        raise ProcessFailure(f"subprocess exited with status {process.returncode}; inspect restricted stderr.log")
    target = output_path or stdout_path
    if not target.exists() or target.stat().st_size > limit:
        raise ProcessFailure("missing or oversized final response")
    if any(path.stat().st_size > (log_limit or limit) for path in (stdout_path, stderr_path)):
        raise ProcessFailure("subprocess log budget exceeded")
    log.emit("process.completed", kind=kind, exit_code=0, elapsed_ms=round((time.monotonic()-started)*1000, 2),
             response_bytes=target.stat().st_size, stdout_bytes=stdout_path.stat().st_size, stderr_bytes=stderr_path.stat().st_size)
    return target.read_text(encoding="utf-8")


# Model-provider credentials stay with the model call; backend contract
# processes need database and signer settings only.
MODEL_SECRET_VARIABLES = ("CODEX_API_KEY", "OPENROUTER_API_KEY", "AWS_ACCESS_KEY_ID", "AWS_SECRET_ACCESS_KEY", "AWS_SESSION_TOKEN")


def contract_environment():
    return {key: value for key, value in os.environ.items() if key not in MODEL_SECRET_VARIABLES}


def codex_environment(config):
    allowed = ("PATH", "PATHEXT", "SYSTEMROOT", "WINDIR", "COMSPEC", "TEMP", "TMP", "TMPDIR", "SSL_CERT_FILE", "SSL_CERT_DIR")
    env = {key: value for key, value in os.environ.items() if key.upper() in allowed}
    # Deliberately omit DATABASE_URL, model-service signer variables, personal
    # home directories, API tokens for other applications, and proxies.
    env.update({"CODEX_HOME": config.codex_home, "HOME": config.codex_home, "USERPROFILE": config.codex_home,
                "APPDATA": config.codex_home, "LOCALAPPDATA": config.codex_home})
    if os.environ.get("CODEX_API_KEY"):
        env["CODEX_API_KEY"] = os.environ["CODEX_API_KEY"]
    return env


class Processes:
    def __init__(self, config, root, heartbeat, log=None):
        self.config, self.root, self.heartbeat = config, Path(root), heartbeat
        self.contract_calls = 0
        self.log = log or NullLog()
        self.last_generation = None
        self._provider = None

    def contract(self, tenant, candidates=None):
        self.contract_calls += 1
        directory = self.root / f"contract-{self.contract_calls}"
        directory.mkdir(mode=0o700)
        result = run_process(self.config.contract_command, canonical({"tenant_id": tenant, "candidates": candidates or []}),
                             directory, contract_environment(), 45, 2<<20, self.heartbeat, log=self.log, kind="backend_contract")
        return json.loads(result)

    def contract_request(self, payload):
        """Tenant-setup request to the decision contract (statistical overlay
        and feature-set validation; docs/AI_ASSIST_TENANT_SETUP.md)."""
        self.contract_calls += 1
        directory = self.root / f"contract-{self.contract_calls}"
        directory.mkdir(mode=0o700)
        result = run_process(self.config.contract_command, canonical(payload), directory, contract_environment(), 45, 4<<20,
                             self.heartbeat, log=self.log, kind="backend_contract")
        return json.loads(result)

    def definition_contract(self, payload):
        """Ingestion-owned validation of proposed statistical definitions."""
        if not self.config.definition_contract_command:
            raise ValueError("definition_contract_command is required for tenant setup runs")
        self.contract_calls += 1
        directory = self.root / f"definition-contract-{self.contract_calls}"
        directory.mkdir(mode=0o700)
        result = run_process(self.config.definition_contract_command, canonical(payload), directory, contract_environment(), 45, 1<<20,
                             self.heartbeat, log=self.log, kind="definition_contract")
        return json.loads(result)

    @property
    def provider(self):
        if self._provider is None:
            from .providers import build_provider
            self._provider = build_provider(self.config, self.log)
        return self._provider

    def request_budget(self):
        """Bound on the data part of a prompt: bundle plus one correction context."""
        return self.config.max_bundle_bytes + 2 * self.config.max_response_bytes + 65536

    def generate(self, *, instructions, bundle, schema, schema_name, correction, attempt, correction_footer=None):
        """One model call through the configured provider; returns response JSON text.

        Provider errors propagate (see providers.base); last_generation holds the
        provider/model/latency/usage of the call, including a failed-but-answered call.
        """
        from .providers import GenerationRequest, ProviderError, compose_user_content
        directory = self.root / f"attempt-{attempt}"
        directory.mkdir(mode=0o700)
        (directory / "evidence.json").write_text(canonical(bundle), encoding="utf-8")
        (directory / "response.schema.json").write_text(canonical(schema), encoding="utf-8")
        if correction is not None:
            (directory / "correction.json").write_text(canonical(correction), encoding="utf-8")
        data_bytes = len(compose_user_content(bundle, correction, correction_footer).encode())
        if data_bytes > self.request_budget():
            raise ValueError("model request exceeds max_bundle_bytes plus the correction budget")
        provider = self.provider
        event = "codex" if provider.name == "codex_cli" else "model"
        self.log.emit(event + ".request", attempt=attempt, correction=correction is not None, provider=provider.name,
                      model=provider.model, evidence_bytes=len(canonical(bundle).encode()),
                      prompt_bytes=len(instructions.encode()) + 2 + data_bytes)
        self.last_generation = None
        request = GenerationRequest(instructions=instructions, bundle=bundle, schema=schema, schema_name=schema_name,
                                    correction=correction, attempt=attempt, directory=directory,
                                    max_response_bytes=self.config.max_response_bytes,
                                    timeout_seconds=self.config.codex_timeout_seconds, heartbeat=self.heartbeat,
                                    correction_footer=correction_footer)
        try:
            result = provider.generate(request)
        except ProviderError as error:
            partial = error.generation or {}
            self.last_generation = {"provider": provider.name, "model": provider.model, "latency_ms": None,
                                    "usage": partial.get("usage", {}), "retries": 0, "error_code": error.code}
            self.log.emit(event + ".failed", attempt=attempt, provider=provider.name, error_code=error.code,
                          repairable=error.repairable, usage=self.last_generation["usage"])
            raise
        self.last_generation = result.generator()
        if provider.name != "codex_cli":
            (directory / "response.json").write_text(result.text, encoding="utf-8")
        self.log.emit(event + ".response", attempt=attempt, provider=provider.name, model=result.model,
                      latency_ms=result.latency_ms, retries=result.retries, usage=result.usage,
                      event_counts=result.details.get("event_counts"), response_bytes=len(result.text.encode()))
        return result.text

    @property
    def last_usage(self):
        """Backward-compatible view of the last call's reported usage."""
        return (self.last_generation or {}).get("usage", {})
