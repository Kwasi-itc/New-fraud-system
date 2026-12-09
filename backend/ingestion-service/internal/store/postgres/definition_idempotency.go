package postgres

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"
)

// Idempotent creation of profiles and seen-value sets.
//
// A create carrying an Idempotency-Key claims the key for its tenant and
// endpoint scope in the same transaction that creates the definition, under
// a transaction-scoped advisory lock on (tenant, scope, key): concurrent
// requests with the same key serialise, and exactly one of them creates.
// The created value is stored as JSON and returned to identical retries; a
// retry with a different request is rejected with
// ErrDefinitionIdempotencyKeyReused. Keys expire after
// DefinitionIdempotencyRetention: an expired key is treated as absent, and
// every claim deletes up to definitionIdempotencyPruneBatch expired keys
// (any tenant), so expired keys never accumulate faster than they are
// removed.

const (
	// DefinitionIdempotencyScopeProfile and DefinitionIdempotencyScopeSeenValueSet
	// are the endpoint scopes of core_ingestion.definition_create_idempotency.
	DefinitionIdempotencyScopeProfile      = "profile"
	DefinitionIdempotencyScopeSeenValueSet = "seen_value_set"

	// DefinitionIdempotencyRetention is how long a key is honoured.
	DefinitionIdempotencyRetention = 7 * 24 * time.Hour
	// MaxDefinitionIdempotencyKeyLength bounds Idempotency-Key.
	MaxDefinitionIdempotencyKeyLength = 255

	definitionIdempotencyPruneBatch = 100
)

// ErrDefinitionIdempotencyKeyReused is returned when an Idempotency-Key is
// reused with a different request.
var ErrDefinitionIdempotencyKeyReused = errors.New("idempotency key was reused with a different request")

// DefinitionIdempotency is a create's claim on an Idempotency-Key.
type DefinitionIdempotency struct {
	Scope       string
	Key         string
	RequestHash string
}

// DefinitionIdempotentReplay is returned (as an error) by a create whose key
// was already claimed by an identical request: Response is the stored
// created value.
type DefinitionIdempotentReplay struct {
	Response json.RawMessage
}

func (r *DefinitionIdempotentReplay) Error() string { return "idempotent replay" }

// DefinitionRequestHash returns the SHA-256 of the scope and the request's
// canonical JSON encoding (struct field order; absent and null optional
// fields encode identically).
func DefinitionRequestHash(scope string, request any) (string, error) {
	raw, err := json.Marshal(request)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(append([]byte(scope+"\x00"), raw...))
	return hex.EncodeToString(sum[:]), nil
}

const definitionIdempotencyLookupSQL = `
	SELECT request_hash, response FROM core_ingestion.definition_create_idempotency
	WHERE tenant_id = $1 AND scope = $2 AND key = $3 AND created_at >= $4`

// LookupDefinitionIdempotency checks a key outside any transaction (the
// handler's fast path before validation). It returns
// *DefinitionIdempotentReplay, ErrDefinitionIdempotencyKeyReused, or nil when
// the key is unclaimed (the create's transaction checks again under lock).
func LookupDefinitionIdempotency(ctx context.Context, q txExecutor, tenantID string, claim DefinitionIdempotency, now time.Time) error {
	return checkDefinitionIdempotency(ctx, q, tenantID, claim, now)
}

func checkDefinitionIdempotency(ctx context.Context, q txExecutor, tenantID string, claim DefinitionIdempotency, now time.Time) error {
	var hash string
	var response []byte
	err := q.QueryRow(ctx, definitionIdempotencyLookupSQL, tenantID, claim.Scope, claim.Key, now.Add(-DefinitionIdempotencyRetention)).Scan(&hash, &response)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	if hash != claim.RequestHash {
		return ErrDefinitionIdempotencyKeyReused
	}
	return &DefinitionIdempotentReplay{Response: response}
}

// beginDefinitionIdempotencyTx locks the key for the transaction and checks
// it again. It must run before the create's other locks (lock order: key,
// then table).
func beginDefinitionIdempotencyTx(ctx context.Context, tx pgx.Tx, tenantID string, claim *DefinitionIdempotency, now time.Time) error {
	if claim == nil {
		return nil
	}
	if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtext('definition_create_idempotency:' || $1::text || ':' || $2::text || ':' || $3::text))`,
		tenantID, claim.Scope, claim.Key); err != nil {
		return err
	}
	return checkDefinitionIdempotency(ctx, tx, tenantID, *claim, now)
}

// definitionIdempotencyPruneSQL deletes up to $2 keys that expired before
// $1, oldest first, skipping rows another claim is pruning. The victims are
// collected by an InitPlan as a ctid array (the rows are locked FOR UPDATE,
// so their ctids cannot change before the delete), which gives a Tid Scan
// whatever the table size; a key-tuple IN (...) let the planner choose a
// hash semi join over the whole table.
const definitionIdempotencyPruneSQL = `
	DELETE FROM core_ingestion.definition_create_idempotency
	WHERE ctid = ANY(ARRAY(
		SELECT ctid FROM core_ingestion.definition_create_idempotency
		WHERE created_at < $1
		ORDER BY created_at
		LIMIT $2
		FOR UPDATE SKIP LOCKED))`

// recordDefinitionIdempotencyTx stores the created value under the key
// (replacing an expired row) and prunes expired keys.
func recordDefinitionIdempotencyTx(ctx context.Context, tx pgx.Tx, tenantID string, claim *DefinitionIdempotency, created any, now time.Time) error {
	if claim == nil {
		return nil
	}
	response, err := json.Marshal(created)
	if err != nil {
		return err
	}
	cutoff := now.Add(-DefinitionIdempotencyRetention)
	if _, err := tx.Exec(ctx, `
		INSERT INTO core_ingestion.definition_create_idempotency (tenant_id, scope, key, request_hash, response, created_at)
		VALUES ($1, $2, $3, $4, $5, $6)
		ON CONFLICT (tenant_id, scope, key) DO UPDATE
		SET request_hash = EXCLUDED.request_hash, response = EXCLUDED.response, created_at = EXCLUDED.created_at
		WHERE core_ingestion.definition_create_idempotency.created_at < $7`,
		tenantID, claim.Scope, claim.Key, claim.RequestHash, response, now, cutoff); err != nil {
		return err
	}
	_, err = tx.Exec(ctx, definitionIdempotencyPruneSQL, cutoff, definitionIdempotencyPruneBatch)
	return err
}

// LookupIdempotency is LookupDefinitionIdempotency on the repository's pool.
func (r ProfileRepository) LookupIdempotency(ctx context.Context, tenantID string, claim DefinitionIdempotency) error {
	return LookupDefinitionIdempotency(ctx, r.pool, tenantID, claim, time.Now().UTC())
}

// LookupIdempotency is LookupDefinitionIdempotency on the repository's pool.
func (r SeenValueRepository) LookupIdempotency(ctx context.Context, tenantID string, claim DefinitionIdempotency) error {
	return LookupDefinitionIdempotency(ctx, r.pool, tenantID, claim, time.Now().UTC())
}
