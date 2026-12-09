package ports

import (
	"context"
	"time"
)

// Statistical read contracts (STATISTICAL_INTELLIGENCE_PLAN.md §3.5).
//
// Entity profiles and seen-value sets are owned by ingestion-service and are
// read only through its versioned views in the shared database: the
// definition views core_ingestion.profile_definitions_v1 and
// core_ingestion.seen_value_definitions_v1 (ingestion migration 000007), and
// the row views core_ingestion.entity_profiles_v1,
// core_ingestion.entity_seen_values_v1 and
// core_ingestion.entity_seen_value_entities_v1. Every read is
// tenant-qualified.

const (
	ProfileScopeEntity    = "entity"
	ProfileScopePeerGroup = "peer_group"

	// ProfileDefinitionStatusReady is the only rollup definition status whose
	// profiles may be used for decisions.
	ProfileDefinitionStatusReady = "ready"
	// SeenValueSetStatusActive is the only seen-value definition status whose
	// data may be used for decisions.
	SeenValueSetStatusActive = "active"
)

// ProfileDefinition is one row of core_ingestion.profile_definitions_v1: the
// definition metadata of one profile (name, scope). The view lists a
// definition as soon as it exists, whether or not it has profile rows, so
// "found with no entity row" means the entity has no history and "not found"
// means the profile is not defined for the tenant.
type ProfileDefinition struct {
	DefinitionID       string
	ProfileName        string
	Scope              string
	EntityDefinitionID string
	Status             string
	ModelVersion       string
	TableName          string
	EntityField        string
	TimeField          string
	ValueField         string
	ValueType          string
	PartitionField     string
	SegmentField       string
	ValueWindowDays    int
	HourlyWindowDays   int
	CapQuantile        float64
	MinSamples         int64
	// LastRefreshedAt is the end of ingestion's last profile refresh pass over
	// the definition; nil until the first pass after it became ready.
	LastRefreshedAt *time.Time
}

// EntityProfile is one row of core_ingestion.entity_profiles_v1. value_*
// statistics are winsorized at value_cap and derived from the log-scale
// histogram (relative error HistogramRelativeError); raw_* statistics are
// exact and uncapped.
//
// ValueP01..ValueP90, ValueMin and ValueMax were appended to the view by
// ingestion migration 000007 and are nil on rows that have not been
// recomputed since. ValueMin and ValueMax are the representatives of the
// lowest and highest non-empty histogram bins (within the same relative error
// of the exact extremes); ValueMax is NOT winsorized, so ValueMax >= ValueCap.
type EntityProfile struct {
	DefinitionID           string
	DefinitionStatus       string
	EntityValue            string
	PartitionValue         string
	RowCount               int64
	SampleCount            int64
	MinSamples             int64
	SufficientHistory      bool
	ValueMean              *float64
	ValueVariance          *float64
	ValueCap               *float64
	CapQuantile            float64
	ValueP01               *float64
	ValueP05               *float64
	ValueP10               *float64
	ValueP25               *float64
	ValueP50               *float64
	ValueP75               *float64
	ValueP90               *float64
	ValueP95               *float64
	ValueP99               *float64
	ValueMin               *float64
	ValueMax               *float64
	RawValueMean           *float64
	RawValueVariance       *float64
	HourOfWeekCounts       []int64
	HourlyWindowHours      int
	HourlyCountP50         *float64
	HourlyCountP95         *float64
	HourlyCountP99         *float64
	HourlySumP50           *float64
	HourlySumP95           *float64
	HourlySumP99           *float64
	FirstActivityAt        *time.Time
	LastActivityAt         *time.Time
	ValueWindowStart       time.Time
	ValueWindowEnd         time.Time
	HistogramRelativeError float64
	ProfileModelVersion    string
	ComputedAt             time.Time
}

// ProfileReader reads profile definitions and entity profiles. found is
// false when no row exists, which is never an error: for ProfileDefinition it
// means the profile (scope) is not defined for the tenant; for EntityProfile
// it means the entity has no history under the definition.
type ProfileReader interface {
	// ProfileDefinition may be served from a short-lived process cache.
	ProfileDefinition(ctx context.Context, tenantID, profileName, scope string) (def ProfileDefinition, found bool, err error)
	// EntityProfile is one primary-key read of the profile row for the
	// definition, entity value and partition value ('' when unpartitioned).
	EntityProfile(ctx context.Context, tenantID string, def ProfileDefinition, entityValue, partitionValue string) (profile EntityProfile, found bool, err error)
}

// SeenValueSet is one row of core_ingestion.seen_value_definitions_v1. The
// view lists a set as soon as it is defined, before anything is recorded in
// it.
type SeenValueSet struct {
	DefinitionID    string
	SetName         string
	Status          string
	TableName       string
	EntityField     string
	ValueField      string
	CardinalityCap  int
	CoverageStartAt time.Time
	RetentionDays   int
	ModelVersion    string
	// MarkerBackfillState is ingestion's approximate-marker backfill state
	// (ingestion migration 000011): pending, running, complete, not_needed
	// or skipped. Evidence only.
	MarkerBackfillState string
}

// SeenValueObservation is the stored state for one (entity, value) pair: the
// entity overflow marker from entity_seen_value_entities_v1, the value row
// from entity_seen_values_v1 and the trigger record's marker from
// entity_seen_value_records_v1 (ingestion migration 000008), read in one
// statement. Definition fields fall back to the set metadata when no row
// exists.
type SeenValueObservation struct {
	DefinitionStatus   string
	CoverageStartAt    time.Time
	RetentionDays      int
	EntityRowFound     bool
	EntityOverflowed   bool
	ValueRowFound      bool
	FirstSeenAt        time.Time
	LastSeenAt         time.Time
	PreviousLastSeenAt *time.Time
	LastSeenThrottle   time.Duration
	// Record marker of the trigger record (object_id): its current
	// (entity, value) pair in the set and the ingestion time of the write
	// that established that pair. RecordMarkerFound is false when the record
	// has not been sighted in the set (not ingested, a NULL pair, sighted
	// before ingestion migration 000008 or the set's coverage, or pruned).
	RecordMarkerFound bool
	RecordEntityValue string
	RecordSeenValue   string
	RecordSightedAt   time.Time
	// RecordSightedApproximate marks a marker created by ingestion's marker
	// backfill (ingestion migration 000011) for a pair set before markers
	// existed: the record's true sighting time T is only bounded,
	// RecordSightedNotBefore <= T <= RecordSightedAt (no lower bound when
	// RecordSightedNotBefore is nil). See ingestion.SeenBeforeApproximateTrigger.
	RecordSightedApproximate bool
	RecordSightedNotBefore   *time.Time
}

// SeenValueSightingProbe is the result of the exclusion-aware probe of
// entity_seen_value_records_v1: among at most Limit markers of OTHER records
// that sighted the pair inside [From, To) (approximate markers only when both
// bounds of their true sighting time lie inside), NonExcludedFound reports
// whether one belongs to a record not excluded from training. Examined is the
// number of markers read and Excluded how many of them were excluded.
type SeenValueSightingProbe struct {
	NonExcludedFound bool
	Examined         int
	Excluded         int
	Limit            int
}

// SeenValueSightingReader is an optional extension of SeenValueReader: the
// bounded, indexed exclusion-aware probe (ingestion migrations 000011 and
// 000012). Readers that do not implement it make is_novel report the probe as
// not checked.
type SeenValueSightingReader interface {
	SeenValueNonExcludedSighting(ctx context.Context, tenantID string, set SeenValueSet, entityValue, seenValue, objectID string, from, to time.Time, limit int) (SeenValueSightingProbe, error)
}

// SeenValueReader reads seen-value sets.
type SeenValueReader interface {
	// SeenValueSet may be served from a short-lived process cache.
	SeenValueSet(ctx context.Context, tenantID, setName string) (set SeenValueSet, found bool, err error)
	// SeenValueObservation reads the pair's rows and, when objectID is not
	// empty, that record's marker, in one statement.
	SeenValueObservation(ctx context.Context, tenantID string, set SeenValueSet, entityValue, seenValue, objectID string) (SeenValueObservation, error)
}
