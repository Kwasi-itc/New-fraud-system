-- Keep the subject/expiry index for grouped scores. Presence reads need
-- signal_name in the search key, including when there is no matching row.
CREATE INDEX CONCURRENTLY risk_signals_presence_idx
  ON core.risk_signals (tenant_id, subject_type, subject_value, signal_name, expires_at);
