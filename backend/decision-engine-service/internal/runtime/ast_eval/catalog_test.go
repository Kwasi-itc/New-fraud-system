package ast_eval

import (
	"regexp"
	"strings"
	"testing"
	"time"

	domainast "github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/domain/ast"
	"github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/domain/platform"
)

func catalogFunction(t *testing.T, name string) FunctionDescriptor {
	t.Helper()
	for _, item := range SupportedFunctionCatalog() {
		if item.Name == name {
			return item
		}
	}
	t.Fatalf("catalogue has no function %q", name)
	return FunctionDescriptor{}
}

func catalogArgument(t *testing.T, function, argument string) FunctionArgument {
	t.Helper()
	for _, arg := range catalogFunction(t, function).Arguments {
		if arg.Name == argument {
			return arg
		}
	}
	t.Fatalf("catalogue function %q has no argument %q", function, argument)
	return FunctionArgument{}
}

func validationErrors(node domainast.Node) []string {
	_, errs := ValidateNode(node, *statsModel(), "transactions")
	return errs
}

func mentions(errs []string, text string) bool {
	for _, e := range errs {
		if strings.Contains(e, text) {
			return true
		}
	}
	return false
}

func constant(v any) domainast.Node { return domainast.Node{Constant: v} }

func payloadField(name string) domainast.Node {
	return domainast.Node{Function: "Payload", Children: []domainast.Node{constant(name)}}
}

// TestCatalogueStatAllowedValuesMatchValidation proves the published stat
// values are exactly what validation accepts, for both functions.
func TestCatalogueStatAllowedValuesMatchValidation(t *testing.T) {
	for _, fn := range []string{FunctionProfileStat, FunctionRatioToBaseline} {
		arg := catalogArgument(t, fn, "stat")
		if arg.ValueKind != ArgumentValueConstant || len(arg.AllowedValues) == 0 {
			t.Fatalf("%s stat: value_kind %q, allowed %v", fn, arg.ValueKind, arg.AllowedValues)
		}
		node := func(stat string) domainast.Node {
			named := map[string]domainast.Node{"profile": constant("merchant_amount"), "stat": constant(stat)}
			if fn == FunctionRatioToBaseline {
				named["aggregate"] = payloadField("amount")
			}
			return domainast.Node{Function: fn, NamedChildren: named}
		}
		allowed := map[string]bool{}
		for _, stat := range arg.AllowedValues {
			allowed[stat] = true
			if errs := validationErrors(node(stat)); len(errs) != 0 {
				t.Errorf("%s: published stat %q rejected: %v", fn, stat, errs)
			}
		}
		// Every statistic name validation knows about is either published or
		// rejected, so the set cannot drift in either direction.
		for _, stat := range append(ProfileStatNames(), "not_a_statistic") {
			if allowed[stat] {
				continue
			}
			if errs := validationErrors(node(stat)); !mentions(errs, `"stat"`) {
				t.Errorf("%s: unpublished stat %q accepted: %v", fn, stat, errs)
			}
		}
	}
	if got := catalogArgument(t, FunctionRatioToBaseline, "stat").AllowedValues; len(got) >= len(ProfileStatNames()) {
		t.Fatalf("ratio_to_baseline publishes every profile statistic: %v", got)
	}
}

func TestCatalogueNameConstraintsMatchValidation(t *testing.T) {
	cases := []struct{ fn, arg string }{
		{FunctionProfileStat, "profile"}, {FunctionZScore, "profile"}, {FunctionPercentileRank, "profile"},
		{FunctionRatioToBaseline, "profile"}, {FunctionTimeOfDayRarity, "profile"}, {FunctionIsNovel, "set"},
	}
	for _, c := range cases {
		arg := catalogArgument(t, c.fn, c.arg)
		if arg.ValueKind != ArgumentValueConstant || arg.Constraints == nil || arg.Constraints.MaxBytes == 0 {
			t.Fatalf("%s %s: missing constant/max_bytes: %+v", c.fn, c.arg, arg)
		}
		if !validStatisticalName(strings.Repeat("a", arg.Constraints.MaxBytes)) || validStatisticalName(strings.Repeat("a", arg.Constraints.MaxBytes+1)) {
			t.Fatalf("%s %s: max_bytes %d does not match validation", c.fn, c.arg, arg.Constraints.MaxBytes)
		}
	}
	for _, fn := range []string{FunctionProfileStat, FunctionZScore, FunctionPercentileRank, FunctionRatioToBaseline, FunctionIsNovel, FunctionTimeOfDayRarity} {
		if got := catalogFunction(t, fn).RequiresFeature; got != FeatureStatisticalFunctions {
			t.Fatalf("%s requires_feature %q", fn, got)
		}
	}
}

func TestCatalogueLookbackConstraintMatchesValidation(t *testing.T) {
	arg := catalogArgument(t, FunctionIsNovel, "lookback")
	if arg.ValueKind != ArgumentValueConstant || arg.Constraints == nil || arg.Constraints.Format != ArgumentFormatDuration {
		t.Fatalf("lookback: %+v", arg)
	}
	max := arg.Constraints.MaxDuration
	if _, err := ParseIsNovelLookback(max.String()); err != nil {
		t.Fatalf("published maximum %s rejected: %v", max, err)
	}
	if _, err := ParseIsNovelLookback((max + time.Hour).String()); err == nil {
		t.Fatalf("lookback above published maximum %s accepted", max)
	}
	if _, err := ParseIsNovelLookback("P1095D"); err != nil || max != 1095*24*time.Hour {
		t.Fatalf("maximum %s / P1095D: %v", max, err)
	}
}

// TestCataloguePatternsMatchValidation checks each published pattern against
// the validator over a corpus of accepted and rejected constants.
func TestCataloguePatternsMatchValidation(t *testing.T) {
	cases := []struct {
		fn, arg  string
		validate func(string) bool
		corpus   []string
	}{
		{"risk_signal_score", "subject_type", func(v string) bool { return platform.ValidateRiskSubjectType(v) == nil }, []string{"ip", "api_key", "merchant9", "IP", "9ip", "", "a-b", strings.Repeat("a", 64), strings.Repeat("a", 65)}},
		{"has_risk_signal", "subject_type", func(v string) bool { return platform.ValidateRiskSubjectType(v) == nil }, []string{"ip", "Ip"}},
		{"has_risk_signal", "signal", func(v string) bool { return platform.ValidateRiskSignalName(v) == nil }, []string{"declined", "recon.v2:x-y", "0day", "Declined", "_x", "", strings.Repeat("a", 100), strings.Repeat("a", 101)}},
		{FunctionAnomalyScore, "alias", ValidAnomalyAliasName, []string{"payments_anomaly", "a", "Payments", "1a", "", strings.Repeat("a", 63), strings.Repeat("a", 64)}},
	}
	for _, c := range cases {
		arg := catalogArgument(t, c.fn, c.arg)
		if arg.ValueKind != ArgumentValueConstant || arg.Constraints == nil || arg.Constraints.Pattern == "" {
			t.Fatalf("%s %s: %+v", c.fn, c.arg, arg)
		}
		re := regexp.MustCompile(arg.Constraints.Pattern)
		for _, v := range c.corpus {
			if re.MatchString(v) != c.validate(v) {
				t.Errorf("%s %s: published pattern and validation disagree on %q", c.fn, c.arg, v)
			}
		}
	}
	pattern := catalogArgument(t, "matches_pattern", "pattern")
	if pattern.Position != 2 || pattern.Constraints == nil || pattern.Constraints.Format != ArgumentFormatRegexp {
		t.Fatalf("matches_pattern pattern: %+v", pattern)
	}
	if _, err := CompilePattern(strings.Repeat("a", pattern.Constraints.MaxBytes)); err != nil {
		t.Fatalf("pattern of published max_bytes rejected: %v", err)
	}
	if _, err := CompilePattern(strings.Repeat("a", pattern.Constraints.MaxBytes+1)); err == nil {
		t.Fatal("pattern above published max_bytes accepted")
	}
	for _, fn := range []string{"IPASN", "IPASOrg"} {
		if got := catalogFunction(t, fn).RequiresFeature; got != FeatureNetworkOwnerLookup {
			t.Fatalf("%s requires_feature %q", fn, got)
		}
	}
	if got := catalogFunction(t, FunctionAnomalyScore).RequiresFeature; got != FeatureAnomalyScoring {
		t.Fatalf("anomaly_score requires_feature %q", got)
	}
}

func TestCatalogueClosedSetsMatchValidation(t *testing.T) {
	part := catalogArgument(t, "TimestampExtract", "part")
	for _, v := range append(append([]string{}, part.AllowedValues...), "HOUR") {
		node := domainast.Node{Function: "TimestampExtract", NamedChildren: map[string]domainast.Node{"timestamp": payloadField("created_at"), "part": constant(v)}}
		if errs := validationErrors(node); len(errs) != 0 {
			t.Errorf("TimestampExtract part %q rejected: %v", v, errs)
		}
	}
	bad := domainast.Node{Function: "TimestampExtract", NamedChildren: map[string]domainast.Node{"timestamp": payloadField("created_at"), "part": constant("minute")}}
	if errs := validationErrors(bad); !mentions(errs, "part") {
		t.Fatalf("unpublished part accepted: %v", errs)
	}
	agg := catalogArgument(t, "Aggregator", "aggregator")
	if !agg.Constraints.CaseInsensitive || len(agg.AllowedValues) != 9 {
		t.Fatalf("aggregator: %+v", agg)
	}
	for _, v := range agg.AllowedValues {
		if _, errs := marbleAggregatorResultType("float", v); len(errs) != 0 {
			t.Errorf("aggregator %q rejected: %v", v, errs)
		}
	}
	if _, errs := marbleAggregatorResultType("float", "MODE"); len(errs) == 0 {
		t.Fatal("unpublished aggregator accepted")
	}
}
