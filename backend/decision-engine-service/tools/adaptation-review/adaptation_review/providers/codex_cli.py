"""The original `codex exec` invocation behind the provider interface.

Behaviour is unchanged: same flags, environment isolation, files (stdin.txt,
response.schema.json, response.json, stdout.log, stderr.log), lease heartbeats
from the subprocess poll loop and usage parsed from `turn.completed` events.
Subprocess failures still raise ProcessFailure (safe code runtime_failure).
"""
from __future__ import annotations

import json
import time

from ..schema import canonical
from .base import GenerationResult, Provider, compose_prompt

CODEX_FLAGS = ("exec", "--sandbox", "read-only", "--ephemeral", "--ignore-user-config", "--ignore-rules",
               "--skip-git-repo-check", "--color", "never", "--json")
USAGE_KEYS = ("input_tokens", "cached_input_tokens", "output_tokens", "reasoning_output_tokens")


class CodexCliProvider(Provider):
    name = "codex_cli"

    def __init__(self, config, log=None):
        # The model is whatever the provisioned Codex home selects; the CLI
        # events used here do not report it, so it is recorded as unreported.
        super().__init__("unreported")
        self.config = config
        self.log = log

    def generate(self, request):
        from ..process import codex_environment, run_process  # avoid an import cycle
        directory = request.directory
        schema_path = directory / "response.schema.json"
        if not schema_path.exists():
            schema_path.write_text(canonical(request.schema), encoding="utf-8")
        prompt = compose_prompt(request.instructions, request.bundle, request.correction, request.correction_footer)
        output = directory / "response.json"
        command = [*self.config.codex_command, *CODEX_FLAGS, "--output-schema", str(schema_path), "--output-last-message", str(output), "-"]
        started = time.monotonic()
        text = run_process(command, prompt, directory, codex_environment(self.config), request.timeout_seconds,
                           request.max_response_bytes, request.heartbeat, output, log=self.log, kind="codex",
                           log_limit=self.config.max_log_bytes)
        latency = round((time.monotonic() - started) * 1000)
        usage, events = {}, {}
        for line in (directory / "stdout.log").read_text(encoding="utf-8").splitlines():
            try:
                event = json.loads(line)
            except ValueError:
                continue
            if not isinstance(event, dict):
                continue
            name = event.get("type", "unknown")
            events[name] = events.get(name, 0) + 1
            if name == "turn.completed":
                reported = event.get("usage", {})
                usage = {key: value for key, value in reported.items() if type(value) is int and key in USAGE_KEYS}
        return GenerationResult(text=text, provider=self.name, model=self.model, latency_ms=latency, usage=usage,
                                details={"event_counts": events})
