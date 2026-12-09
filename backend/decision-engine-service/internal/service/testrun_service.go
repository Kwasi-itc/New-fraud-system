package service

import (
	"context"
	"fmt"
	"log/slog"
	"strings"
	"time"

	domainast "github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/domain/ast"
	"github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/domain/decision"
	"github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/domain/payload"
	"github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/domain/scenario"
	"github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/ports"
	asteval "github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/runtime/ast_eval"
)

// TestRunSemanticsParity compares the draft (phantom) iteration under v1, v2
// and v3 evaluation semantics, and the draft with the live iteration on the
// same object (LiveVsDraft). Matches and MismatchDetail keep their v1-vs-v2
// meaning; V3Matches compares v3 with v2.
type TestRunSemanticsParity struct {
	Matches          bool   `json:"matches"`
	V1Triggered      bool   `json:"v1_triggered"`
	V2Triggered      bool   `json:"v2_triggered"`
	V1Outcome        string `json:"v1_outcome,omitempty"`
	V2Outcome        string `json:"v2_outcome,omitempty"`
	V1Score          int    `json:"v1_score"`
	V2Score          int    `json:"v2_score"`
	MismatchDetail   string `json:"mismatch_detail,omitempty"`
	V3Triggered      bool   `json:"v3_triggered"`
	V3Outcome        string `json:"v3_outcome,omitempty"`
	V3Score          int    `json:"v3_score"`
	V3Matches        bool   `json:"v3_matches"`
	V3MismatchDetail string `json:"v3_mismatch_detail,omitempty"`
	// Error is set when the per-semantics comparison could not be computed
	// (for example a v1/v2 null operand in the trigger); the other fields
	// are then zero and must not be read as a match or mismatch.
	Error       string                 `json:"error,omitempty"`
	LiveVsDraft *TestRunLiveComparison `json:"live_vs_draft,omitempty"`
}

// TestRunLiveComparison is the live-vs-draft comparison of one test-run
// evaluation. Category is one of decision.OutcomeChangeCategories.
type TestRunLiveComparison struct {
	Category       string              `json:"category"`
	LiveSemantics  string              `json:"live_semantics"`
	DraftSemantics string              `json:"draft_semantics"`
	LiveTriggered  bool                `json:"live_triggered"`
	DraftTriggered bool                `json:"draft_triggered"`
	LiveOutcome    string              `json:"live_outcome,omitempty"`
	DraftOutcome   string              `json:"draft_outcome,omitempty"`
	LiveScore      int                 `json:"live_score"`
	DraftScore     int                 `json:"draft_score"`
	RuleChanges    []TestRunRuleChange `json:"rule_changes"`
}

// RuleOutcomeAbsent marks the side of a rule change on which the rule does
// not exist.
const RuleOutcomeAbsent = "absent"

// TestRunRuleChange is one rule whose outcome differs between the live and
// draft iterations, or that exists on only one side. Rules are matched by
// stable_rule_id, then by unique name.
type TestRunRuleChange struct {
	RuleName         string `json:"rule_name"`
	StableRuleID     string `json:"stable_rule_id,omitempty"`
	LiveRuleID       string `json:"live_rule_id,omitempty"`
	DraftRuleID      string `json:"draft_rule_id,omitempty"`
	LiveOutcome      string `json:"live_outcome"`
	DraftOutcome     string `json:"draft_outcome"`
	MatchedBy        string `json:"matched_by"`
	EvaluationStored bool   `json:"evaluation_stored"`
}

// TestRunOutcomeChanges is the per-category count of a test run's
// evaluations and, when a category is selected, one page of them.
type TestRunOutcomeChanges struct {
	Counts     map[string]int
	Total      int
	Items      []decision.TestRunComparison
	NextCursor *ports.TestRunComparisonListFilter
}

type TestRunEvaluationResult struct {
	Live            DecisionEvaluationResult `json:"live"`
	Phantom         DecisionEvaluationResult `json:"phantom"`
	SemanticsParity *TestRunSemanticsParity  `json:"semantics_parity,omitempty"`
}

type TestRunDecisionSummary struct {
	Outcome string `json:"outcome"`
	Score   int    `json:"score"`
	Count   int    `json:"count"`
}

type TestRunRuleStat struct {
	RuleID       string `json:"rule_id"`
	RuleName     string `json:"rule_name"`
	HitCount     int    `json:"hit_count"`
	NoHitCount   int    `json:"no_hit_count"`
	SnoozedCount int    `json:"snoozed_count"`
	SkippedCount int    `json:"skipped_count"`
	TotalCount   int    `json:"total_count"`
}

type TestRunService struct {
	payloadValidator            *payload.Validator
	txManager                   ports.TransactionManager
	idGen                       ports.IDGenerator
	clock                       ports.Clock
	scenarioRepo                ports.ScenarioRepository
	iterationRepo               ports.ScenarioIterationRepository
	ruleRepo                    ports.RuleRepository
	dataModelReader             ports.DataModelReader
	tenantDataReader            ports.TenantDataReader
	decisionRepo                ports.DecisionRepository
	testRunRepo                 ports.TestRunRepository
	phantomDecisionRepo         ports.PhantomDecisionRepository
	phantomRuleExecRepo         ports.PhantomRuleExecutionRepository
	customListRepo              ports.CustomListRepository
	recordTagRepo               ports.RecordTagRepository
	riskRepo                    ports.RiskSnapshotRepository
	ipFlagRepo                  ports.IPFlagRepository
	geoIPLookup                 ports.GeoIPLookup
	networkOwnerLookup          ports.NetworkOwnerLookup
	riskSignalRepo              ports.RiskSignalRepository
	profileReader               ports.ProfileReader
	seenValueReader             ports.SeenValueReader
	comparisonRepo              ports.TestRunComparisonRepository
	aggregatePushdownMode       string
	aggregatePushdownAggregates []string
	ruleEvaluationConcurrency   int
}

func (s *TestRunService) SetGeoIPLookup(lookup ports.GeoIPLookup) {
	if s == nil {
		return
	}
	s.geoIPLookup = lookup
}

// SetNetworkOwnerLookup configures the optional ASN database for IPASN/IPASOrg.
func (s *TestRunService) SetNetworkOwnerLookup(lookup ports.NetworkOwnerLookup) {
	if s == nil {
		return
	}
	s.networkOwnerLookup = lookup
}

// SetRiskSignalRepository configures read-only access to carried risk state.
// Test runs never write risk signals.
func (s *TestRunService) SetRiskSignalRepository(repo ports.RiskSignalRepository) {
	if s == nil {
		return
	}
	s.riskSignalRepo = repo
}

// SetStatisticsReaders configures read-only access to ingestion-owned entity
// profiles and seen-value sets for the statistical rule functions.
func (s *TestRunService) SetStatisticsReaders(profiles ports.ProfileReader, seenValues ports.SeenValueReader) {
	if s == nil {
		return
	}
	s.profileReader = profiles
	s.seenValueReader = seenValues
}

// SetComparisonRepository configures the read side of the live-vs-draft
// comparisons (counts, lists and stored phantom evaluation trees). Writes go
// through the transaction's MutationStore.
func (s *TestRunService) SetComparisonRepository(repo ports.TestRunComparisonRepository) {
	if s == nil {
		return
	}
	s.comparisonRepo = repo
}

// runtimeLookups returns the optional evaluation read dependencies.
func (s TestRunService) runtimeLookups() runtimeLookups {
	return runtimeLookups{GeoIP: s.geoIPLookup, NetworkOwner: s.networkOwnerLookup, RiskSignals: s.riskSignalRepo, Profiles: s.profileReader, SeenValues: s.seenValueReader}
}

func NewTestRunService(
	txManager ports.TransactionManager,
	idGen ports.IDGenerator,
	clock ports.Clock,
	scenarioRepo ports.ScenarioRepository,
	iterationRepo ports.ScenarioIterationRepository,
	ruleRepo ports.RuleRepository,
	dataModelReader ports.DataModelReader,
	tenantDataReader ports.TenantDataReader,
	decisionRepo ports.DecisionRepository,
	testRunRepo ports.TestRunRepository,
	phantomDecisionRepo ports.PhantomDecisionRepository,
	phantomRuleExecRepo ports.PhantomRuleExecutionRepository,
	customListRepo ports.CustomListRepository,
	recordTagRepo ports.RecordTagRepository,
	riskRepo ports.RiskSnapshotRepository,
	ipFlagRepo ports.IPFlagRepository,
	aggregatePushdownMode string,
	aggregatePushdownAggregates []string,
	ruleEvaluationConcurrency int,
) TestRunService {
	return TestRunService{
		payloadValidator:            payload.NewValidator(),
		txManager:                   txManager,
		idGen:                       idGen,
		clock:                       clock,
		scenarioRepo:                scenarioRepo,
		iterationRepo:               iterationRepo,
		ruleRepo:                    ruleRepo,
		dataModelReader:             dataModelReader,
		tenantDataReader:            tenantDataReader,
		decisionRepo:                decisionRepo,
		testRunRepo:                 testRunRepo,
		phantomDecisionRepo:         phantomDecisionRepo,
		phantomRuleExecRepo:         phantomRuleExecRepo,
		customListRepo:              customListRepo,
		recordTagRepo:               recordTagRepo,
		riskRepo:                    riskRepo,
		ipFlagRepo:                  ipFlagRepo,
		aggregatePushdownMode:       aggregatePushdownMode,
		aggregatePushdownAggregates: append([]string(nil), aggregatePushdownAggregates...),
		ruleEvaluationConcurrency:   ruleEvaluationConcurrency,
	}
}

func (s TestRunService) Create(ctx context.Context, tenantID, scenarioID, phantomIterationID string, expiresAt time.Time) (scenario.TestRun, error) {
	scn, err := s.scenarioRepo.GetByID(ctx, tenantID, scenarioID)
	if err != nil {
		return scenario.TestRun{}, err
	}
	if scn.LiveIterationID == nil {
		return scenario.TestRun{}, fmt.Errorf("scenario has no live iteration")
	}
	if *scn.LiveIterationID == phantomIterationID {
		return scenario.TestRun{}, fmt.Errorf("phantom iteration must differ from live iteration")
	}
	if _, err := s.iterationRepo.GetByID(ctx, tenantID, scenarioID, phantomIterationID); err != nil {
		return scenario.TestRun{}, err
	}

	now := s.clock.Now()
	item := scenario.TestRun{
		ID:                 s.idGen.New().String(),
		TenantID:           tenantID,
		ScenarioID:         scenarioID,
		LiveIterationID:    *scn.LiveIterationID,
		PhantomIterationID: phantomIterationID,
		Status:             scenario.TestRunStatusUp,
		CreatedAt:          now,
		ExpiresAt:          expiresAt,
		UpdatedAt:          now,
	}
	var created scenario.TestRun
	err = s.txManager.Run(ctx, func(store ports.MutationStore) error {
		var err error
		created, err = store.TestRuns().Create(ctx, item)
		return err
	})
	return created, err
}

func (s TestRunService) ListByScenario(ctx context.Context, tenantID, scenarioID string) ([]scenario.TestRun, error) {
	return s.testRunRepo.ListByScenario(ctx, tenantID, scenarioID)
}

func (s TestRunService) GetByID(ctx context.Context, tenantID, testRunID string) (scenario.TestRun, error) {
	return s.testRunRepo.GetByID(ctx, tenantID, testRunID)
}

func (s TestRunService) Cancel(ctx context.Context, tenantID, testRunID string) (scenario.TestRun, error) {
	return s.testRunRepo.UpdateStatus(ctx, tenantID, testRunID, scenario.TestRunStatusDown, s.clock.Now())
}

func (s TestRunService) Evaluate(ctx context.Context, tenantID, testRunID string, req DecisionEvaluationRequest) (TestRunEvaluationResult, error) {
	tr, err := s.testRunRepo.GetByID(ctx, tenantID, testRunID)
	if err != nil {
		return TestRunEvaluationResult{}, err
	}
	if tr.Status != scenario.TestRunStatusUp {
		return TestRunEvaluationResult{}, fmt.Errorf("test run is not active")
	}
	if s.clock.Now().After(tr.ExpiresAt) {
		return TestRunEvaluationResult{}, fmt.Errorf("test run is expired")
	}
	scn, err := s.scenarioRepo.GetByID(ctx, tenantID, tr.ScenarioID)
	if err != nil {
		return TestRunEvaluationResult{}, err
	}
	if req.ObjectType != scn.TriggerObjectType {
		return TestRunEvaluationResult{}, fmt.Errorf("object_type does not match scenario trigger object type")
	}
	model, err := s.dataModelReader.GetTenantModel(ctx, tenantID)
	if err != nil {
		return TestRunEvaluationResult{}, err
	}
	validator := s.payloadValidator
	if validator == nil {
		validator = payload.NewValidator()
	}
	req, err = prepareObject(ctx, tenantID, req, model, s.tenantDataReader, validator)
	if err != nil {
		return TestRunEvaluationResult{}, err
	}

	liveResult, err := evaluateScenarioByIteration(ctx, s.idGen, s.clock, tr.TenantID, tr.ScenarioID, tr.LiveIterationID, req, s.iterationRepo, s.ruleRepo, s.dataModelReader, s.tenantDataReader, s.decisionRepo, s.customListRepo, s.recordTagRepo, s.riskRepo, s.ipFlagRepo, s.aggregatePushdownMode, s.aggregatePushdownAggregates, s.ruleEvaluationConcurrency, s.runtimeLookups())
	if err != nil {
		return TestRunEvaluationResult{}, err
	}
	phantom, err := evaluatePhantomByIteration(ctx, s.idGen, s.clock, tr.TenantID, tr.ScenarioID, tr.PhantomIterationID, tr.ID, req, s.iterationRepo, s.ruleRepo, s.dataModelReader, s.tenantDataReader, s.decisionRepo, s.customListRepo, s.recordTagRepo, s.riskRepo, s.ipFlagRepo, s.aggregatePushdownMode, s.aggregatePushdownAggregates, s.ruleEvaluationConcurrency, s.runtimeLookups())
	if err != nil {
		return TestRunEvaluationResult{}, err
	}
	comparison := compareLiveDraft(liveResult, phantom)
	liveOnlyCount, liveOnlyRules := liveOnlyRuleChanges(comparison.RuleChanges)

	now := s.clock.Now()
	record := decision.TestRunComparison{
		ID:                s.idGen.New().String(),
		TenantID:          tr.TenantID,
		TestRunID:         tr.ID,
		ObjectID:          req.ObjectID,
		Category:          comparison.Category,
		LiveSemantics:     comparison.LiveSemantics,
		DraftSemantics:    comparison.DraftSemantics,
		LiveTriggered:     comparison.LiveTriggered,
		DraftTriggered:    comparison.DraftTriggered,
		LiveOutcome:       comparison.LiveOutcome,
		DraftOutcome:      comparison.DraftOutcome,
		LiveScore:         comparison.LiveScore,
		DraftScore:        comparison.DraftScore,
		ChangedRuleCount:  len(comparison.RuleChanges),
		LiveOnlyRuleCount: &liveOnlyCount,
		LiveOnlyRules:     liveOnlyRules,
		CreatedAt:         now,
	}
	var storedPhantom decision.PhantomDecision
	var storedExecs []decision.PhantomRuleExecution
	err = s.txManager.Run(ctx, func(store ports.MutationStore) error {
		if phantom.decision != nil {
			var err error
			storedPhantom, err = store.PhantomDecisions().Create(ctx, *phantom.decision)
			if err != nil {
				return err
			}
			storedExecs, err = store.PhantomRuleExecutions().CreateMany(ctx, phantom.executions)
			if err != nil {
				return err
			}
			record.PhantomDecisionID = &storedPhantom.ID
		}
		comparisons := store.TestRunComparisons()
		if comparisons == nil {
			return fmt.Errorf("test run comparison store is not configured")
		}
		return comparisons.Create(ctx, record)
	})
	if err != nil {
		return TestRunEvaluationResult{}, err
	}

	phantomResult := DecisionEvaluationResult{Triggered: false, ModelRevision: model.RevisionID}
	if phantom.decision != nil {
		d := decision.Decision{
			ID:                  storedPhantom.ID,
			TenantID:            storedPhantom.TenantID,
			ScenarioID:          storedPhantom.ScenarioID,
			ScenarioIterationID: storedPhantom.ScenarioIterationID,
			ObjectID:            storedPhantom.ObjectID,
			ObjectType:          storedPhantom.ObjectType,
			Outcome:             storedPhantom.Outcome,
			Score:               storedPhantom.Score,
			Triggered:           storedPhantom.Triggered,
			CreatedAt:           storedPhantom.CreatedAt,
		}
		phantomRuleResults := make([]decision.RuleExecution, len(storedExecs))
		for i, item := range storedExecs {
			phantomRuleResults[i] = decision.RuleExecution{
				ID:            item.ID,
				DecisionID:    item.PhantomDecisionID,
				RuleID:        item.RuleID,
				RuleName:      item.RuleName,
				Outcome:       item.Outcome,
				SkipReason:    item.SkipReason,
				ScoreModifier: item.ScoreModifier,
				Evaluation:    item.Evaluation,
				CreatedAt:     item.CreatedAt,
			}
		}
		phantomResult = DecisionEvaluationResult{
			ModelRevision:  model.RevisionID,
			Triggered:      true,
			Decision:       &d,
			RuleExecutions: phantomRuleResults,
		}
	}

	parity, err := s.CompareSemanticsParity(ctx, tr.TenantID, tr.ScenarioID, tr.PhantomIterationID, req)
	if err != nil {
		// The per-semantics comparison is advisory: report why it is missing
		// instead of returning a zero value that reads as a mismatch.
		slog.Default().Warn("test run semantics parity failed", "tenant_id", tr.TenantID, "test_run_id", tr.ID, "error", err)
		parity = TestRunSemanticsParity{Error: err.Error()}
	}
	parity.LiveVsDraft = &comparison

	return TestRunEvaluationResult{
		Live:            liveResult,
		Phantom:         phantomResult,
		SemanticsParity: &parity,
	}, nil
}

// OutcomeChanges returns the per-category counts of a test run's
// evaluations and, when filter.Category is set, one keyset page of that
// category (newest first).
func (s TestRunService) OutcomeChanges(ctx context.Context, tenantID, testRunID string, filter ports.TestRunComparisonListFilter) (TestRunOutcomeChanges, error) {
	if s.comparisonRepo == nil {
		return TestRunOutcomeChanges{}, fmt.Errorf("test run comparison store is not configured")
	}
	if _, err := s.testRunRepo.GetByID(ctx, tenantID, testRunID); err != nil {
		return TestRunOutcomeChanges{}, err
	}
	counts, err := s.comparisonRepo.CountByCategory(ctx, tenantID, testRunID)
	if err != nil {
		return TestRunOutcomeChanges{}, err
	}
	out := TestRunOutcomeChanges{Counts: counts}
	for _, count := range counts {
		out.Total += count
	}
	if filter.Category == "" {
		return out, nil
	}
	limit := filter.Limit
	filter.Limit = limit + 1
	items, err := s.comparisonRepo.List(ctx, tenantID, testRunID, filter)
	if err != nil {
		return TestRunOutcomeChanges{}, err
	}
	if len(items) > limit {
		items = items[:limit]
		last := items[len(items)-1]
		createdAt := last.CreatedAt
		out.NextCursor = &ports.TestRunComparisonListFilter{Category: filter.Category, Limit: limit, BeforeCreatedAt: &createdAt, BeforeID: last.ID}
	}
	out.Items = items
	return out, nil
}

// PhantomRuleExecutions returns a phantom decision's rule executions with
// their stored evaluation trees (present only for executions whose outcome
// differed from live).
func (s TestRunService) PhantomRuleExecutions(ctx context.Context, tenantID, testRunID, phantomDecisionID string) ([]decision.PhantomRuleExecution, bool, error) {
	if s.comparisonRepo == nil {
		return nil, false, fmt.Errorf("test run comparison store is not configured")
	}
	return s.comparisonRepo.PhantomRuleExecutions(ctx, tenantID, testRunID, phantomDecisionID)
}

// LiveOnlyRuleChanges returns the changed live rules without a draft
// counterpart for a phantom decision of the test run. Together with the
// phantom rule executions that carry a live outcome they account for the
// comparison's changed_rule_count. found is false when the phantom decision
// has no comparison in that tenant and test run.
func (s TestRunService) LiveOnlyRuleChanges(ctx context.Context, tenantID, testRunID, phantomDecisionID string) (decision.LiveOnlyRuleChanges, bool, error) {
	if s.comparisonRepo == nil {
		return decision.LiveOnlyRuleChanges{}, false, fmt.Errorf("test run comparison store is not configured")
	}
	return s.comparisonRepo.LiveOnlyRuleChanges(ctx, tenantID, testRunID, phantomDecisionID)
}

// liveOnlyRuleChanges extracts the live rules without a draft counterpart
// from a comparison's rule changes: the exact count and at most
// decision.MaxStoredLiveOnlyRuleChanges entries.
func liveOnlyRuleChanges(changes []TestRunRuleChange) (int, []decision.LiveOnlyRuleChange) {
	count := 0
	var out []decision.LiveOnlyRuleChange
	for _, change := range changes {
		if change.DraftRuleID != "" || change.DraftOutcome != RuleOutcomeAbsent {
			continue
		}
		count++
		if len(out) < decision.MaxStoredLiveOnlyRuleChanges {
			out = append(out, decision.LiveOnlyRuleChange{RuleName: change.RuleName, LiveRuleID: change.LiveRuleID,
				StableRuleID: change.StableRuleID, LiveOutcome: change.LiveOutcome})
		}
	}
	return count, out
}

// CompareSemanticsParity evaluates an iteration under both v1 and v2 evaluation semantics
// so authors can verify outcome parity before publishing v2 iterations.
func (s TestRunService) CompareSemanticsParity(
	ctx context.Context,
	tenantID, scenarioID, iterationID string,
	req DecisionEvaluationRequest,
) (TestRunSemanticsParity, error) {
	v1Res, err := evaluateScenarioByIterationWithSemantics(ctx, s.idGen, s.clock, tenantID, scenarioID, iterationID, req, s.iterationRepo, s.ruleRepo, s.dataModelReader, s.tenantDataReader, s.decisionRepo, s.customListRepo, s.recordTagRepo, s.riskRepo, s.ipFlagRepo, s.aggregatePushdownMode, s.aggregatePushdownAggregates, s.ruleEvaluationConcurrency, scenario.EvaluationSemanticsV1, s.runtimeLookups())
	if err != nil {
		return TestRunSemanticsParity{}, err
	}
	v2Res, err := evaluateScenarioByIterationWithSemantics(ctx, s.idGen, s.clock, tenantID, scenarioID, iterationID, req, s.iterationRepo, s.ruleRepo, s.dataModelReader, s.tenantDataReader, s.decisionRepo, s.customListRepo, s.recordTagRepo, s.riskRepo, s.ipFlagRepo, s.aggregatePushdownMode, s.aggregatePushdownAggregates, s.ruleEvaluationConcurrency, scenario.EvaluationSemanticsV2, s.runtimeLookups())
	if err != nil {
		return TestRunSemanticsParity{}, err
	}
	v3Res, err := evaluateScenarioByIterationWithSemantics(ctx, s.idGen, s.clock, tenantID, scenarioID, iterationID, req, s.iterationRepo, s.ruleRepo, s.dataModelReader, s.tenantDataReader, s.decisionRepo, s.customListRepo, s.recordTagRepo, s.riskRepo, s.ipFlagRepo, s.aggregatePushdownMode, s.aggregatePushdownAggregates, s.ruleEvaluationConcurrency, scenario.EvaluationSemanticsV3, s.runtimeLookups())
	if err != nil {
		return TestRunSemanticsParity{}, err
	}
	parity := TestRunSemanticsParity{
		Matches:     true,
		V1Triggered: v1Res.Triggered,
		V2Triggered: v2Res.Triggered,
		V3Triggered: v3Res.Triggered,
	}
	if v3Res.Decision != nil {
		parity.V3Outcome = string(v3Res.Decision.Outcome)
		parity.V3Score = v3Res.Decision.Score
	}
	parity.V3MismatchDetail = semanticsMismatch("v2", v2Res, "v3", v3Res)
	parity.V3Matches = parity.V3MismatchDetail == ""
	if v1Res.Decision != nil {
		parity.V1Outcome = string(v1Res.Decision.Outcome)
		parity.V1Score = v1Res.Decision.Score
	}
	if v2Res.Decision != nil {
		parity.V2Outcome = string(v2Res.Decision.Outcome)
		parity.V2Score = v2Res.Decision.Score
	}
	if parity.V1Triggered != parity.V2Triggered {
		parity.Matches = false
		parity.MismatchDetail = fmt.Sprintf("triggered differs: v1=%v v2=%v", parity.V1Triggered, parity.V2Triggered)
		return parity, nil
	}
	if parity.V1Outcome != parity.V2Outcome || parity.V1Score != parity.V2Score {
		parity.Matches = false
		parity.MismatchDetail = fmt.Sprintf("outcome/score differs: v1=(%s,%d) v2=(%s,%d)", parity.V1Outcome, parity.V1Score, parity.V2Outcome, parity.V2Score)
		return parity, nil
	}
	for i := 0; i < len(v1Res.RuleExecutions) && i < len(v2Res.RuleExecutions); i++ {
		if v1Res.RuleExecutions[i].Outcome != v2Res.RuleExecutions[i].Outcome {
			parity.Matches = false
			parity.MismatchDetail = fmt.Sprintf("rule %q outcome differs: v1=%s v2=%s", v1Res.RuleExecutions[i].RuleName, v1Res.RuleExecutions[i].Outcome, v2Res.RuleExecutions[i].Outcome)
			return parity, nil
		}
	}
	return parity, nil
}

// DecisionSummaries counts the run's phantom decisions per outcome and
// score, ordered by outcome then score (one aggregate statement; the
// result is bounded by the distinct outcome/score pairs, not the run size).
func (s TestRunService) DecisionSummaries(ctx context.Context, tenantID, testRunID string) ([]TestRunDecisionSummary, error) {
	counts, err := s.phantomDecisionRepo.SummarizeByTestRun(ctx, tenantID, testRunID)
	if err != nil {
		return nil, err
	}
	out := make([]TestRunDecisionSummary, len(counts))
	for i, c := range counts {
		out[i] = TestRunDecisionSummary{Outcome: c.Outcome, Score: c.Score, Count: c.Count}
	}
	return out, nil
}

// RuleStats counts the run's phantom rule executions per rule, ordered by
// rule id (one aggregate statement; the result is bounded by the rules of
// the draft iteration).
func (s TestRunService) RuleStats(ctx context.Context, tenantID, testRunID string) ([]TestRunRuleStat, error) {
	counts, err := s.phantomDecisionRepo.RuleStatsByTestRun(ctx, tenantID, testRunID)
	if err != nil {
		return nil, err
	}
	out := make([]TestRunRuleStat, len(counts))
	for i, c := range counts {
		out[i] = TestRunRuleStat{RuleID: c.RuleID, RuleName: c.RuleName, HitCount: c.Hit, NoHitCount: c.NoHit,
			SnoozedCount: c.Snoozed, SkippedCount: c.Skipped, TotalCount: c.Total}
	}
	return out, nil
}

func evaluateScenarioByIteration(
	ctx context.Context,
	idGen ports.IDGenerator,
	clock ports.Clock,
	tenantID, scenarioID, iterationID string,
	req DecisionEvaluationRequest,
	iterationRepo ports.ScenarioIterationRepository,
	ruleRepo ports.RuleRepository,
	dataModelReader ports.DataModelReader,
	tenantDataReader ports.TenantDataReader,
	decisionRepo ports.DecisionRepository,
	customListRepo ports.CustomListRepository,
	recordTagRepo ports.RecordTagRepository,
	riskRepo ports.RiskSnapshotRepository,
	ipFlagRepo ports.IPFlagRepository,
	aggregatePushdownMode string,
	aggregatePushdownAggregates []string,
	ruleEvaluationConcurrency int,
	lookups ...runtimeLookups,
) (DecisionEvaluationResult, error) {
	return evaluateScenarioByIterationWithSemantics(
		ctx, idGen, clock, tenantID, scenarioID, iterationID, req,
		iterationRepo, ruleRepo, dataModelReader, tenantDataReader, decisionRepo,
		customListRepo, recordTagRepo, riskRepo, ipFlagRepo,
		aggregatePushdownMode, aggregatePushdownAggregates, ruleEvaluationConcurrency,
		"", lookups...,
	)
}

func evaluateScenarioByIterationWithSemantics(
	ctx context.Context,
	idGen ports.IDGenerator,
	clock ports.Clock,
	tenantID, scenarioID, iterationID string,
	req DecisionEvaluationRequest,
	iterationRepo ports.ScenarioIterationRepository,
	ruleRepo ports.RuleRepository,
	dataModelReader ports.DataModelReader,
	tenantDataReader ports.TenantDataReader,
	decisionRepo ports.DecisionRepository,
	customListRepo ports.CustomListRepository,
	recordTagRepo ports.RecordTagRepository,
	riskRepo ports.RiskSnapshotRepository,
	ipFlagRepo ports.IPFlagRepository,
	aggregatePushdownMode string,
	aggregatePushdownAggregates []string,
	ruleEvaluationConcurrency int,
	semanticsOverride string,
	lookups ...runtimeLookups,
) (DecisionEvaluationResult, error) {
	iteration, err := iterationRepo.GetByID(ctx, tenantID, scenarioID, iterationID)
	if err != nil {
		return DecisionEvaluationResult{}, err
	}
	semantics := iteration.EvaluationSemantics
	if semanticsOverride != "" {
		semantics = semanticsOverride
	}
	if req.prepared == nil {
		if dataModelReader == nil {
			return DecisionEvaluationResult{}, fmt.Errorf("tenant model is not configured")
		}
		model, err := dataModelReader.GetTenantModel(ctx, tenantID)
		if err != nil {
			return DecisionEvaluationResult{}, err
		}
		req, err = prepareObject(ctx, tenantID, req, model, tenantDataReader, payload.NewValidator())
		if err != nil {
			return DecisionEvaluationResult{}, err
		}
	}
	model := &req.prepared.model
	tenantDataReader = req.prepared.reader
	runtime := asteval.Runtime{
		TenantID:                    tenantID,
		ObjectID:                    req.ObjectID,
		ObjectType:                  req.ObjectType,
		Fields:                      req.Fields,
		Now:                         clock.Now(),
		Model:                       model,
		TenantDataReader:            tenantDataReader,
		DecisionRepo:                decisionRepo,
		CustomListRepo:              customListRepo,
		RecordTagRepo:               recordTagRepo,
		RiskRepo:                    riskRepo,
		IPFlagRepo:                  ipFlagRepo,
		GeoIPLookup:                 firstRuntimeLookups(lookups).GeoIP,
		NetworkOwnerLookup:          firstRuntimeLookups(lookups).NetworkOwner,
		RiskSignalRepo:              firstRuntimeLookups(lookups).RiskSignals,
		ProfileReader:               firstRuntimeLookups(lookups).Profiles,
		SeenValueReader:             firstRuntimeLookups(lookups).SeenValues,
		AggregatePushdownMode:       aggregatePushdownMode,
		AggregatePushdownAggregates: aggregatePushdownAggregates,
		EvaluationSemantics:         semantics,
		AggregateResultCache:        asteval.NewAggregateResultCache(),
		GeoIPResultCache:            asteval.NewGeoIPResultCache(),
		NetworkOwnerResultCache:     asteval.NewNetworkOwnerResultCache(),
		RiskSignalCache:             asteval.NewRiskSignalCache(),
		StatisticsCache:             asteval.NewStatisticsCache(),
		TriggerIngestedAt:           req.prepared.triggerIngestedAt,
		TriggerIngestedAtSource:     req.prepared.triggerIngestedAtSource,
	}
	triggered, err := asteval.EvaluateFormula(ctx, iteration.TriggerFormula, runtime)
	if err != nil {
		return DecisionEvaluationResult{}, err
	}
	if !triggered {
		return DecisionEvaluationResult{Triggered: false, ModelRevision: model.RevisionID, semantics: normalizedSemantics(semantics)}, nil
	}
	rules, err := ruleRepo.ListByIteration(ctx, tenantID, scenarioID, iterationID)
	if err != nil {
		return DecisionEvaluationResult{}, err
	}
	now := clock.Now()
	decisionID := idGen.New().String()
	evaluatedRules, err := evaluateRules(ctx, rules, runtime, nil, ruleEvaluationConcurrency)
	if err != nil {
		return DecisionEvaluationResult{}, err
	}
	score := 0
	ruleExecs := make([]decision.RuleExecution, 0, len(evaluatedRules))
	for _, evaluatedRule := range evaluatedRules {
		if evaluatedRule.Matched {
			score += evaluatedRule.Rule.ScoreModifier
		}
		exec := newRuleExecution(
			now,
			decisionID,
			evaluatedRule.Rule,
			evaluatedRule.Matched,
			evaluatedRule.Evaluation,
		)
		exec.ID = idGen.New().String()
		if evaluatedRule.Skipped {
			exec.Outcome = "skipped"
			exec.SkipReason = evaluatedRule.SkipReason
		}
		ruleExecs = append(ruleExecs, exec)
	}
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
	stableRuleIDs := make(map[string]string, len(evaluatedRules))
	for _, evaluatedRule := range evaluatedRules {
		stableRuleIDs[evaluatedRule.Rule.ID] = evaluatedRule.Rule.StableRuleID
	}
	return DecisionEvaluationResult{Triggered: true, Decision: &item, RuleExecutions: ruleExecs, ModelRevision: model.RevisionID, semantics: normalizedSemantics(semantics), stableRuleIDs: stableRuleIDs}, nil
}

func evaluatePhantomByIteration(
	ctx context.Context,
	idGen ports.IDGenerator,
	clock ports.Clock,
	tenantID, scenarioID, iterationID, testRunID string,
	req DecisionEvaluationRequest,
	iterationRepo ports.ScenarioIterationRepository,
	ruleRepo ports.RuleRepository,
	dataModelReader ports.DataModelReader,
	tenantDataReader ports.TenantDataReader,
	decisionRepo ports.DecisionRepository,
	customListRepo ports.CustomListRepository,
	recordTagRepo ports.RecordTagRepository,
	riskRepo ports.RiskSnapshotRepository,
	ipFlagRepo ports.IPFlagRepository,
	aggregatePushdownMode string,
	aggregatePushdownAggregates []string,
	ruleEvaluationConcurrency int,
	lookups ...runtimeLookups,
) (phantomEvaluation, error) {
	iteration, err := iterationRepo.GetByID(ctx, tenantID, scenarioID, iterationID)
	if err != nil {
		return phantomEvaluation{}, err
	}
	out := phantomEvaluation{semantics: normalizedSemantics(iteration.EvaluationSemantics)}
	if req.prepared == nil {
		if dataModelReader == nil {
			return phantomEvaluation{}, fmt.Errorf("tenant model is not configured")
		}
		model, err := dataModelReader.GetTenantModel(ctx, tenantID)
		if err != nil {
			return phantomEvaluation{}, err
		}
		req, err = prepareObject(ctx, tenantID, req, model, tenantDataReader, payload.NewValidator())
		if err != nil {
			return phantomEvaluation{}, err
		}
	}
	model := &req.prepared.model
	tenantDataReader = req.prepared.reader
	runtime := asteval.Runtime{
		TenantID:                    tenantID,
		ObjectID:                    req.ObjectID,
		ObjectType:                  req.ObjectType,
		Fields:                      req.Fields,
		Now:                         clock.Now(),
		Model:                       model,
		TenantDataReader:            tenantDataReader,
		DecisionRepo:                decisionRepo,
		CustomListRepo:              customListRepo,
		RecordTagRepo:               recordTagRepo,
		RiskRepo:                    riskRepo,
		IPFlagRepo:                  ipFlagRepo,
		GeoIPLookup:                 firstRuntimeLookups(lookups).GeoIP,
		NetworkOwnerLookup:          firstRuntimeLookups(lookups).NetworkOwner,
		RiskSignalRepo:              firstRuntimeLookups(lookups).RiskSignals,
		ProfileReader:               firstRuntimeLookups(lookups).Profiles,
		SeenValueReader:             firstRuntimeLookups(lookups).SeenValues,
		AggregatePushdownMode:       aggregatePushdownMode,
		AggregatePushdownAggregates: aggregatePushdownAggregates,
		EvaluationSemantics:         iteration.EvaluationSemantics,
		AggregateResultCache:        asteval.NewAggregateResultCache(),
		GeoIPResultCache:            asteval.NewGeoIPResultCache(),
		NetworkOwnerResultCache:     asteval.NewNetworkOwnerResultCache(),
		RiskSignalCache:             asteval.NewRiskSignalCache(),
		StatisticsCache:             asteval.NewStatisticsCache(),
		TriggerIngestedAt:           req.prepared.triggerIngestedAt,
		TriggerIngestedAtSource:     req.prepared.triggerIngestedAtSource,
	}
	triggered, err := asteval.EvaluateFormula(ctx, iteration.TriggerFormula, runtime)
	if err != nil {
		return phantomEvaluation{}, err
	}
	if !triggered {
		return out, nil
	}
	rules, err := ruleRepo.ListByIteration(ctx, tenantID, scenarioID, iterationID)
	if err != nil {
		return phantomEvaluation{}, err
	}
	now := clock.Now()
	phantomID := idGen.New().String()
	evaluatedRules, err := evaluateRules(ctx, rules, runtime, nil, ruleEvaluationConcurrency)
	if err != nil {
		return phantomEvaluation{}, err
	}
	score := 0
	ruleExecs := make([]decision.PhantomRuleExecution, 0, len(evaluatedRules))
	for _, evaluatedRule := range evaluatedRules {
		if evaluatedRule.Matched {
			score += evaluatedRule.Rule.ScoreModifier
		}
		outcome := "no_hit"
		if evaluatedRule.Matched {
			outcome = "hit"
		} else if evaluatedRule.Skipped {
			outcome = "skipped"
		}
		ruleExecs = append(ruleExecs, decision.PhantomRuleExecution{
			ID:                idGen.New().String(),
			PhantomDecisionID: phantomID,
			RuleID:            evaluatedRule.Rule.ID,
			RuleName:          evaluatedRule.Rule.Name,
			Outcome:           outcome,
			SkipReason:        evaluatedRule.SkipReason,
			ScoreModifier:     evaluatedRule.Rule.ScoreModifier,
			CreatedAt:         now,
		})
		out.stableRuleIDs = append(out.stableRuleIDs, evaluatedRule.Rule.StableRuleID)
		out.evaluations = append(out.evaluations, evaluatedRule.Evaluation)
	}
	item := &decision.PhantomDecision{
		ID:                  phantomID,
		TestRunID:           testRunID,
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
	out.decision, out.executions = item, ruleExecs
	return out, nil
}

// phantomEvaluation is the draft iteration's result before it is stored.
// stableRuleIDs and evaluations are aligned with executions.
type phantomEvaluation struct {
	decision      *decision.PhantomDecision
	executions    []decision.PhantomRuleExecution
	stableRuleIDs []string
	evaluations   []*domainast.EvaluationNode
	semantics     string
}

// normalizedSemantics resolves an iteration's stored semantics ("" is v1).
func normalizedSemantics(value string) string {
	value = strings.ToLower(strings.TrimSpace(value))
	if value == "" {
		return scenario.EvaluationSemanticsV1
	}
	return value
}

// semanticsMismatch describes how two evaluations of one iteration under
// different semantics differ, or returns "" when they agree on trigger,
// outcome, score and every rule outcome.
func semanticsMismatch(leftName string, left DecisionEvaluationResult, rightName string, right DecisionEvaluationResult) string {
	if left.Triggered != right.Triggered {
		return fmt.Sprintf("triggered differs: %s=%v %s=%v", leftName, left.Triggered, rightName, right.Triggered)
	}
	var lo, ro string
	var ls, rs int
	if left.Decision != nil {
		lo, ls = string(left.Decision.Outcome), left.Decision.Score
	}
	if right.Decision != nil {
		ro, rs = string(right.Decision.Outcome), right.Decision.Score
	}
	if lo != ro || ls != rs {
		return fmt.Sprintf("outcome/score differs: %s=(%s,%d) %s=(%s,%d)", leftName, lo, ls, rightName, ro, rs)
	}
	for i := 0; i < len(left.RuleExecutions) && i < len(right.RuleExecutions); i++ {
		if left.RuleExecutions[i].Outcome != right.RuleExecutions[i].Outcome {
			return fmt.Sprintf("rule %q outcome differs: %s=%s %s=%s", left.RuleExecutions[i].RuleName, leftName, left.RuleExecutions[i].Outcome, rightName, right.RuleExecutions[i].Outcome)
		}
	}
	return ""
}

// compareLiveDraft classifies the draft evaluation against the live one and
// marks the draft executions whose outcome differs from live: their
// LiveOutcome and bounded evaluation tree are stored with them. Rule
// changes are computed only when both iterations triggered (a trigger
// change is the whole difference otherwise).
func compareLiveDraft(live DecisionEvaluationResult, draft phantomEvaluation) TestRunLiveComparison {
	out := TestRunLiveComparison{
		LiveSemantics:  live.semantics,
		DraftSemantics: draft.semantics,
		LiveTriggered:  live.Triggered,
		DraftTriggered: draft.decision != nil,
		RuleChanges:    []TestRunRuleChange{},
	}
	if out.LiveSemantics == "" {
		out.LiveSemantics = scenario.EvaluationSemanticsV1
	}
	if live.Decision != nil {
		out.LiveOutcome, out.LiveScore = string(live.Decision.Outcome), live.Decision.Score
	}
	if draft.decision != nil {
		out.DraftOutcome, out.DraftScore = string(draft.decision.Outcome), draft.decision.Score
	}
	switch {
	case out.LiveTriggered != out.DraftTriggered:
		out.Category = decision.OutcomeChangeTrigger
		return out
	case !out.LiveTriggered:
		out.Category = decision.OutcomeChangeNone
		return out
	}

	byStable := make(map[string]int, len(live.RuleExecutions))
	nameCount := make(map[string]int, len(live.RuleExecutions))
	for i, exec := range live.RuleExecutions {
		if stable := live.stableRuleIDs[exec.RuleID]; stable != "" {
			byStable[stable] = i
		}
		nameCount[exec.RuleName]++
	}
	byName := make(map[string]int, len(live.RuleExecutions))
	for i, exec := range live.RuleExecutions {
		if nameCount[exec.RuleName] == 1 {
			byName[exec.RuleName] = i
		}
	}
	matchedLive := make(map[int]bool, len(live.RuleExecutions))
	stored := 0
	for i := range draft.executions {
		exec := &draft.executions[i]
		change := TestRunRuleChange{RuleName: exec.RuleName, StableRuleID: draft.stableRuleIDs[i], DraftRuleID: exec.RuleID, DraftOutcome: exec.Outcome, LiveOutcome: RuleOutcomeAbsent, MatchedBy: "none"}
		liveIndex, ok := -1, false
		if change.StableRuleID != "" {
			liveIndex, ok = byStable[change.StableRuleID]
			if ok {
				change.MatchedBy = "stable_rule_id"
			}
		}
		if !ok {
			if index, found := byName[exec.RuleName]; found && !matchedLive[index] {
				liveIndex, ok, change.MatchedBy = index, true, "name"
			}
		}
		if ok {
			if matchedLive[liveIndex] {
				ok, change.MatchedBy = false, "none"
			} else {
				matchedLive[liveIndex] = true
				change.LiveRuleID = live.RuleExecutions[liveIndex].RuleID
				change.LiveOutcome = live.RuleExecutions[liveIndex].Outcome
			}
		}
		if change.LiveOutcome == change.DraftOutcome {
			continue
		}
		exec.LiveOutcome = change.LiveOutcome
		if tree := decision.BoundPhantomEvaluation(draft.evaluations[i], stored); tree != nil {
			exec.Evaluation = tree
			change.EvaluationStored = true
			if tree == draft.evaluations[i] {
				stored++
			}
		}
		out.RuleChanges = append(out.RuleChanges, change)
	}
	for i, exec := range live.RuleExecutions {
		if matchedLive[i] {
			continue
		}
		out.RuleChanges = append(out.RuleChanges, TestRunRuleChange{RuleName: exec.RuleName, StableRuleID: live.stableRuleIDs[exec.RuleID], LiveRuleID: exec.RuleID, LiveOutcome: exec.Outcome, DraftOutcome: RuleOutcomeAbsent, MatchedBy: "none"})
	}
	switch {
	case out.LiveOutcome != out.DraftOutcome:
		out.Category = decision.OutcomeChangeOutcome
	case out.LiveScore != out.DraftScore:
		out.Category = decision.OutcomeChangeScore
	case len(out.RuleChanges) > 0:
		out.Category = decision.OutcomeChangeRuleOutcomes
	default:
		out.Category = decision.OutcomeChangeNone
	}
	return out
}

// runtimeLookups groups optional evaluation read dependencies that are
// configured after service construction.
type runtimeLookups struct {
	GeoIP        ports.GeoIPLookup
	NetworkOwner ports.NetworkOwnerLookup
	RiskSignals  ports.RiskSignalRepository
	Profiles     ports.ProfileReader
	SeenValues   ports.SeenValueReader
}

func firstRuntimeLookups(lookups []runtimeLookups) runtimeLookups {
	if len(lookups) == 0 {
		return runtimeLookups{}
	}
	return lookups[0]
}
