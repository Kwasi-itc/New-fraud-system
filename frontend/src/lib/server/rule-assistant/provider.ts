import "server-only";

import { CodexSdkProvider } from "./codex-provider";
import { RuleAssistantConfigError, type RuleAssistantProvider } from "./types";

export function getRuleAssistantProvider(): RuleAssistantProvider {
  const providerName = (
    process.env.RULE_ASSISTANT_PROVIDER?.trim() || "codex-sdk"
  ).toLowerCase();

  switch (providerName) {
    case "codex-sdk":
      return new CodexSdkProvider();
    default:
      throw new RuleAssistantConfigError(
        `Unsupported RULE_ASSISTANT_PROVIDER: ${providerName}`
      );
  }
}
