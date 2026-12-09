package riverjobs

import (
	"fmt"
	"time"
)

// RescueStuckJobsAfter is the River rescue threshold of every ingestion River
// client (set by NewClient). River's leader moves a job that has been
// `running` for longer than this back to `retryable`, even if the original
// executor is still working on it. Every worker's Timeout must therefore be
// shorter, with margin, so that River cancels a slow job's context (and the
// job fails or finishes) before it can be rescued and started a second time.
//
// Trade-off: a job whose worker process crashed is retried only after this
// threshold (River's default is 1h). Periodic jobs do not depend on rescue
// (the next tick inserts a new job); one-shot upload-log and deferred-ingest
// jobs do.
const RescueStuckJobsAfter = 90 * time.Minute

// rescueMargin is the minimum gap between any worker Timeout and
// RescueStuckJobsAfter: time for a cancelled job to unwind (roll back, release
// its advisory lock) and for River to record the outcome.
const rescueMargin = 15 * time.Minute

// workerTimeouts is the single source of every ingestion worker's Timeout,
// keyed by job kind. Work methods are bounded well below these (see each
// worker); the timeout is the backstop. TestWorkerTimeoutsBelowRescueThreshold
// fails if a kind is missing or a timeout leaves less than rescueMargin
// before RescueStuckJobsAfter.
var workerTimeouts = map[string]time.Duration{
	UploadLogJobKind:      5 * time.Minute,
	DeferredIngestJobKind: 5 * time.Minute,

	RollupApplyJobKind:     5 * time.Minute,
	RollupApplyPassJobKind: 5 * time.Minute,
	// A backfill pass starts no new chunk after rollupBackfillPassBudget
	// (5m); a chunk of 5,000 records takes well under a second, and each of
	// its statements is capped by
	// storepostgres.DefaultRollupBackfillChunkStatementTimeout (2m). The run
	// resumes in the next pass (README "Backfill").
	RollupBackfillPassJobKind:       30 * time.Minute,
	RollupReconcileJobKind:          30 * time.Minute,
	RollupRetentionJobKind:          time.Hour,
	ProfileRefreshJobKind:           time.Hour,
	ProfileUrgentRefreshJobKind:     5 * time.Minute,
	TrainingExclusionConsumeJobKind: 30 * time.Minute,
	SeenValueMarkerBackfillJobKind:  10 * time.Minute,
}

// workerTimeout returns the registered Timeout of a job kind. It panics on an
// unregistered kind, which TestWorkerTimeoutsBelowRescueThreshold prevents.
func workerTimeout(kind string) time.Duration {
	d, ok := workerTimeouts[kind]
	if !ok {
		panic(fmt.Sprintf("riverjobs: no timeout registered for job kind %q", kind))
	}
	return d
}

// longestWorkerTimeout is the largest registered worker Timeout.
func longestWorkerTimeout() time.Duration {
	var longest time.Duration
	for _, d := range workerTimeouts {
		if d > longest {
			longest = d
		}
	}
	return longest
}
