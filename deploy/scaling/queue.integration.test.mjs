import assert from 'node:assert/strict';
import { execFileSync } from 'node:child_process';
import test from 'node:test';
import { setTimeout as wait } from 'node:timers/promises';
import { queues } from './policy.mjs';
import { sql } from './queue.mjs';

// No connection string or host port. Only ever create fixtures inside the
// fresh, network-disabled PostgreSQL container owned by this test.
test(
  'queue ages, cap, active jobs and leases on PostgreSQL',
  {
    skip: process.env.SCALING_POSTGRES_TEST !== '1',
    timeout: 120_000,
  },
  async (t) => {
    const docker = (args, input) =>
      execFileSync('docker', args, {
        input,
        encoding: 'utf8',
        timeout: 30000,
        windowsHide: true,
      }).trim();
    const id = docker([
      'run',
      '--rm',
      '-d',
      '--network',
      'none',
      '--pull',
      'never',
      '--tmpfs',
      '/var/lib/postgresql/data',
      '-e',
      'POSTGRES_HOST_AUTH_METHOD=trust',
      'postgres:16',
    ]);
    assert.match(id, /^[0-9a-f]{64}$/);
    t.after(() => docker(['stop', '--time', '5', id]));
    const query = (input) =>
      docker(['exec', '-i', id, 'psql', '-XqAt', '-v', 'ON_ERROR_STOP=1', '-U', 'postgres'], input);
    for (let i = 0; i < 30; i++) {
      try {
        docker(['exec', id, 'pg_isready', '-q', '-h', '127.0.0.1', '-U', 'postgres']);
        break;
      } catch (error) {
        if (i === 29) throw error;
        await wait(500);
      }
    }
    const setup = Object.values(queues)
      .filter(Boolean)
      .map(
        (schema) => `
    CREATE SCHEMA ${schema};
    CREATE TABLE ${schema}.river_job (
      id bigserial, state text, queue text DEFAULT 'test',
      priority smallint DEFAULT 1, scheduled_at timestamptz NOT NULL);
    CREATE INDEX river_job_prioritized_fetching_index
      ON ${schema}.river_job (state,queue,priority,scheduled_at,id);`,
      )
      .join('\n');
    query(`${setup}
    CREATE SCHEMA screening;
    CREATE TABLE screening.case_event_outbox(
      status text, available_at timestamptz NOT NULL, lease_until timestamptz);
    INSERT INTO decision_queue.river_job(state, scheduled_at)
      SELECT 'completed', now()-interval '2 days' FROM generate_series(1,100000)
      UNION ALL SELECT 'available', now()-i*interval '1 second' FROM generate_series(1,1400) i;
    INSERT INTO decision_queue.river_job(state, scheduled_at) VALUES ('running',now());
    INSERT INTO ingestion_queue.river_job(state, scheduled_at)
      VALUES ('available',now()+interval '1 hour'),('scheduled',now()-interval '1 hour');
    INSERT INTO screening.case_event_outbox VALUES
      ('delivering',now()-interval '1 day',now()+interval '1 hour'),
      ('delivering',now()-interval '3 minutes',now()-interval '5 seconds'),
      ('pending',now()-interval '2 minutes',null),
      ('pending',now()+interval '10 minutes',null);
    VACUUM ANALYZE decision_queue.river_job;`);
    const snapshot = JSON.parse(query(sql));
    assert.equal(snapshot.maxConnections, 100);
    const decision = snapshot.queues['decision-engine-worker'];
    assert.equal(decision.due, 1000);
    assert.equal(decision.running, 1);
    assert.ok(decision.oldest >= 1400 && decision.oldest < 1700);
    assert.equal(snapshot.queues['ingestion-worker'].due, 0);
    const delivery = snapshot.queues['screening-case-delivery-worker'];
    assert.equal(delivery.due, 2);
    assert.equal(delivery.running, 1);
    assert.ok(delivery.oldest >= 180 && delivery.oldest < 480);
    const plan = query(
      sql.replace('WITH worker_queue AS', 'EXPLAIN (ANALYZE, BUFFERS, VERBOSE) WITH worker_queue AS'),
    );
    t.diagnostic(
      plan
        .split('\n')
        .filter((l) => /Scan .*on decision_queue|Execution Time/.test(l))
        .join('\n'),
    );
  },
);
