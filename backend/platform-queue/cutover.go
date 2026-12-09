// Package queue holds the River schema set-up and legacy cut-over shared by
// every service that owns a dedicated River schema in the shared application
// database (ingestion, data-model, decision-engine, screening).
//
// The package deliberately does not import River: services pin different River
// versions, so each service applies River's own migrations through
// Spec.Migrate and creates its River clients itself. This package owns only
// the version-independent part: serializing migrate runs, creating the schema,
// and moving a service's not-yet-finalised jobs out of the legacy default
// (search_path) River tables in short, bounded batches.
package queue

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// MigrateResult reports what MigrateSchema changed.
type MigrateResult struct {
	// LegacySchema is the schema of the legacy unqualified river_job table
	// (resolved through search_path, normally "public"); empty when none exists.
	LegacySchema string
	// Moved counts legacy jobs now owned by the service schema.
	Moved int64
	// DroppedDuplicates counts legacy jobs removed because an equivalent unique
	// job (same unique_key, conflicting state) already exists in the service
	// schema; River would have skipped such an insert as a duplicate.
	DroppedDuplicates int64
	// RemainingRunning counts owned legacy jobs left in "running" because a
	// legacy worker may still be executing them. Re-run the migration once all
	// legacy processes of the service have stopped (or the jobs become stale).
	RemainingRunning int64
	// RunningStaleAfter is the age after which a legacy running job is treated
	// as abandoned and moved.
	RunningStaleAfter time.Duration
	// RemainingQueued counts owned legacy jobs in other non-final states that
	// were row-locked by a legacy worker during the sweep. Re-run to move them.
	RemainingQueued int64
}

// Spec describes one service's River schema.
type Spec struct {
	// Schema is the service-owned River schema, e.g. "decision_queue".
	Schema string
	// LockKey names the session advisory lock that serializes concurrent
	// migrate runs of this service only.
	LockKey string
	// Kinds are the job kinds the service owns; only these are moved.
	Kinds []string
	// RunningStaleAfter is how long after attempted_at a legacy running job is
	// considered abandoned (longest worker timeout plus River's one-hour rescue
	// margin). Such jobs are moved still "running" so the service schema's own
	// rescuer retries or discards them under the service's retry policy.
	RunningStaleAfter time.Duration
	// Migrate applies River's migrations to Schema with the service's River
	// version. It runs after Schema exists and while the lock is held.
	Migrate func(context.Context) error
}

func (s Spec) validate() error {
	if s.Schema == "" || s.LockKey == "" || len(s.Kinds) == 0 || s.RunningStaleAfter <= 0 || s.Migrate == nil {
		return errors.New("incomplete River schema specification")
	}
	return nil
}

// cutoverBatchSize bounds each move transaction.
const cutoverBatchSize = 1000

// MigrateSchema creates spec.Schema, applies River's migrations to it and moves
// the service's not-yet-finalised jobs out of the legacy default-schema River
// tables. It is idempotent and safe to run concurrently: re-run it after every
// legacy process of the service has stopped to sweep jobs that were still
// running or were inserted by legacy replicas during a rolling deploy. It never
// drops or migrates the legacy tables, which other consumers may still use.
func MigrateSchema(ctx context.Context, db *pgxpool.Pool, spec Spec) (result MigrateResult, err error) {
	if err := spec.validate(); err != nil {
		return result, err
	}
	conn, err := db.Acquire(ctx)
	if err != nil {
		return result, err
	}
	defer conn.Release()
	// Serialize concurrent migrate runs of this service only; other services'
	// migrations and all job traffic are unaffected.
	if _, err = conn.Exec(ctx, `SELECT pg_advisory_lock(hashtextextended($1, 0))`, spec.LockKey); err != nil {
		return result, fmt.Errorf("acquire River migration lock: %w", err)
	}
	defer func() {
		cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		if _, unlockErr := conn.Exec(cleanup, `SELECT pg_advisory_unlock(hashtextextended($1, 0))`, spec.LockKey); unlockErr != nil {
			// Never return a connection holding a session lock to the pool.
			_ = conn.Conn().Close(cleanup)
			if err == nil {
				err = fmt.Errorf("release River migration lock: %w", unlockErr)
			}
		}
	}()
	target := pgx.Identifier{spec.Schema}.Sanitize()
	if _, err = conn.Exec(ctx, `CREATE SCHEMA IF NOT EXISTS `+target); err != nil {
		return result, fmt.Errorf("create River schema %s: %w", spec.Schema, err)
	}
	if err = spec.Migrate(ctx); err != nil {
		return result, fmt.Errorf("apply River migrations to %s: %w", spec.Schema, err)
	}

	// Legacy clients used no schema, so River resolved river_job through the
	// connection's search_path. Resolve it the same way.
	var legacy *string
	if err = conn.QueryRow(ctx, `SELECT n.nspname FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace WHERE c.oid = to_regclass('river_job')`).Scan(&legacy); err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return result, fmt.Errorf("resolve legacy River schema: %w", err)
	}
	if legacy == nil || *legacy == spec.Schema {
		return result, nil
	}
	result.LegacySchema = *legacy
	result.RunningStaleAfter = spec.RunningStaleAfter
	source := pgx.Identifier{*legacy}.Sanitize()
	staleSeconds := spec.RunningStaleAfter.Seconds()

	// Each batch is one short transaction: SKIP LOCKED never waits on legacy
	// workers fetching or finishing jobs, and lock_timeout bounds any wait on a
	// concurrent unique insert into the service schema. Ids are reassigned by
	// the target sequence; no business table stores River job ids.
	move := `WITH picked AS (
		SELECT id FROM ` + source + `.river_job
		WHERE kind = ANY($1::text[])
		  AND (state IN ('available', 'scheduled', 'retryable', 'pending')
		       OR (state = 'running' AND attempted_at < now() - make_interval(secs => $2)))
		ORDER BY id
		LIMIT $3
		FOR UPDATE SKIP LOCKED
	), moved AS (
		DELETE FROM ` + source + `.river_job j USING picked WHERE j.id = picked.id
		RETURNING j.args, j.attempt, j.attempted_at, j.attempted_by, j.created_at, j.errors, j.finalized_at,
			j.kind, j.max_attempts, j.metadata, j.priority, j.queue, j.state, j.scheduled_at, j.tags,
			j.unique_key, j.unique_states
	), inserted AS (
		INSERT INTO ` + target + `.river_job (args, attempt, attempted_at, attempted_by, created_at, errors, finalized_at,
			kind, max_attempts, metadata, priority, queue, state, scheduled_at, tags, unique_key, unique_states)
		SELECT args, attempt, attempted_at, attempted_by, created_at, errors, finalized_at,
			kind, max_attempts, metadata, priority, queue, state::text::` + target + `.river_job_state, scheduled_at, tags,
			unique_key, unique_states
		FROM moved
		ON CONFLICT DO NOTHING
		RETURNING 1
	)
	SELECT (SELECT count(*) FROM moved), (SELECT count(*) FROM inserted)`
	for {
		var deleted, inserted int64
		err = pgx.BeginFunc(ctx, db, func(tx pgx.Tx) error {
			if _, err := tx.Exec(ctx, `SET LOCAL lock_timeout = '5s'`); err != nil {
				return err
			}
			return tx.QueryRow(ctx, move, spec.Kinds, staleSeconds, cutoverBatchSize).Scan(&deleted, &inserted)
		})
		if err != nil {
			return result, fmt.Errorf("move legacy River jobs from %s to %s: %w", *legacy, spec.Schema, err)
		}
		result.Moved += inserted
		result.DroppedDuplicates += deleted - inserted
		if deleted < cutoverBatchSize {
			break
		}
	}
	err = conn.QueryRow(ctx, `SELECT count(*) FILTER (WHERE state = 'running'), count(*) FILTER (WHERE state <> 'running')
		FROM `+source+`.river_job
		WHERE kind = ANY($1::text[]) AND state IN ('available', 'scheduled', 'retryable', 'pending', 'running')`,
		spec.Kinds).Scan(&result.RemainingRunning, &result.RemainingQueued)
	if err != nil {
		return result, fmt.Errorf("count remaining legacy River jobs: %w", err)
	}
	return result, nil
}
