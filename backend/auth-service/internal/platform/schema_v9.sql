-- Keep only a digest of the verified assertion ID. A client UUID is globally unique.
CREATE TABLE IF NOT EXISTS identity.client_proof_receipts (
    client_id uuid NOT NULL,
    proof_digest bytea NOT NULL CHECK (octet_length(proof_digest) = 32),
    expires_at timestamptz NOT NULL,
    PRIMARY KEY (client_id, proof_digest)
);

CREATE INDEX IF NOT EXISTS client_proof_receipts_expiry_idx
    ON identity.client_proof_receipts (expires_at, client_id, proof_digest);

INSERT INTO identity.schema_migrations(version) VALUES (9) ON CONFLICT DO NOTHING;
