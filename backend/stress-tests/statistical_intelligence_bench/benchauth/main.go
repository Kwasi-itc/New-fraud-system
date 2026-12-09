// Command benchauth is a disposable-stack auth fixture for the statistical-intelligence
// benchmark. It never contacts an application database or identity provider.
//
//	benchauth keys    -dir D                      generate platform + service keys and the public trust ring
//	benchauth session -dir D -database-url U -tenant T -user UID
//	                                               create a short session for a provisioned user (disposable DB only)
//	benchauth token   -dir D -kind admin|human|client [-tenant T]
//	                                               print a typed access token (reads D/identity-<tenant>.json for human)
//
// Human tokens are verified by the services and, for mutations, re-checked against
// identity.authorize_capability_v1, so the user must exist (auth admin -action provision)
// and hold a live session (benchauth session). Client tokens are stateless.
package main

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"errors"
	"flag"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	auth "github.com/Kwasi-itc/New-fraud-system/backend/platform-auth"
	"github.com/golang-jwt/jwt/v5"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// Service identities the benchmark stack runs, plus the control-plane CLI used to create tenants.
var serviceIDs = []string{
	"data-model-service", "data-model-worker",
	"ingestion-service", "ingestion-worker",
	"decision-engine-service", "decision-engine-worker",
	"platform-admin-cli",
}

var disposableMarker = regexp.MustCompile(`(^|[^a-z0-9])(disposable|bench|test|tmp)([^a-z0-9]|$)`)

type identity struct {
	TenantID  string `json:"tenant_id"`
	UserID    string `json:"user_id"`
	SessionID string `json:"session_id"`
	Version   int64  `json:"authz_version"`
	Role      string `json:"role"`
}

func main() {
	if len(os.Args) < 2 {
		fail(errors.New("usage: benchauth keys|session|token [flags]"))
	}
	var err error
	switch os.Args[1] {
	case "keys":
		err = keys(os.Args[2:])
	case "session":
		err = session(os.Args[2:])
	case "token":
		err = token(os.Args[2:])
	default:
		err = fmt.Errorf("unknown command %q", os.Args[1])
	}
	if err != nil {
		fail(err)
	}
}

func fail(err error) {
	fmt.Fprintln(os.Stderr, "benchauth:", err)
	os.Exit(1)
}

func keys(args []string) error {
	fs := flag.NewFlagSet("keys", flag.ExitOnError)
	dir := fs.String("dir", "", "output directory (created; private keys are mode 0600)")
	servicesFile := fs.String("services", "", "path to platform-auth/services.json")
	_ = fs.Parse(args)
	if *dir == "" || *servicesFile == "" {
		return errors.New("-dir and -services are required")
	}
	raw, err := os.ReadFile(*servicesFile)
	if err != nil {
		return err
	}
	var profiles []struct {
		ID           string   `json:"id"`
		Capabilities []string `json:"capabilities"`
		Audiences    []string `json:"audiences"`
	}
	if err = json.Unmarshal(raw, &profiles); err != nil {
		return err
	}
	if err = os.MkdirAll(*dir, 0o700); err != nil {
		return err
	}
	ring := auth.KeyRing{}
	platformPub, err := writeKey(*dir, "platform")
	if err != nil {
		return err
	}
	ring.Keys = append(ring.Keys, auth.TrustedKey{ID: "bench-platform", PublicKey: platformPub, Issuer: auth.PlatformIssuer,
		PrincipalTypes: []auth.PrincipalType{auth.PrincipalUser, auth.PrincipalClient}, Audiences: []string{auth.PlatformAudience, auth.ClientAudience}})
	for _, id := range serviceIDs {
		found := false
		for _, profile := range profiles {
			if profile.ID != id {
				continue
			}
			found = true
			pub, err := writeKey(*dir, id)
			if err != nil {
				return err
			}
			ring.Keys = append(ring.Keys, auth.TrustedKey{ID: "bench-" + id, PublicKey: pub, Issuer: "urn:fraud:service:" + id,
				PrincipalTypes: []auth.PrincipalType{auth.PrincipalService}, ServiceID: id, Capabilities: profile.Capabilities, Audiences: profile.Audiences})
		}
		if !found {
			return fmt.Errorf("service %s is not in %s", id, *servicesFile)
		}
	}
	data, err := json.MarshalIndent(ring, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(*dir, "public-keys.json"), data, 0o644)
}

func writeKey(dir, name string) (string, error) {
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		return "", err
	}
	private, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		return "", err
	}
	if err = os.WriteFile(filepath.Join(dir, name+".pem"), pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: private}), 0o600); err != nil {
		return "", err
	}
	public, err := x509.MarshalPKIXPublicKey(&key.PublicKey)
	if err != nil {
		return "", err
	}
	return string(pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: public})), nil
}

func loadKey(dir, name string) (*rsa.PrivateKey, error) {
	data, err := os.ReadFile(filepath.Join(dir, name+".pem"))
	if err != nil {
		return nil, err
	}
	return jwt.ParseRSAPrivateKeyFromPEM(data)
}

func session(args []string) error {
	fs := flag.NewFlagSet("session", flag.ExitOnError)
	dir := fs.String("dir", "", "key directory; identity-<tenant>.json is written here")
	databaseURL := fs.String("database-url", "", "disposable database URL")
	tenant := fs.String("tenant", "", "tenant UUID")
	user := fs.String("user", "", "user UUID from `auth admin -action provision`")
	_ = fs.Parse(args)
	parsed, err := url.Parse(*databaseURL)
	if err != nil || *dir == "" {
		return errors.New("-dir and a valid -database-url are required")
	}
	name := strings.ToLower(strings.TrimPrefix(parsed.Path, "/"))
	if !disposableMarker.MatchString(name) {
		return fmt.Errorf("REFUSING: database %q has no disposable marker token", name)
	}
	tenantID, err := uuid.Parse(*tenant)
	if err != nil {
		return errors.New("invalid -tenant")
	}
	userID, err := uuid.Parse(*user)
	if err != nil {
		return errors.New("invalid -user")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	conn, err := pgx.Connect(ctx, *databaseURL)
	if err != nil {
		return err
	}
	defer conn.Close(ctx)
	var connected string
	if err = conn.QueryRow(ctx, "SELECT current_database()").Scan(&connected); err != nil || connected != name {
		return fmt.Errorf("REFUSING: connected database %q differs from %q", connected, name)
	}
	var version int64
	if err = conn.QueryRow(ctx, `SELECT version FROM identity.memberships WHERE tenant_id=$1 AND user_id=$2 AND active`, tenantID, userID).Scan(&version); err != nil {
		return fmt.Errorf("membership lookup: %w", err)
	}
	sid := uuid.New()
	digest := sha256.Sum256([]byte("si-bench-session:" + sid.String()))
	if _, err = conn.Exec(ctx, `INSERT INTO identity.sessions(id,digest,tenant_id,user_id,expires_at,idle_until)
		VALUES($1,$2,$3,$4,now()+interval '12 hours',now()+interval '12 hours')`, sid, digest[:], tenantID, userID); err != nil {
		return fmt.Errorf("insert session: %w", err)
	}
	out := identity{TenantID: tenantID.String(), UserID: userID.String(), SessionID: sid.String(), Version: version, Role: "tenant_admin"}
	data, _ := json.Marshal(out)
	return os.WriteFile(filepath.Join(*dir, "identity-"+tenantID.String()+".json"), data, 0o600)
}

func token(args []string) error {
	fs := flag.NewFlagSet("token", flag.ExitOnError)
	dir := fs.String("dir", "", "key directory")
	kind := fs.String("kind", "", "admin|human|client")
	tenant := fs.String("tenant", "", "tenant UUID (human, client)")
	_ = fs.Parse(args)
	now := time.Now()
	var raw string
	var err error
	switch *kind {
	case "admin":
		key, e := loadKey(*dir, "platform-admin-cli")
		if e != nil {
			return e
		}
		// Tenantless for create/list (control plane); tenant-bound for /tenants/{id}/provision.
		tenantID := uuid.Nil
		if *tenant != "" && *tenant != "-" {
			if tenantID, e = uuid.Parse(*tenant); e != nil {
				return errors.New("invalid -tenant")
			}
		}
		signer := &auth.Signer{Key: key, KeyID: "bench-platform-admin-cli", ServiceID: "platform-admin-cli"}
		raw, err = signer.Sign(tenantID, "urn:fraud:data-model-service", []string{"tenants:provision"}, auth.Principal{})
	case "human":
		data, e := os.ReadFile(filepath.Join(*dir, "identity-"+*tenant+".json"))
		if e != nil {
			return fmt.Errorf("no identity for tenant %s (run session first): %w", *tenant, e)
		}
		var id identity
		if e = json.Unmarshal(data, &id); e != nil {
			return e
		}
		key, e := loadKey(*dir, "platform")
		if e != nil {
			return e
		}
		caps := []string{"models:read", "models:write", "models:index-write", "models:publish", "ingest:read", "ingest:write",
			"decisions:evaluate", "decisions:read", "scenarios:read", "scenarios:write", "scenarios:publish", "lists:read",
			"lists:write", "metrics:read", "records:read", "workflows:read",
			"workflows:write"} // workflows:write: the Phase 3 risk-signal seeder creates a structured workflow rule
		claims := auth.Claims{RegisteredClaims: jwt.RegisteredClaims{Issuer: auth.PlatformIssuer, Subject: id.UserID,
			Audience: jwt.ClaimStrings{auth.PlatformAudience}, ID: uuid.NewString(), IssuedAt: jwt.NewNumericDate(now),
			ExpiresAt: jwt.NewNumericDate(now.Add(auth.UserTTL))}, PrincipalType: auth.PrincipalUser, TenantID: uuid.MustParse(id.TenantID),
			SessionID: uuid.MustParse(id.SessionID), AuthzVersion: id.Version, Roles: []string{id.Role}, Capabilities: caps}
		raw, err = auth.SignAccessToken(key, "bench-platform", claims)
	case "client":
		tenantID, e := uuid.Parse(*tenant)
		if e != nil {
			return errors.New("invalid -tenant")
		}
		key, e := loadKey(*dir, "platform")
		if e != nil {
			return e
		}
		client := uuid.NewSHA1(tenantID, []byte("si-bench-client")).String()
		claims := auth.Claims{RegisteredClaims: jwt.RegisteredClaims{Issuer: auth.PlatformIssuer, Subject: client,
			Audience: jwt.ClaimStrings{auth.ClientAudience}, ID: uuid.NewString(), IssuedAt: jwt.NewNumericDate(now),
			ExpiresAt: jwt.NewNumericDate(now.Add(auth.MaxClientTTL))}, PrincipalType: auth.PrincipalClient, TenantID: tenantID,
			ClientID: client, Scopes: []string{"decisions:evaluate", "ingest:write"}}
		raw, err = auth.SignAccessToken(key, "bench-platform", claims)
	default:
		return errors.New("-kind must be admin, human or client")
	}
	if err != nil {
		return err
	}
	fmt.Println(raw)
	return nil
}
