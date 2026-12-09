# Training-state callback contract (case-manager → decision engine)

Status: sender implemented in case-manager (migration `000016_training_state_events`,
worker lane `case_training_state`). Receiver implemented in decision-engine
(`POST /internal/case-training-state`, migration `000038`; handler
`internal/httpapi/handlers/case_training_state.go`, service
`internal/service/case_training_state_service.go`; see
[The decision-engine receiver](#the-decision-engine-receiver) and the
decision-engine `README.md`, "Training exclusions"). Delivery stays disabled
until `CASE_TRAINING_STATE_DECISION_ENGINE_URL` is set. Schema version: **1**.

## Purpose

The decision engine keeps training exclusions: records left out of statistical
baselines and ML training (decision-engine `README.md`, "Training exclusions";
`STATISTICAL_INTELLIGENCE_PLAN.md` §3.6). One required source: a decision linked
to a case under investigation is excluded; when the case closes as a false
positive the exclusion is reversed; when it closes confirming fraud it stays.
This callback tells the decision engine, per decision, which case it is linked
to and how that case currently stands.

## Request

```
POST {TRAINING_STATE_DECISION_ENGINE_URL}/internal/case-training-state
Authorization: Bearer <signed service JWT>
Content-Type: application/json
Idempotency-Key: <event_id>
```

One request carries exactly one event for one (case, decision) pair.

### Body

```json
{
  "schema_version": 1,
  "event_id": "8f0c6a8e-5d0f-4a51-9a51-2f1f6a0b7e3d",
  "tenant_id": "0b6e1c6e-8a0e-4f43-9d55-2d7c0a4f0d11",
  "case_id": "6a3b1f0e-2c4d-4e5f-8a9b-0c1d2e3f4a5b",
  "decision_id": "d7e8f9a0-b1c2-4d3e-8f4a-5b6c7d8e9f00",
  "sequence": 18342,
  "event": "closed",
  "case_status": "closed",
  "outcome": "false_positive",
  "occurred_at": "2026-12-03T09:00:00.123456Z"
}
```

| Field | Type | Rules |
| --- | --- | --- |
| `schema_version` | integer | `1`. Additive fields may be introduced without a version change; ignore unknown fields. |
| `event_id` | UUID | Unique per event. Equals the `Idempotency-Key` header. Stable across retries and operator replays. |
| `tenant_id` | UUID | Equals the token's `tenant_id` (enforced by the body-tenant policy below). |
| `case_id` | UUID | The case the event concerns. For `unlinked`, the case the decision left. |
| `decision_id` | UUID | `core.decisions.id` in the same tenant. |
| `sequence` | integer (int64) | Ordering key, see [Ordering](#ordering). Positive, strictly increasing per decision, **not contiguous** (gaps are normal). Values stay far below 2^53 in practice but parse as int64. |
| `event` | string | `linked`, `unlinked`, `closed` or `reopened`. |
| `case_status` | string or null | `open` (case status `pending` or `investigating`), `closed`, or `null` for `unlinked`. |
| `outcome` | string or null | Non-null exactly when `case_status` is `closed`; see [Outcome values](#outcome-values). |
| `occurred_at` | RFC 3339 timestamp (UTC) | Database transaction time of the change. Informational only: **never order by it**. |

Allowed combinations (enforced by a database check constraint on the sender):

| `event` | `case_status` | `outcome` | Emitted when |
| --- | --- | --- | --- |
| `linked` | `open` | `null` | A decision is linked to an open case: workflow intake (`create_case`, `add_to_case`, `add_to_case_if_possible`), manual case creation with decisions, manual linking (`POST .../cases/:id/decisions`, explorer attach, decision-screening intake), or the destination side of a transfer. Also the backfill snapshot for a link on an open case. |
| `linked` | `closed` | non-null | A link is written to an already closed case. The API rejects this; it can only occur through direct database writes. |
| `unlinked` | `null` | `null` | The source side of a decision transfer (`POST .../decision-transfers`), or a link row deleted outside the API. |
| `closed` | `closed` | non-null | The case closes (close action, bulk close), or a closed case's outcome changes. One event per linked decision. Also the backfill snapshot for a link on a closed case. |
| `reopened` | `open` | `null` | A closed case is reopened (status PATCH, bulk reopen). One event per linked decision. |

`pending` ↔ `investigating` transitions, assignment, snooze, rename, comments,
tags and files emit nothing: the case stays open. The closing comment (findings
text) is never sent.

### Semantics: every event is a full snapshot

Each event states the complete current case state of its decision. The receiver
does not need to replay history; it applies the newest event per decision:

| Latest event for the decision | Meaning for the case-investigation exclusion source |
| --- | --- |
| `unlinked` | Not linked to any case → no exclusion from this source. |
| `case_status = open` | Under investigation → exclude. |
| `case_status = closed` | Resolved → map `outcome` (below). |

A decision belongs to at most one case at a time (unique `(tenant_id,
decision_id)` membership in case-manager). A transfer emits `unlinked` (old case)
then `linked` (new case) in one transaction with increasing sequences.

## Outcome values

`case_manager.cases.outcome` (`internal/domain/case/model.go`, constraint
`cases_outcome_check`) has exactly four values:

| Value | Meaning | Sent? | Recommended training mapping |
| --- | --- | --- | --- |
| `false_positive` | Investigated; the alert was wrong / activity legitimate. | Yes | **Reverse** the exclusion (the decision returns to baselines/training). |
| `confirmed_risk` | Investigated; fraud/risk confirmed. | Yes | **Keep** the exclusion. |
| `valuable_alert` | Investigated; the alert was worthwhile but risk was not confirmed. | Yes | **Keep** (recommended, conservative: investigators did not clear the activity as normal). This is a product decision for the decision-engine owner. |
| `unset` | No outcome. | Only if a case was closed outside the API (the close command requires a non-`unset` outcome). | **Keep** (fail safe). |

There is no other findings enum: closing findings are free text and are not
part of this contract. The receiver must treat any outcome value it does not
recognize as **keep** and must still return 2xx, so a future outcome added to
case-manager cannot make delivery fail.

## Authentication and authorization

- Bearer token minted per request by `platformauth.AuthorizeServiceRequest`
  (RS256, `typ: at+jwt`, `kid` of the worker key, short service TTL).
- `iss = urn:fraud:service:case-manager-worker`, `sub = case-manager-worker`,
  principal type `service`, `aud = urn:fraud:decision-engine-service`,
  `tenant_id = body.tenant_id`, `capabilities = ["training-exclusions:case-events"]`.
  There is no human originator (the originator is the service itself).
- The capability is service-only and is granted in `platform-auth/services.json`
  to `case-manager-service` and `case-manager-worker`. Only the worker sends.
  The decision engine's trusted keyring must contain the `case-manager-worker`
  public key with that capability and audience (generated from `services.json`).
- Receiver route policy (same as other body-tenant callbacks, e.g.
  case-manager's `/v1/screening-events/*` and `/internal/v1/workflow-actions`).
  The decision engine declares it in `registerCaseTrainingStateRoute`
  (`internal/httpapi/router.go`):

  ```go
  internal.POST("/case-training-state", platformauth.Policy{
      Capability:    "training-exclusions:case-events",
      PrincipalType: platformauth.PrincipalService,
      BodyTenant:    true, // 403 unless body tenant_id == token tenant_id
  }, handler.Receive)
  ```

  The service re-checks the principal (service type, token tenant equals body
  `tenant_id`, capability present) before applying. This is tested on the
  sender side against that exact policy with the real platform-auth verifier,
  including rejection of a token for another tenant and a token without the
  capability, and on the receiver side by its own HTTP integration tests.

## Ordering

`sequence` comes from one database sequence, `case_manager.training_state_event_seq`
(`CACHE 1`), drawn inside the trigger that writes the event, in the same
transaction as the case/link change and its audit event. Every transaction that
emits an event for a decision holds a row lock on that decision's current case
while drawing the value:

- lifecycle changes hold the case row lock taken by the `UPDATE`;
- link inserts, deletes and transfers take `FOR SHARE` on the affected case
  row(s) in id order (the API already holds `FOR UPDATE`).

Consecutive events for one decision always touch a common case (the decision
belongs to one case at a time), so their transactions are serialized and the
later one draws a larger value. Hence: **for one decision, a larger sequence is
always a newer state**, including across transfers between cases. Within one
transaction (a transfer) the `unlinked` event precedes the `linked` event.
Different decisions are unordered relative to each other.

Delivery preserves this order per decision: an event is not sent while any
earlier event for the same `(tenant_id, decision_id)` is undelivered (pending,
in flight, retrying, or terminally failed). The receiver must nevertheless
enforce staleness itself, because an expired lease or an operator replay can
deliver an older event again:

> Store `last_sequence` per `(tenant_id, decision_id)`. Apply an event only if
> `sequence > last_sequence`, atomically (for example
> `INSERT ... ON CONFLICT (tenant_id, decision_id) DO UPDATE ... WHERE stored.last_sequence < EXCLUDED.last_sequence`).
> Otherwise ignore it and return 2xx.

## Idempotency

Delivery is at-least-once. Replays (retries, lease takeover, operator replay)
reuse the same `event_id` and `sequence`. With the staleness rule above, a
duplicate has `sequence <= last_sequence` and is ignored; the receiver returns
2xx. Recording `event_id` is optional; it must not be required for correctness.

## Responses, retry and failure

| Receiver response | Sender behavior |
| --- | --- |
| 2xx | Delivered. Use 2xx for applied, duplicate and stale events alike. |
| transport error, 429, 502, 503, 504 | Receiver unavailable: this event's attempt is counted and backed off; the rest of the claimed batch is released without consuming attempts; the run stops until the next poll. |
| any other status (400, 401, 403, 404, 409, 422, 500, ...) | Retried with backoff. |

- Backoff after failed attempt *n*: `2^n` seconds for n ≤ 11 (2 s … 2048 s), then 1 h.
  Attempt 12 is the last: about 68 minutes of retries in total.
- After the 12th failed attempt the event becomes `failed` (terminal). It
  remains visible and **blocks later events for the same decision** until an
  operator replays it. Other decisions are unaffected.
- The sender follows no redirects, reads at most 4 KiB of the response and
  never logs payloads, URLs, tokens or response bodies.
- Do not return 4xx for valid-but-unknown decisions; case-manager has already
  validated tenant ownership of the decision. 4xx should be reserved for
  malformed requests or authorization failures (which indicate a deployment
  defect and will exhaust retries).

## Sender operations

| Setting (case-manager-worker) | Default | Meaning |
| --- | --- | --- |
| `TRAINING_STATE_DECISION_ENGINE_URL` | empty | Decision-engine base URL. Empty disables delivery: events remain `pending` and the worker logs `training_state.disabled` at startup. Compose maps `CASE_TRAINING_STATE_DECISION_ENGINE_URL`; set it to the decision-engine base URL (for example `http://decision-engine-service:8082`) once decision-engine migration `000038` is applied and its keyring trusts the `case-manager-worker` key (see the receiver's enablement steps below). |
| `TRAINING_STATE_BATCH_SIZE` | 20 | Events claimed per lease (1–100). |
| `HTTP_CLIENT_TIMEOUT` | 10s | Per-request timeout. |
| `WORKER_BATCH_LIMIT` | 100 | Maximum events attempted per run. |
| `WORKER_POLL_INTERVAL` | 15s | Run interval (River periodic job, queue `case_training_state`, one worker per process). |

Claims commit before any network call (lease = batch × timeout + 30 s); results
are settled by lease-token-fenced single-row updates, so no database lock is
held across HTTP. A worker that stops mid-run releases its claimed events; a
crashed worker's events become claimable when the lease expires.

Operator tool (read-only unless replaying/backfilling; tenant-scoped):

```
/app/outbox -lane training-state -tenant <uuid> -status failed|pending|delivering|delivered
/app/outbox -lane training-state -tenant <uuid> -replay <event-uuid>
/app/outbox -lane training-state -tenant <uuid> -replay-failed 1000
/app/outbox -lane training-state -tenant <uuid> -backfill [-backfill-batch 100]
```

`-backfill` emits one snapshot event (`linked`/open or `closed`/outcome) for each
existing link whose decision has never produced an event, i.e. links that
predate migration 000016. Run it once per tenant after the migration; it is safe
to rerun and processes cases in short keyset-paged transactions.

## The decision-engine receiver

Implemented in decision-engine-service. What it does with each request:

1. **Route and authorization.** `POST /internal/case-training-state` with the
   policy above. The decision engine's trusted keyring must hold the
   `case-manager-worker` key for audience `urn:fraud:decision-engine-service`
   with `training-exclusions:case-events` (generated from
   `backend/platform-auth/services.json`). `401`/`403` indicate a deployment
   defect.
2. **Decoding.** Body at most 8 KiB, exactly one JSON object; unknown fields
   are ignored. Malformed bodies, invalid field combinations (the allowed
   combinations table above) and an `Idempotency-Key` header that is present
   but differs from `event_id` are `400`. The header is optional for the
   receiver. A `schema_version` other than `1` is `422
   unsupported_schema_version`: neither applied nor recorded, so the sender
   retries and then parks the event as `failed` until an operator replays it
   after the receiver is upgraded.
3. **Ordering.** `core.case_training_states` keeps `last_sequence` per
   `(tenant_id, decision_id)`. The event applies only when its `sequence` is
   larger, through a conditional upsert in the same transaction as the
   exclusion change (lock timeout 2 s, request timeout 5 s). Stale and
   duplicate events change nothing and return `200`; concurrent duplicates
   serialize on the state row, so exactly one applies.
4. **Effect of the newest event** (`training.CaseTrainingEvent.Effect`):
   `case_status` null (`unlinked`) → no active exclusion from this source;
   `open` → an active `open_case` training exclusion on the decision's trigger
   record; `closed` with `false_positive` → the active exclusion is reversed;
   `confirmed_risk`, `valuable_alert`, `unset` and any unrecognised outcome →
   kept (`training.CaseReversingOutcomes` holds the reversing set;
   `valuable_alert` = keep is a product default awaiting confirmation). Each
   activation inserts a new exclusion row and a reversal is final for that
   row, so link → close as false positive → reopen leaves one reversed and one
   active row; at most one active `open_case` row exists per decision.
5. **Unknown decision.** An event for a decision that does not exist in the
   tenant is still recorded (`decision_found = false`) and answered `200`
   with `status: "decision_not_found"`, so the sender does not retry
   something that can never succeed.
6. **Responses.** `200` with body
   `{status, applied, effect?, change?, decision_found?, exclusion_id?}`:
   `status` is `applied`, `stale` or `decision_not_found`; `effect` is `none`,
   `active` or `reversed`; `change` is `inserted`, `reversed` or `unchanged`.
   The sender treats every 2xx as delivered and does not read the body.
   `503 case_training_state_unavailable` when the event cannot be applied now
   (database unavailable, lock or statement timeout, serialization failure),
   so the sender backs off without consuming its batch's attempts; `500` only
   for unexpected failures.

Enablement (decision-engine `README.md`, "Training exclusions", operator
steps): apply decision-engine migration `000038`, deploy the regenerated
service keyring, set `CASE_TRAINING_STATE_DECISION_ENGINE_URL`, then run the
case-manager backfill once per tenant
(`/app/outbox -lane training-state -tenant <uuid> -backfill`).

## Other uses of the outcome by the decision engine

The decision engine also reads the newest state per decision
(`core.case_training_states`) for rule performance: per rule, how the cases
of the decisions it hit were resolved (decision-engine `README.md`, "Rule
performance"; migration `000059_rule_performance`). This adds no field and no
event: the `outcome` values above (`confirmed_risk`, `false_positive`,
`valuable_alert`, `unset`) are the investigator labels it counts, and a new
outcome value appears there as "closed without outcome" until the decision
engine maps it. Changing the outcome vocabulary therefore needs coordination
with the decision engine (rule performance, training exclusions and the AI
reviewer evidence).
