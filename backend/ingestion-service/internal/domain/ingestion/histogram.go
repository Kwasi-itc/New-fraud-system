package ingestion

import (
	"fmt"
	"math"
	"sort"
)

// Histogram scheme v1 (log-scale, relative-accuracy bins).
//
// A value v with |v| >= HistogramZeroThreshold falls in bin i = ceil(log_gamma |v|),
// gamma = (1+alpha)/(1-alpha), which covers (gamma^(i-1), gamma^i]. Every value in
// a bin is reported as the bin representative 2*gamma^i/(gamma+1), which is within
// a relative distance alpha of every point of the bin.
//
// Worst-case percentile error: a percentile read from the histogram returns the
// representative of the bin holding the exact order statistic x_(k) (k = floor(q*(n-1))),
// so |reported - x_(k)| <= HistogramRelativeAccuracy * |x_(k)|, i.e. at most 2 %
// relative error, plus an absolute error below HistogramZeroThreshold for values
// in the zero bin. Bin choice does not depend on n.
//
// The SQL function core_ingestion.rollup_histogram_bin_v1 (migration 000005) is
// the authoritative bin function used by delta capture, backfill and reconcile;
// HistogramBin mirrors it for tests and in-process computations. Changing any of
// these constants requires a new versioned SQL function and a rebuild of every
// profile definition. The value is provisional: the checklist item "choose bin
// width from Phase 0 data" stays open until the benchmark exists.
const (
	HistogramRelativeAccuracy = 0.02
	HistogramZeroThreshold    = 1e-9
	HistogramKeyOffset        = 600
	HistogramMaxKey           = 30000
)

var (
	histogramGamma    = (1 + HistogramRelativeAccuracy) / (1 - HistogramRelativeAccuracy)
	histogramLogGamma = math.Log(histogramGamma)
)

// HistogramBin returns the signed bin key for v (0 for the zero bin). Keys are
// ordered like the values they represent.
func HistogramBin(v float64) int32 {
	if math.Abs(v) < HistogramZeroThreshold {
		return 0
	}
	mag := math.Abs(v)
	key := math.Ceil(math.Log(mag)/histogramLogGamma) + HistogramKeyOffset
	if math.IsNaN(key) || key > HistogramMaxKey {
		key = HistogramMaxKey
	}
	if v > 0 || math.IsNaN(v) {
		return int32(key)
	}
	return -int32(key)
}

// HistogramBinRepresentative returns the value reported for every member of a bin.
func HistogramBinRepresentative(key int32) float64 {
	if key == 0 {
		return 0
	}
	sign := 1.0
	if key < 0 {
		sign = -1
		key = -key
	}
	i := float64(key - HistogramKeyOffset)
	return sign * 2 * math.Pow(histogramGamma, i) / (histogramGamma + 1)
}

// HistogramBinCount is one (bin, signed count) pair summed over a window.
type HistogramBinCount struct {
	Bin   int32
	Count int64
}

// ValueHistogram is a validated, ordered histogram with non-negative counts.
type ValueHistogram struct {
	bins  []HistogramBinCount
	total int64
}

// NewValueHistogram sums duplicate bins, drops zero totals and rejects negative
// totals, which can only arise from an inconsistent delta ledger.
func NewValueHistogram(counts []HistogramBinCount) (ValueHistogram, error) {
	merged := make(map[int32]int64, len(counts))
	for _, c := range counts {
		merged[c.Bin] += c.Count
	}
	out := ValueHistogram{bins: make([]HistogramBinCount, 0, len(merged))}
	for bin, n := range merged {
		if n < 0 {
			return ValueHistogram{}, fmt.Errorf("histogram bin %d has negative total %d", bin, n)
		}
		if n == 0 {
			continue
		}
		out.bins = append(out.bins, HistogramBinCount{Bin: bin, Count: n})
		out.total += n
	}
	sort.Slice(out.bins, func(i, j int) bool { return out.bins[i].Bin < out.bins[j].Bin })
	return out, nil
}

func (h ValueHistogram) Total() int64 { return h.total }

// Quantile returns the representative of the bin holding order statistic
// floor(q*(n-1)) (0-based). ok is false for an empty histogram.
func (h ValueHistogram) Quantile(q float64) (float64, bool) {
	if h.total == 0 {
		return 0, false
	}
	k := QuantileRank(q, h.total)
	var cum int64
	for _, b := range h.bins {
		cum += b.Count
		if cum > k {
			return HistogramBinRepresentative(b.Bin), true
		}
	}
	return HistogramBinRepresentative(h.bins[len(h.bins)-1].Bin), true
}

// WinsorizedMoments returns the mean and sample variance of the histogram with
// every representative clamped to at most valueCap (no clamp when capped is
// false). variance is nil when fewer than two samples exist.
func (h ValueHistogram) WinsorizedMoments(valueCap float64, capped bool) (mean float64, variance *float64, ok bool) {
	if h.total == 0 {
		return 0, nil, false
	}
	clamp := func(bin int32) float64 {
		r := HistogramBinRepresentative(bin)
		if capped && r > valueCap {
			return valueCap
		}
		return r
	}
	var sum float64
	for _, b := range h.bins {
		sum += float64(b.Count) * clamp(b.Bin)
	}
	mean = sum / float64(h.total)
	if h.total < 2 {
		return mean, nil, true
	}
	var ss float64
	for _, b := range h.bins {
		d := clamp(b.Bin) - mean
		ss += float64(b.Count) * d * d
	}
	v := ss / float64(h.total-1)
	return mean, &v, true
}

// QuantileRank is the 0-based "lower" rank floor(q*(n-1)) used for every
// percentile in profiles, so histogram and exact computations agree on rank.
func QuantileRank(q float64, n int64) int64 {
	if n <= 0 {
		return 0
	}
	if q <= 0 {
		return 0
	}
	if q >= 1 {
		return n - 1
	}
	return int64(math.Floor(q * float64(n-1)))
}
