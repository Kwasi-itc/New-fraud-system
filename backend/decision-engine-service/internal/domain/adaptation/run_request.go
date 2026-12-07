package adaptation

import "time"

// RunRequestCommand selects evidence time, never an execution schedule.
type RunRequestCommand struct {
	WindowStart *time.Time `json:"window_start,omitempty"`
	WindowEnd   *time.Time `json:"window_end,omitempty"`
}

func (c RunRequestCommand) Validate(now time.Time) error {
	if c.WindowStart == nil && c.WindowEnd == nil {
		return nil
	}
	if c.WindowStart == nil || c.WindowEnd == nil {
		return Invalid("Provide both window_start and window_end.")
	}
	start, end := c.WindowStart.UTC(), c.WindowEnd.UTC()
	if !start.Equal(start.Truncate(time.Minute)) || !end.Equal(end.Truncate(time.Minute)) {
		return Invalid("Review boundaries must use whole-minute UTC precision.")
	}
	if end.Sub(start) < time.Minute || end.Sub(start) > 24*time.Hour {
		return Invalid("Select a review range between 1 minute and 24 hours.")
	}
	if end.After(now.UTC().Truncate(time.Minute)) {
		return Invalid("Review ranges cannot include future or incomplete minutes.")
	}
	return nil
}

func (c RunRequestCommand) Equal(other RunRequestCommand) bool {
	equal := func(a, b *time.Time) bool {
		return a == nil && b == nil || a != nil && b != nil && a.Equal(*b)
	}
	return equal(c.WindowStart, other.WindowStart) && equal(c.WindowEnd, other.WindowEnd)
}
