package app

import (
	"context"
	"fmt"
	identity "github.com/Kwasi-itc/New-fraud-system/backend/platform-auth"
	platformauth "github.com/Kwasi-itc/New-fraud-system/backend/platform-auth"
	"log/slog"
	"net"
	"net/http"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/geoip"
	"github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/httpapi"
	"github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/ports"
	"github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/service"
	storepostgres "github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/store/postgres"
)

type App struct {
	cfg        Config
	logger     *slog.Logger
	db         *pgxpool.Pool
	reports    *pgxpool.Pool
	httpServer *http.Server
	geoIP      *geoip.MMDBLookup
	asn        *geoip.ASNLookup
	anomaly    *service.AnomalyRuntime
}

func New(cfg Config, logger *slog.Logger) (*App, error) {
	gin.SetMode(cfg.GinMode)
	if err := platformauth.ValidateEnvironment(); err != nil {
		return nil, err
	}

	poolConfig := storepostgres.PoolConfig{
		MaxConns: int32(cfg.DatabaseMaxConns), MinConns: int32(cfg.DatabaseMinConns),
	}
	if cfg.DatabaseTiming {
		poolConfig.TimingLogger = logger
	}
	db, err := storepostgres.NewPoolWithConfig(context.Background(), cfg.DatabaseURL, poolConfig)
	if err != nil {
		return nil, err
	}
	var geoIPLookup *geoip.MMDBLookup
	if cfg.GeoIPMMDBPath != "" {
		geoIPLookup, err = geoip.OpenMMDB(cfg.GeoIPMMDBPath, cfg.GeoIPLocale)
		if err != nil {
			db.Close()
			return nil, err
		}
		logger.Info("opened GeoIP database", "database_type", geoIPLookup.DatabaseType(), "locale", cfg.GeoIPLocale)
	}

	var asnLookup *geoip.ASNLookup
	var networkOwnerLookup ports.NetworkOwnerLookup
	if cfg.GeoIPASNMMDBPath != "" {
		asnLookup, err = geoip.OpenASNMMDB(cfg.GeoIPASNMMDBPath)
		if err != nil {
			_ = geoIPLookup.Close()
			db.Close()
			return nil, err
		}
		networkOwnerLookup = asnLookup
		logger.Info("opened ASN database", "database_type", asnLookup.DatabaseType())
	}

	verifier, err := identity.FromEnvironment()
	if err != nil {
		_ = asnLookup.Close()
		db.Close()
		return nil, err
	}
	var reports *pgxpool.Pool
	var snapshot service.ReportSnapshot
	if cfg.ReportingDatabaseURL != "" {
		reports, err = storepostgres.NewReportingPool(context.Background(), cfg.ReportingDatabaseURL, int32(cfg.ReportingMaxConns))
		if err != nil {
			if geoIPLookup != nil {
				_ = geoIPLookup.Close()
			}
			_ = asnLookup.Close()
			db.Close()
			return nil, err
		}
		replica := storepostgres.ReportReplica{Writer: db, Reader: reports, Logger: logger}
		snapshot = func(ctx context.Context, read func(context.Context, service.RulePerformanceReader) error) error {
			return replica.Read(ctx, func(ctx context.Context, store storepostgres.RulePerformanceStore) error {
				return read(ctx, store)
			})
		}
	}
	anomalyRegistry := storepostgres.NewAnomalyRegistry(db)
	anomalyRuntime := service.NewAnomalyRuntime(anomalyRegistry, anomalyRegistry, service.AnomalyRuntimeConfig{PollInterval: cfg.AnomalyRegistryPollInterval,
		ShadowBuffer: cfg.AnomalyShadowBuffer}, nil)
	if cfg.AnomalyShadowScoringEnabled {
		anomalyRuntime.SetShadowWriter(anomalyRegistry)
	}
	// The open-approvals gauge of GET /v1/admin/runtime-metrics.
	anomalyRuntime.SetApprovalCounter(anomalyRegistry)
	router := httpapi.NewRouter(logger, db, httpapi.RouterConfig{
		ReportSnapshot:                 snapshot,
		AnomalyRuntime:                 anomalyRuntime,
		AnomalyFeatureLogRetentionDays: cfg.AnomalyFeatureLogRetentionDays,
		MonitorDecisionCountBackfill:   cfg.Monitor.DecisionCountBackfill,
		MonitorDecisionCountLag:        cfg.Monitor.DecisionCountLag,
		MonitorReplay:                  cfg.Monitor.ReplayConfig(),
		MonitorReplayQueueName:         cfg.Monitor.ReplayQueueName,
		Verifier:                       verifier,
		ProviderTransport:              cfg.ProviderTransport,
		InternalScreeningPolicy:        cfg.InternalScreeningPolicy,
		NameRecognitionURL:             cfg.NameRecognitionURL,
		NameRecognitionToken:           cfg.NameRecognitionToken,
		ScreeningServiceURL:            cfg.ScreeningServiceURL,

		TrainingExclusionBackfillQueueName:   cfg.TrainingExclusionBackfillQueueName,
		TrainingExclusionBackfillMaxAttempts: cfg.TrainingExclusionBackfillMaxAttempts,

		InvestigatorVerifier: verifier,

		AllowedOrigins:                      cfg.ServiceAllowedOrigins,
		DataModelServiceURL:                 cfg.DataModelServiceURL,
		IngestionServiceURL:                 cfg.IngestionServiceURL,
		TenantDataReadMode:                  cfg.TenantDataReadMode,
		GeoIPLookup:                         geoIPLookup,
		NetworkOwnerLookup:                  networkOwnerLookup,
		HTTPClientTimeout:                   cfg.HTTPClientTimeout,
		AggregatePushdownMode:               cfg.AggregatePushdownMode,
		AggregatePushdownAggregates:         cfg.AggregatePushdownAggregates,
		LiveDecisionMode:                    cfg.LiveDecisionMode,
		LiveAsyncObjectTypes:                cfg.LiveAsyncObjectTypes,
		LiveDecisionConcurrencyLimit:        cfg.LiveDecisionConcurrencyLimit,
		LiveAsyncFallbackEnabled:            cfg.LiveAsyncFallbackEnabled,
		RuleEvaluationConcurrency:           cfg.RuleEvaluationConcurrency,
		ScenarioEvaluationConcurrency:       cfg.ScenarioEvaluationConcurrency,
		AggregateRemoteConcurrencyLimit:     cfg.AggregateRemoteConcurrencyLimit,
		AggregateRemoteMaxWait:              cfg.AggregateRemoteMaxWait,
		AggregateSQLStatementTimeout:        cfg.AggregateSQLStatementTimeout,
		EnableRollupAggregates:              cfg.EnableRollupAggregates,
		RollupShadowMode:                    cfg.RollupShadowMode,
		ScheduledExecutionMaxAttempts:       cfg.ScheduledExecutionMaxAttempts,
		ScheduledExecutionRetryBackoff:      cfg.ScheduledExecutionRetryBackoff,
		ScheduledExecutionQueueName:         cfg.ScheduledExecutionQueueName,
		AsyncExecutionMaxAttempts:           cfg.AsyncExecutionMaxAttempts,
		AsyncExecutionRetryBackoff:          cfg.AsyncExecutionRetryBackoff,
		AsyncExecutionDefaultWaitWindow:     cfg.AsyncExecutionDefaultWaitWindow,
		AsyncExecutionMaxWaitWindow:         cfg.AsyncExecutionMaxWaitWindow,
		AsyncExecutionCallbackTimeout:       cfg.AsyncExecutionCallbackTimeout,
		AsyncExecutionCallbackSigningSecret: cfg.AsyncExecutionCallbackSigningSecret,
		AsyncExecutionQueueName:             cfg.AsyncExecutionQueueName,
		AsyncExecutionCallbackQueueName:     cfg.AsyncExecutionCallbackQueueName,
		WorkflowDispatchQueueName:           cfg.WorkflowDispatchQueueName,
		ScreeningDispatchQueueName:          cfg.ScreeningDispatchQueueName,
		ScoringDispatchQueueName:            cfg.ScoringDispatchQueueName,
		OutboxQueueName:                     cfg.OutboxQueueName,
	})
	server := &http.Server{
		Addr:              ":" + cfg.Port,
		Handler:           router,
		ReadHeaderTimeout: 10 * time.Second,
	}

	anomalyRuntime.Start()
	return &App{
		anomaly:    anomalyRuntime,
		cfg:        cfg,
		logger:     logger,
		db:         db,
		reports:    reports,
		httpServer: server,
		geoIP:      geoIPLookup,
		asn:        asnLookup,
	}, nil
}

func (a *App) Run(ctx context.Context) error {
	a.logger.Info("starting decision engine service", "port", a.cfg.Port)
	listener, err := net.Listen("tcp", a.httpServer.Addr)
	if err != nil {
		return fmt.Errorf("listen: %w", err)
	}
	return a.serve(ctx, listener)
}

func (a *App) serve(ctx context.Context, listener net.Listener) error {
	served := make(chan error, 1)
	go func() { served <- a.httpServer.Serve(listener) }()
	select {
	case err := <-served:
		if err != nil && err != http.ErrServerClosed {
			return fmt.Errorf("serve HTTP: %w", err)
		}
		return nil
	case <-ctx.Done():
		shutdown, cancel := context.WithTimeout(context.Background(), 25*time.Second)
		defer cancel()
		if err := a.httpServer.Shutdown(shutdown); err != nil {
			if closeErr := a.httpServer.Close(); closeErr != nil {
				a.logger.Error("force-close HTTP server", "error", closeErr)
			}
			return fmt.Errorf("drain HTTP server: %w", err)
		}
		if err := <-served; err != nil && err != http.ErrServerClosed {
			return fmt.Errorf("serve HTTP: %w", err)
		}
		return nil
	}
}

func (a *App) Close() {
	if a.anomaly != nil {
		a.anomaly.Close()
	}
	if a.geoIP != nil {
		if err := a.geoIP.Close(); err != nil {
			a.logger.Warn("failed to close GeoIP database", "error", err)
		}
	}
	if a.asn != nil {
		if err := a.asn.Close(); err != nil {
			a.logger.Warn("failed to close ASN database", "error", err)
		}
	}
	if a.reports != nil {
		a.reports.Close()
	}
	if a.db != nil {
		a.db.Close()
	}
}
