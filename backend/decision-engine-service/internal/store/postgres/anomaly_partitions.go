package postgres

import (
	"context"
	"fmt"
	"regexp"
	"slices"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/ports"
)

// anomalyPartitionedTable is one daily-partitioned anomaly table: the
// feature log (000039) and the shadow scores (000040) share the maintenance
// code; partitions are named <parent>_pYYYYMMDD for [day, day+1) UTC.
type anomalyPartitionedTable struct {
	parent  string
	pattern *regexp.Regexp
}

var (
	anomalyFeatureLogTable  = anomalyPartitionedTable{parent: "anomaly_feature_log", pattern: regexp.MustCompile(`^anomaly_feature_log_p[0-9]{8}$`)}
	anomalyShadowScoreTable = anomalyPartitionedTable{parent: "anomaly_shadow_scores", pattern: regexp.MustCompile(`^anomaly_shadow_scores_p[0-9]{8}$`)}
)

func (t anomalyPartitionedTable) partitionName(day time.Time) string {
	return t.parent + "_p" + day.UTC().Format("20060102")
}

type anomalyPartition struct {
	name          string
	day           time.Time
	detachPending bool
}

func (r AnomalyRegistry) listPartitions(ctx context.Context, table anomalyPartitionedTable) ([]anomalyPartition, error) {
	rows, err := r.db.Query(ctx, `
		SELECT c.relname, i.inhdetachpending
		FROM pg_catalog.pg_inherits i
		JOIN pg_catalog.pg_class c ON c.oid = i.inhrelid
		WHERE i.inhparent = ('core.' || $1)::regclass
		ORDER BY c.relname`, table.parent)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []anomalyPartition
	for rows.Next() {
		var p anomalyPartition
		if err := rows.Scan(&p.name, &p.detachPending); err != nil {
			return nil, err
		}
		if !table.pattern.MatchString(p.name) {
			continue
		}
		day, err := time.Parse("20060102", p.name[len(table.parent)+2:])
		if err != nil {
			continue
		}
		p.day = day
		out = append(out, p)
	}
	return out, rows.Err()
}

// EnsureFeatureLogPartitions keeps daily feature-log partitions from
// yesterday through aheadDays ahead and removes partitions whose whole day is
// older than retentionDays.
//
// Lock behaviour: a new partition is created as a standalone table with the
// partition's CHECK constraint and indexes, then attached with ATTACH
// PARTITION, which takes SHARE UPDATE EXCLUSIVE on the parent (decision
// inserts keep running) and skips the validation scan because the CHECK
// constraint proves the bound. Expired partitions are detached with DETACH
// PARTITION ... CONCURRENTLY (no ACCESS EXCLUSIVE on the parent; it cannot
// run in a transaction block, so it runs on its own connection) and then
// dropped. An interrupted concurrent detach is completed with FINALIZE.
// Every statement runs with a short lock_timeout so maintenance gives way to
// traffic and retries on the next run.
func (r AnomalyRegistry) EnsureFeatureLogPartitions(ctx context.Context, today time.Time, aheadDays, retentionDays int) (ports.AnomalyPartitionReport, error) {
	report, err := r.ensurePartitions(ctx, anomalyFeatureLogTable, today, aheadDays, retentionDays)
	if err != nil {
		return report, err
	}
	report.Horizon, err = r.FeatureLogHorizon(ctx)
	return report, err
}

// EnsureShadowScorePartitions does the same for core.anomaly_shadow_scores.
func (r AnomalyRegistry) EnsureShadowScorePartitions(ctx context.Context, today time.Time, aheadDays, retentionDays int) (ports.AnomalyPartitionReport, error) {
	report, err := r.ensurePartitions(ctx, anomalyShadowScoreTable, today, aheadDays, retentionDays)
	if err != nil {
		return report, err
	}
	report.Horizon, err = r.ShadowScoreHorizon(ctx)
	return report, err
}

// EnsureFeatureLogPartitionRange creates the missing feature-log partitions
// for every day in [from, to) (the approximate backfill writes into past
// days the maintenance job never created). It never drops a partition.
func (r AnomalyRegistry) EnsureFeatureLogPartitionRange(ctx context.Context, from, to time.Time) ([]string, error) {
	existing, err := r.listPartitions(ctx, anomalyFeatureLogTable)
	if err != nil {
		return nil, err
	}
	have := make(map[string]bool, len(existing))
	for _, p := range existing {
		have[p.name] = true
	}
	var created []string
	day := time.Date(from.UTC().Year(), from.UTC().Month(), from.UTC().Day(), 0, 0, 0, 0, time.UTC)
	for ; day.Before(to); day = day.AddDate(0, 0, 1) {
		name := anomalyFeatureLogTable.partitionName(day)
		if have[name] {
			continue
		}
		if err := r.createPartition(ctx, anomalyFeatureLogTable, name, day); err != nil {
			return created, fmt.Errorf("create %s: %w", name, err)
		}
		created = append(created, name)
	}
	return created, nil
}

func (r AnomalyRegistry) ensurePartitions(ctx context.Context, table anomalyPartitionedTable, today time.Time, aheadDays, retentionDays int) (ports.AnomalyPartitionReport, error) {
	var report ports.AnomalyPartitionReport
	if aheadDays < 1 || retentionDays < 1 {
		return report, fmt.Errorf("aheadDays and retentionDays must be positive")
	}
	today = time.Date(today.UTC().Year(), today.UTC().Month(), today.UTC().Day(), 0, 0, 0, 0, time.UTC)
	existing, err := r.listPartitions(ctx, table)
	if err != nil {
		return report, err
	}
	have := make(map[string]anomalyPartition, len(existing))
	for _, p := range existing {
		have[p.name] = p
	}
	for d := today.AddDate(0, 0, -1); !d.After(today.AddDate(0, 0, aheadDays)); d = d.AddDate(0, 0, 1) {
		name := table.partitionName(d)
		if _, ok := have[name]; ok {
			continue
		}
		if err := r.createPartition(ctx, table, name, d); err != nil {
			return report, fmt.Errorf("create %s: %w", name, err)
		}
		report.Created = append(report.Created, name)
	}
	cutoff := today.AddDate(0, 0, -retentionDays)
	for _, p := range existing {
		if !p.day.Before(cutoff) {
			continue
		}
		if err := r.dropPartition(ctx, table, p); err != nil {
			return report, fmt.Errorf("drop %s: %w", p.name, err)
		}
		report.Dropped = append(report.Dropped, p.name)
	}
	slices.Sort(report.Created)
	return report, nil
}

func (r AnomalyRegistry) createPartition(ctx context.Context, table anomalyPartitionedTable, name string, day time.Time) error {
	from := day
	to := day.AddDate(0, 0, 1)
	ident := pgx.Identifier{"core", name}.Sanitize()
	return pgx.BeginFunc(ctx, r.db, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `SET LOCAL lock_timeout = '2s'`); err != nil {
			return err
		}
		// LIKE ... INCLUDING ALL copies columns, defaults, constraints and the
		// primary-key index, so the attach needs no index build.
		stmts := []string{
			fmt.Sprintf(`CREATE TABLE %s (LIKE %s INCLUDING ALL)`, ident, pgx.Identifier{"core", table.parent}.Sanitize()),
			fmt.Sprintf(`ALTER TABLE %s ADD CONSTRAINT %s CHECK (evaluated_at >= '%s' AND evaluated_at < '%s')`, ident,
				pgx.Identifier{name + "_bound"}.Sanitize(), from.Format(time.RFC3339), to.Format(time.RFC3339)),
			fmt.Sprintf(`ALTER TABLE %s ATTACH PARTITION %s FOR VALUES FROM ('%s') TO ('%s')`, pgx.Identifier{"core", table.parent}.Sanitize(), ident,
				from.Format(time.RFC3339), to.Format(time.RFC3339)),
		}
		for _, stmt := range stmts {
			if _, err := tx.Exec(ctx, stmt); err != nil {
				return err
			}
		}
		return nil
	})
}

func (r AnomalyRegistry) dropPartition(ctx context.Context, table anomalyPartitionedTable, p anomalyPartition) error {
	ident := pgx.Identifier{"core", p.name}.Sanitize()
	conn, err := r.db.Acquire(ctx)
	if err != nil {
		return err
	}
	defer conn.Release()
	if _, err := conn.Exec(ctx, `SET lock_timeout = '2s'`); err != nil {
		return err
	}
	defer func() { _, _ = conn.Exec(context.Background(), `RESET lock_timeout`) }()
	mode := "CONCURRENTLY"
	if p.detachPending {
		mode = "FINALIZE"
	}
	if _, err := conn.Exec(ctx, fmt.Sprintf(`ALTER TABLE %s DETACH PARTITION %s %s`, pgx.Identifier{"core", table.parent}.Sanitize(), ident, mode)); err != nil {
		return err
	}
	_, err = conn.Exec(ctx, fmt.Sprintf(`DROP TABLE %s`, ident))
	return err
}
