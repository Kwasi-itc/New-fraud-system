package service

import (
	"testing"
	"time"

	"github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/domain/dashboard"
)

func TestBuildDashboardActivityShapesFixedBucketsAndBins(t *testing.T) {
	w, _ := dashboard.ParseWindow("15m")
	now := time.Date(2027, 1, 5, 10, 7, 30, 0, time.UTC)
	start, _ := w.Range(now)
	snap := dashboard.Snapshot{
		Buckets: map[time.Time]map[string]int64{
			start:                       {"approve": 3, "decline": 1},
			start.Add(14 * time.Minute): {"review": 2},
			start.Add(-time.Minute):     {"approve": 100}, // outside the window: ignored
		},
		AnomalyBins:  [dashboard.AnomalyBinCount]int64{0: 1, 9: 2},
		CoverageFrom: now.Add(-time.Hour),
	}
	got := BuildDashboardActivity(w, now, start, snap)
	if len(got.Buckets) != 15 || got.Buckets[0].Total != 4 || got.Buckets[14].Review != 2 || got.Totals.Total != 6 || got.Totals.Approve != 3 {
		t.Fatalf("buckets %+v totals %+v", got.Buckets, got.Totals)
	}
	for i, b := range got.Buckets {
		if !b.Start.Equal(start.Add(time.Duration(i) * time.Minute)) {
			t.Fatalf("bucket %d starts %s", i, b.Start)
		}
	}
	if len(got.Anomaly.Bins) != 10 || got.Anomaly.Bins[9].From != 90 || got.Anomaly.Bins[9].To != 100 || got.Anomaly.ScoredDecisions != 3 || got.Anomaly.UnscoredDecisions != 3 {
		t.Fatalf("anomaly %+v", got.Anomaly)
	}
	if got.TopRules == nil || got.TopRulesLimit != 10 || got.LatencyRecorded || got.BucketSeconds != 60 || !got.WindowEnd.Equal(start.Add(15*time.Minute)) {
		t.Fatalf("activity %+v", got)
	}
}
