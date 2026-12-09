package service

import (
	"strings"
	"testing"

	"golang.org/x/text/unicode/norm"

	"github.com/Kwasi-itc/New-fraud-system/backend/screening-service/lookup"
)

// screeningNormalizerUnicodeVersion is the Unicode version of screening's
// name normalizer (screening-service internal/sourcedata
// NormalizerUnicodeVersion, which this module cannot import). The normalizer
// id carries it as "u17".
const screeningNormalizerUnicodeVersion = "17.0.0"

// TestScreeningNormalizerUnicodeTables guards the toolchain pin in go.mod.
// The decision engine links screening's internal provider for inline
// internal-watchlist screening. That provider refuses every lookup with
// dataset_not_ready unless golang.org/x/text was built with its Unicode 17
// tables, which x/text selects only on go1.27+. A build with an older
// toolchain would pass every other test and silently disable the feature.
func TestScreeningNormalizerUnicodeTables(t *testing.T) {
	if norm.Version != screeningNormalizerUnicodeVersion {
		t.Fatalf("golang.org/x/text Unicode tables are %s, want %s: build with the go.mod toolchain (go1.27+), otherwise inline internal-watchlist screening refuses with dataset_not_ready", norm.Version, screeningNormalizerUnicodeVersion)
	}
	if !strings.Contains(lookup.Normalizer, "u17") {
		t.Fatalf("screening normalizer %q no longer names Unicode 17: update screeningNormalizerUnicodeVersion and the go.mod toolchain together", lookup.Normalizer)
	}
}
