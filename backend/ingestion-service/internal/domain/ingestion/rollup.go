package ingestion

import "time"

type RollupStatus string

const (
	RollupStatusCapturing   RollupStatus = "capturing"
	RollupStatusBackfilling RollupStatus = "backfilling"
	RollupStatusReady       RollupStatus = "ready"
	RollupStatusDisabled    RollupStatus = "disabled"
)

type RollupValueType string

const (
	RollupValueTypeInt         RollupValueType = "int"
	RollupValueTypeFloat       RollupValueType = "float"
	RollupValueTypeLookupCount RollupValueType = "lookup_count"
)

// RollupPurpose separates definitions that may accelerate exact Aggregator
// queries from definitions maintained for behavioural profiles.
type RollupPurpose string

const (
	RollupPurposeAggregate RollupPurpose = "aggregate"
	RollupPurposeProfile   RollupPurpose = "profile"
)

const (
	RollupResolution15m int32 = 900
	RollupResolution1h  int32 = 3600
	RollupResolution1d  int32 = 86400

	RollupRetention15m = 14 * 24 * time.Hour
	RollupRetention1h  = 90 * 24 * time.Hour
	RollupRetention1d  = 3 * 365 * 24 * time.Hour

	// RollupHistogramRetention bounds rollup_histograms (daily resolution). It
	// must be at least MaxProfileWindowDays.
	RollupHistogramRetention = 90 * 24 * time.Hour
)

var RollupResolutions = []int32{
	RollupResolution15m,
	RollupResolution1h,
	RollupResolution1d,
}

func RollupRetentionForResolution(resolution int32) time.Duration {
	switch resolution {
	case RollupResolution15m:
		return RollupRetention15m
	case RollupResolution1h:
		return RollupRetention1h
	case RollupResolution1d:
		return RollupRetention1d
	default:
		return 0
	}
}

func AlignRollupBucketUTC(t time.Time, resolution int32) time.Time {
	u := t.UTC()
	sec := int64(resolution)
	if sec <= 0 {
		return u
	}
	unix := u.Unix()
	aligned := unix - ((unix%sec + sec) % sec)
	return time.Unix(aligned, 0).UTC()
}

type RollupDefinition struct {
	TenantID         string          `json:"tenant_id"`
	ID               string          `json:"id"`
	TableName        string          `json:"table_name"`
	GroupField       string          `json:"group_field"`
	TimeField        string          `json:"time_field"`
	ValueField       string          `json:"value_field"`
	ValueType        RollupValueType `json:"value_type"`
	Purpose          RollupPurpose   `json:"purpose"`
	PartitionField   string          `json:"partition_field,omitempty"`
	ModelVersion     string          `json:"model_version"`
	Status           RollupStatus    `json:"status"`
	BackfillSnapshot *string         `json:"backfill_snapshot,omitempty"`
	CreatedAt        time.Time       `json:"created_at"`
	UpdatedAt        time.Time       `json:"updated_at"`
	// AllActivityFrom (rollup_definitions.all_activity_from, migration 000016):
	// the all-activity bucket totals (exclusion-adjusted plus excluded
	// contribution) are complete for buckets starting at or after this time;
	// nil means complete for every bucket. Only profile-purpose definitions
	// can carry a marker.
	AllActivityFrom *time.Time `json:"all_activity_from"`
	// Backfill is the progress of the definition's current or last chunked
	// backfill run; nil before the first run (and on reads that do not load
	// it). The run's cursor (a record key) is not exposed.
	Backfill *RollupBackfillProgress `json:"backfill,omitempty"`
}

// RollupBackfillProgress reports a chunked backfill run. RowsScanned counts
// records read so far; RowsEstimate is the planner's estimate of the table's
// rows when the run started (nil when unknown), so RowsScanned may exceed it.
// CompletedAt is set when the run made the definition 'ready'.
type RollupBackfillProgress struct {
	RunID        string     `json:"run_id"`
	StartedAt    time.Time  `json:"started_at"`
	UpdatedAt    *time.Time `json:"updated_at"`
	CompletedAt  *time.Time `json:"completed_at"`
	RowsScanned  int64      `json:"rows_scanned"`
	RowsEstimate *int64     `json:"rows_estimate"`
	Chunks       int        `json:"chunks"`
}

func (d RollupDefinition) IsCapturingActive() bool {
	return d.Status == RollupStatusCapturing ||
		d.Status == RollupStatusBackfilling ||
		d.Status == RollupStatusReady
}

// IsExactAggregateCandidate reports whether the definition may be used to
// answer exact Aggregator queries. Profile-purpose and partitioned definitions
// never are (plan §3.3 item 1).
func (d RollupDefinition) IsExactAggregateCandidate() bool {
	return (d.Purpose == "" || d.Purpose == RollupPurposeAggregate) && d.PartitionField == ""
}

// MaintainsHistogram reports whether deltas for this definition carry a value
// histogram bin and the applier folds them into rollup_histograms.
func (d RollupDefinition) MaintainsHistogram() bool {
	return d.Purpose == RollupPurposeProfile &&
		(d.ValueType == RollupValueTypeInt || d.ValueType == RollupValueTypeFloat)
}

type RollupDelta struct {
	TenantID     string
	ID           int64
	DefinitionID string
	XID          string
	GroupValue   string
	// PartitionValue is "" for unpartitioned definitions and for rows whose
	// partition field is NULL.
	PartitionValue string
	EventTime      time.Time
	DRows          int64
	DValueCount    int64
	DValueSum      string
	// DValueSumSq is the signed exact square of the value ("0" when absent).
	DValueSumSq string
	// ValueBin is the histogram bin of the value for histogram-maintaining
	// definitions; nil otherwise. Its sign of contribution is DValueCount.
	ValueBin *int32
	// Urgent asks for a prompt profile refresh of the entity this delta
	// touches (core_ingestion.rollup_deltas.urgent). The training exclusion
	// consumer sets it; ingest never does.
	Urgent bool

	// SourceObjectID is the record lookup key of the record the delta came
	// from. It is persisted (rollup_deltas.source_object_id) so a chunked
	// backfill can tell which pending deltas the chunk that read the record
	// already counted. SourceTable and ExclusionScoped are not persisted: they
	// let the ingest transaction flag the deltas of records covered by a
	// training exclusion as Excluded (Phase 2D). ExclusionScoped is true for
	// profile-purpose definitions only: aggregate-purpose rollups answer exact
	// Aggregator queries and must keep counting every record.
	SourceTable     string
	SourceObjectID  string
	ExclusionScoped bool

	// Excluded marks the contribution of a record covered by a training
	// exclusion (core_ingestion.rollup_deltas.excluded, migration 000016).
	// The applier folds it into the bucket's excluded_* columns only, so the
	// exclusion-adjusted columns stay the profile baseline and their sum with
	// the excluded columns is the all-activity total. Only profile-purpose
	// (ExclusionScoped) deltas may be excluded: aggregate-purpose rollups
	// count every record, and the exact Aggregator path reads their pending
	// deltas without looking at the flag. An excluded delta carries no
	// histogram bin. Set by the training exclusion consumer; on the ingest
	// path the flag is decided in SQL (insertCapturedRollupDeltasTx).
	Excluded bool
}

// ExcludedFromTraining reports whether records covered by an active training
// exclusion must be left out of this definition's buckets and histograms.
func (d RollupDefinition) ExcludedFromTraining() bool {
	return d.Purpose == RollupPurposeProfile
}

type RollupBucket struct {
	TenantID       string
	DefinitionID   string
	Resolution     int32
	GroupValue     string
	BucketStart    time.Time
	PartitionValue string
	Rows           int64
	ValueCount     int64
	ValueSum       string
	ValueSumSq     string
}
