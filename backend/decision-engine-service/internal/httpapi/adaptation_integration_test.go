package httpapi

import (
	"context"
	"encoding/json"
	"github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/httpapi/handlers"
	"github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/ports"
	"github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/service"
	store "github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/store/postgres"
	auth "github.com/Kwasi-itc/New-fraud-system/backend/platform-auth"
	"github.com/Kwasi-itc/New-fraud-system/backend/platform-auth/authtest"
	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"
)

type assistHTTPModel struct{ ports.DataModelReader }

func (assistHTTPModel) GetTenantModel(context.Context, string) (ports.TenantModel, error) {
	return ports.TenantModel{RevisionID: "fixture-v1", Tables: map[string]ports.TenantModelTable{"transactions": {Name: "transactions", Fields: map[string]ports.TenantModelField{}}}}, nil
}

// Optional browser mode exposes only this test fixture and keeps its disposable
// database until /fixture/stop. It is never compiled into application binaries.
func TestAdaptationHTTPAndBrowserFixture(t *testing.T) {
	if dsn := os.Getenv("ADAPTATION_TEST_DATABASE_URL"); dsn != "" {
		t.Setenv("AUTH_PREFLIGHT_TEST_DATABASE_URL", dsn)
	}
	db := authtest.SharedDatabase(t)
	ctx := context.Background()
	tenant := uuid.MustParse("11111111-1111-4111-8111-111111111111")
	run, id := uuid.NewString(), uuid.NewString()
	verifier, token := authtest.HumanIdentity(t, tenant, "adaptation:read", "adaptation:run", "adaptation:review", "adaptation:approve", "scenarios:write", "scenarios:read")
	principal, err := verifier.Verify(token)
	if err != nil {
		t.Fatal(err)
	}
	exec := func(stmt string, args ...any) {
		t.Helper()
		if _, e := db.Exec(ctx, stmt, args...); e != nil {
			t.Fatal(e)
		}
	}
	exec(`INSERT INTO core.tenants(id,name,schema_name,status,created_at,updated_at) VALUES($1,'AI Assist browser fixture','ai_assist_fixture','active',now(),now())`, tenant)
	exec(`INSERT INTO identity.users(id,display_name) VALUES($1,'Fixture reviewer')`, principal.Subject)
	exec(`INSERT INTO identity.memberships(tenant_id,user_id,roles) VALUES($1,$2,ARRAY['tenant_admin'])`, tenant, principal.Subject)
	exec(`INSERT INTO identity.sessions(id,digest,tenant_id,user_id,expires_at,idle_until) VALUES($1,$2,$3,$4,now()+interval '1 hour',now()+interval '1 hour')`, principal.SessionID, []byte(principal.SessionID.String()), tenant, principal.Subject)
	exec(`INSERT INTO core.adaptation_runs(tenant_id,id,window_start,window_end,status) VALUES($1,$2,date_trunc('hour',now())-interval '1 hour',date_trunc('hour',now()),'running')`, tenant, run)
	content := json.RawMessage(`{"kind":"new_scenario","title":"Review transfer velocity","object_type":"transactions","scenario_id":null,"baseline_iteration_id":null,"rationale":"Repeated transfers approved below the individual amount threshold","observation_ids":["repeated-transfers"],"limitations":["Synthetic fixture; provisional score"],"definition":{"trigger_formula_json":"{\"constant\":true}","score_review_threshold":50,"score_block_and_review_threshold":75,"score_decline_threshold":100,"scoring_calibration":{"status":"provisional","limitations":["No labels"]},"rules":[{"name":"Repeated transfers","description":"Synthetic fixture condition","stable_rule_id":"","formula_json":"{\"constant\":true}","score_modifier":50,"score_justification":{"rationale":"Provisional review signal","relative_weight_explanation":"Review only","standalone_outcome":"review"}}]}}`)
	exec(`INSERT INTO core.adaptation_proposals(tenant_id,id,run_id,fingerprint) VALUES($1,$2,$3,$4)`, tenant, id, run, strings.ReplaceAll(id, "-", "")+strings.ReplaceAll(id, "-", ""))
	exec(`INSERT INTO core.adaptation_proposal_revisions(tenant_id,proposal_id,revision,content,validation) VALUES($1,$2,1,$3,'{"valid":true}')`, tenant, id, content)
	result := json.RawMessage(`{"schema_version":4,"summary":"Repeated subthreshold transfers","observations":[{"observation_id":"repeated-transfers","title":"Repeated 9000 USD transfers","category":"suspicious_pattern","confidence":"medium","details":"Repeated transfers were approved at zero score","analysis":"The individual amount rule did not detect repetition; legitimate batch activity remains possible.","relevant_entities":[],"evidence":[{"evidence_id":"decision:fixture","explanation":"A sampled transfer was approved","record":{"source_type":"decision","transaction_id":"payment-1","request_body":{"fields":{"amount":9000,"currency":"USD"}},"evaluation":{"outcome":"approve","score":0,"rule_executions":[{"rule_name":"Amount above 10000","outcome":"no_hit","score_modifier":0}]}}}]}],"proposals":[]}`)
	exec(`UPDATE core.adaptation_runs SET status='completed',result=$3 WHERE tenant_id=$1 AND id=$2`, tenant, run, result)
	exec(`INSERT INTO core.adaptation_run_proposals(tenant_id,run_id,position,proposal_id,revision,duplicate,observation_ids) VALUES($1,$2,0,$3,1,false,'["repeated-transfers"]')`, tenant, run, id)
	gin.SetMode(gin.TestMode)
	engine := gin.New()
	router := auth.NewRouter(engine, verifier)
	repo := store.NewAdaptationRepository(db)
	handler := handlers.AdaptationHandler{Read: service.AdaptationService{Reader: repo}, Review: service.AdaptationReviewService{Reader: repo, Tx: store.NewTransactionManager(db), Validator: service.NewValidationService(assistHTTPModel{}, nil, nil, nil)}, Runs: service.AdaptationRunService{Tx: store.NewTransactionManager(db)}, Settings: service.AdaptationSettingsService{Tx: store.NewTransactionManager(db)}}
	registerAdaptationRoutes(router.Group("/v1"), handler)
	request := func(method, path, body string, credentials bool) *httptest.ResponseRecorder {
		r := httptest.NewRequest(method, path, strings.NewReader(body))
		if credentials {
			r.Header.Set("Authorization", "Bearer "+token)
		}
		r.Header.Set("Idempotency-Key", uuid.NewString())
		w := httptest.NewRecorder()
		engine.ServeHTTP(w, r)
		return w
	}
	base := "/v1/tenants/" + tenant.String() + "/adaptation/"
	// Opt-in: no settings row means model calls are off and nothing is queued.
	if w := request("GET", base+"settings", "", true); w.Code != 200 || !strings.Contains(w.Body.String(), `"explicit": false`) || !strings.Contains(w.Body.String(), `"model_calls_enabled": false`) {
		t.Fatalf("default settings: %d %s", w.Code, w.Body)
	}
	if w := request("POST", base+"run-requests", "{}", true); w.Code != 409 || w.Body.String() != `{"error":{"code":"model_calls_disabled","message":"`+service.ModelCallsDisabledMessage+`"}}` {
		t.Fatalf("request without opt-in: %d %s", w.Code, w.Body)
	}
	if w := request("PUT", base+"settings", `{"model_calls_enabled":true,"expected_version":0}`, true); w.Code != 403 {
		t.Fatalf("opt-in without %s: %d %s", service.SettingsChangeCapability, w.Code, w.Body)
	}
	if w := request("GET", base+"settings/events?limit=5", "", true); w.Code != 200 || w.Body.String() != `{"events":[],"pagination":{"has_more":false}}` {
		t.Fatalf("events: %d %s", w.Code, w.Body)
	}
	exec(`INSERT INTO core.adaptation_tenant_settings(tenant_id,model_calls_enabled,updated_by) VALUES($1,true,'fixture')`, tenant)
	queued := request("POST", base+"run-requests", "{}", true)
	if queued.Code != 202 {
		t.Fatalf("queue endpoint: %d %s", queued.Code, queued.Body)
	}
	var queuedRequest struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(queued.Body.Bytes(), &queuedRequest); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{"run-requests", "run-requests/" + queuedRequest.ID} {
		if w := request("GET", base+path, "", true); w.Code != 200 {
			t.Fatalf("request read: %d %s", w.Code, w.Body)
		}
	}
	if w := request("POST", base+"run-requests", "{}", true); w.Code != 409 {
		t.Fatalf("duplicate pending request: %d", w.Code)
	}
	for _, body := range []string{`{"requested_by":"forged"}`, `null`, `{} {}`, `{"window_start":"not-a-time","window_end":"not-a-time"}`, `{"window_start":"2026-01-01T00:00:00Z"}`} {
		if w := request("POST", base+"run-requests", body, true); w.Code != 400 {
			t.Fatalf("invalid manual request: %d", w.Code)
		}
	}
	// Leave the retained browser fixture free to exercise its own manual command.
	exec(`UPDATE core.adaptation_run_requests SET status='failed',failure_code='fixture_cleanup',finished_at=now() WHERE tenant_id=$1 AND id=$2`, tenant, queuedRequest.ID)
	for _, path := range []string{"reference-options?kind=entity", "reference-options?kind=scenario", "summary", "runs", "runs/" + run, "runs/" + run + "/events", "runs/" + run + "/attempts", "runs/" + run + "/proposals", "observations", "runs/" + run + "/observations/repeated-transfers", "runs/" + run + "/observations/repeated-transfers/evidence", "runs/" + run + "/observations/repeated-transfers/evidence/decision:fixture", "proposals", "proposals/" + id, "proposals/" + id + "/feedback"} {
		w := request("GET", base+path, "", true)
		if w.Code != 200 || !json.Valid(w.Body.Bytes()) {
			t.Fatalf("%s: %d %s", path, w.Code, w.Body)
		}
	}
	if w := request("GET", base+"summary", "", false); w.Code != 401 {
		t.Fatal("unsigned read accepted")
	}
	if os.Getenv("AI_ASSIST_BROWSER_FIXTURE") == "1" {
		stop := make(chan struct{}, 1)
		engine.GET("/fixture/session", func(c *gin.Context) {
			c.JSON(200, gin.H{"access_token": token, "session": gin.H{"id": principal.SessionID.String(), "user_id": principal.Subject, "tenant_id": tenant.String(), "name": "Fixture reviewer", "roles": []string{"tenant_admin"}, "capabilities": []string{"adaptation:read", "adaptation:run", "adaptation:review", "adaptation:approve", "scenarios:write", "scenarios:read"}, "version": 1, "expires_at": time.Now().Add(time.Minute)}})
		})
		engine.GET("/fixture/meta", func(c *gin.Context) { c.JSON(200, gin.H{"tenant": tenant, "run": run, "proposal": id}) })
		engine.GET("/fixture/health", func(c *gin.Context) { c.Status(204) })
		engine.POST("/fixture/stop", func(c *gin.Context) {
			c.Status(204)
			select {
			case stop <- struct{}{}:
			default:
			}
		})
		server := &http.Server{Addr: ":3198", Handler: engine, ReadHeaderTimeout: 5 * time.Second}
		go func() {
			if e := server.ListenAndServe(); e != nil && e != http.ErrServerClosed {
				t.Error(e)
				stop <- struct{}{}
			}
		}()
		t.Log("Retained synthetic HTTP/browser fixture ready on test port 3198")
		select {
		case <-stop:
		case <-time.After(90 * time.Second):
			t.Error("browser fixture was not stopped")
		}
		shutdown, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = server.Shutdown(shutdown)
		var count int
		if e := db.QueryRow(ctx, `SELECT count(*) FROM core.adaptation_draft_materializations WHERE tenant_id=$1`, tenant).Scan(&count); e != nil || count != 1 {
			t.Fatalf("browser approval materializations=%d: %v", count, e)
		}
	} else {
		w := request("POST", base+"proposals/"+id+"/feedback", `{"revision":1,"expected_review_version":0,"action":"reject","reason_code":"insufficient_evidence","explanation":"Need more examples"}`, true)
		if w.Code != 200 {
			t.Fatalf("real identity review: %d %s", w.Code, w.Body)
		}
	}
}
