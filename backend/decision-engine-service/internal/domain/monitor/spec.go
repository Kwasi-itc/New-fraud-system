// Package monitor holds the monitor definition (a monitor is data: a metric
// source, a grouping, a window and schedule, and a test) and the pure
// evaluation logic shared by the scheduled engine and the replay (dry-run)
// API. Storage, scheduling and delivery live in the service and store
// packages; nothing here reads a database or a clock.
package monitor

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"regexp"
	"strings"
	"time"

	"github.com/google/uuid"
)

// Monitor kinds.
const (
	KindThreshold   = "threshold"
	KindChangePoint = "change_point"
)

// Metric sources.
//
//	rollup:          ingestion rollup buckets of one rollup definition
//	                 (core_ingestion.rollup_buckets_v1). Group = the
//	                 definition's group field value; partition = its partition
//	                 field value ('' when unpartitioned).
//	decision_counts: decisions counted per 15 minutes, scenario and outcome
//	                 (core.monitor_decision_counts). Partition = outcome.
const (
	SourceRollup         = "rollup"
	SourceDecisionCounts = "decision_counts"
)

// Rollup populations (spec.source.population, rollup sources only).
//
//	all_activity:      every record, including records under training
//	                   exclusion (open cases, confirmed fraud, account
//	                   periods): rollup_buckets_v1.all_* (ingestion 000016).
//	                   Complete only for buckets at or after the
//	                   definition's all_activity_from.
//	baseline_eligible: the records profiles learn from:
//	                   rollup_buckets_v1.rows/value_* (exclusion-adjusted for
//	                   profile rollups, every record for aggregate rollups).
//
// An omitted population is filled by the service: all_activity on create
// and for dry runs, the stored monitor's population on update.
const (
	PopulationAllActivity      = "all_activity"
	PopulationBaselineEligible = "baseline_eligible"
)

// Groupings.
const (
	GroupByGroup    = "group"    // rollup: one series per group value
	GroupByNone     = "none"     // one tenant-wide series
	GroupByScenario = "scenario" // decision counts: one series per scenario
)

// Aggregates.
//
//	count:               rows (records, or decisions)
//	sum:                 sum of the rollup value field
//	mean:                sum / value_count of the rollup value field
//	distinct_partitions: number of partition values with at least one row
//	distinct_groups:     number of groups whose filtered count reaches
//	                     min_group_count (tenant-wide only)
//
// Distinct counts of any other field are not available from rollups (buckets
// keep only counts and sums per group and partition).
const (
	AggregateCount              = "count"
	AggregateSum                = "sum"
	AggregateMean               = "mean"
	AggregateDistinctPartitions = "distinct_partitions"
	AggregateDistinctGroups     = "distinct_groups"
)

// Monitor states.
const (
	StatusEnabled  = "enabled"
	StatusDisabled = "disabled"
	StatusArchived = "archived"
)

// Change-point directions.
const (
	DirectionUp   = "up"
	DirectionDown = "down"
	DirectionBoth = "both"
)

// Limits.
const (
	MaxGroupsLimit      = 10000
	DefaultMaxGroups    = 1000
	MaxFilterValues     = 200
	MaxScenarioFilter   = 50
	MaxSuppression      = 20
	MaxTitleTemplate    = 200
	DayMinutes          = 24 * 60
	BucketMinutes       = 15
	Week                = 7 * 24 * time.Hour
	MaxBaselineWeeks    = 12
	DefaultSettle       = 300
	MinSettleSeconds    = 60
	MaxSettleSeconds    = 3600
	DefaultResolveAfter = 3
)

var severities = map[string]bool{"low": true, "medium": true, "high": true, "critical": true}

// ValidSeverity reports whether s is a known severity.
func ValidSeverity(s string) bool { return severities[s] }

var decisionOutcomes = map[string]bool{"approve": true, "review": true, "block_and_review": true, "decline": true}

var namePattern = regexp.MustCompile(`^[a-z][a-z0-9_]{0,62}$`)

// ValidName reports whether a monitor name is well formed.
func ValidName(name string) bool { return namePattern.MatchString(name) }

// Error is a validation or state error with a stable code. Validation
// errors carry the offending fields (path, code, message): the API returns
// them as error.details.fields and validation_errors.
type Error struct {
	Code    string
	Message string
	Fields  []FieldError
}

// FieldError locates one validation failure. Path is the JSON path of the
// field in the request body (dot-separated, array indexes as [n]).
type FieldError struct {
	Path    string `json:"path"`
	Code    string `json:"code"`
	Message string `json:"message"`
}

// Field error codes.
const (
	FieldRequired     = "required"
	FieldInvalid      = "invalid"
	FieldOutOfRange   = "out_of_range"
	FieldNotAllowed   = "not_allowed"
	FieldNotFound     = "not_found"
	FieldInactive     = "inactive"
	FieldForbidden    = "forbidden"
	FieldMalformed    = "malformed"
	FieldUnknown      = "unknown_field"
	FieldTooLarge     = "too_large"
	FieldIncompatible = "incompatible"
)

func (e *Error) Error() string { return e.Message }

// Invalid returns a validation error that is not tied to one field.
func Invalid(format string, args ...any) *Error {
	return &Error{Code: "invalid_request", Message: fmt.Sprintf(format, args...)}
}

// InvalidField returns a validation error for one field.
func InvalidField(path, code, format string, args ...any) *Error {
	msg := fmt.Sprintf(format, args...)
	return &Error{Code: "invalid_request", Message: msg, Fields: []FieldError{{Path: path, Code: code, Message: msg}}}
}

// WithPathPrefix returns a copy of a validation error whose field paths are
// prefixed (for example "spec." when the spec is nested in a command). Other
// errors are returned unchanged.
func WithPathPrefix(err error, prefix string) error {
	var e *Error
	if !errors.As(err, &e) || len(e.Fields) == 0 {
		return err
	}
	out := &Error{Code: e.Code, Message: e.Message, Fields: make([]FieldError, len(e.Fields))}
	for i, f := range e.Fields {
		f.Path = joinPath(prefix, f.Path)
		out.Fields[i] = f
	}
	return out
}

func joinPath(prefix, path string) string {
	switch {
	case path == "":
		return strings.TrimSuffix(prefix, ".")
	case strings.HasPrefix(path, "["):
		return strings.TrimSuffix(prefix, ".") + path
	}
	// The service passes "spec": the separator is added when missing, so
	// paths read spec.window.minutes, never specwindow.minutes.
	return strings.TrimSuffix(prefix, ".") + "." + path
}

// Conflict returns a state conflict error.
func Conflict(code, format string, args ...any) *Error {
	return &Error{Code: code, Message: fmt.Sprintf(format, args...)}
}

// NotFound returns a not-found error.
func NotFound(format string, args ...any) *Error {
	return &Error{Code: "not_found", Message: fmt.Sprintf(format, args...)}
}

// Spec is a monitor's evaluated definition. It is stored as JSON and is the
// unit the replay API accepts, so a dry run evaluates exactly what a saved
// monitor would.
type Spec struct {
	Kind         string           `json:"kind"`
	Source       Source           `json:"source"`
	Metric       Metric           `json:"metric"`
	GroupBy      string           `json:"group_by"`
	Window       Window           `json:"window"`
	Threshold    *ThresholdTest   `json:"threshold,omitempty"`
	ChangePoint  *ChangePointTest `json:"change_point,omitempty"`
	Confirmation Confirmation     `json:"confirmation"`
	Suppression  []WeeklyWindow   `json:"suppression_windows,omitempty"`
	Case         *CaseRouting     `json:"case,omitempty"`
	MaxGroups    int              `json:"max_groups"`
}

// Source names the metric source. Population selects which records of a
// rollup source are counted (PopulationAllActivity or
// PopulationBaselineEligible); it is empty for decision counts.
type Source struct {
	Type               string `json:"type"`
	RollupDefinitionID string `json:"rollup_definition_id,omitempty"`
	Population         string `json:"population,omitempty"`
}

// DefaultPopulation sets the rollup population when the spec omits it.
// Decision-count specs are left unchanged (validation rejects a population
// there).
func (s *Spec) DefaultPopulation(population string) {
	if s.Source.Type == SourceRollup && s.Source.Population == "" {
		s.Source.Population = population
	}
}

// Population is the population a rollup spec reads: its stored value, or
// baseline_eligible for a stored spec that predates the field (the columns
// every monitor read before it existed; migration 000052 makes the value
// explicit). It is "" for decision-count specs.
func (s Spec) Population() string {
	if s.Source.Type != SourceRollup {
		return ""
	}
	if s.Source.Population == "" {
		return PopulationBaselineEligible
	}
	return s.Source.Population
}

// Metric is the measured quantity per group and window.
type Metric struct {
	Aggregate     string  `json:"aggregate"`
	Filter        *Filter `json:"filter,omitempty"`
	Ratio         *Ratio  `json:"ratio,omitempty"`
	MinGroupCount int64   `json:"min_group_count,omitempty"`
}

// Filter selects source cells. Partitions applies to rollup sources;
// ScenarioIDs and Outcomes to decision counts.
type Filter struct {
	Partitions  *PartitionFilter `json:"partitions,omitempty"`
	ScenarioIDs []string         `json:"scenario_ids,omitempty"`
	Outcomes    []string         `json:"outcomes,omitempty"`
}

// PartitionFilter selects partition values: exactly one of In, NotIn or
// Unusual. Unusual selects, per group, the partition values whose share of
// the group's rows over the previous LookbackDays whole days (1-day buckets)
// is at most MaxShare: "a client other than its usual app".
type PartitionFilter struct {
	In      []string           `json:"in,omitempty"`
	NotIn   []string           `json:"not_in,omitempty"`
	Unusual *UnusualPartitions `json:"unusual,omitempty"`
}

// UnusualPartitions parameterises the per-group usual-partition baseline.
type UnusualPartitions struct {
	LookbackDays    int     `json:"lookback_days"`
	MaxShare        float64 `json:"max_share"`
	MinBaselineRows int64   `json:"min_baseline_rows"`
}

// Ratio divides the metric by the same aggregate over the denominator filter
// (for example failures over all attempts). The value is not evaluable when
// the denominator is below MinDenominator or zero.
type Ratio struct {
	Denominator    Filter  `json:"denominator"`
	MinDenominator float64 `json:"min_denominator"`
}

// Window is the evaluated time window and its schedule. Windows end at
// multiples of StepMinutes since the Unix epoch (UTC) and cover the
// preceding Minutes. A window is evaluated once, after SettleSeconds and
// once the source has no unapplied data before its end.
type Window struct {
	Minutes       int `json:"minutes"`
	StepMinutes   int `json:"step_minutes"`
	SettleSeconds int `json:"settle_seconds"`
	// settleSet records that settle_seconds was present in the decoded
	// JSON, so an explicit 0 is rejected instead of being replaced by the
	// default.
	settleSet bool
}

// WindowFieldError is a JSON type mismatch inside a window object. Field is
// relative to the window (for example "minutes"); Type is the Go kind
// expected and Value the JSON kind found.
type WindowFieldError struct {
	Field, Type, Value string
}

func (e *WindowFieldError) Error() string {
	return fmt.Sprintf("json: cannot unmarshal %s into window field %s of type %s", e.Value, e.Field, e.Type)
}

// UnmarshalJSON decodes a window, rejecting unknown fields and recording
// whether settle_seconds was given.
func (w *Window) UnmarshalJSON(raw []byte) error {
	var v struct {
		Minutes       int  `json:"minutes"`
		StepMinutes   int  `json:"step_minutes"`
		SettleSeconds *int `json:"settle_seconds"`
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&v); err != nil {
		var typeErr *json.UnmarshalTypeError
		if errors.As(err, &typeErr) && typeErr.Field != "" {
			// Whether an enclosing decoder adds its path to a type error
			// returned by a custom unmarshaler differs between Go releases
			// (go1.26 does, go1.27 does not), so report the window-relative
			// field explicitly instead.
			return &WindowFieldError{Field: typeErr.Field, Type: typeErr.Type.Kind().String(), Value: typeErr.Value}
		}
		return err
	}
	*w = Window{Minutes: v.Minutes, StepMinutes: v.StepMinutes}
	if v.SettleSeconds != nil {
		w.SettleSeconds, w.settleSet = *v.SettleSeconds, true
	}
	return nil
}

// ThresholdTest compares the metric with a constant.
type ThresholdTest struct {
	Operator string  `json:"operator"`
	Value    float64 `json:"value"`
}

// ChangePointTest compares the window with the same hour of the week over
// the previous BaselineWeeks weeks using a robust z-score (median and MAD).
type ChangePointTest struct {
	BaselineWeeks      int     `json:"baseline_weeks"`
	MinBaselinePoints  int     `json:"min_baseline_points"`
	ZThreshold         float64 `json:"z_threshold"`
	Direction          string  `json:"direction"`
	MinObserved        float64 `json:"min_observed"`
	MinAbsChange       float64 `json:"min_abs_change"`
	ScaleFloorFraction float64 `json:"scale_floor_fraction"`
}

// Confirmation controls when signals open, update and resolve.
type Confirmation struct {
	ConsecutiveWindows    int `json:"consecutive_windows"`
	ResolveAfterWindows   int `json:"resolve_after_windows"`
	UpdateCooldownMinutes int `json:"update_cooldown_minutes"`
}

// WeeklyWindow is a recurring UTC period (for example a declared change
// window) during which the monitor evaluates but neither opens, updates nor
// resolves signals. End before Start wraps past midnight.
type WeeklyWindow struct {
	Days  []string `json:"days"`
	Start string   `json:"start"`
	End   string   `json:"end"`
}

// CaseRouting opens or updates a case in case-manager for detection signals.
// Without it the monitor only records signals.
type CaseRouting struct {
	InboxID       string `json:"inbox_id"`
	TitleTemplate string `json:"title_template,omitempty"`
}

// SourceInfo is what validation needs to know about the source.
type SourceInfo struct {
	// Rollup definition (rollup sources).
	Found        bool
	Partitioned  bool
	NumericValue bool
}

// Normalize fills defaults. It never changes an explicitly set value.
func (s *Spec) Normalize() {
	s.Kind = strings.TrimSpace(s.Kind)
	if s.GroupBy == "" {
		if s.Source.Type == SourceDecisionCounts {
			s.GroupBy = GroupByNone
		} else {
			s.GroupBy = GroupByGroup
		}
	}
	if s.Window.StepMinutes == 0 {
		if s.Kind == KindChangePoint {
			s.Window.StepMinutes = 60
		} else {
			s.Window.StepMinutes = BucketMinutes
		}
	}
	if s.Window.Minutes == 0 && s.Kind == KindChangePoint {
		s.Window.Minutes = 60
	}
	if s.Window.SettleSeconds == 0 && !s.Window.settleSet {
		s.Window.SettleSeconds = DefaultSettle
	}
	if s.Metric.Aggregate == AggregateDistinctGroups && s.Metric.MinGroupCount == 0 {
		s.Metric.MinGroupCount = 1
	}
	if f := s.Metric.Filter; f != nil && f.Partitions != nil && f.Partitions.Unusual != nil {
		u := f.Partitions.Unusual
		if u.LookbackDays == 0 {
			u.LookbackDays = 30
		}
		if u.MaxShare == 0 {
			u.MaxShare = 0.05
		}
		if u.MinBaselineRows == 0 {
			u.MinBaselineRows = 50
		}
	}
	if c := s.ChangePoint; c != nil {
		if c.BaselineWeeks == 0 {
			c.BaselineWeeks = 8
		}
		if c.MinBaselinePoints == 0 {
			c.MinBaselinePoints = 4
		}
		if c.ZThreshold == 0 {
			c.ZThreshold = 4
		}
		if c.Direction == "" {
			c.Direction = DirectionUp
		}
		if c.ScaleFloorFraction == 0 {
			c.ScaleFloorFraction = 0.1
		}
	}
	if s.Confirmation.ConsecutiveWindows == 0 {
		if s.Kind == KindChangePoint {
			s.Confirmation.ConsecutiveWindows = 2
		} else {
			s.Confirmation.ConsecutiveWindows = 1
		}
	}
	if s.Confirmation.ResolveAfterWindows == 0 {
		s.Confirmation.ResolveAfterWindows = DefaultResolveAfter
	}
	if s.MaxGroups == 0 {
		s.MaxGroups = DefaultMaxGroups
	}
}

// Validate checks the normalized spec. info describes the rollup definition
// for rollup sources (ignored otherwise). Field paths in the returned error
// are relative to the spec.
func (s Spec) Validate(info SourceInfo) error {
	switch s.Kind {
	case KindThreshold:
		if s.Threshold == nil {
			return InvalidField("threshold", FieldRequired, "a threshold monitor needs threshold")
		}
		if s.ChangePoint != nil {
			return InvalidField("change_point", FieldNotAllowed, "a threshold monitor takes no change_point")
		}
	case KindChangePoint:
		if s.ChangePoint == nil {
			return InvalidField("change_point", FieldRequired, "a change_point monitor needs change_point")
		}
		if s.Threshold != nil {
			return InvalidField("threshold", FieldNotAllowed, "a change_point monitor takes no threshold")
		}
	default:
		return InvalidField("kind", FieldInvalid, "kind must be threshold or change_point")
	}
	if err := s.validateSource(info); err != nil {
		return err
	}
	if err := s.validateMetric(info); err != nil {
		return err
	}
	if err := s.validateWindow(); err != nil {
		return err
	}
	if s.Threshold != nil {
		switch s.Threshold.Operator {
		case ">", ">=", "<", "<=":
		default:
			return InvalidField("threshold.operator", FieldInvalid, "threshold.operator must be one of >, >=, <, <=")
		}
		if !finite(s.Threshold.Value) {
			return InvalidField("threshold.value", FieldInvalid, "threshold.value must be a finite number")
		}
	}
	if c := s.ChangePoint; c != nil {
		if c.BaselineWeeks < 4 || c.BaselineWeeks > MaxBaselineWeeks {
			return InvalidField("change_point.baseline_weeks", FieldOutOfRange, "change_point.baseline_weeks must be from 4 to %d", MaxBaselineWeeks)
		}
		if c.MinBaselinePoints < 3 || c.MinBaselinePoints > c.BaselineWeeks {
			return InvalidField("change_point.min_baseline_points", FieldOutOfRange, "change_point.min_baseline_points must be from 3 to baseline_weeks")
		}
		if !finite(c.ZThreshold) || c.ZThreshold < 2 || c.ZThreshold > 20 {
			return InvalidField("change_point.z_threshold", FieldOutOfRange, "change_point.z_threshold must be from 2 to 20")
		}
		switch c.Direction {
		case DirectionUp, DirectionDown, DirectionBoth:
		default:
			return InvalidField("change_point.direction", FieldInvalid, "change_point.direction must be up, down or both")
		}
		if !finite(c.MinObserved) || c.MinObserved < 0 {
			return InvalidField("change_point.min_observed", FieldOutOfRange, "change_point.min_observed must be non-negative")
		}
		if !finite(c.MinAbsChange) || c.MinAbsChange < 0 {
			return InvalidField("change_point.min_abs_change", FieldOutOfRange, "change_point.min_abs_change must be non-negative")
		}
		if !finite(c.ScaleFloorFraction) || c.ScaleFloorFraction < 0 || c.ScaleFloorFraction > 1 {
			return InvalidField("change_point.scale_floor_fraction", FieldOutOfRange, "change_point.scale_floor_fraction must be from 0 to 1")
		}
		if s.Metric.Ratio != nil {
			return InvalidField("metric.ratio", FieldNotAllowed, "change_point monitors do not accept a ratio metric; use a threshold on the ratio")
		}
	}
	if c := s.Confirmation; c.ConsecutiveWindows < 1 || c.ConsecutiveWindows > 12 {
		return InvalidField("confirmation.consecutive_windows", FieldOutOfRange, "confirmation.consecutive_windows must be from 1 to 12")
	}
	if c := s.Confirmation; c.ResolveAfterWindows < 1 || c.ResolveAfterWindows > 96 {
		return InvalidField("confirmation.resolve_after_windows", FieldOutOfRange, "confirmation.resolve_after_windows must be from 1 to 96")
	}
	if c := s.Confirmation; c.UpdateCooldownMinutes < 0 || c.UpdateCooldownMinutes > DayMinutes {
		return InvalidField("confirmation.update_cooldown_minutes", FieldOutOfRange, "confirmation.update_cooldown_minutes must be from 0 to 1440")
	}
	if len(s.Suppression) > MaxSuppression {
		return InvalidField("suppression_windows", FieldTooLarge, "at most %d suppression_windows", MaxSuppression)
	}
	for i, w := range s.Suppression {
		if field, err := w.validate(); err != nil {
			return InvalidField(fmt.Sprintf("suppression_windows[%d].%s", i, field), FieldInvalid, "suppression_windows[%d]: %s", i, err.Error())
		}
	}
	if c := s.Case; c != nil {
		id, err := uuid.Parse(c.InboxID)
		if err != nil || id == uuid.Nil || id.String() != c.InboxID {
			return InvalidField("case.inbox_id", FieldMalformed, "case.inbox_id must be a nonzero lowercase UUID")
		}
		if err := ValidateTitleTemplate(c.TitleTemplate); err != nil {
			return err
		}
	}
	if s.MaxGroups < 1 || s.MaxGroups > MaxGroupsLimit {
		return InvalidField("max_groups", FieldOutOfRange, "max_groups must be from 1 to %d", MaxGroupsLimit)
	}
	return nil
}

func (s Spec) validateSource(info SourceInfo) error {
	switch s.Source.Type {
	case SourceRollup:
		id, err := uuid.Parse(s.Source.RollupDefinitionID)
		if err != nil || id == uuid.Nil || id.String() != s.Source.RollupDefinitionID {
			return InvalidField("source.rollup_definition_id", FieldMalformed, "source.rollup_definition_id must be a nonzero lowercase UUID")
		}
		if !info.Found {
			return InvalidField("source.rollup_definition_id", FieldNotFound, "source.rollup_definition_id names no rollup definition of the tenant")
		}
		switch s.Source.Population {
		case PopulationAllActivity, PopulationBaselineEligible:
		case "":
			return InvalidField("source.population", FieldRequired, "source.population is required for rollup sources (all_activity or baseline_eligible)")
		default:
			return InvalidField("source.population", FieldInvalid, "source.population must be all_activity or baseline_eligible")
		}
		if s.GroupBy != GroupByGroup && s.GroupBy != GroupByNone {
			return InvalidField("group_by", FieldIncompatible, "group_by must be group or none for rollup sources")
		}
	case SourceDecisionCounts:
		if s.Source.RollupDefinitionID != "" {
			return InvalidField("source.rollup_definition_id", FieldNotAllowed, "source.rollup_definition_id is only for rollup sources")
		}
		if s.Source.Population != "" {
			return InvalidField("source.population", FieldNotAllowed, "source.population is only for rollup sources (decision counts count every decision)")
		}
		if s.GroupBy != GroupByNone && s.GroupBy != GroupByScenario {
			return InvalidField("group_by", FieldIncompatible, "group_by must be none or scenario for decision_counts sources")
		}
	default:
		return InvalidField("source.type", FieldInvalid, "source.type must be rollup or decision_counts")
	}
	return nil
}

func (s Spec) validateMetric(info SourceInfo) error {
	m := s.Metric
	rollup := s.Source.Type == SourceRollup
	switch m.Aggregate {
	case AggregateCount:
	case AggregateSum, AggregateMean:
		if !rollup || !info.NumericValue {
			return InvalidField("metric.aggregate", FieldIncompatible, "metric.aggregate %s needs a rollup source with a numeric value field", m.Aggregate)
		}
	case AggregateDistinctPartitions:
		if !rollup || !info.Partitioned {
			return InvalidField("metric.aggregate", FieldIncompatible, "metric.aggregate distinct_partitions needs a partitioned rollup source")
		}
	case AggregateDistinctGroups:
		if !rollup || s.GroupBy != GroupByNone {
			return InvalidField("metric.aggregate", FieldIncompatible, "metric.aggregate distinct_groups needs a rollup source and group_by none")
		}
		if m.MinGroupCount < 1 {
			return InvalidField("metric.min_group_count", FieldOutOfRange, "metric.min_group_count must be at least 1")
		}
	default:
		return InvalidField("metric.aggregate", FieldInvalid, "metric.aggregate must be count, sum, mean, distinct_partitions or distinct_groups")
	}
	if m.Aggregate != AggregateDistinctGroups && m.MinGroupCount != 0 {
		return InvalidField("metric.min_group_count", FieldNotAllowed, "metric.min_group_count is only for distinct_groups")
	}
	if m.Filter != nil {
		if err := s.validateFilter(*m.Filter, info, true, "metric.filter"); err != nil {
			return err
		}
	}
	if m.Ratio != nil {
		if m.Aggregate != AggregateCount && m.Aggregate != AggregateSum {
			return InvalidField("metric.ratio", FieldIncompatible, "metric.ratio is only for count and sum")
		}
		if err := s.validateFilter(m.Ratio.Denominator, info, false, "metric.ratio.denominator"); err != nil {
			return err
		}
		if !finite(m.Ratio.MinDenominator) || m.Ratio.MinDenominator < 0 {
			return InvalidField("metric.ratio.min_denominator", FieldOutOfRange, "metric.ratio.min_denominator must be non-negative")
		}
	}
	return nil
}

func (s Spec) validateFilter(f Filter, info SourceInfo, allowUnusual bool, path string) error {
	if s.Source.Type == SourceRollup {
		if len(f.ScenarioIDs) > 0 {
			return InvalidField(path+".scenario_ids", FieldNotAllowed, "%s: scenario_ids and outcomes are only for decision_counts sources", path)
		}
		if len(f.Outcomes) > 0 {
			return InvalidField(path+".outcomes", FieldNotAllowed, "%s: scenario_ids and outcomes are only for decision_counts sources", path)
		}
		p := f.Partitions
		if p == nil {
			return nil
		}
		pp := path + ".partitions"
		if !info.Partitioned {
			return InvalidField(pp, FieldIncompatible, "%s needs a partitioned rollup definition", pp)
		}
		set := 0
		for _, list := range []struct {
			name   string
			values []string
		}{{"in", p.In}, {"not_in", p.NotIn}} {
			name, values := list.name, list.values
			if values == nil {
				continue
			}
			set++
			if len(values) == 0 || len(values) > MaxFilterValues {
				return InvalidField(pp+"."+name, FieldOutOfRange, "%s lists must hold 1 to %d values", pp, MaxFilterValues)
			}
			for i, v := range values {
				if len(v) > 512 {
					return InvalidField(fmt.Sprintf("%s.%s[%d]", pp, name, i), FieldTooLarge, "%s values must be at most 512 bytes", pp)
				}
			}
		}
		if p.Unusual != nil {
			set++
			up := pp + ".unusual"
			if !allowUnusual {
				return InvalidField(up, FieldNotAllowed, "%s is only accepted in metric.filter", up)
			}
			u := p.Unusual
			if u.LookbackDays < 7 || u.LookbackDays > 60 {
				return InvalidField(up+".lookback_days", FieldOutOfRange, "%s.lookback_days must be from 7 to 60", up)
			}
			if !finite(u.MaxShare) || u.MaxShare <= 0 || u.MaxShare > 0.5 {
				return InvalidField(up+".max_share", FieldOutOfRange, "%s.max_share must be in (0, 0.5]", up)
			}
			if u.MinBaselineRows < 1 {
				return InvalidField(up+".min_baseline_rows", FieldOutOfRange, "%s.min_baseline_rows must be at least 1", up)
			}
		}
		if set != 1 {
			return InvalidField(pp, FieldInvalid, "%s needs exactly one of in, not_in or unusual", pp)
		}
		return nil
	}
	if f.Partitions != nil {
		return InvalidField(path+".partitions", FieldNotAllowed, "%s.partitions is only for rollup sources", path)
	}
	if len(f.ScenarioIDs) > MaxScenarioFilter {
		return InvalidField(path+".scenario_ids", FieldTooLarge, "%s.scenario_ids holds at most %d ids", path, MaxScenarioFilter)
	}
	for i, id := range f.ScenarioIDs {
		parsed, err := uuid.Parse(id)
		if err != nil || parsed == uuid.Nil || parsed.String() != id {
			return InvalidField(fmt.Sprintf("%s.scenario_ids[%d]", path, i), FieldMalformed, "%s.scenario_ids must be nonzero lowercase UUIDs", path)
		}
	}
	for i, o := range f.Outcomes {
		if !decisionOutcomes[o] {
			return InvalidField(fmt.Sprintf("%s.outcomes[%d]", path, i), FieldInvalid, "%s.outcomes must be approve, review, block_and_review or decline", path)
		}
	}
	return nil
}

func (s Spec) validateWindow() error {
	w := s.Window
	if w.Minutes < BucketMinutes || w.Minutes > DayMinutes || w.Minutes%BucketMinutes != 0 {
		return InvalidField("window.minutes", FieldOutOfRange, "window.minutes must be a multiple of 15 from 15 to 1440")
	}
	if w.StepMinutes < BucketMinutes || w.StepMinutes > DayMinutes || w.StepMinutes%BucketMinutes != 0 {
		return InvalidField("window.step_minutes", FieldOutOfRange, "window.step_minutes must be a multiple of 15 from 15 to 1440")
	}
	if w.StepMinutes > w.Minutes {
		return InvalidField("window.step_minutes", FieldOutOfRange, "window.step_minutes must not exceed window.minutes (windows would leave gaps)")
	}
	if DayMinutes%w.StepMinutes != 0 {
		return InvalidField("window.step_minutes", FieldInvalid, "window.step_minutes must divide a day (15, 30, 45, 60, 90, 120, 180, 240, 360, 480, 720 or 1440)")
	}
	if w.SettleSeconds < MinSettleSeconds || w.SettleSeconds > MaxSettleSeconds {
		return InvalidField("window.settle_seconds", FieldOutOfRange,
			"window.settle_seconds must be from %d to %d (omit it for the default %d); a shorter delay evaluates windows before late-arriving records are ingested",
			MinSettleSeconds, MaxSettleSeconds, DefaultSettle)
	}
	if s.Kind == KindChangePoint && (w.Minutes != 60 || w.StepMinutes != 60) {
		return InvalidField("window", FieldInvalid, "change_point monitors use one-hour windows (window.minutes and step_minutes 60): the baseline is the same hour of the week")
	}
	return nil
}

func (w WeeklyWindow) validate() (string, error) {
	if len(w.Days) == 0 || len(w.Days) > 7 {
		return "days", fmt.Errorf("days must list 1 to 7 of mon..sun")
	}
	seen := map[string]bool{}
	for _, d := range w.Days {
		if _, ok := weekdays[d]; !ok || seen[d] {
			return "days", fmt.Errorf("days must list distinct values of mon, tue, wed, thu, fri, sat, sun")
		}
		seen[d] = true
	}
	start, err := parseClock(w.Start)
	if err != nil {
		return "start", fmt.Errorf("start: %w", err)
	}
	end, err := parseClock(w.End)
	if err != nil {
		return "end", fmt.Errorf("end: %w", err)
	}
	if start == end {
		return "end", fmt.Errorf("start and end must differ")
	}
	return "", nil
}

var weekdays = map[string]time.Weekday{"sun": time.Sunday, "mon": time.Monday, "tue": time.Tuesday, "wed": time.Wednesday,
	"thu": time.Thursday, "fri": time.Friday, "sat": time.Saturday}

// parseClock parses "HH:MM" on a 15-minute grid into minutes of the day.
func parseClock(v string) (int, error) {
	t, err := time.Parse("15:04", v)
	if err != nil || len(v) != 5 {
		return 0, fmt.Errorf("must be HH:MM")
	}
	m := t.Hour()*60 + t.Minute()
	if m%BucketMinutes != 0 {
		return 0, fmt.Errorf("must be on a 15-minute boundary")
	}
	return m, nil
}

var placeholderPattern = regexp.MustCompile(`\{([a-z_]*)\}`)

var titlePlaceholders = map[string]bool{"monitor_name": true, "group": true, "severity": true, "window_start": true, "window_end": true}

// ValidateTitleTemplate checks a case title template: literal text with the
// placeholders {monitor_name}, {group}, {severity}, {window_start} and
// {window_end}. The engine renders it; case-manager receives a literal title.
func ValidateTitleTemplate(t string) error {
	if len(t) > MaxTitleTemplate {
		return InvalidField("case.title_template", FieldTooLarge, "case.title_template must be at most %d bytes", MaxTitleTemplate)
	}
	for _, m := range placeholderPattern.FindAllStringSubmatch(t, -1) {
		if !titlePlaceholders[m[1]] {
			return InvalidField("case.title_template", FieldInvalid, "case.title_template: unknown placeholder {%s}; use {monitor_name}, {group}, {severity}, {window_start} or {window_end}", m[1])
		}
	}
	if strings.ContainsAny(t, "\r\n") {
		return InvalidField("case.title_template", FieldInvalid, "case.title_template must be one line")
	}
	return nil
}

// RenderTitle renders the case title for a signal.
func RenderTitle(template, monitorName, group, severity string, start, end time.Time) string {
	if strings.TrimSpace(template) == "" {
		template = "Monitor {monitor_name}: {group}"
	}
	if group == "" {
		group = "all"
	}
	r := strings.NewReplacer("{monitor_name}", monitorName, "{group}", group, "{severity}", severity,
		"{window_start}", start.UTC().Format(time.RFC3339), "{window_end}", end.UTC().Format(time.RFC3339))
	title := strings.TrimSpace(r.Replace(template))
	if len(title) > 500 {
		title = title[:500]
	}
	return title
}

func finite(v float64) bool { return !math.IsNaN(v) && !math.IsInf(v, 0) }
