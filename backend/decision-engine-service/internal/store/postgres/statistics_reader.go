package postgres

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/ports"
)

// StatisticsReader implements ports.ProfileReader and ports.SeenValueReader
// over ingestion-service's versioned read views in the shared database:
//
//   - core_ingestion.profile_definitions_v1 and
//     core_ingestion.seen_value_definitions_v1 (definition metadata, one row
//     per definition whether or not it has data rows; ingestion 000007)
//   - core_ingestion.entity_profiles_v1
//   - core_ingestion.entity_seen_values_v1
//   - core_ingestion.entity_seen_value_entities_v1
//
// It never reads ingestion's base tables. Definition metadata is one probe of
// the definition table's unique (tenant_id, name[, scope]) index, cached for a
// short TTL. The decision-time row reads are single primary-key lookups; the
// definition id resolved from the definition view is part of every lookup,
// so a stale cache entry for a re-created definition reads nothing rather
// than another definition's data.
type StatisticsReader struct {
	db       txExecutor
	profiles *statisticsDefinitionCache[ports.ProfileDefinition]
	sets     *statisticsDefinitionCache[ports.SeenValueSet]
}

// DefaultStatisticsDefinitionCacheTTL bounds how long definition metadata (and
// "not found" answers) are reused. It matches the order of the rollup
// definition cache; status changes are also re-read on every profile row.
const DefaultStatisticsDefinitionCacheTTL = 10 * time.Second

// maxStatisticsDefinitionCacheEntries bounds the process-wide metadata cache.
const maxStatisticsDefinitionCacheEntries = 4096

func NewStatisticsReader(db txExecutor, ttl time.Duration) *StatisticsReader {
	if ttl <= 0 {
		ttl = DefaultStatisticsDefinitionCacheTTL
	}
	return &StatisticsReader{
		db:       db,
		profiles: newStatisticsDefinitionCache[ports.ProfileDefinition](ttl),
		sets:     newStatisticsDefinitionCache[ports.SeenValueSet](ttl),
	}
}

var (
	_ ports.ProfileReader   = (*StatisticsReader)(nil)
	_ ports.SeenValueReader = (*StatisticsReader)(nil)
)

// profileDefinitionSQL resolves one (tenant, name, scope) on the definition
// view: one probe of the unique index profile_definitions (tenant_id, name,
// scope) plus one rollup_definitions primary-key probe.
// TestIntegrationStatisticalQueryPlans pins the plan.
const profileDefinitionSQL = `
	SELECT definition_id::text, COALESCE(entity_definition_id::text, ''), definition_status,
		definition_model_version, table_name, entity_field, time_field, value_field, value_type,
		partition_field, segment_field, value_window_days, hourly_window_days, cap_quantile, min_samples,
		last_refreshed_at
	FROM core_ingestion.profile_definitions_v1
	WHERE tenant_id = $1::uuid AND profile_name = $2 AND profile_scope = $3`

func (r *StatisticsReader) ProfileDefinition(ctx context.Context, tenantID, profileName, scope string) (ports.ProfileDefinition, bool, error) {
	if r == nil || r.db == nil {
		return ports.ProfileDefinition{}, false, fmt.Errorf("statistics reader is not configured")
	}
	key := tenantID + "\x00" + scope + "\x00" + profileName
	return r.profiles.get(key, func() (ports.ProfileDefinition, bool, error) {
		def := ports.ProfileDefinition{ProfileName: profileName, Scope: scope}
		var minSamples int32
		err := r.db.QueryRow(ctx, profileDefinitionSQL, tenantID, profileName, scope).Scan(
			&def.DefinitionID, &def.EntityDefinitionID, &def.Status,
			&def.ModelVersion, &def.TableName, &def.EntityField, &def.TimeField, &def.ValueField, &def.ValueType,
			&def.PartitionField, &def.SegmentField, &def.ValueWindowDays, &def.HourlyWindowDays, &def.CapQuantile, &minSamples,
			&def.LastRefreshedAt,
		)
		if errors.Is(err, pgx.ErrNoRows) {
			return ports.ProfileDefinition{}, false, nil
		}
		if err != nil {
			return ports.ProfileDefinition{}, false, fmt.Errorf("read profile definition %q: %w", profileName, err)
		}
		def.MinSamples = int64(minSamples)
		return def, true, nil
	})
}

// entityProfileSQL is one primary-key read: entity_profiles is keyed by
// (tenant_id, definition_id, entity_value, partition_value).
const entityProfileSQL = `
	SELECT definition_id::text, definition_status, entity_value, partition_value,
		row_count, sample_count, min_samples, sufficient_history,
		value_mean, value_variance, value_cap, cap_quantile, value_p50, value_p95, value_p99,
		raw_value_mean, raw_value_variance,
		hour_of_week_counts, hourly_window_hours,
		hourly_count_p50, hourly_count_p95, hourly_count_p99,
		hourly_sum_p50, hourly_sum_p95, hourly_sum_p99,
		first_activity_at, last_activity_at, value_window_start, value_window_end,
		histogram_relative_error, profile_model_version, computed_at,
		value_p01, value_p05, value_p10, value_p25, value_p75, value_p90, value_min, value_max
	FROM core_ingestion.entity_profiles_v1
	WHERE tenant_id = $1::uuid AND profile_name = $2 AND profile_scope = $3
		AND definition_id = $4::uuid AND entity_value = $5 AND partition_value = $6`

func (r *StatisticsReader) EntityProfile(ctx context.Context, tenantID string, def ports.ProfileDefinition, entityValue, partitionValue string) (ports.EntityProfile, bool, error) {
	if r == nil || r.db == nil {
		return ports.EntityProfile{}, false, fmt.Errorf("statistics reader is not configured")
	}
	var p ports.EntityProfile
	var minSamples int32
	err := r.db.QueryRow(ctx, entityProfileSQL, tenantID, def.ProfileName, def.Scope, def.DefinitionID, entityValue, partitionValue).Scan(
		&p.DefinitionID, &p.DefinitionStatus, &p.EntityValue, &p.PartitionValue,
		&p.RowCount, &p.SampleCount, &minSamples, &p.SufficientHistory,
		&p.ValueMean, &p.ValueVariance, &p.ValueCap, &p.CapQuantile, &p.ValueP50, &p.ValueP95, &p.ValueP99,
		&p.RawValueMean, &p.RawValueVariance,
		&p.HourOfWeekCounts, &p.HourlyWindowHours,
		&p.HourlyCountP50, &p.HourlyCountP95, &p.HourlyCountP99,
		&p.HourlySumP50, &p.HourlySumP95, &p.HourlySumP99,
		&p.FirstActivityAt, &p.LastActivityAt, &p.ValueWindowStart, &p.ValueWindowEnd,
		&p.HistogramRelativeError, &p.ProfileModelVersion, &p.ComputedAt,
		&p.ValueP01, &p.ValueP05, &p.ValueP10, &p.ValueP25, &p.ValueP75, &p.ValueP90, &p.ValueMin, &p.ValueMax,
	)
	if errors.Is(err, pgx.ErrNoRows) {
		return ports.EntityProfile{}, false, nil
	}
	if err != nil {
		return ports.EntityProfile{}, false, fmt.Errorf("read entity profile %q: %w", def.ProfileName, err)
	}
	p.MinSamples = int64(minSamples)
	return p, true, nil
}

// seenValueSetSQL resolves one (tenant, name) on the definition view: one
// probe of the unique index seen_value_definitions (tenant_id, name).
const seenValueSetSQL = `
	SELECT definition_id::text, definition_status, table_name, entity_field, value_field,
		cardinality_cap, coverage_start_at, retention_days, model_version, marker_backfill_state
	FROM core_ingestion.seen_value_definitions_v1
	WHERE tenant_id = $1::uuid AND set_name = $2`

func (r *StatisticsReader) SeenValueSet(ctx context.Context, tenantID, setName string) (ports.SeenValueSet, bool, error) {
	if r == nil || r.db == nil {
		return ports.SeenValueSet{}, false, fmt.Errorf("statistics reader is not configured")
	}
	key := tenantID + "\x00" + setName
	return r.sets.get(key, func() (ports.SeenValueSet, bool, error) {
		set := ports.SeenValueSet{SetName: setName}
		var retention, cardinalityCap int32
		err := r.db.QueryRow(ctx, seenValueSetSQL, tenantID, setName).Scan(
			&set.DefinitionID, &set.Status, &set.TableName, &set.EntityField, &set.ValueField,
			&cardinalityCap, &set.CoverageStartAt, &retention, &set.ModelVersion, &set.MarkerBackfillState,
		)
		if errors.Is(err, pgx.ErrNoRows) {
			return ports.SeenValueSet{}, false, nil
		}
		if err != nil {
			return ports.SeenValueSet{}, false, fmt.Errorf("read seen-value set %q: %w", setName, err)
		}
		set.RetentionDays = int(retention)
		set.CardinalityCap = int(cardinalityCap)
		return set, true, nil
	})
}

// seenValueObservationSQL reads the entity overflow marker, the value row and
// the trigger record's marker in one statement. Each LEFT JOIN is a
// primary-key lookup (entity_seen_value_entities by (tenant_id,
// definition_id, entity_value), entity_seen_values by (tenant_id,
// definition_id, entity_value, seen_value), entity_seen_value_records by
// (tenant_id, definition_id, object_id)), and the key row guarantees exactly
// one result row. All three are read from the same snapshot, so a concurrent
// ingest of the record is seen either entirely (sighting and marker) or not
// at all.
const seenValueObservationSQL = `
	SELECT
		e.tenant_id IS NOT NULL, COALESCE(e.overflowed, false),
		v.tenant_id IS NOT NULL, v.first_seen_at, v.last_seen_at, v.previous_last_seen_at,
		v.last_seen_throttle_seconds,
		COALESCE(v.definition_status, e.definition_status, r.definition_status),
		COALESCE(v.coverage_start_at, e.coverage_start_at),
		COALESCE(v.retention_days, e.retention_days),
		r.tenant_id IS NOT NULL, r.entity_value, r.seen_value, r.sighted_at,
		COALESCE(r.sighted_at_approximate, false), r.sighted_not_before
	FROM (SELECT $1::uuid AS tenant_id, $2::text AS set_name, $3::uuid AS definition_id, $4::text AS entity_value, $6::text AS object_id) k
	LEFT JOIN core_ingestion.entity_seen_value_entities_v1 e
		ON e.tenant_id = k.tenant_id AND e.set_name = k.set_name
		AND e.definition_id = k.definition_id AND e.entity_value = k.entity_value
	LEFT JOIN core_ingestion.entity_seen_values_v1 v
		ON v.tenant_id = k.tenant_id AND v.set_name = k.set_name
		AND v.definition_id = k.definition_id AND v.entity_value = k.entity_value
		AND v.seen_value = $5
	LEFT JOIN core_ingestion.entity_seen_value_records_v1 r
		ON r.tenant_id = k.tenant_id AND r.set_name = k.set_name
		AND r.definition_id = k.definition_id AND r.object_id = k.object_id`

func (r *StatisticsReader) SeenValueObservation(ctx context.Context, tenantID string, set ports.SeenValueSet, entityValue, seenValue, objectID string) (ports.SeenValueObservation, error) {
	if r == nil || r.db == nil {
		return ports.SeenValueObservation{}, fmt.Errorf("statistics reader is not configured")
	}
	var (
		obs           ports.SeenValueObservation
		firstSeen     *time.Time
		lastSeen      *time.Time
		throttleSecs  *int32
		status        *string
		coverageStart *time.Time
		retention     *int32
		markerEntity  *string
		markerValue   *string
		markerSighted *time.Time
	)
	err := r.db.QueryRow(ctx, seenValueObservationSQL, tenantID, set.SetName, set.DefinitionID, entityValue, seenValue, objectID).Scan(
		&obs.EntityRowFound, &obs.EntityOverflowed,
		&obs.ValueRowFound, &firstSeen, &lastSeen, &obs.PreviousLastSeenAt,
		&throttleSecs, &status, &coverageStart, &retention,
		&obs.RecordMarkerFound, &markerEntity, &markerValue, &markerSighted,
		&obs.RecordSightedApproximate, &obs.RecordSightedNotBefore,
	)
	if err != nil {
		return ports.SeenValueObservation{}, fmt.Errorf("read seen value for set %q: %w", set.SetName, err)
	}
	obs.DefinitionStatus, obs.CoverageStartAt, obs.RetentionDays = set.Status, set.CoverageStartAt, set.RetentionDays
	if status != nil {
		obs.DefinitionStatus = *status
	}
	if coverageStart != nil {
		obs.CoverageStartAt = *coverageStart
	}
	if retention != nil {
		obs.RetentionDays = int(*retention)
	}
	if obs.ValueRowFound {
		if firstSeen == nil || lastSeen == nil || throttleSecs == nil {
			return ports.SeenValueObservation{}, fmt.Errorf("seen value row for set %q is incomplete", set.SetName)
		}
		obs.FirstSeenAt, obs.LastSeenAt = *firstSeen, *lastSeen
		obs.LastSeenThrottle = time.Duration(*throttleSecs) * time.Second
	}
	if obs.RecordMarkerFound {
		if markerEntity == nil || markerValue == nil || markerSighted == nil {
			return ports.SeenValueObservation{}, fmt.Errorf("seen value record marker for set %q is incomplete", set.SetName)
		}
		obs.RecordEntityValue, obs.RecordSeenValue, obs.RecordSightedAt = *markerEntity, *markerValue, *markerSighted
	}
	return obs, nil
}

// seenValueSightingSQL is the exclusion-aware probe: markers of other records
// that sighted the pair inside [$7, $8), newest first, at most $9 of them,
// with their training exclusion flag (one covers primary-key probe each). It
// is a range scan of entity_seen_value_records_pair_idx (tenant_id,
// definition_id, entity_value, seen_value, sighted_at), ingestion migration
// 000012. An approximate marker counts only when its whole bound
// [sighted_not_before, sighted_at] lies inside the window.
const seenValueSightingSQL = `
	SELECT COALESCE(bool_or(NOT m.training_excluded), false), count(*), count(*) FILTER (WHERE m.training_excluded)
	FROM (
		SELECT r.training_excluded
		FROM core_ingestion.entity_seen_value_records_v1 r
		WHERE r.tenant_id = $1::uuid AND r.set_name = $2 AND r.definition_id = $3::uuid
			AND r.entity_value = $4 AND r.seen_value = $5 AND r.object_id <> $6
			AND r.sighted_at >= $7 AND r.sighted_at < $8
			AND (NOT r.sighted_at_approximate OR r.sighted_not_before >= $7)
		ORDER BY r.sighted_at DESC
		LIMIT $9
	) m`

func (r *StatisticsReader) SeenValueNonExcludedSighting(ctx context.Context, tenantID string, set ports.SeenValueSet, entityValue, seenValue, objectID string, from, to time.Time, limit int) (ports.SeenValueSightingProbe, error) {
	if r == nil || r.db == nil {
		return ports.SeenValueSightingProbe{}, fmt.Errorf("statistics reader is not configured")
	}
	probe := ports.SeenValueSightingProbe{Limit: limit}
	var examined, excluded int64
	err := r.db.QueryRow(ctx, seenValueSightingSQL, tenantID, set.SetName, set.DefinitionID, entityValue, seenValue, objectID, from, to, limit).
		Scan(&probe.NonExcludedFound, &examined, &excluded)
	if err != nil {
		return ports.SeenValueSightingProbe{}, fmt.Errorf("probe seen value sightings for set %q: %w", set.SetName, err)
	}
	probe.Examined, probe.Excluded = int(examined), int(excluded)
	return probe, nil
}

// statisticsDefinitionCache memoizes definition lookups, including "not
// found", for a short TTL. Errors are never cached.
type statisticsDefinitionCache[T any] struct {
	ttl     time.Duration
	mu      sync.Mutex
	entries map[string]statisticsDefinitionEntry[T]
}

type statisticsDefinitionEntry[T any] struct {
	value     T
	found     bool
	expiresAt time.Time
}

func newStatisticsDefinitionCache[T any](ttl time.Duration) *statisticsDefinitionCache[T] {
	return &statisticsDefinitionCache[T]{ttl: ttl, entries: map[string]statisticsDefinitionEntry[T]{}}
}

func (c *statisticsDefinitionCache[T]) get(key string, load func() (T, bool, error)) (T, bool, error) {
	now := time.Now()
	c.mu.Lock()
	entry, ok := c.entries[key]
	c.mu.Unlock()
	if ok && now.Before(entry.expiresAt) {
		return entry.value, entry.found, nil
	}
	value, found, err := load()
	if err != nil {
		var zero T
		return zero, false, err
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.entries) >= maxStatisticsDefinitionCacheEntries {
		for k, e := range c.entries {
			if !now.Before(e.expiresAt) {
				delete(c.entries, k)
			}
		}
		if len(c.entries) >= maxStatisticsDefinitionCacheEntries {
			c.entries = map[string]statisticsDefinitionEntry[T]{}
		}
	}
	c.entries[key] = statisticsDefinitionEntry[T]{value: value, found: found, expiresAt: now.Add(c.ttl)}
	return value, found, nil
}

// The decision-time statements, exported so the service package's
// integration tests can capture their query plans (EXPLAIN) against a
// populated database without duplicating the SQL text.
const (
	ProfileDefinitionSQLForTests    = profileDefinitionSQL
	EntityProfileSQLForTests        = entityProfileSQL
	SeenValueSetSQLForTests         = seenValueSetSQL
	SeenValueObservationSQLForTests = seenValueObservationSQL
	SeenValueSightingSQLForTests    = seenValueSightingSQL
)

var _ ports.SeenValueSightingReader = (*StatisticsReader)(nil)
