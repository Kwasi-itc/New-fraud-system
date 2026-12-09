package httpapi

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"

	"github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/httpapi/handlers"
	"github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/service"
	store "github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/store/postgres"
	auth "github.com/Kwasi-itc/New-fraud-system/backend/platform-auth"
	"github.com/Kwasi-itc/New-fraud-system/backend/platform-auth/authtest"
)

type caseTrainingIDs struct{}

func (caseTrainingIDs) New() uuid.UUID { return uuid.New() }

type caseTrainingClock struct{}

func (caseTrainingClock) Now() time.Time { return time.Now().UTC() }

// TestCaseTrainingStateHTTPContract exercises the receiver exactly as
// case-manager-worker calls it (TRAINING_STATE_CONTRACT.md): signed service
// token for audience urn:fraud:decision-engine-service with the
// training-exclusions:case-events capability, Idempotency-Key = event_id, and
// the production route policy, against the real shared schema.
func TestCaseTrainingStateHTTPContract(t *testing.T) {
	if dsn := os.Getenv("ADAPTATION_TEST_DATABASE_URL"); dsn != "" {
		t.Setenv("AUTH_PREFLIGHT_TEST_DATABASE_URL", dsn)
	}
	db := authtest.SharedDatabase(t)
	ctx := context.Background()
	tenant, other := uuid.New(), uuid.New()
	decision, scenario, iteration := uuid.NewString(), uuid.NewString(), uuid.NewString()
	for _, stmt := range []string{
		`INSERT INTO core.tenants(id,name,schema_name,status,created_at,updated_at) VALUES($1,'Case training','case_training_fixture','active',now(),now())`,
	} {
		if _, err := db.Exec(ctx, stmt, tenant); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := db.Exec(ctx, `INSERT INTO core.scenarios(id,tenant_id,name,trigger_object_type,created_at,updated_at) VALUES($1,$2,'Payments','transactions',now(),now())`, scenario, tenant); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(ctx, `INSERT INTO core.scenario_iterations(id,scenario_id,tenant_id,version,status,created_at) VALUES($1,$2,$3,1,'live',now())`, iteration, scenario, tenant); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(ctx, `INSERT INTO core.decisions(id,tenant_id,scenario_id,scenario_iteration_id,object_id,object_type,outcome,created_at) VALUES($1,$2,$3,$4,'txn-http','transactions','review',now())`, decision, tenant, scenario, iteration); err != nil {
		t.Fatal(err)
	}

	worker := authtest.ServiceSigner(t, "case-manager-worker")
	screening := authtest.ServiceSigner(t, "screening-service")
	humanVerifier, humanToken := authtest.HumanIdentity(t, tenant, service.CapabilityTrainingExclusionsCaseEvents)
	verifier := authtest.MergeVerifiers(
		authtest.ServiceVerifier(t, worker, "urn:fraud:decision-engine-service"),
		authtest.ServiceVerifier(t, screening, "urn:fraud:decision-engine-service"),
		humanVerifier,
	)
	gin.SetMode(gin.TestMode)
	engine := gin.New()
	router := auth.NewRouter(engine, verifier)
	registerCaseTrainingStateRoute(router.Group("/internal"), handlers.CaseTrainingStateHandler{Service: service.CaseTrainingStateService{
		Store: store.CaseTrainingStateRepository{DB: db}, IDs: caseTrainingIDs{}, Clock: caseTrainingClock{},
	}})

	type sent struct {
		code int
		body map[string]any
	}
	post := func(signer *auth.Signer, tokenTenant uuid.UUID, caps []string, body string, idempotencyKey string) sent {
		t.Helper()
		r := httptest.NewRequest(http.MethodPost, "/internal/case-training-state", strings.NewReader(body))
		r.Header.Set("Content-Type", "application/json")
		if idempotencyKey != "" {
			r.Header.Set("Idempotency-Key", idempotencyKey)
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
		out := sent{code: w.Code}
		_ = json.Unmarshal(w.Body.Bytes(), &out.body)
		return out
	}
	caseID := uuid.NewString()
	event := func(eventID string, seq int64, kind, status, outcome string, extra string) string {
		statusJSON, outcomeJSON := "null", "null"
		if status != "" {
			statusJSON = `"` + status + `"`
		}
		if outcome != "" {
			outcomeJSON = `"` + outcome + `"`
		}
		return fmt.Sprintf(`{"schema_version":1,"event_id":%q,"tenant_id":%q,"case_id":%q,"decision_id":%q,"sequence":%d,"event":%q,"case_status":%s,"outcome":%s,"occurred_at":"2026-12-03T09:00:00.123456Z"%s}`,
			eventID, tenant, caseID, decision, seq, kind, statusJSON, outcomeJSON, extra)
	}
	caps := []string{service.CapabilityTrainingExclusionsCaseEvents}

	linked := uuid.NewString()
	if got := post(worker, tenant, caps, event(linked, 18342, "linked", "open", "", `,"future_field":{"x":1}`), linked); got.code != 200 || got.body["status"] != "applied" || got.body["change"] != "inserted" {
		t.Fatalf("apply (with an unknown field) = %d %v", got.code, got.body)
	}
	if got := post(worker, tenant, caps, event(linked, 18342, "linked", "open", "", ""), linked); got.code != 200 || got.body["status"] != "stale" || got.body["applied"] != false {
		t.Fatalf("duplicate = %d %v", got.code, got.body)
	}
	closed := uuid.NewString()
	if got := post(worker, tenant, caps, event(closed, 18400, "closed", "closed", "false_positive", ""), closed); got.code != 200 || got.body["change"] != "reversed" {
		t.Fatalf("close = %d %v", got.code, got.body)
	}
	var active bool
	if err := db.QueryRow(ctx, `SELECT active FROM core.training_exclusions_v1 WHERE tenant_id=$1 AND decision_id=$2 AND source='open_case'`, tenant, decision).Scan(&active); err != nil || active {
		t.Fatalf("view active = %v %v", active, err)
	}

	unknownDecision := strings.Replace(event(uuid.NewString(), 5, "linked", "open", "", ""), decision, uuid.NewString(), 1)
	if got := post(worker, tenant, caps, unknownDecision, ""); got.code != 200 || got.body["status"] != "decision_not_found" {
		t.Fatalf("unknown decision = %d %v", got.code, got.body)
	}

	for name, tc := range map[string]struct {
		body, key string
		code      int
	}{
		"not json":                {`{"schema_version":`, "", 400},
		"two objects":             {event(uuid.NewString(), 1, "linked", "open", "", "") + `{}`, "", 400},
		"missing sequence":        {strings.Replace(event(uuid.NewString(), 1, "linked", "open", "", ""), `"sequence":1,`, "", 1), "", 400},
		"outcome while open":      {event(uuid.NewString(), 1, "linked", "open", "confirmed_risk", ""), "", 400},
		"closed without outcome":  {event(uuid.NewString(), 1, "closed", "closed", "", ""), "", 400},
		"unknown case_status":     {event(uuid.NewString(), 1, "linked", "pending", "", ""), "", 400},
		"bad occurred_at":         {strings.Replace(event(uuid.NewString(), 1, "linked", "open", "", ""), "2026-12-03T09:00:00.123456Z", "yesterday", 1), "", 400},
		"idempotency key differs": {event(uuid.NewString(), 1, "linked", "open", "", ""), uuid.NewString(), 400},
		"future schema version":   {strings.Replace(event(uuid.NewString(), 1, "linked", "open", "", ""), `"schema_version":1`, `"schema_version":2`, 1), "", 422},
	} {
		if got := post(worker, tenant, caps, tc.body, tc.key); got.code != tc.code {
			t.Errorf("%s = %d %v, want %d", name, got.code, got.body, tc.code)
		}
	}

	reopen := event(uuid.NewString(), 18500, "reopened", "open", "", "")
	for name, tc := range map[string]struct {
		signer *auth.Signer
		tenant uuid.UUID
		caps   []string
		code   int
	}{
		"token for another tenant":       {worker, other, caps, 403},
		"worker without the capability":  {worker, tenant, []string{"decisions:read"}, 403},
		"service not granted capability": {screening, tenant, caps, 401},
		// The capability is service-only in the catalog: a human token claiming
		// it is rejected at verification, before the principal-type check.
		"human principal with capability": {nil, tenant, nil, 401},
	} {
		if got := post(tc.signer, tc.tenant, tc.caps, reopen, ""); got.code != tc.code {
			t.Errorf("%s = %d %v, want %d", name, got.code, got.body, tc.code)
		}
	}
	var last int64
	if err := db.QueryRow(ctx, `SELECT last_sequence FROM core.case_training_states WHERE tenant_id=$1 AND decision_id=$2`, tenant, decision).Scan(&last); err != nil || last != 18400 {
		t.Fatalf("rejected requests changed state: %d %v", last, err)
	}
}
