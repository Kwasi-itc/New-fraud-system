package service

import (
	"context"
	"reflect"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/domain/ast"
	"github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/domain/decision"
	storepostgres "github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/store/postgres"
)

type batchProbe struct {
	*pgxpool.Pool
	calls int
}

func (p *batchProbe) Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error) {
	p.calls++
	return p.Pool.Query(ctx, sql, args...)
}

func TestIntegrationRuleExecutionBatch(t *testing.T) {
	pool, _ := riskIntegrationPool(t)
	ctx := t.Context()
	f := newRPFixture(t, pool, uuid.NewString(), 13)
	now := time.Now().UTC().Truncate(time.Microsecond)
	id := f.decision(t, now, "accept", nil, nil)
	execOrFatal(t, pool, "DELETE FROM core.rule_executions WHERE decision_id=$1", id)
	probe := &batchProbe{Pool: pool}
	repo := storepostgres.NewRuleExecutionRepository(probe)
	if rows, err := repo.CreateMany(ctx, nil); err != nil || len(rows) != 0 || probe.calls != 0 {
		t.Fatal("empty batch must not query")
	}
	items := make([]decision.RuleExecution, len(f.rules))
	for i, rule := range f.rules {
		items[i] = decision.RuleExecution{ID: uuid.NewString(), DecisionID: id, RuleID: rule, RuleName: "A 'quoted' name",
			Outcome: "no_hit", ScoreModifier: i - 3, CreatedAt: now}
	}
	items[0].Evaluation = &ast.EvaluationNode{Function: "eq", ReturnValue: true}
	items[1].SkipReason = "condition"
	items[1].Outcome = "skipped"
	assertEmpty := func() {
		t.Helper()
		if rows, err := repo.ListByDecision(ctx, f.tenant, id); err != nil || len(rows) != 0 {
			t.Fatalf("partial results: %d, %v", len(rows), err)
		}
	}
	broken := append([]decision.RuleExecution(nil), items...)
	broken[12].RuleID = uuid.NewString()
	if _, err := repo.CreateMany(ctx, broken); err == nil {
		t.Fatal("expected foreign key rejection")
	}
	assertEmpty()
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx)
	if _, err := storepostgres.NewRuleExecutionRepository(tx).CreateMany(ctx, items); err != nil {
		t.Fatal(err)
	}
	if err := tx.Rollback(ctx); err != nil {
		t.Fatal(err)
	}
	assertEmpty()
	probe.calls = 0
	got, err := repo.CreateMany(ctx, items)
	if err != nil || probe.calls != 1 || len(got) != len(items) {
		t.Fatalf("batch returned %d rows, %d calls, %v", len(got), probe.calls, err)
	}
	for i := range got {
		got[i].CreatedAt = got[i].CreatedAt.UTC()
		if !reflect.DeepEqual(got[i], items[i]) {
			t.Fatalf("result %d = %+v, want %+v", i, got[i], items[i])
		}
	}
	if foreign, err := repo.ListByDecision(ctx, uuid.NewString(), id); err != nil || len(foreign) > 0 {
		t.Fatal("tenant isolation failed", err)
	}
}
