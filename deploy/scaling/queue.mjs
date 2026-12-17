import { queues } from './policy.mjs';

// Count only executable jobs, excluding future retries and completed history.
// The oldest timestamp is exact. Stop counting at 1,000 per queue.
function queue(name, schema) {
  const table = schema ? schema + '.river_job' : 'screening.case_event_outbox';
  const column = schema ? 'scheduled_at' : 'available_at';
  const eligible = schema
    ? "state='available'"
    : "status IN ('pending','delivering') AND (status='pending' OR lease_until<now())";
  const running = schema ? "state='running'" : "status='delivering' AND lease_until>=now()";
  return `SELECT '${name}' AS service, count(*) AS due,
    coalesce(extract(epoch FROM now()-min(due_at)),0) AS oldest,
    (EXISTS (SELECT 1 FROM ${table} WHERE ${running}))::int AS running
    FROM (SELECT ${column} AS due_at FROM ${table}
      WHERE ${eligible} AND ${column}<=now() ORDER BY ${column} LIMIT 1000) AS due_jobs`;
}

export const sql = `BEGIN READ ONLY;
SET LOCAL statement_timeout='2000ms';
SET LOCAL lock_timeout='250ms';
WITH worker_queue AS (
${Object.entries(queues)
  .map(([name, schema]) => queue(name, schema))
  .join('\nUNION ALL\n')}
)
SELECT json_build_object('queues',(SELECT json_object_agg(service,to_json(worker_queue)) FROM worker_queue),
  'maxConnections',current_setting('max_connections')::int,
  'reservedConnections',current_setting('superuser_reserved_connections')::int +
    coalesce(current_setting('reserved_connections',true),'0')::int,
  'connections',count(*),'activeConnections',count(*) FILTER (WHERE state='active'),
  'blocked',count(*) FILTER (WHERE wait_event_type='Lock' AND query_start<now()-interval '1 second'))
FROM pg_stat_activity WHERE backend_type='client backend' AND pid<>pg_backend_pid();
COMMIT;`;
