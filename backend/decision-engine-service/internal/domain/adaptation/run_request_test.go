package adaptation

import (
	"strings"
	"testing"
	"time"
)

func TestRequestedReviewWindowValidation(t *testing.T) {
	now := time.Date(2026, 12, 1, 10, 31, 0, 0, time.UTC)
	end := now.Truncate(time.Hour)
	stamp := func(value time.Time) *time.Time { return &value }
	w := func(start, end *time.Time) RunRequestCommand {
		return RunRequestCommand{WindowStart: start, WindowEnd: end}
	}
	for _, tc := range []struct {
		name    string
		command RunRequestCommand
		valid   bool
	}{
		{"default", RunRequestCommand{}, true},
		{"one hour", w(stamp(end.Add(-time.Hour)), &end), true},
		{"full day", w(stamp(end.Add(-24*time.Hour)), &end), true},
		{"missing start", RunRequestCommand{WindowEnd: &end}, false},
		{"missing end", RunRequestCommand{WindowStart: &end}, false},
		{"empty", w(&end, &end), false},
		{"reversed", w(&end, stamp(end.Add(-time.Hour))), false},
		{"too long", w(stamp(end.Add(-25*time.Hour)), &end), false},
		{"partial hour", w(stamp(end.Add(-90*time.Minute)), &end), false},
		{"subsecond", w(stamp(end.Add(-time.Hour+time.Nanosecond)), &end), false},
		{"setup", RunRequestCommand{Mode: ModeSetup, Description: "Payments marketplace"}, true},
		{"setup with window", RunRequestCommand{Mode: ModeSetup, WindowStart: stamp(end.Add(-time.Hour)), WindowEnd: &end}, false},
		{"setup description too long", RunRequestCommand{Mode: ModeSetup, Description: strings.Repeat("x", MaxSetupDescriptionBytes+1)}, false},
		{"review with description", RunRequestCommand{Description: "x"}, false},
		{"unknown mode", RunRequestCommand{Mode: "train"}, false},
		{"current hour", w(&end, stamp(end.Add(time.Hour))), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := tc.command.Validate(now); (err == nil) != tc.valid {
				t.Fatalf("valid=%v, error=%v", tc.valid, err)
			}
		})
	}
	start := end.Add(-time.Hour)
	offsetStart := start.In(time.FixedZone("fixture", 2*3600))
	if !(w(&start, &end)).Equal(w(&offsetStart, &end)) {
		t.Fatal("equivalent timestamp offsets changed idempotency identity")
	}
	if !(RunRequestCommand{}).Equal(RunRequestCommand{Mode: ModeReview}) || (RunRequestCommand{Mode: ModeSetup}).Equal(RunRequestCommand{}) ||
		!(RunRequestCommand{Mode: ModeSetup, Description: " a "}).Equal(RunRequestCommand{Mode: ModeSetup, Description: "a"}) ||
		(RunRequestCommand{Mode: ModeSetup, Description: "a"}).Equal(RunRequestCommand{Mode: ModeSetup, Description: "b"}) {
		t.Fatal("mode or description changed idempotency identity incorrectly")
	}
}
