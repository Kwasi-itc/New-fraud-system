package postgres

import (
	"context"
	"errors"
	"log/slog"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// NewReportingPool never blocks API startup on an unavailable optional reader.
func NewReportingPool(ctx context.Context, url string, limit int32) (*pgxpool.Pool, error) {
	cfg, err := pgxpool.ParseConfig(url)
	if err != nil || limit < 1 {
		return nil, errors.New("invalid reporting database configuration")
	}
	cfg.MinConns, cfg.MaxConns = 0, limit
	cfg.ConnConfig.ConnectTimeout = time.Second
	cfg.ConnConfig.RuntimeParams["application_name"] = "decision-engine-reports"
	cfg.ConnConfig.RuntimeParams["default_transaction_read_only"] = "on"
	return pgxpool.NewWithConfig(ctx, cfg)
}

type ReportReplica struct {
	Writer *pgxpool.Pool
	Reader *pgxpool.Pool
	Logger *slog.Logger
}

var ErrReplicaBehind = errors.New("reporting replica has not reached the writer position")

// Read checks the WAL fence before taking the report snapshot. Reading the
// fence inside REPEATABLE READ could leave a snapshot older than the fence.
func (r ReportReplica) Read(parent context.Context, read func(context.Context, RulePerformanceStore) error) (err error) {
	ctx, cancel := context.WithTimeout(parent, 2*time.Second)
	defer cancel()
	stage := "writer_position"
	defer func() {
		if r.Logger != nil && parent.Err() == nil {
			if err != nil {
				r.Logger.Warn("report replica attempt failed", "stage", stage, "behind", errors.Is(err, ErrReplicaBehind))
			} else {
				r.Logger.Debug("report served by replica")
			}
		}
	}()

	var database, origin, position string
	err = r.Writer.QueryRow(ctx, `SELECT current_database(), origin::text, pg_current_wal_insert_lsn()::text
		FROM core.reporting_origin WHERE singleton`).Scan(&database, &origin, &position)
	if err != nil {
		return err
	}
	stage = "connect"
	conn, err := r.Reader.Acquire(ctx)
	if err != nil {
		return err
	}
	defer conn.Release()
	stage = "replay"
	var ready bool
	for attempt := 0; ; attempt++ {
		err = conn.QueryRow(ctx, `SELECT pg_is_in_recovery() AND current_database() = $1
			AND origin::text = $2 AND COALESCE(pg_last_wal_replay_lsn() >= $3::text::pg_lsn, false)
			FROM core.reporting_origin WHERE singleton`, database, origin, position).Scan(&ready)
		if err != nil {
			return err
		}
		if ready {
			break
		}
		if attempt == 2 {
			return ErrReplicaBehind
		}
		select {
		case <-time.After(10 * time.Millisecond):
		case <-ctx.Done():
			return ctx.Err()
		}
	}

	stage = "snapshot"
	tx, err := conn.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	if err = read(ctx, RulePerformanceStore{snapshot: tx}); err != nil {
		return err
	}
	stage = "commit"
	return tx.Commit(ctx)
}
