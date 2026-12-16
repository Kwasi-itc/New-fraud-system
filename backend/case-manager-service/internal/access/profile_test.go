package access

import (
	"context"
	"encoding/base64"
	"testing"

	"github.com/google/uuid"
)

func TestSelfReportedProfile(t *testing.T) {
	tenant := uuid.New()
	input := Profile{"Alice Example", "Alice@Example.org", "https://example.org/avatar.png"}
	bind := func(id uuid.UUID, value Profile) Principal {
		t.Helper()
		ctx := WithPrincipal(context.Background(), Principal{TenantID: id, Workspace: true, Kind: User, Subject: "guest"})
		ctx, err := WithProfile(ctx, value)
		if err != nil {
			t.Fatal(err)
		}
		p, _ := FromContext(ctx)
		if _, err = WithProfile(ctx, value); err == nil {
			t.Fatal("duplicate profile accepted")
		}
		return p
	}
	p := bind(tenant, input)
	if p.Profile.Email != "alice@example.org" || bind(tenant, input).Subject != p.Subject {
		t.Fatal("unstable profile")
	}
	if bind(uuid.New(), input).Subject == p.Subject {
		t.Fatal("actor shared across tenants")
	}
	input.Name = "Alice Changed"
	if bind(tenant, input).Subject == p.Subject {
		t.Fatal("profile change relabelled old events")
	}
	ctx := WithPrincipal(context.Background(), Principal{TenantID: tenant, Workspace: true, Kind: User, Subject: "guest"})
	for _, invalid := range []Profile{
		{"", "bad", ""}, {"Alice", "invalid", ""}, {"Alice", "a@b.test", "file:///sample"}, {"Alice", "a@b.test", "https://user:pass@example.org"},
	} {
		if _, err := WithProfile(ctx, invalid); err == nil {
			t.Errorf("accepted invalid profile: %+v", invalid)
		}
	}
	for _, raw := range []string{`{"user_id":"123"}`, `{}{}`} {
		if _, err := DecodeProfile(base64.RawURLEncoding.EncodeToString([]byte(raw))); err == nil {
			t.Fatal("invalid profile header accepted")
		}
	}
}
