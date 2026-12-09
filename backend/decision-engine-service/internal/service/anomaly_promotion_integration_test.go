package service

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/domain/anomaly"
	"github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/domain/anomaly/anomalytest"
	domainast "github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/domain/ast"
	"github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/ports"
	asteval "github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/runtime/ast_eval"
	storepostgres "github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/store/postgres"
)

// shiftClock is wall time plus an offset the test advances (training
// cadence, shadow periods, stale age and lease expiry are hours apart).
type shiftClock struct{ offset atomic.Int64 }

func (c *shiftClock) Now() time.Time { return time.Now().UTC().Add(time.Duration(c.offset.Load())) }

func (c *shiftClock) advance(d time.Duration) { c.offset.Add(int64(d)) }

// promoFixture is one tenant with a feature set feeding an alias, small
// test settings, and a live rule "anomaly_score(alias) >= 70".
type promoFixture struct {
	env       *anomalyEnv
	clock     *shiftClock
	tenant    string
	version   anomaly.FeatureSetVersion
	decisions *DecisionService
	seq       int
}

const promoAlias = "payments_anomaly"

// promoSettings shrink the production defaults to test scale: hourly
// cadence, a one-day window, 50 shadow samples, no minimum shadow time, a
// two-hour maximum and a five-hour stale age.
const promoSettings = `{"schedule":{"interval_hours":1},"training":{"window_days":1,"min_rows":16,"lease_seconds":600},
 "shadow":{"min_samples":50,"min_hours":0,"max_hours":2,"max_gate_sample":5000},"promotion":{"stale_model_age_hours":5}}`

func newPromoFixture(t *testing.T) *promoFixture {
	t.Helper()
	env := newAnomalyEnv(t)
	clock := &shiftClock{}
	env.svc.Clock = clock
	f := &promoFixture{env: env, clock: clock, tenant: env.tenant}
	version, _, err := env.svc.CreateFeatureSetVersion(analyst(f.tenant), f.tenant, CreateFeatureSetVersionCommand{
		Name: "payments", ObjectType: "transactions", Features: paymentsFeatures()})
	if err != nil {
		t.Fatal(err)
	}
	f.version = version
	if _, err := env.svc.CreateAlias(analyst(f.tenant), f.tenant, CreateAliasCommand{Name: promoAlias, ObjectType: "transactions",
		FeatureSetID: version.FeatureSetID}); err != nil {
		t.Fatal(err)
	}
	zero := int64(0)
	if _, err := env.svc.PutTrainingSettings(analyst(f.tenant), f.tenant, "", PutTrainingSettingsCommand{
		Overrides: json.RawMessage(promoSettings), ExpectedRevision: &zero}); err != nil {
		t.Fatal(err)
	}
	env.seedScenarioWithRule(t, f.tenant, domainast.Node{Function: ">=", Children: []domainast.Node{
		{Function: asteval.FunctionAnomalyScore, NamedChildren: map[string]domainast.Node{"alias": {Constant: promoAlias}}},
		{Constant: 70},
	}})
	f.decisions = env.decisionsAt(clock)
	return f
}

// traffic evaluates n ordinary payments; every extremeEvery-th one is
// extreme (0 disables).
func (f *promoFixture) traffic(t *testing.T, n, extremeEvery int) []string {
	t.Helper()
	var ids []string
	for i := 0; i < n; i++ {
		f.seq++
		id := fmt.Sprintf("tx-%05d", f.seq)
		fields := txn(id, 20+float64(f.seq%17)*3, 9+f.seq%10, []string{"web", "app"}[f.seq%2])
		if extremeEvery > 0 && f.seq%extremeEvery == 0 {
			fields["amount"], fields["hour"] = 50000+float64(f.seq), float64(3)
		}
		d := f.env.decide(t, f.decisions, f.tenant, fields)
		ids = append(ids, d.decision.ID)
	}
	f.env.runtime.FlushShadows()
	return ids
}

// trainingRows reads the trainer view (non-excluded rows) and expands them.
func (f *promoFixture) trainingRows(t *testing.T) [][]float64 {
	t.Helper()
	var rows [][]float64
	for _, r := range f.env.readTrainerView(t, f.tenant, f.version.ID) {
		if !r.excluded {
			x, _ := expand(f.version.Features, r.values)
			rows = append(rows, x)
		}
	}
	return rows
}

func (f *promoFixture) build(rows [][]float64, seed int64) []byte {
	raw, _ := anomalytest.Build(f.version.ID, f.version.ContentHash, anomaly.Inputs(f.version.Features), rows,
		anomalytest.Options{Trees: 40, SampleSize: 64, Seed: seed, MaxMissingInputs: 1, AllowMissing: map[int]bool{0: true}})
	return raw
}

func (f *promoFixture) claim(t *testing.T, ctx context.Context, worker string, lease int) (TrainingAssignment, bool) {
	t.Helper()
	a, found, err := f.env.svc.ClaimTrainingRequest(ctx, f.tenant, ClaimTrainingCommand{WorkerID: worker, LeaseSeconds: lease})
	if err != nil {
		t.Fatalf("claim: %v", err)
	}
	return a, found
}

// trainAndSubmit is the trainer test double: claim, build, submit with the
// request id, complete succeeded. It returns the stored model.
func (f *promoFixture) trainAndSubmit(t *testing.T, artifact []byte) (anomaly.ModelRecord, anomaly.TrainingRequest) {
	t.Helper()
	a, found := f.claim(t, trainerCtx(f.tenant), "trainer-a", 0)
	if !found {
		t.Fatal("no training request to claim")
	}
	submission := uuid.NewString()
	res, err := f.env.svc.SubmitModel(trainerCtx(f.tenant), f.tenant, SubmitModelCommand{SubmissionID: submission, FeatureSetVersionID: f.version.ID,
		Checksum: anomaly.Checksum(artifact), TrainingRequestID: a.Request.ID, LeaseToken: a.Request.ClaimToken, Artifact: artifact})
	if err != nil {
		t.Fatalf("submit: %v", err)
	}
	used := int64(len(f.trainingRows(t)))
	done, err := f.env.svc.CompleteTrainingRequest(trainerCtx(f.tenant), f.tenant, a.Request.ID, CompleteTrainingCommand{
		LeaseToken: a.Request.ClaimToken, Outcome: anomaly.TrainingOutcomeSucceeded, SubmissionID: submission, RowsUsed: &used})
	if err != nil || done.Status != anomaly.TrainingRequestCompleted || done.ResultModelID != res.Model.ID {
		t.Fatalf("complete = %+v %v", done, err)
	}
	return res.Model, a.Request
}

func (f *promoFixture) schedule(t *testing.T) TrainingScheduleReport {
	t.Helper()
	report, err := f.env.svc.RunTrainingSchedule(context.Background())
	if err != nil {
		t.Fatalf("schedule: %v", err)
	}
	return report
}

func (f *promoFixture) gate(t *testing.T) GateReport {
	t.Helper()
	report, err := f.env.svc.RunCandidateGate(context.Background())
	if err != nil {
		t.Fatalf("gate: %v", err)
	}
	return report
}

func (f *promoFixture) evaluation(t *testing.T, modelID string) (anomaly.CandidateEvaluation, anomaly.Comparison) {
	t.Helper()
	e, err := f.env.registry.GetCandidateEvaluation(context.Background(), f.tenant, modelID)
	if err != nil {
		t.Fatal(err)
	}
	var c anomaly.Comparison
	if len(e.Comparison) > 0 {
		if err := json.Unmarshal(e.Comparison, &c); err != nil {
			t.Fatal(err)
		}
	}
	return e, c
}

func (f *promoFixture) openApprovalSignals(t *testing.T) int {
	t.Helper()
	var n int
	if err := f.env.pool.QueryRow(context.Background(), `SELECT count(*) FROM core.anomaly_signals WHERE tenant_id=$1 AND kind=$2 AND resolved_at IS NULL`,
		f.tenant, anomaly.SignalApprovalPending).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func (f *promoFixture) modelStatus(t *testing.T, id string) string {
	t.Helper()
	m, err := f.env.registry.GetModel(context.Background(), f.tenant, id)
	if err != nil {
		t.Fatal(err)
	}
	return m.Status
}

// TestIntegrationAnomalyPromotionLifecycle walks Phase 5 end to end on a
// disposable database: schedule -> request -> claim (two trainers race) ->
// submit -> shadow scoring -> gate (first model -> approval; not material ->
// kept as a record; material -> approval -> reject; stale -> approval) ->
// approve moves the alias atomically (two approvers race) -> rollback;
// lease expiry and reclaim; tenant isolation; training exclusions in the
// gate sample.
func TestIntegrationAnomalyPromotionLifecycle(t *testing.T) {
	f := newPromoFixture(t)
	env, tenant, ctx := f.env, f.tenant, context.Background()
	defer env.runtime.Close()

	// --- schedule ---------------------------------------------------------------
	if r := f.schedule(t); r.RequestsInserted != 0 || r.Skipped["below_minimum_rows"] != 1 {
		t.Fatalf("schedule without data = %+v", r)
	}
	f.traffic(t, 40, 0)
	if r := f.schedule(t); r.RequestsInserted != 1 {
		t.Fatalf("schedule = %+v", r)
	}
	if r := f.schedule(t); r.RequestsInserted != 0 || r.Skipped["request_active"] != 1 {
		t.Fatalf("second schedule = %+v", r)
	}
	// The database allows one active request per version.
	if _, err := env.pool.Exec(ctx, `INSERT INTO core.anomaly_training_requests (tenant_id, id, feature_set_version_id, status, window_start, window_end, requested_at)
		VALUES ($1, gen_random_uuid(), $2, 'pending', now() - interval '1 day', now(), now())`, tenant, f.version.ID); err == nil {
		t.Fatal("a second active training request was accepted")
	}
	requests, _, err := env.svc.ListTrainingRequests(analyst(tenant), tenant, f.version.ID, ports.AnomalyPage{})
	if err != nil || len(requests) != 1 || !requests[0].FirstModel || requests[0].Approximate || requests[0].Status != anomaly.TrainingRequestPending {
		t.Fatalf("requests = %+v %v", requests, err)
	}
	var params anomaly.TrainingParameters
	if err := json.Unmarshal(requests[0].Parameters, &params); err != nil || params.WindowDays != 1 || params.MinRows != 16 ||
		params.Algorithm.NEstimators != 200 || params.LeaseSeconds != 600 {
		t.Fatalf("parameters = %s %v", requests[0].Parameters, err)
	}

	// --- tenant isolation of the trainer protocol -------------------------------
	other := uuid.NewString()
	env.seedTenant(t, other)
	if _, found, err := env.svc.ClaimTrainingRequest(trainerCtx(other), other, ClaimTrainingCommand{WorkerID: "x"}); err != nil || found {
		t.Fatalf("other tenant claimed = %v %v", found, err)
	}
	if _, _, err := env.svc.ClaimTrainingRequest(trainerCtx(other), tenant, ClaimTrainingCommand{WorkerID: "x"}); !isForbidden(err) {
		t.Fatalf("cross-tenant claim = %v", err)
	}
	if _, _, err := env.svc.ClaimTrainingRequest(analyst(tenant), tenant, ClaimTrainingCommand{WorkerID: "x"}); !isForbidden(err) {
		t.Fatalf("human claim = %v", err)
	}

	// --- two trainers race for one request: exactly one claims it ---------------
	var wg sync.WaitGroup
	claims := make([]TrainingAssignment, 2)
	found := make([]bool, 2)
	for i := range claims {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			claims[i], found[i] = f.claim(t, trainerCtx(tenant), fmt.Sprintf("trainer-%d", i), 0)
		}(i)
	}
	wg.Wait()
	if found[0] == found[1] {
		t.Fatalf("claims found = %v", found)
	}
	claim := claims[0]
	if found[1] {
		claim = claims[1]
	}
	if claim.Request.Attempts != 1 || claim.Request.ClaimToken == "" || claim.Version.ContentHash != f.version.ContentHash ||
		claim.Request.ClaimExpiresAt == nil || claim.Request.ClaimExpiresAt.Sub(f.clock.Now()) < 9*time.Minute {
		t.Fatalf("claim = %+v", claim.Request)
	}
	if _, err := env.svc.HeartbeatTrainingRequest(trainerCtx(tenant), tenant, claim.Request.ID, HeartbeatCommand{LeaseToken: uuid.NewString()}); !isAnomalyCode(err, anomaly.CodeLeaseLost) {
		t.Fatalf("heartbeat with a foreign token = %v", err)
	}
	if hb, err := env.svc.HeartbeatTrainingRequest(trainerCtx(tenant), tenant, claim.Request.ID, HeartbeatCommand{LeaseToken: claim.Request.ClaimToken, LeaseSeconds: 900}); err != nil ||
		hb.ClaimExpiresAt.Sub(f.clock.Now()) < 14*time.Minute {
		t.Fatalf("heartbeat = %+v %v", hb, err)
	}

	// --- first model: submission enters shadow -----------------------------------
	artifactA := f.build(f.trainingRows(t), 7)
	submissionA := uuid.NewString()
	subA, err := env.svc.SubmitModel(trainerCtx(tenant), tenant, SubmitModelCommand{SubmissionID: submissionA, FeatureSetVersionID: f.version.ID,
		Checksum: anomaly.Checksum(artifactA), TrainingRequestID: claim.Request.ID, LeaseToken: claim.Request.ClaimToken, Artifact: artifactA})
	if err != nil || subA.Model.Status != anomaly.ModelStatusShadow || subA.Model.ShadowAliasID == "" {
		t.Fatalf("submit A = %+v %v", subA.Model, err)
	}
	modelA := subA.Model.ID
	complete := CompleteTrainingCommand{LeaseToken: claim.Request.ClaimToken, Outcome: anomaly.TrainingOutcomeSucceeded, SubmissionID: submissionA}
	if r, err := env.svc.CompleteTrainingRequest(trainerCtx(tenant), tenant, claim.Request.ID, complete); err != nil || r.ResultModelID != modelA {
		t.Fatalf("complete = %+v %v", r, err)
	}
	if r, err := env.svc.CompleteTrainingRequest(trainerCtx(tenant), tenant, claim.Request.ID, complete); err != nil || r.Status != anomaly.TrainingRequestCompleted {
		t.Fatalf("idempotent complete = %+v %v", r, err)
	}
	if _, err := env.svc.CompleteTrainingRequest(trainerCtx(tenant), tenant, claim.Request.ID, CompleteTrainingCommand{LeaseToken: claim.Request.ClaimToken,
		Outcome: anomaly.TrainingOutcomeFailed, ReasonCode: "oom"}); !isAnomalyCode(err, anomaly.CodeTrainingRequestFinished) {
		t.Fatalf("different outcome after completion = %v", err)
	}

	// Shadow scoring: one row per request, no active model yet; the decisions
	// themselves are unaffected (the alias still answers no_active_model).
	shadowIDs := f.traffic(t, 60, 0)
	var shadowRows, withActive int
	if err := env.pool.QueryRow(ctx, `SELECT count(*), count(active_model_id) FROM core.anomaly_shadow_scores WHERE tenant_id=$1 AND model_id=$2`,
		tenant, modelA).Scan(&shadowRows, &withActive); err != nil || shadowRows != 60 || withActive != 0 {
		t.Fatalf("shadow rows = %d (with active %d) %v", shadowRows, withActive, err)
	}
	// One shadow-period record is excluded from training: the gate must not use it.
	if _, _, err := storepostgres.NewTrainingExclusionRepository(env.pool).Create(ctx, manualExclusion(tenant, "tx-00045", time.Now().UTC())); err != nil {
		t.Fatal(err)
	}
	_ = shadowIDs

	// Provisional comparison while in shadow.
	if cmp, err := env.svc.GetCandidateComparison(analyst(tenant), tenant, modelA); err != nil || !cmp.Provisional || cmp.Evaluation.Status != anomaly.CandidateShadowing {
		t.Fatalf("provisional comparison = %+v %v", cmp.Evaluation, err)
	}
	if r := f.gate(t); r.Outcomes[anomaly.CandidateApprovalRequested] != 1 {
		t.Fatalf("gate = %+v", r)
	}
	evalA, cmpA := f.evaluation(t, modelA)
	if evalA.Status != anomaly.CandidateApprovalRequested || evalA.OutcomeReason != anomaly.ApprovalReasonFirstModel || !cmpA.FirstModel ||
		cmpA.Sample.Excluded != 1 || cmpA.Sample.Used != 59 || cmpA.ThresholdSource != anomaly.ThresholdSourceLiveRule ||
		len(cmpA.Thresholds) != 1 || cmpA.Thresholds[0].Value != 70 || cmpA.Thresholds[0].Operator != "gte" {
		t.Fatalf("first-model evaluation = %+v comparison %+v", evalA, cmpA)
	}
	if f.openApprovalSignals(t) != 1 {
		t.Fatal("no model_approval_pending signal")
	}
	inbox, err := env.svc.ListOpenApprovals(approver(tenant), tenant)
	if err != nil || len(inbox) != 1 || inbox[0].ModelID != modelA || inbox[0].RequestedBy != anomaly.GateActor || inbox[0].Reason != anomaly.ApprovalReasonFirstModel {
		t.Fatalf("inbox = %+v %v", inbox, err)
	}
	// Another tenant's reviewer sees nothing of it.
	if _, err := env.svc.GetApproval(approver(other), other, inbox[0].ID); !isAnomalyCode(err, "not_found") {
		t.Fatalf("cross-tenant approval read = %v", err)
	}
	if _, err := env.svc.GetApproval(approver(other), tenant, inbox[0].ID); !isForbidden(err) {
		t.Fatalf("cross-tenant approval read with a foreign path = %v", err)
	}

	// Approval needs a serving version.
	one := int64(1)
	if _, err := env.svc.ApproveCandidate(approver(tenant), tenant, inbox[0].ID, ApproveCandidateCommand{Note: "first model", ExpectedRevision: &one}); !isAnomalyCode(err, "conflict") {
		t.Fatalf("approve on a collecting version = %v", err)
	}
	if _, err := env.svc.SetFeatureSetVersionStatus(analyst(tenant), tenant, f.version.ID, SetFeatureSetVersionStatusCommand{Status: anomaly.FeatureSetStatusServing}); err != nil {
		t.Fatal(err)
	}
	if _, err := env.svc.ApproveCandidate(analyst(tenant), tenant, inbox[0].ID, ApproveCandidateCommand{Note: "x"}); !isForbidden(err) {
		t.Fatalf("approve without the capability = %v", err)
	}
	approved, err := env.svc.ApproveCandidate(approver(tenant), tenant, inbox[0].ID, ApproveCandidateCommand{Note: "first model reviewed", ExpectedRevision: &one})
	if err != nil || approved.Alias.ActiveModelID != modelA || approved.Approval == nil || approved.Approval.ID != inbox[0].ID ||
		approved.Approval.Status != anomaly.ApprovalStatusApproved || approved.Approval.DecidedBy != "reviewer-1" {
		t.Fatalf("approve = %+v %v", approved, err)
	}
	if e, _ := f.evaluation(t, modelA); e.Status != anomaly.CandidateApproved || f.openApprovalSignals(t) != 0 || f.modelStatus(t, modelA) != anomaly.ModelStatusActive {
		t.Fatalf("after approval: evaluation %s, open signals %d, model %s", e.Status, f.openApprovalSignals(t), f.modelStatus(t, modelA))
	}

	// --- not materially different: kept as a record ------------------------------
	if r := f.schedule(t); r.Skipped["interval_not_elapsed"] != 1 {
		t.Fatalf("schedule within the interval = %+v", r)
	}
	f.clock.advance(2 * time.Hour)
	if r := f.schedule(t); r.RequestsInserted != 1 {
		t.Fatalf("schedule after the interval = %+v", r)
	}
	modelB, reqB := f.trainAndSubmit(t, artifactA) // identical scores
	if reqB.FirstModel || modelB.Status != anomaly.ModelStatusShadow {
		t.Fatalf("second cycle: request %+v model %+v", reqB, modelB)
	}
	if r := f.schedule(t); r.Skipped["candidate_in_shadow"] != 1 {
		t.Fatalf("schedule with a candidate in shadow = %+v", r)
	}
	f.traffic(t, 60, 10)
	if r := f.gate(t); r.Outcomes[anomaly.CandidateNotMaterial] != 1 {
		t.Fatalf("gate = %+v", r)
	}
	evalB, cmpB := f.evaluation(t, modelB.ID)
	if evalB.Status != anomaly.CandidateNotMaterial || cmpB.Material || cmpB.RankCorrelation == nil || *cmpB.RankCorrelation < 0.999 ||
		cmpB.ActiveModelID != modelA || f.modelStatus(t, modelB.ID) != anomaly.ModelStatusRetired || f.openApprovalSignals(t) != 0 {
		t.Fatalf("not-material evaluation = %+v %+v status %s", evalB, cmpB, f.modelStatus(t, modelB.ID))
	}

	// --- materially different: approval, then rejection -----------------------------
	f.clock.advance(2 * time.Hour)
	f.schedule(t)
	shifted := f.trainingRows(t)
	for _, row := range shifted {
		row[0] *= 1000 // trained on very different amounts
	}
	modelC, _ := f.trainAndSubmit(t, f.build(shifted, 9))
	f.traffic(t, 60, 10)
	if r := f.gate(t); r.Outcomes[anomaly.CandidateApprovalRequested] != 1 {
		t.Fatalf("gate = %+v", r)
	}
	evalC, cmpC := f.evaluation(t, modelC.ID)
	if evalC.Status != anomaly.CandidateApprovalRequested || evalC.OutcomeReason != anomaly.ApprovalReasonMaterialDifference || !cmpC.Material {
		t.Fatalf("material evaluation = %+v %+v", evalC, cmpC)
	}
	// The disagreement sample names decisions: decisions:read is required.
	if _, _, err := env.svc.ListComparisonDisagreements(approver(tenant), tenant, modelC.ID, ports.AnomalyPage{}); !isForbidden(err) {
		t.Fatalf("disagreements without decisions:read = %v", err)
	}
	reviewer := humanCtx(tenant, "reviewer-1", CapabilityAnomalyModelsRead, CapabilityAnomalyModelsApprove, CapabilityDecisionsRead)
	page1, next, err := env.svc.ListComparisonDisagreements(reviewer, tenant, modelC.ID, ports.AnomalyPage{Limit: 10})
	if err != nil || len(page1) != 10 || next == "" || page1[0].Difference < page1[9].Difference {
		t.Fatalf("disagreements = %d %q %v", len(page1), next, err)
	}
	if page2, _, err := env.svc.ListComparisonDisagreements(reviewer, tenant, modelC.ID, ports.AnomalyPage{Limit: 10, After: next}); err != nil || len(page2) == 0 || page2[0].DecisionID == page1[0].DecisionID {
		t.Fatalf("disagreements page 2 = %+v %v", page2, err)
	}
	approvalC := evalC.ApprovalID
	if _, err := env.svc.RejectCandidate(approver(tenant), tenant, approvalC, RejectCandidateCommand{ReasonCode: "because", Note: "x"}); !isAnomalyCode(err, "invalid_request") {
		t.Fatalf("reject with an unknown reason = %v", err)
	}
	rejected, err := env.svc.RejectCandidate(approver(tenant), tenant, approvalC, RejectCandidateCommand{ReasonCode: "alert_rate_unacceptable", Note: "doubles the review queue"})
	if err != nil || rejected.Status != anomaly.ApprovalStatusRejected || rejected.DecisionReason != "alert_rate_unacceptable" {
		t.Fatalf("reject = %+v %v", rejected, err)
	}
	if e, _ := f.evaluation(t, modelC.ID); e.Status != anomaly.CandidateRejected || f.modelStatus(t, modelC.ID) != anomaly.ModelStatusRejected || f.openApprovalSignals(t) != 0 {
		t.Fatalf("after reject: evaluation %s model %s", e.Status, f.modelStatus(t, modelC.ID))
	}
	if alias, _ := env.svc.GetAlias(approver(tenant), tenant, promoAlias); alias.ActiveModelID != modelA {
		t.Fatalf("reject moved the alias to %s", alias.ActiveModelID)
	}
	if _, err := env.svc.RejectCandidate(approver(tenant), tenant, approvalC, RejectCandidateCommand{ReasonCode: "other", Note: "again"}); !isAnomalyCode(err, "conflict") {
		t.Fatalf("second reject = %v", err)
	}

	// --- stale active model: approval although not material; two approvers race ----
	f.clock.advance(2 * time.Hour) // model A is now six hours old (stale after five)
	f.schedule(t)
	modelD, _ := f.trainAndSubmit(t, artifactA)
	f.traffic(t, 60, 10)
	f.gate(t)
	evalD, cmpD := f.evaluation(t, modelD.ID)
	if evalD.Status != anomaly.CandidateApprovalRequested || evalD.OutcomeReason != anomaly.ApprovalReasonStaleActive || cmpD.Material || !cmpD.ActiveStale {
		t.Fatalf("stale evaluation = %+v %+v", evalD, cmpD)
	}
	alias, _ := env.svc.GetAlias(approver(tenant), tenant, promoAlias)
	rev := alias.Revision
	results := make([]error, 2)
	for i := range results {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			_, results[i] = env.svc.ApproveCandidate(humanCtx(tenant, fmt.Sprintf("reviewer-%d", i), CapabilityAnomalyModelsRead, CapabilityAnomalyModelsApprove),
				tenant, evalD.ApprovalID, ApproveCandidateCommand{Note: "stale model replaced", ExpectedRevision: &rev})
		}(i)
	}
	wg.Wait()
	if (results[0] == nil) == (results[1] == nil) {
		t.Fatalf("concurrent approvals = %v", results)
	}
	for _, err := range results {
		if err != nil && !isAnomalyCode(err, "conflict") {
			t.Fatalf("losing approver error = %v", err)
		}
	}
	alias, _ = env.svc.GetAlias(approver(tenant), tenant, promoAlias)
	var active int
	if err := env.pool.QueryRow(ctx, `SELECT count(*) FROM core.anomaly_models WHERE tenant_id=$1 AND status='active'`, tenant).Scan(&active); err != nil ||
		alias.ActiveModelID != modelD.ID || alias.Revision != rev+1 || active != 1 || f.modelStatus(t, modelA) != anomaly.ModelStatusRetired {
		t.Fatalf("after stale approval: alias %+v active %d A %s", alias, active, f.modelStatus(t, modelA))
	}
	// Rollback re-activates the model the approval replaced, atomically.
	rb, err := env.svc.RollbackAlias(approver(tenant), tenant, promoAlias, AliasChangeCommand{Note: "roll back the stale replacement"})
	if err != nil || rb.Alias.ActiveModelID != modelA || f.modelStatus(t, modelD.ID) != anomaly.ModelStatusRetired {
		t.Fatalf("rollback = %+v %v", rb, err)
	}

	// --- lease expiry and reclaim ---------------------------------------------------
	f.clock.advance(2 * time.Hour)
	f.schedule(t)
	first, ok := f.claim(t, trainerCtx(tenant), "trainer-crashing", 60)
	if !ok {
		t.Fatal("nothing to claim")
	}
	f.expireLease(t, first.Request.ID, 2*time.Minute)
	if r := f.schedule(t); r.LeasesReclaimed != 1 {
		t.Fatalf("reclaim = %+v", r)
	}
	second, ok := f.claim(t, trainerCtx(tenant), "trainer-healthy", 0)
	if !ok || second.Request.ID != first.Request.ID || second.Request.Attempts != 2 || second.Request.ClaimToken == first.Request.ClaimToken {
		t.Fatalf("reclaimed claim = %+v", second.Request)
	}
	if _, err := env.svc.HeartbeatTrainingRequest(trainerCtx(tenant), tenant, first.Request.ID, HeartbeatCommand{LeaseToken: first.Request.ClaimToken}); !isAnomalyCode(err, anomaly.CodeLeaseLost) {
		t.Fatalf("heartbeat after reclaim = %v", err)
	}
	if _, err := env.svc.CompleteTrainingRequest(trainerCtx(tenant), tenant, first.Request.ID, CompleteTrainingCommand{LeaseToken: first.Request.ClaimToken,
		Outcome: anomaly.TrainingOutcomeSkipped, ReasonCode: anomaly.TrainingReasonBelowMinimumRows}); !isAnomalyCode(err, anomaly.CodeLeaseLost) {
		t.Fatalf("complete after reclaim = %v", err)
	}
	rows := int64(3)
	skip := CompleteTrainingCommand{LeaseToken: second.Request.ClaimToken, Outcome: anomaly.TrainingOutcomeSkipped, ReasonCode: anomaly.TrainingReasonBelowMinimumRows,
		Detail: "3 rows after exclusions", RowsUsed: &rows}
	if r, err := env.svc.CompleteTrainingRequest(trainerCtx(tenant), tenant, second.Request.ID, skip); err != nil || r.Status != anomaly.TrainingRequestSkipped ||
		r.OutcomeCode != anomaly.TrainingReasonBelowMinimumRows {
		t.Fatalf("skip = %+v %v", r, err)
	}
	if _, err := env.svc.CompleteTrainingRequest(trainerCtx(tenant), tenant, second.Request.ID, skip); err != nil {
		t.Fatalf("idempotent skip = %v", err)
	}
	// Another tenant's trainer cannot touch the request.
	if _, err := env.svc.CompleteTrainingRequest(trainerCtx(other), other, second.Request.ID, skip); !isAnomalyCode(err, "not_found") {
		t.Fatalf("cross-tenant complete = %v", err)
	}
}

// TestIntegrationAnomalyLeaseAttemptsExhausted: a request whose lease
// expires on its last attempt fails with lease_expired and a signal.
func TestIntegrationAnomalyLeaseAttemptsExhausted(t *testing.T) {
	f := newPromoFixture(t)
	defer f.env.runtime.Close()
	rev := int64(1)
	if _, err := f.env.svc.PutTrainingSettings(analyst(f.tenant), f.tenant, "", PutTrainingSettingsCommand{
		Overrides: json.RawMessage(strings.Replace(promoSettings, `"lease_seconds":600`, `"lease_seconds":600,"max_attempts":1`, 1)), ExpectedRevision: &rev}); err != nil {
		t.Fatal(err)
	}
	f.traffic(t, 20, 0)
	f.schedule(t)
	claim, ok := f.claim(t, trainerCtx(f.tenant), "trainer", 60)
	if !ok {
		t.Fatal("nothing to claim")
	}
	f.expireLease(t, claim.Request.ID, 5*time.Minute)
	if r := f.schedule(t); r.LeasesFailed != 1 {
		t.Fatalf("reclaim = %+v", r)
	}
	// The engine finished the request, not its trainer: the last holder's
	// token is cleared, so its calls are lease_lost (never a replay).
	for _, outcome := range []CompleteTrainingCommand{
		{LeaseToken: claim.Request.ClaimToken, Outcome: anomaly.TrainingOutcomeFailed, ReasonCode: anomaly.TrainingReasonLeaseExpired},
		{LeaseToken: claim.Request.ClaimToken, Outcome: anomaly.TrainingOutcomeSkipped, ReasonCode: anomaly.TrainingReasonBelowMinimumRows},
	} {
		if _, err := f.env.svc.CompleteTrainingRequest(trainerCtx(f.tenant), f.tenant, claim.Request.ID, outcome); !isAnomalyCode(err, anomaly.CodeLeaseLost) {
			t.Fatalf("complete %s after the engine failed the request = %v", outcome.Outcome, err)
		}
	}
	if _, err := f.env.svc.HeartbeatTrainingRequest(trainerCtx(f.tenant), f.tenant, claim.Request.ID, HeartbeatCommand{LeaseToken: claim.Request.ClaimToken}); !isAnomalyCode(err, anomaly.CodeLeaseLost) {
		t.Fatalf("heartbeat after the engine failed the request = %v", err)
	}
	f.env.runtime.FlushSignals()
	reqs, _, _ := f.env.svc.ListTrainingRequests(analyst(f.tenant), f.tenant, f.version.ID, ports.AnomalyPage{})
	if len(reqs) != 1 || reqs[0].Status != anomaly.TrainingRequestFailed || reqs[0].OutcomeCode != anomaly.TrainingReasonLeaseExpired {
		t.Fatalf("requests = %+v", reqs)
	}
	signals, _, _ := f.env.svc.ListSignals(analyst(f.tenant), f.tenant, true, ports.AnomalyPage{})
	if !hasSignal(signals, anomaly.SignalTrainingRequestFailed, f.version.ID, "") {
		t.Fatalf("signals = %+v", signals)
	}
	// A failed request does not block the next one once the interval passed.
	f.clock.advance(2 * time.Hour)
	f.traffic(t, 20, 0)
	if r := f.schedule(t); r.RequestsInserted != 1 {
		t.Fatalf("schedule after a failure = %+v", r)
	}
}

// TestIntegrationAnomalyShadowSupersedeAndInconclusive: a newer candidate
// supersedes an older one still in shadow; a candidate whose shadow period
// ends without enough samples is inconclusive (retired) unless a rule needs
// approval.
func TestIntegrationAnomalyShadowSupersedeAndInconclusive(t *testing.T) {
	f := newPromoFixture(t)
	defer f.env.runtime.Close()
	f.traffic(t, 30, 0)
	if _, err := f.env.svc.SetFeatureSetVersionStatus(analyst(f.tenant), f.tenant, f.version.ID, SetFeatureSetVersionStatusCommand{Status: anomaly.FeatureSetStatusServing}); err != nil {
		t.Fatal(err)
	}
	// An active model, activated directly (manual approval).
	base := f.build(f.trainingRows(t), 3)
	res, err := f.env.submitFenced(t, f.env.svc, f.tenant, f.version.ID, base)
	if err != nil || res.Model.Status != anomaly.ModelStatusShadow {
		t.Fatalf("submit = %+v %v", res.Model, err)
	}
	if _, err := f.env.svc.ActivateAlias(approver(f.tenant), f.tenant, promoAlias, AliasChangeCommand{ModelID: res.Model.ID, Note: "seed"}); err != nil {
		t.Fatal(err)
	}
	if e, _ := f.evaluation(t, res.Model.ID); e.Status != anomaly.CandidateApproved {
		t.Fatalf("directly activated candidate = %s", e.Status)
	}
	// Two candidates: the second supersedes the first.
	first, _ := f.env.submitFenced(t, f.env.svc, f.tenant, f.version.ID, base)
	second, _ := f.env.submitFenced(t, f.env.svc, f.tenant, f.version.ID, base)
	if e, _ := f.evaluation(t, first.Model.ID); e.Status != anomaly.CandidateSuperseded || f.modelStatus(t, first.Model.ID) != anomaly.ModelStatusRetired {
		t.Fatalf("older candidate = %s / %s", e.Status, f.modelStatus(t, first.Model.ID))
	}
	snap, err := f.env.runtime.Snapshot(context.Background(), f.tenant)
	if err != nil || len(snap.Aliases[promoAlias].Shadows) != 1 || snap.Aliases[promoAlias].Shadows[0].Record.ID != second.Model.ID {
		t.Fatalf("snapshot shadows = %+v %v", snap.Aliases[promoAlias].Shadows, err)
	}
	// Few samples: waiting until max_hours, then inconclusive.
	f.traffic(t, 5, 0)
	if r := f.gate(t); r.Outcomes["waiting"] != 1 {
		t.Fatalf("gate before max_hours = %+v", r)
	}
	f.clock.advance(3 * time.Hour)
	if r := f.gate(t); r.Outcomes[anomaly.CandidateInconclusive] != 1 {
		t.Fatalf("gate after max_hours = %+v", r)
	}
	if e, c := f.evaluation(t, second.Model.ID); e.Status != anomaly.CandidateInconclusive || c.SufficientSample || f.modelStatus(t, second.Model.ID) != anomaly.ModelStatusRetired {
		t.Fatalf("inconclusive = %+v %+v", e, c)
	}
}

// TestIntegrationAnomalyApprovalSupersededByNewerRequest: a newer
// candidate's approval request supersedes an older open one.
func TestIntegrationAnomalyApprovalSupersededByNewerRequest(t *testing.T) {
	f := newPromoFixture(t)
	defer f.env.runtime.Close()
	f.traffic(t, 30, 0)
	rows := f.trainingRows(t)
	first, _ := f.env.submitFenced(t, f.env.svc, f.tenant, f.version.ID, f.build(rows, 1))
	f.traffic(t, 55, 0)
	f.gate(t) // first model -> approval requested
	older, _ := f.evaluation(t, first.Model.ID)
	if older.Status != anomaly.CandidateApprovalRequested {
		t.Fatalf("older = %+v", older)
	}
	second, _ := f.env.submitFenced(t, f.env.svc, f.tenant, f.version.ID, f.build(rows, 2))
	// The candidate awaiting approval keeps scoring next to the newer one.
	snap, _ := f.env.runtime.Snapshot(context.Background(), f.tenant)
	if n := len(snap.Aliases[promoAlias].Shadows); n != 2 {
		t.Fatalf("shadows = %d", n)
	}
	f.traffic(t, 55, 0)
	f.gate(t)
	if e, _ := f.evaluation(t, first.Model.ID); e.Status != anomaly.CandidateSuperseded || f.modelStatus(t, first.Model.ID) != anomaly.ModelStatusRetired {
		t.Fatalf("older after newer request = %s / %s", e.Status, f.modelStatus(t, first.Model.ID))
	}
	approval, err := f.env.svc.GetApproval(approver(f.tenant), f.tenant, older.ApprovalID)
	if err != nil || approval.Status != anomaly.ApprovalStatusSuperseded || approval.DecisionReason != "superseded" {
		t.Fatalf("older approval = %+v %v", approval, err)
	}
	inbox, _ := f.env.svc.ListOpenApprovals(approver(f.tenant), f.tenant)
	if len(inbox) != 1 || inbox[0].ModelID != second.Model.ID || f.openApprovalSignals(t) != 1 {
		t.Fatalf("inbox = %+v", inbox)
	}
}

// TestIntegrationAnomalyTrainingSettingsAndSource covers the settings API
// (partial overrides, optimistic revision, validation, feature-set scope)
// and the alias training source.
func TestIntegrationAnomalyTrainingSettingsAndSource(t *testing.T) {
	f := newPromoFixture(t)
	defer f.env.runtime.Close()
	svc, tenant := f.env.svc, f.tenant
	view, err := svc.GetTrainingSettings(analyst(tenant), tenant, "")
	if err != nil || view.Revision != 1 || view.Effective.Schedule.IntervalHours != 1 || view.Effective.Gate.MinRankCorrelation != 0.9 {
		t.Fatalf("tenant view = %+v %v", view, err)
	}
	stale := int64(0)
	if _, err := svc.PutTrainingSettings(analyst(tenant), tenant, "", PutTrainingSettingsCommand{Overrides: json.RawMessage(`{}`), ExpectedRevision: &stale}); !isAnomalyCode(err, "conflict") {
		t.Fatalf("stale revision = %v", err)
	}
	rev := int64(1)
	for _, bad := range []string{`{"gate":{"min_rank_corelation":0.5}}`, `{"shadow":{"min_samples":10}}`, `[1]`} {
		if _, err := svc.PutTrainingSettings(analyst(tenant), tenant, "", PutTrainingSettingsCommand{Overrides: json.RawMessage(bad), ExpectedRevision: &rev}); !isAnomalyCode(err, "invalid_request") {
			t.Fatalf("settings %s = %v", bad, err)
		}
	}
	setView, err := svc.PutTrainingSettings(analyst(tenant), tenant, f.version.FeatureSetID, PutTrainingSettingsCommand{
		Overrides: json.RawMessage(`{"gate":{"fallback_score_cutoffs":[80]}}`), ExpectedRevision: &stale})
	if err != nil || setView.Scope != "feature_set" || setView.Effective.Schedule.IntervalHours != 1 || len(setView.Effective.Gate.FallbackScoreCutoffs) != 1 {
		t.Fatalf("feature set view = %+v %v", setView, err)
	}
	if _, err := svc.PutTrainingSettings(approver(tenant), tenant, "", PutTrainingSettingsCommand{Overrides: json.RawMessage(`{}`), ExpectedRevision: &rev}); !isForbidden(err) {
		t.Fatalf("settings without write = %v", err)
	}
	// Training source: one alias per feature set.
	if _, err := svc.CreateAlias(analyst(tenant), tenant, CreateAliasCommand{Name: "second_alias", ObjectType: "transactions", FeatureSetID: f.version.FeatureSetID}); !isAnomalyCode(err, "conflict") {
		t.Fatalf("second alias on one feature set = %v", err)
	}
	if _, err := svc.CreateAlias(analyst(tenant), tenant, CreateAliasCommand{Name: "second_alias", ObjectType: "transactions"}); err != nil {
		t.Fatal(err)
	}
	id := f.version.FeatureSetID
	if _, err := svc.SetAliasTrainingSource(analyst(tenant), tenant, "second_alias", AliasTrainingSourceCommand{FeatureSetID: &id}); !isAnomalyCode(err, "conflict") {
		t.Fatalf("taken feature set = %v", err)
	}
	if a, err := svc.SetAliasTrainingSource(analyst(tenant), tenant, promoAlias, AliasTrainingSourceCommand{}); err != nil || a.FeatureSetID != "" {
		t.Fatalf("unbind = %+v %v", a, err)
	}
	if a, err := svc.SetAliasTrainingSource(analyst(tenant), tenant, "second_alias", AliasTrainingSourceCommand{FeatureSetID: &id}); err != nil || a.FeatureSetID != id {
		t.Fatalf("rebind = %+v %v", a, err)
	}
}

// TestIntegrationAnomalyApproximateBackfill: decisions made before a
// version existed are replayed into backfilled vectors (one per request,
// identical to what live logging computes), the next training request is
// approximate, and its artifact must say so.
func TestIntegrationAnomalyApproximateBackfill(t *testing.T) {
	env := newAnomalyEnv(t)
	defer env.runtime.Close()
	ctx, tenant := context.Background(), env.tenant
	if _, err := env.svc.CreateAlias(analyst(tenant), tenant, CreateAliasCommand{Name: promoAlias, ObjectType: "transactions"}); err != nil {
		t.Fatal(err)
	}
	zero := int64(0)
	if _, err := env.svc.PutTrainingSettings(analyst(tenant), tenant, "", PutTrainingSettingsCommand{Overrides: json.RawMessage(promoSettings), ExpectedRevision: &zero}); err != nil {
		t.Fatal(err)
	}
	// Two live scenarios: every request stores two decisions.
	env.seedScenario(t, tenant, promoAlias)
	env.seedScenario(t, tenant, promoAlias)
	svc := env.decisions()
	evaluate := func(fields map[string]any) {
		if _, err := svc.EvaluateAllLiveScenarios(ctx, tenant, DecisionEvaluationRequest{ObjectID: fields["object_id"].(string), ObjectType: "transactions", Fields: fields}); err != nil {
			t.Fatal(err)
		}
	}
	for i := 0; i < 30; i++ {
		f := txn(fmt.Sprintf("tx-b%03d", i), 20+float64(i%9)*4, 8+i%12, []string{"web", "app"}[i%2])
		if i%10 == 0 {
			delete(f, "amount")
		}
		evaluate(f)
	}
	version, _, err := env.svc.CreateFeatureSetVersion(analyst(tenant), tenant, CreateFeatureSetVersionCommand{Name: "payments", ObjectType: "transactions", Features: paymentsFeatures()})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := env.svc.SetAliasTrainingSource(analyst(tenant), tenant, promoAlias, AliasTrainingSourceCommand{FeatureSetID: &version.FeatureSetID}); err != nil {
		t.Fatal(err)
	}
	backfill, err := env.svc.CreateBackfill(analyst(tenant), tenant, version.ID)
	if err != nil || backfill.Status != anomaly.BackfillPending || !backfill.WindowEnd.Equal(version.CreatedAt.UTC().Truncate(time.Microsecond)) {
		t.Fatalf("create backfill = %+v %v", backfill, err)
	}
	if _, err := env.svc.CreateBackfill(analyst(tenant), tenant, version.ID); !isAnomalyCode(err, "conflict") && !isUniqueViolation(err) {
		t.Fatalf("second active backfill = %v", err)
	}
	// Small batches: the runner resumes from its cursor across runs.
	for i := 0; i < 20; i++ {
		report, err := env.svc.RunBackfill(ctx, 7, 2)
		if err != nil {
			t.Fatal(err)
		}
		if report.Status == anomaly.BackfillCompleted || report.BackfillID == "" {
			break
		}
	}
	done, err := env.svc.GetBackfill(analyst(tenant), tenant, backfill.ID)
	if err != nil || done.Status != anomaly.BackfillCompleted || done.RowsWritten != 30 || done.RowsSkipped["duplicate_request"] != 30 || done.DecisionsScanned != 60 {
		t.Fatalf("backfill = %+v %v", done, err)
	}
	var backfilled int
	if err := env.pool.QueryRow(ctx, `SELECT count(*) FROM core.anomaly_feature_log_v1 WHERE tenant_id=$1 AND feature_set_version_id=$2 AND backfilled`,
		tenant, version.ID).Scan(&backfilled); err != nil || backfilled != 30 {
		t.Fatalf("backfilled rows = %d %v", backfilled, err)
	}
	// A replayed vector equals the live vector of the same fields.
	same := txn("tx-b003", 20+3*4, 8+3, "app")
	evaluate(same)
	var replayed, live []*float64
	if err := env.pool.QueryRow(ctx, `SELECT feature_values FROM core.anomaly_feature_log WHERE tenant_id=$1 AND feature_set_version_id=$2 AND object_id='tx-b003' AND backfilled`,
		tenant, version.ID).Scan(&replayed); err != nil {
		t.Fatal(err)
	}
	if err := env.pool.QueryRow(ctx, `SELECT feature_values FROM core.anomaly_feature_log WHERE tenant_id=$1 AND feature_set_version_id=$2 AND object_id='tx-b003' AND NOT backfilled`,
		tenant, version.ID).Scan(&live); err != nil {
		t.Fatal(err)
	}
	if len(replayed) != len(live) {
		t.Fatalf("replayed %v live %v", replayed, live)
	}
	for i := range live {
		if (live[i] == nil) != (replayed[i] == nil) || (live[i] != nil && *live[i] != *replayed[i]) {
			t.Fatalf("feature %d: replayed %v live %v", i, replayed[i], live[i])
		}
	}

	// The next training request covers backfilled rows: approximate.
	if _, err := env.svc.RunTrainingSchedule(ctx); err != nil {
		t.Fatal(err)
	}
	claim, found, err := env.svc.ClaimTrainingRequest(trainerCtx(tenant), tenant, ClaimTrainingCommand{WorkerID: "trainer"})
	if err != nil || !found || !claim.Request.Approximate || !claim.Request.FirstModel {
		t.Fatalf("claim = %+v %v %v", claim.Request, found, err)
	}
	var rows [][]float64
	for _, r := range env.readTrainerView(t, tenant, version.ID) {
		x, _ := expand(version.Features, r.values)
		rows = append(rows, x)
	}
	raw, artifact := anomalytest.Build(version.ID, version.ContentHash, anomaly.Inputs(version.Features), rows,
		anomalytest.Options{Trees: 20, SampleSize: 16, Seed: 5, MaxMissingInputs: 1, AllowMissing: map[int]bool{0: true}})
	submit := func(body []byte) (SubmitModelResult, error) {
		return env.svc.SubmitModel(trainerCtx(tenant), tenant, SubmitModelCommand{SubmissionID: uuid.NewString(), FeatureSetVersionID: version.ID,
			Checksum: anomaly.Checksum(body), TrainingRequestID: claim.Request.ID, LeaseToken: claim.Request.ClaimToken, Artifact: body})
	}
	if _, err := submit(raw); !isAnomalyCode(err, "invalid_request") {
		t.Fatalf("non-approximate artifact for an approximate request = %v", err)
	}
	artifact.Training.Approximate = true
	marked, _ := json.Marshal(artifact)
	res, err := submit(marked)
	if err != nil || !res.Model.Approximate || res.Model.Status != anomaly.ModelStatusShadow {
		t.Fatalf("approximate submission = %+v %v", res.Model, err)
	}
}

func isUniqueViolation(err error) bool {
	return err != nil && strings.Contains(err.Error(), "23505")
}
