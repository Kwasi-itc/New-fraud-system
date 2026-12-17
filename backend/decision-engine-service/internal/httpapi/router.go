package httpapi

import (
	"cmp"
	"github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/clients/namerecognition"
	identity "github.com/Kwasi-itc/New-fraud-system/backend/platform-auth"
	platformauth "github.com/Kwasi-itc/New-fraud-system/backend/platform-auth"
	"github.com/Kwasi-itc/New-fraud-system/backend/platform-auth/telemetry"
	"log/slog"
	"net/http"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/clients/datamodel"
	"github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/clients/ingestion"
	"github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/clients/screeningcapabilities"
	"github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/httpapi/handlers"
	"github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/ports"
	"github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/riverjobs"
	"github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/service"
	storepostgres "github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/store/postgres"
	"github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/tenantdata"
	"github.com/Kwasi-itc/New-fraud-system/backend/screening-service/lookup"
)

type RouterConfig struct {
	ReportSnapshot          service.ReportSnapshot
	PolicyObserver          func([]platformauth.RoutePolicy)
	Verifier                platformauth.TokenVerifier
	ProviderTransport       *lookup.Transport
	InternalScreeningPolicy service.InlinePolicy
	NameRecognitionURL      string
	NameRecognitionToken    string
	ScreeningServiceURL     string

	InvestigatorVerifier *identity.Verifier

	AllowedOrigins                      []string
	DataModelServiceURL                 string
	IngestionServiceURL                 string
	TenantDataReadMode                  string
	GeoIPLookup                         ports.GeoIPLookup
	NetworkOwnerLookup                  ports.NetworkOwnerLookup
	HTTPClientTimeout                   time.Duration
	AggregatePushdownMode               string
	AggregatePushdownAggregates         []string
	LiveDecisionMode                    string
	LiveAsyncObjectTypes                []string
	LiveDecisionConcurrencyLimit        int
	LiveAsyncFallbackEnabled            bool
	RuleEvaluationConcurrency           int
	ScenarioEvaluationConcurrency       int
	AggregateRemoteConcurrencyLimit     int
	AggregateRemoteMaxWait              time.Duration
	AggregateSQLStatementTimeout        time.Duration
	EnableRollupAggregates              bool
	RollupShadowMode                    bool
	ScheduledExecutionMaxAttempts       int
	ScheduledExecutionRetryBackoff      time.Duration
	AsyncExecutionMaxAttempts           int
	AsyncExecutionRetryBackoff          time.Duration
	AsyncExecutionDefaultWaitWindow     time.Duration
	AsyncExecutionMaxWaitWindow         time.Duration
	AsyncExecutionCallbackTimeout       time.Duration
	AsyncExecutionCallbackSigningSecret string
	ScheduledExecutionQueueName         string
	AsyncExecutionQueueName             string
	AsyncExecutionCallbackQueueName     string
	WorkflowDispatchQueueName           string
	ScreeningDispatchQueueName          string
	ScoringDispatchQueueName            string
	OutboxQueueName                     string
	// AnomalyRuntime is the process's in-memory anomaly registry (started
	// and closed by the caller). Nil disables feature logging and
	// anomaly_score answers null.
	AnomalyRuntime *service.AnomalyRuntime
	// AnomalyFeatureLogRetentionDays bounds the approximate backfill window
	// (0 means 90).
	AnomalyFeatureLogRetentionDays int
	// MonitorDecisionCountBackfill is how far back decision counts start
	// for a tenant's first decision_counts monitor.
	MonitorDecisionCountBackfill time.Duration
	// MonitorDecisionCountLag is the aggregator's lag (a new cursor's feed
	// starts that far ahead).
	MonitorDecisionCountLag time.Duration
	// MonitorReplay limits replay jobs; MonitorReplayQueueName is their
	// River queue (the worker must serve it).
	MonitorReplay          service.MonitorReplayConfig
	MonitorReplayQueueName string
	// TrainingExclusionBackfillQueueName and MaxAttempts configure the
	// backfill jobs this process enqueues (the worker serves the queue).
	TrainingExclusionBackfillQueueName   string
	TrainingExclusionBackfillMaxAttempts int
}

type uuidGenerator struct{}

func (uuidGenerator) New() uuid.UUID {
	return uuid.New()
}

type systemClock struct{}

func (systemClock) Now() time.Time {
	return time.Now().UTC()
}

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

func NewRouter(logger *slog.Logger, db *pgxpool.Pool, cfg RouterConfig) *gin.Engine {
	return newRouter(logger, db, cfg, servedRoutesOnly)
}

// routeDeclaration selects which route groups a router built without a
// database declares.
type routeDeclaration bool

const (
	// servedRoutesOnly declares only routes this process can serve: route
	// groups backed by the database are absent without one. NewRouter, and
	// therefore every production process, always uses it.
	servedRoutesOnly routeDeclaration = false
	// declareDatabaseRoutes additionally declares, when db is nil, the
	// database-backed route groups (anomaly registry, monitors, workflow and
	// screening authoring) with their production policies, so the route
	// inventory and the shared auth contract test cover them. Their handlers
	// are replaced by routeUnavailable, which answers 503 after the route's
	// authentication and authorization have run. It is unexported and not
	// reachable through RouterConfig; only this package's tests use it.
	declareDatabaseRoutes routeDeclaration = true
)

// routeUnavailable terminates a route declared without the dependencies to
// serve it (declareDatabaseRoutes only).
func routeUnavailable(c *gin.Context) {
	c.AbortWithStatusJSON(http.StatusServiceUnavailable, gin.H{"error": "route is not served by this process"})
}

func newRouter(logger *slog.Logger, db *pgxpool.Pool, cfg RouterConfig, declaration routeDeclaration) *gin.Engine {
	// declareStubs is true only when database-backed route groups must be
	// declared without a database.
	declareStubs := db == nil && declaration == declareDatabaseRoutes
	engine := gin.New()
	router := platformauth.NewWorkspaceRouter(engine)
	telemetry.Register(router, db)
	router.Use(requestContextMiddleware(logger))
	router.Use(corsMiddleware(cfg.AllowedOrigins))
	router.Use(gin.Recovery())
	registerInvestigator(router, db, cfg.InvestigatorVerifier)
	registerDocsRoutes(router)

	healthHandler := handlers.NewHealthHandler(logger, db)
	router.GET("/healthz", platformauth.Policy{Public: true}, healthHandler.Healthz)
	router.GET("/readyz", platformauth.Policy{Public: true}, healthHandler.Readyz)

	var txManager ports.TransactionManager
	var scenarioRepo ports.ScenarioRepository
	var iterationRepo ports.ScenarioIterationRepository
	var publicationRepo ports.ScenarioPublicationRepository
	var ruleRepo ports.RuleRepository
	var dataModelReader ports.DataModelReader
	var tenantDataReader ports.TenantDataReader
	var decisionRepo ports.DecisionRepository
	var ruleExecutionRepo ports.RuleExecutionRepository
	var testRunRepo ports.TestRunRepository
	var phantomDecisionRepo ports.PhantomDecisionRepository
	var phantomRuleExecRepo ports.PhantomRuleExecutionRepository
	var workflowRepo ports.WorkflowRepository
	var workflowRuleRepo ports.WorkflowRuleRepository
	var workflowConditionRepo ports.WorkflowConditionRepository
	var workflowActionRepo ports.WorkflowActionRepository
	var workflowExecutionRepo ports.WorkflowExecutionRepository
	var ruleSnoozeRepo ports.RuleSnoozeRepository
	var outboxRepo ports.OutboxEventRepository
	var scheduledExecutionRepo ports.ScheduledExecutionRepository
	var asyncDecisionExecutionRepo ports.AsyncDecisionExecutionRepository
	var screeningConfigRepo ports.ScreeningConfigRepository
	var screeningExecutionRepo ports.ScreeningExecutionRepository
	var scoringConfigRepo ports.ScoringConfigRepository
	var scoringRequestRepo ports.ScoringRequestRepository
	var customListRepo ports.CustomListRepository
	var recordTagRepo ports.RecordTagRepository
	var riskRepo ports.RiskSnapshotRepository
	var ipFlagRepo ports.IPFlagRepository
	var riskSignalRepo ports.RiskSignalRepository
	var profileReader ports.ProfileReader
	var seenValueReader ports.SeenValueReader
	var trainingExclusionRepo ports.TrainingExclusionRepository
	var scheduledEnqueuer riverjobs.ScheduledExecutionEnqueuer = riverjobs.NoopScheduledExecutionEnqueuer{}
	var asyncEnqueuer riverjobs.AsyncDecisionExecutionEnqueuer = riverjobs.NoopAsyncDecisionExecutionEnqueuer{}
	var asyncCallbackEnqueuer riverjobs.AsyncDecisionExecutionCallbackEnqueuer = riverjobs.NoopAsyncDecisionExecutionCallbackEnqueuer{}
	var workflowEnqueuer riverjobs.WorkflowExecutionEnqueuer = riverjobs.NoopWorkflowExecutionEnqueuer{}
	var screeningEnqueuer riverjobs.ScreeningExecutionEnqueuer = riverjobs.NoopScreeningExecutionEnqueuer{}
	var scoringEnqueuer riverjobs.ScoringRequestEnqueuer = riverjobs.NoopScoringRequestEnqueuer{}
	var outboxEnqueuer riverjobs.OutboxEventEnqueuer = riverjobs.NoopOutboxEventEnqueuer{}
	// Nil without a database: replay submission then fails as unconfigured.
	var monitorReplayEnqueuer service.MonitorReplayEnqueuer
	var trainingBackfillEnqueuer service.TrainingExclusionBackfillEnqueuer
	var trainingBackfillReader service.TrainingExclusionBackfillStore
	if db != nil {
		txManager = storepostgres.NewTransactionManager(db)
		scenarioRepo = storepostgres.NewScenarioRepository(db)
		iterationRepo = storepostgres.NewScenarioIterationRepository(db)
		publicationRepo = storepostgres.NewScenarioPublicationRepository(db)
		ruleRepo = storepostgres.NewRuleRepository(db)
		decisionRepo = storepostgres.NewDecisionRepository(db)
		ruleExecutionRepo = storepostgres.NewRuleExecutionRepository(db)
		testRunRepo = storepostgres.NewTestRunRepository(db)
		phantomDecisionRepo = storepostgres.NewPhantomDecisionRepository(db)
		phantomRuleExecRepo = storepostgres.NewPhantomRuleExecutionRepository(db)
		workflowRepo = storepostgres.NewWorkflowRepository(db)
		workflowRuleRepo = storepostgres.NewWorkflowRuleRepository(db)
		workflowConditionRepo = storepostgres.NewWorkflowConditionRepository(db)
		workflowActionRepo = storepostgres.NewWorkflowActionRepository(db)
		workflowExecutionRepo = storepostgres.NewWorkflowExecutionRepository(db)
		ruleSnoozeRepo = storepostgres.NewRuleSnoozeRepository(db)
		outboxRepo = storepostgres.NewOutboxEventRepository(db)
		scheduledExecutionRepo = storepostgres.NewScheduledExecutionRepository(db)
		asyncDecisionExecutionRepo = storepostgres.NewAsyncDecisionExecutionRepository(db)
		screeningConfigRepo = storepostgres.NewScreeningConfigRepository(db)
		screeningExecutionRepo = storepostgres.NewScreeningExecutionRepository(db)
		scoringConfigRepo = storepostgres.NewScoringConfigRepository(db)
		scoringRequestRepo = storepostgres.NewScoringRequestRepository(db)
		customListRepo = storepostgres.NewCustomListRepository(db)
		recordTagRepo = storepostgres.NewRecordTagRepository(db)
		riskRepo = storepostgres.NewRiskSnapshotRepository(db)
		ipFlagRepo = storepostgres.NewIPFlagRepository(db)
		riskSignalRepo = storepostgres.NewRiskSignalRepository(db)
		statisticsReader := storepostgres.NewStatisticsReader(db, storepostgres.DefaultStatisticsDefinitionCacheTTL)
		profileReader, seenValueReader = statisticsReader, statisticsReader
		trainingExclusionRepo = storepostgres.NewTrainingExclusionRepository(db)
		// Insert-only client: it must share the worker's schema so InsertTx
		// rows are visible to the decision-engine worker.
		riverClient, err := riverjobs.NewClient(db, nil)
		if err != nil {
			panic(err)
		}
		scheduledEnqueuer = riverjobs.NewRiverScheduledExecutionEnqueuer(riverClient, max(1, cfg.ScheduledExecutionMaxAttempts), cfg.ScheduledExecutionQueueName)
		asyncEnqueuer = riverjobs.NewRiverAsyncDecisionExecutionEnqueuer(riverClient, max(1, cfg.AsyncExecutionMaxAttempts), cfg.AsyncExecutionQueueName)
		asyncCallbackEnqueuer = riverjobs.NewRiverAsyncDecisionExecutionCallbackEnqueuer(riverClient, max(1, cfg.AsyncExecutionMaxAttempts), cfg.AsyncExecutionCallbackQueueName)
		workflowEnqueuer = riverjobs.NewRiverWorkflowExecutionEnqueuer(riverClient, 1, cfg.WorkflowDispatchQueueName)
		screeningEnqueuer = riverjobs.NewRiverScreeningExecutionEnqueuer(riverClient, 1, cfg.ScreeningDispatchQueueName)
		scoringEnqueuer = riverjobs.NewRiverScoringRequestEnqueuer(riverClient, 1, cfg.ScoringDispatchQueueName)
		outboxEnqueuer = riverjobs.NewRiverOutboxEventEnqueuer(riverClient, 1, cfg.OutboxQueueName)
		monitorReplayEnqueuer = riverjobs.MonitorReplayEnqueuer{Client: riverClient, Queue: cmp.Or(cfg.MonitorReplayQueueName, "monitor_replay"),
			MaxAttempts: cfg.MonitorReplay.MaxAttempts}
		trainingBackfillEnqueuer = riverjobs.TrainingExclusionBackfillEnqueuer{Client: riverClient,
			Queue: cmp.Or(cfg.TrainingExclusionBackfillQueueName, "training_exclusion_backfill"), MaxAttempts: cfg.TrainingExclusionBackfillMaxAttempts}
		trainingBackfillReader = storepostgres.NewTrainingExclusionBackfillStore(db)
	}
	dataModelReader = datamodel.NewHTTPClient(cfg.DataModelServiceURL, cfg.HTTPClientTimeout)
	tenantDataReader = tenantdata.NewReaderWithOptions(cfg.TenantDataReadMode, db, dataModelReader, cfg.IngestionServiceURL, cfg.HTTPClientTimeout, tenantdata.ReaderOptions{
		StatementTimeout:       cfg.AggregateSQLStatementTimeout,
		EnableRollupAggregates: cfg.EnableRollupAggregates,
		RollupShadowMode:       cfg.RollupShadowMode,
	})

	scenarioService := service.NewScenarioService(txManager, uuidGenerator{}, systemClock{}, dataModelReader, scenarioRepo, iterationRepo, ruleRepo, workflowRuleRepo, workflowConditionRepo, workflowActionRepo)
	accessorService := service.NewAccessorService(scenarioRepo, dataModelReader)
	validationService := service.NewValidationService(dataModelReader, scenarioRepo, iterationRepo, ruleRepo)
	validationService.SetAggregatePushdownPolicy(cfg.AggregatePushdownMode, cfg.AggregatePushdownAggregates)
	validationService.SetStatisticsReaders(profileReader, seenValueReader)
	// Commit must validate exactly as /validate does. ValidationService is configured further below
	// (the anomaly alias reader needs the registry), so share it by pointer: a copy taken here would
	// miss that configuration and reject every iteration that uses anomaly_score at commit.
	iterationService := service.NewIterationService(txManager, uuidGenerator{}, systemClock{}, iterationRepo, ruleRepo, &validationService)
	publicationService := service.NewPublicationService(txManager, uuidGenerator{}, systemClock{}, publicationRepo, scenarioRepo, iterationRepo, ruleRepo, dataModelReader)
	publicationService.SetAggregatePushdownPolicy(cfg.AggregatePushdownMode, cfg.AggregatePushdownAggregates)
	publicationService.SetStatisticsReaders(profileReader, seenValueReader)
	if cfg.IngestionServiceURL != "" {
		publicationService.SetRollupClient(ingestion.NewHTTPClient(cfg.IngestionServiceURL, cfg.HTTPClientTimeout))
	}
	ruleService := service.NewRuleService(txManager, uuidGenerator{}, systemClock{}, ruleRepo, iterationRepo)
	decisionService := service.NewDecisionService(txManager, uuidGenerator{}, systemClock{}, dataModelReader, scenarioRepo, iterationRepo, ruleRepo, tenantDataReader, decisionRepo, ruleExecutionRepo, workflowRepo, workflowRuleRepo, workflowConditionRepo, workflowActionRepo, workflowExecutionRepo, ruleSnoozeRepo, outboxRepo, customListRepo, recordTagRepo, riskRepo, ipFlagRepo, screeningConfigRepo, screeningExecutionRepo, scoringConfigRepo, scoringRequestRepo, workflowEnqueuer, screeningEnqueuer, scoringEnqueuer, outboxEnqueuer, cfg.AggregatePushdownMode, cfg.AggregatePushdownAggregates, cfg.RuleEvaluationConcurrency, cfg.ScenarioEvaluationConcurrency, cfg.AggregateRemoteConcurrencyLimit, dbPoolStatsProvider(db))
	decisionService.SetAggregateRemoteMaxWait(cfg.AggregateRemoteMaxWait)
	testRunService := service.NewTestRunService(txManager, uuidGenerator{}, systemClock{}, scenarioRepo, iterationRepo, ruleRepo, dataModelReader, tenantDataReader, decisionRepo, testRunRepo, phantomDecisionRepo, phantomRuleExecRepo, customListRepo, recordTagRepo, riskRepo, ipFlagRepo, cfg.AggregatePushdownMode, cfg.AggregatePushdownAggregates, cfg.RuleEvaluationConcurrency)
	decisionService.NameRecognizer = namerecognition.New(cfg.NameRecognitionURL, cfg.NameRecognitionToken, cfg.HTTPClientTimeout)
	decisionService.SetGeoIPLookup(cfg.GeoIPLookup)
	decisionService.InlinePolicy = cfg.InternalScreeningPolicy
	if db != nil && cfg.InternalScreeningPolicy.Enabled && cfg.InternalScreeningPolicy.Validate() == nil {
		decisionService.InlineScreening = lookup.Facade{DB: db, Transport: cfg.ProviderTransport}
	}
	testRunService.SetGeoIPLookup(cfg.GeoIPLookup)
	decisionService.SetNetworkOwnerLookup(cfg.NetworkOwnerLookup)
	testRunService.SetNetworkOwnerLookup(cfg.NetworkOwnerLookup)
	decisionService.SetRiskSignalRepository(riskSignalRepo)
	testRunService.SetRiskSignalRepository(riskSignalRepo)
	decisionService.SetStatisticsReaders(profileReader, seenValueReader)
	testRunService.SetStatisticsReaders(profileReader, seenValueReader)
	if db != nil {
		testRunService.SetComparisonRepository(storepostgres.NewTestRunComparisonRepository(db))
	}
	var anomalyService service.AnomalyRegistryService
	if db != nil {
		anomalyRegistry := storepostgres.NewAnomalyRegistry(db)
		validationService.SetAnomalyAliasReader(anomalyRegistry)
		publicationService.SetAnomalyAliasReader(anomalyRegistry)
		anomalyService = service.AnomalyRegistryService{Tx: txManager, Store: anomalyRegistry, Queries: anomalyRegistry, Model: dataModelReader,
			Runtime: cfg.AnomalyRuntime, IDs: uuidGenerator{}, Clock: systemClock{}, Promotion: anomalyRegistry, Partitions: anomalyRegistry,
			FeatureLogRetentionDays: cfg.AnomalyFeatureLogRetentionDays}
		anomalyService.SetStatisticsReaders(profileReader, seenValueReader)
		if cfg.AnomalyRuntime != nil {
			cfg.AnomalyRuntime.SetFailsafe(anomalyService.RevalidateAfterRevisionChange)
			decisionService.SetAnomalyRuntime(cfg.AnomalyRuntime, anomalyRegistry)
		}
	}
	workflowService := service.NewWorkflowService(txManager, uuidGenerator{}, systemClock{}, scenarioRepo, workflowRepo, workflowExecutionRepo)
	workflowRuleService := service.NewWorkflowRuleService(txManager, uuidGenerator{}, systemClock{}, dataModelReader, scenarioRepo, workflowRuleRepo, workflowConditionRepo, workflowActionRepo)
	snoozeService := service.NewSnoozeService(txManager, uuidGenerator{}, systemClock{}, scenarioRepo, ruleSnoozeRepo)
	outboxService := service.NewOutboxService(outboxRepo)
	executionService := service.NewExecutionService(
		txManager,
		uuidGenerator{},
		systemClock{},
		scenarioRepo,
		iterationRepo,
		tenantDataReader,
		scheduledExecutionRepo,
		asyncDecisionExecutionRepo,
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
	screeningService := service.NewScreeningService(txManager, uuidGenerator{}, systemClock{}, scenarioRepo, screeningConfigRepo, screeningExecutionRepo, screeningEnqueuer)
	scoringService := service.NewScoringService(txManager, uuidGenerator{}, systemClock{}, scenarioRepo, scoringConfigRepo, scoringRequestRepo, scoringEnqueuer)
	platformService := service.NewPlatformService(txManager, uuidGenerator{}, systemClock{}, customListRepo, recordTagRepo, riskRepo, ipFlagRepo)
	cacheInvalidator := decisionService.CacheInvalidator()
	scenarioService.SetCacheInvalidator(cacheInvalidator)
	iterationService.SetCacheInvalidator(cacheInvalidator)
	publicationService.SetCacheInvalidator(cacheInvalidator)
	ruleService.SetCacheInvalidator(cacheInvalidator)
	workflowService.SetCacheInvalidator(cacheInvalidator)
	workflowRuleService.SetCacheInvalidator(cacheInvalidator)
	screeningService.SetCacheInvalidator(cacheInvalidator)
	scoringService.SetCacheInvalidator(cacheInvalidator)
	scenarioHandler := handlers.NewScenarioHandler(scenarioService, iterationService)
	accessorHandler := handlers.NewAccessorHandler(accessorService)
	publicationHandler := handlers.NewPublicationHandler(iterationService, publicationService)
	ruleHandler := handlers.NewRuleHandler(ruleService)
	validationHandler := handlers.NewValidationHandler(validationService)
	decisionHandler := handlers.NewDecisionHandler(decisionService, executionService, cfg.LiveDecisionMode, cfg.LiveAsyncObjectTypes, cfg.LiveDecisionConcurrencyLimit, cfg.LiveAsyncFallbackEnabled)
	testRunHandler := handlers.NewTestRunHandler(testRunService)
	workflowHandler := handlers.NewWorkflowHandler(workflowService)
	workflowRuleHandler := handlers.NewWorkflowRuleHandler(workflowRuleService)
	// Dedicated gateway credential: never use the browser-visible legacy API token.
	if db != nil {
		author := handlers.WorkflowAuthoringHandler{Service: service.WorkflowAuthoringService{Store: storepostgres.WorkflowAuthoringRepository{DB: db}, Cache: cacheInvalidator, Model: dataModelReader}}
		registerWorkflowAuthoringRoutes(router, author.Handle)
	} else if declareStubs {
		registerWorkflowAuthoringRoutes(router, routeUnavailable)
	}
	snoozeHandler := handlers.NewSnoozeHandler(snoozeService)
	if db != nil {
		author := handlers.ScreeningAuthoringHandler{Service: service.ScreeningAuthoringService{InternalInlineSupported: decisionService.InlineScreening != nil, NameRecognitionSupported: decisionService.NameRecognizer != nil, Capabilities: screeningcapabilities.Reader(cfg.ScreeningServiceURL, cfg.HTTPClientTimeout), Store: storepostgres.ScreeningAuthoringRepository{DB: db}, Cache: cacheInvalidator}}
		read := handlers.ScreeningReadHandler{Store: storepostgres.ScreeningReadRepository{DB: db}}
		registerScreeningAuthoringRoutes(router, author.Handle, read.List)
	} else if declareStubs {
		registerScreeningAuthoringRoutes(router, routeUnavailable, routeUnavailable)
	}
	outboxHandler := handlers.NewOutboxHandler(outboxService)
	executionHandler := handlers.NewExecutionHandler(executionService)
	screeningHandler := handlers.NewScreeningHandler(screeningService)
	internalScreeningHandler := handlers.NewInternalScreeningHandler(screeningService)
	scoringHandler := handlers.NewScoringHandler(scoringService)
	platformHandler := handlers.NewPlatformHandler(platformService)
	trainingExclusionHandler := handlers.TrainingExclusionHandler{Service: service.TrainingExclusionService{Tx: txManager, Reader: trainingExclusionRepo, Model: dataModelReader, IDs: uuidGenerator{}, Clock: systemClock{}},
		Backfills: service.TrainingExclusionBackfillService{Tx: txManager, Reader: trainingBackfillReader, Enqueuer: trainingBackfillEnqueuer,
			StoreFor: func(tx pgx.Tx) service.TrainingExclusionBackfillStore {
				return storepostgres.NewTrainingExclusionBackfillStore(tx)
			},
			IDs: uuidGenerator{}, Clock: systemClock{}}}
	// Monitor runtime metrics (runtime-metrics "monitors"): database gauges
	// and this process's replay counters.
	var monitorMetrics *service.MonitorMetrics
	if db != nil {
		monitorMetrics = service.NewMonitorMetrics(storepostgres.NewMonitorStore(db))
	}
	runtimeMetricsHandler := handlers.NewRuntimeMetricsHandler(decisionService).WithMonitorMetrics(monitorMetrics)

	v1 := router.Group("/v1")
	{
		reader := storepostgres.NewAdaptationRepository(db)
		setup := service.AdaptationSetupService{Tx: txManager, Validator: validationService, Cache: cacheInvalidator}
		if anomalyService.Store != nil && service.AnomalyCapabilitiesRegistered() {
			// Feature sets are authored in-process by the registry service, which
			// enforces anomaly-models:write and validates as its own API does.
			setup.FeatureSets = anomalyService
		}
		assist := handlers.AdaptationHandler{Read: service.AdaptationService{Reader: reader}, Review: service.AdaptationReviewService{Reader: reader, Tx: txManager, Validator: validationService, Cache: cacheInvalidator}, Runs: service.AdaptationRunService{Tx: txManager},
			Setup: setup, Settings: service.AdaptationSettingsService{Tx: txManager}}
		registerAdaptationRoutes(v1, assist)
		registerRulePackRoutes(v1, handlers.RulePackHandler{Service: service.RulePackService{Tx: txManager, Validator: validationService}})
	}
	v1.GET("/admin/runtime-metrics", platformauth.Policy{Capability: "metrics:read"}, runtimeMetricsHandler.Get)
	v1.GET("/service-info", platformauth.Policy{Capability: "services:read"}, func(c *gin.Context) {
		c.JSON(200, gin.H{
			"service":                "decision-engine-service",
			"data_model_service_url": cfg.DataModelServiceURL,
			"ingestion_service_url":  cfg.IngestionServiceURL,
			"tenant_data_read_mode":  cfg.TenantDataReadMode,
			"geoip_enabled":          cfg.GeoIPLookup != nil,
			"asn_lookup_enabled":     cfg.NetworkOwnerLookup != nil,
			// Statistical rule functions read ingestion's profile and seen-value
			// views through the service's own database pool.
			"statistical_functions_enabled": profileReader != nil && seenValueReader != nil,
		})
	})
	v1.GET("/rule-functions", platformauth.Policy{Capability: "scenarios:read", PrincipalType: platformauth.PrincipalUser}, validationHandler.ListRuleFunctions)
	features := handlers.FeaturesHandler{Features: handlers.TenantFeatures{
		StatisticalFunctions: profileReader != nil && seenValueReader != nil,
		AnomalyScoring:       db != nil && cfg.AnomalyRuntime != nil,
		NetworkOwnerLookup:   cfg.NetworkOwnerLookup != nil,
		GeoIP:                cfg.GeoIPLookup != nil,
		Monitors:             db != nil && service.MonitorCapabilitiesRegistered(),
	}}
	v1.GET("/tenants/:tenantId/features", platformauth.Policy{Capability: "scenarios:read", PrincipalType: platformauth.PrincipalUser}, features.Get)
	v1.GET("/tenants/:tenantId/scenarios", platformauth.Policy{Capability: "scenarios:read"}, scenarioHandler.ListScenarios)
	v1.POST("/tenants/:tenantId/scenarios", platformauth.Policy{Capability: "scenarios:write"}, scenarioHandler.CreateScenario)
	v1.GET("/tenants/:tenantId/scenarios/:scenarioId", platformauth.Policy{Capability: "scenarios:read"}, scenarioHandler.GetScenario)
	v1.GET("/tenants/:tenantId/scenarios/:scenarioId/editor-identifiers", platformauth.Policy{Capability: "scenarios:read", PrincipalType: platformauth.PrincipalUser}, accessorHandler.ListByScenario)
	v1.PUT("/tenants/:tenantId/scenarios/:scenarioId", platformauth.Policy{Capability: "scenarios:write", PrincipalType: platformauth.PrincipalUser}, scenarioHandler.UpdateScenario)
	v1.DELETE("/tenants/:tenantId/scenarios/:scenarioId", platformauth.Policy{Capability: "scenarios:write", PrincipalType: platformauth.PrincipalUser}, scenarioHandler.DeleteScenario)
	v1.POST("/tenants/:tenantId/scenarios/:scenarioId/copy", platformauth.Policy{Capability: "scenarios:write", PrincipalType: platformauth.PrincipalUser}, scenarioHandler.CopyScenario)
	v1.GET("/tenants/:tenantId/scenarios/:scenarioId/rules/latest", platformauth.Policy{Capability: "scenarios:read", PrincipalType: platformauth.PrincipalUser}, scenarioHandler.ListLatestRules)
	v1.POST("/tenants/:tenantId/scenarios/:scenarioId/ast-ai-description", platformauth.Policy{Capability: "scenarios:write", PrincipalType: platformauth.PrincipalUser}, scenarioHandler.DescribeASTWithAI)
	v1.POST("/tenants/:tenantId/scenarios/:scenarioId/generate-ast", platformauth.Policy{Capability: "scenarios:write", PrincipalType: platformauth.PrincipalUser}, scenarioHandler.GenerateRuleWithAI)
	v1.GET("/tenants/:tenantId/scenarios/:scenarioId/iterations", platformauth.Policy{Capability: "scenarios:read"}, scenarioHandler.ListIterations)
	v1.GET("/tenants/:tenantId/scenarios/:scenarioId/iterations/metadata", platformauth.Policy{Capability: "scenarios:read", PrincipalType: platformauth.PrincipalUser}, scenarioHandler.ListIterationMetadata)
	v1.POST("/tenants/:tenantId/scenarios/:scenarioId/iterations", platformauth.Policy{Capability: "scenarios:write"}, scenarioHandler.CreateIteration)
	v1.GET("/tenants/:tenantId/scenarios/:scenarioId/iterations/:iterationId", platformauth.Policy{Capability: "scenarios:read"}, scenarioHandler.GetIteration)
	v1.POST("/tenants/:tenantId/scenarios/:scenarioId/iterations/:iterationId/draft", platformauth.Policy{Capability: "scenarios:write"}, scenarioHandler.CreateDraftFromIteration)
	v1.PUT("/tenants/:tenantId/scenarios/:scenarioId/iterations/:iterationId", platformauth.Policy{Capability: "scenarios:write"}, scenarioHandler.UpdateIteration)
	v1.POST("/tenants/:tenantId/scenarios/:scenarioId/iterations/:iterationId/commit", platformauth.Policy{Capability: "scenarios:publish", PrincipalType: platformauth.PrincipalUser}, publicationHandler.CommitIteration)
	v1.POST("/tenants/:tenantId/scenarios/:scenarioId/iterations/:iterationId/deactivate", platformauth.Policy{Capability: "scenarios:publish", PrincipalType: platformauth.PrincipalUser}, publicationHandler.DeactivateIteration)
	v1.GET("/tenants/:tenantId/scenarios/:scenarioId/publications", platformauth.Policy{Capability: "scenarios:read", PrincipalType: platformauth.PrincipalUser}, publicationHandler.ListPublications)
	v1.POST("/tenants/:tenantId/scenarios/:scenarioId/publications", platformauth.Policy{Capability: "scenarios:publish", PrincipalType: platformauth.PrincipalUser}, publicationHandler.ExecutePublicationAction)
	v1.GET("/tenants/:tenantId/scenarios/:scenarioId/publications/preparation", platformauth.Policy{Capability: "scenarios:read", PrincipalType: platformauth.PrincipalUser}, publicationHandler.GetPreparationStatus)
	v1.POST("/tenants/:tenantId/scenarios/:scenarioId/publications/preparation", platformauth.Policy{Capability: "scenarios:publish", PrincipalType: platformauth.PrincipalUser}, publicationHandler.StartPreparation)
	v1.GET("/tenants/:tenantId/scenarios/:scenarioId/iterations/:iterationId/rules", platformauth.Policy{Capability: "scenarios:read"}, ruleHandler.ListRules)
	v1.GET("/tenants/:tenantId/scenarios/:scenarioId/rule-groups", platformauth.Policy{Capability: "scenarios:read", PrincipalType: platformauth.PrincipalUser}, ruleHandler.ListRuleGroups)
	v1.POST("/tenants/:tenantId/scenarios/:scenarioId/iterations/:iterationId/rules", platformauth.Policy{Capability: "scenarios:write"}, ruleHandler.CreateRule)
	v1.PUT("/tenants/:tenantId/scenarios/:scenarioId/iterations/:iterationId/rules/:ruleId", platformauth.Policy{Capability: "scenarios:write", PrincipalType: platformauth.PrincipalUser}, ruleHandler.UpdateRule)
	v1.DELETE("/tenants/:tenantId/scenarios/:scenarioId/iterations/:iterationId/rules/:ruleId", platformauth.Policy{Capability: "scenarios:write", PrincipalType: platformauth.PrincipalUser}, ruleHandler.DeleteRule)
	v1.GET("/tenants/:tenantId/scenarios/:scenarioId/iterations/:iterationId/rules/:ruleId/ai-description", platformauth.Policy{Capability: "scenarios:read", PrincipalType: platformauth.PrincipalUser}, scenarioHandler.DescribeRuleWithAI)
	v1.POST("/tenants/:tenantId/scenarios/:scenarioId/iterations/:iterationId/validate", platformauth.Policy{Capability: "scenarios:write"}, validationHandler.ValidateIteration)
	v1.POST("/tenants/:tenantId/scenarios/:scenarioId/validate-formula", platformauth.Policy{Capability: "scenarios:write", PrincipalType: platformauth.PrincipalUser}, validationHandler.ValidateFormula)
	v1.POST("/tenants/:tenantId/scenarios/:scenarioId/evaluate", platformauth.Policy{Capability: "decisions:evaluate"}, decisionHandler.EvaluateScenario)
	v1.GET("/tenants/:tenantId/client-async-decision-executions/:executionId", platformauth.Policy{Capability: "decisions:evaluate", PrincipalType: platformauth.PrincipalClient}, executionHandler.GetClientAsyncDecisionExecution)
	v1.GET("/tenants/:tenantId/scenarios/:scenarioId/decisions", platformauth.Policy{Capability: "decisions:read"}, decisionHandler.ListDecisionsByScenario)
	v1.GET("/tenants/:tenantId/decisions/count", platformauth.Policy{Capability: "decisions:read"}, decisionHandler.CountDecisions)
	// Live dashboard decision activity (README "Live dashboard").
	if db != nil {
		registerDashboardRoutes(v1, handlers.DashboardHandler{Service: service.DashboardService{Reader: storepostgres.NewDashboardStore(db), Clock: systemClock{}}})
	} else if declareStubs {
		// The zero handler is never reached: routeUnavailable aborts first.
		registerDashboardRoutes(v1.Group("", routeUnavailable), handlers.DashboardHandler{})
	}
	v1.GET("/tenants/:tenantId/scenarios/:scenarioId/test-runs", platformauth.Policy{Capability: "scenarios:read", PrincipalType: platformauth.PrincipalUser}, testRunHandler.ListByScenario)
	v1.POST("/tenants/:tenantId/scenarios/:scenarioId/test-runs", platformauth.Policy{Capability: "scenarios:write", PrincipalType: platformauth.PrincipalUser}, testRunHandler.Create)
	v1.GET("/tenants/:tenantId/test-runs/:testRunId", platformauth.Policy{Capability: "scenarios:read", PrincipalType: platformauth.PrincipalUser}, testRunHandler.Get)
	v1.POST("/tenants/:tenantId/test-runs/:testRunId/cancel", platformauth.Policy{Capability: "scenarios:write", PrincipalType: platformauth.PrincipalUser}, testRunHandler.Cancel)
	v1.GET("/tenants/:tenantId/test-runs/:testRunId/decision-data-by-score", platformauth.Policy{Capability: "scenarios:read", PrincipalType: platformauth.PrincipalUser}, testRunHandler.DecisionSummaries)
	v1.GET("/tenants/:tenantId/test-runs/:testRunId/data-by-rule-execution", platformauth.Policy{Capability: "scenarios:read", PrincipalType: platformauth.PrincipalUser}, testRunHandler.RuleStats)
	v1.GET("/tenants/:tenantId/test-runs/:testRunId/outcome-changes", platformauth.Policy{Capability: "scenarios:read", PrincipalType: platformauth.PrincipalUser}, testRunHandler.OutcomeChanges)
	v1.GET("/tenants/:tenantId/test-runs/:testRunId/phantom-decisions/:phantomDecisionId/rule-executions", platformauth.Policy{Capability: "scenarios:read", PrincipalType: platformauth.PrincipalUser}, testRunHandler.PhantomRuleExecutions)
	v1.GET("/tenants/:tenantId/scenarios/:scenarioId/workflows", platformauth.Policy{Capability: "workflows:read", PrincipalType: platformauth.PrincipalUser}, workflowHandler.ListByScenario)
	v1.POST("/tenants/:tenantId/scenarios/:scenarioId/workflows", platformauth.Policy{Capability: "workflows:write", PrincipalType: platformauth.PrincipalUser}, workflowHandler.Create)
	v1.POST("/tenants/:tenantId/scenarios/:scenarioId/workflows/reorder", platformauth.Policy{Capability: "workflows:write", PrincipalType: platformauth.PrincipalUser}, workflowHandler.Reorder)
	v1.GET("/tenants/:tenantId/scenarios/:scenarioId/workflows/:workflowId", platformauth.Policy{Capability: "workflows:read", PrincipalType: platformauth.PrincipalUser}, workflowHandler.Get)
	v1.PUT("/tenants/:tenantId/scenarios/:scenarioId/workflows/:workflowId", platformauth.Policy{Capability: "workflows:write", PrincipalType: platformauth.PrincipalUser}, workflowHandler.Update)
	v1.DELETE("/tenants/:tenantId/scenarios/:scenarioId/workflows/:workflowId", platformauth.Policy{Capability: "workflows:write", PrincipalType: platformauth.PrincipalUser}, workflowHandler.Delete)
	v1.GET("/tenants/:tenantId/scenarios/:scenarioId/workflow-rules", platformauth.Policy{Capability: "workflows:read", PrincipalType: platformauth.PrincipalUser}, workflowRuleHandler.ListByScenario)
	v1.POST("/tenants/:tenantId/scenarios/:scenarioId/workflow-rules", platformauth.Policy{Capability: "workflows:write", PrincipalType: platformauth.PrincipalUser}, workflowRuleHandler.Create)
	v1.POST("/tenants/:tenantId/scenarios/:scenarioId/workflow-rules/reorder", platformauth.Policy{Capability: "workflows:write", PrincipalType: platformauth.PrincipalUser}, workflowRuleHandler.Reorder)
	v1.GET("/tenants/:tenantId/scenarios/:scenarioId/workflow-rules/:ruleId", platformauth.Policy{Capability: "workflows:read", PrincipalType: platformauth.PrincipalUser}, workflowRuleHandler.Get)
	v1.PUT("/tenants/:tenantId/scenarios/:scenarioId/workflow-rules/:ruleId", platformauth.Policy{Capability: "workflows:write", PrincipalType: platformauth.PrincipalUser}, workflowRuleHandler.Update)
	v1.DELETE("/tenants/:tenantId/scenarios/:scenarioId/workflow-rules/:ruleId", platformauth.Policy{Capability: "workflows:write", PrincipalType: platformauth.PrincipalUser}, workflowRuleHandler.Delete)
	v1.POST("/tenants/:tenantId/scenarios/:scenarioId/workflow-rules/:ruleId/conditions", platformauth.Policy{Capability: "workflows:write", PrincipalType: platformauth.PrincipalUser}, workflowRuleHandler.CreateCondition)
	v1.PUT("/tenants/:tenantId/scenarios/:scenarioId/workflow-rules/:ruleId/conditions/:conditionId", platformauth.Policy{Capability: "workflows:write", PrincipalType: platformauth.PrincipalUser}, workflowRuleHandler.UpdateCondition)
	v1.DELETE("/tenants/:tenantId/scenarios/:scenarioId/workflow-rules/:ruleId/conditions/:conditionId", platformauth.Policy{Capability: "workflows:write", PrincipalType: platformauth.PrincipalUser}, workflowRuleHandler.DeleteCondition)
	v1.POST("/tenants/:tenantId/scenarios/:scenarioId/workflow-rules/:ruleId/actions", platformauth.Policy{Capability: "workflows:write", PrincipalType: platformauth.PrincipalUser}, workflowRuleHandler.CreateAction)
	v1.PUT("/tenants/:tenantId/scenarios/:scenarioId/workflow-rules/:ruleId/actions/:actionId", platformauth.Policy{Capability: "workflows:write", PrincipalType: platformauth.PrincipalUser}, workflowRuleHandler.UpdateAction)
	v1.DELETE("/tenants/:tenantId/scenarios/:scenarioId/workflow-rules/:ruleId/actions/:actionId", platformauth.Policy{Capability: "workflows:write", PrincipalType: platformauth.PrincipalUser}, workflowRuleHandler.DeleteAction)
	v1.GET("/tenants/:tenantId/scenarios/:scenarioId/screening-configs", platformauth.Policy{Capability: "screening:read", PrincipalType: platformauth.PrincipalUser}, screeningHandler.ListConfigsByScenario)
	v1.POST("/tenants/:tenantId/scenarios/:scenarioId/screening-configs", platformauth.Policy{Capability: "screening:write", PrincipalType: platformauth.PrincipalUser}, screeningHandler.CreateConfig)
	v1.GET("/tenants/:tenantId/scenarios/:scenarioId/screening-configs/:configId", platformauth.Policy{Capability: "screening:read", PrincipalType: platformauth.PrincipalUser}, screeningHandler.GetConfig)
	v1.PUT("/tenants/:tenantId/scenarios/:scenarioId/screening-configs/:configId", platformauth.Policy{Capability: "screening:write", PrincipalType: platformauth.PrincipalUser}, screeningHandler.UpdateConfig)
	v1.DELETE("/tenants/:tenantId/scenarios/:scenarioId/screening-configs/:configId", platformauth.Policy{Capability: "screening:write", PrincipalType: platformauth.PrincipalUser}, screeningHandler.DeleteConfig)
	v1.GET("/tenants/:tenantId/scenarios/:scenarioId/scoring-configs", platformauth.Policy{Capability: "screening:read", PrincipalType: platformauth.PrincipalUser}, scoringHandler.ListConfigsByScenario)
	v1.POST("/tenants/:tenantId/scenarios/:scenarioId/scoring-configs", platformauth.Policy{Capability: "screening:write", PrincipalType: platformauth.PrincipalUser}, scoringHandler.CreateConfig)
	v1.GET("/tenants/:tenantId/scenarios/:scenarioId/scoring-configs/:configId", platformauth.Policy{Capability: "screening:read", PrincipalType: platformauth.PrincipalUser}, scoringHandler.GetConfig)
	v1.PUT("/tenants/:tenantId/scenarios/:scenarioId/scoring-configs/:configId", platformauth.Policy{Capability: "screening:write", PrincipalType: platformauth.PrincipalUser}, scoringHandler.UpdateConfig)
	v1.DELETE("/tenants/:tenantId/scenarios/:scenarioId/scoring-configs/:configId", platformauth.Policy{Capability: "screening:write", PrincipalType: platformauth.PrincipalUser}, scoringHandler.DeleteConfig)
	v1.GET("/tenants/:tenantId/scenarios/:scenarioId/rule-snoozes", platformauth.Policy{Capability: "scenarios:read", PrincipalType: platformauth.PrincipalUser}, snoozeHandler.ListActive)
	v1.POST("/tenants/:tenantId/scenarios/:scenarioId/rule-snoozes", platformauth.Policy{Capability: "scenarios:write", PrincipalType: platformauth.PrincipalUser}, snoozeHandler.Create)
	v1.GET("/tenants/:tenantId/scenarios/:scenarioId/recurring-schedule", platformauth.Policy{Capability: "scenarios:read", PrincipalType: platformauth.PrincipalUser}, executionHandler.GetRecurringSchedule)
	v1.PUT("/tenants/:tenantId/scenarios/:scenarioId/recurring-schedule", platformauth.Policy{Capability: "scenarios:write", PrincipalType: platformauth.PrincipalUser}, executionHandler.UpdateRecurringSchedule)
	v1.GET("/tenants/:tenantId/scenarios/:scenarioId/scheduled-executions", platformauth.Policy{Capability: "executions:read", PrincipalType: platformauth.PrincipalUser}, executionHandler.ListScheduledExecutionsByScenario)
	v1.GET("/tenants/:tenantId/scenarios/:scenarioId/scheduled-executions/status-summary", platformauth.Policy{Capability: "executions:read", PrincipalType: platformauth.PrincipalUser}, executionHandler.GetScheduledExecutionStatusSummary)
	v1.GET("/tenants/:tenantId/scenarios/:scenarioId/scheduled-executions/:executionId", platformauth.Policy{Capability: "executions:read", PrincipalType: platformauth.PrincipalUser}, executionHandler.GetScheduledExecution)
	v1.POST("/tenants/:tenantId/scenarios/:scenarioId/scheduled-executions/:executionId/retry", platformauth.Policy{Capability: "executions:manage", PrincipalType: platformauth.PrincipalUser}, executionHandler.RetryScheduledExecution)
	v1.POST("/tenants/:tenantId/scenarios/:scenarioId/scheduled-executions", platformauth.Policy{Capability: "executions:manage", PrincipalType: platformauth.PrincipalUser}, executionHandler.CreateScheduledExecution)
	v1.GET("/tenants/:tenantId/platform/custom-lists", platformauth.Policy{Capability: "lists:read", PrincipalType: platformauth.PrincipalUser}, platformHandler.ListCustomLists)
	v1.POST("/tenants/:tenantId/platform/custom-lists", platformauth.Policy{Capability: "lists:write", PrincipalType: platformauth.PrincipalUser}, platformHandler.CreateCustomList)
	v1.GET("/tenants/:tenantId/platform/custom-lists/:listId", platformauth.Policy{Capability: "lists:read", PrincipalType: platformauth.PrincipalUser}, platformHandler.GetCustomList)
	v1.PUT("/tenants/:tenantId/platform/custom-lists/:listId", platformauth.Policy{Capability: "lists:write", PrincipalType: platformauth.PrincipalUser}, platformHandler.UpdateCustomList)
	v1.DELETE("/tenants/:tenantId/platform/custom-lists/:listId", platformauth.Policy{Capability: "lists:write", PrincipalType: platformauth.PrincipalUser}, platformHandler.DeleteCustomList)
	v1.GET("/tenants/:tenantId/platform/custom-lists/:listId/entries", platformauth.Policy{Capability: "lists:read", PrincipalType: platformauth.PrincipalUser}, platformHandler.ListCustomListEntries)
	v1.POST("/tenants/:tenantId/platform/custom-lists/:listId/entries", platformauth.Policy{Capability: "lists:write", PrincipalType: platformauth.PrincipalUser}, platformHandler.CreateCustomListEntry)
	v1.POST("/tenants/:tenantId/platform/custom-lists/:listId/entries/import", platformauth.Policy{Capability: "lists:write", PrincipalType: platformauth.PrincipalUser}, platformHandler.ImportCustomListEntries)
	v1.PUT("/tenants/:tenantId/platform/custom-lists/:listId/entries/:entryId", platformauth.Policy{Capability: "lists:write", PrincipalType: platformauth.PrincipalUser}, platformHandler.UpdateCustomListEntry)
	v1.DELETE("/tenants/:tenantId/platform/custom-lists/:listId/entries/:entryId", platformauth.Policy{Capability: "lists:write", PrincipalType: platformauth.PrincipalUser}, platformHandler.DeleteCustomListEntry)
	v1.GET("/tenants/:tenantId/platform/custom-list-entries", platformauth.Policy{Capability: "scenarios:read", PrincipalType: platformauth.PrincipalUser}, platformHandler.ListCustomListEntries)
	v1.GET("/tenants/:tenantId/platform/record-tags", platformauth.Policy{Capability: "lists:read", PrincipalType: platformauth.PrincipalUser}, platformHandler.ListRecordTags)
	v1.POST("/tenants/:tenantId/platform/record-tags", platformauth.Policy{Capability: "lists:write", PrincipalType: platformauth.PrincipalUser}, platformHandler.CreateRecordTag)
	v1.POST("/tenants/:tenantId/platform/risk-snapshots", platformauth.Policy{Capability: "lists:write", PrincipalType: platformauth.PrincipalUser}, platformHandler.CreateRiskSnapshot)
	v1.GET("/tenants/:tenantId/platform/ip-flags", platformauth.Policy{Capability: "lists:read", PrincipalType: platformauth.PrincipalUser}, platformHandler.ListIPFlags)
	v1.POST("/tenants/:tenantId/platform/ip-flags", platformauth.Policy{Capability: "lists:write", PrincipalType: platformauth.PrincipalUser}, platformHandler.CreateIPFlag)
	// The analyst training-exclusion API needs its dedicated capabilities in the
	// shared catalog. Until platform-auth registers them it is not served (a
	// route with an unregistered capability cannot be declared); system-source
	// exclusions are written regardless.
	if service.TrainingExclusionCapabilitiesRegistered() {
		v1.GET("/tenants/:tenantId/training-exclusions", platformauth.Policy{Capability: service.CapabilityTrainingExclusionsRead, PrincipalType: platformauth.PrincipalUser}, trainingExclusionHandler.List)
		v1.POST("/tenants/:tenantId/training-exclusions", platformauth.Policy{Capability: service.CapabilityTrainingExclusionsWrite, PrincipalType: platformauth.PrincipalUser}, trainingExclusionHandler.ExcludeRecord)
		v1.POST("/tenants/:tenantId/training-exclusions/account-periods", platformauth.Policy{Capability: service.CapabilityTrainingExclusionsWrite, PrincipalType: platformauth.PrincipalUser}, trainingExclusionHandler.ExcludeAccountPeriod)
		v1.POST("/tenants/:tenantId/training-exclusions/backfills", platformauth.Policy{Capability: service.CapabilityTrainingExclusionsWrite, PrincipalType: platformauth.PrincipalUser}, trainingExclusionHandler.StartBackfill)
		v1.GET("/tenants/:tenantId/training-exclusions/backfills", platformauth.Policy{Capability: service.CapabilityTrainingExclusionsRead, PrincipalType: platformauth.PrincipalUser}, trainingExclusionHandler.ListBackfills)
		v1.GET("/tenants/:tenantId/training-exclusions/backfills/:backfillId", platformauth.Policy{Capability: service.CapabilityTrainingExclusionsRead, PrincipalType: platformauth.PrincipalUser}, trainingExclusionHandler.GetBackfill)
		v1.GET("/tenants/:tenantId/training-exclusions/:exclusionId", platformauth.Policy{Capability: service.CapabilityTrainingExclusionsRead, PrincipalType: platformauth.PrincipalUser}, trainingExclusionHandler.Get)
		v1.POST("/tenants/:tenantId/training-exclusions/:exclusionId/reverse", platformauth.Policy{Capability: service.CapabilityTrainingExclusionsWrite, PrincipalType: platformauth.PrincipalUser}, trainingExclusionHandler.Reverse)
	} else {
		logger.Warn("training exclusion API not served: capabilities are not registered in the platform-auth catalog",
			"capabilities", []string{service.CapabilityTrainingExclusionsRead, service.CapabilityTrainingExclusionsWrite})
	}
	if db != nil && service.AnomalyCapabilitiesRegistered() {
		registerAnomalyRoutes(v1, router.Group("/internal"), handlers.AnomalyHandler{Service: anomalyService})
	} else if declareStubs && service.AnomalyCapabilitiesRegistered() {
		// The zero handler is never reached: routeUnavailable aborts first.
		registerAnomalyRoutes(v1.Group("", routeUnavailable), router.Group("/internal", routeUnavailable), handlers.AnomalyHandler{})
	} else if db != nil {
		logger.Warn("anomaly registry API not served: capabilities are not registered in the platform-auth catalog",
			"capabilities", []string{service.CapabilityAnomalyModelsRead, service.CapabilityAnomalyModelsWrite, service.CapabilityAnomalyModelsApprove, service.CapabilityAnomalyModelsSubmit})
	}
	var monitorService service.MonitorService
	if db != nil {
		monitorSource := storepostgres.NewMonitorSourceReader(db)
		monitorService = service.MonitorService{Tx: txManager, Store: storepostgres.NewMonitorStore(db), Source: monitorSource, IDs: uuidGenerator{},
			Clock: systemClock{}, Evaluator: service.MonitorWindowEvaluator{Source: monitorSource},
			DecisionCountBackfill: cfg.MonitorDecisionCountBackfill, DecisionCountLag: cfg.MonitorDecisionCountLag,
			Inboxes: storepostgres.NewMonitorInboxReader(db), Replays: monitorReplayEnqueuer, ReplayConfig: cfg.MonitorReplay,
			Metrics: monitorMetrics}
	}
	if db != nil && service.MonitorCapabilitiesRegistered() {
		registerMonitorRoutes(v1, handlers.MonitorHandler{Service: monitorService})
	} else if declareStubs && service.MonitorCapabilitiesRegistered() {
		// The zero handler is never reached: routeUnavailable aborts first.
		registerMonitorRoutes(v1.Group("", routeUnavailable), handlers.MonitorHandler{})
	} else if db != nil {
		logger.Warn("monitor API not served: capabilities are not registered in the platform-auth catalog",
			"capabilities", []string{service.CapabilityMonitorsRead, service.CapabilityMonitorsWrite})
	}
	// Rule performance from case outcomes (README "Rule performance").
	if db != nil {
		registerRulePerformanceRoutes(v1, handlers.RulePerformanceHandler{Service: service.RulePerformanceService{
			Replica: cfg.ReportSnapshot, Reader: storepostgres.RulePerformanceStore{DB: db}, Clock: systemClock{}}})
	} else if declareStubs {
		registerRulePerformanceRoutes(v1.Group("", routeUnavailable), handlers.RulePerformanceHandler{})
	}
	v1.GET("/tenants/:tenantId/decisions/:decisionId", platformauth.Policy{Capability: "decisions:read"}, decisionHandler.GetDecision)
	v1.GET("/tenants/:tenantId/decisions", platformauth.Policy{Capability: "decisions:read"}, decisionHandler.ListDecisions)
	v1.POST("/tenants/:tenantId/decisions", platformauth.Policy{Capability: "decisions:evaluate"}, decisionHandler.CreateDecision)
	v1.POST("/tenants/:tenantId/decisions/all", platformauth.Policy{Capability: "decisions:evaluate"}, decisionHandler.CreateAllDecisions)
	v1.GET("/tenants/:tenantId/decisions/:decisionId/workflow-executions", platformauth.Policy{Capability: "executions:read", PrincipalType: platformauth.PrincipalUser}, workflowHandler.ListByDecision)
	v1.GET("/tenants/:tenantId/decisions/:decisionId/screening-executions", platformauth.Policy{Capability: "executions:read", PrincipalType: platformauth.PrincipalUser}, screeningHandler.ListExecutionsByDecision)
	v1.GET("/tenants/:tenantId/screening-executions/:executionId", platformauth.Policy{Capability: "executions:read", PrincipalType: platformauth.PrincipalUser}, screeningHandler.GetExecution)
	v1.POST("/tenants/:tenantId/screening-executions/:executionId/status", platformauth.Policy{Capability: "executions:manage", PrincipalType: platformauth.PrincipalUser}, screeningHandler.UpdateExecutionStatus)
	v1.POST("/tenants/:tenantId/screening-executions/:executionId/retry", platformauth.Policy{Capability: "executions:manage", PrincipalType: platformauth.PrincipalUser}, screeningHandler.RetryExecution)
	v1.GET("/tenants/:tenantId/decisions/:decisionId/scoring-requests", platformauth.Policy{Capability: "executions:read", PrincipalType: platformauth.PrincipalUser}, scoringHandler.ListRequestsByDecision)
	v1.GET("/tenants/:tenantId/scoring-requests/:requestId", platformauth.Policy{Capability: "executions:read", PrincipalType: platformauth.PrincipalUser}, scoringHandler.GetRequest)
	v1.POST("/tenants/:tenantId/scoring-requests/:requestId/status", platformauth.Policy{Capability: "executions:manage", PrincipalType: platformauth.PrincipalUser}, scoringHandler.UpdateRequestStatus)
	v1.POST("/tenants/:tenantId/scoring-requests/:requestId/retry", platformauth.Policy{Capability: "executions:manage", PrincipalType: platformauth.PrincipalUser}, scoringHandler.RetryRequest)
	v1.GET("/tenants/:tenantId/outbox-events", platformauth.Policy{Capability: "executions:read", PrincipalType: platformauth.PrincipalUser}, outboxHandler.ListByTenant)
	v1.GET("/tenants/:tenantId/async-decision-executions", platformauth.Policy{Capability: "executions:read", PrincipalType: platformauth.PrincipalUser}, executionHandler.ListAsyncDecisionExecutionsByTenant)
	v1.GET("/tenants/:tenantId/async-decision-executions/status-summary", platformauth.Policy{Capability: "executions:read", PrincipalType: platformauth.PrincipalUser}, executionHandler.GetAsyncDecisionExecutionStatusSummary)
	v1.GET("/tenants/:tenantId/async-decision-executions/:executionId", platformauth.Policy{Capability: "executions:read", PrincipalType: platformauth.PrincipalUser}, executionHandler.GetAsyncDecisionExecution)
	v1.POST("/tenants/:tenantId/async-decision-executions/:executionId/retry", platformauth.Policy{Capability: "executions:manage", PrincipalType: platformauth.PrincipalUser}, executionHandler.RetryAsyncDecisionExecution)
	v1.POST("/tenants/:tenantId/async-decision-executions", platformauth.Policy{Capability: "executions:manage", PrincipalType: platformauth.PrincipalUser}, executionHandler.CreateAsyncDecisionExecution)
	v1.POST("/tenants/:tenantId/test-runs/:testRunId/evaluate", platformauth.Policy{Capability: "scenarios:write", PrincipalType: platformauth.PrincipalUser}, testRunHandler.Evaluate)
	v1.POST("/tenants/:tenantId/ingestion-events/record-ingested", platformauth.Policy{Capability: "ingestion:events", PrincipalType: platformauth.PrincipalService, BodyTenant: true}, decisionHandler.HandleRecordIngested)

	internal := router.Group("/internal")
	internal.POST("/screening-status-updates", platformauth.Policy{Capability: "screening:callback", PrincipalType: platformauth.PrincipalService, BodyTenant: true}, internalScreeningHandler.UpdateStatus)
	caseTrainingState := service.CaseTrainingStateService{IDs: uuidGenerator{}, Clock: systemClock{}}
	if db != nil {
		caseTrainingState.Store = storepostgres.CaseTrainingStateRepository{DB: db}
	}
	registerCaseTrainingStateRoute(internal, handlers.CaseTrainingStateHandler{Service: caseTrainingState})

	router.GET("/v1/tenants/:tenantId/cases/:caseId/evidence/decisions/:decisionId", platformauth.Policy{Capability: "cases:read", PrincipalType: platformauth.PrincipalUser}, platformauth.CaseEvidence(db, "core", "decisionId", decisionHandler.GetDecision))
	router.GET("/v1/tenants/:tenantId/cases/:caseId/evidence/monitor-signals/:signalId", platformauth.Policy{Capability: "cases:read", PrincipalType: platformauth.PrincipalUser}, platformauth.CaseEvidence(db, "monitor", "signalId", handlers.MonitorHandler{Service: monitorService}.GetCaseSignalEvidence))

	if err := router.ValidateCoverage(); err != nil {
		panic(err)
	}
	if cfg.PolicyObserver != nil {
		cfg.PolicyObserver(router.Inventory())
	}
	return engine
}

// registerCaseTrainingStateRoute declares the receiver of case-manager's
// training-state callback (case-manager-service TRAINING_STATE_CONTRACT.md):
// service principals only, with the dedicated capability, and the body
// tenant_id bound to the token tenant before the handler runs.
func registerCaseTrainingStateRoute(internal *platformauth.RouteGroup, handler handlers.CaseTrainingStateHandler) {
	internal.POST("/case-training-state", platformauth.Policy{
		Capability:    service.CapabilityTrainingExclusionsCaseEvents,
		PrincipalType: platformauth.PrincipalService,
		BodyTenant:    true,
	}, handler.Receive)
}

// registerWorkflowAuthoringRoutes declares the gateway-facing workflow
// authoring API (human principals only).
func registerWorkflowAuthoringRoutes(router *platformauth.Router, handle gin.HandlerFunc) {
	group := router.Group("/internal/workflow-authoring")
	group.GET("/tenants/:tenantId/scenarios/:scenarioId", platformauth.Policy{Capability: "workflows:read", PrincipalType: platformauth.PrincipalUser}, handle)
	group.PUT("/tenants/:tenantId/scenarios/:scenarioId/rules/:ruleId", platformauth.Policy{Capability: "workflows:write", PrincipalType: platformauth.PrincipalUser}, handle)
	group.DELETE("/tenants/:tenantId/scenarios/:scenarioId/rules/:ruleId", platformauth.Policy{Capability: "workflows:write", PrincipalType: platformauth.PrincipalUser}, handle)
}

// registerScreeningAuthoringRoutes declares the gateway-facing screening
// authoring and decision-screening read API (human principals only).
func registerScreeningAuthoringRoutes(router *platformauth.Router, author, listScreenings gin.HandlerFunc) {
	group := router.Group("/internal/screening-authoring")
	group.GET("/tenants/:tenantId/scenarios/:scenarioId", platformauth.Policy{Capability: "screening:read", PrincipalType: platformauth.PrincipalUser}, author)
	group.PUT("/tenants/:tenantId/scenarios/:scenarioId/configs/:configId", platformauth.Policy{Capability: "screening:write", PrincipalType: platformauth.PrincipalUser}, author)
	group.GET("/tenants/:tenantId/decisions/:decisionId/screenings", platformauth.Policy{Capability: "screening:read", PrincipalType: platformauth.PrincipalUser}, listScreenings)
}

// registerDashboardRoutes declares the live dashboard's decision activity
// (human principals with decisions:read). Monitor signal counts are served
// by GET .../monitor-signals/summary (monitors:read); open cases by
// case-manager.
func registerDashboardRoutes(v1 *platformauth.RouteGroup, h handlers.DashboardHandler) {
	v1.GET("/tenants/:tenantId/dashboard/decision-activity", platformauth.Policy{Capability: service.CapabilityDecisionsRead, PrincipalType: platformauth.PrincipalUser}, h.DecisionActivity)
}

// registerMonitorRoutes declares the monitor API (human principals only).
func registerMonitorRoutes(v1 *platformauth.RouteGroup, h handlers.MonitorHandler) {
	read := platformauth.Policy{Capability: service.CapabilityMonitorsRead, PrincipalType: platformauth.PrincipalUser}
	write := platformauth.Policy{Capability: service.CapabilityMonitorsWrite, PrincipalType: platformauth.PrincipalUser}
	base := "/tenants/:tenantId"
	v1.GET(base+"/monitors", read, h.List)
	v1.POST(base+"/monitors", write, h.Create)
	v1.POST(base+"/monitors/dry-run", write, h.DryRun)
	v1.GET(base+"/monitors/:monitorId", read, h.Get)
	v1.PUT(base+"/monitors/:monitorId", write, h.Update)
	v1.DELETE(base+"/monitors/:monitorId", write, h.Archive)
	v1.POST(base+"/monitors/:monitorId/enable", write, h.Enable)
	v1.POST(base+"/monitors/:monitorId/disable", write, h.Disable)
	v1.POST(base+"/monitors/:monitorId/deliveries/redrive", write, h.RedriveMonitorDeliveries)
	// A replay of the saved spec needs monitors:read; one with a proposed
	// spec needs monitors:write (checked by the service).
	v1.POST(base+"/monitors/:monitorId/replay", read, h.Replay)
	v1.GET(base+"/monitor-replays", read, h.ListReplays)
	v1.GET(base+"/monitor-replays/:jobId", read, h.GetReplay)
	v1.GET(base+"/monitor-replays/:jobId/events", read, h.ListReplayEvents)
	v1.GET(base+"/monitor-replays/:jobId/windows", read, h.ListReplayWindows)
	v1.POST(base+"/monitor-replays/:jobId/cancel", read, h.CancelReplay)
	v1.GET(base+"/monitors/:monitorId/evaluations", read, h.ListEvaluations)
	v1.GET(base+"/monitors/:monitorId/signals", read, h.ListMonitorSignals)
	v1.GET(base+"/monitor-signals", read, h.ListTenantSignals)
	v1.GET(base+"/monitor-signals/summary", read, h.SignalSummary)
	v1.GET(base+"/monitor-signals/:signalId", read, h.GetSignal)
	v1.POST(base+"/monitor-signals/:signalId/deliveries/redrive", write, h.RedriveSignalDeliveries)
	v1.GET(base+"/monitor-sources", read, h.Sources)
}

// registerAnomalyRoutes declares the anomaly registry API: human routes under
// /v1 (read, write, approve) and the trainer's artifact submission under
// /internal (service principals with anomaly-models:submit only).
func registerAnomalyRoutes(v1, internal *platformauth.RouteGroup, h handlers.AnomalyHandler) {
	read := platformauth.Policy{Capability: service.CapabilityAnomalyModelsRead, PrincipalType: platformauth.PrincipalUser}
	write := platformauth.Policy{Capability: service.CapabilityAnomalyModelsWrite, PrincipalType: platformauth.PrincipalUser}
	approve := platformauth.Policy{Capability: service.CapabilityAnomalyModelsApprove, PrincipalType: platformauth.PrincipalUser}
	base := "/tenants/:tenantId/anomaly"
	v1.GET(base+"/feature-sets", read, h.ListFeatureSets)
	v1.GET(base+"/feature-sets/:featureSetId", read, h.GetFeatureSet)
	v1.PATCH(base+"/feature-sets/:featureSetId", write, h.UpdateFeatureSet)
	v1.GET(base+"/feature-sets/:featureSetId/events", read, h.ListFeatureSetEvents)
	v1.GET(base+"/feature-sets/:featureSetId/versions", read, h.ListFeatureSetVersions)
	v1.POST(base+"/feature-set-versions", write, h.CreateFeatureSetVersion)
	v1.GET(base+"/feature-set-versions/:versionId", read, h.GetFeatureSetVersion)
	v1.POST(base+"/feature-set-versions/:versionId/status", write, h.SetFeatureSetVersionStatus)
	v1.POST(base+"/feature-set-versions/:versionId/bindings", write, h.BindFeatureSetVersion)
	v1.GET(base+"/feature-set-versions/:versionId/models", read, h.ListModels)
	v1.GET(base+"/models/:modelId", read, h.GetModel)
	v1.POST(base+"/models/:modelId/status", approve, h.SetModelStatus)
	v1.GET(base+"/aliases", read, h.ListAliases)
	v1.POST(base+"/aliases", write, h.CreateAlias)
	v1.GET(base+"/aliases/:aliasName", read, h.GetAlias)
	v1.GET(base+"/aliases/:aliasName/events", read, h.ListAliasEvents)
	v1.POST(base+"/aliases/:aliasName/activate", approve, h.ActivateAlias)
	v1.POST(base+"/aliases/:aliasName/rollback", approve, h.RollbackAlias)
	v1.POST(base+"/aliases/:aliasName/deactivate", approve, h.DeactivateAlias)
	v1.GET(base+"/signals", read, h.ListSignals)
	v1.POST(base+"/signals/:signalId/resolve", write, h.ResolveSignal)

	// Phase 5: training, shadow and approval.
	v1.GET(base+"/training-settings", read, h.GetTenantTrainingSettings)
	v1.PUT(base+"/training-settings", write, h.PutTenantTrainingSettings)
	v1.GET(base+"/feature-sets/:featureSetId/training-settings", read, h.GetFeatureSetTrainingSettings)
	v1.PUT(base+"/feature-sets/:featureSetId/training-settings", write, h.PutFeatureSetTrainingSettings)
	v1.POST(base+"/aliases/:aliasName/training-source", write, h.SetAliasTrainingSource)
	v1.GET(base+"/aliases/:aliasName/candidates", read, h.ListAliasCandidates)
	v1.GET(base+"/aliases/:aliasName/approvals", read, h.ListAliasApprovals)
	v1.GET(base+"/approvals", read, h.ListOpenApprovals)
	v1.GET(base+"/approvals/:approvalId", read, h.GetApproval)
	v1.POST(base+"/approvals/:approvalId/approve", approve, h.ApproveCandidate)
	v1.POST(base+"/approvals/:approvalId/reject", approve, h.RejectCandidate)
	v1.GET(base+"/models/:modelId/comparison", read, h.GetCandidateComparison)
	// The disagreement sample names decisions: the service also requires
	// decisions:read.
	v1.GET(base+"/models/:modelId/comparison/disagreements", read, h.ListComparisonDisagreements)
	v1.GET(base+"/feature-set-versions/:versionId/training-requests", read, h.ListTrainingRequests)
	v1.GET(base+"/training-requests/:requestId", read, h.GetTrainingRequest)
	v1.POST(base+"/feature-set-versions/:versionId/backfills", write, h.CreateBackfill)
	v1.GET(base+"/feature-set-versions/:versionId/backfills", read, h.ListBackfills)
	v1.GET(base+"/backfills/:backfillId", read, h.GetBackfill)

	trainer := platformauth.Policy{Capability: service.CapabilityAnomalyModelsSubmit, PrincipalType: platformauth.PrincipalService}
	internal.PUT("/anomaly/tenants/:tenantId/models/:submissionId", trainer, h.SubmitModel)
	internal.GET("/anomaly/tenants/:tenantId/models/:submissionId", trainer, h.GetSubmission)
	internal.POST("/anomaly/tenants/:tenantId/training-requests/claim", trainer, h.ClaimTrainingRequest)
	internal.POST("/anomaly/tenants/:tenantId/training-requests/:requestId/heartbeat", trainer, h.HeartbeatTrainingRequest)
	internal.POST("/anomaly/tenants/:tenantId/training-requests/:requestId/complete", trainer, h.CompleteTrainingRequest)
}

func max(a, b int) int {
	if a > b {
		return a
	}
	return b
}

// registerRulePerformanceRoutes declares the rule performance reads: human
// principals with scenarios:read on the route; the service also requires
// decisions:read (the response aggregates decisions and their case outcomes).
func registerRulePerformanceRoutes(v1 *platformauth.RouteGroup, h handlers.RulePerformanceHandler) {
	policy := platformauth.Policy{Capability: service.CapabilityRulePerformanceScenarios, PrincipalType: platformauth.PrincipalUser}
	v1.GET("/tenants/:tenantId/scenarios/:scenarioId/rule-performance", policy, h.Scenario)
	v1.GET("/tenants/:tenantId/scenarios/:scenarioId/rule-performance/:ruleId", policy, h.Rule)
}
