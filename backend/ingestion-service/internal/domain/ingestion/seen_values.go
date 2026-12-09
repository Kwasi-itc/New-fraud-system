package ingestion

import (
	"fmt"
	"strings"
	"time"
)

type SeenValueStatus string

const (
	SeenValueStatusActive   SeenValueStatus = "active"
	SeenValueStatusDisabled SeenValueStatus = "disabled"
)

const (
	DefaultSeenValueCardinalityCap = 1000
	MaxSeenValueCardinalityCap     = 100000
	DefaultSeenValueRetentionDays  = 400
	MaxSeenValueRetentionDays      = 1095

	// SeenValueLastSeenThrottle bounds last_seen_at write churn: an existing
	// row is updated only when a sighting is at least this much later than the
	// stored last_seen_at (or earlier than first_seen_at).
	SeenValueLastSeenThrottle = 24 * time.Hour
)

// SeenValueDefinition declares a seen-value set: for each entity (entity_field)
// the distinct values of value_field observed at ingestion.
type SeenValueDefinition struct {
	TenantID       string          `json:"tenant_id"`
	ID             string          `json:"id"`
	Name           string          `json:"name"`
	TableName      string          `json:"table_name"`
	EntityField    string          `json:"entity_field"`
	ValueField     string          `json:"value_field"`
	CardinalityCap int             `json:"cardinality_cap"`
	RetentionDays  int             `json:"retention_days"`
	ModelVersion   string          `json:"model_version"`
	Status         SeenValueStatus `json:"status"`
	// CoverageStartAt is the earliest ingestion time from which every
	// sighting is guaranteed to be recorded.
	CoverageStartAt time.Time `json:"coverage_start_at"`
	CreatedAt       time.Time `json:"created_at"`
	UpdatedAt       time.Time `json:"updated_at"`
	// MarkerBackfill is the progress of the record marker backfill for
	// records whose pair was set before markers existed (migration 000008).
	MarkerBackfill SeenValueMarkerBackfill `json:"marker_backfill"`
}

// Marker backfill states (seen_value_definitions.marker_backfill_state).
const (
	MarkerBackfillPending   = "pending"
	MarkerBackfillRunning   = "running"
	MarkerBackfillComplete  = "complete"
	MarkerBackfillNotNeeded = "not_needed"
	MarkerBackfillSkipped   = "skipped"
)

// SeenValueMarkerBackfill is the progress of a set's marker backfill: one
// keyset pass over the tenant table that creates approximate markers
// (SeenValueRecordMarker.Approximate) for records that have none.
type SeenValueMarkerBackfill struct {
	// State is pending, running, complete, not_needed (sets created after
	// migration 000011, whose records all have exact markers) or skipped
	// (the set was disabled first).
	State string `json:"state"`
	// RecordsScanned counts tenant records visited; MarkersCreated the
	// approximate markers written.
	RecordsScanned int64      `json:"records_scanned"`
	MarkersCreated int64      `json:"markers_created"`
	UpdatedAt      *time.Time `json:"updated_at,omitempty"`
	CompletedAt    *time.Time `json:"completed_at,omitempty"`
}

func (d SeenValueDefinition) Validate() error {
	if strings.TrimSpace(d.Name) == "" {
		return fmt.Errorf("name is required")
	}
	if d.EntityField == d.ValueField {
		return fmt.Errorf("entity_field and value_field must differ")
	}
	if d.CardinalityCap < 1 || d.CardinalityCap > MaxSeenValueCardinalityCap {
		return fmt.Errorf("cardinality_cap must be between 1 and %d", MaxSeenValueCardinalityCap)
	}
	if d.RetentionDays < 1 || d.RetentionDays > MaxSeenValueRetentionDays {
		return fmt.Errorf("retention_days must be between 1 and %d", MaxSeenValueRetentionDays)
	}
	return nil
}

// SeenValueSighting is one (entity, value) observation inside an ingest
// transaction, buffered and written in one statement at commit time. Each
// sighting also replaces the record marker of ObjectID (see
// SeenValueRecordMarker).
type SeenValueSighting struct {
	TenantID       string
	DefinitionID   string
	ObjectID       string
	EntityValue    string
	SeenValue      string
	SeenAt         time.Time
	CardinalityCap int
	// PairCleared marks a write that changed the record's (entity, value)
	// pair to one with a NULL entity or value. It is not a sighting: only the
	// record's marker is removed. EntityValue and SeenValue are empty.
	PairCleared bool
}

// SeenValueRecordMarker mirrors one row of
// core_ingestion.entity_seen_value_records_v1: the record's current
// (entity, value) pair in a set and SightedAt, the ingestion time of the
// write that gave the record that pair (the time of its own sighting in
// entity_seen_values). Writes that leave the pair unchanged do not move it.
// A consumer evaluating the record with that pair uses SightedAt as the
// trigger time of SeenBefore, so the record's own sighting is never "before"
// it. Markers exist for sightings recorded since migration 000008 and are
// pruned with the value rows after retention_days.
//
// Approximate markers (Approximate = true) were created by the marker
// backfill for records whose pair was set before migration 000008: the true
// sighting time T is unknown and only bounded, SightedNotBefore <= T <=
// SightedAt (SightedNotBefore nil: no lower bound). See
// SeenBeforeApproximateTrigger for the sound way to use them.
type SeenValueRecordMarker struct {
	ObjectID         string
	EntityValue      string
	SeenValue        string
	SightedAt        time.Time
	Approximate      bool
	SightedNotBefore *time.Time
}

// SeenValueRow mirrors one row of core_ingestion.entity_seen_values_v1.
type SeenValueRow struct {
	FirstSeenAt        time.Time
	LastSeenAt         time.Time
	PreviousLastSeenAt *time.Time
}

// SeenValueQuery is the reference read contract for "was this value seen for
// this entity before the triggering ingestion, within the lookback". All times
// are ingestion times; TriggerIngestedAt is the triggering record's ingestion
// time (ingested_at on the record.ingested event; the tenant row's updated_at
// written by that ingestion).
type SeenValueQuery struct {
	Row               *SeenValueRow // nil when no row exists
	EntityOverflowed  bool
	CoverageStart     time.Time // definition created_at: nothing earlier was recorded
	RetentionDays     int
	TriggerIngestedAt time.Time
	Lookback          time.Duration
	// EvaluatedAt is when the question is asked (zero or earlier than
	// TriggerIngestedAt: TriggerIngestedAt). Rows whose last_seen_at is older
	// than EvaluatedAt - retention may have been pruned, so a window starting
	// before that is incomplete. This matters when the trigger time lies in
	// the past (a record marker, or a stored record evaluated later).
	EvaluatedAt time.Time
}

// SeenValueWindowCovered reports whether every sighting in a lookback window
// starting at windowStart is recorded: the window starts at or after the
// set's coverage start, the lookback fits the retention, and no row the
// window needs can have been pruned by the time of evaluation.
func SeenValueWindowCovered(coverageStart time.Time, retentionDays int, windowStart time.Time, lookback time.Duration, evaluatedAt, trigger time.Time) bool {
	retention := time.Duration(retentionDays) * 24 * time.Hour
	if evaluatedAt.IsZero() || evaluatedAt.Before(trigger) {
		evaluatedAt = trigger
	}
	return !windowStart.Before(coverageStart) && lookback <= retention &&
		!windowStart.Before(evaluatedAt.Add(-retention))
}

// SeenBefore answers the query with true, false, or nil when the stored data
// cannot decide it (overflowed entity, incomplete coverage, or the throttled
// last-seen time leaves the lookback boundary ambiguous). It never returns a
// definite answer that the data does not support, assuming ingestion times
// are non-decreasing in ingestion order up to clock skew between replicas.
func SeenBefore(q SeenValueQuery) *bool {
	yes, no := true, false
	if q.EntityOverflowed || q.Lookback <= 0 {
		return nil
	}
	te := q.TriggerIngestedAt
	windowStart := te.Add(-q.Lookback)
	// A definite "not seen" needs complete history over [windowStart, te).
	coverageOK := SeenValueWindowCovered(q.CoverageStart, q.RetentionDays, windowStart, q.Lookback, q.EvaluatedAt, te)
	answerNo := func() *bool {
		if !coverageOK {
			return nil
		}
		return &no
	}

	r := q.Row
	if r == nil {
		return answerNo()
	}
	// Nothing was recorded strictly before the trigger: the trigger (or a
	// simultaneous ingestion) is the first sighting.
	if !r.FirstSeenAt.Before(te) {
		return answerNo()
	}
	if !r.FirstSeenAt.Before(windowStart) {
		return &yes
	}

	// K = latest recorded last-seen update strictly before te. Unrecorded
	// sightings after K and before the next update are < K + throttle.
	var k time.Time
	switch {
	case r.LastSeenAt.Before(te):
		k = r.LastSeenAt
	case r.PreviousLastSeenAt != nil && r.PreviousLastSeenAt.Before(te):
		k = *r.PreviousLastSeenAt
	default:
		// Updates at or after te overwrote the history before te.
		return nil
	}
	if !k.Before(windowStart) {
		return &yes
	}
	if !k.Add(SeenValueLastSeenThrottle).After(windowStart) {
		return answerNo()
	}
	return nil
}

// SeenBeforeApproximateTrigger is the reference interpretation of an
// approximate record marker: the trigger time Te is only known to lie in
// [notBefore, notAfter] (SightedNotBefore, SightedAt). It answers true only
// when a recorded sighting lies before Te and inside Te's lookback for every
// Te in that range, that is in [notAfter - lookback, notBefore). It returns
// nil otherwise; it never returns false, because a sighting between
// notBefore and Te (by another record) cannot be told apart from the
// record's own sighting. A nil notBefore (no lower bound) always gives nil.
//
// Clock assumption: notBefore is the database time at the record's creation
// and sighting times are ingestion-service times; the answer is sound while
// the skew between the two clocks is smaller than the gap between the
// record's creation and any other record's sighting it relies on.
func SeenBeforeApproximateTrigger(q SeenValueQuery, notBefore *time.Time, notAfter time.Time) *bool {
	if notBefore == nil || notAfter.Before(*notBefore) {
		return nil
	}
	narrowed := q
	narrowed.TriggerIngestedAt = *notBefore
	narrowed.Lookback = q.Lookback - notAfter.Sub(*notBefore)
	if narrowed.Lookback <= 0 {
		return nil
	}
	if narrowed.EvaluatedAt.IsZero() || narrowed.EvaluatedAt.Before(notAfter) {
		narrowed.EvaluatedAt = notAfter
	}
	if r := SeenBefore(narrowed); r != nil && *r {
		return r
	}
	return nil
}
