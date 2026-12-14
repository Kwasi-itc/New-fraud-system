package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"runtime"
	"sync"
	"sync/atomic"
	"time"

	domainast "github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/domain/ast"
	"github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/domain/decision"
	"github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/domain/integration"
	"github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/domain/payload"
	"github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/domain/platform"
	scenarioDomain "github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/domain/scenario"
	"github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/domain/scoring"
	"github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/domain/screening"
	"github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/domain/training"
	"github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/domain/workflow"
	"github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/ports"
	"github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/riverjobs"
	asteval "github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/runtime/ast_eval"
	"golang.org/x/sync/errgroup"
	"golang.org/x/sync/singleflight"
)

type DecisionEvaluationRequest struct {
	ObjectID   string         `json:"object_id"`
	ObjectType string         `json:"object_type"`
	Fields     map[string]any `json:"fields"`
	// IngestedAt is the ingestion time of the record version in Fields, set
	// only from a trusted record-ingested event (the `ingested_at` of
	// ingestion's outbox payload). Public decision endpoints never set it. It
	// is persisted with async execution requests so the worker sees it too.
	IngestedAt *time.Time `json:"ingested_at,omitempty"`
	// requestedAt is the acceptance time of an async execution (server-set
	// from the stored execution, never from a client body). It anchors
	// is_novel for inline payloads so retries of the job answer alike.
	requestedAt  time.Time
	prepared     *preparedObject
	storedSource bool
	staged       *stagedDecision
	// anomaly is shared by the scenarios of one request (feature vectors are
	// evaluated and logged once per request).
	anomaly *anomalyRequest
}

// An inline-enabled multi-scenario request evaluates all providers before
// opening a write transaction. One failed/partial lookup aborts the whole batch;
// successful decisions and dependent queues/outbox commit together afterwards.
type stagedDecision struct {
	ctx    context.Context
	save   func(ports.MutationStore) error
	result DecisionEvaluationResult
}

func (r DecisionEvaluationRequest) JSONBody() (json.RawMessage, error) {
	body := map[string]any{
		"object_id":   r.ObjectID,
		"object_type": r.ObjectType,
		"fields":      r.Fields,
	}
	if r.prepared != nil {
		body["model_revision"] = r.prepared.model.RevisionID
	}
	return json.Marshal(body)
}

type EvaluationTimings struct {
	PrepareMicros   int64
	MetadataMicros  int64
	ScenariosMicros int64
	TriggerMicros   int64
	RulesMicros     int64
	AnomalyMicros   int64
	ScreeningMicros int64
	EvalMicros      int64
	PersistMicros   int64
	TotalMicros     int64
}

type DecisionEvaluationResult struct {
	ModelRevision  string                   `json:"model_revision,omitempty"`
	Triggered      bool                     `json:"triggered"`
	Decision       *decision.Decision       `json:"decision,omitempty"`
	RuleExecutions []decision.RuleExecution `json:"rule_executions,omitempty"`
	// semantics and stableRuleIDs (rule id -> stable_rule_id) are set by the
	// test-run evaluation for the live-vs-draft comparison.
	semantics     string
	stableRuleIDs map[string]string
	Timings       EvaluationTimings `json:"-"`
}

type MultiScenarioEvaluationResult struct {
	ModelRevision string                     `json:"model_revision,omitempty"`
	ObjectID      string                     `json:"object_id"`
	Results       []DecisionEvaluationResult `json:"results"`
	Timings       EvaluationTimings          `json:"-"`
}

const decisionEvaluationCacheTTL = 30 * time.Second

type DBPoolStats struct {
	AcquireCount           int64
	AcquireDurationMicros  int64
	EmptyAcquireCount      int64
	EmptyAcquireWaitMicros int64
	CanceledAcquireCount   int64
	MaxConns               int32
	TotalConns             int32
	AcquiredConns          int32
	IdleConns              int32
	ConstructingConns      int32
}

type DBPoolStatsProvider func() DBPoolStats

type DecisionService struct {
	InlineScreening               InlineScreening
	InlinePolicy                  InlinePolicy
	NameRecognizer                screening.NameRecognizer
	preparationMetrics            *preparationMetrics
	payloadValidator              *payload.Validator
	txManager                     ports.TransactionManager
	idGen                         ports.IDGenerator
	clock                         ports.Clock
	dataModelReader               ports.DataModelReader
	scenarioRepo                  ports.ScenarioRepository
	iterationRepo                 ports.ScenarioIterationRepository
	ruleRepo                      ports.RuleRepository
	tenantDataReader              ports.TenantDataReader
	decisionRepo                  ports.DecisionRepository
	ruleExecRepo                  ports.RuleExecutionRepository
	workflowRepo                  ports.WorkflowRepository
	workflowRuleRepo              ports.WorkflowRuleRepository
	workflowCondRepo              ports.WorkflowConditionRepository
	workflowActionRepo            ports.WorkflowActionRepository
	workflowExecRepo              ports.WorkflowExecutionRepository
	snoozeRepo                    ports.RuleSnoozeRepository
	outboxRepo                    ports.OutboxEventRepository
	customListRepo                ports.CustomListRepository
	recordTagRepo                 ports.RecordTagRepository
	riskRepo                      ports.RiskSnapshotRepository
	ipFlagRepo                    ports.IPFlagRepository
	geoIPLookup                   ports.GeoIPLookup
	networkOwnerLookup            ports.NetworkOwnerLookup
	riskSignalRepo                ports.RiskSignalRepository
	profileReader                 ports.ProfileReader
	seenValueReader               ports.SeenValueReader
	screeningConfigRepo           ports.ScreeningConfigRepository
	screeningExecRepo             ports.ScreeningExecutionRepository
	scoringConfigRepo             ports.ScoringConfigRepository
	scoringRequestRepo            ports.ScoringRequestRepository
	workflowExecutionEnqueuer     riverjobs.WorkflowExecutionEnqueuer
	screeningExecutionEnqueuer    riverjobs.ScreeningExecutionEnqueuer
	scoringRequestEnqueuer        riverjobs.ScoringRequestEnqueuer
	outboxEventEnqueuer           riverjobs.OutboxEventEnqueuer
	aggregatePushdownMode         string
	aggregatePushdownAggregates   []string
	ruleEvaluationConcurrency     int
	scenarioEvaluationConcurrency int
	aggregateRemoteConcurrency    int
	aggregateRemoteMaxWait        time.Duration
	evaluationCache               *decisionEvaluationCache
	metadataLoadGroup             *singleflight.Group
	dbPoolStatsProvider           DBPoolStatsProvider
	evaluationMetrics             *evaluationMetricsCollector
	tenantDataReadMetrics         *tenantDataReadMetrics
	anomalyRuntime                *AnomalyRuntime
	anomalyLog                    ports.AnomalyFeatureLogWriter
}

// SetAnomalyRuntime enables feature-set evaluation, feature logging and
// anomaly_score. Without it anomaly_score answers null
// (registry_unavailable) and nothing is logged.
func (s *DecisionService) SetAnomalyRuntime(runtime *AnomalyRuntime, log ports.AnomalyFeatureLogWriter) {
	if s == nil {
		return
	}
	s.anomalyRuntime = runtime
	s.anomalyLog = log
}

func (s DecisionService) anomalyRequestFor(ctx context.Context, tenantID string, req DecisionEvaluationRequest, evaluatedAt time.Time) *anomalyRequest {
	if s.anomalyRuntime == nil || s.anomalyLog == nil || req.prepared == nil {
		return nil
	}
	return s.anomalyRuntime.newRequest(ctx, tenantID, req.ObjectType, req.ObjectID, req.prepared.model.RevisionID, evaluatedAt)
}

func (s *DecisionService) SetGeoIPLookup(lookup ports.GeoIPLookup) {
	if s == nil {
		return
	}
	s.geoIPLookup = lookup
}

// SetNetworkOwnerLookup configures the optional ASN database used by IPASN
// and IPASOrg. Without it those functions fail explicitly.
func (s *DecisionService) SetNetworkOwnerLookup(lookup ports.NetworkOwnerLookup) {
	if s == nil {
		return
	}
	s.networkOwnerLookup = lookup
}

// SetRiskSignalRepository configures the read side of carried risk state used
// by risk_signal_score and has_risk_signal. Writes always go through the
// decision transaction's MutationStore.
func (s *DecisionService) SetRiskSignalRepository(repo ports.RiskSignalRepository) {
	if s == nil {
		return
	}
	s.riskSignalRepo = repo
}

// SetStatisticsReaders configures read-only access to ingestion-owned entity
// profiles and seen-value sets used by the statistical rule functions.
// Without them those functions fail explicitly.
func (s *DecisionService) SetStatisticsReaders(profiles ports.ProfileReader, seenValues ports.SeenValueReader) {
	if s == nil {
		return
	}
	s.profileReader = profiles
	s.seenValueReader = seenValues
}

func (s *DecisionService) SetAggregateRemoteMaxWait(maxWait time.Duration) {
	if s == nil {
		return
	}
	s.aggregateRemoteMaxWait = maxWait
}

type cacheMetricCounters struct {
	hits          uint64
	misses        uint64
	loads         uint64
	sharedResults uint64
	invalidations uint64
}

type cacheMetricSnapshot struct {
	Hits          uint64
	Misses        uint64
	Loads         uint64
	SharedResults uint64
	Invalidations uint64
}

type decisionCacheStatsSnapshot struct {
	Scenario         cacheMetricSnapshot
	LiveScenarios    cacheMetricSnapshot
	Iteration        cacheMetricSnapshot
	Rules            cacheMetricSnapshot
	TenantModel      cacheMetricSnapshot
	WorkflowRules    cacheMetricSnapshot
	ActiveWorkflows  cacheMetricSnapshot
	ActiveScreenings cacheMetricSnapshot
	ActiveScorings   cacheMetricSnapshot
}

type DecisionRuntimeMetrics struct {
	Preparation       PreparationMetrics        `json:"preparation"`
	PayloadSchemas    payload.Metrics           `json:"payload_schemas"`
	Cache             DecisionCacheMetrics      `json:"cache"`
	DBPool            *DBPoolStats              `json:"db_pool,omitempty"`
	Pressure          DecisionRuntimePressure   `json:"pressure"`
	AggregatePushdown AggregatePushdownMetrics  `json:"aggregate_pushdown"`
	BroadReadHelpers  BroadReadHelperMetrics    `json:"broad_read_helpers"`
	TenantDataReads   TenantDataReadMetrics     `json:"tenant_data_reads"`
	Evaluation        DecisionEvaluationMetrics `json:"evaluation"`
	// Anomaly is the anomaly runtime and training-protocol section (absent
	// when the process runs without the anomaly runtime).
	Anomaly *AnomalyRuntimeMetrics `json:"anomaly,omitempty"`
	// Monitors is the monitor section (set by the runtime-metrics handler;
	// absent without a database).
	Monitors *MonitorRuntimeMetrics `json:"monitors,omitempty"`
}

type DecisionRuntimePressure struct {
	Status                      string   `json:"status"`
	Reasons                     []string `json:"reasons,omitempty"`
	DBPoolSaturationPct         int      `json:"db_pool_saturation_pct"`
	AggregateRemoteErrorRatePct int      `json:"aggregate_remote_error_rate_pct"`
	AggregateOverloadRuleCount  int      `json:"aggregate_overload_rule_count"`
}

type DecisionCacheMetrics struct {
	Scenario         cacheMetricSnapshot `json:"scenario"`
	LiveScenarios    cacheMetricSnapshot `json:"live_scenarios"`
	Iteration        cacheMetricSnapshot `json:"iteration"`
	Rules            cacheMetricSnapshot `json:"rules"`
	TenantModel      cacheMetricSnapshot `json:"tenant_model"`
	WorkflowRules    cacheMetricSnapshot `json:"workflow_rules"`
	ActiveWorkflows  cacheMetricSnapshot `json:"active_workflows"`
	ActiveScreenings cacheMetricSnapshot `json:"active_screenings"`
	ActiveScorings   cacheMetricSnapshot `json:"active_scorings"`
	Total            cacheMetricSnapshot `json:"total"`
}

type AggregatePushdownMetrics struct {
	CompileSupportedCount            uint64                                   `json:"compile_supported_count"`
	CompileUnsupportedCount          uint64                                   `json:"compile_unsupported_count"`
	FallbackCount                    uint64                                   `json:"fallback_count"`
	FallbackAggregateNotEnabledCount uint64                                   `json:"fallback_aggregate_not_enabled_count"`
	FallbackRemoteCallFailedCount    uint64                                   `json:"fallback_remote_call_failed_count"`
	FallbackUnsupportedQueryCount    uint64                                   `json:"fallback_unsupported_query_count"`
	AggregateEvaluationCount         uint64                                   `json:"aggregate_evaluation_count"`
	CacheHitCount                    uint64                                   `json:"cache_hit_count"`
	SharedInflightCount              uint64                                   `json:"shared_inflight_count"`
	RemoteCallCount                  uint64                                   `json:"remote_call_count"`
	RemoteErrorCount                 uint64                                   `json:"remote_error_count"`
	AggregateLatencyTotalMicros      int64                                    `json:"aggregate_latency_total_micros"`
	AggregateLatencyP50Micros        int64                                    `json:"aggregate_latency_p50_micros"`
	AggregateLatencyP95Micros        int64                                    `json:"aggregate_latency_p95_micros"`
	AggregateLatencyP99Micros        int64                                    `json:"aggregate_latency_p99_micros"`
	RemoteLatencyTotalMicros         int64                                    `json:"remote_latency_total_micros"`
	RemoteLimiterWaitCount           uint64                                   `json:"remote_limiter_wait_count"`
	RemoteLimiterWaitTotalMicros     int64                                    `json:"remote_limiter_wait_total_micros"`
	RemoteConcurrencyLimit           int                                      `json:"remote_concurrency_limit"`
	TopRules                         map[string]asteval.AggregateRulePressure `json:"top_rules,omitempty"`
	TopShapes                        map[string]uint64                        `json:"top_shapes,omitempty"`
	TopRemoteShapes                  map[string]uint64                        `json:"top_remote_shapes,omitempty"`
}

type BroadReadHelperMetrics struct {
	RejectedCount          uint64            `json:"rejected_count"`
	RejectedByFunctionName map[string]uint64 `json:"rejected_by_function_name"`
}

func (s decisionCacheStatsSnapshot) total() cacheMetricSnapshot {
	snapshots := []cacheMetricSnapshot{
		s.Scenario,
		s.LiveScenarios,
		s.Iteration,
		s.Rules,
		s.TenantModel,
		s.WorkflowRules,
		s.ActiveWorkflows,
		s.ActiveScreenings,
		s.ActiveScorings,
	}
	var total cacheMetricSnapshot
	for _, snapshot := range snapshots {
		total.Hits += snapshot.Hits
		total.Misses += snapshot.Misses
		total.Loads += snapshot.Loads
		total.SharedResults += snapshot.SharedResults
		total.Invalidations += snapshot.Invalidations
	}
	return total
}

func (s decisionCacheStatsSnapshot) diff(previous decisionCacheStatsSnapshot) decisionCacheStatsSnapshot {
	return decisionCacheStatsSnapshot{
		Scenario:         s.Scenario.diff(previous.Scenario),
		LiveScenarios:    s.LiveScenarios.diff(previous.LiveScenarios),
		Iteration:        s.Iteration.diff(previous.Iteration),
		Rules:            s.Rules.diff(previous.Rules),
		TenantModel:      s.TenantModel.diff(previous.TenantModel),
		WorkflowRules:    s.WorkflowRules.diff(previous.WorkflowRules),
		ActiveWorkflows:  s.ActiveWorkflows.diff(previous.ActiveWorkflows),
		ActiveScreenings: s.ActiveScreenings.diff(previous.ActiveScreenings),
		ActiveScorings:   s.ActiveScorings.diff(previous.ActiveScorings),
	}
}

func (s cacheMetricSnapshot) diff(previous cacheMetricSnapshot) cacheMetricSnapshot {
	return cacheMetricSnapshot{
		Hits:          s.Hits - previous.Hits,
		Misses:        s.Misses - previous.Misses,
		Loads:         s.Loads - previous.Loads,
		SharedResults: s.SharedResults - previous.SharedResults,
		Invalidations: s.Invalidations - previous.Invalidations,
	}
}

func NewDecisionService(
	txManager ports.TransactionManager,
	idGen ports.IDGenerator,
	clock ports.Clock,
	dataModelReader ports.DataModelReader,
	scenarioRepo ports.ScenarioRepository,
	iterationRepo ports.ScenarioIterationRepository,
	ruleRepo ports.RuleRepository,
	tenantDataReader ports.TenantDataReader,
	decisionRepo ports.DecisionRepository,
	ruleExecRepo ports.RuleExecutionRepository,
	workflowRepo ports.WorkflowRepository,
	workflowRuleRepo ports.WorkflowRuleRepository,
	workflowCondRepo ports.WorkflowConditionRepository,
	workflowActionRepo ports.WorkflowActionRepository,
	workflowExecRepo ports.WorkflowExecutionRepository,
	snoozeRepo ports.RuleSnoozeRepository,
	outboxRepo ports.OutboxEventRepository,
	customListRepo ports.CustomListRepository,
	recordTagRepo ports.RecordTagRepository,
	riskRepo ports.RiskSnapshotRepository,
	ipFlagRepo ports.IPFlagRepository,
	screeningConfigRepo ports.ScreeningConfigRepository,
	screeningExecRepo ports.ScreeningExecutionRepository,
	scoringConfigRepo ports.ScoringConfigRepository,
	scoringRequestRepo ports.ScoringRequestRepository,
	workflowExecutionEnqueuer riverjobs.WorkflowExecutionEnqueuer,
	screeningExecutionEnqueuer riverjobs.ScreeningExecutionEnqueuer,
	scoringRequestEnqueuer riverjobs.ScoringRequestEnqueuer,
	outboxEventEnqueuer riverjobs.OutboxEventEnqueuer,
	aggregatePushdownMode string,
	aggregatePushdownAggregates []string,
	ruleEvaluationConcurrency int,
	scenarioEvaluationConcurrency int,
	aggregateRemoteConcurrency int,
	dbPoolStatsProvider DBPoolStatsProvider,
) DecisionService {
	if workflowExecutionEnqueuer == nil {
		workflowExecutionEnqueuer = riverjobs.NoopWorkflowExecutionEnqueuer{}
	}
	if screeningExecutionEnqueuer == nil {
		screeningExecutionEnqueuer = riverjobs.NoopScreeningExecutionEnqueuer{}
	}
	if scoringRequestEnqueuer == nil {
		scoringRequestEnqueuer = riverjobs.NoopScoringRequestEnqueuer{}
	}
	if outboxEventEnqueuer == nil {
		outboxEventEnqueuer = riverjobs.NoopOutboxEventEnqueuer{}
	}
	readMetrics := &tenantDataReadMetrics{}
	if tenantDataReader != nil {
		tenantDataReader = instrumentedTenantDataReader{reader: tenantDataReader, metrics: readMetrics}
	}
	return DecisionService{
		txManager:                     txManager,
		idGen:                         idGen,
		clock:                         clock,
		dataModelReader:               dataModelReader,
		scenarioRepo:                  scenarioRepo,
		iterationRepo:                 iterationRepo,
		ruleRepo:                      ruleRepo,
		tenantDataReader:              tenantDataReader,
		decisionRepo:                  decisionRepo,
		ruleExecRepo:                  ruleExecRepo,
		workflowRepo:                  workflowRepo,
		workflowRuleRepo:              workflowRuleRepo,
		workflowCondRepo:              workflowCondRepo,
		workflowActionRepo:            workflowActionRepo,
		workflowExecRepo:              workflowExecRepo,
		snoozeRepo:                    snoozeRepo,
		outboxRepo:                    outboxRepo,
		customListRepo:                customListRepo,
		recordTagRepo:                 recordTagRepo,
		riskRepo:                      riskRepo,
		ipFlagRepo:                    ipFlagRepo,
		screeningConfigRepo:           screeningConfigRepo,
		screeningExecRepo:             screeningExecRepo,
		scoringConfigRepo:             scoringConfigRepo,
		scoringRequestRepo:            scoringRequestRepo,
		workflowExecutionEnqueuer:     workflowExecutionEnqueuer,
		screeningExecutionEnqueuer:    screeningExecutionEnqueuer,
		scoringRequestEnqueuer:        scoringRequestEnqueuer,
		outboxEventEnqueuer:           outboxEventEnqueuer,
		aggregatePushdownMode:         aggregatePushdownMode,
		aggregatePushdownAggregates:   append([]string(nil), aggregatePushdownAggregates...),
		ruleEvaluationConcurrency:     ruleEvaluationConcurrency,
		scenarioEvaluationConcurrency: scenarioEvaluationConcurrency,
		aggregateRemoteConcurrency:    aggregateRemoteConcurrency,
		evaluationCache:               newDecisionEvaluationCache(decisionEvaluationCacheTTL),
		preparationMetrics:            &preparationMetrics{operation: newOperationMetricsState()},
		payloadValidator:              payload.NewValidator(),
		metadataLoadGroup:             &singleflight.Group{},
		dbPoolStatsProvider:           dbPoolStatsProvider,
		evaluationMetrics:             newEvaluationMetricsCollector(),
		tenantDataReadMetrics:         readMetrics,
	}
}

func (s DecisionService) EvaluateScenario(
	ctx context.Context,
	tenantID, scenarioID string,
	req DecisionEvaluationRequest,
) (result DecisionEvaluationResult, err error) {
	startedAt := time.Now()
	defer func() {
		s.evaluationMetrics.recordSingle(time.Since(startedAt), result.Triggered, err)
	}()
	return s.evaluateScenario(ctx, tenantID, scenarioID, req, asteval.NewEvaluationCache(), asteval.NewAggregateResultCache(), s.clock.Now())
}

func (s DecisionService) evaluateScenario(
	ctx context.Context,
	tenantID, scenarioID string,
	req DecisionEvaluationRequest,
	evalCache *asteval.EvaluationCache,
	aggregateCache *asteval.AggregateResultCache,
	evaluationNow time.Time,
) (result DecisionEvaluationResult, err error) {
	prepareStartedAt := time.Now()
	req, err = s.prepare(ctx, tenantID, req)
	if err != nil {
		return DecisionEvaluationResult{}, err
	}
	prepareMicros := time.Since(prepareStartedAt).Microseconds()
	timingStartedAt := time.Now()
	stageStartedAt := timingStartedAt
	timings := make(map[string]int64, 20)
	currentStage := "scenario_get"
	poolStatsBefore, hasPoolStats := s.snapshotDBPoolStats()
	cacheStatsBefore, hasCacheStats := s.snapshotCacheStats()
	markTiming := func(stage string) {
		now := time.Now()
		timings[stage+"_us"] = now.Sub(stageStartedAt).Microseconds()
		stageStartedAt = now
	}
	defer func() {
		if err == nil {
			return
		}
		timings[currentStage+"_failed_us"] = time.Since(stageStartedAt).Microseconds()
		logDecisionEvaluationTimings(
			tenantID,
			scenarioID,
			req,
			timings,
			timingStartedAt,
			false,
			0,
			0,
			0,
			0,
			0,
			0,
			append(
				[]any{
					"failed_stage", currentStage,
					"error", err.Error(),
				},
				append(cacheStatsAttrs(s.snapshotCacheStatsOrZero(cacheStatsBefore, hasCacheStats)), s.dbPoolStatsAttrs(poolStatsBefore, hasPoolStats)...)...,
			)...,
		)
	}()

	scn, err := s.getScenario(ctx, tenantID, scenarioID)
	if err != nil {
		return DecisionEvaluationResult{}, err
	}
	markTiming("scenario_get")
	if scn.LiveIterationID == nil {
		return DecisionEvaluationResult{}, fmt.Errorf("scenario has no live iteration")
	}
	currentStage = "iteration_get"
	iteration, err := s.getIteration(ctx, tenantID, scenarioID, *scn.LiveIterationID)
	if err != nil {
		return DecisionEvaluationResult{}, err
	}
	markTiming("iteration_get")
	if req.ObjectType != scn.TriggerObjectType {
		return DecisionEvaluationResult{}, fmt.Errorf("object_type does not match scenario trigger object type")
	}
	model := req.prepared.model
	anomalyReq := req.anomaly
	if anomalyReq == nil {
		anomalyReq = s.anomalyRequestFor(ctx, tenantID, req, evaluationNow)
	}
	anomalyScenario := anomalyReq.forScenario()
	runtime := asteval.Runtime{
		TenantID:                    tenantID,
		ObjectID:                    req.ObjectID,
		ObjectType:                  req.ObjectType,
		Fields:                      req.Fields,
		Now:                         evaluationNow,
		Model:                       &model,
		TenantDataReader:            req.prepared.reader,
		CustomListRepo:              s.customListRepo,
		RecordTagRepo:               s.recordTagRepo,
		RiskRepo:                    s.riskRepo,
		IPFlagRepo:                  s.ipFlagRepo,
		GeoIPLookup:                 s.geoIPLookup,
		NetworkOwnerLookup:          s.networkOwnerLookup,
		RiskSignalRepo:              s.riskSignalRepo,
		ProfileReader:               s.profileReader,
		SeenValueReader:             s.seenValueReader,
		DecisionRepo:                s.decisionRepo,
		AggregatePushdownMode:       s.aggregatePushdownMode,
		AggregatePushdownAggregates: s.aggregatePushdownAggregates,
		AggregateRemoteConcurrency:  s.aggregateRemoteConcurrency,
		AggregateRemoteMaxWait:      s.aggregateRemoteMaxWait,
		EvaluationSemantics:         iteration.EvaluationSemantics,
		EvalCache:                   evalCache,
		AggregateResultCache:        aggregateCache,
		RelatedPathCache:            asteval.NewRelatedPathCache(),
		GeoIPResultCache:            asteval.NewGeoIPResultCache(),
		NetworkOwnerResultCache:     asteval.NewNetworkOwnerResultCache(),
		RiskSignalCache:             asteval.NewRiskSignalCache(),
		StatisticsCache:             asteval.NewStatisticsCache(),
		TriggerIngestedAt:           req.prepared.triggerIngestedAt,
		TriggerIngestedAtSource:     req.prepared.triggerIngestedAtSource,
		DecisionRequestedAt:         req.requestedAt,
	}
	if anomalyScenario != nil {
		runtime.Anomaly = anomalyScenario
	}
	currentStage = "trigger_eval"
	triggered, err := asteval.EvaluateFormula(ctx, iteration.TriggerFormula, runtime)
	if err != nil {
		return DecisionEvaluationResult{}, err
	}
	markTiming("trigger_eval")
	if !triggered {
		logDecisionEvaluationTimings(
			tenantID,
			scenarioID,
			req,
			timings,
			timingStartedAt,
			false,
			0,
			0,
			0,
			0,
			0,
			0,
			s.dbPoolStatsAttrs(poolStatsBefore, hasPoolStats)...,
		)
		return DecisionEvaluationResult{
			Triggered:     false,
			ModelRevision: model.RevisionID,
			Timings:       buildSingleScenarioTimings(prepareMicros, timings, timingStartedAt),
		}, nil
	}

	currentStage = "rules_list"
	rules, err := s.getRules(ctx, tenantID, scenarioID, iteration.ID)
	if err != nil {
		return DecisionEvaluationResult{}, err
	}
	markTiming("rules_list")
	now := s.clock.Now()
	currentStage = "snoozes_list"
	activeSnoozes, err := s.snoozeRepo.ListActive(ctx, tenantID, scenarioID, req.ObjectType, req.ObjectID, now)
	if err != nil {
		return DecisionEvaluationResult{}, err
	}
	markTiming("snoozes_list")
	activeSnoozeGroups := make(map[string]struct{}, len(activeSnoozes))
	for _, item := range activeSnoozes {
		activeSnoozeGroups[item.SnoozeGroupID] = struct{}{}
	}
	decisionID := s.idGen.New().String()
	currentStage = "rules_eval"
	evaluatedRules, err := evaluateRules(ctx, rules, runtime, activeSnoozeGroups, s.ruleEvaluationConcurrency)
	if err != nil {
		return DecisionEvaluationResult{}, err
	}
	markTiming("rules_eval")
	if anomalyReq.relevant() {
		// Feature vectors are logged for every decision on the object type,
		// whether or not a rule scored; vectors a rule already needed are
		// reused, and every vector is evaluated once per request.
		currentStage = "anomaly_features"
		anomalyReq.collect(ctx, runtime)
		markTiming("anomaly_features")
		// Candidates in shadow score the same vectors in memory (once per
		// request); their rows are written after the decision committed.
		anomalyReq.scoreShadows(ctx, runtime)
		markTiming("anomaly_shadow")
	}

	score := 0
	ruleExecs := make([]decision.RuleExecution, 0, len(evaluatedRules))
	for _, evaluatedRule := range evaluatedRules {
		exec := newRuleExecution(
			now,
			decisionID,
			evaluatedRule.Rule,
			evaluatedRule.Matched,
			evaluatedRule.Evaluation,
		)
		exec.ID = s.idGen.New().String()
		if evaluatedRule.Skipped {
			exec.Outcome = "skipped"
			exec.SkipReason = evaluatedRule.SkipReason
		}
		if evaluatedRule.Snoozed {
			exec.Outcome = "snoozed"
			ruleExecs = append(ruleExecs, exec)
			continue
		}
		if evaluatedRule.Matched {
			score += evaluatedRule.Rule.ScoreModifier
		}
		ruleExecs = append(ruleExecs, exec)
	}
	currentStage = "decision_build"
	markTiming("decision_build")

	item := decision.Decision{
		ID:                  decisionID,
		TenantID:            tenantID,
		ScenarioID:          scenarioID,
		ScenarioIterationID: iteration.ID,
		ObjectID:            req.ObjectID,
		ObjectType:          req.ObjectType,
		Outcome:             outcomeFromScore(score, iteration),
		Score:               score,
		Triggered:           true,
		CreatedAt:           now,
	}
	requestBody, err := req.JSONBody()
	if err != nil {
		return DecisionEvaluationResult{}, err
	}
	item.RequestBody = requestBody
	currentStage = "inline_screening"
	item, inlineExecs, inlineResults, err := s.evaluateInlineScreenings(ctx, item, req.Fields)
	if err != nil {
		return DecisionEvaluationResult{}, err
	}
	markTiming("inline_screening")

	var stored decision.Decision
	var storedExecs []decision.RuleExecution
	currentStage = "workflow_build"
	workflowBuildStartedAt := time.Now()
	workflowEffects, err := s.buildWorkflowExecutions(ctx, item, ruleExecs, runtime)
	if err != nil {
		return DecisionEvaluationResult{}, err
	}
	workflowExecs := workflowEffects.executions
	workflowBuiltAt := time.Now()
	timings["workflow_build_us"] = workflowBuiltAt.Sub(workflowBuildStartedAt).Microseconds()
	stageStartedAt = workflowBuiltAt
	currentStage = "screening_build"
	screeningBuildStartedAt := time.Now()
	screeningExecs, err := s.buildScreeningExecutions(ctx, item, req.Fields)
	if err != nil {
		return DecisionEvaluationResult{}, err
	}
	screeningExecs = append(inlineExecs, screeningExecs...)
	screeningBuiltAt := time.Now()
	timings["screening_build_us"] = screeningBuiltAt.Sub(screeningBuildStartedAt).Microseconds()
	stageStartedAt = screeningBuiltAt
	currentStage = "scoring_build"
	scoringBuildStartedAt := time.Now()
	scoringReqs, err := s.buildScoringRequests(ctx, item)
	if err != nil {
		return DecisionEvaluationResult{}, err
	}
	scoringBuiltAt := time.Now()
	timings["scoring_build_us"] = scoringBuiltAt.Sub(scoringBuildStartedAt).Microseconds()
	stageStartedAt = scoringBuiltAt

	var storedWorkflowExecs []workflow.Execution
	var storedScreeningExecs []screening.Execution
	var storedScoringReqs []scoring.Request
	var outboxEventCount int
	txTimings := &ports.TransactionTimings{}
	currentStage = "tx_begin"
	if req.staged != nil {
		ctx = req.staged.ctx
	}
	persist := func(store ports.MutationStore) error {
		txStartedAt := time.Now()
		txStageStartedAt := txStartedAt
		markTxTiming := func(stage string) {
			txNow := time.Now()
			timings["tx_"+stage+"_us"] = txNow.Sub(txStageStartedAt).Microseconds()
			txStageStartedAt = txNow
		}

		var err error
		logRows, lineage := anomalyReq.claim(item.ID, anomalyScenario.aliases())
		if len(logRows) > 0 {
			// The decision's feature vectors, one multi-row INSERT in the
			// decision transaction under a savepoint: a vector exists only if
			// its decision committed, and a failed insert rolls back only the
			// vectors (the decision commits; its lineage says
			// feature_log_write_failed). Written before the decision row so
			// the lineage stored with the decision already says which.
			currentStage = "tx_anomaly_feature_log_insert"
			if err = s.anomalyLog.WriteFeatureLog(ctx, store.RawTx(), logRows); err != nil {
				var rolledBack *ports.FeatureLogWriteError
				if !errors.As(err, &rolledBack) {
					return err
				}
				anomalyReq.logWriteFailed(logRows, lineage, rolledBack.Err)
			}
			markTxTiming("anomaly_feature_log_insert")
		}
		if lineage != nil {
			if item.AnomalyLineage, err = json.Marshal(lineage); err != nil {
				return err
			}
		}
		currentStage = "tx_decision_insert"
		stored, err = store.Decisions().Create(ctx, item)
		if err != nil {
			return err
		}
		markTxTiming("decision_insert")
		currentStage = "tx_training_exclusion_insert"
		if exclusion, ok := training.ForDecisionOutcome(stored, s.idGen.New().String(), stored.CreatedAt); ok {
			// Local write in the decision transaction, keyed by decision id:
			// committed or rolled back with the decision, a replay is a no-op.
			if _, err = store.TrainingExclusions().CreateMany(ctx, []training.Exclusion{exclusion}); err != nil {
				return err
			}
		}
		markTxTiming("training_exclusion_insert")
		currentStage = "tx_rule_exec_insert"
		storedExecs, err = store.RuleExecutions().CreateMany(ctx, ruleExecs)
		if err != nil {
			return err
		}
		markTxTiming("rule_exec_insert")
		currentStage = "tx_workflow_insert"
		storedWorkflowExecs, err = store.WorkflowExecutions().CreateMany(ctx, workflowExecs)
		if err != nil {
			return err
		}
		for _, item := range storedWorkflowExecs {
			if err := s.workflowExecutionEnqueuer.EnqueueTx(ctx, store.RawTx(), item.TenantID, item.ID, nil); err != nil {
				return err
			}
		}
		markTxTiming("workflow_insert")
		currentStage = "tx_risk_signal_insert"
		if len(workflowEffects.riskSignals) > 0 {
			// Local write in the decision transaction: committed or rolled back
			// with the decision; no dispatch or outbox is involved.
			if _, err = store.RiskSignals().CreateMany(ctx, workflowEffects.riskSignals); err != nil {
				return err
			}
		}
		markTxTiming("risk_signal_insert")
		currentStage = "tx_screening_insert"
		storedScreeningExecs, err = store.ScreeningExecutions().CreateMany(ctx, screeningExecs)
		if err != nil {
			return err
		}
		for _, item := range storedScreeningExecs {
			if item.Status != screening.ExecutionStatusPending {
				continue
			}
			if err := s.screeningExecutionEnqueuer.EnqueueTx(ctx, store.RawTx(), item.TenantID, item.ID, nil); err != nil {
				return err
			}
		}
		for _, evidence := range inlineResults {
			if err := s.InlineScreening.Persist(ctx, store.RawTx(), evidence); err != nil {
				return err
			}
		}
		markTxTiming("screening_insert")
		currentStage = "tx_scoring_insert"
		storedScoringReqs, err = store.ScoringRequests().CreateMany(ctx, scoringReqs)
		if err != nil {
			return err
		}
		for _, item := range storedScoringReqs {
			if err := s.scoringRequestEnqueuer.EnqueueTx(ctx, store.RawTx(), item.TenantID, item.ID, nil); err != nil {
				return err
			}
		}
		markTxTiming("scoring_insert")
		currentStage = "tx_outbox_build"
		outboxEvents, err := s.buildOutboxEvents(stored, storedWorkflowExecs, storedScreeningExecs, storedScoringReqs)
		if err != nil {
			return err
		}
		outboxEventCount = len(outboxEvents)
		markTxTiming("outbox_build")
		currentStage = "tx_outbox_insert"
		storedOutboxEvents, err := store.OutboxEvents().CreateMany(ctx, outboxEvents)
		if err == nil {
			for _, item := range storedOutboxEvents {
				if enqueueErr := s.outboxEventEnqueuer.EnqueueTx(ctx, store.RawTx(), item.TenantID, item.ID, nil); enqueueErr != nil {
					return enqueueErr
				}
			}
		}
		markTxTiming("outbox_insert")
		timings["tx_body_total_us"] = time.Since(txStartedAt).Microseconds()
		return err
	}
	if req.staged != nil {
		plan := req.staged
		plan.save = func(store ports.MutationStore) error {
			if e := persist(store); e != nil {
				return e
			}
			plan.result = DecisionEvaluationResult{ModelRevision: model.RevisionID, Triggered: true, Decision: &stored, RuleExecutions: storedExecs}
			return nil
		}
		return DecisionEvaluationResult{ModelRevision: model.RevisionID, Triggered: true, Decision: &item, RuleExecutions: ruleExecs}, nil
	}
	err = s.txManager.Run(ports.WithDecisionPersistence(ports.WithTransactionTimings(ctx, txTimings)), persist)
	if err != nil {
		return DecisionEvaluationResult{}, err
	}
	anomalyReq.afterCommit()
	timings["tx_begin_us"] = txTimings.BeginMicros
	timings["tx_manager_body_us"] = txTimings.BodyMicros
	timings["tx_commit_us"] = txTimings.CommitMicros
	currentStage = "tx_total"
	markTiming("tx_total")
	logDecisionEvaluationTimings(
		tenantID,
		scenarioID,
		req,
		timings,
		timingStartedAt,
		true,
		len(rules),
		len(storedExecs),
		len(storedWorkflowExecs),
		len(storedScreeningExecs),
		len(storedScoringReqs),
		outboxEventCount,
		append(cacheStatsAttrs(s.snapshotCacheStatsOrZero(cacheStatsBefore, hasCacheStats)), s.dbPoolStatsAttrs(poolStatsBefore, hasPoolStats)...)...,
	)

	return DecisionEvaluationResult{
		ModelRevision:  model.RevisionID,
		Triggered:      true,
		Decision:       &stored,
		RuleExecutions: storedExecs,
		Timings:        buildSingleScenarioTimings(prepareMicros, timings, timingStartedAt),
	}, nil
}

func buildSingleScenarioTimings(prepareMicros int64, timings map[string]int64, startedAt time.Time) EvaluationTimings {
	return EvaluationTimings{
		PrepareMicros:   prepareMicros,
		MetadataMicros:  timings["scenario_get_us"] + timings["iteration_get_us"] + timings["rules_list_us"] + timings["snoozes_list_us"],
		TriggerMicros:   timings["trigger_eval_us"],
		RulesMicros:     timings["rules_eval_us"],
		AnomalyMicros:   timings["anomaly_features_us"] + timings["anomaly_shadow_us"],
		ScreeningMicros: timings["inline_screening_us"],
		PersistMicros:   timings["tx_total_us"],
		TotalMicros:     prepareMicros + time.Since(startedAt).Microseconds(),
	}
}

func logDecisionEvaluationTimings(
	tenantID string,
	scenarioID string,
	req DecisionEvaluationRequest,
	timings map[string]int64,
	startedAt time.Time,
	triggered bool,
	ruleCount int,
	ruleExecutionCount int,
	workflowExecutionCount int,
	screeningExecutionCount int,
	scoringRequestCount int,
	outboxEventCount int,
	extraAttrs ...any,
) {
	attrs := []any{
		"tenant_id", tenantID,
		"scenario_id", scenarioID,
		"object_id", req.ObjectID,
		"object_type", req.ObjectType,
		"triggered", triggered,
		"field_count", len(req.Fields),
		"rule_count", ruleCount,
		"rule_execution_count", ruleExecutionCount,
		"workflow_execution_count", workflowExecutionCount,
		"screening_execution_count", screeningExecutionCount,
		"scoring_request_count", scoringRequestCount,
		"outbox_event_count", outboxEventCount,
		"total_us", time.Since(startedAt).Microseconds(),
	}
	attrs = append(attrs, extraAttrs...)
	for stage, duration := range timings {
		attrs = append(attrs, stage, duration)
	}
	slog.Default().Debug("decision evaluation timings", attrs...)
}

func cacheStatsAttrs(delta decisionCacheStatsSnapshot) []any {
	total := delta.total()
	return []any{
		"cache_total_hits", total.Hits,
		"cache_total_misses", total.Misses,
		"cache_total_loads", total.Loads,
		"cache_total_shared_results", total.SharedResults,
		"cache_total_invalidations", total.Invalidations,
		"cache_scenario_hits", delta.Scenario.Hits,
		"cache_scenario_misses", delta.Scenario.Misses,
		"cache_scenario_loads", delta.Scenario.Loads,
		"cache_iteration_hits", delta.Iteration.Hits,
		"cache_iteration_misses", delta.Iteration.Misses,
		"cache_iteration_loads", delta.Iteration.Loads,
		"cache_rules_hits", delta.Rules.Hits,
		"cache_rules_misses", delta.Rules.Misses,
		"cache_rules_loads", delta.Rules.Loads,
		"cache_tenant_model_hits", delta.TenantModel.Hits,
		"cache_tenant_model_misses", delta.TenantModel.Misses,
		"cache_tenant_model_loads", delta.TenantModel.Loads,
		"cache_workflow_rules_hits", delta.WorkflowRules.Hits,
		"cache_workflow_rules_misses", delta.WorkflowRules.Misses,
		"cache_active_workflows_hits", delta.ActiveWorkflows.Hits,
		"cache_active_workflows_misses", delta.ActiveWorkflows.Misses,
		"cache_active_screenings_hits", delta.ActiveScreenings.Hits,
		"cache_active_screenings_misses", delta.ActiveScreenings.Misses,
		"cache_active_scorings_hits", delta.ActiveScorings.Hits,
		"cache_active_scorings_misses", delta.ActiveScorings.Misses,
	}
}

func liveScenarioCacheStatsAttrs(delta decisionCacheStatsSnapshot) []any {
	return []any{
		"cache_live_scenarios_hits", delta.LiveScenarios.Hits,
		"cache_live_scenarios_misses", delta.LiveScenarios.Misses,
		"cache_live_scenarios_loads", delta.LiveScenarios.Loads,
		"cache_live_scenarios_shared_results", delta.LiveScenarios.SharedResults,
		"cache_live_scenarios_invalidations", delta.LiveScenarios.Invalidations,
	}
}

func (s DecisionService) snapshotDBPoolStats() (DBPoolStats, bool) {
	if s.dbPoolStatsProvider == nil {
		return DBPoolStats{}, false
	}
	return s.dbPoolStatsProvider(), true
}

func (s DecisionService) snapshotCacheStats() (decisionCacheStatsSnapshot, bool) {
	if s.evaluationCache == nil {
		return decisionCacheStatsSnapshot{}, false
	}
	return s.evaluationCache.snapshotStats(), true
}

func (s DecisionService) snapshotCacheStatsOrZero(before decisionCacheStatsSnapshot, ok bool) decisionCacheStatsSnapshot {
	if !ok || s.evaluationCache == nil {
		return decisionCacheStatsSnapshot{}
	}
	after := s.evaluationCache.snapshotStats()
	return after.diff(before)
}

func (s DecisionService) dbPoolStatsAttrs(before DBPoolStats, ok bool) []any {
	if !ok || s.dbPoolStatsProvider == nil {
		return nil
	}
	after := s.dbPoolStatsProvider()
	return []any{
		"db_pool_max_conns", after.MaxConns,
		"db_pool_total_conns", after.TotalConns,
		"db_pool_acquired_conns", after.AcquiredConns,
		"db_pool_idle_conns", after.IdleConns,
		"db_pool_constructing_conns", after.ConstructingConns,
		"db_pool_acquire_count_delta", after.AcquireCount - before.AcquireCount,
		"db_pool_acquire_duration_delta_us", after.AcquireDurationMicros - before.AcquireDurationMicros,
		"db_pool_empty_acquire_count_delta", after.EmptyAcquireCount - before.EmptyAcquireCount,
		"db_pool_empty_acquire_wait_delta_us", after.EmptyAcquireWaitMicros - before.EmptyAcquireWaitMicros,
		"db_pool_canceled_acquire_count_delta", after.CanceledAcquireCount - before.CanceledAcquireCount,
	}
}

func (s DecisionService) getScenario(ctx context.Context, tenantID, scenarioID string) (scenarioDomain.Scenario, error) {
	now := time.Now()
	if s.evaluationCache != nil {
		if item, ok := s.evaluationCache.getScenario(tenantID, scenarioID, now); ok {
			s.evaluationCache.recordScenarioHit()
			return item, nil
		}
		s.evaluationCache.recordScenarioMiss()
	}
	if s.metadataLoadGroup == nil {
		item, err := s.scenarioRepo.GetByID(ctx, tenantID, scenarioID)
		if err != nil {
			return scenarioDomain.Scenario{}, err
		}
		if s.evaluationCache != nil {
			s.evaluationCache.recordScenarioLoad()
		}
		if s.evaluationCache != nil {
			s.evaluationCache.setScenario(tenantID, scenarioID, item, now)
		}
		return item, nil
	}
	value, err, shared := s.metadataLoadGroup.Do("scenario:"+scenarioCacheKey(tenantID, scenarioID), func() (interface{}, error) {
		loadNow := time.Now()
		if s.evaluationCache != nil {
			if item, ok := s.evaluationCache.getScenario(tenantID, scenarioID, loadNow); ok {
				return item, nil
			}
		}
		item, err := s.scenarioRepo.GetByID(ctx, tenantID, scenarioID)
		if err != nil {
			return scenarioDomain.Scenario{}, err
		}
		if s.evaluationCache != nil {
			s.evaluationCache.recordScenarioLoad()
			s.evaluationCache.setScenario(tenantID, scenarioID, item, loadNow)
		}
		return cloneScenario(item), nil
	})
	if err != nil {
		return scenarioDomain.Scenario{}, err
	}
	if s.evaluationCache != nil && shared {
		s.evaluationCache.recordScenarioShared()
	}
	item, ok := value.(scenarioDomain.Scenario)
	if !ok {
		return scenarioDomain.Scenario{}, fmt.Errorf("unexpected scenario cache load type %T", value)
	}
	return cloneScenario(item), nil
}

func (s DecisionService) getIteration(ctx context.Context, tenantID, scenarioID, iterationID string) (scenarioDomain.Iteration, error) {
	now := time.Now()
	if s.evaluationCache != nil {
		if item, ok := s.evaluationCache.getIteration(tenantID, scenarioID, iterationID, now); ok {
			s.evaluationCache.recordIterationHit()
			return item, nil
		}
		s.evaluationCache.recordIterationMiss()
	}
	if s.metadataLoadGroup == nil {
		item, err := s.iterationRepo.GetByID(ctx, tenantID, scenarioID, iterationID)
		if err != nil {
			return scenarioDomain.Iteration{}, err
		}
		if s.evaluationCache != nil {
			s.evaluationCache.recordIterationLoad()
		}
		if s.evaluationCache != nil {
			s.evaluationCache.setIteration(tenantID, scenarioID, iterationID, item, now)
		}
		return item, nil
	}
	value, err, shared := s.metadataLoadGroup.Do("iteration:"+iterationCacheKey(tenantID, scenarioID, iterationID), func() (interface{}, error) {
		loadNow := time.Now()
		if s.evaluationCache != nil {
			if item, ok := s.evaluationCache.getIteration(tenantID, scenarioID, iterationID, loadNow); ok {
				return item, nil
			}
		}
		item, err := s.iterationRepo.GetByID(ctx, tenantID, scenarioID, iterationID)
		if err != nil {
			return scenarioDomain.Iteration{}, err
		}
		if s.evaluationCache != nil {
			s.evaluationCache.recordIterationLoad()
			s.evaluationCache.setIteration(tenantID, scenarioID, iterationID, item, loadNow)
		}
		return cloneIteration(item), nil
	})
	if err != nil {
		return scenarioDomain.Iteration{}, err
	}
	if s.evaluationCache != nil && shared {
		s.evaluationCache.recordIterationShared()
	}
	item, ok := value.(scenarioDomain.Iteration)
	if !ok {
		return scenarioDomain.Iteration{}, fmt.Errorf("unexpected iteration cache load type %T", value)
	}
	return cloneIteration(item), nil
}

func (s DecisionService) getRules(ctx context.Context, tenantID, scenarioID, iterationID string) ([]scenarioDomain.Rule, error) {
	now := time.Now()
	if s.evaluationCache != nil {
		if items, ok := s.evaluationCache.getRules(tenantID, scenarioID, iterationID, now); ok {
			s.evaluationCache.recordRulesHit()
			return items, nil
		}
		s.evaluationCache.recordRulesMiss()
	}
	if s.metadataLoadGroup == nil {
		items, err := s.ruleRepo.ListByIteration(ctx, tenantID, scenarioID, iterationID)
		if err != nil {
			return nil, err
		}
		if s.evaluationCache != nil {
			s.evaluationCache.recordRulesLoad()
		}
		if s.evaluationCache != nil {
			s.evaluationCache.setRules(tenantID, scenarioID, iterationID, items, now)
		}
		return items, nil
	}
	value, err, shared := s.metadataLoadGroup.Do("rules:"+iterationCacheKey(tenantID, scenarioID, iterationID), func() (interface{}, error) {
		loadNow := time.Now()
		if s.evaluationCache != nil {
			if items, ok := s.evaluationCache.getRules(tenantID, scenarioID, iterationID, loadNow); ok {
				return items, nil
			}
		}
		items, err := s.ruleRepo.ListByIteration(ctx, tenantID, scenarioID, iterationID)
		if err != nil {
			return nil, err
		}
		if s.evaluationCache != nil {
			s.evaluationCache.recordRulesLoad()
			s.evaluationCache.setRules(tenantID, scenarioID, iterationID, items, loadNow)
		}
		return cloneScenarioRules(items), nil
	})
	if err != nil {
		return nil, err
	}
	if s.evaluationCache != nil && shared {
		s.evaluationCache.recordRulesShared()
	}
	items, ok := value.([]scenarioDomain.Rule)
	if !ok {
		return nil, fmt.Errorf("unexpected rules cache load type %T", value)
	}
	return cloneScenarioRules(items), nil
}

func (s DecisionService) getTenantModel(ctx context.Context, tenantID string) (ports.TenantModel, error) {
	now := time.Now()
	if s.evaluationCache != nil {
		if item, ok := s.evaluationCache.getTenantModel(tenantID, now); ok {
			s.evaluationCache.recordTenantModelHit()
			return item, nil
		}
		s.evaluationCache.recordTenantModelMiss()
	}
	if s.metadataLoadGroup == nil {
		item, err := s.dataModelReader.GetTenantModel(ctx, tenantID)
		if err != nil {
			return ports.TenantModel{}, err
		}
		if s.evaluationCache != nil {
			s.evaluationCache.recordTenantModelLoad()
		}
		if s.evaluationCache != nil {
			s.evaluationCache.setTenantModel(tenantID, item, now)
		}
		return item, nil
	}
	value, err, shared := s.metadataLoadGroup.Do("tenant-model:"+tenantID, func() (interface{}, error) {
		loadNow := time.Now()
		if s.evaluationCache != nil {
			if item, ok := s.evaluationCache.getTenantModel(tenantID, loadNow); ok {
				return item, nil
			}
		}
		item, err := s.dataModelReader.GetTenantModel(ctx, tenantID)
		if err != nil {
			return ports.TenantModel{}, err
		}
		if s.evaluationCache != nil {
			s.evaluationCache.recordTenantModelLoad()
			s.evaluationCache.setTenantModel(tenantID, item, loadNow)
		}
		return cloneTenantModel(item), nil
	})
	if err != nil {
		return ports.TenantModel{}, err
	}
	if s.evaluationCache != nil && shared {
		s.evaluationCache.recordTenantModelShared()
	}
	item, ok := value.(ports.TenantModel)
	if !ok {
		return ports.TenantModel{}, fmt.Errorf("unexpected tenant model cache load type %T", value)
	}
	return cloneTenantModel(item), nil
}

func (s DecisionService) getWorkflowRules(ctx context.Context, tenantID, scenarioID string) ([]workflow.Rule, error) {
	now := time.Now()
	if s.evaluationCache != nil {
		if items, ok := s.evaluationCache.getWorkflowRules(tenantID, scenarioID, now); ok {
			s.evaluationCache.recordWorkflowRulesHit()
			return items, nil
		}
		s.evaluationCache.recordWorkflowRulesMiss()
	}
	if s.metadataLoadGroup == nil {
		items, err := s.workflowRuleRepo.ListByScenario(ctx, tenantID, scenarioID)
		if err != nil {
			return nil, err
		}
		if s.evaluationCache != nil {
			s.evaluationCache.recordWorkflowRulesLoad()
		}
		if s.evaluationCache != nil {
			s.evaluationCache.setWorkflowRules(tenantID, scenarioID, items, now)
		}
		return items, nil
	}
	value, err, shared := s.metadataLoadGroup.Do("workflow-rules:"+scenarioCacheKey(tenantID, scenarioID), func() (interface{}, error) {
		loadNow := time.Now()
		if s.evaluationCache != nil {
			if items, ok := s.evaluationCache.getWorkflowRules(tenantID, scenarioID, loadNow); ok {
				return items, nil
			}
		}
		items, err := s.workflowRuleRepo.ListByScenario(ctx, tenantID, scenarioID)
		if err != nil {
			return nil, err
		}
		if s.evaluationCache != nil {
			s.evaluationCache.recordWorkflowRulesLoad()
			s.evaluationCache.setWorkflowRules(tenantID, scenarioID, items, loadNow)
		}
		return cloneWorkflowRules(items), nil
	})
	if err != nil {
		return nil, err
	}
	if s.evaluationCache != nil && shared {
		s.evaluationCache.recordWorkflowRulesShared()
	}
	items, ok := value.([]workflow.Rule)
	if !ok {
		return nil, fmt.Errorf("unexpected workflow rules cache load type %T", value)
	}
	return cloneWorkflowRules(items), nil
}

func (s DecisionService) getActiveWorkflows(ctx context.Context, tenantID, scenarioID string) ([]workflow.Definition, error) {
	now := time.Now()
	if s.evaluationCache != nil {
		if items, ok := s.evaluationCache.getActiveWorkflows(tenantID, scenarioID, now); ok {
			s.evaluationCache.recordActiveWorkflowsHit()
			return items, nil
		}
		s.evaluationCache.recordActiveWorkflowsMiss()
	}
	if s.metadataLoadGroup == nil {
		items, err := s.workflowRepo.ListActiveByScenario(ctx, tenantID, scenarioID)
		if err != nil {
			return nil, err
		}
		if s.evaluationCache != nil {
			s.evaluationCache.recordActiveWorkflowsLoad()
		}
		if s.evaluationCache != nil {
			s.evaluationCache.setActiveWorkflows(tenantID, scenarioID, items, now)
		}
		return items, nil
	}
	value, err, shared := s.metadataLoadGroup.Do("active-workflows:"+scenarioCacheKey(tenantID, scenarioID), func() (interface{}, error) {
		loadNow := time.Now()
		if s.evaluationCache != nil {
			if items, ok := s.evaluationCache.getActiveWorkflows(tenantID, scenarioID, loadNow); ok {
				return items, nil
			}
		}
		items, err := s.workflowRepo.ListActiveByScenario(ctx, tenantID, scenarioID)
		if err != nil {
			return nil, err
		}
		if s.evaluationCache != nil {
			s.evaluationCache.recordActiveWorkflowsLoad()
			s.evaluationCache.setActiveWorkflows(tenantID, scenarioID, items, loadNow)
		}
		return cloneWorkflowDefinitions(items), nil
	})
	if err != nil {
		return nil, err
	}
	if s.evaluationCache != nil && shared {
		s.evaluationCache.recordActiveWorkflowsShared()
	}
	items, ok := value.([]workflow.Definition)
	if !ok {
		return nil, fmt.Errorf("unexpected workflows cache load type %T", value)
	}
	return cloneWorkflowDefinitions(items), nil
}

func (s DecisionService) getActiveScreeningConfigs(ctx context.Context, tenantID, scenarioID string) ([]screening.Config, error) {
	now := time.Now()
	if s.evaluationCache != nil {
		if items, ok := s.evaluationCache.getActiveScreeningConfigs(tenantID, scenarioID, now); ok {
			s.evaluationCache.recordActiveScreeningsHit()
			return items, nil
		}
		s.evaluationCache.recordActiveScreeningsMiss()
	}
	if s.metadataLoadGroup == nil {
		items, err := s.screeningConfigRepo.ListActiveByScenario(ctx, tenantID, scenarioID)
		if err != nil {
			return nil, err
		}
		if s.evaluationCache != nil {
			s.evaluationCache.recordActiveScreeningsLoad()
		}
		if s.evaluationCache != nil {
			s.evaluationCache.setActiveScreeningConfigs(tenantID, scenarioID, items, now)
		}
		return items, nil
	}
	value, err, shared := s.metadataLoadGroup.Do("active-screening:"+scenarioCacheKey(tenantID, scenarioID), func() (interface{}, error) {
		loadNow := time.Now()
		if s.evaluationCache != nil {
			if items, ok := s.evaluationCache.getActiveScreeningConfigs(tenantID, scenarioID, loadNow); ok {
				return items, nil
			}
		}
		items, err := s.screeningConfigRepo.ListActiveByScenario(ctx, tenantID, scenarioID)
		if err != nil {
			return nil, err
		}
		if s.evaluationCache != nil {
			s.evaluationCache.recordActiveScreeningsLoad()
			s.evaluationCache.setActiveScreeningConfigs(tenantID, scenarioID, items, loadNow)
		}
		return cloneScreeningConfigs(items), nil
	})
	if err != nil {
		return nil, err
	}
	if s.evaluationCache != nil && shared {
		s.evaluationCache.recordActiveScreeningsShared()
	}
	items, ok := value.([]screening.Config)
	if !ok {
		return nil, fmt.Errorf("unexpected screening configs cache load type %T", value)
	}
	return cloneScreeningConfigs(items), nil
}

func (s DecisionService) getActiveScoringConfigs(ctx context.Context, tenantID, scenarioID string) ([]scoring.Config, error) {
	now := time.Now()
	if s.evaluationCache != nil {
		if items, ok := s.evaluationCache.getActiveScoringConfigs(tenantID, scenarioID, now); ok {
			s.evaluationCache.recordActiveScoringsHit()
			return items, nil
		}
		s.evaluationCache.recordActiveScoringsMiss()
	}
	if s.metadataLoadGroup == nil {
		items, err := s.scoringConfigRepo.ListActiveByScenario(ctx, tenantID, scenarioID)
		if err != nil {
			return nil, err
		}
		if s.evaluationCache != nil {
			s.evaluationCache.recordActiveScoringsLoad()
		}
		if s.evaluationCache != nil {
			s.evaluationCache.setActiveScoringConfigs(tenantID, scenarioID, items, now)
		}
		return items, nil
	}
	value, err, shared := s.metadataLoadGroup.Do("active-scoring:"+scenarioCacheKey(tenantID, scenarioID), func() (interface{}, error) {
		loadNow := time.Now()
		if s.evaluationCache != nil {
			if items, ok := s.evaluationCache.getActiveScoringConfigs(tenantID, scenarioID, loadNow); ok {
				return items, nil
			}
		}
		items, err := s.scoringConfigRepo.ListActiveByScenario(ctx, tenantID, scenarioID)
		if err != nil {
			return nil, err
		}
		if s.evaluationCache != nil {
			s.evaluationCache.recordActiveScoringsLoad()
			s.evaluationCache.setActiveScoringConfigs(tenantID, scenarioID, items, loadNow)
		}
		return cloneScoringConfigs(items), nil
	})
	if err != nil {
		return nil, err
	}
	if s.evaluationCache != nil && shared {
		s.evaluationCache.recordActiveScoringsShared()
	}
	items, ok := value.([]scoring.Config)
	if !ok {
		return nil, fmt.Errorf("unexpected scoring configs cache load type %T", value)
	}
	return cloneScoringConfigs(items), nil
}

func (s DecisionService) getLiveScenariosByTriggerObject(ctx context.Context, tenantID, objectType string) ([]scenarioDomain.Scenario, error) {
	now := time.Now()
	if s.evaluationCache != nil {
		if items, ok := s.evaluationCache.getLiveScenariosByTriggerObject(tenantID, objectType, now); ok {
			s.evaluationCache.recordLiveScenariosHit()
			return items, nil
		}
		s.evaluationCache.recordLiveScenariosMiss()
	}
	if s.metadataLoadGroup == nil {
		items, err := s.scenarioRepo.ListLiveByTriggerObject(ctx, tenantID, objectType)
		if err != nil {
			return nil, err
		}
		if s.evaluationCache != nil {
			s.evaluationCache.recordLiveScenariosLoad()
		}
		if s.evaluationCache != nil {
			s.evaluationCache.setLiveScenariosByTriggerObject(tenantID, objectType, items, now)
		}
		return items, nil
	}
	value, err, shared := s.metadataLoadGroup.Do("live-scenarios:"+liveScenarioCacheKey(tenantID, objectType), func() (interface{}, error) {
		loadNow := time.Now()
		if s.evaluationCache != nil {
			if items, ok := s.evaluationCache.getLiveScenariosByTriggerObject(tenantID, objectType, loadNow); ok {
				return items, nil
			}
		}
		items, err := s.scenarioRepo.ListLiveByTriggerObject(ctx, tenantID, objectType)
		if err != nil {
			return nil, err
		}
		if s.evaluationCache != nil {
			s.evaluationCache.recordLiveScenariosLoad()
			s.evaluationCache.setLiveScenariosByTriggerObject(tenantID, objectType, items, loadNow)
		}
		return cloneScenarios(items), nil
	})
	if err != nil {
		return nil, err
	}
	if s.evaluationCache != nil && shared {
		s.evaluationCache.recordLiveScenariosShared()
	}
	items, ok := value.([]scenarioDomain.Scenario)
	if !ok {
		return nil, fmt.Errorf("unexpected live scenarios cache load type %T", value)
	}
	return cloneScenarios(items), nil
}

type decisionEvaluationCache struct {
	mu                     sync.RWMutex
	ttl                    time.Duration
	scenarios              map[string]cachedScenario
	liveScenarios          map[string]cachedScenarios
	iterations             map[string]cachedIteration
	rules                  map[string]cachedRules
	tenantModels           map[string]cachedTenantModel
	workflowRules          map[string]cachedWorkflowRules
	activeWorkflows        map[string]cachedWorkflows
	activeScreeningConfigs map[string]cachedScreeningConfigs
	activeScoringConfigs   map[string]cachedScoringConfigs
	scenarioStats          cacheMetricCounters
	liveScenarioStats      cacheMetricCounters
	iterationStats         cacheMetricCounters
	ruleStats              cacheMetricCounters
	tenantModelStats       cacheMetricCounters
	workflowRuleStats      cacheMetricCounters
	activeWorkflowStats    cacheMetricCounters
	activeScreeningStats   cacheMetricCounters
	activeScoringStats     cacheMetricCounters
}

type cachedScenario struct {
	item      scenarioDomain.Scenario
	expiresAt time.Time
}

type cachedScenarios struct {
	items     []scenarioDomain.Scenario
	expiresAt time.Time
}

type cachedIteration struct {
	item      scenarioDomain.Iteration
	expiresAt time.Time
}

type cachedRules struct {
	items     []scenarioDomain.Rule
	expiresAt time.Time
}

type cachedTenantModel struct {
	item      ports.TenantModel
	expiresAt time.Time
}

type cachedWorkflowRules struct {
	items     []workflow.Rule
	expiresAt time.Time
}

type cachedWorkflows struct {
	items     []workflow.Definition
	expiresAt time.Time
}

type cachedScreeningConfigs struct {
	items     []screening.Config
	expiresAt time.Time
}

type cachedScoringConfigs struct {
	items     []scoring.Config
	expiresAt time.Time
}

func newDecisionEvaluationCache(ttl time.Duration) *decisionEvaluationCache {
	return &decisionEvaluationCache{
		ttl:                    ttl,
		scenarios:              map[string]cachedScenario{},
		liveScenarios:          map[string]cachedScenarios{},
		iterations:             map[string]cachedIteration{},
		rules:                  map[string]cachedRules{},
		tenantModels:           map[string]cachedTenantModel{},
		workflowRules:          map[string]cachedWorkflowRules{},
		activeWorkflows:        map[string]cachedWorkflows{},
		activeScreeningConfigs: map[string]cachedScreeningConfigs{},
		activeScoringConfigs:   map[string]cachedScoringConfigs{},
	}
}

func (s DecisionService) CacheInvalidator() DecisionMetadataCacheInvalidator {
	return s.evaluationCache
}

func (s DecisionService) RuntimeMetrics() DecisionRuntimeMetrics {
	var cache DecisionCacheMetrics
	if snapshot, ok := s.snapshotCacheStats(); ok {
		cache = DecisionCacheMetrics{
			Scenario:         snapshot.Scenario,
			LiveScenarios:    snapshot.LiveScenarios,
			Iteration:        snapshot.Iteration,
			Rules:            snapshot.Rules,
			TenantModel:      snapshot.TenantModel,
			WorkflowRules:    snapshot.WorkflowRules,
			ActiveWorkflows:  snapshot.ActiveWorkflows,
			ActiveScreenings: snapshot.ActiveScreenings,
			ActiveScorings:   snapshot.ActiveScorings,
			Total:            snapshot.total(),
		}
	}

	var dbPool *DBPoolStats
	if stats, ok := s.snapshotDBPoolStats(); ok {
		statsCopy := stats
		dbPool = &statsCopy
	}

	aggregateSnapshot := asteval.AggregatePushdownMetricsSnapshot()
	broadReadSnapshot := asteval.BroadReadHelperMetricsSnapshot()
	aggregateMetrics := AggregatePushdownMetrics{
		CompileSupportedCount:            aggregateSnapshot.CompileSupportedCount,
		CompileUnsupportedCount:          aggregateSnapshot.CompileUnsupportedCount,
		FallbackCount:                    aggregateSnapshot.FallbackCount,
		FallbackAggregateNotEnabledCount: aggregateSnapshot.FallbackAggregateNotEnabledCount,
		FallbackRemoteCallFailedCount:    aggregateSnapshot.FallbackRemoteCallFailedCount,
		FallbackUnsupportedQueryCount:    aggregateSnapshot.FallbackUnsupportedQueryCount,
		AggregateEvaluationCount:         aggregateSnapshot.AggregateEvaluationCount,
		CacheHitCount:                    aggregateSnapshot.CacheHitCount,
		SharedInflightCount:              aggregateSnapshot.SharedInflightCount,
		RemoteCallCount:                  aggregateSnapshot.RemoteCallCount,
		RemoteErrorCount:                 aggregateSnapshot.RemoteErrorCount,
		AggregateLatencyTotalMicros:      aggregateSnapshot.AggregateLatencyTotal.Microseconds(),
		AggregateLatencyP50Micros:        aggregateSnapshot.AggregateLatencyP50.Microseconds(),
		AggregateLatencyP95Micros:        aggregateSnapshot.AggregateLatencyP95.Microseconds(),
		AggregateLatencyP99Micros:        aggregateSnapshot.AggregateLatencyP99.Microseconds(),
		RemoteLatencyTotalMicros:         aggregateSnapshot.RemoteLatencyTotal.Microseconds(),
		RemoteLimiterWaitCount:           aggregateSnapshot.RemoteLimiterWaitCount,
		RemoteLimiterWaitTotalMicros:     aggregateSnapshot.RemoteLimiterWaitTotal.Microseconds(),
		RemoteConcurrencyLimit:           aggregateSnapshot.RemoteConcurrencyLimit,
		TopRules:                         aggregateSnapshot.TopRules,
		TopShapes:                        aggregateSnapshot.TopShapes,
		TopRemoteShapes:                  aggregateSnapshot.TopRemoteShapes,
	}
	return DecisionRuntimeMetrics{
		Preparation:       s.preparationMetrics.snapshot(),
		PayloadSchemas:    s.payloadValidator.Metrics(),
		Cache:             cache,
		DBPool:            dbPool,
		Pressure:          buildDecisionRuntimePressure(dbPool, aggregateMetrics),
		AggregatePushdown: aggregateMetrics,
		BroadReadHelpers: BroadReadHelperMetrics{
			RejectedCount:          broadReadSnapshot.RejectedCount,
			RejectedByFunctionName: broadReadSnapshot.RejectedByFunctionName,
		},
		TenantDataReads: s.tenantDataReadMetrics.snapshot(),
		Evaluation:      s.evaluationMetrics.snapshot(),
		Anomaly:         s.anomalyRuntimeMetrics(),
	}
}

func (s DecisionService) anomalyRuntimeMetrics() *AnomalyRuntimeMetrics {
	if s.anomalyRuntime == nil {
		return nil
	}
	m := s.anomalyRuntime.Metrics()
	return &m
}

func buildDecisionRuntimePressure(dbPool *DBPoolStats, aggregate AggregatePushdownMetrics) DecisionRuntimePressure {
	pressure := DecisionRuntimePressure{Status: "ok"}
	if dbPool != nil && dbPool.MaxConns > 0 {
		pressure.DBPoolSaturationPct = int((int64(dbPool.AcquiredConns) * 100) / int64(dbPool.MaxConns))
		if pressure.DBPoolSaturationPct >= 80 {
			pressure.Reasons = append(pressure.Reasons, "db_pool_saturation>=80%")
		}
		if dbPool.CanceledAcquireCount > 0 {
			pressure.Reasons = append(pressure.Reasons, "db_pool_canceled_acquires_observed")
		}
	}
	if aggregate.RemoteCallCount > 0 {
		pressure.AggregateRemoteErrorRatePct = int((aggregate.RemoteErrorCount * 100) / aggregate.RemoteCallCount)
	}
	for _, item := range aggregate.TopRules {
		if item.OverloadCount > 0 {
			pressure.AggregateOverloadRuleCount++
		}
	}
	if aggregate.RemoteLimiterWaitCount > 0 {
		pressure.Reasons = append(pressure.Reasons, "aggregate_remote_limiter_waits_observed")
	}
	if aggregate.RemoteErrorCount > 0 {
		pressure.Reasons = append(pressure.Reasons, "aggregate_remote_errors_observed")
	}
	switch len(pressure.Reasons) {
	case 0:
		pressure.Status = "ok"
	case 1:
		pressure.Status = "warning"
	default:
		pressure.Status = "critical"
	}
	return pressure
}

func (c *decisionEvaluationCache) snapshotStats() decisionCacheStatsSnapshot {
	if c == nil {
		return decisionCacheStatsSnapshot{}
	}
	return decisionCacheStatsSnapshot{
		Scenario:         c.scenarioStats.snapshot(),
		LiveScenarios:    c.liveScenarioStats.snapshot(),
		Iteration:        c.iterationStats.snapshot(),
		Rules:            c.ruleStats.snapshot(),
		TenantModel:      c.tenantModelStats.snapshot(),
		WorkflowRules:    c.workflowRuleStats.snapshot(),
		ActiveWorkflows:  c.activeWorkflowStats.snapshot(),
		ActiveScreenings: c.activeScreeningStats.snapshot(),
		ActiveScorings:   c.activeScoringStats.snapshot(),
	}
}

func (c *decisionEvaluationCache) recordScenarioHit()          { c.scenarioStats.recordHit() }
func (c *decisionEvaluationCache) recordScenarioMiss()         { c.scenarioStats.recordMiss() }
func (c *decisionEvaluationCache) recordScenarioLoad()         { c.scenarioStats.recordLoad() }
func (c *decisionEvaluationCache) recordScenarioShared()       { c.scenarioStats.recordSharedResult() }
func (c *decisionEvaluationCache) recordScenarioInvalidation() { c.scenarioStats.recordInvalidation() }

func (c *decisionEvaluationCache) recordLiveScenariosHit()  { c.liveScenarioStats.recordHit() }
func (c *decisionEvaluationCache) recordLiveScenariosMiss() { c.liveScenarioStats.recordMiss() }
func (c *decisionEvaluationCache) recordLiveScenariosLoad() { c.liveScenarioStats.recordLoad() }
func (c *decisionEvaluationCache) recordLiveScenariosShared() {
	c.liveScenarioStats.recordSharedResult()
}
func (c *decisionEvaluationCache) recordLiveScenariosInvalidation() {
	c.liveScenarioStats.recordInvalidation()
}

func (c *decisionEvaluationCache) recordIterationHit()    { c.iterationStats.recordHit() }
func (c *decisionEvaluationCache) recordIterationMiss()   { c.iterationStats.recordMiss() }
func (c *decisionEvaluationCache) recordIterationLoad()   { c.iterationStats.recordLoad() }
func (c *decisionEvaluationCache) recordIterationShared() { c.iterationStats.recordSharedResult() }
func (c *decisionEvaluationCache) recordIterationInvalidation() {
	c.iterationStats.recordInvalidation()
}

func (c *decisionEvaluationCache) recordRulesHit()          { c.ruleStats.recordHit() }
func (c *decisionEvaluationCache) recordRulesMiss()         { c.ruleStats.recordMiss() }
func (c *decisionEvaluationCache) recordRulesLoad()         { c.ruleStats.recordLoad() }
func (c *decisionEvaluationCache) recordRulesShared()       { c.ruleStats.recordSharedResult() }
func (c *decisionEvaluationCache) recordRulesInvalidation() { c.ruleStats.recordInvalidation() }

func (c *decisionEvaluationCache) recordTenantModelHit()    { c.tenantModelStats.recordHit() }
func (c *decisionEvaluationCache) recordTenantModelMiss()   { c.tenantModelStats.recordMiss() }
func (c *decisionEvaluationCache) recordTenantModelLoad()   { c.tenantModelStats.recordLoad() }
func (c *decisionEvaluationCache) recordTenantModelShared() { c.tenantModelStats.recordSharedResult() }
func (c *decisionEvaluationCache) recordTenantModelInvalidation() {
	c.tenantModelStats.recordInvalidation()
}

func (c *decisionEvaluationCache) recordWorkflowRulesHit()  { c.workflowRuleStats.recordHit() }
func (c *decisionEvaluationCache) recordWorkflowRulesMiss() { c.workflowRuleStats.recordMiss() }
func (c *decisionEvaluationCache) recordWorkflowRulesLoad() { c.workflowRuleStats.recordLoad() }
func (c *decisionEvaluationCache) recordWorkflowRulesShared() {
	c.workflowRuleStats.recordSharedResult()
}
func (c *decisionEvaluationCache) recordWorkflowRulesInvalidation() {
	c.workflowRuleStats.recordInvalidation()
}

func (c *decisionEvaluationCache) recordActiveWorkflowsHit()  { c.activeWorkflowStats.recordHit() }
func (c *decisionEvaluationCache) recordActiveWorkflowsMiss() { c.activeWorkflowStats.recordMiss() }
func (c *decisionEvaluationCache) recordActiveWorkflowsLoad() { c.activeWorkflowStats.recordLoad() }
func (c *decisionEvaluationCache) recordActiveWorkflowsShared() {
	c.activeWorkflowStats.recordSharedResult()
}
func (c *decisionEvaluationCache) recordActiveWorkflowsInvalidation() {
	c.activeWorkflowStats.recordInvalidation()
}

func (c *decisionEvaluationCache) recordActiveScreeningsHit()  { c.activeScreeningStats.recordHit() }
func (c *decisionEvaluationCache) recordActiveScreeningsMiss() { c.activeScreeningStats.recordMiss() }
func (c *decisionEvaluationCache) recordActiveScreeningsLoad() { c.activeScreeningStats.recordLoad() }
func (c *decisionEvaluationCache) recordActiveScreeningsShared() {
	c.activeScreeningStats.recordSharedResult()
}
func (c *decisionEvaluationCache) recordActiveScreeningsInvalidation() {
	c.activeScreeningStats.recordInvalidation()
}

func (c *decisionEvaluationCache) recordActiveScoringsHit()  { c.activeScoringStats.recordHit() }
func (c *decisionEvaluationCache) recordActiveScoringsMiss() { c.activeScoringStats.recordMiss() }
func (c *decisionEvaluationCache) recordActiveScoringsLoad() { c.activeScoringStats.recordLoad() }
func (c *decisionEvaluationCache) recordActiveScoringsShared() {
	c.activeScoringStats.recordSharedResult()
}
func (c *decisionEvaluationCache) recordActiveScoringsInvalidation() {
	c.activeScoringStats.recordInvalidation()
}

func (c *cacheMetricCounters) recordHit()          { atomic.AddUint64(&c.hits, 1) }
func (c *cacheMetricCounters) recordMiss()         { atomic.AddUint64(&c.misses, 1) }
func (c *cacheMetricCounters) recordLoad()         { atomic.AddUint64(&c.loads, 1) }
func (c *cacheMetricCounters) recordSharedResult() { atomic.AddUint64(&c.sharedResults, 1) }
func (c *cacheMetricCounters) recordInvalidation() { atomic.AddUint64(&c.invalidations, 1) }

func (c *cacheMetricCounters) snapshot() cacheMetricSnapshot {
	return cacheMetricSnapshot{
		Hits:          atomic.LoadUint64(&c.hits),
		Misses:        atomic.LoadUint64(&c.misses),
		Loads:         atomic.LoadUint64(&c.loads),
		SharedResults: atomic.LoadUint64(&c.sharedResults),
		Invalidations: atomic.LoadUint64(&c.invalidations),
	}
}

func (c *decisionEvaluationCache) getLiveScenariosByTriggerObject(tenantID, objectType string, now time.Time) ([]scenarioDomain.Scenario, bool) {
	c.mu.RLock()
	entry, ok := c.liveScenarios[liveScenarioCacheKey(tenantID, objectType)]
	c.mu.RUnlock()
	if !ok || now.After(entry.expiresAt) {
		return nil, false
	}
	return cloneScenarios(entry.items), true
}

func (c *decisionEvaluationCache) setLiveScenariosByTriggerObject(tenantID, objectType string, items []scenarioDomain.Scenario, now time.Time) {
	c.mu.Lock()
	c.liveScenarios[liveScenarioCacheKey(tenantID, objectType)] = cachedScenarios{
		items:     cloneScenarios(items),
		expiresAt: now.Add(c.ttl),
	}
	c.mu.Unlock()
}

func (c *decisionEvaluationCache) getScenario(tenantID, scenarioID string, now time.Time) (scenarioDomain.Scenario, bool) {
	c.mu.RLock()
	entry, ok := c.scenarios[scenarioCacheKey(tenantID, scenarioID)]
	c.mu.RUnlock()
	if !ok || now.After(entry.expiresAt) {
		return scenarioDomain.Scenario{}, false
	}
	return cloneScenario(entry.item), true
}

func (c *decisionEvaluationCache) setScenario(tenantID, scenarioID string, item scenarioDomain.Scenario, now time.Time) {
	c.mu.Lock()
	c.scenarios[scenarioCacheKey(tenantID, scenarioID)] = cachedScenario{
		item:      cloneScenario(item),
		expiresAt: now.Add(c.ttl),
	}
	c.mu.Unlock()
}

func (c *decisionEvaluationCache) getIteration(tenantID, scenarioID, iterationID string, now time.Time) (scenarioDomain.Iteration, bool) {
	c.mu.RLock()
	entry, ok := c.iterations[iterationCacheKey(tenantID, scenarioID, iterationID)]
	c.mu.RUnlock()
	if !ok || now.After(entry.expiresAt) {
		return scenarioDomain.Iteration{}, false
	}
	return cloneIteration(entry.item), true
}

func (c *decisionEvaluationCache) setIteration(tenantID, scenarioID, iterationID string, item scenarioDomain.Iteration, now time.Time) {
	c.mu.Lock()
	c.iterations[iterationCacheKey(tenantID, scenarioID, iterationID)] = cachedIteration{
		item:      cloneIteration(item),
		expiresAt: now.Add(c.ttl),
	}
	c.mu.Unlock()
}

func (c *decisionEvaluationCache) getRules(tenantID, scenarioID, iterationID string, now time.Time) ([]scenarioDomain.Rule, bool) {
	c.mu.RLock()
	entry, ok := c.rules[iterationCacheKey(tenantID, scenarioID, iterationID)]
	c.mu.RUnlock()
	if !ok || now.After(entry.expiresAt) {
		return nil, false
	}
	return cloneScenarioRules(entry.items), true
}

func (c *decisionEvaluationCache) setRules(tenantID, scenarioID, iterationID string, items []scenarioDomain.Rule, now time.Time) {
	c.mu.Lock()
	c.rules[iterationCacheKey(tenantID, scenarioID, iterationID)] = cachedRules{
		items:     cloneScenarioRules(items),
		expiresAt: now.Add(c.ttl),
	}
	c.mu.Unlock()
}

func (c *decisionEvaluationCache) getTenantModel(tenantID string, now time.Time) (ports.TenantModel, bool) {
	c.mu.RLock()
	entry, ok := c.tenantModels[tenantID]
	c.mu.RUnlock()
	if !ok || now.After(entry.expiresAt) {
		return ports.TenantModel{}, false
	}
	return cloneTenantModel(entry.item), true
}

func (c *decisionEvaluationCache) setTenantModel(tenantID string, item ports.TenantModel, now time.Time) {
	c.mu.Lock()
	c.tenantModels[tenantID] = cachedTenantModel{
		item:      cloneTenantModel(item),
		expiresAt: now.Add(c.ttl),
	}
	c.mu.Unlock()
}

func (c *decisionEvaluationCache) getWorkflowRules(tenantID, scenarioID string, now time.Time) ([]workflow.Rule, bool) {
	c.mu.RLock()
	entry, ok := c.workflowRules[scenarioCacheKey(tenantID, scenarioID)]
	c.mu.RUnlock()
	if !ok || now.After(entry.expiresAt) {
		return nil, false
	}
	return cloneWorkflowRules(entry.items), true
}

func (c *decisionEvaluationCache) setWorkflowRules(tenantID, scenarioID string, items []workflow.Rule, now time.Time) {
	c.mu.Lock()
	c.workflowRules[scenarioCacheKey(tenantID, scenarioID)] = cachedWorkflowRules{
		items:     cloneWorkflowRules(items),
		expiresAt: now.Add(c.ttl),
	}
	c.mu.Unlock()
}

func (c *decisionEvaluationCache) getActiveWorkflows(tenantID, scenarioID string, now time.Time) ([]workflow.Definition, bool) {
	c.mu.RLock()
	entry, ok := c.activeWorkflows[scenarioCacheKey(tenantID, scenarioID)]
	c.mu.RUnlock()
	if !ok || now.After(entry.expiresAt) {
		return nil, false
	}
	return cloneWorkflowDefinitions(entry.items), true
}

func (c *decisionEvaluationCache) setActiveWorkflows(tenantID, scenarioID string, items []workflow.Definition, now time.Time) {
	c.mu.Lock()
	c.activeWorkflows[scenarioCacheKey(tenantID, scenarioID)] = cachedWorkflows{
		items:     cloneWorkflowDefinitions(items),
		expiresAt: now.Add(c.ttl),
	}
	c.mu.Unlock()
}

func (c *decisionEvaluationCache) getActiveScreeningConfigs(tenantID, scenarioID string, now time.Time) ([]screening.Config, bool) {
	c.mu.RLock()
	entry, ok := c.activeScreeningConfigs[scenarioCacheKey(tenantID, scenarioID)]
	c.mu.RUnlock()
	if !ok || now.After(entry.expiresAt) {
		return nil, false
	}
	return cloneScreeningConfigs(entry.items), true
}

func (c *decisionEvaluationCache) setActiveScreeningConfigs(tenantID, scenarioID string, items []screening.Config, now time.Time) {
	c.mu.Lock()
	c.activeScreeningConfigs[scenarioCacheKey(tenantID, scenarioID)] = cachedScreeningConfigs{
		items:     cloneScreeningConfigs(items),
		expiresAt: now.Add(c.ttl),
	}
	c.mu.Unlock()
}

func (c *decisionEvaluationCache) getActiveScoringConfigs(tenantID, scenarioID string, now time.Time) ([]scoring.Config, bool) {
	c.mu.RLock()
	entry, ok := c.activeScoringConfigs[scenarioCacheKey(tenantID, scenarioID)]
	c.mu.RUnlock()
	if !ok || now.After(entry.expiresAt) {
		return nil, false
	}
	return cloneScoringConfigs(entry.items), true
}

func (c *decisionEvaluationCache) setActiveScoringConfigs(tenantID, scenarioID string, items []scoring.Config, now time.Time) {
	c.mu.Lock()
	c.activeScoringConfigs[scenarioCacheKey(tenantID, scenarioID)] = cachedScoringConfigs{
		items:     cloneScoringConfigs(items),
		expiresAt: now.Add(c.ttl),
	}
	c.mu.Unlock()
}

func scenarioCacheKey(tenantID, scenarioID string) string {
	return tenantID + "\x00" + scenarioID
}

func liveScenarioCacheKey(tenantID, objectType string) string {
	return tenantID + "\x00live\x00" + objectType
}

func iterationCacheKey(tenantID, scenarioID, iterationID string) string {
	return tenantID + "\x00" + scenarioID + "\x00" + iterationID
}

func cloneScenarios(items []scenarioDomain.Scenario) []scenarioDomain.Scenario {
	out := make([]scenarioDomain.Scenario, len(items))
	for i, item := range items {
		out[i] = cloneScenario(item)
	}
	return out
}

func cloneScenario(item scenarioDomain.Scenario) scenarioDomain.Scenario {
	if item.LiveIterationID != nil {
		liveIterationID := *item.LiveIterationID
		item.LiveIterationID = &liveIterationID
	}
	return item
}

func cloneIteration(item scenarioDomain.Iteration) scenarioDomain.Iteration {
	item.TriggerFormula = cloneRawMessage(item.TriggerFormula)
	return item
}

func cloneScenarioRules(items []scenarioDomain.Rule) []scenarioDomain.Rule {
	out := append([]scenarioDomain.Rule(nil), items...)
	for i := range out {
		out[i].Formula = cloneRawMessage(out[i].Formula)
		if out[i].SnoozeGroupID != nil {
			snoozeGroupID := *out[i].SnoozeGroupID
			out[i].SnoozeGroupID = &snoozeGroupID
		}
	}
	return out
}

func cloneTenantModel(item ports.TenantModel) ports.TenantModel {
	out := ports.TenantModel{
		RevisionID:          item.RevisionID,
		RecordLookupField:   item.RecordLookupField,
		ManagedSystemFields: append([]string(nil), item.ManagedSystemFields...),
		Tables:              make(map[string]ports.TenantModelTable, len(item.Tables)),
	}
	for name, table := range item.Tables {
		clonedTable := ports.TenantModelTable{
			ID:            table.ID,
			Name:          table.Name,
			Archived:      table.Archived,
			Fields:        make(map[string]ports.TenantModelField, len(table.Fields)),
			LinksToSingle: make(map[string]ports.TenantModelLink, len(table.LinksToSingle)),
		}
		for fieldName, field := range table.Fields {
			field.EnumValues = append([]string(nil), field.EnumValues...)
			clonedTable.Fields[fieldName] = field
		}
		for linkName, link := range table.LinksToSingle {
			clonedTable.LinksToSingle[linkName] = link
		}
		out.Tables[name] = clonedTable
	}
	return out
}

func cloneWorkflowRules(items []workflow.Rule) []workflow.Rule {
	return append([]workflow.Rule(nil), items...)
}

func cloneWorkflowDefinitions(items []workflow.Definition) []workflow.Definition {
	out := append([]workflow.Definition(nil), items...)
	for i := range out {
		out[i].AllowedOutcomes = append([]string(nil), out[i].AllowedOutcomes...)
		out[i].ActionConfig = cloneRawMessage(out[i].ActionConfig)
	}
	return out
}

func cloneScreeningConfigs(items []screening.Config) []screening.Config {
	out := append([]screening.Config(nil), items...)
	for i := range out {
		if out[i].ReviewInboxID != nil {
			value := *out[i].ReviewInboxID
			out[i].ReviewInboxID = &value
		}
		out[i].AllowedOutcomes = append([]string(nil), out[i].AllowedOutcomes...)
		out[i].ConfigJSON = cloneRawMessage(out[i].ConfigJSON)
	}
	return out
}

func cloneScoringConfigs(items []scoring.Config) []scoring.Config {
	out := append([]scoring.Config(nil), items...)
	for i := range out {
		out[i].AllowedOutcomes = append([]string(nil), out[i].AllowedOutcomes...)
		out[i].ConfigJSON = cloneRawMessage(out[i].ConfigJSON)
	}
	return out
}

func cloneRawMessage(value json.RawMessage) json.RawMessage {
	return append(json.RawMessage(nil), value...)
}

func (c *decisionEvaluationCache) InvalidateScenario(_ context.Context, tenantID, scenarioID string) {
	if c == nil {
		return
	}
	c.mu.Lock()
	delete(c.scenarios, scenarioCacheKey(tenantID, scenarioID))
	c.mu.Unlock()
	c.recordScenarioInvalidation()
}

func (c *decisionEvaluationCache) InvalidateIteration(_ context.Context, tenantID, scenarioID, iterationID string) {
	if c == nil {
		return
	}
	c.mu.Lock()
	delete(c.iterations, iterationCacheKey(tenantID, scenarioID, iterationID))
	c.mu.Unlock()
	c.recordIterationInvalidation()
}

func (c *decisionEvaluationCache) InvalidateRules(_ context.Context, tenantID, scenarioID, iterationID string) {
	if c == nil {
		return
	}
	c.mu.Lock()
	delete(c.rules, iterationCacheKey(tenantID, scenarioID, iterationID))
	c.mu.Unlock()
	c.recordRulesInvalidation()
}

func (c *decisionEvaluationCache) InvalidateLiveScenariosByTriggerObject(_ context.Context, tenantID, objectType string) {
	if c == nil {
		return
	}
	c.mu.Lock()
	delete(c.liveScenarios, liveScenarioCacheKey(tenantID, objectType))
	c.mu.Unlock()
	c.recordLiveScenariosInvalidation()
}

func (c *decisionEvaluationCache) InvalidateWorkflowRules(_ context.Context, tenantID, scenarioID string) {
	if c == nil {
		return
	}
	c.mu.Lock()
	delete(c.workflowRules, scenarioCacheKey(tenantID, scenarioID))
	c.mu.Unlock()
	c.recordWorkflowRulesInvalidation()
}

func (c *decisionEvaluationCache) InvalidateActiveWorkflows(_ context.Context, tenantID, scenarioID string) {
	if c == nil {
		return
	}
	c.mu.Lock()
	delete(c.activeWorkflows, scenarioCacheKey(tenantID, scenarioID))
	c.mu.Unlock()
	c.recordActiveWorkflowsInvalidation()
}

func (c *decisionEvaluationCache) InvalidateActiveScreeningConfigs(_ context.Context, tenantID, scenarioID string) {
	if c == nil {
		return
	}
	c.mu.Lock()
	delete(c.activeScreeningConfigs, scenarioCacheKey(tenantID, scenarioID))
	c.mu.Unlock()
	c.recordActiveScreeningsInvalidation()
}

func (c *decisionEvaluationCache) InvalidateActiveScoringConfigs(_ context.Context, tenantID, scenarioID string) {
	if c == nil {
		return
	}
	c.mu.Lock()
	delete(c.activeScoringConfigs, scenarioCacheKey(tenantID, scenarioID))
	c.mu.Unlock()
	c.recordActiveScoringsInvalidation()
}

func (s DecisionService) GetDecision(ctx context.Context, tenantID, decisionID string) (decision.Decision, []decision.RuleExecution, error) {
	item, err := s.decisionRepo.GetByID(ctx, tenantID, decisionID)
	if err != nil {
		return decision.Decision{}, nil, err
	}
	rules, err := s.ruleExecRepo.ListByDecision(ctx, tenantID, decisionID)
	if err != nil {
		return decision.Decision{}, nil, err
	}
	return item, rules, nil
}

func (s DecisionService) ListByScenario(ctx context.Context, tenantID, scenarioID string) ([]decision.Decision, error) {
	return s.decisionRepo.ListByScenario(ctx, tenantID, scenarioID)
}

func (s DecisionService) ListFiltered(ctx context.Context, tenantID string, filter ports.DecisionListFilter) ([]decision.Decision, error) {
	return s.decisionRepo.ListFiltered(ctx, tenantID, filter)
}

func (s DecisionService) CountFiltered(ctx context.Context, tenantID string, filter ports.DecisionListFilter) (int, error) {
	return s.decisionRepo.CountFiltered(ctx, tenantID, filter)
}

type DecisionListFilter = ports.DecisionListFilter

type DecisionPage struct {
	Items      []decision.Decision
	Limit      int
	Offset     int
	HasMore    bool
	NextCursor *string
	TotalCount *int
}

func (s DecisionService) ListByScenarioPage(ctx context.Context, tenantID, scenarioID string, limit, offset int, includeTotalCount bool) (DecisionPage, error) {
	items, hasMore, err := s.decisionRepo.ListByScenarioPage(ctx, tenantID, scenarioID, limit, offset)
	if err != nil {
		return DecisionPage{}, err
	}
	var totalCount *int
	if includeTotalCount {
		value, err := s.decisionRepo.CountByScenario(ctx, tenantID, scenarioID)
		if err != nil {
			return DecisionPage{}, err
		}
		totalCount = &value
	}
	return DecisionPage{Items: items, Limit: limit, Offset: offset, HasMore: hasMore, TotalCount: totalCount}, nil
}

func (s DecisionService) ListFilteredPage(ctx context.Context, tenantID string, filter ports.DecisionListFilter, limit, offset int, includeTotalCount bool) (DecisionPage, error) {
	items, hasMore, err := s.decisionRepo.ListFilteredPage(ctx, tenantID, filter, limit, offset)
	if err != nil {
		return DecisionPage{}, err
	}
	var totalCount *int
	if includeTotalCount {
		value, err := s.decisionRepo.CountFiltered(ctx, tenantID, filter)
		if err != nil {
			return DecisionPage{}, err
		}
		totalCount = &value
	}
	return DecisionPage{Items: items, Limit: limit, Offset: offset, HasMore: hasMore, TotalCount: totalCount}, nil
}

func (s DecisionService) ListFilteredCursor(ctx context.Context, tenantID string, filter ports.DecisionListFilter, limit int, cursor *ports.DecisionListCursor, includeTotalCount bool) (DecisionPage, error) {
	items, hasMore, err := s.decisionRepo.ListFilteredCursor(ctx, tenantID, filter, limit, cursor)
	if err != nil {
		return DecisionPage{}, err
	}
	var totalCount *int
	if includeTotalCount {
		value, err := s.decisionRepo.CountFiltered(ctx, tenantID, filter)
		if err != nil {
			return DecisionPage{}, err
		}
		totalCount = &value
	}
	nextCursor := buildDecisionNextCursor(items, hasMore)
	return DecisionPage{Items: items, Limit: limit, HasMore: hasMore, NextCursor: nextCursor, TotalCount: totalCount}, nil
}

func (s DecisionService) ListByTenant(ctx context.Context, tenantID string) ([]decision.Decision, error) {
	return s.decisionRepo.ListByTenant(ctx, tenantID)
}

func (s DecisionService) ListByTenantPage(ctx context.Context, tenantID string, limit, offset int, includeTotalCount bool) (DecisionPage, error) {
	items, hasMore, err := s.decisionRepo.ListByTenantPage(ctx, tenantID, limit, offset)
	if err != nil {
		return DecisionPage{}, err
	}
	var totalCount *int
	if includeTotalCount {
		value, err := s.decisionRepo.CountByTenant(ctx, tenantID)
		if err != nil {
			return DecisionPage{}, err
		}
		totalCount = &value
	}
	return DecisionPage{Items: items, Limit: limit, Offset: offset, HasMore: hasMore, TotalCount: totalCount}, nil
}

func (s DecisionService) ListByObject(ctx context.Context, tenantID, objectType, objectID string) ([]decision.Decision, error) {
	return s.decisionRepo.ListByObject(ctx, tenantID, objectType, objectID)
}

func (s DecisionService) ListByObjectPage(ctx context.Context, tenantID, objectType, objectID string, limit, offset int, includeTotalCount bool) (DecisionPage, error) {
	items, hasMore, err := s.decisionRepo.ListByObjectPage(ctx, tenantID, objectType, objectID, limit, offset)
	if err != nil {
		return DecisionPage{}, err
	}
	var totalCount *int
	if includeTotalCount {
		value, err := s.decisionRepo.CountByObject(ctx, tenantID, objectType, objectID)
		if err != nil {
			return DecisionPage{}, err
		}
		totalCount = &value
	}
	return DecisionPage{Items: items, Limit: limit, Offset: offset, HasMore: hasMore, TotalCount: totalCount}, nil
}

func buildDecisionNextCursor(items []decision.Decision, hasMore bool) *string {
	if !hasMore || len(items) == 0 {
		return nil
	}
	value := EncodeDecisionCursor(items[len(items)-1].CreatedAt, items[len(items)-1].ID)
	return &value
}

func (s DecisionService) EvaluateAllLiveScenarios(
	ctx context.Context,
	tenantID string,
	req DecisionEvaluationRequest,
) (MultiScenarioEvaluationResult, error) {
	startedAt := time.Now()
	var result MultiScenarioEvaluationResult
	var err error
	defer func() {
		s.evaluationMetrics.recordMulti(time.Since(startedAt), len(result.Results), err)
	}()
	cacheStatsBefore, hasCacheStats := s.snapshotCacheStats()
	prepareStartedAt := time.Now()
	req, err = s.prepare(ctx, tenantID, req)
	if err != nil {
		return MultiScenarioEvaluationResult{}, err
	}
	prepareMicros := time.Since(prepareStartedAt).Microseconds()

	scenariosStartedAt := time.Now()
	scenarios, err := s.getLiveScenariosByTriggerObject(ctx, tenantID, req.ObjectType)
	if err != nil {
		return MultiScenarioEvaluationResult{}, err
	}
	scenariosMicros := time.Since(scenariosStartedAt).Microseconds()

	results := MultiScenarioEvaluationResult{
		ModelRevision: req.prepared.model.RevisionID,
		ObjectID:      req.ObjectID,
		Results:       make([]DecisionEvaluationResult, len(scenarios)),
	}
	evalCache := asteval.NewEvaluationCache()
	aggregateCache := asteval.NewAggregateResultCache()
	evaluationNow := s.clock.Now()
	plans := make([]stagedDecision, len(scenarios))
	var anomalyMicros int64
	if len(scenarios) > 0 {
		anomalyStartedAt := time.Now()
		req.anomaly = s.anomalyRequestFor(ctx, tenantID, req, evaluationNow)
		anomalyMicros = time.Since(anomalyStartedAt).Microseconds()
	}

	evalStartedAt := time.Now()
	group, groupCtx := errgroup.WithContext(ctx)
	group.SetLimit(resolveScenarioEvaluationConcurrency(s.scenarioEvaluationConcurrency, len(scenarios)))
	for i, scn := range scenarios {
		i := i
		scn := scn
		group.Go(func() error {
			scenarioRequest := req
			plans[i].ctx = ctx
			scenarioRequest.staged = &plans[i]
			result, err := s.evaluateScenario(groupCtx, tenantID, scn.ID, scenarioRequest, evalCache, aggregateCache, evaluationNow)
			if err != nil {
				return err
			}
			results.Results[i] = result
			return nil
		})
	}
	if err := group.Wait(); err != nil {
		return MultiScenarioEvaluationResult{}, err
	}
	evalMicros := time.Since(evalStartedAt).Microseconds()
	var metadataMicros, triggerMicros, rulesMicros, screeningMicros int64
	for i := range results.Results {
		t := results.Results[i].Timings
		metadataMicros += t.MetadataMicros
		triggerMicros += t.TriggerMicros
		rulesMicros += t.RulesMicros
		screeningMicros += t.ScreeningMicros
	}
	hasStaged := false
	for i := range plans {
		if plans[i].save != nil {
			hasStaged = true
			break
		}
	}
	var persistMicros int64
	if hasStaged {
		persistStartedAt := time.Now()
		if e := s.txManager.Run(ports.WithDecisionPersistence(ctx), func(store ports.MutationStore) error {
			for i := range plans {
				if plans[i].save != nil {
					if e := plans[i].save(store); e != nil {
						return e
					}
				}
			}
			return nil
		}); e != nil {
			return MultiScenarioEvaluationResult{}, e
		}
		req.anomaly.afterCommit()
		persistMicros = time.Since(persistStartedAt).Microseconds()
		for i := range plans {
			if plans[i].save != nil {
				results.Results[i] = plans[i].result
			}
		}
	}
	results.Timings = EvaluationTimings{
		PrepareMicros:   prepareMicros,
		ScenariosMicros: scenariosMicros,
		MetadataMicros:  metadataMicros,
		TriggerMicros:   triggerMicros,
		RulesMicros:     rulesMicros,
		AnomalyMicros:   anomalyMicros,
		ScreeningMicros: screeningMicros,
		EvalMicros:      evalMicros,
		PersistMicros:   persistMicros,
		TotalMicros:     time.Since(startedAt).Microseconds(),
	}
	if hasCacheStats {
		cacheDelta := s.snapshotCacheStatsOrZero(cacheStatsBefore, hasCacheStats)
		attrs := []any{
			"tenant_id", tenantID,
			"object_id", req.ObjectID,
			"object_type", req.ObjectType,
			"scenario_count", len(scenarios),
			"result_count", len(results.Results),
			"total_us", time.Since(startedAt).Microseconds(),
		}
		attrs = append(attrs, liveScenarioCacheStatsAttrs(cacheDelta)...)
		slog.Default().Debug("multi-scenario evaluation timings", attrs...)
	}
	result = results
	return results, nil
}

const defaultScenarioEvaluationConcurrency = 4

func resolveScenarioEvaluationConcurrency(configured, scenarioCount int) int {
	if scenarioCount <= 0 {
		return 1
	}
	if configured > 0 {
		if configured > scenarioCount {
			return scenarioCount
		}
		return configured
	}
	limit := defaultScenarioEvaluationConcurrency
	if cpuCount := runtime.GOMAXPROCS(0); cpuCount > 0 && cpuCount < limit {
		limit = cpuCount
	}
	if limit > scenarioCount {
		limit = scenarioCount
	}
	if limit < 1 {
		return 1
	}
	return limit
}

// workflowEffects are the decision side effects produced by workflow rules.
// executions are dispatched asynchronously after commit; riskSignals are local
// rows inserted in the decision persist transaction.
type workflowEffects struct {
	executions  []workflow.Execution
	riskSignals []platform.RiskSignal
}

func (s DecisionService) buildWorkflowExecutions(ctx context.Context, item decision.Decision, ruleExecs []decision.RuleExecution, runtime asteval.Runtime) (workflowEffects, error) {
	// One statement snapshot prevents mixing conditions and actions from different edits.
	structuredRules, err := s.workflowRuleRepo.ListStructured(ctx, item.TenantID, item.ScenarioID)
	if err != nil {
		return workflowEffects{}, err
	}
	if len(structuredRules) > 0 {
		return s.buildStructuredWorkflowExecutions(ctx, item, ruleExecs, runtime, structuredRules)
	}
	workflows, err := s.getActiveWorkflows(ctx, item.TenantID, item.ScenarioID)
	if err != nil {
		return workflowEffects{}, err
	}
	now := s.clock.Now()
	out := make([]workflow.Execution, 0, len(workflows))
	for _, def := range workflows {
		if !workflowMatchesOutcome(def, item.Outcome) {
			continue
		}
		config, err := workflowActionConfig(def.ActionType, def.ActionConfig, item)
		if err != nil {
			return workflowEffects{}, err
		}
		out = append(out, workflow.Execution{
			ID:           s.idGen.New().String(),
			TenantID:     item.TenantID,
			WorkflowID:   stringPtr(def.ID),
			DecisionID:   item.ID,
			ScenarioID:   item.ScenarioID,
			ActionType:   def.ActionType,
			Status:       workflow.ExecutionStatusPendingDispatch,
			ActionConfig: config,
			CreatedAt:    now,
		})
	}
	return workflowEffects{executions: out}, nil
}

func (s DecisionService) buildStructuredWorkflowExecutions(ctx context.Context, item decision.Decision, ruleExecs []decision.RuleExecution, runtime asteval.Runtime, rules []workflow.StructuredRule) (workflowEffects, error) {
	now := s.clock.Now()
	var out workflowEffects
RuleLoop:
	for _, configured := range rules {
		rule, conditions, actions := configured.Rule, configured.Conditions, configured.Actions
		if len(actions) == 0 {
			continue
		}
		for _, cond := range conditions {
			matched, err := evaluateWorkflowCondition(ctx, cond, item, ruleExecs, runtime)
			if err != nil {
				return workflowEffects{}, err
			}
			if !matched {
				continue RuleLoop
			}
		}
		for _, action := range actions {
			// A matching no-op consumes this branch without dispatching an action.
			if action.ActionType == workflow.ActionTypeDoNothing {
				continue
			}
			if action.ActionType == workflow.ActionTypeSetRiskSignal {
				signal, ok, err := s.buildRiskSignal(ctx, item, action, runtime, now)
				if err != nil {
					return workflowEffects{}, err
				}
				if ok {
					out.riskSignals = append(out.riskSignals, signal)
				}
				continue
			}
			config, err := workflowActionConfig(action.ActionType, action.ActionConfig, item)
			if err != nil {
				return workflowEffects{}, err
			}
			out.executions = append(out.executions, workflow.Execution{
				ID:               s.idGen.New().String(),
				TenantID:         item.TenantID,
				WorkflowRuleID:   stringPtr(rule.ID),
				WorkflowActionID: stringPtr(action.ID),
				DecisionID:       item.ID,
				ScenarioID:       item.ScenarioID,
				ActionType:       action.ActionType,
				Status:           workflow.ExecutionStatusPendingDispatch,
				ActionConfig:     config,
				CreatedAt:        now,
			})
		}
		if !rule.Fallthrough {
			break
		}
	}
	return out, nil
}

// buildRiskSignal resolves a set_risk_signal action against the evaluated
// object. It runs before the decision transaction opens, so no database lock
// is held while the subject expression is evaluated. ok is false when the
// object has no usable subject value (missing, null, empty or not text); that
// is a data condition, not a failure, and is logged rather than failing the
// decision.
func (s DecisionService) buildRiskSignal(ctx context.Context, item decision.Decision, action workflow.Action, runtime asteval.Runtime, now time.Time) (platform.RiskSignal, bool, error) {
	cfg, err := workflow.ParseRiskSignalActionConfig(action.ActionConfig)
	if err != nil {
		return platform.RiskSignal{}, false, fmt.Errorf("workflow action %s: %w", action.ID, err)
	}
	var raw any
	if cfg.SubjectField != "" {
		raw = runtime.Fields[cfg.SubjectField]
	} else {
		var node domainast.Node
		if err := json.Unmarshal(cfg.SubjectExpression, &node); err != nil {
			return platform.RiskSignal{}, false, fmt.Errorf("workflow action %s subject_expression: %w", action.ID, err)
		}
		raw, err = asteval.EvaluateNode(ctx, node, runtime)
		if err != nil {
			var nullErr *asteval.NullOperandError
			if !errors.As(err, &nullErr) {
				return platform.RiskSignal{}, false, fmt.Errorf("workflow action %s subject_expression: %w", action.ID, err)
			}
			raw = nil
		}
	}
	text, isText := raw.(string)
	subjectValue, ok := platform.NormalizeRiskSubjectValue(cfg.SubjectType, text)
	if !isText || !ok {
		slog.Default().Warn("risk_signal_subject_unavailable",
			"tenant_id", item.TenantID,
			"decision_id", item.ID,
			"workflow_action_id", action.ID,
			"subject_type", cfg.SubjectType,
			"signal", cfg.Signal,
			"value_type", fmt.Sprintf("%T", raw),
		)
		return platform.RiskSignal{}, false, nil
	}
	signal := platform.RiskSignal{
		ID:                     s.idGen.New().String(),
		TenantID:               item.TenantID,
		SubjectType:            cfg.SubjectType,
		SubjectValue:           subjectValue,
		SignalName:             cfg.Signal,
		Weight:                 cfg.Weight,
		SourceDecisionID:       item.ID,
		SourceWorkflowActionID: action.ID,
		CreatedAt:              now,
		ExpiresAt:              now.Add(cfg.TTL()),
	}
	if err := signal.Validate(); err != nil {
		return platform.RiskSignal{}, false, fmt.Errorf("workflow action %s: %w", action.ID, err)
	}
	return signal, true, nil
}

func workflowMatchesOutcome(def workflow.Definition, outcome decision.Outcome) bool {
	for _, allowed := range def.AllowedOutcomes {
		if allowed == string(outcome) {
			return true
		}
	}
	return false
}

func evaluateWorkflowCondition(ctx context.Context, cond workflow.Condition, item decision.Decision, ruleExecs []decision.RuleExecution, runtime asteval.Runtime) (bool, error) {
	switch cond.Function {
	case workflow.ConditionTreeMatch:
		var tree workflow.ConditionTree
		if err := json.Unmarshal(cond.Params, &tree); err != nil {
			return false, err
		}
		if err := tree.Validate(); err != nil {
			return false, err
		}
		return tree.Matches(string(item.Outcome), runtime.Fields), nil
	case workflow.ConditionAlways:
		return true, nil
	case workflow.ConditionNever:
		return false, nil
	case workflow.ConditionOutcomeIn:
		var outcomes []string
		if err := json.Unmarshal(cond.Params, &outcomes); err != nil {
			return false, err
		}
		return stringAllowed(outcomes, string(item.Outcome)), nil
	case workflow.ConditionRuleHit:
		var params ruleHitParams
		if err := json.Unmarshal(cond.Params, &params); err != nil {
			return false, err
		}
		ids := params.IDs()
		for _, exec := range ruleExecs {
			if exec.Outcome != "hit" {
				continue
			}
			for _, id := range ids {
				if exec.RuleID == id {
					return true, nil
				}
			}
		}
		return false, nil
	case workflow.ConditionPayloadEvaluates:
		var params evaluatesParams
		if err := json.Unmarshal(cond.Params, &params); err != nil {
			return false, err
		}
		var node any
		if err := json.Unmarshal(params.Expression, &node); err != nil {
			return false, err
		}
		raw, err := json.Marshal(node)
		if err != nil {
			return false, err
		}
		return asteval.EvaluateFormula(ctx, raw, runtime)
	default:
		return false, fmt.Errorf("unknown workflow condition %q", cond.Function)
	}
}

func stringPtr(value string) *string {
	return &value
}

func (s DecisionService) buildScreeningExecutions(ctx context.Context, item decision.Decision, objectFields map[string]any) ([]screening.Execution, error) {
	return s.buildSelectedScreenings(ctx, item, objectFields, false)
}
func (s DecisionService) buildSelectedScreenings(ctx context.Context, item decision.Decision, objectFields map[string]any, during bool) ([]screening.Execution, error) {
	configs, err := s.getActiveScreeningConfigs(ctx, item.TenantID, item.ScenarioID)
	if err != nil {
		return nil, err
	}
	now := s.clock.Now()
	out := make([]screening.Execution, 0, len(configs))
	ignoreCache := map[string][]string{}
	for _, cfg := range configs {
		var mode struct {
			Forced string `json:"forced_outcome"`
		}
		if json.Unmarshal(cfg.ConfigJSON, &mode) != nil {
			return nil, invalidScreeningQuery("Invalid screening configuration.")
		}
		if (mode.Forced != "") != during {
			continue
		}
		if !during && !stringAllowed(cfg.AllowedOutcomes, string(item.Outcome)) {
			continue
		}
		// Reuse the bounded workflow predicate contract; only the current object is
		// visible, with no unscoped related-record lookup or provider side effect.
		var configured struct {
			Condition    *workflow.ConditionTree `json:"condition"`
			IgnoreListID string                  `json:"ignore_list_id"`
		}
		if err := json.Unmarshal(cfg.ConfigJSON, &configured); err != nil {
			return nil, invalidScreeningQuery("Invalid screening configuration.")
		}
		if configured.Condition != nil {
			if err := configured.Condition.Validate(); err != nil {
				return nil, invalidScreeningQuery("Invalid screening condition.")
			}
			if !configured.Condition.Matches(string(item.Outcome), objectFields) {
				continue
			}
		}
		exec := screening.Execution{
			ID:         s.idGen.New().String(),
			TenantID:   item.TenantID,
			ConfigID:   cfg.ID,
			DecisionID: item.ID,
			ScenarioID: item.ScenarioID,
			Status:     screening.ExecutionStatusPending,
			CreatedAt:  now,
			UpdatedAt:  now,
		}
		var ignoreWords []string
		if configured.IgnoreListID != "" {
			if s.customListRepo == nil {
				return nil, invalidScreeningQuery("Ignore-list lookup unavailable.")
			}
			var cached bool
			ignoreWords, cached = ignoreCache[configured.IgnoreListID]
			if !cached {
				ignoreWords, err = s.customListRepo.ScreeningIgnoreWords(ctx, item.TenantID, configured.IgnoreListID)
				if err != nil {
					return nil, invalidScreeningQuery("Configured ignore list is unavailable or exceeds supported limits.")
				}
				ignoreCache[configured.IgnoreListID] = ignoreWords
			}
		}
		req, err := buildScreeningDispatchPreprocessed(ctx, exec.ID, cfg, exec, item.ObjectType, item.ObjectID, objectFields, ignoreWords, s.NameRecognizer)
		if err != nil {
			return nil, err
		}
		if req == nil {
			continue
		} // Explicit preprocessing skip; no provider execution.
		exec.RequestJSON = req
		out = append(out, exec)
	}
	return out, nil
}

func (s DecisionService) buildScoringRequests(ctx context.Context, item decision.Decision) ([]scoring.Request, error) {
	configs, err := s.getActiveScoringConfigs(ctx, item.TenantID, item.ScenarioID)
	if err != nil {
		return nil, err
	}
	now := s.clock.Now()
	out := make([]scoring.Request, 0, len(configs))
	for _, cfg := range configs {
		if !stringAllowed(cfg.AllowedOutcomes, string(item.Outcome)) {
			continue
		}
		req, err := json.Marshal(map[string]any{
			"decision_id": item.ID,
			"ruleset_ref": cfg.RulesetRef,
			"object_id":   item.ObjectID,
			"object_type": item.ObjectType,
			"config_id":   cfg.ID,
		})
		if err != nil {
			return nil, err
		}
		out = append(out, scoring.Request{
			ID:          s.idGen.New().String(),
			TenantID:    item.TenantID,
			ConfigID:    cfg.ID,
			DecisionID:  item.ID,
			ScenarioID:  item.ScenarioID,
			Status:      scoring.RequestStatusPending,
			RequestJSON: req,
			CreatedAt:   now,
			UpdatedAt:   now,
		})
	}
	return out, nil
}

func (s DecisionService) buildOutboxEvents(item decision.Decision, workflowExecs []workflow.Execution, screeningExecs []screening.Execution, scoringReqs []scoring.Request) ([]integration.OutboxEvent, error) {
	now := s.clock.Now()
	decisionPayload, err := json.Marshal(map[string]any{
		"decision_id":           item.ID,
		"scenario_id":           item.ScenarioID,
		"scenario_iteration_id": item.ScenarioIterationID,
		"object_id":             item.ObjectID,
		"object_type":           item.ObjectType,
		"outcome":               item.Outcome,
		"score":                 item.Score,
		"triggered":             item.Triggered,
		"created_at":            item.CreatedAt,
	})
	if err != nil {
		return nil, err
	}

	out := []integration.OutboxEvent{
		{
			ID:            s.idGen.New().String(),
			TenantID:      item.TenantID,
			AggregateType: "decision",
			AggregateID:   item.ID,
			EventType:     "decision.created",
			Payload:       decisionPayload,
			Status:        integration.OutboxStatusPending,
			CreatedAt:     now,
		},
	}
	for _, exec := range workflowExecs {
		payload, err := json.Marshal(map[string]any{
			"workflow_execution_id": exec.ID,
			"workflow_id":           exec.WorkflowID,
			"decision_id":           exec.DecisionID,
			"scenario_id":           exec.ScenarioID,
			"action_type":           exec.ActionType,
			"status":                exec.Status,
			"created_at":            exec.CreatedAt,
		})
		if err != nil {
			return nil, err
		}
		out = append(out, integration.OutboxEvent{
			ID:            s.idGen.New().String(),
			TenantID:      exec.TenantID,
			AggregateType: "workflow_execution",
			AggregateID:   exec.ID,
			EventType:     "workflow.execution.created",
			Payload:       payload,
			Status:        integration.OutboxStatusPending,
			CreatedAt:     now,
		})
	}
	for _, exec := range screeningExecs {
		out = append(out, integration.OutboxEvent{
			ID:            s.idGen.New().String(),
			TenantID:      exec.TenantID,
			AggregateType: "screening_execution",
			AggregateID:   exec.ID,
			EventType:     "screening.execution.created",
			Payload:       exec.RequestJSON,
			Status:        integration.OutboxStatusPending,
			CreatedAt:     now,
		})
	}
	for _, req := range scoringReqs {
		out = append(out, integration.OutboxEvent{
			ID:            s.idGen.New().String(),
			TenantID:      req.TenantID,
			AggregateType: "scoring_request",
			AggregateID:   req.ID,
			EventType:     "scoring.request.created",
			Payload:       req.RequestJSON,
			Status:        integration.OutboxStatusPending,
			CreatedAt:     now,
		})
	}
	return out, nil
}

func stringAllowed(values []string, want string) bool {
	for _, item := range values {
		if item == want {
			return true
		}
	}
	return false
}
