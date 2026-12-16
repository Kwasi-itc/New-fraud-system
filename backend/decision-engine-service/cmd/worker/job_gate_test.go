package main

import (
	"context"
	"errors"
	"testing"

	"github.com/riverqueue/river"
	"github.com/riverqueue/river/rivertype"
)

func TestSharedJobGate(t *testing.T) {
	for _, invalid := range []string{"0", "21", "bad"} {
		if _, err := activeJobLimit(invalid, 22); err == nil {
			t.Fatalf("accepted %q", invalid)
		}
	}
	if n, err := activeJobLimit("", 22); err != nil || n != 20 {
		t.Fatalf("default = %d, %v", n, err)
	}
	g := newJobGate(1)
	ctx := t.Context()
	blocked, release := make(chan struct{}), make(chan struct{})
	done := make(chan error, 1)
	failure := errors.New("handler error")
	go func() {
		done <- g.Work(ctx, &rivertype.JobRow{Queue: "backfill"}, func(context.Context) error {
			close(blocked)
			<-release
			return failure
		})
	}()
	<-blocked
	err := g.Work(ctx, &rivertype.JobRow{Queue: "dispatch"}, func(context.Context) error {
		t.Error("job crossed the shared limit")
		return nil
	})
	close(release)
	var snooze *river.JobSnoozeError
	if !errors.As(err, &snooze) || !errors.Is(<-done, failure) {
		t.Fatal("lost snooze or worker error", err)
	}
	if err := g.Work(ctx, nil, func(context.Context) error { return nil }); err != nil {
		t.Fatal("slot was not released", err)
	}
	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	if err := g.Work(cancelled, nil, func(context.Context) error {
		t.Fatal("started cancelled work")
		return nil
	}); !errors.As(err, &snooze) {
		t.Fatal("expected cancelled unstarted work to be snoozed", err)
	}
}
