import { setTimeout as wait } from 'node:timers/promises';
import { names, ports } from './policy.mjs';

const ids = (rows) =>
  rows
    .map((c) => c.id + ':' + c.started)
    .sort()
    .join(',');
const same = (a, b) =>
  Object.keys(a).length === Object.keys(b).length &&
  Object.keys(a).every((name) => b[name] && ids(a[name]) === ids(b[name]));

// A single service is changed in one operation. The prior count remains the
// rollback target until every API is ready and the replica set is stable.
export async function change(client, sample, action, { pause = wait, attempts = 8 } = {}) {
  const { name, before, after } = action;
  if (
    !names.includes(name) ||
    Math.abs(after - before) !== 1 ||
    after < 1 ||
    sample.members[name]?.length !== before
  )
    throw Error('Unsafe scale target');
  const initial = await client.inventory();
  if (!same(initial, sample.members)) throw Error('Replica set changed during evaluation');
  if (after < before) {
    const check = await client.collect(sample);
    const m = check.services[name];
    if (
      !same(check.members, initial) ||
      (ports[name] ? !m.window || m.active || m.requests : m.due || m.running)
    )
      return false;
  }
  async function settle(count) {
    let last;
    for (let attempt = 0; attempt < attempts; attempt++) {
      try {
        const live = await client.inventory();
        if (
          live[name].length !== count ||
          Object.keys(initial).some((k) => k !== name && ids(initial[k]) !== ids(live[k]))
        )
          throw Error('Unexpected count or other service changed');
        await client.readApis(live);
        if (last && same(last, live)) return;
        last = live;
      } catch {
        last = undefined;
      }
      await pause(2500);
    }
    throw Error('Replicas did not pass two consecutive readiness checks');
  }
  try {
    await client.scale(name, after);
    await settle(after);
    return true;
  } catch (err) {
    try {
      await client.scale(name, before);
      await settle(before);
    } catch {
      throw Error(name + ' failed to recover. Stop automation and check the deployment.');
    }
    throw Error(name + ' restored to ' + before + ' after failed change: ' + err.message);
  }
}

const fields = {
  replicas: 'count',
  cpu_percent: 'cpuPercent',
  cpu_cores: 'cpu',
  memory_bytes: 'memory',
  active_requests: 'active',
  requests_per_second: 'rps',
  p95_ms: 'p95',
  errors_percent: 'errors',
  checkout_ms: 'checkoutMs',
  pool_acquired: 'acquired',
  pool_capacity: 'capacity',
  empty_checkouts: 'emptyCheckouts',
  go_parallelism: 'parallelism',
  due: 'due',
  oldest_due_seconds: 'oldest',
  running_work: 'running',
};
export function exposition(sample, decision, automatic) {
  const { host, services } = sample;
  const values = {
    collector_healthy: 1,
    snapshot_timestamp_seconds: sample.time,
    automatic: Number(automatic),
    change_blocked: Number(Object.keys(decision.blocked).length > 0),
    pool_budget: decision.current.ceiling,
    pool_configured: decision.current.required,
    database_sessions: host.connections,
    database_active: host.activeConnections,
    database_cores: host.databaseCpus,
    database_blocked: host.blocked,
    host_cpu_percent: host.cpuPercent,
    host_memory_percent: host.memoryPercent,
    worker_connections: decision.current.background,
    decision_job_slots: decision.current.decisionJobs,
  };
  const lines = Object.entries(values).map(([key, value]) => 'fraud_' + key + ' ' + value);
  for (const name of names) {
    const m = services[name];
    const label = '{service="' + name + '"} ';
    for (const [key, field] of Object.entries(fields)) {
      if (m[field] !== undefined) lines.push('fraud_' + key + label + m[field]);
    }
    const a = decision.action;
    lines.push('fraud_proposed_delta' + label + (a?.name === name ? a.after - a.before : 0));
    lines.push('fraud_service_blocked' + label + Number(Boolean(decision.blocked[name])));
  }
  return lines.join('\n') + '\n';
}
