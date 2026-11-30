import "server-only";

import { Codex } from "@openai/codex-sdk";

import { buildRuleAssistantPrompt } from "./prompt";
import { generatedRuleOutputSchema, parseGeneratedRuleDraft } from "./schema";
import {
  RuleAssistantConfigError,
  RuleAssistantOutputError,
  RuleAssistantRateLimitError,
  RuleAssistantTimeoutError,
  type GeneratedRuleDraft,
  type RuleAssistantInput,
  type RuleAssistantProvider,
} from "./types";

const DEFAULT_TIMEOUT_MS = 30_000;
const DEFAULT_MAX_CONCURRENCY = 2;

let activeRequests = 0;

function parsePositiveInt(value: string | undefined, fallback: number): number {
  const parsed = Number(value);
  return Number.isInteger(parsed) && parsed > 0 ? parsed : fallback;
}

function mapCodexError(error: unknown, timedOut: boolean): Error {
  if (timedOut) {
    return new RuleAssistantTimeoutError(
      "Rule assistant timed out while waiting for Codex."
    );
  }
  if (error instanceof RuleAssistantConfigError || error instanceof RuleAssistantOutputError) {
    return error;
  }

  const message =
    error instanceof Error ? error.message : "Unknown Codex SDK error";
  const lower = message.toLowerCase();

  if (
    lower.includes("enoent") ||
    lower.includes("not found") ||
    lower.includes("login") ||
    lower.includes("unauthorized") ||
    lower.includes("authentication") ||
    lower.includes("401")
  ) {
    return new RuleAssistantConfigError(
      "Codex CLI is not available or not authenticated. Run `codex login` (or configure an API key) on the server."
    );
  }

  if (
    lower.includes("rate limit") ||
    lower.includes("429") ||
    lower.includes("quota") ||
    lower.includes("usage limit")
  ) {
    return new RuleAssistantRateLimitError(
      "Codex usage limit reached. Please retry shortly."
    );
  }

  return new RuleAssistantOutputError(
    `Rule assistant failed to generate a response: ${message.slice(0, 240)}`
  );
}

export class CodexSdkProvider implements RuleAssistantProvider {
  readonly name = "codex-sdk";

  async generateRule(
    input: RuleAssistantInput,
    externalSignal?: AbortSignal
  ): Promise<GeneratedRuleDraft> {
    const maxConcurrency = parsePositiveInt(
      process.env.RULE_ASSISTANT_MAX_CONCURRENCY,
      DEFAULT_MAX_CONCURRENCY
    );
    if (activeRequests >= maxConcurrency) {
      throw new RuleAssistantRateLimitError(
        "Rule assistant is busy with another request. Please retry in a moment."
      );
    }

    const timeoutMs = parsePositiveInt(
      process.env.RULE_ASSISTANT_TIMEOUT_MS,
      DEFAULT_TIMEOUT_MS
    );

    const controller = new AbortController();
    let timedOut = false;
    const timeoutId = setTimeout(() => {
      timedOut = true;
      controller.abort();
    }, timeoutMs);

    const onExternalAbort = () => controller.abort();
    externalSignal?.addEventListener("abort", onExternalAbort, { once: true });

    activeRequests += 1;
    try {
      const codex = new Codex({
        ...(process.env.OPENAI_API_KEY
          ? { apiKey: process.env.OPENAI_API_KEY }
          : {}),
      });

      const model = process.env.CODEX_RULE_ASSISTANT_MODEL?.trim() || undefined;
      const thread = codex.startThread({
        ...(model ? { model } : {}),
        sandboxMode: "read-only",
        approvalPolicy: "never",
        skipGitRepoCheck: true,
        networkAccessEnabled: false,
        webSearchEnabled: false,
        workingDirectory: process.cwd(),
      });

      const prompt = buildRuleAssistantPrompt(input);
      const turn = await thread.run(prompt, {
        outputSchema: generatedRuleOutputSchema,
        signal: controller.signal,
      });

      const draft = parseGeneratedRuleDraft(turn.finalResponse);
      if (!draft) {
        throw new RuleAssistantOutputError(
          "Codex returned an invalid rule structure."
        );
      }
      return draft;
    } catch (error) {
      throw mapCodexError(error, timedOut);
    } finally {
      activeRequests = Math.max(0, activeRequests - 1);
      clearTimeout(timeoutId);
      externalSignal?.removeEventListener("abort", onExternalAbort);
    }
  }
}
