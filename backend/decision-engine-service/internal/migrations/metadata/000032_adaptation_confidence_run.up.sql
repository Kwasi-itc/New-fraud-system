CREATE INDEX CONCURRENTLY adaptation_observations_confidence_run_idx
ON core.adaptation_observations (
 tenant_id, run_id,
 (CASE confidence WHEN 'high' THEN 3 WHEN 'medium' THEN 2 WHEN 'low' THEN 1 ELSE 0 END) DESC,
 created_at DESC, observation_id DESC
);
