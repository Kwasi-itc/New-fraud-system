package riverjobs

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/rivertype"

	"github.com/Kwasi-itc/New-fraud-system/backend/ingestion-service/internal/domain/ingestion"
	"github.com/Kwasi-itc/New-fraud-system/backend/ingestion-service/internal/ports"
	storepostgres "github.com/Kwasi-itc/New-fraud-system/backend/ingestion-service/internal/store/postgres"
)

const (
	RollupApplyJobKind        = "rollup_apply_deltas"
	RollupApplyPassJobKind    = "rollup_apply_pass"
	RollupBackfillPassJobKind = "rollup_backfill_pass"
	RollupReconcileJobKind    = "rollup_reconcile"
	RollupRetentionJobKind    = "rollup_prune_retention"
	ProfileRefreshJobKind     = "profile_refresh"
	// ProfileUrgentRefreshJobKind applies urgent deltas (training exclusion
	// retractions and re-adds) and recomputes only the profiles they touch.
	ProfileUrgentRefreshJobKind = "profile_refresh_urgent"
	// TrainingExclusionConsumeJobKind applies decision-engine training
	// exclusions to profile rollups (Phase 2D).
	TrainingExclusionConsumeJobKind = "training_exclusion_consume"
	// SeenValueMarkerBackfillJobKind creates record markers for records whose
	// seen-value pair was set before markers existed (migration 000008).
	SeenValueMarkerBackfillJobKind = "seen_value_marker_backfill"

	// RollupQueueName is the default queue of the long-running maintenance
	// jobs (backfill, reconcile, retention, hourly profile refresh, training
	// exclusion consumer, marker backfill).
	RollupQueueName = "rollups"
	// RollupApplyQueueName is the default queue of the short, latency
	// sensitive jobs (apply pass, per-definition apply, urgent profile
	// refresh), so a long maintenance job never delays delta application.
	RollupApplyQueueName = "rollup_apply"

	// rollupBackfillPassBudget: a backfill pass starts no new chunk after
	// this; the next periodic pass resumes from the last committed chunk.
	rollupBackfillPassBudget = 5 * time.Minute

	// Low River priority (1 is highest, 4 lowest) for background catch-up
	// work that must yield to everything else on its queue.
	lowPriority = 4
)

type RollupApplyArgs struct {
	TenantID     string `json:"tenant_id"`
	DefinitionID string `json:"definition_id"`
}

func (RollupApplyArgs) Kind() string { return RollupApplyJobKind }

// RollupApplyWorker drains pending deltas of one ready definition.
type RollupApplyWorker struct {
	river.WorkerDefaults[RollupApplyArgs]
	Pool *pgxpool.Pool
}

func (w *RollupApplyWorker) Work(ctx context.Context, job *river.Job[RollupApplyArgs]) error {
	if w.Pool == nil {
		return errors.New("rollup apply worker has no database pool")
	}
	stats, err := storepostgres.RunRollupApplyPass(ctx, w.Pool, storepostgres.RollupApplyPassOptions{
		Definitions: []storepostgres.RollupDefinitionKey{{TenantID: job.Args.TenantID, DefinitionID: job.Args.DefinitionID}},
	})
	storepostgres.RecordRollupApplyPass(stats)
	return err
}

func (w *RollupApplyWorker) Timeout(*river.Job[RollupApplyArgs]) time.Duration {
	return workerTimeout(RollupApplyJobKind)
}

// RunReadyRollupApplierPass applies pending deltas of every 'ready' rollup
// definition (storepostgres.RunRollupApplyPass, bounded by its budget).
// Concurrent passes are safe and partition the work by definition.
func RunReadyRollupApplierPass(ctx context.Context, pool *pgxpool.Pool) (storepostgres.RollupApplyPassStats, error) {
	stats, err := storepostgres.RunRollupApplyPass(ctx, pool, storepostgres.RollupApplyPassOptions{})
	storepostgres.RecordRollupApplyPass(stats)
	return stats, err
}

type RollupApplyPassArgs struct{}

func (RollupApplyPassArgs) Kind() string { return RollupApplyPassJobKind }

type RollupApplyPassWorker struct {
	river.WorkerDefaults[RollupApplyPassArgs]
	Pool *pgxpool.Pool
}

func (w *RollupApplyPassWorker) Work(ctx context.Context, _ *river.Job[RollupApplyPassArgs]) error {
	if w.Pool == nil {
		return errors.New("rollup apply pass worker has no database pool")
	}
	stats, err := RunReadyRollupApplierPass(ctx, w.Pool)
	if stats.Deltas > 0 || stats.Remaining || err != nil {
		level := slog.LevelInfo
		if err != nil || stats.Remaining {
			level = slog.LevelWarn
		}
		slog.Default().Log(ctx, level, "rollup apply pass finished",
			"definitions", stats.Definitions, "batches", stats.Batches, "deltas", stats.Deltas,
			"busy", stats.Busy, "remaining", stats.Remaining, "duration_ms", stats.Duration.Milliseconds(), "error", err)
	}
	return err
}

func (w *RollupApplyPassWorker) Timeout(*river.Job[RollupApplyPassArgs]) time.Duration {
	return workerTimeout(RollupApplyPassJobKind)
}

type RollupBackfillPassArgs struct{}

func (RollupBackfillPassArgs) Kind() string { return RollupBackfillPassJobKind }

// RollupBackfillPassWorker runs the resumable, chunked backfill
// (storepostgres.ContinueRollupBackfill) for definitions in 'capturing' (new
// or re-activated) or 'backfilling' (a run in progress). One backfill per definition runs at a
// time, enforced by a session advisory lock held on a dedicated connection.
// The published model is fetched before any lock is taken.
type RollupBackfillPassWorker struct {
	river.WorkerDefaults[RollupBackfillPassArgs]
	Pool        *pgxpool.Pool
	Cache       *storepostgres.RollupDefinitionCache
	ModelReader ports.DataModelReader
	// CacheBarrierWait must exceed the definition-cache TTL of every
	// ingestion replica (server and worker).
	CacheBarrierWait time.Duration
	// ChunkRows is the number of records per backfill chunk transaction;
	// zero uses storepostgres.DefaultRollupBackfillChunkRows.
	ChunkRows int
}

func (w *RollupBackfillPassWorker) Timeout(*river.Job[RollupBackfillPassArgs]) time.Duration {
	return workerTimeout(RollupBackfillPassJobKind)
}

// Work advances the backfill of definitions one at a time: each definition's
// run resumes from its last committed chunk (or starts, for a 'capturing'
// definition) and reads chunks until the pass has spent
// rollupBackfillPassBudget; the next periodic pass continues where this one
// stopped. A pass is therefore bounded by the budget plus one chunk
// transaction (bounded by its statement timeout), well below the worker
// Timeout.
//
// Double execution is harmless: a second pass skips a definition whose
// advisory lock is held; if two executors of one run ever overlap (the
// lock's connection was lost), they serialise on the definition row and the
// later one stops (storepostgres.ErrRollupBackfillBusy); and a newer run
// fences off an older one (storepostgres.ErrRollupBackfillSuperseded).
func (w *RollupBackfillPassWorker) Work(ctx context.Context, _ *river.Job[RollupBackfillPassArgs]) error {
	defs, err := storepostgres.NewRollupRepository(w.Pool).ListDefinitionsNeedingBackfill(ctx)
	if err != nil {
		return err
	}
	started := time.Now()
	var errs []error
	for i, def := range defs {
		remaining := rollupBackfillPassBudget - time.Since(started)
		if remaining <= 0 {
			slog.Default().Info("rollup backfill pass budget spent; remaining definitions continue in the next pass",
				"remaining", len(defs)-i)
			break
		}
		err := w.backfillOne(ctx, def, remaining)
		switch {
		case errors.Is(err, storepostgres.ErrRollupBackfillSuperseded):
			slog.Default().Info("rollup backfill superseded", "tenant_id", def.TenantID, "definition_id", def.ID)
			continue
		case errors.Is(err, storepostgres.ErrRollupBackfillBusy):
			slog.Default().Info("rollup backfill advanced by another executor", "tenant_id", def.TenantID, "definition_id", def.ID)
			continue
		case errors.Is(err, storepostgres.ErrRollupBackfillRestarted):
			slog.Default().Warn("rollup backfill restarted: pending deltas without a source record (an ingestion replica older than migration 000014 is writing)",
				"tenant_id", def.TenantID, "definition_id", def.ID)
			continue
		}
		if err != nil {
			errs = append(errs, fmt.Errorf("backfill %s/%s: %w", def.TenantID, def.ID, err))
		}
	}
	return errors.Join(errs...)
}

func (w *RollupBackfillPassWorker) backfillOne(ctx context.Context, def ingestion.RollupDefinition, budget time.Duration) error {
	tenantID, err := uuid.Parse(def.TenantID)
	if err != nil {
		return err
	}
	model, err := w.ModelReader.GetPublishedDataModel(ctx, tenantID)
	if err != nil {
		return err
	}
	if err := storepostgres.RevalidateRollupDefinitionsAgainstModel(ctx, w.Pool, w.Cache, model); err != nil {
		return err
	}
	current, err := storepostgres.NewRollupRepository(w.Pool).GetDefinition(ctx, def.TenantID, def.ID)
	if err != nil {
		return err
	}
	if current.Status == ingestion.RollupStatusDisabled || current.Status == ingestion.RollupStatusReady {
		return nil
	}

	conn, err := w.Pool.Acquire(ctx)
	if err != nil {
		return err
	}
	defer conn.Release()
	lockKey := "rollup_backfill:" + def.TenantID + ":" + def.ID
	var locked bool
	if err := conn.QueryRow(ctx, `SELECT pg_try_advisory_lock(hashtext($1))`, lockKey).Scan(&locked); err != nil {
		return err
	}
	if !locked {
		return nil // another worker is backfilling this definition
	}
	defer func() {
		if _, err := conn.Exec(context.Background(), `SELECT pg_advisory_unlock(hashtext($1))`, lockKey); err != nil {
			// Never return a connection that may still hold the lock.
			_ = conn.Conn().Close(context.Background())
		}
	}()

	started := time.Now()
	res, err := storepostgres.ContinueRollupBackfill(ctx, w.Pool, w.Cache, model, def.TenantID, def.ID, storepostgres.RollupBackfillOptions{
		ChunkRows:        w.ChunkRows,
		MaxDuration:      budget,
		CacheBarrierWait: w.CacheBarrierWait,
	})
	slog.Default().Info("rollup backfill advanced",
		"tenant_id", def.TenantID, "definition_id", def.ID, "purpose", def.Purpose,
		"started_run", res.Started, "done", res.Done, "chunks", res.Chunks, "rows_read", res.RowsRead,
		"duration_ms", time.Since(started).Milliseconds(), "error", err)
	return err
}

type RollupReconcileArgs struct{}

func (RollupReconcileArgs) Kind() string { return RollupReconcileJobKind }

// RollupReconcileWorker applies schema-change invalidation (rollup, profile
// and seen-value definitions) per tenant, then samples every ready rollup
// definition against raw rows; a mismatch disables the definition.
type RollupReconcileWorker struct {
	river.WorkerDefaults[RollupReconcileArgs]
	Pool        *pgxpool.Pool
	Cache       *storepostgres.RollupDefinitionCache
	SeenCache   *storepostgres.SeenValueDefinitionCache
	ModelReader ports.DataModelReader
	SampleLimit int
}

func (w *RollupReconcileWorker) Timeout(*river.Job[RollupReconcileArgs]) time.Duration {
	return workerTimeout(RollupReconcileJobKind)
}

func (w *RollupReconcileWorker) Work(ctx context.Context, _ *river.Job[RollupReconcileArgs]) error {
	tenants, err := storepostgres.ListTenantsWithStatisticalDefinitions(ctx, w.Pool)
	if err != nil {
		return err
	}
	var errs []error
	for _, tenant := range tenants {
		if err := w.reconcileTenant(ctx, tenant); err != nil {
			errs = append(errs, fmt.Errorf("reconcile tenant %s: %w", tenant, err))
		}
	}
	return errors.Join(errs...)
}

func (w *RollupReconcileWorker) reconcileTenant(ctx context.Context, tenant uuid.UUID) error {
	model, err := w.ModelReader.GetPublishedDataModel(ctx, tenant)
	if err != nil {
		return err
	}
	if err := storepostgres.RevalidateRollupDefinitionsAgainstModel(ctx, w.Pool, w.Cache, model); err != nil {
		return err
	}
	if err := storepostgres.RevalidateSeenValueDefinitionsAgainstModel(ctx, w.Pool, w.SeenCache, model); err != nil {
		return err
	}
	defs, err := storepostgres.NewRollupRepository(w.Pool).ListDefinitionsByTenant(ctx, tenant.String())
	if err != nil {
		return err
	}
	for _, def := range defs {
		if def.Status != ingestion.RollupStatusReady {
			continue
		}
		mismatches, err := storepostgres.ReconcileRollupSample(ctx, w.Pool, w.Cache, model, def, w.SampleLimit)
		if err != nil {
			return err
		}
		if mismatches > 0 {
			slog.Default().Error("rollup reconcile mismatch; definition disabled",
				"tenant_id", def.TenantID, "definition_id", def.ID, "mismatches", mismatches)
		}
	}
	return nil
}

type RollupRetentionArgs struct{}

func (RollupRetentionArgs) Kind() string { return RollupRetentionJobKind }

// RollupRetentionWorker prunes expired rollup buckets, histograms and
// seen values in bounded batches.
type RollupRetentionWorker struct {
	river.WorkerDefaults[RollupRetentionArgs]
	Pool *pgxpool.Pool
}

func (w *RollupRetentionWorker) Timeout(*river.Job[RollupRetentionArgs]) time.Duration {
	return workerTimeout(RollupRetentionJobKind)
}

func (w *RollupRetentionWorker) Work(ctx context.Context, _ *river.Job[RollupRetentionArgs]) error {
	if w.Pool == nil {
		return errors.New("rollup retention worker has no database pool")
	}
	now := time.Now().UTC()
	if _, err := storepostgres.PruneExpiredRollupBuckets(ctx, w.Pool, now); err != nil {
		return err
	}
	if _, err := storepostgres.PruneExpiredRollupHistograms(ctx, w.Pool, now); err != nil {
		return err
	}
	_, err := storepostgres.PruneSeenValues(ctx, w.Pool, now, storepostgres.DefaultSeenValuePruneBatchSize)
	return err
}

type ProfileRefreshArgs struct{}

func (ProfileRefreshArgs) Kind() string { return ProfileRefreshJobKind }

// ProfileRefreshWorker recomputes dirty entity profiles and runs the daily
// full sweep (storepostgres.RefreshProfiles).
type ProfileRefreshWorker struct {
	river.WorkerDefaults[ProfileRefreshArgs]
	Pool      *pgxpool.Pool
	BatchSize int
}

func (w *ProfileRefreshWorker) Timeout(*river.Job[ProfileRefreshArgs]) time.Duration {
	return workerTimeout(ProfileRefreshJobKind)
}

func (w *ProfileRefreshWorker) Work(ctx context.Context, _ *river.Job[ProfileRefreshArgs]) error {
	stats, err := storepostgres.RefreshProfiles(ctx, w.Pool, time.Now().UTC(), w.BatchSize)
	slog.Default().Info("profile refresh finished",
		"definitions", stats.Definitions, "recomputed", stats.Recomputed, "deleted", stats.Deleted,
		"failed", stats.Failed, "full_sweeps", stats.FullSweepsDone, "error", err)
	if err == nil {
		storepostgres.RecordProfileRefreshCompleted(time.Now().UTC())
	}
	return err
}

type TrainingExclusionConsumeArgs struct{}

func (TrainingExclusionConsumeArgs) Kind() string { return TrainingExclusionConsumeJobKind }

// TrainingExclusionConsumeWorker reads core.training_exclusions_v1 by cursor
// and retracts or re-adds the covered records' contributions to every active
// profile-purpose rollup (storepostgres.TrainingExclusionConsumer). A run that
// stops on a lock timeout succeeds and logs deferred=true; the next run
// resumes from the stored cursor and state.
//
// When a run retracts or re-adds records it enqueues the urgent profile
// refresh on UrgentRefreshQueue at once, so the affected profiles are
// recomputed within seconds (the periodic urgent refresh is the backstop).
type TrainingExclusionConsumeWorker struct {
	river.WorkerDefaults[TrainingExclusionConsumeArgs]
	Consumer *storepostgres.TrainingExclusionConsumer
	// UrgentRefreshQueue is the queue of ProfileUrgentRefreshArgs; empty
	// disables the immediate enqueue.
	UrgentRefreshQueue string
}

func (w *TrainingExclusionConsumeWorker) Timeout(*river.Job[TrainingExclusionConsumeArgs]) time.Duration {
	return workerTimeout(TrainingExclusionConsumeJobKind)
}

func (w *TrainingExclusionConsumeWorker) Work(ctx context.Context, _ *river.Job[TrainingExclusionConsumeArgs]) error {
	if w.Consumer == nil {
		return errors.New("training exclusion consume worker has no consumer")
	}
	started := time.Now()
	stats, err := w.Consumer.RunOnce(ctx)
	level := slog.LevelInfo
	if err != nil || stats.Deferred || stats.Invalid > 0 {
		level = slog.LevelWarn
	}
	slog.Default().Log(ctx, level, "training exclusion consume finished",
		"feed_rows", stats.FeedRows, "applied", stats.Applied, "reversed", stats.Reversed, "no_ops", stats.NoOps,
		"invalid", stats.Invalid, "records_retracted", stats.RecordsRetracted, "records_readded", stats.RecordsReadded,
		"expansion_batches", stats.ExpansionBatches, "deferred", stats.Deferred, "cursor", stats.Cursor,
		"duration_ms", time.Since(started).Milliseconds(), "error", err)
	if (stats.RecordsRetracted > 0 || stats.RecordsReadded > 0) && w.UrgentRefreshQueue != "" {
		if client, cerr := river.ClientFromContextSafely[pgx.Tx](ctx); cerr == nil {
			if _, ierr := client.Insert(ctx, ProfileUrgentRefreshArgs{}, &river.InsertOpts{
				Queue: w.UrgentRefreshQueue, MaxAttempts: 3,
				UniqueOpts: river.UniqueOpts{ByPeriod: time.Second},
			}); ierr != nil {
				// The periodic urgent refresh picks the work up.
				slog.Default().Warn("enqueue urgent profile refresh failed", "error", ierr)
			}
		}
	}
	return err
}

type ProfileUrgentRefreshArgs struct{}

func (ProfileUrgentRefreshArgs) Kind() string { return ProfileUrgentRefreshJobKind }

// ProfileUrgentRefreshWorker applies urgent deltas and recomputes the
// profiles of the entities they touch (storepostgres.RefreshUrgentProfiles).
type ProfileUrgentRefreshWorker struct {
	river.WorkerDefaults[ProfileUrgentRefreshArgs]
	Pool      *pgxpool.Pool
	BatchSize int
}

func (w *ProfileUrgentRefreshWorker) Timeout(*river.Job[ProfileUrgentRefreshArgs]) time.Duration {
	return workerTimeout(ProfileUrgentRefreshJobKind)
}

func (w *ProfileUrgentRefreshWorker) Work(ctx context.Context, _ *river.Job[ProfileUrgentRefreshArgs]) error {
	if w.Pool == nil {
		return errors.New("urgent profile refresh worker has no database pool")
	}
	stats, err := storepostgres.RefreshUrgentProfiles(ctx, w.Pool, time.Now().UTC(), w.BatchSize, storepostgres.DefaultProfileUrgentRefreshBudget)
	storepostgres.RecordRollupApplyPass(stats.Applied)
	if stats.Applied.Deltas > 0 || stats.Recomputed > 0 || stats.Deleted > 0 || stats.Failed > 0 || err != nil {
		slog.Default().Info("urgent profile refresh finished",
			"applied_deltas", stats.Applied.Deltas, "definitions", stats.Definitions, "recomputed", stats.Recomputed,
			"deleted", stats.Deleted, "failed", stats.Failed, "remaining", stats.Remaining, "error", err)
	}
	return err
}

type SeenValueMarkerBackfillArgs struct{}

func (SeenValueMarkerBackfillArgs) Kind() string { return SeenValueMarkerBackfillJobKind }

// SeenValueMarkerBackfillWorker creates approximate record markers for
// records of active seen-value sets that predate migration 000008
// (storepostgres.RunSeenValueMarkerBackfill). Each run is bounded by
// MaxDuration and resumes from the cursor stored on the set.
type SeenValueMarkerBackfillWorker struct {
	river.WorkerDefaults[SeenValueMarkerBackfillArgs]
	Pool        *pgxpool.Pool
	ModelReader ports.DataModelReader
	Options     storepostgres.SeenValueMarkerBackfillOptions
}

func (w *SeenValueMarkerBackfillWorker) Timeout(*river.Job[SeenValueMarkerBackfillArgs]) time.Duration {
	return workerTimeout(SeenValueMarkerBackfillJobKind)
}

func (w *SeenValueMarkerBackfillWorker) Work(ctx context.Context, _ *river.Job[SeenValueMarkerBackfillArgs]) error {
	if w.Pool == nil || w.ModelReader == nil {
		return errors.New("seen-value marker backfill worker is not configured")
	}
	stats, err := storepostgres.RunSeenValueMarkerBackfill(ctx, w.Pool, w.ModelReader, w.Options)
	if stats.Batches > 0 || err != nil {
		slog.Default().Info("seen-value marker backfill run finished",
			"sets", stats.Sets, "batches", stats.Batches, "scanned", stats.Scanned, "created", stats.Created,
			"completed_sets", stats.Completed, "deferred", stats.Deferred, "error", err)
	}
	return err
}

// StatisticalJobSchedule holds the periodic intervals (all settings).
type StatisticalJobSchedule struct {
	ApplyInterval        time.Duration
	BackfillScanInterval time.Duration
	ReconcileInterval    time.Duration
	RetentionInterval    time.Duration
	ProfileRefresh       time.Duration
	// UrgentProfileRefresh is the backstop interval of the urgent profile
	// refresh; zero leaves it unscheduled (the consumer still enqueues it).
	UrgentProfileRefresh time.Duration
	// TrainingExclusions is the consumer interval; zero leaves the consumer
	// unscheduled.
	TrainingExclusions time.Duration
	// MarkerBackfill is the seen-value marker backfill interval; zero leaves
	// it unscheduled.
	MarkerBackfill time.Duration
}

// RollupQueues names the two queues of the statistical pipeline.
type RollupQueues struct {
	// Maintenance runs the long jobs (RollupQueueName by default).
	Maintenance string
	// Apply runs the short latency-sensitive jobs (RollupApplyQueueName).
	Apply string
}

// The consumer drains a single durable feed cursor. If it falls behind, one
// scheduled or running pass is sufficient across all Ingestion replicas.
// Once it finishes, the next tick resumes from the cursor, including changes
// that arrived during that pass. A completed job must not suppress new work.
func periodicUnique(args river.JobArgs, interval time.Duration) river.UniqueOpts {
	if args.Kind() == TrainingExclusionConsumeJobKind {
		return river.UniqueOpts{ByState: []rivertype.JobState{
			rivertype.JobStateAvailable, rivertype.JobStatePending, rivertype.JobStateRunning,
			rivertype.JobStateRetryable, rivertype.JobStateScheduled,
		}}
	}
	if interval < time.Second {
		interval = time.Second
	}
	return river.UniqueOpts{ByPeriod: interval}
}

// RollupPeriodicJobs drives the rollup, profile and seen-value pipelines.
func RollupPeriodicJobs(queues RollupQueues, s StatisticalJobSchedule) []*river.PeriodicJob {
	periodic := func(queue string, interval time.Duration, args river.JobArgs, priority int) *river.PeriodicJob {
		return river.NewPeriodicJob(
			river.PeriodicInterval(interval),
			func() (river.JobArgs, *river.InsertOpts) {
				return args, &river.InsertOpts{
					Queue:       queue,
					MaxAttempts: 3,
					Priority:    priority,
					UniqueOpts:  periodicUnique(args, interval),
				}
			},
			&river.PeriodicJobOpts{RunOnStart: true, ID: args.Kind()},
		)
	}
	jobs := []*river.PeriodicJob{
		periodic(queues.Apply, s.ApplyInterval, RollupApplyPassArgs{}, 1),
		periodic(queues.Maintenance, s.BackfillScanInterval, RollupBackfillPassArgs{}, 1),
		periodic(queues.Maintenance, s.ReconcileInterval, RollupReconcileArgs{}, 1),
		periodic(queues.Maintenance, s.RetentionInterval, RollupRetentionArgs{}, 1),
		periodic(queues.Maintenance, s.ProfileRefresh, ProfileRefreshArgs{}, 1),
	}
	if s.UrgentProfileRefresh > 0 {
		jobs = append(jobs, periodic(queues.Apply, s.UrgentProfileRefresh, ProfileUrgentRefreshArgs{}, 1))
	}
	if s.TrainingExclusions > 0 {
		jobs = append(jobs, periodic(queues.Maintenance, s.TrainingExclusions, TrainingExclusionConsumeArgs{}, 1))
	}
	if s.MarkerBackfill > 0 {
		jobs = append(jobs, periodic(queues.Maintenance, s.MarkerBackfill, SeenValueMarkerBackfillArgs{}, lowPriority))
	}
	return jobs
}
