"""Test and demo provider: returns canned responses, never calls a model.

The file list is chosen by the request's schema name
(`replay.responses_by_schema`, falling back to `replay.responses`); attempt N
reads entry N of that list (the last file repeats). So one configuration can
answer a review run (adaptation_review_v5, then
adaptation_review_correction_v5) and a setup run (tenant_setup_v2, then
tenant_setup_correction_v2). It exists to prove the queue, validation,
correction loop and review plumbing end to end without sending data
anywhere. Proposals record provider `replay`, so a reviewer can see that no
language model produced them.
"""
from __future__ import annotations

from pathlib import Path
import time

from .base import CHECK_SCHEMA_NAME, GenerationResult, Provider, ProviderConfigurationError, ResponseTooLarge


class ReplayProvider(Provider):
    name = "replay"

    def __init__(self, settings):
        super().__init__(settings.model)
        self.settings = settings

    def generate(self, request):
        started = time.monotonic()
        if request.schema_name == CHECK_SCHEMA_NAME:
            return self._check(self.settings.all_files(), started)
        paths = self.settings.files_for(request.schema_name)
        if not paths:
            raise ProviderConfigurationError(f"replay has no response file for schema {request.schema_name}")
        path = Path(paths[min(request.attempt, len(paths)) - 1])
        try:
            data = path.read_bytes()
        except OSError:
            raise ProviderConfigurationError("replay response file is not readable") from None
        if len(data) > request.max_response_bytes:
            raise ResponseTooLarge("replay response exceeds max_response_bytes")
        request.heartbeat()
        return GenerationResult(text=data.decode("utf-8"), provider=self.name, model=self.model,
                                latency_ms=round((time.monotonic() - started) * 1000), usage={},
                                details={"response_file": path.name, "schema_name": request.schema_name})

    def _check(self, paths, started):
        # `--check-provider` cannot be answered by a canned proposal. For replay it proves what
        # can be proved: every configured response file is readable. No model is involved.
        for path in paths:
            try:
                Path(path).read_bytes()
            except OSError:
                raise ProviderConfigurationError("replay response file is not readable") from None
        return GenerationResult(text='{"ok": true}', provider=self.name, model=self.model,
                                latency_ms=round((time.monotonic() - started) * 1000), usage={},
                                details={"response_files_checked": len(paths)})
