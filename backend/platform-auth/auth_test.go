package auth

import (
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/golang-jwt/jwt/v5"
	"github.com/google/uuid"
)

func testKey(t *testing.T) (*rsa.PrivateKey, string) {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	data, err := x509.MarshalPKIXPublicKey(&key.PublicKey)
	if err != nil {
		t.Fatal(err)
	}
	return key, string(pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: data}))
}
func userClaims() Claims {
	now := time.Now()
	return Claims{RegisteredClaims: jwt.RegisteredClaims{Issuer: PlatformIssuer, Subject: uuid.NewString(), Audience: jwt.ClaimStrings{PlatformAudience}, ID: uuid.NewString(), IssuedAt: jwt.NewNumericDate(now), ExpiresAt: jwt.NewNumericDate(now.Add(UserTTL))}, PrincipalType: PrincipalUser, TenantID: uuid.New(), SessionID: uuid.New(), AuthzVersion: 1, Roles: []string{"case_investigator"}, Capabilities: []string{"cases:read"}}
}

func TestPlatformSignerStartupRejectsMismatchedTrust(t *testing.T) {
	key, pub := testKey(t)
	other, _ := testKey(t)
	policy := TrustedKey{ID: "platform", PublicKey: pub, Issuer: PlatformIssuer, PrincipalTypes: []PrincipalType{PrincipalUser, PrincipalClient}, Audiences: []string{PlatformAudience, ClientAudience}}
	v, err := NewTrustedVerifier(KeyRing{Keys: []TrustedKey{policy}}, PlatformAudience)
	if err != nil {
		t.Fatal(err)
	}
	if err := v.ValidatePlatformSigner(key, "platform", PlatformIssuer, PlatformAudience, ClientAudience); err != nil {
		t.Fatal(err)
	}
	for _, check := range []struct {
		key                  *rsa.PrivateKey
		id, issuer, audience string
	}{
		{other, "platform", PlatformIssuer, PlatformAudience},
		{key, "missing", PlatformIssuer, PlatformAudience},
		{key, "platform", "wrong-issuer", PlatformAudience},
		{key, "platform", PlatformIssuer, "wrong-audience"},
	} {
		if err := v.ValidatePlatformSigner(check.key, check.id, check.issuer, check.audience); err == nil {
			t.Fatal("invalid platform signer configuration accepted")
		}
	}
	policy.PrincipalTypes = []PrincipalType{PrincipalUser}
	v, err = NewTrustedVerifier(KeyRing{Keys: []TrustedKey{policy}}, PlatformAudience)
	if err != nil {
		t.Fatal(err)
	}
	if err := v.ValidatePlatformSigner(key, "platform", PlatformIssuer, PlatformAudience); err == nil {
		t.Fatal("issuer missing client trust accepted")
	}
}
func TestVerifierRejectsTokenSubstitutionAndUnboundedLifetimes(t *testing.T) {
	key, pub := testKey(t)
	service := TrustedKey{ID: "worker", PublicKey: pub, Issuer: "urn:fraud:service:worker", ServiceID: "worker", PrincipalTypes: []PrincipalType{PrincipalService}, Capabilities: []string{"cases:events-write"}, Audiences: []string{"case-manager"}}
	platform := TrustedKey{ID: "platform", PublicKey: pub, Issuer: PlatformIssuer, PrincipalTypes: []PrincipalType{PrincipalUser, PrincipalClient}, Audiences: []string{PlatformAudience, "ingestion"}}
	v, err := NewTrustedVerifier(KeyRing{[]TrustedKey{platform, service}}, PlatformAudience, "case-manager")
	if err != nil {
		t.Fatal(err)
	}
	good := userClaims()
	raw, err := SignAccessToken(key, "platform", good)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = v.Verify(raw); err != nil {
		t.Fatal("valid human denied", err)
	}
	tests := map[string]func(*Claims){
		"wrong issuer":       func(c *Claims) { c.Issuer = "attacker" },
		"wrong audience":     func(c *Claims) { c.Audience = jwt.ClaimStrings{"ingestion"} },
		"multiple audiences": func(c *Claims) { c.Audience = append(c.Audience, "case-manager") },
		"no session":         func(c *Claims) { c.SessionID = uuid.Nil },
		"no tenant":          func(c *Claims) { c.TenantID = uuid.Nil },
		"long lifetime":      func(c *Claims) { c.ExpiresAt = jwt.NewNumericDate(c.IssuedAt.Add(2 * time.Minute)) },
		"machine role admin": func(c *Claims) {
			c.PrincipalType = PrincipalClient
			c.ClientID = c.Subject
			c.Scopes = []string{"roles:manage"}
			c.Capabilities = nil
			c.SessionID = uuid.Nil
			c.AuthzVersion = 0
		},
		"missing role":             func(c *Claims) { c.Roles = nil },
		"multiple roles":           func(c *Claims) { c.Roles = []string{"case_investigator", "platform_viewer"} },
		"reserved without builtin": func(c *Claims) { c.Capabilities = []string{"roles:manage"}; c.Roles = []string{"custom-admin"} },
		"unknown capability":       func(c *Claims) { c.Capabilities = []string{"*"} },
	}
	for name, change := range tests {
		t.Run(name, func(t *testing.T) {
			c := good
			change(&c)
			raw, e := SignAccessToken(key, "platform", c)
			if e != nil {
				t.Fatal(e)
			}
			if _, e = v.Verify(raw); e == nil {
				t.Fatal("invalid token accepted")
			}
		})
	}
	if raw, err = SignAccessToken(key, "worker", good); err != nil {
		t.Fatal(err)
	}
	if _, err = v.Verify(raw); err == nil {
		t.Fatal("service key minted human identity")
	}
	s := Signer{key, "worker", "worker"}
	raw, err = s.Sign(good.TenantID, "case-manager", []string{"cases:events-write"}, Principal{Type: PrincipalUser, Subject: good.Subject, TenantID: good.TenantID})
	if err != nil {
		t.Fatal(err)
	}
	p, err := v.Verify(raw)
	if err != nil || p.OrigID != good.Subject || p.Type != PrincipalService {
		t.Fatal("service provenance", p, err)
	}
	raw, err = s.Sign(good.TenantID, "case-manager", []string{"workflows:execute"}, Principal{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = v.Verify(raw); err == nil {
		t.Fatal("worker exceeded trusted capabilities")
	}
}
func TestExplicitRoleBundlesAndReservedGrants(t *testing.T) {
	roles := PredefinedRoles()
	for _, c := range Catalog() {
		if c.Human && !slices.Contains(roles["tenant_admin"], c.Name) {
			t.Fatalf("tenant admin missing %s", c.Name)
		}
		if !c.Human && slices.Contains(roles["tenant_admin"], c.Name) {
			t.Fatalf("human got service authority %s", c.Name)
		}
	}
	for name, caps := range roles {
		if err := ValidateCapabilities(caps, PrincipalUser, false); err != nil {
			t.Fatal(name, err)
		}
		if name != "tenant_admin" && (slices.Contains(caps, "roles:manage") || slices.Contains(caps, "roles:assign")) {
			t.Fatal("reserved grant leaked")
		}
	}
	if err := ValidateCapabilities([]string{"roles:manage"}, PrincipalUser, true); err == nil {
		t.Fatal("custom role can administer roles")
	}
}
func TestScenarioDraftClientCapabilitiesExcludePublication(t *testing.T) {
	if err := ValidateCapabilities([]string{"models:read", "scenarios:read", "scenarios:write"}, PrincipalClient, false); err != nil {
		t.Fatal("client draft-authoring scopes rejected", err)
	}
	if err := ValidateCapabilities([]string{"scenarios:publish"}, PrincipalClient, false); err == nil {
		t.Fatal("client can receive scenario publication scope")
	}
	if err := ValidateCapabilities([]string{"models:write"}, PrincipalClient, false); err == nil {
		t.Fatal("client can receive general model write scope")
	}
}
func TestReplayConsumptionIsAtomicAndCapacityFailsClosed(t *testing.T) {
	c := NewReplayCache(2)
	now := time.Now()
	var accepted atomic.Int32
	var wg sync.WaitGroup
	for range 30 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if c.Consume("client", "proof", now.Add(time.Minute), now) == nil {
				accepted.Add(1)
			}
		}()
	}
	wg.Wait()
	if accepted.Load() != 1 {
		t.Fatal("replayed proof accepted", accepted.Load())
	}
	if err := c.Consume("other-client", "proof", now.Add(time.Minute), now); err != nil {
		t.Fatal("client collision", err)
	}
	if err := c.Consume("client", "new-proof", now.Add(time.Minute), now); err != ErrReplayCapacity {
		t.Fatal("cache evicted live replay state", err)
	}
	if err := c.Consume("client", "new-proof", now.Add(3*time.Minute), now.Add(2*time.Minute)); err != nil {
		t.Fatal("expired entries not reclaimed", err)
	}
}

type fixedVerifier struct{ p Principal }

func (v fixedVerifier) Verify(string) (Principal, error) { return v.p, nil }
func TestRoutesEnforceTenantPrincipalAndCoverage(t *testing.T) {
	gin.SetMode(gin.TestMode)
	tenant := uuid.New()
	base := Principal{Type: PrincipalUser, Subject: uuid.NewString(), TenantID: tenant, Capabilities: map[string]bool{"cases:read": true}}
	for _, tc := range []struct {
		name   string
		p      Principal
		tenant uuid.UUID
		want   int
	}{
		{"own tenant", base, tenant, 200},
		{"foreign tenant", base, uuid.New(), 403},
		{"machine human route", Principal{Type: PrincipalClient, Subject: "bank", TenantID: tenant, Capabilities: base.Capabilities}, tenant, 403},
		{"missing capability", Principal{Type: PrincipalUser, Subject: "user", TenantID: tenant}, tenant, 403},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := gin.New()
			r := NewRouter(e, fixedVerifier{tc.p})
			r.GET("/tenants/:tenantId/cases", Policy{Capability: "cases:read", PrincipalType: PrincipalUser}, func(c *gin.Context) { c.Status(200) })
			if err := r.ValidateCoverage(); err != nil {
				t.Fatal(err)
			}
			req := httptest.NewRequest(http.MethodGet, "/tenants/"+tc.tenant.String()+"/cases", nil)
			req.Header.Set("Authorization", "Bearer signed")
			w := httptest.NewRecorder()
			e.ServeHTTP(w, req)
			if w.Code != tc.want {
				t.Fatal(w.Code, w.Body.String())
			}
		})
	}
	e := gin.New()
	r := NewRouter(e, fixedVerifier{base})
	e.GET("/forgotten", func(c *gin.Context) {})
	if err := r.ValidateCoverage(); err == nil {
		t.Fatal("unprotected route omitted from coverage")
	}
	if err := (Policy{}).Validate(); err == nil {
		t.Fatal("empty protected policy accepted")
	}
}

func BenchmarkRSA3072Verification(b *testing.B) {
	key, err := rsa.GenerateKey(rand.Reader, 3072)
	if err != nil {
		b.Fatal(err)
	}
	public := pem.EncodeToMemory(&pem.Block{Type: "RSA PUBLIC KEY", Bytes: x509.MarshalPKCS1PublicKey(&key.PublicKey)})
	v, err := NewVerifier(map[string][]byte{"benchmark": public}, "bench-identity", "urn:fraud:platform-api")
	if err != nil {
		b.Fatal(err)
	}
	claims := Claims{RegisteredClaims: jwt.RegisteredClaims{Issuer: "bench-identity", Subject: uuid.NewString(), Audience: jwt.ClaimStrings{"urn:fraud:platform-api"}, ID: uuid.NewString(), IssuedAt: jwt.NewNumericDate(time.Now()), ExpiresAt: jwt.NewNumericDate(time.Now().Add(time.Minute))}, PrincipalType: PrincipalUser, TenantID: uuid.New(), SessionID: uuid.New(), AuthzVersion: 1, Roles: []string{"case_investigator"}, Capabilities: []string{"cases:read"}}
	token, err := SignAccessToken(key, "benchmark", claims)
	if err != nil {
		b.Fatal(err)
	}
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		if _, err := v.Verify(token); err != nil {
			b.Fatal(err)
		}
	}
}

func TestInvestigatorBundlesDoNotGrantRawScreeningAuthority(t *testing.T) {
	for _, name := range []string{"case_investigator", "case_manager_admin"} {
		caps := PredefinedRoles()[name]
		if slices.Contains(caps, "screening:read") || slices.Contains(caps, "screening:review") {
			t.Fatal("case role bypasses case-scoped inbox authority", name)
		}
		if !slices.Contains(caps, "cases:review") || !slices.Contains(caps, "screening:search") {
			t.Fatal("case investigation functionality lost", name)
		}
	}
	for _, cap := range []string{"ingest:write", "decisions:evaluate", "cases:read", "models:read"} {
		if RequiresCurrentAuthority(cap) {
			t.Fatal("standard operation gained a current-authority query", cap)
		}
	}
	for _, cap := range []string{"scenarios:publish", "screening:review", "roles:manage"} {
		if !RequiresCurrentAuthority(cap) {
			t.Fatal("protected mutation missing current-authority check", cap)
		}
	}
}

// Training exclusions: the analyst API is human-only (write is a protected
// mutation), and the case-manager callback is service-only. Neither may be
// carried by another principal type, and only the Tenant Administrator bundle
// receives the human grants by default.
func TestTrainingExclusionCapabilitiesArePrincipalBound(t *testing.T) {
	human := []string{"training-exclusions:read", "training-exclusions:write"}
	const callback = "training-exclusions:case-events"
	for _, name := range append(slices.Clone(human), callback) {
		c, ok := LookupCapability(name)
		if !ok || c.Reserved || c.Client != "" {
			t.Fatalf("%s: catalog entry %+v present=%v", name, c, ok)
		}
	}
	for _, name := range human {
		if err := ValidateCapabilities([]string{name}, PrincipalUser, false); err != nil {
			t.Fatal("human training-exclusion capability rejected for users", name, err)
		}
		if err := ValidateCapabilities([]string{name}, PrincipalUser, true); err != nil {
			t.Fatal("custom roles must be able to opt in", name, err)
		}
		for _, kind := range []PrincipalType{PrincipalClient, PrincipalService} {
			if err := ValidateCapabilities([]string{name}, kind, false); err == nil {
				t.Fatalf("%s accepted for %s principal", name, kind)
			}
		}
	}
	if err := ValidateCapabilities([]string{callback}, PrincipalService, false); err != nil {
		t.Fatal("service callback capability rejected", err)
	}
	for _, kind := range []PrincipalType{PrincipalUser, PrincipalClient} {
		if err := ValidateCapabilities([]string{callback}, kind, false); err == nil {
			t.Fatalf("%s accepted for %s principal", callback, kind)
		}
		if err := ValidateCapabilities([]string{callback}, kind, true); err == nil {
			t.Fatalf("%s accepted for custom %s role", callback, kind)
		}
	}
	if !RequiresCurrentAuthority("training-exclusions:write") {
		t.Fatal("training-exclusion write lacks a current-authority check")
	}
	if RequiresCurrentAuthority("training-exclusions:read") || RequiresCurrentAuthority(callback) {
		t.Fatal("read or service callback unexpectedly requires current human authority")
	}
	for role, caps := range PredefinedRoles() {
		if slices.Contains(caps, callback) {
			t.Fatal("human role received service callback authority", role)
		}
		for _, name := range human {
			if (role == "tenant_admin") != slices.Contains(caps, name) {
				t.Fatalf("role %s membership of %s is wrong", role, name)
			}
		}
	}
	// Reserved administration grants remain tenant-admin only.
	for _, name := range []string{"roles:manage", "roles:assign"} {
		if c, _ := LookupCapability(name); !c.Reserved {
			t.Fatal("reserved administration grant changed", name)
		}
	}
}

// The callback is issued only by the Case Manager identities and only toward
// the Decision Engine, which those identities already address.
func TestTrainingExclusionCallbackServiceProfiles(t *testing.T) {
	raw, err := os.ReadFile("services.json")
	if err != nil {
		t.Fatal(err)
	}
	var profiles []struct {
		ID           string   `json:"id"`
		Capabilities []string `json:"capabilities"`
		Audiences    []string `json:"audiences"`
	}
	if err = json.Unmarshal(raw, &profiles); err != nil {
		t.Fatal(err)
	}
	allowed := map[string]bool{"case-manager-service": true, "case-manager-worker": true}
	found := 0
	for _, p := range profiles {
		if err := ValidateCapabilities(p.Capabilities, PrincipalService, false); err != nil {
			t.Fatal(p.ID, err)
		}
		for _, name := range []string{"training-exclusions:read", "training-exclusions:write"} {
			if slices.Contains(p.Capabilities, name) {
				t.Fatal("service profile holds human capability", p.ID, name)
			}
		}
		has := slices.Contains(p.Capabilities, "training-exclusions:case-events")
		if has != allowed[p.ID] {
			t.Fatalf("%s training-exclusions:case-events = %v", p.ID, has)
		}
		if has {
			found++
			if !slices.Contains(p.Audiences, "urn:fraud:decision-engine-service") {
				t.Fatal("callback identity cannot address the decision engine", p.ID)
			}
		}
	}
	if found != len(allowed) {
		t.Fatalf("expected %d callback identities, found %d", len(allowed), found)
	}
}

// Signed tokens cannot carry training-exclusion capabilities outside their
// principal type, even when the signature and trust binding are valid.
func TestVerifierEnforcesTrainingExclusionPrincipalTypes(t *testing.T) {
	key, pub := testKey(t)
	platform := TrustedKey{ID: "platform", PublicKey: pub, Issuer: PlatformIssuer, PrincipalTypes: []PrincipalType{PrincipalUser, PrincipalClient}, Audiences: []string{PlatformAudience, ClientAudience}}
	caseManager := TrustedKey{ID: "case", PublicKey: pub, Issuer: "urn:fraud:service:case-manager-service", ServiceID: "case-manager-service", PrincipalTypes: []PrincipalType{PrincipalService}, Capabilities: []string{"training-exclusions:case-events"}, Audiences: []string{"urn:fraud:decision-engine-service"}}
	v, err := NewTrustedVerifier(KeyRing{[]TrustedKey{platform, caseManager}}, PlatformAudience, ClientAudience, "urn:fraud:decision-engine-service")
	if err != nil {
		t.Fatal(err)
	}
	// A service key policy cannot be configured with the human grants.
	bad := caseManager
	bad.Capabilities = []string{"training-exclusions:case-events", "training-exclusions:write"}
	if _, err = NewTrustedVerifier(KeyRing{[]TrustedKey{bad}}, "urn:fraud:decision-engine-service"); err == nil {
		t.Fatal("service key trusted with human training-exclusion authority")
	}
	verify := func(kid string, c Claims) error {
		raw, e := SignAccessToken(key, kid, c)
		if e != nil {
			t.Fatal(e)
		}
		_, e = v.Verify(raw)
		return e
	}

	user := userClaims()
	user.Roles = []string{"tenant_admin"}
	user.Capabilities = []string{"training-exclusions:read", "training-exclusions:write"}
	if err = verify("platform", user); err != nil {
		t.Fatal("human training-exclusion token rejected", err)
	}
	user.Capabilities = []string{"training-exclusions:read", "training-exclusions:case-events"}
	if err = verify("platform", user); err == nil {
		t.Fatal("human token carried the service callback capability")
	}

	now := time.Now()
	client := uuid.NewString()
	for _, scope := range []string{"training-exclusions:read", "training-exclusions:write", "training-exclusions:case-events"} {
		c := Claims{RegisteredClaims: jwt.RegisteredClaims{Issuer: PlatformIssuer, Subject: client, Audience: jwt.ClaimStrings{ClientAudience}, ID: uuid.NewString(), IssuedAt: jwt.NewNumericDate(now), ExpiresAt: jwt.NewNumericDate(now.Add(ClientTTL))}, PrincipalType: PrincipalClient, ClientID: client, TenantID: uuid.New(), Scopes: []string{scope}}
		if err = verify("platform", c); err == nil {
			t.Fatal("client token carried", scope)
		}
	}

	tenant := uuid.New()
	service := func(caps ...string) Claims {
		return Claims{RegisteredClaims: jwt.RegisteredClaims{Issuer: caseManager.Issuer, Subject: caseManager.ServiceID, Audience: jwt.ClaimStrings{"urn:fraud:decision-engine-service"}, ID: uuid.NewString(), IssuedAt: jwt.NewNumericDate(now), ExpiresAt: jwt.NewNumericDate(now.Add(ServiceTTL))}, PrincipalType: PrincipalService, TenantID: tenant, ServiceID: caseManager.ServiceID, Capabilities: caps, OrigType: PrincipalService, OrigID: caseManager.ServiceID}
	}
	if err = verify("case", service("training-exclusions:case-events")); err != nil {
		t.Fatal("case-manager callback token rejected", err)
	}
	for _, name := range []string{"training-exclusions:read", "training-exclusions:write"} {
		if err = verify("case", service(name)); err == nil {
			t.Fatal("service token carried human capability", name)
		}
	}
	tenantless := service("training-exclusions:case-events")
	tenantless.TenantID = uuid.Nil
	if err = verify("case", tenantless); err == nil {
		t.Fatal("tenantless callback token accepted")
	}
	s := Signer{key, "case", caseManager.ServiceID}
	if _, err = s.Sign(tenant, "urn:fraud:decision-engine-service", []string{"training-exclusions:write"}, Principal{}); err == nil {
		t.Fatal("service signer minted human capability")
	}
}

// Anomaly model registry: reading, authoring and approval are human-only
// (authoring and approval are protected mutations); artifact submission is
// service-only and held by the anomaly-trainer identity alone.
func TestMonitorCapabilitiesAreHumanOnly(t *testing.T) {
	for _, name := range []string{"monitors:read", "monitors:write"} {
		c, ok := LookupCapability(name)
		if !ok || c.Reserved || c.Client != "" || !c.Human || c.Service {
			t.Fatalf("%s: catalog entry %+v present=%v", name, c, ok)
		}
		if err := ValidateCapabilities([]string{name}, PrincipalUser, false); err != nil {
			t.Fatal("monitor capability rejected for users", name, err)
		}
		if err := ValidateCapabilities([]string{name}, PrincipalUser, true); err != nil {
			t.Fatal("custom roles must be able to opt in", name, err)
		}
		for _, kind := range []PrincipalType{PrincipalClient, PrincipalService} {
			if err := ValidateCapabilities([]string{name}, kind, false); err == nil {
				t.Fatalf("%s accepted for %s principal", name, kind)
			}
		}
	}
	if !RequiresCurrentAuthority("monitors:write") {
		t.Fatal("monitor authoring lacks a current-authority check")
	}
	if RequiresCurrentAuthority("monitors:read") {
		t.Fatal("monitor reads unexpectedly require current human authority")
	}
}

func TestAnomalyModelCapabilitiesArePrincipalBound(t *testing.T) {
	human := []string{"anomaly-models:read", "anomaly-models:write", "anomaly-models:approve"}
	const submit = "anomaly-models:submit"
	for _, name := range append(slices.Clone(human), submit) {
		c, ok := LookupCapability(name)
		if !ok || c.Reserved || c.Client != "" {
			t.Fatalf("%s: catalog entry %+v present=%v", name, c, ok)
		}
	}
	for _, name := range human {
		if err := ValidateCapabilities([]string{name}, PrincipalUser, false); err != nil {
			t.Fatal("human anomaly capability rejected for users", name, err)
		}
		if err := ValidateCapabilities([]string{name}, PrincipalUser, true); err != nil {
			t.Fatal("custom roles must be able to opt in", name, err)
		}
		for _, kind := range []PrincipalType{PrincipalClient, PrincipalService} {
			if err := ValidateCapabilities([]string{name}, kind, false); err == nil {
				t.Fatalf("%s accepted for %s principal", name, kind)
			}
		}
	}
	if err := ValidateCapabilities([]string{submit}, PrincipalService, false); err != nil {
		t.Fatal("service submission capability rejected", err)
	}
	for _, kind := range []PrincipalType{PrincipalUser, PrincipalClient} {
		if err := ValidateCapabilities([]string{submit}, kind, false); err == nil {
			t.Fatalf("%s accepted for %s principal", submit, kind)
		}
		if err := ValidateCapabilities([]string{submit}, kind, true); err == nil {
			t.Fatalf("%s accepted for custom %s role", submit, kind)
		}
	}
	for _, name := range []string{"anomaly-models:write", "anomaly-models:approve"} {
		if !RequiresCurrentAuthority(name) {
			t.Fatal("anomaly mutation lacks a current-authority check", name)
		}
	}
	if RequiresCurrentAuthority("anomaly-models:read") || RequiresCurrentAuthority(submit) {
		t.Fatal("read or service submission unexpectedly requires current human authority")
	}
	for role, caps := range PredefinedRoles() {
		if slices.Contains(caps, submit) {
			t.Fatal("human role received service submission authority", role)
		}
		for _, name := range human {
			if (role == "tenant_admin") != slices.Contains(caps, name) {
				t.Fatalf("role %s membership of %s is wrong", role, name)
			}
		}
	}
}

// Only the anomaly-trainer identity submits artifacts, and only to the
// decision engine.
func TestAnomalyTrainerServiceProfile(t *testing.T) {
	raw, err := os.ReadFile("services.json")
	if err != nil {
		t.Fatal(err)
	}
	var profiles []struct {
		ID           string   `json:"id"`
		Capabilities []string `json:"capabilities"`
		Audiences    []string `json:"audiences"`
	}
	if err = json.Unmarshal(raw, &profiles); err != nil {
		t.Fatal(err)
	}
	found := false
	for _, p := range profiles {
		if err := ValidateCapabilities(p.Capabilities, PrincipalService, false); err != nil {
			t.Fatal(p.ID, err)
		}
		has := slices.Contains(p.Capabilities, "anomaly-models:submit")
		if has != (p.ID == "anomaly-trainer") {
			t.Fatalf("%s anomaly-models:submit = %v", p.ID, has)
		}
		if p.ID == "anomaly-trainer" {
			found = true
			if !slices.Equal(p.Capabilities, []string{"anomaly-models:submit"}) || !slices.Equal(p.Audiences, []string{"urn:fraud:decision-engine-service"}) {
				t.Fatalf("anomaly-trainer profile is broader than submission to the decision engine: %+v", p)
			}
		}
	}
	if !found {
		t.Fatal("anomaly-trainer service profile missing")
	}
}

// Signed tokens cannot carry anomaly capabilities outside their principal
// type, and the trainer's key cannot be trusted with human authority.
func TestVerifierEnforcesAnomalyModelPrincipalTypes(t *testing.T) {
	key, pub := testKey(t)
	platform := TrustedKey{ID: "platform", PublicKey: pub, Issuer: PlatformIssuer, PrincipalTypes: []PrincipalType{PrincipalUser, PrincipalClient}, Audiences: []string{PlatformAudience, ClientAudience}}
	trainer := TrustedKey{ID: "trainer", PublicKey: pub, Issuer: "urn:fraud:service:anomaly-trainer", ServiceID: "anomaly-trainer", PrincipalTypes: []PrincipalType{PrincipalService}, Capabilities: []string{"anomaly-models:submit"}, Audiences: []string{"urn:fraud:decision-engine-service"}}
	v, err := NewTrustedVerifier(KeyRing{[]TrustedKey{platform, trainer}}, PlatformAudience, ClientAudience, "urn:fraud:decision-engine-service")
	if err != nil {
		t.Fatal(err)
	}
	bad := trainer
	bad.Capabilities = []string{"anomaly-models:submit", "anomaly-models:approve"}
	if _, err = NewTrustedVerifier(KeyRing{[]TrustedKey{bad}}, "urn:fraud:decision-engine-service"); err == nil {
		t.Fatal("trainer key trusted with human approval authority")
	}
	verify := func(kid string, c Claims) error {
		raw, e := SignAccessToken(key, kid, c)
		if e != nil {
			t.Fatal(e)
		}
		_, e = v.Verify(raw)
		return e
	}
	user := userClaims()
	user.Roles = []string{"tenant_admin"}
	user.Capabilities = []string{"anomaly-models:read", "anomaly-models:write", "anomaly-models:approve"}
	if err = verify("platform", user); err != nil {
		t.Fatal("human anomaly token rejected", err)
	}
	user.Capabilities = []string{"anomaly-models:read", "anomaly-models:submit"}
	if err = verify("platform", user); err == nil {
		t.Fatal("human token carried the service submission capability")
	}
	now := time.Now()
	tenant := uuid.New()
	service := func(caps ...string) Claims {
		return Claims{RegisteredClaims: jwt.RegisteredClaims{Issuer: trainer.Issuer, Subject: trainer.ServiceID, Audience: jwt.ClaimStrings{"urn:fraud:decision-engine-service"}, ID: uuid.NewString(), IssuedAt: jwt.NewNumericDate(now), ExpiresAt: jwt.NewNumericDate(now.Add(ServiceTTL))}, PrincipalType: PrincipalService, TenantID: tenant, ServiceID: trainer.ServiceID, Capabilities: caps, OrigType: PrincipalService, OrigID: trainer.ServiceID}
	}
	if err = verify("trainer", service("anomaly-models:submit")); err != nil {
		t.Fatal("trainer submission token rejected", err)
	}
	for _, name := range []string{"anomaly-models:read", "anomaly-models:write", "anomaly-models:approve"} {
		if err = verify("trainer", service(name)); err == nil {
			t.Fatal("service token carried human capability", name)
		}
	}
	tenantless := service("anomaly-models:submit")
	tenantless.TenantID = uuid.Nil
	if err = verify("trainer", tenantless); err == nil {
		t.Fatal("tenantless submission token accepted")
	}
}
