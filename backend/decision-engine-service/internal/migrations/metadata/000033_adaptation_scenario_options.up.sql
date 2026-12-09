CREATE INDEX CONCURRENTLY IF NOT EXISTS adaptation_proposals_scenario_options_idx ON core.adaptation_proposals(tenant_id,scenario_id) WHERE scenario_id IS NOT NULL;
