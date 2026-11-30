# Rule Builder Assistant Implementation Plan

## 1. Goal & Scope
Add an AI-powered **Rule Builder Assistant** to the fraud detection UI that translates natural-language fraud descriptions into validated `ast.Node` rule formulas for **draft** scenario iterations.

### Core Principles
- **Draft-only & Human-in-the-Loop:** The assistant only populates draft rule editors (`rule-detail-page.tsx` and `create-rule-modal.tsx`). It never saves or publishes rules directly to a live iteration.
- **Constrained Structured Output:** The model generates JSON conforming to `ast.Node` (`function`, `constant`, `children`, `named_children`) grounded in the tenant's actual data model, operators, lists, and rule groups.
- **Server-Side Validation + 1-Shot Repair:** Every generated `formula` is validated against `decision-engine-service` before reaching the user. If validation fails, the server performs one automatic repair pass with the exact validation error.
- **Swappable Provider Interface:** Uses `@openai/codex-sdk` initially (compatible with local `codex login` or `OPENAI_API_KEY`) behind a `RuleAssistantProvider` interface so `openai-api`, `gemini`, or `ollama` can be swapped via environment configuration without UI or route changes.

### Non-Goals
- Autonomous/silent rule publishing or live self-modification.
- Executing shell commands, reading repository files, or mutating workspace state from user prompts.

---

## 2. Architecture

```text
┌──────────────────────────────────────────────────────────────────────┐
│ Frontend (Next.js Client)                                            │
│  - create-rule-modal.tsx ("Describe with AI")                        │
│  - rule-detail-page.tsx ("AI Assistant" drawer on editable drafts)   │
│  - rule-assistant-panel.tsx (prompt, preview, summary, Apply button) │
└───────────────────────────────┬──────────────────────────────────────┘
                                │ POST /api/detection/rule-assistant
                                ▼
┌──────────────────────────────────────────────────────────────────────┐
│ Next.js Server Route (frontend/src/app/api/detection/rule-assistant) │
│  1. Verify platformSession(), tenant_id, & origin header             │
│  2. Validate input bounds (prompt length, scenarioId, iterationId)   │
│  3. Build grounded schema prompt (fields, operators, lists, AST ex.) │
│  4. Call RuleAssistantProvider.generateRule(...)                     │
│  5. Validate formula via decision-engine-service validate-formula    │
│  6. If invalid: 1 repair attempt with exact validation error         │
│  7. Return { draft, explanation, validation, repaired }              │
└───────────┬───────────────────────────────────────┬──────────────────┘
            │                                       │
            ▼                                       ▼
┌───────────────────────────────┐     ┌────────────────────────────────┐
│ CodexSdkProvider              │     │ decision-engine-service (Go)   │
│  - @openai/codex-sdk          │     │  - POST .../validate-formula   │
│  - sandboxMode: "read-only"   │     │  - Stateless AST type/op/field │
│  - approvalPolicy: "never"    │     │    validation (no DB writes)   │
│  - outputSchema: JSON Schema  │     └────────────────────────────────┘
│  - timeout + concurrency cap  │
└───────────────────────────────┘
```

---

## 3. Detailed Component Design

### Phase 1 — Stateless Formula Validation (`backend/decision-engine-service`)
Currently, iteration validation checks persisted rules on an iteration (`ValidationResult` in `frontend/src/components/detection/rule-validation-panel.tsx`). To preview AI-generated formulas without mutating draft iterations:
- Add `POST /v1/tenants/{tenant_id}/scenarios/{scenario_id}/validate-formula` (or `/iterations/{iteration_id}/validate-formula`).
- Request body: `{ "formula": <ast.Node> }`.
- Behavior:
  - Enforce tenant ownership of the scenario/iteration.
  - Reuse the existing AST validator/compiler against the scenario's `trigger_object_type` and tenant data model/lists/functions.
  - Return `{ "valid": bool, "errors": string[] }` with no database writes or locks.

### Phase 2 — Provider Abstraction & Codex SDK Adapter (`frontend/src/lib/server/rule-assistant/`)
1. **Interfaces (`types.ts`):**
   - `RuleAssistantInput`: `prompt`, `mode` (`"create" | "refine"`), `scenarioName`, `triggerObjectType`, `currentRule` (optional `name`, `description`, `formula`, `score_modifier`, `rule_group`), `schemaContext` (`accessors`, `operators`, `customLists`, `ruleGroups`).
   - `GeneratedRuleDraft`: `name`, `description`, `explanation`, `score_modifier`, `rule_group`, `formula` (`ASTNodeDTO`).
   - `RuleAssistantProvider`: `generateRule(input: RuleAssistantInput, signal?: AbortSignal): Promise<GeneratedRuleDraft>`.
2. **Factory (`provider.ts`):**
   - Reads `RULE_ASSISTANT_PROVIDER` (default `"codex-sdk"`).
   - Validates configuration at call time and returns clear, non-leaky errors if unconfigured.
3. **Codex SDK Adapter (`codex-provider.ts`):**
   - Uses `@openai/codex-sdk` (`Codex` client).
   - Configures thread options:
     - `sandboxMode: "read-only"`
     - `approvalPolicy: "never"`
     - `skipGitRepoCheck: true` (when running in containerized/non-git runtime)
     - Optional `model` override via `CODEX_RULE_ASSISTANT_MODEL`.
   - Passes a strict JSON `outputSchema` matching `GeneratedRuleDraft` and `ast.Node`.
   - Enforces request timeout (e.g. `RULE_ASSISTANT_TIMEOUT_MS`, default `30000`) and bounds concurrent Codex invocations to avoid exhausting server CPU/memory or subscription rate limits.
   - Maps Codex CLI/auth/rate-limit errors to clean HTTP status codes (`503` for unavailable/unauthenticated CLI, `429` for rate limit, `504` for timeout).
4. **Prompt & Grounding (`prompt.ts`):**
   - System instructions strictly limit the assistant to generating a fraud rule AST from the provided schema context.
   - Includes:
     - Allowed `function` names and argument shapes (comparisons, logical `and`/`or`/`not`, `field_ref`, `in`, aggregations, date/math helpers).
     - Exact `accessorOptions` IDs/paths (`payload:*`, `derived:*`, `database:*`) and types.
     - Available `customLists` and `ruleGroups`.
     - 2–3 canonical `ast.Node` examples matching `backend/decision-engine-service/internal/domain/ast/model.go`.
     - If `mode === "refine"`, includes the current `formula` and asks to preserve untouched intent.

### Phase 3 — Next.js API Route (`frontend/src/app/api/detection/rule-assistant/route.ts`)
- **Auth & Security:**
  - Verify `request.headers.get("origin")` matches `APP_ORIGIN` (matching `frontend/src/app/api/auth/[action]/route.ts`).
  - Require authenticated `platformSession()`.
  - Derive `tenant_id` from the trusted session (never trust a client-supplied tenant ID alone).
  - Return responses with `privateHeaders` (`Cache-Control: private, no-store`).
- **Input Validation:**
  - Bound `prompt` length (e.g. `1..2000` chars).
  - Verify `scenarioId` / `iterationId` format.
- **Generate → Validate → Repair Loop:**
  1. Fetch scenario/schema context (or validate client-provided schema context against server-fetched scenario `trigger_object_type`).
  2. Call `provider.generateRule(...)`.
  3. Call `decision-engine-service` `validate-formula` endpoint.
  4. If `!validation.valid`, call `provider.generateRule(...)` once more with the failed `formula` and `validation.errors`, then re-validate.
  5. Return `{ draft, validation, repaired: boolean }`.

### Phase 4 — Frontend Integration (`frontend/src/components/detection/` & `frontend/src/lib/`)
1. **API Client (`frontend/src/lib/rule-assistant-api.ts`):**
   - Typed `generateRuleDraft(request)` calling `POST /api/detection/rule-assistant` with error handling.
2. **Assistant Panel (`frontend/src/components/detection/rule-assistant-panel.tsx`):**
   - Prompt textarea, example prompt chips, "Generate" / "Refine" button, loading spinner, and error banner.
   - Preview card displaying:
     - Proposed `name`, `rule_group`, `score_modifier`, `description`
     - Plain-English `explanation`
     - Formatted formula summary via `summarizeRuleFormula` (`frontend/src/lib/rule-builder.ts`)
     - Validation status badge (`Valid` vs. `Validation issues` list)
     - **"Apply to Rule"** button (and **"Discard"**).
3. **Rule Editor (`frontend/src/components/detection/rule-detail-page.tsx`):**
   - Add an **"AI Assistant"** toggle button in the editor header/toolbar (disabled when `!isEditable` on committed/live iterations).
   - Clicking **"Apply to Rule"**:
     - Updates draft form state (`name`, `description`, `scoreModifier`, `ruleGroup`).
     - Attempts `tryParseAstToConditionGroups` (Simple) → `tryParseAstToAdvancedConditionGroups` (Advanced) → `tryParseAstToExpressionRuleNode` (Expression), switching to the matching builder mode automatically.
     - Leaves saving to the user's existing **Save** action.
4. **Create Rule Modal (`frontend/src/components/detection/create-rule-modal.tsx`):**
   - Add a **"Describe with AI"** mode/tab inside the modal.
   - Clicking **"Apply"** pre-fills the rule fields or lets the analyst switch to manual mode to tweak before creating.

---

## 4. Operational & Deployment Notes for `@openai/codex-sdk`
- **Local / Dev:** Requires `codex` CLI installed and signed in (`codex login`) on the machine running Next.js.
- **Staging / EC2 / Docker:**
  - Consumer ChatGPT subscription auth (`codex login`) has rolling 5-hour/weekly caps and interactive OAuth requirements; for shared multi-user deployments, configure `OPENAI_API_KEY` or swap `RULE_ASSISTANT_PROVIDER` to a standard API / self-hosted Ollama adapter.
- **Observability:** Log request ID, tenant ID, latency, validation pass/fail, and whether repair was triggered—never log raw sensitive transaction payloads or auth tokens.
