package main

import (
	"context"
	"fmt"
	"strconv"
	"time"

	"github.com/riverqueue/river"
	"github.com/riverqueue/river/rivertype"
)

// River limits individual queues independently. Share a per-process ceiling
// across all queues, including maintenance and future periodic jobs. EC2
// validates the sum of these ceilings against the deployment's job budget.
func activeJobLimit(raw string, pool int) (int, error) {
	if raw == "" {
		return max(1, pool-2), nil
	}
	n, err := strconv.Atoi(raw)
	if err != nil || n < 1 || n > pool-2 {
		return 0, fmt.Errorf("WORKER_ACTIVE_JOB_LIMIT must be positive and leave two of %d connections for River", pool)
	}
	return n, nil
}

type jobGate struct {
	river.MiddlewareDefaults
	slots chan struct{}
}

func newJobGate(limit int) *jobGate {
	return &jobGate{slots: make(chan struct{}, limit)}
}

func (g *jobGate) Work(ctx context.Context, _ *rivertype.JobRow, next func(context.Context) error) error {
	// Return unstarted work to River without spending a retry. No connection
	// or database lock is held while waiting for capacity.
	select {
	case g.slots <- struct{}{}:
		defer func() { <-g.slots }()
		if ctx.Err() == nil {
			return next(ctx)
		}
	case <-ctx.Done():
	default:
	}
	return river.JobSnooze(time.Second)
}
