-- Reverts 000044. Replay jobs, revisions and the decision-count feed and
-- change log are dropped. Decision counts already folded stay; the cursor
-- falls back to the created_at keyset (position_*), which continues from
-- its last position, so decisions folded through the feed after that
-- position would be counted again: run the down migration only together
-- with a reset of the tenant's counts (DELETE FROM
-- core.monitor_decision_counts / _cursors for affected tenants) or before
-- the feed was used.
BEGIN;
SET LOCAL lock_timeout = '5s';
SET LOCAL statement_timeout = '120s';

DROP INDEX IF EXISTS core.monitor_signals_monitor_recent_idx;
DROP TABLE IF EXISTS core.monitor_replay_events;
DROP TABLE IF EXISTS core.monitor_replay_windows;
DROP TABLE IF EXISTS core.monitor_replay_jobs;

DROP TRIGGER IF EXISTS monitor_decision_count_capture ON core.decisions;
DROP FUNCTION IF EXISTS core.monitor_decision_count_capture();
DROP TABLE IF EXISTS core.monitor_decision_count_changes;
DROP TABLE IF EXISTS core.monitor_decision_count_feed;
ALTER TABLE core.monitor_decision_count_cursors DROP COLUMN IF EXISTS change_seq, DROP COLUMN IF EXISTS feed_from;

DROP TABLE IF EXISTS core.monitor_evaluation_revisions;
ALTER TABLE core.monitor_signal_observations DROP COLUMN IF EXISTS original_threshold, DROP COLUMN IF EXISTS original_statistic,
  DROP COLUMN IF EXISTS original_expected, DROP COLUMN IF EXISTS original_observed, DROP COLUMN IF EXISTS original_breached,
  DROP COLUMN IF EXISTS revised_at;
ALTER TABLE core.monitor_states DROP COLUMN IF EXISTS revise_from, DROP COLUMN IF EXISTS decision_change_seen,
  DROP COLUMN IF EXISTS rollup_changes_seen;

COMMIT;
