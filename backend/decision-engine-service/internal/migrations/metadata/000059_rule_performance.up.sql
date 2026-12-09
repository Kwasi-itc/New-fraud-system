-- Rule performance from case outcomes (README "Rule performance").
--
-- Two decision-engine owned read models, both maintained off the decision path:
--
-- 1. core.rule_performance_hourly and core.rule_performance_anomaly_hourly:
--    per-hour execution counts per rule and per anomaly_score alias and score
--    band, folded by the worker job rule_performance_rollup from
--    core.decisions / core.rule_executions once an hour is older than the
--    configured lag. core.rule_performance_rollup_state holds the per-tenant
--    watermark (exclusive end of the last folded hour).
-- 2. core.case_decision_facts: immutable facts of a decision linked to a case
--    (scenario, decision time and outcome, the rules that hit, anomaly scores),
--    written by the case training-state receiver (POST
--    /internal/case-training-state) in the transaction that applies the event.
--    The decision's current case and outcome stay in
--    core.case_training_states (case-manager TRAINING_STATE_CONTRACT.md); the
--    read joins the two by primary key.
--
-- No object here reads another service's schema, so the migration has no
-- ordering dependency on case-manager. All tables are new: lock_timeout only
-- guards the catalog. The backfill reads case_training_states (one row per
-- decision ever linked to a case) and probes decisions/rule_executions by
-- primary key / rule_executions_decision_idx per row.
BEGIN;
SET LOCAL lock_timeout = '5s';
SET LOCAL statement_timeout = '5min';

-- Score bands of anomaly_score (0-100). Shared by the Go read model, the
-- rollup and the AI reviewer evidence so that every reader bands identically.
CREATE FUNCTION core.rule_performance_score_band(score numeric) RETURNS text
LANGUAGE sql IMMUTABLE PARALLEL SAFE AS $$
  SELECT CASE
    WHEN score IS NULL THEN 'no_score'
    WHEN score < 50 THEN '0_49'
    WHEN score < 70 THEN '50_69'
    WHEN score < 90 THEN '70_89'
    ELSE '90_100'
  END
$$;

CREATE TABLE core.rule_performance_rollup_state (
  tenant_id uuid PRIMARY KEY,
  -- First hour folded for the tenant (coverage start).
  covered_from timestamptz NOT NULL,
  -- Exclusive end of the last folded hour: every committed decision created
  -- before it is counted (subject to the lag, see README).
  rolled_up_to timestamptz NOT NULL,
  updated_at timestamptz NOT NULL,
  CONSTRAINT rule_performance_rollup_state_range_check CHECK (rolled_up_to >= covered_from),
  CONSTRAINT rule_performance_rollup_state_hour_check CHECK (
    date_trunc('hour', covered_from) = covered_from AND date_trunc('hour', rolled_up_to) = rolled_up_to)
);

CREATE TABLE core.rule_performance_hourly (
  tenant_id uuid NOT NULL,
  scenario_id uuid NOT NULL,
  rule_id uuid NOT NULL,
  bucket_start timestamptz NOT NULL,
  executions bigint NOT NULL,
  hits bigint NOT NULL,
  skipped bigint NOT NULL,
  snoozed bigint NOT NULL,
  -- Outcomes of the decisions on which the rule hit.
  hit_approve bigint NOT NULL,
  hit_review bigint NOT NULL,
  hit_block_and_review bigint NOT NULL,
  hit_decline bigint NOT NULL,
  PRIMARY KEY (tenant_id, scenario_id, rule_id, bucket_start),
  CONSTRAINT rule_performance_hourly_counts_check CHECK (
    executions >= hits + skipped + snoozed AND hits >= hit_approve + hit_review + hit_block_and_review + hit_decline
    AND hits >= 0 AND skipped >= 0 AND snoozed >= 0
    AND hit_approve >= 0 AND hit_review >= 0 AND hit_block_and_review >= 0 AND hit_decline >= 0),
  CONSTRAINT rule_performance_hourly_bucket_check CHECK (date_trunc('hour', bucket_start) = bucket_start)
);

-- Tenant-wide time range: retention pruning and the AI reviewer's tenant-wide
-- rule outcome evidence (all scenarios of a window).
CREATE INDEX rule_performance_hourly_tenant_bucket_idx
  ON core.rule_performance_hourly (tenant_id, bucket_start);

CREATE TABLE core.rule_performance_anomaly_hourly (
  tenant_id uuid NOT NULL,
  scenario_id uuid NOT NULL,
  alias text NOT NULL,
  band text NOT NULL,
  bucket_start timestamptz NOT NULL,
  decisions bigint NOT NULL,
  approve bigint NOT NULL,
  review bigint NOT NULL,
  block_and_review bigint NOT NULL,
  decline bigint NOT NULL,
  PRIMARY KEY (tenant_id, scenario_id, alias, band, bucket_start),
  CONSTRAINT rule_performance_anomaly_hourly_band_check CHECK (band IN ('no_score', '0_49', '50_69', '70_89', '90_100')),
  CONSTRAINT rule_performance_anomaly_hourly_alias_check CHECK (octet_length(alias) BETWEEN 1 AND 200),
  CONSTRAINT rule_performance_anomaly_hourly_counts_check CHECK (
    decisions >= approve + review + block_and_review + decline
    AND approve >= 0 AND review >= 0 AND block_and_review >= 0 AND decline >= 0),
  CONSTRAINT rule_performance_anomaly_hourly_bucket_check CHECK (date_trunc('hour', bucket_start) = bucket_start)
);

CREATE TABLE core.case_decision_facts (
  tenant_id uuid NOT NULL,
  decision_id uuid NOT NULL,
  scenario_id uuid NOT NULL,
  decision_created_at timestamptz NOT NULL,
  decision_outcome text NOT NULL,
  -- Rules whose execution outcome was 'hit' on this decision (sorted).
  hit_rule_ids uuid[] NOT NULL,
  -- anomaly_score aliases of the decision's lineage: {"alias": score|null}.
  anomaly_scores jsonb NULL,
  recorded_at timestamptz NOT NULL,
  PRIMARY KEY (tenant_id, decision_id)
);

-- Window read: one scenario's case-linked decisions by decision time.
CREATE INDEX case_decision_facts_scenario_created_idx
  ON core.case_decision_facts (tenant_id, scenario_id, decision_created_at);

COMMENT ON TABLE core.case_decision_facts IS
  'Immutable facts of decisions linked to a case, written by the case training-state receiver. '
  'Current case state: core.case_training_states (same key). Decision-engine owned.';
COMMENT ON TABLE core.rule_performance_hourly IS
  'Per-hour rule execution counts folded by the rule_performance_rollup job. Decision-engine owned.';
COMMENT ON TABLE core.rule_performance_anomaly_hourly IS
  'Per-hour decision counts per anomaly_score alias and score band, folded by the rule_performance_rollup job. Decision-engine owned.';

-- Facts for links recorded before this migration. Rows are immutable decision
-- facts; a decision that no longer exists is skipped (the receiver records
-- decision_found = false for those).
INSERT INTO core.case_decision_facts
  (tenant_id, decision_id, scenario_id, decision_created_at, decision_outcome, hit_rule_ids, anomaly_scores, recorded_at)
SELECT d.tenant_id, d.id, d.scenario_id, d.created_at, d.outcome,
  coalesce((SELECT array_agg(re.rule_id ORDER BY re.rule_id) FROM core.rule_executions re
            WHERE re.decision_id = d.id AND re.outcome = 'hit'), '{}'::uuid[]),
  (SELECT jsonb_object_agg(m->>'alias', m->'score') FROM jsonb_array_elements(
      CASE WHEN jsonb_typeof(d.anomaly_lineage->'models') = 'array' THEN d.anomaly_lineage->'models' ELSE '[]'::jsonb END) m
   WHERE coalesce(m->>'alias', '') <> ''),
  now()
FROM core.case_training_states s
JOIN core.decisions d ON d.tenant_id = s.tenant_id AND d.id = s.decision_id
ON CONFLICT (tenant_id, decision_id) DO NOTHING;

COMMIT;
