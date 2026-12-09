package ingestion

import (
	"math"
	"math/rand"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"testing"
)

func TestHistogramBinIsMonotoneAndRepresentativeWithinAccuracy(t *testing.T) {
	rng := rand.New(rand.NewSource(7))
	values := []float64{0, 1e-12, -1e-12, 1e-9, -1e-9, 0.01, 1, -1, 99.99, 100, 1e6, -1e6, 1.7e308, -1.7e308}
	for i := 0; i < 20000; i++ {
		values = append(values, math.Exp(rng.NormFloat64()*6)*float64(1-2*rng.Intn(2)))
	}
	sort.Float64s(values)
	prev := int32(math.MinInt32)
	for _, v := range values {
		bin := HistogramBin(v)
		if bin < prev {
			t.Fatalf("bins not monotone at %g: %d < %d", v, bin, prev)
		}
		prev = bin
		rep := HistogramBinRepresentative(bin)
		if math.Abs(v) < HistogramZeroThreshold {
			if rep != 0 {
				t.Fatalf("zero-bin representative = %g", rep)
			}
			continue
		}
		if math.IsInf(rep, 0) {
			continue // clamped extreme bin
		}
		if rel := math.Abs(rep-v) / math.Abs(v); rel > HistogramRelativeAccuracy*(1+1e-9) {
			t.Fatalf("value %g rep %g relative error %g > %g", v, rep, rel, HistogramRelativeAccuracy)
		}
	}
}

func TestHistogramBinHandlesNonFiniteWithoutPanicking(t *testing.T) {
	if got := HistogramBin(math.Inf(1)); got != HistogramMaxKey {
		t.Fatalf("+Inf bin = %d", got)
	}
	if got := HistogramBin(math.Inf(-1)); got != -HistogramMaxKey {
		t.Fatalf("-Inf bin = %d", got)
	}
	if got := HistogramBin(math.NaN()); got != HistogramMaxKey {
		t.Fatalf("NaN bin = %d (PostgreSQL orders NaN above every number)", got)
	}
}

// The SQL bin function is authoritative; this guards against the Go mirror and
// the migration drifting apart. The integration test
// TestHistogramBinSQLMatchesGo compares actual outputs.
func TestHistogramSQLFunctionUsesSameConstants(t *testing.T) {
	_, file, _, _ := runtime.Caller(0)
	raw, err := os.ReadFile(filepath.Join(filepath.Dir(file), "..", "..", "migrations", "metadata", "000005_statistical_foundations.up.sql"))
	if err != nil {
		t.Fatal(err)
	}
	sql := string(raw)
	for _, want := range []string{
		"abs(v) < 1e-9",
		"ln(1.02::double precision / 0.98::double precision)) + 600, 30000)",
	} {
		if !strings.Contains(sql, want) {
			t.Fatalf("migration bin function no longer contains %q; update HistogramRelativeAccuracy/HistogramKeyOffset/HistogramMaxKey/HistogramZeroThreshold together", want)
		}
	}
	if HistogramRelativeAccuracy != 0.02 || HistogramKeyOffset != 600 || HistogramMaxKey != 30000 || HistogramZeroThreshold != 1e-9 {
		t.Fatal("Go histogram constants changed without the SQL function")
	}
}

func histogramOf(values []float64) ValueHistogram {
	counts := make([]HistogramBinCount, 0, len(values))
	for _, v := range values {
		counts = append(counts, HistogramBinCount{Bin: HistogramBin(v), Count: 1})
	}
	h, err := NewValueHistogram(counts)
	if err != nil {
		panic(err)
	}
	return h
}

func TestHistogramQuantileWithinDocumentedRelativeError(t *testing.T) {
	rng := rand.New(rand.NewSource(11))
	for trial := 0; trial < 200; trial++ {
		n := 1 + rng.Intn(3000)
		values := make([]float64, n)
		for i := range values {
			values[i] = math.Round(math.Exp(rng.NormFloat64()*1.5+4)*100) / 100
			if rng.Intn(20) == 0 {
				values[i] = -values[i]
			}
		}
		h := histogramOf(values)
		for _, q := range []float64{0, 0.5, 0.95, 0.99, 0.999, 1} {
			got, ok := h.Quantile(q)
			if !ok {
				t.Fatal("empty histogram")
			}
			exact := ExactQuantile(values, q)
			if math.Abs(got-exact) > HistogramRelativeAccuracy*math.Abs(exact)+1e-12 {
				t.Fatalf("trial %d q=%g: got %g exact %g", trial, q, got, exact)
			}
		}
	}
}

func TestWinsorizedMomentsWithinDocumentedBounds(t *testing.T) {
	rng := rand.New(rand.NewSource(13))
	for trial := 0; trial < 100; trial++ {
		n := 2 + rng.Intn(2000)
		values := make([]float64, n)
		for i := range values {
			values[i] = math.Exp(rng.NormFloat64()*2 + 3)
		}
		h := histogramOf(values)
		capQ := 0.99
		capRep, _ := h.Quantile(capQ)
		exactCap := ExactQuantile(values, capQ)
		mean, variance, ok := h.WinsorizedMoments(capRep, true)
		if !ok || variance == nil {
			t.Fatal("moments missing")
		}
		var sum, sumAbs, sumSq float64
		w := make([]float64, n)
		for i, v := range values {
			w[i] = math.Min(v, exactCap)
			sum += w[i]
			sumAbs += math.Abs(w[i])
			sumSq += w[i] * w[i]
		}
		exactMean := sum / float64(n)
		var ss float64
		for _, x := range w {
			ss += (x - exactMean) * (x - exactMean)
		}
		exactSD := math.Sqrt(ss / float64(n-1))
		if math.Abs(mean-exactMean) > HistogramRelativeAccuracy*sumAbs/float64(n)*(1+1e-9) {
			t.Fatalf("trial %d: winsorized mean %g vs exact %g", trial, mean, exactMean)
		}
		sdBound := HistogramRelativeAccuracy * math.Sqrt(sumSq/float64(n-1))
		if math.Abs(math.Sqrt(*variance)-exactSD) > sdBound*(1+1e-9) {
			t.Fatalf("trial %d: winsorized sd %g vs exact %g (bound %g)", trial, math.Sqrt(*variance), exactSD, sdBound)
		}
	}
}

func TestNewValueHistogramRejectsNegativeTotalsAndMergesBins(t *testing.T) {
	if _, err := NewValueHistogram([]HistogramBinCount{{Bin: 700, Count: 1}, {Bin: 700, Count: -2}}); err == nil {
		t.Fatal("expected negative total to be rejected")
	}
	h, err := NewValueHistogram([]HistogramBinCount{{Bin: 700, Count: 2}, {Bin: 700, Count: -2}, {Bin: 650, Count: 3}})
	if err != nil {
		t.Fatal(err)
	}
	if h.Total() != 3 {
		t.Fatalf("total = %d, want 3 (retracted bin dropped)", h.Total())
	}
}
