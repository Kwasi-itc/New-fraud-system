package httpapi

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/domain/anomaly"
	"github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/domain/anomaly/anomalytest"
	domainast "github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/domain/ast"
	"github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/httpapi/handlers"
	"github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/ports"
	"github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/service"
	store "github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/store/postgres"
	auth "github.com/Kwasi-itc/New-fraud-system/backend/platform-auth"
	"github.com/Kwasi-itc/New-fraud-system/backend/platform-auth/authtest"
)

type anomalyHTTPModel struct{}

func (anomalyHTTPModel) GetTenantModel(context.Context, string) (ports.TenantModel, error) {
	return ports.TenantModel{RevisionID: "rev-1", RecordLookupField: "object_id", Tables: map[string]ports.TenantModelTable{
		"transactions": {Name: "transactions", Fields: map[string]ports.TenantModelField{
			"object_id": {Name: "object_id", Type: "string"}, "amount": {Name: "amount", Type: "float"}}}}}, nil
}
func (anomalyHTTPModel) CreateIndexJob(context.Context, string, string, string, []string, string) (ports.ManagedIndexJob, error) {
	return ports.ManagedIndexJob{}, errors.New("unsupported")
}
func (anomalyHTTPModel) ListIndexJobs(context.Context, string) ([]ports.ManagedIndexJob, error) {
	return nil, nil
}
func (anomalyHTTPModel) RetryIndexJob(context.Context, string, string) error { return nil }

// TestAnomalyTrainerSubmissionHTTPContract exercises the trainer contract as
// the anomaly-trainer service calls it: signed service token for audience
// urn:fraud:decision-engine-service with anomaly-models:submit, PUT with the
// artifact as the body, against the shared schema of every service.
func TestAnomalyTrainerSubmissionHTTPContract(t *testing.T) {
	if dsn := os.Getenv("ADAPTATION_TEST_DATABASE_URL"); dsn != "" {
		t.Setenv("AUTH_PREFLIGHT_TEST_DATABASE_URL", dsn)
	}
	if !service.AnomalyCapabilitiesRegistered() {
		t.Fatal("anomaly-models capabilities are not registered in platform-auth")
	}
	db := authtest.SharedDatabase(t)
	ctx := context.Background()
	tenant, other := uuid.New(), uuid.New()
	if _, err := db.Exec(ctx, `INSERT INTO core.tenants(id,name,schema_name,status,created_at,updated_at) VALUES($1,'Anomaly HTTP','anomaly_http_fixture','active',now(),now())`, tenant); err != nil {
		t.Fatal(err)
	}
	registry := store.NewAnomalyRegistry(db)
	svc := service.AnomalyRegistryService{Tx: store.NewTransactionManager(db), Store: registry, Queries: registry, Model: anomalyHTTPModel{},
		IDs: caseTrainingIDs{}, Clock: caseTrainingClock{}}
	author := auth.WithPrincipal(ctx, auth.Principal{Type: auth.PrincipalUser, Subject: "analyst-1", TenantID: tenant, SessionID: uuid.New(), AuthzVersion: 1,
		Capabilities: map[string]bool{service.CapabilityAnomalyModelsWrite: true}})
	features := []anomaly.Feature{{Name: "amount", Kind: anomaly.FeatureKindNumeric,
		Expression: domainast.Node{Function: "Payload", Children: []domainast.Node{{Constant: "amount"}}}}}
	version, _, err := svc.CreateFeatureSetVersion(author, tenant.String(), service.CreateFeatureSetVersionCommand{Name: "payments", ObjectType: "transactions", Features: features})
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := anomalytest.Build(version.ID, version.ContentHash, anomaly.Inputs(version.Features), anomalytest.GaussianRows(64, 1, 3), anomalytest.Options{Trees: 8, SampleSize: 32, Seed: 4})
	// Every submission answers a claimed training request: open one already
	// claimed (the claim route is covered by the trainer-protocol test).
	requestID, leaseToken := uuid.NewString(), uuid.NewString()
	if _, err := db.Exec(ctx, `INSERT INTO core.anomaly_training_requests (tenant_id, id, feature_set_version_id, status, window_start, window_end,
		requested_at, requested_by, parameters, max_attempts, attempts, claimed_at, claimed_by, claim_token, claim_expires_at, heartbeat_at)
		VALUES ($1, $2, $3, 'claimed', now() - interval '1 day', now(), now(), 'test', '{"lease_seconds": 3600}', 3, 1, now(), 'test-trainer', $4,
		now() + interval '1 hour', now())`, tenant, requestID, version.ID, leaseToken); err != nil {
		t.Fatal(err)
	}

	trainer := authtest.ServiceSigner(t, "anomaly-trainer")
	screening := authtest.ServiceSigner(t, "screening-service")
	humanVerifier, humanToken := authtest.HumanIdentity(t, tenant, service.CapabilityAnomalyModelsRead)
	gin.SetMode(gin.TestMode)
	engine := gin.New()
	router := auth.NewRouter(engine, authtest.MergeVerifiers(
		authtest.ServiceVerifier(t, trainer, "urn:fraud:decision-engine-service"),
		authtest.ServiceVerifier(t, screening, "urn:fraud:decision-engine-service"),
		humanVerifier,
	))
	registerAnomalyRoutes(router.Group("/v1"), router.Group("/internal"), handlers.AnomalyHandler{Service: svc})

	type reply struct {
		code int
		body map[string]any
	}
	put := func(signer *auth.Signer, tokenTenant uuid.UUID, caps []string, submission string, body []byte, headers map[string]string) reply {
		t.Helper()
		r := httptest.NewRequest(http.MethodPut, "/internal/anomaly/tenants/"+tenant.String()+"/models/"+submission, bytes.NewReader(body))
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set(handlers.HeaderAnomalyFeatureSetVersionID, version.ID)
		r.Header.Set(handlers.HeaderAnomalyChecksum, anomaly.Checksum(body))
		r.Header.Set(handlers.HeaderAnomalyTrainingRequestID, requestID)
		r.Header.Set(handlers.HeaderAnomalyLeaseToken, leaseToken)
		for k, v := range headers {
			if v == "" {
				r.Header.Del(k)
				continue
			}
			r.Header.Set(k, v)
		}
		if signer != nil {
			if err := auth.AuthorizeServiceRequest(r, tokenTenant, "urn:fraud:decision-engine-service", caps, signer); err != nil {
				t.Fatal(err)
			}
		} else {
			r.Header.Set("Authorization", "Bearer "+humanToken)
		}
		w := httptest.NewRecorder()
		engine.ServeHTTP(w, r)
		out := reply{code: w.Code}
		_ = json.Unmarshal(w.Body.Bytes(), &out.body)
		return out
	}
	caps := []string{service.CapabilityAnomalyModelsSubmit}
	submission := uuid.NewString()
	first := put(trainer, tenant, caps, submission, raw, nil)
	if first.code != http.StatusCreated || first.body["accepted"] != true || first.body["created"] != true {
		t.Fatalf("submit = %d %v", first.code, first.body)
	}
	model := first.body["model"].(map[string]any)
	if model["status"] != anomaly.ModelStatusTrained || model["submitted_by"] != "anomaly-trainer" || model["checksum"] != anomaly.Checksum(raw) {
		t.Fatalf("model = %v", model)
	}
	if got := put(trainer, tenant, caps, submission, raw, nil); got.code != http.StatusOK || got.body["created"] != false {
		t.Fatalf("replay = %d %v", got.code, got.body)
	}
	for name, tc := range map[string]struct {
		body    []byte
		headers map[string]string
		code    int
	}{
		"checksum mismatch":            {raw, map[string]string{handlers.HeaderAnomalyChecksum: anomaly.Checksum([]byte("other"))}, http.StatusUnprocessableEntity},
		"not json content type":        {raw, map[string]string{"Content-Type": "application/octet-stream"}, http.StatusUnsupportedMediaType},
		"artifact for another version": {raw, map[string]string{handlers.HeaderAnomalyFeatureSetVersionID: uuid.NewString()}, http.StatusBadRequest},
		"missing version header":       {raw, map[string]string{handlers.HeaderAnomalyFeatureSetVersionID: ""}, http.StatusBadRequest},
		// Unsolicited submissions (no training request) are refused.
		"missing training request header": {raw, map[string]string{handlers.HeaderAnomalyTrainingRequestID: "", handlers.HeaderAnomalyLeaseToken: ""}, http.StatusBadRequest},
		"missing lease token":             {raw, map[string]string{handlers.HeaderAnomalyLeaseToken: ""}, http.StatusBadRequest},
		"malformed artifact":              {[]byte(`{"format":1}`), nil, http.StatusBadRequest},
	} {
		if got := put(trainer, tenant, caps, uuid.NewString(), tc.body, tc.headers); got.code != tc.code {
			t.Errorf("%s = %d %v, want %d", name, got.code, got.body, tc.code)
		}
	}
	for name, tc := range map[string]struct {
		signer *auth.Signer
		tenant uuid.UUID
		caps   []string
		code   int
	}{
		"token for another tenant":             {trainer, other, caps, http.StatusForbidden},
		"trainer with an ungranted capability": {trainer, tenant, []string{service.CapabilityTrainingExclusionsCaseEvents}, http.StatusUnauthorized},
		"service not granted capability":       {screening, tenant, caps, http.StatusUnauthorized},
		"human principal":                      {nil, tenant, nil, http.StatusForbidden},
	} {
		if got := put(tc.signer, tc.tenant, tc.caps, uuid.NewString(), raw, nil); got.code != tc.code {
			t.Errorf("%s = %d %v, want %d", name, got.code, got.body, tc.code)
		}
	}
	var models int
	if err := db.QueryRow(ctx, `SELECT count(*) FROM core.anomaly_models WHERE tenant_id=$1`, tenant).Scan(&models); err != nil || models != 1 {
		t.Fatalf("stored models = %d %v", models, err)
	}

	// A human reader sees the model through the read API.
	r := httptest.NewRequest(http.MethodGet, "/v1/tenants/"+tenant.String()+"/anomaly/models/"+model["id"].(string), nil)
	r.Header.Set("Authorization", "Bearer "+humanToken)
	w := httptest.NewRecorder()
	engine.ServeHTTP(w, r)
	if w.Code != http.StatusOK || w.Header().Get("Cache-Control") != "private, no-store" {
		t.Fatalf("read model = %d %s", w.Code, w.Body.String())
	}
}

// TestAnomalyTrainingProtocolHTTPContract exercises the trainer's claim /
// heartbeat / complete protocol over HTTP (service token with
// anomaly-models:submit), the people's training-request and approval
// routes, and the response shape pinned by
// handlers/testdata/training_claim_response.json.
func TestAnomalyTrainingProtocolHTTPContract(t *testing.T) {
	if dsn := os.Getenv("ADAPTATION_TEST_DATABASE_URL"); dsn != "" {
		t.Setenv("AUTH_PREFLIGHT_TEST_DATABASE_URL", dsn)
	}
	db := authtest.SharedDatabase(t)
	ctx := context.Background()
	tenant, other := uuid.New(), uuid.New()
	if _, err := db.Exec(ctx, `INSERT INTO core.tenants(id,name,schema_name,status,created_at,updated_at) VALUES($1,'Anomaly training HTTP','anomaly_training_http_fixture','active',now(),now())`, tenant); err != nil {
		t.Fatal(err)
	}
	registry := store.NewAnomalyRegistry(db)
	svc := service.AnomalyRegistryService{Tx: store.NewTransactionManager(db), Store: registry, Queries: registry, Model: anomalyHTTPModel{},
		IDs: caseTrainingIDs{}, Clock: caseTrainingClock{}, Promotion: registry, Partitions: registry}
	author := auth.WithPrincipal(ctx, auth.Principal{Type: auth.PrincipalUser, Subject: "analyst-1", TenantID: tenant, SessionID: uuid.New(), AuthzVersion: 1,
		Capabilities: map[string]bool{service.CapabilityAnomalyModelsWrite: true, service.CapabilityAnomalyModelsRead: true}})
	features := []anomaly.Feature{{Name: "amount", Kind: anomaly.FeatureKindNumeric,
		Expression: domainast.Node{Function: "Payload", Children: []domainast.Node{{Constant: "amount"}}}}}
	version, _, err := svc.CreateFeatureSetVersion(author, tenant.String(), service.CreateFeatureSetVersionCommand{Name: "payments", ObjectType: "transactions", Features: features})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := svc.CreateAlias(author, tenant.String(), service.CreateAliasCommand{Name: "payments_anomaly", ObjectType: "transactions", FeatureSetID: version.FeatureSetID}); err != nil {
		t.Fatal(err)
	}
	zero := int64(0)
	if _, err := svc.PutTrainingSettings(author, tenant.String(), "", service.PutTrainingSettingsCommand{
		Overrides: json.RawMessage(`{"training": {"min_rows": 16, "lease_seconds": 600}}`), ExpectedRevision: &zero}); err != nil {
		t.Fatal(err)
	}
	// 20 logged vectors in the last hour, then one scheduler pass.
	now := time.Now().UTC()
	var rows []anomaly.LogRow
	for i := 0; i < 20; i++ {
		v := float64(i)
		rows = append(rows, anomaly.LogRow{TenantID: tenant.String(), FeatureSetVersionID: version.ID, EvaluatedAt: now.Add(-time.Duration(i+1) * time.Minute),
			DecisionID: uuid.NewString(), ObjectType: "transactions", ObjectID: fmt.Sprintf("tx-%d", i), ModelRevision: "rev-1", Values: []*float64{&v}})
	}
	if err := pgx.BeginFunc(ctx, db, func(tx pgx.Tx) error { return registry.WriteFeatureLog(ctx, tx, rows) }); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.RunTrainingSchedule(ctx); err != nil {
		t.Fatal(err)
	}

	trainer := authtest.ServiceSigner(t, "anomaly-trainer")
	screening := authtest.ServiceSigner(t, "screening-service")
	humanVerifier, humanToken := authtest.HumanIdentity(t, tenant, service.CapabilityAnomalyModelsRead)
	approverVerifier, approverToken := authtest.HumanIdentity(t, tenant, service.CapabilityAnomalyModelsRead, service.CapabilityAnomalyModelsApprove)
	gin.SetMode(gin.TestMode)
	engine := gin.New()
	router := auth.NewRouter(engine, authtest.MergeVerifiers(
		authtest.ServiceVerifier(t, trainer, "urn:fraud:decision-engine-service"),
		authtest.ServiceVerifier(t, screening, "urn:fraud:decision-engine-service"),
		humanVerifier, approverVerifier,
	))
	registerAnomalyRoutes(router.Group("/v1"), router.Group("/internal"), handlers.AnomalyHandler{Service: svc})

	type reply struct {
		code int
		body map[string]any
	}
	caps := []string{service.CapabilityAnomalyModelsSubmit}
	errCode := func(r reply) any {
		e, _ := r.body["error"].(map[string]any)
		return e["code"]
	}
	call := func(method, path string, signer *auth.Signer, tokenTenant uuid.UUID, caps []string, bearer string, body any) reply {
		t.Helper()
		var reader *bytes.Reader
		if body != nil {
			raw, _ := json.Marshal(body)
			reader = bytes.NewReader(raw)
		} else {
			reader = bytes.NewReader(nil)
		}
		r := httptest.NewRequest(method, path, reader)
		r.Header.Set("Content-Type", "application/json")
		if signer != nil {
			if err := auth.AuthorizeServiceRequest(r, tokenTenant, "urn:fraud:decision-engine-service", caps, signer); err != nil {
				t.Fatal(err)
			}
		} else {
			r.Header.Set("Authorization", "Bearer "+bearer)
		}
		w := httptest.NewRecorder()
		engine.ServeHTTP(w, r)
		out := reply{code: w.Code}
		_ = json.Unmarshal(w.Body.Bytes(), &out.body)
		return out
	}
	internal := "/internal/anomaly/tenants/" + tenant.String() + "/training-requests"
	people := "/v1/tenants/" + tenant.String() + "/anomaly"

	// Authorization of the trainer routes.
	for name, tc := range map[string]struct {
		signer *auth.Signer
		tenant uuid.UUID
		caps   []string
		code   int
	}{
		"token for another tenant":       {trainer, other, caps, http.StatusForbidden},
		"service not granted capability": {screening, tenant, caps, http.StatusUnauthorized},
		"human principal":                {nil, tenant, nil, http.StatusForbidden},
	} {
		if got := call(http.MethodPost, internal+"/claim", tc.signer, tc.tenant, tc.caps, humanToken, map[string]any{"worker_id": "w1"}); got.code != tc.code {
			t.Errorf("claim, %s = %d %v, want %d", name, got.code, got.body, tc.code)
		}
	}
	if got := call(http.MethodPost, internal+"/claim", trainer, tenant, caps, "", map[string]any{"worker_id": "w1", "lease_seconds": 5}); got.code != http.StatusBadRequest || errCode(got) != "invalid_request" {
		t.Fatalf("claim with a too-short lease = %d %v", got.code, got.body)
	}
	if got := call(http.MethodPost, internal+"/claim", trainer, tenant, caps, "", map[string]any{"worker_id": "w1", "unknown": true}); got.code != http.StatusBadRequest {
		t.Fatalf("claim with an unknown field = %d %v", got.code, got.body)
	}

	// Claim: 200 with the request and its version, shaped like the fixture.
	claimed := call(http.MethodPost, internal+"/claim", trainer, tenant, caps, "", map[string]any{"worker_id": "trainer-a"})
	if claimed.code != http.StatusOK {
		t.Fatalf("claim = %d %v", claimed.code, claimed.body)
	}
	fixtureRaw, err := os.ReadFile("handlers/testdata/training_claim_response.json")
	if err != nil {
		t.Fatal(err)
	}
	var fixture map[string]map[string]any
	if err := json.Unmarshal(fixtureRaw, &fixture); err != nil {
		t.Fatal(err)
	}
	for _, part := range []string{"training_request", "feature_set_version"} {
		got, ok := claimed.body[part].(map[string]any)
		if !ok {
			t.Fatalf("claim response lacks %s: %v", part, claimed.body)
		}
		for key := range fixture[part] {
			if _, ok := got[key]; !ok {
				t.Errorf("claim response %s lacks fixture key %q", part, key)
			}
		}
		for key := range got {
			if _, ok := fixture[part][key]; !ok {
				t.Errorf("claim response %s has key %q missing from the fixture", part, key)
			}
		}
	}
	request := claimed.body["training_request"].(map[string]any)
	requestID, token := request["id"].(string), request["lease_token"].(string)
	params := request["parameters"].(map[string]any)
	if request["status"] != "claimed" || request["claimed_by"] != "trainer-a" || token == "" || request["first_model"] != true ||
		params["min_rows"] != float64(16) || params["lease_seconds"] != float64(600) {
		t.Fatalf("claimed request = %v", request)
	}
	if got := call(http.MethodPost, internal+"/claim", trainer, tenant, caps, "", map[string]any{"worker_id": "trainer-b"}); got.code != http.StatusNoContent {
		t.Fatalf("second claim = %d %v, want 204", got.code, got.body)
	}

	// Heartbeat: a wrong token loses; the owner extends the lease.
	if got := call(http.MethodPost, internal+"/"+requestID+"/heartbeat", trainer, tenant, caps, "", map[string]any{"lease_token": uuid.NewString()}); got.code != http.StatusConflict || errCode(got) != anomaly.CodeLeaseLost {
		t.Fatalf("heartbeat with a foreign token = %d %v", got.code, got.body)
	}
	if got := call(http.MethodPost, internal+"/"+requestID+"/heartbeat", trainer, tenant, caps, "", map[string]any{"lease_token": token, "lease_seconds": 1200}); got.code != http.StatusOK {
		t.Fatalf("heartbeat = %d %v", got.code, got.body)
	}
	if got := call(http.MethodPost, internal+"/"+uuid.NewString()+"/heartbeat", trainer, tenant, caps, "", map[string]any{"lease_token": token}); got.code != http.StatusNotFound {
		t.Fatalf("heartbeat of an unknown request = %d %v", got.code, got.body)
	}

	// Submission for the request: fenced by the Anomaly-Lease-Token header.
	// A parity-failing artifact is stored rejected and never becomes the
	// request's result.
	_, rejectedDoc := anomalytest.Build(version.ID, version.ContentHash, anomaly.Inputs(version.Features), anomalytest.GaussianRows(64, 1, 3),
		anomalytest.Options{Trees: 8, SampleSize: 32, Seed: 4})
	rejectedDoc.Parity.Vectors[0].Score += 5
	rejected, _ := json.Marshal(rejectedDoc)
	models := "/internal/anomaly/tenants/" + tenant.String() + "/models/"
	submit := func(submission string, body []byte, lease string) reply {
		t.Helper()
		r := httptest.NewRequest(http.MethodPut, models+submission, bytes.NewReader(body))
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set(handlers.HeaderAnomalyFeatureSetVersionID, version.ID)
		r.Header.Set(handlers.HeaderAnomalyChecksum, anomaly.Checksum(body))
		r.Header.Set(handlers.HeaderAnomalyTrainingRequestID, requestID)
		if lease != "" {
			r.Header.Set(handlers.HeaderAnomalyLeaseToken, lease)
		}
		if err := auth.AuthorizeServiceRequest(r, tenant, "urn:fraud:decision-engine-service", caps, trainer); err != nil {
			t.Fatal(err)
		}
		w := httptest.NewRecorder()
		engine.ServeHTTP(w, r)
		out := reply{code: w.Code}
		_ = json.Unmarshal(w.Body.Bytes(), &out.body)
		if strings.Contains(w.Body.String(), lease) && lease != "" {
			t.Fatalf("a submission response echoes the lease token: %s", w.Body.String())
		}
		return out
	}
	if got := submit(uuid.NewString(), rejected, ""); got.code != http.StatusBadRequest || errCode(got) != "invalid_request" {
		t.Fatalf("submission without the lease token = %d %v", got.code, got.body)
	}
	if got := submit(uuid.NewString(), rejected, uuid.NewString()); got.code != http.StatusConflict || errCode(got) != anomaly.CodeLeaseLost {
		t.Fatalf("submission with a foreign lease token = %d %v", got.code, got.body)
	}
	rejectedID := uuid.NewString()
	if got := submit(rejectedID, rejected, token); got.code != http.StatusCreated || got.body["accepted"] != false {
		t.Fatalf("parity-failing submission = %d %v", got.code, got.body)
	}
	status := call(http.MethodGet, models+rejectedID, trainer, tenant, caps, "", nil)
	sub, _ := status.body["submission"].(map[string]any)
	if status.code != http.StatusOK || sub["accepted"] != false || sub["status"] != anomaly.ModelStatusRejected || sub["training_request_id"] != requestID ||
		sub["submission_id"] != rejectedID || sub["checksum"] != anomaly.Checksum(rejected) {
		t.Fatalf("submission status = %d %v", status.code, status.body)
	}
	for name, tc := range map[string]struct {
		signer *auth.Signer
		tenant uuid.UUID
		path   string
		code   int
	}{
		"unknown submission":       {trainer, tenant, models + uuid.NewString(), http.StatusNotFound},
		"token for another tenant": {trainer, other, models + rejectedID, http.StatusForbidden},
		"service not granted":      {screening, tenant, models + rejectedID, http.StatusUnauthorized},
		"human principal":          {nil, tenant, models + rejectedID, http.StatusForbidden},
	} {
		if got := call(http.MethodGet, tc.path, tc.signer, tc.tenant, caps, humanToken, nil); got.code != tc.code {
			t.Errorf("submission status, %s = %d %v, want %d", name, got.code, got.body, tc.code)
		}
	}
	_, otherDoc := anomalytest.Build(version.ID, version.ContentHash, anomaly.Inputs(version.Features), anomalytest.GaussianRows(64, 1, 5),
		anomalytest.Options{Trees: 8, SampleSize: 32, Seed: 9})
	otherBytes, _ := json.Marshal(otherDoc)
	conflict := submit(rejectedID, otherBytes, token)
	stored, _ := conflict.body["error"].(map[string]any)["submission"].(map[string]any)
	if conflict.code != http.StatusConflict || errCode(conflict) != anomaly.CodeSubmissionConflict || stored["accepted"] != false || stored["submission_id"] != rejectedID {
		t.Fatalf("submission id reused for other bytes = %d %v", conflict.code, conflict.body)
	}

	// Complete: succeeded needs an accepted submission of this request;
	// failed is recorded once and replays idempotently; anything else with
	// the token afterwards is training_request_finished.
	if got := call(http.MethodPost, internal+"/"+requestID+"/complete", trainer, tenant, caps, "", map[string]any{"lease_token": token, "outcome": "succeeded", "submission_id": uuid.NewString()}); got.code != http.StatusConflict || errCode(got) != anomaly.CodeSubmissionNotFound {
		t.Fatalf("succeeded without a submitted model = %d %v", got.code, got.body)
	}
	if got := call(http.MethodPost, internal+"/"+requestID+"/complete", trainer, tenant, caps, "", map[string]any{"lease_token": token, "outcome": "succeeded", "submission_id": rejectedID}); got.code != http.StatusConflict || errCode(got) != anomaly.CodeSubmissionRejected {
		t.Fatalf("succeeded with a rejected submission = %d %v", got.code, got.body)
	}
	failed := map[string]any{"lease_token": token, "outcome": "failed", "reason_code": "trainer_error", "detail": "out of memory", "rows_used": 0, "rows_excluded": 0}
	done := call(http.MethodPost, internal+"/"+requestID+"/complete", trainer, tenant, caps, "", failed)
	if done.code != http.StatusOK || done.body["training_request"].(map[string]any)["status"] != "failed" ||
		done.body["training_request"].(map[string]any)["outcome_code"] != "trainer_error" {
		t.Fatalf("complete failed = %d %v", done.code, done.body)
	}
	if got := call(http.MethodPost, internal+"/"+requestID+"/complete", trainer, tenant, caps, "", failed); got.code != http.StatusOK {
		t.Fatalf("complete replay = %d %v", got.code, got.body)
	}
	if got := call(http.MethodPost, internal+"/"+requestID+"/complete", trainer, tenant, caps, "", map[string]any{"lease_token": token, "outcome": "skipped", "reason_code": "x"}); got.code != http.StatusConflict || errCode(got) != anomaly.CodeTrainingRequestFinished {
		t.Fatalf("complete with another outcome = %d %v", got.code, got.body)
	}

	// People read the request without the lease token.
	read := call(http.MethodGet, people+"/training-requests/"+requestID, nil, tenant, nil, humanToken, nil)
	if read.code != http.StatusOK {
		t.Fatalf("read request = %d %v", read.code, read.body)
	}
	if _, leaked := read.body["training_request"].(map[string]any)["lease_token"]; leaked {
		t.Fatal("the people's read exposes the lease token")
	}
	list := call(http.MethodGet, people+"/feature-set-versions/"+version.ID+"/training-requests?limit=10", nil, tenant, nil, humanToken, nil)
	if list.code != http.StatusOK || len(list.body["training_requests"].([]any)) != 1 {
		t.Fatalf("list requests = %d %v", list.code, list.body)
	}
	if got := call(http.MethodPost, internal+"/"+requestID+"/heartbeat", trainer, tenant, caps, "", map[string]any{"lease_token": token}); got.code != http.StatusConflict || errCode(got) != anomaly.CodeTrainingRequestFinished {
		t.Fatalf("heartbeat after completion = %d %v", got.code, got.body)
	}

	// Approval routes: the inbox, approve/reject authorization and errors.
	if got := call(http.MethodGet, people+"/approvals", nil, tenant, nil, humanToken, nil); got.code != http.StatusOK {
		t.Fatalf("open approvals = %d %v", got.code, got.body)
	}
	missing := people + "/approvals/" + uuid.NewString()
	if got := call(http.MethodPost, missing+"/approve", nil, tenant, nil, humanToken, map[string]any{"note": "ok"}); got.code != http.StatusForbidden {
		t.Fatalf("approve without anomaly-models:approve = %d %v", got.code, got.body)
	}
	if got := call(http.MethodPost, missing+"/approve", nil, tenant, nil, approverToken, map[string]any{"note": "ok"}); got.code != http.StatusNotFound {
		t.Fatalf("approve an unknown approval = %d %v", got.code, got.body)
	}
	if got := call(http.MethodPost, missing+"/approve", nil, tenant, nil, approverToken, map[string]any{"note": "ok", "model_id": uuid.NewString()}); got.code != http.StatusBadRequest {
		t.Fatalf("approve naming a model = %d %v", got.code, got.body)
	}
	if got := call(http.MethodPost, missing+"/reject", nil, tenant, nil, approverToken, map[string]any{"note": "no", "reason_code": "not_a_reason"}); got.code != http.StatusBadRequest {
		t.Fatalf("reject with an unknown reason = %d %v", got.code, got.body)
	}
	if got := call(http.MethodGet, people+"/models/"+uuid.NewString()+"/comparison/disagreements", nil, tenant, nil, humanToken, nil); got.code != http.StatusForbidden {
		t.Fatalf("disagreements without decisions:read = %d %v", got.code, got.body)
	}
	if got := call(http.MethodGet, people+"/models/"+uuid.NewString()+"/comparison", nil, tenant, nil, humanToken, nil); got.code != http.StatusNotFound {
		t.Fatalf("comparison of an unknown model = %d %v", got.code, got.body)
	}
}
