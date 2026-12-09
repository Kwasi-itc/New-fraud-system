-- Identity-owned v8: keep the provider ID token of each browser session so
-- sign-out can end the identity-provider session (OIDC RP-initiated logout
-- id_token_hint). Nullable without default: a catalogue-only change, no rewrite.
-- The value is cleared when sign-out consumes it and is never returned by APIs.
ALTER TABLE identity.sessions ADD COLUMN IF NOT EXISTS provider_id_token text;

INSERT INTO identity.schema_migrations(version) VALUES(8) ON CONFLICT DO NOTHING;
