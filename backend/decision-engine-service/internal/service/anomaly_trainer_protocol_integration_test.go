package service

import (
	"context"
	"encoding/json"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/domain/anomaly"
	"github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/domain/anomaly/anomalytest"
)

// Trainer protocol fences (lease rules for heartbeat, submit and complete;
// one accepted model per training request; distinct error codes). Each test
// runs on its own disposable database.

func (f *promoFixture) submitFor(t *testing.T, svc AnomalyRegistryService, a TrainingAssignment, token, submission string, raw []byte) (SubmitModelResult, error) {
	t.Helper()
	return svc.SubmitModel(trainerCtx(f.tenant), f.tenant, SubmitModelCommand{SubmissionID: submission, FeatureSetVersionID: f.version.ID,
		Checksum: anomaly.Checksum(raw), TrainingRequestID: a.Request.ID, LeaseToken: token, Artifact: raw})
}

// parityFailing builds an artifact whose first parity vector is off by 5
// score points: the engine stores it as rejected.
func (f *promoFixture) parityFailing(t *testing.T, seed int64) []byte {
	t.Helper()
	_, doc := anomalytest.Build(f.version.ID, f.version.ContentHash, anomaly.Inputs(f.version.Features), f.trainingRows(t),
		anomalytest.Options{Trees: 10, SampleSize: 16, Seed: seed, MaxMissingInputs: 1, AllowMissing: map[int]bool{0: true}})
	doc.Parity.Vectors[0].Score += 5
	raw, err := json.Marshal(doc)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func (f *promoFixture) modelsOfRequest(t *testing.T, requestID string) int {
	t.Helper()
	var n int
	if err := f.env.pool.QueryRow(context.Background(), `SELECT count(*) FROM core.anomaly_models WHERE tenant_id=$1 AND training_request_id=$2`,
		f.tenant, requestID).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// expireLease moves a request's lease d into the past by shifting its
// stored lease timestamps: leases are judged by the database clock, so
// tests expire them in the database instead of advancing a Go clock.
func (f *promoFixture) expireLease(t *testing.T, requestID string, d time.Duration) {
	t.Helper()
	tag, err := f.env.pool.Exec(context.Background(), `UPDATE core.anomaly_training_requests
		SET claimed_at = claimed_at - make_interval(secs => $3), claim_expires_at = claim_expires_at - make_interval(secs => $3),
		    heartbeat_at = heartbeat_at - make_interval(secs => $3)
		WHERE tenant_id = $1 AND id = $2 AND status = 'claimed'`, f.tenant, requestID, d.Seconds())
	if err != nil || tag.RowsAffected() != 1 {
		t.Fatalf("expire the lease of %s: %v (%d rows)", requestID, err, tag.RowsAffected())
	}
}

func (f *promoFixture) modelsOfTenant(t *testing.T) int {
	t.Helper()
	var n int
	if err := f.env.pool.QueryRow(context.Background(), `SELECT count(*) FROM core.anomaly_models WHERE tenant_id=$1`, f.tenant).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func submissionOf(err error) (anomaly.ModelRecord, bool) {
	var e *SubmissionStateError
	if errors.As(err, &e) {
		return e.Submission, true
	}
	return anomaly.ModelRecord{}, false
}

// TestIntegrationAnomalySubmitFencedByLease reproduces defect 1 (a trainer
// whose lease was reclaimed could still submit, and its model entered
// shadow) and pins the lease rules for heartbeat, submit and complete,
// including an expired lease that no reclaim has touched yet.
func TestIntegrationAnomalySubmitFencedByLease(t *testing.T) {
	f := newPromoFixture(t)
	defer f.env.runtime.Close()
	svc, tenant := f.env.svc, f.tenant
	f.traffic(t, 30, 0)
	f.schedule(t)
	a, ok := f.claim(t, trainerCtx(tenant), "trainer-a", 60)
	if !ok {
		t.Fatal("nothing to claim")
	}
	raw := f.build(f.trainingRows(t), 1)

	// A submission for a training request must carry the lease token.
	if _, err := f.submitFor(t, svc, a, "", uuid.NewString(), raw); !isAnomalyCode(err, "invalid_request") {
		t.Fatalf("submission without a lease token = %v", err)
	}
	if _, err := svc.SubmitModel(trainerCtx(tenant), tenant, SubmitModelCommand{SubmissionID: uuid.NewString(), FeatureSetVersionID: f.version.ID,
		Checksum: anomaly.Checksum(raw), LeaseToken: a.Request.ClaimToken, Artifact: raw}); !isAnomalyCode(err, "invalid_request") {
		t.Fatalf("lease token without a training request = %v", err)
	}
	// Defect: an unsolicited submission (no training request at all) used to
	// be stored and enter shadow. Every model now answers a claimed request.
	if _, err := svc.SubmitModel(trainerCtx(tenant), tenant, SubmitModelCommand{SubmissionID: uuid.NewString(), FeatureSetVersionID: f.version.ID,
		Checksum: anomaly.Checksum(raw), Artifact: raw}); !isAnomalyCode(err, "invalid_request") {
		t.Fatalf("unsolicited submission = %v", err)
	}
	if n := f.modelsOfTenant(t); n != 0 {
		t.Fatalf("refused submissions stored %d models", n)
	}
	if _, err := f.submitFor(t, svc, a, uuid.NewString(), uuid.NewString(), raw); !isAnomalyCode(err, anomaly.CodeLeaseLost) {
		t.Fatalf("submission with a foreign token = %v", err)
	}

	// Trainer A's lease expires; trainer B reclaims and claims (attempt 2).
	f.expireLease(t, a.Request.ID, 2*time.Minute)
	b, ok := f.claim(t, trainerCtx(tenant), "trainer-b", 0)
	if !ok || b.Request.ID != a.Request.ID || b.Request.Attempts != 2 {
		t.Fatalf("reclaim = %+v %v", b.Request, ok)
	}
	// Defect 1: A's submission after the reclaim was 201 and entered shadow.
	if _, err := f.submitFor(t, svc, a, a.Request.ClaimToken, uuid.NewString(), raw); !isAnomalyCode(err, anomaly.CodeLeaseLost) {
		t.Fatalf("stale trainer A's submission = %v, want lease_lost", err)
	}
	if n := f.modelsOfRequest(t, a.Request.ID); n != 0 {
		t.Fatalf("stale submission stored %d models", n)
	}
	if _, err := svc.HeartbeatTrainingRequest(trainerCtx(tenant), tenant, a.Request.ID, HeartbeatCommand{LeaseToken: a.Request.ClaimToken}); !isAnomalyCode(err, anomaly.CodeLeaseLost) {
		t.Fatalf("stale heartbeat = %v", err)
	}

	// B's lease (600 s) expires without any reclaim: the lease is lost for
	// heartbeat, submit and complete alike.
	f.expireLease(t, b.Request.ID, 11*time.Minute)
	if _, err := svc.HeartbeatTrainingRequest(trainerCtx(tenant), tenant, b.Request.ID, HeartbeatCommand{LeaseToken: b.Request.ClaimToken}); !isAnomalyCode(err, anomaly.CodeLeaseLost) {
		t.Fatalf("heartbeat on an expired, unreclaimed lease = %v", err)
	}
	if _, err := f.submitFor(t, svc, b, b.Request.ClaimToken, uuid.NewString(), raw); !isAnomalyCode(err, anomaly.CodeLeaseLost) {
		t.Fatalf("submission on an expired, unreclaimed lease = %v", err)
	}
	if _, err := svc.CompleteTrainingRequest(trainerCtx(tenant), tenant, b.Request.ID, CompleteTrainingCommand{LeaseToken: b.Request.ClaimToken,
		Outcome: anomaly.TrainingOutcomeFailed, ReasonCode: "trainer_error"}); !isAnomalyCode(err, anomaly.CodeLeaseLost) {
		t.Fatalf("complete on an expired, unreclaimed lease = %v", err)
	}
	if r, err := svc.GetTrainingRequest(analyst(tenant), tenant, b.Request.ID); err != nil || r.Status != anomaly.TrainingRequestClaimed {
		t.Fatalf("refused calls changed the request: %+v %v", r, err)
	}

	// Attempt 3 holds the lease and submits.
	c, ok := f.claim(t, trainerCtx(tenant), "trainer-c", 0)
	if !ok || c.Request.Attempts != 3 {
		t.Fatalf("third claim = %+v %v", c.Request, ok)
	}
	submission := uuid.NewString()
	first, err := f.submitFor(t, svc, c, c.Request.ClaimToken, submission, raw)
	if err != nil || !first.Created || first.Model.Status != anomaly.ModelStatusShadow || !first.Model.Accepted() {
		t.Fatalf("submission under the lease = %+v %v", first.Model, err)
	}
	if replay, err := f.submitFor(t, svc, c, c.Request.ClaimToken, submission, raw); err != nil || replay.Created || replay.Model.ID != first.Model.ID {
		t.Fatalf("identical replay = %+v %v", replay, err)
	}
	// Reuse of the id with other bytes names the stored submission.
	other := f.build(f.trainingRows(t), 2)
	_, err = f.submitFor(t, svc, c, c.Request.ClaimToken, submission, other)
	if got, ok := submissionOf(err); !isAnomalyCode(err, anomaly.CodeSubmissionConflict) || !ok || got.SubmissionID != submission || !got.Accepted() {
		t.Fatalf("submission id reused for other bytes = %v %+v", err, got)
	}
	// One accepted model per request: a second artifact is refused, naming
	// the accepted one.
	_, err = f.submitFor(t, svc, c, c.Request.ClaimToken, uuid.NewString(), other)
	if got, ok := submissionOf(err); !isAnomalyCode(err, anomaly.CodeTrainingRequestHasModel) || !ok || got.ID != first.Model.ID {
		t.Fatalf("second accepted artifact = %v %+v", err, got)
	}
	if _, err := svc.CompleteTrainingRequest(trainerCtx(tenant), tenant, c.Request.ID, CompleteTrainingCommand{LeaseToken: c.Request.ClaimToken,
		Outcome: anomaly.TrainingOutcomeFailed, ReasonCode: "trainer_error"}); !isAnomalyCode(err, anomaly.CodeTrainingRequestHasModel) {
		t.Fatalf("failed despite an accepted model = %v", err)
	}
	if _, err := svc.CompleteTrainingRequest(trainerCtx(tenant), tenant, c.Request.ID, CompleteTrainingCommand{LeaseToken: c.Request.ClaimToken,
		Outcome: anomaly.TrainingOutcomeSucceeded, SubmissionID: uuid.NewString()}); !isAnomalyCode(err, anomaly.CodeSubmissionNotFound) {
		t.Fatalf("succeeded with an unknown submission = %v", err)
	}
	// Stale tokens stay lost after a newer attempt submitted.
	if _, err := svc.CompleteTrainingRequest(trainerCtx(tenant), tenant, a.Request.ID, CompleteTrainingCommand{LeaseToken: a.Request.ClaimToken,
		Outcome: anomaly.TrainingOutcomeSucceeded, SubmissionID: submission}); !isAnomalyCode(err, anomaly.CodeLeaseLost) {
		t.Fatalf("complete with a stale token = %v", err)
	}
	done := CompleteTrainingCommand{LeaseToken: c.Request.ClaimToken, Outcome: anomaly.TrainingOutcomeSucceeded, SubmissionID: submission}
	if r, err := svc.CompleteTrainingRequest(trainerCtx(tenant), tenant, c.Request.ID, done); err != nil || r.ResultModelID != first.Model.ID {
		t.Fatalf("complete = %+v %v", r, err)
	}
	if _, err := svc.CompleteTrainingRequest(trainerCtx(tenant), tenant, c.Request.ID, done); err != nil {
		t.Fatalf("idempotent complete = %v", err)
	}
	// After completion the token's lease is over: every other call says so.
	if _, err := svc.CompleteTrainingRequest(trainerCtx(tenant), tenant, c.Request.ID, CompleteTrainingCommand{LeaseToken: c.Request.ClaimToken,
		Outcome: anomaly.TrainingOutcomeFailed, ReasonCode: "oom"}); !isAnomalyCode(err, anomaly.CodeTrainingRequestFinished) {
		t.Fatalf("different outcome after completion = %v", err)
	}
	if _, err := svc.HeartbeatTrainingRequest(trainerCtx(tenant), tenant, c.Request.ID, HeartbeatCommand{LeaseToken: c.Request.ClaimToken}); !isAnomalyCode(err, anomaly.CodeTrainingRequestFinished) {
		t.Fatalf("heartbeat after completion = %v", err)
	}
	if _, err := f.submitFor(t, svc, c, c.Request.ClaimToken, uuid.NewString(), other); !isAnomalyCode(err, anomaly.CodeTrainingRequestFinished) {
		t.Fatalf("submission after completion = %v", err)
	}

	// The trainer's status read, tenant-bound and service-only.
	if m, err := svc.GetSubmission(trainerCtx(tenant), tenant, submission); err != nil || m.ID != first.Model.ID || !m.Accepted() ||
		m.TrainingRequestID != c.Request.ID || m.Checksum != anomaly.Checksum(raw) {
		t.Fatalf("submission status = %+v %v", m, err)
	}
	if _, err := svc.GetSubmission(trainerCtx(tenant), tenant, uuid.NewString()); !isAnomalyCode(err, "not_found") {
		t.Fatalf("unknown submission = %v", err)
	}
	if _, err := svc.GetSubmission(analyst(tenant), tenant, submission); !isForbidden(err) {
		t.Fatalf("human status read = %v", err)
	}
	otherTenant := uuid.NewString()
	f.env.seedTenant(t, otherTenant)
	if _, err := svc.GetSubmission(trainerCtx(otherTenant), tenant, submission); !isForbidden(err) {
		t.Fatalf("cross-tenant token = %v", err)
	}
	if _, err := svc.GetSubmission(trainerCtx(otherTenant), otherTenant, submission); !isAnomalyCode(err, "not_found") {
		t.Fatalf("another tenant reads the submission = %v", err)
	}
	// Another tenant's trainer cannot submit for, or complete, the request.
	if _, err := svc.SubmitModel(trainerCtx(otherTenant), otherTenant, SubmitModelCommand{SubmissionID: uuid.NewString(), FeatureSetVersionID: f.version.ID,
		Checksum: anomaly.Checksum(raw), TrainingRequestID: c.Request.ID, LeaseToken: c.Request.ClaimToken, Artifact: raw}); !isAnomalyCode(err, "invalid_request") {
		t.Fatalf("cross-tenant submission = %v", err)
	}
	if _, err := svc.CompleteTrainingRequest(trainerCtx(otherTenant), otherTenant, c.Request.ID, done); !isAnomalyCode(err, "not_found") {
		t.Fatalf("cross-tenant complete = %v", err)
	}
}

// TestIntegrationAnomalySubmissionForAnotherVersion: the request belongs
// to one feature set version; a submission for another is refused before
// the lease or the artifact are considered.
func TestIntegrationAnomalySubmissionForAnotherVersion(t *testing.T) {
	f := newPromoFixture(t)
	defer f.env.runtime.Close()
	f.traffic(t, 30, 0)
	f.schedule(t)
	a, ok := f.claim(t, trainerCtx(f.tenant), "trainer", 0)
	if !ok {
		t.Fatal("nothing to claim")
	}
	features := paymentsFeatures()
	features[0].Name = "amount_v2"
	v2, _, err := f.env.svc.CreateFeatureSetVersion(analyst(f.tenant), f.tenant, CreateFeatureSetVersionCommand{Name: "payments_two", ObjectType: "transactions", Features: features})
	if err != nil {
		t.Fatal(err)
	}
	raw := []byte(`{"format":"tree_ensemble.v1"}`)
	if _, err := f.env.svc.SubmitModel(trainerCtx(f.tenant), f.tenant, SubmitModelCommand{SubmissionID: uuid.NewString(), FeatureSetVersionID: v2.ID,
		Checksum: anomaly.Checksum(raw), TrainingRequestID: a.Request.ID, LeaseToken: a.Request.ClaimToken, Artifact: raw}); !isAnomalyCode(err, "invalid_request") {
		t.Fatalf("submission for another version's request = %v", err)
	}
}

// TestIntegrationAnomalyRejectedSubmissionNeverSucceeds reproduces defect 2:
// attempt 1 submitted a parity-failing artifact (stored rejected) and
// crashed; attempt 2 reused the deterministic submission id (409) and
// completed succeeded with it, so the request pointed at a rejected model.
// Now complete refuses a rejected submission, the 409 names the stored
// submission's status, and a fresh attempt submits a fresh artifact under
// its own id.
func TestIntegrationAnomalyRejectedSubmissionNeverSucceeds(t *testing.T) {
	f := newPromoFixture(t)
	defer f.env.runtime.Close()
	svc, tenant := f.env.svc, f.tenant
	f.traffic(t, 30, 0)
	f.schedule(t)
	first, ok := f.claim(t, trainerCtx(tenant), "trainer-1", 60)
	if !ok {
		t.Fatal("nothing to claim")
	}
	bad := f.parityFailing(t, 2)
	rejectedID := uuid.NewString()
	res, err := f.submitFor(t, svc, first, first.Request.ClaimToken, rejectedID, bad)
	if err != nil || res.Model.Status != anomaly.ModelStatusRejected || res.Model.Accepted() {
		t.Fatalf("parity-failing submission = %+v %v", res.Model, err)
	}
	if _, err := svc.CompleteTrainingRequest(trainerCtx(tenant), tenant, first.Request.ID, CompleteTrainingCommand{LeaseToken: first.Request.ClaimToken,
		Outcome: anomaly.TrainingOutcomeSucceeded, SubmissionID: rejectedID}); !isAnomalyCode(err, anomaly.CodeSubmissionRejected) {
		t.Fatalf("succeeded with a rejected submission (same attempt) = %v", err)
	}
	// Crash before completing; the lease expires and attempt 2 claims.
	f.expireLease(t, first.Request.ID, 2*time.Minute)
	second, ok := f.claim(t, trainerCtx(tenant), "trainer-2", 0)
	if !ok || second.Request.Attempts != 2 {
		t.Fatalf("reclaim = %+v %v", second.Request, ok)
	}
	good := f.build(f.trainingRows(t), 3)
	_, err = f.submitFor(t, svc, second, second.Request.ClaimToken, rejectedID, good)
	if got, ok := submissionOf(err); !isAnomalyCode(err, anomaly.CodeSubmissionConflict) || !ok || got.Accepted() || got.Status != anomaly.ModelStatusRejected {
		t.Fatalf("reuse of the rejected id = %v %+v", err, got)
	}
	if _, err := svc.CompleteTrainingRequest(trainerCtx(tenant), tenant, second.Request.ID, CompleteTrainingCommand{LeaseToken: second.Request.ClaimToken,
		Outcome: anomaly.TrainingOutcomeSucceeded, SubmissionID: rejectedID}); !isAnomalyCode(err, anomaly.CodeSubmissionRejected) {
		t.Fatalf("defect 2: succeeded with the rejected model = %v", err)
	}
	if m, err := svc.GetSubmission(trainerCtx(tenant), tenant, rejectedID); err != nil || m.Accepted() || m.TrainingRequestID != first.Request.ID {
		t.Fatalf("status of the rejected submission = %+v %v", m, err)
	}
	// The rejected submission does not count: attempt 2 submits afresh.
	freshID := uuid.NewString()
	fresh, err := f.submitFor(t, svc, second, second.Request.ClaimToken, freshID, good)
	if err != nil || !fresh.Model.Accepted() || fresh.Model.Status != anomaly.ModelStatusShadow {
		t.Fatalf("fresh submission = %+v %v", fresh.Model, err)
	}
	r, err := svc.CompleteTrainingRequest(trainerCtx(tenant), tenant, second.Request.ID, CompleteTrainingCommand{LeaseToken: second.Request.ClaimToken,
		Outcome: anomaly.TrainingOutcomeSucceeded, SubmissionID: freshID})
	if err != nil || r.Status != anomaly.TrainingRequestCompleted || r.ResultModelID != fresh.Model.ID {
		t.Fatalf("complete with the fresh submission = %+v %v", r, err)
	}
	// The database backstop: a second accepted model for the request is
	// refused even outside the service.
	if _, err := f.env.pool.Exec(context.Background(), `INSERT INTO core.anomaly_models (tenant_id, id, feature_set_version_id, family, format,
		artifact, artifact_bytes, checksum, submission_id, training_request_id, training_metadata, num_trees, num_inputs, num_nodes,
		parity_vectors, parity_result, status, submitted_at, submitted_by, status_changed_at, status_changed_by)
		SELECT tenant_id, gen_random_uuid(), feature_set_version_id, family, format, artifact, artifact_bytes, checksum, gen_random_uuid(),
		training_request_id, training_metadata, num_trees, num_inputs, num_nodes, parity_vectors, parity_result, 'trained', submitted_at,
		submitted_by, status_changed_at, status_changed_by FROM core.anomaly_models WHERE tenant_id = $1 AND id = $2`, tenant, fresh.Model.ID); !isUniqueViolation(err) {
		t.Fatalf("second accepted model for a request = %v", err)
	}
}

// TestIntegrationAnomalyReclaimRacesSubmit races trainer A's submission
// against trainer B's reclaim-and-claim, many times, with A's lease set to
// expire (by the database clock) at a different point of A's submission in
// each round and B claiming just after that moment. Each round must end in
// one consistent outcome: A's model landed while A held the lease (the
// reclaim skipped the locked row, or ran after A's commit), or A was refused
// with lease_lost and stored nothing (B holds the request, or B's reclaim
// skipped A's locked row and the request is still A's, expired).
func TestIntegrationAnomalyReclaimRacesSubmit(t *testing.T) {
	f := newPromoFixture(t)
	defer f.env.runtime.Close()
	ctx, tenant, svc := context.Background(), f.tenant, f.env.svc
	f.traffic(t, 30, 0)
	alias, err := svc.GetAlias(analyst(tenant), tenant, promoAlias)
	if err != nil {
		t.Fatal(err)
	}
	raw := f.build(f.trainingRows(t), 5)
	// Calibrate: how long one submission takes (parse, compile, parity, the
	// transaction). The lease expiry is spread over 0..1.5x that, so rounds
	// cover expiry before, during and after A's transaction.
	began := time.Now()
	if _, err := f.env.submitFenced(t, svc, tenant, f.version.ID, raw); err != nil {
		t.Fatal(err)
	}
	took := time.Since(began)
	const rounds = 30
	won := map[string]int{}
	for round := 0; round < rounds; round++ {
		expireIn := took * time.Duration(round) * 3 / (2 * rounds)
		if _, err := f.env.pool.Exec(ctx, `INSERT INTO core.anomaly_training_requests (tenant_id, id, feature_set_version_id, alias_id, status,
			window_start, window_end, requested_at, requested_by, parameters, max_attempts)
			VALUES ($1, gen_random_uuid(), $2, $3, 'pending', now() - interval '1 day', now(), now(), 'test', '{"lease_seconds": 600}', 3)`,
			tenant, f.version.ID, alias.ID); err != nil {
			t.Fatal(err)
		}
		a, found, err := svc.ClaimTrainingRequest(trainerCtx(tenant), tenant, ClaimTrainingCommand{WorkerID: "trainer-a", LeaseSeconds: 60})
		if err != nil || !found {
			t.Fatalf("round %d: claim A = %v %v", round, found, err)
		}
		// A's lease ends expireIn from now, by the database clock.
		if _, err := f.env.pool.Exec(ctx, `UPDATE core.anomaly_training_requests SET claim_expires_at = clock_timestamp() + make_interval(secs => $3)
			WHERE tenant_id = $1 AND id = $2`, tenant, a.Request.ID, expireIn.Seconds()); err != nil {
			t.Fatal(err)
		}
		start := make(chan struct{})
		var wg sync.WaitGroup
		var submitErr, claimErr error
		var b TrainingAssignment
		var bFound bool
		wg.Add(2)
		go func() {
			defer wg.Done()
			<-start
			_, submitErr = svc.SubmitModel(trainerCtx(tenant), tenant, SubmitModelCommand{SubmissionID: uuid.NewString(), FeatureSetVersionID: f.version.ID,
				Checksum: anomaly.Checksum(raw), TrainingRequestID: a.Request.ID, LeaseToken: a.Request.ClaimToken, Artifact: raw})
		}()
		go func() {
			defer wg.Done()
			<-start
			time.Sleep(expireIn + time.Millisecond)
			b, bFound, claimErr = svc.ClaimTrainingRequest(trainerCtx(tenant), tenant, ClaimTrainingCommand{WorkerID: "trainer-b"})
		}()
		close(start)
		wg.Wait()
		if claimErr != nil {
			t.Fatalf("round %d: claim B = %v", round, claimErr)
		}
		if bFound && b.Request.ID != a.Request.ID {
			t.Fatalf("round %d: B claimed another request %s", round, b.Request.ID)
		}
		current, err := svc.GetTrainingRequest(analyst(tenant), tenant, a.Request.ID)
		if err != nil {
			t.Fatal(err)
		}
		models := f.modelsOfRequest(t, a.Request.ID)
		switch {
		case submitErr == nil && !bFound:
			// A held the lease when its lock was granted; B's reclaim skipped
			// the locked row (or ran before the expiry).
			won["submit under the lease (reclaim skipped the locked row)"]++
			if models != 1 || current.Status != anomaly.TrainingRequestClaimed || current.ClaimedBy != "trainer-a" {
				t.Fatalf("round %d: submit won but models=%d request=%+v", round, models, current)
			}
		case submitErr == nil && bFound:
			// A committed first; B then reclaimed the expired lease. B's
			// attempt learns of A's accepted model.
			won["submit, then reclaim"]++
			if models != 1 || current.ClaimedBy != "trainer-b" || current.Attempts != 2 {
				t.Fatalf("round %d: submit then reclaim but models=%d request=%+v", round, models, current)
			}
			_, err := svc.SubmitModel(trainerCtx(tenant), tenant, SubmitModelCommand{SubmissionID: uuid.NewString(), FeatureSetVersionID: f.version.ID,
				Checksum: anomaly.Checksum(raw), TrainingRequestID: b.Request.ID, LeaseToken: b.Request.ClaimToken, Artifact: raw})
			if got, ok := submissionOf(err); !isAnomalyCode(err, anomaly.CodeTrainingRequestHasModel) || !ok || got.TrainingRequestID != a.Request.ID {
				t.Fatalf("round %d: B's submission after A's = %v", round, err)
			}
		case isAnomalyCode(submitErr, anomaly.CodeLeaseLost) && bFound:
			won["lease expired, B reclaimed, submit lease_lost"]++
			if models != 0 || current.Status != anomaly.TrainingRequestClaimed || current.ClaimedBy != "trainer-b" || current.Attempts != 2 {
				t.Fatalf("round %d: reclaim won but models=%d request=%+v", round, models, current)
			}
		case isAnomalyCode(submitErr, anomaly.CodeLeaseLost) && !bFound:
			// A's locked check ran after the expiry while B's reclaim skipped
			// A's locked row: nothing changed, the lease is simply over.
			won["lease expired under A's lock, submit lease_lost"]++
			if models != 0 || current.Status != anomaly.TrainingRequestClaimed || current.ClaimedBy != "trainer-a" {
				t.Fatalf("round %d: expired under lock but models=%d request=%+v", round, models, current)
			}
			if b, bFound, err = svc.ClaimTrainingRequest(trainerCtx(tenant), tenant, ClaimTrainingCommand{WorkerID: "trainer-b"}); err != nil || !bFound || b.Request.ID != a.Request.ID {
				t.Fatalf("round %d: reclaim after the expiry = %v %v", round, bFound, err)
			}
			current.ClaimedBy = "trainer-b"
		default:
			t.Fatalf("round %d: inconsistent outcome: submit=%v reclaimed=%v (request %s) models=%d status=%s by %s", round, submitErr, bFound,
				b.Request.ID, models, current.Status, current.ClaimedBy)
		}
		// Finish the round so the next request can be inserted (one active
		// request per version): the holder completes, succeeded when a model
		// landed (skipped is refused with training_request_has_model). A's
		// lease may have expired by now: extend it first.
		holder := a
		if current.ClaimedBy == "trainer-b" {
			holder = b
		} else if _, err := f.env.pool.Exec(ctx, `UPDATE core.anomaly_training_requests SET claim_expires_at = clock_timestamp() + interval '1 minute'
			WHERE tenant_id = $1 AND id = $2`, tenant, a.Request.ID); err != nil {
			t.Fatal(err)
		}
		complete := CompleteTrainingCommand{LeaseToken: holder.Request.ClaimToken, Outcome: anomaly.TrainingOutcomeSkipped, ReasonCode: "race_round"}
		if models == 1 {
			if _, err := svc.CompleteTrainingRequest(trainerCtx(tenant), tenant, a.Request.ID, complete); !isAnomalyCode(err, anomaly.CodeTrainingRequestHasModel) {
				t.Fatalf("round %d: skipped despite a model = %v", round, err)
			}
			complete = CompleteTrainingCommand{LeaseToken: holder.Request.ClaimToken, Outcome: anomaly.TrainingOutcomeSucceeded,
				SubmissionID: mustSubmissionOfRequest(t, f, a.Request.ID)}
		}
		if _, err := svc.CompleteTrainingRequest(trainerCtx(tenant), tenant, a.Request.ID, complete); err != nil {
			t.Fatalf("round %d: finish = %v", round, err)
		}
	}
	t.Logf("reclaim/submit race outcomes over %d rounds (submission takes %v): %v", rounds, took, won)
	// The expiry offsets are calibrated to the submission's duration, so
	// both a submission under the lease and a refused one occur; without
	// them the test would not exercise the fence.
	refused := won["lease expired, B reclaimed, submit lease_lost"] + won["lease expired under A's lock, submit lease_lost"]
	held := won["submit under the lease (reclaim skipped the locked row)"] + won["submit, then reclaim"]
	if refused == 0 || held == 0 {
		t.Fatalf("the rounds did not cover both outcomes: %v", won)
	}
}

// TestIntegrationAnomalyLeaseUsesDatabaseClock: lease checks ignore the
// service's Go clock. A service whose clock is hours ahead (or behind) of
// the database still sees a fresh lease as held and an expired one as
// lost, and the locked read's clock is taken after a lock wait.
func TestIntegrationAnomalyLeaseUsesDatabaseClock(t *testing.T) {
	f := newPromoFixture(t)
	defer f.env.runtime.Close()
	ctx, tenant := context.Background(), f.tenant
	f.traffic(t, 30, 0)
	f.schedule(t)
	ahead, behind := f.env.svc, f.env.svc
	aheadClock, behindClock := &shiftClock{}, &shiftClock{}
	aheadClock.advance(3 * time.Hour)
	behindClock.advance(-3 * time.Hour)
	ahead.Clock, behind.Clock = aheadClock, behindClock

	a, found, err := ahead.ClaimTrainingRequest(trainerCtx(tenant), tenant, ClaimTrainingCommand{WorkerID: "trainer-ahead", LeaseSeconds: 60})
	if err != nil || !found {
		t.Fatalf("claim = %v %v", found, err)
	}
	// The lease was computed by the database: about 60 s after its now.
	var drift float64
	if err := f.env.pool.QueryRow(ctx, `SELECT abs(extract(epoch FROM claim_expires_at - (now() + interval '60 seconds')))
		FROM core.anomaly_training_requests WHERE tenant_id = $1 AND id = $2`, tenant, a.Request.ID).Scan(&drift); err != nil || drift > 30 {
		t.Fatalf("lease expiry is %v s from the database's now + 60 s (%v)", drift, err)
	}
	// A clock 3 h ahead would have judged the lease expired; it is held.
	hb, err := ahead.HeartbeatTrainingRequest(trainerCtx(tenant), tenant, a.Request.ID, HeartbeatCommand{LeaseToken: a.Request.ClaimToken, LeaseSeconds: 60})
	if err != nil {
		t.Fatalf("heartbeat from a service clock 3 h ahead = %v", err)
	}
	if hb.ClaimExpiresAt == nil || time.Until(*hb.ClaimExpiresAt) > 2*time.Minute {
		t.Fatalf("heartbeat extended the lease by the service clock: %v", hb.ClaimExpiresAt)
	}
	// A clock 3 h behind would have judged an expired lease held; it is lost.
	f.expireLease(t, a.Request.ID, 2*time.Minute)
	if _, err := behind.HeartbeatTrainingRequest(trainerCtx(tenant), tenant, a.Request.ID, HeartbeatCommand{LeaseToken: a.Request.ClaimToken}); !isAnomalyCode(err, anomaly.CodeLeaseLost) {
		t.Fatalf("heartbeat on an expired lease from a clock 3 h behind = %v", err)
	}
	raw := f.build(f.trainingRows(t), 1)
	if _, err := f.submitFor(t, behind, a, a.Request.ClaimToken, uuid.NewString(), raw); !isAnomalyCode(err, anomaly.CodeLeaseLost) {
		t.Fatalf("submission on an expired lease from a clock 3 h behind = %v", err)
	}
	// The reclaim is judged by the database too: a service 3 h behind
	// reclaims the expired lease.
	b, found, err := behind.ClaimTrainingRequest(trainerCtx(tenant), tenant, ClaimTrainingCommand{WorkerID: "trainer-behind", LeaseSeconds: 60})
	if err != nil || !found || b.Request.ID != a.Request.ID || b.Request.Attempts != 2 {
		t.Fatalf("reclaim from a clock 3 h behind = %+v %v %v", b.Request, found, err)
	}

	// The locked read's clock is read after the lock is granted: a lease
	// that expires while the heartbeat waits for the row lock is lost.
	if _, err := f.env.pool.Exec(ctx, `UPDATE core.anomaly_training_requests SET claim_expires_at = clock_timestamp() + interval '300 milliseconds'
		WHERE tenant_id = $1 AND id = $2`, tenant, b.Request.ID); err != nil {
		t.Fatal(err)
	}
	blocker, err := f.env.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := blocker.Exec(ctx, `SELECT 1 FROM core.anomaly_training_requests WHERE tenant_id = $1 AND id = $2 FOR UPDATE`, tenant, b.Request.ID); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() {
		_, err := ahead.HeartbeatTrainingRequest(trainerCtx(tenant), tenant, b.Request.ID, HeartbeatCommand{LeaseToken: b.Request.ClaimToken})
		done <- err
	}()
	time.Sleep(700 * time.Millisecond) // the heartbeat waits on the lock past the expiry
	if err := blocker.Rollback(ctx); err != nil {
		t.Fatal(err)
	}
	if err := <-done; !isAnomalyCode(err, anomaly.CodeLeaseLost) {
		t.Fatalf("heartbeat whose lock wait outlasted the lease = %v, want lease_lost", err)
	}
}

func mustSubmissionOfRequest(t *testing.T, f *promoFixture, requestID string) string {
	t.Helper()
	var id string
	if err := f.env.pool.QueryRow(context.Background(), `SELECT submission_id::text FROM core.anomaly_models WHERE tenant_id=$1 AND training_request_id=$2`,
		f.tenant, requestID).Scan(&id); err != nil {
		t.Fatal(err)
	}
	return id
}
