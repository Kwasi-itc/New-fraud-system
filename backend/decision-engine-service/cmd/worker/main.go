package main

import (
	"context"
	"errors"
	"github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/clients/namerecognition"
	platformauth "github.com/Kwasi-itc/New-fraud-system/backend/platform-auth"
	"github.com/Kwasi-itc/New-fraud-system/backend/screening-service/lookup"
	"log/slog"
	"os"
	"os/signal"
	"sync"
	"syscall"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/rivertype"

	"github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/app"
	"github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/clients/datamodel"
	dispatchclient "github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/clients/dispatch"
	"github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/geoip"
	"github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/ports"
	"github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/riverjobs"
	"github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/service"
	storepostgres "github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/store/postgres"
	"github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/tenantdata"
)

type uuidGenerator struct{}

func (uuidGenerator) New() uuid.UUID { return uuid.New() }

type systemClock struct{}

func (systemClock) Now() time.Time { return time.Now().UTC() }

func dbPoolStatsProvider(db *pgxpool.Pool) service.DBPoolStatsProvider {
	if db == nil {
		return nil
	}
	return func() service.DBPoolStats {
		stats := db.Stat()
		return service.DBPoolStats{
			AcquireCount:           stats.AcquireCount(),
			AcquireDurationMicros:  stats.AcquireDuration().Microseconds(),
			EmptyAcquireCount:      stats.EmptyAcquireCount(),
			EmptyAcquireWaitMicros: stats.EmptyAcquireWaitTime().Microseconds(),
			CanceledAcquireCount:   stats.CanceledAcquireCount(),
			MaxConns:               stats.MaxConns(),
			TotalConns:             stats.TotalConns(),
			AcquiredConns:          stats.AcquiredConns(),
			IdleConns:              stats.IdleConns(),
			ConstructingConns:      stats.ConstructingConns(),
		}
	}
}

type workerRunner struct {
	logger           *slog.Logger
	executionService service.ExecutionService
	dispatchService  service.DispatchService
	batchLimit       int
	tasks            map[string]struct{}
	taskOrder        []string
	metrics          *workerMetrics
}

type workerMetrics struct {
	mu    sync.Mutex
	tasks map[string]workerTaskMetrics
}

type workerTaskMetrics struct {
	Runs          int64
	Failures      int64
	LastDuration  time.Duration
	LastSuccessAt time.Time
	LastFailureAt time.Time
	LastError     string
}

func main() {
	cfg, err := app.LoadConfig()
	if err != nil {
		logger := app.NewLogger(os.Stdout, "info")
		logger.Error("failed to load config", "error", err)
		os.Exit(1)
	}
	if err := platformauth.ValidateEnvironment(); err != nil {
		slog.Error("platform auth configuration invalid", "error", err)
		os.Exit(1)
	}

	logger := app.NewLogger(os.Stdout, cfg.LogLevel)
	slog.SetDefault(logger)

	db, err := storepostgres.NewPoolWithConfig(context.Background(), cfg.DatabaseURL, storepostgres.PoolConfig{
		MaxConns: int32(cfg.DatabaseMaxConns), MinConns: int32(cfg.DatabaseMinConns),
	})
	if err != nil {
		logger.Error("failed to connect database", "error", err)
		os.Exit(1)
	}
	defer db.Close()

	var geoIPLookup *geoip.MMDBLookup
	if cfg.GeoIPMMDBPath != "" {
		geoIPLookup, err = geoip.OpenMMDB(cfg.GeoIPMMDBPath, cfg.GeoIPLocale)
		if err != nil {
			logger.Error("failed to open GeoIP database", "error", err)
			os.Exit(1)
		}
		defer func() {
			if err := geoIPLookup.Close(); err != nil {
				logger.Warn("failed to close GeoIP database", "error", err)
			}
		}()
		logger.Info("opened GeoIP database", "database_type", geoIPLookup.DatabaseType(), "locale", cfg.GeoIPLocale)
	}

	var networkOwnerLookup ports.NetworkOwnerLookup
	if cfg.GeoIPASNMMDBPath != "" {
		asnLookup, err := geoip.OpenASNMMDB(cfg.GeoIPASNMMDBPath)
		if err != nil {
			logger.Error("failed to open ASN database", "error", err)
			os.Exit(1)
		}
		defer func() {
			if err := asnLookup.Close(); err != nil {
				logger.Warn("failed to close ASN database", "error", err)
			}
		}()
		networkOwnerLookup = asnLookup
		logger.Info("opened ASN database", "database_type", asnLookup.DatabaseType())
	}

	var txManager ports.TransactionManager = storepostgres.NewTransactionManager(db)
	var scenarioRepo ports.ScenarioRepository = storepostgres.NewScenarioRepository(db)
	var iterationRepo ports.ScenarioIterationRepository = storepostgres.NewScenarioIterationRepository(db)
	var ruleRepo ports.RuleRepository = storepostgres.NewRuleRepository(db)
	var decisionRepo ports.DecisionRepository = storepostgres.NewDecisionRepository(db)
	var ruleExecutionRepo ports.RuleExecutionRepository = storepostgres.NewRuleExecutionRepository(db)
	var workflowRepo ports.WorkflowRepository = storepostgres.NewWorkflowRepository(db)
	var workflowRuleRepo ports.WorkflowRuleRepository = storepostgres.NewWorkflowRuleRepository(db)
	var workflowConditionRepo ports.WorkflowConditionRepository = storepostgres.NewWorkflowConditionRepository(db)
	var workflowActionRepo ports.WorkflowActionRepository = storepostgres.NewWorkflowActionRepository(db)
	var workflowExecutionRepo ports.WorkflowExecutionRepository = storepostgres.NewWorkflowExecutionRepository(db)
	var snoozeRepo ports.RuleSnoozeRepository = storepostgres.NewRuleSnoozeRepository(db)
	var outboxRepo ports.OutboxEventRepository = storepostgres.NewOutboxEventRepository(db)
	var customListRepo ports.CustomListRepository = storepostgres.NewCustomListRepository(db)
	var recordTagRepo ports.RecordTagRepository = storepostgres.NewRecordTagRepository(db)
	var riskRepo ports.RiskSnapshotRepository = storepostgres.NewRiskSnapshotRepository(db)
	var ipFlagRepo ports.IPFlagRepository = storepostgres.NewIPFlagRepository(db)
	var scheduledRepo ports.ScheduledExecutionRepository = storepostgres.NewScheduledExecutionRepository(db)
	var asyncRepo ports.AsyncDecisionExecutionRepository = storepostgres.NewAsyncDecisionExecutionRepository(db)
	var screeningConfigRepo ports.ScreeningConfigRepository = storepostgres.NewScreeningConfigRepository(db)
	var screeningExecutionRepo ports.ScreeningExecutionRepository = storepostgres.NewScreeningExecutionRepository(db)
	var scoringConfigRepo ports.ScoringConfigRepository = storepostgres.NewScoringConfigRepository(db)
	var scoringRequestRepo ports.ScoringRequestRepository = storepostgres.NewScoringRequestRepository(db)

	dataModelReader := datamodel.NewHTTPClient(cfg.DataModelServiceURL, cfg.HTTPClientTimeout)
	tenantDataReader := tenantdata.NewReaderWithOptions(cfg.TenantDataReadMode, db, dataModelReader, cfg.IngestionServiceURL, cfg.HTTPClientTimeout, tenantdata.ReaderOptions{
		StatementTimeout:       cfg.AggregateSQLStatementTimeout,
		EnableRollupAggregates: cfg.EnableRollupAggregates,
		RollupShadowMode:       cfg.RollupShadowMode,
	})
	_ = service.NewValidationService(dataModelReader, scenarioRepo, iterationRepo, ruleRepo)
	workers := river.NewWorkers()
	riskStatePruneService := service.NewRiskStatePruneService(
		storepostgres.NewRiskStatePruneRepository(db),
		systemClock{},
		cfg.RiskStatePruneBatchSize,
		cfg.RiskStatePruneMaxBatches,
		cfg.RiskStateExpiredRetention,
	)
	riskStatePruneWorker := riverjobs.NewRiskStatePruneWorker(riskStatePruneService)
	river.AddWorker(workers, &riskStatePruneWorker)
	testRunRetentionWorker := riverjobs.NewTestRunRetentionWorker(service.TestRunRetentionService{
		Pruner: storepostgres.NewTestRunRetentionRepository(db), Clock: systemClock{}, Retention: cfg.TestRunRetention,
		BatchSize: cfg.TestRunPruneBatchSize, MaxBatches: cfg.TestRunPruneMaxBatches, Logger: logger})
	river.AddWorker(workers, &testRunRetentionWorker)
	trainingExclusionSequenceService := service.NewTrainingExclusionSequenceService(
		storepostgres.NewTrainingExclusionSequencer(db),
		cfg.TrainingExclusionSequenceBatchSize,
		cfg.TrainingExclusionSequenceMaxBatches,
	)
	trainingExclusionSequenceWorker := riverjobs.NewTrainingExclusionSequenceWorker(trainingExclusionSequenceService)
	river.AddWorker(workers, &trainingExclusionSequenceWorker)
	// Backfills: bounded batches per attempt, then snooze (the job resumes
	// from the stored cursor). The attempt timeout stays under the River
	// cut-over's 10m maximum.
	trainingExclusionBackfillWorker := riverjobs.NewTrainingExclusionBackfillWorker(service.TrainingExclusionBackfillService{
		Tx: txManager, StoreFor: func(tx pgx.Tx) service.TrainingExclusionBackfillStore {
			return storepostgres.NewTrainingExclusionBackfillStore(tx)
		},
		IDs: uuidGenerator{}, Clock: systemClock{},
		BatchSize: cfg.TrainingExclusionBackfillBatchSize, MaxBatchesPerRun: cfg.TrainingExclusionBackfillMaxBatchesPerRun,
	}, cfg.TrainingExclusionBackfillPause, 5*time.Minute)
	river.AddWorker(workers, &trainingExclusionBackfillWorker)
	anomalyRegistry := storepostgres.NewAnomalyRegistry(db)
	anomalyPartitionWorker := riverjobs.NewAnomalyFeatureLogPartitionsWorker(service.AnomalyPartitionService{
		Maintainer:          anomalyRegistry,
		Clock:               systemClock{},
		PremakeDays:         cfg.AnomalyFeatureLogPremakeDays,
		RetentionDays:       cfg.AnomalyFeatureLogRetentionDays,
		ShadowRetentionDays: cfg.AnomalyShadowRetentionDays,
	})
	river.AddWorker(workers, &anomalyPartitionWorker)
	// Async and scheduled executions evaluate decisions in this process, so
	// it keeps its own in-memory anomaly registry snapshot (and scores
	// shadow candidates like the API).
	anomalyRuntime := service.NewAnomalyRuntime(anomalyRegistry, anomalyRegistry, service.AnomalyRuntimeConfig{PollInterval: cfg.AnomalyRegistryPollInterval,
		ShadowBuffer: cfg.AnomalyShadowBuffer}, nil)
	if cfg.AnomalyShadowScoringEnabled {
		anomalyRuntime.SetShadowWriter(anomalyRegistry)
	}
	anomalyFailsafe := service.AnomalyRegistryService{Tx: txManager, Store: anomalyRegistry, Queries: anomalyRegistry, Model: dataModelReader,
		Runtime: anomalyRuntime, IDs: uuidGenerator{}, Clock: systemClock{}, Promotion: anomalyRegistry, Partitions: anomalyRegistry,
		FeatureLogRetentionDays: cfg.AnomalyFeatureLogRetentionDays}
	anomalyJobs := service.AnomalyPromotionJobs{Registry: anomalyFailsafe, BackfillBatchSize: cfg.AnomalyBackfillBatchSize}
	anomalyScheduleWorker := riverjobs.NewAnomalyTrainingScheduleWorker(anomalyJobs)
	river.AddWorker(workers, &anomalyScheduleWorker)
	anomalyGateWorker := riverjobs.NewAnomalyCandidateGateWorker(anomalyJobs)
	river.AddWorker(workers, &anomalyGateWorker)
	anomalyBackfillWorker := riverjobs.NewAnomalyFeatureBackfillWorker(anomalyJobs)
	river.AddWorker(workers, &anomalyBackfillWorker)
	periodicJobs := []*river.PeriodicJob{}
	queues := map[string]river.QueueConfig{}
	// Live dashboard decision rollup (README "Live dashboard"): one worker
	// per process; concurrent drains in several processes claim disjoint feed
	// rows (SKIP LOCKED).
	dashboardRollupWorker := riverjobs.NewDashboardRollupWorker(service.DashboardRollup{
		Store: storepostgres.NewDashboardStore(db), Clock: systemClock{},
		Batch: cfg.Dashboard.Batch, MaxBatches: cfg.Dashboard.MaxBatches,
		PruneBatch: cfg.Dashboard.PruneBatch, PruneMaxBatches: cfg.Dashboard.PruneMaxBatches, Logger: logger})
	river.AddWorker(workers, &dashboardRollupWorker)
	periodicJobs = append(periodicJobs, riverjobs.NewDashboardRollupPeriodicJob(cfg.Dashboard.Interval, cfg.Dashboard.QueueName))
	queues[cfg.Dashboard.QueueName] = river.QueueConfig{MaxWorkers: 1}
	// Rule performance rollup (README "Rule performance"): one worker per
	// process, one connection at a time; concurrent runs serialize on each
	// tenant's rollup state row.
	rp := cfg.RulePerformance
	rulePerformanceWorker := riverjobs.NewRulePerformanceRollupWorker(service.RulePerformanceRollupService{
		Store: storepostgres.RulePerformanceStore{DB: db}, Clock: systemClock{}, Lag: rp.Lag, BackfillDays: rp.BackfillDays,
		MaxFoldsPerTenant: rp.MaxFoldsPerTenant, RetentionDays: rp.RetentionDays, PruneBatch: rp.PruneBatch, Logger: logger})
	river.AddWorker(workers, &rulePerformanceWorker)
	periodicJobs = append(periodicJobs, riverjobs.NewRulePerformanceRollupPeriodicJob(rp.Interval, rp.QueueName))
	queues[rp.QueueName] = river.QueueConfig{MaxWorkers: 1}
	if mc := cfg.Monitor; mc.Enabled {
		monitorEngine := service.MonitorEngine{
			Store:     storepostgres.NewMonitorStore(db),
			Evaluator: service.MonitorWindowEvaluator{Source: storepostgres.NewMonitorSourceReader(db)},
			IDs:       uuidGenerator{},
			Clock:     systemClock{},
			Intake:    dispatchclient.NewMonitorCaseIntakeClient(cfg.HTTPClientTimeout, mc.CaseIntakeURL),
			Config: service.MonitorEngineConfig{
				ScheduleBatch: mc.ScheduleBatch, Lease: mc.Lease, MaxWindowsPerRun: mc.MaxWindowsPerRun, MaxCatchUp: mc.MaxCatchUp,
				SourceWaitAlert: mc.SourceWaitAlert, RecheckInterval: mc.RecheckInterval,
				DecisionCountLag: mc.DecisionCountLag, DecisionCountBatch: mc.DecisionCountBatch, DecisionCountMaxBatches: mc.DecisionCountBatches,
				DecisionCountBackfill: mc.DecisionCountBackfill,
				DeliveryBatch:         mc.DeliveryBatch, DeliveryLease: 2 * time.Minute, DeliveryMaxAttempts: mc.DeliveryMaxAttempts,
				EvaluationRetention: mc.EvaluationRetention, ObservationRetention: mc.ObservationRetention,
				DeliveryConfigRetryWindow: mc.DeliveryConfigRetryWindow,
				DeliveryRetention:         mc.DeliveryRetention, DecisionCountRetention: mc.DecisionCountRetention, PruneBatch: 5000,
				LateGrace: mc.LateGrace, RollupChangeMargin: mc.RollupChangeMargin, MaxRevisionsPerRun: mc.MaxRevisionsPerRun, Replay: mc.ReplayConfig(),
			},
			Logger: logger,
		}
		if mc.CaseIntakeURL == "" {
			logger.Warn("MONITOR_CASE_INTAKE_URL is not set: monitor case deliveries fail as configuration failures, raise case_delivery_failed and are retried until MONITOR_DELIVERY_CONFIG_RETRY_WINDOW")
		}
		monitorScheduleWorker := riverjobs.NewMonitorScheduleWorker(func(ctx context.Context, enq riverjobs.MonitorEvaluationEnqueuer) (int, error) {
			return monitorEngine.ScheduleDue(ctx, enq)
		}, mc.EvaluateQueueName)
		river.AddWorker(workers, &monitorScheduleWorker)
		monitorEvaluateWorker := riverjobs.NewMonitorEvaluateWorker(monitorEngine, mc.Lease-time.Minute)
		river.AddWorker(workers, &monitorEvaluateWorker)
		monitorDecisionCountsWorker := riverjobs.NewMonitorDecisionCountsWorker(monitorEngine)
		river.AddWorker(workers, &monitorDecisionCountsWorker)
		monitorDeliveryWorker := riverjobs.NewMonitorCaseDeliveryWorker(monitorEngine)
		river.AddWorker(workers, &monitorDeliveryWorker)
		monitorRetentionWorker := riverjobs.NewMonitorRetentionWorker(monitorEngine)
		river.AddWorker(workers, &monitorRetentionWorker)
		// Replay jobs: an attempt is bounded by the River cut-over's longest
		// worker timeout (10m) and resumes from its last checkpoint.
		monitorReplayWorker := riverjobs.NewMonitorReplayWorker(service.MonitorReplayRunner{Store: monitorEngine.Store,
			Evaluator: monitorEngine.Evaluator, Clock: systemClock{}, Config: mc.ReplayConfig(), Logger: logger}, 10*time.Minute)
		river.AddWorker(workers, &monitorReplayWorker)
		periodicJobs = append(periodicJobs, riverjobs.NewMonitorPeriodicJobs(mc.ScheduleInterval, mc.DecisionCountInterval, mc.DeliveryInterval,
			mc.RetentionInterval, mc.MaintenanceQueueName, mc.DeliveryQueueName)...)
		// Evaluations fan out over MONITOR_QUEUE_WORKERS per process; the
		// scheduler, decision-count aggregation and retention share one
		// maintenance worker; delivery has one worker (it claims rows with
		// SKIP LOCKED, so several processes are safe).
		queues[mc.EvaluateQueueName] = river.QueueConfig{MaxWorkers: mc.EvaluateQueueWorkers}
		queues[mc.MaintenanceQueueName] = river.QueueConfig{MaxWorkers: 1}
		queues[mc.DeliveryQueueName] = river.QueueConfig{MaxWorkers: 1}
		// Replays: MONITOR_REPLAY_QUEUE_WORKERS per process; at most
		// MONITOR_REPLAY_MAX_RUNNING_PER_TENANT run per tenant (claimed under
		// a per-tenant lock; others are snoozed).
		queues[mc.ReplayQueueName] = river.QueueConfig{MaxWorkers: mc.ReplayQueueWorkers}
	}
	limit, err := activeJobLimit(os.Getenv("WORKER_ACTIVE_JOB_LIMIT"), int(db.Config().MaxConns))
	if err != nil {
		logger.Error("invalid worker concurrency", "error", err)
		os.Exit(1)
	}
	logger.Info("decision worker capacity", "active_job_limit", limit, "pool_max", db.Config().MaxConns)
	riverClient, err := riverjobs.NewClient(db, &river.Config{
		Middleware: []rivertype.Middleware{newJobGate(limit)},
		PeriodicJobs: append([]*river.PeriodicJob{
			riverjobs.NewRiskStatePrunePeriodicJob(cfg.RiskStatePruneInterval, cfg.RiskStatePruneQueueName),
			// Shares the one-worker prune queue: test-run retention is the
			// same kind of sequential maintenance.
			riverjobs.NewTestRunRetentionPeriodicJob(cfg.TestRunPruneInterval, cfg.RiskStatePruneQueueName),
			riverjobs.NewTrainingExclusionSequencePeriodicJob(cfg.TrainingExclusionSequenceInterval, cfg.TrainingExclusionSequenceQueueName),
			riverjobs.NewAnomalyFeatureLogPartitionsPeriodicJob(cfg.AnomalyPartitionInterval, cfg.AnomalyPartitionQueueName),
			riverjobs.NewAnomalyTrainingSchedulePeriodicJob(cfg.AnomalyTrainingScheduleInterval, cfg.AnomalyPromotionQueueName),
			riverjobs.NewAnomalyCandidateGatePeriodicJob(cfg.AnomalyGateInterval, cfg.AnomalyPromotionQueueName),
			riverjobs.NewAnomalyFeatureBackfillPeriodicJob(cfg.AnomalyBackfillInterval, cfg.AnomalyBackfillQueueName),
		}, periodicJobs...),
		FetchCooldown:     cfg.RiverFetchCooldown,
		FetchPollInterval: cfg.RiverFetchPollInterval,
		Workers:           workers,
		Queues: mergeQueues(queues, map[string]river.QueueConfig{
			cfg.ScheduledExecutionQueueName: {
				MaxWorkers: cfg.ScheduledExecutionQueueWorkers,
			},
			cfg.AsyncExecutionQueueName: {
				MaxWorkers: cfg.AsyncExecutionQueueWorkers,
			},
			cfg.AsyncExecutionCallbackQueueName: {
				MaxWorkers: cfg.AsyncExecutionCallbackQueueWorkers,
			},
			cfg.WorkflowDispatchQueueName: {
				MaxWorkers: cfg.WorkflowDispatchQueueWorkers,
			},
			cfg.ScreeningDispatchQueueName: {
				MaxWorkers: cfg.ScreeningDispatchQueueWorkers,
			},
			cfg.ScoringDispatchQueueName: {
				MaxWorkers: cfg.ScoringDispatchQueueWorkers,
			},
			cfg.OutboxQueueName: {
				MaxWorkers: cfg.OutboxQueueWorkers,
			},
			// One worker: prune batches are sequential by design.
			cfg.RiskStatePruneQueueName: {
				MaxWorkers: 1,
			},
			// One worker: sequencer runs serialize on an advisory lock anyway.
			cfg.TrainingExclusionSequenceQueueName: {
				MaxWorkers: 1,
			},
			// One worker per process: backfills are bulk maintenance; one
			// batch transaction at a time bounds their share of the
			// connection budget.
			cfg.TrainingExclusionBackfillQueueName: {
				MaxWorkers: 1,
			},
			// One worker: partition DDL runs one statement at a time.
			cfg.AnomalyPartitionQueueName: {
				MaxWorkers: 1,
			},
			// One worker each: the scheduler and the gate walk bounded queues
			// sequentially; the backfill advances one backfill at a time.
			cfg.AnomalyPromotionQueueName: {
				MaxWorkers: 1,
			},
			cfg.AnomalyBackfillQueueName: {
				MaxWorkers: 1,
			},
		}),
	})
	if err != nil {
		logger.Error("failed to initialize river client", "error", err)
		os.Exit(1)
	}
	scheduledEnqueuer := riverjobs.NewRiverScheduledExecutionEnqueuer(riverClient, max(1, cfg.ScheduledExecutionMaxAttempts), cfg.ScheduledExecutionQueueName)
	asyncEnqueuer := riverjobs.NewRiverAsyncDecisionExecutionEnqueuer(riverClient, max(1, cfg.AsyncExecutionMaxAttempts), cfg.AsyncExecutionQueueName)
	asyncCallbackEnqueuer := riverjobs.NewRiverAsyncDecisionExecutionCallbackEnqueuer(riverClient, max(1, cfg.AsyncExecutionCallbackMaxAttempts), cfg.AsyncExecutionCallbackQueueName)
	workflowEnqueuer := riverjobs.NewRiverWorkflowExecutionEnqueuer(riverClient, 1, cfg.WorkflowDispatchQueueName)
	screeningEnqueuer := riverjobs.NewRiverScreeningExecutionEnqueuer(riverClient, 1, cfg.ScreeningDispatchQueueName)
	scoringEnqueuer := riverjobs.NewRiverScoringRequestEnqueuer(riverClient, 1, cfg.ScoringDispatchQueueName)
	outboxEnqueuer := riverjobs.NewRiverOutboxEventEnqueuer(riverClient, 1, cfg.OutboxQueueName)

	decisionService := service.NewDecisionService(
		txManager,
		uuidGenerator{},
		systemClock{},
		dataModelReader,
		scenarioRepo,
		iterationRepo,
		ruleRepo,
		tenantDataReader,
		decisionRepo,
		ruleExecutionRepo,
		workflowRepo,
		workflowRuleRepo,
		workflowConditionRepo,
		workflowActionRepo,
		workflowExecutionRepo,
		snoozeRepo,
		outboxRepo,
		customListRepo,
		recordTagRepo,
		riskRepo,
		ipFlagRepo,
		screeningConfigRepo,
		screeningExecutionRepo,
		scoringConfigRepo,
		scoringRequestRepo,
		workflowEnqueuer,
		screeningEnqueuer,
		scoringEnqueuer,
		outboxEnqueuer,
		cfg.AggregatePushdownMode,
		cfg.AggregatePushdownAggregates,
		cfg.RuleEvaluationConcurrency,
		cfg.ScenarioEvaluationConcurrency,
		cfg.AggregateRemoteConcurrencyLimit,
		dbPoolStatsProvider(db),
	)
	decisionService.NameRecognizer = namerecognition.New(cfg.NameRecognitionURL, cfg.NameRecognitionToken, cfg.HTTPClientTimeout)
	decisionService.SetGeoIPLookup(geoIPLookup)
	decisionService.SetNetworkOwnerLookup(networkOwnerLookup)
	decisionService.SetRiskSignalRepository(storepostgres.NewRiskSignalRepository(db))
	statisticsReader := storepostgres.NewStatisticsReader(db, storepostgres.DefaultStatisticsDefinitionCacheTTL)
	decisionService.SetStatisticsReaders(statisticsReader, statisticsReader)
	decisionService.SetAggregateRemoteMaxWait(cfg.AggregateRemoteMaxWait)
	anomalyFailsafe.SetStatisticsReaders(statisticsReader, statisticsReader)
	anomalyRuntime.SetFailsafe(anomalyFailsafe.RevalidateAfterRevisionChange)
	anomalyRuntime.Start()
	defer anomalyRuntime.Close()
	decisionService.SetAnomalyRuntime(anomalyRuntime, anomalyRegistry)
	decisionService.InlinePolicy = cfg.InternalScreeningPolicy
	if cfg.InternalScreeningPolicy.Enabled {
		decisionService.InlineScreening = lookup.Facade{DB: db, Transport: cfg.ProviderTransport}
	}

	executionService := service.NewExecutionService(
		txManager,
		uuidGenerator{},
		systemClock{},
		scenarioRepo,
		iterationRepo,
		tenantDataReader,
		scheduledRepo,
		asyncRepo,
		outboxRepo,
		decisionService,
		service.ExecutionRetryPolicy{
			ScheduledMaxAttempts: cfg.ScheduledExecutionMaxAttempts,
			ScheduledBaseBackoff: cfg.ScheduledExecutionRetryBackoff,
			AsyncMaxAttempts:     cfg.AsyncExecutionMaxAttempts,
			AsyncBaseBackoff:     cfg.AsyncExecutionRetryBackoff,
		},
		service.AsyncExecutionBehavior{
			DefaultWaitWindow:     cfg.AsyncExecutionDefaultWaitWindow,
			MaxWaitWindow:         cfg.AsyncExecutionMaxWaitWindow,
			CallbackTimeout:       cfg.AsyncExecutionCallbackTimeout,
			CallbackSigningSecret: cfg.AsyncExecutionCallbackSigningSecret,
		},
		scheduledEnqueuer,
		asyncEnqueuer,
		asyncCallbackEnqueuer,
		outboxEnqueuer,
	)
	scheduledWorker := riverjobs.NewScheduledExecutionWorker(executionService)
	asyncWorker := riverjobs.NewAsyncDecisionExecutionWorker(executionService)
	asyncCallbackWorker := riverjobs.NewAsyncDecisionExecutionCallbackWorker(executionService)
	river.AddWorker(workers, &scheduledWorker)
	river.AddWorker(workers, &asyncWorker)
	river.AddWorker(workers, &asyncCallbackWorker)
	dispatchClient := dispatchclient.NewHTTPClient(
		cfg.HTTPClientTimeout,

		cfg.WorkflowActionURL,
		firstNonEmpty(cfg.ScreeningServiceURL, cfg.ScreeningProviderURL),
		cfg.ScoringProviderURL,
		cfg.OutboxPublisherURL,
	)
	dispatchService := service.NewDispatchService(
		workflowExecutionRepo,
		screeningExecutionRepo,
		scoringRequestRepo,
		outboxRepo,
		dispatchClient,
		dispatchClient,
		dispatchClient,
		dispatchClient,
	)
	workflowWorker := riverjobs.NewWorkflowExecutionWorker(dispatchService)
	screeningWorker := riverjobs.NewScreeningExecutionWorker(dispatchService)
	scoringWorker := riverjobs.NewScoringRequestWorker(dispatchService)
	outboxWorker := riverjobs.NewOutboxEventWorker(dispatchService)
	river.AddWorker(workers, &workflowWorker)
	river.AddWorker(workers, &screeningWorker)
	river.AddWorker(workers, &scoringWorker)
	river.AddWorker(workers, &outboxWorker)

	runner := workerRunner{
		logger:           logger,
		executionService: executionService,
		dispatchService:  dispatchService,
		batchLimit:       cfg.WorkerBatchLimit,
		tasks:            toTaskSet(legacyWorkerTasks(cfg.WorkerTasks)),
		taskOrder:        app.SortedWorkerTasks(legacyWorkerTasks(cfg.WorkerTasks), cfg.WorkerTaskPriorities),
		metrics:          newWorkerMetrics(legacyWorkerTasks(cfg.WorkerTasks)),
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	logger.Info("starting decision engine execution workers",
		"scheduled_queue", cfg.ScheduledExecutionQueueName,
		"scheduled_workers", cfg.ScheduledExecutionQueueWorkers,
		"async_queue", cfg.AsyncExecutionQueueName,
		"async_workers", cfg.AsyncExecutionQueueWorkers,
		"async_callback_queue", cfg.AsyncExecutionCallbackQueueName,
		"async_callback_workers", cfg.AsyncExecutionCallbackQueueWorkers,
		"workflow_queue", cfg.WorkflowDispatchQueueName,
		"workflow_workers", cfg.WorkflowDispatchQueueWorkers,
		"screening_queue", cfg.ScreeningDispatchQueueName,
		"screening_workers", cfg.ScreeningDispatchQueueWorkers,
		"scoring_queue", cfg.ScoringDispatchQueueName,
		"scoring_workers", cfg.ScoringDispatchQueueWorkers,
		"outbox_queue", cfg.OutboxQueueName,
		"outbox_workers", cfg.OutboxQueueWorkers,
		"risk_state_prune_queue", cfg.RiskStatePruneQueueName,
		"risk_state_prune_interval", cfg.RiskStatePruneInterval.String(),
		"test_run_retention", cfg.TestRunRetention.String(), "test_run_prune_interval", cfg.TestRunPruneInterval.String(),
		"training_exclusion_sequence_queue", cfg.TrainingExclusionSequenceQueueName,
		"training_exclusion_sequence_interval", cfg.TrainingExclusionSequenceInterval.String(),
	)
	// River jobs inherit the start context. Stop fetching before cancelling active work.
	if err := riverClient.Start(context.WithoutCancel(ctx)); err != nil {
		logger.Error("failed to start river client", "error", err)
		os.Exit(1)
	}
	var runErr error
	if len(runner.taskOrder) == 0 {
		<-ctx.Done()
	} else if cfg.WorkerMode == "poll" {
		logger.Info("legacy worker poll loop starting", "poll_interval", cfg.WorkerPollInterval.String(), "batch_limit", cfg.WorkerBatchLimit, "tasks", runner.taskOrder)
		runErr = runner.runPollLoop(ctx, cfg.WorkerPollInterval)
	} else {
		logger.Info("legacy worker batch run starting", "batch_limit", cfg.WorkerBatchLimit, "tasks", runner.taskOrder)
		runErr = runner.runOnce(ctx)
		if runErr == nil {
			logger.Info("legacy worker batch run completed")
		}
	}

	stopCtx, cancel := context.WithTimeout(context.Background(), 25*time.Second)
	stopErr := riverClient.Stop(stopCtx)
	cancel()
	if stopErr != nil {
		logger.Warn("worker drain expired, cancelling active jobs", "error", stopErr)
		forceCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		stopErr = riverClient.StopAndCancel(forceCtx)
		cancel()
		if stopErr != nil {
			logger.Error("worker failed to stop", "error", stopErr)
		}
	}
	if runErr != nil && !errors.Is(runErr, context.Canceled) {
		logger.Error("legacy worker run failed", "error", runErr)
		os.Exit(1)
	}
	if stopErr != nil {
		os.Exit(1)
	}
}

func (w workerRunner) runPollLoop(ctx context.Context, interval time.Duration) error {
	if err := w.runOnce(ctx); err != nil {
		return err
	}

	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			w.logger.Info("worker poll loop stopping")
			return nil
		case <-ticker.C:
			if err := w.runOnce(ctx); err != nil {
				return err
			}
		}
	}
}

func (w workerRunner) runOnce(ctx context.Context) error {
	cycleStartedAt := time.Now()
	w.logger.Info("worker cycle started", "batch_limit", w.batchLimit)

	for _, task := range w.taskOrder {
		if !w.enabled(task) {
			continue
		}
		if err := w.runNamedTask(ctx, task); err != nil {
			return err
		}
	}

	w.logger.Info("worker cycle completed", "duration_ms", time.Since(cycleStartedAt).Milliseconds(), "task_metrics", w.metrics.snapshot())
	return nil
}

func (w workerRunner) enabled(task string) bool {
	_, ok := w.tasks[task]
	return ok
}

func toTaskSet(tasks []string) map[string]struct{} {
	out := make(map[string]struct{}, len(tasks))
	for _, task := range tasks {
		out[task] = struct{}{}
	}
	return out
}

func (w workerRunner) runNamedTask(ctx context.Context, task string) error {
	switch task {
	case "workflow_dispatch":
		return w.runTask(task, func() error {
			return w.dispatchService.ProcessPendingWorkflowExecutions(ctx, w.batchLimit)
		})
	case "screening_dispatch":
		return w.runTask(task, func() error {
			return w.dispatchService.ProcessPendingScreeningExecutions(ctx, w.batchLimit)
		})
	case "scoring_dispatch":
		return w.runTask(task, func() error {
			return w.dispatchService.ProcessPendingScoringRequests(ctx, w.batchLimit)
		})
	case "outbox":
		return w.runTask(task, func() error {
			return w.dispatchService.ProcessPendingOutboxEvents(ctx, w.batchLimit)
		})
	default:
		return nil
	}
}

func (w workerRunner) runTask(name string, fn func() error) error {
	startedAt := time.Now()
	err := fn()
	duration := time.Since(startedAt)
	w.metrics.record(name, duration, err)
	if err != nil {
		w.logger.Error("worker task failed", "task", name, "duration_ms", duration.Milliseconds(), "error", err)
		return err
	}
	w.logger.Info("worker task completed", "task", name, "duration_ms", duration.Milliseconds())
	return nil
}

func newWorkerMetrics(tasks []string) *workerMetrics {
	metrics := &workerMetrics{tasks: make(map[string]workerTaskMetrics, len(tasks))}
	for _, task := range tasks {
		metrics.tasks[task] = workerTaskMetrics{}
	}
	return metrics
}

func (m *workerMetrics) record(task string, duration time.Duration, err error) {
	if m == nil {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	current := m.tasks[task]
	current.Runs++
	current.LastDuration = duration
	if err != nil {
		current.Failures++
		current.LastFailureAt = time.Now().UTC()
		current.LastError = err.Error()
	} else {
		current.LastSuccessAt = time.Now().UTC()
		current.LastError = ""
	}
	m.tasks[task] = current
}

func (m *workerMetrics) snapshot() map[string]map[string]any {
	if m == nil {
		return nil
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make(map[string]map[string]any, len(m.tasks))
	for task, metrics := range m.tasks {
		out[task] = map[string]any{
			"runs":             metrics.Runs,
			"failures":         metrics.Failures,
			"last_duration_ms": metrics.LastDuration.Milliseconds(),
			"last_success_at":  metrics.LastSuccessAt,
			"last_failure_at":  metrics.LastFailureAt,
			"last_error":       metrics.LastError,
		}
	}
	return out
}

func firstNonEmpty(values ...string) string {
	for _, value := range values {
		if value != "" {
			return value
		}
	}
	return ""
}

func legacyWorkerTasks(tasks []string) []string {
	return nil
}

func max(a, b int) int {
	if a > b {
		return a
	}
	return b
}

// mergeQueues adds the optional queues to the fixed ones.
func mergeQueues(optional, fixed map[string]river.QueueConfig) map[string]river.QueueConfig {
	for name, q := range optional {
		fixed[name] = q
	}
	return fixed
}
