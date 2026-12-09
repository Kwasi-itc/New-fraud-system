# AI Assist: API and frontend implementation plan

Date: 2026-11-30
Status: Implemented in source; see [checklist](AI_ASSIST_TODO.md) and [operations](AI_ASSIST_OPERATIONS.md) for verified behavior and deployment prerequisites.
Owner: Decision engine for adaptation data, review commands, and scenario conversion.

Implementation notes: UI routes are delivered by one authenticated catch-all
route and six focused client modules. Evidence reference lists are bounded to 100
rather than cursor paginated; bodies load individually. Schema 4 carries explicit
revision responses. Supported scenario revisions inherit owner configuration;
unsupported workflow/screening/scoring configurations require manual conversion.
Production rollout is distinct from completed source and isolated verification.

## 1. Product outcome

Add a sidebar item named **AI Assist**. It opens a workspace where fraud-system
users can understand what the hourly reviewer found, inspect the actual exported
transaction/evaluation evidence, assess proposed rules and scores, and approve a
proposal into an editable scenario draft or provide rejection/revision feedback.

Use the existing Decision details page as the visual reference: restrained cards,
clear headings, outcome badges, a score-boundary visualization, readable field/value
tables, and evidence that expands into a detailed inspector. The main interface
should explain findings and proposed behavior in ordinary language. Raw JSON and
ASTs belong in secondary expandable views.

An approval creates a **draft**. Testing, committing and publishing use the existing
scenario authoring lifecycle. AI Assist must not publish rules as an approval side
effect.

Deliver working API and frontend slices together. First expose persisted results;
then add safe review commands and draft conversion; then complete progress and
revision-request handling. Do not display controls for unimplemented actions.

## 2. Existing implementation and reuse

The Python worker already persists:

- Runs, selected time windows, frozen evidence and final responses in
  `core.adaptation_runs`.
- Immutable model responses and validation verdicts in `core.adaptation_attempts`.
- Hourly source summaries, tenant checkpoints and temporary worker leases.
- Pending proposals and immutable proposal revisions.
- A feedback schema and bounded feedback collection for subsequent model runs.
- Schema-3 observations containing analyst explanations and worker-attached
  request/transaction and evaluation records.

The application has no adaptation HTTP API, AI Assist navigation or review-to-draft
workflow yet. Detailed runtime progress currently lives in restricted JSONL files.
The current worker inserts proposal revision 1; a revision-request action alone
does not cause it to append or generate another revision automatically.

Relevant existing frontend behavior:

| Existing source, relative to project root | Reuse |
| --- | --- |
| `frontend/src/components/authenticated-shell.tsx` | Sidebar, active states, collapsed navigation |
| `frontend/src/components/detection/decision-detail-page.tsx` | Detail layout, score bands, evidence rows, snapshot table |
| `frontend/src/components/detection/rule-execution-inspector.tsx` | Interaction patterns for an evidence inspector/full-page view |
| `frontend/src/lib/decision-engine-api.ts` | Error conventions and typed API-client patterns |
| `frontend/src/lib/server/platform-proxy.ts` | Authenticated, tenant-checked browser-to-service proxy |
| `frontend/src/app/api/decisions/[...path]/route.ts` | Existing browser API entry point |
| `frontend/src/lib/server/auth.ts` | Server session, tenant and capability source |
| `frontend/src/components/account/account-capabilities.ts` | Role editor capability names/grouping |

The frontend is the existing Next.js App Router application with TanStack Query.
Implementation must follow `frontend/AGENTS.md` and the installed Next.js guides,
including asynchronous route params. No second frontend or new API framework is
needed.

## 3. Navigation and pages

### Sidebar

- Add **AI Assist** adjacent to the Detection navigation, using the existing nav
  spacing, active background and collapsed tooltip behavior.
- Use a familiar assistant/sparkles icon from the existing icon library.
- All `/ai-assist` descendants keep the same sidebar item active. Do not change
  which Detection tab is selected on existing routes.
- Render the item for users with `adaptation:read`. Obtain capabilities from the
  authenticated server session; a hidden sidebar item is not authorization.
- Do not issue a separate count query on every sidebar render. Put pending counts
  in the AI Assist overview initially. A sidebar badge can be added later with a
  shared cached summary if useful.

### Route map

| Frontend path | Purpose |
| --- | --- |
| `/ai-assist` | Overview and recent activity |
| `/ai-assist/observations` | Searchable, paginated findings across runs |
| `/ai-assist/runs/:runId/observations/:observationId` | Stable, run-scoped observation detail |
| `/ai-assist/proposals` | Pending/reviewed proposal queue |
| `/ai-assist/proposals/:proposalId` | Proposal assessment, scoring, comparison and feedback |
| `/ai-assist/runs` | Review job history |
| `/ai-assist/runs/:runId` | Window, coverage, findings, proposal occurrences and progress |

Use a local navigation row: **Overview · Observations · Proposals · Run history**.
Keep filters, selected tabs and page cursors in URL search parameters so refresh,
back navigation and shared links preserve context. Tenant identity always comes
from the authenticated session, not from a query-string override.

An observation ID supplied by the model is unique only within its run. Every
observation link/API request must include the run ID; never use that ID alone as
a global resource key.

## 4. Screen specifications

### 4.1 Overview

Header: **AI Assist** with the short description, "Review findings and suggested
rule changes from your transaction activity."

Show:

- Latest completed review and the exact UTC window it processed.
- Pending proposals and recent observation counts for an explicit selected period.
- Current run, if present, with its last recorded progress update.
- Coverage notice when baseline/history is incomplete.
- A short recent-observations list and pending-proposals list, linking to detail.
- A link to the latest failed run if one needs attention.

Use precise counts: distinguish observed transaction examples, decision counts,
ingestion events and unique objects. Do not call all of these "transactions
analyzed." Show the sample cap and coverage in run detail.

The worker does not currently own scheduler configuration. Display the latest
completed window and checkpoint; do not invent a "next scheduled run" time from
those values. A scheduler configuration API is outside this plan.

### 4.2 Observations list

Filters: run/date range, category, confidence, object type and exact entity ID.
Optional title search must use a bounded indexed search design, not an unbounded
substring scan of stored evidence JSON.

Rows show title, short analyst summary, category, confidence, relevant entity
preview, evidence count, associated proposal count and run time. Confidence is
support for a finding, not a fraud probability. Differentiate suspicious activity
from coverage, configuration and data-quality findings.

Keep payload bodies off the list response. Open a detail page to inspect them.
The initial date filter is the last seven days, clearly displayed. Users can
change it; missing baseline coverage remains visible.

### 4.3 Observation detail

Follow the Decision details page's hierarchy:

1. Breadcrumb, title, category/confidence badges, observation time and source run.
2. Summary card: what happened and why it warrants attention.
3. **AI assessment**: the model's reader-facing analysis, uncertainty and
   alternative explanations.
4. **Evidence**: rows showing transaction identity, amount/currency, relevant
   customer/beneficiary, timestamp, recorded outcome and score where available.
5. **Related proposals** and recommended investigation action.
6. Limitations and source coverage.

Selecting an evidence row opens an accessible inspector. A deep link can open
the same evidence in a full-page view. The inspector contains:

- What this specific record supports, from `evidence[].explanation`.
- Saved request fields in the same field/value presentation as Evaluated request.
- Evaluation outcome, score and historical scenario thresholds when exported.
- Available rule results, with hit/no-hit/skip labels and actual contributions.
- Source ID, model revision and capture/evaluation time.
- Explicit missing/omitted/partial-payload messages.
- A collapsed raw exported JSON view.

The snapshot comes from the review's frozen evidence. Do not silently replace it
with today's transaction or today's rule definitions. A separate "Open decision"
link may use the existing decision route only when the user has `decisions:read`.
Do not load broader decision data automatically merely because an AI finding is
visible. Ingestion evidence must not display an invented linked evaluation.

The exported rule results omit full evaluation value trees. Reuse visual patterns
from the execution inspector, but do not fabricate missing operand trees or invoke
the full inspector with incompatible data.

### 4.4 Proposals list

Filters: status, kind, object type, scenario, originating run and creation period.
Show title, proposed new scenario/revision, short rationale, linked observations,
validation summary, creation time, latest review action and draft availability.

Separate proposal review status from applicability. For example, **Pending** and
**Baseline changed** can both apply. A previously validated proposal is not
automatically current with a changed model or live scenario.

### 4.5 Proposal detail

Header: title, kind, status, source run, baseline version and review actions.
Use a main explanation column and a score/boundary panel comparable to the
Decision details summary card.

Sections/tabs:

| Section | Content |
| --- | --- |
| Assessment | Rationale, supporting observations/evidence, expected effect, uncertainty |
| Proposed rules | Human-readable trigger and rule conditions, field/window/aggregate details, points and score justification |
| Compare changes | Proposed vs captured baseline: trigger, thresholds, added/changed/preserved rules and inherited configuration |
| Scoring | Approve/review/block-and-review/decline bands, standalone contributions, no-hit/all-hit examples and calibration status |
| Validation | AST/schema checks, aggregate compatibility, warnings and validation time/model revision |
| Review history | Immutable actor/action/reason entries, generation lineage and created-draft link |

Show saved score analyses as the checked source of totals. The frontend formats
them; it must not implement a different scoring algorithm. Explain unreachable
bands and provisional calibration. Use "points," not a fraud percentage.

Actions:

- **Approve and create draft**: confirmation dialog describes the new scenario or
  revised scenario and names the baseline. Success opens/links the native draft.
- **Reject**: require a reason and explanation.
- **Request revision**: require a reason and an actionable explanation. Explain
  that it is considered by a subsequent scheduled review, not generated instantly.
- **Open created draft**: shown after successful approval, including after refresh.

Offer reason codes such as `insufficient_evidence`, `legitimate_pattern`,
`false_positive_risk`, `duplicate_coverage`, `score_not_justified`,
`unsupported_data`, and `other`. Store a bounded explanation for every rejection
or revision request. These are proposal-review reasons, not investigator fraud
labels.

### 4.6 Run history and run detail

History: newest first, status/date filters, processing window, start/completion
times, observation/proposal counts and safe failure category. Use cursor pagination.

Run detail:

- Main processing hour, overlap collection range and timezone.
- Analysis/baseline ranges, available vs expected hours and truncation notices.
- All-row summary counts separately from sampled bodies and evaluation examples.
- Current/last stage, heartbeat/progress age and stage timeline.
- Linked observations, proposal occurrences and duplicate suppression counts.
- Per-attempt validation outcome, warnings, elapsed time and available token usage.
- Safe failure message and request/run identifiers for support.

Do not expose file paths, prompts, arbitrary CLI stderr, database errors or raw
tracebacks. Token usage can be shown; do not invent monetary cost without a
separately maintained pricing/usage contract.

## 5. API ownership, authentication and permissions

Implement endpoints in the Go decision service under:

```text
/v1/tenants/:tenantId/adaptation
```

The browser uses the existing same-origin proxy:

```text
/api/decisions/tenants/:tenantId/adaptation/...
```

`platform-proxy.ts` already forwards tenant-scoped decision-service requests,
checks the session tenant, forwards the human access token, protects writes with
an origin check, and disables shared caching. Verify the new routes through that
path; do not put database credentials or worker signing keys in the browser.

Register proposed capabilities in the shared catalog and role-management UI:

| Capability | Meaning |
| --- | --- |
| `adaptation:read` | Read tenant review runs, findings, exported evidence and proposals |
| `adaptation:review` | Reject or request revision of a pending proposal |
| `adaptation:approve` | Approve a proposal into a scenario draft |

All are human-only initially. Approval also requires `scenarios:write` and read
access. Backend middleware/service checks must enforce the full combination;
route registration with only one capability is insufficient for that operation.
Use current-authority checks for review mutations following platform-auth patterns.
The actor comes from the verified principal, never a request-body actor ID.

`adaptation:read` includes the exported evidence fields, so assign it deliberately.
Access to linked live decisions remains governed by `decisions:read`. Add capability
descriptions explaining this distinction. Do not grant the new capabilities to
every existing custom role by default.

Every lookup, cursor and mutation is tenant scoped. Return not-found for resources
outside the authorized tenant. Keep normal permission-denied responses for users
who lack the capability entirely. Use existing API error envelopes.

## 6. Endpoint contracts

All paths below are relative to the adaptation base path. These are proposed
contracts to implement and document in the service OpenAPI specification.

### Reads

| Method/path | Response and supported filters |
| --- | --- |
| `GET /summary` | Latest completed/current run, checkpoint, pending count and selected-period finding/status counts; `from`, `to` |
| `GET /runs` | Compact run summaries; `status`, `from`, `to`, `limit`, `cursor` |
| `GET /runs/:runId` | Window, overlap, coverage, stored counts, status, safe progress/failure summary |
| `GET /runs/:runId/events` | Safe stage/progress events; `after_sequence`, `limit`; returns continuation sequence |
| `GET /runs/:runId/attempts` | Attempt summaries with validation/usage; bounded by configured maximum attempts |
| `GET /runs/:runId/proposals` | Proposal occurrences, canonical proposal links and duplicate flags; bounded per-run list |
| `GET /observations` | Compact findings; `run_id`, `category`, `confidence`, `object_type`, `entity_type`, `entity_id`, `from`, `to`, `limit`, `cursor` |
| `GET /runs/:runId/observations/:observationId` | Finding content, relevant entities, alternatives, limitations and linked proposals; no bulk raw bodies |
| `GET /runs/:runId/observations/:observationId/evidence` | Evidence summaries with explanations; bounded pagination |
| `GET /runs/:runId/observations/:observationId/evidence/:evidenceId` | One authoritative exported snapshot and its provenance |
| `GET /proposals` | Compact proposal queue; `status`, `kind`, `object_type`, `scenario_id`, `run_id`, `from`, `to`, `limit`, `cursor` |
| `GET /proposals/:proposalId` | Selected/latest revision, normalized ASTs, baseline comparison, scoring, validation and draft link |
| `GET /proposals/:proposalId/feedback` | Paginated immutable review history |

Include `schema_version`, projection availability and provenance in detail DTOs
where needed. The same evidence ID may appear in multiple observations; the full
URL scope determines which immutable exported occurrence is returned.

Lists default to 25 rows, maximum 100. Order by `(created_at DESC, stable_key DESC)`
with tenant-scoped keyset cursors bound to the active filters. Observation ordering
uses the run's creation time plus run ID and observation ID for deterministic ties.
Avoid offset pagination and mandatory full counts on every page. Exact overview
counts use targeted bounded-period SQL; distinguish period counts from all-time
pending count.

Example list envelope:

```json
{
  "observations": [
    {
      "run_id": "<run-uuid>",
      "observation_id": "repeated-subthreshold-transfers",
      "title": "Repeated transfers below the amount threshold",
      "category": "suspicious_pattern",
      "confidence": "medium",
      "analysis_preview": "Repeated payments were approved while the individual amount rule did not match.",
      "evidence_count": 2,
      "created_at": "2026-11-30T14:40:52Z"
    }
  ],
  "pagination": { "next_cursor": "<opaque-cursor>", "has_more": true }
}
```

### Review commands

Use separate routes to make approval permissions and draft creation explicit:

| Method/path | Behavior |
| --- | --- |
| `POST /proposals/:proposalId/feedback` | Accept `reject` or `request_revision`; save immutable feedback and update review state atomically |
| `POST /proposals/:proposalId/approve-draft` | Revalidate, create native draft, save approval and materialization receipt atomically |

This refines the earlier single-feedback-route suggestion: approval is a distinct
command because it creates a scenario draft and needs additional permissions.

Feedback request:

```json
{
  "revision": 1,
  "expected_review_version": 0,
  "action": "request_revision",
  "reason_code": "false_positive_risk",
  "explanation": "Exclude verified payroll processing and explain beneficiary novelty."
}
```

Approval request:

```json
{
  "revision": 1,
  "expected_review_version": 0
}
```

Both require an `Idempotency-Key` UUID header. For a new scenario, use the proposal
title as the initial draft name; the user can rename it in the editor. Do not accept
an arbitrary AST override in the approval command. User edits belong in the native
draft or a separately validated future proposal-edit operation.

Successful approval response:

```json
{
  "proposal_id": "<proposal-uuid>",
  "revision": 1,
  "status": "approved",
  "review_version": 1,
  "feedback_id": "<feedback-uuid>",
  "draft": {
    "scenario_id": "<scenario-uuid>",
    "iteration_id": "<iteration-uuid>",
    "status": "draft",
    "editor_path": "/detection/<scenario-uuid>/edit?iterationId=<iteration-uuid>"
  }
}
```

Use `201` for first draft creation and `200` for an identical idempotent replay.
Reject reuse of a key with a different request. Concurrent reviewers with different
keys and the same stale review version receive `409`; only one action commits.
Return a current safe state/draft link so the second reviewer can refresh.

Error cases include `400` malformed filters/body/cursor, `401` missing identity,
`403` missing capability, `404` inaccessible resource, `409` stale review/baseline
or invalid transition, `422` candidate validation failure, and `503` temporary
model-service failure. Operational errors do not create approval feedback.

## 7. Read projections and migrations

The existing JSONB audit results remain authoritative. Add compact indexed read
projections so list pages do not fetch full evidence or scan every run's JSON.
Allocate the next decision-owned migration numbers at implementation time.

| Change | Purpose |
| --- | --- |
| Run metadata columns | Start/completion time, observation/proposal counts, inserted/duplicate counts, current stage, stage update time, safe failure code and response schema version |
| Proposal metadata columns | Kind, title, object type, scenario/baseline references, latest revision and integer `review_version` |
| `core.adaptation_observations` | PK `(tenant_id, run_id, observation_id)`; compact list metadata and finding content without duplicated evidence records |
| `core.adaptation_observation_evidence` | Tenant/run/observation/evidence key, explanation, source metadata and frozen exported record |
| `core.adaptation_observation_entities` | Verified entity type/ID links for exact indexed filtering; never infer entities by searching body strings |
| `core.adaptation_run_proposals` | Run-local proposal position to canonical proposal/revision, fingerprint and duplicate flag |
| Run-proposal-observation links | Run-scoped support links for each proposal occurrence, avoiding ambiguous model observation IDs |
| `core.adaptation_run_events` | Bounded safe progress events, monotonic per-run sequence, timestamp and typed metadata |
| `core.adaptation_draft_materializations` | Unique proposal/revision to native scenario/iteration mapping plus actor, validation/model fingerprint and approval receipt |
| Review command receipts | Tenant, actor, idempotency key, request hash and stored safe response; unique per command scope |

Keep tenant-consistent foreign keys. If referenced business tables do not already
have the required composite uniqueness, coordinate owner migrations rather than
adding non-tenant relationships. Append-only audit/history must remain append-only.
Projection maintenance must not mutate old model responses or feedback.

Index the intended queries: runs by tenant/time/status; proposals by tenant/status
and time; observations by tenant/time and selected category; entity links by
tenant/type/exact ID; events by tenant/run/sequence; feedback by tenant/proposal/time.
Add further indexes only for implemented filter combinations after measuring plans.

### Why run-to-proposal links matter

An hourly run can return a proposal whose exact executable configuration was
already saved. The current worker suppresses insertion, but still keeps that
run's full response. Its model-written observation IDs belong to this new run.

Persist an occurrence mapping during deduplication, including the canonical
proposal ID/revision. Display "Already proposed" on that run, and link to both
the current run's supporting observations and the original canonical proposal.
Do not attach the new run's IDs to the original run or lose the duplicate finding.
Resolve all fingerprints in batches within the finish transaction.

### Backfill existing results

- Backfill completed schema-3 runs in bounded keyset batches using their stored
  published result, not reconstructed current transaction records.
- Make the operation idempotent and resumable; store projection version/completion.
- For schema-1/2 output, use explicit legacy adapters where possible. Show analysis
  or source snapshots as unavailable when absent; do not generate them retroactively.
- Older duplicate occurrences may lack canonical mappings; resolve by the existing
  canonical fingerprint algorithm when possible, otherwise label unresolved.
- Keep API responses explicit about unavailable projections during backfill. The
  overview should not silently present a partial backfill as complete counts.
- Evaluate migration/index lock duration on representative volumes. Do not rebuild
  full history inside application startup or frontend list requests.

## 8. Python worker changes

Extend the existing worker; keep the same shared database and tenant lease model.

1. Record run start/stage metadata when work is claimed.
2. Persist a small allowlisted set of progress events from collection, Codex,
   validation and completion. Progress writes use short operations without locks
   spanning external calls.
3. Record periodic heartbeat/elapsed updates at most at the existing ten-second
   cadence. Coalesce heartbeats; cap retained events per run, with explicit
   compaction metadata if the cap is reached. Preserve stage and attempt outcomes.
4. Atomically save published results, observation projections, canonical proposal
   occurrence links and final counters alongside successful checkpoint advancement.
5. Preserve attempt usage/validation and persist a safe failure code on errors.
6. Keep file artifacts for restricted diagnostics; do not turn arbitrary log fields
   or exception messages into public progress metadata.

The read API can ship before stage persistence, showing only database run status
and explicitly unavailable stage details. The UI must not guess progress percentage
or completion time from a long-running Codex call. An expired heartbeat means
"Last update ...; progress may be stale," not an immediate frontend-authored failure.
The worker's lease recovery remains authoritative.

Progress and projection persistence failures must be handled explicitly. Essential
result/projection failures roll back completion and checkpoint advancement;
diagnostic event loss must be surfaced with a documented policy, never disguised
as a successfully persisted event.

## 9. Approval-to-draft conversion and concurrency

Implement an adaptation application service coordinating owner repositories and
the existing transaction manager. Refactor reusable authoring logic to accept an
existing mutation store/transaction. Do not call several public services that
each commit independently; that could leave orphan drafts or approvals.

### Before entering the write transaction

1. Authenticate and check read/approve/scenario-write authority.
2. Load the immutable proposal revision, captured baseline and review version.
3. Parse and validate the saved candidate against the current signed tenant model,
   aggregate policy, evidence/scoring contract and domain requirements.
4. Compute server-side proposed-vs-captured-baseline changes and materialization
   values. Establish which unrelated baseline configuration must be inherited.
5. Perform no model-service or Codex calls while holding database locks.

### In one short transaction

1. Recheck current mutation authority using existing platform-auth patterns.
2. Follow one documented lock order: required scenario row, proposal review row,
   then materialization/version rows. New-scenario proposals have no existing
   scenario row. Reuse this order across review/conversion operations.
3. Check/replay the scoped idempotency receipt. Require pending status, selected
   revision and expected review version; verify no materialization already exists.
4. For revisions, verify that the live iteration still matches the proposal's
   baseline and check relevant configuration fingerprints. Return a stale-baseline
   conflict rather than rebasing a proposal during approval.
5. Create the scenario/iteration/rules through owner mutation/domain logic.
6. Insert materialization receipt and approval feedback, update proposal status and
   review version, and save the idempotent response.
7. Commit all of these together. Invalidate relevant metadata caches afterward.

If creation or any later insert fails, all draft/review writes roll back. Use a
unique `(tenant_id, proposal_id, revision)` materialization constraint to prevent
duplicate drafts, including concurrent requests with different keys. Check an
existing idempotent receipt before rejecting a replay because its expected version
is now old; replay still requires current user authorization.

### Preserve the complete scenario contract

- New scenarios use the proposal's validated object type, trigger, rules and
  thresholds with the native draft semantics/defaults explicitly chosen by the
  owner service. Do not accidentally retain the generic draft's 1/10/20 thresholds.
- Revisions preserve stable rule IDs, rule ordering, descriptions and unrelated
  baseline attributes, including rule groups/snooze references, schedule and
  evaluation semantics where supported.
- The current proposal schema does not describe every workflow/screening/scoring
  side configuration. Inventory those owner contracts before enabling conversion
  for such scenarios. Clone them through supported owner logic when correct;
  otherwise block conversion with an explicit unsupported-configuration reason.
  Never silently discard unrelated configuration or side effects.
- Capture a sufficiently complete baseline fingerprint in generation and approval
  context. The current active-rule export alone is not a complete clone contract.
- The resulting iteration is editable and unpublished. Link to
  `/detection/:scenarioId/edit?iterationId=:iterationId`.

Model validation precedes the transaction, so retain the validated revision/hash
and make the consistency boundary explicit. If the system cannot atomically pin
the model through conversion, record the validation snapshot and require the
existing fresh validation before commit/publication. Do not claim cross-service
atomicity from a pre-transaction HTTP read.

Feedback-only commands use an atomic pending-state transition and version check,
with the same scoped idempotency semantics. First committed action wins. Reopening
a reviewed proposal is outside the initial contract; do not allow direct PATCH
of status to bypass feedback history.

## 10. Revision requests and later model reviews

First release: persist the revision request and make it visible to subsequent
scheduled reviews through the existing feedback export. State clearly in the UI
that saving a request is not the same as completing another generation.

Complete the loop in a follow-up slice:

- Add a bounded priority query for unresolved revision requests, rather than relying
  only on the most recent 50 feedback records where requests could age out.
- Export the exact requested proposal revision, reason, current model and active
  baseline. Reuse current tenant leases and model budgets.
- Extend the strict generation contract with optional explicit lineage references:
  superseded proposal/revision and triggering feedback ID. Bump/schema-version the
  contract and update native/published response validators and tests together.
- Produce a new related immutable proposal for a changed executable configuration;
  retain the original proposal, feedback and revision-request history. Do not
  overwrite the earlier approved/rejected content or repurpose its fingerprint.
- Persist a tenant-consistent lineage link and mark a request addressed only after
  valid output is committed. A model explanation alone is not a completed revision.
- If output duplicates an existing configuration, link it with an explicit outcome
  rather than creating a duplicate or claiming the requested changes were made.
- Show "Revision requested," "Updated proposal available," or an explicit no-change
  result. Link old and new evidence contexts separately.

This approach keeps the initial worker's exact-configuration deduplication intact.
A later in-place multi-revision authoring feature would need a separate versioned
fingerprint design; it must not silently reuse the current one-fingerprint-per-
proposal contract.

## 11. Frontend implementation structure and data fetching

Proposed source additions:

```text
frontend/src/app/(authenticated)/ai-assist/
  page.tsx
  observations/page.tsx
  proposals/page.tsx
  proposals/[proposalId]/page.tsx
  runs/page.tsx
  runs/[runId]/page.tsx
  runs/[runId]/observations/[observationId]/page.tsx
frontend/src/components/ai-assist/
  ai-assist-navigation.tsx
  overview-page.tsx
  observations-page.tsx
  observation-detail-page.tsx
  evidence-inspector.tsx
  proposals-page.tsx
  proposal-detail-page.tsx
  proposal-comparison.tsx
  score-explanation.tsx
  review-dialog.tsx
  runs-page.tsx
  run-detail-page.tsx
  run-progress.tsx
frontend/src/lib/adaptation-api.ts
```

Use typed DTOs and a shared fetch/error helper with the existing proxy. Do not
duplicate authentication/session-token logic in `adaptation-api.ts`. Server route
wrappers obtain tenant/session/capabilities; client components use TanStack Query.

Query keys include session scope, tenant, resource ID and filters. Reset/remove
cached evidence on sign-out, tenant change or session/authority change. Avoid
module-level caches that mix authenticated scopes.

Poll an active run's small status response every 10–15 seconds while the tab is
visible. Fetch events incrementally after the last sequence. Stop on terminal
status, on lease/access errors, and when the page is hidden. Completed snapshots
do not require polling. Use normal focus refetch for queue updates; avoid frequent
whole-history refreshes from every detail component.

Read persisted status directly after mutations and invalidate affected proposal,
feedback, summary and list queries. Do not optimistically mark a proposal approved
or redirect to a draft before the server confirms the transaction. A 409 keeps
the user's reason text available while showing the newly fetched review state.

Extract shared presentation components from Decision details only where the
contracts match: request fields, badges and score bands. Keep the observation
evidence adapter explicit. Verify that extraction preserves existing decision UI
behavior and its case links.

## 12. Display quality, accessibility and empty states

- Match Decision details' approximately 1280px content width, restrained borders,
  typography, spacing and responsive summary split. Reuse existing UI primitives.
- Desktop lists use readable tables; narrow screens use stacked rows with the
  same labels, filters and accessible actions.
- Use the existing outcome colors consistently. Proposal review status and finding
  confidence need their own labels; do not visually label every observation fraud.
- Explain timestamps with a displayed timezone; run-window boundaries remain
  unambiguous UTC even when individual timestamps use the user's display locale.
- Preserve exact IDs with wrapping/copy controls. Format currency with the supplied
  currency code; use safe fallbacks for unknown fields or numeric representations.
- Make inspectors/dialogs keyboard accessible with focus restoration, Escape,
  labelled controls, table headers and non-color-only state descriptions.
- Render AI text as text. If Markdown is later supported, use an established safe
  renderer and sanitized links; never render model-supplied HTML directly.
- Provide local section errors and retry actions without discarding already loaded
  evidence. Separate missing export data from failed network requests.

Required states: no runs yet, worker tables/migrations unavailable, reviewer not
configured, running with no result yet, completed with no findings, findings with
no proposals, partial historical coverage, omitted payload, unsupported legacy
response, no filter matches, failed run, stale baseline, reviewed by someone else,
permission revoked, and created draft no longer available.

No "Run now" or editable scheduler controls in the first release. These would
need separate job-enqueue, limits and authorization contracts. Do not start a
long-lived Codex subprocess from a frontend request handler.

## 13. Backend source changes

Within `backend/decision-engine-service`, add:

- `internal/domain/adaptation/`: typed read models, review actions and transitions.
- `internal/ports/adaptation.go`: list/detail repositories and transactional command
  operations with tenant identity and expected version.
- `internal/store/postgres/adaptation_repository.go`: bounded projections, cursor
  queries, receipts and tenant-consistent relationships.
- `internal/service/adaptation_service.go`: read assembly and safe projections.
- `internal/service/adaptation_review_service.go`: feedback and atomic conversion.
- `internal/httpapi/dto/adaptation.go`: browser-safe versioned contracts.
- `internal/httpapi/handlers/adaptation.go`: request parsing, policy and errors.
- Route wiring in `internal/httpapi/router.go` and documentation in the service's
  existing OpenAPI specification.
- Owner migrations and Python collector/persistence/logging changes described above.

Wire repositories/services through the existing application composition. Avoid a
new Python web service, direct browser SQL access or filesystem-backed API storage.
The API must work across service replicas even when worker artifacts are on a
different host.

## 14. Performance and operational checks

List SQL selects projections only. Detail SQL fetches the selected observation or
proposal, not every run response. Evidence is loaded on demand in bounded batches.
Avoid N+1 requests for scenario names, entities, canonical proposal links or rule
details; obtain list metadata with joins/projections or batched owner reads.

Evaluate plans and latency with representative scenarios/rule fan-out and at least
30 days of hourly runs. At up to 20 findings/hour, one tenant could have 14,400
findings in 30 days; evidence storage can be much larger. The transaction volume
still affects worker summaries, while API list costs should depend on page size
and indexed metadata, not on rescanning transactions.

Measure connection use across API replicas and the existing worker against the
shared PostgreSQL budget. Keep approval locks limited to affected resources.
Projection writes are bounded by the existing output limits and must not turn a
short finish transaction into an unbounded backfill.

Keep frozen evidence/result retention aligned with projection/event retention.
Record an explicit archive/unavailable state when evidence is archived; do not
delete audit history through UI actions. Any out-of-database archive/delivery work
uses an appropriate outbox or resumable process rather than assuming a database
commit also completes a network write.

## 15. Validation plan

### Backend and database

- Human authentication, capabilities, origin/proxy behavior and cross-tenant IDs.
- Cursor ordering with tied timestamps; filter-bound cursor validation and bounded
  query counts; no payload columns on lists.
- Schema-3 projection fidelity, missing/legacy fields and resumable backfill.
- Evidence values equal the frozen export; current transactions and out-of-allowlist
  data cannot replace or extend it.
- Exact deduplication occurrences link to the right canonical proposal and the
  right run-scoped observations.
- Approval/rejection/revision-request races with two reviewers; one committed action.
- Same idempotency key replay, same key/different body, different keys competing
  for one materialization, and current authorization on replay.
- Draft creation rollback if any rule/feedback/receipt write fails.
- Stale live baseline/model behavior, archived references and unsupported side
  configuration; no silent field loss.
- Preservation of stable identities, groups/snoozes, schedules and semantics;
  generated thresholds replace generic draft defaults.
- Approval creates no publication, live-pointer change or synthetic decision.
- Progress event bounds, safe error projection, heartbeat staleness and recovery.
- Revision lineage and feedback included in later bounded evidence with exact
  proposal/revision context.

Use disposable PostgreSQL databases and existing owner migrations for integration
tests. Never create/drop test schemas in the application database.

### Frontend

- Navigation and active state for desktop/collapsed/mobile sidebar.
- Deep links, URL filter restoration and correct tenant/session query isolation.
- Observation evidence and score panels match the existing Decision details design.
- Loading, empty, partial, failed, stale and permission-denied states.
- Keyboard/focus behavior and tables on narrow screens.
- Feedback required fields, submit-once behavior, conflict recovery and draft links.
- Status polling stops appropriately and never downloads full evidence repeatedly.
- No unsafe HTML, raw prompts, stack traces, credentials or invented evaluation
  results reach the interface.
- Playwright coverage using the existing test setup, TypeScript/build checks and
  lint checks appropriate to changed files; run existing decision-detail tests if
  shared presentation components are extracted.

### End-to-end acceptance scenario

1. Run the isolated synthetic reviewer and persist schema-3 output in a retained
   disposable test environment. The current smoke launcher drops its database, so
   it needs a dedicated integration fixture mode for API/UI tests.
2. Sign in as a test tenant user and open AI Assist.
3. See the completed hour and its observations/proposal without reading local files.
4. Inspect a 9,000 USD example, its zero-score approval and exported no-hit rule.
5. Read the proposed velocity condition, score reasoning and provisional limits.
6. Approve once and open exactly one editable native draft; verify nothing published.
7. In separate test cases, reject/request revision, verify actor/reason history,
   and confirm the next review receives the appropriate feedback.
8. Sign in as another tenant and confirm none of those resources are visible.

## 16. Implementation sequence and acceptance gates

| Phase | Deliverables | Acceptance gate |
| --- | --- | --- |
| 1. Contracts and storage | Capability catalog, safe DTOs, projections/indexes, canonical occurrence links, bounded backfill | Tenant/isolation tests and representative query plans pass |
| 2. Read API and UI | Summary/run/observation/proposal reads, typed client, AI Assist sidebar and all read/detail screens | Persisted results visible with real evidence; existing Decision details remains intact |
| 3. Human review | Feedback commands, review versions/idempotency, atomic approval-to-draft, review dialogs and history | Race/rollback tests pass; exactly one unpublished draft; reasons retained |
| 4. Progress and revision completion | Persisted safe stage timeline, incremental polling, priority revision context and explicit lineage | Progress works without shared local files; request-to-new-proposal path is observable |
| 5. Deployment and verification | Migration rollout, role grants, API/frontend deployment, supervised tenant run | Measured bounded reads and coherent audit/history; runtime gaps documented |

Deploy additive migrations before the worker/API versions that require them.
Update auth catalog and role grants deliberately, deploy the writer/projection
backfill, then enable read screens. Deploy review commands only with their complete
atomic materialization path. A disabled or unavailable reviewer must have an honest
empty/configuration state, not a demo success response.

The existing `postgres-dev` readiness check reported WAL errors and missing
adaptation migrations. Resolve that environment separately before enabling live
application-data reviews; the prior Codex and database tests used isolated data.
No repair, migration, endpoint or UI change is performed by this planning document.

## 17. Completion criteria

The feature is complete when a permitted user can enter **AI Assist** from the
sidebar, inspect actual persisted hourly findings with transaction/evaluation
evidence, understand and compare suggested rules/scores, and complete a review
action whose state survives refresh and concurrent access. Approval must yield an
editable native draft, rejection/revision reasons must reappear in later review
context, and all resources must remain tenant scoped and efficiently paginated.

Related documentation:

- [Running and understanding the reviewer](RUNNING_AND_UNDERSTANDING_THE_REVIEWER.md)
- [Worker setup and existing contracts](../README.md)
- [Original adaptation implementation plan](../../../ADAPTIVE_SCENARIO_FEEDBACK_IMPLEMENTATION_PLAN.md)
