package postgres

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/domain/anomaly"
	"github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/ports"
)

// AnomalyRegistry owns the core.anomaly_* tables (migration 000039). Every
// query is tenant-qualified and schema-qualified. Reads run on the pool;
// mutations run through InTx on a transaction of the shared
// TransactionManager.
type AnomalyRegistry struct {
	db *pgxpool.Pool
}

func NewAnomalyRegistry(db *pgxpool.Pool) AnomalyRegistry { return AnomalyRegistry{db: db} }

// MaxAnomalyAliasesPerTenant bounds the aliases a tenant may create, so the
// snapshot load reads a bounded number of rows.
const MaxAnomalyAliasesPerTenant = 200

const anomalyMaxPage = 200

func anomalyLimit(p ports.AnomalyPage) int {
	if p.Limit <= 0 || p.Limit > anomalyMaxPage {
		return 50
	}
	return p.Limit
}

func encodeAnomalyCursor(parts ...string) string {
	return base64.RawURLEncoding.EncodeToString([]byte(strings.Join(parts, "\x1f")))
}

func decodeAnomalyCursor(raw string, n int) ([]string, error) {
	if raw == "" {
		return nil, nil
	}
	b, err := base64.RawURLEncoding.DecodeString(raw)
	if err != nil {
		return nil, anomaly.Invalid("cursor is malformed")
	}
	parts := strings.Split(string(b), "\x1f")
	if len(parts) != n {
		return nil, anomaly.Invalid("cursor is malformed")
	}
	return parts, nil
}

// --- read side ----------------------------------------------------------

const anomalyFeatureSetColumns = `tenant_id::text, id::text, name, object_type, coalesce(description,''), latest_version, created_at, created_by,
  revision, updated_at, coalesce(updated_by,'')`

func scanAnomalyFeatureSet(row pgx.Row) (anomaly.FeatureSet, error) {
	var s anomaly.FeatureSet
	err := row.Scan(&s.TenantID, &s.ID, &s.Name, &s.ObjectType, &s.Description, &s.LatestVersion, &s.CreatedAt, &s.CreatedBy,
		&s.Revision, &s.UpdatedAt, &s.UpdatedBy)
	return s, err
}

const anomalyFeatureSetEventColumns = `tenant_id::text, feature_set_id::text, revision, action, previous_name, name,
  coalesce(previous_description,''), coalesce(description,''), actor_type, actor_id, coalesce(reason,''), created_at`

func scanAnomalyFeatureSetEvent(row pgx.Row) (anomaly.FeatureSetEvent, error) {
	var e anomaly.FeatureSetEvent
	err := row.Scan(&e.TenantID, &e.FeatureSetID, &e.Revision, &e.Action, &e.PreviousName, &e.Name, &e.PreviousDescription,
		&e.Description, &e.ActorType, &e.ActorID, &e.Reason, &e.CreatedAt)
	return e, err
}

const anomalyVersionColumns = `v.tenant_id::text, v.id::text, v.feature_set_id::text, s.name, v.version, v.object_type, v.model_revision,
  v.features, v.input_names, v.content_hash, v.status, coalesce(v.status_reason,''), v.status_changed_at, v.status_changed_by,
  v.created_at, v.created_by, coalesce(v.description,'')`

const anomalyVersionFrom = `core.anomaly_feature_set_versions v
  JOIN core.anomaly_feature_sets s ON s.tenant_id = v.tenant_id AND s.id = v.feature_set_id`

func scanAnomalyVersion(row pgx.Row) (anomaly.FeatureSetVersion, error) {
	var v anomaly.FeatureSetVersion
	var features []byte
	err := row.Scan(&v.TenantID, &v.ID, &v.FeatureSetID, &v.FeatureSetName, &v.Version, &v.ObjectType, &v.ModelRevision,
		&features, &v.InputNames, &v.ContentHash, &v.Status, &v.StatusReason, &v.StatusChangedAt, &v.StatusChangedBy,
		&v.CreatedAt, &v.CreatedBy, &v.Description)
	if err != nil {
		return v, err
	}
	if err := json.Unmarshal(features, &v.Features); err != nil {
		return v, fmt.Errorf("decode features of version %s: %w", v.ID, err)
	}
	return v, nil
}

const anomalyAliasColumns = `tenant_id::text, id::text, name, object_type, coalesce(description,''), coalesce(active_model_id::text,''),
  revision, created_at, created_by, updated_at, coalesce(feature_set_id::text,'')`

func scanAnomalyAlias(row pgx.Row) (anomaly.Alias, error) {
	var a anomaly.Alias
	err := row.Scan(&a.TenantID, &a.ID, &a.Name, &a.ObjectType, &a.Description, &a.ActiveModelID, &a.Revision, &a.CreatedAt, &a.CreatedBy, &a.UpdatedAt, &a.FeatureSetID)
	return a, err
}

// anomalyModelColumns excludes the artifact bytes; queries that need them
// select m.artifact separately.
const anomalyModelColumns = `m.tenant_id::text, m.id::text, m.feature_set_version_id::text, m.family, m.format, m.artifact_bytes,
  m.checksum, m.submission_id::text, coalesce(m.training_request_id::text,''), m.training_metadata, m.num_trees, m.num_inputs,
  m.num_nodes, m.parity_vectors, m.parity_result, m.status, coalesce(m.status_reason,''), coalesce(m.shadow_alias_id::text,''),
  m.submitted_at, m.submitted_by, m.status_changed_at, m.status_changed_by, m.approximate, coalesce(m.shadow_skip_reason,'')`

func scanAnomalyModel(row pgx.Row, extra ...any) (anomaly.ModelRecord, error) {
	var m anomaly.ModelRecord
	var metadata, parity []byte
	dest := []any{&m.TenantID, &m.ID, &m.FeatureSetVersionID, &m.Family, &m.Format, &m.ArtifactBytes,
		&m.Checksum, &m.SubmissionID, &m.TrainingRequestID, &metadata, &m.NumTrees, &m.NumInputs,
		&m.NumNodes, &m.ParityVectors, &parity, &m.Status, &m.StatusReason, &m.ShadowAliasID,
		&m.SubmittedAt, &m.SubmittedBy, &m.StatusChangedAt, &m.StatusChangedBy, &m.Approximate, &m.ShadowSkipReason}
	err := row.Scan(append(dest, extra...)...)
	m.TrainingMetadata = metadata
	m.ParityResult = parity
	return m, err
}

const anomalyEventColumns = `tenant_id::text, id::text, alias_id::text, revision, action, coalesce(from_model_id::text,''),
  coalesce(to_model_id::text,''), coalesce(approval_id::text,''), actor_type, actor_id, coalesce(reason,''), created_at`

func scanAnomalyEvent(row pgx.Row) (anomaly.AliasEvent, error) {
	var e anomaly.AliasEvent
	err := row.Scan(&e.TenantID, &e.ID, &e.AliasID, &e.Revision, &e.Action, &e.FromModelID, &e.ToModelID, &e.ApprovalID,
		&e.ActorType, &e.ActorID, &e.Reason, &e.CreatedAt)
	return e, err
}

const anomalySignalColumns = `tenant_id::text, id::text, kind, subject_type, subject_id, model_revision, detail, first_seen_at,
  last_seen_at, occurrences, resolved_at, coalesce(resolved_by,'')`

func scanAnomalySignal(row pgx.Row) (anomaly.Signal, error) {
	var s anomaly.Signal
	var detail []byte
	err := row.Scan(&s.TenantID, &s.ID, &s.Kind, &s.SubjectType, &s.SubjectID, &s.ModelRevision, &detail, &s.FirstSeenAt,
		&s.LastSeenAt, &s.Occurrences, &s.ResolvedAt, &s.ResolvedBy)
	s.Detail = detail
	return s, err
}

func collectRows[T any](rows pgx.Rows, scan func(pgx.Row) (T, error)) ([]T, error) {
	defer rows.Close()
	var out []T
	for rows.Next() {
		item, err := scan(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, item)
	}
	return out, rows.Err()
}

// Statements whose plans are pinned in documentation/anomaly-query-plans.txt
// (TestIntegrationAnomalyQueryPlans).
const (
	anomalyGenerationSQL  = `SELECT coalesce((SELECT generation FROM core.anomaly_registry_state WHERE tenant_id = $1), 0)`
	anomalyLoadAliasesSQL = `SELECT ` + anomalyAliasColumns + ` FROM core.anomaly_aliases WHERE tenant_id = $1 ORDER BY name LIMIT $2`
	anomalyLoadModelsSQL  = `SELECT ` + anomalyModelColumns + `, CASE WHEN m.id = ANY($3::uuid[]) THEN NULL ELSE m.artifact END
		FROM core.anomaly_models m WHERE m.tenant_id = $1 AND m.id = ANY($2::uuid[])`
	anomalyLoadVersionsSQL = `SELECT ` + anomalyVersionColumns + ` FROM ` + anomalyVersionFrom + `
		WHERE v.tenant_id = $1 AND v.status IN ('collecting', 'serving')
		UNION
		SELECT ` + anomalyVersionColumns + ` FROM ` + anomalyVersionFrom + `
		WHERE v.tenant_id = $1 AND v.id = ANY($2::uuid[])`
	anomalyBindingsSQL = `
		SELECT feature_set_version_id::text, model_revision, source, validated_at, validated_by
		FROM core.anomaly_feature_set_bindings
		WHERE tenant_id = $1 AND feature_set_version_id = ANY($2::uuid[])
		ORDER BY anomaly_feature_set_bindings.feature_set_version_id, validated_at, model_revision`
	anomalyGenerationsSQL = `SELECT tenant_id::text, generation FROM core.anomaly_registry_state WHERE tenant_id = ANY($1::uuid[])`
	anomalyHorizonSQL     = `SELECT max(day)::timestamp FROM core.anomaly_feature_log_partitions`
	// Served by the unique index anomaly_alias_events_revision_key.
	anomalyListEventsSQL = `SELECT ` + anomalyEventColumns + ` FROM core.anomaly_alias_events
		WHERE tenant_id = $1 AND alias_id = $2 AND revision < $3 ORDER BY revision DESC LIMIT $4`
	// Served by anomaly_models_version_idx.
	anomalyListModelsSQL = `SELECT ` + anomalyModelColumns + ` FROM core.anomaly_models m
		WHERE m.tenant_id = $1 AND m.feature_set_version_id = $2 AND (m.submitted_at, m.id) < ($3, $4::uuid)
		ORDER BY m.submitted_at DESC, m.id DESC LIMIT $5`
	// Served by anomaly_signals_recent_idx; resolved rows are filtered.
	// ORDER BY names the table columns: the select list exposes id as text.
	anomalyListSignalsSQL = `SELECT ` + anomalySignalColumns + ` FROM core.anomaly_signals s
		WHERE s.tenant_id = $1 AND (s.last_seen_at, s.id) < ($2, $3::uuid) AND (NOT $4 OR s.resolved_at IS NULL)
		ORDER BY s.last_seen_at DESC, s.id DESC LIMIT $5`
	anomalyModelBySubmissionSQL = `SELECT ` + anomalyModelColumns + ` FROM core.anomaly_models m
		WHERE m.tenant_id = $1 AND m.submission_id = $2`
	// Served by anomaly_models_training_request_accepted_key (migration
	// 000041): the predicate repeats the partial index's.
	anomalyAcceptedModelOfRequestSQL = `SELECT ` + anomalyModelColumns + ` FROM core.anomaly_models m
		WHERE m.tenant_id = $1 AND m.training_request_id = $2 AND (m.parity_result ->> 'passed') = 'true'`
	// Served by anomaly_models_shadow_idx. At most two shadow models per
	// alias exist by construction (the newest candidate and the one awaiting
	// approval); the limit is a guard.
	anomalyLoadShadowsSQL = `SELECT ` + anomalyModelColumns + `, CASE WHEN m.id = ANY($2::uuid[]) THEN NULL ELSE m.artifact END
		FROM core.anomaly_models m WHERE m.tenant_id = $1 AND m.status = 'shadow' AND m.shadow_alias_id IS NOT NULL
		ORDER BY m.shadow_alias_id, m.submitted_at LIMIT $3`
	anomalyShadowHorizonSQL = `SELECT max(day)::timestamp FROM core.anomaly_shadow_scores_partitions`
)

// MaxAnomalyShadowModelsPerTenant guards the snapshot load (two per alias).
const MaxAnomalyShadowModelsPerTenant = 2 * MaxAnomalyAliasesPerTenant

// AnomalyQuerySQLForTests exposes the statements above (and the one-row
// feature-log INSERT) to the query-plan test.
var AnomalyQuerySQLForTests = map[string]string{
	"generation": anomalyGenerationSQL, "load aliases": anomalyLoadAliasesSQL, "load active models": anomalyLoadModelsSQL,
	"load versions": anomalyLoadVersionsSQL, "load bindings": anomalyBindingsSQL, "generations poll": anomalyGenerationsSQL,
	"partition horizon": anomalyHorizonSQL, "list alias events": anomalyListEventsSQL, "list models": anomalyListModelsSQL,
	"list signals": anomalyListSignalsSQL, "model by submission": anomalyModelBySubmissionSQL,
	"feature-log insert": anomalyFeatureLogInsertSQL(1), "load shadow models": anomalyLoadShadowsSQL,
	"accepted model of request": anomalyAcceptedModelOfRequestSQL, "list feature set events": AnomalyListFeatureSetEventsSQL,
}

// loadBindings attaches the bindings of the given versions (one query).
func loadAnomalyBindings(ctx context.Context, q queryable, tenantID string, versions []anomaly.FeatureSetVersion) error {
	if len(versions) == 0 {
		return nil
	}
	ids := make([]string, len(versions))
	index := make(map[string]int, len(versions))
	for i, v := range versions {
		ids[i] = v.ID
		index[v.ID] = i
	}
	rows, err := q.Query(ctx, anomalyBindingsSQL, tenantID, ids)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		b := anomaly.Binding{TenantID: tenantID}
		if err := rows.Scan(&b.FeatureSetVersionID, &b.ModelRevision, &b.Source, &b.ValidatedAt, &b.ValidatedBy); err != nil {
			return err
		}
		i := index[b.FeatureSetVersionID]
		versions[i].Bindings = append(versions[i].Bindings, b)
	}
	return rows.Err()
}

// LoadTenantRegistry reads one tenant's snapshot inputs in a read-only
// repeatable-read transaction so the generation and rows are consistent.
// Every query is an index range on (tenant_id, ...): the aliases (bounded
// by MaxAnomalyAliasesPerTenant), their active models by primary key, the
// active versions through the partial index anomaly_feature_set_versions_active_idx
// plus model-bound versions by primary key, and their bindings.
func (r AnomalyRegistry) LoadTenantRegistry(ctx context.Context, tenantID string, cachedModels map[string]bool) (ports.AnomalyRegistryLoad, error) {
	var out ports.AnomalyRegistryLoad
	tx, err := r.db.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
	if err != nil {
		return out, err
	}
	defer func() { _ = tx.Rollback(context.Background()) }()

	if err := tx.QueryRow(ctx, anomalyGenerationSQL, tenantID).Scan(&out.Generation); err != nil {
		return out, err
	}
	rows, err := tx.Query(ctx, anomalyLoadAliasesSQL, tenantID, MaxAnomalyAliasesPerTenant)
	if err != nil {
		return out, err
	}
	if out.Aliases, err = collectRows(rows, scanAnomalyAlias); err != nil {
		return out, err
	}
	var modelIDs []string
	for _, a := range out.Aliases {
		if a.ActiveModelID != "" {
			modelIDs = append(modelIDs, a.ActiveModelID)
		}
	}
	if len(modelIDs) > 0 {
		rows, err = tx.Query(ctx, anomalyLoadModelsSQL, tenantID, modelIDs, cachedIDs(cachedModels))
		if err != nil {
			return out, err
		}
		out.Models, err = collectRows(rows, func(row pgx.Row) (anomaly.ModelRecord, error) {
			var artifact []byte
			m, err := scanAnomalyModel(row, &artifact)
			m.Artifact = artifact
			return m, err
		})
		if err != nil {
			return out, err
		}
	}
	rows, err = tx.Query(ctx, anomalyLoadShadowsSQL, tenantID, cachedIDs(cachedModels), MaxAnomalyShadowModelsPerTenant)
	if err != nil {
		return out, err
	}
	out.Shadows, err = collectRows(rows, func(row pgx.Row) (anomaly.ModelRecord, error) {
		var artifact []byte
		m, err := scanAnomalyModel(row, &artifact)
		m.Artifact = artifact
		return m, err
	})
	if err != nil {
		return out, err
	}
	var boundVersionIDs []string
	for _, m := range out.Models {
		boundVersionIDs = append(boundVersionIDs, m.FeatureSetVersionID)
	}
	for _, m := range out.Shadows {
		boundVersionIDs = append(boundVersionIDs, m.FeatureSetVersionID)
	}
	rows, err = tx.Query(ctx, anomalyLoadVersionsSQL, tenantID, boundVersionIDs)
	if err != nil {
		return out, err
	}
	if out.Versions, err = collectRows(rows, scanAnomalyVersion); err != nil {
		return out, err
	}
	if err := loadAnomalyBindings(ctx, tx, tenantID, out.Versions); err != nil {
		return out, err
	}
	return out, tx.Commit(ctx)
}

func cachedIDs(m map[string]bool) []string {
	out := make([]string, 0, len(m))
	for id := range m {
		out = append(out, id)
	}
	return out
}

// RegistryGenerations is the engine's change poll: one primary-key lookup
// per tenant the process has a snapshot for.
func (r AnomalyRegistry) RegistryGenerations(ctx context.Context, tenantIDs []string) (map[string]int64, error) {
	out := make(map[string]int64, len(tenantIDs))
	if len(tenantIDs) == 0 {
		return out, nil
	}
	rows, err := r.db.Query(ctx, anomalyGenerationsSQL, tenantIDs)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var id string
		var g int64
		if err := rows.Scan(&id, &g); err != nil {
			return nil, err
		}
		out[id] = g
	}
	return out, rows.Err()
}

// ShadowScoreHorizon reads the newest shadow-score partition from the
// catalog.
func (r AnomalyRegistry) ShadowScoreHorizon(ctx context.Context) (time.Time, error) {
	var day *time.Time
	if err := r.db.QueryRow(ctx, anomalyShadowHorizonSQL).Scan(&day); err != nil {
		return time.Time{}, err
	}
	if day == nil {
		return time.Time{}, nil
	}
	d := time.Date(day.Year(), day.Month(), day.Day(), 0, 0, 0, 0, time.UTC)
	return d.AddDate(0, 0, 1), nil
}

// FeatureLogHorizon reads the newest partition from the catalog.
func (r AnomalyRegistry) FeatureLogHorizon(ctx context.Context) (time.Time, error) {
	var day *time.Time
	if err := r.db.QueryRow(ctx, anomalyHorizonSQL).Scan(&day); err != nil {
		return time.Time{}, err
	}
	if day == nil {
		return time.Time{}, nil
	}
	d := time.Date(day.Year(), day.Month(), day.Day(), 0, 0, 0, 0, time.UTC)
	return d.AddDate(0, 0, 1), nil
}

func (r AnomalyRegistry) ListFeatureSets(ctx context.Context, tenantID string, page ports.AnomalyPage) ([]anomaly.FeatureSet, string, error) {
	after, err := decodeAnomalyCursor(page.After, 1)
	if err != nil {
		return nil, "", err
	}
	limit := anomalyLimit(page)
	name := ""
	if after != nil {
		name = after[0]
	}
	rows, err := r.db.Query(ctx, `SELECT `+anomalyFeatureSetColumns+` FROM core.anomaly_feature_sets
		WHERE tenant_id = $1 AND name > $2 ORDER BY name LIMIT $3`, tenantID, name, limit+1)
	if err != nil {
		return nil, "", err
	}
	items, err := collectRows(rows, scanAnomalyFeatureSet)
	if err != nil {
		return nil, "", err
	}
	next := ""
	if len(items) > limit {
		items = items[:limit]
		next = encodeAnomalyCursor(items[limit-1].Name)
	}
	return items, next, nil
}

func (r AnomalyRegistry) GetFeatureSet(ctx context.Context, tenantID, id string) (anomaly.FeatureSet, error) {
	s, err := scanAnomalyFeatureSet(r.db.QueryRow(ctx, `SELECT `+anomalyFeatureSetColumns+` FROM core.anomaly_feature_sets
		WHERE tenant_id = $1 AND id = $2`, tenantID, id))
	if errors.Is(err, pgx.ErrNoRows) {
		return s, anomaly.NotFound("feature set not found")
	}
	return s, err
}

func (r AnomalyRegistry) ListFeatureSetVersions(ctx context.Context, tenantID, featureSetID string, page ports.AnomalyPage) ([]anomaly.FeatureSetVersion, string, error) {
	after, err := decodeAnomalyCursor(page.After, 1)
	if err != nil {
		return nil, "", err
	}
	// The first-page bound is one above the largest INTEGER version. Bind
	// it as bigint below without casting the indexed version column.
	before := int64(1) << 31
	if after != nil {
		if before, err = strconv.ParseInt(after[0], 10, 32); err != nil {
			return nil, "", anomaly.Invalid("cursor is malformed")
		}
	}
	limit := anomalyLimit(page)
	rows, err := r.db.Query(ctx, `SELECT `+anomalyVersionColumns+` FROM `+anomalyVersionFrom+`
		WHERE v.tenant_id = $1 AND v.feature_set_id = $2 AND v.version < $3::bigint ORDER BY v.version DESC LIMIT $4`,
		tenantID, featureSetID, before, limit+1)
	if err != nil {
		return nil, "", err
	}
	items, err := collectRows(rows, scanAnomalyVersion)
	if err != nil {
		return nil, "", err
	}
	next := ""
	if len(items) > limit {
		items = items[:limit]
		next = encodeAnomalyCursor(strconv.Itoa(items[limit-1].Version))
	}
	if err := loadAnomalyBindings(ctx, r.db, tenantID, items); err != nil {
		return nil, "", err
	}
	return items, next, nil
}

func (r AnomalyRegistry) GetFeatureSetVersion(ctx context.Context, tenantID, id string) (anomaly.FeatureSetVersion, error) {
	v, err := scanAnomalyVersion(r.db.QueryRow(ctx, `SELECT `+anomalyVersionColumns+` FROM `+anomalyVersionFrom+`
		WHERE v.tenant_id = $1 AND v.id = $2`, tenantID, id))
	if errors.Is(err, pgx.ErrNoRows) {
		return v, anomaly.NotFound("feature set version not found")
	}
	if err != nil {
		return v, err
	}
	items := []anomaly.FeatureSetVersion{v}
	if err := loadAnomalyBindings(ctx, r.db, tenantID, items); err != nil {
		return v, err
	}
	return items[0], nil
}

func (r AnomalyRegistry) ListAliases(ctx context.Context, tenantID string, page ports.AnomalyPage) ([]anomaly.Alias, string, error) {
	after, err := decodeAnomalyCursor(page.After, 1)
	if err != nil {
		return nil, "", err
	}
	name := ""
	if after != nil {
		name = after[0]
	}
	limit := anomalyLimit(page)
	rows, err := r.db.Query(ctx, `SELECT `+anomalyAliasColumns+` FROM core.anomaly_aliases
		WHERE tenant_id = $1 AND name > $2 ORDER BY name LIMIT $3`, tenantID, name, limit+1)
	if err != nil {
		return nil, "", err
	}
	items, err := collectRows(rows, scanAnomalyAlias)
	if err != nil {
		return nil, "", err
	}
	next := ""
	if len(items) > limit {
		items = items[:limit]
		next = encodeAnomalyCursor(items[limit-1].Name)
	}
	return items, next, nil
}

func (r AnomalyRegistry) GetAliasByName(ctx context.Context, tenantID, name string) (anomaly.Alias, bool, error) {
	a, err := scanAnomalyAlias(r.db.QueryRow(ctx, `SELECT `+anomalyAliasColumns+` FROM core.anomaly_aliases
		WHERE tenant_id = $1 AND name = $2`, tenantID, name))
	if errors.Is(err, pgx.ErrNoRows) {
		return a, false, nil
	}
	return a, err == nil, err
}

func (r AnomalyRegistry) ListAliasEvents(ctx context.Context, tenantID, aliasID string, page ports.AnomalyPage) ([]anomaly.AliasEvent, string, error) {
	after, err := decodeAnomalyCursor(page.After, 1)
	if err != nil {
		return nil, "", err
	}
	before := int64(1<<62 - 1)
	if after != nil {
		if before, err = strconv.ParseInt(after[0], 10, 64); err != nil {
			return nil, "", anomaly.Invalid("cursor is malformed")
		}
	}
	limit := anomalyLimit(page)
	rows, err := r.db.Query(ctx, anomalyListEventsSQL, tenantID, aliasID, before, limit+1)
	if err != nil {
		return nil, "", err
	}
	items, err := collectRows(rows, scanAnomalyEvent)
	if err != nil {
		return nil, "", err
	}
	next := ""
	if len(items) > limit {
		items = items[:limit]
		next = encodeAnomalyCursor(strconv.FormatInt(items[limit-1].Revision, 10))
	}
	return items, next, nil
}

// AnomalyListFeatureSetEventsSQL pages a feature set's metadata history,
// newest first (pinned plan: the primary key of
// core.anomaly_feature_set_events).
const AnomalyListFeatureSetEventsSQL = `SELECT ` + anomalyFeatureSetEventColumns + ` FROM core.anomaly_feature_set_events
	WHERE tenant_id = $1 AND feature_set_id = $2 AND revision < $3 ORDER BY revision DESC LIMIT $4`

func (r AnomalyRegistry) ListFeatureSetEvents(ctx context.Context, tenantID, featureSetID string, page ports.AnomalyPage) ([]anomaly.FeatureSetEvent, string, error) {
	after, err := decodeAnomalyCursor(page.After, 1)
	if err != nil {
		return nil, "", err
	}
	before := int64(1<<62 - 1)
	if after != nil {
		if before, err = strconv.ParseInt(after[0], 10, 64); err != nil {
			return nil, "", anomaly.Invalid("cursor is malformed")
		}
	}
	limit := anomalyLimit(page)
	rows, err := r.db.Query(ctx, AnomalyListFeatureSetEventsSQL, tenantID, featureSetID, before, limit+1)
	if err != nil {
		return nil, "", err
	}
	items, err := collectRows(rows, scanAnomalyFeatureSetEvent)
	if err != nil {
		return nil, "", err
	}
	next := ""
	if len(items) > limit {
		items = items[:limit]
		next = encodeAnomalyCursor(strconv.FormatInt(items[limit-1].Revision, 10))
	}
	return items, next, nil
}

func (r AnomalyRegistry) ListModels(ctx context.Context, tenantID, featureSetVersionID string, page ports.AnomalyPage) ([]anomaly.ModelRecord, string, error) {
	after, err := decodeAnomalyCursor(page.After, 2)
	if err != nil {
		return nil, "", err
	}
	at := time.Date(9999, 1, 1, 0, 0, 0, 0, time.UTC)
	id := "ffffffff-ffff-ffff-ffff-ffffffffffff"
	if after != nil {
		if at, err = time.Parse(time.RFC3339Nano, after[0]); err != nil {
			return nil, "", anomaly.Invalid("cursor is malformed")
		}
		id = after[1]
	}
	limit := anomalyLimit(page)
	rows, err := r.db.Query(ctx, anomalyListModelsSQL, tenantID, featureSetVersionID, at, id, limit+1)
	if err != nil {
		return nil, "", err
	}
	items, err := collectRows(rows, func(row pgx.Row) (anomaly.ModelRecord, error) { return scanAnomalyModel(row) })
	if err != nil {
		return nil, "", err
	}
	next := ""
	if len(items) > limit {
		items = items[:limit]
		last := items[limit-1]
		next = encodeAnomalyCursor(last.SubmittedAt.UTC().Format(time.RFC3339Nano), last.ID)
	}
	return items, next, nil
}

// GetModelBySubmission reads a model by its submission id (the trainer's
// status read); found is false when no model has the id in the tenant.
func (r AnomalyRegistry) GetModelBySubmission(ctx context.Context, tenantID, submissionID string) (anomaly.ModelRecord, bool, error) {
	m, err := scanAnomalyModel(r.db.QueryRow(ctx, anomalyModelBySubmissionSQL, tenantID, submissionID))
	if errors.Is(err, pgx.ErrNoRows) {
		return m, false, nil
	}
	return m, err == nil, err
}

func (r AnomalyRegistry) GetModel(ctx context.Context, tenantID, id string) (anomaly.ModelRecord, error) {
	m, err := scanAnomalyModel(r.db.QueryRow(ctx, `SELECT `+anomalyModelColumns+` FROM core.anomaly_models m
		WHERE m.tenant_id = $1 AND m.id = $2`, tenantID, id))
	if errors.Is(err, pgx.ErrNoRows) {
		return m, anomaly.NotFound("model not found")
	}
	return m, err
}

func (r AnomalyRegistry) ListSignals(ctx context.Context, tenantID string, openOnly bool, page ports.AnomalyPage) ([]anomaly.Signal, string, error) {
	after, err := decodeAnomalyCursor(page.After, 2)
	if err != nil {
		return nil, "", err
	}
	at := time.Date(9999, 1, 1, 0, 0, 0, 0, time.UTC)
	id := "ffffffff-ffff-ffff-ffff-ffffffffffff"
	if after != nil {
		if at, err = time.Parse(time.RFC3339Nano, after[0]); err != nil {
			return nil, "", anomaly.Invalid("cursor is malformed")
		}
		id = after[1]
	}
	limit := anomalyLimit(page)
	rows, err := r.db.Query(ctx, anomalyListSignalsSQL, tenantID, at, id, openOnly, limit+1)
	if err != nil {
		return nil, "", err
	}
	items, err := collectRows(rows, scanAnomalySignal)
	if err != nil {
		return nil, "", err
	}
	next := ""
	if len(items) > limit {
		items = items[:limit]
		last := items[limit-1]
		next = encodeAnomalyCursor(last.LastSeenAt.UTC().Format(time.RFC3339Nano), last.ID)
	}
	return items, next, nil
}

// UpsertSignals records signal occurrences, one statement per (deduplicated)
// event in one batch; an open signal is updated in place.
func (r AnomalyRegistry) UpsertSignals(ctx context.Context, events []anomaly.SignalEvent) error {
	if len(events) == 0 {
		return nil
	}
	batch := &pgx.Batch{}
	for _, e := range events {
		detail, err := json.Marshal(e.Detail)
		if err != nil {
			return err
		}
		if e.Detail == nil {
			detail = []byte("{}")
		}
		batch.Queue(`
			INSERT INTO core.anomaly_signals (tenant_id, id, kind, subject_type, subject_id, model_revision, detail,
			  first_seen_at, last_seen_at, occurrences)
			VALUES ($1, gen_random_uuid(), $2, $3, $4, $5, $6, $7, $7, 1)
			ON CONFLICT (tenant_id, kind, subject_id, model_revision) WHERE resolved_at IS NULL
			DO UPDATE SET last_seen_at = GREATEST(core.anomaly_signals.last_seen_at, EXCLUDED.last_seen_at),
			  occurrences = core.anomaly_signals.occurrences + 1, detail = EXCLUDED.detail`,
			e.TenantID, e.Kind, e.SubjectType, e.SubjectID, e.ModelRevision, detail, e.At)
	}
	return r.db.SendBatch(ctx, batch).Close()
}

// featureLogSavepoint isolates the feature-log insert inside the decision
// transaction.
const featureLogSavepoint = "anomaly_feature_log"

// WriteFeatureLog inserts the decision's vectors (at most
// anomaly.MaxActiveFeatureSetVersions rows) on the decision transaction,
// under a savepoint, so a failed insert rolls back only these rows and the
// decision still commits (see ports.AnomalyFeatureLogWriter).
//
// SAVEPOINT, INSERT and RELEASE are sent as one pipelined batch: one round
// trip, the same as the bare INSERT. Only a failure costs a second round
// trip (ROLLBACK TO SAVEPOINT and RELEASE, one simple-protocol message).
func (r AnomalyRegistry) WriteFeatureLog(ctx context.Context, tx pgx.Tx, rows []anomaly.LogRow) error {
	if len(rows) == 0 {
		return nil
	}
	sql, args := anomalyFeatureLogInsert(rows)
	batch := &pgx.Batch{}
	batch.Queue("SAVEPOINT " + featureLogSavepoint)
	batch.Queue(sql, args...)
	batch.Queue("RELEASE SAVEPOINT " + featureLogSavepoint)
	writeErr := tx.SendBatch(ctx, batch).Close()
	if writeErr == nil {
		return nil
	}
	// Rolling back to the savepoint undoes the insert (also when only the
	// RELEASE failed). If it fails, the savepoint was never established or
	// the connection is unusable: the decision transaction cannot continue.
	if _, err := tx.Exec(ctx, "ROLLBACK TO SAVEPOINT "+featureLogSavepoint+"; RELEASE SAVEPOINT "+featureLogSavepoint); err != nil {
		return fmt.Errorf("feature log insert failed (%v) and its savepoint could not be restored: %w", writeErr, err)
	}
	return &ports.FeatureLogWriteError{Err: writeErr}
}

// WriteAnomalyFeatureLog is the statement behind WriteFeatureLog, without
// the savepoint (test fixtures and the decision-cost measurement).
func WriteAnomalyFeatureLog(ctx context.Context, q queryable, rows []anomaly.LogRow) error {
	if len(rows) == 0 {
		return nil
	}
	sql, args := anomalyFeatureLogInsert(rows)
	_, err := q.Exec(ctx, sql, args...)
	return err
}

func anomalyFeatureLogInsert(rows []anomaly.LogRow) (string, []any) {
	args := make([]any, 0, len(rows)*8)
	for _, row := range rows {
		args = append(args, row.TenantID, row.FeatureSetVersionID, row.EvaluatedAt, row.DecisionID, row.ObjectType, row.ObjectID, row.ModelRevision, row.Values)
	}
	return anomalyFeatureLogInsertSQL(len(rows)), args
}

// anomalyFeatureLogInsertSQL is the multi-row INSERT for n vectors (n is at
// most the number of active versions of an object type).
func anomalyFeatureLogInsertSQL(n int) string {
	var b strings.Builder
	b.WriteString(`INSERT INTO core.anomaly_feature_log (tenant_id, feature_set_version_id, evaluated_at, decision_id, object_type, object_id, model_revision, feature_values) VALUES `)
	for i := 0; i < n; i++ {
		if i > 0 {
			b.WriteString(", ")
		}
		k := i * 8
		fmt.Fprintf(&b, "($%d, $%d, $%d, $%d, $%d, $%d, $%d, $%d::float8[])", k+1, k+2, k+3, k+4, k+5, k+6, k+7, k+8)
	}
	return b.String()
}

// --- mutation side ------------------------------------------------------

// InTx binds the mutation side to a transaction.
func (r AnomalyRegistry) InTx(tx pgx.Tx) ports.AnomalyRegistryTx { return anomalyRegistryTx{q: tx} }

type anomalyRegistryTx struct{ q queryable }

func (t anomalyRegistryTx) BumpGeneration(ctx context.Context, tenantID string, at time.Time) (int64, error) {
	var g int64
	err := t.q.QueryRow(ctx, `
		INSERT INTO core.anomaly_registry_state (tenant_id, generation, updated_at) VALUES ($1, 1, $2)
		ON CONFLICT (tenant_id) DO UPDATE SET generation = core.anomaly_registry_state.generation + 1, updated_at = EXCLUDED.updated_at
		RETURNING generation`, tenantID, at).Scan(&g)
	return g, err
}

func (t anomalyRegistryTx) GetFeatureSetByNameForUpdate(ctx context.Context, tenantID, name string) (anomaly.FeatureSet, bool, error) {
	s, err := scanAnomalyFeatureSet(t.q.QueryRow(ctx, `SELECT `+anomalyFeatureSetColumns+` FROM core.anomaly_feature_sets
		WHERE tenant_id = $1 AND name = $2 FOR UPDATE`, tenantID, name))
	if errors.Is(err, pgx.ErrNoRows) {
		return s, false, nil
	}
	return s, err == nil, err
}

// GetFeatureSetForUpdate locks a feature set by id (primary key).
func (t anomalyRegistryTx) GetFeatureSetForUpdate(ctx context.Context, tenantID, id string) (anomaly.FeatureSet, error) {
	s, err := scanAnomalyFeatureSet(t.q.QueryRow(ctx, `SELECT `+anomalyFeatureSetColumns+` FROM core.anomaly_feature_sets
		WHERE tenant_id = $1 AND id = $2 FOR UPDATE`, tenantID, id))
	if errors.Is(err, pgx.ErrNoRows) {
		return s, anomaly.NotFound("feature set not found")
	}
	return s, err
}

// FeatureSetNameTaken reports whether another feature set of the tenant has
// name (unique index anomaly_feature_sets_name_key).
func (t anomalyRegistryTx) FeatureSetNameTaken(ctx context.Context, tenantID, name, exceptID string) (bool, error) {
	var taken bool
	err := t.q.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM core.anomaly_feature_sets WHERE tenant_id = $1 AND name = $2 AND id <> $3)`,
		tenantID, name, exceptID).Scan(&taken)
	return taken, err
}

// UpdateFeatureSetMetadata stores a new name and description at revision
// (the caller holds the row lock and checked the expected revision) and
// appends its audit event in the same transaction.
func (t anomalyRegistryTx) UpdateFeatureSetMetadata(ctx context.Context, s anomaly.FeatureSet, e anomaly.FeatureSetEvent) error {
	tag, err := t.q.Exec(ctx, `UPDATE core.anomaly_feature_sets SET name = $3, description = $4, revision = $5, updated_at = $6, updated_by = $7
		WHERE tenant_id = $1 AND id = $2 AND revision = $5 - 1`, s.TenantID, s.ID, s.Name, nullableEmptyString(s.Description), s.Revision,
		s.UpdatedAt, s.UpdatedBy)
	if err != nil {
		return err
	}
	if tag.RowsAffected() != 1 {
		return anomaly.Conflict("feature set revision changed concurrently")
	}
	_, err = t.q.Exec(ctx, `INSERT INTO core.anomaly_feature_set_events (tenant_id, feature_set_id, revision, action, previous_name, name,
		previous_description, description, actor_type, actor_id, reason, created_at) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12)`,
		e.TenantID, e.FeatureSetID, e.Revision, e.Action, e.PreviousName, e.Name, nullableEmptyString(e.PreviousDescription),
		nullableEmptyString(e.Description), e.ActorType, e.ActorID, nullableEmptyString(e.Reason), e.CreatedAt)
	return err
}

func (t anomalyRegistryTx) InsertFeatureSet(ctx context.Context, s anomaly.FeatureSet) error {
	_, err := t.q.Exec(ctx, `INSERT INTO core.anomaly_feature_sets (tenant_id, id, name, object_type, description, latest_version, created_at, created_by)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8)`, s.TenantID, s.ID, s.Name, s.ObjectType, nullableEmptyString(s.Description), s.LatestVersion, s.CreatedAt, s.CreatedBy)
	return err
}

func (t anomalyRegistryTx) SetFeatureSetLatestVersion(ctx context.Context, tenantID, id string, version int) error {
	_, err := t.q.Exec(ctx, `UPDATE core.anomaly_feature_sets SET latest_version = $3 WHERE tenant_id = $1 AND id = $2`, tenantID, id, version)
	return err
}

func (t anomalyRegistryTx) FindVersionByHash(ctx context.Context, tenantID, featureSetID, hash string) (anomaly.FeatureSetVersion, bool, error) {
	// The service caps a set at service.MaxFeatureSetVersions (1000)
	// versions, so this reads at most that many rows of one set through the
	// (tenant_id, feature_set_id, version) unique index (authoring path only).
	v, err := scanAnomalyVersion(t.q.QueryRow(ctx, `SELECT `+anomalyVersionColumns+` FROM `+anomalyVersionFrom+`
		WHERE v.tenant_id = $1 AND v.feature_set_id = $2 AND v.content_hash = $3 ORDER BY v.version DESC LIMIT 1`, tenantID, featureSetID, hash))
	if errors.Is(err, pgx.ErrNoRows) {
		return v, false, nil
	}
	if err != nil {
		return v, false, err
	}
	items := []anomaly.FeatureSetVersion{v}
	if err := loadAnomalyBindings(ctx, t.q, tenantID, items); err != nil {
		return v, false, err
	}
	return items[0], true, nil
}

func (t anomalyRegistryTx) CountActiveVersions(ctx context.Context, tenantID, objectType string) (int, error) {
	var n int
	err := t.q.QueryRow(ctx, `SELECT count(*) FROM core.anomaly_feature_set_versions
		WHERE tenant_id = $1 AND object_type = $2 AND status IN ('collecting', 'serving')`, tenantID, objectType).Scan(&n)
	return n, err
}

func (t anomalyRegistryTx) InsertFeatureSetVersion(ctx context.Context, v anomaly.FeatureSetVersion) error {
	features, err := json.Marshal(v.Features)
	if err != nil {
		return err
	}
	_, err = t.q.Exec(ctx, `INSERT INTO core.anomaly_feature_set_versions (tenant_id, id, feature_set_id, version, object_type,
		model_revision, features, input_names, content_hash, status, status_reason, status_changed_at, status_changed_by, created_at, created_by,
		description)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15, $16)`,
		v.TenantID, v.ID, v.FeatureSetID, v.Version, v.ObjectType, v.ModelRevision, features, v.InputNames, v.ContentHash,
		v.Status, nullableEmptyString(v.StatusReason), v.StatusChangedAt, v.StatusChangedBy, v.CreatedAt, v.CreatedBy,
		nullableEmptyString(v.Description))
	return err
}

func (t anomalyRegistryTx) InsertBinding(ctx context.Context, b anomaly.Binding) (bool, error) {
	tag, err := t.q.Exec(ctx, `INSERT INTO core.anomaly_feature_set_bindings (tenant_id, feature_set_version_id, model_revision, source, validated_at, validated_by)
		VALUES ($1, $2, $3, $4, $5, $6) ON CONFLICT DO NOTHING`, b.TenantID, b.FeatureSetVersionID, b.ModelRevision, b.Source, b.ValidatedAt, b.ValidatedBy)
	return tag.RowsAffected() == 1, err
}

func (t anomalyRegistryTx) GetFeatureSetVersionForUpdate(ctx context.Context, tenantID, id string) (anomaly.FeatureSetVersion, error) {
	v, err := scanAnomalyVersion(t.q.QueryRow(ctx, `SELECT `+anomalyVersionColumns+` FROM `+anomalyVersionFrom+`
		WHERE v.tenant_id = $1 AND v.id = $2 FOR UPDATE OF v`, tenantID, id))
	if errors.Is(err, pgx.ErrNoRows) {
		return v, anomaly.NotFound("feature set version not found")
	}
	if err != nil {
		return v, err
	}
	items := []anomaly.FeatureSetVersion{v}
	if err := loadAnomalyBindings(ctx, t.q, tenantID, items); err != nil {
		return v, err
	}
	return items[0], nil
}

func (t anomalyRegistryTx) SetFeatureSetVersionStatus(ctx context.Context, tenantID, id, status, reason, actor string, at time.Time) error {
	_, err := t.q.Exec(ctx, `UPDATE core.anomaly_feature_set_versions SET status = $3, status_reason = $4, status_changed_at = $5, status_changed_by = $6
		WHERE tenant_id = $1 AND id = $2`, tenantID, id, status, nullableEmptyString(reason), at, actor)
	return err
}

func (t anomalyRegistryTx) InsertAlias(ctx context.Context, a anomaly.Alias) error {
	var n int
	if err := t.q.QueryRow(ctx, `SELECT count(*) FROM core.anomaly_aliases WHERE tenant_id = $1`, a.TenantID).Scan(&n); err != nil {
		return err
	}
	if n >= MaxAnomalyAliasesPerTenant {
		return anomaly.Conflict("a tenant may have at most %d aliases", MaxAnomalyAliasesPerTenant)
	}
	_, err := t.q.Exec(ctx, `INSERT INTO core.anomaly_aliases (tenant_id, id, name, object_type, description, active_model_id, revision, created_at, created_by, updated_at, feature_set_id)
		VALUES ($1, $2, $3, $4, $5, NULL, $6, $7, $8, $7, $9)`, a.TenantID, a.ID, a.Name, a.ObjectType, nullableEmptyString(a.Description), a.Revision, a.CreatedAt, a.CreatedBy,
		nullableEmptyString(a.FeatureSetID))
	return err
}

func (t anomalyRegistryTx) GetAliasByNameForUpdate(ctx context.Context, tenantID, name string) (anomaly.Alias, bool, error) {
	a, err := scanAnomalyAlias(t.q.QueryRow(ctx, `SELECT `+anomalyAliasColumns+` FROM core.anomaly_aliases
		WHERE tenant_id = $1 AND name = $2 FOR UPDATE`, tenantID, name))
	if errors.Is(err, pgx.ErrNoRows) {
		return a, false, nil
	}
	return a, err == nil, err
}

func (t anomalyRegistryTx) SetAliasPointer(ctx context.Context, tenantID, id, activeModelID string, revision int64, at time.Time) error {
	_, err := t.q.Exec(ctx, `UPDATE core.anomaly_aliases SET active_model_id = $3, revision = $4, updated_at = $5 WHERE tenant_id = $1 AND id = $2`,
		tenantID, id, nullableEmptyString(activeModelID), revision, at)
	return err
}

func (t anomalyRegistryTx) InsertAliasEvent(ctx context.Context, e anomaly.AliasEvent) error {
	_, err := t.q.Exec(ctx, `INSERT INTO core.anomaly_alias_events (tenant_id, id, alias_id, revision, action, from_model_id, to_model_id,
		approval_id, actor_type, actor_id, reason, created_at) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12)`,
		e.TenantID, e.ID, e.AliasID, e.Revision, e.Action, nullableEmptyString(e.FromModelID), nullableEmptyString(e.ToModelID),
		nullableEmptyString(e.ApprovalID), e.ActorType, e.ActorID, nullableEmptyString(e.Reason), e.CreatedAt)
	return err
}

func (t anomalyRegistryTx) LatestAliasEvents(ctx context.Context, tenantID, aliasID string, limit int) ([]anomaly.AliasEvent, error) {
	rows, err := t.q.Query(ctx, `SELECT `+anomalyEventColumns+` FROM core.anomaly_alias_events
		WHERE tenant_id = $1 AND alias_id = $2 ORDER BY revision DESC LIMIT $3`, tenantID, aliasID, limit)
	if err != nil {
		return nil, err
	}
	return collectRows(rows, scanAnomalyEvent)
}

func (t anomalyRegistryTx) GetModelsForUpdate(ctx context.Context, tenantID string, ids []string) (map[string]anomaly.ModelRecord, error) {
	sorted := slices.Clone(ids)
	slices.Sort(sorted)
	sorted = slices.Compact(sorted)
	out := make(map[string]anomaly.ModelRecord, len(sorted))
	if len(sorted) == 0 {
		return out, nil
	}
	rows, err := t.q.Query(ctx, `SELECT `+anomalyModelColumns+` FROM core.anomaly_models m
		WHERE m.tenant_id = $1 AND m.id = ANY($2::uuid[]) ORDER BY m.id FOR UPDATE`, tenantID, sorted)
	if err != nil {
		return nil, err
	}
	items, err := collectRows(rows, func(row pgx.Row) (anomaly.ModelRecord, error) { return scanAnomalyModel(row) })
	if err != nil {
		return nil, err
	}
	for _, m := range items {
		out[m.ID] = m
	}
	return out, nil
}

func (t anomalyRegistryTx) GetModelBySubmission(ctx context.Context, tenantID, submissionID string) (anomaly.ModelRecord, bool, error) {
	m, err := scanAnomalyModel(t.q.QueryRow(ctx, anomalyModelBySubmissionSQL, tenantID, submissionID))
	if errors.Is(err, pgx.ErrNoRows) {
		return m, false, nil
	}
	return m, err == nil, err
}

// GetAcceptedModelOfTrainingRequest returns the training request's accepted
// model (at most one exists: unique partial index). The caller holds the
// request row lock, which serializes every submission for the request.
func (t anomalyRegistryTx) GetAcceptedModelOfTrainingRequest(ctx context.Context, tenantID, requestID string) (anomaly.ModelRecord, bool, error) {
	m, err := scanAnomalyModel(t.q.QueryRow(ctx, anomalyAcceptedModelOfRequestSQL, tenantID, requestID))
	if errors.Is(err, pgx.ErrNoRows) {
		return m, false, nil
	}
	return m, err == nil, err
}

func (t anomalyRegistryTx) InsertModel(ctx context.Context, m anomaly.ModelRecord) error {
	_, err := t.q.Exec(ctx, `INSERT INTO core.anomaly_models (tenant_id, id, feature_set_version_id, family, format, artifact, artifact_bytes,
		checksum, submission_id, training_request_id, training_metadata, num_trees, num_inputs, num_nodes, parity_vectors, parity_result,
		status, status_reason, shadow_alias_id, submitted_at, submitted_by, status_changed_at, status_changed_by, approximate, shadow_skip_reason)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15, $16, $17, $18, $21, $19, $20, $19, $20, $22, $23)`,
		m.TenantID, m.ID, m.FeatureSetVersionID, m.Family, m.Format, m.Artifact, len(m.Artifact), m.Checksum, m.SubmissionID,
		nullableEmptyString(m.TrainingRequestID), []byte(m.TrainingMetadata), m.NumTrees, m.NumInputs, m.NumNodes, m.ParityVectors,
		[]byte(m.ParityResult), m.Status, nullableEmptyString(m.StatusReason), m.SubmittedAt, m.SubmittedBy, nullableEmptyString(m.ShadowAliasID), m.Approximate,
		nullableEmptyString(m.ShadowSkipReason))
	return err
}

func (t anomalyRegistryTx) SetModelStatus(ctx context.Context, tenantID, id, status, reason, actor string, at time.Time) error {
	// Leaving shadow clears the alias link (anomaly_models_shadow_check).
	_, err := t.q.Exec(ctx, `UPDATE core.anomaly_models SET status = $3, status_reason = $4, status_changed_at = $5, status_changed_by = $6,
		shadow_alias_id = CASE WHEN $3 = 'shadow' THEN shadow_alias_id ELSE NULL END
		WHERE tenant_id = $1 AND id = $2`, tenantID, id, status, nullableEmptyString(reason), at, actor)
	return err
}

const anomalyApprovalColumns = `tenant_id::text, id::text, alias_id::text, model_id::text, coalesce(previous_model_id::text,''), reason, status,
  comparison, requested_at, requested_by, decided_at, coalesce(decided_by,''), coalesce(decision_note,''), coalesce(decision_reason,'')`

func scanAnomalyApproval(row pgx.Row) (anomaly.Approval, error) {
	var a anomaly.Approval
	var comparison []byte
	err := row.Scan(&a.TenantID, &a.ID, &a.AliasID, &a.ModelID, &a.PreviousModelID, &a.Reason, &a.Status, &comparison,
		&a.RequestedAt, &a.RequestedBy, &a.DecidedAt, &a.DecidedBy, &a.DecisionNote, &a.DecisionReason)
	a.Comparison = comparison
	return a, err
}

func (t anomalyRegistryTx) GetOpenApprovalForUpdate(ctx context.Context, tenantID, aliasID string) (anomaly.Approval, bool, error) {
	a, err := scanAnomalyApproval(t.q.QueryRow(ctx, `SELECT `+anomalyApprovalColumns+` FROM core.anomaly_promotion_approvals
		WHERE tenant_id = $1 AND alias_id = $2 AND status = 'requested' FOR UPDATE`, tenantID, aliasID))
	if errors.Is(err, pgx.ErrNoRows) {
		return a, false, nil
	}
	return a, err == nil, err
}

func (t anomalyRegistryTx) InsertApproval(ctx context.Context, a anomaly.Approval) error {
	var comparison []byte
	if len(a.Comparison) > 0 {
		comparison = a.Comparison
	}
	_, err := t.q.Exec(ctx, `INSERT INTO core.anomaly_promotion_approvals (tenant_id, id, alias_id, model_id, previous_model_id, reason, status,
		comparison, requested_at, requested_by, decided_at, decided_by, decision_note)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13)`,
		a.TenantID, a.ID, a.AliasID, a.ModelID, nullableEmptyString(a.PreviousModelID), a.Reason, a.Status, comparison,
		a.RequestedAt, a.RequestedBy, a.DecidedAt, nullableEmptyString(a.DecidedBy), nullableEmptyString(a.DecisionNote))
	return err
}

func (t anomalyRegistryTx) DecideApproval(ctx context.Context, tenantID, id, status, decidedBy, note string, at time.Time) error {
	_, err := t.q.Exec(ctx, `UPDATE core.anomaly_promotion_approvals SET status = $3, decided_at = $4, decided_by = $5, decision_note = $6
		WHERE tenant_id = $1 AND id = $2`, tenantID, id, status, at, nullableEmptyString(decidedBy), nullableEmptyString(note))
	return err
}

func (t anomalyRegistryTx) ResolveSignal(ctx context.Context, tenantID, id, actor string, at time.Time) (bool, error) {
	tag, err := t.q.Exec(ctx, `UPDATE core.anomaly_signals SET resolved_at = $3, resolved_by = $4
		WHERE tenant_id = $1 AND id = $2 AND resolved_at IS NULL`, tenantID, id, at, actor)
	return tag.RowsAffected() == 1, err
}
