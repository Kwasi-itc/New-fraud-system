package postgres

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

func TestDBTimingAttributesWaitSQLAndHoldToReleasedConnection(t *testing.T) {
	var log bytes.Buffer
	start := time.Unix(100, 0)
	now := start
	tracer := newDBTimingTracer(slog.New(slog.NewJSONHandler(&log, nil)), func() time.Time { return now })
	conn := new(pgx.Conn)
	ctx := tracer.TraceAcquireStart(context.Background(), nil, pgxpool.TraceAcquireStartData{})
	now = now.Add(3 * time.Millisecond)
	tracer.TraceAcquireEnd(ctx, nil, pgxpool.TraceAcquireEndData{Conn: conn})
	for _, sql := range []string{"begin read only", "SET LOCAL statement_timeout = '500ms'", `SELECT SUM("amount") FROM "tenant_test"."wallet_transactions"`, "commit"} {
		queryCtx := tracer.TraceQueryStart(ctx, conn, pgx.TraceQueryStartData{SQL: sql})
		now = now.Add(time.Millisecond)
		tracer.TraceQueryEnd(queryCtx, conn, pgx.TraceQueryEndData{})
		now = now.Add(time.Millisecond)
	}
	tracer.TraceRelease(nil, pgxpool.TraceReleaseData{Conn: conn})
	tracer.TraceRelease(nil, pgxpool.TraceReleaseData{Conn: conn}) // no duplicate accounting
	now = start.Add(6 * time.Second)
	ctx = tracer.TraceAcquireStart(context.Background(), nil, pgxpool.TraceAcquireStartData{})
	tracer.TraceAcquireEnd(ctx, nil, pgxpool.TraceAcquireEndData{})
	var row struct {
		Paths map[string]struct {
			Acquire dbTimingStats `json:"acquire"`
			Hold    dbTimingStats `json:"hold"`
			SQLUS   int64         `json:"sql_us"`
			TxSQLUS int64         `json:"tx_control_sql_us"`
			Calls   int           `json:"sql_calls"`
		} `json:"connection_paths"`
	}
	if err := json.Unmarshal(log.Bytes(), &row); err != nil {
		t.Fatalf("parse timing: %v; log=%s", err, log.String())
	}
	p := row.Paths["raw_aggregate"]
	if p.Acquire.Count != 1 || p.Acquire.TotalUS != 3000 || p.Hold.Count != 1 || p.Hold.TotalUS != 8000 || p.SQLUS != 4000 || p.TxSQLUS != 3000 || p.Calls != 4 {
		t.Fatalf("unexpected trace for raw aggregate lease: %+v", p)
	}
}

func TestDBTimingClassifiesDecisionWritesAndCTEs(t *testing.T) {
	for sql, want := range map[string]string{
		"WITH selected AS (SELECT id FROM core.scenarios) SELECT * FROM selected":                          "scenario_metadata",
		"WITH inserted AS (INSERT INTO core.risk_signals VALUES ($1) RETURNING id) SELECT * FROM inserted": "risk_signal_write",
		"INSERT INTO core.rule_executions VALUES ($1)":                                                     "rule_execution_write",
		"INSERT INTO core.decisions VALUES ($1)":                                                           "decision_write",
		"ROLLBACK TO SAVEPOINT anomaly_feature_log":                                                        "tx_savepoint",
		"WITH x AS (SELECT 1) SELECT * FROM x":                                                             "cte_other",
	} {
		if got := dbTimingKind(sql); got != want {
			t.Errorf("%q classified as %q, want %q", sql, got, want)
		}
	}
}
