package ast_eval

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"net/netip"
	"sort"
	"strconv"
	"strings"
	"time"

	domainast "github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/domain/ast"
	"github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/ports"
)

// Statistical rule functions (STATISTICAL_INTELLIGENCE_PLAN.md §3.5).
//
// profile_stat, z_score, percentile_rank, ratio_to_baseline and
// time_of_day_rarity read one entity profile; is_novel reads one seen-value
// pair. All are cost tier 1. Each answers null (the rule is skipped) instead of
// a number whenever the stored data cannot support an answer: no profile row,
// definition not ready, insufficient history, a missing statistic, or an
// undetermined seen-value answer. Database errors are returned as errors, like
// every other repository-backed function.

const (
	FunctionProfileStat      = "profile_stat"
	FunctionZScore           = "z_score"
	FunctionPercentileRank   = "percentile_rank"
	FunctionRatioToBaseline  = "ratio_to_baseline"
	FunctionIsNovel          = "is_novel"
	FunctionTimeOfDayRarity  = "time_of_day_rarity"
	MaxIsNovelLookback       = 1095 * 24 * time.Hour
	maxStatisticalNameLength = 200
	hoursPerWeek             = 168
)

// Null reasons recorded in evidence details.
const (
	statReasonProfileNotFound       = "profile_not_found"
	statReasonDefinitionNotReady    = "definition_not_ready"
	statReasonEntityFieldMissing    = "entity_field_not_on_trigger"
	statReasonEntityValueMissing    = "entity_value_missing"
	statReasonUnsupportedKeyType    = "unsupported_key_type"
	statReasonNoProfileRow          = "no_profile_row"
	statReasonInsufficientHistory   = "insufficient_history"
	statReasonStatisticUnavailable  = "statistic_unavailable"
	statReasonZeroVariance          = "zero_variance"
	statReasonZeroBaseline          = "zero_baseline"
	statReasonBelowLowestPercentile = "below_lowest_exposed_percentile"
	statReasonAnchorsInconsistent   = "percentile_anchors_inconsistent"
	statReasonNoActivity            = "no_activity"
	statReasonSetNotFound           = "set_not_found"
	statReasonSetDisabled           = "set_disabled"
	statReasonValueFieldMissing     = "value_field_not_in_model"
	statReasonTriggerTimeUnknown    = "trigger_ingestion_time_unknown"
	statReasonEntityOverflowed      = "entity_overflowed"
	statReasonIncompleteCoverage    = "incomplete_coverage"
	statReasonThrottleAmbiguous     = "last_seen_throttle_ambiguous"
	// The record's marker is approximate (ingestion's marker backfill) and
	// has no lower bound: its true sighting time is unknown, so no answer is
	// sound.
	statReasonApproximateUnbounded = "approximate_marker_unbounded"
	// The record's marker is approximate and no recorded sighting lies
	// before every possible trigger time and inside every possible window.
	statReasonApproximateUndetermined = "approximate_marker_undetermined"
)

// SeenValueSightingProbeLimit bounds the markers the exclusion-aware probe
// reads for one pair (most recent first).
const SeenValueSightingProbeLimit = 64

// TriggerIngestedAtSource values describe where Runtime.TriggerIngestedAt came
// from (recorded in is_novel evidence). is_novel's trigger_time_source is one
// of these or TriggerTimeSourceRecordMarker / TriggerTimeSourceDecisionTime.
const (
	TriggerIngestedAtSourceIngestionEvent = "ingestion_event"
	TriggerIngestedAtSourceStoredRecord   = "stored_record"
	// TriggerTimeSourceRecordMarker: the record's seen-value marker, the
	// ingestion time of the write that established its current pair.
	TriggerTimeSourceRecordMarker = "record_marker"
	// TriggerTimeSourceDecisionTime: the pair is not established by the
	// stored record, so the payload is a use at the time of the decision.
	TriggerTimeSourceDecisionTime = "decision_time"
	// TriggerTimeSourceRecordMarkerApproximate: the record's marker names
	// the pair but is approximate, so the trigger time is only bounded by
	// [record_marker_sighted_not_before, record_marker_sighted_at].
	TriggerTimeSourceRecordMarkerApproximate = "record_marker_approximate"
)

type profileStatSpec struct {
	// needsValues is true for statistics derived from the value field; they
	// are always null on lookup_count profiles.
	needsValues bool
	// ratioBaseline marks statistics allowed as a ratio_to_baseline
	// denominator (location statistics in the value's own unit).
	ratioBaseline bool
	get           func(ports.EntityProfile) *float64
}

func sqrtOf(v *float64) *float64 {
	if v == nil || *v < 0 {
		return nil
	}
	s := math.Sqrt(*v)
	return &s
}

func countOf(n int64) *float64 {
	f := float64(n)
	return &f
}

// profileStats is the closed set of statistic names accepted by profile_stat
// (and, where ratioBaseline is set, by ratio_to_baseline). Lower-tail
// statistics (min, p01, p05, p10) are not ratio baselines: they sit close to
// zero for most value distributions, so a ratio to them is unstable and
// says little. Names map to
// core_ingestion.entity_profiles_v1 columns:
//
//	mean, variance, stddev, cap                -> value_* (winsorized at value_cap, histogram-derived)
//	p01, p05, p10, p25, p50, p75, p90, p95, p99 -> value_pNN (winsorized at value_cap, histogram-derived)
//	min, max                                   -> value_min, value_max (lowest / highest histogram bin;
//	                                              max is NOT winsorized, so max >= cap)
//	raw_mean, raw_variance, raw_stddev         -> raw_value_* (exact, uncapped)
//	sample_count, row_count                    -> sample_count, row_count
//	hourly_count_p50/p95/p99                   -> rows per complete hour, zero hours included
//	hourly_sum_p50/p95/p99                     -> value sum per complete hour, zero hours included
var profileStats = map[string]profileStatSpec{
	"mean":             {needsValues: true, ratioBaseline: true, get: func(p ports.EntityProfile) *float64 { return p.ValueMean }},
	"variance":         {needsValues: true, get: func(p ports.EntityProfile) *float64 { return p.ValueVariance }},
	"stddev":           {needsValues: true, get: func(p ports.EntityProfile) *float64 { return sqrtOf(p.ValueVariance) }},
	"min":              {needsValues: true, get: func(p ports.EntityProfile) *float64 { return p.ValueMin }},
	"p01":              {needsValues: true, get: func(p ports.EntityProfile) *float64 { return p.ValueP01 }},
	"p05":              {needsValues: true, get: func(p ports.EntityProfile) *float64 { return p.ValueP05 }},
	"p10":              {needsValues: true, get: func(p ports.EntityProfile) *float64 { return p.ValueP10 }},
	"p25":              {needsValues: true, ratioBaseline: true, get: func(p ports.EntityProfile) *float64 { return p.ValueP25 }},
	"p50":              {needsValues: true, ratioBaseline: true, get: func(p ports.EntityProfile) *float64 { return p.ValueP50 }},
	"p75":              {needsValues: true, ratioBaseline: true, get: func(p ports.EntityProfile) *float64 { return p.ValueP75 }},
	"p90":              {needsValues: true, ratioBaseline: true, get: func(p ports.EntityProfile) *float64 { return p.ValueP90 }},
	"p95":              {needsValues: true, ratioBaseline: true, get: func(p ports.EntityProfile) *float64 { return p.ValueP95 }},
	"p99":              {needsValues: true, ratioBaseline: true, get: func(p ports.EntityProfile) *float64 { return p.ValueP99 }},
	"cap":              {needsValues: true, ratioBaseline: true, get: func(p ports.EntityProfile) *float64 { return p.ValueCap }},
	"max":              {needsValues: true, ratioBaseline: true, get: func(p ports.EntityProfile) *float64 { return p.ValueMax }},
	"raw_mean":         {needsValues: true, ratioBaseline: true, get: func(p ports.EntityProfile) *float64 { return p.RawValueMean }},
	"raw_variance":     {needsValues: true, get: func(p ports.EntityProfile) *float64 { return p.RawValueVariance }},
	"raw_stddev":       {needsValues: true, get: func(p ports.EntityProfile) *float64 { return sqrtOf(p.RawValueVariance) }},
	"sample_count":     {get: func(p ports.EntityProfile) *float64 { return countOf(p.SampleCount) }},
	"row_count":        {get: func(p ports.EntityProfile) *float64 { return countOf(p.RowCount) }},
	"hourly_count_p50": {ratioBaseline: true, get: func(p ports.EntityProfile) *float64 { return p.HourlyCountP50 }},
	"hourly_count_p95": {ratioBaseline: true, get: func(p ports.EntityProfile) *float64 { return p.HourlyCountP95 }},
	"hourly_count_p99": {ratioBaseline: true, get: func(p ports.EntityProfile) *float64 { return p.HourlyCountP99 }},
	"hourly_sum_p50":   {needsValues: true, ratioBaseline: true, get: func(p ports.EntityProfile) *float64 { return p.HourlySumP50 }},
	"hourly_sum_p95":   {needsValues: true, ratioBaseline: true, get: func(p ports.EntityProfile) *float64 { return p.HourlySumP95 }},
	"hourly_sum_p99":   {needsValues: true, ratioBaseline: true, get: func(p ports.EntityProfile) *float64 { return p.HourlySumP99 }},
}

// ProfileStatNames returns the statistic names accepted by profile_stat.
func ProfileStatNames() []string {
	out := make([]string, 0, len(profileStats))
	for name := range profileStats {
		out = append(out, name)
	}
	sort.Strings(out)
	return out
}

// RatioBaselineStatNames returns the statistic names accepted as the
// ratio_to_baseline denominator.
func RatioBaselineStatNames() []string {
	out := make([]string, 0, len(profileStats))
	for name, spec := range profileStats {
		if spec.ratioBaseline {
			out = append(out, name)
		}
	}
	sort.Strings(out)
	return out
}

// ProfileStatNeedsValues reports whether stat is derived from the value field
// (and is therefore always null on a lookup_count profile).
func ProfileStatNeedsValues(stat string) bool {
	return profileStats[stat].needsValues
}

// StatisticsCache is scoped to one decision evaluation. Several statistical
// functions on the same profile, entity or seen-value pair share one read.
type StatisticsCache struct {
	profileDefs  keyedResultCache[ports.ProfileDefinition]
	profiles     keyedResultCache[ports.EntityProfile]
	sets         keyedResultCache[ports.SeenValueSet]
	observations keyedResultCache[ports.SeenValueObservation]
	sightings    keyedResultCache[ports.SeenValueSightingProbe]
}

func NewStatisticsCache() *StatisticsCache {
	return &StatisticsCache{
		profileDefs:  newKeyedResultCache[ports.ProfileDefinition](),
		profiles:     newKeyedResultCache[ports.EntityProfile](),
		sets:         newKeyedResultCache[ports.SeenValueSet](),
		observations: newKeyedResultCache[ports.SeenValueObservation](),
		sightings:    newKeyedResultCache[ports.SeenValueSightingProbe](),
	}
}

func (r Runtime) profileDefinition(ctx context.Context, name, scope string) (ports.ProfileDefinition, bool, error) {
	if r.ProfileReader == nil {
		return ports.ProfileDefinition{}, false, fmt.Errorf("profile reader is not configured")
	}
	load := func() (ports.ProfileDefinition, bool, error) {
		return r.ProfileReader.ProfileDefinition(ctx, r.TenantID, name, scope)
	}
	if r.StatisticsCache == nil {
		return load()
	}
	return r.StatisticsCache.profileDefs.get(scope+"\x00"+name, load)
}

func (r Runtime) entityProfile(ctx context.Context, def ports.ProfileDefinition, entity, partition string) (ports.EntityProfile, bool, error) {
	load := func() (ports.EntityProfile, bool, error) {
		return r.ProfileReader.EntityProfile(ctx, r.TenantID, def, entity, partition)
	}
	if r.StatisticsCache == nil {
		return load()
	}
	key := def.DefinitionID + "\x00" + def.Scope + "\x00" + def.ProfileName + "\x00" + entity + "\x00" + partition
	return r.StatisticsCache.profiles.get(key, load)
}

func (r Runtime) seenValueSet(ctx context.Context, name string) (ports.SeenValueSet, bool, error) {
	if r.SeenValueReader == nil {
		return ports.SeenValueSet{}, false, fmt.Errorf("seen-value reader is not configured")
	}
	load := func() (ports.SeenValueSet, bool, error) {
		return r.SeenValueReader.SeenValueSet(ctx, r.TenantID, name)
	}
	if r.StatisticsCache == nil {
		return load()
	}
	return r.StatisticsCache.sets.get(name, load)
}

func (r Runtime) seenValueObservation(ctx context.Context, set ports.SeenValueSet, entity, value string) (ports.SeenValueObservation, error) {
	load := func() (ports.SeenValueObservation, bool, error) {
		obs, err := r.SeenValueReader.SeenValueObservation(ctx, r.TenantID, set, entity, value, r.ObjectID)
		return obs, true, err
	}
	if r.StatisticsCache == nil {
		obs, _, err := load()
		return obs, err
	}
	key := set.DefinitionID + "\x00" + set.SetName + "\x00" + entity + "\x00" + value + "\x00" + r.ObjectID
	obs, _, err := r.StatisticsCache.observations.get(key, load)
	return obs, err
}

// seenValueSighting runs the exclusion-aware probe once per decision for a
// (set, pair, record, window). ok is false when the reader does not offer it.
func (r Runtime) seenValueSighting(ctx context.Context, set ports.SeenValueSet, entity, value string, from, to time.Time) (ports.SeenValueSightingProbe, bool, error) {
	probeReader, ok := r.SeenValueReader.(ports.SeenValueSightingReader)
	if !ok {
		return ports.SeenValueSightingProbe{}, false, nil
	}
	load := func() (ports.SeenValueSightingProbe, bool, error) {
		probe, err := probeReader.SeenValueNonExcludedSighting(ctx, r.TenantID, set, entity, value, r.ObjectID, from, to, SeenValueSightingProbeLimit)
		return probe, true, err
	}
	if r.StatisticsCache == nil {
		return load()
	}
	key := set.DefinitionID + "\x00" + entity + "\x00" + value + "\x00" + r.ObjectID + "\x00" + from.Format(time.RFC3339Nano) + "\x00" + to.Format(time.RFC3339Nano)
	return r.StatisticsCache.sightings.get(key, load)
}

// StatisticKeyText converts a field value to the text ingestion stores as an
// entity, partition or seen value: the PostgreSQL `column::text` rendering of
// the tenant column. present is false for null; supported is false for field
// types whose text rendering is not reproduced here (float, timestamp).
func StatisticKeyText(value any, fieldType string) (text string, present bool, supported bool) {
	if value == nil {
		return "", false, StatisticKeyTypeSupported(fieldType)
	}
	switch strings.ToLower(strings.TrimSpace(fieldType)) {
	case "string", "text":
		s, ok := value.(string)
		return s, true, ok
	case "bool", "boolean":
		b, ok := value.(bool)
		if !ok {
			return "", true, false
		}
		return strconv.FormatBool(b), true, true
	case "int", "integer":
		switch n := value.(type) {
		case int64:
			return strconv.FormatInt(n, 10), true, true
		case int:
			return strconv.FormatInt(int64(n), 10), true, true
		case int32:
			return strconv.FormatInt(int64(n), 10), true, true
		default:
			if r, ok := numericRat(value); ok && r.IsInt() && r.Num().IsInt64() {
				return r.Num().String(), true, true
			}
			return "", true, false
		}
	case "ip_address", "inet", "ip":
		s, ok := value.(string)
		if !ok {
			return "", true, false
		}
		addr, err := netip.ParseAddr(strings.TrimSpace(s))
		if err != nil || addr.Zone() != "" {
			return "", true, false
		}
		// text(inet) always carries the mask length; a host value has the full one.
		if addr.Is4() {
			return addr.String() + "/32", true, true
		}
		return addr.String() + "/128", true, true
	default:
		return "", true, false
	}
}

// StatisticKeyTypeSupported reports whether a model field type can serve as an
// entity, partition or seen-value key.
func StatisticKeyTypeSupported(fieldType string) bool {
	switch strings.ToLower(strings.TrimSpace(fieldType)) {
	case "string", "text", "bool", "boolean", "int", "integer", "ip_address", "inet", "ip":
		return true
	default:
		return false
	}
}

// profileResolution is the outcome of locating the profile row for the
// trigger record, including the peer-group fallback.
type profileResolution struct {
	profileName    string
	scope          string
	fallback       bool
	entityReason   string
	definition     ports.ProfileDefinition
	entityField    string
	entityValue    string
	partitionField string
	partitionValue string
	row            ports.EntityProfile
	usable         bool
	reason         string
}

func (r Runtime) triggerFieldType(field string) (string, bool) {
	if r.Model == nil {
		return "", false
	}
	table, ok := r.Model.Tables[r.ObjectType]
	if !ok {
		return "", false
	}
	f, ok := table.Fields[field]
	if !ok {
		return "", false
	}
	return f.Type, true
}

// resolveProfileScope locates the row of one profile scope for the trigger
// record. reason is set when the row cannot be used.
func resolveProfileScope(ctx context.Context, runtime Runtime, name, scope string) (profileResolution, error) {
	res := profileResolution{profileName: name, scope: scope}
	def, found, err := runtime.profileDefinition(ctx, name, scope)
	if err != nil {
		return res, err
	}
	if !found {
		res.reason = statReasonProfileNotFound
		return res, nil
	}
	res.definition = def
	res.entityField, res.partitionField = def.EntityField, def.PartitionField
	if def.Status != ports.ProfileDefinitionStatusReady {
		res.reason = statReasonDefinitionNotReady
		return res, nil
	}
	entityType, ok := runtime.triggerFieldType(def.EntityField)
	if !ok {
		res.reason = statReasonEntityFieldMissing
		return res, nil
	}
	entity, present, supported := StatisticKeyText(runtime.Fields[def.EntityField], entityType)
	switch {
	case !supported:
		res.reason = statReasonUnsupportedKeyType
		return res, nil
	case !present:
		res.reason = statReasonEntityValueMissing
		return res, nil
	}
	res.entityValue = entity
	if def.PartitionField != "" {
		partitionType, ok := runtime.triggerFieldType(def.PartitionField)
		if !ok {
			res.reason = statReasonEntityFieldMissing
			return res, nil
		}
		// Ingestion stores a null partition value as ''.
		partition, _, supported := StatisticKeyText(runtime.Fields[def.PartitionField], partitionType)
		if !supported {
			res.reason = statReasonUnsupportedKeyType
			return res, nil
		}
		res.partitionValue = partition
	}
	row, found, err := runtime.entityProfile(ctx, def, res.entityValue, res.partitionValue)
	if err != nil {
		return res, err
	}
	if !found {
		res.reason = statReasonNoProfileRow
		return res, nil
	}
	res.row = row
	switch {
	case row.DefinitionStatus != ports.ProfileDefinitionStatusReady:
		res.reason = statReasonDefinitionNotReady
	case !row.SufficientHistory:
		res.reason = statReasonInsufficientHistory
	default:
		res.usable = true
	}
	return res, nil
}

// peerFallbackReasons are data conditions of the entity profile under which
// the peer-group profile (same name, scope peer_group, keyed by the segment
// field of the trigger record) is used when one is configured. Configuration
// conditions (definition not ready, unsupported key) never fall back.
var peerFallbackReasons = map[string]bool{
	statReasonProfileNotFound:     true,
	statReasonNoProfileRow:        true,
	statReasonInsufficientHistory: true,
	statReasonEntityValueMissing:  true,
}

func resolveProfile(ctx context.Context, runtime Runtime, name string) (profileResolution, error) {
	entity, err := resolveProfileScope(ctx, runtime, name, ports.ProfileScopeEntity)
	if err != nil || entity.usable || !peerFallbackReasons[entity.reason] {
		return entity, err
	}
	peer, err := resolveProfileScope(ctx, runtime, name, ports.ProfileScopePeerGroup)
	if err != nil {
		return entity, err
	}
	if !peer.usable {
		return entity, nil
	}
	peer.fallback = true
	peer.entityReason = entity.reason
	return peer, nil
}

func profileNameArg(node domainast.Node) (string, error) {
	name, ok := constantStringNode(node.NamedChildren["profile"])
	if !ok || strings.TrimSpace(name) == "" {
		return "", fmt.Errorf("%s named child \"profile\" must be a constant string", node.Function)
	}
	return name, nil
}

func formatTimePtr(t *time.Time) any {
	if t == nil {
		return nil
	}
	return t.UTC().Format(time.RFC3339Nano)
}

func (res profileResolution) details() map[string]any {
	d := map[string]any{
		"profile": res.profileName,
		"scope":   res.scope,
	}
	if res.fallback {
		d["peer_group_fallback"] = true
		d["entity_profile_reason"] = res.entityReason
	}
	if res.entityField != "" {
		d["entity_field"] = res.entityField
		d["entity_value"] = res.entityValue
	}
	if res.partitionField != "" {
		d["partition_field"] = res.partitionField
		d["partition_value"] = res.partitionValue
	}
	if res.definition.DefinitionID != "" {
		d["definition_status"] = res.definition.Status
		d["min_samples"] = res.definition.MinSamples
	}
	if res.row.DefinitionID != "" {
		d["definition_status"] = res.row.DefinitionStatus
		d["min_samples"] = res.row.MinSamples
		d["sample_count"] = res.row.SampleCount
		d["row_count"] = res.row.RowCount
		d["sufficient_history"] = res.row.SufficientHistory
		d["computed_at"] = res.row.ComputedAt.UTC().Format(time.RFC3339Nano)
		d["value_window_start"] = res.row.ValueWindowStart.UTC().Format(time.RFC3339Nano)
		d["value_window_end"] = res.row.ValueWindowEnd.UTC().Format(time.RFC3339Nano)
		d["histogram_relative_error"] = res.row.HistogramRelativeError
		d["profile_model_version"] = res.row.ProfileModelVersion
	}
	if !res.usable {
		d["null_reason"] = res.reason
	}
	return d
}

// statisticOutcome is the value of a statistical function and its evidence.
type statisticOutcome struct {
	value   any
	details map[string]any
}

func nullOutcome(details map[string]any, reason string) statisticOutcome {
	details["null_reason"] = reason
	return statisticOutcome{value: nil, details: details}
}

func evalNamedNumber(ctx context.Context, node domainast.Node, name string, runtime Runtime) (float64, error) {
	child, ok := node.NamedChildren[name]
	if !ok {
		return 0, fmt.Errorf("%s requires named child %q", node.Function, name)
	}
	value, err := EvaluateNode(ctx, child, runtime)
	if err != nil {
		return 0, err
	}
	number, ok := toFloat(value)
	if !ok {
		if err := nullOperandError(node.Function, name, value); err != nil {
			return 0, err
		}
		return 0, fmt.Errorf("%s named child %q must resolve to number", node.Function, name)
	}
	return number, nil
}

// evaluateStatistic evaluates one statistical function and returns its value
// and evidence details. All reads go through the per-decision cache, so
// calling it again for evidence adds no database reads.
func evaluateStatistic(ctx context.Context, node domainast.Node, runtime Runtime) (statisticOutcome, error) {
	canonical := canonicalFunctionName(node.Function)
	if canonical == FunctionIsNovel {
		return evaluateIsNovel(ctx, node, runtime)
	}
	name, err := profileNameArg(node)
	if err != nil {
		return statisticOutcome{}, err
	}
	// Operands are evaluated before the profile so that a null operand skips
	// the rule exactly as it does for every other function.
	var operand float64
	var stamp time.Time
	switch canonical {
	case FunctionZScore, FunctionPercentileRank:
		if operand, err = evalNamedNumber(ctx, node, "value", runtime); err != nil {
			return statisticOutcome{}, err
		}
	case FunctionRatioToBaseline:
		if operand, err = evalNamedNumber(ctx, node, "aggregate", runtime); err != nil {
			return statisticOutcome{}, err
		}
	case FunctionTimeOfDayRarity:
		child, ok := node.NamedChildren["timestamp"]
		if !ok {
			return statisticOutcome{}, fmt.Errorf("%s requires named child \"timestamp\"", node.Function)
		}
		raw, err := EvaluateNode(ctx, child, runtime)
		if err != nil {
			return statisticOutcome{}, err
		}
		if err := nullOperandError(node.Function, "timestamp", raw); err != nil {
			return statisticOutcome{}, err
		}
		parsed, ok := parseTimeValue(raw)
		if !ok {
			return statisticOutcome{}, fmt.Errorf("%s named child \"timestamp\" must resolve to a timestamp", node.Function)
		}
		stamp = parsed
	}
	var stat string
	if canonical == FunctionProfileStat || canonical == FunctionRatioToBaseline {
		stat, _ = constantStringNode(node.NamedChildren["stat"])
		spec, ok := profileStats[stat]
		if !ok || (canonical == FunctionRatioToBaseline && !spec.ratioBaseline) {
			return statisticOutcome{}, fmt.Errorf("%s: unsupported stat %q", node.Function, stat)
		}
	}

	res, err := resolveProfile(ctx, runtime, name)
	if err != nil {
		return statisticOutcome{}, err
	}
	details := res.details()
	if stat != "" {
		details["stat"] = stat
	}
	if !res.usable {
		return statisticOutcome{value: nil, details: details}, nil
	}
	row := res.row

	switch canonical {
	case FunctionProfileStat:
		v := profileStats[stat].get(row)
		if v == nil {
			return nullOutcome(details, statReasonStatisticUnavailable), nil
		}
		details["baseline"] = *v
		return statisticOutcome{value: *v, details: details}, nil
	case FunctionRatioToBaseline:
		details["numerator"] = operand
		v := profileStats[stat].get(row)
		if v == nil {
			return nullOutcome(details, statReasonStatisticUnavailable), nil
		}
		details["baseline"] = *v
		if *v == 0 {
			return nullOutcome(details, statReasonZeroBaseline), nil
		}
		ratio := operand / *v
		return statisticOutcome{value: ratio, details: details}, nil
	case FunctionZScore:
		details["value"] = operand
		if row.ValueMean == nil || row.ValueVariance == nil {
			return nullOutcome(details, statReasonStatisticUnavailable), nil
		}
		stddev := math.Sqrt(*row.ValueVariance)
		details["mean"] = *row.ValueMean
		details["stddev"] = stddev
		if !(stddev > 0) {
			return nullOutcome(details, statReasonZeroVariance), nil
		}
		return statisticOutcome{value: (operand - *row.ValueMean) / stddev, details: details}, nil
	case FunctionPercentileRank:
		details["value"] = operand
		return percentileRankOutcome(operand, row, details), nil
	case FunctionTimeOfDayRarity:
		return timeOfDayRarityOutcome(stamp, row, details)
	default:
		return statisticOutcome{}, fmt.Errorf("unsupported statistical function %s", node.Function)
	}
}

type percentileAnchor struct {
	value float64
	rank  float64
}

const percentileRankTolerance = 1e-9

// percentileQuantileAnchors are the value quantiles of entity_profiles_v1 in
// increasing rank order. p50, p95 and p99 exist on every row with values; the
// others (ingestion 000007) are nil until the row is recomputed.
var percentileQuantileAnchors = []struct {
	rank float64
	get  func(ports.EntityProfile) *float64
}{
	{1, func(p ports.EntityProfile) *float64 { return p.ValueP01 }},
	{5, func(p ports.EntityProfile) *float64 { return p.ValueP05 }},
	{10, func(p ports.EntityProfile) *float64 { return p.ValueP10 }},
	{25, func(p ports.EntityProfile) *float64 { return p.ValueP25 }},
	{50, func(p ports.EntityProfile) *float64 { return p.ValueP50 }},
	{75, func(p ports.EntityProfile) *float64 { return p.ValueP75 }},
	{90, func(p ports.EntityProfile) *float64 { return p.ValueP90 }},
	{95, func(p ports.EntityProfile) *float64 { return p.ValueP95 }},
	{99, func(p ports.EntityProfile) *float64 { return p.ValueP99 }},
}

// percentileAnchors builds the ordered (value, rank) anchors available on a
// profile row. ok is false when the anchors are not non-decreasing in rank,
// which would violate ingestion's contract and make interpolation
// meaningless.
//
//   - min at rank 0, when value_min is not null.
//   - each non-null pNN at rank NN whose quantile is at most cap_quantile.
//     A quantile above cap_quantile is winsorized to value_cap, so its stored
//     value is not its true quantile and it is left out. (With the default
//     cap_quantile 0.999 no quantile anchor is left out.)
//   - cap at rank 100*cap_quantile, when value_cap is not null,
//     cap_quantile < 1, no quantile anchor already has that rank, and the cap
//     is strictly above the highest anchor so far.
//   - max at rank 100, when value_max is not null. value_max is not
//     winsorized.
//
// p50, p95 and p99 are required (null otherwise, as before 000007): they are
// present on every row that has values, so their absence means no value
// statistics.
func percentileAnchors(row ports.EntityProfile) (anchors []percentileAnchor, ok bool) {
	if row.ValueP50 == nil || row.ValueP95 == nil || row.ValueP99 == nil {
		return nil, true
	}
	if row.ValueMin != nil {
		anchors = append(anchors, percentileAnchor{*row.ValueMin, 0})
	}
	capped := row.ValueCap != nil && row.CapQuantile < 1
	capRank := 100 * row.CapQuantile
	capRankTaken := false
	for _, q := range percentileQuantileAnchors {
		v := q.get(row)
		// Ranks are compared with a tolerance because 100*cap_quantile is
		// computed in floating point.
		if v == nil || (capped && q.rank > capRank+percentileRankTolerance) {
			continue
		}
		if math.Abs(q.rank-capRank) <= percentileRankTolerance {
			capRankTaken = true
		}
		anchors = append(anchors, percentileAnchor{*v, q.rank})
	}
	if capped && !capRankTaken && (len(anchors) == 0 || *row.ValueCap > anchors[len(anchors)-1].value) {
		anchors = append(anchors, percentileAnchor{*row.ValueCap, capRank})
	}
	if row.ValueMax != nil {
		anchors = append(anchors, percentileAnchor{*row.ValueMax, 100})
	}
	for i := 1; i < len(anchors); i++ {
		if anchors[i].value < anchors[i-1].value {
			return anchors, false
		}
	}
	return anchors, true
}

// percentileRankOutcome approximates the 0-100 rank of value in the entity's
// value history by linear interpolation between the anchors of
// percentileAnchors (uniform density inside each bracket). With lo the
// highest anchor whose value is <= value (ties resolve to the highest such
// anchor) and hi the next anchor:
//
//   - lo and hi exist: rank = lo.rank + (value-lo.value)/(hi.value-lo.value)
//   - (hi.rank-lo.rank); bracket [lo.rank, hi.rank]. At an anchor the
//     result is that anchor's rank.
//   - value at or above the highest anchor: the highest anchor's rank;
//     bracket [rank, 100]. When max is available that is 100 with bracket
//     [100, 100]; otherwise the result is the lower bound of the bracket.
//   - value below the lowest anchor: when min is available (rank 0) the
//     result is 0 with bracket [0, 0]; otherwise the rank cannot be bounded
//     usefully and the result is null (below_lowest_exposed_percentile) with
//     bracket [0, lowest rank].
//
// Brackets treat the stored anchors as exact; the anchors themselves carry
// the histogram's relative error (histogram_relative_error).
func percentileRankOutcome(value float64, row ports.EntityProfile, details map[string]any) statisticOutcome {
	anchors, ok := percentileAnchors(row)
	if len(anchors) == 0 {
		return nullOutcome(details, statReasonStatisticUnavailable)
	}
	exposed := make(map[string]any, len(anchors))
	for _, a := range anchors {
		exposed[strconv.FormatFloat(a.rank, 'f', -1, 64)] = a.value
	}
	details["percentile_anchors"] = exposed
	if !ok {
		return nullOutcome(details, statReasonAnchorsInconsistent)
	}
	if value < anchors[0].value {
		details["rank_lower"] = 0.0
		details["rank_upper"] = anchors[0].rank
		if anchors[0].rank == 0 {
			return statisticOutcome{value: 0.0, details: details}
		}
		return nullOutcome(details, statReasonBelowLowestPercentile)
	}
	lo := 0
	for i := range anchors {
		if anchors[i].value <= value {
			lo = i
		}
	}
	if lo == len(anchors)-1 {
		details["rank_lower"] = anchors[lo].rank
		details["rank_upper"] = 100.0
		return statisticOutcome{value: anchors[lo].rank, details: details}
	}
	hi := anchors[lo+1]
	low := anchors[lo]
	rank := low.rank + (value-low.value)/(hi.value-low.value)*(hi.rank-low.rank)
	details["rank_lower"] = low.rank
	details["rank_upper"] = hi.rank
	return statisticOutcome{value: rank, details: details}
}

// HourOfWeekIndex maps a time to 0..167 in UTC with Monday 00:00 = 0, the
// layout of entity_profiles_v1.hour_of_week_counts.
func HourOfWeekIndex(t time.Time) int {
	u := t.UTC()
	return ((int(u.Weekday())+6)%7)*24 + u.Hour()
}

// TimeOfDayRarity computes 1 - S/(N+168), where c_k are the hour-of-week
// counts, N = sum(c_k), h is the hour-of-week bucket of the timestamp and
// S = sum over buckets k with c_k <= c_h of (c_k + 1). It is the share of the
// entity's (add-one smoothed) activity that falls outside buckets at most as
// busy as h: 0 for the entity's busiest bucket, approaching 1 for a bucket
// with no activity when history is long. Add-one smoothing keeps thin
// histories from scoring every unseen hour as maximally rare. ok is false
// when there is no activity.
func TimeOfDayRarity(counts []int64, hour int) (rarity float64, total int64, ok bool) {
	if len(counts) != hoursPerWeek || hour < 0 || hour >= hoursPerWeek {
		return 0, 0, false
	}
	for _, c := range counts {
		total += c
	}
	if total <= 0 {
		return 0, total, false
	}
	target := counts[hour]
	var mass float64
	for _, c := range counts {
		if c <= target {
			mass += float64(c) + 1
		}
	}
	return 1 - mass/(float64(total)+hoursPerWeek), total, true
}

func timeOfDayRarityOutcome(stamp time.Time, row ports.EntityProfile, details map[string]any) (statisticOutcome, error) {
	if len(row.HourOfWeekCounts) != hoursPerWeek {
		return statisticOutcome{}, fmt.Errorf("time_of_day_rarity: profile hour_of_week_counts has %d buckets, want %d", len(row.HourOfWeekCounts), hoursPerWeek)
	}
	hour := HourOfWeekIndex(stamp)
	details["timestamp"] = stamp.UTC().Format(time.RFC3339Nano)
	details["hour_of_week"] = hour
	details["hour_count"] = row.HourOfWeekCounts[hour]
	rarity, total, ok := TimeOfDayRarity(row.HourOfWeekCounts, hour)
	details["total_count"] = total
	if !ok {
		return nullOutcome(details, statReasonNoActivity), nil
	}
	return statisticOutcome{value: rarity, details: details}, nil
}

// seenValueRow and seenValueQuery mirror ingestion.SeenValueRow and
// ingestion.SeenValueQuery (ingestion-service/internal/domain/ingestion/
// seen_values.go). LastSeenThrottle is read from the view
// (last_seen_throttle_seconds) rather than compiled in.
type seenValueRow struct {
	FirstSeenAt        time.Time
	LastSeenAt         time.Time
	PreviousLastSeenAt *time.Time
}

type seenValueQuery struct {
	Row               *seenValueRow
	EntityOverflowed  bool
	CoverageStart     time.Time
	RetentionDays     int
	TriggerIngestedAt time.Time
	Lookback          time.Duration
	LastSeenThrottle  time.Duration
	// EvaluatedAt mirrors ingestion.SeenValueQuery.EvaluatedAt.
	EvaluatedAt time.Time
}

// seenWindowCovered mirrors ingestion.SeenValueWindowCovered.
func seenWindowCovered(q seenValueQuery, windowStart time.Time) bool {
	retention := time.Duration(q.RetentionDays) * 24 * time.Hour
	evaluatedAt := q.EvaluatedAt
	if evaluatedAt.IsZero() || evaluatedAt.Before(q.TriggerIngestedAt) {
		evaluatedAt = q.TriggerIngestedAt
	}
	return !windowStart.Before(q.CoverageStart) && q.Lookback <= retention &&
		!windowStart.Before(evaluatedAt.Add(-retention))
}

// seenBefore reproduces ingestion.SeenBefore exactly: true, false, or nil when
// the stored data cannot decide (overflowed entity, incomplete coverage, or
// the throttled last-seen time leaves the lookback boundary ambiguous). All
// times are ingestion times; "before" is strictly before the trigger's
// ingestion time, which excludes the trigger's own sighting.
func seenBefore(q seenValueQuery) *bool {
	yes, no := true, false
	if q.EntityOverflowed || q.Lookback <= 0 {
		return nil
	}
	te := q.TriggerIngestedAt
	windowStart := te.Add(-q.Lookback)
	coverageOK := seenWindowCovered(q, windowStart)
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
	if !r.FirstSeenAt.Before(te) {
		return answerNo()
	}
	if !r.FirstSeenAt.Before(windowStart) {
		return &yes
	}

	var k time.Time
	switch {
	case r.LastSeenAt.Before(te):
		k = r.LastSeenAt
	case r.PreviousLastSeenAt != nil && r.PreviousLastSeenAt.Before(te):
		k = *r.PreviousLastSeenAt
	default:
		return nil
	}
	if !k.Before(windowStart) {
		return &yes
	}
	if !k.Add(q.LastSeenThrottle).After(windowStart) {
		return answerNo()
	}
	return nil
}

// seenBeforeApproximate mirrors ingestion.SeenBeforeApproximateTrigger: the
// trigger time is only known to lie in [notBefore, notAfter]. It answers true
// only when a recorded sighting lies before every possible trigger time and
// inside every possible window, that is in [notAfter - lookback, notBefore);
// nil otherwise, never false (a sighting between notBefore and the true
// trigger time cannot be told apart from the record's own). A nil notBefore
// always gives nil.
func seenBeforeApproximate(q seenValueQuery, notBefore *time.Time, notAfter time.Time) *bool {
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
	if r := seenBefore(narrowed); r != nil && *r {
		return r
	}
	return nil
}

// seenBeforeUnknownReason explains a nil seenBefore answer for evidence.
func seenBeforeUnknownReason(q seenValueQuery) string {
	if q.EntityOverflowed {
		return statReasonEntityOverflowed
	}
	if !seenWindowCovered(q, q.TriggerIngestedAt.Add(-q.Lookback)) {
		return statReasonIncompleteCoverage
	}
	return statReasonThrottleAmbiguous
}

// resolveIsNovelTriggerTime returns Te, the time of the trigger record's use
// of the (entity, value) pair, for every entry point alike:
//
//  1. The record's seen-value marker, when it names this pair (and, if the
//     evaluated version's ingestion time is known, was established no later
//     than it): the pair was established by that write, whose own sighting
//     is at exactly that time and so is never "before" Te. This covers a
//     decision requested after the record was ingested (inline or stored),
//     retries, and writes that did not change the pair.
//  2. Otherwise, the evaluated version's ingestion time when known (stored
//     row updated_at, record-ingested ingested_at): records sighted before
//     ingestion migration 000008 or before the set's coverage have no marker.
//  3. Otherwise (an inline payload whose pair the stored record has not
//     established: not ingested yet, ingested with another pair, or marker
//     pruned after retention), the payload's use happens at the decision.
//     For an accepted async request that is DecisionRequestedAt, so job
//     retries answer alike. Otherwise it is Now: every sighting visible to
//     the read was committed before it, and if clock skew between ingestion
//     replicas and this process stamps one at or after Now, Te moves just
//     past it (the window moves by the skew).
//
// ok is false only when no time is available at all (Now unset).
func resolveIsNovelTriggerTime(runtime Runtime, obs ports.SeenValueObservation, entity, seen string) (time.Time, string, bool) {
	upper := runtime.TriggerIngestedAt.UTC()
	if obs.RecordMarkerFound && obs.RecordEntityValue == entity && obs.RecordSeenValue == seen &&
		(runtime.TriggerIngestedAt.IsZero() || !obs.RecordSightedAt.After(upper)) {
		return obs.RecordSightedAt.UTC(), TriggerTimeSourceRecordMarker, true
	}
	if !runtime.TriggerIngestedAt.IsZero() {
		return upper, runtime.TriggerIngestedAtSource, true
	}
	if !runtime.DecisionRequestedAt.IsZero() {
		// An accepted async request: sightings recorded after acceptance are
		// after the payload's use, on every retry.
		return runtime.DecisionRequestedAt.UTC().Truncate(time.Microsecond), TriggerTimeSourceDecisionTime, true
	}
	if runtime.Now.IsZero() {
		return time.Time{}, "", false
	}
	te := runtime.Now.UTC().Truncate(time.Microsecond)
	if obs.ValueRowFound && !obs.LastSeenAt.Before(te) {
		// Committed before this read, so before the decision; only clock
		// skew can stamp it later. first_seen_at and previous_last_seen_at
		// never exceed last_seen_at.
		te = obs.LastSeenAt.UTC().Add(time.Microsecond)
	}
	return te, TriggerTimeSourceDecisionTime, true
}

// ParseIsNovelLookback validates an is_novel lookback constant (Go duration
// such as "720h" or ISO-8601 days/time such as "P30D").
func ParseIsNovelLookback(text string) (time.Duration, error) {
	d, err := parseDurationValue(strings.TrimSpace(text))
	if err != nil {
		return 0, err
	}
	if d <= 0 {
		return 0, fmt.Errorf("lookback must be positive")
	}
	if d > MaxIsNovelLookback {
		return 0, fmt.Errorf("lookback must not exceed %s", MaxIsNovelLookback)
	}
	return d, nil
}

func (r Runtime) modelFieldType(table, field string) (string, bool) {
	if r.Model == nil {
		return "", false
	}
	t, ok := r.Model.Tables[table]
	if !ok {
		return "", false
	}
	f, ok := t.Fields[field]
	if !ok {
		return "", false
	}
	return f.Type, true
}

// evaluateIsNovel answers true when the entity has not used the value within
// the lookback before the trigger record's use of it, false when it has, and
// null when the stored data cannot decide. The trigger time comes from
// resolveIsNovelTriggerTime and is the same on every entry point.
func evaluateIsNovel(ctx context.Context, node domainast.Node, runtime Runtime) (statisticOutcome, error) {
	setName, ok := constantStringNode(node.NamedChildren["set"])
	if !ok || strings.TrimSpace(setName) == "" {
		return statisticOutcome{}, fmt.Errorf("is_novel named child \"set\" must be a constant string")
	}
	lookbackText, ok := constantStringNode(node.NamedChildren["lookback"])
	if !ok {
		return statisticOutcome{}, fmt.Errorf("is_novel named child \"lookback\" must be a constant duration string")
	}
	lookback, err := ParseIsNovelLookback(lookbackText)
	if err != nil {
		return statisticOutcome{}, fmt.Errorf("is_novel: %w", err)
	}
	valueNode, ok := node.NamedChildren["value"]
	if !ok {
		return statisticOutcome{}, fmt.Errorf("is_novel requires named child \"value\"")
	}
	rawValue, err := EvaluateNode(ctx, valueNode, runtime)
	if err != nil {
		return statisticOutcome{}, err
	}
	if err := nullOperandError(node.Function, "value", rawValue); err != nil {
		return statisticOutcome{}, err
	}

	details := map[string]any{"set": setName, "lookback": lookback.String()}
	set, found, err := runtime.seenValueSet(ctx, setName)
	if err != nil {
		return statisticOutcome{}, err
	}
	if !found {
		return nullOutcome(details, statReasonSetNotFound), nil
	}
	details["entity_field"] = set.EntityField
	details["value_field"] = set.ValueField
	details["definition_status"] = set.Status
	if set.Status != ports.SeenValueSetStatusActive {
		return nullOutcome(details, statReasonSetDisabled), nil
	}
	entityType, ok := runtime.triggerFieldType(set.EntityField)
	if !ok {
		return nullOutcome(details, statReasonEntityFieldMissing), nil
	}
	entity, present, supported := StatisticKeyText(runtime.Fields[set.EntityField], entityType)
	if !supported {
		return nullOutcome(details, statReasonUnsupportedKeyType), nil
	}
	if !present {
		return nullOutcome(details, statReasonEntityValueMissing), nil
	}
	details["entity_value"] = entity
	valueType, ok := runtime.modelFieldType(set.TableName, set.ValueField)
	if !ok {
		return nullOutcome(details, statReasonValueFieldMissing), nil
	}
	seen, _, supported := StatisticKeyText(rawValue, valueType)
	if !supported {
		return nullOutcome(details, statReasonUnsupportedKeyType), nil
	}
	details["seen_value"] = seen
	if !runtime.TriggerIngestedAt.IsZero() {
		details["trigger_ingested_at"] = runtime.TriggerIngestedAt.UTC().Format(time.RFC3339Nano)
		details["trigger_ingested_at_source"] = runtime.TriggerIngestedAtSource
	}
	obs, err := runtime.seenValueObservation(ctx, set, entity, seen)
	if err != nil {
		return statisticOutcome{}, err
	}
	details["definition_status"] = obs.DefinitionStatus
	details["coverage_start_at"] = obs.CoverageStartAt.UTC().Format(time.RFC3339Nano)
	details["retention_days"] = obs.RetentionDays
	details["entity_overflowed"] = obs.EntityOverflowed
	if obs.DefinitionStatus != ports.SeenValueSetStatusActive {
		return nullOutcome(details, statReasonSetDisabled), nil
	}
	if set.MarkerBackfillState != "" {
		details["marker_backfill_state"] = set.MarkerBackfillState
	}
	if obs.RecordMarkerFound {
		details["record_marker_sighted_at"] = obs.RecordSightedAt.UTC().Format(time.RFC3339Nano)
		details["record_marker_matches"] = obs.RecordEntityValue == entity && obs.RecordSeenValue == seen
		details["record_marker_approximate"] = obs.RecordSightedApproximate
		if obs.RecordSightedApproximate {
			details["record_marker_sighted_not_before"] = formatTimePtr(obs.RecordSightedNotBefore)
		}
	}
	te, source, ok := resolveIsNovelTriggerTime(runtime, obs, entity, seen)
	if !ok {
		return nullOutcome(details, statReasonTriggerTimeUnknown), nil
	}
	// An approximate marker bounds the trigger time instead of fixing it:
	// te is its upper bound (sighted_at), and the answer follows
	// ingestion.SeenBeforeApproximateTrigger.
	approximate := source == TriggerTimeSourceRecordMarker && obs.RecordSightedApproximate
	if approximate {
		source = TriggerTimeSourceRecordMarkerApproximate
	}
	details["trigger_time"] = te.Format(time.RFC3339Nano)
	details["trigger_time_source"] = source
	if !runtime.Now.IsZero() {
		details["evaluated_at"] = runtime.Now.UTC().Format(time.RFC3339Nano)
	}
	q := seenValueQuery{
		EntityOverflowed:  obs.EntityOverflowed,
		CoverageStart:     obs.CoverageStartAt,
		RetentionDays:     obs.RetentionDays,
		TriggerIngestedAt: te,
		Lookback:          lookback,
		LastSeenThrottle:  obs.LastSeenThrottle,
		EvaluatedAt:       runtime.Now,
	}
	if obs.ValueRowFound {
		q.Row = &seenValueRow{FirstSeenAt: obs.FirstSeenAt, LastSeenAt: obs.LastSeenAt, PreviousLastSeenAt: obs.PreviousLastSeenAt}
		details["first_seen_at"] = obs.FirstSeenAt.UTC().Format(time.RFC3339Nano)
		details["last_seen_at"] = obs.LastSeenAt.UTC().Format(time.RFC3339Nano)
		details["previous_last_seen_at"] = formatTimePtr(obs.PreviousLastSeenAt)
	}
	windowFrom, windowTo := te.Add(-lookback), te
	var answer *bool
	if approximate {
		if obs.RecordSightedNotBefore == nil {
			details["result"] = "unknown"
			return nullOutcome(details, statReasonApproximateUnbounded), nil
		}
		answer = seenBeforeApproximate(q, obs.RecordSightedNotBefore, te)
		if answer == nil {
			details["result"] = "unknown"
			reason := statReasonApproximateUndetermined
			if q.EntityOverflowed {
				reason = statReasonEntityOverflowed
			}
			return nullOutcome(details, reason), nil
		}
		windowTo = obs.RecordSightedNotBefore.UTC()
	} else {
		answer = seenBefore(q)
		if answer == nil {
			details["result"] = "unknown"
			return nullOutcome(details, seenBeforeUnknownReason(q)), nil
		}
	}
	novel := !*answer
	if novel {
		details["result"] = "novel"
		return statisticOutcome{value: novel, details: details}, nil
	}
	details["result"] = "seen"
	recordExclusionEvidence(ctx, runtime, set, entity, seen, windowFrom, windowTo, details)
	return statisticOutcome{value: novel, details: details}, nil
}

// recordExclusionEvidence adds seen_only_by_excluded_records to a "seen"
// answer (ingestion README, "Seen-value sets and exclusions"). Only one
// question is sound: did a record other than the one evaluated, not excluded
// from training, sight the pair inside the window? A yes gives false. A no
// proves nothing (markers keep only each record's current pair, older
// records have approximate or no markers, and markers and value rows are
// pruned on different clocks), so it gives "unknown", never true. The probe
// is evidence only: it never changes the answer, and a failed probe is
// logged and reported as "unknown" with exclusion_probe "failed" rather than
// failing the decision.
func recordExclusionEvidence(ctx context.Context, runtime Runtime, set ports.SeenValueSet, entity, seen string, from, to time.Time, details map[string]any) {
	details["seen_only_by_excluded_records"] = "unknown"
	if !from.Before(to) {
		details["exclusion_probe"] = "empty_window"
		return
	}
	probe, ok, err := runtime.seenValueSighting(ctx, set, entity, seen, from, to)
	switch {
	case err != nil:
		slog.Default().Error("is_novel_exclusion_probe_failed", "tenant_id", runtime.TenantID, "set", set.SetName, "error", err)
		details["exclusion_probe"] = "failed"
	case !ok:
		details["exclusion_probe"] = "unavailable"
	default:
		details["exclusion_probe"] = map[string]any{"examined": probe.Examined, "excluded": probe.Excluded, "limit": probe.Limit,
			"window_start": from.UTC().Format(time.RFC3339Nano), "window_end": to.UTC().Format(time.RFC3339Nano)}
		if probe.NonExcludedFound {
			details["seen_only_by_excluded_records"] = false
		}
	}
}

// evaluateStatisticValue is the evaluator entry point for the value only.
func evaluateStatisticValue(ctx context.Context, node domainast.Node, runtime Runtime) (any, error) {
	outcome, err := evaluateStatistic(ctx, node, runtime)
	if err != nil {
		// A null operand is a data condition (the rule is skipped), not a failure.
		var nullErr *NullOperandError
		if !errors.As(err, &nullErr) {
			slog.Default().Error("statistical_rule_function_failed",
				"tenant_id", runtime.TenantID,
				"object_type", runtime.ObjectType,
				"object_id", runtime.ObjectID,
				"function", node.Function,
				"error", err,
			)
		}
		return nil, err
	}
	return outcome.value, nil
}

// statisticDetails rebuilds the evidence from the per-decision cache.
func statisticDetails(ctx context.Context, node domainast.Node, runtime Runtime) (map[string]any, error) {
	outcome, err := evaluateStatistic(ctx, node, runtime)
	if err != nil {
		return nil, err
	}
	return outcome.details, nil
}

func isStatisticalFunction(canonical string) bool {
	switch canonical {
	case FunctionProfileStat, FunctionZScore, FunctionPercentileRank, FunctionRatioToBaseline, FunctionIsNovel, FunctionTimeOfDayRarity:
		return true
	default:
		return false
	}
}

// --- validation -------------------------------------------------------------

func validStatisticalName(name string) bool {
	return strings.TrimSpace(name) != "" && strings.TrimSpace(name) == name && len(name) <= maxStatisticalNameLength
}

func validateStatisticalFunction(node domainast.Node, model ports.TenantModel, currentTableName string) (domainast.ValueType, []string) {
	canonical := canonicalFunctionName(node.Function)
	if len(node.Children) > 0 {
		return domainast.ValueTypeUnknown, []string{fmt.Sprintf("%s does not accept positional children; use named children", node.Function)}
	}
	var allowed []string
	resultType := domainast.ValueTypeNumber
	switch canonical {
	case FunctionProfileStat:
		allowed = []string{"profile", "stat"}
	case FunctionZScore, FunctionPercentileRank:
		allowed = []string{"value", "profile"}
	case FunctionRatioToBaseline:
		allowed = []string{"aggregate", "profile", "stat"}
	case FunctionTimeOfDayRarity:
		allowed = []string{"profile", "timestamp"}
	case FunctionIsNovel:
		allowed = []string{"set", "value", "lookback"}
		resultType = domainast.ValueTypeBool
	}
	var errs []string
	for name := range node.NamedChildren {
		if !containsString(allowed, name) {
			errs = append(errs, fmt.Sprintf("%s does not accept named child %q", node.Function, name))
		}
	}
	sort.Strings(errs)
	for _, name := range allowed {
		if _, ok := node.NamedChildren[name]; !ok {
			errs = append(errs, fmt.Sprintf("%s requires named child %q", node.Function, name))
		}
	}
	if len(errs) > 0 {
		return domainast.ValueTypeUnknown, errs
	}
	if canonical == FunctionIsNovel {
		set, ok := constantStringNode(node.NamedChildren["set"])
		if !ok || !validStatisticalName(set) {
			errs = append(errs, fmt.Sprintf("%s named child \"set\" must be a non-empty constant string without surrounding spaces (at most %d bytes)", node.Function, maxStatisticalNameLength))
		}
		lookback, ok := constantStringNode(node.NamedChildren["lookback"])
		if !ok {
			errs = append(errs, fmt.Sprintf("%s named child \"lookback\" must be a constant duration string such as \"720h\" or \"P30D\"", node.Function))
		} else if _, err := ParseIsNovelLookback(lookback); err != nil {
			errs = append(errs, fmt.Sprintf("%s: invalid lookback %q: %v", node.Function, lookback, err))
		}
		valueType, valueErrs := ValidateNode(node.NamedChildren["value"], model, currentTableName)
		errs = append(errs, valueErrs...)
		if len(valueErrs) == 0 {
			switch valueType {
			case domainast.ValueTypeString, domainast.ValueTypeIPAddress, domainast.ValueTypeNumber, domainast.ValueTypeBool:
			default:
				errs = append(errs, fmt.Sprintf("%s named child \"value\" must resolve to string, ip_address, number or bool", node.Function))
			}
		}
	} else {
		profile, ok := constantStringNode(node.NamedChildren["profile"])
		if !ok || !validStatisticalName(profile) {
			errs = append(errs, fmt.Sprintf("%s named child \"profile\" must be a non-empty constant string without surrounding spaces (at most %d bytes)", node.Function, maxStatisticalNameLength))
		}
		if canonical == FunctionProfileStat || canonical == FunctionRatioToBaseline {
			stat, ok := constantStringNode(node.NamedChildren["stat"])
			names := ProfileStatNames()
			if canonical == FunctionRatioToBaseline {
				names = RatioBaselineStatNames()
			}
			if !ok || !containsString(names, stat) {
				errs = append(errs, fmt.Sprintf("%s named child \"stat\" must be one of the constants %s", node.Function, strings.Join(names, ", ")))
			}
		}
		for _, operand := range []struct {
			name string
			want domainast.ValueType
		}{{"value", domainast.ValueTypeNumber}, {"aggregate", domainast.ValueTypeNumber}, {"timestamp", domainast.ValueTypeTimestamp}} {
			child, ok := node.NamedChildren[operand.name]
			if !ok {
				continue
			}
			valueType, childErrs := ValidateNode(child, model, currentTableName)
			errs = append(errs, childErrs...)
			if len(childErrs) == 0 && valueType != operand.want {
				errs = append(errs, fmt.Sprintf("%s named child %q must resolve to %s", node.Function, operand.name, operand.want))
			}
		}
	}
	if len(errs) > 0 {
		return domainast.ValueTypeUnknown, errs
	}
	return resultType, nil
}

// ValueTypeForField maps a tenant model field type to the AST value type.
func ValueTypeForField(fieldType string) domainast.ValueType {
	return mapFieldType(fieldType)
}

func containsString(items []string, want string) bool {
	for _, item := range items {
		if item == want {
			return true
		}
	}
	return false
}

// StatisticalReference is one profile or seen-value set named by a formula.
type StatisticalReference struct {
	Function string
	// Kind is "profile" or "seen_value_set".
	Kind string
	Name string
	// Stat is set for profile_stat and ratio_to_baseline.
	Stat string
	// ValueType is the static type of is_novel's value child.
	ValueType domainast.ValueType
}

const (
	StatisticalReferenceProfile      = "profile"
	StatisticalReferenceSeenValueSet = "seen_value_set"
)

// CollectStatisticalReferences lists the profiles and seen-value sets named by
// statistical functions anywhere in node. Malformed nodes are skipped; shape
// errors are reported by ValidateNode.
func CollectStatisticalReferences(node domainast.Node, model ports.TenantModel, currentTableName string) []StatisticalReference {
	var out []StatisticalReference
	var visit func(domainast.Node)
	visit = func(n domainast.Node) {
		canonical := canonicalFunctionName(n.Function)
		if isStatisticalFunction(canonical) {
			if canonical == FunctionIsNovel {
				if name, ok := constantStringNode(n.NamedChildren["set"]); ok {
					ref := StatisticalReference{Function: canonical, Kind: StatisticalReferenceSeenValueSet, Name: name}
					if child, ok := n.NamedChildren["value"]; ok {
						ref.ValueType, _ = ValidateNode(child, model, currentTableName)
					}
					out = append(out, ref)
				}
			} else if name, ok := constantStringNode(n.NamedChildren["profile"]); ok {
				stat, _ := constantStringNode(n.NamedChildren["stat"])
				out = append(out, StatisticalReference{Function: canonical, Kind: StatisticalReferenceProfile, Name: name, Stat: stat})
			}
		}
		for _, child := range n.Children {
			visit(child)
		}
		for _, key := range sortedNodeKeys(n.NamedChildren) {
			visit(n.NamedChildren[key])
		}
	}
	visit(node)
	return out
}

func sortedNodeKeys(m map[string]domainast.Node) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}
