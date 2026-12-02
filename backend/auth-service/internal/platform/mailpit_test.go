package platform

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
)

func TestInvitationHTTPCaptureRequiresBothExplicitSettings(t *testing.T) {
	key := base64.StdEncoding.EncodeToString(make([]byte, 32))
	for _, options := range []InvitationOptions{{}, {LocalCapture: true}, {AllowHTTPCapture: true}} {
		if _, err := NewInvitationsWithOptions(Store{}, "issuer", "http://192.0.2.10:8088", key, options); err == nil {
			t.Fatal("remote HTTP accepted without both capture settings", options)
		}
	}
	options := InvitationOptions{LocalCapture: true, AllowHTTPCapture: true}
	if _, err := NewInvitationsWithOptions(Store{}, "issuer", "http://192.0.2.10:8088", key, options); err != nil {
		t.Fatal("explicit capture rejected", err)
	}
	for _, origin := range []string{"ftp://capture.test", "http://capture.test/path", "http://user:password@capture.test", "http://capture.test?token=x", "http://capture.test#token"} {
		if _, err := NewInvitationsWithOptions(Store{}, "issuer", origin, key, options); err == nil {
			t.Fatal("capture bypassed origin validation")
		}
	}
}

// This test uses a dedicated Mailpit container and the fixture's disposable
// PostgreSQL database. It never targets the application database or real SMTP.
func TestMailpitInvitationDeliveryAndAcceptance(t *testing.T) {
	smtpAddress := os.Getenv("AUTH_MAILPIT_TEST_SMTP_ADDR")
	if smtpAddress == "" {
		t.Skip("use node --test docker/mailpit.integration.test.mjs for real Mailpit capture")
	}
	api := os.Getenv("AUTH_MAILPIT_TEST_HTTP_URL")
	password := os.Getenv("AUTH_MAILPIT_TEST_UI_PASSWORD")
	if api == "" || password == "" {
		t.Fatal("Mailpit test HTTP URL and UI password are required")
	}
	i, tenant, raw := invitationFixture(t)
	var err error
	i, err = NewInvitationsWithOptions(i.Store, i.Issuer, "http://192.0.2.10:8088", base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{9}, 32)), InvitationOptions{LocalCapture: true, AllowHTTPCapture: true})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	client := &http.Client{Timeout: 5 * time.Second}
	get := func(endpoint string, authenticated bool) *http.Response {
		t.Helper()
		r, err := http.NewRequestWithContext(ctx, http.MethodGet, api+endpoint, nil)
		if err != nil {
			t.Fatal(err)
		}
		if authenticated {
			r.SetBasicAuth("capture", password)
		}
		response, err := client.Do(r)
		if err != nil {
			t.Fatal(err)
		}
		return response
	}
	unauthorized := get("/api/v1/messages", false)
	unauthorized.Body.Close()
	if unauthorized.StatusCode != http.StatusUnauthorized {
		t.Fatal("Mailpit inbox is not password protected")
	}
	ui := get("/", true)
	ui.Body.Close()
	if ui.StatusCode != http.StatusOK {
		t.Fatal("Mailpit inbox UI is unavailable")
	}
	email := "capture-" + uuid.NewString() + "@example.test"
	id := createInvite(t, i, raw, email)
	firstToken := invitationToken(t, i, id)
	mailer := SMTPMailer{Address: smtpAddress, From: "access@example.test", LocalCapture: true}
	checkCapture := func(token string, generation int) {
		t.Helper()
		if done, err := i.DeliverOne(ctx, mailer); err != nil || !done {
			t.Fatal("delivery was not accepted by Mailpit", err)
		}
		response := get("/api/v1/messages?limit=50", true)
		var listing struct {
			Messages []struct{ ID string }
		}
		err = json.NewDecoder(response.Body).Decode(&listing)
		response.Body.Close()
		if err != nil || response.StatusCode != http.StatusOK {
			t.Fatal("could not read captured messages")
		}
		matched := false
		for _, message := range listing.Messages {
			response = get("/api/v1/message/"+message.ID, true)
			var detail struct {
				Text string
				To   []struct{ Address string }
			}
			err = json.NewDecoder(io.LimitReader(response.Body, 1<<20)).Decode(&detail)
			response.Body.Close()
			if err != nil {
				t.Fatal("invalid Mailpit message response")
			}
			if len(detail.To) == 1 && detail.To[0].Address == email && strings.Contains(detail.Text, i.Origin+"/invite#"+token) {
				matched = true
			}
		}
		if !matched {
			t.Fatal("Mailpit did not capture the intended recipient and invitation link")
		}
		var state string
		var payload []byte
		var actualGeneration int
		if err := i.Store.DB.QueryRow(ctx, `SELECT state,payload,generation FROM identity.invitation_delivery WHERE invitation_id=$1`, id).Scan(&state, &payload, &actualGeneration); err != nil || state != "sent" || payload != nil || actualGeneration != generation {
			t.Fatal("capture did not finalize delivery or clear encrypted material", err)
		}
	}
	checkCapture(firstToken, 1)
	if _, err = i.Store.DB.Exec(ctx, `UPDATE identity.invitation_delivery SET requested_at=now()-interval '2 minutes' WHERE invitation_id=$1`, id); err != nil {
		t.Fatal(err)
	}
	if err = i.Change(ctx, raw, id, 1, "resend"); err != nil {
		t.Fatal(err)
	}
	if _, err = i.Begin(ctx, firstToken); err == nil {
		t.Fatal("resend left the old captured invitation active")
	}
	newToken := invitationToken(t, i, id)
	checkCapture(newToken, 2)
	session, err := i.Accept(ctx, digest(newToken), recipient(email, "mailpit-recipient"))
	if err != nil {
		t.Fatal("captured invitation could not be accepted", err)
	}
	resolved, err := i.Store.Resolve(ctx, session)
	if err != nil || resolved.TenantID != tenant || len(resolved.Roles) != 1 || resolved.Roles[0] != "case_investigator" {
		t.Fatal("captured invitation granted the wrong tenant or role", err)
	}
	if _, err = i.Accept(ctx, digest(newToken), recipient(email, "mailpit-recipient")); err == nil {
		t.Fatal("captured invitation was accepted twice")
	}
}
