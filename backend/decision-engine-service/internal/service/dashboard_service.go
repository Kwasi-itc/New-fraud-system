package service

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/domain/dashboard"
	"github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/ports"
	auth "github.com/Kwasi-itc/New-fraud-system/backend/platform-auth"
)

// DashboardReader reads the per-minute decision rollup (storepostgres.DashboardStore).
type DashboardReader interface {
	DecisionActivity(ctx context.Context, tenantID string, start, end time.Time, bucket time.Duration, topRules int) (dashboard.Snapshot, error)
}

// ErrDashboardInvalidWindow is returned for a window other than 15m, 1h or 24h.
var ErrDashboardInvalidWindow = errors.New("invalid dashboard window")

// DashboardService serves the live dashboard's decision activity (README
// "Live dashboard"). Monitor signal counts come from the monitor API's
// signal summary and open cases from case-manager; neither is read here.
type DashboardService struct {
	Reader DashboardReader
	Clock  ports.Clock
}

// DecisionActivity returns the tenant's decision activity for one window.
// It needs a human principal of the tenant holding decisions:read (the route
// enforces the same policy).
func (s DashboardService) DecisionActivity(ctx context.Context, tenantID, windowName string) (dashboard.Activity, error) {
	p, ok := auth.FromContext(ctx)
	if !ok || !p.IsHuman() || p.TenantID.String() != tenantID || !p.Can(CapabilityDecisionsRead) {
		return dashboard.Activity{}, auth.Forbidden()
	}
	window, err := dashboard.ParseWindow(windowName)
	if err != nil {
		return dashboard.Activity{}, fmt.Errorf("%w: %v", ErrDashboardInvalidWindow, err)
	}
	now := s.Clock.Now().UTC()
	start, end := window.Range(now)
	snap, err := s.Reader.DecisionActivity(ctx, tenantID, start, end, window.Bucket, dashboard.TopRulesLimit)
	if err != nil {
		return dashboard.Activity{}, err
	}
	return BuildDashboardActivity(window, now, start, snap), nil
}

// BuildDashboardActivity shapes a snapshot into the fixed buckets and bins of
// the window. Counts outside the window's buckets are ignored.
func BuildDashboardActivity(window dashboard.Window, now, start time.Time, snap dashboard.Snapshot) dashboard.Activity {
	out := dashboard.Activity{
		Window:         window.Name,
		BucketSeconds:  int(window.Bucket / time.Second),
		WindowStart:    start,
		WindowEnd:      start.Add(time.Duration(window.Buckets) * window.Bucket),
		AsOf:           now,
		Buckets:        make([]dashboard.Bucket, window.Buckets),
		TopRules:       snap.TopRules,
		TopRulesLimit:  dashboard.TopRulesLimit,
		LastDecisionAt: snap.LastDecisionAt,
		CoverageFrom:   snap.CoverageFrom.UTC(),
		DrainedThrough: snap.DrainedThrough,
	}
	if out.TopRules == nil {
		out.TopRules = []dashboard.RuleHits{}
	}
	for i := range out.Buckets {
		at := start.Add(time.Duration(i) * window.Bucket)
		out.Buckets[i].Start = at
		for outcome, n := range snap.Buckets[at] {
			out.Buckets[i].Add(outcome, n)
			out.Totals.Add(outcome, n)
		}
	}
	out.Anomaly.Bins = make([]dashboard.AnomalyBin, dashboard.AnomalyBinCount)
	for i := range out.Anomaly.Bins {
		out.Anomaly.Bins[i] = dashboard.AnomalyBin{From: i * dashboard.AnomalyBinWidth, To: (i + 1) * dashboard.AnomalyBinWidth, Decisions: snap.AnomalyBins[i]}
		out.Anomaly.ScoredDecisions += snap.AnomalyBins[i]
	}
	if unscored := out.Totals.Total - out.Anomaly.ScoredDecisions; unscored > 0 {
		out.Anomaly.UnscoredDecisions = unscored
	}
	return out
}

// DashboardRollupStore drains the decision feed and prunes old minutes
// (storepostgres.DashboardStore).
type DashboardRollupStore interface {
	DrainDecisionFeed(ctx context.Context, batch int) (int, error)
	PruneMinutes(ctx context.Context, cutoff time.Time, batch int) (int64, bool, error)
}

// DashboardRollup is the worker's dashboard_rollup job: it drains the
// decision feed in at most MaxBatches short transactions of Batch decisions,
// then prunes minutes older than dashboard.Retention in at most PruneMaxBatches
// bounded statements per table.
type DashboardRollup struct {
	Store           DashboardRollupStore
	Clock           ports.Clock
	Batch           int
	MaxBatches      int
	PruneBatch      int
	PruneMaxBatches int
	Logger          *slog.Logger
}

// Run performs one bounded rollup pass and returns the decisions folded.
func (r DashboardRollup) Run(ctx context.Context) (int, error) {
	folded := 0
	for i := 0; i < r.MaxBatches; i++ {
		n, err := r.Store.DrainDecisionFeed(ctx, r.Batch)
		if err != nil {
			return folded, fmt.Errorf("drain dashboard decision feed: %w", err)
		}
		folded += n
		if n < r.Batch {
			break
		}
	}
	cutoff := r.Clock.Now().UTC().Add(-dashboard.Retention)
	var pruned int64
	for i := 0; i < r.PruneMaxBatches; i++ {
		n, more, err := r.Store.PruneMinutes(ctx, cutoff, r.PruneBatch)
		if err != nil {
			return folded, fmt.Errorf("prune dashboard minutes: %w", err)
		}
		pruned += n
		if !more {
			break
		}
	}
	if r.Logger != nil && (folded > 0 || pruned > 0) {
		r.Logger.Debug("dashboard rollup", "decisions_folded", folded, "minutes_pruned", pruned)
	}
	return folded, nil
}
