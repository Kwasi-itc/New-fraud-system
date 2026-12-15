package main

import (
	"context"
	"errors"
	platformauth "github.com/Kwasi-itc/New-fraud-system/backend/platform-auth"
	"log/slog"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/google/uuid"
	"github.com/riverqueue/river"

	"github.com/Kwasi-itc/New-fraud-system/backend/screening-service/internal/app"
	blobclient "github.com/Kwasi-itc/New-fraud-system/backend/screening-service/internal/clients/blob"
	caseclient "github.com/Kwasi-itc/New-fraud-system/backend/screening-service/internal/clients/case"
	decisionclient "github.com/Kwasi-itc/New-fraud-system/backend/screening-service/internal/clients/decisionengine"
	inboxclient "github.com/Kwasi-itc/New-fraud-system/backend/screening-service/internal/clients/inbox"
	ingestionclient "github.com/Kwasi-itc/New-fraud-system/backend/screening-service/internal/clients/ingestion"
	"github.com/Kwasi-itc/New-fraud-system/backend/screening-service/internal/clients/provider"
	"github.com/Kwasi-itc/New-fraud-system/backend/screening-service/internal/ports"
	"github.com/Kwasi-itc/New-fraud-system/backend/screening-service/internal/providerregistry"
	"github.com/Kwasi-itc/New-fraud-system/backend/screening-service/internal/riverjobs"
	"github.com/Kwasi-itc/New-fraud-system/backend/screening-service/internal/service"
	"github.com/Kwasi-itc/New-fraud-system/backend/screening-service/internal/sourcemonitor"
	storepostgres "github.com/Kwasi-itc/New-fraud-system/backend/screening-service/internal/store/postgres"
)

type uuidGenerator struct{}

func (uuidGenerator) New() uuid.UUID { return uuid.New() }

type systemClock struct{}

func (systemClock) Now() time.Time { return time.Now().UTC() }

type workerRunner struct {
	datasetRecovery *service.DatasetUpdateWorkerService
	monitor         sourcemonitor.Service
	projector       storepostgres.ExecutionProjector
	caseDelivery    service.CaseDeliveryService
	logger          *slog.Logger
	batchLimit      int
}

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

	db, err := storepostgres.NewPool(context.Background(), cfg.DatabaseURL)
	if err != nil {
		logger.Error("failed to connect database", "error", err)
		os.Exit(1)
	}
	defer db.Close()

	var screeningRepo ports.ScreeningRepository = storepostgres.NewScreeningRepository(db)
	var matchRepo ports.ScreeningMatchRepository = storepostgres.NewScreeningMatchRepository(db)
	var commentRepo ports.ScreeningCommentRepository = storepostgres.NewScreeningCommentRepository(db)
	var whitelistRepo ports.ScreeningWhitelistRepository = storepostgres.NewScreeningWhitelistRepository(db)
	var fileRepo ports.ScreeningFileRepository = storepostgres.NewScreeningFileRepository(db)
	var continuousRepo ports.ContinuousConfigRepository = storepostgres.NewContinuousConfigRepository(db)
	var monitoredObjRepo ports.MonitoredObjectRepository = storepostgres.NewMonitoredObjectRepository(db)
	var datasetJobRepo ports.DatasetUpdateJobRepository = storepostgres.NewDatasetUpdateJobRepository(db)
	var txManager ports.TransactionManager = storepostgres.NewTransactionManager(db)

	providerClient := provider.NewHTTPClient(cfg.ScreeningProviderURL, provider.ParseProviderURLs(cfg.ScreeningProviderURLs), cfg.HTTPClientTimeout, provider.OpenSanctionsConfig{
		APIHost:   cfg.OpenSanctionsAPIHost,
		AuthMode:  cfg.OpenSanctionsAuthMode,
		APIKey:    cfg.OpenSanctionsAPIKey,
		Scope:     cfg.OpenSanctionsScope,
		Algorithm: cfg.OpenSanctionsAlgorithm,
	})
	providers := providerregistry.New(db, providerClient)
	providers.Remote = cfg.RemoteProvider
	ingestionReader := ingestionclient.NewHTTPClient(cfg.IngestionServiceURL, cfg.HTTPClientTimeout)
	inboxReader := inboxclient.NewHTTPClient(cfg.InboxServiceURL, cfg.HTTPClientTimeout)
	casePublisher := caseclient.NewHTTPClient(cfg.CaseServiceURL, cfg.HTTPClientTimeout)
	blobStore := blobclient.NewHTTPClient(cfg.BlobServiceURL, cfg.HTTPClientTimeout)
	decisionPublisher := decisionclient.NewHTTPClient(cfg.DecisionEngineURL, cfg.HTTPClientTimeout)
	workers := river.NewWorkers()
	riverClient, err := riverjobs.NewClient(db, &river.Config{
		Workers: workers,
		Queues: map[string]river.QueueConfig{
			cfg.ScreeningQueueName: {
				MaxWorkers: cfg.ScreeningQueueWorkers,
			},
			cfg.DatasetJobQueueName: {
				MaxWorkers: cfg.DatasetJobQueueWorkers,
			},
			cfg.MonitoredQueueName: {
				MaxWorkers: cfg.MonitoredQueueWorkers,
			},
		},
	})
	if err != nil {
		logger.Error("failed to initialize river client", "error", err)
		os.Exit(1)
	}
	screeningEnqueuer := riverjobs.NewRiverScreeningEnqueuer(riverClient, riverjobs.IntakeMaxAttempts, cfg.ScreeningQueueName)
	datasetJobEnqueuer := riverjobs.NewRiverDatasetJobEnqueuer(riverClient, 1, cfg.DatasetJobQueueName)
	monitoredEnqueuer := riverjobs.NewRiverMonitoredObjectEnqueuer(riverClient, riverjobs.IntakeMaxAttempts, cfg.MonitoredQueueName)
	screeningService := service.NewScreeningService(txManager, uuidGenerator{}, systemClock{}, screeningRepo, matchRepo, commentRepo, whitelistRepo, fileRepo, continuousRepo, monitoredObjRepo, datasetJobRepo, providers, inboxReader, casePublisher, blobStore, decisionPublisher, screeningEnqueuer, datasetJobEnqueuer, monitoredEnqueuer)
	dispatchService := service.NewDispatchService(txManager, systemClock{}, screeningRepo, matchRepo, providers, decisionPublisher)
	continuousWorker := service.NewContinuousWorkerService(txManager, systemClock{}, continuousRepo, monitoredObjRepo, ingestionReader, screeningService)
	datasetWorker := service.NewDatasetUpdateWorkerService(txManager, systemClock{}, datasetJobRepo, continuousRepo, monitoredObjRepo, providers, monitoredEnqueuer)
	screeningWorker := riverjobs.NewScreeningWorker(dispatchService)
	datasetJobWorker := riverjobs.NewDatasetJobWorker(datasetWorker)
	monitoredWorker := riverjobs.NewMonitoredObjectWorker(continuousWorker)
	river.AddWorker(workers, &screeningWorker)
	river.AddWorker(workers, &datasetJobWorker)
	river.AddWorker(workers, &monitoredWorker)

	runner := workerRunner{datasetRecovery: &datasetWorker,
		monitor:      sourcemonitor.Service{DB: db, Enqueue: screeningEnqueuer, MonitoredEnqueue: monitoredEnqueuer},
		projector:    storepostgres.NewExecutionProjector(db),
		caseDelivery: service.NewCaseDeliveryService(storepostgres.NewCaseEventRepository(db), casePublisher, logger),
		logger:       logger,
		batchLimit:   cfg.WorkerBatchLimit,
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	logger.Info("starting screening River workers",
		"screening_queue", cfg.ScreeningQueueName,
		"screening_workers", cfg.ScreeningQueueWorkers,
		"dataset_job_queue", cfg.DatasetJobQueueName,
		"dataset_job_workers", cfg.DatasetJobQueueWorkers,
		"monitored_queue", cfg.MonitoredQueueName,
		"monitored_workers", cfg.MonitoredQueueWorkers,
	)
	if err := riverClient.Start(ctx); err != nil {
		logger.Error("failed to start river client", "error", err)
		os.Exit(1)
	}
	var runErr error
	if cfg.WorkerMode == "poll" {
		logger.Info("screening worker poll loop starting", "poll_interval", cfg.WorkerPollInterval.String(), "batch_limit", cfg.WorkerBatchLimit)
		runErr = runner.runPollLoop(ctx, cfg.WorkerPollInterval)
	} else {
		logger.Info("screening worker batch run starting", "batch_limit", cfg.WorkerBatchLimit)
		runErr = runner.runOnce(ctx)
		if runErr == nil {
			logger.Info("screening worker batch run completed")
		}
	}

	stopCtx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	stopErr := riverClient.Stop(stopCtx)
	cancel()
	if stopErr != nil {
		logger.Error("stop screening River workers", "error", stopErr)
	}
	if runErr != nil && !errors.Is(runErr, context.Canceled) {
		logger.Error("screening worker run failed", "error", runErr)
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
			w.logger.Info("screening worker poll loop stopping")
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
	w.logger.Info("screening worker cycle started", "batch_limit", w.batchLimit)
	if w.datasetRecovery != nil {
		if err := w.datasetRecovery.ProcessPendingJobs(ctx, w.batchLimit); err != nil {
			return err
		}
	}
	if w.monitor.DB != nil {
		if err := w.monitor.RunBatch(ctx, w.batchLimit); err != nil {
			return err
		}
	}
	if failed, err := w.projector.RunBatch(ctx, w.batchLimit); err != nil {
		return err
	} else if failed > 0 {
		w.logger.Warn("execution projections retained for retry", "count", failed)
	}
	if err := w.caseDelivery.RunBatch(ctx, w.batchLimit); err != nil {
		return err
	}
	w.logger.Info("screening worker cycle completed", "duration_ms", time.Since(cycleStartedAt).Milliseconds())
	return nil
}
