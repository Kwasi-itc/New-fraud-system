-- Separate statements/files allow concurrent builds outside a transaction.
-- Confidence ordering is opt-in; existing chronological indexes remain usable.
CREATE INDEX CONCURRENTLY adaptation_observations_confidence_page_idx
ON core.adaptation_observations (
 tenant_id,
 (CASE confidence WHEN 'high' THEN 3 WHEN 'medium' THEN 2 WHEN 'low' THEN 1 ELSE 0 END) DESC,
 created_at DESC, run_id DESC, observation_id DESC
);
