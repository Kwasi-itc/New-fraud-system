package service

import (
	"context"
	"encoding/json"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	domainast "github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/domain/ast"
	"github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/domain/decision"
	"github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/domain/scenario"
	"github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/ports"
	asteval "github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/runtime/ast_eval"
	storepostgres "github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/store/postgres"
)

// is_novel on the inline decision path (public decision endpoints with
// `fields`), end to end through DecisionService.EvaluateAllLiveScenarios and
// the real seen-value views, including ingestion's record markers (ingestion
// migration 000008). Ingestion's writes are reproduced with SQL: the
// decision engine owns no writer for these tables, and ingestion's own
// integration tests pin that its ingest transaction writes exactly these rows.
// Requires DECISION_ENGINE_TEST_DATABASE_URL (disposable database per test).

type noveltyHarness struct {
	t      *testing.T
	pool   *pgxpool.Pool
	f      statsFixture
	tenant string
	setID  string
	reader *storepostgres.StatisticsReader
}

func newNoveltyHarness(t *testing.T, now time.Time) noveltyHarness {
	t.Helper()
	pool, _ := riskIntegrationPool(t)
	h := noveltyHarness{t: t, pool: pool, f: statsFixture{pool: pool, ctx: context.Background()},
		tenant: uuid.NewString(), setID: uuid.NewString(), reader: storepostgres.NewStatisticsReader(pool, time.Millisecond)}
	h.f.seenValueDefinition(t, h.tenant, h.setID, "account_devices", "device_id", "active", now.Add(-200*24*time.Hour), 400)
	return h
}

// sighting reproduces one ingest transaction's seen-value writes for record
// objectID (entity account, value device) at time at: upsert of the value row
// with ingestion's LEAST / 24h-throttle rules, the entity counter, and the
// record marker. q is the pool or an open transaction.
func sighting(t *testing.T, q sqlExecutor, tenant, setID, objectID, account, device string, at time.Time) {
	t.Helper()
	if _, err := q.Exec(context.Background(), `
		WITH v AS (
			INSERT INTO core_ingestion.entity_seen_values AS s (tenant_id, definition_id, entity_value, seen_value, first_seen_at, last_seen_at)
			VALUES ($1, $2, $3, $4, $5, $5)
			ON CONFLICT (tenant_id, definition_id, entity_value, seen_value) DO UPDATE SET
				first_seen_at = LEAST(s.first_seen_at, EXCLUDED.first_seen_at),
				previous_last_seen_at = CASE WHEN EXCLUDED.last_seen_at >= s.last_seen_at + interval '1 day' THEN s.last_seen_at ELSE s.previous_last_seen_at END,
				last_seen_at = CASE WHEN EXCLUDED.last_seen_at >= s.last_seen_at + interval '1 day' THEN EXCLUDED.last_seen_at ELSE s.last_seen_at END
			RETURNING 1
		), e AS (
			INSERT INTO core_ingestion.entity_seen_value_entities (tenant_id, definition_id, entity_value, value_count, cardinality_cap, updated_at)
			VALUES ($1, $2, $3, 1, 1000, $5)
			ON CONFLICT (tenant_id, definition_id, entity_value) DO NOTHING
			RETURNING 1
		)
		INSERT INTO core_ingestion.entity_seen_value_records (tenant_id, definition_id, object_id, entity_value, seen_value, sighted_at)
		VALUES ($1, $2, $6, $3, $4, $5)
		ON CONFLICT (tenant_id, definition_id, object_id) DO UPDATE SET
			entity_value = EXCLUDED.entity_value, seen_value = EXCLUDED.seen_value, sighted_at = EXCLUDED.sighted_at`,
		tenant, setID, account, device, at, objectID); err != nil {
		t.Fatalf("sighting %s: %v", objectID, err)
	}
}

// noveltyService is a DecisionService with one live scenario whose only rule
// is `is_novel(account_devices, device_id, P30D) = true` (score 60), reading
// the real views. A null answer skips the rule.
func noveltyService(t *testing.T, tenant string, reader *storepostgres.StatisticsReader, now time.Time) *DecisionService {
	t.Helper()
	trueFormula, _ := json.Marshal(domainast.Node{Constant: true})
	ruleFormula, _ := json.Marshal(domainast.Node{Function: "=", Children: []domainast.Node{
		{Function: "is_novel", NamedChildren: map[string]domainast.Node{
			"set": {Constant: "account_devices"}, "value": {Function: "Payload", Children: []domainast.Node{{Constant: "device_id"}}}, "lookback": {Constant: "P30D"},
		}},
		{Constant: true},
	}})
	iter := "iter-novel"
	review, block, decline := 10, 50, 100
	tx := echoRuleExecutionsTxManager{}
	svc := NewDecisionService(
		tx,
		fixedIDGenerator{id: uuid.MustParse("11111111-1111-1111-1111-111111111111")},
		fixedClock{now: now},
		&publicationDataModelReader{model: ports.TenantModel{
			RevisionID: "rev-1", RecordLookupField: "object_id",
			Tables: map[string]ports.TenantModelTable{"transactions": {ID: "t1", Name: "transactions", Fields: map[string]ports.TenantModelField{
				"object_id":  {Name: "object_id", Type: "string"},
				"account_id": {Name: "account_id", Type: "int"},
				"device_id":  {Name: "device_id", Type: "string"},
			}}},
		}},
		multiScenarioRepoStub{scenarios: []scenario.Scenario{{ID: "s-novel", TenantID: tenant, TriggerObjectType: "transactions", LiveIterationID: &iter}}},
		multiIterationRepoStub{iterations: map[string]scenario.Iteration{
			iter: {ID: iter, ScenarioID: "s-novel", TenantID: tenant, TriggerFormula: trueFormula, ScoreReviewThreshold: &review, ScoreBlockAndReviewThreshold: &block, ScoreDeclineThreshold: &decline},
		}},
		ruleListMapStub{byIter: map[string][]scenario.Rule{iter: {{ID: "r-novel", TenantID: tenant, IterationID: iter, Name: "new device", Formula: ruleFormula, ScoreModifier: 60}}}},
		&overloadedOnSecondAggregateReader{},
		countingDecisionRepo{counter: &atomic.Int32{}},
		nilRuleExecutionRepository(nil),
		&workflowRepoStub{},
		noopWorkflowRuleRepo{},
		noopWorkflowConditionRepo{},
		noopWorkflowActionRepo{},
		workflowExecutionRepoStub{},
		nilRuleSnoozeRepository(nil),
		countingOutboxRepo{counter: &atomic.Int32{}},
		stubCustomListRepo{},
		stubRecordTagRepo{},
		stubRiskRepo{},
		stubIPFlagRepo{},
		nilScreeningConfigRepository(nil),
		nilScreeningExecutionRepository(nil),
		nilScoringConfigRepository(nil),
		nilScoringRequestRepository(nil),
		nil, nil, nil, nil,
		asteval.AggregatePushdownModeEnabled,
		[]string{"count"},
		1, 1, 0, nil,
	)
	svc.InlinePolicy.Enabled = false
	svc.SetStatisticsReaders(reader, reader)
	return &svc
}

// echoRuleExecutionsTxManager commits nothing but returns the rule
// executions it is given, so results carry the evaluation evidence.
type echoRuleExecutionsTxManager struct{}

type echoRuleExecutionRepo struct{ nilRuleExecutionRepository }

func (echoRuleExecutionRepo) CreateMany(_ context.Context, items []decision.RuleExecution) ([]decision.RuleExecution, error) {
	return items, nil
}

func (echoRuleExecutionsTxManager) Run(ctx context.Context, fn func(ports.MutationStore) error) error {
	return fn(decisionMutationStoreStub{
		decisionRepo:           countingDecisionRepo{counter: &atomic.Int32{}},
		ruleExecutionRepo:      echoRuleExecutionRepo{},
		workflowExecutionRepo:  workflowExecutionRepoStub{},
		screeningExecutionRepo: nilScreeningExecutionRepository(nil),
		scoringRequestRepo:     nilScoringRequestRepository(nil),
		outboxRepo:             countingOutboxRepo{counter: &atomic.Int32{}},
	})
}

type noveltyOutcome struct {
	outcome string // hit (novel); no_hit (seen, or null with a null_reason)
	source  string // trigger_time_source
	reason  string // null_reason
}

func findStatDetails(node *domainast.EvaluationNode) map[string]any {
	if node == nil {
		return nil
	}
	if node.Function == "is_novel" {
		return node.Details
	}
	for i := range node.Children {
		if d := findStatDetails(&node.Children[i]); d != nil {
			return d
		}
	}
	return nil
}

// inlineDecision runs the public inline path: fields supplied, no ingestion
// time.
func inlineDecision(t *testing.T, svc *DecisionService, tenant, objectID string, account int64, device string) noveltyOutcome {
	t.Helper()
	result, err := svc.EvaluateAllLiveScenarios(context.Background(), tenant, DecisionEvaluationRequest{
		ObjectID: objectID, ObjectType: "transactions",
		Fields: map[string]any{"object_id": objectID, "account_id": account, "device_id": device},
	})
	if err != nil {
		t.Fatalf("inline decision %s/%s: %v", objectID, device, err)
	}
	if len(result.Results) != 1 || len(result.Results[0].RuleExecutions) != 1 {
		t.Fatalf("unexpected result shape: %+v", result)
	}
	exec := result.Results[0].RuleExecutions[0]
	out := noveltyOutcome{outcome: exec.Outcome}
	if d := findStatDetails(exec.Evaluation); d != nil {
		out.source, _ = d["trigger_time_source"].(string)
		out.reason, _ = d["null_reason"].(string)
	}
	return out
}

func expectNovelty(t *testing.T, label string, got noveltyOutcome, outcome, source string) {
	t.Helper()
	if got.outcome != outcome || got.reason != "" || (source != "" && got.source != source) {
		t.Fatalf("%s: outcome %q (source %q, reason %q), want %q (source %q)", label, got.outcome, got.source, got.reason, outcome, source)
	}
}

const (
	novel = "hit"
	seen  = "no_hit"
)

// TestIntegrationIsNovelInlineSequencing covers the three sequencing cases on
// the inline decision path: (a) the record is not ingested yet, (b) it was
// ingested before the decision (its own sighting must not count), (c) retries
// give the first answer. Plus a record stored with another value, tenant
// isolation and the coverage / overflow nulls.
func TestIntegrationIsNovelInlineSequencing(t *testing.T) {
	now := time.Date(2026, 12, 3, 12, 0, 0, 0, time.UTC)
	day := 24 * time.Hour
	h := newNoveltyHarness(t, now)
	svc := noveltyService(t, h.tenant, h.reader, now)

	// History of account 42 from other records.
	sighting(t, h.pool, h.tenant, h.setID, "old-1", "42", "dev-recent", now.Add(-5*day))
	sighting(t, h.pool, h.tenant, h.setID, "old-2", "42", "dev-stale", now.Add(-90*day))
	sighting(t, h.pool, h.tenant, h.setID, "old-3", "42", "dev-stale", now.Add(-60*day))

	t.Run("a: not ingested", func(t *testing.T) {
		expectNovelty(t, "new device", inlineDecision(t, svc, h.tenant, "tx-a1", 42, "dev-new"), novel, asteval.TriggerTimeSourceDecisionTime)
		expectNovelty(t, "device used 5 days ago", inlineDecision(t, svc, h.tenant, "tx-a2", 42, "dev-recent"), seen, asteval.TriggerTimeSourceDecisionTime)
		expectNovelty(t, "device last used 60 days ago", inlineDecision(t, svc, h.tenant, "tx-a3", 42, "dev-stale"), novel, asteval.TriggerTimeSourceDecisionTime)
		expectNovelty(t, "entity never seen", inlineDecision(t, svc, h.tenant, "tx-a4", 99, "dev-new"), novel, asteval.TriggerTimeSourceDecisionTime)
	})

	t.Run("b: ingested before the decision", func(t *testing.T) {
		// First use of a device, ingested two seconds before the decision.
		sighting(t, h.pool, h.tenant, h.setID, "tx-b1", "42", "dev-b1", now.Add(-2*time.Second))
		expectNovelty(t, "own first sighting", inlineDecision(t, svc, h.tenant, "tx-b1", 42, "dev-b1"), novel, asteval.TriggerTimeSourceRecordMarker)
		// The record refreshed last_seen of a device last used 60 days ago.
		sighting(t, h.pool, h.tenant, h.setID, "tx-b2", "42", "dev-stale", now.Add(-2*time.Second))
		expectNovelty(t, "own refresh of a stale device", inlineDecision(t, svc, h.tenant, "tx-b2", 42, "dev-stale"), novel, asteval.TriggerTimeSourceRecordMarker)
		// Its sighting was throttled behind another record's 5 days earlier.
		sighting(t, h.pool, h.tenant, h.setID, "tx-b3", "42", "dev-recent", now.Add(-2*time.Second))
		expectNovelty(t, "device used by another record before", inlineDecision(t, svc, h.tenant, "tx-b3", 42, "dev-recent"), seen, asteval.TriggerTimeSourceRecordMarker)
		// A record of another entity using the same object id pattern does
		// not matter; another record using dev-b1 after tx-b1 leaves tx-b1 novel.
		sighting(t, h.pool, h.tenant, h.setID, "tx-b4", "42", "dev-b1", now.Add(-time.Second))
		expectNovelty(t, "later use by another record", inlineDecision(t, svc, h.tenant, "tx-b1", 42, "dev-b1"), novel, asteval.TriggerTimeSourceRecordMarker)
		expectNovelty(t, "the later record itself", inlineDecision(t, svc, h.tenant, "tx-b4", 42, "dev-b1"), seen, asteval.TriggerTimeSourceRecordMarker)
	})

	t.Run("c: retries", func(t *testing.T) {
		// Decided before ingestion, then ingested, then retried, then retried
		// again two days later after other records used the device.
		first := inlineDecision(t, svc, h.tenant, "tx-c1", 42, "dev-c1")
		expectNovelty(t, "before ingestion", first, novel, asteval.TriggerTimeSourceDecisionTime)
		sighting(t, h.pool, h.tenant, h.setID, "tx-c1", "42", "dev-c1", now.Add(time.Second))
		later := noveltyService(t, h.tenant, h.reader, now.Add(time.Minute))
		expectNovelty(t, "retry after ingestion", inlineDecision(t, later, h.tenant, "tx-c1", 42, "dev-c1"), novel, asteval.TriggerTimeSourceRecordMarker)
		sighting(t, h.pool, h.tenant, h.setID, "tx-c2", "42", "dev-c1", now.Add(26*time.Hour))
		muchLater := noveltyService(t, h.tenant, h.reader, now.Add(2*day))
		expectNovelty(t, "retry two days later", inlineDecision(t, muchLater, h.tenant, "tx-c1", 42, "dev-c1"), novel, asteval.TriggerTimeSourceRecordMarker)
		expectNovelty(t, "repeat", inlineDecision(t, muchLater, h.tenant, "tx-c1", 42, "dev-c1"), novel, asteval.TriggerTimeSourceRecordMarker)
	})

	t.Run("record stored with another value", func(t *testing.T) {
		sighting(t, h.pool, h.tenant, h.setID, "tx-d1", "42", "dev-d-stored", now.Add(-time.Hour))
		expectNovelty(t, "inline value used by others", inlineDecision(t, svc, h.tenant, "tx-d1", 42, "dev-recent"), seen, asteval.TriggerTimeSourceDecisionTime)
		expectNovelty(t, "inline value never used", inlineDecision(t, svc, h.tenant, "tx-d1", 42, "dev-d-new"), novel, asteval.TriggerTimeSourceDecisionTime)
		// The record's own earlier pair counts as an earlier use when the
		// payload switches back to it later (it no longer holds that pair).
		expectNovelty(t, "inline value the record held", inlineDecision(t, svc, h.tenant, "tx-d2", 42, "dev-d-stored"), seen, asteval.TriggerTimeSourceDecisionTime)
	})

	t.Run("tenant isolation", func(t *testing.T) {
		other := uuid.NewString()
		otherSet := uuid.NewString()
		h.f.seenValueDefinition(t, other, otherSet, "account_devices", "device_id", "active", now.Add(-200*day), 400)
		// Same object id and device in the other tenant, sighted first there.
		sighting(t, h.pool, other, otherSet, "tx-shared", "42", "dev-shared", now.Add(-2*time.Second))
		// In this tenant another record used dev-shared yesterday; tx-shared is
		// not ingested here, so the other tenant's marker must not apply.
		sighting(t, h.pool, h.tenant, h.setID, "tx-x", "42", "dev-shared", now.Add(-day))
		expectNovelty(t, "this tenant", inlineDecision(t, svc, h.tenant, "tx-shared", 42, "dev-shared"), seen, asteval.TriggerTimeSourceDecisionTime)
		otherSvc := noveltyService(t, other, h.reader, now)
		expectNovelty(t, "other tenant", inlineDecision(t, otherSvc, other, "tx-shared", 42, "dev-shared"), novel, asteval.TriggerTimeSourceRecordMarker)
	})

	t.Run("nulls on the inline path", func(t *testing.T) {
		young, youngSet := uuid.NewString(), uuid.NewString()
		h.f.seenValueDefinition(t, young, youngSet, "account_devices", "device_id", "active", now.Add(-10*day), 400)
		youngSvc := noveltyService(t, young, h.reader, now)
		// A null is_novel never matches (the rule does not fire); the
		// evidence carries the reason.
		got := inlineDecision(t, youngSvc, young, "tx-n1", 42, "dev-new")
		if got.outcome == novel || got.reason != "incomplete_coverage" || got.source != asteval.TriggerTimeSourceDecisionTime {
			t.Fatalf("lookback before coverage: %+v", got)
		}
		h.f.seenEntity(t, h.tenant, h.setID, "7", 1001, true)
		got = inlineDecision(t, svc, h.tenant, "tx-n2", 7, "dev-new")
		if got.outcome == novel || got.reason != "entity_overflowed" {
			t.Fatalf("overflowed: %+v", got)
		}
	})
}

// sqlExecutor is satisfied by *pgxpool.Pool and pgx.Tx.
type sqlExecutor interface {
	Exec(context.Context, string, ...any) (pgconn.CommandTag, error)
}

// TestIntegrationIsNovelInlineConcurrentWithIngest races inline decisions
// for a record against that record's ingest transaction. Every decision reads
// one snapshot: before the commit it sees neither the sighting nor the marker
// (the payload is a use at decision time), after it sees both (the marker
// excludes the record's own sighting). Both give the same answer.
func TestIntegrationIsNovelInlineConcurrentWithIngest(t *testing.T) {
	now := time.Date(2026, 12, 3, 12, 0, 0, 0, time.UTC)
	day := 24 * time.Hour
	h := newNoveltyHarness(t, now)
	svc := noveltyService(t, h.tenant, h.reader, now)
	sighting(t, h.pool, h.tenant, h.setID, "old-1", "42", "dev-recent", now.Add(-5*day))
	sighting(t, h.pool, h.tenant, h.setID, "old-2", "42", "dev-stale", now.Add(-60*day))

	for _, tc := range []struct {
		object, device, want string
	}{
		{"tx-race-new", "dev-race-new", novel}, // first use
		{"tx-race-stale", "dev-stale", novel},  // refreshes a device unused for 60 days
		{"tx-race-recent", "dev-recent", seen}, // used by another record 5 days ago
	} {
		t.Run(tc.object, func(t *testing.T) {
			ctx := context.Background()
			tx, err := h.pool.Begin(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer tx.Rollback(ctx)
			sighting(t, tx, h.tenant, h.setID, tc.object, "42", tc.device, now.Add(-time.Millisecond))

			const deciders = 16
			var wg sync.WaitGroup
			results := make(chan noveltyOutcome, deciders*2)
			committed := make(chan struct{})
			for i := 0; i < deciders; i++ {
				wg.Add(1)
				go func(i int) {
					defer wg.Done()
					if i%2 == 1 {
						<-committed
					}
					results <- inlineDecision(t, svc, h.tenant, tc.object, 42, tc.device)
				}(i)
			}
			// Let the first half read while the ingest is uncommitted.
			time.Sleep(50 * time.Millisecond)
			if err := tx.Commit(ctx); err != nil {
				t.Fatal(err)
			}
			close(committed)
			wg.Wait()
			results <- inlineDecision(t, svc, h.tenant, tc.object, 42, tc.device)
			close(results)
			sources := map[string]int{}
			for got := range results {
				if got.outcome != tc.want {
					t.Fatalf("decision during ingest: %+v, want %s", got, tc.want)
				}
				sources[got.source]++
			}
			if sources[asteval.TriggerTimeSourceRecordMarker] == 0 {
				t.Fatalf("no decision observed the committed marker: %v", sources)
			}
		})
	}
}

// TestIntegrationIsNovelStoredAndEventPathsUseTheMarker checks that stored
// evaluation and record-ingested events share the inline resolution: a write
// that did not change the pair (an unrelated patch, which moves updated_at)
// no longer makes the record's own sighting look earlier.
func TestIntegrationIsNovelStoredAndEventPathsUseTheMarker(t *testing.T) {
	now := time.Date(2026, 12, 3, 12, 0, 0, 0, time.UTC)
	h := newNoveltyHarness(t, now)
	ctx := context.Background()
	established := now.Add(-3 * time.Hour)
	patched := now.Add(-time.Hour)
	sighting(t, h.pool, h.tenant, h.setID, "tx-s1", "42", "dev-s1", established)
	node := statNode("is_novel", map[string]domainast.Node{"set": {Constant: "account_devices"}, "value": payloadField("device_id"), "lookback": {Constant: "P30D"}})
	fields := map[string]any{"account_id": int64(42), "device_id": "dev-s1"}
	for _, source := range []string{asteval.TriggerIngestedAtSourceStoredRecord, asteval.TriggerIngestedAtSourceIngestionEvent} {
		rt := statisticsRuntime(h.tenant, h.reader, fields, patched)
		rt.ObjectID, rt.Now, rt.TriggerIngestedAtSource = "tx-s1", now, source
		value, err := asteval.EvaluateNode(ctx, node, rt)
		if err != nil || value != true {
			t.Fatalf("%s after unrelated patch: %v, %v; want novel", source, value, err)
		}
		// Without a marker (record sighted before ingestion migration 000008)
		// the version's ingestion time is the fallback, as before.
		rt = statisticsRuntime(h.tenant, h.reader, fields, patched)
		rt.ObjectID, rt.Now, rt.TriggerIngestedAtSource = "tx-premarker", now, source
		if value, err := asteval.EvaluateNode(ctx, node, rt); err != nil || value != false {
			t.Fatalf("%s without marker: %v, %v; want the pre-marker answer (seen)", source, value, err)
		}
	}
	// An event older than the marker's pair (the pair was re-established
	// after this version) falls back to the event time.
	rt := statisticsRuntime(h.tenant, h.reader, fields, established.Add(-time.Minute))
	rt.ObjectID, rt.Now, rt.TriggerIngestedAtSource = "tx-s1", now, asteval.TriggerIngestedAtSourceIngestionEvent
	if value, err := asteval.EvaluateNode(ctx, node, rt); err != nil || value != true {
		t.Fatalf("older event: %v, %v", value, err)
	}
}

// TestIntegrationIsNovelOneReadPerDecision: each is_novel call is one
// statement, shared by every rule of a decision through the cache.
func TestIntegrationIsNovelOneReadPerDecision(t *testing.T) {
	now := time.Date(2026, 12, 3, 12, 0, 0, 0, time.UTC)
	h := newNoveltyHarness(t, now)
	counting := &countingSeenReader{inner: h.reader}
	node := statNode("is_novel", map[string]domainast.Node{"set": {Constant: "account_devices"}, "value": payloadField("device_id"), "lookback": {Constant: "P30D"}})
	rt := statisticsRuntime(h.tenant, h.reader, map[string]any{"account_id": int64(42), "device_id": "dev-1"}, time.Time{})
	rt.SeenValueReader, rt.ObjectID, rt.Now = counting, "tx-1", now
	for i := 0; i < 3; i++ {
		if _, err := asteval.EvaluateNode(context.Background(), node, rt); err != nil {
			t.Fatal(err)
		}
	}
	if counting.observations != 1 || counting.objectID != "tx-1" {
		t.Fatalf("observation reads %d for object %q, want 1 for tx-1", counting.observations, counting.objectID)
	}
}

type countingSeenReader struct {
	inner        *storepostgres.StatisticsReader
	mu           sync.Mutex
	observations int
	objectID     string
}

func (c *countingSeenReader) SeenValueSet(ctx context.Context, tenantID, setName string) (ports.SeenValueSet, bool, error) {
	return c.inner.SeenValueSet(ctx, tenantID, setName)
}

func (c *countingSeenReader) SeenValueObservation(ctx context.Context, tenantID string, set ports.SeenValueSet, entity, value, objectID string) (ports.SeenValueObservation, error) {
	c.mu.Lock()
	c.observations++
	c.objectID = objectID
	c.mu.Unlock()
	return c.inner.SeenValueObservation(ctx, tenantID, set, entity, value, objectID)
}
