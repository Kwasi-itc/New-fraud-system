package ast_eval

import (
	"context"
	"fmt"
	"net/netip"
	"strings"
	"sync"
	"time"

	"github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/ports"
	"golang.org/x/sync/singleflight"
)

type Runtime struct {
	TenantID                    string
	ObjectID                    string
	ObjectType                  string
	Fields                      map[string]any
	Now                         time.Time
	Model                       *ports.TenantModel
	TenantDataReader            ports.TenantDataReader
	CustomListRepo              ports.CustomListRepository
	RecordTagRepo               ports.RecordTagRepository
	RiskRepo                    ports.RiskSnapshotRepository
	IPFlagRepo                  ports.IPFlagRepository
	GeoIPLookup                 ports.GeoIPLookup
	NetworkOwnerLookup          ports.NetworkOwnerLookup
	RiskSignalRepo              ports.RiskSignalRepository
	ProfileReader               ports.ProfileReader
	SeenValueReader             ports.SeenValueReader
	DecisionRepo                ports.DecisionRepository
	AggregatePushdownMode       string
	AggregatePushdownAggregates []string
	AggregateRemoteConcurrency  int
	AggregateRemoteMaxWait      time.Duration
	EvaluationSemantics         string
	EvalCache                   *EvaluationCache
	AggregateResultCache        *AggregateResultCache
	RelatedPathCache            *RelatedPathCache
	GeoIPResultCache            *GeoIPResultCache
	NetworkOwnerResultCache     *NetworkOwnerResultCache
	RiskSignalCache             *RiskSignalCache
	StatisticsCache             *StatisticsCache
	// Anomaly resolves anomaly_score from the in-memory model registry and
	// the request's feature vectors. Nil answers null (registry_unavailable).
	Anomaly AnomalyScorer
	// TriggerIngestedAt is the ingestion time of the evaluated record version
	// when it is known (stored evaluation: the row's updated_at; a
	// record-ingested event: its ingested_at), microsecond precision. is_novel
	// prefers the record's seen-value marker (the time the record's current
	// pair was established) and uses this only as an upper bound for the
	// marker and as the fallback when the record has no matching marker.
	// Zero for inline payloads.
	TriggerIngestedAt time.Time
	// TriggerIngestedAtSource is TriggerIngestedAtSourceIngestionEvent or
	// TriggerIngestedAtSourceStoredRecord when TriggerIngestedAt is set.
	TriggerIngestedAtSource string
	// DecisionRequestedAt is when the decision was requested: the acceptance
	// time of an async execution, so retries of the job evaluate at the same
	// time. Zero means Now. is_novel anchors an inline payload whose pair the
	// stored record has not established (not ingested yet, or ingested with
	// another pair) at this time: every sighting already recorded is before
	// it.
	DecisionRequestedAt time.Time
}

const (
	AggregatePushdownModeEnabled  = "enabled"
	AggregatePushdownModeDisabled = "disabled"
	AggregatePushdownModeStrict   = "strict"
)

func (r Runtime) aggregatePushdownMode() string {
	switch r.AggregatePushdownMode {
	case AggregatePushdownModeDisabled:
		return AggregatePushdownModeDisabled
	case AggregatePushdownModeStrict:
		return AggregatePushdownModeStrict
	default:
		return AggregatePushdownModeEnabled
	}
}

func (r Runtime) aggregatePushdownEnabled() bool {
	return r.aggregatePushdownMode() != AggregatePushdownModeDisabled
}

func (r Runtime) aggregatePushdownStrict() bool {
	return r.aggregatePushdownMode() == AggregatePushdownModeStrict
}

// SemanticsV3 is the evaluation semantics in which null is a value: a
// comparison, membership, string predicate or arithmetic operator with a null
// operand yields null, and/or/not follow Kleene three-valued logic, and a rule
// whose formula is null is skipped. It includes the v2 cost-ordered
// evaluation of and/or. See README "Rule evaluation semantics".
const SemanticsV3 = "v3"

func (r Runtime) semantics() string {
	return strings.ToLower(strings.TrimSpace(r.EvaluationSemantics))
}

// isV2Semantics reports whether and/or evaluate children in cost-tier order
// with Kleene short-circuiting (v2 and later).
func (r Runtime) isV2Semantics() bool {
	switch r.semantics() {
	case SemanticsV2, SemanticsV3:
		return true
	default:
		return false
	}
}

// nullPropagating reports whether null is a value that propagates through
// operators (v3) instead of comparisons answering false and other operators
// raising NullOperandError (v1, v2).
func (r Runtime) nullPropagating() bool {
	return r.semantics() == SemanticsV3
}

func (r Runtime) aggregatePushdownSupportsAggregate(name string) bool {
	if len(r.AggregatePushdownAggregates) == 0 {
		return true
	}
	canonical := strings.ToLower(strings.TrimSpace(name))
	for _, item := range r.AggregatePushdownAggregates {
		if strings.ToLower(strings.TrimSpace(item)) == canonical {
			return true
		}
	}
	return false
}

type ScoreComputationResult struct {
	Triggered bool `json:"triggered"`
	Modifier  int  `json:"modifier"`
	Floor     int  `json:"floor"`

	Branch   *int `json:"branch,omitempty"`
	Fallback bool `json:"fallback"`
	Default  bool `json:"default"`
}

type RelatedPathCache struct {
	mu      sync.Mutex
	entries map[string]relatedPathCacheEntry
}

type relatedPathCacheEntry struct {
	fields     map[string]any
	objectType string
	found      bool
}

func NewRelatedPathCache() *RelatedPathCache {
	return &RelatedPathCache{entries: map[string]relatedPathCacheEntry{}}
}

func (c *RelatedPathCache) Get(key string) (map[string]any, string, bool, bool) {
	if c == nil {
		return nil, "", false, false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	entry, ok := c.entries[key]
	if !ok {
		return nil, "", false, false
	}
	return cloneFieldMap(entry.fields), entry.objectType, entry.found, true
}

func (c *RelatedPathCache) Set(key string, fields map[string]any, objectType string, found bool) {
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.entries[key] = relatedPathCacheEntry{
		fields:     cloneFieldMap(fields),
		objectType: objectType,
		found:      found,
	}
}

func cloneFieldMap(input map[string]any) map[string]any {
	if input == nil {
		return nil
	}
	out := make(map[string]any, len(input))
	for key, value := range input {
		out[key] = value
	}
	return out
}

// GeoIPResultCache is scoped to one decision evaluation. It prevents repeated
// IPCountry/IPRegion accessors (including concurrent rule evaluations) from
// decoding the same MMDB record more than once.
type GeoIPResultCache struct {
	cache keyedResultCache[ports.GeoIPLocation]
}

func NewGeoIPResultCache() *GeoIPResultCache {
	return &GeoIPResultCache{cache: newKeyedResultCache[ports.GeoIPLocation]()}
}

func (c *GeoIPResultCache) Lookup(ctx context.Context, lookup ports.GeoIPLookup, address netip.Addr) (ports.GeoIPLocation, bool, error) {
	if lookup == nil {
		return ports.GeoIPLocation{}, false, fmt.Errorf("geoip lookup is not configured")
	}
	load := func() (ports.GeoIPLocation, bool, error) { return lookup.Lookup(ctx, address) }
	if c == nil {
		return load()
	}
	return c.cache.get(address.Unmap().String(), load)
}

// NetworkOwnerResultCache is scoped to one decision evaluation, like
// GeoIPResultCache, for IPASN/IPASOrg.
type NetworkOwnerResultCache struct {
	cache keyedResultCache[ports.NetworkOwner]
}

func NewNetworkOwnerResultCache() *NetworkOwnerResultCache {
	return &NetworkOwnerResultCache{cache: newKeyedResultCache[ports.NetworkOwner]()}
}

func (c *NetworkOwnerResultCache) Lookup(ctx context.Context, lookup ports.NetworkOwnerLookup, address netip.Addr) (ports.NetworkOwner, bool, error) {
	if lookup == nil {
		return ports.NetworkOwner{}, false, fmt.Errorf("network owner (ASN) lookup is not configured")
	}
	load := func() (ports.NetworkOwner, bool, error) { return lookup.LookupNetworkOwner(ctx, address) }
	if c == nil {
		return load()
	}
	return c.cache.get(address.Unmap().String(), load)
}

// keyedResultCache memoizes one successful load per key and collapses
// concurrent loads of the same key. Errors are not cached.
type keyedResultCache[T any] struct {
	mu      sync.RWMutex
	entries map[string]keyedResult[T]
	group   singleflight.Group
}

type keyedResult[T any] struct {
	value T
	found bool
}

func newKeyedResultCache[T any]() keyedResultCache[T] {
	return keyedResultCache[T]{entries: map[string]keyedResult[T]{}}
}

func (c *keyedResultCache[T]) get(key string, load func() (T, bool, error)) (T, bool, error) {
	c.mu.RLock()
	entry, ok := c.entries[key]
	c.mu.RUnlock()
	if ok {
		return entry.value, entry.found, nil
	}
	value, err, _ := c.group.Do(key, func() (any, error) {
		c.mu.RLock()
		cached, exists := c.entries[key]
		c.mu.RUnlock()
		if exists {
			return cached, nil
		}
		loadedValue, found, err := load()
		if err != nil {
			return nil, err
		}
		loaded := keyedResult[T]{value: loadedValue, found: found}
		c.mu.Lock()
		c.entries[key] = loaded
		c.mu.Unlock()
		return loaded, nil
	})
	if err != nil {
		var zero T
		return zero, false, err
	}
	loaded := value.(keyedResult[T])
	return loaded.value, loaded.found, nil
}

type contextKey string

const ruleNameContextKey contextKey = "rule_name"

func WithRuleName(ctx context.Context, ruleName string) context.Context {
	if ctx == nil || strings.TrimSpace(ruleName) == "" {
		return ctx
	}
	return context.WithValue(ctx, ruleNameContextKey, ruleName)
}

func RuleNameFromContext(ctx context.Context) string {
	if ctx == nil {
		return ""
	}
	value, _ := ctx.Value(ruleNameContextKey).(string)
	return strings.TrimSpace(value)
}
