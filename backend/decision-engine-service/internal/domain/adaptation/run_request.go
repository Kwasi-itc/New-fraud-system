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
	if !start.Equal(start.Truncate(time.Hour)) || !end.Equal(end.Truncate(time.Hour)) {
		return Invalid("Review boundaries must be exact UTC hours.")
	}
	if !end.After(start) || end.Sub(start) > 24*time.Hour {
		return Invalid("Select a review range between 1 and 24 hours.")
	}
	if end.After(now.UTC().Truncate(time.Hour)) {
		return Invalid("Review ranges cannot include future or incomplete hours.")
	}
	return nil
}

func (c RunRequestCommand) Equal(other RunRequestCommand) bool {
	equal := func(a, b *time.Time) bool {
		return a == nil && b == nil || a != nil && b != nil && a.Equal(*b)
	}
	return equal(c.WindowStart, other.WindowStart) && equal(c.WindowEnd, other.WindowEnd)
}
