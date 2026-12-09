// outbox is an operator tool using the database role's privileges, never a user
// authentication substitute. It exposes delivery metadata, not evidence payloads.
//
// Lanes:
//
//	-lane case            generic case outbox (OUTBOX_PUBLISHER_URL); default
//	-lane training-state  decision-engine training-state callbacks
//	                      (TRAINING_STATE_CONTRACT.md)
package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"time"

	store "github.com/Kwasi-itc/New-fraud-system/backend/case-manager-service/internal/store/postgres"
	"github.com/google/uuid"
)

func run() error {
	tenantArg := flag.String("tenant", "", "required tenant UUID")
	laneArg := flag.String("lane", "case", "delivery lane: case or training-state")
	replayArg := flag.String("replay", "", "failed/delivered event UUID to replay with its original identity")
	statusArg := flag.String("status", "failed", "delivery status: failed, pending, delivering or delivered")
	replayFailedArg := flag.Int("replay-failed", 0, "training-state lane: re-queue up to N failed events for the tenant, oldest first")
	backfillArg := flag.Bool("backfill", false, "training-state lane: emit snapshot events for existing links that never produced one")
	backfillBatch := flag.Int("backfill-batch", 100, "training-state backfill: cases per transaction (1..500)")
	flag.Parse()
	switch *statusArg {
	case "failed", "pending", "delivering", "delivered":
	default:
		return fmt.Errorf("invalid -status")
	}
	if *laneArg != "case" && *laneArg != "training-state" {
		return fmt.Errorf("invalid -lane")
	}
	if *laneArg == "case" && (*replayFailedArg != 0 || *backfillArg) {
		return fmt.Errorf("-replay-failed and -backfill require -lane training-state")
	}
	tenant, err := uuid.Parse(*tenantArg)
	if err != nil || tenant == uuid.Nil {
		return fmt.Errorf("valid -tenant required")
	}
	timeout := 15 * time.Second
	if *backfillArg {
		timeout = 30 * time.Minute
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	if os.Getenv("DATABASE_URL") == "" {
		return fmt.Errorf("DATABASE_URL is required")
	}
	db, err := store.NewPool(ctx, os.Getenv("DATABASE_URL"))
	if err != nil {
		return err
	}
	defer db.Close()
	out := json.NewEncoder(os.Stdout)
	if *laneArg == "training-state" {
		training := store.TrainingStateStore{DB: db}
		switch {
		case *replayArg != "":
			id, err := uuid.Parse(*replayArg)
			if err != nil || id == uuid.Nil {
				return fmt.Errorf("valid -replay event ID required")
			}
			if err := training.Replay(ctx, tenant, id); err != nil {
				return err
			}
			return out.Encode(map[string]any{"lane": "training-state", "event_id": id, "status": "pending"})
		case *replayFailedArg != 0:
			n, err := training.ReplayFailed(ctx, tenant, *replayFailedArg)
			if err != nil {
				return err
			}
			return out.Encode(map[string]any{"lane": "training-state", "replayed": n})
		case *backfillArg:
			cursor, total := uuid.Nil, 0
			for {
				next, written, err := training.Backfill(ctx, tenant, cursor, *backfillBatch)
				if err != nil {
					return err
				}
				total += written
				if next == nil {
					return out.Encode(map[string]any{"lane": "training-state", "backfilled": total})
				}
				cursor = *next
			}
		}
		rows, err := training.List(ctx, tenant, *statusArg)
		if err != nil {
			return err
		}
		for _, row := range rows {
			if err := out.Encode(row); err != nil {
				return err
			}
		}
		return nil
	}
	if *replayArg != "" {
		id, err := uuid.Parse(*replayArg)
		if err != nil || id == uuid.Nil {
			return fmt.Errorf("valid -replay event ID required")
		}
		if err := (store.Maintenance{DB: db}).Replay(ctx, tenant, id); err != nil {
			return err
		}
		return out.Encode(map[string]any{"event_id": id, "status": "pending"})
	}
	rows, err := db.Query(ctx, `SELECT jsonb_build_object('id',id,'event_type',event_type,'status',status,'attempts',attempts,'next_attempt_at',next_attempt_at,'lease_until',lease_until,'last_error',last_error,'created_at',created_at) FROM case_manager.outbox_events WHERE tenant_id=$1 AND status=$2 ORDER BY created_at,id LIMIT 100`, tenant, *statusArg)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var data json.RawMessage
		if err := rows.Scan(&data); err != nil {
			return err
		}
		if err := out.Encode(data); err != nil {
			return err
		}
	}
	return rows.Err()
}
func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
