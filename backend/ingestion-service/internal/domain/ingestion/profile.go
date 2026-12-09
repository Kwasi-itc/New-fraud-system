package ingestion

import (
	"fmt"
	"math/big"
	"sort"
	"strings"
	"time"
)

type ProfileScope string

const (
	ProfileScopeEntity    ProfileScope = "entity"
	ProfileScopePeerGroup ProfileScope = "peer_group"
)

// Profile defaults (plan §1). Each is overridable per profile definition.
const (
	DefaultProfileValueWindowDays  = 90
	DefaultProfileHourlyWindowDays = 30
	DefaultProfileCapQuantile      = 0.999
	DefaultProfileMinSamples       = 30
	MaxProfileWindowDays           = 90
	HoursPerWeek                   = 168
)

// ProfileDefinition holds profile settings for one profile-purpose rollup
// definition. A peer-group profile is a second rollup definition grouped by the
// segment field, linked through EntityDefinitionID.
type ProfileDefinition struct {
	TenantID           string       `json:"tenant_id"`
	DefinitionID       string       `json:"definition_id"`
	Name               string       `json:"name"`
	Scope              ProfileScope `json:"scope"`
	EntityDefinitionID *string      `json:"entity_definition_id,omitempty"`
	SegmentField       string       `json:"segment_field,omitempty"`
	ValueWindowDays    int          `json:"value_window_days"`
	HourlyWindowDays   int          `json:"hourly_window_days"`
	CapQuantile        float64      `json:"cap_quantile"`
	MinSamples         int          `json:"min_samples"`
	LastRefreshedAt    *time.Time   `json:"last_refreshed_at,omitempty"`
	LastFullSweepAt    *time.Time   `json:"last_full_sweep_at,omitempty"`
	CreatedAt          time.Time    `json:"created_at"`
	UpdatedAt          time.Time    `json:"updated_at"`
}

func (d ProfileDefinition) Validate() error {
	if strings.TrimSpace(d.Name) == "" {
		return fmt.Errorf("name is required")
	}
	if d.ValueWindowDays < 1 || d.ValueWindowDays > MaxProfileWindowDays {
		return fmt.Errorf("value_window_days must be between 1 and %d", MaxProfileWindowDays)
	}
	if d.HourlyWindowDays < 1 || d.HourlyWindowDays > MaxProfileWindowDays {
		return fmt.Errorf("hourly_window_days must be between 1 and %d", MaxProfileWindowDays)
	}
	if !(d.CapQuantile > 0.5 && d.CapQuantile <= 1) {
		return fmt.Errorf("cap_quantile must be in (0.5, 1]")
	}
	if d.MinSamples < 1 {
		return fmt.Errorf("min_samples must be at least 1")
	}
	return nil
}

// ProfileDailyBucket is one applied 1-day rollup bucket.
type ProfileDailyBucket struct {
	BucketStart time.Time
	Rows        int64
	ValueCount  int64
	ValueSum    string
	ValueSumSq  string
}

// ProfileHourlyBucket is one applied 1-hour rollup bucket.
type ProfileHourlyBucket struct {
	BucketStart time.Time
	Rows        int64
	ValueSum    float64
}

// ProfileInput is everything needed to compute one entity profile. Buckets and
// histogram counts must already be restricted to the windows below.
type ProfileInput struct {
	Now              time.Time
	ValueWindowDays  int
	HourlyWindowDays int
	CapQuantile      float64
	HasValues        bool // false for lookup_count definitions (no value statistics)
	DailyBuckets     []ProfileDailyBucket
	HourlyBuckets    []ProfileHourlyBucket // hourly buckets within the value window
	Histogram        []HistogramBinCount
	FirstActivityAt  *time.Time
	LastActivityAt   *time.Time
}

// ProfileWindows returns the value window [start, now] (whole UTC days, the
// current day included) and the hourly window [start, end) of complete hours.
func ProfileWindows(now time.Time, valueWindowDays, hourlyWindowDays int) (valueStart, hourlyStart, hourlyEnd time.Time) {
	day := AlignRollupBucketUTC(now, RollupResolution1d)
	valueStart = day.Add(-time.Duration(valueWindowDays-1) * 24 * time.Hour)
	hourlyEnd = AlignRollupBucketUTC(now, RollupResolution1h)
	hourlyStart = hourlyEnd.Add(-time.Duration(hourlyWindowDays) * 24 * time.Hour)
	return valueStart, hourlyStart, hourlyEnd
}

// EntityProfile is one row of core_ingestion.entity_profiles.
type EntityProfile struct {
	TenantID       string
	DefinitionID   string
	EntityValue    string
	PartitionValue string
	RowCount       int64
	SampleCount    int64
	ValueMean      *float64
	ValueVariance  *float64
	ValueCap       *float64
	ValueP50       *float64
	ValueP95       *float64
	ValueP99       *float64
	// Finer anchors from the same histogram (winsorized at ValueCap like
	// ValueP50..ValueP99). ValueMin/ValueMax are the lowest/highest non-empty
	// bin representatives; ValueMax is not winsorized.
	ValueP01               *float64
	ValueP05               *float64
	ValueP10               *float64
	ValueP25               *float64
	ValueP75               *float64
	ValueP90               *float64
	ValueMin               *float64
	ValueMax               *float64
	RawValueMean           *float64
	RawValueVariance       *float64
	HourOfWeekCounts       []int64
	HourlyWindowHours      int
	HourlyCountP50         *float64
	HourlyCountP95         *float64
	HourlyCountP99         *float64
	HourlySumP50           *float64
	HourlySumP95           *float64
	HourlySumP99           *float64
	FirstActivityAt        *time.Time
	LastActivityAt         *time.Time
	ValueWindowStart       time.Time
	ValueWindowEnd         time.Time
	HistogramRelativeError float64
	ModelVersion           string
	ComputedAt             time.Time
}

// HourOfWeekIndex maps a UTC time to 0..167 with Monday 00:00 UTC = 0.
func HourOfWeekIndex(t time.Time) int {
	u := t.UTC()
	return ((int(u.Weekday())+6)%7)*24 + u.Hour()
}

// ComputeEntityProfile derives every profile statistic from applied rollup
// data. Value statistics come from the histogram (winsorized at the cap
// quantile) and, exactly, from the daily buckets (raw_*). The returned profile
// has identity fields unset.
func ComputeEntityProfile(in ProfileInput) (EntityProfile, error) {
	valueStart, hourlyStart, hourlyEnd := ProfileWindows(in.Now, in.ValueWindowDays, in.HourlyWindowDays)
	p := EntityProfile{
		HourOfWeekCounts:       make([]int64, HoursPerWeek),
		ValueWindowStart:       valueStart,
		ValueWindowEnd:         in.Now.UTC(),
		HistogramRelativeError: HistogramRelativeAccuracy,
		FirstActivityAt:        in.FirstActivityAt,
		LastActivityAt:         in.LastActivityAt,
		ComputedAt:             in.Now.UTC(),
	}

	sum := new(big.Rat)
	sumSq := new(big.Rat)
	for _, b := range in.DailyBuckets {
		p.RowCount += b.Rows
		p.SampleCount += b.ValueCount
		if !in.HasValues {
			continue
		}
		if err := addNumericString(sum, b.ValueSum); err != nil {
			return EntityProfile{}, err
		}
		if err := addNumericString(sumSq, b.ValueSumSq); err != nil {
			return EntityProfile{}, err
		}
	}
	if p.RowCount < 0 || p.SampleCount < 0 {
		return EntityProfile{}, fmt.Errorf("negative bucket totals (rows=%d, values=%d)", p.RowCount, p.SampleCount)
	}

	if in.HasValues && p.SampleCount > 0 {
		n := new(big.Rat).SetInt64(p.SampleCount)
		mean := new(big.Rat).Quo(sum, n)
		mf, _ := mean.Float64()
		p.RawValueMean = &mf
		if p.SampleCount >= 2 {
			// (sumSq - sum^2/n) / (n-1), exact in rationals.
			num := new(big.Rat).Sub(sumSq, new(big.Rat).Quo(new(big.Rat).Mul(sum, sum), n))
			v := new(big.Rat).Quo(num, new(big.Rat).SetInt64(p.SampleCount-1))
			vf, _ := v.Float64()
			p.RawValueVariance = &vf
		}

		hist, err := NewValueHistogram(in.Histogram)
		if err != nil {
			return EntityProfile{}, err
		}
		if hist.Total() != p.SampleCount {
			return EntityProfile{}, fmt.Errorf("histogram total %d does not match bucket value count %d", hist.Total(), p.SampleCount)
		}
		capped := in.CapQuantile < 1
		var capValue float64
		if capped {
			capValue, _ = hist.Quantile(in.CapQuantile)
			c := capValue
			p.ValueCap = &c
		}
		mean2, variance, _ := hist.WinsorizedMoments(capValue, capped)
		p.ValueMean = &mean2
		p.ValueVariance = variance
		quant := func(q float64) *float64 {
			v, _ := hist.Quantile(q)
			if capped && v > capValue {
				v = capValue
			}
			return &v
		}
		p.ValueP01, p.ValueP05, p.ValueP10, p.ValueP25 = quant(0.01), quant(0.05), quant(0.10), quant(0.25)
		p.ValueP50, p.ValueP75, p.ValueP90 = quant(0.50), quant(0.75), quant(0.90)
		p.ValueP95, p.ValueP99 = quant(0.95), quant(0.99)
		// Bucket rows carry no exact min/max, so both come from the histogram
		// (order statistics 0 and n-1, same relative error). The minimum is
		// never above the cap; the maximum is reported uncapped so consumers
		// can see how far the tail extends beyond value_cap.
		minValue, _ := hist.Quantile(0)
		maxValue, _ := hist.Quantile(1)
		p.ValueMin, p.ValueMax = &minValue, &maxValue
	}

	// Hour-of-week activity over the value window (UTC).
	for _, h := range in.HourlyBuckets {
		if h.BucketStart.Before(valueStart) {
			continue
		}
		p.HourOfWeekCounts[HourOfWeekIndex(h.BucketStart)] += h.Rows
	}

	// Hourly row-count and value-sum percentiles over complete hours, zero
	// hours included, starting no earlier than the entity's first activity.
	start := hourlyStart
	if in.FirstActivityAt != nil && in.FirstActivityAt.After(hourlyStart) {
		earliest := hourlyEnd
		for _, h := range in.HourlyBuckets {
			if h.Rows > 0 && !h.BucketStart.Before(hourlyStart) && h.BucketStart.Before(earliest) {
				earliest = h.BucketStart
			}
		}
		start = AlignRollupBucketUTC(earliest, RollupResolution1h)
	}
	hours := int(hourlyEnd.Sub(start) / time.Hour)
	if hours > 0 {
		counts := make([]float64, hours)
		sums := make([]float64, hours)
		for _, h := range in.HourlyBuckets {
			if h.BucketStart.Before(start) || !h.BucketStart.Before(hourlyEnd) {
				continue
			}
			idx := int(h.BucketStart.Sub(start) / time.Hour)
			counts[idx] += float64(h.Rows)
			sums[idx] += h.ValueSum
		}
		p.HourlyWindowHours = hours
		p.HourlyCountP50, p.HourlyCountP95, p.HourlyCountP99 = exactQuantiles(counts)
		if in.HasValues {
			p.HourlySumP50, p.HourlySumP95, p.HourlySumP99 = exactQuantiles(sums)
		}
	}
	return p, nil
}

// ExactQuantile returns order statistic QuantileRank(q, n) of values.
func ExactQuantile(values []float64, q float64) float64 {
	sorted := append([]float64(nil), values...)
	sort.Float64s(sorted)
	return sorted[QuantileRank(q, int64(len(sorted)))]
}

func exactQuantiles(values []float64) (*float64, *float64, *float64) {
	if len(values) == 0 {
		return nil, nil, nil
	}
	sorted := append([]float64(nil), values...)
	sort.Float64s(sorted)
	at := func(q float64) *float64 {
		v := sorted[QuantileRank(q, int64(len(sorted)))]
		return &v
	}
	return at(0.50), at(0.95), at(0.99)
}

func addNumericString(acc *big.Rat, s string) error {
	s = strings.TrimSpace(s)
	if s == "" {
		return nil
	}
	v, ok := new(big.Rat).SetString(s)
	if !ok {
		return fmt.Errorf("invalid numeric %q", s)
	}
	acc.Add(acc, v)
	return nil
}

// SquareDecimalString returns the exact square of a decimal string as produced
// by PostgreSQL numeric::text (no exponent), keeping every fractional digit.
func SquareDecimalString(s string) (string, error) {
	s = strings.TrimSpace(s)
	v, ok := new(big.Rat).SetString(s)
	if !ok {
		return "", fmt.Errorf("invalid numeric %q", s)
	}
	frac := 0
	if i := strings.IndexByte(s, '.'); i >= 0 {
		frac = len(s) - i - 1
	}
	sq := new(big.Rat).Mul(v, v)
	if frac == 0 {
		return sq.Num().String(), nil
	}
	return sq.FloatString(2 * frac), nil
}
