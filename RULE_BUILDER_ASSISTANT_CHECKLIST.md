# Rule Builder Assistant Checklist

Use this checklist to track implementation and verification. Tick items (`[x]`) only after verifying them.

---

## Phase 0 — Prerequisites & Environment
- [ ] Confirm `codex` CLI is installed and authenticated (`codex login` or `OPENAI_API_KEY`) on the dev machine running `frontend/` *(not installed on PATH in this environment)*.
- [x] Install `@openai/codex-sdk` in `frontend/package.json` (`npm install @openai/codex-sdk`).
- [x] Document environment variables in `.env.example`:
  - [x] `RULE_ASSISTANT_PROVIDER` (`codex-sdk` default)
  - [x] `CODEX_RULE_ASSISTANT_MODEL` (optional model override)
  - [x] `RULE_ASSISTANT_TIMEOUT_MS` (default `30000`)
  - [x] `RULE_ASSISTANT_MAX_CONCURRENCY` (default `2`)

---

## Phase 1 — Stateless Formula Validation (`backend/decision-engine-service`)
- [x] Locate existing AST/rule validation service logic in `backend/decision-engine-service/internal/`.
- [x] Add service method to validate a single candidate `ast.Node` formula against a scenario's `trigger_object_type` and tenant context without DB mutations.
- [x] Add HTTP handler `POST /v1/tenants/{tenant_id}/scenarios/{scenario_id}/validate-formula`:
  - [x] Enforce tenant isolation and scenario ownership.
  - [x] Decode and bound request payload size.
  - [x] Return `{ "valid": bool, "errors": string[] }`.
- [x] Add Go unit/handler tests covering:
  - [x] Valid simple and nested AST formulas.
  - [x] Unknown operator / invalid function arguments.
  - [x] Unknown field or `trigger_object_type` mismatch.
  - [x] Cross-tenant scenario access rejected.
- [ ] Run `go test ./...` for `backend/decision-engine-service` and confirm passing *(not run here; `go` toolchain is not installed on this machine)*.

---

## Phase 2 — Provider Abstraction & Codex SDK Adapter (`frontend/src/lib/server/rule-assistant/`)
- [x] Create `frontend/src/lib/server/rule-assistant/types.ts`:
  - [x] `RuleAssistantInput` (`prompt`, `mode`, `scenarioName`, `triggerObjectType`, `currentRule`, `schemaContext`)
  - [x] `GeneratedRuleDraft` (`name`, `description`, `explanation`, `score_modifier`, `rule_group`, `formula`)
  - [x] `RuleAssistantProvider` interface
  - [x] Typed error classes (`RuleAssistantConfigError`, `RuleAssistantRateLimitError`, `RuleAssistantTimeoutError`)
- [x] Create `frontend/src/lib/server/rule-assistant/schema.ts`:
  - [x] Define JSON Schema for `GeneratedRuleDraft` and recursive `ast.Node` (`function`, `constant`, `children`, `named_children`).
  - [x] Add runtime TypeScript type-guard / validator for the parsed response.
- [x] Create `frontend/src/lib/server/rule-assistant/prompt.ts`:
  - [x] Build system/user prompt with `triggerObjectType`, `accessors`, `operators`, `customLists`, and `ruleGroups`.
  - [x] Include 2–3 canonical `ast.Node` examples matching `backend/decision-engine-service/internal/domain/ast/model.go`.
  - [x] Support `create` mode, `refine` mode (with `currentRule`), and `repair` mode (with failed `formula` + `validationErrors`).
- [x] Create `frontend/src/lib/server/rule-assistant/codex-provider.ts`:
  - [x] Wrap `@openai/codex-sdk` with `sandboxMode: "read-only"` and `approvalPolicy: "never"`.
  - [x] Pass `outputSchema` for structured JSON output.
  - [x] Enforce `AbortController` timeout (`RULE_ASSISTANT_TIMEOUT_MS`).
  - [x] Enforce bounded in-process concurrency semaphore (`RULE_ASSISTANT_MAX_CONCURRENCY`).
  - [x] Map auth/CLI-missing/rate-limit/timeout errors cleanly without leaking internal stack traces.
- [x] Create `frontend/src/lib/server/rule-assistant/provider.ts`:
  - [x] Factory resolving `RULE_ASSISTANT_PROVIDER` (default `codex-sdk`).

---

## Phase 3 — Next.js API Route & Repair Loop (`frontend/src/app/api/detection/rule-assistant/route.ts`)
- [x] Implement `POST /api/detection/rule-assistant`:
  - [x] Check `origin` header against `APP_ORIGIN`.
  - [x] Require `platformSession()` and use session `tenant_id`.
  - [x] Validate request body (`prompt` non-empty and `<= 2000` chars, valid `scenarioId`, `mode`).
  - [x] Fetch/verify scenario metadata from `decision-engine-service` (ensure `trigger_object_type` is server-verified).
  - [x] Call `provider.generateRule(...)`.
  - [x] Call `decision-engine-service` `validate-formula` endpoint.
  - [x] If `!validation.valid`, run at most 1 repair attempt passing `validation.errors`, then re-validate.
  - [x] Return `{ draft, validation, repaired }` with `privateHeaders` (`Cache-Control: private, no-store`).
- [x] Add structured server logging (request ID, tenant ID, latency, validation result, `repaired` flag—no secrets or raw customer data).

---

## Phase 4 — Frontend Client & UI Integration
- [x] Create `frontend/src/lib/rule-assistant-api.ts`:
  - [x] Typed client for `POST /api/detection/rule-assistant` with clean error parsing.
- [x] Create `frontend/src/components/detection/rule-assistant-panel.tsx`:
  - [x] Prompt input + character limit indicator + quick example chips.
  - [x] Generate / Refine submit button with loading state and cancel/retry support.
  - [x] Clear error states for rate limits (`429`), Codex auth/availability (`503`), and timeouts (`504`).
  - [x] Preview card showing `name`, `rule_group`, `score_modifier`, `description`, plain-English `explanation`, `summarizeRuleFormula` preview, and validation status.
  - [x] **"Apply to Rule"** and **"Discard"** actions (never auto-saves or auto-publishes).
- [x] Integrate into `frontend/src/components/detection/rule-detail-page.tsx`:
  - [x] Add **"AI Assistant"** toggle/panel (disabled/hidden when `!isEditable`).
  - [x] Pass current rule + `accessorOptions`, `operatorOptions`, `customListOptions`, `ruleGroups`.
  - [x] On **"Apply to Rule"**, parse `formula` into Simple (`tryParseAstToConditionGroups`), Advanced (`tryParseAstToAdvancedConditionGroups`), or Expression (`tryParseAstToExpressionRuleNode`) and switch to the matching builder mode.
- [x] Integrate into `frontend/src/components/detection/create-rule-modal.tsx`:
  - [x] Add **"Describe with AI"** tab/section alongside manual creation.
  - [x] Allow generating a draft rule and applying it before submitting `createRule`.

---

## Phase 5 — Testing & Verification
- [x] Unit tests for `prompt.ts` and `schema.ts` in `frontend/src/lib/server/rule-assistant/rule-assistant.test.ts` (4/4 passing).
- [ ] Playwright UI tests in `frontend/tests/cases/` (mocking `/api/detection/rule-assistant`) *(not yet added)*.
- [x] Run `npx tsc --noEmit` in `frontend/` and confirm 0 errors.
- [ ] Run `npm run lint` in `frontend/` and confirm 0 errors *(new files have 0 ESLint errors/warnings; `rule-detail-page.tsx` and unrelated repo files have pre-existing lint errors)*.
- [ ] Run Playwright detection tests (`npx playwright test ...`) and confirm passing.
- [ ] Manual end-to-end smoke test locally with `codex login` active:
  - [ ] Prompt → Codex SDK → `validate-formula` → Apply to draft rule → Save draft → Validate iteration.
