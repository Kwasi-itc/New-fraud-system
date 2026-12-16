package app

import (
	"fmt"
	"github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/service"
	"github.com/Kwasi-itc/New-fraud-system/backend/screening-service/lookup"
	"os"
	"sort"
	"strconv"
	"strings"
	"time"
)

type Config struct {
	ProviderTransport       *lookup.Transport
	InternalScreeningPolicy service.InlinePolicy
	NameRecognitionURL      string
	NameRecognitionToken    string

	Port                 string
	DatabaseURL          string
	ReportingDatabaseURL string
	ReportingMaxConns    int
	DatabaseMaxConns     int
	DatabaseMinConns     int
	DatabaseTiming       bool
	DataModelServiceURL  string
	IngestionServiceURL  string
	GeoIPMMDBPath        string
	GeoIPLocale          string
	// GeoIPASNMMDBPath is an optional second MMDB file (GeoLite2-ASN record
	// layout) used by IPASN and IPASOrg.
	GeoIPASNMMDBPath   string
	TenantDataReadMode string

	ServiceAllowedOrigins               []string
	WorkflowActionURL                   string
	ScreeningServiceURL                 string
	ScreeningProviderURL                string
	ScoringProviderURL                  string
	OutboxPublisherURL                  string
	LogLevel                            string
	GinMode                             string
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
	WorkerMode                          string
	WorkerTasks                         []string
	WorkerTaskPriorities                map[string]int
	ScheduledExecutionMaxAttempts       int
	ScheduledExecutionRetryBackoff      time.Duration
	ScheduledExecutionQueueName         string
	ScheduledExecutionQueueWorkers      int
	AsyncExecutionMaxAttempts           int
	AsyncExecutionRetryBackoff          time.Duration
	AsyncExecutionDefaultWaitWindow     time.Duration
	AsyncExecutionMaxWaitWindow         time.Duration
	AsyncExecutionCallbackTimeout       time.Duration
	AsyncExecutionCallbackMaxAttempts   int
	AsyncExecutionQueueName             string
	AsyncExecutionQueueWorkers          int
	AsyncExecutionCallbackQueueName     string
	AsyncExecutionCallbackQueueWorkers  int
	AsyncExecutionCallbackSigningSecret string
	WorkflowDispatchQueueName           string
	WorkflowDispatchQueueWorkers        int
	ScreeningDispatchQueueName          string
	ScreeningDispatchQueueWorkers       int
	ScoringDispatchQueueName            string
	ScoringDispatchQueueWorkers         int
	OutboxQueueName                     string
	OutboxQueueWorkers                  int
	WorkerPollInterval                  time.Duration
	RiverFetchCooldown                  time.Duration
	RiverFetchPollInterval              time.Duration
	WorkerBatchLimit                    int
	// Risk-state prune (expired core.risk_signals and custom list entries).
	RiskStatePruneInterval    time.Duration
	RiskStatePruneBatchSize   int
	RiskStatePruneMaxBatches  int
	RiskStateExpiredRetention time.Duration
	RiskStatePruneQueueName   string
	// Test-run retention (core.test_runs and their phantom decisions,
	// evaluation trees and comparisons). The job runs on the risk-state
	// prune queue (one maintenance worker; no extra connection).
	TestRunRetention       time.Duration
	TestRunPruneInterval   time.Duration
	TestRunPruneBatchSize  int
	TestRunPruneMaxBatches int
	// Training-exclusion sequencer (publishes core.training_exclusions to the
	// change feed read through core.training_exclusions_v1).
	TrainingExclusionSequenceInterval   time.Duration
	TrainingExclusionSequenceBatchSize  int
	TrainingExclusionSequenceMaxBatches int
	TrainingExclusionSequenceQueueName  string

	// Training-exclusion backfill (README "Training exclusions").
	TrainingExclusionBackfillQueueName        string
	TrainingExclusionBackfillBatchSize        int
	TrainingExclusionBackfillMaxBatchesPerRun int
	TrainingExclusionBackfillPause            time.Duration
	TrainingExclusionBackfillMaxAttempts      int
	// Anomaly model registry (in-memory snapshot refresh) and feature-log
	// partition maintenance.
	AnomalyRegistryPollInterval    time.Duration
	AnomalyFeatureLogRetentionDays int
	AnomalyFeatureLogPremakeDays   int
	AnomalyPartitionInterval       time.Duration
	AnomalyPartitionQueueName      string
	// Phase 5: shadow scoring, training schedule, candidate gate and the
	// approximate backfill.
	AnomalyShadowScoringEnabled     bool
	AnomalyShadowBuffer             int
	AnomalyShadowRetentionDays      int
	AnomalyTrainingScheduleInterval time.Duration
	AnomalyGateInterval             time.Duration
	AnomalyPromotionQueueName       string
	AnomalyBackfillInterval         time.Duration
	AnomalyBackfillBatchSize        int
	AnomalyBackfillQueueName        string
	// Phase 6: monitors.
	Monitor MonitorConfig
	// Live dashboard decision rollup (dashboard_config.go).
	Dashboard DashboardConfig
	// Rule performance rollup (rule_performance_config.go).
	RulePerformance RulePerformanceConfig
}

const maxRuleEvaluationConcurrency = 64
const maxScenarioEvaluationConcurrency = 32
const maxAggregateRemoteConcurrencyLimit = 128

var supportedWorkerTasks = map[string]struct{}{
	"scheduled":          {},
	"async":              {},
	"workflow_dispatch":  {},
	"screening_dispatch": {},
	"scoring_dispatch":   {},
	"outbox":             {},
}

var defaultWorkerTaskPriorities = map[string]int{
	"async":              10,
	"scheduled":          20,
	"workflow_dispatch":  30,
	"screening_dispatch": 40,
	"scoring_dispatch":   50,
	"outbox":             60,
}

func LoadConfig() (Config, error) {
	loadDotEnvIfPresent()
	inlineEnabled, err := strconv.ParseBool(getEnv("INTERNAL_SCREENING_INLINE_ENABLED", "false"))
	if err != nil {
		return Config{}, fmt.Errorf("INTERNAL_SCREENING_INLINE_ENABLED must be true or false")
	}
	inlineTimeout, err := getEnvDuration("INTERNAL_SCREENING_TIMEOUT", time.Second)
	if err != nil {
		return Config{}, err
	}
	inlinePolicy := service.InlinePolicy{Enabled: inlineEnabled, Failure: os.Getenv("INTERNAL_SCREENING_FAILURE_POLICY"), Timeout: inlineTimeout}
	if err = inlinePolicy.Validate(); err != nil {
		return Config{}, err
	}

	httpClientTimeout, err := getEnvDuration("HTTP_CLIENT_TIMEOUT", 10*time.Second)
	if err != nil {
		return Config{}, err
	}
	workerPollInterval, err := getEnvDuration("WORKER_POLL_INTERVAL", 15*time.Second)
	if err != nil {
		return Config{}, err
	}
	riverCooldown, err := getEnvDuration("RIVER_FETCH_COOLDOWN", 100*time.Millisecond)
	if err != nil {
		return Config{}, err
	}
	riverPoll, err := getEnvDuration("RIVER_FETCH_POLL_INTERVAL", time.Second)
	if err != nil {
		return Config{}, err
	}
	scheduledExecutionRetryBackoff, err := getEnvDuration("SCHEDULED_EXECUTION_RETRY_BACKOFF", 30*time.Second)
	if err != nil {
		return Config{}, err
	}
	asyncExecutionRetryBackoff, err := getEnvDuration("ASYNC_EXECUTION_RETRY_BACKOFF", 30*time.Second)
	if err != nil {
		return Config{}, err
	}
	asyncExecutionDefaultWaitWindow, err := getEnvDuration("ASYNC_EXECUTION_DEFAULT_WAIT_WINDOW", 300*time.Millisecond)
	if err != nil {
		return Config{}, err
	}
	asyncExecutionMaxWaitWindow, err := getEnvDuration("ASYNC_EXECUTION_MAX_WAIT_WINDOW", time.Second)
	if err != nil {
		return Config{}, err
	}
	asyncExecutionCallbackTimeout, err := getEnvDuration("ASYNC_EXECUTION_CALLBACK_TIMEOUT", 5*time.Second)
	if err != nil {
		return Config{}, err
	}
	asyncExecutionCallbackMaxAttempts, err := getEnvInt("ASYNC_EXECUTION_CALLBACK_MAX_ATTEMPTS", 5)
	if err != nil {
		return Config{}, err
	}
	workerBatchLimit, err := getEnvInt("WORKER_BATCH_LIMIT", 100)
	if err != nil {
		return Config{}, err
	}
	scheduledExecutionMaxAttempts, err := getEnvInt("SCHEDULED_EXECUTION_MAX_ATTEMPTS", 3)
	if err != nil {
		return Config{}, err
	}
	asyncExecutionMaxAttempts, err := getEnvInt("ASYNC_EXECUTION_MAX_ATTEMPTS", 3)
	if err != nil {
		return Config{}, err
	}
	scheduledExecutionQueueWorkers, err := getEnvInt("SCHEDULED_EXECUTION_QUEUE_WORKERS", 4)
	if err != nil {
		return Config{}, err
	}
	asyncExecutionQueueWorkers, err := getEnvInt("ASYNC_EXECUTION_QUEUE_WORKERS", 4)
	if err != nil {
		return Config{}, err
	}
	asyncExecutionCallbackQueueWorkers, err := getEnvInt("ASYNC_EXECUTION_CALLBACK_QUEUE_WORKERS", 2)
	if err != nil {
		return Config{}, err
	}
	workflowDispatchQueueWorkers, err := getEnvInt("WORKFLOW_DISPATCH_QUEUE_WORKERS", 4)
	if err != nil {
		return Config{}, err
	}
	screeningDispatchQueueWorkers, err := getEnvInt("SCREENING_DISPATCH_QUEUE_WORKERS", 4)
	if err != nil {
		return Config{}, err
	}
	scoringDispatchQueueWorkers, err := getEnvInt("SCORING_DISPATCH_QUEUE_WORKERS", 4)
	if err != nil {
		return Config{}, err
	}
	outboxQueueWorkers, err := getEnvInt("OUTBOX_QUEUE_WORKERS", 4)
	if err != nil {
		return Config{}, err
	}
	liveDecisionConcurrencyLimit, err := getEnvInt("LIVE_DECISION_CONCURRENCY_LIMIT", 0)
	if err != nil {
		return Config{}, err
	}
	liveAsyncFallbackEnabled, err := getEnvBool("LIVE_ASYNC_FALLBACK_ENABLED", false)
	if err != nil {
		return Config{}, err
	}
	workerTasks, err := parseWorkerTasksEnv("WORKER_TASKS")
	if err != nil {
		return Config{}, err
	}
	workerTaskPriorities, err := parseWorkerTaskPrioritiesEnv("WORKER_TASK_PRIORITIES", workerTasks)
	if err != nil {
		return Config{}, err
	}
	ruleEvaluationConcurrency, err := getEnvInt("RULE_EVALUATION_CONCURRENCY", 0)
	if err != nil {
		return Config{}, err
	}
	scenarioEvaluationConcurrency, err := getEnvInt("SCENARIO_EVALUATION_CONCURRENCY", 0)
	if err != nil {
		return Config{}, err
	}
	aggregateRemoteConcurrencyLimit, err := getEnvInt("AGGREGATE_REMOTE_CONCURRENCY_LIMIT", 0)
	if err != nil {
		return Config{}, err
	}
	aggregateRemoteMaxWait, err := getEnvDuration("AGGREGATE_REMOTE_MAX_WAIT", 50*time.Millisecond)
	if err != nil {
		return Config{}, err
	}
	aggregateSQLStatementTimeout, err := getEnvDuration("AGGREGATE_SQL_STATEMENT_TIMEOUT", 500*time.Millisecond)
	if err != nil {
		return Config{}, err
	}
	enableRollupAggregates, err := getEnvBool("ENABLE_ROLLUP_AGGREGATES", false)
	if err != nil {
		return Config{}, err
	}
	rollupShadowMode, err := getEnvBool("ROLLUP_SHADOW_MODE", false)
	if err != nil {
		return Config{}, err
	}

	riskStatePruneInterval, err := getEnvDuration("RISK_STATE_PRUNE_INTERVAL", 15*time.Minute)
	if err != nil {
		return Config{}, err
	}
	riskStatePruneBatchSize, err := getEnvInt("RISK_STATE_PRUNE_BATCH_SIZE", 1000)
	if err != nil {
		return Config{}, err
	}
	riskStatePruneMaxBatches, err := getEnvInt("RISK_STATE_PRUNE_MAX_BATCHES", 50)
	if err != nil {
		return Config{}, err
	}
	riskStateExpiredRetention, err := getEnvDuration("RISK_STATE_EXPIRED_RETENTION", 24*time.Hour)
	if err != nil {
		return Config{}, err
	}

	testRunRetention, err := getEnvDuration("TEST_RUN_RETENTION", 90*24*time.Hour)
	if err != nil {
		return Config{}, err
	}
	testRunPruneInterval, err := getEnvDuration("TEST_RUN_PRUNE_INTERVAL", time.Hour)
	if err != nil {
		return Config{}, err
	}
	testRunPruneBatchSize, err := getEnvInt("TEST_RUN_PRUNE_BATCH_SIZE", 500)
	if err != nil {
		return Config{}, err
	}
	testRunPruneMaxBatches, err := getEnvInt("TEST_RUN_PRUNE_MAX_BATCHES", 200)
	if err != nil {
		return Config{}, err
	}

	trainingExclusionSequenceInterval, err := getEnvDuration("TRAINING_EXCLUSION_SEQUENCE_INTERVAL", 10*time.Second)
	if err != nil {
		return Config{}, err
	}
	trainingExclusionSequenceBatchSize, err := getEnvInt("TRAINING_EXCLUSION_SEQUENCE_BATCH_SIZE", 1000)
	if err != nil {
		return Config{}, err
	}
	trainingExclusionSequenceMaxBatches, err := getEnvInt("TRAINING_EXCLUSION_SEQUENCE_MAX_BATCHES", 50)
	if err != nil {
		return Config{}, err
	}
	trainingExclusionBackfillBatchSize, err := getEnvInt("TRAINING_EXCLUSION_BACKFILL_BATCH_SIZE", 500)
	if err != nil {
		return Config{}, err
	}
	trainingExclusionBackfillMaxBatches, err := getEnvInt("TRAINING_EXCLUSION_BACKFILL_MAX_BATCHES_PER_RUN", 40)
	if err != nil {
		return Config{}, err
	}
	trainingExclusionBackfillPause, err := getEnvDuration("TRAINING_EXCLUSION_BACKFILL_PAUSE", 2*time.Second)
	if err != nil {
		return Config{}, err
	}
	trainingExclusionBackfillMaxAttempts, err := getEnvInt("TRAINING_EXCLUSION_BACKFILL_MAX_ATTEMPTS", 10)
	if err != nil {
		return Config{}, err
	}

	anomalyRegistryPollInterval, err := getEnvDuration("ANOMALY_REGISTRY_POLL_INTERVAL", 5*time.Second)
	if err != nil {
		return Config{}, err
	}
	anomalyFeatureLogRetentionDays, err := getEnvInt("ANOMALY_FEATURE_LOG_RETENTION_DAYS", 90)
	if err != nil {
		return Config{}, err
	}
	anomalyFeatureLogPremakeDays, err := getEnvInt("ANOMALY_FEATURE_LOG_PREMAKE_DAYS", 14)
	if err != nil {
		return Config{}, err
	}
	anomalyPartitionInterval, err := getEnvDuration("ANOMALY_PARTITION_INTERVAL", time.Hour)
	if err != nil {
		return Config{}, err
	}
	anomalyShadowScoringEnabled, err := getEnvBool("ANOMALY_SHADOW_SCORING_ENABLED", true)
	if err != nil {
		return Config{}, err
	}
	anomalyShadowBuffer, err := getEnvInt("ANOMALY_SHADOW_BUFFER", 8192)
	if err != nil {
		return Config{}, err
	}
	anomalyShadowRetentionDays, err := getEnvInt("ANOMALY_SHADOW_SCORE_RETENTION_DAYS", 30)
	if err != nil {
		return Config{}, err
	}
	anomalyTrainingScheduleInterval, err := getEnvDuration("ANOMALY_TRAINING_SCHEDULE_INTERVAL", 15*time.Minute)
	if err != nil {
		return Config{}, err
	}
	anomalyGateInterval, err := getEnvDuration("ANOMALY_GATE_INTERVAL", 15*time.Minute)
	if err != nil {
		return Config{}, err
	}
	anomalyBackfillInterval, err := getEnvDuration("ANOMALY_BACKFILL_INTERVAL", time.Minute)
	if err != nil {
		return Config{}, err
	}
	anomalyBackfillBatchSize, err := getEnvInt("ANOMALY_BACKFILL_BATCH_SIZE", 500)
	if err != nil {
		return Config{}, err
	}

	reportingMaxConns, err := getEnvInt("REPORTING_DATABASE_MAX_CONNS", 2)
	if err != nil || reportingMaxConns < 1 || reportingMaxConns > 2147483647 {
		return Config{}, fmt.Errorf("REPORTING_DATABASE_MAX_CONNS must be a positive 32-bit integer")
	}
	databaseMaxConns, err := getEnvInt("DATABASE_MAX_CONNS", 0)
	if err != nil {
		return Config{}, err
	}
	databaseMinConns, err := getEnvInt("DATABASE_MIN_CONNS", 0)
	if err != nil {
		return Config{}, err
	}
	if databaseMaxConns < 0 || databaseMaxConns > 2147483647 || databaseMinConns < 0 || databaseMinConns > 2147483647 {
		return Config{}, fmt.Errorf("DATABASE_MAX_CONNS and DATABASE_MIN_CONNS must fit a nonnegative int32")
	}
	if databaseMaxConns > 0 && databaseMinConns > databaseMaxConns {
		return Config{}, fmt.Errorf("DATABASE_MIN_CONNS must not exceed DATABASE_MAX_CONNS")
	}
	databaseTiming, err := getEnvBool("DECISION_DB_TIMING", false)
	if err != nil {
		return Config{}, err
	}
	cfg := Config{
		InternalScreeningPolicy:             inlinePolicy,
		NameRecognitionURL:                  os.Getenv("SCREENING_NAME_RECOGNITION_URL"),
		NameRecognitionToken:                os.Getenv("SCREENING_NAME_RECOGNITION_TOKEN"),
		Port:                                getEnv("PORT", "8082"),
		DatabaseURL:                         os.Getenv("DATABASE_URL"),
		ReportingDatabaseURL:                os.Getenv("REPORTING_DATABASE_URL"),
		ReportingMaxConns:                   reportingMaxConns,
		DatabaseMaxConns:                    databaseMaxConns,
		DatabaseTiming:                      databaseTiming,
		DatabaseMinConns:                    databaseMinConns,
		DataModelServiceURL:                 strings.TrimRight(os.Getenv("DATA_MODEL_SERVICE_URL"), "/"),
		IngestionServiceURL:                 strings.TrimRight(os.Getenv("INGESTION_SERVICE_URL"), "/"),
		GeoIPMMDBPath:                       strings.TrimSpace(os.Getenv("GEOIP_MMDB_PATH")),
		GeoIPLocale:                         strings.TrimSpace(getEnv("GEOIP_LOCALE", "en")),
		GeoIPASNMMDBPath:                    strings.TrimSpace(os.Getenv("GEOIP_ASN_MMDB_PATH")),
		TenantDataReadMode:                  strings.ToLower(getEnv("TENANT_DATA_READ_MODE", "ingestion_http")),
		ServiceAllowedOrigins:               parseCSVEnv("SERVICE_ALLOWED_ORIGINS", []string{"http://localhost:3000"}),
		WorkflowActionURL:                   strings.TrimRight(os.Getenv("WORKFLOW_ACTION_URL"), "/"),
		ScreeningServiceURL:                 strings.TrimRight(os.Getenv("SCREENING_SERVICE_URL"), "/"),
		ScreeningProviderURL:                strings.TrimRight(os.Getenv("SCREENING_PROVIDER_URL"), "/"),
		ScoringProviderURL:                  strings.TrimRight(os.Getenv("SCORING_PROVIDER_URL"), "/"),
		OutboxPublisherURL:                  strings.TrimRight(os.Getenv("OUTBOX_PUBLISHER_URL"), "/"),
		LogLevel:                            getEnv("LOG_LEVEL", "debug"),
		GinMode:                             getEnv("GIN_MODE", "debug"),
		HTTPClientTimeout:                   httpClientTimeout,
		AggregatePushdownMode:               strings.ToLower(getEnv("AGGREGATE_PUSHDOWN_MODE", "enabled")),
		AggregatePushdownAggregates:         parseCSVEnv("AGGREGATE_PUSHDOWN_AGGREGATES", []string{"count", "count_distinct", "sum", "avg", "min", "max"}),
		LiveDecisionMode:                    strings.ToLower(getEnv("LIVE_DECISION_MODE", "sync")),
		LiveAsyncObjectTypes:                normalizeLowercaseList(parseCSVEnv("LIVE_ASYNC_OBJECT_TYPES", nil)),
		LiveDecisionConcurrencyLimit:        liveDecisionConcurrencyLimit,
		LiveAsyncFallbackEnabled:            liveAsyncFallbackEnabled,
		RuleEvaluationConcurrency:           ruleEvaluationConcurrency,
		ScenarioEvaluationConcurrency:       scenarioEvaluationConcurrency,
		AggregateRemoteConcurrencyLimit:     aggregateRemoteConcurrencyLimit,
		AggregateRemoteMaxWait:              aggregateRemoteMaxWait,
		AggregateSQLStatementTimeout:        aggregateSQLStatementTimeout,
		EnableRollupAggregates:              enableRollupAggregates,
		RollupShadowMode:                    rollupShadowMode,
		WorkerMode:                          strings.ToLower(getEnv("WORKER_MODE", "batch")),
		WorkerTasks:                         workerTasks,
		WorkerTaskPriorities:                workerTaskPriorities,
		ScheduledExecutionMaxAttempts:       scheduledExecutionMaxAttempts,
		ScheduledExecutionRetryBackoff:      scheduledExecutionRetryBackoff,
		ScheduledExecutionQueueName:         getEnv("SCHEDULED_EXECUTION_QUEUE_NAME", "scheduled_executions"),
		ScheduledExecutionQueueWorkers:      scheduledExecutionQueueWorkers,
		AsyncExecutionMaxAttempts:           asyncExecutionMaxAttempts,
		AsyncExecutionRetryBackoff:          asyncExecutionRetryBackoff,
		AsyncExecutionDefaultWaitWindow:     asyncExecutionDefaultWaitWindow,
		AsyncExecutionMaxWaitWindow:         asyncExecutionMaxWaitWindow,
		AsyncExecutionCallbackTimeout:       asyncExecutionCallbackTimeout,
		AsyncExecutionCallbackMaxAttempts:   asyncExecutionCallbackMaxAttempts,
		AsyncExecutionQueueName:             getEnv("ASYNC_EXECUTION_QUEUE_NAME", "async_decision_executions"),
		AsyncExecutionQueueWorkers:          asyncExecutionQueueWorkers,
		AsyncExecutionCallbackQueueName:     getEnv("ASYNC_EXECUTION_CALLBACK_QUEUE_NAME", "async_decision_execution_callbacks"),
		AsyncExecutionCallbackQueueWorkers:  asyncExecutionCallbackQueueWorkers,
		AsyncExecutionCallbackSigningSecret: os.Getenv("ASYNC_EXECUTION_CALLBACK_SIGNING_SECRET"),
		WorkflowDispatchQueueName:           getEnv("WORKFLOW_DISPATCH_QUEUE_NAME", "workflow_executions"),
		WorkflowDispatchQueueWorkers:        workflowDispatchQueueWorkers,
		ScreeningDispatchQueueName:          getEnv("SCREENING_DISPATCH_QUEUE_NAME", "screening_executions"),
		ScreeningDispatchQueueWorkers:       screeningDispatchQueueWorkers,
		ScoringDispatchQueueName:            getEnv("SCORING_DISPATCH_QUEUE_NAME", "scoring_requests"),
		ScoringDispatchQueueWorkers:         scoringDispatchQueueWorkers,
		OutboxQueueName:                     getEnv("OUTBOX_QUEUE_NAME", "outbox_events"),
		OutboxQueueWorkers:                  outboxQueueWorkers,
		WorkerPollInterval:                  workerPollInterval,
		RiverFetchCooldown:                  riverCooldown,
		RiverFetchPollInterval:              riverPoll,
		WorkerBatchLimit:                    workerBatchLimit,
		RiskStatePruneInterval:              riskStatePruneInterval,
		RiskStatePruneBatchSize:             riskStatePruneBatchSize,
		RiskStatePruneMaxBatches:            riskStatePruneMaxBatches,
		RiskStateExpiredRetention:           riskStateExpiredRetention,
		RiskStatePruneQueueName:             getEnv("RISK_STATE_PRUNE_QUEUE_NAME", "risk_state_prune"),
		TestRunRetention:                    testRunRetention,
		TestRunPruneInterval:                testRunPruneInterval,
		TestRunPruneBatchSize:               testRunPruneBatchSize,
		TestRunPruneMaxBatches:              testRunPruneMaxBatches,
		TrainingExclusionSequenceInterval:   trainingExclusionSequenceInterval,
		TrainingExclusionSequenceBatchSize:  trainingExclusionSequenceBatchSize,
		TrainingExclusionSequenceMaxBatches: trainingExclusionSequenceMaxBatches,
		TrainingExclusionSequenceQueueName:  getEnv("TRAINING_EXCLUSION_SEQUENCE_QUEUE_NAME", "training_exclusion_sequence"),
		AnomalyRegistryPollInterval:         anomalyRegistryPollInterval,
		AnomalyFeatureLogRetentionDays:      anomalyFeatureLogRetentionDays,
		AnomalyFeatureLogPremakeDays:        anomalyFeatureLogPremakeDays,
		AnomalyPartitionInterval:            anomalyPartitionInterval,
		AnomalyPartitionQueueName:           getEnv("ANOMALY_PARTITION_QUEUE_NAME", "anomaly_feature_log_partitions"),
		AnomalyShadowScoringEnabled:         anomalyShadowScoringEnabled,
		AnomalyShadowBuffer:                 anomalyShadowBuffer,
		AnomalyShadowRetentionDays:          anomalyShadowRetentionDays,
		AnomalyTrainingScheduleInterval:     anomalyTrainingScheduleInterval,
		AnomalyGateInterval:                 anomalyGateInterval,
		AnomalyPromotionQueueName:           getEnv("ANOMALY_PROMOTION_QUEUE_NAME", "anomaly_promotion"),
		AnomalyBackfillInterval:             anomalyBackfillInterval,
		AnomalyBackfillBatchSize:            anomalyBackfillBatchSize,
		AnomalyBackfillQueueName:            getEnv("ANOMALY_BACKFILL_QUEUE_NAME", "anomaly_feature_backfill"),

		TrainingExclusionBackfillQueueName:        getEnv("TRAINING_EXCLUSION_BACKFILL_QUEUE_NAME", "training_exclusion_backfill"),
		TrainingExclusionBackfillBatchSize:        trainingExclusionBackfillBatchSize,
		TrainingExclusionBackfillMaxBatchesPerRun: trainingExclusionBackfillMaxBatches,
		TrainingExclusionBackfillPause:            trainingExclusionBackfillPause,
		TrainingExclusionBackfillMaxAttempts:      trainingExclusionBackfillMaxAttempts,
	}

	if cfg.DatabaseURL == "" {
		return Config{}, fmt.Errorf("DATABASE_URL is required")
	}
	if cfg.DataModelServiceURL == "" {
		return Config{}, fmt.Errorf("DATA_MODEL_SERVICE_URL is required")
	}
	if cfg.TenantDataReadMode != "ingestion_http" && cfg.TenantDataReadMode != "direct_db" {
		return Config{}, fmt.Errorf("TENANT_DATA_READ_MODE must be one of ingestion_http or direct_db")
	}
	if cfg.TenantDataReadMode == "ingestion_http" && cfg.IngestionServiceURL == "" {
		return Config{}, fmt.Errorf("INGESTION_SERVICE_URL is required")
	}
	if cfg.WorkerMode != "batch" && cfg.WorkerMode != "poll" {
		return Config{}, fmt.Errorf("WORKER_MODE must be either batch or poll")
	}
	if len(cfg.WorkerTasks) == 0 {
		return Config{}, fmt.Errorf("WORKER_TASKS must include at least one supported task")
	}
	if cfg.AggregatePushdownMode != "enabled" && cfg.AggregatePushdownMode != "disabled" && cfg.AggregatePushdownMode != "strict" {
		return Config{}, fmt.Errorf("AGGREGATE_PUSHDOWN_MODE must be one of enabled, disabled, or strict")
	}
	if cfg.LiveDecisionMode != "sync" && cfg.LiveDecisionMode != "async_only" {
		return Config{}, fmt.Errorf("LIVE_DECISION_MODE must be one of sync or async_only")
	}
	if cfg.WorkerPollInterval <= 0 {
		return Config{}, fmt.Errorf("WORKER_POLL_INTERVAL must be greater than zero")
	}
	if cfg.RiverFetchCooldown < 5*time.Millisecond || cfg.RiverFetchCooldown > time.Second || cfg.RiverFetchPollInterval < cfg.RiverFetchCooldown || cfg.RiverFetchPollInterval > time.Minute {
		return Config{}, fmt.Errorf("RIVER_FETCH_COOLDOWN must be 5ms..1s; RIVER_FETCH_POLL_INTERVAL must be at least the cooldown and at most 1m")
	}
	if cfg.WorkerBatchLimit <= 0 {
		return Config{}, fmt.Errorf("WORKER_BATCH_LIMIT must be greater than zero")
	}
	if cfg.LiveDecisionConcurrencyLimit < 0 {
		return Config{}, fmt.Errorf("LIVE_DECISION_CONCURRENCY_LIMIT must be greater than or equal to zero")
	}
	if cfg.ScheduledExecutionMaxAttempts <= 0 {
		return Config{}, fmt.Errorf("SCHEDULED_EXECUTION_MAX_ATTEMPTS must be greater than zero")
	}
	if cfg.AsyncExecutionMaxAttempts <= 0 {
		return Config{}, fmt.Errorf("ASYNC_EXECUTION_MAX_ATTEMPTS must be greater than zero")
	}
	if cfg.ScheduledExecutionRetryBackoff <= 0 {
		return Config{}, fmt.Errorf("SCHEDULED_EXECUTION_RETRY_BACKOFF must be greater than zero")
	}
	if cfg.AsyncExecutionRetryBackoff <= 0 {
		return Config{}, fmt.Errorf("ASYNC_EXECUTION_RETRY_BACKOFF must be greater than zero")
	}
	if cfg.AsyncExecutionDefaultWaitWindow < 0 {
		return Config{}, fmt.Errorf("ASYNC_EXECUTION_DEFAULT_WAIT_WINDOW must be greater than or equal to zero")
	}
	if cfg.AsyncExecutionMaxWaitWindow <= 0 {
		return Config{}, fmt.Errorf("ASYNC_EXECUTION_MAX_WAIT_WINDOW must be greater than zero")
	}
	if cfg.AsyncExecutionCallbackTimeout <= 0 {
		return Config{}, fmt.Errorf("ASYNC_EXECUTION_CALLBACK_TIMEOUT must be greater than zero")
	}
	if cfg.AsyncExecutionCallbackMaxAttempts <= 0 {
		return Config{}, fmt.Errorf("ASYNC_EXECUTION_CALLBACK_MAX_ATTEMPTS must be greater than zero")
	}
	if cfg.ScheduledExecutionQueueWorkers <= 0 {
		return Config{}, fmt.Errorf("SCHEDULED_EXECUTION_QUEUE_WORKERS must be greater than zero")
	}
	if cfg.AsyncExecutionQueueWorkers <= 0 {
		return Config{}, fmt.Errorf("ASYNC_EXECUTION_QUEUE_WORKERS must be greater than zero")
	}
	if cfg.AsyncExecutionCallbackQueueWorkers <= 0 {
		return Config{}, fmt.Errorf("ASYNC_EXECUTION_CALLBACK_QUEUE_WORKERS must be greater than zero")
	}
	if strings.TrimSpace(cfg.ScheduledExecutionQueueName) == "" {
		return Config{}, fmt.Errorf("SCHEDULED_EXECUTION_QUEUE_NAME must not be empty")
	}
	if strings.TrimSpace(cfg.AsyncExecutionQueueName) == "" {
		return Config{}, fmt.Errorf("ASYNC_EXECUTION_QUEUE_NAME must not be empty")
	}
	if strings.TrimSpace(cfg.AsyncExecutionCallbackQueueName) == "" {
		return Config{}, fmt.Errorf("ASYNC_EXECUTION_CALLBACK_QUEUE_NAME must not be empty")
	}
	if cfg.WorkflowDispatchQueueWorkers <= 0 {
		return Config{}, fmt.Errorf("WORKFLOW_DISPATCH_QUEUE_WORKERS must be greater than zero")
	}
	if cfg.ScreeningDispatchQueueWorkers <= 0 {
		return Config{}, fmt.Errorf("SCREENING_DISPATCH_QUEUE_WORKERS must be greater than zero")
	}
	if cfg.ScoringDispatchQueueWorkers <= 0 {
		return Config{}, fmt.Errorf("SCORING_DISPATCH_QUEUE_WORKERS must be greater than zero")
	}
	if cfg.OutboxQueueWorkers <= 0 {
		return Config{}, fmt.Errorf("OUTBOX_QUEUE_WORKERS must be greater than zero")
	}
	if strings.TrimSpace(cfg.WorkflowDispatchQueueName) == "" {
		return Config{}, fmt.Errorf("WORKFLOW_DISPATCH_QUEUE_NAME must not be empty")
	}
	if strings.TrimSpace(cfg.ScreeningDispatchQueueName) == "" {
		return Config{}, fmt.Errorf("SCREENING_DISPATCH_QUEUE_NAME must not be empty")
	}
	if strings.TrimSpace(cfg.ScoringDispatchQueueName) == "" {
		return Config{}, fmt.Errorf("SCORING_DISPATCH_QUEUE_NAME must not be empty")
	}
	if strings.TrimSpace(cfg.OutboxQueueName) == "" {
		return Config{}, fmt.Errorf("OUTBOX_QUEUE_NAME must not be empty")
	}
	if cfg.RuleEvaluationConcurrency < 0 {
		return Config{}, fmt.Errorf("RULE_EVALUATION_CONCURRENCY must be greater than or equal to zero")
	}
	if cfg.RuleEvaluationConcurrency > maxRuleEvaluationConcurrency {
		return Config{}, fmt.Errorf("RULE_EVALUATION_CONCURRENCY must be less than or equal to %d", maxRuleEvaluationConcurrency)
	}
	if cfg.ScenarioEvaluationConcurrency < 0 {
		return Config{}, fmt.Errorf("SCENARIO_EVALUATION_CONCURRENCY must be greater than or equal to zero")
	}
	if cfg.ScenarioEvaluationConcurrency > maxScenarioEvaluationConcurrency {
		return Config{}, fmt.Errorf("SCENARIO_EVALUATION_CONCURRENCY must be less than or equal to %d", maxScenarioEvaluationConcurrency)
	}
	if cfg.AggregateRemoteConcurrencyLimit < 0 {
		return Config{}, fmt.Errorf("AGGREGATE_REMOTE_CONCURRENCY_LIMIT must be greater than or equal to zero")
	}
	if cfg.AggregateRemoteConcurrencyLimit > maxAggregateRemoteConcurrencyLimit {
		return Config{}, fmt.Errorf("AGGREGATE_REMOTE_CONCURRENCY_LIMIT must be less than or equal to %d", maxAggregateRemoteConcurrencyLimit)
	}
	if cfg.AggregateRemoteMaxWait < 0 {
		return Config{}, fmt.Errorf("AGGREGATE_REMOTE_MAX_WAIT must be greater than or equal to zero")
	}
	if cfg.RiskStatePruneInterval < time.Minute || cfg.RiskStatePruneInterval > 24*time.Hour {
		return Config{}, fmt.Errorf("RISK_STATE_PRUNE_INTERVAL must be between 1m and 24h")
	}
	if cfg.RiskStatePruneBatchSize < 1 || cfg.RiskStatePruneBatchSize > 10000 {
		return Config{}, fmt.Errorf("RISK_STATE_PRUNE_BATCH_SIZE must be between 1 and 10000")
	}
	if cfg.RiskStatePruneMaxBatches < 1 || cfg.RiskStatePruneMaxBatches > 1000 {
		return Config{}, fmt.Errorf("RISK_STATE_PRUNE_MAX_BATCHES must be between 1 and 1000")
	}
	if cfg.RiskStateExpiredRetention < 0 {
		return Config{}, fmt.Errorf("RISK_STATE_EXPIRED_RETENTION must be greater than or equal to zero")
	}
	if strings.TrimSpace(cfg.RiskStatePruneQueueName) == "" {
		return Config{}, fmt.Errorf("RISK_STATE_PRUNE_QUEUE_NAME must not be empty")
	}
	if cfg.TestRunRetention < 24*time.Hour {
		return Config{}, fmt.Errorf("TEST_RUN_RETENTION must be at least 24h")
	}
	if cfg.TestRunPruneInterval < time.Minute || cfg.TestRunPruneInterval > 24*time.Hour {
		return Config{}, fmt.Errorf("TEST_RUN_PRUNE_INTERVAL must be between 1m and 24h")
	}
	if cfg.TestRunPruneBatchSize < 1 || cfg.TestRunPruneBatchSize > 5000 {
		return Config{}, fmt.Errorf("TEST_RUN_PRUNE_BATCH_SIZE must be between 1 and 5000")
	}
	if cfg.TestRunPruneMaxBatches < 1 || cfg.TestRunPruneMaxBatches > 1000 {
		return Config{}, fmt.Errorf("TEST_RUN_PRUNE_MAX_BATCHES must be between 1 and 1000")
	}
	if cfg.TrainingExclusionSequenceInterval < time.Second || cfg.TrainingExclusionSequenceInterval > 10*time.Minute {
		return Config{}, fmt.Errorf("TRAINING_EXCLUSION_SEQUENCE_INTERVAL must be between 1s and 10m")
	}
	if cfg.TrainingExclusionSequenceBatchSize < 1 || cfg.TrainingExclusionSequenceBatchSize > 10000 {
		return Config{}, fmt.Errorf("TRAINING_EXCLUSION_SEQUENCE_BATCH_SIZE must be between 1 and 10000")
	}
	if cfg.TrainingExclusionSequenceMaxBatches < 1 || cfg.TrainingExclusionSequenceMaxBatches > 1000 {
		return Config{}, fmt.Errorf("TRAINING_EXCLUSION_SEQUENCE_MAX_BATCHES must be between 1 and 1000")
	}
	if strings.TrimSpace(cfg.TrainingExclusionSequenceQueueName) == "" {
		return Config{}, fmt.Errorf("TRAINING_EXCLUSION_SEQUENCE_QUEUE_NAME must not be empty")
	}
	if strings.TrimSpace(cfg.TrainingExclusionBackfillQueueName) == "" {
		return Config{}, fmt.Errorf("TRAINING_EXCLUSION_BACKFILL_QUEUE_NAME must not be empty")
	}
	if cfg.TrainingExclusionBackfillBatchSize < 1 || cfg.TrainingExclusionBackfillBatchSize > 5000 {
		return Config{}, fmt.Errorf("TRAINING_EXCLUSION_BACKFILL_BATCH_SIZE must be between 1 and 5000")
	}
	if cfg.TrainingExclusionBackfillMaxBatchesPerRun < 1 || cfg.TrainingExclusionBackfillMaxBatchesPerRun > 1000 {
		return Config{}, fmt.Errorf("TRAINING_EXCLUSION_BACKFILL_MAX_BATCHES_PER_RUN must be between 1 and 1000")
	}
	if cfg.TrainingExclusionBackfillPause < time.Second || cfg.TrainingExclusionBackfillPause > 10*time.Minute {
		return Config{}, fmt.Errorf("TRAINING_EXCLUSION_BACKFILL_PAUSE must be between 1s and 10m")
	}
	if cfg.TrainingExclusionBackfillMaxAttempts < 1 || cfg.TrainingExclusionBackfillMaxAttempts > 100 {
		return Config{}, fmt.Errorf("TRAINING_EXCLUSION_BACKFILL_MAX_ATTEMPTS must be between 1 and 100")
	}
	if cfg.AnomalyRegistryPollInterval < time.Second || cfg.AnomalyRegistryPollInterval > 5*time.Minute {
		return Config{}, fmt.Errorf("ANOMALY_REGISTRY_POLL_INTERVAL must be between 1s and 5m")
	}
	if cfg.AnomalyFeatureLogRetentionDays < 2 || cfg.AnomalyFeatureLogRetentionDays > 3650 {
		return Config{}, fmt.Errorf("ANOMALY_FEATURE_LOG_RETENTION_DAYS must be between 2 and 3650")
	}
	if cfg.AnomalyFeatureLogPremakeDays < 2 || cfg.AnomalyFeatureLogPremakeDays > 90 {
		return Config{}, fmt.Errorf("ANOMALY_FEATURE_LOG_PREMAKE_DAYS must be between 2 and 90")
	}
	if cfg.AnomalyPartitionInterval < time.Minute || cfg.AnomalyPartitionInterval > 24*time.Hour {
		return Config{}, fmt.Errorf("ANOMALY_PARTITION_INTERVAL must be between 1m and 24h")
	}
	if cfg.AnomalyShadowBuffer < 256 || cfg.AnomalyShadowBuffer > 1_000_000 {
		return Config{}, fmt.Errorf("ANOMALY_SHADOW_BUFFER must be between 256 and 1000000")
	}
	if cfg.AnomalyShadowRetentionDays < 2 || cfg.AnomalyShadowRetentionDays > 365 {
		return Config{}, fmt.Errorf("ANOMALY_SHADOW_SCORE_RETENTION_DAYS must be between 2 and 365")
	}
	if cfg.AnomalyTrainingScheduleInterval < time.Minute || cfg.AnomalyTrainingScheduleInterval > 24*time.Hour {
		return Config{}, fmt.Errorf("ANOMALY_TRAINING_SCHEDULE_INTERVAL must be between 1m and 24h")
	}
	if cfg.AnomalyGateInterval < time.Minute || cfg.AnomalyGateInterval > 24*time.Hour {
		return Config{}, fmt.Errorf("ANOMALY_GATE_INTERVAL must be between 1m and 24h")
	}
	if cfg.AnomalyBackfillInterval < 10*time.Second || cfg.AnomalyBackfillInterval > time.Hour {
		return Config{}, fmt.Errorf("ANOMALY_BACKFILL_INTERVAL must be between 10s and 1h")
	}
	if cfg.AnomalyBackfillBatchSize < 10 || cfg.AnomalyBackfillBatchSize > 5000 {
		return Config{}, fmt.Errorf("ANOMALY_BACKFILL_BATCH_SIZE must be between 10 and 5000")
	}
	if strings.TrimSpace(cfg.AnomalyPromotionQueueName) == "" || strings.TrimSpace(cfg.AnomalyBackfillQueueName) == "" {
		return Config{}, fmt.Errorf("ANOMALY_PROMOTION_QUEUE_NAME and ANOMALY_BACKFILL_QUEUE_NAME must not be empty")
	}
	if strings.TrimSpace(cfg.AnomalyPartitionQueueName) == "" {
		return Config{}, fmt.Errorf("ANOMALY_PARTITION_QUEUE_NAME must not be empty")
	}
	if cfg.AggregateSQLStatementTimeout < 0 {
		return Config{}, fmt.Errorf("AGGREGATE_SQL_STATEMENT_TIMEOUT must be greater than or equal to zero")
	}

	cfg.Monitor, err = loadMonitorConfig()
	if err != nil {
		return Config{}, err
	}
	cfg.Dashboard, err = loadDashboardConfig()
	if err != nil {
		return Config{}, err
	}
	cfg.RulePerformance, err = loadRulePerformanceConfig()
	if err != nil {
		return Config{}, err
	}

	cfg.ProviderTransport, err = lookup.TransportFromEnvironment(cfg.HTTPClientTimeout)
	if err != nil {
		return Config{}, err
	}
	return cfg, nil
}

func getEnv(key, fallback string) string {
	value := os.Getenv(key)
	if value == "" {
		return fallback
	}
	return value
}

func normalizeLowercaseList(values []string) []string {
	if len(values) == 0 {
		return nil
	}
	out := make([]string, 0, len(values))
	for _, value := range values {
		normalized := strings.ToLower(strings.TrimSpace(value))
		if normalized == "" {
			continue
		}
		out = append(out, normalized)
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

func getEnvDuration(key string, fallback time.Duration) (time.Duration, error) {
	value := os.Getenv(key)
	if value == "" {
		return fallback, nil
	}
	parsed, err := time.ParseDuration(value)
	if err != nil {
		return 0, fmt.Errorf("%s must be a valid duration: %w", key, err)
	}
	return parsed, nil
}

func getEnvInt(key string, fallback int) (int, error) {
	value := os.Getenv(key)
	if value == "" {
		return fallback, nil
	}
	parsed, err := strconv.Atoi(value)
	if err != nil {
		return 0, fmt.Errorf("%s must be a valid integer: %w", key, err)
	}
	return parsed, nil
}

func getEnvBool(key string, fallback bool) (bool, error) {
	value := strings.TrimSpace(strings.ToLower(os.Getenv(key)))
	if value == "" {
		return fallback, nil
	}
	switch value {
	case "1", "true", "yes", "on":
		return true, nil
	case "0", "false", "no", "off":
		return false, nil
	default:
		return false, fmt.Errorf("%s must be a valid boolean", key)
	}
}

func parseCSVEnv(key string, fallback []string) []string {
	value := os.Getenv(key)
	if strings.TrimSpace(value) == "" {
		return append([]string(nil), fallback...)
	}
	parts := strings.Split(value, ",")
	out := make([]string, 0, len(parts))
	for _, part := range parts {
		part = strings.ToLower(strings.TrimSpace(part))
		if part != "" {
			out = append(out, part)
		}
	}
	if len(out) == 0 {
		return append([]string(nil), fallback...)
	}
	return out
}

func parseWorkerTasksEnv(key string) ([]string, error) {
	return parseSupportedCSVEnv(key, []string{
		"scheduled",
		"async",
		"workflow_dispatch",
		"screening_dispatch",
		"scoring_dispatch",
		"outbox",
	}, supportedWorkerTasks)
}

func parseWorkerTaskPrioritiesEnv(key string, enabledTasks []string) (map[string]int, error) {
	priorities := make(map[string]int, len(enabledTasks))
	for _, task := range enabledTasks {
		priorities[task] = defaultWorkerTaskPriorities[task]
	}

	value := strings.TrimSpace(os.Getenv(key))
	if value == "" {
		return priorities, nil
	}

	assignments := strings.Split(value, ",")
	for _, assignment := range assignments {
		assignment = strings.TrimSpace(assignment)
		if assignment == "" {
			continue
		}
		task, priorityValue, ok := strings.Cut(assignment, ":")
		if !ok {
			return nil, fmt.Errorf("%s must use task:priority entries", key)
		}
		task = strings.ToLower(strings.TrimSpace(task))
		if _, ok := supportedWorkerTasks[task]; !ok {
			return nil, fmt.Errorf("%s contains unsupported task %q", key, task)
		}
		priorityValue = strings.TrimSpace(priorityValue)
		priority, err := strconv.Atoi(priorityValue)
		if err != nil {
			return nil, fmt.Errorf("%s contains invalid priority for %q: %w", key, task, err)
		}
		if _, enabled := priorities[task]; enabled {
			priorities[task] = priority
		}
	}
	return priorities, nil
}

func SortedWorkerTasks(tasks []string, priorities map[string]int) []string {
	out := append([]string(nil), tasks...)
	sort.SliceStable(out, func(i, j int) bool {
		leftPriority := priorities[out[i]]
		rightPriority := priorities[out[j]]
		if leftPriority == rightPriority {
			return out[i] < out[j]
		}
		return leftPriority < rightPriority
	})
	return out
}

func parseSupportedCSVEnv(key string, fallback []string, supported map[string]struct{}) ([]string, error) {
	value := os.Getenv(key)
	if strings.TrimSpace(value) == "" {
		return append([]string(nil), fallback...), nil
	}

	parts := strings.Split(value, ",")
	out := make([]string, 0, len(parts))
	seen := make(map[string]struct{}, len(parts))
	for _, part := range parts {
		part = strings.ToLower(strings.TrimSpace(part))
		if part == "" {
			continue
		}
		if _, ok := supported[part]; !ok {
			return nil, fmt.Errorf("%s contains unsupported task %q", key, part)
		}
		if _, ok := seen[part]; ok {
			continue
		}
		seen[part] = struct{}{}
		out = append(out, part)
	}
	if len(out) == 0 {
		return nil, nil
	}
	return out, nil
}

func loadDotEnvIfPresent() {
	content, err := os.ReadFile(".env")
	if err != nil {
		return
	}

	for _, line := range strings.Split(string(content), "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}

		key, value, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}

		key = strings.TrimSpace(key)
		if key == "" || os.Getenv(key) != "" {
			continue
		}

		value = strings.TrimSpace(value)
		value = strings.Trim(value, `"'`)
		_ = os.Setenv(key, value)
	}
}
