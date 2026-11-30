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
