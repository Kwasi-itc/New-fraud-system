# AI Assist tenant setup assistant

The setup assistant helps an administrator start a tenant. Given the tenant's
data model, existing statistical definitions and a bounded sample of recent
ingestions, a language model suggests:

- **statistical definitions** (ingestion-owned entity profiles and seen-value sets),
- one **anomaly feature set** (decision-engine-owned model inputs), and
- one **starter scenario** (rules, scores and thresholds).

The result is one **pending suggestion**. A person reviews every item and
accepts or rejects it individually. Accepted items are created through the
owning service's own API. The worker never creates a definition, feature set
or scenario, and never publishes, binds an alias or trains a model.

Suggestions are validated for **syntax and type correctness only**. They are
not validated for effectiveness. Scores and thresholds are provisional until
they are tested on the tenant's data.

## Flow

1. A human queues a setup request: a row in `core.adaptation_run_requests`
   with `mode='setup'` and an optional `setup_description` (at most 4000
   bytes). A setup request has no explicit window.
2. The dispatcher runs the worker with `--request-id`. `Store.claim`:
   - fails the request with `failure_code='model_calls_disabled'` if model
     calls are not enabled for the tenant (see below);
   - takes the tenant lease;
   - creates a run with `mode='setup'`;
   - sets the sample window to the `setup_sample_days` (default 7) days ending
     at the request time, less the ingestion delay.
3. `setup_runner.run_setup` takes the following steps (the per-item records,
   JSON decoding with position, model call and attempt record live in
   `model_items.py`, shared with the hourly review, which uses the same
   correction and partial-acceptance approach):
   - calls both read-only contracts with empty inputs to get the data model,
     the rule catalogue, the feature allow-list and the name rules;
   - collects the evidence bundle (see below) and stores it on the run;
   - asks the configured model provider for a `tenant_setup_v2` response
     (expressions in the compact text form, see "Expression format");
   - validates every item (see "Validation per attempt"). Valid items are
     kept. While attempts remain (`max_attempts`), a correction attempt sends
     back only the failing items with their findings and asks for
     replacements keyed by `item_id` (see "Per-item correction loop");
   - after the last attempt, drops the items that still fail and the items
     that depend on them, and re-validates the remainder (see "Partial
     acceptance"). The request fails only when nothing valid remains.
4. A valid suggestion (complete, or the valid remainder with its dropped items
   listed) is stored in one short transaction under the lease. That
   transaction writes:
   - a proposal and revision 1, with `generator_provider` and `generator_model`
     set;
   - the run occurrence and the run result;
   - the request completion.

   The review checkpoint (`core.adaptation_state.last_completed_end`) never
   moves. An identical suggestion (same fingerprint, explanations ignored) is
   recorded as a duplicate occurrence of the existing proposal.

Each attempt is stored immutably in `core.adaptation_attempts`, including its
`generator` metadata: provider, model, latency, usage and retries.

## Expression format

The model writes every expression (feature `expression`, rule `formula`,
scenario `trigger_formula`) as one line in a small function-call language,
parsed by `adaptation_review/expression_text.py` into exactly the canonical
AST the validators and the services already use:

| Written | Canonical AST |
|---|---|
| `20000`, `0.95`, `true`, `false`, `null`, `'payout'` | `{"constant": …}` (text in single quotes; `\'` is a quote, `\\` one backslash, any other backslash is kept, so `'\d+'` is the regular expression `\d+`) |
| `$amount` | `{"function":"field_ref","named_children":{"field":{"constant":"amount"}}}` |
| `gte(a, b)` | `{"function":"gte","children":[a, b]}` |
| `z_score(value: v, profile: 'p')` | `{"function":"z_score","named_children":{"value": v, "profile": {"constant":"p"}}}` |
| `['web', 'app']` | `{"constant": ["web", "app"]}` (literals only) |
| `agg('t', 'f', 'COUNT', filter…)` | `Aggregator` with `tableName`, `fieldName`, `aggregator` constants and `filters: List(filter…)` |
| `where('f', '=', v)` (inside `agg` only) | `Filter(tableName: <agg table>, fieldName: 'f', operator: '=', value: v)` |
| `within('created_at', 'PT1H')` (inside `agg` only) | the two filters `created_at >= TimeAdd(timestampField: $created_at, duration: 'PT1H', sign: '-')` and `created_at <= $created_at` |

Empty `children` / `named_children` are omitted, as the rule editor does. The
helper shapes are those of `tools/local-demo/demo_specs.py`, which the demo
seeds through the real validators; `tests/test_expression_text.py` checks that
every example in `setup_instructions.txt` expands to exactly the AST the demo
helpers build (fixtures in `tests/fixtures/demo_spec_asts.json`) and that every
demo rule and feature round-trips. `agg`, `where` and `within` are reserved: a
run fails early if the rule catalogue ever defines a function of that name.

The parser is strict and bounded: at most 32,768 characters and 32 nesting
levels of text, and the expanded AST must pass the same checks as hourly
proposals (`schema.check_ast`: depth 32, 1,000 nodes, finite numbers). Every
error names the character position (and line/column) and shows up to 40
characters either side, marked `<HERE>`, for example
`expected ',' or ')' in the arguments of gte( opened at character 1; found '4' (character 64, line 1 column 64); near: ...unt, profile: 'ai_setup_wallet_amount') <HERE>4)`.

For compatibility the parser also accepts, leniently, a canonical AST given as
a JSON object or as a JSON string whose first non-blank character is `{`
(version-1 responses, replay files, providers that send objects). Its errors
carry the position too, plus a bracket analysis (`']' at character 1042
cannot close '{' opened at character 43; expected '}'`), the failure mode
observed live.

### Why expressions stay strings

The canonical AST cannot be expressed in a strict structured-output schema,
and strict modes cannot help inside a string:

- `named_children` is an open map. OpenAI strict structured outputs (which
  OpenRouter forwards with `strict: true`) "require developers to set
  `additionalProperties: false`" and every field to be `required`; Amazon
  Bedrock structured outputs return a 400 `ValidationException` for any object
  without `additionalProperties: false`; the Claude structured-outputs
  documentation lists the same requirement.
- The AST is recursive. Bedrock and Claude structured outputs list "Recursive
  schemas" as not supported. OpenAI supports recursion but only "up to 10
  levels of nesting"; an aggregate with a time window is 12+ levels.
- A string is opaque to constrained decoding, so the outer response always
  parsed in the live failure while 9 of 24 nested AST strings had a `]` where
  `}` was required or a missing final `}`, all in expressions over 1 KB.

A pair-list encoding (`[{name, value}]`) could be described for OpenAI-style
recursion within 10 levels only and is longer than the AST, so no provider mode
offers a nested expression object worth adding. The compact text form works
with every provider and mode and is 4–6 times shorter. Sources (checked
December 2026): developers.openai.com/api/docs/guides/structured-outputs
("Supported schemas"), docs.aws.amazon.com/bedrock/latest/userguide/structured-output.html,
platform.claude.com/docs/en/build-with-claude/structured-outputs,
openrouter.ai/docs/features/structured-outputs ("strict modes may also restrict
which JSON Schema features you can use").

The hourly review (`schema.py`, `formula_json` strings) still uses canonical AST
JSON; it could adopt the same parser later.

## Response schemas

- `tenant_setup_v2` (full response): `schema_version: 2`, `summary`,
  `limitations`, `definitions[]`, `feature_set|null` (with `features[]`),
  `scenario|null` (with `rules[]`); expressions in `expression`, `formula`,
  `trigger_formula`.
- `tenant_setup_correction_v2`: `definitions[]`, `features[]`, `rules[]`
  (replacements, each keeping its `item_id`), `feature_set|null` and
  `scenario|null` (header fixes without their item lists), and
  `withdraw_item_ids[]`.
- `tenant_setup_v1` (`schema_version: 1`, AST JSON strings in
  `expression_json`, `formula_json`, `trigger_formula_json`) is still accepted
  and normalised to the same internal form.

Both v2 schemas are strict-mode compatible (closed objects, every property
required, 9 union-typed properties; Bedrock allows 16). `tests/test_setup.py`
asserts this.

## Validation per attempt

Every item is validated on its own. Every finding carries
`{item_id, source, code, message}`; each item ends `valid`, `failed` or
`unverified` (not checked by the decision contract because its feature set or
scenario header was unusable).

| Source | Checks |
|---|---|
| `local` | JSON Schema per item (`schema`); non-empty reasons; known object types; minimum rule score; strictly increasing thresholds; a feature set needs a feature and a scenario a rule; expressions parse (`invalid_expression` for compact text, `invalid_ast` for AST JSON, with position and snippet); size limits |
| `ingestion_definition_validation` | `definition-contract`, ingestion's own definition rules: field existence and types, kind-specific settings, name pattern and uniqueness against existing definitions |
| `rule_validation` | `adaptation-contract` setup mode: trigger and every rule, with proposed definitions overlaid as hypothetically ready |
| `feature_set_validation` | `adaptation-contract` setup mode: anomaly feature-set draft validation (kinds, null policy, allow-listed functions, aggregator limit) |

The decision contract receives the items whose expressions parsed, so one
broken expression no longer hides the findings of the others. Proposed
definitions are overlaid only after ingestion has accepted them, so a rule
that depends on a rejected definition is reported as invalid.

A missing, malformed or duplicate `item_id` is replaced deterministically by
`<section>-<n>` (the headers are always `feature_set` and `scenario`); the
rename is recorded in the attempt's `notes`.

If the contract reports a different tenant model revision or aggregate policy
than at the start of the run, the run aborts. The model can't correct that: it
needs a rerun with fresh evidence.

## Per-item correction loop

After an attempt with failing items, the next attempt sends a correction
context with task `replace_failing_items`:

- `failing_items`: each failing item's current content (a header without its
  item list) and its findings, including the expression position and snippet;
- `replaceable_item_ids`: the failing items, plus all items of a failing
  feature set or scenario header (set-level findings such as the aggregator
  limit can only be fixed in the items);
- `kept_definitions` and `kept_items` (ids and names), so replacements can
  reference kept definitions and avoid duplicate names.

The answer (`tenant_setup_correction_v2`) is merged deterministically: each
replacement replaces the item with the same `item_id` in place, header fixes
keep the existing item lists, and replacements or withdrawals for ids that were
not requested are ignored and noted. Withdrawn items are removed and listed as
dropped. The whole set is then validated again, dependencies included.

An unusable answer (not JSON, top-level schema violation, malformed output)
changes nothing; the next attempt repeats the request with the previous
errors. Before any items exist, a repeat is a full response again (task
`full_response_again` with `previous_errors`).

## Partial acceptance

If items still fail after the last attempt, the worker drops:

1. every failing item (cause `invalid`) and every item still unverified;
2. to a fixpoint, items whose feature set or scenario was dropped, a feature
   set or scenario left without items, and items that depend on a dropped
   definition, through a `proposed` reference or a `missing` reference to the
   dropped definition's name (cause `dependency`; an item that also failed on
   its own is labelled by the dependency);

and validates the remainder again, repeating until it is valid (each round
removes at least one item). The suggestion is stored if anything remains: at
least one definition, feature or rule. Otherwise the request fails
(`ValidationExhausted`) and nothing is stored.

Dropped items are recorded plainly: content `dropped_items`
(`[{item_id, section, cause: invalid|dependency|cap|withdrawn, reasons[], name?}]`),
the same list in the revision's `validation.dropped_items`, and a limitation
line (`Dropped during validation: N item(s) (…) are not part of this
suggestion; …`). The AI Assist page lists them under **Dropped during
validation** with their reasons. They are not items of the suggestion: the
decision-engine service does not decode them, so they can never be decided or
applied, and apply logic only ever sees the stored items.

## Output budget and item caps

The instructions ask for at most **4 definitions, 12 features and 8 rules**
(`DEFAULT_CAPS`) with short reasons. A full response beyond a cap keeps the
first items and drops the rest (cause `cap`). `MAX_DEFINITIONS` 10,
`MAX_FEATURES` 30 and `MAX_RULES` 25 remain the outer bound shared with the Go
service. The caps follow from the live run: 25 items in the verbose form took
13,841 completion tokens (7,990 reasoning); a smaller, better-reasoned set is
more useful to a reviewer and leaves room in the output budget.

When a full response is cut off at the output-token limit (`TruncatedOutput`)
there is nothing to keep: the next attempt is a full request again whose
instructions add an **OUTPUT BUDGET** block with the reduced caps (2
definitions, 6 features, 4 rules; `REDUCED_CAPS`), which are then enforced.
When a correction is cut off, the valid items are kept and the next correction
requests only the first half of the failing items, saying so. See
AI_ASSIST_MODEL_PROVIDERS.md "Output budget and timeouts" for `max_tokens`
(OpenRouter default 32000) and the per-attempt timeout.

## Progress

Each attempt emits `setup.attempt.started` (`attempt`, `attempt_kind`
full|correction, `items_requested`, `max_definitions`, `max_features`,
`max_rules`), the `model_attempt.*` stage events, and `validation.verdict`
(`items_valid`, `items_failing`, `items_unverified`, `items_dropped`,
`definitions`, `features`, `rules`, `truncated`). Final dropping emits
`setup.items_dropped`. They are persisted in `core.adaptation_run_events`
(the run timeline of the AI Assist page) and printed by
`demo.sh ai-assist suggest` while it waits. Each attempt row in
`core.adaptation_attempts` stores the model's answer and a validation with
`attempt_kind` and `notes`.

## Contracts

Both commands are read-only. They read JSON on stdin and write JSON on
stdout. Neither has database access. They use the signed data-model client and
the same validators as the services' HTTP handlers.

### `adaptation-contract` (decision engine), setup fields

Request:

```json
{
  "tenant_id": "…",
  "candidates": [{"trigger_formula": {…}, "rules": [{"formula": {…}, "score_modifier": 20, …}], …}],
  "statistical_definitions": {
    "existing": [{"kind": "profile", "name": "…", "status": "ready", "table_name": "…", "entity_field": "…",
                  "value_field": "…", "value_type": "float", "partition_field": "", "segment_field": ""}],
    "proposed": [{"kind": "seen_value_set", "name": "…", "status": "active", …}]
  },
  "feature_sets": [{"name": "…", "object_type": "…", "features": [{"name": "…", "kind": "numeric",
                    "expression": {…}, "categories": [], "null_policy": {"impute": 0, "missing_indicator": false}}]}]
}
```

If `statistical_definitions` and `feature_sets` are omitted, the request and
response are exactly the hourly reviewer's:
`{model, rule_functions, aggregate_policy, validations}`.

In setup mode the response also includes:

- `candidate_references[c][0]`: references made by the trigger of candidate `c`.
- `candidate_references[c][1+k]`: references made by rule `k` of candidate `c`.
- Each reference: `{kind, name, source: existing|proposed|missing, status}`.
- `feature_validations`: `[{name, valid, details: [{feature?, code, message}], features: [{name, references}]}]`.
- `feature_functions`: the allow-list of functions a feature may use.
- `name_constraints`: `{anomaly_alias, anomaly_feature_set, anomaly_feature}`.

Existing definitions that are not ready (profiles) or not active (sets) make
their dependants invalid, as they would at creation time.

### `definition-contract` (ingestion)

Request:

```json
{"tenant_id": "…",
 "definitions": [{"kind": "profile", "name": "acct_amount", "table_name": "payments", "entity_field": "account_id",
                  "time_field": "created_at", "value_field": "amount", "partition_field": "", "segment_field": "",
                  "value_window_days": null, "min_samples": null}],
 "existing": [{"kind": "profile", "name": "legacy"}]}
```

Response:

```json
{"model_revision": "…",
 "name_constraints": {"profile": {"pattern": "…"}, "seen_value_set": {"pattern": "…"}},
 "results": [{"valid": true, "errors": [], "value_type": "float"}]}
```

`results` has one entry per definition, in request order.

## Stored suggestion

`core.adaptation_proposal_revisions.content` keeps the stored format the
decision-engine service (`internal/domain/adaptation/setup.go`) and the
frontend read, whatever schema the model answered in: `schema_version: 1`,
`summary`, `limitations`, `definitions[]`, `feature_set|null`, `scenario|null`,
with canonical AST JSON strings in `expression_json`, `formula_json` and
`trigger_formula_json`. Each item is extended with:

- `depends_on`: `[{kind, name, source: existing|proposed|missing, status, item_id|null}]`.
  `item_id` names the proposed definition, if there is one.
- `warnings`: validator warnings, such as aggregate cost notes.
- `value_type`: on definitions, as resolved by ingestion.
- `expression_text` / `formula_text` / `trigger_formula_text`: the model's
  compact text, for review (absent for AST JSON answers). The AST JSON is
  authoritative.

It also includes these top-level fields:

- `kind: "tenant_setup"`, `title`, `object_type`
- `scenario_id: null`, `baseline_iteration_id: null`
- `model_revision`, `data_window`, `generator: {provider, model}`, `notice`
- `response_schema_version` (1 or 2) and `dropped_items` (see above)

`validation` holds the final verdict:
`{valid, errors, items: {item_id: {section, status, depends_on, warnings, value_type?}}, model_revision, dropped_items, notes}`.
The fingerprint covers the stored configuration only, so v1 and v2 answers
with the same ASTs deduplicate.

Apply items in dependency order. Create definitions first. A profile becomes
usable only once ingestion reports it `ready`. A rule or feature whose
dependency was rejected can't be applied.

## What leaves the deployment

The evidence bundle sent to the model provider contains:

- schema metadata: object types, field names and types, enum values, links;
- names, status and fields of existing definitions;
- names of existing feature sets and scenarios;
- the administrator's description, treated as context rather than instructions;
- per-field aggregate statistics of the sample: fill rate, distinct count and
  JSON type.

Field **values** are exported only for fields allow-listed in
`evidence_fields[object_type]`: numeric min, max, p50 and p95, and the top 10
values of string fields with at most 20 distinct values. Record identifiers and
payloads are never exported.

The sample reads at most `setup_sample_limit` (default 5000) of the most recent
successful rows per object type from `core_ingestion.ingestion_audit`. The
query is tenant-scoped and served by
`ingestion_audit_tenant_object_type_created_idx`. The bundle must also fit
`max_bundle_bytes`.

## Opt-in and kill switch

AI Assist is opt-in (decision migration 000056). Model calls happen for a tenant
only when a `core.adaptation_tenant_settings` row exists with
`model_calls_enabled=true`. No row, or `model_calls_enabled=false`, stops model
calls for that tenant:

- queued manual and setup requests fail with `model_calls_disabled` at claim;
- scheduled reviews skip the tenant, and the scheduler's discovery query
  excludes it;
- the worker checks the switch again before **every** model attempt, so
  turning it off during a run stops the run before the next call;
- `--collect-only` runs, which send nothing to a provider, still run.

## Configuration

| Key | Default | Meaning |
|---|---|---|
| `definition_contract_command` | none | Absolute argument list for ingestion's `definition-contract`. Required for setup runs. |
| `setup_sample_days` | 7 | Sample window length, 1–35 days. |
| `setup_sample_limit` | 5000 | Most recent rows sampled per object type, 1–20000. |

Build the command from `backend/ingestion-service`:

```sh
go build -o /opt/fraud/definition-contract ./cmd/definition-contract
```

The `adaptation-review` container image includes it at
`/usr/local/bin/definition-contract`.

## Limitations

- The definition contract checks each definition, its name against existing
  names, and each entity-scoped profile against existing non-disabled entity
  profiles and earlier proposals (same table, entity, time, value and
  partition field). A segment's peer-group profile is not compared, and
  per-table caps are not checked; ingestion enforces both when the definition
  is created.
- Readiness is a point-in-time view: a proposed profile is assumed buildable,
  but it still has to reach `ready` after creation before its dependants can
  be applied.
- The sample is the most recent ingestions, not a population. With zero
  records only the data model is known, and the model is told so.
- Validation does not measure detection quality.
- Dependency dropping relies on the references the decision contract reports.
  An item whose own expression never parsed has no references; it is dropped
  as invalid in its own right, which has the same effect.
- A set-level feature finding without a feature name (for example the
  aggregator limit) fails the feature-set header; if it is not corrected, the
  whole feature set is dropped.
- The model sees the instructions' caps; the token cost of hidden reasoning is
  outside the worker's control and only bounded by `max_tokens`.
