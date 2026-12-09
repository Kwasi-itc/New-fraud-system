package training

import (
	"strings"
	"testing"
	"time"

	"github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/domain/decision"
)

func TestForDecisionOutcome(t *testing.T) {
	at := time.Date(2026, 12, 3, 10, 0, 0, 0, time.UTC)
	base := decision.Decision{ID: "d-1", TenantID: "t-1", ObjectType: "transactions", ObjectID: "txn-1"}
	for outcome, want := range map[decision.Outcome]string{
		decision.OutcomeDecline:        ReasonDecisionDecline,
		decision.OutcomeBlockAndReview: ReasonDecisionBlockAndReview,
		decision.OutcomeReview:         "",
		decision.OutcomeApprove:        "",
	} {
		item := base
		item.Outcome = outcome
		got, ok := ForDecisionOutcome(item, "x-1", at)
		if (want != "") != ok {
			t.Fatalf("%s: ok = %v", outcome, ok)
		}
		if !ok {
			continue
		}
		if got.ReasonCode != want || got.SourceRef != "d-1" || got.Source != SourceDecisionOutcome || got.ObjectID != "txn-1" || !got.ExcludedAt.Equal(at) {
			t.Fatalf("%s: %#v", outcome, got)
		}
		if err := got.Validate(); err != nil {
			t.Fatalf("%s: %v", outcome, err)
		}
	}
}

func TestValidateShapes(t *testing.T) {
	start := time.Date(2026, 11, 28, 0, 0, 0, 0, time.UTC)
	end := start.Add(48 * time.Hour)
	tooLong := start.Add(MaxAccountPeriod + time.Hour)
	record := Exclusion{ID: "i", TenantID: "t", Scope: ScopeRecord, ObjectType: "transactions", ObjectID: "x", Source: SourceManual, SourceRef: "op", ReasonCode: "confirmed_fraud", Note: "n", ActorID: "a", RequestHash: "h"}
	period := Exclusion{ID: "i", TenantID: "t", Scope: ScopeEntityPeriod, ObjectType: "transactions", EntityField: "account_id", EntityValue: "acc-1", TimeField: "created_at", PeriodStart: &start, PeriodEnd: &end, Source: SourceAccountPeriod, SourceRef: "op", ReasonCode: "account_takeover", Note: "n", ActorID: "a", RequestHash: "h"}
	if err := record.Validate(); err != nil {
		t.Fatal(err)
	}
	if err := period.Validate(); err != nil {
		t.Fatal(err)
	}
	bad := map[string]Exclusion{}
	b := record
	b.ObjectID = ""
	bad["record without object"] = b
	b = record
	b.EntityField = "account_id"
	bad["record with entity"] = b
	b = record
	b.Source = SourceAccountPeriod
	bad["account period as record"] = b
	b = period
	b.Source = SourceManual
	bad["manual as period"] = b
	b = period
	b.PeriodEnd = &start
	bad["empty period"] = b
	b = period
	b.PeriodEnd = &tooLong
	bad["period too long"] = b
	b = record
	b.ActorID = ""
	bad["manual without actor"] = b
	b = record
	b.Note = strings.Repeat("x", MaxNoteBytes+1)
	bad["note too long"] = b
	b = record
	b.ReasonCode = "Bad Code"
	bad["bad reason"] = b
	b = record
	b.ObjectID = strings.Repeat("x", MaxObjectIDBytes+1)
	bad["object id too long"] = b
	for name, item := range bad {
		if err := item.Validate(); err == nil {
			t.Errorf("%s accepted", name)
		}
	}
}

func TestReversibleAndHash(t *testing.T) {
	for source, want := range map[string]bool{SourceManual: true, SourceAccountPeriod: true, SourceDecisionOutcome: false, SourceInvestigatorReview: false, SourceScreening: false} {
		if Reversible(source) != want {
			t.Fatalf("Reversible(%s) != %v", source, want)
		}
	}
	a := RecordCommand{OperationID: " ABC ", ObjectType: "transactions ", ObjectID: "x", ReasonCode: "other", Note: " note "}.Normalize()
	b := RecordCommand{OperationID: "abc", ObjectType: "transactions", ObjectID: "x", ReasonCode: "other", Note: "note"}.Normalize()
	ha, _ := HashCommand(SourceManual, a)
	hb, _ := HashCommand(SourceManual, b)
	hc, _ := HashCommand(SourceAccountPeriod, b)
	if ha != hb || ha == hc {
		t.Fatalf("hash normalization: %s %s %s", ha, hb, hc)
	}
	if err := CheckReasonCode("account_takeover", ManualReasonCodes); err == nil {
		t.Fatal("account_takeover accepted for a manual record exclusion")
	}
}
