package adaptation

import (
	"testing"
	"time"
)

func TestRequestedReviewWindowValidation(t *testing.T) {
	now := time.Date(2026, 12, 1, 10, 31, 0, 0, time.UTC)
	end := now.Truncate(time.Hour)
	stamp := func(value time.Time) *time.Time { return &value }
	for _, tc := range []struct {
		name    string
		command RunRequestCommand
		valid   bool
	}{
		{"default", RunRequestCommand{}, true},
		{"one hour", RunRequestCommand{stamp(end.Add(-time.Hour)), &end}, true},
		{"full day", RunRequestCommand{stamp(end.Add(-24 * time.Hour)), &end}, true},
		{"missing start", RunRequestCommand{WindowEnd: &end}, false},
		{"missing end", RunRequestCommand{WindowStart: &end}, false},
		{"empty", RunRequestCommand{&end, &end}, false},
		{"reversed", RunRequestCommand{&end, stamp(end.Add(-time.Hour))}, false},
		{"too long", RunRequestCommand{stamp(end.Add(-25 * time.Hour)), &end}, false},
		{"partial hour", RunRequestCommand{stamp(end.Add(-90 * time.Minute)), &end}, false},
		{"subsecond", RunRequestCommand{stamp(end.Add(-time.Hour + time.Nanosecond)), &end}, false},
		{"current hour", RunRequestCommand{&end, stamp(end.Add(time.Hour))}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := tc.command.Validate(now); (err == nil) != tc.valid {
				t.Fatalf("valid=%v, error=%v", tc.valid, err)
			}
		})
	}
	start := end.Add(-time.Hour)
	offsetStart := start.In(time.FixedZone("fixture", 2*3600))
	if !(RunRequestCommand{&start, &end}).Equal(RunRequestCommand{&offsetStart, &end}) {
		t.Fatal("equivalent timestamp offsets changed idempotency identity")
	}
}
