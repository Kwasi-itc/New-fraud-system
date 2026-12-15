package app

import (
	"context"
	"fmt"
	platformauth "github.com/Kwasi-itc/New-fraud-system/backend/platform-auth"
	"log/slog"
	"net"
	"net/http"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Kwasi-itc/New-fraud-system/backend/ingestion-service/internal/httpapi"
	storepostgres "github.com/Kwasi-itc/New-fraud-system/backend/ingestion-service/internal/store/postgres"
)

type App struct {
	cfg        Config
	logger     *slog.Logger
	db         *pgxpool.Pool
	readDB     *pgxpool.Pool
	httpServer *http.Server
}

func New(cfg Config, logger *slog.Logger) (*App, error) {
	gin.SetMode(cfg.GinMode)
	if err := platformauth.ValidateEnvironment(); err != nil {
		return nil, err
	}
	verifier, err := platformauth.FromEnvironment()
	if err != nil {
		return nil, err
	}

	db, err := storepostgres.NewPool(context.Background(), cfg.DatabaseURL, storepostgres.PoolConfig{
		MaxConns: int32(cfg.DatabaseMaxConns),
		MinConns: int32(cfg.DatabaseMinConns),
	})
	if err != nil {
		return nil, err
	}
	if cfg.DataModelReadMode == "sql" {
		ctx, cancel := context.WithTimeout(context.Background(), cfg.HTTPClientTimeout)
		err := storepostgres.NewIngestionContractStore(db).Validate(ctx)
		cancel()
		if err != nil {
			db.Close()
			return nil, err
		}
	}
	readDB := db
	if strings.TrimSpace(cfg.ReadDatabaseURL) != "" {
		readDB, err = storepostgres.NewPool(context.Background(), cfg.ReadDatabaseURL, storepostgres.PoolConfig{
			MaxConns: int32(cfg.ReadDatabaseMaxConns),
			MinConns: int32(cfg.ReadDatabaseMinConns),
		})
		if err != nil {
			db.Close()
			return nil, err
		}
	}

	router := httpapi.NewRouter(logger, db, readDB, httpapi.RouterConfig{
		Verifier: verifier,

		AllowedOrigins:                 cfg.AllowedOrigins,
		DataModelServiceURL:            cfg.DataModelServiceURL,
		DataModelReadMode:              cfg.DataModelReadMode,
		DataModelCacheMaxEntries:       cfg.DataModelCacheMaxEntries,
		DataModelCacheMaxBytes:         cfg.DataModelCacheMaxBytes,
		HTTPClientTimeout:              cfg.HTTPClientTimeout,
		AggregateQueryTimeout:          cfg.AggregateQueryTimeout,
		WorkerMaxAttempts:              cfg.WorkerMaxAttempts,
		UploadLogQueueName:             cfg.UploadLogQueueName,
		DeferredIngestQueueName:        cfg.DeferredIngestQueueName,
		WritePathConcurrencyLimit:      cfg.WritePathConcurrencyLimit,
		WritePathOverloadMode:          cfg.WritePathOverloadMode,
		ReadQueryConcurrencyLimit:      cfg.ReadQueryConcurrencyLimit,
		AggregateQueryConcurrencyLimit: cfg.AggregateQueryConcurrencyLimit,
		EnableRollupAggregates:         cfg.EnableRollupAggregates,
		RollupShadowMode:               cfg.RollupShadowMode,
		OverloadThresholds: httpapi.OverloadThresholds{
			DBPoolSaturationPct:    cfg.DBPoolSaturationThresholdPct,
			RequestQueueDepth:      cfg.RequestQueueDepthThreshold,
			ServiceCPUPercent:      cfg.ServiceCPUThresholdPct,
			UpstreamTimeoutRatePct: cfg.UpstreamTimeoutRateThresholdPct,
		},
	})
	server := &http.Server{
		Addr:              ":" + cfg.Port,
		Handler:           router,
		ReadHeaderTimeout: 10 * time.Second,
	}

	return &App{
		cfg:        cfg,
		logger:     logger,
		db:         db,
		readDB:     readDB,
		httpServer: server,
	}, nil
}

func (a *App) Run(ctx context.Context) error {
	a.logger.Info("starting ingestion service", "port", a.cfg.Port)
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
	if a.readDB != nil && a.readDB != a.db {
		a.readDB.Close()
	}
	if a.db != nil {
		a.db.Close()
	}
}
