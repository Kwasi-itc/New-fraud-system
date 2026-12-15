package ast_eval

import (
	"context"
	"encoding/json"
	"errors"
	"net/netip"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	domainast "github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/domain/ast"
	"github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/domain/platform"
	"github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/ports"
)

type riskSignalRepoStub struct {
	mu            sync.Mutex
	calls         int
	presenceCalls int
	lastKey       string
	lastAt        time.Time
	summary       platform.RiskSignalSummary
	err           error
}

func (s *riskSignalRepoStub) CreateMany(context.Context, []platform.RiskSignal) (int, error) {
	return 0, errors.New("not used")
}

func (s *riskSignalRepoStub) ActiveSummary(_ context.Context, tenantID, subjectType, subjectValue string, asOf time.Time) (platform.RiskSignalSummary, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.calls++
	s.lastKey = tenantID + "|" + subjectType + "|" + subjectValue
	s.lastAt = asOf
	return s.summary, s.err
}

func riskNode(function string, value domainast.Node, signal string) domainast.Node {
	named := map[string]domainast.Node{
		"subject_type": {Constant: "ip"},
		"value":        value,
	}
	if signal != "" {
		named["signal"] = domainast.Node{Constant: signal}
	}
	return domainast.Node{Function: function, NamedChildren: named}
}

func payloadNode(field string) domainast.Node {
	return domainast.Node{Function: "Payload", Children: []domainast.Node{{Constant: field}}}
}

func riskTestModel() ports.TenantModel {
	return ports.TenantModel{Tables: map[string]ports.TenantModelTable{"transactions": {
		Name: "transactions",
		Fields: map[string]ports.TenantModelField{
			"ip_address": {Name: "ip_address", Type: "ip_address"},
			"api_key":    {Name: "api_key", Type: "string"},
			"amount":     {Name: "amount", Type: "float"},
			"user_agent": {Name: "user_agent", Type: "string"},
		},
	}}}
}

func (s *riskSignalRepoStub) HasActiveSignal(_ context.Context, tenantID, subjectType, subjectValue, signal string, asOf time.Time) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.presenceCalls++
	s.lastKey = tenantID + "|" + subjectType + "|" + subjectValue + "|" + signal
	s.lastAt = asOf
	return s.summary.Has(signal), s.err
}

func TestHasRiskSignalEvidenceUsesOnlyCachedPresence(t *testing.T) {
	t.Parallel()
	repo := &riskSignalRepoStub{summary: platform.RiskSignalSummary{Signals: []platform.RiskSignalAggregate{
		{Name: "declined", TotalWeight: 0, Count: 2}, // opposite weights can cancel without removing presence
		{Name: "unrelated", TotalWeight: 3, Count: 1},
	}}}
	now := time.Date(2026, 12, 3, 10, 0, 0, 0, time.UTC)
	runtime := Runtime{TenantID: "tenant-1", Now: now, RiskSignalRepo: repo, RiskSignalCache: NewRiskSignalCache(),
		Fields: map[string]any{"ip_address": "::ffff:203.0.113.7", "alternate_ip": "203.0.113.7"}}
	for _, tc := range []struct {
		field, signal string
		want          bool
	}{
		{"ip_address", "declined", true},
		{"alternate_ip", "declined", true},
		{"ip_address", "missing", false},
		{"alternate_ip", "missing", false},
	} {
		raw, err := json.Marshal(riskNode("has_risk_signal", payloadNode(tc.field), tc.signal))
		if err != nil {
			t.Fatal(err)
		}
		matched, evidence, err := EvaluateFormulaWithEvidence(context.Background(), raw, runtime)
		if err != nil || matched != tc.want || evidence.ReturnValue != tc.want {
			t.Fatalf("has_risk_signal(%s): matched=%v evidence=%#v err=%v", tc.signal, matched, evidence, err)
		}
		want := map[string]any{"subject_type": "ip", "subject_value": "203.0.113.7", "evaluated_at": now.Format(time.RFC3339Nano), "signal_name": tc.signal, "found": tc.want}
		if !reflect.DeepEqual(evidence.Details, want) {
			t.Fatalf("details = %#v; want precise presence evidence %#v", evidence.Details, want)
		}
	}
	if repo.calls != 0 || repo.presenceCalls != 2 || repo.lastKey != "tenant-1|ip|203.0.113.7|missing" || !repo.lastAt.Equal(now) {
		t.Fatalf("summary calls=%d presence calls=%d last lookup=%q at %s", repo.calls, repo.presenceCalls, repo.lastKey, repo.lastAt)
	}
}

func TestRiskSignalPresenceDoesNotReplaceExactScoreSummary(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 12, 3, 10, 0, 0, 0, time.UTC)
	repo := &riskSignalRepoStub{summary: platform.RiskSignalSummary{Signals: []platform.RiskSignalAggregate{
		{Name: "declined", TotalWeight: 20, Count: 2},
		{Name: "reconnaissance", TotalWeight: 15, Count: 1},
	}}}
	runtime := Runtime{
		TenantID:        "tenant-1",
		Now:             now,
		Fields:          map[string]any{"ip_address": "::ffff:203.0.113.7"},
		RiskSignalRepo:  repo,
		RiskSignalCache: NewRiskSignalCache(),
	}
	has, err := EvaluateNode(context.Background(), riskNode("has_risk_signal", payloadNode("ip_address"), "reconnaissance"), runtime)
	if err != nil || has != true {
		t.Fatalf("has_risk_signal(reconnaissance) = %v, %v", has, err)
	}
	missing, err := EvaluateNode(context.Background(), riskNode("has_risk_signal", payloadNode("ip_address"), "chargeback"), runtime)
	if err != nil || missing != false {
		t.Fatalf("has_risk_signal(chargeback) = %v, %v", missing, err)
	}
	for range 2 {
		score, err := EvaluateNode(context.Background(), riskNode("risk_signal_score", payloadNode("ip_address"), ""), runtime)
		if err != nil || score != 35.0 {
			t.Fatalf("risk_signal_score = %v, %v; want 35", score, err)
		}
	}
	if repo.calls != 1 || repo.presenceCalls != 2 {
		t.Fatalf("summary calls=%d, presence calls=%d; want 1 summary and 2 named probes", repo.calls, repo.presenceCalls)
	}
	if repo.lastKey != "tenant-1|ip|203.0.113.7" || !repo.lastAt.Equal(now) {
		t.Fatalf("read key %q at %s; want tenant-qualified canonical IP at evaluation time", repo.lastKey, repo.lastAt)
	}
}

func TestHasRiskSignalLookupErrorIsNotCachedAsAbsence(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	dbErr := errors.New("db down")
	repo := &riskSignalRepoStub{err: dbErr, summary: platform.RiskSignalSummary{Signals: []platform.RiskSignalAggregate{{Name: "declined", Count: 1}}}}
	runtime := Runtime{TenantID: "t", Now: time.Now(), Fields: map[string]any{"ip_address": "203.0.113.7"}, RiskSignalRepo: repo, RiskSignalCache: NewRiskSignalCache()}
	node := riskNode("has_risk_signal", payloadNode("ip_address"), "declined")
	if got, err := EvaluateNode(ctx, node, runtime); !errors.Is(err, dbErr) || got != nil {
		t.Fatalf("database failure was not propagated: value=%v err=%v", got, err)
	}
	repo.err = nil
	if got, err := EvaluateNode(ctx, node, runtime); err != nil || got != true || repo.presenceCalls != 2 || repo.calls != 0 {
		t.Fatalf("retry: value=%v err=%v summary calls=%d presence calls=%d", got, err, repo.calls, repo.presenceCalls)
	}
}

func TestRiskSignalFunctionsNullAndUnconfigured(t *testing.T) {
	t.Parallel()
	runtime := Runtime{TenantID: "t", Now: time.Now(), Fields: map[string]any{}, RiskSignalRepo: &riskSignalRepoStub{}}
	_, err := EvaluateNode(context.Background(), riskNode("risk_signal_score", payloadNode("ip_address"), ""), runtime)
	var nullErr *NullOperandError
	if !errors.As(err, &nullErr) {
		t.Fatalf("null subject error = %v, want NullOperandError (rule skipped)", err)
	}
	runtime.Fields = map[string]any{"ip_address": "203.0.113.7"}
	runtime.RiskSignalRepo = nil
	if _, err := EvaluateNode(context.Background(), riskNode("risk_signal_score", payloadNode("ip_address"), ""), runtime); err == nil || !strings.Contains(err.Error(), "not configured") {
		t.Fatalf("unconfigured repository error = %v", err)
	}
	runtime.RiskSignalRepo = &riskSignalRepoStub{err: errors.New("db down")}
	if _, err := EvaluateNode(context.Background(), riskNode("risk_signal_score", payloadNode("ip_address"), ""), runtime); err == nil {
		t.Fatal("repository failure must fail the evaluation, not score zero")
	}
	runtime.RiskSignalRepo = &riskSignalRepoStub{}
	runtime.Now = time.Time{}
	if _, err := EvaluateNode(context.Background(), riskNode("risk_signal_score", payloadNode("ip_address"), ""), runtime); err == nil {
		t.Fatal("missing evaluation time must fail")
	}
}

func TestRiskSignalOversizedSubjectHasNoSignalsWithoutQuery(t *testing.T) {
	t.Parallel()
	repo := &riskSignalRepoStub{}
	runtime := Runtime{TenantID: "t", Now: time.Now(), Fields: map[string]any{"api_key": strings.Repeat("k", platform.MaxRiskSubjectValueBytes+1)}, RiskSignalRepo: repo}
	node := riskNode("risk_signal_score", payloadNode("api_key"), "")
	node.NamedChildren["subject_type"] = domainast.Node{Constant: "api_key"}
	score, err := EvaluateNode(context.Background(), node, runtime)
	if err != nil || score != 0.0 || repo.calls != 0 {
		t.Fatalf("score=%v err=%v calls=%d", score, err, repo.calls)
	}
	node.Function = "has_risk_signal"
	node.NamedChildren["signal"] = domainast.Node{Constant: "declined"}
	has, err := EvaluateNode(context.Background(), node, runtime)
	if err != nil || has != false || repo.presenceCalls != 0 {
		t.Fatalf("has=%v err=%v calls=%d", has, err, repo.presenceCalls)
	}
}

func TestRiskSignalEvidenceDetails(t *testing.T) {
	t.Parallel()
	repo := &riskSignalRepoStub{summary: platform.RiskSignalSummary{Signals: []platform.RiskSignalAggregate{{Name: "declined", TotalWeight: 10, Count: 1}}}}
	runtime := Runtime{TenantID: "t", Now: time.Date(2026, 12, 3, 0, 0, 0, 0, time.UTC), Fields: map[string]any{"ip_address": "203.0.113.7"}, RiskSignalRepo: repo, RiskSignalCache: NewRiskSignalCache(), EvalCache: NewEvaluationCache()}
	formula := domainast.Node{Function: "gt", Children: []domainast.Node{riskNode("risk_signal_score", payloadNode("ip_address"), ""), {Constant: 5.0}}}
	raw, _ := json.Marshal(formula)
	matched, evidence, err := EvaluateFormulaWithEvidence(context.Background(), raw, runtime)
	if err != nil || !matched {
		t.Fatalf("matched=%v err=%v", matched, err)
	}
	details := evidence.Children[0].Details
	if details["subject_type"] != "ip" || details["subject_value"] != "203.0.113.7" || details["total_weight"] != int64(10) || details["active_signal_count"] != int64(1) {
		t.Fatalf("details = %#v", details)
	}
	if evidence.Details != nil || evidence.Children[1].Details != nil {
		t.Fatal("details must only be attached to functions that produce them")
	}
	if repo.calls != 1 {
		t.Fatalf("evidence details issued extra reads: %d", repo.calls)
	}
}

func TestRiskSignalValidation(t *testing.T) {
	t.Parallel()
	model := riskTestModel()
	valid := riskNode("has_risk_signal", payloadNode("ip_address"), "reconnaissance")
	if typ, errs := ValidateNode(valid, model, "transactions"); len(errs) != 0 || typ != domainast.ValueTypeBool {
		t.Fatalf("valid has_risk_signal: %v %v", typ, errs)
	}
	score := riskNode("risk_signal_score", payloadNode("ip_address"), "")
	if typ, errs := ValidateNode(score, model, "transactions"); len(errs) != 0 || typ != domainast.ValueTypeNumber {
		t.Fatalf("valid risk_signal_score: %v %v", typ, errs)
	}
	cases := map[string]domainast.Node{
		"non-constant subject type": func() domainast.Node {
			n := riskNode("risk_signal_score", payloadNode("ip_address"), "")
			n.NamedChildren["subject_type"] = payloadNode("api_key")
			return n
		}(),
		"invalid subject type": func() domainast.Node {
			n := riskNode("risk_signal_score", payloadNode("ip_address"), "")
			n.NamedChildren["subject_type"] = domainast.Node{Constant: "IP Address"}
			return n
		}(),
		"numeric value":        riskNode("risk_signal_score", payloadNode("amount"), ""),
		"missing signal":       riskNode("has_risk_signal", payloadNode("ip_address"), ""),
		"invalid signal":       riskNode("has_risk_signal", payloadNode("ip_address"), "Bad Signal"),
		"unexpected signal":    riskNode("risk_signal_score", payloadNode("ip_address"), "declined"),
		"positional arguments": {Function: "risk_signal_score", Children: []domainast.Node{{Constant: "ip"}}},
	}
	for name, node := range cases {
		if _, errs := ValidateNode(node, model, "transactions"); len(errs) == 0 {
			t.Errorf("%s: validation accepted %#v", name, node)
		}
	}
}

func TestNewFunctionsCostTiers(t *testing.T) {
	t.Parallel()
	for node, want := range map[string]int{
		"risk_signal_score": costTierLocalDB,
		"has_risk_signal":   costTierLocalDB,
		"IPASN":             costTierLocalDB,
		"IPASOrg":           costTierLocalDB,
		"matches_pattern":   costTierPure,
	} {
		if got := ClassifyNodeCostTier(domainast.Node{Function: node}); got != want {
			t.Errorf("%s tier = %d, want %d", node, got, want)
		}
	}
}

func TestMatchesPattern(t *testing.T) {
	t.Parallel()
	runtime := Runtime{Fields: map[string]any{"user_agent": "python-requests/2.31"}}
	node := func(pattern any) domainast.Node {
		return domainast.Node{Function: "matches_pattern", Children: []domainast.Node{payloadNode("user_agent"), {Constant: pattern}}}
	}
	if got, err := EvaluateNode(context.Background(), node(`^(curl|python-requests)/`), runtime); err != nil || got != true {
		t.Fatalf("match = %v, %v", got, err)
	}
	if got, err := EvaluateNode(context.Background(), node(`^curl/`), runtime); err != nil || got != false {
		t.Fatalf("non-match = %v, %v", got, err)
	}
	runtime.Fields = map[string]any{}
	_, err := EvaluateNode(context.Background(), node(`^curl/`), runtime)
	var nullErr *NullOperandError
	if !errors.As(err, &nullErr) {
		t.Fatalf("null operand error = %v, want NullOperandError", err)
	}
	// Linear-time matching: a pathological pattern for backtracking engines on
	// a 1 MiB input completes quickly with RE2.
	runtime.Fields = map[string]any{"user_agent": strings.Repeat("a", 1<<20) + "!"}
	started := time.Now()
	if got, err := EvaluateNode(context.Background(), node(`^(a+)+$`), runtime); err != nil || got != false {
		t.Fatalf("long input = %v, %v", got, err)
	}
	if elapsed := time.Since(started); elapsed > 5*time.Second {
		t.Fatalf("long input took %s", elapsed)
	}
	// A non-constant pattern is rejected at runtime as well as at validation.
	dynamic := domainast.Node{Function: "matches_pattern", Children: []domainast.Node{payloadNode("user_agent"), payloadNode("user_agent")}}
	if _, err := EvaluateNode(context.Background(), dynamic, runtime); err == nil {
		t.Fatal("dynamic pattern evaluated")
	}
}

func TestMatchesPatternValidation(t *testing.T) {
	t.Parallel()
	model := riskTestModel()
	valid := domainast.Node{Function: "matches_pattern", Children: []domainast.Node{payloadNode("user_agent"), {Constant: `(?i)^curl/`}}}
	if typ, errs := ValidateNode(valid, model, "transactions"); len(errs) != 0 || typ != domainast.ValueTypeBool {
		t.Fatalf("valid pattern: %v %v", typ, errs)
	}
	for name, pattern := range map[string]domainast.Node{
		"invalid syntax": {Constant: `([a-z`},
		"too long":       {Constant: strings.Repeat("a", MaxPatternLength+1)},
		"empty":          {Constant: ""},
		"not a constant": payloadNode("user_agent"),
		"not a string":   {Constant: 5.0},
		"backreference":  {Constant: `(a)\1`},
	} {
		node := domainast.Node{Function: "matches_pattern", Children: []domainast.Node{payloadNode("user_agent"), pattern}}
		if _, errs := ValidateNode(node, model, "transactions"); len(errs) == 0 {
			t.Errorf("%s: validation accepted pattern %#v", name, pattern)
		}
	}
	numeric := domainast.Node{Function: "matches_pattern", Children: []domainast.Node{payloadNode("amount"), {Constant: `^1`}}}
	if _, errs := ValidateNode(numeric, model, "transactions"); len(errs) == 0 {
		t.Error("numeric value accepted")
	}
}

type networkOwnerLookupStub struct {
	mu    sync.Mutex
	calls int
	owner ports.NetworkOwner
	found bool
}

func (s *networkOwnerLookupStub) LookupNetworkOwner(_ context.Context, address netip.Addr) (ports.NetworkOwner, bool, error) {
	s.mu.Lock()
	s.calls++
	s.mu.Unlock()
	owner := s.owner
	owner.Address = address.String()
	return owner, s.found, nil
}

func TestNetworkOwnerFunctions(t *testing.T) {
	t.Parallel()
	lookup := &networkOwnerLookupStub{found: true, owner: ports.NetworkOwner{ASN: 64500, Organization: "Example Hosting", Network: "203.0.113.0/24", DatabaseType: "Fixture-ASN"}}
	runtime := Runtime{Fields: map[string]any{"ip_address": "203.0.113.7"}, NetworkOwnerLookup: lookup, NetworkOwnerResultCache: NewNetworkOwnerResultCache()}
	asn, err := EvaluateNode(context.Background(), domainast.Node{Function: "IPASN", Children: []domainast.Node{payloadNode("ip_address")}}, runtime)
	if err != nil || asn != 64500.0 {
		t.Fatalf("IPASN = %v, %v", asn, err)
	}
	org, err := EvaluateNode(context.Background(), domainast.Node{Function: "IPASOrg", Children: []domainast.Node{payloadNode("ip_address")}}, runtime)
	if err != nil || org != "Example Hosting" {
		t.Fatalf("IPASOrg = %v, %v", org, err)
	}
	if lookup.calls != 1 {
		t.Fatalf("lookups = %d, want 1 per address per decision", lookup.calls)
	}
	raw, _ := json.Marshal(domainast.Node{Function: "eq", Children: []domainast.Node{{Function: "IPASN", Children: []domainast.Node{payloadNode("ip_address")}}, {Constant: 64500.0}}})
	_, evidence, err := EvaluateFormulaWithEvidence(context.Background(), raw, runtime)
	if err != nil || evidence.Children[0].Details["network"] != "203.0.113.0/24" || evidence.Children[0].Details["database_type"] != "Fixture-ASN" {
		t.Fatalf("evidence details = %#v, %v", evidence, err)
	}

	notFound := Runtime{Fields: map[string]any{"ip_address": "198.51.100.1"}, NetworkOwnerLookup: &networkOwnerLookupStub{}}
	if got, err := EvaluateNode(context.Background(), domainast.Node{Function: "IPASN", Children: []domainast.Node{payloadNode("ip_address")}}, notFound); err != nil || got != nil {
		t.Fatalf("not found = %v, %v; want nil", got, err)
	}
	unconfigured := Runtime{Fields: map[string]any{"ip_address": "198.51.100.1"}}
	if _, err := EvaluateNode(context.Background(), domainast.Node{Function: "IPASOrg", Children: []domainast.Node{payloadNode("ip_address")}}, unconfigured); err == nil {
		t.Fatal("unconfigured ASN lookup evaluated")
	}

	model := riskTestModel()
	if typ, errs := ValidateNode(domainast.Node{Function: "IPASN", Children: []domainast.Node{payloadNode("ip_address")}}, model, "transactions"); len(errs) != 0 || typ != domainast.ValueTypeNumber {
		t.Fatalf("IPASN validation: %v %v", typ, errs)
	}
	if _, errs := ValidateNode(domainast.Node{Function: "IPASOrg", Children: []domainast.Node{payloadNode("api_key")}}, model, "transactions"); len(errs) == 0 {
		t.Fatal("IPASOrg accepted a non-ip_address child")
	}
}

func TestCatalogListsPhaseOneFunctions(t *testing.T) {
	t.Parallel()
	names := map[string]bool{}
	for _, item := range SupportedFunctionCatalog() {
		names[item.Name] = true
	}
	for _, want := range []string{"risk_signal_score", "has_risk_signal", "matches_pattern", "IPASN", "IPASOrg"} {
		if !names[want] {
			t.Errorf("catalog is missing %s", want)
		}
	}
}
