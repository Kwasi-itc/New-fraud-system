package main

import (
	"bytes"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	identity "github.com/Kwasi-itc/New-fraud-system/backend/platform-auth"
	"github.com/golang-jwt/jwt/v5"
)

func TestContractUsesSignedTenantModelAndReturnsRealValidation(t *testing.T) {
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	keyFile := filepath.Join(t.TempDir(), "test.pem")
	if err := os.WriteFile(keyFile, pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)}), 0600); err != nil {
		t.Fatal(err)
	}
	tenant := "11111111-1111-4111-8111-111111111111"
	requests := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests++
		if r.Method != "GET" || r.URL.Path != "/v1/tenants/"+tenant+"/data-model" {
			t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
			w.WriteHeader(400)
			return
		}
		var claims identity.Claims
		_, err := jwt.ParseWithClaims(strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer "), &claims,
			func(*jwt.Token) (any, error) { return &key.PublicKey, nil }, jwt.WithValidMethods([]string{"RS256"}), jwt.WithAudience("urn:fraud:data-model-service"), jwt.WithIssuer("urn:fraud:service:adaptation-review"))
		if err != nil || claims.TenantID.String() != tenant || len(claims.Capabilities) != 1 || claims.Capabilities[0] != "models:read" {
			t.Errorf("invalid model read authorization: %v", err)
			w.WriteHeader(403)
			return
		}
		_, _ = w.Write([]byte(`{"data_model":{"revision_id":"rev-1","ingestion_contract":{"record_lookup_field":"object_id"},"tables":{"transactions":{"name":"transactions","fields":{"amount":{"name":"amount","data_type":"float"}}}}}}`))
	}))
	defer server.Close()
	t.Setenv("DATA_MODEL_SERVICE_URL", server.URL)
	t.Setenv("PLATFORM_AUTH_SIGNING_KEY_FILE", keyFile)
	t.Setenv("PLATFORM_AUTH_SIGNING_KEY_ID", "test-key")
	t.Setenv("PLATFORM_AUTH_SERVICE_ID", "adaptation-review")
	var output bytes.Buffer
	input := `{"tenant_id":"` + tenant + `","candidates":[{"object_type":"transactions","trigger_formula":{"constant":true},"score_review_threshold":1,"score_block_and_review_threshold":10,"score_decline_threshold":20,"rules":[{"name":"Missing field","formula":{"function":"gt","children":[{"function":"field_ref","named_children":{"field":{"constant":"missing"}}},{"constant":10}]},"score_modifier":5}]}]}`
	if err := run(strings.NewReader(input), &output); err != nil {
		t.Fatal(err)
	}
	var result struct {
		Validations []struct {
			Valid bool `json:"valid"`
		} `json:"validations"`
		Functions []any `json:"rule_functions"`
	}
	if err := json.Unmarshal(output.Bytes(), &result); err != nil {
		t.Fatal(err)
	}
	if len(result.Validations) != 1 || result.Validations[0].Valid || len(result.Functions) == 0 || requests != 1 {
		t.Fatalf("unexpected response: %s", output.String())
	}
	for _, bad := range []string{`{"tenant_id":"bad"}`, `{"tenant_id":"` + tenant + `","extra":true}`, `{"tenant_id":"` + tenant + `"} {}`} {
		if err := run(strings.NewReader(bad), &bytes.Buffer{}); err == nil {
			t.Fatalf("accepted invalid request %s", bad)
		}
	}
}
