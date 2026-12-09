ALTER TABLE core.custom_list_entries
  DROP COLUMN IF EXISTS expires_at;

DROP TABLE IF EXISTS core.risk_signals;
