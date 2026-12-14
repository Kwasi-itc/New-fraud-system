package ast_eval

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strings"
	"sync"
	"testing"
	"time"

	domainast "github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/domain/ast"
	"github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/ports"
)

// --- stubs --------------------------------------------------------------------

type statsReaderStub struct {
	mu           sync.Mutex
	defs         map[string]ports.ProfileDefinition // scope + "|" + name
	rows         map[string]ports.EntityProfile     // scope + "|" + name + "|" + entity + "|" + partition
	sets         map[string]ports.SeenValueSet
	observations map[string]ports.SeenValueObservation // set + "|" + entity + "|" + value
	defCalls     int
	rowCalls     int
	setCalls     int
	obsCalls     int
	lastObsKey   string
	lastObject   string
	err          error
}

func (s *statsReaderStub) ProfileDefinition(_ context.Context, tenantID, name, scope string) (ports.ProfileDefinition, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.defCalls++
	if s.err != nil {
		return ports.ProfileDefinition{}, false, s.err
	}
	def, ok := s.defs[scope+"|"+name]
	return def, ok, nil
}

func (s *statsReaderStub) EntityProfile(_ context.Context, tenantID string, def ports.ProfileDefinition, entity, partition string) (ports.EntityProfile, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.rowCalls++
	row, ok := s.rows[def.Scope+"|"+def.ProfileName+"|"+entity+"|"+partition]
	return row, ok, nil
}

func (s *statsReaderStub) SeenValueSet(_ context.Context, tenantID, name string) (ports.SeenValueSet, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.setCalls++
	set, ok := s.sets[name]
	return set, ok, nil
}

func (s *statsReaderStub) SeenValueObservation(_ context.Context, tenantID string, set ports.SeenValueSet, entity, value, objectID string) (ports.SeenValueObservation, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.obsCalls++
	s.lastObsKey = set.SetName + "|" + entity + "|" + value
	s.lastObject = objectID
	obs, ok := s.observations[s.lastObsKey]
	if !ok {
		return ports.SeenValueObservation{DefinitionStatus: set.Status, CoverageStartAt: set.CoverageStartAt, RetentionDays: set.RetentionDays}, nil
	}
	return obs, nil
}

func f64(v float64) *float64 { return &v }

func statsModel() *ports.TenantModel {
	return &ports.TenantModel{Tables: map[string]ports.TenantModelTable{"transactions": {
		Name: "transactions",
		Fields: map[string]ports.TenantModelField{
			"merchant_id": {Name: "merchant_id", Type: "string"},
			"account_id":  {Name: "account_id", Type: "int"},
			"segment":     {Name: "segment", Type: "string"},
			"product":     {Name: "product", Type: "string"},
			"amount":      {Name: "amount", Type: "float"},
			"created_at":  {Name: "created_at", Type: "timestamp"},
			"device_id":   {Name: "device_id", Type: "string"},
			"ip_address":  {Name: "ip_address", Type: "ip_address"},
			"score":       {Name: "score", Type: "float"},
		},
	}}}
}

func readyDef(name, scope, entityField string) ports.ProfileDefinition {
	return ports.ProfileDefinition{
		DefinitionID: "def-" + scope, ProfileName: name, Scope: scope, Status: "ready",
		TableName: "transactions", EntityField: entityField, ValueField: "amount", ValueType: "float",
		MinSamples: 30, CapQuantile: 0.999,
	}
}

func sampleProfile() ports.EntityProfile {
	counts := make([]int64, 168)
	counts[10] = 40 // Monday 10:00 UTC
	counts[11] = 20
	counts[34] = 20 // Tuesday 10:00 UTC
	return ports.EntityProfile{
		DefinitionID: "def-entity", DefinitionStatus: "ready", EntityValue: "m-1",
		RowCount: 82, SampleCount: 80, MinSamples: 30, SufficientHistory: true,
		ValueMean: f64(100), ValueVariance: f64(400), ValueCap: f64(900), CapQuantile: 0.999,
		ValueP50: f64(90), ValueP95: f64(180), ValueP99: f64(300),
		RawValueMean: f64(120), RawValueVariance: f64(2500),
		HourOfWeekCounts: counts, HourlyWindowHours: 720,
		HourlyCountP50: f64(0), HourlyCountP95: f64(2), HourlyCountP99: f64(4),
		HourlySumP50: f64(0), HourlySumP95: f64(250), HourlySumP99: f64(500),
		ValueWindowStart: time.Date(2026, 9, 5, 0, 0, 0, 0, time.UTC), ValueWindowEnd: time.Date(2026, 12, 3, 9, 0, 0, 0, time.UTC),
		HistogramRelativeError: 0.02, ProfileModelVersion: "rev-1", ComputedAt: time.Date(2026, 12, 3, 9, 0, 0, 0, time.UTC),
	}
}

// refreshedProfile is sampleProfile after an ingestion refresh that filled
// the anchors added by ingestion migration 000007 (value_cap 900 at
// cap_quantile 0.999; value_max is not winsorized).
func refreshedProfile() ports.EntityProfile {
	p := sampleProfile()
	p.ValueMin, p.ValueP01, p.ValueP05, p.ValueP10, p.ValueP25 = f64(2), f64(5), f64(10), f64(20), f64(50)
	p.ValueP75, p.ValueP90, p.ValueMax = f64(120), f64(160), f64(2500)
	return p
}

func statsStub() *statsReaderStub {
	return &statsReaderStub{
		defs: map[string]ports.ProfileDefinition{"entity|merchant_amount": readyDef("merchant_amount", "entity", "merchant_id")},
		rows: map[string]ports.EntityProfile{"entity|merchant_amount|m-1|": sampleProfile()},
	}
}

func statsRuntime(stub *statsReaderStub) Runtime {
	return Runtime{
		TenantID: "tenant-1", ObjectID: "tx-1", ObjectType: "transactions", Model: statsModel(), Now: time.Date(2026, 12, 3, 12, 0, 0, 0, time.UTC),
		Fields: map[string]any{
			"merchant_id": "m-1", "segment": "retail", "amount": 140.0, "account_id": int64(42),
			"created_at": time.Date(2026, 11, 30, 10, 15, 0, 0, time.UTC), // Monday 10:15 UTC
			"device_id":  "dev-9", "ip_address": "203.0.113.7",
		},
		ProfileReader: stub, SeenValueReader: stub, StatisticsCache: NewStatisticsCache(),
	}
}

func profileStatNode(profile, stat string) domainast.Node {
	return domainast.Node{Function: "profile_stat", NamedChildren: map[string]domainast.Node{"profile": {Constant: profile}, "stat": {Constant: stat}}}
}

func valueProfileNode(function string, value domainast.Node, profile string) domainast.Node {
	return domainast.Node{Function: function, NamedChildren: map[string]domainast.Node{"value": value, "profile": {Constant: profile}}}
}

func ratioNode(numerator domainast.Node, profile, stat string) domainast.Node {
	return domainast.Node{Function: "ratio_to_baseline", NamedChildren: map[string]domainast.Node{"aggregate": numerator, "profile": {Constant: profile}, "stat": {Constant: stat}}}
}

func rarityNode(profile string, ts domainast.Node) domainast.Node {
	return domainast.Node{Function: "time_of_day_rarity", NamedChildren: map[string]domainast.Node{"profile": {Constant: profile}, "timestamp": ts}}
}

func novelNode(set string, value domainast.Node, lookback string) domainast.Node {
	return domainast.Node{Function: "is_novel", NamedChildren: map[string]domainast.Node{"set": {Constant: set}, "value": value, "lookback": {Constant: lookback}}}
}

func evalStat(t *testing.T, node domainast.Node, rt Runtime) (any, map[string]any) {
	t.Helper()
	value, err := EvaluateNode(context.Background(), node, rt)
	if err != nil {
		t.Fatalf("%s: %v", node.Function, err)
	}
	details, err := statisticDetails(context.Background(), node, rt)
	if err != nil {
		t.Fatalf("%s details: %v", node.Function, err)
	}
	return value, details
}

func approx(t *testing.T, label string, got any, want float64) {
	t.Helper()
	f, ok := got.(float64)
	if !ok || math.Abs(f-want) > 1e-9 {
		t.Fatalf("%s = %v (%T), want %v", label, got, got, want)
	}
}

// --- SeenBefore mirror --------------------------------------------------------

// The cases are copied from ingestion's TestSeenBeforeSelfExclusionLookbackThrottleAndOverflow
// (ingestion-service/internal/domain/ingestion/seen_values_test.go) so that
// both services interpret the stored data identically.
func TestSeenBeforeMirrorsIngestionTruthTable(t *testing.T) {
	t.Parallel()
	day := 24 * time.Hour
	te := time.Date(2026, 12, 3, 12, 0, 0, 0, time.UTC)
	coverage := te.Add(-365 * day)
	at := func(d time.Duration) time.Time { return te.Add(d) }
	ptr := func(t time.Time) *time.Time { return &t }
	yes, no := true, false

	cases := []struct {
		name string
		q    seenValueQuery
		want *bool
	}{
		{"no row: never seen", seenValueQuery{}, &no},
		{"first sighting is the trigger itself", seenValueQuery{Row: &seenValueRow{FirstSeenAt: te, LastSeenAt: te}}, &no},
		{"seen earlier inside lookback", seenValueQuery{Row: &seenValueRow{FirstSeenAt: at(-5 * day), LastSeenAt: at(-5 * day)}}, &yes},
		{"trigger refreshed last_seen; previous sighting inside lookback", seenValueQuery{Row: &seenValueRow{FirstSeenAt: at(-60 * day), LastSeenAt: te, PreviousLastSeenAt: ptr(at(-10 * day))}}, &yes},
		{"only sighting older than lookback", seenValueQuery{Row: &seenValueRow{FirstSeenAt: at(-40 * day), LastSeenAt: at(-40 * day)}}, &no},
		{"trigger refreshed; previous older than lookback", seenValueQuery{Row: &seenValueRow{FirstSeenAt: at(-90 * day), LastSeenAt: te, PreviousLastSeenAt: ptr(at(-45 * day))}}, &no},
		{"throttle window straddles lookback start", seenValueQuery{Row: &seenValueRow{FirstSeenAt: at(-50 * day), LastSeenAt: at(-30*day - time.Hour)}}, nil},
		{"later updates overwrote pre-trigger history", seenValueQuery{Row: &seenValueRow{FirstSeenAt: at(-90 * day), LastSeenAt: at(3 * day), PreviousLastSeenAt: ptr(at(1 * day))}}, nil},
		{"entity overflowed", seenValueQuery{Row: &seenValueRow{FirstSeenAt: at(-5 * day), LastSeenAt: at(-5 * day)}, EntityOverflowed: true}, nil},
		{"lookback precedes coverage start", seenValueQuery{CoverageStart: at(-10 * day)}, nil},
		{"lookback exceeds retention", seenValueQuery{RetentionDays: 20}, nil},
		{"evaluated later: window still inside retention", seenValueQuery{EvaluatedAt: at(300 * day)}, &no},
		{"evaluated later: window start pruned since", seenValueQuery{EvaluatedAt: at(380 * day)}, nil},
		{"evaluated later: sighting found is still seen", seenValueQuery{Row: &seenValueRow{FirstSeenAt: at(-5 * day), LastSeenAt: at(-5 * day)}, EvaluatedAt: at(380 * day)}, &yes},
		{"evaluation time before trigger is the trigger", seenValueQuery{EvaluatedAt: at(-time.Hour)}, &no},
		// Additional boundary cases (same algorithm).
		{"first sighting exactly at lookback start counts as seen", seenValueQuery{Row: &seenValueRow{FirstSeenAt: at(-30 * day), LastSeenAt: at(-30 * day)}}, &yes},
		{"sighting one microsecond before trigger is seen", seenValueQuery{Row: &seenValueRow{FirstSeenAt: te.Add(-time.Microsecond), LastSeenAt: te.Add(-time.Microsecond)}}, &yes},
		{"simultaneous ingestion is not before the trigger", seenValueQuery{Row: &seenValueRow{FirstSeenAt: te, LastSeenAt: te.Add(2 * day)}}, &no},
		{"throttle window ends exactly at lookback start", seenValueQuery{Row: &seenValueRow{FirstSeenAt: at(-50 * day), LastSeenAt: at(-31 * day)}}, &no},
		{"zero lookback is undetermined", seenValueQuery{Lookback: -1}, nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			q := tc.q
			q.TriggerIngestedAt = te
			if q.Lookback == 0 {
				q.Lookback = 30 * day
			} else if q.Lookback < 0 {
				q.Lookback = 0
			}
			if q.CoverageStart.IsZero() {
				q.CoverageStart = coverage
			}
			if q.RetentionDays == 0 {
				q.RetentionDays = 400
			}
			q.LastSeenThrottle = 24 * time.Hour
			got := seenBefore(q)
			switch {
			case tc.want == nil && got != nil:
				t.Fatalf("got %v, want null", *got)
			case tc.want != nil && got == nil:
				t.Fatalf("got null, want %v", *tc.want)
			case tc.want != nil && *got != *tc.want:
				t.Fatalf("got %v, want %v", *got, *tc.want)
			}
		})
	}
}

// --- profile functions --------------------------------------------------------

func TestProfileStatReturnsEveryStatistic(t *testing.T) {
	t.Parallel()
	want := map[string]float64{
		"mean": 100, "variance": 400, "stddev": 20, "p50": 90, "p95": 180, "p99": 300, "cap": 900,
		"min": 2, "p01": 5, "p05": 10, "p10": 20, "p25": 50, "p75": 120, "p90": 160, "max": 2500,
		"raw_mean": 120, "raw_variance": 2500, "raw_stddev": 50, "sample_count": 80, "row_count": 82,
		"hourly_count_p50": 0, "hourly_count_p95": 2, "hourly_count_p99": 4,
		"hourly_sum_p50": 0, "hourly_sum_p95": 250, "hourly_sum_p99": 500,
	}
	if len(want) != len(ProfileStatNames()) {
		t.Fatalf("test covers %d stats, catalogue has %v", len(want), ProfileStatNames())
	}
	stub := statsStub()
	stub.rows["entity|merchant_amount|m-1|"] = refreshedProfile()
	rt := statsRuntime(stub)
	for stat, expected := range want {
		value, details := evalStat(t, profileStatNode("merchant_amount", stat), rt)
		approx(t, stat, value, expected)
		if details["stat"] != stat || details["scope"] != "entity" || details["entity_value"] != "m-1" || details["sample_count"] != int64(80) {
			t.Fatalf("%s details = %#v", stat, details)
		}
	}
	if stub.defCalls != 1 || stub.rowCalls != 1 {
		t.Fatalf("reads: definition=%d row=%d; want one each per decision", stub.defCalls, stub.rowCalls)
	}
}

func TestProfileFunctionsReturnNullInsteadOfAWrongNumber(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name   string
		mutate func(*statsReaderStub, *Runtime)
		reason string
	}{
		{"profile not found", func(s *statsReaderStub, _ *Runtime) { s.defs = nil }, statReasonProfileNotFound},
		{"definition not ready", func(s *statsReaderStub, _ *Runtime) {
			d := s.defs["entity|merchant_amount"]
			d.Status = "backfilling"
			s.defs["entity|merchant_amount"] = d
		}, statReasonDefinitionNotReady},
		{"row disabled after definition cached", func(s *statsReaderStub, _ *Runtime) {
			r := s.rows["entity|merchant_amount|m-1|"]
			r.DefinitionStatus = "disabled"
			s.rows["entity|merchant_amount|m-1|"] = r
		}, statReasonDefinitionNotReady},
		{"no row for entity", func(s *statsReaderStub, _ *Runtime) { s.rows = nil }, statReasonNoProfileRow},
		{"insufficient history", func(s *statsReaderStub, _ *Runtime) {
			r := s.rows["entity|merchant_amount|m-1|"]
			r.SufficientHistory = false
			r.SampleCount = 3
			s.rows["entity|merchant_amount|m-1|"] = r
		}, statReasonInsufficientHistory},
		{"entity value missing", func(_ *statsReaderStub, rt *Runtime) { rt.Fields["merchant_id"] = nil }, statReasonEntityValueMissing},
		{"entity field not on trigger", func(s *statsReaderStub, _ *Runtime) {
			d := s.defs["entity|merchant_amount"]
			d.EntityField = "wallet_id"
			s.defs["entity|merchant_amount"] = d
		}, statReasonEntityFieldMissing},
		{"unsupported key type", func(s *statsReaderStub, _ *Runtime) {
			d := s.defs["entity|merchant_amount"]
			d.EntityField = "score"
			s.defs["entity|merchant_amount"] = d
		}, statReasonUnsupportedKeyType},
		{"statistic missing (lookup_count)", func(s *statsReaderStub, _ *Runtime) {
			r := s.rows["entity|merchant_amount|m-1|"]
			r.ValueP99 = nil
			s.rows["entity|merchant_amount|m-1|"] = r
		}, statReasonStatisticUnavailable},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			stub := statsStub()
			rt := statsRuntime(stub)
			aggregates := &spyAggregateTenantDataReader{err: errors.New("unexpected aggregate read for profile lookup")}
			rt.TenantDataReader = aggregates
			rt.AggregatePushdownMode = AggregatePushdownModeEnabled
			rt.AggregatePushdownAggregates = []string{"count", "sum", "avg"}
			tc.mutate(stub, &rt)
			value, details := evalStat(t, profileStatNode("merchant_amount", "p99"), rt)
			if value != nil || details["null_reason"] != tc.reason {
				t.Fatalf("value=%v reason=%v, want nil/%s", value, details["null_reason"], tc.reason)
			}
			if calls := aggregates.calls.Load(); calls != 0 {
				t.Fatalf("profile miss issued %d live aggregate reads; want none", calls)
			}
		})
	}
}

func TestRatioToBaselineReadsExplicitAggregateBeforeMissingBaseline(t *testing.T) {
	t.Parallel()
	stub := statsStub()
	stub.rows = nil
	rt := statsRuntime(stub)
	aggregates := &spyAggregateTenantDataReader{val: 140.0}
	rt.TenantDataReader = aggregates
	rt.AggregatePushdownMode = AggregatePushdownModeEnabled
	rt.AggregatePushdownAggregates = []string{"sum"}
	numerator := domainast.Node{Function: "Aggregator", NamedChildren: map[string]domainast.Node{
		"tableName": {Constant: "transactions"}, "fieldName": {Constant: "amount"}, "aggregator": {Constant: "SUM"},
	}}
	outcome, err := evaluateStatistic(context.Background(), ratioNode(numerator, "merchant_amount", "hourly_sum_p95"), rt)
	if err != nil || outcome.value != nil || outcome.details["null_reason"] != statReasonNoProfileRow {
		t.Fatalf("outcome=%#v err=%v, want a missing-profile result", outcome, err)
	}
	if calls := aggregates.calls.Load(); calls != 1 {
		t.Fatalf("live aggregate reads = %d, want 1 for the explicitly authored numerator", calls)
	}
}

func TestPartitionedProfileUsesTriggerPartitionValue(t *testing.T) {
	t.Parallel()
	stub := statsStub()
	def := stub.defs["entity|merchant_amount"]
	def.PartitionField = "product"
	stub.defs["entity|merchant_amount"] = def
	row := sampleProfile()
	row.PartitionValue = "payout"
	row.ValueP99 = f64(777)
	stub.rows = map[string]ports.EntityProfile{"entity|merchant_amount|m-1|payout": row, "entity|merchant_amount|m-1|": sampleProfile()}
	rt := statsRuntime(stub)
	rt.Fields["product"] = "payout"
	value, details := evalStat(t, profileStatNode("merchant_amount", "p99"), rt)
	approx(t, "partitioned p99", value, 777)
	if details["partition_field"] != "product" || details["partition_value"] != "payout" {
		t.Fatalf("details = %#v", details)
	}
	// A null partition value is stored by ingestion as '' (the unpartitioned key).
	rt = statsRuntime(stub)
	rt.Fields["product"] = nil
	value, _ = evalStat(t, profileStatNode("merchant_amount", "p99"), rt)
	approx(t, "null partition p99", value, 300)
}

func TestPeerGroupFallback(t *testing.T) {
	t.Parallel()
	stub := statsStub()
	thin := sampleProfile()
	thin.SufficientHistory = false
	thin.SampleCount = 2
	stub.rows["entity|merchant_amount|m-1|"] = thin
	peerDef := readyDef("merchant_amount", "peer_group", "segment")
	stub.defs["peer_group|merchant_amount"] = peerDef
	peer := sampleProfile()
	peer.DefinitionID = "def-peer_group"
	peer.EntityValue = "retail"
	peer.ValueP99 = f64(5000)
	stub.rows["peer_group|merchant_amount|retail|"] = peer

	rt := statsRuntime(stub)
	value, details := evalStat(t, profileStatNode("merchant_amount", "p99"), rt)
	approx(t, "peer p99", value, 5000)
	if details["scope"] != "peer_group" || details["peer_group_fallback"] != true || details["entity_profile_reason"] != statReasonInsufficientHistory || details["entity_value"] != "retail" {
		t.Fatalf("details = %#v", details)
	}

	// A brand-new entity (no row) also falls back.
	delete(stub.rows, "entity|merchant_amount|m-1|")
	value, _ = evalStat(t, profileStatNode("merchant_amount", "p99"), statsRuntime(stub))
	approx(t, "new entity peer p99", value, 5000)

	// Insufficient peer group: the entity's reason is reported, no number.
	peer.SufficientHistory = false
	stub.rows["peer_group|merchant_amount|retail|"] = peer
	value, details = evalStat(t, profileStatNode("merchant_amount", "p99"), statsRuntime(stub))
	if value != nil || details["null_reason"] != statReasonNoProfileRow || details["scope"] != "entity" {
		t.Fatalf("value=%v details=%#v", value, details)
	}

	// A definition that is not ready never falls back.
	stub = statsStub()
	stub.defs["peer_group|merchant_amount"] = peerDef
	stub.rows["peer_group|merchant_amount|retail|"] = sampleProfile()
	d := stub.defs["entity|merchant_amount"]
	d.Status = "disabled"
	stub.defs["entity|merchant_amount"] = d
	value, details = evalStat(t, profileStatNode("merchant_amount", "p99"), statsRuntime(stub))
	if value != nil || details["null_reason"] != statReasonDefinitionNotReady {
		t.Fatalf("value=%v details=%#v", value, details)
	}
}

func TestZScore(t *testing.T) {
	t.Parallel()
	stub := statsStub()
	value, details := evalStat(t, valueProfileNode("z_score", payloadNode("amount"), "merchant_amount"), statsRuntime(stub))
	approx(t, "z", value, 2) // (140-100)/20
	if details["mean"] != 100.0 || details["stddev"] != 20.0 || details["value"] != 140.0 {
		t.Fatalf("details = %#v", details)
	}
	row := sampleProfile()
	row.ValueVariance = f64(0)
	stub.rows["entity|merchant_amount|m-1|"] = row
	value, details = evalStat(t, valueProfileNode("z_score", payloadNode("amount"), "merchant_amount"), statsRuntime(stub))
	if value != nil || details["null_reason"] != statReasonZeroVariance {
		t.Fatalf("zero variance: value=%v details=%#v", value, details)
	}
	row.ValueVariance = nil
	stub.rows["entity|merchant_amount|m-1|"] = row
	value, details = evalStat(t, valueProfileNode("z_score", payloadNode("amount"), "merchant_amount"), statsRuntime(stub))
	if value != nil || details["null_reason"] != statReasonStatisticUnavailable {
		t.Fatalf("single sample: value=%v details=%#v", value, details)
	}
	rt := statsRuntime(statsStub())
	rt.Fields["amount"] = nil
	_, err := EvaluateNode(context.Background(), valueProfileNode("z_score", payloadNode("amount"), "merchant_amount"), rt)
	var nullErr *NullOperandError
	if !errors.As(err, &nullErr) {
		t.Fatalf("null value error = %v, want NullOperandError", err)
	}
}

func TestPercentileRank(t *testing.T) {
	t.Parallel()
	cases := []struct {
		amount       float64
		want         any
		lower, upper float64
	}{
		{90, 50.0, 50, 95},
		{135, 72.5, 50, 95}, // halfway between p50=90 and p95=180
		{180, 95.0, 95, 99},
		{240, 97.0, 95, 99},
		{300, 99.0, 99, 99.9},
		{600, 99.45, 99, 99.9}, // between p99=300 and cap=900 at rank 99.9
		{900, 99.9, 99.9, 100},
		{5000, 99.9, 99.9, 100},
	}
	for _, tc := range cases {
		rt := statsRuntime(statsStub())
		rt.Fields["amount"] = tc.amount
		value, details := evalStat(t, valueProfileNode("percentile_rank", payloadNode("amount"), "merchant_amount"), rt)
		approx(t, "rank", value, tc.want.(float64))
		if math.Abs(details["rank_lower"].(float64)-tc.lower) > 1e-9 || math.Abs(details["rank_upper"].(float64)-tc.upper) > 1e-9 {
			t.Fatalf("amount %v bracket = [%v, %v], want [%v, %v]", tc.amount, details["rank_lower"], details["rank_upper"], tc.lower, tc.upper)
		}
	}
	// Below p50 the view exposes no anchor: null, with the bracket recorded.
	rt := statsRuntime(statsStub())
	rt.Fields["amount"] = 10.0
	value, details := evalStat(t, valueProfileNode("percentile_rank", payloadNode("amount"), "merchant_amount"), rt)
	if value != nil || details["null_reason"] != statReasonBelowLowestPercentile || details["rank_upper"] != 50.0 {
		t.Fatalf("below median: value=%v details=%#v", value, details)
	}
	// Without a cap above p99 (cap_quantile 1): rank 99 is the lower bound above p99.
	stub := statsStub()
	row := sampleProfile()
	row.ValueCap, row.CapQuantile = nil, 1
	stub.rows["entity|merchant_amount|m-1|"] = row
	rt = statsRuntime(stub)
	rt.Fields["amount"] = 1e6
	value, details = evalStat(t, valueProfileNode("percentile_rank", payloadNode("amount"), "merchant_amount"), rt)
	approx(t, "uncapped top", value, 99)
	if details["rank_upper"] != 100.0 {
		t.Fatalf("details = %#v", details)
	}
	// Ties: p95 == p99 places the value at the higher anchor.
	stub = statsStub()
	row = sampleProfile()
	row.ValueP95, row.ValueP99 = f64(200), f64(200)
	stub.rows["entity|merchant_amount|m-1|"] = row
	rt = statsRuntime(stub)
	rt.Fields["amount"] = 200.0
	value, _ = evalStat(t, valueProfileNode("percentile_rank", payloadNode("amount"), "merchant_amount"), rt)
	approx(t, "tie", value, 99)
}

// TestPercentileRankWithAllAnchors covers rows refreshed after ingestion
// migration 000007: min (rank 0), p01..p99, cap (rank 99.9) and the
// unwinsorized max (rank 100).
func TestPercentileRankWithAllAnchors(t *testing.T) {
	t.Parallel()
	cases := []struct {
		amount       float64
		want         float64
		lower, upper float64
	}{
		{-5, 0, 0, 0},            // below min: bounded at 0
		{2, 0, 0, 1},             // at min
		{3.5, 0.5, 0, 1},         // halfway min=2 .. p01=5
		{5, 1, 1, 5},             // at p01
		{15, 7.5, 5, 10},         // halfway p05=10 .. p10=20
		{35, 17.5, 10, 25},       // halfway p10=20 .. p25=50
		{70, 37.5, 25, 50},       // halfway p25=50 .. p50=90
		{105, 62.5, 50, 75},      // halfway p50=90 .. p75=120
		{140, 82.5, 75, 90},      // halfway p75=120 .. p90=160
		{170, 92.5, 90, 95},      // halfway p90=160 .. p95=180
		{240, 97, 95, 99},        // unchanged
		{600, 99.45, 99, 99.9},   // unchanged p99 .. cap
		{1700, 99.95, 99.9, 100}, // halfway cap=900 .. max=2500 (max is not capped)
		{2500, 100, 100, 100},    // at max
		{1e9, 100, 100, 100},     // above max: bounded at 100
	}
	for _, tc := range cases {
		stub := statsStub()
		stub.rows["entity|merchant_amount|m-1|"] = refreshedProfile()
		rt := statsRuntime(stub)
		rt.Fields["amount"] = tc.amount
		value, details := evalStat(t, valueProfileNode("percentile_rank", payloadNode("amount"), "merchant_amount"), rt)
		approx(t, fmt.Sprintf("rank(%v)", tc.amount), value, tc.want)
		if math.Abs(details["rank_lower"].(float64)-tc.lower) > 1e-9 || math.Abs(details["rank_upper"].(float64)-tc.upper) > 1e-9 {
			t.Fatalf("amount %v bracket = [%v, %v], want [%v, %v]", tc.amount, details["rank_lower"], details["rank_upper"], tc.lower, tc.upper)
		}
		anchors := details["percentile_anchors"].(map[string]any)
		if len(anchors) != 12 || anchors["0"] != 2.0 || anchors["99.9"] != 900.0 || anchors["100"] != 2500.0 {
			t.Fatalf("anchors = %#v", anchors)
		}
	}

	rank := func(mutate func(*ports.EntityProfile), amount float64) (any, map[string]any) {
		t.Helper()
		stub := statsStub()
		row := refreshedProfile()
		mutate(&row)
		stub.rows["entity|merchant_amount|m-1|"] = row
		rt := statsRuntime(stub)
		rt.Fields["amount"] = amount
		return evalStat(t, valueProfileNode("percentile_rank", payloadNode("amount"), "merchant_amount"), rt)
	}
	// Partly filled anchors: each NULL anchor is simply missing.
	value, details := rank(func(p *ports.EntityProfile) { p.ValueMin, p.ValueP01, p.ValueP05 = nil, nil, nil }, 6)
	if value != nil || details["null_reason"] != statReasonBelowLowestPercentile || details["rank_upper"] != 10.0 {
		t.Fatalf("below p10 without min: value=%v details=%#v", value, details)
	}
	value, details = rank(func(p *ports.EntityProfile) { p.ValueMax = nil }, 5000)
	approx(t, "above cap without max", value, 99.9)
	if details["rank_upper"] != 100.0 {
		t.Fatalf("details = %#v", details)
	}
	// p50/p95/p99 missing means no value statistics at all.
	value, details = rank(func(p *ports.EntityProfile) { p.ValueP50 = nil }, 100)
	if value != nil || details["null_reason"] != statReasonStatisticUnavailable {
		t.Fatalf("missing p50: value=%v details=%#v", value, details)
	}
	// Ties resolve to the highest anchor at or below the value.
	value, _ = rank(func(p *ports.EntityProfile) { p.ValueMin, p.ValueP01, p.ValueP05 = f64(10), f64(10), f64(10) }, 10)
	approx(t, "tie min=p01=p05", value, 5)
	// A cap quantile below 0.99 winsorizes p95 and p99 to the cap: those
	// anchors are not true quantiles and are left out, the cap is used at its
	// own rank and max bounds the tail.
	value, details = rank(func(p *ports.EntityProfile) {
		p.CapQuantile, p.ValueCap, p.ValueP95, p.ValueP99 = 0.9, f64(160), f64(160), f64(160)
	}, 1330)
	approx(t, "cap_quantile 0.9", value, 95) // halfway cap=160 (90) .. max=2500 (100)
	anchors := details["percentile_anchors"].(map[string]any)
	if _, ok := anchors["95"]; ok || anchors["90"] != 160.0 || details["rank_lower"] != 90.0 {
		t.Fatalf("cap_quantile 0.9 anchors = %#v details = %#v", anchors, details)
	}
	// Anchors that decrease violate ingestion's contract: null, not a number.
	value, details = rank(func(p *ports.EntityProfile) { p.ValueP25 = f64(95) }, 92)
	if value != nil || details["null_reason"] != statReasonAnchorsInconsistent {
		t.Fatalf("inconsistent anchors: value=%v details=%#v", value, details)
	}
}

func TestRatioToBaselineNewBaselines(t *testing.T) {
	t.Parallel()
	stub := statsStub()
	stub.rows["entity|merchant_amount|m-1|"] = refreshedProfile()
	value, details := evalStat(t, ratioNode(payloadNode("amount"), "merchant_amount", "max"), statsRuntime(stub))
	approx(t, "ratio to max", value, 140.0/2500.0)
	if details["baseline"] != 2500.0 {
		t.Fatalf("details = %#v", details)
	}
	value, _ = evalStat(t, ratioNode(payloadNode("amount"), "merchant_amount", "p75"), statsRuntime(stub))
	approx(t, "ratio to p75", value, 140.0/120.0)
	// Un-refreshed rows: the new statistics are null, not zero.
	value, details = evalStat(t, ratioNode(payloadNode("amount"), "merchant_amount", "p25"), statsRuntime(statsStub()))
	if value != nil || details["null_reason"] != statReasonStatisticUnavailable {
		t.Fatalf("un-refreshed p25 baseline: value=%v details=%#v", value, details)
	}
	for _, stat := range []string{"min", "p01", "p05", "p10"} {
		if containsString(RatioBaselineStatNames(), stat) {
			t.Fatalf("%s must not be a ratio baseline", stat)
		}
		if _, errs := ValidateNode(ratioNode(payloadNode("amount"), "merchant_amount", stat), *statsModel(), "transactions"); len(errs) == 0 {
			t.Fatalf("ratio_to_baseline with stat %s validated", stat)
		}
	}
	for _, stat := range []string{"p25", "p75", "p90", "max"} {
		if _, errs := ValidateNode(ratioNode(payloadNode("amount"), "merchant_amount", stat), *statsModel(), "transactions"); len(errs) != 0 {
			t.Fatalf("ratio_to_baseline with stat %s: %v", stat, errs)
		}
	}
	for _, stat := range []string{"min", "p01", "p05", "p10", "p25", "p75", "p90", "max"} {
		if _, errs := ValidateNode(profileStatNode("merchant_amount", stat), *statsModel(), "transactions"); len(errs) != 0 {
			t.Fatalf("profile_stat %s: %v", stat, errs)
		}
		if !ProfileStatNeedsValues(stat) {
			t.Fatalf("%s must need values", stat)
		}
	}
}

func TestRatioToBaselineAndCostTier(t *testing.T) {
	t.Parallel()
	rt := statsRuntime(statsStub())
	value, details := evalStat(t, ratioNode(payloadNode("amount"), "merchant_amount", "hourly_sum_p99"), rt)
	approx(t, "ratio", value, 140.0/500.0)
	if details["numerator"] != 140.0 || details["baseline"] != 500.0 {
		t.Fatalf("details = %#v", details)
	}
	value, details = evalStat(t, ratioNode(payloadNode("amount"), "merchant_amount", "hourly_sum_p50"), statsRuntime(statsStub()))
	if value != nil || details["null_reason"] != statReasonZeroBaseline {
		t.Fatalf("zero baseline: value=%v details=%#v", value, details)
	}

	if tier := ClassifyNodeCostTier(ratioNode(payloadNode("amount"), "merchant_amount", "p99")); tier != costTierLocalDB {
		t.Fatalf("ratio with payload numerator tier = %d, want 1", tier)
	}
	aggregate := domainast.Node{Function: "Aggregator", NamedChildren: map[string]domainast.Node{
		"tableName": {Constant: "transactions"}, "fieldName": {Constant: "amount"}, "aggregator": {Constant: "SUM"},
	}}
	// The numerator's aggregator cost dominates; v2 ordering must evaluate the
	// node with the other aggregator-tier children, after cheap checks.
	if tier := ClassifyNodeCostTier(ratioNode(aggregate, "merchant_amount", "p99")); tier != costTierAggregator {
		t.Fatalf("ratio with Aggregator numerator tier = %d, want 3", tier)
	}
	for _, node := range []domainast.Node{
		profileStatNode("merchant_amount", "p99"),
		valueProfileNode("z_score", payloadNode("amount"), "merchant_amount"),
		valueProfileNode("percentile_rank", payloadNode("amount"), "merchant_amount"),
		rarityNode("merchant_amount", payloadNode("created_at")),
		novelNode("devices", payloadNode("device_id"), "P30D"),
	} {
		if tier := ClassifyNodeCostTier(node); tier != costTierLocalDB {
			t.Fatalf("%s tier = %d, want 1", node.Function, tier)
		}
	}
}

func TestTimeOfDayRarity(t *testing.T) {
	t.Parallel()
	if HourOfWeekIndex(time.Date(2026, 11, 30, 0, 0, 0, 0, time.UTC)) != 0 { // Monday
		t.Fatal("Monday 00:00 UTC must be bucket 0")
	}
	if HourOfWeekIndex(time.Date(2026, 12, 6, 23, 59, 0, 0, time.UTC)) != 167 { // Sunday
		t.Fatal("Sunday 23:00 UTC must be bucket 167")
	}
	if HourOfWeekIndex(time.Date(2026, 11, 30, 2, 30, 0, 0, time.FixedZone("UTC+2", 2*3600))) != 0 {
		t.Fatal("hour of week must be computed in UTC")
	}
	// Busiest bucket (Monday 10:00, 40 of 80): every bucket is at most as busy.
	value, details := evalStat(t, rarityNode("merchant_amount", payloadNode("created_at")), statsRuntime(statsStub()))
	approx(t, "busiest", value, 0)
	if details["hour_of_week"] != 10 || details["hour_count"] != int64(40) || details["total_count"] != int64(80) {
		t.Fatalf("details = %#v", details)
	}
	// Bucket with 20 of 80 (Tuesday 10:00): S = 165*1 + 2*21 = 207; 1 - 207/248.
	rt := statsRuntime(statsStub())
	rt.Fields["created_at"] = time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	value, _ = evalStat(t, rarityNode("merchant_amount", payloadNode("created_at")), rt)
	approx(t, "medium", value, 1-207.0/248.0)
	// Never-active bucket: S = 165 (zero-count buckets only); 1 - 165/248.
	rt.Fields["created_at"] = time.Date(2026, 12, 6, 3, 0, 0, 0, time.UTC)
	value, _ = evalStat(t, rarityNode("merchant_amount", payloadNode("created_at")), rt)
	approx(t, "unseen", value, 1-165.0/248.0)

	stub := statsStub()
	row := sampleProfile()
	row.HourOfWeekCounts = make([]int64, 168)
	stub.rows["entity|merchant_amount|m-1|"] = row
	value, details = evalStat(t, rarityNode("merchant_amount", payloadNode("created_at")), statsRuntime(stub))
	if value != nil || details["null_reason"] != statReasonNoActivity {
		t.Fatalf("no activity: value=%v details=%#v", value, details)
	}
	row.HourOfWeekCounts = make([]int64, 24)
	stub.rows["entity|merchant_amount|m-1|"] = row
	if _, err := EvaluateNode(context.Background(), rarityNode("merchant_amount", payloadNode("created_at")), statsRuntime(stub)); err == nil {
		t.Fatal("a malformed hour_of_week_counts array violates the view contract and must fail")
	}
}

func TestSeveralProfileFunctionsShareOneReadAndEvidenceAddsNone(t *testing.T) {
	t.Parallel()
	stub := statsStub()
	rt := statsRuntime(stub)
	rt.EvalCache = NewEvaluationCache()
	formula := domainast.Node{Function: "and", Children: []domainast.Node{
		{Function: "gt", Children: []domainast.Node{valueProfileNode("z_score", payloadNode("amount"), "merchant_amount"), {Constant: 1.0}}},
		{Function: "gt", Children: []domainast.Node{payloadNode("amount"), profileStatNode("merchant_amount", "p50")}},
		{Function: "gt", Children: []domainast.Node{rarityNode("merchant_amount", payloadNode("created_at")), {Constant: -1.0}}},
	}}
	raw, _ := json.Marshal(formula)
	ok, evidence, err := EvaluateFormulaWithEvidence(context.Background(), raw, rt)
	if err != nil || !ok {
		t.Fatalf("formula = %v, %v", ok, err)
	}
	if stub.defCalls != 1 || stub.rowCalls != 1 {
		t.Fatalf("reads: definition=%d row=%d; want one each", stub.defCalls, stub.rowCalls)
	}
	z := evidence.Children[0].Children[0]
	if z.Function != "z_score" || z.Details["mean"] != 100.0 || z.Details["computed_at"] == nil {
		t.Fatalf("z_score evidence = %#v", z)
	}
	encoded, err := json.Marshal(evidence)
	if err != nil || !strings.Contains(string(encoded), `"details"`) {
		t.Fatalf("evidence JSON = %s, %v", encoded, err)
	}
}

func TestProfileReaderErrorsFailTheEvaluation(t *testing.T) {
	t.Parallel()
	stub := statsStub()
	stub.err = errors.New("connection refused")
	if _, err := EvaluateNode(context.Background(), profileStatNode("merchant_amount", "p99"), statsRuntime(stub)); err == nil {
		t.Fatal("a database error must fail the evaluation, not return null")
	}
	rt := statsRuntime(statsStub())
	rt.ProfileReader = nil
	if _, err := EvaluateNode(context.Background(), profileStatNode("merchant_amount", "p99"), rt); err == nil || !strings.Contains(err.Error(), "not configured") {
		t.Fatalf("unconfigured reader error = %v", err)
	}
}

// --- is_novel -------------------------------------------------------------------

func novelStub(te time.Time) *statsReaderStub {
	stub := statsStub()
	stub.sets = map[string]ports.SeenValueSet{"account_devices": {
		DefinitionID: "set-1", SetName: "account_devices", Status: "active", TableName: "transactions",
		EntityField: "account_id", ValueField: "device_id", CoverageStartAt: te.Add(-200 * 24 * time.Hour), RetentionDays: 400,
	}}
	return stub
}

func TestIsNovel(t *testing.T) {
	t.Parallel()
	te := time.Date(2026, 12, 3, 12, 0, 0, 0, time.UTC)
	day := 24 * time.Hour
	obs := func(first, last time.Time) ports.SeenValueObservation {
		return ports.SeenValueObservation{DefinitionStatus: "active", CoverageStartAt: te.Add(-200 * day), RetentionDays: 400,
			EntityRowFound: true, ValueRowFound: true, FirstSeenAt: first, LastSeenAt: last, LastSeenThrottle: day}
	}
	cases := []struct {
		name   string
		obs    *ports.SeenValueObservation
		want   any
		reason string
	}{
		{"never seen", nil, true, ""},
		{"own sighting only (self-exclusion)", func() *ports.SeenValueObservation { o := obs(te, te); return &o }(), true, ""},
		{"seen 5 days ago", func() *ports.SeenValueObservation { o := obs(te.Add(-5*day), te.Add(-5*day)); return &o }(), false, ""},
		{"seen only before the lookback", func() *ports.SeenValueObservation { o := obs(te.Add(-90*day), te.Add(-60*day)); return &o }(), true, ""},
		{"throttle ambiguous", func() *ports.SeenValueObservation { o := obs(te.Add(-50*day), te.Add(-30*day-time.Hour)); return &o }(), nil, statReasonThrottleAmbiguous},
		{"overflowed entity", func() *ports.SeenValueObservation {
			o := obs(te.Add(-5*day), te.Add(-5*day))
			o.EntityOverflowed = true
			return &o
		}(), nil, statReasonEntityOverflowed},
		{"set disabled since metadata was cached", func() *ports.SeenValueObservation {
			o := obs(te.Add(-5*day), te.Add(-5*day))
			o.DefinitionStatus = "disabled"
			return &o
		}(), nil, statReasonSetDisabled},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			stub := novelStub(te)
			if tc.obs != nil {
				stub.observations = map[string]ports.SeenValueObservation{"account_devices|42|dev-9": *tc.obs}
			}
			rt := statsRuntime(stub)
			rt.TriggerIngestedAt, rt.TriggerIngestedAtSource = te, TriggerIngestedAtSourceStoredRecord
			value, details := evalStat(t, novelNode("account_devices", payloadNode("device_id"), "P30D"), rt)
			if value != tc.want {
				t.Fatalf("value = %v, want %v (details %#v)", value, tc.want, details)
			}
			if tc.reason != "" && details["null_reason"] != tc.reason {
				t.Fatalf("reason = %v, want %s", details["null_reason"], tc.reason)
			}
			if stub.lastObsKey != "account_devices|42|dev-9" {
				t.Fatalf("read key %q: entity must be the int field rendered as text", stub.lastObsKey)
			}
			if details["trigger_ingested_at_source"] != TriggerIngestedAtSourceStoredRecord {
				t.Fatalf("details = %#v", details)
			}
			if stub.obsCalls != 1 || stub.setCalls != 1 {
				t.Fatalf("reads: set=%d observation=%d; want one each", stub.setCalls, stub.obsCalls)
			}
		})
	}
}

func TestIsNovelNullWithoutReading(t *testing.T) {
	t.Parallel()
	te := time.Date(2026, 12, 3, 12, 0, 0, 0, time.UTC)
	stub := novelStub(te)
	rt := statsRuntime(stub)
	// No time at all (a runtime without Now): unknown after the one read.
	rt.Now = time.Time{}
	value, details := evalStat(t, novelNode("account_devices", payloadNode("device_id"), "P30D"), rt)
	if value != nil || details["null_reason"] != statReasonTriggerTimeUnknown || stub.obsCalls != 1 {
		t.Fatalf("value=%v details=%#v reads=%d", value, details, stub.obsCalls)
	}
	rt.Now = te
	rt.TriggerIngestedAt = te
	stub.sets = nil
	value, details = evalStat(t, novelNode("unknown_set", payloadNode("device_id"), "P30D"), rt)
	if value != nil || details["null_reason"] != statReasonSetNotFound {
		t.Fatalf("value=%v details=%#v", value, details)
	}
	stub = novelStub(te)
	set := stub.sets["account_devices"]
	set.Status = "disabled"
	stub.sets["account_devices"] = set
	rt = statsRuntime(stub)
	rt.TriggerIngestedAt = te
	value, details = evalStat(t, novelNode("account_devices", payloadNode("device_id"), "P30D"), rt)
	if value != nil || details["null_reason"] != statReasonSetDisabled || stub.obsCalls != 0 {
		t.Fatalf("value=%v details=%#v", value, details)
	}
	// Lookback beyond coverage: undetermined.
	stub = novelStub(te)
	rt = statsRuntime(stub)
	rt.TriggerIngestedAt = te
	value, details = evalStat(t, novelNode("account_devices", payloadNode("device_id"), "P365D"), rt)
	if value != nil || details["null_reason"] != statReasonIncompleteCoverage {
		t.Fatalf("value=%v details=%#v", value, details)
	}
	// Null value skips the rule like every other null operand.
	rt.Fields["device_id"] = nil
	_, err := EvaluateNode(context.Background(), novelNode("account_devices", payloadNode("device_id"), "P30D"), rt)
	var nullErr *NullOperandError
	if !errors.As(err, &nullErr) {
		t.Fatalf("null value error = %v", err)
	}
}

// TestIsNovelTriggerTimeResolution covers resolveIsNovelTriggerTime on every
// entry point: inline payloads (no ingestion time), stored records and
// record-ingested events, with and without a matching record marker.
func TestIsNovelTriggerTimeResolution(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 12, 3, 12, 0, 0, 0, time.UTC)
	day := 24 * time.Hour
	base := func() ports.SeenValueObservation {
		return ports.SeenValueObservation{DefinitionStatus: "active", CoverageStartAt: now.Add(-200 * day), RetentionDays: 400, LastSeenThrottle: day}
	}
	withRow := func(o ports.SeenValueObservation, first, last time.Time, prev *time.Time) ports.SeenValueObservation {
		o.EntityRowFound, o.ValueRowFound, o.FirstSeenAt, o.LastSeenAt, o.PreviousLastSeenAt = true, true, first, last, prev
		return o
	}
	withMarker := func(o ports.SeenValueObservation, entity, value string, at time.Time) ports.SeenValueObservation {
		o.RecordMarkerFound, o.RecordEntityValue, o.RecordSeenValue, o.RecordSightedAt = true, entity, value, at
		return o
	}
	ptr := func(t time.Time) *time.Time { return &t }
	ingested := now.Add(-10 * time.Minute)
	cases := []struct {
		name       string
		obs        ports.SeenValueObservation
		ingestedAt time.Time // stored record / event time; zero for inline
		requested  time.Time
		want       any
		source     string
		te         time.Time
		reason     string
	}{
		// (a) inline, record not ingested.
		{"inline, never seen", base(), time.Time{}, time.Time{}, true, TriggerTimeSourceDecisionTime, now, ""},
		{"inline, other record used it 5 days ago", withRow(base(), now.Add(-5*day), now.Add(-5*day), nil), time.Time{}, time.Time{}, false, TriggerTimeSourceDecisionTime, now, ""},
		{"inline, other record used it seconds ago", withRow(base(), now.Add(-time.Second), now.Add(-time.Second), nil), time.Time{}, time.Time{}, false, TriggerTimeSourceDecisionTime, now, ""},
		{"inline, only older than lookback", withRow(base(), now.Add(-90*day), now.Add(-60*day), nil), time.Time{}, time.Time{}, true, TriggerTimeSourceDecisionTime, now, ""},
		{"inline, ingestion clock ahead: recorded sighting still before", withRow(base(), now.Add(time.Millisecond), now.Add(time.Millisecond), nil), time.Time{}, time.Time{}, false, TriggerTimeSourceDecisionTime, now.Add(time.Millisecond + time.Microsecond), ""},
		{"inline, lookback beyond coverage", func() ports.SeenValueObservation { o := base(); o.CoverageStartAt = now.Add(-10 * day); return o }(), time.Time{}, time.Time{}, nil, TriggerTimeSourceDecisionTime, now, statReasonIncompleteCoverage},
		// (b) inline, the record was already ingested with this pair.
		{"inline, own first sighting only", withMarker(withRow(base(), ingested, ingested, nil), "42", "dev-9", ingested), time.Time{}, time.Time{}, true, TriggerTimeSourceRecordMarker, ingested, ""},
		{"inline, own sighting refreshed last_seen; previous use older than lookback", withMarker(withRow(base(), now.Add(-90*day), ingested, ptr(now.Add(-60*day))), "42", "dev-9", ingested), time.Time{}, time.Time{}, true, TriggerTimeSourceRecordMarker, ingested, ""},
		{"inline, own sighting refreshed last_seen; previous use inside lookback", withMarker(withRow(base(), now.Add(-90*day), ingested, ptr(now.Add(-3*day))), "42", "dev-9", ingested), time.Time{}, time.Time{}, false, TriggerTimeSourceRecordMarker, ingested, ""},
		{"inline, own sighting throttled behind another record's", withMarker(withRow(base(), now.Add(-2*time.Hour), now.Add(-2*time.Hour), nil), "42", "dev-9", ingested), time.Time{}, time.Time{}, false, TriggerTimeSourceRecordMarker, ingested, ""},
		{"inline, later record used it after this one: still novel", withMarker(withRow(base(), ingested, ingested, nil), "42", "dev-9", ingested), time.Time{}, time.Time{}, true, TriggerTimeSourceRecordMarker, ingested, ""},
		// Marker for another pair: the payload is a new use now.
		{"inline, record stored with another value", withMarker(withRow(base(), now.Add(-5*day), now.Add(-5*day), nil), "42", "dev-1", ingested), time.Time{}, time.Time{}, false, TriggerTimeSourceDecisionTime, now, ""},
		{"inline, record stored with another value, value unseen", withMarker(base(), "42", "dev-1", ingested), time.Time{}, time.Time{}, true, TriggerTimeSourceDecisionTime, now, ""},
		// (c) async retries evaluate at the acceptance time.
		{"async retry anchored at acceptance", withRow(base(), now.Add(-30*time.Minute), now.Add(-30*time.Minute), nil), time.Time{}, now.Add(-time.Hour), true, TriggerTimeSourceDecisionTime, now.Add(-time.Hour), ""},
		// Stored records and record-ingested events.
		{"stored, unrelated patch after the pair was set", withMarker(withRow(base(), ingested.Add(-day), ingested.Add(-day), nil), "42", "dev-9", ingested.Add(-day)), ingested, time.Time{}, true, TriggerTimeSourceRecordMarker, ingested.Add(-day), ""},
		{"stored, no marker (sighted before markers): row updated_at", withRow(base(), ingested, ingested, nil), ingested, time.Time{}, true, TriggerIngestedAtSourceStoredRecord, ingested, ""},
		{"stored, marker newer than evaluated version: fallback", withMarker(withRow(base(), now.Add(-2*day), now.Add(-time.Minute), ptr(now.Add(-2*day))), "42", "dev-9", now.Add(-time.Minute)), ingested, time.Time{}, false, TriggerIngestedAtSourceStoredRecord, ingested, ""},
		{"stored long ago: window rows may be pruned", withMarker(base(), "42", "dev-9", now.Add(-390*day)), now.Add(-380 * day), time.Time{}, nil, TriggerTimeSourceRecordMarker, now.Add(-390 * day), statReasonIncompleteCoverage},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			stub := novelStub(now)
			if tc.name == "stored long ago: window rows may be pruned" {
				set := stub.sets["account_devices"]
				set.CoverageStartAt = now.Add(-1000 * day)
				stub.sets["account_devices"] = set
				tc.obs.CoverageStartAt = now.Add(-1000 * day)
			}
			stub.observations = map[string]ports.SeenValueObservation{"account_devices|42|dev-9": tc.obs}
			rt := statsRuntime(stub)
			rt.DecisionRequestedAt = tc.requested
			if !tc.ingestedAt.IsZero() {
				rt.TriggerIngestedAt, rt.TriggerIngestedAtSource = tc.ingestedAt, TriggerIngestedAtSourceStoredRecord
			}
			value, details := evalStat(t, novelNode("account_devices", payloadNode("device_id"), "P30D"), rt)
			if value != tc.want {
				t.Fatalf("value = %v, want %v (details %#v)", value, tc.want, details)
			}
			if tc.reason != "" && details["null_reason"] != tc.reason {
				t.Fatalf("reason = %v, want %s", details["null_reason"], tc.reason)
			}
			if details["trigger_time_source"] != tc.source || details["trigger_time"] != tc.te.Format(time.RFC3339Nano) {
				t.Fatalf("trigger %v from %v, want %v from %s", details["trigger_time"], details["trigger_time_source"], tc.te.Format(time.RFC3339Nano), tc.source)
			}
			if stub.obsCalls != 1 || stub.lastObject != "tx-1" {
				t.Fatalf("reads=%d object=%q; want one read for the trigger record", stub.obsCalls, stub.lastObject)
			}
		})
	}
}

func TestIsNovelRendersIPValuesAsIngestionStoresThem(t *testing.T) {
	t.Parallel()
	te := time.Date(2026, 12, 3, 12, 0, 0, 0, time.UTC)
	stub := novelStub(te)
	stub.sets["account_ips"] = ports.SeenValueSet{DefinitionID: "set-2", SetName: "account_ips", Status: "active", TableName: "transactions",
		EntityField: "merchant_id", ValueField: "ip_address", CoverageStartAt: te.Add(-200 * 24 * time.Hour), RetentionDays: 400}
	rt := statsRuntime(stub)
	rt.TriggerIngestedAt = te
	if _, err := EvaluateNode(context.Background(), novelNode("account_ips", payloadNode("ip_address"), "720h"), rt); err != nil {
		t.Fatal(err)
	}
	if stub.lastObsKey != "account_ips|m-1|203.0.113.7/32" {
		t.Fatalf("read key %q, want text(inet) rendering", stub.lastObsKey)
	}
}

func TestStatisticKeyText(t *testing.T) {
	t.Parallel()
	cases := []struct {
		value     any
		fieldType string
		text      string
		present   bool
		supported bool
	}{
		{"abc ", "string", "abc ", true, true},
		{nil, "string", "", false, true},
		{int64(-12), "int", "-12", true, true},
		{json.Number("42"), "int", "42", true, true},
		{42.0, "int", "42", true, true},
		{42.5, "int", "", true, false},
		{true, "bool", "true", true, true},
		{"10.0.0.1", "ip_address", "10.0.0.1/32", true, true},
		{"2001:DB8::1", "ip_address", "2001:db8::1/128", true, true},
		{"::ffff:10.0.0.1", "ip_address", "::ffff:10.0.0.1/128", true, true},
		{"not-an-ip", "ip_address", "", true, false},
		{1.5, "float", "", true, false},
		{time.Now(), "timestamp", "", true, false},
	}
	for _, tc := range cases {
		text, present, supported := StatisticKeyText(tc.value, tc.fieldType)
		if text != tc.text || present != tc.present || supported != tc.supported {
			t.Fatalf("StatisticKeyText(%#v, %s) = %q,%v,%v; want %q,%v,%v", tc.value, tc.fieldType, text, present, supported, tc.text, tc.present, tc.supported)
		}
	}
}

// --- validation and catalogue ---------------------------------------------------

func TestStatisticalFunctionValidation(t *testing.T) {
	t.Parallel()
	model := *statsModel()
	valid := []struct {
		node domainast.Node
		want domainast.ValueType
	}{
		{profileStatNode("merchant_amount", "hourly_count_p99"), domainast.ValueTypeNumber},
		{valueProfileNode("z_score", payloadNode("amount"), "merchant_amount"), domainast.ValueTypeNumber},
		{valueProfileNode("percentile_rank", payloadNode("amount"), "merchant_amount"), domainast.ValueTypeNumber},
		{ratioNode(payloadNode("amount"), "merchant_amount", "mean"), domainast.ValueTypeNumber},
		{rarityNode("merchant_amount", payloadNode("created_at")), domainast.ValueTypeTimestamp},
		{novelNode("account_devices", payloadNode("device_id"), "P30D"), domainast.ValueTypeBool},
		{novelNode("account_ips", payloadNode("ip_address"), "720h"), domainast.ValueTypeBool},
	}
	valid[4].want = domainast.ValueTypeNumber
	for _, tc := range valid {
		got, errs := ValidateNode(tc.node, model, "transactions")
		if len(errs) > 0 || got != tc.want {
			t.Fatalf("%s: type=%s errs=%v", tc.node.Function, got, errs)
		}
	}
	invalid := []struct {
		node domainast.Node
		want string
	}{
		{profileStatNode("merchant_amount", "p80"), "must be one of the constants"},
		{profileStatNode("", "p99"), "\"profile\" must be a non-empty constant"},
		{profileStatNode(" merchant_amount", "p99"), "without surrounding spaces"},
		{domainast.Node{Function: "profile_stat", NamedChildren: map[string]domainast.Node{"profile": payloadNode("merchant_id"), "stat": {Constant: "p99"}}}, "\"profile\" must be a non-empty constant"},
		{ratioNode(payloadNode("amount"), "merchant_amount", "variance"), "must be one of the constants"},
		{valueProfileNode("z_score", payloadNode("merchant_id"), "merchant_amount"), "\"value\" must resolve to number"},
		{rarityNode("merchant_amount", payloadNode("amount")), "\"timestamp\" must resolve to timestamp"},
		{novelNode("account_devices", payloadNode("device_id"), "soon"), "invalid lookback"},
		{novelNode("account_devices", payloadNode("device_id"), "P2000D"), "must not exceed"},
		{novelNode("account_devices", payloadNode("created_at"), "P30D"), "must resolve to string, ip_address, number or bool"},
		{domainast.Node{Function: "is_novel", NamedChildren: map[string]domainast.Node{"set": {Constant: "s"}, "value": payloadNode("device_id"), "lookback": payloadNode("device_id")}}, "\"lookback\" must be a constant duration"},
		{domainast.Node{Function: "z_score", Children: []domainast.Node{payloadNode("amount")}}, "does not accept positional children"},
		{domainast.Node{Function: "z_score", NamedChildren: map[string]domainast.Node{"profile": {Constant: "p"}}}, "requires named child \"value\""},
		{domainast.Node{Function: "profile_stat", NamedChildren: map[string]domainast.Node{"profile": {Constant: "p"}, "stat": {Constant: "p99"}, "entity": {Constant: "x"}}}, "does not accept named child \"entity\""},
	}
	for _, tc := range invalid {
		_, errs := ValidateNode(tc.node, model, "transactions")
		if !strings.Contains(strings.Join(errs, "; "), tc.want) {
			t.Fatalf("%s: errs=%v, want %q", tc.node.Function, errs, tc.want)
		}
	}
}

func TestCollectStatisticalReferences(t *testing.T) {
	t.Parallel()
	formula := domainast.Node{Function: "or", Children: []domainast.Node{
		{Function: "gt", Children: []domainast.Node{profileStatNode("merchant_amount", "p99"), {Constant: 1.0}}},
		{Function: "and", Children: []domainast.Node{novelNode("account_ips", payloadNode("ip_address"), "P30D")}},
	}}
	refs := CollectStatisticalReferences(formula, *statsModel(), "transactions")
	if len(refs) != 2 || refs[0].Kind != StatisticalReferenceProfile || refs[0].Stat != "p99" ||
		refs[1].Kind != StatisticalReferenceSeenValueSet || refs[1].Name != "account_ips" || refs[1].ValueType != domainast.ValueTypeIPAddress {
		t.Fatalf("refs = %#v", refs)
	}
}

func TestCatalogListsStatisticalFunctions(t *testing.T) {
	t.Parallel()
	found := map[string]FunctionDescriptor{}
	for _, d := range SupportedFunctionCatalog() {
		found[d.Name] = d
	}
	for _, name := range []string{"profile_stat", "z_score", "percentile_rank", "ratio_to_baseline", "is_novel", "time_of_day_rarity"} {
		d, ok := found[name]
		if !ok {
			t.Fatalf("catalogue lacks %s", name)
		}
		var node domainast.Node
		if err := json.Unmarshal([]byte(d.Example), &node); err != nil {
			t.Fatalf("%s example: %v", name, err)
		}
		if _, errs := ValidateNode(node, *statsModel(), "transactions"); len(errs) > 0 {
			t.Fatalf("%s example does not validate: %v", name, errs)
		}
		if !d.SupportsNamedArgs || len(d.Arguments) == 0 || d.Category != "statistical baselines" {
			t.Fatalf("%s descriptor = %#v", name, d)
		}
	}
}
