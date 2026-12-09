-- Live dashboard decision rollup (README "Live dashboard"). Decision-engine
-- owned; additive.
--
--   * dashboard_decision_feed: a statement-level AFTER INSERT trigger on
--     core.decisions copies every new decision (id, tenant, scenario,
--     outcome, created_at) into the feed in the decision's own transaction,
--     so feed rows become visible exactly when the decision commits. It is
--     insert-only on the decision path: no shared row is updated, so
--     concurrent decisions never wait on each other.
--   * The worker job dashboard_rollup drains the feed (DELETE ... RETURNING,
--     FOR UPDATE SKIP LOCKED) in bounded batches and folds each batch into
--     per-minute counts: decisions by outcome, rule hits by (scenario, rule)
--     and anomaly-score bins. Every committed decision is counted exactly
--     once, however late it commits.
--   * The dashboard API reads only these per-minute tables (primary-key range
--     scans on tenant and minute) plus one index probe for the tenant's last
--     decision; it never scans core.decisions or core.rule_executions.
--   * dashboard_rollup_state (one row) records where the counts start
--     (coverage_from: decisions created before this migration are not
--     counted; there is no backfill) and when the feed was last drained.
--
-- The new tables are empty, so their indexes are built in this transaction.
-- CREATE TRIGGER on core.decisions takes a SHARE ROW EXCLUSIVE lock: it
-- blocks decision inserts only while this short DDL transaction runs.
-- lock_timeout bounds the wait for it.
BEGIN;
SET LOCAL lock_timeout = '5s';
SET LOCAL statement_timeout = '120s';

CREATE TABLE core.dashboard_decision_feed (
  decision_id UUID NOT NULL PRIMARY KEY,
  tenant_id UUID NOT NULL,
  scenario_id UUID NOT NULL,
  outcome TEXT NOT NULL,
  created_at TIMESTAMPTZ NOT NULL
);

-- Decisions per minute (UTC, aligned to the Unix epoch) and outcome.
CREATE TABLE core.dashboard_decision_minutes (
  tenant_id UUID NOT NULL,
  bucket_start TIMESTAMPTZ NOT NULL,
  outcome TEXT NOT NULL,
  decisions BIGINT NOT NULL CHECK (decisions >= 0),
  PRIMARY KEY (tenant_id, bucket_start, outcome)
);
-- Retention prune across tenants.
CREATE INDEX dashboard_decision_minutes_retention_idx ON core.dashboard_decision_minutes (bucket_start);

-- Rule hits per minute. rule_key is the rule's stable_rule_id (shared by the
-- rule's versions across scenario iterations) or, when it has none, its id.
-- rule_name is the name of the latest hit folded in.
CREATE TABLE core.dashboard_rule_hit_minutes (
  tenant_id UUID NOT NULL,
  bucket_start TIMESTAMPTZ NOT NULL,
  scenario_id UUID NOT NULL,
  rule_key TEXT NOT NULL,
  rule_name TEXT NOT NULL,
  hits BIGINT NOT NULL CHECK (hits >= 0),
  PRIMARY KEY (tenant_id, bucket_start, scenario_id, rule_key)
);
CREATE INDEX dashboard_rule_hit_minutes_retention_idx ON core.dashboard_rule_hit_minutes (bucket_start);

-- Decisions per minute by anomaly-score bin: bin b counts decisions whose
-- highest anomaly_score (core.decisions.anomaly_lineage models[].score,
-- 0-100) is in [10b, 10b+10), with 100 in bin 9. Decisions without a score
-- are not counted here.
CREATE TABLE core.dashboard_anomaly_minutes (
  tenant_id UUID NOT NULL,
  bucket_start TIMESTAMPTZ NOT NULL,
  bin SMALLINT NOT NULL CHECK (bin BETWEEN 0 AND 9),
  decisions BIGINT NOT NULL CHECK (decisions >= 0),
  PRIMARY KEY (tenant_id, bucket_start, bin)
);
CREATE INDEX dashboard_anomaly_minutes_retention_idx ON core.dashboard_anomaly_minutes (bucket_start);

CREATE TABLE core.dashboard_rollup_state (
  singleton BOOLEAN NOT NULL PRIMARY KEY DEFAULT true CHECK (singleton),
  -- Decisions created at or after coverage_from are counted.
  coverage_from TIMESTAMPTZ NOT NULL,
  -- Every decision committed before drained_through has been folded in
  -- (null: the feed has not been drained yet).
  drained_through TIMESTAMPTZ NULL,
  updated_at TIMESTAMPTZ NOT NULL
);
INSERT INTO core.dashboard_rollup_state (singleton, coverage_from, updated_at) VALUES (true, now(), now());

-- Statement-level: one INSERT ... SELECT per decision insert statement.
CREATE FUNCTION core.dashboard_decision_capture() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
  INSERT INTO core.dashboard_decision_feed (decision_id, tenant_id, scenario_id, outcome, created_at)
  SELECT n.id, n.tenant_id, n.scenario_id, n.outcome, n.created_at FROM new_decisions n;
  RETURN NULL;
END $$;

CREATE TRIGGER dashboard_decision_capture
  AFTER INSERT ON core.decisions
  REFERENCING NEW TABLE AS new_decisions
  FOR EACH STATEMENT EXECUTE FUNCTION core.dashboard_decision_capture();

COMMIT;
