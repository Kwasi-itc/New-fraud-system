package platform

import (
	"context"
	"log/slog"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

const (
	clientProofExchangeTimeout = 10 * time.Second
	clientProofCleanupInterval = 15 * time.Second
	clientProofCleanupBatch    = 1000
	clientProofCleanupBatches  = 8
)

func consumeClientProof(ctx context.Context, tx pgx.Tx, client uuid.UUID, proofID string, expiresAt time.Time) error {
	var denial string
	err := tx.QueryRow(ctx, `WITH written AS (
		INSERT INTO identity.client_proof_receipts (client_id, proof_digest, expires_at)
		SELECT $1, $2, $3::timestamptz WHERE $3::timestamptz > clock_timestamp()
		ON CONFLICT (client_id, proof_digest) DO NOTHING
		RETURNING 1
	)
	SELECT CASE WHEN EXISTS (SELECT 1 FROM written) THEN ''
	            WHEN $3::timestamptz <= clock_timestamp() THEN $4::text
	            ELSE $5::text END`, client, digest(proofID), expiresAt, denyAssertionExpired, denyAssertionReplayed).Scan(&denial)
	if err != nil {
		return err
	}
	if denial != "" {
		return denyClientProof(denial)
	}
	return nil
}

func (s Store) pruneClientProofReceipts(ctx context.Context) (int64, error) {
	// Retain expired receipts for longer than the maximum exchange duration so
	// cleanup cannot race an exchange that started immediately before expiry.
	// The locking subquery supplies physical row IDs to the delete. This
	// avoids planning a join against the full receipt table for each batch.
	tag, err := s.DB.Exec(ctx, `DELETE FROM identity.client_proof_receipts
	WHERE ctid = ANY (ARRAY (
		SELECT ctid FROM identity.client_proof_receipts
		WHERE expires_at < statement_timestamp() - interval '1 minute'
		ORDER BY expires_at, client_id, proof_digest
		LIMIT $1 FOR UPDATE SKIP LOCKED
	))`, clientProofCleanupBatch)
	return tag.RowsAffected(), err
}

func (s Store) RunClientProofCleanup(ctx context.Context, logger *slog.Logger) {
	ticker := time.NewTicker(clientProofCleanupInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			pass, cancel := context.WithTimeout(ctx, 5*time.Second)
			for i := 0; i < clientProofCleanupBatches; i++ {
				count, err := s.pruneClientProofReceipts(pass)
				if err != nil && ctx.Err() == nil {
					logger.Warn("client proof receipt cleanup failed", "error", err)
				}
				if err != nil || count < clientProofCleanupBatch {
					break
				}
			}
			cancel()
		}
	}
}
