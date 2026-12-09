package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/domain/anomaly"
	"github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/domain/anomaly/anomalytest"
	domainast "github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/domain/ast"
	"github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/domain/decision"
	"github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/domain/scenario"
	"github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/domain/training"
	"github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/ports"
	"github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/riverjobs"
	asteval "github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/runtime/ast_eval"
	storepostgres "github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/store/postgres"
	auth "github.com/Kwasi-itc/New-fraud-system/backend/platform-auth"
)

// --- harness -----------------------------------------------------------------

type wallClock struct{}

func (wallClock) Now() time.Time { return time.Now().UTC() }

// anomalyModelReader is a tenant data model whose revision tests can change.
type anomalyModelReader struct {
	mu    sync.Mutex
	model ports.TenantModel
}

func (r *anomalyModelReader) set(m ports.TenantModel) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.model = m
}

func (r *anomalyModelReader) GetTenantModel(context.Context, string) (ports.TenantModel, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.model, nil
}
func (r *anomalyModelReader) CreateIndexJob(context.Context, string, string, string, []string, string) (ports.ManagedIndexJob, error) {
	return ports.ManagedIndexJob{}, errors.New("not supported in tests")
}
func (r *anomalyModelReader) ListIndexJobs(context.Context, string) ([]ports.ManagedIndexJob, error) {
	return nil, nil
}
func (r *anomalyModelReader) RetryIndexJob(context.Context, string, string) error { return nil }

func paymentsModel(revision string, withChannel bool) ports.TenantModel {
	fields := map[string]ports.TenantModelField{
		"object_id":  {Name: "object_id", Type: "string"},
		"account_id": {Name: "account_id", Type: "string"},
		"amount":     {Name: "amount", Type: "float", Nullable: true},
		"hour":       {Name: "hour", Type: "int"},
		"created_at": {Name: "created_at", Type: "timestamp"},
	}
	if withChannel {
		fields["channel"] = ports.TenantModelField{Name: "channel", Type: "string"}
	}
	return ports.TenantModel{RevisionID: revision, RecordLookupField: "object_id",
		Tables: map[string]ports.TenantModelTable{"transactions": {ID: "t1", Name: "transactions", Fields: fields}}}
}

func anomPayload(field string) domainast.Node {
	return domainast.Node{Function: "Payload", Children: []domainast.Node{{Constant: field}}}
}

func paymentsFeatures() []anomaly.Feature {
	return []anomaly.Feature{
		{Name: "amount", Kind: anomaly.FeatureKindNumeric, Expression: anomPayload("amount"), NullPolicy: anomaly.NullPolicy{Impute: 0, MissingIndicator: true}},
		{Name: "hour_of_day", Kind: anomaly.FeatureKindNumeric, Expression: anomPayload("hour"), NullPolicy: anomaly.NullPolicy{Impute: 12}},
		{Name: "channel", Kind: anomaly.FeatureKindCategorical, Expression: anomPayload("channel"), Categories: []string{"web", "app"}},
	}
}

type anomalyEnv struct {
	pool     *pgxpool.Pool
	url      string
	tenant   string
	models   *anomalyModelReader
	registry storepostgres.AnomalyRegistry
	runtime  *AnomalyRuntime
	svc      AnomalyRegistryService
	tx       ports.TransactionManager
	scenario string
}

func newAnomalyEnv(t *testing.T) *anomalyEnv {
	t.Helper()
	pool, url := riskIntegrationPool(t)
	env := &anomalyEnv{pool: pool, url: url, tenant: uuid.NewString(), models: &anomalyModelReader{}}
	env.models.set(paymentsModel("rev-1", true))
	env.registry = storepostgres.NewAnomalyRegistry(pool)
	env.tx = storepostgres.NewTransactionManager(pool)
	env.runtime = NewAnomalyRuntime(env.registry, env.registry, AnomalyRuntimeConfig{SignalThrottle: time.Millisecond}, nil)
	env.runtime.SetShadowWriter(env.registry)
	env.svc = AnomalyRegistryService{Tx: env.tx, Store: env.registry, Queries: env.registry, Model: env.models,
		Runtime: env.runtime, IDs: uuidGeneratorForTest{}, Clock: wallClock{}, Promotion: env.registry, Partitions: env.registry}
	env.runtime.SetFailsafe(env.svc.RevalidateAfterRevisionChange)
	env.seedTenant(t, env.tenant)
	return env
}

func (e *anomalyEnv) seedTenant(t *testing.T, tenant string) {
	execOrFatal(t, e.pool, `INSERT INTO core.tenants(id,name,schema_name,status,created_at,updated_at) VALUES($1,'Anomaly',$2,'active',now(),now()) ON CONFLICT DO NOTHING`,
		tenant, "anom_"+strings.ReplaceAll(tenant, "-", ""))
}

func humanCtx(tenant, subject string, caps ...string) context.Context {
	m := map[string]bool{}
	for _, c := range caps {
		m[c] = true
	}
	return auth.WithPrincipal(context.Background(), auth.Principal{Type: auth.PrincipalUser, Subject: subject,
		TenantID: uuid.MustParse(tenant), SessionID: uuid.New(), AuthzVersion: 1, Capabilities: m})
}

func analyst(tenant string) context.Context {
	return humanCtx(tenant, "analyst-1", CapabilityAnomalyModelsRead, CapabilityAnomalyModelsWrite)
}

func approver(tenant string) context.Context {
	return humanCtx(tenant, "reviewer-1", CapabilityAnomalyModelsRead, CapabilityAnomalyModelsApprove)
}

func trainerCtx(tenant string) context.Context {
	return auth.WithPrincipal(context.Background(), auth.Principal{Type: auth.PrincipalService, Subject: "anomaly-trainer",
		TenantID: uuid.MustParse(tenant), Capabilities: map[string]bool{CapabilityAnomalyModelsSubmit: true}})
}

// seedScenario stores a live v2 scenario on transactions whose one rule
// scores anomaly_score(alias) >= 0.
func (e *anomalyEnv) seedScenario(t *testing.T, tenant, alias string) string {
	t.Helper()
	return e.seedScenarioWithRule(t, tenant, domainast.Node{Function: ">=", Children: []domainast.Node{
		{Function: asteval.FunctionAnomalyScore, NamedChildren: map[string]domainast.Node{"alias": {Constant: alias}}},
		{Constant: 0},
	}})
}

func (e *anomalyEnv) seedScenarioWithRule(t *testing.T, tenant string, rule domainast.Node) string {
	t.Helper()
	ctx := context.Background()
	now := time.Now().UTC()
	scn, err := storepostgres.NewScenarioRepository(e.pool).Create(ctx, scenario.Scenario{ID: uuid.NewString(), TenantID: tenant,
		Name: "anomaly " + uuid.NewString()[:8], TriggerObjectType: "transactions", CreatedAt: now, UpdatedAt: now})
	if err != nil {
		t.Fatal(err)
	}
	trigger, _ := json.Marshal(domainast.Node{Constant: true})
	review, block, decline := 10, 50, 100
	iter, err := storepostgres.NewScenarioIterationRepository(e.pool).Create(ctx, scenario.Iteration{ID: uuid.NewString(), ScenarioID: scn.ID,
		TenantID: tenant, Version: 1, Status: scenario.IterationStatusCommitted, TriggerFormula: trigger, ScoreReviewThreshold: &review,
		ScoreBlockAndReviewThreshold: &block, ScoreDeclineThreshold: &decline, EvaluationSemantics: scenario.EvaluationSemanticsV2, CreatedAt: now, CommittedAt: &now})
	if err != nil {
		t.Fatal(err)
	}
	formula, _ := json.Marshal(rule)
	if _, err := storepostgres.NewRuleRepository(e.pool).Create(ctx, scenario.Rule{ID: uuid.NewString(), IterationID: iter.ID, TenantID: tenant,
		Name: "anomalous payment", Formula: formula, ScoreModifier: 5, StableRuleID: uuid.NewString(), CreatedAt: now, UpdatedAt: now}); err != nil {
		t.Fatal(err)
	}
	if err := storepostgres.NewScenarioRepository(e.pool).SetLiveIterationID(ctx, tenant, scn.ID, &iter.ID); err != nil {
		t.Fatal(err)
	}
	return scn.ID
}

// decisions builds a DecisionService on the real database that shares the
// anomaly runtime (a new instance re-reads the tenant model).
func (e *anomalyEnv) decisions() *DecisionService { return e.decisionsAt(wallClock{}) }

// decisionsAt is decisions with the given evaluation clock.
func (e *anomalyEnv) decisionsAt(clock ports.Clock) *DecisionService {
	p := e.pool
	svc := NewDecisionService(
		e.tx, uuidGeneratorForTest{}, clock, e.models,
		storepostgres.NewScenarioRepository(p), storepostgres.NewScenarioIterationRepository(p), storepostgres.NewRuleRepository(p),
		&overloadedOnSecondAggregateReader{},
		storepostgres.NewDecisionRepository(p), storepostgres.NewRuleExecutionRepository(p),
		storepostgres.NewWorkflowRepository(p), storepostgres.NewWorkflowRuleRepository(p), storepostgres.NewWorkflowConditionRepository(p),
		storepostgres.NewWorkflowActionRepository(p), storepostgres.NewWorkflowExecutionRepository(p), storepostgres.NewRuleSnoozeRepository(p),
		storepostgres.NewOutboxEventRepository(p), storepostgres.NewCustomListRepository(p), storepostgres.NewRecordTagRepository(p),
		storepostgres.NewRiskSnapshotRepository(p), storepostgres.NewIPFlagRepository(p), storepostgres.NewScreeningConfigRepository(p),
		storepostgres.NewScreeningExecutionRepository(p), storepostgres.NewScoringConfigRepository(p), storepostgres.NewScoringRequestRepository(p),
		riverjobs.NoopWorkflowExecutionEnqueuer{}, riverjobs.NoopScreeningExecutionEnqueuer{}, riverjobs.NoopScoringRequestEnqueuer{}, riverjobs.NoopOutboxEventEnqueuer{},
		asteval.AggregatePushdownModeEnabled, []string{"count"}, 1, 1, 0, nil,
	)
	svc.InlinePolicy.Enabled = false
	svc.SetAnomalyRuntime(e.runtime, e.registry)
	return &svc
}

type decided struct {
	decision decision.Decision
	lineage  anomaly.Lineage
	details  map[string]any
	outcome  string
}

func findFunctionDetails(node *domainast.EvaluationNode, function string) map[string]any {
	if node == nil {
		return nil
	}
	if node.Function == function {
		return node.Details
	}
	for i := range node.Children {
		if d := findFunctionDetails(&node.Children[i], function); d != nil {
			return d
		}
	}
	return nil
}

func (e *anomalyEnv) decide(t *testing.T, svc *DecisionService, tenant string, fields map[string]any) decided {
	t.Helper()
	objectID := fields["object_id"].(string)
	result, err := svc.EvaluateAllLiveScenarios(context.Background(), tenant, DecisionEvaluationRequest{ObjectID: objectID, ObjectType: "transactions", Fields: fields})
	if err != nil {
		t.Fatalf("decision %s: %v", objectID, err)
	}
	if len(result.Results) != 1 || result.Results[0].Decision == nil || len(result.Results[0].RuleExecutions) != 1 {
		t.Fatalf("unexpected result: %+v", result)
	}
	d := decided{decision: *result.Results[0].Decision}
	stored, err := storepostgres.NewDecisionRepository(e.pool).GetByID(context.Background(), tenant, d.decision.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(stored.AnomalyLineage) > 0 {
		if err := json.Unmarshal(stored.AnomalyLineage, &d.lineage); err != nil {
			t.Fatal(err)
		}
	}
	exec := result.Results[0].RuleExecutions[0]
	d.outcome = exec.Outcome
	d.details = findFunctionDetails(exec.Evaluation, asteval.FunctionAnomalyScore)
	return d
}

func txn(id string, amount float64, hour int, channel string) map[string]any {
	f := map[string]any{"object_id": id, "account_id": "acct-" + id[len(id)-1:], "amount": amount, "hour": float64(hour), "created_at": time.Now().UTC().Format(time.RFC3339)}
	if channel != "" {
		f["channel"] = channel
	}
	return f
}

type logRow struct {
	decisionID string
	objectID   string
	values     []*float64
	excluded   bool
	record     bool
	period     bool
}

// readTrainerView reads the documented trainer contract for one version.
func (e *anomalyEnv) readTrainerView(t *testing.T, tenant, versionID string) []logRow {
	t.Helper()
	rows, err := e.pool.Query(context.Background(), `
		SELECT decision_id::text, object_id, feature_values, excluded, excluded_record, excluded_period
		FROM core.anomaly_feature_log_v1
		WHERE tenant_id = $1 AND feature_set_version_id = $2 AND evaluated_at >= now() - interval '1 day' AND evaluated_at < now() + interval '1 day'
		ORDER BY tenant_id, feature_set_version_id, evaluated_at, decision_id`, tenant, versionID)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []logRow
	for rows.Next() {
		var r logRow
		if err := rows.Scan(&r.decisionID, &r.objectID, &r.values, &r.excluded, &r.record, &r.period); err != nil {
			t.Fatal(err)
		}
		out = append(out, r)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}

// expand is what the trainer does with a logged vector: per-feature values
// to model inputs with the version's null policies.
func expand(features []anomaly.Feature, values []*float64) ([]float64, []bool) {
	inputs := anomaly.Inputs(features)
	x := make([]float64, len(inputs))
	missing := make([]bool, len(inputs))
	for i, in := range inputs {
		v := values[in.Feature]
		switch {
		case in.Indicator:
			if v == nil {
				x[i] = 1
			}
		case v == nil:
			x[i], missing[i] = in.Impute, true
		default:
			x[i] = *v
		}
	}
	return x, missing
}

// openClaim opens a training request for the version that is already
// claimed by a test trainer (test-only SQL; the scheduler, claim and lease
// rules are exercised by the promotion and trainer-protocol tests) and
// returns its id and lease token. Every submission needs one.
func (e *anomalyEnv) openClaim(t *testing.T, tenant, versionID string) (string, string) {
	t.Helper()
	id, token := uuid.NewString(), uuid.NewString()
	if _, err := e.pool.Exec(context.Background(), `INSERT INTO core.anomaly_training_requests (tenant_id, id, feature_set_version_id, status,
		window_start, window_end, requested_at, requested_by, parameters, max_attempts, attempts, claimed_at, claimed_by, claim_token,
		claim_expires_at, heartbeat_at)
		VALUES ($1, $2, $3, 'claimed', now() - interval '1 day', now(), now(), 'test', '{"lease_seconds": 3600}', 3, 1, now(), 'test-trainer', $4,
		now() + interval '1 hour', now())`, tenant, id, versionID, token); err != nil {
		t.Fatalf("open a claimed training request for version %s: %v", versionID, err)
	}
	return id, token
}

// finishClaim completes a test request: succeeded with an accepted
// submission, failed otherwise (so the version can take the next request).
func (e *anomalyEnv) finishClaim(t *testing.T, svc AnomalyRegistryService, tenant, requestID, token string, accepted *anomaly.ModelRecord) {
	t.Helper()
	cmd := CompleteTrainingCommand{LeaseToken: token, Outcome: anomaly.TrainingOutcomeFailed, ReasonCode: "test_submission_refused"}
	if accepted != nil && accepted.Accepted() {
		cmd = CompleteTrainingCommand{LeaseToken: token, Outcome: anomaly.TrainingOutcomeSucceeded, SubmissionID: accepted.SubmissionID}
	}
	if _, err := svc.CompleteTrainingRequest(trainerCtx(tenant), tenant, requestID, cmd); err != nil {
		t.Fatalf("finish test training request %s: %v", requestID, err)
	}
}

// submitFenced is the trainer test double for tests that need a stored
// model without driving the scheduler: it opens a claimed request for the
// version, submits raw under its lease, and finishes the request.
func (e *anomalyEnv) submitFenced(t *testing.T, svc AnomalyRegistryService, tenant, versionID string, raw []byte) (SubmitModelResult, error) {
	t.Helper()
	requestID, token := e.openClaim(t, tenant, versionID)
	res, err := svc.SubmitModel(trainerCtx(tenant), tenant, SubmitModelCommand{SubmissionID: uuid.NewString(), FeatureSetVersionID: versionID,
		Checksum: anomaly.Checksum(raw), TrainingRequestID: requestID, LeaseToken: token, Artifact: raw})
	if err != nil {
		e.finishClaim(t, svc, tenant, requestID, token, nil)
		return res, err
	}
	e.finishClaim(t, svc, tenant, requestID, token, &res.Model)
	return res, nil
}

func isAnomalyCode(err error, code string) bool {
	var e *anomaly.Error
	return errors.As(err, &e) && e.Code == code
}

// --- end to end ----------------------------------------------------------------

// TestIntegrationAnomalyEndToEnd: author a feature set -> collect -> trainer
// reads the view and submits an artifact -> alias -> activation with
// approval -> anomaly_score in a rule -> evidence -> decision lineage; then a
// data model revision change answers null and raises a signal, re-binding
// restores scoring, and an invalidating revision makes the fail-safe disable
// the version.
func TestIntegrationAnomalyEndToEnd(t *testing.T) {
	env := newAnomalyEnv(t)
	ctx := context.Background()
	tenant := env.tenant
	defer env.runtime.Close()

	version, created, err := env.svc.CreateFeatureSetVersion(analyst(tenant), tenant, CreateFeatureSetVersionCommand{
		Name: "payments", ObjectType: "transactions", Features: paymentsFeatures()})
	if err != nil || !created || version.Version != 1 || version.Status != anomaly.FeatureSetStatusCollecting || !version.BoundTo("rev-1") {
		t.Fatalf("create version = %+v created=%v err=%v", version, created, err)
	}
	if replay, created, err := env.svc.CreateFeatureSetVersion(analyst(tenant), tenant, CreateFeatureSetVersionCommand{
		Name: "payments", ObjectType: "transactions", Features: paymentsFeatures()}); err != nil || created || replay.ID != version.ID {
		t.Fatalf("identical definition is not idempotent: %+v %v %v", replay, created, err)
	}
	if _, err := env.svc.CreateAlias(analyst(tenant), tenant, CreateAliasCommand{Name: "payments_anomaly", ObjectType: "transactions"}); err != nil {
		t.Fatal(err)
	}
	env.seedScenario(t, tenant, "payments_anomaly")
	svc := env.decisions()

	// Collecting, no model: the vector is logged, the score is null.
	first := env.decide(t, svc, tenant, txn("tx-0000", 42, 14, "web"))
	if first.details["null_reason"] != anomaly.NullReasonNoActiveModel || first.outcome == "hit" {
		t.Fatalf("score without a model: outcome %s details %v", first.outcome, first.details)
	}
	if len(first.lineage.FeatureSets) != 1 || first.lineage.FeatureSets[0].LogDecisionID != first.decision.ID ||
		first.lineage.FeatureSets[0].ContentHash != version.ContentHash || len(first.lineage.Models) != 1 ||
		first.lineage.Models[0].NullReason != anomaly.NullReasonNoActiveModel {
		t.Fatalf("lineage = %+v", first.lineage)
	}

	// Collect a training window. A few rows miss the amount (null policy).
	for i := 1; i < 120; i++ {
		amount := any(20 + float64(i%17)*3)
		f := txn(fmt.Sprintf("tx-%04d", i), 0, 9+i%10, []string{"web", "app"}[i%2])
		f["amount"] = amount
		if i%40 == 0 {
			delete(f, "amount")
		}
		env.decide(t, svc, tenant, f)
	}
	// One record is excluded from training (manual exclusion).
	if _, _, err := storepostgres.NewTrainingExclusionRepository(env.pool).Create(ctx, manualExclusion(tenant, "tx-0005", time.Now().UTC())); err != nil {
		t.Fatal(err)
	}
	logged := env.readTrainerView(t, tenant, version.ID)
	if len(logged) != 120 {
		t.Fatalf("trainer view has %d rows, want 120", len(logged))
	}
	var train [][]float64
	excluded := 0
	for _, r := range logged {
		if len(r.values) != 3 {
			t.Fatalf("logged vector has %d values", len(r.values))
		}
		if r.excluded {
			excluded++
			if r.objectID != "tx-0005" || !r.record {
				t.Fatalf("unexpected exclusion %+v", r)
			}
			continue
		}
		x, _ := expand(version.Features, r.values)
		train = append(train, x)
	}
	if excluded != 1 {
		t.Fatalf("excluded rows = %d", excluded)
	}

	raw, artifact := anomalytest.Build(version.ID, version.ContentHash, anomaly.Inputs(version.Features), train,
		anomalytest.Options{Trees: 60, SampleSize: 64, Seed: 7, MaxMissingInputs: 1, AllowMissing: map[int]bool{0: true}, Explanation: true})
	submission := uuid.NewString()
	// An unsolicited submission (no training request) is refused: every
	// model answers a claimed request.
	if _, err := env.svc.SubmitModel(trainerCtx(tenant), tenant, SubmitModelCommand{SubmissionID: submission, FeatureSetVersionID: version.ID,
		Checksum: anomaly.Checksum(raw), Artifact: raw}); !isAnomalyCode(err, "invalid_request") {
		t.Fatalf("unsolicited submission = %v", err)
	}
	requestID, token := env.openClaim(t, tenant, version.ID)
	submit := func(id string, body []byte, checksum string) (SubmitModelResult, error) {
		return env.svc.SubmitModel(trainerCtx(tenant), tenant, SubmitModelCommand{SubmissionID: id, FeatureSetVersionID: version.ID, Checksum: checksum,
			TrainingRequestID: requestID, LeaseToken: token, Artifact: body})
	}
	if _, err := submit(submission, raw, "sha256:"+strings.Repeat("0", 64)); !isAnomalyCode(err, "checksum_mismatch") {
		t.Fatalf("bad checksum accepted: %v", err)
	}
	if _, err := env.svc.SubmitModel(analyst(tenant), tenant, SubmitModelCommand{SubmissionID: submission, FeatureSetVersionID: version.ID, Checksum: anomaly.Checksum(raw), Artifact: raw}); !isForbidden(err) {
		t.Fatalf("human submission = %v", err)
	}
	model, err := submit(submission, raw, anomaly.Checksum(raw))
	if err != nil || !model.Created || model.Model.Status != anomaly.ModelStatusTrained || model.Model.NumTrees != 60 {
		t.Fatalf("submit = %+v %v", model, err)
	}
	if replay, err := submit(submission, raw, anomaly.Checksum(raw)); err != nil || replay.Created || replay.Model.ID != model.Model.ID {
		t.Fatalf("idempotent replay = %+v %v", replay, err)
	}
	other, _ := anomalytest.Build(version.ID, version.ContentHash, anomaly.Inputs(version.Features), train, anomalytest.Options{Trees: 10, SampleSize: 32, Seed: 8})
	if _, err := submit(submission, other, anomaly.Checksum(other)); !isAnomalyCode(err, anomaly.CodeSubmissionConflict) {
		t.Fatalf("submission id reuse for different bytes = %v", err)
	}
	env.finishClaim(t, env.svc, tenant, requestID, token, &model.Model)

	activate := func(modelID string, expected *int64) (AliasChangeResult, error) {
		return env.svc.ActivateAlias(approver(tenant), tenant, "payments_anomaly", AliasChangeCommand{ModelID: modelID, ExpectedRevision: expected, Note: "reviewed parity and training window"})
	}
	if _, err := activate(model.Model.ID, nil); !isAnomalyCode(err, "conflict") {
		t.Fatalf("activation of a collecting version's model = %v", err)
	}
	if _, err := env.svc.ActivateAlias(analyst(tenant), tenant, "payments_anomaly", AliasChangeCommand{ModelID: model.Model.ID, Note: "x"}); !isForbidden(err) {
		t.Fatalf("activation without approve capability = %v", err)
	}
	if _, err := env.svc.SetFeatureSetVersionStatus(analyst(tenant), tenant, version.ID, SetFeatureSetVersionStatusCommand{Status: anomaly.FeatureSetStatusServing}); err != nil {
		t.Fatal(err)
	}
	one := int64(1)
	change, err := activate(model.Model.ID, &one)
	if err != nil || change.Alias.Revision != 2 || change.Alias.ActiveModelID != model.Model.ID || change.Approval == nil ||
		change.Approval.DecidedBy != "reviewer-1" || change.Approval.Status != anomaly.ApprovalStatusApproved || change.Event.ApprovalID != change.Approval.ID {
		t.Fatalf("activate = %+v %v", change, err)
	}

	// Active model: anomaly_score answers, with evidence and lineage.
	normal := env.decide(t, svc, tenant, txn("tx-n001", 41, 13, "web"))
	extreme := env.decide(t, svc, tenant, txn("tx-x001", 98000, 3, "other-channel"))
	for _, d := range []decided{normal, extreme} {
		if d.details["null_reason"] != nil || d.details["model_id"] != model.Model.ID || d.details["model_checksum"] != model.Model.Checksum ||
			d.details["feature_set_version_id"] != version.ID || d.outcome != "hit" {
			t.Fatalf("scored evidence: outcome %s details %v", d.outcome, d.details)
		}
		top, ok := d.details["top_features"].([]any)
		if !ok || len(top) == 0 || len(top) > 5 {
			t.Fatalf("top_features = %#v", d.details["top_features"])
		}
		if len(d.lineage.Models) != 1 || d.lineage.Models[0].ModelID != model.Model.ID || d.lineage.Models[0].Score == nil ||
			d.lineage.Models[0].AliasRevision != 2 || d.lineage.FeatureSets[0].Status != anomaly.FeatureSetStatusServing {
			t.Fatalf("lineage = %+v", d.lineage)
		}
	}
	// Explanations: in the evidence and, identically, in the stored lineage.
	explanationOf := func(d decided) (anomaly.Explanation, bool) {
		var ex anomaly.Explanation
		raw, err := json.Marshal(d.details["explanation"])
		return ex, err == nil && d.details["explanation"] != nil && json.Unmarshal(raw, &ex) == nil
	}
	for _, d := range []decided{normal, extreme} {
		ex, ok := explanationOf(d)
		stored := d.lineage.Models[0].Explanation
		if !ok || stored == nil || stored.Status != ex.Status || len(stored.Features) != len(ex.Features) {
			t.Fatalf("explanation evidence %#v, lineage %+v", d.details["explanation"], stored)
		}
		for i := range ex.Features {
			if stored.Features[i].Feature != ex.Features[i].Feature || stored.Features[i].Statement != ex.Features[i].Statement {
				t.Fatalf("lineage explanation differs from the evidence: %+v vs %+v", stored.Features[i], ex.Features[i])
			}
		}
		if raw, _ := json.Marshal(ex); len(raw) > anomaly.MaxExplanationBytes {
			t.Fatalf("explanation is %d bytes", len(raw))
		}
	}
	extremeExplanation, _ := explanationOf(extreme)
	if extremeExplanation.Status != anomaly.ExplanationAvailable || extremeExplanation.Features[0].Feature != "amount" ||
		!strings.HasPrefix(extremeExplanation.Features[0].Statement, "amount was 98,000, above every training value") {
		t.Fatalf("extreme decision explanation = %+v", extremeExplanation)
	}
	if !(extreme.details["score"].(float64) > normal.details["score"].(float64)) {
		t.Fatalf("extreme score %v not above normal %v", extreme.details["score"], normal.details["score"])
	}
	// The engine's score equals an independent reference on the logged vector.
	for _, d := range []decided{normal, extreme} {
		var values []*float64
		if err := env.pool.QueryRow(ctx, `SELECT feature_values FROM core.anomaly_feature_log WHERE tenant_id=$1 AND feature_set_version_id=$2 AND decision_id=$3`,
			tenant, version.ID, d.decision.ID).Scan(&values); err != nil {
			t.Fatal(err)
		}
		x, missing := expand(version.Features, values)
		ref := anomalytest.ReferenceCalibrate(artifact.Calibration.Points, anomalytest.ReferenceRaw(artifact, x, missing))
		if math.Abs(ref-d.details["score"].(float64)) > 1e-9 {
			t.Fatalf("engine score %v, reference %v", d.details["score"], ref)
		}
	}

	// Data model revision change: null with a reason, no logging, a signal.
	env.models.set(paymentsModel("rev-2", true))
	svc2 := env.decisions()
	changed := env.decide(t, svc2, tenant, txn("tx-r001", 41, 13, "web"))
	if changed.details["null_reason"] != anomaly.NullReasonRevisionChanged || changed.lineage.FeatureSets[0].NotLoggedReason != anomaly.NullReasonRevisionChanged {
		t.Fatalf("revision change: details %v lineage %+v", changed.details, changed.lineage)
	}
	var n int
	if err := env.pool.QueryRow(ctx, `SELECT count(*) FROM core.anomaly_feature_log WHERE tenant_id=$1 AND decision_id=$2`, tenant, changed.decision.ID).Scan(&n); err != nil || n != 0 {
		t.Fatalf("vector logged under an unbound revision: %d %v", n, err)
	}
	env.runtime.FlushSignals()
	signals, _, err := env.svc.ListSignals(analyst(tenant), tenant, true, ports.AnomalyPage{})
	if err != nil || !hasSignal(signals, anomaly.SignalFeatureSetRevisionChanged, version.ID, "rev-2") {
		t.Fatalf("signals = %+v %v", signals, err)
	}
	// Still valid under rev-2: the fail-safe leaves it to an operator.
	if v, _ := env.svc.GetFeatureSetVersion(analyst(tenant), tenant, version.ID); v.Status != anomaly.FeatureSetStatusServing {
		t.Fatalf("valid version changed status to %s", v.Status)
	}
	if v, err := env.svc.BindFeatureSetVersion(analyst(tenant), tenant, version.ID); err != nil || !v.BoundTo("rev-2") {
		t.Fatalf("bind = %+v %v", v, err)
	}
	rebound := env.decide(t, svc2, tenant, txn("tx-r002", 41, 13, "web"))
	if rebound.details["null_reason"] != nil || rebound.lineage.FeatureSets[0].LogDecisionID != rebound.decision.ID {
		t.Fatalf("after re-binding: %v %+v", rebound.details, rebound.lineage)
	}

	// A revision that removes a feature's field: the fail-safe disables it.
	env.models.set(paymentsModel("rev-3", false))
	svc3 := env.decisions()
	gone := env.decide(t, svc3, tenant, txn("tx-r003", 41, 13, ""))
	if gone.details["null_reason"] != anomaly.NullReasonRevisionChanged {
		t.Fatalf("rev-3: %v", gone.details)
	}
	env.runtime.FlushSignals()
	v, err := env.svc.GetFeatureSetVersion(analyst(tenant), tenant, version.ID)
	if err != nil || v.Status != anomaly.FeatureSetStatusDisabled || v.StatusChangedBy != anomaly.FailsafeActor || !strings.Contains(v.StatusReason, "channel") {
		t.Fatalf("fail-safe: %+v %v", v, err)
	}
	signals, _, _ = env.svc.ListSignals(analyst(tenant), tenant, true, ports.AnomalyPage{})
	if !hasSignal(signals, anomaly.SignalFeatureSetDisabled, version.ID, "rev-3") {
		t.Fatalf("no fail-safe signal: %+v", signals)
	}
	after := env.decide(t, svc3, tenant, txn("tx-r004", 41, 13, ""))
	if after.details["null_reason"] != anomaly.NullReasonFeatureSetDisabled || len(after.lineage.FeatureSets) != 0 {
		t.Fatalf("disabled version: %v %+v", after.details, after.lineage)
	}
	// Re-enabling needs a binding to the live revision, which validation refuses.
	if _, err := env.svc.SetFeatureSetVersionStatus(analyst(tenant), tenant, version.ID, SetFeatureSetVersionStatusCommand{Status: anomaly.FeatureSetStatusCollecting}); !isAnomalyCode(err, "conflict") {
		t.Fatalf("re-enable without binding = %v", err)
	}
	if _, err := env.svc.BindFeatureSetVersion(analyst(tenant), tenant, version.ID); !isAnomalyCode(err, "invalid_request") {
		t.Fatalf("bind of an invalid version = %v", err)
	}
}

func hasSignal(signals []anomaly.Signal, kind, subject, revision string) bool {
	for _, s := range signals {
		if s.Kind == kind && s.SubjectID == subject && s.ModelRevision == revision {
			return true
		}
	}
	return false
}

// --- registry behaviour --------------------------------------------------------

func setupServingModel(t *testing.T, env *anomalyEnv, tenant, alias string, seed int64) (anomaly.FeatureSetVersion, []string) {
	t.Helper()
	version, _, err := env.svc.CreateFeatureSetVersion(analyst(tenant), tenant, CreateFeatureSetVersionCommand{
		Name: "payments", ObjectType: "transactions", Features: paymentsFeatures(), Status: anomaly.FeatureSetStatusServing})
	if err != nil {
		t.Fatal(err)
	}
	if alias != "" {
		if _, err := env.svc.CreateAlias(analyst(tenant), tenant, CreateAliasCommand{Name: alias, ObjectType: "transactions"}); err != nil {
			t.Fatal(err)
		}
	}
	rows := anomalytest.GaussianRows(200, 4, seed)
	var ids []string
	for i := 0; i < 3; i++ {
		raw, _ := anomalytest.Build(version.ID, version.ContentHash, anomaly.Inputs(version.Features), rows, anomalytest.Options{Trees: 20, SampleSize: 64, Seed: seed + int64(i)})
		res, err := env.submitFenced(t, env.svc, tenant, version.ID, raw)
		if err != nil {
			t.Fatal(err)
		}
		ids = append(ids, res.Model.ID)
	}
	return version, ids
}

func TestIntegrationAnomalyAliasHistoryRollbackAndConcurrency(t *testing.T) {
	env := newAnomalyEnv(t)
	tenant := env.tenant
	defer env.runtime.Close()
	_, models := setupServingModel(t, env, tenant, "payments_anomaly", 11)
	note := "approved after review"
	act := func(id string, expected *int64) (AliasChangeResult, error) {
		return env.svc.ActivateAlias(approver(tenant), tenant, "payments_anomaly", AliasChangeCommand{ModelID: id, ExpectedRevision: expected, Note: note})
	}
	if _, err := env.svc.ActivateAlias(approver(tenant), tenant, "payments_anomaly", AliasChangeCommand{ModelID: models[0]}); !isAnomalyCode(err, "invalid_request") {
		t.Fatalf("activation without a note = %v", err)
	}
	if _, err := act(models[0], nil); err != nil {
		t.Fatal(err)
	}

	// Concurrent reviewers acting on revision 2: exactly one wins.
	two := int64(2)
	var wg sync.WaitGroup
	errs := make([]error, 2)
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			_, errs[i] = act(models[1+i], &two)
		}(i)
	}
	wg.Wait()
	wins := 0
	for _, err := range errs {
		switch {
		case err == nil:
			wins++
		case !isAnomalyCode(err, "conflict"):
			t.Fatalf("concurrent activation error: %v", err)
		}
	}
	if wins != 1 {
		t.Fatalf("concurrent activations won %d times: %v", wins, errs)
	}
	alias, err := env.svc.GetAlias(approver(tenant), tenant, "payments_anomaly")
	if err != nil || alias.Revision != 3 {
		t.Fatalf("alias = %+v %v", alias, err)
	}
	var active int
	if err := env.pool.QueryRow(context.Background(), `SELECT count(*) FROM core.anomaly_models WHERE tenant_id=$1 AND status='active'`, tenant).Scan(&active); err != nil || active != 1 {
		t.Fatalf("active models = %d %v", active, err)
	}
	winner := alias.ActiveModelID

	rb, err := env.svc.RollbackAlias(approver(tenant), tenant, "payments_anomaly", AliasChangeCommand{Note: "roll back"})
	if err != nil || rb.Alias.ActiveModelID != models[0] || rb.Event.Action != anomaly.AliasActionRollback || rb.Event.FromModelID != winner || rb.Approval == nil {
		t.Fatalf("rollback = %+v %v", rb, err)
	}
	m, _ := env.svc.GetModel(approver(tenant), tenant, winner)
	if m.Status != anomaly.ModelStatusRetired {
		t.Fatalf("replaced model status %s", m.Status)
	}
	if _, err := env.svc.SetModelStatus(approver(tenant), tenant, models[0], ModelStatusCommand{Status: anomaly.ModelStatusRejected, Note: "x"}); !isAnomalyCode(err, "conflict") {
		t.Fatalf("rejecting the active model = %v", err)
	}
	de, err := env.svc.DeactivateAlias(approver(tenant), tenant, "payments_anomaly", AliasChangeCommand{Note: "pause"})
	if err != nil || de.Alias.ActiveModelID != "" || de.Approval != nil {
		t.Fatalf("deactivate = %+v %v", de, err)
	}
	events, _, err := env.svc.ListAliasEvents(approver(tenant), tenant, "payments_anomaly", ports.AnomalyPage{Limit: 2})
	if err != nil || len(events) != 2 || events[0].Revision != 5 || events[0].Action != anomaly.AliasActionDeactivate || events[1].Revision != 4 {
		t.Fatalf("history page = %+v %v", events, err)
	}
	// History rows are append-only.
	if _, err := env.pool.Exec(context.Background(), `UPDATE core.anomaly_alias_events SET reason='x' WHERE tenant_id=$1`, tenant); err == nil {
		t.Fatal("alias history was updated")
	}
	if _, err := env.pool.Exec(context.Background(), `UPDATE core.anomaly_models SET checksum=checksum||'' , artifact='\x00' WHERE tenant_id=$1`, tenant); err == nil {
		t.Fatal("model artifact was updated")
	}
}

func TestIntegrationAnomalyTenantIsolation(t *testing.T) {
	env := newAnomalyEnv(t)
	defer env.runtime.Close()
	a := env.tenant
	b := uuid.NewString()
	env.seedTenant(t, b)
	versionA, modelsA := setupServingModel(t, env, a, "shared_name", 21)
	if _, err := env.svc.ActivateAlias(approver(a), a, "shared_name", AliasChangeCommand{ModelID: modelsA[0], Note: "ok"}); err != nil {
		t.Fatal(err)
	}
	if _, err := env.svc.CreateAlias(analyst(b), b, CreateAliasCommand{Name: "shared_name", ObjectType: "transactions"}); err != nil {
		t.Fatal("alias names are per tenant", err)
	}
	if _, err := env.svc.GetFeatureSetVersion(analyst(b), b, versionA.ID); !isAnomalyCode(err, "not_found") {
		t.Fatalf("cross-tenant version read = %v", err)
	}
	if _, err := env.svc.GetModel(approver(b), b, modelsA[0]); !isAnomalyCode(err, "not_found") {
		t.Fatalf("cross-tenant model read = %v", err)
	}
	if _, err := env.svc.ActivateAlias(approver(b), b, "shared_name", AliasChangeCommand{ModelID: modelsA[1], Note: "steal"}); !isAnomalyCode(err, "not_found") {
		t.Fatalf("cross-tenant activation = %v", err)
	}
	if _, err := env.svc.GetFeatureSetVersion(analyst(a), b, versionA.ID); !isForbidden(err) {
		t.Fatalf("token for tenant a used on tenant b = %v", err)
	}
	raw, _ := anomalytest.Build(versionA.ID, versionA.ContentHash, anomaly.Inputs(versionA.Features), anomalytest.GaussianRows(50, 4, 1), anomalytest.Options{Trees: 5, SampleSize: 16})
	// Tenant b cannot submit against tenant a's version: it holds no request
	// for it, and tenant a's request and token are not b's.
	requestA, tokenA := env.openClaim(t, a, versionA.ID)
	if _, err := env.svc.SubmitModel(trainerCtx(b), b, SubmitModelCommand{SubmissionID: uuid.NewString(), FeatureSetVersionID: versionA.ID, Checksum: anomaly.Checksum(raw),
		TrainingRequestID: requestA, LeaseToken: tokenA, Artifact: raw}); !isAnomalyCode(err, "invalid_request") {
		t.Fatalf("submission against another tenant's version and request = %v", err)
	}
	var storedB int
	if err := env.pool.QueryRow(context.Background(), `SELECT count(*) FROM core.anomaly_models WHERE tenant_id=$1`, b).Scan(&storedB); err != nil || storedB != 0 {
		t.Fatalf("tenant b stored %d models %v", storedB, err)
	}
	// Decisions of tenant b never see tenant a's model.
	env.seedScenario(t, b, "shared_name")
	d := env.decide(t, env.decisions(), b, txn("tx-b001", 10, 10, "web"))
	if d.details["null_reason"] != anomaly.NullReasonNoActiveModel {
		t.Fatalf("tenant b decision: %v", d.details)
	}
	// The trainer view is tenant-scoped by its key.
	var n int
	if err := env.pool.QueryRow(context.Background(), `SELECT count(*) FROM core.anomaly_feature_log_v1 WHERE tenant_id=$1 AND feature_set_version_id=$2`, b, versionA.ID).Scan(&n); err != nil || n != 0 {
		t.Fatalf("tenant b sees tenant a vectors: %d %v", n, err)
	}
}

func TestIntegrationAnomalyParityRefusalAndLimits(t *testing.T) {
	env := newAnomalyEnv(t)
	defer env.runtime.Close()
	tenant := env.tenant
	version, _ := setupServingModel(t, env, tenant, "payments_anomaly", 31)
	_, a := anomalytest.Build(version.ID, version.ContentHash, anomaly.Inputs(version.Features), anomalytest.GaussianRows(100, 4, 2), anomalytest.Options{Trees: 10, SampleSize: 32, Seed: 3})
	a.Parity.Vectors[0].Score += 5 // beyond the 0.01 tolerance
	raw, err := json.Marshal(a)
	if err != nil {
		t.Fatal(err)
	}
	res, err := env.submitFenced(t, env.svc, tenant, version.ID, raw)
	if err != nil || res.Model.Status != anomaly.ModelStatusRejected || !strings.Contains(string(res.Model.ParityResult), `"passed":false`) {
		t.Fatalf("parity failure = %+v %v", res.Model, err)
	}
	if _, err := env.svc.ActivateAlias(approver(tenant), tenant, "payments_anomaly", AliasChangeCommand{ModelID: res.Model.ID, Note: "x"}); !isAnomalyCode(err, "conflict") {
		t.Fatalf("activation of a rejected model = %v", err)
	}
	env.runtime.FlushSignals()
	signals, _, _ := env.svc.ListSignals(analyst(tenant), tenant, true, ports.AnomalyPage{})
	if !hasSignal(signals, anomaly.SignalArtifactParityFailed, res.Model.ID, "") {
		t.Fatalf("no parity signal: %+v", signals)
	}
	// Oversized and malformed artifacts are refused before storage.
	small := env.svc
	small.Limits = anomaly.DefaultLimits()
	small.Limits.MaxBytes = 64
	if _, err := env.submitFenced(t, small, tenant, version.ID, raw); !isAnomalyCode(err, "invalid_request") {
		t.Fatalf("oversized artifact = %v", err)
	}
	bad := []byte(`{"format":"tree_ensemble"}`)
	if _, err := env.submitFenced(t, env.svc, tenant, version.ID, bad); !isAnomalyCode(err, "invalid_request") {
		t.Fatalf("malformed artifact = %v", err)
	}
	// An artifact bound to another feature definition is refused.
	wrong, _ := anomalytest.Build(version.ID, "sha256:"+strings.Repeat("a", 64), anomaly.Inputs(version.Features), anomalytest.GaussianRows(50, 4, 2), anomalytest.Options{Trees: 5, SampleSize: 16})
	if _, err := env.submitFenced(t, env.svc, tenant, version.ID, wrong); !isAnomalyCode(err, "invalid_request") {
		t.Fatalf("hash mismatch = %v", err)
	}
	var stored int
	if err := env.pool.QueryRow(context.Background(), `SELECT count(*) FROM core.anomaly_models WHERE tenant_id=$1`, tenant).Scan(&stored); err != nil || stored != 4 {
		t.Fatalf("stored models = %d %v (3 trained + 1 rejected)", stored, err)
	}
}

// A decision transaction that rolls back leaves neither the decision nor its
// vector.
type failingAfterTx struct{ inner ports.TransactionManager }

var errInjected = errors.New("injected failure after the decision writes")

func (f failingAfterTx) Run(ctx context.Context, fn func(ports.MutationStore) error) error {
	return f.inner.Run(ctx, func(store ports.MutationStore) error {
		if err := fn(store); err != nil {
			return err
		}
		return errInjected
	})
}

func TestIntegrationAnomalyFeatureLogRollsBackWithDecision(t *testing.T) {
	env := newAnomalyEnv(t)
	defer env.runtime.Close()
	tenant := env.tenant
	if _, _, err := env.svc.CreateFeatureSetVersion(analyst(tenant), tenant, CreateFeatureSetVersionCommand{Name: "payments", ObjectType: "transactions", Features: paymentsFeatures()}); err != nil {
		t.Fatal(err)
	}
	if _, err := env.svc.CreateAlias(analyst(tenant), tenant, CreateAliasCommand{Name: "payments_anomaly", ObjectType: "transactions"}); err != nil {
		t.Fatal(err)
	}
	env.seedScenario(t, tenant, "payments_anomaly")
	svc := env.decisions()
	svc.txManager = failingAfterTx{inner: env.tx}
	_, err := svc.EvaluateAllLiveScenarios(context.Background(), tenant, DecisionEvaluationRequest{ObjectID: "tx-rb01", ObjectType: "transactions", Fields: txn("tx-rb01", 5, 5, "web")})
	if !errors.Is(err, errInjected) {
		t.Fatalf("err = %v", err)
	}
	var decisions, vectors int
	if err := env.pool.QueryRow(context.Background(), `SELECT (SELECT count(*) FROM core.decisions WHERE tenant_id=$1), (SELECT count(*) FROM core.anomaly_feature_log WHERE tenant_id=$1)`, tenant).Scan(&decisions, &vectors); err != nil {
		t.Fatal(err)
	}
	if decisions != 0 || vectors != 0 {
		t.Fatalf("rolled back decision left %d decisions and %d vectors", decisions, vectors)
	}
}

// Two live scenarios on one object type: one vector per request and version,
// carried by the first decision, referenced by the second.
func TestIntegrationAnomalyMultiScenarioLogsOnce(t *testing.T) {
	env := newAnomalyEnv(t)
	defer env.runtime.Close()
	tenant := env.tenant
	if _, _, err := env.svc.CreateFeatureSetVersion(analyst(tenant), tenant, CreateFeatureSetVersionCommand{Name: "payments", ObjectType: "transactions", Features: paymentsFeatures()}); err != nil {
		t.Fatal(err)
	}
	if _, err := env.svc.CreateAlias(analyst(tenant), tenant, CreateAliasCommand{Name: "payments_anomaly", ObjectType: "transactions"}); err != nil {
		t.Fatal(err)
	}
	env.seedScenario(t, tenant, "payments_anomaly")
	env.seedScenario(t, tenant, "payments_anomaly")
	result, err := env.decisions().EvaluateAllLiveScenarios(context.Background(), tenant, DecisionEvaluationRequest{ObjectID: "tx-m001", ObjectType: "transactions", Fields: txn("tx-m001", 5, 5, "web")})
	if err != nil || len(result.Results) != 2 {
		t.Fatalf("result = %+v %v", result, err)
	}
	var carriers []string
	for _, r := range result.Results {
		var l anomaly.Lineage
		if err := json.Unmarshal(r.Decision.AnomalyLineage, &l); err != nil {
			t.Fatal(err)
		}
		carriers = append(carriers, l.FeatureSets[0].LogDecisionID)
	}
	if carriers[0] == "" || carriers[0] != carriers[1] {
		t.Fatalf("carriers = %v", carriers)
	}
	var n int
	if err := env.pool.QueryRow(context.Background(), `SELECT count(*) FROM core.anomaly_feature_log WHERE tenant_id=$1`, tenant).Scan(&n); err != nil || n != 1 {
		t.Fatalf("vectors = %d %v", n, err)
	}
}

func TestIntegrationAnomalyAuthoringValidation(t *testing.T) {
	env := newAnomalyEnv(t)
	defer env.runtime.Close()
	tenant := env.tenant
	create := func(features []anomaly.Feature) error {
		_, _, err := env.svc.CreateFeatureSetVersion(analyst(tenant), tenant, CreateFeatureSetVersionCommand{Name: "f", ObjectType: "transactions", Features: features})
		return err
	}
	cases := map[string]anomaly.Feature{
		"unknown field":      {Name: "x", Kind: anomaly.FeatureKindNumeric, Expression: anomPayload("nope")},
		"kind mismatch":      {Name: "x", Kind: anomaly.FeatureKindNumeric, Expression: anomPayload("channel")},
		"denied lookup":      {Name: "x", Kind: anomaly.FeatureKindNumeric, Expression: domainast.Node{Function: "past_decision_count"}},
		"recursive model":    {Name: "x", Kind: anomaly.FeatureKindNumeric, Expression: domainast.Node{Function: "anomaly_score", NamedChildren: map[string]domainast.Node{"alias": {Constant: "a"}}}},
		"undefined profile":  {Name: "x", Kind: anomaly.FeatureKindNumeric, Expression: domainast.Node{Function: "z_score", NamedChildren: map[string]domainast.Node{"value": anomPayload("amount"), "profile": {Constant: "p"}}}},
		"categorical no set": {Name: "x", Kind: anomaly.FeatureKindCategorical, Expression: anomPayload("channel")},
	}
	for name, f := range cases {
		if err := create([]anomaly.Feature{f}); !isAnomalyCode(err, "invalid_request") {
			t.Errorf("%s: %v", name, err)
		}
	}
	// Several invalid features: the message keeps the joined format, and
	// details itemise the same findings in order with stable codes.
	err := create([]anomaly.Feature{
		{Name: "unknown_field", Kind: anomaly.FeatureKindNumeric, Expression: anomPayload("nope")},
		{Name: "amount", Kind: anomaly.FeatureKindNumeric, Expression: anomPayload("amount")},
		{Name: "wrong_kind", Kind: anomaly.FeatureKindNumeric, Expression: anomPayload("channel")},
	})
	var invalid *anomaly.Error
	if !errors.As(err, &invalid) || invalid.Code != "invalid_request" {
		t.Fatalf("multi-feature validation = %v", err)
	}
	if len(invalid.Details) < 2 || !strings.HasPrefix(invalid.Message, "feature set is invalid: ") ||
		invalid.Message != "feature set is invalid: "+anomaly.JoinDetails(invalid.Details) {
		t.Fatalf("message %q does not match details %+v", invalid.Message, invalid.Details)
	}
	byFeature := map[string]string{}
	for _, d := range invalid.Details {
		if d.Feature == "" || d.Message == "" || strings.HasPrefix(d.Message, "feature ") {
			t.Fatalf("detail %+v", d)
		}
		if _, seen := byFeature[d.Feature]; !seen {
			byFeature[d.Feature] = d.Code
		}
	}
	if byFeature["unknown_field"] != anomaly.DetailCodeInvalidExpression || byFeature["wrong_kind"] != anomaly.DetailCodeKindMismatch || byFeature["amount"] != "" {
		t.Fatalf("detail codes by feature = %v", byFeature)
	}
	if !strings.Contains(invalid.Message, `feature "unknown_field": `) || !strings.Contains(invalid.Message, `feature "wrong_kind": kind numeric needs a number expression, got string`) {
		t.Fatalf("message = %q", invalid.Message)
	}
	if err := create(paymentsFeatures()); !isForbidden(func() error {
		_, _, err := env.svc.CreateFeatureSetVersion(humanCtx(tenant, "viewer", CapabilityAnomalyModelsRead), tenant, CreateFeatureSetVersionCommand{Name: "g", ObjectType: "transactions", Features: paymentsFeatures()})
		return err
	}()) || err != nil {
		t.Fatalf("authoring authority: %v", err)
	}
	// Bounded active versions per object type.
	for i := 0; i < anomaly.MaxActiveFeatureSetVersions-1; i++ {
		features := paymentsFeatures()
		features[1].NullPolicy.Impute = float64(i)
		if _, _, err := env.svc.CreateFeatureSetVersion(analyst(tenant), tenant, CreateFeatureSetVersionCommand{Name: fmt.Sprintf("s%d", i), ObjectType: "transactions", Features: features}); err != nil {
			t.Fatal(err)
		}
	}
	if _, _, err := env.svc.CreateFeatureSetVersion(analyst(tenant), tenant, CreateFeatureSetVersionCommand{Name: "overflow", ObjectType: "transactions", Features: paymentsFeatures()}); !isAnomalyCode(err, "conflict") {
		t.Fatalf("fifth active version = %v", err)
	}
	// Versions are immutable in the database too.
	if _, err := env.pool.Exec(context.Background(), `UPDATE core.anomaly_feature_set_versions SET content_hash = 'sha256:'||repeat('0',64) WHERE tenant_id=$1`, tenant); err == nil {
		t.Fatal("version content changed")
	}

	// Rule validation and publication: the alias must exist for the trigger type.
	checker := statisticalReferenceChecker{aliases: env.registry}
	rule, _ := json.Marshal(domainast.Node{Function: "anomaly_score", NamedChildren: map[string]domainast.Node{"alias": {Constant: "missing_alias"}}})
	errs, err := checker.check(context.Background(), tenant, paymentsModel("rev-1", true), "transactions", rule)
	if err != nil || len(errs) != 1 || !strings.Contains(errs[0], "does not exist") {
		t.Fatalf("missing alias: %v %v", errs, err)
	}
	if _, err := env.svc.CreateAlias(analyst(tenant), tenant, CreateAliasCommand{Name: "other_type", ObjectType: "transactions"}); err != nil {
		t.Fatal(err)
	}
	model := paymentsModel("rev-1", true)
	model.Tables["accounts"] = ports.TenantModelTable{Name: "accounts", Fields: map[string]ports.TenantModelField{"object_id": {Name: "object_id", Type: "string"}}}
	rule, _ = json.Marshal(domainast.Node{Function: "anomaly_score", NamedChildren: map[string]domainast.Node{"alias": {Constant: "other_type"}}})
	if errs, err := checker.check(context.Background(), tenant, model, "accounts", rule); err != nil || len(errs) != 1 || !strings.Contains(errs[0], "scores") {
		t.Fatalf("object type mismatch: %v %v", errs, err)
	}
	if errs, err := checker.check(context.Background(), tenant, model, "transactions", rule); err != nil || len(errs) != 0 {
		t.Fatalf("valid alias: %v %v", errs, err)
	}
}

func TestIntegrationAnomalyTrainerViewPeriodExclusion(t *testing.T) {
	env := newAnomalyEnv(t)
	defer env.runtime.Close()
	tenant := env.tenant
	version, _, err := env.svc.CreateFeatureSetVersion(analyst(tenant), tenant, CreateFeatureSetVersionCommand{Name: "payments", ObjectType: "transactions", Features: paymentsFeatures()})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := env.svc.CreateAlias(analyst(tenant), tenant, CreateAliasCommand{Name: "payments_anomaly", ObjectType: "transactions"}); err != nil {
		t.Fatal(err)
	}
	env.seedScenario(t, tenant, "payments_anomaly")
	svc := env.decisions()
	env.decide(t, svc, tenant, txn("tx-p001", 1, 1, "web")) // account acct-1
	env.decide(t, svc, tenant, txn("tx-p002", 1, 1, "web")) // account acct-2
	now := time.Now().UTC()
	start, end := now.Add(-time.Hour), now.Add(time.Hour)
	period := training.Exclusion{ID: uuid.NewString(), TenantID: tenant, Scope: training.ScopeEntityPeriod, ObjectType: "transactions",
		EntityField: "account_id", EntityValue: "acct-1", TimeField: "created_at", PeriodStart: &start, PeriodEnd: &end,
		Source: training.SourceAccountPeriod, SourceRef: uuid.NewString(), ReasonCode: "account_takeover", Note: "takeover window", ActorID: "analyst-1", RequestHash: "h", ExcludedAt: now}
	if _, _, err := storepostgres.NewTrainingExclusionRepository(env.pool).Create(context.Background(), period); err != nil {
		t.Fatal(err)
	}
	rows := env.readTrainerView(t, tenant, version.ID)
	if len(rows) != 2 {
		t.Fatalf("rows = %d", len(rows))
	}
	for _, r := range rows {
		if (r.objectID == "tx-p001") != (r.period && r.excluded) || r.record {
			t.Fatalf("row %+v", r)
		}
	}
}

// --- partitions and migration ----------------------------------------------------

func TestIntegrationAnomalyFeatureLogPartitionMaintenance(t *testing.T) {
	env := newAnomalyEnv(t)
	defer env.runtime.Close()
	ctx := context.Background()
	today := time.Now().UTC()
	report, err := env.registry.EnsureFeatureLogPartitions(ctx, today, 40, 90)
	if err != nil {
		t.Fatal(err)
	}
	// The migration created 30 days ahead; the job extends to 40.
	if len(report.Created) < 9 || len(report.Dropped) != 0 {
		t.Fatalf("report = %+v", report)
	}
	wantHorizon := time.Date(today.Year(), today.Month(), today.Day(), 0, 0, 0, 0, time.UTC).AddDate(0, 0, 41)
	if !report.Horizon.Equal(wantHorizon) {
		t.Fatalf("horizon %s, want %s", report.Horizon, wantHorizon)
	}
	again, err := env.registry.EnsureFeatureLogPartitions(ctx, today, 40, 90)
	if err != nil || len(again.Created) != 0 {
		t.Fatalf("second run = %+v %v", again, err)
	}
	// A row lands in its day partition through the parent.
	if err := storepostgres.WriteAnomalyFeatureLogForTest(ctx, env.pool, anomaly.LogRow{TenantID: env.tenant, FeatureSetVersionID: uuid.NewString(),
		EvaluatedAt: today, DecisionID: uuid.NewString(), ObjectType: "transactions", ObjectID: "x", ModelRevision: "rev-1", Values: []*float64{nil}}); err != nil {
		t.Fatal(err)
	}
	// Later: retention drops whole partitions (including the one with data).
	future := today.AddDate(0, 0, 100)
	dropped, err := env.registry.EnsureFeatureLogPartitions(ctx, future, 3, 90)
	if err != nil {
		t.Fatal(err)
	}
	if len(dropped.Dropped) < 9 {
		t.Fatalf("dropped = %v", dropped.Dropped)
	}
	var n int
	if err := env.pool.QueryRow(ctx, `SELECT count(*) FROM core.anomaly_feature_log`).Scan(&n); err != nil || n != 0 {
		t.Fatalf("rows after retention = %d %v", n, err)
	}
	var oldest time.Time
	if err := env.pool.QueryRow(ctx, `SELECT min(day)::timestamp FROM core.anomaly_feature_log_partitions`).Scan(&oldest); err != nil {
		t.Fatal(err)
	}
	if oldest.Before(time.Date(future.Year(), future.Month(), future.Day(), 0, 0, 0, 0, time.UTC).AddDate(0, 0, -90)) {
		t.Fatalf("oldest partition %s survived retention", oldest)
	}
	// Past the horizon the engine does not log; it raises a signal instead.
	if err := storepostgres.WriteAnomalyFeatureLogForTest(ctx, env.pool, anomaly.LogRow{TenantID: env.tenant, FeatureSetVersionID: uuid.NewString(),
		EvaluatedAt: future.AddDate(1, 0, 0), DecisionID: uuid.NewString(), ObjectType: "transactions", ObjectID: "x", ModelRevision: "r", Values: []*float64{nil}}); err == nil {
		t.Fatal("row outside every partition was accepted (no default partition expected)")
	}
}

func TestIntegrationAnomalyMigrationDownRefusesDataAndRoundTrips(t *testing.T) {
	env := newAnomalyEnv(t)
	defer env.runtime.Close()
	ctx := context.Background()
	_, fileName, _, _ := runtime.Caller(0)
	dir := filepath.Join(filepath.Dir(fileName), "..", "migrations", "metadata")
	read := func(name string) string {
		b, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	down, up := read("000039_anomaly_model_registry.down.sql"), read("000039_anomaly_model_registry.up.sql")
	down40, up40 := read("000040_anomaly_training_shadow_approval.down.sql"), read("000040_anomaly_training_shadow_approval.up.sql")
	down41, up41 := read("000041_anomaly_training_submission_fence.down.sql"), read("000041_anomaly_training_submission_fence.up.sql")
	down43, up43 := read("000043_anomaly_model_shadow_skip_reason.down.sql"), read("000043_anomaly_model_shadow_skip_reason.up.sql")
	down47, up47 := read("000047_anomaly_feature_set_metadata.down.sql"), read("000047_anomaly_feature_set_metadata.up.sql")
	exec := func(sql string) error {
		conn, err := env.pool.Acquire(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Release()
		_, err = conn.Conn().PgConn().Exec(ctx, sql).ReadAll()
		if err != nil {
			_, _ = conn.Exec(ctx, "ROLLBACK")
		}
		return err
	}
	// 000047, 000043, 000041 and 000040 depend on 000039's objects: roll
	// back in reverse order.
	if err := exec(down47); err != nil {
		t.Fatalf("000047 down on an empty registry: %v", err)
	}
	if err := exec(down43); err != nil {
		t.Fatalf("000043 down: %v", err)
	}
	if err := exec(down41); err != nil {
		t.Fatalf("000041 down: %v", err)
	}
	if err := exec(down40); err != nil {
		t.Fatalf("000040 down on an empty registry: %v", err)
	}
	if err := exec(down); err != nil {
		t.Fatalf("down on an empty registry: %v", err)
	}
	if err := exec(up); err != nil {
		t.Fatalf("up again: %v", err)
	}
	if err := exec(up40); err != nil {
		t.Fatalf("000040 up again: %v", err)
	}
	if err := exec(up41); err != nil {
		t.Fatalf("000041 up again: %v", err)
	}
	if err := exec(up43); err != nil {
		t.Fatalf("000043 up again: %v", err)
	}
	if err := exec(up47); err != nil {
		t.Fatalf("000047 up again: %v", err)
	}
	var skipColumn bool
	if err := env.pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM information_schema.columns WHERE table_schema = 'core'
		AND table_name = 'anomaly_models' AND column_name = 'shadow_skip_reason')`).Scan(&skipColumn); err != nil || !skipColumn {
		t.Fatalf("000043 column missing after up: %v", err)
	}
	var fence bool
	if err := env.pool.QueryRow(ctx, `SELECT to_regclass('core.anomaly_models_training_request_accepted_key') IS NOT NULL`).Scan(&fence); err != nil || !fence {
		t.Fatalf("000041 index missing after up: %v", err)
	}
	// Phase 5 data refuses the 000040 rollback.
	if _, err := env.pool.Exec(ctx, `INSERT INTO core.anomaly_training_settings (tenant_id, id, settings, revision, updated_at, updated_by)
		VALUES ($1, gen_random_uuid(), '{}', 1, now(), 'test')`, env.tenant); err != nil {
		t.Fatal(err)
	}
	if err := exec(down40); err == nil || !strings.Contains(err.Error(), "cannot be rolled back") {
		t.Fatalf("000040 down with data = %v", err)
	}
	var settingsExist bool
	if err := env.pool.QueryRow(ctx, `SELECT to_regclass('core.anomaly_candidate_evaluations') IS NOT NULL`).Scan(&settingsExist); err != nil || !settingsExist {
		t.Fatal("refused 000040 down migration dropped objects")
	}
	created, _, err := env.svc.CreateFeatureSetVersion(analyst(env.tenant), env.tenant, CreateFeatureSetVersionCommand{Name: "payments", ObjectType: "transactions", Features: paymentsFeatures()})
	if err != nil {
		t.Fatal(err)
	}
	// A feature-set update event refuses the 000047 rollback (it would drop
	// the audit trail).
	if _, err := env.svc.UpdateFeatureSet(analyst(env.tenant), env.tenant, created.FeatureSetID, UpdateFeatureSetCommand{
		ExpectedRevision: refOf(int64(1)), Description: refOf("renamed for the down test")}); err != nil {
		t.Fatal(err)
	}
	if err := exec(down47); err == nil || !strings.Contains(err.Error(), "cannot be rolled back") {
		t.Fatalf("000047 down with update events = %v", err)
	}
	var eventsExist bool
	if err := env.pool.QueryRow(ctx, `SELECT to_regclass('core.anomaly_feature_set_events') IS NOT NULL`).Scan(&eventsExist); err != nil || !eventsExist {
		t.Fatal("refused 000047 down migration dropped objects")
	}
	if err := exec(down); err == nil || !strings.Contains(err.Error(), "cannot be rolled back") {
		t.Fatalf("down with data = %v", err)
	}
	var exists bool
	if err := env.pool.QueryRow(ctx, `SELECT to_regclass('core.anomaly_feature_sets') IS NOT NULL`).Scan(&exists); err != nil || !exists {
		t.Fatal("refused down migration dropped objects")
	}
}
