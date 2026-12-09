package dashboard

import (
	"testing"
	"time"
)

func TestWindowsHaveFixedBucketsAlignedToTheEpoch(t *testing.T) {
	now := time.Date(2027, 1, 5, 10, 7, 30, 0, time.FixedZone("UTC+3", 3*3600))
	for _, tc := range []struct {
		name       string
		start, end time.Time
		buckets    int
	}{
		{"15m", time.Date(2027, 1, 5, 6, 53, 0, 0, time.UTC), time.Date(2027, 1, 5, 7, 8, 0, 0, time.UTC), 15},
		{"1h", time.Date(2027, 1, 5, 6, 8, 0, 0, time.UTC), time.Date(2027, 1, 5, 7, 8, 0, 0, time.UTC), 30},
		{"24h", time.Date(2027, 1, 4, 7, 30, 0, 0, time.UTC), time.Date(2027, 1, 5, 7, 30, 0, 0, time.UTC), 48},
	} {
		w, err := ParseWindow(tc.name)
		if err != nil {
			t.Fatal(err)
		}
		start, end := w.Range(now)
		if w.Buckets != tc.buckets || !start.Equal(tc.start) || !end.Equal(tc.end) || end.Sub(start) != time.Duration(w.Buckets)*w.Bucket {
			t.Errorf("%s: %s..%s (%d), want %s..%s (%d)", tc.name, start, end, w.Buckets, tc.start, tc.end, tc.buckets)
		}
	}
	// A time exactly on a bucket boundary starts a new (in-progress) bucket.
	w, _ := ParseWindow("15m")
	if _, end := w.Range(time.Date(2027, 1, 5, 10, 8, 0, 0, time.UTC)); !end.Equal(time.Date(2027, 1, 5, 10, 9, 0, 0, time.UTC)) {
		t.Errorf("boundary end = %s", end)
	}
	if w, err := ParseWindow(""); err != nil || w.Name != "1h" {
		t.Errorf("default window = %+v, %v", w, err)
	}
	for _, bad := range []string{"7d", "1H", "60m", " 1h"} {
		if _, err := ParseWindow(bad); err == nil {
			t.Errorf("%q accepted", bad)
		}
	}
}

func TestOutcomeCountsAdd(t *testing.T) {
	var c OutcomeCounts
	for _, o := range []string{"approve", "review", "block_and_review", "decline", "unknown"} {
		c.Add(o, 2)
	}
	if c != (OutcomeCounts{Approve: 2, Review: 2, BlockAndReview: 2, Decline: 2, Total: 10}) {
		t.Fatalf("counts = %+v", c)
	}
}
