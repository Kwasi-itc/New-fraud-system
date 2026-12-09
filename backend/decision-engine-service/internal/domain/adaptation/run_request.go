package adaptation

import (
	"strings"
	"time"
)

// Run request modes. A review analyses recent decision history; a setup
// suggests statistical definitions, a feature set and a starter scenario for
// a tenant from its data model and an optional bounded sample.
const (
	ModeReview = "review"
	ModeSetup  = "setup"
)

// MaxSetupDescriptionBytes bounds the administrator's free-text business
// description sent to the model as untrusted evidence.
const MaxSetupDescriptionBytes = 4000

// RunRequestCommand selects evidence time, never an execution schedule.
type RunRequestCommand struct {
	Mode        string     `json:"mode,omitempty"`
	Description string     `json:"description,omitempty"`
	WindowStart *time.Time `json:"window_start,omitempty"`
	WindowEnd   *time.Time `json:"window_end,omitempty"`
}

// Normalize applies the default mode and trims the description.
func (c RunRequestCommand) Normalize() RunRequestCommand {
	if c.Mode == "" {
		c.Mode = ModeReview
	}
	c.Description = strings.TrimSpace(c.Description)
	return c
}

func (c RunRequestCommand) Validate(now time.Time) error {
	c = c.Normalize()
	switch c.Mode {
	case ModeReview:
		if c.Description != "" {
			return Invalid("A description is accepted only for setup suggestions.")
		}
	case ModeSetup:
		if c.WindowStart != nil || c.WindowEnd != nil {
			return Invalid("Setup suggestions do not accept a review range.")
		}
		if len(c.Description) > MaxSetupDescriptionBytes {
			return Invalid("The business description must be at most 4000 bytes.")
		}
		return nil
	default:
		return Invalid("Mode must be review or setup.")
	}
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

// Equal compares the normalized intent, used for idempotent replay.
func (c RunRequestCommand) Equal(other RunRequestCommand) bool {
	c, other = c.Normalize(), other.Normalize()
	equal := func(a, b *time.Time) bool {
		return a == nil && b == nil || a != nil && b != nil && a.Equal(*b)
	}
	return c.Mode == other.Mode && c.Description == other.Description &&
		equal(c.WindowStart, other.WindowStart) && equal(c.WindowEnd, other.WindowEnd)
}
