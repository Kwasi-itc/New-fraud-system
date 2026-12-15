package ports

import (
	"context"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/domain/decision"
	"github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/domain/execution"
	"github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/domain/integration"
	"github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/domain/platform"
	"github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/domain/scenario"
	"github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/domain/scoring"
	"github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/domain/screening"
	"github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/domain/snooze"
	"github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/domain/training"
	"github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/domain/workflow"
)

type MutationStore interface {
	Scenarios() ScenarioRepository
	Iterations() ScenarioIterationRepository
	Publications() ScenarioPublicationRepository
	Rules() RuleRepository
	Decisions() DecisionRepository
	RuleExecutions() RuleExecutionRepository
	TestRuns() TestRunRepository
	PhantomDecisions() PhantomDecisionRepository
	PhantomRuleExecutions() PhantomRuleExecutionRepository
	TestRunComparisons() TestRunComparisonRepository
	Workflows() WorkflowRepository
	WorkflowRules() WorkflowRuleRepository
	WorkflowConditions() WorkflowConditionRepository
	WorkflowActions() WorkflowActionRepository
	WorkflowExecutions() WorkflowExecutionRepository
	RuleSnoozes() RuleSnoozeRepository
	OutboxEvents() OutboxEventRepository
	ScheduledExecutions() ScheduledExecutionRepository
	AsyncDecisionExecutions() AsyncDecisionExecutionRepository
	ScreeningConfigs() ScreeningConfigRepository
	ScreeningExecutions() ScreeningExecutionRepository
	ScoringConfigs() ScoringConfigRepository
	ScoringRequests() ScoringRequestRepository
	CustomLists() CustomListRepository
	RecordTags() RecordTagRepository
	RiskSnapshots() RiskSnapshotRepository
	IPFlags() IPFlagRepository
	RiskSignals() RiskSignalRepository
	TrainingExclusions() TrainingExclusionRepository
	RawTx() pgx.Tx
}

type TransactionManager interface {
	Run(ctx context.Context, fn func(store MutationStore) error) error
}

type TransactionTimings struct {
	BeginMicros  int64
	BodyMicros   int64
	CommitMicros int64
}

type transactionTimingsContextKey struct{}

func WithTransactionTimings(ctx context.Context, timings *TransactionTimings) context.Context {
	return context.WithValue(ctx, transactionTimingsContextKey{}, timings)
}

func TransactionTimingsFromContext(ctx context.Context) (*TransactionTimings, bool) {
	timings, ok := ctx.Value(transactionTimingsContextKey{}).(*TransactionTimings)
	return timings, ok && timings != nil
}

type decisionPersistenceContextKey struct{}

// WithDecisionPersistence labels a live decision's write transaction for diagnostics.
func WithDecisionPersistence(ctx context.Context) context.Context {
	return context.WithValue(ctx, decisionPersistenceContextKey{}, true)
}

func IsDecisionPersistence(ctx context.Context) bool {
	return ctx.Value(decisionPersistenceContextKey{}) == true
}

type ScenarioRepository interface {
	Create(ctx context.Context, scenario scenario.Scenario) (scenario.Scenario, error)
	ListByTenant(ctx context.Context, tenantID string) ([]scenario.Scenario, error)
	ListLiveByTriggerObject(ctx context.Context, tenantID, objectType string) ([]scenario.Scenario, error)
	GetByID(ctx context.Context, tenantID, scenarioID string) (scenario.Scenario, error)
	Update(ctx context.Context, scenario scenario.Scenario) (scenario.Scenario, error)
	Delete(ctx context.Context, tenantID, scenarioID string) error
	SetLiveIterationID(ctx context.Context, tenantID, scenarioID string, iterationID *string) error
}

type ScenarioIterationRepository interface {
	Create(ctx context.Context, iteration scenario.Iteration) (scenario.Iteration, error)
	ListByScenario(ctx context.Context, tenantID, scenarioID string) ([]scenario.Iteration, error)
	ListLiveScheduled(ctx context.Context, limit int) ([]scenario.Iteration, error)
	NextVersion(ctx context.Context, tenantID, scenarioID string) (int, error)
	GetByID(ctx context.Context, tenantID, scenarioID, iterationID string) (scenario.Iteration, error)
	Commit(ctx context.Context, tenantID, scenarioID, iterationID string, committedAt time.Time) (scenario.Iteration, error)
	Update(ctx context.Context, iteration scenario.Iteration) (scenario.Iteration, error)
}

type ScenarioPublicationRepository interface {
	Create(ctx context.Context, publication scenario.Publication) (scenario.Publication, error)
	ListByScenario(ctx context.Context, tenantID, scenarioID string) ([]scenario.Publication, error)
}

type RuleRepository interface {
	Create(ctx context.Context, rule scenario.Rule) (scenario.Rule, error)
	ListByIteration(ctx context.Context, tenantID, scenarioID, iterationID string) ([]scenario.Rule, error)
	ListRuleGroupsByScenario(ctx context.Context, tenantID, scenarioID string) ([]string, error)
	GetByID(ctx context.Context, tenantID, scenarioID, iterationID, ruleID string) (scenario.Rule, error)
	Update(ctx context.Context, rule scenario.Rule) (scenario.Rule, error)
	Delete(ctx context.Context, tenantID, scenarioID, iterationID, ruleID string) error
}

type DecisionRepository interface {
	Create(ctx context.Context, decision decision.Decision) (decision.Decision, error)
	GetByID(ctx context.Context, tenantID, decisionID string) (decision.Decision, error)
	ListByTenant(ctx context.Context, tenantID string) ([]decision.Decision, error)
	ListByTenantPage(ctx context.Context, tenantID string, limit, offset int) ([]decision.Decision, bool, error)
	CountByTenant(ctx context.Context, tenantID string) (int, error)
	ListByScenario(ctx context.Context, tenantID, scenarioID string) ([]decision.Decision, error)
	ListByScenarioPage(ctx context.Context, tenantID, scenarioID string, limit, offset int) ([]decision.Decision, bool, error)
	CountByScenario(ctx context.Context, tenantID, scenarioID string) (int, error)
	ListByObject(ctx context.Context, tenantID, objectType, objectID string) ([]decision.Decision, error)
	ListByObjectPage(ctx context.Context, tenantID, objectType, objectID string, limit, offset int) ([]decision.Decision, bool, error)
	CountByObject(ctx context.Context, tenantID, objectType, objectID string) (int, error)
	CountByObjectOutcome(ctx context.Context, tenantID, objectType, objectID, outcome string) (int, error)
	ListFiltered(ctx context.Context, tenantID string, filter DecisionListFilter) ([]decision.Decision, error)
	ListFilteredPage(ctx context.Context, tenantID string, filter DecisionListFilter, limit, offset int) ([]decision.Decision, bool, error)
	ListFilteredCursor(ctx context.Context, tenantID string, filter DecisionListFilter, limit int, cursor *DecisionListCursor) ([]decision.Decision, bool, error)
	CountFiltered(ctx context.Context, tenantID string, filter DecisionListFilter) (int, error)
}

type DecisionListFilter struct {
	DecisionID     string
	ScenarioID     string
	ObjectIDPrefix string
	ObjectType     string
	ObjectID       string
	Outcome        string
	Search         string
	MinScore       *int
	MaxScore       *int
}

type DecisionListCursor struct {
	CreatedAt time.Time
	ID        string
}

type RuleExecutionRepository interface {
	CreateMany(ctx context.Context, items []decision.RuleExecution) ([]decision.RuleExecution, error)
	ListByDecision(ctx context.Context, tenantID, decisionID string) ([]decision.RuleExecution, error)
}

type TestRunRepository interface {
	Create(ctx context.Context, testRun scenario.TestRun) (scenario.TestRun, error)
	GetByID(ctx context.Context, tenantID, testRunID string) (scenario.TestRun, error)
	ListByScenario(ctx context.Context, tenantID, scenarioID string) ([]scenario.TestRun, error)
	UpdateStatus(ctx context.Context, tenantID, testRunID string, status scenario.TestRunStatus, updatedAt time.Time) (scenario.TestRun, error)
}

type PhantomDecisionRepository interface {
	Create(ctx context.Context, item decision.PhantomDecision) (decision.PhantomDecision, error)
	// SummarizeByTestRun counts a run's phantom decisions per (outcome,
	// score), ordered by outcome then score: one aggregate statement.
	SummarizeByTestRun(ctx context.Context, tenantID, testRunID string) ([]PhantomOutcomeCount, error)
	// RuleStatsByTestRun counts a run's phantom rule executions per rule and
	// outcome, ordered by rule id: one aggregate statement.
	RuleStatsByTestRun(ctx context.Context, tenantID, testRunID string) ([]PhantomRuleOutcomeCounts, error)
}

// PhantomOutcomeCount is the number of a test run's phantom decisions with
// one outcome and score.
type PhantomOutcomeCount struct {
	Outcome string
	Score   int
	Count   int
}

// PhantomRuleOutcomeCounts is one rule's phantom execution outcomes in a
// test run (no_hit counts every outcome other than hit, snoozed and skipped).
type PhantomRuleOutcomeCounts struct {
	RuleID   string
	RuleName string
	Hit      int
	NoHit    int
	Snoozed  int
	Skipped  int
	Total    int
}

type PhantomRuleExecutionRepository interface {
	CreateMany(ctx context.Context, items []decision.PhantomRuleExecution) ([]decision.PhantomRuleExecution, error)
	ListByPhantomDecision(ctx context.Context, tenantID, phantomDecisionID string) ([]decision.PhantomRuleExecution, error)
}

// TestRunComparisonListFilter selects one outcome-change category of a test
// run, newest first, keyset-paginated by (created_at, id).
type TestRunComparisonListFilter struct {
	Category        string
	Limit           int
	BeforeCreatedAt *time.Time
	BeforeID        string
}

// TestRunComparisonRepository stores and reads test-run live-vs-draft
// comparisons (migration 000045).
type TestRunComparisonRepository interface {
	Create(ctx context.Context, item decision.TestRunComparison) error
	CountByCategory(ctx context.Context, tenantID, testRunID string) (map[string]int, error)
	List(ctx context.Context, tenantID, testRunID string, filter TestRunComparisonListFilter) ([]decision.TestRunComparison, error)
	// PhantomRuleExecutions lists a phantom decision's rule executions,
	// including stored evaluation trees, scoped to the tenant and test run.
	// found is false when the phantom decision is not in that test run.
	PhantomRuleExecutions(ctx context.Context, tenantID, testRunID, phantomDecisionID string) (items []decision.PhantomRuleExecution, found bool, err error)
	// LiveOnlyRuleChanges reads the live-only rule changes stored on the
	// comparison of a phantom decision, scoped to the tenant and test run.
	// found is false when there is no such comparison.
	LiveOnlyRuleChanges(ctx context.Context, tenantID, testRunID, phantomDecisionID string) (changes decision.LiveOnlyRuleChanges, found bool, err error)
}

type WorkflowRepository interface {
	Create(ctx context.Context, item workflow.Definition) (workflow.Definition, error)
	GetByID(ctx context.Context, tenantID, scenarioID, workflowID string) (workflow.Definition, error)
	ListByScenario(ctx context.Context, tenantID, scenarioID string) ([]workflow.Definition, error)
	ListActiveByScenario(ctx context.Context, tenantID, scenarioID string) ([]workflow.Definition, error)
	Update(ctx context.Context, item workflow.Definition) (workflow.Definition, error)
	Reorder(ctx context.Context, tenantID, scenarioID string, orderedIDs []string, updatedAt time.Time) error
	Delete(ctx context.Context, tenantID, scenarioID, workflowID string) error
}

type WorkflowExecutionRepository interface {
	CreateMany(ctx context.Context, items []workflow.Execution) ([]workflow.Execution, error)
	GetByID(ctx context.Context, tenantID, executionID string) (workflow.Execution, error)
	ListByDecision(ctx context.Context, tenantID, decisionID string) ([]workflow.Execution, error)
	ListByStatus(ctx context.Context, status workflow.ExecutionStatus, limit int) ([]workflow.Execution, error)
	UpdateStatus(ctx context.Context, id string, status workflow.ExecutionStatus) error
}

type WorkflowRuleRepository interface {
	ListStructured(ctx context.Context, tenantID, scenarioID string) ([]workflow.StructuredRule, error)
	Create(ctx context.Context, item workflow.Rule) (workflow.Rule, error)
	GetByID(ctx context.Context, tenantID, scenarioID, ruleID string) (workflow.Rule, error)
	ListByScenario(ctx context.Context, tenantID, scenarioID string) ([]workflow.Rule, error)
	Update(ctx context.Context, item workflow.Rule) (workflow.Rule, error)
	Reorder(ctx context.Context, tenantID, scenarioID string, orderedIDs []string, updatedAt time.Time) error
	Delete(ctx context.Context, tenantID, scenarioID, ruleID string) error
}

type WorkflowConditionRepository interface {
	Create(ctx context.Context, item workflow.Condition) (workflow.Condition, error)
	GetByID(ctx context.Context, tenantID, ruleID, conditionID string) (workflow.Condition, error)
	ListByRule(ctx context.Context, tenantID, ruleID string) ([]workflow.Condition, error)
	Update(ctx context.Context, item workflow.Condition) (workflow.Condition, error)
	Delete(ctx context.Context, tenantID, ruleID, conditionID string) error
}

type WorkflowActionRepository interface {
	Create(ctx context.Context, item workflow.Action) (workflow.Action, error)
	GetByID(ctx context.Context, tenantID, ruleID, actionID string) (workflow.Action, error)
	ListByRule(ctx context.Context, tenantID, ruleID string) ([]workflow.Action, error)
	Update(ctx context.Context, item workflow.Action) (workflow.Action, error)
	Delete(ctx context.Context, tenantID, ruleID, actionID string) error
}

type RuleSnoozeRepository interface {
	Create(ctx context.Context, item snooze.RuleSnooze) (snooze.RuleSnooze, error)
	ListActive(ctx context.Context, tenantID, scenarioID, objectType, objectID string, now time.Time) ([]snooze.RuleSnooze, error)
}

type OutboxEventRepository interface {
	CreateMany(ctx context.Context, items []integration.OutboxEvent) ([]integration.OutboxEvent, error)
	GetByID(ctx context.Context, tenantID, eventID string) (integration.OutboxEvent, error)
	ListByTenant(ctx context.Context, tenantID string, limit int) ([]integration.OutboxEvent, error)
	ListByStatus(ctx context.Context, status integration.OutboxStatus, limit int) ([]integration.OutboxEvent, error)
	UpdateStatus(ctx context.Context, id string, status integration.OutboxStatus) error
}

type ScheduledExecutionRepository interface {
	Create(ctx context.Context, item execution.ScheduledExecution) (execution.ScheduledExecution, error)
	GetByID(ctx context.Context, tenantID, scenarioID, executionID string) (execution.ScheduledExecution, error)
	ListByScenario(ctx context.Context, tenantID, scenarioID string) ([]execution.ScheduledExecution, error)
	CountByStatus(ctx context.Context, tenantID, scenarioID string) (map[execution.Status]int, error)
	ListDue(ctx context.Context, now time.Time, limit int) ([]execution.ScheduledExecution, error)
	StartAttempt(ctx context.Context, id string) (execution.ScheduledExecution, error)
	UpdateStatus(ctx context.Context, id string, status execution.Status) error
	RecordAttemptFailure(ctx context.Context, id string, status execution.Status, nextAttemptAt *time.Time, lastError string, failedAt *time.Time) error
	ResetForRetry(ctx context.Context, id string, status execution.Status) error
}

type AsyncDecisionExecutionRepository interface {
	Create(ctx context.Context, item execution.AsyncDecisionExecution) (execution.AsyncDecisionExecution, error)
	GetByID(ctx context.Context, tenantID, executionID string) (execution.AsyncDecisionExecution, error)
	ListByTenant(ctx context.Context, tenantID string) ([]execution.AsyncDecisionExecution, error)
	CountByStatus(ctx context.Context, tenantID string) (map[execution.Status]int, error)
	ListQueued(ctx context.Context, limit int) ([]execution.AsyncDecisionExecution, error)
	StartAttempt(ctx context.Context, id string) (execution.AsyncDecisionExecution, error)
	UpdateStatus(ctx context.Context, id string, status execution.Status) error
	MarkCompleted(ctx context.Context, id string, resultBody []byte, completedAt time.Time, callbackStatus string) error
	RecordAttemptFailure(ctx context.Context, id string, status execution.Status, nextAttemptAt *time.Time, lastError string, failedAt *time.Time) error
	UpdateCallbackDelivery(ctx context.Context, id string, callbackStatus string, attemptCount int, lastError string, sentAt *time.Time) error
	ResetForRetry(ctx context.Context, id string, status execution.Status) error
}

// AsyncValidationFailureRepository atomically persists structured terminal failure evidence.
type AsyncValidationFailureRepository interface {
	MarkValidationFailed(ctx context.Context, tenantID, id string, body []byte, summary string, failedAt time.Time, callbackStatus string) error
}

type AsyncValidationRecoveryRepository interface {
	RequeueValidationPersistenceFailure(ctx context.Context, tenantID, id string) error
}

type ScreeningConfigRepository interface {
	Create(ctx context.Context, item screening.Config) (screening.Config, error)
	GetByID(ctx context.Context, tenantID, scenarioID, configID string) (screening.Config, error)
	ListByScenario(ctx context.Context, tenantID, scenarioID string) ([]screening.Config, error)
	ListActiveByScenario(ctx context.Context, tenantID, scenarioID string) ([]screening.Config, error)
	Update(ctx context.Context, item screening.Config) (screening.Config, error)
	Delete(ctx context.Context, tenantID, scenarioID, configID string) error
}

type ScreeningExecutionRepository interface {
	ReconcileSource(ctx context.Context, tenantID, sourceID, decisionID, configID string) (screening.Execution, error)
	CreateMany(ctx context.Context, items []screening.Execution) ([]screening.Execution, error)
	GetByID(ctx context.Context, tenantID, executionID string) (screening.Execution, error)
	ListByDecision(ctx context.Context, tenantID, decisionID string) ([]screening.Execution, error)
	ListByStatus(ctx context.Context, status screening.ExecutionStatus, limit int) ([]screening.Execution, error)
	Update(ctx context.Context, item screening.Execution) (screening.Execution, error)
	UpdateStatus(ctx context.Context, id string, status screening.ExecutionStatus) error
}

type ScoringConfigRepository interface {
	Create(ctx context.Context, item scoring.Config) (scoring.Config, error)
	GetByID(ctx context.Context, tenantID, scenarioID, configID string) (scoring.Config, error)
	ListByScenario(ctx context.Context, tenantID, scenarioID string) ([]scoring.Config, error)
	ListActiveByScenario(ctx context.Context, tenantID, scenarioID string) ([]scoring.Config, error)
	Update(ctx context.Context, item scoring.Config) (scoring.Config, error)
	Delete(ctx context.Context, tenantID, scenarioID, configID string) error
}

type ScoringRequestRepository interface {
	CreateMany(ctx context.Context, items []scoring.Request) ([]scoring.Request, error)
	GetByID(ctx context.Context, tenantID, requestID string) (scoring.Request, error)
	ListByDecision(ctx context.Context, tenantID, decisionID string) ([]scoring.Request, error)
	ListByStatus(ctx context.Context, status scoring.RequestStatus, limit int) ([]scoring.Request, error)
	Update(ctx context.Context, item scoring.Request) (scoring.Request, error)
	UpdateStatus(ctx context.Context, id string, status scoring.RequestStatus) error
}

type CustomListRepository interface {
	ScreeningIgnoreWords(context.Context, string, string) ([]string, error)
	CreateList(ctx context.Context, item platform.CustomList) (platform.CustomList, error)
	ListLists(ctx context.Context, tenantID string) ([]platform.CustomList, error)
	GetListByID(ctx context.Context, tenantID, listID string) (platform.CustomList, error)
	UpdateList(ctx context.Context, item platform.CustomList) (platform.CustomList, error)
	DeleteList(ctx context.Context, tenantID, listID string) error
	Create(ctx context.Context, item platform.CustomListEntry) (platform.CustomListEntry, error)
	ListEntriesByListID(ctx context.Context, tenantID, listID string) ([]platform.CustomListEntry, error)
	UpdateEntry(ctx context.Context, item platform.CustomListEntry) (platform.CustomListEntry, error)
	RenameEntriesByListID(ctx context.Context, tenantID, listID, listName string) error
	DeleteEntry(ctx context.Context, tenantID, listID, entryID string) error
	ListByName(ctx context.Context, tenantID, listName string) ([]platform.CustomListEntry, error)
	// Contains reports whether an entry with value exists in the named list and
	// is unexpired at asOf (expires_at is NULL or strictly after asOf).
	Contains(ctx context.Context, tenantID, listName, value string, asOf time.Time) (bool, error)
}

type RecordTagRepository interface {
	Create(ctx context.Context, item platform.RecordTag) (platform.RecordTag, error)
	ListByObject(ctx context.Context, tenantID, objectType, objectID string) ([]platform.RecordTag, error)
	HasTag(ctx context.Context, tenantID, objectType, objectID, tag string) (bool, error)
}

type RiskSnapshotRepository interface {
	Create(ctx context.Context, item platform.RiskSnapshot) (platform.RiskSnapshot, error)
	GetByObject(ctx context.Context, tenantID, objectType, objectID string) (*platform.RiskSnapshot, error)
}

// RiskSignalRepository owns core.risk_signals. Every query is tenant-qualified.
type RiskSignalRepository interface {
	// CreateMany inserts signals idempotently, keyed by tenant, source decision
	// and source workflow action, and returns the number of new rows.
	CreateMany(ctx context.Context, items []platform.RiskSignal) (int, error)
	// HasActiveSignal reports whether one named signal exists for the subject
	// with expires_at strictly after asOf, regardless of its weight.
	HasActiveSignal(ctx context.Context, tenantID, subjectType, subjectValue, signal string, asOf time.Time) (bool, error)
	// ActiveSummary groups the signals on one subject that are unexpired at asOf
	// (expires_at strictly after asOf). It fails rather than returning a partial
	// summary when the subject has more than platform.MaxActiveRiskSignalNames
	// distinct active signal names.
	ActiveSummary(ctx context.Context, tenantID, subjectType, subjectValue string, asOf time.Time) (platform.RiskSignalSummary, error)
}

// RiskStatePruner deletes expired carried state in bounded batches. It is a
// maintenance operation across all tenants and is used only by the worker.
type RiskStatePruner interface {
	PruneExpiredRiskSignals(ctx context.Context, expiredBefore time.Time, limit int) (int, error)
	PruneExpiredCustomListEntries(ctx context.Context, expiredBefore time.Time, limit int) (int, error)
}

// TestRunRef names one test run.
type TestRunRef struct {
	TenantID string
	ID       string
}

// TestRunPruneBatch is the outcome of one bounded prune transaction.
type TestRunPruneBatch struct {
	// RowsDeleted counts phantom decisions and comparisons deleted (phantom
	// rule executions and comparisons cascading from a phantom decision are
	// not counted separately).
	RowsDeleted int
	// RunDeleted is true when the run row was deleted, or was already gone.
	RunDeleted bool
}

// TestRunPruner deletes ended test runs and their evaluation data in
// bounded batches. It is maintenance across all tenants, used only by the
// worker; every delete is keyed by the run's (tenant_id, id).
type TestRunPruner interface {
	// ListPrunableTestRuns returns at most limit runs that ended (cancelled
	// at updated_at, or expired at expires_at) before endedBefore, oldest
	// end first.
	ListPrunableTestRuns(ctx context.Context, endedBefore time.Time, limit int) ([]TestRunRef, error)
	// PruneTestRunBatch runs one short transaction: it locks the run (only
	// if it still ended before endedBefore), deletes at most batch phantom
	// decisions (cascading to their rule executions and comparisons), else
	// at most batch comparisons without a phantom decision, and deletes the
	// run row once nothing is left.
	PruneTestRunBatch(ctx context.Context, run TestRunRef, endedBefore time.Time, batch int) (TestRunPruneBatch, error)
}

// TrainingExclusionRepository owns core.training_exclusions. Every query is
// tenant-qualified. Writers never assign change_seq; see
// TrainingExclusionSequencer.
type TrainingExclusionRepository interface {
	// CreateMany inserts system-source exclusions idempotently, keyed by
	// tenant, source and source_ref, and returns the number of new rows.
	CreateMany(ctx context.Context, items []training.Exclusion) (int, error)
	// Create inserts one exclusion. When (tenant, source, source_ref) already
	// exists it returns the stored row and created=false without changing it.
	Create(ctx context.Context, item training.Exclusion) (stored training.Exclusion, created bool, err error)
	// GetForUpdate locks one exclusion row for a reversal.
	GetForUpdate(ctx context.Context, tenantID, id string) (training.Exclusion, error)
	// Reverse marks an active exclusion reversed. It fails when the row is
	// missing, already reversed or not reversible.
	Reverse(ctx context.Context, tenantID, id, actorID, note, operationID string, at time.Time) (training.Exclusion, error)
	Get(ctx context.Context, tenantID, id string) (training.Exclusion, error)
	List(ctx context.Context, tenantID string, filter training.ListFilter) (training.Page, error)
}

// TrainingExclusionSequencer assigns change_seq to committed pending
// exclusions. Each call is one serialized, short database transaction.
type TrainingExclusionSequencer interface {
	// AssignChangeSequence sequences at most limit pending rows. acquired is
	// false when another sequencer held the lock and nothing was done.
	AssignChangeSequence(ctx context.Context, limit int) (assigned int, acquired bool, err error)
}

// CaseTrainingStateStore applies one case-manager training-state event in its
// own short transaction: a conditional upsert of the per-decision state keyed
// by sequence, and the matching open_case exclusion change. A stale or
// duplicate event returns Applied=false and changes nothing.
type CaseTrainingStateStore interface {
	Apply(ctx context.Context, event training.CaseTrainingEvent, actor string, newID func() string, now time.Time) (training.CaseTrainingResult, error)
}

type IPFlagRepository interface {
	Create(ctx context.Context, item platform.IPFlag) (platform.IPFlag, error)
	HasFlag(ctx context.Context, tenantID, ipAddress, flag string) (bool, error)
	ListByIP(ctx context.Context, tenantID, ipAddress string) ([]platform.IPFlag, error)
}
