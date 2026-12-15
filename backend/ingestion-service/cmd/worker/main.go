package main

import (
	"context"
	platformauth "github.com/Kwasi-itc/New-fraud-system/backend/platform-auth"
	"log/slog"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/google/uuid"
	"github.com/riverqueue/river"

	"github.com/Kwasi-itc/New-fraud-system/backend/ingestion-service/internal/app"
	"github.com/Kwasi-itc/New-fraud-system/backend/ingestion-service/internal/clients/datamodel"
	"github.com/Kwasi-itc/New-fraud-system/backend/ingestion-service/internal/ports"
	"github.com/Kwasi-itc/New-fraud-system/backend/ingestion-service/internal/riverjobs"
	"github.com/Kwasi-itc/New-fraud-system/backend/ingestion-service/internal/service"
	storepostgres "github.com/Kwasi-itc/New-fraud-system/backend/ingestion-service/internal/store/postgres"
)

func main() {
	logger := slog.New(slog.NewJSONHandler(os.Stdout, nil))

	cfg, err := app.LoadConfig()
	if err != nil {
		logger.Error("failed to load config", "error", err)
		os.Exit(1)
	}
	if err := platformauth.ValidateEnvironment(); err != nil {
		logger.Error("platform auth configuration invalid", "error", err)
		os.Exit(1)
	}

	workerDatabaseURL := strings.TrimSpace(cfg.WorkerDatabaseURL)
	if workerDatabaseURL == "" {
		workerDatabaseURL = cfg.DatabaseURL
	}
	db, err := storepostgres.NewPool(context.Background(), workerDatabaseURL, storepostgres.PoolConfig{
		MaxConns: int32(cfg.WorkerDatabaseMaxConns),
		MinConns: int32(cfg.WorkerDatabaseMinConns),
	})
	if err != nil {
		logger.Error("failed to connect to database", "error", err)
		os.Exit(1)
	}
	defer db.Close()
	if cfg.DataModelReadMode == "sql" {
		ctx, cancel := context.WithTimeout(context.Background(), cfg.HTTPClientTimeout)
		err := storepostgres.NewIngestionContractStore(db).Validate(ctx)
		cancel()
		if err != nil {
			logger.Error("incompatible data model read contract", "error", err)
			os.Exit(1)
		}
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	var dataModelReader ports.DataModelReader = datamodel.NewHTTPClientWithCacheLimits(cfg.DataModelServiceURL, cfg.HTTPClientTimeout, cfg.DataModelCacheMaxEntries, cfg.DataModelCacheMaxBytes)
	if cfg.DataModelReadMode == "sql" {
		dataModelReader = datamodel.NewContractReader(storepostgres.NewIngestionContractStore(db), dataModelReader, cfg.DataModelCacheMaxEntries, cfg.DataModelCacheMaxBytes)
	}
	ingestService := service.NewIngestService(
		dataModelReader,
		storepostgres.NewTransactionManager(db),
		nil,
		uuidGenerator{},
		systemClock{},
	)
	uploadLogService := service.NewUploadLogService(
		storepostgres.NewUploadLogRepository(db),
		ingestService,
		storepostgres.NewTransactionManager(db),
		uuidGenerator{},
		systemClock{},
		cfg.WorkerMaxAttempts,
		riverjobs.NoopUploadLogEnqueuer{},
	)
	deferredIngestService := service.NewDeferredIngestService(
		storepostgres.NewDeferredIngestRepository(db),
		ingestService,
		storepostgres.NewTransactionManager(db),
		uuidGenerator{},
		systemClock{},
		cfg.WorkerMaxAttempts,
		riverjobs.NoopDeferredIngestEnqueuer{},
	)

	workers := river.NewWorkers()
	uploadLogWorker := riverjobs.NewUploadLogWorker(uploadLogService)
	river.AddWorker(workers, &uploadLogWorker)
	deferredIngestWorker := riverjobs.NewDeferredIngestWorker(deferredIngestService)
	river.AddWorker(workers, &deferredIngestWorker)

	queues := map[string]river.QueueConfig{
		cfg.UploadLogQueueName: {
			MaxWorkers: cfg.UploadLogQueueWorkers,
		},
		cfg.DeferredIngestQueueName: {
			MaxWorkers: cfg.DeferredIngestQueueWorkers,
		},
	}
	var periodicJobs []*river.PeriodicJob
	if cfg.EnableRollupAggregates {
		// Rollup, profile and seen-value maintenance (STATISTICAL_INTELLIGENCE_PLAN.md
		// §3.3 item 2). Delta and seen-value capture on the write path is driven by
		// definitions alone; these jobs apply, backfill, reconcile, prune and refresh.
		rollupCache := storepostgres.NewRollupDefinitionCache(db, storepostgres.DefaultRollupDefinitionCacheTTL)
		seenCache := storepostgres.NewSeenValueDefinitionCache(db, storepostgres.DefaultRollupDefinitionCacheTTL)
		river.AddWorker(workers, &riverjobs.RollupApplyWorker{Pool: db})
		river.AddWorker(workers, &riverjobs.RollupApplyPassWorker{Pool: db})
		river.AddWorker(workers, &riverjobs.RollupBackfillPassWorker{
			Pool:             db,
			Cache:            rollupCache,
			ModelReader:      dataModelReader,
			CacheBarrierWait: 2 * storepostgres.DefaultRollupDefinitionCacheTTL,
		})
		river.AddWorker(workers, &riverjobs.RollupReconcileWorker{
			Pool:        db,
			Cache:       rollupCache,
			SeenCache:   seenCache,
			ModelReader: dataModelReader,
			SampleLimit: cfg.RollupReconcileSampleLimit,
		})
		river.AddWorker(workers, &riverjobs.RollupRetentionWorker{Pool: db})
		river.AddWorker(workers, &riverjobs.ProfileRefreshWorker{Pool: db, BatchSize: cfg.ProfileRefreshBatchSize})
		river.AddWorker(workers, &riverjobs.ProfileUrgentRefreshWorker{Pool: db, BatchSize: cfg.ProfileRefreshBatchSize})
		river.AddWorker(workers, &riverjobs.TrainingExclusionConsumeWorker{
			Consumer: storepostgres.NewTrainingExclusionConsumer(db, dataModelReader, storepostgres.TrainingExclusionConsumerConfig{
				FeedBatchSize:       cfg.TrainingExclusionFeedBatchSize,
				ExpansionBatchSize:  cfg.TrainingExclusionExpansionBatch,
				ChunkScanRows:       cfg.TrainingExclusionChunkScanRows,
				MaxExpansionBatches: cfg.TrainingExclusionMaxBatches,
			}),
			UrgentRefreshQueue: cfg.RollupApplyQueueName,
		})
		river.AddWorker(workers, &riverjobs.SeenValueMarkerBackfillWorker{
			Pool:        db,
			ModelReader: dataModelReader,
			Options:     storepostgres.SeenValueMarkerBackfillOptions{BatchSize: cfg.SeenMarkerBackfillBatchSize},
		})
		queues[cfg.RollupQueueName] = river.QueueConfig{MaxWorkers: cfg.RollupQueueWorkers}
		queues[cfg.RollupApplyQueueName] = river.QueueConfig{MaxWorkers: cfg.RollupApplyQueueWorkers}
		periodicJobs = riverjobs.RollupPeriodicJobs(riverjobs.RollupQueues{
			Maintenance: cfg.RollupQueueName,
			Apply:       cfg.RollupApplyQueueName,
		}, riverjobs.StatisticalJobSchedule{
			ApplyInterval:        cfg.RollupApplyInterval,
			BackfillScanInterval: cfg.RollupBackfillScanInterval,
			ReconcileInterval:    cfg.RollupReconcileInterval,
			RetentionInterval:    cfg.RollupRetentionInterval,
			ProfileRefresh:       cfg.ProfileRefreshInterval,
			UrgentProfileRefresh: cfg.ProfileUrgentRefreshInterval,
			TrainingExclusions:   cfg.TrainingExclusionInterval,
			MarkerBackfill:       cfg.SeenMarkerBackfillInterval,
		})
		// A backfill holds two connections (advisory-lock session and one
		// chunk transaction) and every other rollup or apply worker at most
		// one; the minimum keeps the earlier margin of three. See README
		// "Connection budget".
		if recommended := 3 + cfg.RollupQueueWorkers + cfg.RollupApplyQueueWorkers; cfg.WorkerDatabaseMaxConns > 0 && cfg.WorkerDatabaseMaxConns < recommended {
			logger.Warn("WORKER_DATABASE_MAX_CONNS is below the rollup pipeline's recommended minimum",
				"worker_db_max_conns", cfg.WorkerDatabaseMaxConns,
				"recommended_min", recommended)
		}
	}

	riverClient, err := riverjobs.NewClient(db, &river.Config{
		Workers:      workers,
		Queues:       queues,
		PeriodicJobs: periodicJobs,
	})
	if err != nil {
		logger.Error("failed to initialize river client", "error", err)
		os.Exit(1)
	}

	logger.Info("starting ingestion worker",
		"database_url_source", workerDatabaseURLSource(cfg),
		"upload_log_queue", cfg.UploadLogQueueName,
		"upload_log_workers", cfg.UploadLogQueueWorkers,
		"deferred_ingest_queue", cfg.DeferredIngestQueueName,
		"deferred_ingest_workers", cfg.DeferredIngestQueueWorkers,
		"db_max_conns", cfg.WorkerDatabaseMaxConns,
		"db_min_conns", cfg.WorkerDatabaseMinConns,
		"max_attempts", cfg.WorkerMaxAttempts,
		"river_schema", riverjobs.Schema,
		"rollup_pipeline_enabled", cfg.EnableRollupAggregates,
		"rollup_queue", cfg.RollupQueueName,
		"rollup_workers", cfg.RollupQueueWorkers,
		"rollup_apply_queue", cfg.RollupApplyQueueName,
		"rollup_apply_workers", cfg.RollupApplyQueueWorkers,
		"river_rescue_stuck_jobs_after", riverjobs.RescueStuckJobsAfter.String(),
		"profile_refresh_interval", cfg.ProfileRefreshInterval.String(),
		"training_exclusion_interval", cfg.TrainingExclusionInterval.String(),
	)
	// River jobs inherit this context. Stop fetching before cancelling active work.
	if err := riverClient.Start(context.WithoutCancel(ctx)); err != nil {
		logger.Error("failed to start river client", "error", err)
		os.Exit(1)
	}
	<-ctx.Done()
	stopCtx, cancel := context.WithTimeout(context.Background(), 25*time.Second)
	err = riverClient.Stop(stopCtx)
	cancel()
	if err != nil {
		logger.Warn("worker drain expired, cancelling active jobs", "error", err)
		forceCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		err := riverClient.StopAndCancel(forceCtx)
		cancel()
		if err != nil {
			logger.Error("worker failed to stop", "error", err)
			os.Exit(1)
		}
	}
}

type uuidGenerator struct{}

func (uuidGenerator) New() uuid.UUID {
	return uuid.New()
}

type systemClock struct{}

func (systemClock) Now() time.Time {
	return time.Now().UTC()
}

func workerDatabaseURLSource(cfg app.Config) string {
	if strings.TrimSpace(cfg.WorkerDatabaseURL) != "" {
		return "WORKER_DATABASE_URL"
	}
	return "DATABASE_URL"
}
