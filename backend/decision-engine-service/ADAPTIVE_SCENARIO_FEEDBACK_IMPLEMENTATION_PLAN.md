# Adaptive scenario feedback implementation plan

Date: 2026-11-30
Status: Hourly worker, AI Assist APIs/UI and approval-to-draft conversion implemented; deployment configuration pending.

Implementation: [Hourly adaptation reviewer](tools/adaptation-review/README.md).
The worker includes shared-database run tracking and summaries, bounded evidence
collection, Codex invocation, AST correction attempts and pending-proposal storage.
Human review APIs/UI and atomic approval-to-draft conversion are implemented.
The worker uses a decision-owned SQL read contract and local Go AST helper; the
Go service exposes tenant-scoped adaptation APIs to the AI Assist frontend.
Historical replay remains outside the implemented scope.

The detailed next-phase endpoint contracts, AI Assist sidebar/screens, storage,
approval workflow and rollout are specified in the
[AI Assist API and frontend implementation plan](tools/adaptation-review/docs/AI_ASSIST_API_AND_FRONTEND_IMPLEMENTATION_PLAN.md).

## Objective

Introduce a scheduled Python job that reviews transaction activity, persisted decisions, rule evaluations, active scenarios, and human feedback using `codex exec`. Produce evidence-backed proposals for new scenarios or revisions to existing scenarios. Let fraud-system users approve, reject with reasons, or request revisions. Preserve that feedback as context for subsequent reviews.

Approval creates a native scenario draft. Validation, testing, commit, and publication remain explicit stages of the existing scenario lifecycle.

## Existing system and reusable capabilities

The assessment is based on repository source and migrations. Running database contents, applied migrations, production volumes, and deployed behavior have not been verified.

| Area | Existing data or behavior | Reuse |
| --- | --- | --- |
| `core.decisions` | Tenant, object ID/type, scenario ID, iteration ID, outcome, score, timestamp, and request body | Connect results to evaluated objects and scenario versions |
| Decision request body | Object ID/type, normalized evaluated fields, and model revision on prepared evaluations | Preserve the transaction values used during evaluation |
| `core.rule_executions` | Rule identity/name, outcome, score modifier, skip reason, and evaluation tree | Explain matches, misses, skipped conditions, and score contributions |
| Scenarios and iterations | Trigger formula, rules, thresholds, schedule, evaluation semantics, and live iteration pointer | Establish the current baseline and create revised drafts |
| Data model | Tenant-specific tables, fields, types, enums, links, and revision information | Restrict proposals to available data and supported relationships |
| `core_ingestion.ingestion_audit` | Object identity, model revision, mode, status, normalized payload, and timestamp | Inspect activity beyond objects that produced decisions |
| `core.investigator_reviews` | Human approve/decline, findings, actor, case/resource, and timestamp | Supply human adjudication separately from machine outcomes |
| Authoring lifecycle | Create draft, clone iteration and rules, validate, commit, prepare, and publish | Materialize approved proposals through decision-engine business rules |

Relevant source:

- [Decision persistence and request body](internal/service/decision_service.go)
- [Decision reads and list projections](internal/store/postgres/decision_repository.go)
- [Rule execution persistence](internal/store/postgres/rule_execution_repository.go)
- [Evaluation evidence structure](internal/domain/ast/evaluation.go)
- [Draft creation and iteration cloning](internal/service/iteration_service.go)
- [Validation service](internal/service/validation_service.go)
- [Publication service](internal/service/publication_service.go)
- [Test-run evaluation](internal/service/testrun_service.go)
- [Investigator review storage](internal/migrations/metadata/000018_investigator_reviews.up.sql)
- [Ingestion orchestration and audit payloads](../ingestion-service/internal/service/ingest_service.go)
- [Tenant record writes](../ingestion-service/internal/store/postgres/tenant_data_writer.go)
- [Data-model definitions](../data-model-service/internal/domain/datamodel/model.go)

## Constraints and gaps

1. **Decision history is not complete transaction coverage.** A false scenario trigger returns without inserting a decision. Use ingested activity alongside decisions. An absent decision does not prove that evaluation ran and returned false; it can also reflect missing execution or delivery.
2. **Decision lists omit transaction bodies.** Detail reads include them, but one detail request per decision would create an expensive export path. Add a bounded bulk evidence contract.
3. **Current records are mutable.** Tenant records are updated in place. Ingestion audit PATCH payloads may contain only changed fields. Do not treat either as a complete historical snapshot without reconstruction and completeness checks.
4. **Decision counts differ from transaction counts.** A transaction can produce multiple scenario decisions. Keep transaction, evaluation, and ingestion-event counts separate and document deduplication rules.
5. **Machine outcomes are not confirmed fraud labels.** Investigator reviews provide useful adjudication but currently cover eligible review decisions. Proposal approval is also not a fraud label. Report unlabeled data explicitly.
6. **Existing AI endpoints are stubs.** AST description and rule-generation handlers currently return HTTP 501. The scheduled review integration is new work.
7. **Existing test runs are not historical replay.** They use the current clock and current related data, and require a live iteration. Additional evaluation support is needed for historical comparisons and entirely new unpublished scenarios.
8. **Scenario capabilities are not service-enabled.** Introduce narrow internal contracts and dedicated service capabilities; do not give the Python worker a human token.

## Architecture and ownership

All services continue using the same logical PostgreSQL database. Decision-engine owns adaptation tables, migrations, proposal validation, review state, and conversion into scenario drafts. Ingestion and data-model retain ownership of their data and mutation rules.

The Python process owns scheduled orchestration, bounded evidence preparation, deterministic summaries, invocation of Codex, and submission of results. Reuse Go validation and evaluation semantics rather than implementing a second rule engine in Python.

For cross-service reads, define versioned service contracts or documented owner-maintained SQL views. Shared storage permits efficient reads but does not remove tenant authorization or authorize arbitrary cross-service writes.

```mermaid
flowchart LR
    A[Scheduled Python job] --> B[Tenant evidence bundle]
    B --> C[Codex pattern review]
    C --> D[Validate and store proposals]
    D --> E[User review]
    E --> F[Approve: create scenario draft]
    E --> G[Reject or request revision: save reasons]
    G --> B
    F --> H[Test, commit and publish]
```

## Evidence collection

Each run handles one tenant and a bounded analysis window. Capture:

- Current live scenarios, their rules, triggers, thresholds, schedules, and evaluation semantics.
- Historical iterations referenced by decisions in the window, preserving the distinction between historical behavior and the current baseline.
- Decisions and normalized request bodies, plus associated rule executions and evaluation evidence.
- Successful ingestion activity and relevant tenant records, with PATCH and historical-completeness limitations recorded.
- Investigator findings, previous proposals, pending proposals, proposal revisions, and relevant feedback.
- Tenant model snapshot, revision identifiers, a snapshot content hash, and the supported AST function contract.

Use keyset pagination, bounded projections, and batched relationship reads. Scope every query by tenant. Rule execution rows must inherit tenant scope through their owning decisions. Avoid N+1 detail calls and full-history loads.

Use separate checkpoints for decisions, ingestion, and feedback. A review received today about an old transaction must enter the next run. Overlap windows and deduplicate stable source identities to handle late commits. A timestamp cursor alone does not guarantee complete capture; define a reconciliation policy and test it.

Persist an evidence manifest with source identifiers, windows, counts, sampling policy, content hashes, missing-data indicators, and checkpoint boundaries. Do not keep a database transaction open while Codex runs.

## Deterministic analysis and Codex review

Calculate counts and summaries before invoking Codex:

- Transaction and decision volumes by outcome, scenario, and iteration.
- Rule hit, miss, skip, and snooze rates.
- Score and available numeric-field distributions, segmented appropriately, including currency where relevant.
- Changes between comparable periods and relevant groups.
- Investigator adjudication patterns and overlap between existing rules.
- Activity outside persisted decision coverage, with uncertainty distinguished from confirmed non-triggering evaluations.

Send bounded representative examples across ordinary and suspicious activity. Preserve relationships needed for analysis using tenant-scoped pseudonymous identifiers where appropriate. Record sampling bias and label coverage. Do not present sample counts as population totals or claim fraud precision without suitable labels.

Codex receives the evidence bundle, supported AST contract, current baseline, and relevant prior feedback. Its response must allow zero proposals and return structured proposals containing:

- Proposal kind: new scenario or revision to an existing scenario.
- Target object type and optional existing scenario/baseline iteration.
- Observed pattern, rationale, and evidence references.
- Proposed trigger/rule AST, score modifiers, and thresholds.
- Required fields and relationships.
- Expected impact, assumptions, and validation still required; estimates must be identified as estimates.
- Relevant prior feedback and an explanation for reconsidering a rejected pattern.

Treat transaction text and feedback as data, not instructions to the agent. Validate source references and AST independently; schema-constrained JSON alone does not establish correctness.

## Codex execution contract

The locally inspected CLI was `codex-cli 0.156.1`. The following options were available:

```text
codex exec --sandbox read-only --ephemeral --output-schema recommendation.schema.json --output-last-message recommendation.json -
```

Invoke with a Python subprocess argument list, a fixed working directory, and the prompt on stdin. Use an isolated evidence directory; add `--skip-git-repo-check` if that directory is outside a Git repository. Pin and verify the deployed CLI version.

The Codex process should receive only the approved bundle and its own required authentication. Do not expose database credentials, application signing keys, or application mutation tools. Use explicit runtime isolation and controlled configuration rather than relying solely on prompt instructions. The orchestrator writes the final-response artifact through the CLI output option.

Enforce a process timeout, bounded output and input sizes, retry limits, and a run usage budget. Distinguish process failure, authentication/rate-limit failure, invalid output, and a successful review with no suggestions. Optional `--json` output is an event stream; parse the final-response artifact separately.

Reference: [Codex non-interactive mode](https://learn.chatgpt.com/docs/non-interactive-mode), checked 2026-11-30. No Codex review was executed against application data during planning.

## Proposed persistence

Add decision-engine-owned tables through its migration chain:

| Proposed table | Responsibility |
| --- | --- |
| `core.adaptation_runs` | Windows, evidence manifest/hash, checkpoints, lease, attempts, status, errors, prompt/model/CLI versions, and usage |
| `core.adaptation_proposals` | Tenant, run, proposal kind, target scenario, baseline iteration, current revision, status, and resulting scenario/draft IDs |
| `core.adaptation_proposal_revisions` | Immutable generated and human-edited proposal content, evidence, AST changes, and validation results |
| `core.adaptation_feedback` | Immutable actor, action, reason code, explanation, exact proposal revision, and timestamp |

Enforce tenant-consistent references, idempotency keys for run submission and user actions, and uniqueness sufficient to prevent duplicate materialization. Preserve generated content and human edits as separate revisions. Choose indexes from actual queue, lookup, and export queries; verify representative query plans before claiming performance.

Keep run execution status separate from proposal review status. A failed Codex call must not become a successful empty review. A rejected proposal remains available as historical context.

## Review and feedback lifecycle

1. Validate Codex output structure, evidence references, tenant consistency, field availability, supported functions, and AST types.
2. Store valid suggestions as draft proposals. Invalid output is recorded as an explicit run/validation failure rather than silently accepted.
3. Show the user the pattern, evidence, proposed changes, baseline version, assumptions, available test results, and relevant earlier feedback.
4. Offer approve, reject, edit, and request revision. Rejection requires a reason. Revision requests retain the original proposal and attach feedback to it.
5. Approval records the exact revision and atomically creates a native draft. For an existing scenario, clone the baseline iteration and apply changes. For a new scenario, create an unpublished scenario and its draft.
6. Recheck the baseline and model before materialization. If they changed, mark the proposal stale and require revalidation against current state.
7. Validate, test, commit, prepare, and publish through the existing lifecycle. Proposal approval does not automatically publish.

Serialize conflicting review actions using explicit version checks and narrow locks. Create the draft and its proposal linkage in one decision-engine transaction; retries must return the same result. Use transaction-scoped authoring helpers and preserve cache invalidation. Do not hold locks during Codex or other network calls.

Useful rejection reason codes include legitimate business behavior, insufficient evidence, excessive review volume, duplication, unavailable data, and unsuitable thresholds.

Future runs retrieve relevant feedback by tenant, object type, scenario, rule identity, and pattern. Exact fingerprints help deduplication, but retrieval must also account for similar patterns expressed differently. Reconsideration should identify what new evidence addresses the earlier reason. This is persisted context retrieval, not automatic model training or reliance on CLI session memory.

## Replay and effectiveness validation

Extend the Go evaluation path with explicit historical evaluation time and controlled related-data access. Replaying only the saved transaction fields cannot reproduce velocity, related-record, list, or risk-context behavior when that historical context is unavailable. Record those limits instead of presenting an exact replay claim.

Support evaluation of entirely new unpublished scenarios without requiring a live iteration. Keep comparisons free of live decision, workflow, screening-provider, and publication effects. Define how snoozes and other runtime inputs are handled.

Measure old-versus-proposed outcomes, alert volume, overlap, and results on available adjudicated examples. Use later time periods or held-out evidence where possible. Report label coverage and selection bias. Subsequent proposal acceptance is a product feedback signal; transaction adjudication and downstream outcomes are effectiveness signals.

## Python job and operational behavior

Proposed entry point:

```text
python -m adaptation_review --config config.local.json --tenant <tenant-id>
```

Processing sequence:

1. Claim the tenant/window with a renewable lease and persist the run identity.
2. Export evidence and persist its manifest.
3. Calculate summaries and retrieve relevant feedback.
4. Invoke Codex with the bounded bundle.
5. Validate and idempotently submit proposals to decision-engine.
6. Mark the run complete and advance checkpoints only after durable persistence.

Use cron or the deployment's scheduler to start a one-shot process. Make cadence, analysis window, sample limits, concurrency, and usage budget configurable. Start with explicit tenant selection and expand only after representative validation.

The initial implementation targets hourly windows for workloads above 200,000
transactions/day. Each invocation catches up a bounded number of hours, replaces
overlapping summary buckets, and supplies historical summaries plus bounded
examples to Codex. Sources use synchronized checkpoints: every source must
succeed before the common checkpoint advances. Cadence is set by the scheduler;
the current bucket/window size is one hour.

Use bounded retries and recover expired leases after crashes. Prevent duplicate proposals after an uncertain response or process restart. Respect the database-wide pool and CPU/I/O budget across all services; set small worker concurrency and query timeouts based on measured load.

Add dedicated service authentication for evidence collection and proposal submission. Keep human review and publication permissions distinct. Where UI notifications require asynchronous delivery, use an outbox committed with the relevant proposal state.

## Implementation phases and acceptance criteria

### Phase 1: Evidence export and run tracking

- Add adaptation run storage, authenticated export contracts, source checkpoints, and manifests.
- Build a Python dry-run exporter and deterministic summaries without invoking Codex.
- Verify tenant isolation, pagination completeness, late feedback, duplicate source handling, PATCH limitations, bounded queries, and representative query plans.

### Phase 2: Codex proposal generation and validation

- Add prompt/output schemas, subprocess integration, proposal persistence, and validation.
- Accept zero proposals as a valid outcome and distinguish all failure paths.
- Verify timeout/crash recovery, malformed output, unsupported AST, fabricated evidence references, and idempotent submission.

### Phase 3: User review and durable feedback

- Add proposal list/detail and review APIs, revision history, reason codes, and the review UI.
- Add relevant feedback retrieval to subsequent review bundles.
- Verify permissions, immutable history, required rejection reasons, revision linkage, concurrent actions, and safe retries.

### Phase 4: Approval-to-draft conversion

- Add atomic new-scenario or cloned-iteration materialization with explicit baseline checks.
- Verify rollback, stale baseline/model handling, tenant relationships, duplicate approval prevention, and cache behavior.
- Confirm approval creates drafts and never publishes them automatically.

### Phase 5: Replay and effectiveness measurement

- Add historical evaluation contracts and evaluation of unpublished scenarios.
- Verify clock control, related-data boundaries, no live side effects, and explicit reporting of incomplete historical context.
- Establish measured operating limits and compare proposal outcomes over time.

Use isolated disposable databases for integration tests. Test migration ordering and shared-schema compatibility. Do not run destructive setup against the application database.

## Initial implementation boundary

Begin with Phase 1 and Phase 2: trustworthy evidence export, tracked scheduled runs, structured Codex suggestions, and independently validated stored proposals. Add the review UI and approval-to-draft conversion after that path is demonstrably reliable.

The initial Python worker, owner migrations, Go validation helper and tests are
implemented. Review APIs/UI, scenario materialization and production scheduling
are not yet implemented or deployed. Deployment placement, evidence retention,
sample sizes, reconciliation cadence and operating budgets still need to be
selected using actual data volumes and deployment requirements.
