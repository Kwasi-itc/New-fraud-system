package postgres

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/domain/anomaly"
	"github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/ports"
)

// Phase 5 storage (migration 000040): training requests with leases,
// settings, candidate evaluations, shadow scores, approvals and the
// approximate backfill. Every statement is tenant-qualified (except the
// cross-tenant work queues, which read only small partial indexes) and
// schema-qualified.

const nilUUID = "00000000-0000-0000-0000-000000000000"

func trainingRequestColumns(prefix string) string {
	p := prefix
	return strings.Join([]string{
		p + "tenant_id::text", p + "id::text", p + "feature_set_version_id::text", "coalesce(" + p + "alias_id::text,'')", p + "status",
		p + "window_start", p + "window_end", p + "requested_at", p + "requested_by", p + "parameters", p + "first_model", p + "approximate",
		p + "attempts", p + "max_attempts", p + "claimed_at", "coalesce(" + p + "claimed_by,'')", "coalesce(" + p + "claim_token::text,'')",
		p + "claim_expires_at", p + "heartbeat_at", p + "finished_at", "coalesce(" + p + "result_model_id::text,'')",
		"coalesce(" + p + "outcome_code,'')", "coalesce(" + p + "outcome_detail,'')", p + "rows_used", p + "rows_excluded",
	}, ", ")
}

func scanTrainingRequest(row pgx.Row, extra ...any) (anomaly.TrainingRequest, error) {
	var r anomaly.TrainingRequest
	var params []byte
	dest := []any{&r.TenantID, &r.ID, &r.FeatureSetVersionID, &r.AliasID, &r.Status, &r.WindowStart, &r.WindowEnd, &r.RequestedAt,
		&r.RequestedBy, &params, &r.FirstModel, &r.Approximate, &r.Attempts, &r.MaxAttempts, &r.ClaimedAt, &r.ClaimedBy, &r.ClaimToken,
		&r.ClaimExpiresAt, &r.HeartbeatAt, &r.FinishedAt, &r.ResultModelID, &r.OutcomeCode, &r.OutcomeDetail, &r.RowsUsed, &r.RowsExcluded}
	err := row.Scan(append(dest, extra...)...)
	r.Parameters = params
	return r, err
}

// trainingRequestViewFrom is the people's read of training requests: the
// request plus its result model's status and shadow skip reason (one
// primary-key probe of core.anomaly_models per request; the artifact bytes
// are not read), from which the API derives shadow_state.
const trainingRequestViewFrom = `core.anomaly_training_requests r
	LEFT JOIN core.anomaly_models m ON m.tenant_id = r.tenant_id AND m.id = r.result_model_id`

func trainingRequestViewColumns() string {
	return trainingRequestColumns("r.") + `, coalesce(m.status,''), coalesce(m.shadow_skip_reason,'')`
}

func scanTrainingRequestView(row pgx.Row) (anomaly.TrainingRequest, error) {
	var r anomaly.TrainingRequest
	var params []byte
	var modelStatus, skipReason string
	err := row.Scan(&r.TenantID, &r.ID, &r.FeatureSetVersionID, &r.AliasID, &r.Status, &r.WindowStart, &r.WindowEnd, &r.RequestedAt,
		&r.RequestedBy, &params, &r.FirstModel, &r.Approximate, &r.Attempts, &r.MaxAttempts, &r.ClaimedAt, &r.ClaimedBy, &r.ClaimToken,
		&r.ClaimExpiresAt, &r.HeartbeatAt, &r.FinishedAt, &r.ResultModelID, &r.OutcomeCode, &r.OutcomeDetail, &r.RowsUsed, &r.RowsExcluded,
		&modelStatus, &skipReason)
	r.Parameters = params
	if err == nil && r.ResultModelID != "" {
		// A result model is always accepted (complete requires it).
		r.ResultShadowState, r.ResultShadowReason = anomaly.ModelRecord{Status: modelStatus, ShadowSkipReason: skipReason,
			ParityResult: []byte(`{"passed":true}`)}.ShadowState()
	}
	return r, err
}

// anomalyApprovalViewColumns is the people's read of approvals: the
// approval plus the names the reviewer inbox shows (alias, object type,
// the candidate's feature set and version), joined by primary keys that the
// approval's foreign keys guarantee.
const anomalyApprovalViewColumns = `a.tenant_id::text, a.id::text, a.alias_id::text, a.model_id::text, coalesce(a.previous_model_id::text,''),
  a.reason, a.status, a.comparison, a.requested_at, a.requested_by, a.decided_at, coalesce(a.decided_by,''), coalesce(a.decision_note,''),
  coalesce(a.decision_reason,''), al.name, al.object_type, m.feature_set_version_id::text, v.feature_set_id::text, fs.name, v.version`

const anomalyApprovalViewFrom = `core.anomaly_promotion_approvals a
	JOIN core.anomaly_aliases al ON al.tenant_id = a.tenant_id AND al.id = a.alias_id
	JOIN core.anomaly_models m ON m.tenant_id = a.tenant_id AND m.id = a.model_id
	JOIN core.anomaly_feature_set_versions v ON v.tenant_id = m.tenant_id AND v.id = m.feature_set_version_id
	JOIN core.anomaly_feature_sets fs ON fs.tenant_id = v.tenant_id AND fs.id = v.feature_set_id`

func scanAnomalyApprovalView(row pgx.Row) (anomaly.Approval, error) {
	var a anomaly.Approval
	var comparison []byte
	err := row.Scan(&a.TenantID, &a.ID, &a.AliasID, &a.ModelID, &a.PreviousModelID, &a.Reason, &a.Status, &comparison,
		&a.RequestedAt, &a.RequestedBy, &a.DecidedAt, &a.DecidedBy, &a.DecisionNote, &a.DecisionReason,
		&a.AliasName, &a.ObjectType, &a.FeatureSetVersionID, &a.FeatureSetID, &a.FeatureSetName, &a.FeatureSetVersion)
	a.Comparison = comparison
	return a, err
}

const anomalyEvaluationColumns = `tenant_id::text, model_id::text, alias_id::text, feature_set_version_id::text, status, shadow_started_at,
  evaluated_at, coalesce(outcome_reason,''), coalesce(approval_id::text,''), coalesce(compared_model_id::text,''), sample_size,
  comparison, disagreements, updated_at`

func scanEvaluation(row pgx.Row) (anomaly.CandidateEvaluation, error) {
	var e anomaly.CandidateEvaluation
	var comparison, disagreements []byte
	err := row.Scan(&e.TenantID, &e.ModelID, &e.AliasID, &e.FeatureSetVersionID, &e.Status, &e.ShadowStartedAt, &e.EvaluatedAt,
		&e.OutcomeReason, &e.ApprovalID, &e.ComparedModelID, &e.SampleSize, &comparison, &disagreements, &e.UpdatedAt)
	e.Comparison = comparison
	e.Disagreements = disagreements
	return e, err
}

const anomalySettingsColumns = `tenant_id::text, id::text, coalesce(feature_set_id::text,''), settings, revision, updated_at, updated_by`

func scanSettings(row pgx.Row) (anomaly.SettingsRecord, error) {
	var s anomaly.SettingsRecord
	var settings []byte
	err := row.Scan(&s.TenantID, &s.ID, &s.FeatureSetID, &settings, &s.Revision, &s.UpdatedAt, &s.UpdatedBy)
	s.Settings = settings
	return s, err
}

const anomalyBackfillColumns = `tenant_id::text, id::text, feature_set_version_id::text, status, window_start, window_end, cursor_created_at,
  coalesce(cursor_decision_id::text,''), decisions_scanned, rows_written, rows_skipped, requested_at, requested_by, started_at, finished_at,
  coalesce(error,''), updated_at`

func scanBackfill(row pgx.Row) (anomaly.Backfill, error) {
	var b anomaly.Backfill
	var skipped []byte
	err := row.Scan(&b.TenantID, &b.ID, &b.FeatureSetVersionID, &b.Status, &b.WindowStart, &b.WindowEnd, &b.CursorCreatedAt,
		&b.CursorDecisionID, &b.DecisionsScanned, &b.RowsWritten, &skipped, &b.RequestedAt, &b.RequestedBy, &b.StartedAt, &b.FinishedAt,
		&b.Error, &b.UpdatedAt)
	if err == nil {
		b.RowsSkipped = map[string]int64{}
		if len(skipped) > 0 {
			if jerr := json.Unmarshal(skipped, &b.RowsSkipped); jerr != nil {
				return b, fmt.Errorf("decode rows_skipped of backfill %s: %w", b.ID, jerr)
			}
		}
	}
	return b, err
}

func settingsScope(featureSetID string) string {
	if featureSetID == "" {
		return nilUUID
	}
	return featureSetID
}

// Statements whose plans are pinned in documentation/anomaly-query-plans.txt
// (TestIntegrationAnomalyQueryPlans, Phase 5 section).
var (
	// Lease times come from the database clock (statement_timestamp(): one
	// value for the whole statement). The statement skips locked rows, so it
	// never waits between reading the clock and locking.
	anomalyClaimSQL = `WITH next AS (
		SELECT tenant_id, id FROM core.anomaly_training_requests
		WHERE tenant_id = $1 AND status = 'pending'
		ORDER BY requested_at, id LIMIT 1 FOR UPDATE SKIP LOCKED)
	UPDATE core.anomaly_training_requests r
	SET status = 'claimed', claimed_at = statement_timestamp(), claimed_by = $2, claim_token = $3,
	    claim_expires_at = statement_timestamp() + make_interval(secs => coalesce(nullif($4::int, 0), (r.parameters ->> 'lease_seconds')::int, 900)),
	    heartbeat_at = statement_timestamp(),
	    attempts = r.attempts + 1
	FROM next WHERE r.tenant_id = next.tenant_id AND r.id = next.id
	RETURNING ` + trainingRequestColumns("r.")
	// Reclaim clears the lease token in both outcomes: the expired holder's
	// heartbeat, submit and complete then answer lease_lost (a request the
	// engine failed was not finished by its trainer, so no complete replays).
	anomalyReclaimSQL = `WITH expired AS (
		SELECT tenant_id, id FROM core.anomaly_training_requests
		WHERE status = 'claimed' AND claim_expires_at < statement_timestamp() AND ($1 = '' OR tenant_id = nullif($1, '')::uuid)
		ORDER BY claim_expires_at LIMIT $2 FOR UPDATE SKIP LOCKED)
	UPDATE core.anomaly_training_requests r
	SET status = CASE WHEN r.attempts >= r.max_attempts THEN 'failed' ELSE 'pending' END,
	    claimed_at = CASE WHEN r.attempts >= r.max_attempts THEN r.claimed_at END,
	    claimed_by = CASE WHEN r.attempts >= r.max_attempts THEN r.claimed_by END,
	    claim_expires_at = CASE WHEN r.attempts >= r.max_attempts THEN r.claim_expires_at END,
	    claim_token = NULL,
	    finished_at = CASE WHEN r.attempts >= r.max_attempts THEN statement_timestamp() END,
	    outcome_code = CASE WHEN r.attempts >= r.max_attempts THEN 'lease_expired' END,
	    outcome_detail = CASE WHEN r.attempts >= r.max_attempts
	      THEN 'the trainer lease expired on each of ' || r.attempts || ' attempts' END
	FROM expired WHERE r.tenant_id = expired.tenant_id AND r.id = expired.id
	RETURNING ` + trainingRequestColumns("r.")
	// ORDER BY clauses name table columns through an alias: the select
	// lists expose ids as text, and an unqualified name would sort by that
	// output column (no index order).
	anomalyLatestRequestSQL = `SELECT ` + trainingRequestColumns("") + ` FROM core.anomaly_training_requests r
		WHERE tenant_id = $1 AND feature_set_version_id = $2 ORDER BY r.requested_at DESC, r.id DESC LIMIT 1`
	// Bounded counts walk the primary key in order (ordered Append over the
	// partitions), so they stop after limit rows whatever the tenant's share
	// of a partition.
	anomalyCountLoggedSQL = `SELECT count(*) FROM (SELECT 1 FROM core.anomaly_feature_log
		WHERE tenant_id = $1 AND feature_set_version_id = $2 AND evaluated_at >= $3 AND evaluated_at < $4
		ORDER BY evaluated_at LIMIT $5) x`
	anomalyScheduleAliasesSQL = `SELECT ` + anomalyAliasColumns + ` FROM core.anomaly_aliases a
		WHERE a.feature_set_id IS NOT NULL AND (a.tenant_id, a.feature_set_id) > ($1::uuid, $2::uuid)
		ORDER BY a.tenant_id, a.feature_set_id LIMIT $3`
	anomalyShadowingQueueSQL = `SELECT ` + anomalyEvaluationColumns + ` FROM core.anomaly_candidate_evaluations e
		WHERE e.status = 'shadowing' ORDER BY e.shadow_started_at, e.tenant_id, e.model_id LIMIT $1`
	anomalyHasShadowingSQL = `SELECT EXISTS (SELECT 1 FROM core.anomaly_candidate_evaluations
		WHERE tenant_id = $1 AND alias_id = $2 AND status = 'shadowing')`
	anomalyCountShadowSQL = `SELECT count(*) FROM (SELECT 1 FROM core.anomaly_shadow_scores
		WHERE tenant_id = $1 AND model_id = $2 AND evaluated_at >= $3 ORDER BY evaluated_at LIMIT $4) x`
	// The newest shadow rows of the candidate, each joined to its logged
	// vector through the trainer view for the training-exclusion status
	// (one feature-log primary-key probe per row; partition pruning by
	// evaluated_at). A row without its logged vector reports log_missing.
	anomalyGateSampleSQL = `SELECT s.decision_id::text, s.evaluated_at, s.object_id, s.score, s.active_score,
		coalesce(s.active_model_id::text, ''), coalesce(l.excluded, false), l.decision_id IS NULL
	FROM (SELECT * FROM core.anomaly_shadow_scores
	      WHERE tenant_id = $1 AND model_id = $2 AND evaluated_at >= $3 AND evaluated_at < $4
	      ORDER BY evaluated_at DESC, decision_id DESC LIMIT $5) s
	LEFT JOIN core.anomaly_feature_log_v1 l
	  ON l.tenant_id = s.tenant_id AND l.feature_set_version_id = s.feature_set_version_id
	 AND l.evaluated_at = s.evaluated_at AND l.decision_id = s.decision_id
	 AND l.evaluated_at >= $3 AND l.evaluated_at < $4`
	// Live rules of the tenant's live scenarios on the object type whose
	// formula mentions the alias (a text prefilter; the formula is parsed in
	// Go). Bounded by the limit.
	anomalyLiveRulesSQL = `SELECT r.id::text, r.name, s.id::text, r.formula
	FROM core.scenarios s
	JOIN core.rules r ON r.iteration_id = s.live_iteration_id AND r.tenant_id = s.tenant_id
	WHERE s.tenant_id = $1 AND s.trigger_object_type = $2 AND s.live_iteration_id IS NOT NULL
	  AND strpos(r.formula::text, $3) > 0
	ORDER BY r.id LIMIT $4`
	anomalyBackfillDecisionsSQL = `SELECT id::text, created_at, object_type, object_id, coalesce(request_body ->> 'model_revision', ''),
		request_body -> 'fields'
	FROM core.decisions d
	WHERE d.tenant_id = $1 AND (d.created_at, d.id) > ($2, $3::uuid) AND d.created_at < $4
	ORDER BY d.created_at, d.id LIMIT $5`
	anomalyNextBackfillSQL = `SELECT ` + anomalyBackfillColumns + ` FROM core.anomaly_feature_backfills b
		WHERE b.status IN ('pending', 'running') ORDER BY b.requested_at, b.tenant_id, b.id LIMIT 1`
	anomalyOpenApprovalsSQL = `SELECT ` + anomalyApprovalViewColumns + ` FROM ` + anomalyApprovalViewFrom + `
		WHERE a.tenant_id = $1 AND a.status = 'requested' ORDER BY a.requested_at, a.id LIMIT $2`
	anomalyListEvaluationsSQL = `SELECT ` + anomalyEvaluationColumns + ` FROM core.anomaly_candidate_evaluations e
		WHERE e.tenant_id = $1 AND e.alias_id = $2 AND (e.shadow_started_at, e.model_id) < ($3, $4::uuid)
		ORDER BY e.shadow_started_at DESC, e.model_id DESC LIMIT $5`
	anomalyCountOpenApprovalsSQL = `SELECT count(*) FROM core.anomaly_promotion_approvals WHERE status = 'requested'`
	anomalyListAliasApprovalsSQL = `SELECT ` + anomalyApprovalViewColumns + ` FROM ` + anomalyApprovalViewFrom + `
		WHERE a.tenant_id = $1 AND a.alias_id = $2 AND (a.requested_at, a.id) < ($3, $4::uuid)
		ORDER BY a.requested_at DESC, a.id DESC LIMIT $5`
	anomalyListBackfillsSQL = `SELECT ` + anomalyBackfillColumns + ` FROM core.anomaly_feature_backfills b
		WHERE b.tenant_id = $1 AND b.feature_set_version_id = $2 AND (b.requested_at, b.id) < ($3, $4::uuid)
		ORDER BY b.requested_at DESC, b.id DESC LIMIT $5`
	// Served by anomaly_training_settings_scope_key (expression index).
	anomalyGetSettingsSQL = `SELECT ` + anomalySettingsColumns + ` FROM core.anomaly_training_settings
		WHERE tenant_id = $1 AND coalesce(feature_set_id, '` + nilUUID + `'::uuid) = $2::uuid`
	anomalyListRequestsSQL = `SELECT ` + trainingRequestViewColumns() + ` FROM ` + trainingRequestViewFrom + `
		WHERE r.tenant_id = $1 AND r.feature_set_version_id = $2 AND (r.requested_at, r.id) < ($3, $4::uuid)
		ORDER BY r.requested_at DESC, r.id DESC LIMIT $5`
)

// AnomalyPromotionSQLForTests exposes the Phase 5 statements to the
// query-plan test.
var AnomalyPromotionSQLForTests = map[string]string{
	"claim": anomalyClaimSQL, "reclaim": anomalyReclaimSQL, "lock request": anomalyLockRequestSQL, "latest request": anomalyLatestRequestSQL,
	"count logged": anomalyCountLoggedSQL, "schedule aliases": anomalyScheduleAliasesSQL, "shadowing queue": anomalyShadowingQueueSQL,
	"has shadowing": anomalyHasShadowingSQL, "count shadow": anomalyCountShadowSQL, "gate sample": anomalyGateSampleSQL,
	"live rules": anomalyLiveRulesSQL, "backfill decisions": anomalyBackfillDecisionsSQL, "next backfill": anomalyNextBackfillSQL,
	"open approvals": anomalyOpenApprovalsSQL, "list evaluations": anomalyListEvaluationsSQL, "list requests": anomalyListRequestsSQL,
	"shadow insert": anomalyShadowInsertSQL(1), "get settings": anomalyGetSettingsSQL,
	"list alias approvals": anomalyListAliasApprovalsSQL, "list backfills": anomalyListBackfillsSQL,
	"count open approvals": anomalyCountOpenApprovalsSQL, "feature-set settings page": anomalyFeatureSetSettingsPageSQL,
}

// anomalyFeatureSetSettingsPageSQL pages the tenant's feature-set overrides
// in scope-key order (the anomaly_training_settings_scope_key expression
// index); the tenant row's key is the nil UUID, so "> nil" skips it.
const anomalyFeatureSetSettingsPageSQL = `SELECT s.feature_set_id::text, fs.name, s.settings
	FROM core.anomaly_training_settings s
	JOIN core.anomaly_feature_sets fs ON fs.tenant_id = s.tenant_id AND fs.id = s.feature_set_id
	WHERE s.tenant_id = $1 AND coalesce(s.feature_set_id, '` + nilUUID + `'::uuid) > $2::uuid
	ORDER BY coalesce(s.feature_set_id, '` + nilUUID + `'::uuid) LIMIT $3`

// MaxOpenApprovalsListed bounds the reviewer inbox (one open approval per
// alias, at most MaxAnomalyAliasesPerTenant aliases).
const MaxOpenApprovalsListed = MaxAnomalyAliasesPerTenant

// --- pool reads (API and worker) ---------------------------------------------

func (r AnomalyRegistry) GetAliasByID(ctx context.Context, tenantID, id string) (anomaly.Alias, error) {
	a, err := scanAnomalyAlias(r.db.QueryRow(ctx, `SELECT `+anomalyAliasColumns+` FROM core.anomaly_aliases WHERE tenant_id = $1 AND id = $2`, tenantID, id))
	if errors.Is(err, pgx.ErrNoRows) {
		return a, anomaly.NotFound("alias not found")
	}
	return a, err
}

func (r AnomalyRegistry) GetAliasByFeatureSet(ctx context.Context, tenantID, featureSetID string) (anomaly.Alias, bool, error) {
	a, err := scanAnomalyAlias(r.db.QueryRow(ctx, `SELECT `+anomalyAliasColumns+` FROM core.anomaly_aliases
		WHERE tenant_id = $1 AND feature_set_id = $2`, tenantID, featureSetID))
	if errors.Is(err, pgx.ErrNoRows) {
		return a, false, nil
	}
	return a, err == nil, err
}

func (r AnomalyRegistry) GetSettings(ctx context.Context, tenantID, featureSetID string) (anomaly.SettingsRecord, bool, error) {
	s, err := scanSettings(r.db.QueryRow(ctx, anomalyGetSettingsSQL, tenantID, settingsScope(featureSetID)))
	if errors.Is(err, pgx.ErrNoRows) {
		return s, false, nil
	}
	return s, err == nil, err
}

func (r AnomalyRegistry) GetTrainingRequest(ctx context.Context, tenantID, id string) (anomaly.TrainingRequest, error) {
	t, err := scanTrainingRequestView(r.db.QueryRow(ctx, `SELECT `+trainingRequestViewColumns()+` FROM `+trainingRequestViewFrom+`
		WHERE r.tenant_id = $1 AND r.id = $2`, tenantID, id))
	if errors.Is(err, pgx.ErrNoRows) {
		return t, anomaly.NotFound("training request not found")
	}
	return t, err
}

// GetTrainingRequestLease reads a request without locking it, with the
// database clock (the trainer protocol's fail-fast lease check).
func (r AnomalyRegistry) GetTrainingRequestLease(ctx context.Context, tenantID, id string) (anomaly.TrainingRequest, time.Time, error) {
	var dbNow time.Time
	t, err := scanTrainingRequest(r.db.QueryRow(ctx, `SELECT `+trainingRequestColumns("")+`, clock_timestamp() FROM core.anomaly_training_requests
		WHERE tenant_id = $1 AND id = $2`, tenantID, id), &dbNow)
	if errors.Is(err, pgx.ErrNoRows) {
		return t, dbNow, anomaly.NotFound("training request not found")
	}
	return t, dbNow.UTC(), err
}

func timeIDCursor(page ports.AnomalyPage) (time.Time, string, error) {
	after, err := decodeAnomalyCursor(page.After, 2)
	if err != nil {
		return time.Time{}, "", err
	}
	at := time.Date(9999, 1, 1, 0, 0, 0, 0, time.UTC)
	id := "ffffffff-ffff-ffff-ffff-ffffffffffff"
	if after != nil {
		if at, err = time.Parse(time.RFC3339Nano, after[0]); err != nil {
			return time.Time{}, "", anomaly.Invalid("cursor is malformed")
		}
		id = after[1]
	}
	return at, id, nil
}

func (r AnomalyRegistry) ListTrainingRequests(ctx context.Context, tenantID, featureSetVersionID string, page ports.AnomalyPage) ([]anomaly.TrainingRequest, string, error) {
	at, id, err := timeIDCursor(page)
	if err != nil {
		return nil, "", err
	}
	limit := anomalyLimit(page)
	rows, err := r.db.Query(ctx, anomalyListRequestsSQL, tenantID, featureSetVersionID, at, id, limit+1)
	if err != nil {
		return nil, "", err
	}
	items, err := collectRows(rows, scanTrainingRequestView)
	if err != nil {
		return nil, "", err
	}
	next := ""
	if len(items) > limit {
		items = items[:limit]
		last := items[limit-1]
		next = encodeAnomalyCursor(last.RequestedAt.UTC().Format(time.RFC3339Nano), last.ID)
	}
	return items, next, nil
}

func (r AnomalyRegistry) GetCandidateEvaluation(ctx context.Context, tenantID, modelID string) (anomaly.CandidateEvaluation, error) {
	e, err := scanEvaluation(r.db.QueryRow(ctx, `SELECT `+anomalyEvaluationColumns+` FROM core.anomaly_candidate_evaluations
		WHERE tenant_id = $1 AND model_id = $2`, tenantID, modelID))
	if errors.Is(err, pgx.ErrNoRows) {
		return e, anomaly.NotFound("the model has no candidate evaluation (it never entered shadow)")
	}
	return e, err
}

func (r AnomalyRegistry) ListCandidateEvaluations(ctx context.Context, tenantID, aliasID string, page ports.AnomalyPage) ([]anomaly.CandidateEvaluation, string, error) {
	at, id, err := timeIDCursor(page)
	if err != nil {
		return nil, "", err
	}
	limit := anomalyLimit(page)
	rows, err := r.db.Query(ctx, anomalyListEvaluationsSQL, tenantID, aliasID, at, id, limit+1)
	if err != nil {
		return nil, "", err
	}
	items, err := collectRows(rows, scanEvaluation)
	if err != nil {
		return nil, "", err
	}
	next := ""
	if len(items) > limit {
		items = items[:limit]
		last := items[limit-1]
		next = encodeAnomalyCursor(last.ShadowStartedAt.UTC().Format(time.RFC3339Nano), last.ModelID)
	}
	return items, next, nil
}

func (r AnomalyRegistry) GetApproval(ctx context.Context, tenantID, id string) (anomaly.Approval, error) {
	a, err := scanAnomalyApprovalView(r.db.QueryRow(ctx, `SELECT `+anomalyApprovalViewColumns+` FROM `+anomalyApprovalViewFrom+`
		WHERE a.tenant_id = $1 AND a.id = $2`, tenantID, id))
	if errors.Is(err, pgx.ErrNoRows) {
		return a, anomaly.NotFound("approval not found")
	}
	return a, err
}

func (r AnomalyRegistry) ListOpenApprovals(ctx context.Context, tenantID string) ([]anomaly.Approval, error) {
	rows, err := r.db.Query(ctx, anomalyOpenApprovalsSQL, tenantID, MaxOpenApprovalsListed)
	if err != nil {
		return nil, err
	}
	return collectRows(rows, scanAnomalyApprovalView)
}

// CountOpenApprovals counts open approval requests across tenants (the
// runtime-metrics gauge): an index-only scan of the partial index
// anomaly_promotion_approvals_open_key (one open request per alias).
func (r AnomalyRegistry) CountOpenApprovals(ctx context.Context) (int64, error) {
	var n int64
	err := r.db.QueryRow(ctx, anomalyCountOpenApprovalsSQL).Scan(&n)
	return n, err
}

func (r AnomalyRegistry) ListAliasApprovals(ctx context.Context, tenantID, aliasID string, page ports.AnomalyPage) ([]anomaly.Approval, string, error) {
	at, id, err := timeIDCursor(page)
	if err != nil {
		return nil, "", err
	}
	limit := anomalyLimit(page)
	rows, err := r.db.Query(ctx, anomalyListAliasApprovalsSQL, tenantID, aliasID, at, id, limit+1)
	if err != nil {
		return nil, "", err
	}
	items, err := collectRows(rows, scanAnomalyApprovalView)
	if err != nil {
		return nil, "", err
	}
	next := ""
	if len(items) > limit {
		items = items[:limit]
		last := items[limit-1]
		next = encodeAnomalyCursor(last.RequestedAt.UTC().Format(time.RFC3339Nano), last.ID)
	}
	return items, next, nil
}

func (r AnomalyRegistry) GetBackfill(ctx context.Context, tenantID, id string) (anomaly.Backfill, error) {
	b, err := scanBackfill(r.db.QueryRow(ctx, `SELECT `+anomalyBackfillColumns+` FROM core.anomaly_feature_backfills
		WHERE tenant_id = $1 AND id = $2`, tenantID, id))
	if errors.Is(err, pgx.ErrNoRows) {
		return b, anomaly.NotFound("backfill not found")
	}
	return b, err
}

func (r AnomalyRegistry) ListBackfills(ctx context.Context, tenantID, featureSetVersionID string, page ports.AnomalyPage) ([]anomaly.Backfill, string, error) {
	at, id, err := timeIDCursor(page)
	if err != nil {
		return nil, "", err
	}
	limit := anomalyLimit(page)
	rows, err := r.db.Query(ctx, anomalyListBackfillsSQL, tenantID, featureSetVersionID, at, id, limit+1)
	if err != nil {
		return nil, "", err
	}
	items, err := collectRows(rows, scanBackfill)
	if err != nil {
		return nil, "", err
	}
	next := ""
	if len(items) > limit {
		items = items[:limit]
		last := items[limit-1]
		next = encodeAnomalyCursor(last.RequestedAt.UTC().Format(time.RFC3339Nano), last.ID)
	}
	return items, next, nil
}

// --- worker reads -------------------------------------------------------------

func (r AnomalyRegistry) ListScheduleAliases(ctx context.Context, afterTenant, afterFeatureSet string, limit int) ([]anomaly.Alias, error) {
	if afterTenant == "" {
		afterTenant, afterFeatureSet = nilUUID, nilUUID
	}
	rows, err := r.db.Query(ctx, anomalyScheduleAliasesSQL, afterTenant, afterFeatureSet, limit)
	if err != nil {
		return nil, err
	}
	return collectRows(rows, scanAnomalyAlias)
}

func (r AnomalyRegistry) ActiveVersionsOfSet(ctx context.Context, tenantID, featureSetID string) ([]anomaly.FeatureSetVersion, error) {
	// At most anomaly.MaxActiveFeatureSetVersions per object type are active;
	// the unique (tenant_id, feature_set_id, version) index bounds the read
	// to the set's versions (service.MaxFeatureSetVersions).
	rows, err := r.db.Query(ctx, `SELECT `+anomalyVersionColumns+` FROM `+anomalyVersionFrom+`
		WHERE v.tenant_id = $1 AND v.feature_set_id = $2 AND v.status IN ('collecting', 'serving')
		ORDER BY v.version DESC LIMIT 16`, tenantID, featureSetID)
	if err != nil {
		return nil, err
	}
	items, err := collectRows(rows, scanAnomalyVersion)
	if err != nil {
		return nil, err
	}
	return items, loadAnomalyBindings(ctx, r.db, tenantID, items)
}

func (r AnomalyRegistry) LatestTrainingRequest(ctx context.Context, tenantID, featureSetVersionID string) (anomaly.TrainingRequest, bool, error) {
	t, err := scanTrainingRequest(r.db.QueryRow(ctx, anomalyLatestRequestSQL, tenantID, featureSetVersionID))
	if errors.Is(err, pgx.ErrNoRows) {
		return t, false, nil
	}
	return t, err == nil, err
}

func (r AnomalyRegistry) CountLoggedRows(ctx context.Context, tenantID, featureSetVersionID string, from, to time.Time, limit int64) (int64, error) {
	var n int64
	err := r.db.QueryRow(ctx, anomalyCountLoggedSQL, tenantID, featureSetVersionID, from, to, limit).Scan(&n)
	return n, err
}

func (r AnomalyRegistry) HasShadowingCandidate(ctx context.Context, tenantID, aliasID string) (bool, error) {
	var ok bool
	err := r.db.QueryRow(ctx, anomalyHasShadowingSQL, tenantID, aliasID).Scan(&ok)
	return ok, err
}

func (r AnomalyRegistry) BackfillCovers(ctx context.Context, tenantID, featureSetVersionID string, from, to time.Time) (bool, error) {
	var ok bool
	err := r.db.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM core.anomaly_feature_backfills
		WHERE tenant_id = $1 AND feature_set_version_id = $2 AND status IN ('running', 'completed') AND rows_written > 0
		  AND window_start < $4 AND window_end > $3)`, tenantID, featureSetVersionID, from, to).Scan(&ok)
	return ok, err
}

func (r AnomalyRegistry) ListShadowingCandidates(ctx context.Context, limit int) ([]anomaly.CandidateEvaluation, error) {
	rows, err := r.db.Query(ctx, anomalyShadowingQueueSQL, limit)
	if err != nil {
		return nil, err
	}
	return collectRows(rows, scanEvaluation)
}

func (r AnomalyRegistry) CountShadowSamples(ctx context.Context, tenantID, modelID string, from time.Time, limit int) (int, error) {
	var n int
	err := r.db.QueryRow(ctx, anomalyCountShadowSQL, tenantID, modelID, from, limit).Scan(&n)
	return n, err
}

func (r AnomalyRegistry) ReadGateSample(ctx context.Context, tenantID, modelID string, from, to time.Time, limit int) ([]anomaly.GateSample, error) {
	rows, err := r.db.Query(ctx, anomalyGateSampleSQL, tenantID, modelID, from, to, limit)
	if err != nil {
		return nil, err
	}
	return collectRows(rows, func(row pgx.Row) (anomaly.GateSample, error) {
		var s anomaly.GateSample
		err := row.Scan(&s.DecisionID, &s.EvaluatedAt, &s.ObjectID, &s.Score, &s.ActiveScore, &s.ActiveModelID, &s.Excluded, &s.LogMissing)
		return s, err
	})
}

func (r AnomalyRegistry) LiveRulesMentioning(ctx context.Context, tenantID, objectType, alias string, limit int) ([]ports.AnomalyLiveRule, bool, error) {
	rows, err := r.db.Query(ctx, anomalyLiveRulesSQL, tenantID, objectType, `"`+alias+`"`, limit+1)
	if err != nil {
		return nil, false, err
	}
	items, err := collectRows(rows, func(row pgx.Row) (ports.AnomalyLiveRule, error) {
		var lr ports.AnomalyLiveRule
		err := row.Scan(&lr.RuleID, &lr.RuleName, &lr.ScenarioID, &lr.Formula)
		return lr, err
	})
	if err != nil {
		return nil, false, err
	}
	if len(items) > limit {
		return items[:limit], true, nil
	}
	return items, false, nil
}

func (r AnomalyRegistry) NextBackfill(ctx context.Context) (anomaly.Backfill, bool, error) {
	b, err := scanBackfill(r.db.QueryRow(ctx, anomalyNextBackfillSQL))
	if errors.Is(err, pgx.ErrNoRows) {
		return b, false, nil
	}
	return b, err == nil, err
}

func (r AnomalyRegistry) BackfillDecisions(ctx context.Context, tenantID string, afterCreatedAt time.Time, afterID string, windowEnd time.Time, limit int) ([]ports.AnomalyBackfillDecision, error) {
	if afterID == "" {
		afterID = nilUUID
	}
	rows, err := r.db.Query(ctx, anomalyBackfillDecisionsSQL, tenantID, afterCreatedAt, afterID, windowEnd, limit)
	if err != nil {
		return nil, err
	}
	return collectRows(rows, func(row pgx.Row) (ports.AnomalyBackfillDecision, error) {
		var d ports.AnomalyBackfillDecision
		var fields []byte
		if err := row.Scan(&d.ID, &d.CreatedAt, &d.ObjectType, &d.ObjectID, &d.ModelRevision, &fields); err != nil {
			return d, err
		}
		if len(fields) > 0 && string(fields) != "null" {
			// Decode as the decision API did (numbers as json.Number), so a
			// replayed feature sees the values the live evaluation saw.
			decoder := json.NewDecoder(bytes.NewReader(fields))
			decoder.UseNumber()
			if err := decoder.Decode(&d.Fields); err == nil && d.Fields != nil {
				d.HasFields = len(d.Fields) > 0
			}
		}
		return d, nil
	})
}

// WriteShadowScores stores shadow scores outside any decision transaction
// (one multi-row INSERT per batch; a replayed row is ignored).
func (r AnomalyRegistry) WriteShadowScores(ctx context.Context, rows []anomaly.ShadowScore) error {
	for start := 0; start < len(rows); start += maxShadowInsertRows {
		end := min(start+maxShadowInsertRows, len(rows))
		batch := rows[start:end]
		args := make([]any, 0, len(batch)*14)
		for _, s := range batch {
			args = append(args, s.TenantID, s.ModelID, s.EvaluatedAt, s.DecisionID, s.AliasID, s.FeatureSetVersionID, s.ObjectID,
				s.Score, s.RawScore, nullableEmptyString(s.NullReason), nullableEmptyString(s.ActiveModelID),
				nullableEmptyString(s.ActiveFeatureSetVersionID), s.ActiveScore, nullableEmptyString(s.ActiveNullReason))
		}
		if _, err := r.db.Exec(ctx, anomalyShadowInsertSQL(len(batch)), args...); err != nil {
			return err
		}
	}
	return nil
}

const maxShadowInsertRows = 500

func anomalyShadowInsertSQL(n int) string {
	var b strings.Builder
	b.WriteString(`INSERT INTO core.anomaly_shadow_scores (tenant_id, model_id, evaluated_at, decision_id, alias_id, feature_set_version_id,
		object_id, score, raw_score, null_reason, active_model_id, active_feature_set_version_id, active_score, active_null_reason) VALUES `)
	for i := 0; i < n; i++ {
		if i > 0 {
			b.WriteString(", ")
		}
		k := i * 14
		fmt.Fprintf(&b, "($%d, $%d, $%d, $%d, $%d, $%d, $%d, $%d::float8, $%d::float8, $%d, $%d::uuid, $%d::uuid, $%d::float8, $%d)",
			k+1, k+2, k+3, k+4, k+5, k+6, k+7, k+8, k+9, k+10, k+11, k+12, k+13, k+14)
	}
	b.WriteString(` ON CONFLICT DO NOTHING`)
	return b.String()
}

// --- transaction side -----------------------------------------------------------

func (t anomalyRegistryTx) GetAliasByFeatureSetForUpdate(ctx context.Context, tenantID, featureSetID string) (anomaly.Alias, bool, error) {
	a, err := scanAnomalyAlias(t.q.QueryRow(ctx, `SELECT `+anomalyAliasColumns+` FROM core.anomaly_aliases
		WHERE tenant_id = $1 AND feature_set_id = $2 FOR UPDATE`, tenantID, featureSetID))
	if errors.Is(err, pgx.ErrNoRows) {
		return a, false, nil
	}
	return a, err == nil, err
}

func (t anomalyRegistryTx) GetAliasByIDForUpdate(ctx context.Context, tenantID, id string) (anomaly.Alias, error) {
	a, err := scanAnomalyAlias(t.q.QueryRow(ctx, `SELECT `+anomalyAliasColumns+` FROM core.anomaly_aliases
		WHERE tenant_id = $1 AND id = $2 FOR UPDATE`, tenantID, id))
	if errors.Is(err, pgx.ErrNoRows) {
		return a, anomaly.NotFound("alias not found")
	}
	return a, err
}

func (t anomalyRegistryTx) SetAliasTrainingSource(ctx context.Context, tenantID, aliasID, featureSetID string, at time.Time) error {
	_, err := t.q.Exec(ctx, `UPDATE core.anomaly_aliases SET feature_set_id = $3, updated_at = $4 WHERE tenant_id = $1 AND id = $2`,
		tenantID, aliasID, nullableEmptyString(featureSetID), at)
	return err
}

func (t anomalyRegistryTx) ShadowModelIDs(ctx context.Context, tenantID, aliasID string) ([]string, error) {
	rows, err := t.q.Query(ctx, `SELECT id::text FROM core.anomaly_models
		WHERE tenant_id = $1 AND shadow_alias_id = $2 AND status = 'shadow' ORDER BY submitted_at, anomaly_models.id`, tenantID, aliasID)
	if err != nil {
		return nil, err
	}
	return collectRows(rows, func(row pgx.Row) (string, error) {
		var id string
		err := row.Scan(&id)
		return id, err
	})
}

func (t anomalyRegistryTx) GetApprovalForUpdate(ctx context.Context, tenantID, id string) (anomaly.Approval, error) {
	a, err := scanAnomalyApproval(t.q.QueryRow(ctx, `SELECT `+anomalyApprovalColumns+` FROM core.anomaly_promotion_approvals
		WHERE tenant_id = $1 AND id = $2 FOR UPDATE`, tenantID, id))
	if errors.Is(err, pgx.ErrNoRows) {
		return a, anomaly.NotFound("approval not found")
	}
	return a, err
}

func (t anomalyRegistryTx) DecideApprovalWithReason(ctx context.Context, tenantID, id, status, decidedBy, reasonCode, note string, at time.Time) error {
	_, err := t.q.Exec(ctx, `UPDATE core.anomaly_promotion_approvals SET status = $3, decided_at = $4, decided_by = $5, decision_note = $6,
		decision_reason = $7 WHERE tenant_id = $1 AND id = $2`, tenantID, id, status, at, nullableEmptyString(decidedBy),
		nullableEmptyString(note), nullableEmptyString(reasonCode))
	return err
}

func nullableJSON(raw json.RawMessage) any {
	if len(raw) == 0 {
		return nil
	}
	return []byte(raw)
}

func (t anomalyRegistryTx) InsertCandidateEvaluation(ctx context.Context, e anomaly.CandidateEvaluation) error {
	_, err := t.q.Exec(ctx, `INSERT INTO core.anomaly_candidate_evaluations (tenant_id, model_id, alias_id, feature_set_version_id, status,
		shadow_started_at, evaluated_at, outcome_reason, approval_id, compared_model_id, sample_size, comparison, disagreements, updated_at)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14)`,
		e.TenantID, e.ModelID, e.AliasID, e.FeatureSetVersionID, e.Status, e.ShadowStartedAt, e.EvaluatedAt, nullableEmptyString(e.OutcomeReason),
		nullableEmptyString(e.ApprovalID), nullableEmptyString(e.ComparedModelID), e.SampleSize, nullableJSON(e.Comparison),
		nullableJSON(e.Disagreements), e.UpdatedAt)
	return err
}

func (t anomalyRegistryTx) GetCandidateEvaluationForUpdate(ctx context.Context, tenantID, modelID string) (anomaly.CandidateEvaluation, bool, error) {
	e, err := scanEvaluation(t.q.QueryRow(ctx, `SELECT `+anomalyEvaluationColumns+` FROM core.anomaly_candidate_evaluations
		WHERE tenant_id = $1 AND model_id = $2 FOR UPDATE`, tenantID, modelID))
	if errors.Is(err, pgx.ErrNoRows) {
		return e, false, nil
	}
	return e, err == nil, err
}

func (t anomalyRegistryTx) UpdateCandidateEvaluation(ctx context.Context, e anomaly.CandidateEvaluation) error {
	_, err := t.q.Exec(ctx, `UPDATE core.anomaly_candidate_evaluations SET status = $3, evaluated_at = $4, outcome_reason = $5,
		approval_id = $6, compared_model_id = $7, sample_size = $8, comparison = $9, disagreements = $10, updated_at = $11
		WHERE tenant_id = $1 AND model_id = $2`, e.TenantID, e.ModelID, e.Status, e.EvaluatedAt, nullableEmptyString(e.OutcomeReason),
		nullableEmptyString(e.ApprovalID), nullableEmptyString(e.ComparedModelID), e.SampleSize, nullableJSON(e.Comparison),
		nullableJSON(e.Disagreements), e.UpdatedAt)
	return err
}

func (t anomalyRegistryTx) UpsertSignal(ctx context.Context, e anomaly.SignalEvent) error {
	detail := []byte("{}")
	if e.Detail != nil {
		var err error
		if detail, err = json.Marshal(e.Detail); err != nil {
			return err
		}
	}
	_, err := t.q.Exec(ctx, `
		INSERT INTO core.anomaly_signals (tenant_id, id, kind, subject_type, subject_id, model_revision, detail, first_seen_at, last_seen_at, occurrences)
		VALUES ($1, gen_random_uuid(), $2, $3, $4, $5, $6, $7, $7, 1)
		ON CONFLICT (tenant_id, kind, subject_id, model_revision) WHERE resolved_at IS NULL
		DO UPDATE SET last_seen_at = GREATEST(core.anomaly_signals.last_seen_at, EXCLUDED.last_seen_at),
		  occurrences = core.anomaly_signals.occurrences + 1, detail = EXCLUDED.detail`,
		e.TenantID, e.Kind, e.SubjectType, e.SubjectID, e.ModelRevision, detail, e.At)
	return err
}

func (t anomalyRegistryTx) ResolveSignals(ctx context.Context, tenantID, kind, subjectID, actor string, at time.Time) error {
	_, err := t.q.Exec(ctx, `UPDATE core.anomaly_signals SET resolved_at = $5, resolved_by = $4
		WHERE tenant_id = $1 AND kind = $2 AND subject_id = $3 AND resolved_at IS NULL`, tenantID, kind, subjectID, actor, at)
	return err
}

func (t anomalyRegistryTx) InsertTrainingRequest(ctx context.Context, r anomaly.TrainingRequest) (bool, error) {
	tag, err := t.q.Exec(ctx, `INSERT INTO core.anomaly_training_requests (tenant_id, id, feature_set_version_id, alias_id, status, window_start,
		window_end, requested_at, requested_by, parameters, first_model, approximate, max_attempts)
		VALUES ($1, $2, $3, $4, 'pending', $5, $6, $7, $8, $9, $10, $11, $12)
		ON CONFLICT (tenant_id, feature_set_version_id) WHERE status IN ('pending', 'claimed') DO NOTHING`,
		r.TenantID, r.ID, r.FeatureSetVersionID, nullableEmptyString(r.AliasID), r.WindowStart, r.WindowEnd, r.RequestedAt, r.RequestedBy,
		[]byte(r.Parameters), r.FirstModel, r.Approximate, r.MaxAttempts)
	if err != nil || tag.RowsAffected() == 0 {
		return false, err
	}
	// Wake-up hint for trainers (delivered at commit); the queue view is the
	// source of truth.
	_, err = t.q.Exec(ctx, `SELECT pg_notify('anomaly_training_requests', $1)`, r.TenantID)
	return err == nil, err
}

func (t anomalyRegistryTx) ReclaimExpiredLeases(ctx context.Context, tenantID string, limit int) ([]anomaly.TrainingRequest, error) {
	rows, err := t.q.Query(ctx, anomalyReclaimSQL, tenantID, limit)
	if err != nil {
		return nil, err
	}
	return collectRows(rows, func(row pgx.Row) (anomaly.TrainingRequest, error) { return scanTrainingRequest(row) })
}

func (t anomalyRegistryTx) ClaimNextTrainingRequest(ctx context.Context, tenantID, workerID, token string, leaseSeconds int) (anomaly.TrainingRequest, bool, error) {
	r, err := scanTrainingRequest(t.q.QueryRow(ctx, anomalyClaimSQL, tenantID, workerID, token, leaseSeconds))
	if errors.Is(err, pgx.ErrNoRows) {
		return r, false, nil
	}
	return r, err == nil, err
}

// anomalyLockRequestSQL locks one training request and reads the database
// clock after the lock is granted: the materialized CTE's LockRows node
// returns the row only once it is locked (after any wait), and the outer
// projection evaluates clock_timestamp() then. A clock read in the same
// SELECT list as FOR UPDATE could predate a lock wait.
var anomalyLockRequestSQL = `WITH locked AS MATERIALIZED (
		SELECT ` + trainingRequestColumns("") + ` FROM core.anomaly_training_requests
		WHERE tenant_id = $1 AND id = $2 FOR UPDATE)
	SELECT locked.*, clock_timestamp() FROM locked`

func (t anomalyRegistryTx) GetTrainingRequestForUpdate(ctx context.Context, tenantID, id string) (anomaly.TrainingRequest, time.Time, error) {
	var dbNow time.Time
	r, err := scanTrainingRequest(t.q.QueryRow(ctx, anomalyLockRequestSQL, tenantID, id), &dbNow)
	if errors.Is(err, pgx.ErrNoRows) {
		return r, dbNow, anomaly.NotFound("training request not found")
	}
	return r, dbNow.UTC(), err
}

func (t anomalyRegistryTx) ExtendLease(ctx context.Context, tenantID, id string, until, now time.Time) error {
	_, err := t.q.Exec(ctx, `UPDATE core.anomaly_training_requests SET claim_expires_at = $3, heartbeat_at = $4
		WHERE tenant_id = $1 AND id = $2 AND status = 'claimed'`, tenantID, id, until, now)
	return err
}

func (t anomalyRegistryTx) FinishTrainingRequest(ctx context.Context, tenantID string, r anomaly.TrainingRequest) error {
	_, err := t.q.Exec(ctx, `UPDATE core.anomaly_training_requests SET status = $3, finished_at = $4, result_model_id = $5,
		outcome_code = $6, outcome_detail = $7, rows_used = $8, rows_excluded = $9
		WHERE tenant_id = $1 AND id = $2 AND status = 'claimed'`, tenantID, r.ID, r.Status, r.FinishedAt, nullableEmptyString(r.ResultModelID),
		nullableEmptyString(r.OutcomeCode), nullableEmptyString(r.OutcomeDetail), r.RowsUsed, r.RowsExcluded)
	return err
}

func (t anomalyRegistryTx) LockTrainingSettings(ctx context.Context, tenantID string) error {
	_, err := t.q.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended('core.anomaly_training_settings:' || $1::text, 0))`, tenantID)
	return err
}

func (t anomalyRegistryTx) ListFeatureSetSettings(ctx context.Context, tenantID, afterFeatureSetID string, limit int) ([]ports.FeatureSetSettings, error) {
	rows, err := t.q.Query(ctx, anomalyFeatureSetSettingsPageSQL, tenantID, settingsScope(afterFeatureSetID), limit)
	if err != nil {
		return nil, err
	}
	return collectRows(rows, func(row pgx.Row) (ports.FeatureSetSettings, error) {
		var f ports.FeatureSetSettings
		var settings []byte
		err := row.Scan(&f.FeatureSetID, &f.FeatureSetName, &settings)
		f.Settings = settings
		return f, err
	})
}

func (t anomalyRegistryTx) GetSettingsForUpdate(ctx context.Context, tenantID, featureSetID string) (anomaly.SettingsRecord, bool, error) {
	s, err := scanSettings(t.q.QueryRow(ctx, anomalyGetSettingsSQL+` FOR UPDATE`, tenantID, settingsScope(featureSetID)))
	if errors.Is(err, pgx.ErrNoRows) {
		return s, false, nil
	}
	return s, err == nil, err
}

func (t anomalyRegistryTx) UpsertSettings(ctx context.Context, rec anomaly.SettingsRecord) error {
	_, err := t.q.Exec(ctx, `INSERT INTO core.anomaly_training_settings (tenant_id, id, feature_set_id, settings, revision, updated_at, updated_by)
		VALUES ($1, $2, $3, $4, $5, $6, $7)
		ON CONFLICT (tenant_id, (coalesce(feature_set_id, '`+nilUUID+`'::uuid)))
		DO UPDATE SET settings = EXCLUDED.settings, revision = EXCLUDED.revision, updated_at = EXCLUDED.updated_at, updated_by = EXCLUDED.updated_by`,
		rec.TenantID, rec.ID, nullableEmptyString(rec.FeatureSetID), []byte(rec.Settings), rec.Revision, rec.UpdatedAt, rec.UpdatedBy)
	return err
}

func (t anomalyRegistryTx) InsertBackfill(ctx context.Context, b anomaly.Backfill) error {
	_, err := t.q.Exec(ctx, `INSERT INTO core.anomaly_feature_backfills (tenant_id, id, feature_set_version_id, status, window_start, window_end,
		requested_at, requested_by, updated_at) VALUES ($1, $2, $3, 'pending', $4, $5, $6, $7, $6)`,
		b.TenantID, b.ID, b.FeatureSetVersionID, b.WindowStart, b.WindowEnd, b.RequestedAt, b.RequestedBy)
	return err
}

func (t anomalyRegistryTx) GetBackfillForUpdate(ctx context.Context, tenantID, id string, skipLocked bool) (anomaly.Backfill, bool, error) {
	lock := "FOR UPDATE"
	if skipLocked {
		lock = "FOR UPDATE SKIP LOCKED"
	}
	b, err := scanBackfill(t.q.QueryRow(ctx, `SELECT `+anomalyBackfillColumns+` FROM core.anomaly_feature_backfills
		WHERE tenant_id = $1 AND id = $2 `+lock, tenantID, id))
	if errors.Is(err, pgx.ErrNoRows) {
		return b, false, nil
	}
	return b, err == nil, err
}

func (t anomalyRegistryTx) UpdateBackfill(ctx context.Context, b anomaly.Backfill) error {
	skipped, err := json.Marshal(b.RowsSkipped)
	if err != nil {
		return err
	}
	_, err = t.q.Exec(ctx, `UPDATE core.anomaly_feature_backfills SET status = $3, cursor_created_at = $4, cursor_decision_id = $5,
		decisions_scanned = $6, rows_written = $7, rows_skipped = $8, started_at = $9, finished_at = $10, error = $11, updated_at = $12
		WHERE tenant_id = $1 AND id = $2`, b.TenantID, b.ID, b.Status, b.CursorCreatedAt, nullableEmptyString(b.CursorDecisionID),
		b.DecisionsScanned, b.RowsWritten, skipped, b.StartedAt, b.FinishedAt, nullableEmptyString(b.Error), b.UpdatedAt)
	return err
}

// WriteBackfillRows inserts backfilled vectors (backfilled = true); a vector
// that already exists (a resumed batch) is ignored.
func (t anomalyRegistryTx) WriteBackfillRows(ctx context.Context, rows []anomaly.LogRow) (int64, error) {
	if len(rows) == 0 {
		return 0, nil
	}
	var b strings.Builder
	b.WriteString(`INSERT INTO core.anomaly_feature_log (tenant_id, feature_set_version_id, evaluated_at, decision_id, object_type, object_id,
		model_revision, feature_values, backfilled) VALUES `)
	args := make([]any, 0, len(rows)*8)
	for i, row := range rows {
		if i > 0 {
			b.WriteString(", ")
		}
		k := i * 8
		fmt.Fprintf(&b, "($%d, $%d, $%d, $%d, $%d, $%d, $%d, $%d::float8[], true)", k+1, k+2, k+3, k+4, k+5, k+6, k+7, k+8)
		args = append(args, row.TenantID, row.FeatureSetVersionID, row.EvaluatedAt, row.DecisionID, row.ObjectType, row.ObjectID, row.ModelRevision, row.Values)
	}
	b.WriteString(` ON CONFLICT DO NOTHING`)
	tag, err := t.q.Exec(ctx, b.String(), args...)
	return tag.RowsAffected(), err
}

var (
	_ ports.AnomalyRegistryReader      = AnomalyRegistry{}
	_ ports.AnomalyQueries             = AnomalyRegistry{}
	_ ports.AnomalyPromotionReads      = AnomalyRegistry{}
	_ ports.AnomalyShadowScoreWriter   = AnomalyRegistry{}
	_ ports.AnomalyRegistryTx          = anomalyRegistryTx{}
	_ ports.AnomalyPartitionMaintainer = AnomalyRegistry{}
)
