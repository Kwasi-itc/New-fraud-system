package postgres

import (
	"context"
	"errors"
	"log/slog"
	"sort"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Kwasi-itc/New-fraud-system/backend/ingestion-service/internal/domain/ingestion"
)

var (
	// ErrEquivalentDefinitionExists is returned when an active profile with
	// the same (table, entity, time, value, partition) already exists.
	ErrEquivalentDefinitionExists = errors.New("an active profile with the same fields already exists")
	// ErrRollupTableCapExceeded is returned when the per-table definition cap
	// would be exceeded (each definition adds delta writes to every ingest).
	ErrRollupTableCapExceeded = errors.New("per-table rollup definition cap exceeded")
)

const (
	DefaultProfileRefreshBatchSize = 200
	ProfileFullSweepInterval       = 24 * time.Hour
)

// ProfileWithRollup is a profile definition together with its rollup definition.
type ProfileWithRollup struct {
	Profile ingestion.ProfileDefinition `json:"profile"`
	Rollup  ingestion.RollupDefinition  `json:"rollup"`
}

type ProfileRepository struct {
	pool *pgxpool.Pool
}

func NewProfileRepository(pool *pgxpool.Pool) ProfileRepository {
	return ProfileRepository{pool: pool}
}

// CreateProfileInput describes a new profile. Entity is the profile-purpose
// rollup definition (group field = entity field); when Settings.SegmentField
// is set a peer-group definition grouped by the segment field is created too.
type CreateProfileInput struct {
	Settings    ingestion.ProfileDefinition
	Entity      ingestion.RollupDefinition
	MaxPerTable int
	Now         time.Time
	// Idempotency, when set, claims an Idempotency-Key in the create's
	// transaction (definition_idempotency.go). A claimed key returns
	// *DefinitionIdempotentReplay or ErrDefinitionIdempotencyKeyReused.
	Idempotency *DefinitionIdempotency
}

// CreateProfile creates (or re-activates a disabled) profile in one short
// transaction. Creations for the same table are serialised with a
// transaction-scoped advisory lock so the per-table cap cannot be raced.
func (r ProfileRepository) CreateProfile(ctx context.Context, in CreateProfileInput) ([]ProfileWithRollup, error) {
	if err := in.Settings.Validate(); err != nil {
		return nil, err
	}
	now := in.Now
	if now.IsZero() {
		now = time.Now().UTC()
	}
	tx, err := r.pool.BeginTx(ctx, pgx.TxOptions{})
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(context.Background()) }()

	// Lock order: the idempotency key, then the table.
	if err := beginDefinitionIdempotencyTx(ctx, tx, in.Entity.TenantID, in.Idempotency, now); err != nil {
		return nil, err
	}
	if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtext('rollup_definitions:' || $1::text || ':' || $2::text))`,
		in.Entity.TenantID, in.Entity.TableName); err != nil {
		return nil, err
	}

	wanted := 1
	if in.Settings.SegmentField != "" {
		wanted = 2
	}
	var active int
	if err := tx.QueryRow(ctx, `
		SELECT COUNT(*) FROM core_ingestion.rollup_definitions
		WHERE tenant_id = $1 AND table_name = $2 AND status <> 'disabled'`,
		in.Entity.TenantID, in.Entity.TableName).Scan(&active); err != nil {
		return nil, err
	}
	if in.MaxPerTable > 0 && active+wanted > in.MaxPerTable {
		return nil, ErrRollupTableCapExceeded
	}

	entityRollup := in.Entity
	entityRollup.Purpose = ingestion.RollupPurposeProfile
	entityRollup.Status = ingestion.RollupStatusCapturing
	entityRollup.CreatedAt = now
	entitySettings := in.Settings
	entitySettings.Scope = ingestion.ProfileScopeEntity
	entitySettings.EntityDefinitionID = nil

	out := make([]ProfileWithRollup, 0, wanted)
	created, err := createProfileDefinitionTx(ctx, tx, entityRollup, entitySettings, now)
	if err != nil {
		return nil, err
	}
	out = append(out, created)

	if in.Settings.SegmentField != "" {
		peerRollup := entityRollup
		peerRollup.ID = uuid.NewString()
		peerRollup.GroupField = in.Settings.SegmentField
		peerSettings := in.Settings
		peerSettings.Scope = ingestion.ProfileScopePeerGroup
		entityID := created.Rollup.ID
		peerSettings.EntityDefinitionID = &entityID
		peerSettings.SegmentField = ""
		peer, err := createProfileDefinitionTx(ctx, tx, peerRollup, peerSettings, now)
		if err != nil {
			return nil, err
		}
		out = append(out, peer)
	}
	if err := recordDefinitionIdempotencyTx(ctx, tx, in.Entity.TenantID, in.Idempotency, out, now); err != nil {
		return nil, err
	}
	if err := tx.Commit(ctx); err != nil {
		if isUniqueViolation(err) {
			return nil, ErrDefinitionNameTaken
		}
		return nil, err
	}
	return out, nil
}

func createProfileDefinitionTx(ctx context.Context, tx pgx.Tx, rollup ingestion.RollupDefinition, settings ingestion.ProfileDefinition, now time.Time) (ProfileWithRollup, error) {
	var existingStatus string
	err := tx.QueryRow(ctx, `
		SELECT status FROM core_ingestion.rollup_definitions
		WHERE tenant_id = $1 AND table_name = $2 AND group_field = $3 AND time_field = $4
			AND value_field = $5 AND purpose = 'profile' AND partition_field = $6
		FOR UPDATE`,
		rollup.TenantID, rollup.TableName, rollup.GroupField, rollup.TimeField, rollup.ValueField, rollup.PartitionField,
	).Scan(&existingStatus)
	switch {
	case err == nil && existingStatus != string(ingestion.RollupStatusDisabled):
		return ProfileWithRollup{}, ErrEquivalentDefinitionExists
	case err != nil && !errors.Is(err, pgx.ErrNoRows):
		return ProfileWithRollup{}, err
	}

	// Re-activation of a disabled identity resets it to 'capturing'; the
	// backfill pass then rebuilds its buckets and histograms from scratch.
	def, err := upsertRollupDefinition(ctx, tx, rollup)
	if err != nil {
		return ProfileWithRollup{}, err
	}
	settings.TenantID = def.TenantID
	settings.DefinitionID = def.ID
	p, err := scanProfileDefinition(tx.QueryRow(ctx, `
		INSERT INTO core_ingestion.profile_definitions (
			tenant_id, definition_id, name, scope, entity_definition_id, segment_field,
			value_window_days, hourly_window_days, cap_quantile, min_samples, created_at, updated_at
		) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $11)
		ON CONFLICT (tenant_id, definition_id) DO UPDATE SET
			name = EXCLUDED.name,
			scope = EXCLUDED.scope,
			entity_definition_id = EXCLUDED.entity_definition_id,
			segment_field = EXCLUDED.segment_field,
			value_window_days = EXCLUDED.value_window_days,
			hourly_window_days = EXCLUDED.hourly_window_days,
			cap_quantile = EXCLUDED.cap_quantile,
			min_samples = EXCLUDED.min_samples,
			last_refreshed_at = NULL,
			last_full_sweep_at = NULL,
			updated_at = EXCLUDED.updated_at
		RETURNING `+profileDefinitionColumns,
		settings.TenantID, settings.DefinitionID, settings.Name, string(settings.Scope), settings.EntityDefinitionID,
		settings.SegmentField, settings.ValueWindowDays, settings.HourlyWindowDays, settings.CapQuantile, settings.MinSamples, now))
	if isUniqueViolation(err) {
		return ProfileWithRollup{}, ErrDefinitionNameTaken
	}
	if err != nil {
		return ProfileWithRollup{}, err
	}
	return ProfileWithRollup{Profile: p, Rollup: def}, nil
}

const profileDefinitionColumns = `tenant_id, definition_id, name, scope, entity_definition_id, segment_field,
	value_window_days, hourly_window_days, cap_quantile, min_samples, last_refreshed_at, last_full_sweep_at,
	created_at, updated_at`

func scanProfileDefinition(row pgx.Row) (ingestion.ProfileDefinition, error) {
	var p ingestion.ProfileDefinition
	var scope string
	err := row.Scan(&p.TenantID, &p.DefinitionID, &p.Name, &scope, &p.EntityDefinitionID, &p.SegmentField,
		&p.ValueWindowDays, &p.HourlyWindowDays, &p.CapQuantile, &p.MinSamples, &p.LastRefreshedAt, &p.LastFullSweepAt,
		&p.CreatedAt, &p.UpdatedAt)
	p.Scope = ingestion.ProfileScope(scope)
	return p, err
}

const profileJoinSelect = `
	SELECT pd.tenant_id, pd.definition_id, pd.name, pd.scope, pd.entity_definition_id, pd.segment_field,
		pd.value_window_days, pd.hourly_window_days, pd.cap_quantile, pd.min_samples, pd.last_refreshed_at, pd.last_full_sweep_at,
		pd.created_at, pd.updated_at,
		rd.tenant_id, rd.id, rd.table_name, rd.group_field, rd.time_field, rd.value_field,
		rd.value_type, rd.purpose, rd.partition_field, rd.model_version, rd.status, rd.backfill_snapshot::text, rd.created_at, rd.updated_at,
		rd.backfill_run_id, rd.backfill_started_at, rd.backfill_updated_at, rd.backfill_completed_at,
		rd.backfill_rows_scanned, rd.backfill_rows_estimate, rd.backfill_chunks
	FROM core_ingestion.profile_definitions pd
	JOIN core_ingestion.rollup_definitions rd ON rd.tenant_id = pd.tenant_id AND rd.id = pd.definition_id`

func scanProfileWithRollup(row pgx.Row) (ProfileWithRollup, error) {
	var out ProfileWithRollup
	var scope, valueType, purpose, status string
	var progress rollupBackfillProgressScan
	p := &out.Profile
	d := &out.Rollup
	dest := append([]any{&p.TenantID, &p.DefinitionID, &p.Name, &scope, &p.EntityDefinitionID, &p.SegmentField,
		&p.ValueWindowDays, &p.HourlyWindowDays, &p.CapQuantile, &p.MinSamples, &p.LastRefreshedAt, &p.LastFullSweepAt,
		&p.CreatedAt, &p.UpdatedAt,
		&d.TenantID, &d.ID, &d.TableName, &d.GroupField, &d.TimeField, &d.ValueField,
		&valueType, &purpose, &d.PartitionField, &d.ModelVersion, &status, &d.BackfillSnapshot, &d.CreatedAt, &d.UpdatedAt},
		progress.dest()...)
	err := row.Scan(dest...)
	d.Backfill = progress.progress()
	p.Scope = ingestion.ProfileScope(scope)
	d.ValueType = ingestion.RollupValueType(valueType)
	d.Purpose = ingestion.RollupPurpose(purpose)
	d.Status = ingestion.RollupStatus(status)
	return out, err
}

func (r ProfileRepository) list(ctx context.Context, stmt string, args ...any) ([]ProfileWithRollup, error) {
	rows, err := r.pool.Query(ctx, stmt, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []ProfileWithRollup
	for rows.Next() {
		p, err := scanProfileWithRollup(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

// ProfileListCursor is the keyset position of a profile list page: the last
// returned (name, scope).
type ProfileListCursor struct {
	Name  string `json:"n"`
	Scope string `json:"s"`
}

// ProfileListPageSQL reads one page of a tenant's profiles in (name, scope)
// order after an optional cursor; the unique (tenant_id, name, scope) index
// serves it.
const ProfileListPageSQL = profileJoinSelect + `
	WHERE pd.tenant_id = $1 AND ($2::text IS NULL OR (pd.name, pd.scope) > ($2::text, $3::text))
	ORDER BY pd.name, pd.scope
	LIMIT $4`

// ListByTenantPage returns up to limit profiles after the cursor and the
// cursor of the next page (nil on the last page).
func (r ProfileRepository) ListByTenantPage(ctx context.Context, tenantID string, after *ProfileListCursor, limit int) ([]ProfileWithRollup, *ProfileListCursor, error) {
	var name, scope *string
	if after != nil {
		name, scope = &after.Name, &after.Scope
	}
	out, err := r.list(ctx, ProfileListPageSQL, tenantID, name, scope, limit+1)
	if err != nil {
		return nil, nil, err
	}
	if len(out) <= limit {
		return out, nil, nil
	}
	out = out[:limit]
	last := out[limit-1].Profile
	return out, &ProfileListCursor{Name: last.Name, Scope: string(last.Scope)}, nil
}

// ListReady returns ready profile definitions of every tenant (maintenance).
func (r ProfileRepository) ListReady(ctx context.Context) ([]ProfileWithRollup, error) {
	return r.list(ctx, profileJoinSelect+` WHERE rd.status = 'ready' ORDER BY pd.tenant_id, pd.definition_id`)
}

// DisableByName disables the entity and peer-group definitions of a profile
// and returns the table name, or pgx.ErrNoRows.
func (r ProfileRepository) DisableByName(ctx context.Context, tenantID, name string) (string, error) {
	rows, err := r.pool.Query(ctx, `
		UPDATE core_ingestion.rollup_definitions rd
		SET status = 'disabled', updated_at = NOW()
		FROM core_ingestion.profile_definitions pd
		WHERE pd.tenant_id = $1 AND pd.name = $2
			AND rd.tenant_id = pd.tenant_id AND rd.id = pd.definition_id
		RETURNING rd.table_name`, tenantID, name)
	if err != nil {
		return "", err
	}
	defer rows.Close()
	table := ""
	for rows.Next() {
		if err := rows.Scan(&table); err != nil {
			return "", err
		}
	}
	if err := rows.Err(); err != nil {
		return "", err
	}
	if table == "" {
		return "", pgx.ErrNoRows
	}
	return table, nil
}

// ProfileRefreshStats summarises one refresh pass.
type ProfileRefreshStats struct {
	Definitions    int
	Recomputed     int
	Deleted        int
	Failed         int
	FullSweepsDone int
}

// RefreshProfiles recomputes, for every ready profile definition, the
// entities marked dirty by the applier, and runs a full sweep over existing
// profiles when the last one is older than ProfileFullSweepInterval (window
// expiry). Work proceeds in batches of batchSize entities: each batch is read
// in one short REPEATABLE READ read-only transaction and written in one short
// transaction with keys in primary-key order.
func RefreshProfiles(ctx context.Context, pool *pgxpool.Pool, now time.Time, batchSize int) (ProfileRefreshStats, error) {
	if batchSize <= 0 {
		batchSize = DefaultProfileRefreshBatchSize
	}
	if now.IsZero() {
		now = time.Now().UTC()
	}
	repo := NewProfileRepository(pool)
	defs, err := repo.ListReady(ctx)
	if err != nil {
		return ProfileRefreshStats{}, err
	}
	var stats ProfileRefreshStats
	for _, d := range defs {
		stats.Definitions++
		if err := refreshDirtyEntities(ctx, pool, d, now, batchSize, &stats); err != nil {
			return stats, err
		}
		if d.Profile.LastFullSweepAt == nil || now.Sub(*d.Profile.LastFullSweepAt) >= ProfileFullSweepInterval {
			if err := fullSweepProfiles(ctx, pool, d, now, batchSize, &stats); err != nil {
				return stats, err
			}
			stats.FullSweepsDone++
			if _, err := pool.Exec(ctx, `
				UPDATE core_ingestion.profile_definitions SET last_full_sweep_at = $3
				WHERE tenant_id = $1 AND definition_id = $2`, d.Profile.TenantID, d.Profile.DefinitionID, now); err != nil {
				return stats, err
			}
		}
		if _, err := pool.Exec(ctx, `
			UPDATE core_ingestion.profile_definitions SET last_refreshed_at = $3
			WHERE tenant_id = $1 AND definition_id = $2`, d.Profile.TenantID, d.Profile.DefinitionID, now); err != nil {
			return stats, err
		}
	}
	return stats, nil
}

type profileTarget struct {
	key  profileEntityKey
	mark *int64 // dirty mark observed; nil for full-sweep targets
}

func refreshDirtyEntities(ctx context.Context, pool *pgxpool.Pool, d ProfileWithRollup, now time.Time, batchSize int, stats *ProfileRefreshStats) error {
	var afterGroup, afterPartition *string
	for {
		rows, err := pool.Query(ctx, `
			SELECT group_value, partition_value, mark
			FROM core_ingestion.profile_dirty_entities
			WHERE tenant_id = $1 AND definition_id = $2
				AND ($3::text IS NULL OR (group_value, partition_value) > ($3::text, $4::text))
			ORDER BY group_value, partition_value
			LIMIT $5`, d.Profile.TenantID, d.Profile.DefinitionID, afterGroup, afterPartition, batchSize)
		if err != nil {
			return err
		}
		var targets []profileTarget
		for rows.Next() {
			var t profileTarget
			var mark int64
			if err := rows.Scan(&t.key.groupValue, &t.key.partitionValue, &mark); err != nil {
				rows.Close()
				return err
			}
			t.mark = &mark
			targets = append(targets, t)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return err
		}
		if len(targets) == 0 {
			return nil
		}
		last := targets[len(targets)-1].key
		afterGroup, afterPartition = &last.groupValue, &last.partitionValue
		if err := recomputeProfileBatch(ctx, pool, d, targets, now, stats); err != nil {
			return err
		}
		if len(targets) < batchSize {
			return nil
		}
	}
}

func fullSweepProfiles(ctx context.Context, pool *pgxpool.Pool, d ProfileWithRollup, now time.Time, batchSize int, stats *ProfileRefreshStats) error {
	var afterEntity, afterPartition *string
	for {
		rows, err := pool.Query(ctx, `
			SELECT entity_value, partition_value
			FROM core_ingestion.entity_profiles
			WHERE tenant_id = $1 AND definition_id = $2
				AND ($3::text IS NULL OR (entity_value, partition_value) > ($3::text, $4::text))
			ORDER BY entity_value, partition_value
			LIMIT $5`, d.Profile.TenantID, d.Profile.DefinitionID, afterEntity, afterPartition, batchSize)
		if err != nil {
			return err
		}
		var targets []profileTarget
		for rows.Next() {
			var t profileTarget
			if err := rows.Scan(&t.key.groupValue, &t.key.partitionValue); err != nil {
				rows.Close()
				return err
			}
			targets = append(targets, t)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return err
		}
		if len(targets) == 0 {
			return nil
		}
		last := targets[len(targets)-1].key
		afterEntity, afterPartition = &last.groupValue, &last.partitionValue
		if err := recomputeProfileBatch(ctx, pool, d, targets, now, stats); err != nil {
			return err
		}
		if len(targets) < batchSize {
			return nil
		}
	}
}

// profileBatchData is the applied rollup data for a batch of entities.
type profileBatchData struct {
	daily  map[profileEntityKey][]ingestion.ProfileDailyBucket
	hourly map[profileEntityKey][]ingestion.ProfileHourlyBucket
	hist   map[profileEntityKey][]ingestion.HistogramBinCount
	first  map[profileEntityKey]time.Time
	last   map[profileEntityKey]time.Time
}

func loadProfileBatch(ctx context.Context, tx pgx.Tx, d ProfileWithRollup, keys []profileEntityKey, now time.Time) (profileBatchData, error) {
	data := profileBatchData{
		daily:  map[profileEntityKey][]ingestion.ProfileDailyBucket{},
		hourly: map[profileEntityKey][]ingestion.ProfileHourlyBucket{},
		hist:   map[profileEntityKey][]ingestion.HistogramBinCount{},
		first:  map[profileEntityKey]time.Time{},
		last:   map[profileEntityKey]time.Time{},
	}
	groups := make([]string, len(keys))
	partitions := make([]string, len(keys))
	for i, k := range keys {
		groups[i], partitions[i] = k.groupValue, k.partitionValue
	}
	tenantID, defID := d.Rollup.TenantID, d.Rollup.ID
	valueStart, hourlyStart, _ := ingestion.ProfileWindows(now, d.Profile.ValueWindowDays, d.Profile.HourlyWindowDays)
	hourlyFrom := valueStart
	if hourlyStart.Before(hourlyFrom) {
		hourlyFrom = hourlyStart
	}

	const bucketJoin = `
		FROM core_ingestion.rollup_buckets b
		JOIN unnest($3::text[], $4::text[]) AS k(g, p) ON b.group_value = k.g AND b.partition_value = k.p
		WHERE b.tenant_id = $1 AND b.definition_id = $2`

	rows, err := tx.Query(ctx, `
		SELECT b.group_value, b.partition_value, b.bucket_start, b.rows, b.value_count, b.value_sum::text, b.value_sum_sq::text`+
		bucketJoin+` AND b.resolution = 86400 AND b.bucket_start >= $5`, tenantID, defID, groups, partitions, valueStart)
	if err != nil {
		return data, err
	}
	for rows.Next() {
		var k profileEntityKey
		var b ingestion.ProfileDailyBucket
		if err := rows.Scan(&k.groupValue, &k.partitionValue, &b.BucketStart, &b.Rows, &b.ValueCount, &b.ValueSum, &b.ValueSumSq); err != nil {
			rows.Close()
			return data, err
		}
		data.daily[k] = append(data.daily[k], b)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return data, err
	}

	rows, err = tx.Query(ctx, `
		SELECT b.group_value, b.partition_value, b.bucket_start, b.rows, b.value_sum::double precision`+
		bucketJoin+` AND b.resolution = 3600 AND b.bucket_start >= $5`, tenantID, defID, groups, partitions, hourlyFrom)
	if err != nil {
		return data, err
	}
	for rows.Next() {
		var k profileEntityKey
		var b ingestion.ProfileHourlyBucket
		if err := rows.Scan(&k.groupValue, &k.partitionValue, &b.BucketStart, &b.Rows, &b.ValueSum); err != nil {
			rows.Close()
			return data, err
		}
		data.hourly[k] = append(data.hourly[k], b)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return data, err
	}

	if d.Rollup.MaintainsHistogram() {
		rows, err = tx.Query(ctx, `
			SELECT h.group_value, h.partition_value, h.bin, SUM(h.count)::bigint
			FROM core_ingestion.rollup_histograms h
			JOIN unnest($3::text[], $4::text[]) AS k(g, p) ON h.group_value = k.g AND h.partition_value = k.p
			WHERE h.tenant_id = $1 AND h.definition_id = $2 AND h.bucket_start >= $5
			GROUP BY h.group_value, h.partition_value, h.bin`, tenantID, defID, groups, partitions, valueStart)
		if err != nil {
			return data, err
		}
		for rows.Next() {
			var k profileEntityKey
			var c ingestion.HistogramBinCount
			if err := rows.Scan(&k.groupValue, &k.partitionValue, &c.Bin, &c.Count); err != nil {
				rows.Close()
				return data, err
			}
			data.hist[k] = append(data.hist[k], c)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return data, err
		}
	}

	// First activity: earliest non-empty day bucket (3-year retention). Last
	// activity: latest non-empty 15-minute bucket, else latest day bucket.
	rows, err = tx.Query(ctx, `
		SELECT b.group_value, b.partition_value, MIN(b.bucket_start), MAX(b.bucket_start)`+
		bucketJoin+` AND b.resolution = 86400 AND b.rows > 0
		GROUP BY b.group_value, b.partition_value`, tenantID, defID, groups, partitions)
	if err != nil {
		return data, err
	}
	for rows.Next() {
		var k profileEntityKey
		var first, last time.Time
		if err := rows.Scan(&k.groupValue, &k.partitionValue, &first, &last); err != nil {
			rows.Close()
			return data, err
		}
		data.first[k] = first
		data.last[k] = last
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return data, err
	}
	rows, err = tx.Query(ctx, `
		SELECT b.group_value, b.partition_value, MAX(b.bucket_start)`+
		bucketJoin+` AND b.resolution = 900 AND b.rows > 0
		GROUP BY b.group_value, b.partition_value`, tenantID, defID, groups, partitions)
	if err != nil {
		return data, err
	}
	for rows.Next() {
		var k profileEntityKey
		var last time.Time
		if err := rows.Scan(&k.groupValue, &k.partitionValue, &last); err != nil {
			rows.Close()
			return data, err
		}
		if last.After(data.last[k]) {
			data.last[k] = last
		}
	}
	rows.Close()
	return data, rows.Err()
}

func recomputeProfileBatch(ctx context.Context, pool *pgxpool.Pool, d ProfileWithRollup, targets []profileTarget, now time.Time, stats *ProfileRefreshStats) error {
	// Go order is the lock order for every write below.
	sort.Slice(targets, func(i, j int) bool {
		a, b := targets[i].key, targets[j].key
		if a.groupValue != b.groupValue {
			return a.groupValue < b.groupValue
		}
		return a.partitionValue < b.partitionValue
	})
	keys := make([]profileEntityKey, len(targets))
	for i, t := range targets {
		keys[i] = t.key
	}

	readTx, err := pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
	if err != nil {
		return err
	}
	data, err := loadProfileBatch(ctx, readTx, d, keys, now)
	_ = readTx.Rollback(context.Background())
	if err != nil {
		return err
	}

	batch := &pgx.Batch{}
	for _, t := range targets {
		k := t.key
		var first, last *time.Time
		if v, ok := data.first[k]; ok {
			first = &v
		}
		if v, ok := data.last[k]; ok {
			last = &v
		}
		profile, err := ingestion.ComputeEntityProfile(ingestion.ProfileInput{
			Now:              now,
			ValueWindowDays:  d.Profile.ValueWindowDays,
			HourlyWindowDays: d.Profile.HourlyWindowDays,
			CapQuantile:      d.Profile.CapQuantile,
			HasValues:        d.Rollup.ValueType == ingestion.RollupValueTypeInt || d.Rollup.ValueType == ingestion.RollupValueTypeFloat,
			DailyBuckets:     data.daily[k],
			HourlyBuckets:    data.hourly[k],
			Histogram:        data.hist[k],
			FirstActivityAt:  first,
			LastActivityAt:   last,
		})
		if err != nil {
			// Keep the dirty mark so the entity is retried; the reconciler is
			// responsible for detecting and rebuilding an inconsistent ledger.
			stats.Failed++
			recordProfileRefreshFailure()
			slog.Default().Warn("profile computation failed",
				"tenant_id", d.Profile.TenantID, "definition_id", d.Profile.DefinitionID,
				"entity_value", k.groupValue, "partition_value", k.partitionValue, "error", err)
			continue
		}
		if profile.RowCount == 0 {
			batch.Queue(`
				DELETE FROM core_ingestion.entity_profiles
				WHERE tenant_id = $1 AND definition_id = $2 AND entity_value = $3 AND partition_value = $4`,
				d.Profile.TenantID, d.Profile.DefinitionID, k.groupValue, k.partitionValue)
			stats.Deleted++
		} else {
			profile.TenantID, profile.DefinitionID = d.Profile.TenantID, d.Profile.DefinitionID
			profile.EntityValue, profile.PartitionValue = k.groupValue, k.partitionValue
			profile.ModelVersion = d.Rollup.ModelVersion
			queueProfileUpsert(batch, profile)
			stats.Recomputed++
		}
		if t.mark != nil {
			batch.Queue(`
				DELETE FROM core_ingestion.profile_dirty_entities
				WHERE tenant_id = $1 AND definition_id = $2 AND group_value = $3 AND partition_value = $4 AND mark = $5`,
				d.Profile.TenantID, d.Profile.DefinitionID, k.groupValue, k.partitionValue, *t.mark)
		}
	}
	if batch.Len() == 0 {
		return nil
	}
	return writeInTx(ctx, pool, func(tx pgx.Tx) error {
		return tx.SendBatch(ctx, batch).Close()
	})
}

func queueProfileUpsert(batch *pgx.Batch, p ingestion.EntityProfile) {
	batch.Queue(`
		INSERT INTO core_ingestion.entity_profiles AS ep (
			tenant_id, definition_id, entity_value, partition_value, row_count, sample_count,
			value_mean, value_variance, value_cap, value_p50, value_p95, value_p99,
			raw_value_mean, raw_value_variance, hour_of_week_counts, hourly_window_hours,
			hourly_count_p50, hourly_count_p95, hourly_count_p99, hourly_sum_p50, hourly_sum_p95, hourly_sum_p99,
			first_activity_at, last_activity_at, value_window_start, value_window_end,
			histogram_relative_error, model_version, computed_at,
			value_p01, value_p05, value_p10, value_p25, value_p75, value_p90, value_min, value_max
		) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15, $16, $17, $18, $19, $20,
			$21, $22, $23, $24, $25, $26, $27, $28, $29, $30, $31, $32, $33, $34, $35, $36, $37)
		ON CONFLICT (tenant_id, definition_id, entity_value, partition_value) DO UPDATE SET
			row_count = EXCLUDED.row_count,
			sample_count = EXCLUDED.sample_count,
			value_mean = EXCLUDED.value_mean,
			value_variance = EXCLUDED.value_variance,
			value_cap = EXCLUDED.value_cap,
			value_p50 = EXCLUDED.value_p50,
			value_p95 = EXCLUDED.value_p95,
			value_p99 = EXCLUDED.value_p99,
			raw_value_mean = EXCLUDED.raw_value_mean,
			raw_value_variance = EXCLUDED.raw_value_variance,
			hour_of_week_counts = EXCLUDED.hour_of_week_counts,
			hourly_window_hours = EXCLUDED.hourly_window_hours,
			hourly_count_p50 = EXCLUDED.hourly_count_p50,
			hourly_count_p95 = EXCLUDED.hourly_count_p95,
			hourly_count_p99 = EXCLUDED.hourly_count_p99,
			hourly_sum_p50 = EXCLUDED.hourly_sum_p50,
			hourly_sum_p95 = EXCLUDED.hourly_sum_p95,
			hourly_sum_p99 = EXCLUDED.hourly_sum_p99,
			first_activity_at = EXCLUDED.first_activity_at,
			last_activity_at = EXCLUDED.last_activity_at,
			value_window_start = EXCLUDED.value_window_start,
			value_window_end = EXCLUDED.value_window_end,
			histogram_relative_error = EXCLUDED.histogram_relative_error,
			model_version = EXCLUDED.model_version,
			computed_at = EXCLUDED.computed_at,
			value_p01 = EXCLUDED.value_p01,
			value_p05 = EXCLUDED.value_p05,
			value_p10 = EXCLUDED.value_p10,
			value_p25 = EXCLUDED.value_p25,
			value_p75 = EXCLUDED.value_p75,
			value_p90 = EXCLUDED.value_p90,
			value_min = EXCLUDED.value_min,
			value_max = EXCLUDED.value_max
		WHERE ep.computed_at <= EXCLUDED.computed_at`,
		p.TenantID, p.DefinitionID, p.EntityValue, p.PartitionValue, p.RowCount, p.SampleCount,
		p.ValueMean, p.ValueVariance, p.ValueCap, p.ValueP50, p.ValueP95, p.ValueP99,
		p.RawValueMean, p.RawValueVariance, p.HourOfWeekCounts, p.HourlyWindowHours,
		p.HourlyCountP50, p.HourlyCountP95, p.HourlyCountP99, p.HourlySumP50, p.HourlySumP95, p.HourlySumP99,
		p.FirstActivityAt, p.LastActivityAt, p.ValueWindowStart, p.ValueWindowEnd,
		p.HistogramRelativeError, p.ModelVersion, p.ComputedAt,
		p.ValueP01, p.ValueP05, p.ValueP10, p.ValueP25, p.ValueP75, p.ValueP90, p.ValueMin, p.ValueMax)
}
