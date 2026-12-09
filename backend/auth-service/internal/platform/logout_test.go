package platform

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/Kwasi-itc/New-fraud-system/backend/auth-service/internal/oidcprovider"
)

// fakeLogoutProvider serves only discovery; down switches it to HTTP 503 so
// CheckReachable fails like an unreachable identity provider.
func fakeLogoutProvider(t *testing.T) (*oidcprovider.Provider, *atomic.Bool) {
	t.Helper()
	down := &atomic.Bool{}
	var origin string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if down.Load() {
			http.Error(w, "unavailable", http.StatusServiceUnavailable)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"issuer": origin, "authorization_endpoint": origin + "/auth", "token_endpoint": origin + "/token",
			"jwks_uri": origin + "/certs", "code_challenge_methods_supported": []string{"S256"}, "end_session_endpoint": origin + "/logout"})
	}))
	t.Cleanup(server.Close)
	origin = server.URL
	p, err := oidcprovider.New(context.Background(), oidcprovider.Config{Environment: "development", IssuerURL: origin, ClientID: "fraud-auth", ClientSecret: "private",
		RedirectURL: "http://app.test/api/auth/callback", PostLogoutRedirectURL: "http://app.test/api/auth/logged-out"})
	if err != nil {
		t.Fatal(err)
	}
	return p, down
}

type logoutResult struct {
	Revoked        bool           `json:"revoked"`
	ProviderLogout providerLogout `json:"provider_logout"`
}

func postLogout(t *testing.T, api http.Handler, token, session string) (int, logoutResult) {
	t.Helper()
	body, _ := json.Marshal(map[string]string{"session": session})
	req := httptest.NewRequest("POST", "/internal/logout", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	rec := httptest.NewRecorder()
	api.ServeHTTP(rec, req)
	var out logoutResult
	if rec.Code == 200 {
		if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
			t.Fatal(err)
		}
	}
	return rec.Code, out
}

func endSessionQuery(t *testing.T, result logoutResult) url.Values {
	t.Helper()
	if result.ProviderLogout.Status != "redirect" || len(result.ProviderLogout.State) < 32 {
		t.Fatalf("provider logout not requested: %+v", result.ProviderLogout)
	}
	u, err := url.Parse(result.ProviderLogout.URL)
	if err != nil || u.Path != "/logout" {
		t.Fatalf("end-session URL invalid: %q", result.ProviderLogout.URL)
	}
	q := u.Query()
	if q.Get("state") != result.ProviderLogout.State || q.Get("client_id") != "fraud-auth" || q.Get("post_logout_redirect_uri") != "http://app.test/api/auth/logged-out" {
		t.Fatalf("end-session parameters invalid: %v", q)
	}
	return q
}

// Runs without a database: unknown or malformed cookie secrets never reach SQL.
func TestBrowserLogoutWithoutKnownSessionStillEndsProviderSession(t *testing.T) {
	provider, down := fakeLogoutProvider(t)
	bff, token := testBFF(t)
	api := (Server{Provider: provider, Verifier: bff, Logger: slog.New(slog.NewTextHandler(io.Discard, nil))}).Handler()
	if status, _ := postLogout(t, api, "", "anything"); status != 401 {
		t.Fatalf("unauthenticated caller status %d", status)
	}
	status, result := postLogout(t, api, token, "not-a-session-secret")
	if status != 200 || result.Revoked {
		t.Fatalf("status %d result %+v", status, result)
	}
	if q := endSessionQuery(t, result); q.Has("id_token_hint") {
		t.Fatal("hint invented for an unknown session")
	}
	_, again := postLogout(t, api, token, "not-a-session-secret")
	if again.ProviderLogout.State == result.ProviderLogout.State {
		t.Fatal("logout state reused")
	}
	down.Store(true)
	status, result = postLogout(t, api, token, "not-a-session-secret")
	if status != 200 || result.ProviderLogout.Status != "unavailable" || result.ProviderLogout.URL != "" {
		t.Fatalf("unreachable provider reported as redirect: %d %+v", status, result)
	}
}

func TestBrowserLogoutRevokesSessionAndConsumesProviderHint(t *testing.T) {
	s, tenant := fixture(t)
	ctx := context.Background()
	provider, down := fakeLogoutProvider(t)
	bff, token := testBFF(t)
	api := (Server{Store: s, Provider: provider, Verifier: bff, Logger: slog.New(slog.NewTextHandler(io.Discard, nil))}).Handler()
	if _, err := s.Provision(ctx, tenant, "https://provider.test", "logout-user", "Logout User", []string{"case_investigator"}); err != nil {
		t.Fatal(err)
	}
	identity := func(hint string) oidcprovider.Identity {
		return oidcprovider.Identity{IDToken: hint, Issuer: "https://provider.test", Subject: "logout-user", Name: "Logout User", Email: "logout@example.test", EmailVerified: true}
	}
	hint := "header.payload-" + strings.Repeat("x", 20) + ".signature"
	raw, err := s.CreateSessionForIdentity(ctx, identity(hint), tenant)
	if err != nil {
		t.Fatal(err)
	}
	var stored *string
	if err = s.DB.QueryRow(ctx, `SELECT provider_id_token FROM identity.sessions WHERE digest=$1`, digest(raw)).Scan(&stored); err != nil || stored == nil || *stored != hint {
		t.Fatalf("provider hint not stored: %v %v", stored, err)
	}
	other, err := s.CreateSessionForIdentity(ctx, identity("other.browser.token"), tenant)
	if err != nil {
		t.Fatal(err)
	}

	status, result := postLogout(t, api, token, raw)
	if status != 200 || !result.Revoked {
		t.Fatalf("status %d result %+v", status, result)
	}
	if q := endSessionQuery(t, result); q.Get("id_token_hint") != hint {
		t.Fatal("stored hint not used")
	}
	if _, err = s.Resolve(ctx, raw); err == nil {
		t.Fatal("signed-out session still resolves")
	}
	if err = s.DB.QueryRow(ctx, `SELECT provider_id_token FROM identity.sessions WHERE digest=$1`, digest(raw)).Scan(&stored); err != nil || stored != nil {
		t.Fatal("provider hint retained after sign-out", err)
	}
	if _, err = s.Resolve(ctx, other); err != nil {
		t.Fatal("another browser's session was ended", err)
	}
	var audits int
	if err = s.DB.QueryRow(ctx, `SELECT count(*) FROM identity.audit_events WHERE tenant_id=$1 AND action='session.revoked'`, tenant).Scan(&audits); err != nil || audits != 1 {
		t.Fatal("sign-out audit missing", audits, err)
	}

	// Repeat sign-out is idempotent: no new audit, no hint, still a provider request.
	status, result = postLogout(t, api, token, raw)
	if status != 200 || result.Revoked || endSessionQuery(t, result).Has("id_token_hint") {
		t.Fatalf("repeat sign-out: %d %+v", status, result)
	}
	if err = s.DB.QueryRow(ctx, `SELECT count(*) FROM identity.audit_events WHERE tenant_id=$1 AND action='session.revoked'`, tenant).Scan(&audits); err != nil || audits != 1 {
		t.Fatal("repeat sign-out audited again", audits, err)
	}

	// An application session that lapsed still ends the provider session.
	if _, err = s.DB.Exec(ctx, `UPDATE identity.sessions SET idle_until=now()-interval '1 minute' WHERE digest=$1`, digest(other)); err != nil {
		t.Fatal(err)
	}
	if status, result = postLogout(t, api, token, other); status != 200 || endSessionQuery(t, result).Get("id_token_hint") != "other.browser.token" {
		t.Fatalf("lapsed session hint missing: %d %+v", status, result)
	}

	// Provider outage: the application session is still revoked and the
	// caller is told the provider session may remain.
	third, err := s.CreateSessionForIdentity(ctx, identity("third.browser.token"), tenant)
	if err != nil {
		t.Fatal(err)
	}
	down.Store(true)
	status, result = postLogout(t, api, token, third)
	if status != 200 || !result.Revoked || result.ProviderLogout.Status != "unavailable" || result.ProviderLogout.URL != "" {
		t.Fatalf("outage sign-out: %d %+v", status, result)
	}
	if _, err = s.Resolve(ctx, third); err == nil {
		t.Fatal("session survived sign-out during provider outage")
	}

	// Sessions without a stored hint (created before v8 or by an operator) are ended too.
	down.Store(false)
	legacy, err := s.CreateSession(ctx, "https://provider.test", "logout-user")
	if err != nil {
		t.Fatal(err)
	}
	if status, result = postLogout(t, api, token, legacy); status != 200 || !result.Revoked || endSessionQuery(t, result).Has("id_token_hint") {
		t.Fatalf("legacy session sign-out: %d %+v", status, result)
	}
	if _, err = s.Resolve(ctx, legacy); err == nil {
		t.Fatal("legacy session survived sign-out")
	}
}
