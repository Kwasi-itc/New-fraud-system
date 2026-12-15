package ingestion

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/ports"
	"github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/requestctx"
	auth "github.com/Kwasi-itc/New-fraud-system/backend/platform-auth"
	"github.com/Kwasi-itc/New-fraud-system/backend/platform-auth/authtest"
	"github.com/google/uuid"
)

func TestEnsureRollupDefinitionUsesTenantScopedServiceAuthority(t *testing.T) {
	const audience = "urn:fraud:ingestion-service"
	tenant := uuid.New()
	user := uuid.NewString()
	signer := authtest.ServiceSigner(t, "decision-engine-service")
	verifier := authtest.ServiceVerifier(t, signer, audience)
	ctx := auth.WithOrigin(requestctx.WithRequestID(context.Background(), "rollup-req"), auth.Origin{Type: auth.PrincipalUser, ID: user, TenantID: tenant})
	want := ports.RollupDefinitionRequest{TableName: "wallet_transactions", GroupField: "merchant_id", TimeField: "created_at", ValueField: "object_id"}
	for _, code := range []int{http.StatusCreated, http.StatusOK, http.StatusConflict, http.StatusForbidden} {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			token, err := auth.Bearer(r.Header.Get("Authorization"))
			if err != nil {
				t.Error(err)
				return
			}
			p, err := verifier.Verify(token)
			if err != nil || !p.IsService() || p.TenantID != tenant || p.OrigID != user || p.OrigType != auth.PrincipalUser || !p.Can("rollups:register") || p.Can("ingest:write") || p.Can("records:read") {
				t.Errorf("unexpected principal %+v: %v", p, err)
			}
			if r.Method != http.MethodPost || r.URL.Path != "/internal/tenants/"+tenant.String()+"/rollups" || r.Header.Get("Content-Type") != "application/json" || r.Header.Get("X-Request-ID") != "rollup-req" {
				t.Errorf("unexpected request: %s %s %v", r.Method, r.URL, r.Header)
			}
			var got ports.RollupDefinitionRequest
			if err := json.NewDecoder(r.Body).Decode(&got); err != nil || got != want {
				t.Errorf("body = %+v, %v", got, err)
			}
			w.WriteHeader(code)
		}))
		client := NewHTTPClient(server.URL, time.Second).WithSigner(signer)
		err := client.EnsureRollupDefinition(ctx, tenant.String(), want)
		server.Close()
		if code == http.StatusCreated || code == http.StatusOK {
			if err != nil {
				t.Fatal(err)
			}
		} else if !IsStatusError(err, "ingestion-service", code) {
			t.Fatalf("status %d error = %v", code, err)
		}
	}
}
