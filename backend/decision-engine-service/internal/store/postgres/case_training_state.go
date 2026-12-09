package postgres

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/domain/training"
)

// CaseTrainingStateRepository applies case-manager training-state events
// (TRAINING_STATE_CONTRACT.md) to core.case_training_states and the open_case
// rows of core.training_exclusions in one short transaction.
//
// Lock order, always: the decision's core.case_training_states row (taken by
// the conditional upsert), then that decision's active open_case exclusion
// row. Events for different decisions touch disjoint rows. The sequencer locks
// exclusion rows with SKIP LOCKED, and analysts cannot reverse open_case rows,
// so no other writer competes for them.
type CaseTrainingStateRepository struct{ DB *pgxpool.Pool }

// caseTrainingLockTimeout bounds waits for a competing delivery of the same
// decision; the handler maps the resulting lock_not_available error to 503.
const caseTrainingLockTimeout = "2s"

// insertCaseDecisionFacts records a case-linked decision's facts for rule
// performance (core.case_decision_facts, migration 000059): scenario, creation
// time and outcome, the rules that hit (rule_executions_decision_idx) and the
// anomaly_score aliases of its lineage. Rows are immutable; a later event for
// the same decision changes nothing here. The same projection backfills
// existing links in migration 000059.
const insertCaseDecisionFacts = `INSERT INTO core.case_decision_facts
  (tenant_id, decision_id, scenario_id, decision_created_at, decision_outcome, hit_rule_ids, anomaly_scores, recorded_at)
SELECT d.tenant_id, d.id, d.scenario_id, d.created_at, d.outcome,
  coalesce((SELECT array_agg(re.rule_id ORDER BY re.rule_id) FROM core.rule_executions re
            WHERE re.decision_id = d.id AND re.outcome = 'hit'), '{}'::uuid[]),
  (SELECT jsonb_object_agg(m->>'alias', m->'score') FROM jsonb_array_elements(
      CASE WHEN jsonb_typeof(d.anomaly_lineage->'models') = 'array' THEN d.anomaly_lineage->'models' ELSE '[]'::jsonb END) m
   WHERE coalesce(m->>'alias', '') <> ''),
  $3
FROM core.decisions d WHERE d.tenant_id = $1 AND d.id = $2
ON CONFLICT (tenant_id, decision_id) DO NOTHING`

// Apply records the event when its sequence is newer than the stored state and
// brings the open-case exclusion in line with event.Effect(). actor is the
// authenticated service subject, recorded on inserted and reversed rows. newID
// generates exclusion row ids.
func (r CaseTrainingStateRepository) Apply(ctx context.Context, event training.CaseTrainingEvent, actor string, newID func() string, now time.Time) (training.CaseTrainingResult, error) {
	var result training.CaseTrainingResult
	effect := event.Effect()
	tx, err := r.DB.Begin(ctx)
	if err != nil {
		return result, err
	}
	defer tx.Rollback(context.Background())
	if _, err = tx.Exec(ctx, `SET LOCAL lock_timeout = '`+caseTrainingLockTimeout+`'`); err != nil {
		return result, err
	}

	// Decision existence first, without a lock: the decision row is only read
	// for the trigger record of an inserted exclusion.
	var objectType, objectID string
	decisionFound := true
	err = tx.QueryRow(ctx, `SELECT object_type, object_id FROM core.decisions WHERE tenant_id = $1 AND id = $2`,
		event.TenantID, event.DecisionID).Scan(&objectType, &objectID)
	if errors.Is(err, pgx.ErrNoRows) {
		decisionFound = false
	} else if err != nil {
		return result, err
	}

	// Conditional upsert: the state row changes only for a strictly newer
	// sequence. A concurrent delivery of the same decision waits on the row
	// lock, then re-evaluates the WHERE against the committed row, so exactly
	// one of two duplicates applies.
	var applied bool
	err = tx.QueryRow(ctx, `INSERT INTO core.case_training_states
  (tenant_id, decision_id, last_sequence, last_event_id, case_id, event, case_status, outcome, occurred_at, exclusion_effect, decision_found, updated_at)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12)
ON CONFLICT (tenant_id, decision_id) DO UPDATE SET
  last_sequence = EXCLUDED.last_sequence, last_event_id = EXCLUDED.last_event_id, case_id = EXCLUDED.case_id,
  event = EXCLUDED.event, case_status = EXCLUDED.case_status, outcome = EXCLUDED.outcome, occurred_at = EXCLUDED.occurred_at,
  exclusion_effect = EXCLUDED.exclusion_effect, decision_found = EXCLUDED.decision_found, updated_at = EXCLUDED.updated_at
WHERE core.case_training_states.last_sequence < EXCLUDED.last_sequence
RETURNING true`,
		event.TenantID, event.DecisionID, event.Sequence, event.EventID, event.CaseID, event.Event, event.CaseStatus, event.Outcome,
		event.OccurredAt, string(effect), decisionFound, now).Scan(&applied)
	if errors.Is(err, pgx.ErrNoRows) {
		// Stale or duplicate: nothing to change.
		return result, tx.Commit(ctx)
	}
	if err != nil {
		return result, err
	}
	result = training.CaseTrainingResult{Applied: true, Effect: effect, DecisionFound: decisionFound, Change: training.CaseChangeUnchanged}

	if decisionFound {
		// Rule performance (migration 000059): the decision's immutable facts,
		// once per decision, under the state row lock taken above. The
		// current case comes from case_training_states at read time.
		if _, err = tx.Exec(ctx, insertCaseDecisionFacts, event.TenantID, event.DecisionID, now); err != nil {
			return result, err
		}
	}

	var activeID string
	err = tx.QueryRow(ctx, `SELECT id::text FROM core.training_exclusions
WHERE tenant_id = $1 AND decision_id = $2 AND source = 'open_case' AND reversed_at IS NULL
FOR UPDATE`, event.TenantID, event.DecisionID).Scan(&activeID)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return result, err
	}

	switch {
	case effect.Excludes() && activeID != "":
		// Already excluded (for example a transfer whose unlinked event arrived
		// after the linked one, or a confirmed-risk closure). The row that
		// started this activation stays; case_training_states holds the case.
		result.ExclusionID = activeID
	case effect.Excludes() && decisionFound:
		item := training.Exclusion{
			ID: newID(), TenantID: event.TenantID, Scope: training.ScopeRecord, ObjectType: objectType, ObjectID: objectID,
			Source: training.SourceOpenCase, SourceRef: training.OpenCaseSourceRef(event.DecisionID, event.Sequence),
			ReasonCode: training.ReasonCaseInvestigation, DecisionID: event.DecisionID, CaseID: event.CaseID, ActorID: actor, ExcludedAt: now,
		}
		if err = item.Validate(); err != nil {
			return result, fmt.Errorf("open-case exclusion for decision %s: %w", event.DecisionID, err)
		}
		// Plain insert: a conflict here would mean the state lock was bypassed,
		// which must fail loudly rather than skip the exclusion.
		if _, err = tx.Exec(ctx, `INSERT INTO core.training_exclusions
  (tenant_id, id, scope, object_type, object_id, source, source_ref, reason_code, decision_id, case_id, actor_id, excluded_at)
VALUES ($1, $2, 'record', $3, $4, 'open_case', $5, $6, $7, $8, $9, $10)`,
			item.TenantID, item.ID, item.ObjectType, item.ObjectID, item.SourceRef, item.ReasonCode, item.DecisionID, item.CaseID, item.ActorID, item.ExcludedAt); err != nil {
			return result, err
		}
		result.Change, result.ExclusionID = training.CaseChangeInserted, item.ID
	case effect.Excludes():
		// Unknown decision: the state is recorded (decision_found = false) and
		// the caller logs it. There is no trigger record to exclude.
	case activeID != "":
		// The guard trigger resets change_seq, so the reversal re-enters the feed.
		tag, err := tx.Exec(ctx, `UPDATE core.training_exclusions
SET reversed_at = $3, reversed_by = $4, reversal_note = $5, reversal_operation_id = $6
WHERE tenant_id = $1 AND id = $2 AND source = 'open_case' AND reversed_at IS NULL`,
			event.TenantID, activeID, now, actor, training.OpenCaseReversalNote(event), event.EventID)
		if err != nil {
			return result, err
		}
		if tag.RowsAffected() != 1 {
			return result, fmt.Errorf("open-case exclusion %s changed while locked", activeID)
		}
		result.Change, result.ExclusionID = training.CaseChangeReversed, activeID
	}
	return result, tx.Commit(ctx)
}
