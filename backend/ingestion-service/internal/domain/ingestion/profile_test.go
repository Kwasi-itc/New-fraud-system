package ingestion

import (
	"math"
	"testing"
	"time"
)

func f64(p *float64) float64 {
	if p == nil {
		return math.NaN()
	}
	return *p
}

func TestComputeEntityProfileExactRawMomentsHourOfWeekAndZeroHours(t *testing.T) {
	now := time.Date(2026, 12, 3, 10, 30, 0, 0, time.UTC) // Thursday
	// Values 10, 20, 30 on two days; one NULL-value row.
	daily := []ProfileDailyBucket{
		{BucketStart: time.Date(2026, 12, 2, 0, 0, 0, 0, time.UTC), Rows: 3, ValueCount: 2, ValueSum: "30", ValueSumSq: "500"},
		{BucketStart: time.Date(2026, 12, 3, 0, 0, 0, 0, time.UTC), Rows: 1, ValueCount: 1, ValueSum: "30", ValueSumSq: "900"},
	}
	hourly := []ProfileHourlyBucket{
		{BucketStart: time.Date(2026, 12, 2, 8, 0, 0, 0, time.UTC), Rows: 3, ValueSum: 30},
		{BucketStart: time.Date(2026, 12, 3, 10, 0, 0, 0, time.UTC), Rows: 1, ValueSum: 30}, // current hour: excluded from hourly stats
	}
	first := time.Date(2026, 12, 2, 0, 0, 0, 0, time.UTC)
	p, err := ComputeEntityProfile(ProfileInput{
		Now: now, ValueWindowDays: 90, HourlyWindowDays: 30, CapQuantile: 1, HasValues: true,
		DailyBuckets: daily, HourlyBuckets: hourly, FirstActivityAt: &first,
		Histogram: []HistogramBinCount{{Bin: HistogramBin(10), Count: 1}, {Bin: HistogramBin(20), Count: 1}, {Bin: HistogramBin(30), Count: 1}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if p.RowCount != 4 || p.SampleCount != 3 {
		t.Fatalf("counts = (%d, %d)", p.RowCount, p.SampleCount)
	}
	if f64(p.RawValueMean) != 20 || f64(p.RawValueVariance) != 100 {
		t.Fatalf("raw mean/variance = %g/%g, want 20/100", f64(p.RawValueMean), f64(p.RawValueVariance))
	}
	if p.ValueCap != nil {
		t.Fatal("cap_quantile 1 must not cap")
	}
	if math.Abs(f64(p.ValueP50)-20) > 0.02*20 {
		t.Fatalf("p50 = %g", f64(p.ValueP50))
	}
	// Wednesday 08:00 UTC -> index 2*24+8; Thursday 10:00 -> 3*24+10.
	if p.HourOfWeekCounts[56] != 3 || p.HourOfWeekCounts[82] != 1 {
		t.Fatalf("hour-of-week counts wrong: %v", p.HourOfWeekCounts)
	}
	// Hours from first activity (2 Dec 08:00) to the current hour (3 Dec 10:00): 26 complete hours.
	if p.HourlyWindowHours != 26 {
		t.Fatalf("hourly window hours = %d, want 26", p.HourlyWindowHours)
	}
	if f64(p.HourlyCountP50) != 0 || f64(p.HourlyCountP99) != 0 {
		t.Fatalf("hourly count p50/p99 = %g/%g, want 0/0 (one busy hour in 26)", f64(p.HourlyCountP50), f64(p.HourlyCountP99))
	}
	if p.HourlyCountP95 == nil || p.HourlySumP99 == nil {
		t.Fatal("hourly percentiles missing")
	}
}

func TestComputeEntityProfileRejectsHistogramBucketMismatch(t *testing.T) {
	now := time.Date(2026, 12, 3, 10, 0, 0, 0, time.UTC)
	_, err := ComputeEntityProfile(ProfileInput{
		Now: now, ValueWindowDays: 90, HourlyWindowDays: 30, CapQuantile: 1, HasValues: true,
		DailyBuckets: []ProfileDailyBucket{{BucketStart: now, Rows: 2, ValueCount: 2, ValueSum: "3", ValueSumSq: "5"}},
		Histogram:    []HistogramBinCount{{Bin: HistogramBin(1), Count: 1}},
	})
	if err == nil {
		t.Fatal("expected mismatch error")
	}
}

func TestComputeEntityProfileCapsOutliers(t *testing.T) {
	now := time.Date(2026, 12, 3, 10, 0, 0, 0, time.UTC)
	var hist []HistogramBinCount
	for i := 0; i < 999; i++ {
		hist = append(hist, HistogramBinCount{Bin: HistogramBin(100), Count: 1})
	}
	hist = append(hist, HistogramBinCount{Bin: HistogramBin(1e9), Count: 1})
	p, err := ComputeEntityProfile(ProfileInput{
		Now: now, ValueWindowDays: 90, HourlyWindowDays: 30, CapQuantile: 0.99, HasValues: true,
		DailyBuckets: []ProfileDailyBucket{{BucketStart: now, Rows: 1000, ValueCount: 1000, ValueSum: "1000099900", ValueSumSq: "1000000009990000"}},
		Histogram:    hist,
	})
	if err != nil {
		t.Fatal(err)
	}
	if math.Abs(f64(p.ValueMean)-100) > 2 {
		t.Fatalf("capped mean = %g, want ~100", f64(p.ValueMean))
	}
	if f64(p.RawValueMean) < 1e6 {
		t.Fatalf("raw mean must stay uncapped, got %g", f64(p.RawValueMean))
	}
	if f64(p.ValueP99) > 102 {
		t.Fatalf("p99 = %g exceeds cap", f64(p.ValueP99))
	}
}

func TestComputeEntityProfilePercentileAnchors(t *testing.T) {
	now := time.Date(2026, 12, 3, 10, 0, 0, 0, time.UTC)
	// Values 1..1000 plus one outlier: anchors follow order statistic
	// floor(q*(n-1)) within the histogram error; p01..p99 are capped, max is not.
	var hist []HistogramBinCount
	values := make([]float64, 0, 1001)
	for i := 1; i <= 1000; i++ {
		values = append(values, float64(i))
		hist = append(hist, HistogramBinCount{Bin: HistogramBin(float64(i)), Count: 1})
	}
	values = append(values, 1e7)
	hist = append(hist, HistogramBinCount{Bin: HistogramBin(1e7), Count: 1})
	p, err := ComputeEntityProfile(ProfileInput{
		Now: now, ValueWindowDays: 90, HourlyWindowDays: 30, CapQuantile: 0.999, HasValues: true,
		DailyBuckets: []ProfileDailyBucket{{BucketStart: now, Rows: 1001, ValueCount: 1001, ValueSum: "10500500", ValueSumSq: "100000333833500"}},
		Histogram:    hist,
	})
	if err != nil {
		t.Fatal(err)
	}
	exactCap := ExactQuantile(values, 0.999)
	for _, a := range []struct {
		q   float64
		got *float64
	}{{0.01, p.ValueP01}, {0.05, p.ValueP05}, {0.10, p.ValueP10}, {0.25, p.ValueP25}, {0.50, p.ValueP50},
		{0.75, p.ValueP75}, {0.90, p.ValueP90}, {0.95, p.ValueP95}, {0.99, p.ValueP99}} {
		want := math.Min(ExactQuantile(values, a.q), exactCap)
		if a.got == nil || math.Abs(*a.got-want) > HistogramRelativeAccuracy*want*(1+1e-9) {
			t.Fatalf("p%g = %g, want %g ± 2%%", a.q*100, f64(a.got), want)
		}
	}
	if p.ValueMin == nil || math.Abs(*p.ValueMin-1) > HistogramRelativeAccuracy*(1+1e-9) {
		t.Fatalf("min = %g, want 1 ± 2%%", f64(p.ValueMin))
	}
	if p.ValueMax == nil || math.Abs(*p.ValueMax-1e7) > HistogramRelativeAccuracy*1e7*(1+1e-9) || *p.ValueMax <= f64(p.ValueCap) {
		t.Fatalf("max = %g (cap %g), want uncapped 1e7 ± 2%%", f64(p.ValueMax), f64(p.ValueCap))
	}
}

func TestComputeEntityProfileAnchorsNullWithoutValues(t *testing.T) {
	now := time.Date(2026, 12, 3, 10, 0, 0, 0, time.UTC)
	p, err := ComputeEntityProfile(ProfileInput{
		Now: now, ValueWindowDays: 90, HourlyWindowDays: 30, CapQuantile: 0.999, HasValues: false,
		DailyBuckets: []ProfileDailyBucket{{BucketStart: now, Rows: 3, ValueCount: 3}},
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, v := range []*float64{p.ValueP01, p.ValueP05, p.ValueP10, p.ValueP25, p.ValueP75, p.ValueP90, p.ValueMin, p.ValueMax} {
		if v != nil {
			t.Fatal("lookup_count profile must not carry value anchors")
		}
	}
}

func TestSquareDecimalStringIsExact(t *testing.T) {
	cases := map[string]string{
		"12":                 "144",
		"-3":                 "9",
		"0.1":                "0.01",
		"1.2345678901234567": "1.52415787532388345526596755677489",
		"100000000000000000": "10000000000000000000000000000000000",
		"-0.000000000000001": "0.000000000000000000000000000001",
	}
	for in, want := range cases {
		got, err := SquareDecimalString(in)
		if err != nil || got != want {
			t.Fatalf("SquareDecimalString(%q) = %q, %v; want %q", in, got, err, want)
		}
	}
	if _, err := SquareDecimalString("NaN"); err == nil {
		t.Fatal("expected error for NaN")
	}
}

func TestHourOfWeekIndexMondayMidnightIsZero(t *testing.T) {
	if got := HourOfWeekIndex(time.Date(2026, 11, 30, 0, 0, 0, 0, time.UTC)); got != 0 {
		t.Fatalf("Monday 00:00 = %d", got)
	}
	if got := HourOfWeekIndex(time.Date(2026, 12, 6, 23, 0, 0, 0, time.UTC)); got != 167 {
		t.Fatalf("Sunday 23:00 = %d", got)
	}
}
