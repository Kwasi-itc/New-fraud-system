package adaptation

import (
	"net/url"
	"testing"
	"time"
)

func TestAdaptationCursorScopeAndCommands(t *testing.T) {
	v := url.Values{"limit": {"25"}, "status": {"pending"}}
	cursor := EncodeCursor(Cursor{At: time.Now(), ID: "11111111-1111-4111-8111-111111111111", Scope: Scope("tenant-a", "proposals", v)})
	v.Set("cursor", cursor)
	if _, e := ParseFilter("tenant-a", "proposals", v); e != nil {
		t.Fatal(e)
	}
	if _, e := ParseFilter("tenant-b", "proposals", v); e == nil {
		t.Fatal("cross tenant cursor accepted")
	}
	v.Set("status", "approved")
	if _, e := ParseFilter("tenant-a", "proposals", v); e == nil {
		t.Fatal("filter changed cursor accepted")
	}
	if (Command{Revision: 1, Action: "reject"}).Validate(false) == nil {
		t.Fatal("missing rejection reason accepted")
	}
}

func TestObservationConfidenceCursors(t *testing.T) {
	values := url.Values{"limit": {"2"}, "order": {"confidence_desc"}}
	rank := 3
	cursor := Cursor{At: time.Now(), ID: "11111111-1111-4111-8111-111111111111", Observation: "finding", ConfidenceRank: &rank, Scope: Scope("tenant-a", "observations", values)}
	values.Set("cursor", EncodeCursor(cursor))
	if _, err := ParseFilter("tenant-a", "observations", values); err != nil {
		t.Fatal(err)
	}
	if _, err := ParseFilter("tenant-b", "observations", values); err == nil {
		t.Fatal("cross-tenant confidence cursor accepted")
	}
	for _, invalid := range []*int{nil, ptr(-1), ptr(4)} {
		cursor.ConfidenceRank = invalid
		values.Set("cursor", EncodeCursor(cursor))
		if _, err := ParseFilter("tenant-a", "observations", values); err == nil {
			t.Fatal("invalid rank accepted")
		}
	}
	cursor.ConfidenceRank = &rank
	values.Set("cursor", EncodeCursor(cursor))
	values.Del("order")
	if _, err := ParseFilter("tenant-a", "observations", values); err == nil {
		t.Fatal("cursor accepted with different ordering")
	}
	values.Del("cursor")
	cursor.ConfidenceRank = nil
	cursor.Scope = Scope("tenant-a", "observations", values)
	values.Set("cursor", EncodeCursor(cursor))
	if _, err := ParseFilter("tenant-a", "observations", values); err != nil {
		t.Fatalf("chronological cursor compatibility: %v", err)
	}
	values.Del("cursor")
	values.Set("order", "unsupported")
	if _, err := ParseFilter("tenant-a", "observations", values); err == nil {
		t.Fatal("unsupported observation order accepted")
	}
}

func ptr(value int) *int { return &value }
