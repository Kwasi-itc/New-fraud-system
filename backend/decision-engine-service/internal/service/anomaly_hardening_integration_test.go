package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"

	"github.com/google/uuid"

	"github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/domain/anomaly"
	"github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/ports"
	storepostgres "github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/store/postgres"
)

// Hardening of the anomaly plumbing and training protocol. Each test runs on
// its own disposable database.

// injectFeatureLogFailure makes every feature-log insert for an object id
// starting with "fail-" raise (a row trigger on the partitioned parent,
// installed only in the disposable test database).
func injectFeatureLogFailure(t *testing.T, env *anomalyEnv) {
	t.Helper()
	execOrFatal(t, env.pool, `CREATE FUNCTION core.test_fail_feature_log() RETURNS trigger LANGUAGE plpgsql AS $$
		BEGIN
		  IF NEW.object_id LIKE 'fail-%' THEN RAISE EXCEPTION 'injected feature-log failure'; END IF;
		  RETURN NEW;
		END $$`)
	execOrFatal(t, env.pool, `CREATE TRIGGER test_fail_feature_log BEFORE INSERT ON core.anomaly_feature_log
		FOR EACH ROW EXECUTE FUNCTION core.test_fail_feature_log()`)
}

func storedLineage(t *testing.T, env *anomalyEnv, tenant, decisionID string) anomaly.Lineage {
	t.Helper()
	stored, err := storepostgres.NewDecisionRepository(env.pool).GetByID(context.Background(), tenant, decisionID)
	if err != nil {
		t.Fatal(err)
	}
	var l anomaly.Lineage
	if err := json.Unmarshal(stored.AnomalyLineage, &l); err != nil {
		t.Fatal(err)
	}
	return l
}

// TestIntegrationAnomalyFeatureLogWriteFailureNeverFailsDecision: a failing
// feature-log insert used to fail the decision transaction. Now the insert
// runs under a savepoint: the decisions of the request commit with every
// other write, their lineage says feature_log_write_failed, no vector is
// stored, a signal is raised and the counters move. The next request on the
// same pool logs normally, and concurrent failing and succeeding requests
// each end consistently.
func TestIntegrationAnomalyFeatureLogWriteFailureNeverFailsDecision(t *testing.T) {
	env := newAnomalyEnv(t)
	defer env.runtime.Close()
	ctx, tenant := context.Background(), env.tenant
	version, _, err := env.svc.CreateFeatureSetVersion(analyst(tenant), tenant, CreateFeatureSetVersionCommand{Name: "payments", ObjectType: "transactions", Features: paymentsFeatures()})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := env.svc.CreateAlias(analyst(tenant), tenant, CreateAliasCommand{Name: "payments_anomaly", ObjectType: "transactions"}); err != nil {
		t.Fatal(err)
	}
	// Two live scenarios: the request stores two decisions in one
	// transaction; the first carries the vector, the second references it.
	env.seedScenario(t, tenant, "payments_anomaly")
	env.seedScenario(t, tenant, "payments_anomaly")
	injectFeatureLogFailure(t, env)
	svc := env.decisions()
	before := env.runtime.Metrics()

	result, err := svc.EvaluateAllLiveScenarios(ctx, tenant, DecisionEvaluationRequest{ObjectID: "fail-001", ObjectType: "transactions", Fields: txn("fail-001", 5, 5, "web")})
	if err != nil {
		t.Fatalf("defect: a feature-log insert failure failed the decision: %v", err)
	}
	if len(result.Results) != 2 {
		t.Fatalf("results = %+v", result)
	}
	for _, r := range result.Results {
		l := storedLineage(t, env, tenant, r.Decision.ID)
		if len(l.FeatureSets) != 1 || l.FeatureSets[0].LogDecisionID != "" || l.FeatureSets[0].NotLoggedReason != anomaly.NotLoggedFeatureLogWriteFailed ||
			l.FeatureSets[0].FeatureSetVersionID != version.ID {
			t.Fatalf("lineage of %s = %+v", r.Decision.ID, l)
		}
		execs, err := storepostgres.NewRuleExecutionRepository(env.pool).ListByDecision(ctx, tenant, r.Decision.ID)
		if err != nil || len(execs) != 1 {
			t.Fatalf("rule executions of %s = %d %v (the decision's other writes must commit)", r.Decision.ID, len(execs), err)
		}
	}
	var vectors int
	if err := env.pool.QueryRow(ctx, `SELECT count(*) FROM core.anomaly_feature_log WHERE tenant_id=$1`, tenant).Scan(&vectors); err != nil || vectors != 0 {
		t.Fatalf("vectors after a failed insert = %d %v", vectors, err)
	}
	env.runtime.FlushSignals()
	signals, _, err := env.svc.ListSignals(analyst(tenant), tenant, true, ports.AnomalyPage{})
	if err != nil || !hasSignal(signals, anomaly.SignalFeatureLogWriteFailed, version.ID, "rev-1") {
		t.Fatalf("signals = %+v %v", signals, err)
	}
	after := env.runtime.Metrics()
	if after.FeatureLogRowsFailed-before.FeatureLogRowsFailed != 1 || after.FeatureLogRowsWritten != before.FeatureLogRowsWritten ||
		after.FeatureLogRowsSkipped[anomaly.NotLoggedFeatureLogWriteFailed]-before.FeatureLogRowsSkipped[anomaly.NotLoggedFeatureLogWriteFailed] != 1 {
		t.Fatalf("metrics: failed %d->%d written %d->%d skipped %v", before.FeatureLogRowsFailed, after.FeatureLogRowsFailed,
			before.FeatureLogRowsWritten, after.FeatureLogRowsWritten, after.FeatureLogRowsSkipped)
	}

	// The next request logs normally (the savepoint left nothing behind).
	ok, err := svc.EvaluateAllLiveScenarios(ctx, tenant, DecisionEvaluationRequest{ObjectID: "tx-ok-001", ObjectType: "transactions", Fields: txn("tx-ok-001", 5, 5, "web")})
	if err != nil {
		t.Fatal(err)
	}
	if l := storedLineage(t, env, tenant, ok.Results[1].Decision.ID); l.FeatureSets[0].LogDecisionID != ok.Results[0].Decision.ID &&
		l.FeatureSets[0].LogDecisionID != ok.Results[1].Decision.ID {
		t.Fatalf("lineage after recovery = %+v", l)
	}
	if m := env.runtime.Metrics(); m.FeatureLogRowsWritten-after.FeatureLogRowsWritten != 1 {
		t.Fatalf("written = %d", m.FeatureLogRowsWritten-after.FeatureLogRowsWritten)
	}

	// Concurrency: interleaved failing and succeeding requests on the pool.
	const n = 24
	var wg sync.WaitGroup
	errs := make([]error, n)
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			id := fmt.Sprintf("tx-c%03d", i)
			if i%2 == 0 {
				id = fmt.Sprintf("fail-c%03d", i)
			}
			_, errs[i] = svc.EvaluateAllLiveScenarios(ctx, tenant, DecisionEvaluationRequest{ObjectID: id, ObjectType: "transactions", Fields: txn(id, 5, 5, "web")})
		}(i)
	}
	wg.Wait()
	for i, err := range errs {
		if err != nil {
			t.Fatalf("concurrent request %d failed: %v", i, err)
		}
	}
	var decisions, logged, failedLogged int
	if err := env.pool.QueryRow(ctx, `SELECT
		(SELECT count(*) FROM core.decisions WHERE tenant_id=$1 AND object_id LIKE '%c0%'),
		(SELECT count(*) FROM core.anomaly_feature_log WHERE tenant_id=$1 AND object_id LIKE 'tx-c%'),
		(SELECT count(*) FROM core.anomaly_feature_log WHERE tenant_id=$1 AND object_id LIKE 'fail-c%')`, tenant).Scan(&decisions, &logged, &failedLogged); err != nil {
		t.Fatal(err)
	}
	if decisions != 2*n || logged != n/2 || failedLogged != 0 {
		t.Fatalf("concurrent: decisions %d (want %d), vectors %d (want %d), vectors of failed inserts %d", decisions, 2*n, logged, n/2, failedLogged)
	}
}

// TestIntegrationAnomalyFeatureLogSavepointKeepsDecisionAtomicity: the
// savepoint does not weaken atomicity the other way round: a decision
// transaction that rolls back after a successful feature-log insert leaves
// no vector.
func TestIntegrationAnomalyFeatureLogSavepointKeepsDecisionAtomicity(t *testing.T) {
	env := newAnomalyEnv(t)
	defer env.runtime.Close()
	ctx, tenant := context.Background(), env.tenant
	if _, _, err := env.svc.CreateFeatureSetVersion(analyst(tenant), tenant, CreateFeatureSetVersionCommand{Name: "payments", ObjectType: "transactions", Features: paymentsFeatures()}); err != nil {
		t.Fatal(err)
	}
	if _, err := env.svc.CreateAlias(analyst(tenant), tenant, CreateAliasCommand{Name: "payments_anomaly", ObjectType: "transactions"}); err != nil {
		t.Fatal(err)
	}
	env.seedScenario(t, tenant, "payments_anomaly")
	// The decision row insert itself fails after the vector was written.
	execOrFatal(t, env.pool, `CREATE FUNCTION core.test_fail_decision() RETURNS trigger LANGUAGE plpgsql AS $$
		BEGIN
		  IF NEW.object_id = 'tx-dfail' THEN RAISE EXCEPTION 'injected decision failure'; END IF;
		  RETURN NEW;
		END $$`)
	execOrFatal(t, env.pool, `CREATE TRIGGER test_fail_decision BEFORE INSERT ON core.decisions FOR EACH ROW EXECUTE FUNCTION core.test_fail_decision()`)
	before := env.runtime.Metrics()
	if _, err := env.decisions().EvaluateAllLiveScenarios(ctx, tenant, DecisionEvaluationRequest{ObjectID: "tx-dfail", ObjectType: "transactions",
		Fields: txn("tx-dfail", 5, 5, "web")}); err == nil {
		t.Fatal("the injected decision failure did not fail the decision")
	}
	var decisions, vectors int
	if err := env.pool.QueryRow(ctx, `SELECT (SELECT count(*) FROM core.decisions WHERE tenant_id=$1), (SELECT count(*) FROM core.anomaly_feature_log WHERE tenant_id=$1)`,
		tenant).Scan(&decisions, &vectors); err != nil {
		t.Fatal(err)
	}
	if decisions != 0 || vectors != 0 {
		t.Fatalf("rolled back decision left %d decisions and %d vectors", decisions, vectors)
	}
	if m := env.runtime.Metrics(); m.FeatureLogRowsWritten != before.FeatureLogRowsWritten || m.FeatureLogRowsFailed != before.FeatureLogRowsFailed {
		t.Fatalf("a rolled-back vector was counted: %+v", m)
	}
}

// --- training settings conflicts ----------------------------------------------------

func settingsConflictOf(t *testing.T, err error) *anomaly.SettingsConflictError {
	t.Helper()
	var c *anomaly.SettingsConflictError
	if !errors.As(err, &c) || !isAnomalyCode(err, anomaly.CodeTrainingSettingsConflict) {
		t.Fatalf("want training_settings_conflict, got %v", err)
	}
	return c
}

func (f *promoFixture) putSettings(t *testing.T, tenant, featureSetID, doc string) error {
	t.Helper()
	view, err := f.env.svc.GetTrainingSettings(analyst(tenant), tenant, featureSetID)
	if err != nil {
		t.Fatal(err)
	}
	rev := view.Revision
	_, err = f.env.svc.PutTrainingSettings(analyst(tenant), tenant, featureSetID, PutTrainingSettingsCommand{Overrides: json.RawMessage(doc), ExpectedRevision: &rev})
	return err
}

// TestIntegrationAnomalyTrainingSettingsConflicts: a settings write that is
// valid on its own but would make a combined scope invalid is refused with
// training_settings_conflict naming the scope and keys; a feature-set
// document is judged on top of the tenant override (not the defaults); the
// tenant check pages through every feature-set override; rows that were
// already invalid do not block a write; other tenants' rows never count.
func TestIntegrationAnomalyTrainingSettingsConflicts(t *testing.T) {
	f := newPromoFixture(t)
	defer f.env.runtime.Close()
	ctx, svc, tenant := context.Background(), f.env.svc, f.tenant
	setA := f.version.FeatureSetID
	vB, _, err := svc.CreateFeatureSetVersion(analyst(tenant), tenant, CreateFeatureSetVersionCommand{Name: "refunds", ObjectType: "transactions", Features: paymentsFeatures()})
	if err != nil {
		t.Fatal(err)
	}
	setB := vB.FeatureSetID

	// Tenant isolation: another tenant's conflicting feature-set override
	// does not count.
	other := uuid.NewString()
	f.env.seedTenant(t, other)
	vOther, _, err := svc.CreateFeatureSetVersion(analyst(other), other, CreateFeatureSetVersionCommand{Name: "payments", ObjectType: "transactions", Features: paymentsFeatures()})
	if err != nil {
		t.Fatal(err)
	}
	if err := f.putSettings(t, other, vOther.FeatureSetID, `{"training":{"min_rows":5000}}`); err != nil {
		t.Fatal(err)
	}
	if err := f.putSettings(t, tenant, "", `{"training":{"min_rows":16,"max_rows":1000}}`); err != nil {
		t.Fatalf("tenant write with only another tenant's conflicting row = %v", err)
	}
	if err := f.putSettings(t, tenant, "", promoSettings); err != nil {
		t.Fatal(err)
	}

	// A tenant write conflicting with a feature-set override.
	if err := f.putSettings(t, tenant, setA, `{"training":{"min_rows":5000}}`); err != nil {
		t.Fatal(err)
	}
	before, _ := svc.GetTrainingSettings(analyst(tenant), tenant, "")
	conflict := settingsConflictOf(t, f.putSettings(t, tenant, "", `{"training":{"min_rows":16,"max_rows":1000}}`))
	if len(conflict.Conflicts) != 1 || conflict.Truncated {
		t.Fatalf("conflicts = %+v", conflict)
	}
	c := conflict.Conflicts[0]
	if c.Scope != "feature_set" || c.FeatureSetID != setA || c.FeatureSetName != "payments" || len(c.Keys) != 1 || c.Keys[0] != "training.max_rows" ||
		!strings.Contains(c.Message, "training.max_rows") || !strings.Contains(c.Message, "payments") {
		t.Fatalf("conflict = %+v", c)
	}
	if after, _ := svc.GetTrainingSettings(analyst(tenant), tenant, ""); after.Revision != before.Revision {
		t.Fatalf("refused write changed the tenant override: revision %d -> %d", before.Revision, after.Revision)
	}

	// A feature-set document invalid on the defaults alone (max_rows 500 <
	// default min_rows 1000) is valid on the tenant override (min_rows 16).
	if err := f.putSettings(t, tenant, setB, `{"training":{"max_rows":500}}`); err != nil {
		t.Fatalf("feature-set override valid on the tenant override = %v", err)
	}
	// Invalid on both: invalid_request, as before.
	if err := f.putSettings(t, tenant, setB, `{"training":{"max_rows":5}}`); !isAnomalyCode(err, "invalid_request") {
		t.Fatalf("feature-set override invalid on its own = %v", err)
	}

	// A feature-set write conflicting with the tenant override.
	if err := f.putSettings(t, tenant, setB, `{}`); err != nil {
		t.Fatal(err)
	}
	if err := f.putSettings(t, tenant, "", `{"training":{"min_rows":4000}}`); err != nil {
		t.Fatal(err)
	}
	conflict = settingsConflictOf(t, f.putSettings(t, tenant, setB, `{"training":{"max_rows":2000}}`))
	if len(conflict.Conflicts) != 1 || conflict.Conflicts[0].Scope != "tenant" || conflict.Conflicts[0].FeatureSetID != "" ||
		len(conflict.Conflicts[0].Keys) != 1 || conflict.Conflicts[0].Keys[0] != "training.max_rows" {
		t.Fatalf("feature-set conflict = %+v", conflict.Conflicts)
	}

	// A row already invalid (stored before this check) is reported as
	// effective_error and does not block an unrelated tenant write.
	execOrFatal(t, f.env.pool, `UPDATE core.anomaly_training_settings SET settings = '{"training":{"max_rows":100}}' WHERE tenant_id = $1 AND feature_set_id = $2`, tenant, setA)
	if v, _ := svc.GetTrainingSettings(analyst(tenant), tenant, setA); !strings.Contains(v.EffectiveError, "training.max_rows") {
		t.Fatalf("effective_error of a pre-existing invalid row = %q", v.EffectiveError)
	}
	if err := f.putSettings(t, tenant, "", `{"training":{"min_rows":3000}}`); err != nil {
		t.Fatalf("tenant write with a pre-existing invalid feature-set row = %v", err)
	}
	if v, _ := svc.GetTrainingSettings(analyst(tenant), tenant, setA); v.EffectiveError == "" {
		t.Fatal("the pre-existing invalid row lost its effective_error")
	}
	execOrFatal(t, f.env.pool, `UPDATE core.anomaly_training_settings SET settings = '{}' WHERE tenant_id = $1 AND feature_set_id = $2`, tenant, setA)

	// Paging and the report bound: 250 more feature sets with overrides; the
	// 25 with the highest ids conflict (all beyond the first page of 200).
	execOrFatal(t, f.env.pool, `INSERT INTO core.anomaly_feature_sets (tenant_id, id, name, object_type, latest_version, created_at, created_by)
		SELECT $1, gen_random_uuid(), 'bulk_' || n, 'transactions', 0, now(), 'test' FROM generate_series(1, 250) n`, tenant)
	execOrFatal(t, f.env.pool, `INSERT INTO core.anomaly_training_settings (tenant_id, id, feature_set_id, settings, revision, updated_at, updated_by)
		SELECT s.tenant_id, gen_random_uuid(), s.id,
		       CASE WHEN row_number() OVER (ORDER BY s.id DESC) <= 25 THEN '{"training":{"min_rows":5000}}' ELSE '{}' END::jsonb, 1, now(), 'test'
		FROM core.anomaly_feature_sets s WHERE s.tenant_id = $1 AND s.name LIKE 'bulk_%'`, tenant)
	var lastPageIDs []string
	rows, err := f.env.pool.Query(ctx, `SELECT feature_set_id::text FROM core.anomaly_training_settings WHERE tenant_id = $1 AND feature_set_id IS NOT NULL
		ORDER BY feature_set_id OFFSET 200`, tenant)
	if err != nil {
		t.Fatal(err)
	}
	for rows.Next() {
		var id string
		_ = rows.Scan(&id)
		lastPageIDs = append(lastPageIDs, id)
	}
	rows.Close()
	conflict = settingsConflictOf(t, f.putSettings(t, tenant, "", `{"training":{"min_rows":16,"max_rows":1000}}`))
	if len(conflict.Conflicts) != anomaly.MaxReportedSettingsConflicts || !conflict.Truncated {
		t.Fatalf("bounded report = %d conflicts, truncated %v", len(conflict.Conflicts), conflict.Truncated)
	}
	beyondFirstPage := 0
	for _, c := range conflict.Conflicts {
		if c.Scope != "feature_set" || !strings.HasPrefix(c.FeatureSetName, "bulk_") {
			t.Fatalf("unexpected conflict %+v", c)
		}
		for _, id := range lastPageIDs {
			if id == c.FeatureSetID {
				beyondFirstPage++
			}
		}
	}
	if beyondFirstPage == 0 {
		t.Fatal("the check did not read past the first page of feature-set overrides")
	}
}

// TestIntegrationAnomalyTrainingSettingsConcurrentWritesStayValid: a tenant
// write and a feature-set write that are each valid but invalid together
// race; the settings lock lets exactly one commit, so the stored
// combination is always valid.
func TestIntegrationAnomalyTrainingSettingsConcurrentWritesStayValid(t *testing.T) {
	f := newPromoFixture(t)
	defer f.env.runtime.Close()
	svc, tenant, set := f.env.svc, f.tenant, f.version.FeatureSetID
	outcomes := map[string]int{}
	for round := 0; round < 20; round++ {
		if err := f.putSettings(t, tenant, set, `{}`); err != nil {
			t.Fatal(err)
		}
		if err := f.putSettings(t, tenant, "", `{}`); err != nil {
			t.Fatal(err)
		}
		tenantView, _ := svc.GetTrainingSettings(analyst(tenant), tenant, "")
		setView, _ := svc.GetTrainingSettings(analyst(tenant), tenant, set)
		tenantRev, setRev := tenantView.Revision, setView.Revision
		var wg sync.WaitGroup
		var tenantErr, setErr error
		start := make(chan struct{})
		wg.Add(2)
		go func() {
			defer wg.Done()
			<-start
			_, tenantErr = svc.PutTrainingSettings(analyst(tenant), tenant, "", PutTrainingSettingsCommand{
				Overrides: json.RawMessage(`{"training":{"max_rows":6000}}`), ExpectedRevision: &tenantRev})
		}()
		go func() {
			defer wg.Done()
			<-start
			_, setErr = svc.PutTrainingSettings(analyst(tenant), tenant, set, PutTrainingSettingsCommand{
				Overrides: json.RawMessage(`{"training":{"min_rows":7000}}`), ExpectedRevision: &setRev})
		}()
		close(start)
		wg.Wait()
		switch {
		case tenantErr == nil && isAnomalyCode(setErr, anomaly.CodeTrainingSettingsConflict):
			outcomes["tenant first"]++
		case setErr == nil && isAnomalyCode(tenantErr, anomaly.CodeTrainingSettingsConflict):
			outcomes["feature set first"]++
		default:
			t.Fatalf("round %d: tenant=%v feature set=%v (exactly one must commit)", round, tenantErr, setErr)
		}
		if v, err := svc.GetTrainingSettings(analyst(tenant), tenant, set); err != nil || v.EffectiveError != "" {
			t.Fatalf("round %d: stored combination invalid: %q %v", round, v.EffectiveError, err)
		}
	}
	t.Logf("concurrent settings writes: %v", outcomes)
}

// --- approval names and shadow state ------------------------------------------------

// TestIntegrationAnomalyApprovalNamesAndShadowState: approvals carry the
// alias, object type and feature-set names (inbox, alias list, single read;
// tenant-scoped), and an accepted model that never entered shadow is
// explicit on the model and on its succeeded training request, with a
// model_not_shadowing signal.
func TestIntegrationAnomalyApprovalNamesAndShadowState(t *testing.T) {
	f := newPromoFixture(t)
	defer f.env.runtime.Close()
	svc, tenant := f.env.svc, f.tenant
	f.traffic(t, 30, 0)
	f.schedule(t)
	first, _ := f.trainAndSubmit(t, f.build(f.trainingRows(t), 1))
	if m, err := svc.GetModel(analyst(tenant), tenant, first.ID); err != nil {
		t.Fatal(err)
	} else if state, reason := m.ShadowState(); state != anomaly.ShadowStateShadowing || reason != "" {
		t.Fatalf("shadow model state = %q %q", state, reason)
	}
	f.traffic(t, 60, 10)
	if r := f.gate(t); r.Outcomes[anomaly.CandidateApprovalRequested] != 1 {
		t.Fatalf("gate = %+v", r)
	}
	check := func(label string, a anomaly.Approval) {
		t.Helper()
		if a.AliasName != promoAlias || a.ObjectType != "transactions" || a.FeatureSetID != f.version.FeatureSetID || a.FeatureSetName != "payments" ||
			a.FeatureSetVersionID != f.version.ID || a.FeatureSetVersion != f.version.Version {
			t.Fatalf("%s approval names = %+v", label, a)
		}
	}
	inbox, err := svc.ListOpenApprovals(approver(tenant), tenant)
	if err != nil || len(inbox) != 1 {
		t.Fatalf("inbox = %+v %v", inbox, err)
	}
	check("inbox", inbox[0])
	single, err := svc.GetApproval(approver(tenant), tenant, inbox[0].ID)
	if err != nil {
		t.Fatal(err)
	}
	check("single", single)
	list, _, err := svc.ListAliasApprovals(approver(tenant), tenant, promoAlias, ports.AnomalyPage{})
	if err != nil || len(list) != 1 {
		t.Fatalf("alias approvals = %+v %v", list, err)
	}
	check("alias list", list[0])
	// Tenant isolation.
	other := uuid.NewString()
	f.env.seedTenant(t, other)
	if otherInbox, err := svc.ListOpenApprovals(approver(other), other); err != nil || len(otherInbox) != 0 {
		t.Fatalf("other tenant's inbox = %+v %v", otherInbox, err)
	}
	if _, err := svc.GetApproval(approver(other), other, inbox[0].ID); !isAnomalyCode(err, "not_found") {
		t.Fatalf("cross-tenant approval read = %v", err)
	}

	// No alias trains the feature set: the accepted model is stored trained,
	// the request still succeeds, and both say not_shadowing.
	if _, err := svc.SetAliasTrainingSource(analyst(tenant), tenant, promoAlias, AliasTrainingSourceCommand{}); err != nil {
		t.Fatal(err)
	}
	requestID, token := f.env.openClaim(t, tenant, f.version.ID)
	raw := f.build(f.trainingRows(t), 2)
	submission := uuid.NewString()
	res, err := svc.SubmitModel(trainerCtx(tenant), tenant, SubmitModelCommand{SubmissionID: submission, FeatureSetVersionID: f.version.ID,
		Checksum: anomaly.Checksum(raw), TrainingRequestID: requestID, LeaseToken: token, Artifact: raw})
	if err != nil || !res.Model.Accepted() || res.Model.Status != anomaly.ModelStatusTrained || res.Model.ShadowSkipReason != anomaly.ShadowSkipNoAlias {
		t.Fatalf("submission without a training alias = %+v %v", res.Model, err)
	}
	done, err := svc.CompleteTrainingRequest(trainerCtx(tenant), tenant, requestID, CompleteTrainingCommand{LeaseToken: token,
		Outcome: anomaly.TrainingOutcomeSucceeded, SubmissionID: submission})
	if err != nil || done.Status != anomaly.TrainingRequestCompleted {
		t.Fatalf("complete = %+v %v", done, err)
	}
	req, err := svc.GetTrainingRequest(analyst(tenant), tenant, requestID)
	if err != nil || req.ResultShadowState != anomaly.ShadowStateNotShadowing || req.ResultShadowReason != anomaly.ShadowSkipNoAlias {
		t.Fatalf("training request shadow state = %q %q %v", req.ResultShadowState, req.ResultShadowReason, err)
	}
	reqs, _, err := svc.ListTrainingRequests(analyst(tenant), tenant, f.version.ID, ports.AnomalyPage{})
	if err != nil || len(reqs) == 0 || reqs[0].ID != requestID || reqs[0].ResultShadowState != anomaly.ShadowStateNotShadowing {
		t.Fatalf("listed training requests = %+v %v", reqs, err)
	}
	m, err := svc.GetModel(analyst(tenant), tenant, res.Model.ID)
	if err != nil {
		t.Fatal(err)
	}
	if state, reason := m.ShadowState(); state != anomaly.ShadowStateNotShadowing || reason != anomaly.ShadowSkipNoAlias {
		t.Fatalf("model shadow state = %q %q", state, reason)
	}
	f.env.runtime.FlushSignals()
	signals, _, _ := svc.ListSignals(analyst(tenant), tenant, true, ports.AnomalyPage{})
	if !hasSignal(signals, anomaly.SignalModelNotShadowing, res.Model.ID, "") {
		t.Fatalf("signals = %+v", signals)
	}
	if n := f.env.runtime.Metrics().Training.ModelsNotShadowing[anomaly.ShadowSkipNoAlias]; n != 1 {
		t.Fatalf("models_not_shadowing counter = %d", n)
	}
	// A model stored before the reason was recorded reads not_recorded.
	execOrFatal(t, f.env.pool, `ALTER TABLE core.anomaly_models DISABLE TRIGGER USER`)
	execOrFatal(t, f.env.pool, `UPDATE core.anomaly_models SET shadow_skip_reason = NULL WHERE tenant_id = $1 AND id = $2`, tenant, res.Model.ID)
	execOrFatal(t, f.env.pool, `ALTER TABLE core.anomaly_models ENABLE TRIGGER USER`)
	if req, _ := svc.GetTrainingRequest(analyst(tenant), tenant, requestID); req.ResultShadowState != anomaly.ShadowStateNotShadowing ||
		req.ResultShadowReason != anomaly.ShadowSkipNotRecorded {
		t.Fatalf("legacy model state = %q %q", req.ResultShadowState, req.ResultShadowReason)
	}
}
