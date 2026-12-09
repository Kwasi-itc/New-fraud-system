package ast_eval

import (
	"context"
	"fmt"
	"sync"
	"testing"
	"time"

	domainast "github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/domain/ast"
	"github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/domain/platform"
	"github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/ports"
)

type countingCustomListRepo struct {
	mu       sync.Mutex
	contains int
}

func (r *countingCustomListRepo) CreateList(ctx context.Context, item platform.CustomList) (platform.CustomList, error) {
	return item, nil
}

func (r *countingCustomListRepo) ListLists(ctx context.Context, tenantID string) ([]platform.CustomList, error) {
	return nil, nil
}

func (r *countingCustomListRepo) GetListByID(ctx context.Context, tenantID, listID string) (platform.CustomList, error) {
	return platform.CustomList{}, nil
}

func (r *countingCustomListRepo) UpdateList(ctx context.Context, item platform.CustomList) (platform.CustomList, error) {
	return item, nil
}

func (r *countingCustomListRepo) DeleteList(ctx context.Context, tenantID, listID string) error {
	return nil
}

func (r *countingCustomListRepo) Create(ctx context.Context, item platform.CustomListEntry) (platform.CustomListEntry, error) {
	return item, nil
}

func (r *countingCustomListRepo) ListEntriesByListID(ctx context.Context, tenantID, listID string) ([]platform.CustomListEntry, error) {
	return nil, nil
}

func (r *countingCustomListRepo) UpdateEntry(ctx context.Context, item platform.CustomListEntry) (platform.CustomListEntry, error) {
	return item, nil
}

func (r *countingCustomListRepo) RenameEntriesByListID(ctx context.Context, tenantID, listID, listName string) error {
	return nil
}

func (r *countingCustomListRepo) DeleteEntry(ctx context.Context, tenantID, listID, entryID string) error {
	return nil
}

func (r *countingCustomListRepo) ListByName(ctx context.Context, tenantID, listName string) ([]platform.CustomListEntry, error) {
	return nil, nil
}

func (r *countingCustomListRepo) Contains(ctx context.Context, tenantID, listName, value string, _ time.Time) (bool, error) {
	r.mu.Lock()
	r.contains++
	r.mu.Unlock()
	return true, nil
}

func (r *countingCustomListRepo) ContainsCalls() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.contains
}

type countingTenantDataReader struct {
	mu         sync.Mutex
	queries    int
	aggregates int
	aggregate  any
	err        error
	delay      time.Duration
	records    []ports.TenantRecord
}

func (r *countingTenantDataReader) GetRecord(ctx context.Context, tenantID, objectType, objectID string) (ports.TenantRecord, error) {
	return ports.TenantRecord{}, nil
}

func (r *countingTenantDataReader) ListRecords(ctx context.Context, tenantID, objectType string, limit int) ([]ports.TenantRecord, error) {
	return r.records, nil
}

func (r *countingTenantDataReader) QueryRecords(ctx context.Context, tenantID, objectType, fieldName, value string, limit int) ([]ports.TenantRecord, error) {
	r.mu.Lock()
	r.queries++
	r.mu.Unlock()
	return r.records, nil
}

func (r *countingTenantDataReader) AggregateRecords(ctx context.Context, tenantID string, query ports.AggregateQuery) (any, error) {
	r.mu.Lock()
	r.aggregates++
	r.mu.Unlock()
	if r.delay > 0 {
		time.Sleep(r.delay)
	}
	if r.err != nil {
		return nil, r.err
	}
	return r.aggregate, nil
}

func (r *countingTenantDataReader) QueryCalls() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.queries
}

func (r *countingTenantDataReader) AggregateCalls() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.aggregates
}

func TestEvaluationCacheReusesCustomListContains(t *testing.T) {
	t.Parallel()

	repo := &countingCustomListRepo{}
	node := domainast.Node{
		Function: "in_custom_list",
		NamedChildren: map[string]domainast.Node{
			"list":  {Constant: "blocked_emails"},
			"value": {Constant: "user@example.com"},
		},
	}
	runtime := Runtime{
		TenantID:       "tenant-1",
		ObjectID:       "txn-1",
		ObjectType:     "transactions",
		Fields:         map[string]any{},
		Now:            time.Unix(100, 0),
		CustomListRepo: repo,
		EvalCache:      NewEvaluationCache(),
	}

	for i := 0; i < 5; i++ {
		value, err := EvaluateNode(context.Background(), node, runtime)
		if err != nil {
			t.Fatalf("EvaluateNode() error = %v", err)
		}
		if value != true {
			t.Fatalf("EvaluateNode() = %#v, want true", value)
		}
	}
	if got := repo.ContainsCalls(); got != 1 {
		t.Fatalf("Contains calls = %d, want 1", got)
	}
}

func TestEvaluationCacheReusesRelatedFieldTraversal(t *testing.T) {
	t.Parallel()

	reader := &countingTenantDataReader{
		records: []ports.TenantRecord{{
			ObjectID:   "acct-1",
			ObjectType: "accounts",
			Fields:     map[string]any{"account_status": "active"},
		}},
	}
	node := domainast.Node{
		Function: "related_field",
		NamedChildren: map[string]domainast.Node{
			"path":  {Constant: "account"},
			"field": {Constant: "account_status"},
		},
	}
	runtime := Runtime{
		TenantID:         "tenant-1",
		ObjectID:         "txn-1",
		ObjectType:       "transactions",
		Fields:           map[string]any{"account_id": "acct-1"},
		Now:              time.Unix(100, 0),
		TenantDataReader: reader,
		Model: &ports.TenantModel{Tables: map[string]ports.TenantModelTable{
			"transactions": {
				Name: "transactions",
				LinksToSingle: map[string]ports.TenantModelLink{
					"account": {
						ParentTableName: "accounts",
						ParentFieldName: "object_id",
						ChildFieldName:  "account_id",
					},
				},
			},
			"accounts": {
				Name: "accounts",
				Fields: map[string]ports.TenantModelField{
					"account_status": {Name: "account_status", Type: "string"},
				},
			},
		}},
		EvalCache:        NewEvaluationCache(),
		RelatedPathCache: NewRelatedPathCache(),
	}

	for i := 0; i < 5; i++ {
		value, err := EvaluateNode(context.Background(), node, runtime)
		if err != nil {
			t.Fatalf("EvaluateNode() error = %v", err)
		}
		if value != "active" {
			t.Fatalf("EvaluateNode() = %#v, want active", value)
		}
	}
	if got := reader.QueryCalls(); got != 1 {
		t.Fatalf("QueryRecords calls = %d, want 1", got)
	}
}

func TestRelatedPathCacheReusesTraversalAcrossDistinctNodes(t *testing.T) {
	t.Parallel()

	reader := &countingTenantDataReader{
		records: []ports.TenantRecord{{
			ObjectID:   "acct-1",
			ObjectType: "accounts",
			Fields: map[string]any{
				"account_status": "active",
				"country":        "GH",
			},
		}},
	}
	statusNode := domainast.Node{
		Function: "related_field",
		NamedChildren: map[string]domainast.Node{
			"path":  {Constant: "account"},
			"field": {Constant: "account_status"},
		},
	}
	countryNode := domainast.Node{
		Function: "related_field",
		NamedChildren: map[string]domainast.Node{
			"path":  {Constant: "account"},
			"field": {Constant: "country"},
		},
	}
	runtime := Runtime{
		TenantID:         "tenant-1",
		ObjectID:         "txn-1",
		ObjectType:       "transactions",
		Fields:           map[string]any{"account_id": "acct-1"},
		Now:              time.Unix(100, 0),
		TenantDataReader: reader,
		Model: &ports.TenantModel{Tables: map[string]ports.TenantModelTable{
			"transactions": {
				Name: "transactions",
				LinksToSingle: map[string]ports.TenantModelLink{
					"account": {
						ParentTableName: "accounts",
						ParentFieldName: "object_id",
						ChildFieldName:  "account_id",
					},
				},
			},
			"accounts": {
				Name: "accounts",
				Fields: map[string]ports.TenantModelField{
					"account_status": {Name: "account_status", Type: "string"},
					"country":        {Name: "country", Type: "string"},
				},
			},
		}},
		EvalCache:        NewEvaluationCache(),
		RelatedPathCache: NewRelatedPathCache(),
	}

	statusValue, err := EvaluateNode(context.Background(), statusNode, runtime)
	if err != nil {
		t.Fatalf("status EvaluateNode() error = %v", err)
	}
	if statusValue != "active" {
		t.Fatalf("status EvaluateNode() = %#v, want active", statusValue)
	}

	countryValue, err := EvaluateNode(context.Background(), countryNode, runtime)
	if err != nil {
		t.Fatalf("country EvaluateNode() error = %v", err)
	}
	if countryValue != "GH" {
		t.Fatalf("country EvaluateNode() = %#v, want GH", countryValue)
	}

	if got := reader.QueryCalls(); got != 1 {
		t.Fatalf("QueryRecords calls = %d, want 1", got)
	}
}

func TestEvaluationCacheSingleflightsConcurrentAggregate(t *testing.T) {
	t.Parallel()

	reader := &countingTenantDataReader{aggregate: int64(7), delay: 25 * time.Millisecond}
	node := domainast.Node{
		Function: "Aggregator",
		NamedChildren: map[string]domainast.Node{
			"tableName":  {Constant: "transactions"},
			"fieldName":  {Constant: "object_id"},
			"aggregator": {Constant: "COUNT"},
		},
	}
	runtime := Runtime{
		TenantID:         "tenant-1",
		ObjectID:         "txn-1",
		ObjectType:       "transactions",
		Fields:           map[string]any{},
		Now:              time.Unix(100, 0),
		TenantDataReader: reader,
		EvalCache:        NewEvaluationCache(),
	}

	var wg sync.WaitGroup
	errs := make(chan error, 10)
	for i := 0; i < 10; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			value, err := EvaluateNode(context.Background(), node, runtime)
			if err != nil {
				errs <- err
				return
			}
			if value != int64(7) {
				errs <- fmt.Errorf("EvaluateNode() = %#v, want 7", value)
			}
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}
	if got := reader.AggregateCalls(); got != 1 {
		t.Fatalf("AggregateRecords calls = %d, want 1", got)
	}
}

func TestEvaluationCacheDoesNotCacheErrors(t *testing.T) {
	t.Parallel()

	reader := &countingTenantDataReader{err: fmt.Errorf("boom")}
	node := domainast.Node{
		Function: "Aggregator",
		NamedChildren: map[string]domainast.Node{
			"tableName":  {Constant: "transactions"},
			"fieldName":  {Constant: "object_id"},
			"aggregator": {Constant: "COUNT"},
		},
	}
	runtime := Runtime{
		TenantID:              "tenant-1",
		ObjectID:              "txn-1",
		ObjectType:            "transactions",
		Fields:                map[string]any{},
		Now:                   time.Unix(100, 0),
		TenantDataReader:      reader,
		AggregatePushdownMode: AggregatePushdownModeStrict,
		EvalCache:             NewEvaluationCache(),
	}

	for i := 0; i < 2; i++ {
		if _, err := EvaluateNode(context.Background(), node, runtime); err == nil {
			t.Fatal("EvaluateNode() error = nil, want error")
		}
	}
	if got := reader.AggregateCalls(); got != 2 {
		t.Fatalf("AggregateRecords calls = %d, want 2", got)
	}
}

func TestAggregateResultCacheReusesSemanticallyEquivalentQueries(t *testing.T) {
	t.Parallel()

	reader := &countingTenantDataReader{aggregate: int64(7)}
	orEqualsNode := domainast.Node{
		Function: "Aggregator",
		NamedChildren: map[string]domainast.Node{
			"tableName":  {Constant: "transactions"},
			"fieldName":  {Constant: "object_id"},
			"aggregator": {Constant: "COUNT"},
			"filters": {
				Function: "or",
				Children: []domainast.Node{
					{
						Function: "Filter",
						NamedChildren: map[string]domainast.Node{
							"tableName": {Constant: "transactions"},
							"fieldName": {Constant: "status"},
							"operator":  {Constant: "="},
							"value":     {Constant: "review"},
						},
					},
					{
						Function: "Filter",
						NamedChildren: map[string]domainast.Node{
							"tableName": {Constant: "transactions"},
							"fieldName": {Constant: "status"},
							"operator":  {Constant: "="},
							"value":     {Constant: "decline"},
						},
					},
				},
			},
		},
	}
	explicitInNode := domainast.Node{
		Function: "Aggregator",
		NamedChildren: map[string]domainast.Node{
			"tableName":  {Constant: "transactions"},
			"fieldName":  {Constant: "object_id"},
			"aggregator": {Constant: "count"},
			"filters": {
				Function: "Filter",
				NamedChildren: map[string]domainast.Node{
					"tableName": {Constant: "transactions"},
					"fieldName": {Constant: "status"},
					"operator":  {Constant: "isInList"},
					"value":     {Constant: []any{"review", "decline"}},
				},
			},
		},
	}
	runtime := Runtime{
		TenantID:              "tenant-1",
		ObjectID:              "txn-1",
		ObjectType:            "transactions",
		Fields:                map[string]any{},
		Now:                   time.Unix(100, 0),
		TenantDataReader:      reader,
		AggregatePushdownMode: AggregatePushdownModeStrict,
		EvalCache:             NewEvaluationCache(),
		AggregateResultCache:  NewAggregateResultCache(),
	}

	value, err := EvaluateNode(context.Background(), orEqualsNode, runtime)
	if err != nil {
		t.Fatalf("EvaluateNode(orEqualsNode) error = %v", err)
	}
	if value != int64(7) {
		t.Fatalf("EvaluateNode(orEqualsNode) = %#v, want 7", value)
	}

	value, err = EvaluateNode(context.Background(), explicitInNode, runtime)
	if err != nil {
		t.Fatalf("EvaluateNode(explicitInNode) error = %v", err)
	}
	if value != int64(7) {
		t.Fatalf("EvaluateNode(explicitInNode) = %#v, want 7", value)
	}

	if got := reader.AggregateCalls(); got != 1 {
		t.Fatalf("AggregateRecords calls = %d, want 1", got)
	}
}

func TestAggregateMetricsCacheHitDoesNotCountAsRemoteCall(t *testing.T) {
	before := AggregatePushdownMetricsSnapshot()
	reader := &countingTenantDataReader{aggregate: int64(7)}
	const ruleName = "Cache Hit Rule Unique"
	orEqualsNode := domainast.Node{
		Function: "Aggregator",
		NamedChildren: map[string]domainast.Node{
			"tableName":  {Constant: "transactions"},
			"fieldName":  {Constant: "object_id"},
			"aggregator": {Constant: "COUNT"},
			"filters": {
				Function: "or",
				Children: []domainast.Node{
					{Function: "Filter", NamedChildren: map[string]domainast.Node{
						"tableName": {Constant: "transactions"},
						"fieldName": {Constant: "status"},
						"operator":  {Constant: "="},
						"value":     {Constant: "review"},
					}},
					{Function: "Filter", NamedChildren: map[string]domainast.Node{
						"tableName": {Constant: "transactions"},
						"fieldName": {Constant: "status"},
						"operator":  {Constant: "="},
						"value":     {Constant: "decline"},
					}},
				},
			},
		},
	}
	explicitInNode := domainast.Node{
		Function: "Aggregator",
		NamedChildren: map[string]domainast.Node{
			"tableName":  {Constant: "transactions"},
			"fieldName":  {Constant: "object_id"},
			"aggregator": {Constant: "count"},
			"filters": {Function: "Filter", NamedChildren: map[string]domainast.Node{
				"tableName": {Constant: "transactions"},
				"fieldName": {Constant: "status"},
				"operator":  {Constant: "isInList"},
				"value":     {Constant: []any{"review", "decline"}},
			}},
		},
	}
	cache := NewAggregateResultCache()
	runtime := Runtime{
		TenantID:              "tenant-1",
		ObjectID:              "txn-1",
		ObjectType:            "transactions",
		Fields:                map[string]any{},
		Now:                   time.Unix(100, 0),
		TenantDataReader:      reader,
		AggregatePushdownMode: AggregatePushdownModeStrict,
		EvalCache:             NewEvaluationCache(),
		AggregateResultCache:  cache,
	}

	if _, err := EvaluateNode(WithRuleName(context.Background(), ruleName), orEqualsNode, runtime); err != nil {
		t.Fatalf("EvaluateNode(orEqualsNode) error = %v", err)
	}
	if _, err := EvaluateNode(WithRuleName(context.Background(), ruleName), explicitInNode, runtime); err != nil {
		t.Fatalf("EvaluateNode(explicitInNode) error = %v", err)
	}

	after := AggregatePushdownMetricsSnapshot()
	if got := reader.AggregateCalls(); got != 1 {
		t.Fatalf("AggregateRecords calls = %d, want 1", got)
	}
	if got := after.CacheHitCount - before.CacheHitCount; got < 1 {
		t.Fatalf("cache hit delta = %d, want at least 1", got)
	}
	ruleMetrics := after.TopRules[ruleName]
	if ruleMetrics.DemandCount < before.TopRules[ruleName].DemandCount+2 {
		t.Fatalf("rule demand count = %d, want increment by 2", ruleMetrics.DemandCount)
	}
	if ruleMetrics.RemoteCallCount < before.TopRules[ruleName].RemoteCallCount+1 {
		t.Fatalf("rule remote call count = %d, want increment by 1", ruleMetrics.RemoteCallCount)
	}
	if ruleMetrics.CacheHitCount < before.TopRules[ruleName].CacheHitCount+1 {
		t.Fatalf("rule cache hit count = %d, want increment by 1", ruleMetrics.CacheHitCount)
	}
	if ruleMetrics.SharedInflightCount != before.TopRules[ruleName].SharedInflightCount {
		t.Fatalf("rule shared inflight count = %d, want unchanged", ruleMetrics.SharedInflightCount)
	}
}

func TestAggregateMetricsSharedInflightDoesNotCountAsSecondRemoteCall(t *testing.T) {
	before := AggregatePushdownMetricsSnapshot()
	reader := &countingTenantDataReader{aggregate: int64(7), delay: 25 * time.Millisecond}
	const ruleName = "Shared Rule Unique"
	node := domainast.Node{
		Function: "Aggregator",
		NamedChildren: map[string]domainast.Node{
			"tableName":  {Constant: "transactions"},
			"fieldName":  {Constant: "object_id"},
			"aggregator": {Constant: "COUNT"},
		},
	}
	cache := NewAggregateResultCache()

	var wg sync.WaitGroup
	errs := make(chan error, 2)
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			runtime := Runtime{
				TenantID:              "tenant-1",
				ObjectID:              fmt.Sprintf("txn-%d", i),
				ObjectType:            "transactions",
				Fields:                map[string]any{},
				Now:                   time.Unix(100, 0),
				TenantDataReader:      reader,
				AggregatePushdownMode: AggregatePushdownModeStrict,
				EvalCache:             NewEvaluationCache(),
				AggregateResultCache:  cache,
			}
			_, err := EvaluateNode(WithRuleName(context.Background(), ruleName), node, runtime)
			errs <- err
		}(i)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatalf("EvaluateNode() error = %v", err)
		}
	}

	after := AggregatePushdownMetricsSnapshot()
	if got := reader.AggregateCalls(); got != 1 {
		t.Fatalf("AggregateRecords calls = %d, want 1", got)
	}
	if got := after.SharedInflightCount - before.SharedInflightCount; got < 1 {
		t.Fatalf("shared inflight delta = %d, want at least 1", got)
	}
	ruleMetrics := after.TopRules[ruleName]
	if ruleMetrics.DemandCount < before.TopRules[ruleName].DemandCount+2 {
		t.Fatalf("rule demand count = %d, want increment by 2", ruleMetrics.DemandCount)
	}
	if ruleMetrics.SharedInflightCount < before.TopRules[ruleName].SharedInflightCount+1 {
		t.Fatalf("rule shared inflight count = %d, want increment by 1", ruleMetrics.SharedInflightCount)
	}
	if ruleMetrics.RemoteCallCount < before.TopRules[ruleName].RemoteCallCount+1 {
		t.Fatalf("rule remote call count = %d, want increment by 1", ruleMetrics.RemoteCallCount)
	}
	if ruleMetrics.CacheHitCount != before.TopRules[ruleName].CacheHitCount {
		t.Fatalf("rule cache hit count = %d, want unchanged", ruleMetrics.CacheHitCount)
	}
}

func (*countingCustomListRepo) ScreeningIgnoreWords(context.Context, string, string) ([]string, error) {
	return nil, nil
}
