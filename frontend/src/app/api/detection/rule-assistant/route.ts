import { randomUUID } from "crypto";
import { NextResponse } from "next/server";

import type { ASTNodeDTO } from "@/lib/decision-engine-api";
import { platformSession, privateHeaders } from "@/lib/server/auth";
import { getRuleAssistantProvider } from "@/lib/server/rule-assistant/provider";
import {
  RuleAssistantError,
  type RuleAssistantInput,
  type RuleAssistantMode,
} from "@/lib/server/rule-assistant/types";

const UUID_REGEX =
  /^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$/i;
const MAX_PROMPT_LENGTH = 2000;

type FormulaValidationResponse = {
  valid: boolean;
  model_revision?: string;
  errors: string[];
  warnings?: string[];
};

function fail(status: number, code: string, message: string) {
  return NextResponse.json(
    { error: { code, message } },
    { status, headers: privateHeaders }
  );
}

async function fetchScenarioMetadata(
  baseUrl: string,
  accessToken: string,
  tenantId: string,
  scenarioId: string
): Promise<{ name: string; trigger_object_type: string } | null> {
  const response = await fetch(
    `${baseUrl}/v1/tenants/${encodeURIComponent(tenantId)}/scenarios/${encodeURIComponent(scenarioId)}`,
    {
      headers: {
        Accept: "application/json",
        Authorization: `Bearer ${accessToken}`,
      },
      cache: "no-store",
      signal: AbortSignal.timeout(10_000),
    }
  );
  if (!response.ok) {
    return null;
  }
  const payload = (await response.json()) as {
    scenario?: { name?: string; trigger_object_type?: string };
  };
  if (!payload.scenario?.trigger_object_type) {
    return null;
  }
  return {
    name: payload.scenario.name ?? "Scenario",
    trigger_object_type: payload.scenario.trigger_object_type,
  };
}

async function validateFormulaUpstream(
  baseUrl: string,
  accessToken: string,
  tenantId: string,
  scenarioId: string,
  formula: ASTNodeDTO
): Promise<FormulaValidationResponse> {
  const response = await fetch(
    `${baseUrl}/v1/tenants/${encodeURIComponent(tenantId)}/scenarios/${encodeURIComponent(scenarioId)}/validate-formula`,
    {
      method: "POST",
      headers: {
        Accept: "application/json",
        "Content-Type": "application/json",
        Authorization: `Bearer ${accessToken}`,
      },
      body: JSON.stringify({ formula }),
      cache: "no-store",
      signal: AbortSignal.timeout(10_000),
    }
  );
  if (!response.ok) {
    return {
      valid: false,
      errors: [`Formula validation service returned status ${response.status}.`],
    };
  }
  const body = (await response.json()) as Partial<FormulaValidationResponse>;
  return {
    valid: Boolean(body.valid),
    model_revision: body.model_revision,
    errors: Array.isArray(body.errors) ? body.errors : [],
    warnings: Array.isArray(body.warnings) ? body.warnings : undefined,
  };
}

export async function POST(request: Request) {
  const requestId = randomUUID();
  const startedAt = Date.now();

  const origin = process.env.APP_ORIGIN;
  if (!origin) {
    return fail(503, "origin_unconfigured", "Application origin is not configured.");
  }
  if (request.headers.get("origin") !== new URL(origin).origin) {
    return fail(403, "invalid_origin", "Invalid request origin.");
  }

  const identity = await platformSession();
  if (!identity) {
    return fail(401, "unauthorized", "Sign in required.");
  }

  const decisionEngineBase = process.env.DECISION_ENGINE_SERVICE_URL?.replace(/\/$/, "");
  if (!decisionEngineBase) {
    return fail(503, "service_unconfigured", "Decision engine service is not configured.");
  }

  let body: {
    scenarioId?: unknown;
    prompt?: unknown;
    mode?: unknown;
    currentRule?: RuleAssistantInput["currentRule"];
    schemaContext?: RuleAssistantInput["schemaContext"];
  };
  try {
    body = (await request.json()) as typeof body;
  } catch {
    return fail(400, "invalid_json", "Invalid JSON request body.");
  }

  const scenarioId = typeof body.scenarioId === "string" ? body.scenarioId.trim() : "";
  if (!UUID_REGEX.test(scenarioId)) {
    return fail(400, "invalid_scenario_id", "A valid scenarioId is required.");
  }

  const prompt = typeof body.prompt === "string" ? body.prompt.trim() : "";
  if (!prompt || prompt.length > MAX_PROMPT_LENGTH) {
    return fail(
      400,
      "invalid_prompt",
      `Prompt must be between 1 and ${MAX_PROMPT_LENGTH} characters.`
    );
  }

  const mode: RuleAssistantMode = body.mode === "refine" ? "refine" : "create";
  const tenantId = identity.session.tenant_id;

  const scenarioMeta = await fetchScenarioMetadata(
    decisionEngineBase,
    identity.access_token,
    tenantId,
    scenarioId
  );
  if (!scenarioMeta) {
    return fail(404, "scenario_not_found", "Scenario not found for this workspace.");
  }

  const schemaContext: RuleAssistantInput["schemaContext"] = {
    accessors: Array.isArray(body.schemaContext?.accessors)
      ? body.schemaContext.accessors.slice(0, 200)
      : [],
    operators: Array.isArray(body.schemaContext?.operators)
      ? body.schemaContext.operators.slice(0, 50)
      : [],
    customLists: Array.isArray(body.schemaContext?.customLists)
      ? body.schemaContext.customLists.slice(0, 100)
      : [],
    ruleGroups: Array.isArray(body.schemaContext?.ruleGroups)
      ? body.schemaContext.ruleGroups.slice(0, 50)
      : [],
  };

  try {
    const provider = getRuleAssistantProvider();
    const baseInput: RuleAssistantInput = {
      prompt,
      mode,
      scenarioName: scenarioMeta.name,
      triggerObjectType: scenarioMeta.trigger_object_type,
      currentRule: mode === "refine" ? body.currentRule : undefined,
      schemaContext,
    };

    let draft = await provider.generateRule(baseInput, request.signal);
    let validation = await validateFormulaUpstream(
      decisionEngineBase,
      identity.access_token,
      tenantId,
      scenarioId,
      draft.formula
    );
    let repaired = false;

    if (!validation.valid && validation.errors.length > 0) {
      repaired = true;
      draft = await provider.generateRule(
        {
          ...baseInput,
          repairContext: {
            failedFormula: draft.formula,
            validationErrors: validation.errors,
          },
        },
        request.signal
      );
      validation = await validateFormulaUpstream(
        decisionEngineBase,
        identity.access_token,
        tenantId,
        scenarioId,
        draft.formula
      );
    }

    console.info("Rule assistant completed", {
      requestId,
      tenantId,
      scenarioId,
      provider: provider.name,
      mode,
      valid: validation.valid,
      repaired,
      durationMs: Date.now() - startedAt,
    });

    return NextResponse.json(
      { draft, validation, repaired },
      { headers: privateHeaders }
    );
  } catch (error) {
    if (error instanceof RuleAssistantError) {
      console.warn("Rule assistant error", {
        requestId,
        tenantId,
        scenarioId,
        code: error.code,
        status: error.status,
        durationMs: Date.now() - startedAt,
      });
      return fail(error.status, error.code, error.message);
    }

    console.error("Rule assistant unexpected error", {
      requestId,
      tenantId,
      scenarioId,
      durationMs: Date.now() - startedAt,
    });
    return fail(500, "internal_error", "Unexpected error generating rule.");
  }
}
