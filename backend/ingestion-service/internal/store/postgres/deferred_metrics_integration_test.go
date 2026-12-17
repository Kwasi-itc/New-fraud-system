package postgres

import (
	"context"
	"testing"
	"time"
)

func TestDeferredMetricsWindow(t *testing.T) {
	ctx := context.Background()
	pool := contractTestDB(t, true)
	now := time.Date(2026, 12, 16, 18, 0, 0, 0, time.UTC)
	_, err := pool.Exec(ctx, `INSERT INTO core_ingestion.deferred_ingests
 (id,tenant_id,object_type,mode,status,attempt_count,requested_at,started_at,completed_at)
 SELECT gen_random_uuid(),gen_random_uuid(),'payments','create',s,attempts,$1::timestamptz-interval '10 minutes',
 $1::timestamptz-age,$1::timestamptz-age
 FROM (VALUES ('completed',2,interval '5 minutes'),('completed',2,interval '5 minutes 1 second'),
 ('failed',1,interval '1 minute'),('queued',0,null)) AS v(s,attempts,age)`, now)
	if err != nil {
		t.Fatal(err)
	}
	m, err := NewDeferredIngestRepository(pool).MetricsSnapshot(ctx, now)
	if err != nil {
		t.Fatal(err)
	}
	if m.CompletedCount != 2 || m.RecentSuccessCount != 1 || m.RecentFailureCount != 1 || m.RecentRetryCount != 1 || m.QueuedCount != 1 || m.OldestQueuedAgeSeconds != 600 {
		t.Fatalf("window: %+v", m)
	}
}
