package main

import (
	"context"
	platformauth "github.com/Kwasi-itc/New-fraud-system/backend/platform-auth"
	"log/slog"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/Kwasi-itc/New-fraud-system/backend/data-model-service/internal/app"
	"github.com/Kwasi-itc/New-fraud-system/backend/data-model-service/internal/riverjobs"
	"github.com/Kwasi-itc/New-fraud-system/backend/data-model-service/internal/store/postgres"
	tenantdbpostgres "github.com/Kwasi-itc/New-fraud-system/backend/data-model-service/internal/tenantdb/postgres"
	"github.com/Kwasi-itc/New-fraud-system/backend/data-model-service/internal/worker"
	"github.com/riverqueue/river"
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

	db, err := postgres.NewPool(context.Background(), cfg.DatabaseURL)
	if err != nil {
		logger.Error("failed to initialize database", "error", err)
		os.Exit(1)
	}
	defer db.Close()

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	runner := worker.NewRunner(
		logger,
		postgres.NewTenantRepository(db),
		postgres.NewTableRepository(db),
		postgres.NewIndexJobRepository(db),
		postgres.NewSchemaChangeRepository(db),
		tenantdbpostgres.NewSchemaManager(db),
		app.UUIDGenerator{},
		app.SystemClock{},
		cfg.IndexWorkerMaxAttempts,
	)

	logger.Info("starting index job worker",
		"max_attempts", cfg.IndexWorkerMaxAttempts,
	)

	workers := river.NewWorkers()
	indexWorker := riverjobs.NewIndexJobWorker(runner)
	river.AddWorker(workers, &indexWorker)

	riverClient, err := riverjobs.NewClient(db, &river.Config{
		Workers: workers,
		Queues: map[string]river.QueueConfig{
			cfg.IndexJobQueueName: {
				MaxWorkers: cfg.IndexJobQueueWorkers,
			},
		},
	})
	if err != nil {
		logger.Error("failed to initialize river client", "error", err)
		os.Exit(1)
	}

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
