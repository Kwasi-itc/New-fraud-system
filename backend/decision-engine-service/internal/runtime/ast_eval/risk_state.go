package ast_eval

import (
	"context"
	"fmt"
	"net/netip"
	"regexp"
	"strings"
	"sync"
	"time"

	domainast "github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/domain/ast"
	"github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/domain/platform"
	"github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/ports"
)

// RiskSignalCache is scoped to one decision evaluation. Boolean lookups do not
// load a summary, and a boolean result cannot be used to compute the score.
type RiskSignalCache struct {
	summaries keyedResultCache[platform.RiskSignalSummary]
	presence  keyedResultCache[bool]
}

func NewRiskSignalCache() *RiskSignalCache {
	return &RiskSignalCache{
		summaries: newKeyedResultCache[platform.RiskSignalSummary](),
		presence:  newKeyedResultCache[bool](),
	}
}

func riskSignalSubjectKey(tenantID, subjectType, subjectValue string, asOf time.Time) string {
	return tenantID + "\x00" + subjectType + "\x00" + subjectValue + "\x00" + asOf.UTC().Format(time.RFC3339Nano)
}

func (c *RiskSignalCache) Lookup(ctx context.Context, repo ports.RiskSignalRepository, tenantID, subjectType, subjectValue string, asOf time.Time) (platform.RiskSignalSummary, error) {
	if repo == nil {
		return platform.RiskSignalSummary{}, fmt.Errorf("risk signal repository is not configured")
	}
	load := func() (platform.RiskSignalSummary, bool, error) {
		summary, err := repo.ActiveSummary(ctx, tenantID, subjectType, subjectValue, asOf)
		return summary, true, err
	}
	if c == nil {
		summary, _, err := load()
		return summary, err
	}
	key := riskSignalSubjectKey(tenantID, subjectType, subjectValue, asOf)
	summary, _, err := c.summaries.get(key, load)
	return summary, err
}

func (c *RiskSignalCache) hasActiveSignal(ctx context.Context, repo ports.RiskSignalRepository, tenantID, subjectType, subjectValue, signal string, asOf time.Time) (bool, error) {
	if repo == nil {
		return false, fmt.Errorf("risk signal repository is not configured")
	}
	if c == nil {
		return repo.HasActiveSignal(ctx, tenantID, subjectType, subjectValue, signal, asOf)
	}
	key := riskSignalSubjectKey(tenantID, subjectType, subjectValue, asOf) + "\x00" + signal
	found, _, err := c.presence.get(key, func() (bool, bool, error) {
		found, err := repo.HasActiveSignal(ctx, tenantID, subjectType, subjectValue, signal, asOf)
		return found, true, err
	})
	return found, err
}

// riskSignalSubject resolves and normalizes the subject named children shared
// by risk_signal_score and has_risk_signal. ok is false when the value cannot
// be a stored subject (for example longer than the stored limit); such a
// subject has no signals.
func riskSignalSubject(ctx context.Context, node domainast.Node, runtime Runtime) (subjectType, subjectValue string, ok bool, err error) {
	subjectType, err = evalNamedString(ctx, node, "subject_type", runtime)
	if err != nil {
		return "", "", false, err
	}
	if err := platform.ValidateRiskSubjectType(subjectType); err != nil {
		return "", "", false, fmt.Errorf("%s: %w", node.Function, err)
	}
	raw, err := evalNamedString(ctx, node, "value", runtime)
	if err != nil {
		return "", "", false, err
	}
	subjectValue, ok = platform.NormalizeRiskSubjectValue(subjectType, raw)
	return subjectType, subjectValue, ok, nil
}

func evaluateRiskSignalSummary(ctx context.Context, node domainast.Node, runtime Runtime) (platform.RiskSignalSummary, error) {
	subjectType, subjectValue, ok, err := riskSignalSubject(ctx, node, runtime)
	if err != nil || !ok {
		return platform.RiskSignalSummary{}, err
	}
	if runtime.Now.IsZero() {
		return platform.RiskSignalSummary{}, fmt.Errorf("%s requires an evaluation time", node.Function)
	}
	return runtime.RiskSignalCache.Lookup(ctx, runtime.RiskSignalRepo, runtime.TenantID, subjectType, subjectValue, runtime.Now)
}

func evaluateHasRiskSignal(ctx context.Context, node domainast.Node, runtime Runtime) (any, error) {
	subjectType, subjectValue, ok, err := riskSignalSubject(ctx, node, runtime)
	if err != nil {
		return nil, err
	}
	if ok && runtime.Now.IsZero() {
		return nil, fmt.Errorf("%s requires an evaluation time", node.Function)
	}
	signal, err := evalNamedString(ctx, node, "signal", runtime)
	if err != nil {
		return nil, err
	}
	// Validated rules use a constant name. A string that could not have been
	// stored cannot match, just as it could not match a grouped summary.
	if !ok || platform.ValidateRiskSignalName(signal) != nil {
		return false, nil
	}
	found, err := runtime.RiskSignalCache.hasActiveSignal(ctx, runtime.RiskSignalRepo, runtime.TenantID, subjectType, subjectValue, signal, runtime.Now)
	if err != nil {
		return nil, err
	}
	return found, nil
}

// Evidence uses the actual boolean result, not another read that could see a
// different set of rows. Counts and weights are unknown to an existence probe.
func riskSignalPresenceDetails(evaluation domainast.EvaluationNode, asOf time.Time) map[string]any {
	// A successful has_risk_signal has three string named operands.
	subjectType, _ := evaluation.NamedChildren["subject_type"].ReturnValue.(string)
	raw, _ := evaluation.NamedChildren["value"].ReturnValue.(string)
	subjectValue, _ := platform.NormalizeRiskSubjectValue(subjectType, raw)
	return map[string]any{
		"subject_type":  subjectType,
		"subject_value": subjectValue,
		"evaluated_at":  asOf.UTC().Format(time.RFC3339Nano),
		"signal_name":   evaluation.NamedChildren["signal"].ReturnValue,
		"found":         evaluation.ReturnValue,
	}
}

// riskSignalDetails builds evidence details from the already cached summary.
func riskSignalDetails(ctx context.Context, node domainast.Node, runtime Runtime) (map[string]any, error) {
	subjectType, subjectValue, ok, err := riskSignalSubject(ctx, node, runtime)
	if err != nil {
		return nil, err
	}
	details := map[string]any{
		"subject_type":  subjectType,
		"subject_value": subjectValue,
		"evaluated_at":  runtime.Now.UTC().Format(time.RFC3339Nano),
	}
	if !ok {
		details["active_signal_count"] = int64(0)
		return details, nil
	}
	summary, err := evaluateRiskSignalSummary(ctx, node, runtime)
	if err != nil {
		return nil, err
	}
	signals := make(map[string]any, len(summary.Signals))
	for _, item := range summary.Signals {
		signals[item.Name] = map[string]any{"total_weight": item.TotalWeight, "count": item.Count}
	}
	details["active_signal_count"] = summary.Count()
	details["total_weight"] = summary.TotalWeight()
	details["signals"] = signals
	return details, nil
}

// MaxPatternLength bounds matches_pattern patterns (bytes).
const MaxPatternLength = 512

// maxCompiledPatterns bounds the process-wide compiled pattern cache. Patterns
// are authored constants, so the working set is small; beyond the bound new
// patterns are compiled per use rather than growing memory without limit.
const maxCompiledPatterns = 1024

var compiledPatterns = struct {
	sync.RWMutex
	entries map[string]*regexp.Regexp
}{entries: map[string]*regexp.Regexp{}}

// CompilePattern validates and compiles a matches_pattern pattern with Go's
// RE2-based regexp package, whose matching time is linear in the input.
func CompilePattern(pattern string) (*regexp.Regexp, error) {
	if pattern == "" {
		return nil, fmt.Errorf("pattern must not be empty")
	}
	if len(pattern) > MaxPatternLength {
		return nil, fmt.Errorf("pattern exceeds %d bytes", MaxPatternLength)
	}
	compiledPatterns.RLock()
	compiled, ok := compiledPatterns.entries[pattern]
	compiledPatterns.RUnlock()
	if ok {
		return compiled, nil
	}
	compiled, err := regexp.Compile(pattern)
	if err != nil {
		return nil, fmt.Errorf("invalid pattern: %w", err)
	}
	compiledPatterns.Lock()
	if len(compiledPatterns.entries) < maxCompiledPatterns {
		compiledPatterns.entries[pattern] = compiled
	}
	compiledPatterns.Unlock()
	return compiled, nil
}

func evaluateMatchesPattern(ctx context.Context, node domainast.Node, runtime Runtime) (any, error) {
	if len(node.Children) != 2 {
		return nil, fmt.Errorf("matches_pattern expects exactly two children")
	}
	pattern, ok := constantStringNode(node.Children[1])
	if !ok {
		return nil, fmt.Errorf("matches_pattern pattern must be a constant string")
	}
	compiled, err := CompilePattern(pattern)
	if err != nil {
		return nil, fmt.Errorf("matches_pattern: %w", err)
	}
	value, err := evaluateOperand(ctx, node.Children[0], runtime)
	if err != nil {
		return nil, err
	}
	if value == nil && runtime.nullPropagating() {
		return nil, nil
	}
	text, ok := value.(string)
	if !ok {
		if err := nullOperandError(node.Function, "value", value); err != nil {
			return nil, err
		}
		return nil, fmt.Errorf("matches_pattern expects a string value")
	}
	return compiled.MatchString(text), nil
}

func evaluateNetworkOwnerLookup(ctx context.Context, node domainast.Node, runtime Runtime) (ports.NetworkOwner, bool, error) {
	address, present, err := evaluateIPAddressChild(ctx, node, runtime)
	if err != nil || !present {
		return ports.NetworkOwner{}, false, err
	}
	cache := runtime.NetworkOwnerResultCache
	if cache == nil {
		cache = NewNetworkOwnerResultCache()
	}
	return cache.Lookup(ctx, runtime.NetworkOwnerLookup, address)
}

// evaluateIPAddressChild evaluates the single IP child of an IP lookup
// function. present is false for a null or blank value.
func evaluateIPAddressChild(ctx context.Context, node domainast.Node, runtime Runtime) (netip.Addr, bool, error) {
	if len(node.Children) != 1 {
		return netip.Addr{}, false, fmt.Errorf("%s expects exactly one child", node.Function)
	}
	value, err := EvaluateNode(ctx, node.Children[0], runtime)
	if err != nil {
		return netip.Addr{}, false, err
	}
	if value == nil {
		return netip.Addr{}, false, nil
	}
	text, ok := value.(string)
	if !ok {
		return netip.Addr{}, false, fmt.Errorf("%s expects an IP address child", node.Function)
	}
	text = strings.TrimSpace(text)
	if text == "" {
		return netip.Addr{}, false, nil
	}
	address, err := netip.ParseAddr(text)
	if err != nil {
		return netip.Addr{}, false, fmt.Errorf("%s received invalid IP address %q: %w", node.Function, text, err)
	}
	return address, true, nil
}

func networkOwnerDetails(ctx context.Context, node domainast.Node, runtime Runtime) (map[string]any, error) {
	owner, found, err := evaluateNetworkOwnerLookup(ctx, node, runtime)
	if err != nil {
		return nil, err
	}
	details := map[string]any{"found": found}
	if owner.Network != "" {
		details["network"] = owner.Network
	}
	if owner.DatabaseType != "" {
		details["database_type"] = owner.DatabaseType
	}
	if !owner.DatabaseBuildTime.IsZero() {
		details["database_build_time"] = owner.DatabaseBuildTime.UTC().Format(time.RFC3339)
	}
	return details, nil
}
