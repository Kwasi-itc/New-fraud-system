"""Model providers for the adaptation worker (one per deployment)."""
from __future__ import annotations

from .base import (GenerationRequest, GenerationResult, MalformedOutput, Provider, ProviderAuthError,
                   ProviderConfigurationError, ProviderError, ProviderRateLimited, ProviderRefusal, ProviderTimeout,
                   ProviderTransportError, ResponseTooLarge, TruncatedOutput, compose_prompt, compose_user_content)


def build_provider(config, log=None):
    """Construct the configured provider; raises ProviderConfigurationError early."""
    from .settings import RetrySettings
    retry = config.retry or RetrySettings()
    if config.provider == "codex_cli":
        from .codex_cli import CodexCliProvider
        return CodexCliProvider(config, log)
    if config.provider == "bedrock":
        from .bedrock import BedrockProvider
        return BedrockProvider(config.bedrock, retry, log)
    if config.provider == "openrouter":
        from .openrouter import OpenRouterProvider
        return OpenRouterProvider(config.openrouter, retry, log)
    if config.provider == "replay":
        from .replay import ReplayProvider
        return ReplayProvider(config.replay)
    raise ProviderConfigurationError("unknown provider")


__all__ = ["build_provider", "GenerationRequest", "GenerationResult", "Provider", "ProviderError", "ProviderAuthError",
           "ProviderRateLimited", "ProviderTimeout", "ProviderRefusal", "MalformedOutput", "TruncatedOutput", "ResponseTooLarge",
           "ProviderTransportError", "ProviderConfigurationError", "compose_prompt", "compose_user_content"]
