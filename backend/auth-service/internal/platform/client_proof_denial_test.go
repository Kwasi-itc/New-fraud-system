package platform

import (
	"bytes"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	auth "github.com/Kwasi-itc/New-fraud-system/backend/platform-auth"
	"github.com/golang-jwt/jwt/v5"
	"github.com/google/uuid"
)

func TestClientProofDenialUnwrapsToErrDenied(t *testing.T) {
	err := denyClientProof(denyUnknownOrInactiveKey)
	if !errors.Is(err, ErrDenied) {
		t.Fatalf("denial must match ErrDenied: %v", err)
	}
	reason, offset, ok := clientProofDenial(err)
	if !ok || reason != denyUnknownOrInactiveKey || offset != nil {
		t.Fatalf("got reason=%q offset=%v ok=%v", reason, offset, ok)
	}
	if _, _, ok := clientProofDenial(ErrDenied); ok {
		t.Fatal("plain ErrDenied carries no reason")
	}
}

func TestClassifyAssertionFailure(t *testing.T) {
	now := time.Date(2026, 12, 7, 13, 41, 2, 0, time.UTC)
	claims := func(iat time.Time) *jwt.RegisteredClaims {
		return &jwt.RegisteredClaims{IssuedAt: jwt.NewNumericDate(iat), ExpiresAt: jwt.NewNumericDate(iat.Add(time.Minute))}
	}
	cases := []struct {
		name       string
		claims     *jwt.RegisteredClaims
		reason     string
		wantOffset *int64
	}{
		{"client clock ahead beyond leeway", claims(now.Add(463 * time.Second)), denyAssertionNotYetValid, ptr(463)},
		{"client clock behind beyond lifetime", claims(now.Add(-2 * time.Minute)), denyAssertionExpired, ptr(-120)},
		{"within leeway is another failure", claims(now.Add(auth.ClockLeeway)), denyAssertionInvalid, nil},
		{"fresh assertion is another failure", claims(now), denyAssertionInvalid, nil},
		{"missing iat", &jwt.RegisteredClaims{ExpiresAt: jwt.NewNumericDate(now.Add(time.Minute))}, denyAssertionInvalid, nil},
		{"missing exp", &jwt.RegisteredClaims{IssuedAt: jwt.NewNumericDate(now)}, denyAssertionInvalid, nil},
		{"no claims", nil, denyAssertionInvalid, nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := classifyAssertionFailure(tc.claims, now)
			if !errors.Is(err, ErrDenied) {
				t.Fatalf("not a denial: %v", err)
			}
			reason, offset, _ := clientProofDenial(err)
			if reason != tc.reason {
				t.Fatalf("reason %q, want %q", reason, tc.reason)
			}
			if (offset == nil) != (tc.wantOffset == nil) || offset != nil && *offset != *tc.wantOffset {
				t.Fatalf("offset %v, want %v", offset, tc.wantOffset)
			}
		})
	}
}

func ptr(v int64) *int64 { return &v }

func TestOAuthTokenLogsDenialReasonWithGenericResponse(t *testing.T) {
	const assertion = "eyJhbGciOiJSUzI1NiJ9.secret-assertion-body.sig"
	for _, tc := range []struct {
		name   string
		server Server
		form   url.Values
		reason string
	}{
		{"endpoint not configured", Server{}, url.Values{}, denyTokenEndpointNotConfigured},
		{"audience mismatch", Server{TokenEndpointURL: "http://gateway.test/oauth/token", Replay: auth.NewReplayCache(10)},
			url.Values{"audience": {"other-audience"}}, denyAudienceMismatch},
		{"malformed assertion", Server{TokenEndpointURL: "http://gateway.test/oauth/token", Replay: auth.NewReplayCache(10)},
			url.Values{}, denyAssertionMalformed},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var logs bytes.Buffer
			tc.server.Logger = slog.New(slog.NewTextHandler(&logs, nil))
			client := uuid.New()
			form := url.Values{
				"grant_type":            {"client_credentials"},
				"client_id":             {client.String()},
				"client_assertion_type": {"urn:ietf:params:oauth:client-assertion-type:jwt-bearer"},
				"client_assertion":      {assertion},
			}
			for k, v := range tc.form {
				form[k] = v
			}
			request := httptest.NewRequest(http.MethodPost, "/oauth/token", strings.NewReader(form.Encode()))
			request.Header.Set("Content-Type", "application/x-www-form-urlencoded")
			recorder := httptest.NewRecorder()
			tc.server.oauthToken(recorder, request)

			if recorder.Code != http.StatusUnauthorized || strings.TrimSpace(recorder.Body.String()) != `{"error":"invalid_client"}` {
				t.Fatalf("response %d %q", recorder.Code, recorder.Body.String())
			}
			line := logs.String()
			if strings.Count(line, "client token exchange denied") != 1 || !strings.Contains(line, "reason="+tc.reason) ||
				!strings.Contains(line, "client_id="+client.String()) || !strings.Contains(line, "level=WARN") {
				t.Fatalf("log %q", line)
			}
			if strings.Contains(line, "secret-assertion-body") || strings.Contains(line, "eyJ") {
				t.Fatalf("log leaks the assertion: %q", line)
			}
		})
	}
}
