package postgres

import (
	"strings"
	"testing"
	"time"

	"github.com/Kwasi-itc/New-fraud-system/backend/ingestion-service/internal/domain/ingestion"
)

func captureTestDefs() captureDefs {
	return captureDefs{rollups: []ingestion.RollupDefinition{
		{ID: "agg", GroupField: "merchant_id", TimeField: "created_at", ValueField: "amount",
			ValueType: ingestion.RollupValueTypeFloat, Purpose: ingestion.RollupPurposeAggregate},
		{ID: "prof", GroupField: "merchant_id", TimeField: "created_at", ValueField: "amount",
			ValueType: ingestion.RollupValueTypeFloat, Purpose: ingestion.RollupPurposeProfile},
	}}
}

func captureTestValues(merchant *string, at *time.Time, amount string, bin int32) watchedValues {
	return watchedValues{
		{name: "merchant_id", kind: watchedFieldText}:   {text: merchant},
		{name: "created_at", kind: watchedFieldTime}:    {ts: at},
		{name: "amount", kind: watchedFieldNumericText}: {text: &amount},
		{name: "amount", kind: watchedFieldBin}:         {bin: &bin},
	}
}

func TestCaptureMarksProfileDeltasAndCreatedRecords(t *testing.T) {
	src := captureSource{tenantID: "t", schemaName: "s", tableName: "transactions", lookupField: "object_id", objectID: "tx-1"}
	m := "m1"
	at := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	out, err := buildInsertCapture(src, captureTestDefs(), captureTestValues(&m, &at, "12.5", 700), at)
	if err != nil {
		t.Fatal(err)
	}
	if len(out.deltas) != 2 || len(out.created) != 1 || out.created[0].source.objectID != "tx-1" {
		t.Fatalf("capture: %+v", out)
	}
	for _, d := range out.deltas {
		if d.SourceTable != "transactions" || d.SourceObjectID != "tx-1" {
			t.Fatalf("delta without source: %+v", d)
		}
		if d.ExclusionScoped != (d.DefinitionID == "prof") {
			t.Fatalf("only profile-purpose deltas are exclusion scoped: %+v", d)
		}
	}
	// A created record with a NULL entity yields no delta but is still
	// reported, so a period exclusion can cover it before a later patch.
	out, err = buildInsertCapture(src, captureTestDefs(), captureTestValues(nil, &at, "1", 600), at)
	if err != nil || len(out.deltas) != 0 || len(out.created) != 1 {
		t.Fatalf("null entity capture: %+v %v", out, err)
	}
	// Tables with only aggregate-purpose definitions report no created records.
	aggOnly := captureDefs{rollups: captureTestDefs().rollups[:1]}
	out, err = buildInsertCapture(src, aggOnly, captureTestValues(&m, &at, "1", 600), at)
	if err != nil || len(out.created) != 0 || out.deltas[0].ExclusionScoped {
		t.Fatalf("aggregate-only capture: %+v %v", out, err)
	}
	// Updates carry the source on both images and report no created record.
	n := "m2"
	upd, err := buildUpdateCapture(src, captureTestDefs(), captureTestValues(&m, &at, "1", 600), captureTestValues(&n, &at, "2", 640), at)
	if err != nil || len(upd.deltas) != 4 || len(upd.created) != 0 {
		t.Fatalf("update capture: %+v %v", upd, err)
	}
	for _, d := range upd.deltas {
		if d.SourceObjectID != "tx-1" {
			t.Fatalf("update delta without source: %+v", d)
		}
	}
}

func TestExclusionAntiJoinOnlyForProfileDefinitionsAndQualified(t *testing.T) {
	defs := captureTestDefs().rollups
	if got := exclusionAntiJoinSQL(defs[0], "object_id", `"s"."t"`, 3, 4); got != "" {
		t.Fatalf("aggregate definition must count every record: %s", got)
	}
	got := exclusionAntiJoinSQL(defs[1], "object_id", `"s"."t"`, 3, 4)
	for _, want := range []string{`"s"."t"."object_id"::text`, "$3::uuid", "$4::text", "training_excluded_records"} {
		if !strings.Contains(got, want) {
			t.Fatalf("anti-join %q lacks %q", got, want)
		}
	}
	defer func() {
		if recover() == nil {
			t.Fatal("an unqualified anti-join would compare the excluded-records table with itself")
		}
	}()
	exclusionAntiJoinSQL(defs[1], "object_id", "", 3, 4)
}

func TestPeriodPredicatesAreHalfOpen(t *testing.T) {
	if got := periodTimePredicate("r", "created_at", "$2", "$3"); got != `r."created_at" >= $2 AND r."created_at" < $3` {
		t.Fatalf("time predicate: %s", got)
	}
	if got := periodEntityPredicate("r", "account_id", "$1::text"); got != `r."account_id"::text = $1::text` {
		t.Fatalf("entity predicate: %s", got)
	}
}
