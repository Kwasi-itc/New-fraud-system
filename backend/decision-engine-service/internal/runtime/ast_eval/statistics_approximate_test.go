package ast_eval

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/ports"
)

// TestSeenBeforeApproximateMirrorsIngestion repeats ingestion's
// TestSeenBeforeApproximateTrigger cases (ingestion-service
// internal/domain/ingestion/seen_values_test.go) against seenBeforeApproximate.
func TestSeenBeforeApproximateMirrorsIngestion(t *testing.T) {
	day := 24 * time.Hour
	lower := time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)
	upper := lower.Add(10 * day)
	at := func(d time.Duration) time.Time { return lower.Add(d) }
	ptr := func(t time.Time) *time.Time { return &t }
	yes := true
	base := seenValueQuery{CoverageStart: lower.Add(-365 * day), RetentionDays: 400, Lookback: 30 * day, LastSeenThrottle: day}
	with := func(row *seenValueRow) seenValueQuery { q := base; q.Row = row; return q }
	cases := []struct {
		name      string
		q         seenValueQuery
		notBefore *time.Time
		want      *bool
	}{
		{"other sighting before the lower bound and inside every window", with(&seenValueRow{FirstSeenAt: at(-5 * day), LastSeenAt: at(-5 * day)}), ptr(lower), &yes},
		{"only the record's own sighting inside the bounds", with(&seenValueRow{FirstSeenAt: at(2 * day), LastSeenAt: at(2 * day)}), ptr(lower), nil},
		{"sighting before the lower bound but outside the latest window", with(&seenValueRow{FirstSeenAt: at(-25 * day), LastSeenAt: at(-25 * day)}), ptr(lower), nil},
		{"never seen is not provable", with(nil), ptr(lower), nil},
		{"no lower bound", with(&seenValueRow{FirstSeenAt: at(-5 * day), LastSeenAt: at(-5 * day)}), nil, nil},
		{"bounds wider than the lookback", func() seenValueQuery {
			q := with(&seenValueRow{FirstSeenAt: at(-5 * day), LastSeenAt: at(-5 * day)})
			q.Lookback = 5 * day
			return q
		}(), ptr(lower), nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := seenBeforeApproximate(tc.q, tc.notBefore, upper)
			if (got == nil) != (tc.want == nil) || (got != nil && *got != *tc.want) {
				t.Fatalf("got %v, want %v", got, tc.want)
			}
		})
	}
	// The exact interpretation at the upper bound counts the record's own
	// sighting: the misleading "seen" this guards against.
	q := with(&seenValueRow{FirstSeenAt: at(2 * day), LastSeenAt: at(2 * day)})
	q.TriggerIngestedAt = upper
	if got := seenBefore(q); got == nil || !*got {
		t.Fatalf("exact trigger at the upper bound: %v", got)
	}
}

// sightingStub adds the exclusion-aware probe to statsReaderStub.
type sightingStub struct {
	*statsReaderStub
	probe     ports.SeenValueSightingProbe
	probeErr  error
	calls     int
	from, to  time.Time
	objectIDs []string
}

func (s *sightingStub) SeenValueNonExcludedSighting(_ context.Context, _ string, _ ports.SeenValueSet, _, _, objectID string, from, to time.Time, limit int) (ports.SeenValueSightingProbe, error) {
	s.calls++
	s.from, s.to = from, to
	s.objectIDs = append(s.objectIDs, objectID)
	p := s.probe
	p.Limit = limit
	return p, s.probeErr
}

func TestIsNovelApproximateRecordMarker(t *testing.T) {
	day := 24 * time.Hour
	te := time.Date(2026, 12, 3, 12, 0, 0, 0, time.UTC) // marker sighted_at (upper bound)
	notBefore := te.Add(-2 * day)
	base := func(first, last time.Time, lowerBound *time.Time) ports.SeenValueObservation {
		return ports.SeenValueObservation{DefinitionStatus: "active", CoverageStartAt: te.Add(-200 * day), RetentionDays: 400,
			EntityRowFound: true, ValueRowFound: true, FirstSeenAt: first, LastSeenAt: last, LastSeenThrottle: day,
			RecordMarkerFound: true, RecordEntityValue: "42", RecordSeenValue: "dev-9", RecordSightedAt: te,
			RecordSightedApproximate: true, RecordSightedNotBefore: lowerBound}
	}
	cases := []struct {
		name   string
		obs    ports.SeenValueObservation
		want   any
		reason string
	}{
		// Another record used the device 5 days before the record was
		// created: before every possible trigger time, inside every window.
		{"seen before the lower bound", base(te.Add(-5*day), te.Add(-5*day), &notBefore), false, ""},
		// Only a sighting between the bounds: it may be the record's own.
		{"sighting inside the bounds", base(te.Add(-day), te.Add(-day), &notBefore), nil, statReasonApproximateUndetermined},
		// Never seen cannot be proven with an approximate trigger time.
		{"first sighting is the record's", base(notBefore, notBefore, &notBefore), nil, statReasonApproximateUndetermined},
		// No lower bound: always unknown, even with an old sighting.
		{"no lower bound", base(te.Add(-5*day), te.Add(-5*day), nil), nil, statReasonApproximateUnbounded},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			stub := novelStub(te)
			stub.observations = map[string]ports.SeenValueObservation{"account_devices|42|dev-9": tc.obs}
			rt := statsRuntime(stub)
			rt.TriggerIngestedAt, rt.TriggerIngestedAtSource = te, TriggerIngestedAtSourceStoredRecord
			value, details := evalStat(t, novelNode("account_devices", payloadNode("device_id"), "P30D"), rt)
			if value != tc.want {
				t.Fatalf("value = %v, want %v (details %#v)", value, tc.want, details)
			}
			if tc.reason != "" && details["null_reason"] != tc.reason {
				t.Fatalf("reason = %v, want %s", details["null_reason"], tc.reason)
			}
			if details["trigger_time_source"] != TriggerTimeSourceRecordMarkerApproximate || details["record_marker_approximate"] != true {
				t.Fatalf("details = %#v", details)
			}
			if stub.obsCalls != 1 {
				t.Fatalf("observation reads = %d, want 1", stub.obsCalls)
			}
		})
	}
	// An exact marker keeps the exact interpretation.
	stub := novelStub(te)
	exact := base(te.Add(-day), te.Add(-day), nil)
	exact.RecordSightedApproximate = false
	stub.observations = map[string]ports.SeenValueObservation{"account_devices|42|dev-9": exact}
	rt := statsRuntime(stub)
	rt.TriggerIngestedAt, rt.TriggerIngestedAtSource = te, TriggerIngestedAtSourceStoredRecord
	value, details := evalStat(t, novelNode("account_devices", payloadNode("device_id"), "P30D"), rt)
	if value != false || details["trigger_time_source"] != TriggerTimeSourceRecordMarker || details["record_marker_approximate"] != false {
		t.Fatalf("exact marker: %v %#v", value, details)
	}
}

func TestIsNovelExclusionEvidence(t *testing.T) {
	day := 24 * time.Hour
	te := time.Date(2026, 12, 3, 12, 0, 0, 0, time.UTC)
	seenObs := ports.SeenValueObservation{DefinitionStatus: "active", CoverageStartAt: te.Add(-200 * day), RetentionDays: 400,
		EntityRowFound: true, ValueRowFound: true, FirstSeenAt: te.Add(-5 * day), LastSeenAt: te.Add(-5 * day), LastSeenThrottle: day}
	run := func(probe ports.SeenValueSightingProbe, probeErr error, obs *ports.SeenValueObservation) (any, map[string]any, *sightingStub) {
		t.Helper()
		inner := novelStub(te)
		if obs != nil {
			inner.observations = map[string]ports.SeenValueObservation{"account_devices|42|dev-9": *obs}
		}
		stub := &sightingStub{statsReaderStub: inner, probe: probe, probeErr: probeErr}
		rt := statsRuntime(inner)
		rt.SeenValueReader = stub
		rt.ObjectID = "tx-self"
		rt.TriggerIngestedAt, rt.TriggerIngestedAtSource = te, TriggerIngestedAtSourceStoredRecord
		value, details := evalStat(t, novelNode("account_devices", payloadNode("device_id"), "P30D"), rt)
		return value, details, stub
	}

	value, details, stub := run(ports.SeenValueSightingProbe{NonExcludedFound: true, Examined: 2, Excluded: 1}, nil, &seenObs)
	if value != false || details["seen_only_by_excluded_records"] != false || stub.calls != 1 {
		t.Fatalf("non-excluded sighting: %v %#v calls=%d", value, details, stub.calls)
	}
	if !stub.from.Equal(te.Add(-30*day)) || !stub.to.Equal(te) || stub.objectIDs[0] != "tx-self" {
		t.Fatalf("probe window [%s, %s) object %v", stub.from, stub.to, stub.objectIDs)
	}
	probe, _ := details["exclusion_probe"].(map[string]any)
	if probe["examined"] != 2 || probe["excluded"] != 1 || probe["limit"] != SeenValueSightingProbeLimit {
		t.Fatalf("probe evidence %#v", details["exclusion_probe"])
	}

	// Only excluded records in the markers: still "seen" (the reverse
	// inference is unsound), evidence unknown, never true.
	value, details, _ = run(ports.SeenValueSightingProbe{Examined: 3, Excluded: 3}, nil, &seenObs)
	if value != false || details["seen_only_by_excluded_records"] != "unknown" {
		t.Fatalf("excluded-only: %v %#v", value, details)
	}

	// A failed probe never fails the decision or changes the answer.
	value, details, _ = run(ports.SeenValueSightingProbe{}, errors.New("probe down"), &seenObs)
	if value != false || details["seen_only_by_excluded_records"] != "unknown" || details["exclusion_probe"] != "failed" {
		t.Fatalf("failed probe: %v %#v", value, details)
	}

	// Novel and unknown answers never run the probe.
	value, details, stub = run(ports.SeenValueSightingProbe{NonExcludedFound: true}, nil, nil)
	if value != true || stub.calls != 0 || details["seen_only_by_excluded_records"] != nil {
		t.Fatalf("novel answer probed: %v %#v calls=%d", value, details, stub.calls)
	}

	// The approximate path probes [sighted_at - lookback, sighted_not_before).
	notBefore := te.Add(-2 * day)
	approx := seenObs
	approx.RecordMarkerFound, approx.RecordEntityValue, approx.RecordSeenValue, approx.RecordSightedAt = true, "42", "dev-9", te
	approx.RecordSightedApproximate, approx.RecordSightedNotBefore = true, &notBefore
	value, _, stub = run(ports.SeenValueSightingProbe{NonExcludedFound: true}, nil, &approx)
	if value != false || !stub.from.Equal(te.Add(-30*day)) || !stub.to.Equal(notBefore) {
		t.Fatalf("approximate probe window [%s, %s), value %v", stub.from, stub.to, value)
	}

	// Readers without the probe report it as unavailable.
	inner := novelStub(te)
	inner.observations = map[string]ports.SeenValueObservation{"account_devices|42|dev-9": seenObs}
	rt := statsRuntime(inner)
	rt.TriggerIngestedAt = te
	_, details = evalStat(t, novelNode("account_devices", payloadNode("device_id"), "P30D"), rt)
	if details["exclusion_probe"] != "unavailable" || details["seen_only_by_excluded_records"] != "unknown" {
		t.Fatalf("no probe reader: %#v", details)
	}
}
