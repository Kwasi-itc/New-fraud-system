package riverjobs

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/riverqueue/river"
	"github.com/riverqueue/river/rivertype"
)

type backfillRunnerStub struct {
	done bool
	err  error
	args [2]int
}

func (s *backfillRunnerStub) Run(_ context.Context, _, _ string, attempt, maxAttempts int) (bool, error) {
	s.args = [2]int{attempt, maxAttempts}
	return s.done, s.err
}

func TestTrainingExclusionBackfillWorkerSnoozesUntilDone(t *testing.T) {
	job := &river.Job[TrainingExclusionBackfillArgs]{JobRow: &rivertype.JobRow{Attempt: 2, MaxAttempts: 10}, Args: TrainingExclusionBackfillArgs{TenantID: "t", BackfillID: "b"}}
	stub := &backfillRunnerStub{}
	w := NewTrainingExclusionBackfillWorker(stub, 0, time.Minute)
	err := w.Work(context.Background(), job)
	var snooze *river.JobSnoozeError
	if !errors.As(err, &snooze) || snooze.Duration != time.Second || stub.args != [2]int{2, 10} {
		t.Fatalf("not done: %v %v", err, stub.args)
	}
	stub.done = true
	if err := w.Work(context.Background(), job); err != nil {
		t.Fatalf("done: %v", err)
	}
	stub.done, stub.err = false, errors.New("boom")
	if err := w.Work(context.Background(), job); err == nil || errors.As(err, &snooze) {
		t.Fatalf("failure: %v", err)
	}
}
