package postgres

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Kwasi-itc/New-fraud-system/backend/ingestion-service/internal/domain/ingestion"
)

// ErrDefinitionNameTaken is returned when a profile or seen-value definition
// name is already used by the tenant.
var ErrDefinitionNameTaken = errors.New("definition name already exists for tenant")

const DefaultSeenValuePruneBatchSize = 5000

const seenValueDefinitionColumns = `tenant_id, id, name, table_name, entity_field, value_field,
	cardinality_cap, retention_days, model_version, status, coverage_start_at, created_at, updated_at,
	marker_backfill_state, marker_backfill_scanned, marker_backfill_created, marker_backfill_updated_at,
	marker_backfill_completed_at`

type SeenValueRepository struct {
	pool *pgxpool.Pool
}

func NewSeenValueRepository(pool *pgxpool.Pool) SeenValueRepository {
	return SeenValueRepository{pool: pool}
}

func scanSeenValueDefinition(row pgx.Row) (ingestion.SeenValueDefinition, error) {
	var d ingestion.SeenValueDefinition
	var status string
	err := row.Scan(&d.TenantID, &d.ID, &d.Name, &d.TableName, &d.EntityField, &d.ValueField,
		&d.CardinalityCap, &d.RetentionDays, &d.ModelVersion, &status, &d.CoverageStartAt, &d.CreatedAt, &d.UpdatedAt,
		&d.MarkerBackfill.State, &d.MarkerBackfill.RecordsScanned, &d.MarkerBackfill.MarkersCreated,
		&d.MarkerBackfill.UpdatedAt, &d.MarkerBackfill.CompletedAt)
	d.Status = ingestion.SeenValueStatus(status)
	return d, err
}

// CreateDefinition creates a seen-value set. idem, when set, claims an
// Idempotency-Key in the same transaction (definition_idempotency.go): a
// claimed key returns *DefinitionIdempotentReplay or
// ErrDefinitionIdempotencyKeyReused.
func (r SeenValueRepository) CreateDefinition(ctx context.Context, d ingestion.SeenValueDefinition, idem *DefinitionIdempotency) (ingestion.SeenValueDefinition, error) {
	now := d.CreatedAt
	if now.IsZero() {
		now = time.Now().UTC()
	}
	tx, err := r.pool.BeginTx(ctx, pgx.TxOptions{})
	if err != nil {
		return ingestion.SeenValueDefinition{}, err
	}
	defer func() { _ = tx.Rollback(context.Background()) }()
	if err := beginDefinitionIdempotencyTx(ctx, tx, d.TenantID, idem, now); err != nil {
		return ingestion.SeenValueDefinition{}, err
	}
	out, err := scanSeenValueDefinition(tx.QueryRow(ctx, `
		INSERT INTO core_ingestion.seen_value_definitions (tenant_id, id, name, table_name, entity_field, value_field,
			cardinality_cap, retention_days, model_version, status, coverage_start_at, created_at, updated_at)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, 'active', $11, $10, $10)
		RETURNING `+seenValueDefinitionColumns,
		d.TenantID, d.ID, d.Name, d.TableName, d.EntityField, d.ValueField,
		d.CardinalityCap, d.RetentionDays, d.ModelVersion, now,
		now.Add(2*DefaultRollupDefinitionCacheTTL)))
	if isUniqueViolation(err) {
		return ingestion.SeenValueDefinition{}, ErrDefinitionNameTaken
	}
	if err != nil {
		return ingestion.SeenValueDefinition{}, err
	}
	if err := recordDefinitionIdempotencyTx(ctx, tx, d.TenantID, idem, out, now); err != nil {
		return ingestion.SeenValueDefinition{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return ingestion.SeenValueDefinition{}, err
	}
	return out, nil
}

func (r SeenValueRepository) GetDefinition(ctx context.Context, tenantID, id string) (ingestion.SeenValueDefinition, error) {
	return scanSeenValueDefinition(r.pool.QueryRow(ctx, `
		SELECT `+seenValueDefinitionColumns+`
		FROM core_ingestion.seen_value_definitions
		WHERE tenant_id = $1 AND id = $2`, tenantID, id))
}

func (r SeenValueRepository) ListDefinitionsByTenant(ctx context.Context, tenantID string) ([]ingestion.SeenValueDefinition, error) {
	return r.list(ctx, `
		SELECT `+seenValueDefinitionColumns+`
		FROM core_ingestion.seen_value_definitions
		WHERE tenant_id = $1
		ORDER BY name`, tenantID)
}

// SeenValueSetListPageSQL reads one page of a tenant's sets in name order
// after an optional cursor; the unique (tenant_id, name) index serves it.
const SeenValueSetListPageSQL = `
	SELECT ` + seenValueDefinitionColumns + `
	FROM core_ingestion.seen_value_definitions
	WHERE tenant_id = $1 AND ($2::text IS NULL OR name > $2::text)
	ORDER BY name
	LIMIT $3`

// ListDefinitionsByTenantPage returns up to limit sets after the name
// cursor and the name of the last returned set when more follow ("" on the
// last page).
func (r SeenValueRepository) ListDefinitionsByTenantPage(ctx context.Context, tenantID string, afterName *string, limit int) ([]ingestion.SeenValueDefinition, string, error) {
	out, err := r.list(ctx, SeenValueSetListPageSQL, tenantID, afterName, limit+1)
	if err != nil {
		return nil, "", err
	}
	if len(out) <= limit {
		return out, "", nil
	}
	out = out[:limit]
	return out, out[limit-1].Name, nil
}

// ListAllDefinitions returns every definition (all tenants) for maintenance jobs.
func (r SeenValueRepository) ListAllDefinitions(ctx context.Context) ([]ingestion.SeenValueDefinition, error) {
	return r.list(ctx, `
		SELECT `+seenValueDefinitionColumns+`
		FROM core_ingestion.seen_value_definitions
		ORDER BY tenant_id, id`)
}

func (r SeenValueRepository) list(ctx context.Context, stmt string, args ...any) ([]ingestion.SeenValueDefinition, error) {
	rows, err := r.pool.Query(ctx, stmt, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []ingestion.SeenValueDefinition
	for rows.Next() {
		d, err := scanSeenValueDefinition(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, d)
	}
	return out, rows.Err()
}

// DisableDefinition stops capture. Disabling is terminal for the name: the set
// has a capture gap afterwards, so re-enabling would make "not seen" answers
// unsound.
func (r SeenValueRepository) DisableDefinition(ctx context.Context, tenantID, id string) error {
	tag, err := r.pool.Exec(ctx, `
		UPDATE core_ingestion.seen_value_definitions
		SET status = 'disabled', updated_at = NOW()
		WHERE tenant_id = $1 AND id = $2`, tenantID, id)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return pgx.ErrNoRows
	}
	return nil
}

func (r SeenValueRepository) fastForwardModelVersion(ctx context.Context, tenantID, id, modelVersion string) error {
	_, err := r.pool.Exec(ctx, `
		UPDATE core_ingestion.seen_value_definitions
		SET model_version = $3, updated_at = NOW()
		WHERE tenant_id = $1 AND id = $2`, tenantID, id, modelVersion)
	return err
}

// RevalidateSeenValueDefinitionsAgainstModel disables active sets whose table
// or fields no longer exist in the published model and fast-forwards
// model_version otherwise (schema-change invalidation).
func RevalidateSeenValueDefinitionsAgainstModel(ctx context.Context, pool *pgxpool.Pool, cache *SeenValueDefinitionCache, model ingestion.PublishedDataModel) error {
	repo := NewSeenValueRepository(pool)
	defs, err := repo.ListDefinitionsByTenant(ctx, model.TenantID.String())
	if err != nil {
		return err
	}
	for _, d := range defs {
		if d.Status != ingestion.SeenValueStatusActive || d.ModelVersion == model.RevisionID {
			continue
		}
		if seenValueSignatureValid(model, d) {
			err = repo.fastForwardModelVersion(ctx, d.TenantID, d.ID, model.RevisionID)
		} else {
			err = repo.DisableDefinition(ctx, d.TenantID, d.ID)
		}
		if err != nil {
			return err
		}
		cache.Invalidate(d.TenantID, d.TableName)
	}
	return nil
}

func seenValueSignatureValid(model ingestion.PublishedDataModel, d ingestion.SeenValueDefinition) bool {
	table, ok := model.Tables[d.TableName]
	if !ok || table.Archived {
		return false
	}
	for _, name := range []string{d.EntityField, d.ValueField} {
		if name == model.RecordLookupField {
			continue
		}
		f, ok := table.Fields[name]
		if !ok || f.Archived {
			return false
		}
	}
	return true
}

// upsertSeenValuesTx records every sighting of an ingest transaction in one
// statement: insert-if-absent, LEAST(first_seen_at), throttled last_seen_at
// (the update is skipped entirely, creating no row version, when neither
// moves), and the per-entity counter / overflow marker for newly inserted
// values. Sightings for entities already marked overflowed are not written.
// Keys are de-duplicated and sorted for a consistent lock order.
//
// The same statement maintains the per-record markers
// (entity_seen_value_records): the last write of each (set, record) in the
// transaction either replaces the record's marker with its new pair and the
// sighting time, or removes it (PairCleared). Markers are written even for
// overflowed entities, whose answers are unknown anyway.
func upsertSeenValuesTx(ctx context.Context, tx pgx.Tx, sightings []ingestion.SeenValueSighting) error {
	if len(sightings) == 0 {
		return nil
	}
	sql, args, err := seenValuesUpsert(sightings)
	if err != nil {
		return err
	}
	_, err = tx.Exec(ctx, sql, args...)
	return err
}

// seenValuesUpsert returns the statement of upsertSeenValuesTx, for callers
// that send it in a pipeline. sightings must not be empty.
func seenValuesUpsert(sightings []ingestion.SeenValueSighting) (string, []any, error) {
	type key struct{ tenant, def, entity, value string }
	type agg struct {
		first, last time.Time
		cap         int
	}
	type markerKey struct{ tenant, def, object string }
	markers := make(map[markerKey]ingestion.SeenValueSighting, len(sightings))
	merged := make(map[key]*agg, len(sightings))
	for _, s := range sightings {
		if s.ObjectID == "" {
			return "", nil, fmt.Errorf("seen-value sighting for definition %s has no record object_id", s.DefinitionID)
		}
		// Capture order is write order within the transaction: the last
		// write of a record decides its marker.
		markers[markerKey{s.TenantID, s.DefinitionID, s.ObjectID}] = s
		if s.PairCleared {
			continue
		}
		k := key{s.TenantID, s.DefinitionID, s.EntityValue, s.SeenValue}
		a := merged[k]
		if a == nil {
			merged[k] = &agg{first: s.SeenAt, last: s.SeenAt, cap: s.CardinalityCap}
			continue
		}
		if s.SeenAt.Before(a.first) {
			a.first = s.SeenAt
		}
		if s.SeenAt.After(a.last) {
			a.last = s.SeenAt
		}
	}
	keys := make([]key, 0, len(merged))
	for k := range merged {
		keys = append(keys, k)
	}
	sort.Slice(keys, func(i, j int) bool {
		a, b := keys[i], keys[j]
		if a.tenant != b.tenant {
			return a.tenant < b.tenant
		}
		if a.def != b.def {
			return a.def < b.def
		}
		if a.entity != b.entity {
			return a.entity < b.entity
		}
		return a.value < b.value
	})
	n := len(keys)
	tenants, defs, entities, values := make([]string, n), make([]string, n), make([]string, n), make([]string, n)
	firsts, lasts := make([]time.Time, n), make([]time.Time, n)
	caps := make([]int32, n)
	var updatedAt time.Time
	for i, k := range keys {
		a := merged[k]
		tenants[i], defs[i], entities[i], values[i] = k.tenant, k.def, k.entity, k.value
		firsts[i], lasts[i], caps[i] = a.first.UTC(), a.last.UTC(), int32(a.cap)
		if a.last.After(updatedAt) {
			updatedAt = a.last.UTC()
		}
	}
	mkeys := make([]markerKey, 0, len(markers))
	for k := range markers {
		mkeys = append(mkeys, k)
	}
	sort.Slice(mkeys, func(i, j int) bool {
		a, b := mkeys[i], mkeys[j]
		if a.tenant != b.tenant {
			return a.tenant < b.tenant
		}
		if a.def != b.def {
			return a.def < b.def
		}
		return a.object < b.object
	})
	m := len(mkeys)
	mTenants, mDefs, mObjects := make([]string, m), make([]string, m), make([]string, m)
	mEntities, mValues := make([]string, m), make([]string, m)
	mSighted, mCleared := make([]time.Time, m), make([]bool, m)
	for i, k := range mkeys {
		s := markers[k]
		mTenants[i], mDefs[i], mObjects[i] = k.tenant, k.def, k.object
		mEntities[i], mValues[i], mSighted[i], mCleared[i] = s.EntityValue, s.SeenValue, s.SeenAt.UTC(), s.PairCleared
	}
	return `
		WITH marker_input AS (
			SELECT * FROM unnest($10::uuid[], $11::uuid[], $12::text[], $13::text[], $14::text[], $15::timestamptz[], $16::boolean[])
				WITH ORDINALITY AS t(tenant_id, definition_id, object_id, entity_value, seen_value, sighted_at, cleared, ord)
		),
		marker_upserts AS (
			INSERT INTO core_ingestion.entity_seen_value_records AS r
				(tenant_id, definition_id, object_id, entity_value, seen_value, sighted_at)
			SELECT tenant_id, definition_id, object_id, entity_value, seen_value, sighted_at
			FROM marker_input
			WHERE NOT cleared
			ORDER BY ord
			ON CONFLICT (tenant_id, definition_id, object_id) DO UPDATE SET
				entity_value = EXCLUDED.entity_value,
				seen_value = EXCLUDED.seen_value,
				sighted_at = EXCLUDED.sighted_at,
				-- An ingest sighting is exact: it replaces a backfilled
				-- (approximate) marker entirely (migration 000011).
				sighted_at_approximate = false,
				sighted_not_before = NULL
		),
		marker_clears AS (
			DELETE FROM core_ingestion.entity_seen_value_records r
			USING marker_input mi
			WHERE mi.cleared AND r.tenant_id = mi.tenant_id
				AND r.definition_id = mi.definition_id AND r.object_id = mi.object_id
		),
		input AS (
			SELECT * FROM unnest($1::uuid[], $2::uuid[], $3::text[], $4::text[], $5::timestamptz[], $6::timestamptz[], $7::integer[])
				WITH ORDINALITY AS t(tenant_id, definition_id, entity_value, seen_value, first_at, last_at, cardinality_cap, ord)
		),
		eligible AS (
			SELECT i.* FROM input i
			WHERE NOT EXISTS (
				SELECT 1 FROM core_ingestion.entity_seen_value_entities e
				WHERE e.tenant_id = i.tenant_id AND e.definition_id = i.definition_id
					AND e.entity_value = i.entity_value AND e.overflowed_at IS NOT NULL
			)
		),
		upserted AS (
			INSERT INTO core_ingestion.entity_seen_values AS s
				(tenant_id, definition_id, entity_value, seen_value, first_seen_at, last_seen_at)
			SELECT tenant_id, definition_id, entity_value, seen_value, first_at, last_at
			FROM eligible
			ORDER BY ord
			ON CONFLICT (tenant_id, definition_id, entity_value, seen_value) DO UPDATE SET
				first_seen_at = LEAST(s.first_seen_at, EXCLUDED.first_seen_at),
				previous_last_seen_at = CASE
					WHEN EXCLUDED.last_seen_at >= s.last_seen_at + ($8::bigint * interval '1 second') THEN s.last_seen_at
					ELSE s.previous_last_seen_at END,
				last_seen_at = CASE
					WHEN EXCLUDED.last_seen_at >= s.last_seen_at + ($8::bigint * interval '1 second') THEN EXCLUDED.last_seen_at
					ELSE s.last_seen_at END
			WHERE EXCLUDED.first_seen_at < s.first_seen_at
				OR EXCLUDED.last_seen_at >= s.last_seen_at + ($8::bigint * interval '1 second')
			RETURNING s.tenant_id, s.definition_id, s.entity_value, (s.xmax = 0) AS inserted
		),
		new_counts AS (
			SELECT u.tenant_id, u.definition_id, u.entity_value, count(*)::bigint AS n
			FROM upserted u
			WHERE u.inserted
			GROUP BY u.tenant_id, u.definition_id, u.entity_value
		),
		caps AS (
			SELECT tenant_id, definition_id, max(cardinality_cap) AS cap
			FROM input GROUP BY tenant_id, definition_id
		)
		INSERT INTO core_ingestion.entity_seen_value_entities AS e
			(tenant_id, definition_id, entity_value, value_count, cardinality_cap, overflowed_at, updated_at)
		SELECT nc.tenant_id, nc.definition_id, nc.entity_value, nc.n, c.cap,
			CASE WHEN nc.n > c.cap THEN $9::timestamptz END, $9::timestamptz
		FROM new_counts nc
		JOIN caps c ON c.tenant_id = nc.tenant_id AND c.definition_id = nc.definition_id
		ORDER BY nc.tenant_id, nc.definition_id, nc.entity_value
		ON CONFLICT (tenant_id, definition_id, entity_value) DO UPDATE SET
			value_count = e.value_count + EXCLUDED.value_count,
			cardinality_cap = EXCLUDED.cardinality_cap,
			overflowed_at = COALESCE(e.overflowed_at, CASE
				WHEN e.value_count + EXCLUDED.value_count > EXCLUDED.cardinality_cap THEN EXCLUDED.updated_at END),
			updated_at = EXCLUDED.updated_at
	`, []any{tenants, defs, entities, values, firsts, lasts, caps,
			int64(ingestion.SeenValueLastSeenThrottle / time.Second), updatedAt,
			mTenants, mDefs, mObjects, mEntities, mValues, mSighted, mCleared}, nil
}

// PruneSeenValues deletes rows whose last_seen_at (and record markers whose
// sighted_at) is older than each set's retention, in bounded batches, decrementing per-entity counters in the same
// short transaction. Locked rows are skipped (never waited on) and counters
// are locked in key order. Overflow markers are kept: values first sighted
// while overflowed were never recorded, so the set stays incomplete.
func PruneSeenValues(ctx context.Context, pool *pgxpool.Pool, now time.Time, batchSize int) (int64, error) {
	if batchSize <= 0 {
		batchSize = DefaultSeenValuePruneBatchSize
	}
	defs, err := NewSeenValueRepository(pool).ListAllDefinitions(ctx)
	if err != nil {
		return 0, err
	}
	var total int64
	for _, d := range defs {
		cutoff := now.UTC().Add(-time.Duration(d.RetentionDays) * 24 * time.Hour)
		for {
			var deleted int64
			err := pool.QueryRow(ctx, `
				WITH victims AS (
					SELECT entity_value, seen_value
					FROM core_ingestion.entity_seen_values
					WHERE tenant_id = $1 AND definition_id = $2 AND last_seen_at < $3
					ORDER BY entity_value, seen_value
					LIMIT $4
					FOR UPDATE SKIP LOCKED
				),
				del AS (
					DELETE FROM core_ingestion.entity_seen_values s
					USING victims v
					WHERE s.tenant_id = $1 AND s.definition_id = $2
						AND s.entity_value = v.entity_value AND s.seen_value = v.seen_value
					RETURNING s.entity_value
				),
				agg AS (
					SELECT entity_value, count(*)::bigint AS n FROM del GROUP BY entity_value
				),
				locked AS (
					SELECT e.entity_value
					FROM core_ingestion.entity_seen_value_entities e
					JOIN agg ON agg.entity_value = e.entity_value
					WHERE e.tenant_id = $1 AND e.definition_id = $2
					ORDER BY e.entity_value
					FOR UPDATE OF e
				),
				upd AS (
					UPDATE core_ingestion.entity_seen_value_entities e
					SET value_count = GREATEST(e.value_count - agg.n, 0), updated_at = $5
					FROM agg, locked
					WHERE e.tenant_id = $1 AND e.definition_id = $2
						AND e.entity_value = agg.entity_value AND locked.entity_value = agg.entity_value
					RETURNING 1
				)
				SELECT (SELECT count(*) FROM del) + 0 * (SELECT count(*) FROM upd)
			`, d.TenantID, d.ID, cutoff, batchSize, now.UTC()).Scan(&deleted)
			if err != nil {
				return total, err
			}
			total += deleted
			if deleted < int64(batchSize) {
				break
			}
		}
		// The returned total counts value rows only (its existing meaning).
		if _, err := PruneSeenValueRecordMarkers(ctx, pool, d, cutoff, batchSize); err != nil {
			return total, err
		}
	}
	return total, nil
}

// PruneSeenValueRecordMarkers deletes record markers whose sighting is older
// than the set's retention, in bounded batches on the retention index. Rows
// locked by an ingest are skipped, never waited on. A record whose marker is
// pruned is evaluated by the decision engine as if its pair were new (see
// ingestion.SeenValueRecordMarker).
func PruneSeenValueRecordMarkers(ctx context.Context, pool *pgxpool.Pool, d ingestion.SeenValueDefinition, cutoff time.Time, batchSize int) (int64, error) {
	var total int64
	for {
		tag, err := pool.Exec(ctx, `
			DELETE FROM core_ingestion.entity_seen_value_records r
			USING (
				SELECT object_id
				FROM core_ingestion.entity_seen_value_records
				WHERE tenant_id = $1 AND definition_id = $2 AND sighted_at < $3
				ORDER BY sighted_at
				LIMIT $4
				FOR UPDATE SKIP LOCKED
			) victims
			WHERE r.tenant_id = $1 AND r.definition_id = $2 AND r.object_id = victims.object_id`,
			d.TenantID, d.ID, cutoff, batchSize)
		if err != nil {
			return total, err
		}
		total += tag.RowsAffected()
		if tag.RowsAffected() < int64(batchSize) {
			return total, nil
		}
	}
}

func isUniqueViolation(err error) bool {
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && pgErr.Code == "23505"
}

// SeenValueDefinitionCache caches active seen-value definitions per
// (tenant, table) so the write path does not query metadata per record.
type SeenValueDefinitionCache struct {
	pool    *pgxpool.Pool
	ttl     time.Duration
	mu      sync.RWMutex
	entries map[rollupDefCacheKey]seenDefCacheEntry
}

type seenDefCacheEntry struct {
	defs      []ingestion.SeenValueDefinition
	expiresAt time.Time
}

func NewSeenValueDefinitionCache(pool *pgxpool.Pool, ttl time.Duration) *SeenValueDefinitionCache {
	if ttl <= 0 {
		ttl = DefaultRollupDefinitionCacheTTL
	}
	return &SeenValueDefinitionCache{pool: pool, ttl: ttl, entries: map[rollupDefCacheKey]seenDefCacheEntry{}}
}

func (c *SeenValueDefinitionCache) Invalidate(tenantID, tableName string) {
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if tableName == "" {
		for k := range c.entries {
			if k.tenantID == tenantID {
				delete(c.entries, k)
			}
		}
		return
	}
	delete(c.entries, rollupDefCacheKey{tenantID: tenantID, tableName: tableName})
}

func (c *SeenValueDefinitionCache) InvalidateAll() {
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.entries = map[rollupDefCacheKey]seenDefCacheEntry{}
}

func (c *SeenValueDefinitionCache) GetActiveForTable(ctx context.Context, q txExecutor, tenantID, tableName string) ([]ingestion.SeenValueDefinition, error) {
	if c == nil {
		return nil, nil
	}
	now := time.Now().UTC()
	key := rollupDefCacheKey{tenantID: tenantID, tableName: tableName}
	c.mu.RLock()
	entry, ok := c.entries[key]
	c.mu.RUnlock()
	if ok && now.Before(entry.expiresAt) {
		return entry.defs, nil
	}
	const stmt = `
		SELECT ` + seenValueDefinitionColumns + `
		FROM core_ingestion.seen_value_definitions
		WHERE tenant_id = $1 AND table_name = $2 AND status = 'active'
		ORDER BY created_at`
	// Read through the caller's transaction (see RollupDefinitionCache): a
	// second pool acquisition while holding a write connection can deadlock.
	var rows pgx.Rows
	var err error
	if q != nil {
		rows, err = q.Query(ctx, stmt, tenantID, tableName)
	} else if c.pool != nil {
		rows, err = c.pool.Query(ctx, stmt, tenantID, tableName)
	} else {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var defs []ingestion.SeenValueDefinition
	for rows.Next() {
		d, err := scanSeenValueDefinition(rows)
		if err != nil {
			return nil, err
		}
		defs = append(defs, d)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	c.mu.Lock()
	c.entries[key] = seenDefCacheEntry{defs: defs, expiresAt: now.Add(c.ttl)}
	c.mu.Unlock()
	return defs, nil
}
