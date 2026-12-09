package ingestion

import (
	"testing"
	"time"
)

func TestSeenBeforeSelfExclusionLookbackThrottleAndOverflow(t *testing.T) {
	day := 24 * time.Hour
	te := time.Date(2026, 12, 3, 12, 0, 0, 0, time.UTC)
	coverage := te.Add(-365 * day)
	at := func(d time.Duration) time.Time { return te.Add(d) }
	ptr := func(t time.Time) *time.Time { return &t }
	yes, no := true, false

	cases := []struct {
		name string
		q    SeenValueQuery
		want *bool
	}{
		{"no row: never seen", SeenValueQuery{}, &no},
		{"first sighting is the trigger itself", SeenValueQuery{Row: &SeenValueRow{FirstSeenAt: te, LastSeenAt: te}}, &no},
		{"seen earlier inside lookback", SeenValueQuery{Row: &SeenValueRow{FirstSeenAt: at(-5 * day), LastSeenAt: at(-5 * day)}}, &yes},
		{"trigger refreshed last_seen; previous sighting inside lookback", SeenValueQuery{Row: &SeenValueRow{FirstSeenAt: at(-60 * day), LastSeenAt: te, PreviousLastSeenAt: ptr(at(-10 * day))}}, &yes},
		{"only sighting older than lookback", SeenValueQuery{Row: &SeenValueRow{FirstSeenAt: at(-40 * day), LastSeenAt: at(-40 * day)}}, &no},
		{"trigger refreshed; previous older than lookback", SeenValueQuery{Row: &SeenValueRow{FirstSeenAt: at(-90 * day), LastSeenAt: te, PreviousLastSeenAt: ptr(at(-45 * day))}}, &no},
		{"throttle window straddles lookback start", SeenValueQuery{Row: &SeenValueRow{FirstSeenAt: at(-50 * day), LastSeenAt: at(-30*day - time.Hour)}}, nil},
		{"later updates overwrote pre-trigger history", SeenValueQuery{Row: &SeenValueRow{FirstSeenAt: at(-90 * day), LastSeenAt: at(3 * day), PreviousLastSeenAt: ptr(at(1 * day))}}, nil},
		{"entity overflowed", SeenValueQuery{Row: &SeenValueRow{FirstSeenAt: at(-5 * day), LastSeenAt: at(-5 * day)}, EntityOverflowed: true}, nil},
		{"lookback precedes coverage start", SeenValueQuery{CoverageStart: at(-10 * day)}, nil},
		{"lookback exceeds retention", SeenValueQuery{RetentionDays: 20}, nil},
		// A trigger time in the past (record marker, late stored evaluation):
		// rows the window needs may have been pruned since.
		{"evaluated later: window still inside retention", SeenValueQuery{EvaluatedAt: at(300 * day)}, &no},
		{"evaluated later: window start pruned since", SeenValueQuery{EvaluatedAt: at(380 * day)}, nil},
		{"evaluated later: sighting found is still seen", SeenValueQuery{Row: &SeenValueRow{FirstSeenAt: at(-5 * day), LastSeenAt: at(-5 * day)}, EvaluatedAt: at(380 * day)}, &yes},
		{"evaluation time before trigger is the trigger", SeenValueQuery{EvaluatedAt: at(-time.Hour)}, &no},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			q := tc.q
			q.TriggerIngestedAt = te
			q.Lookback = 30 * day
			if q.CoverageStart.IsZero() {
				q.CoverageStart = coverage
			}
			if q.RetentionDays == 0 {
				q.RetentionDays = 400
			}
			got := SeenBefore(q)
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

// An approximate marker bounds the record's own sighting T to
// [notBefore, notAfter]. Only a sighting before notBefore that every possible
// window [Te - lookback, Te) contains proves "seen"; everything else is
// unknown, including the record's own sighting, which an exact trigger at
// notAfter would wrongly count as "seen".
func TestSeenBeforeApproximateTrigger(t *testing.T) {
	day := 24 * time.Hour
	lower := time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)
	upper := lower.Add(10 * day)
	at := func(d time.Duration) time.Time { return lower.Add(d) }
	ptr := func(t time.Time) *time.Time { return &t }
	yes := true
	base := SeenValueQuery{CoverageStart: lower.Add(-365 * day), RetentionDays: 400, Lookback: 30 * day}
	with := func(row *SeenValueRow) SeenValueQuery { q := base; q.Row = row; return q }
	cases := []struct {
		name      string
		q         SeenValueQuery
		notBefore *time.Time
		want      *bool
	}{
		{"other sighting before the lower bound and inside every window", with(&SeenValueRow{FirstSeenAt: at(-5 * day), LastSeenAt: at(-5 * day)}), ptr(lower), &yes},
		{"only the record's own sighting inside the bounds", with(&SeenValueRow{FirstSeenAt: at(2 * day), LastSeenAt: at(2 * day)}), ptr(lower), nil},
		{"sighting before the lower bound but outside the latest window", with(&SeenValueRow{FirstSeenAt: at(-25 * day), LastSeenAt: at(-25 * day)}), ptr(lower), nil},
		{"never seen is not provable", with(nil), ptr(lower), nil},
		{"no lower bound", with(&SeenValueRow{FirstSeenAt: at(-5 * day), LastSeenAt: at(-5 * day)}), nil, nil},
		{"bounds wider than the lookback", func() SeenValueQuery {
			q := with(&SeenValueRow{FirstSeenAt: at(-5 * day), LastSeenAt: at(-5 * day)})
			q.Lookback = 5 * day
			return q
		}(), ptr(lower), nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := SeenBeforeApproximateTrigger(tc.q, tc.notBefore, upper)
			if (got == nil) != (tc.want == nil) || (got != nil && *got != *tc.want) {
				t.Fatalf("got %v, want %v", got, tc.want)
			}
		})
	}
	// The exact interpretation at notAfter counts the record's own sighting.
	q := with(&SeenValueRow{FirstSeenAt: at(2 * day), LastSeenAt: at(2 * day)})
	q.TriggerIngestedAt = upper
	if got := SeenBefore(q); got == nil || !*got {
		t.Fatalf("exact trigger at the upper bound: %v (expected the misleading 'seen' this guards against)", got)
	}
}
