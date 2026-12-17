import { replicaBudget } from '../ec2/replicas.mjs';

export const ports = {
  'data-model-service': 8080,
  'ingestion-service': 8081,
  'decision-engine-service': 8082,
  'screening-service': 8085,
  'case-manager-service': 8086,
};
export const queues = {
  'data-model-worker': 'data_model_queue',
  'ingestion-worker': 'ingestion_queue',
  'decision-engine-worker': 'decision_queue',
  'screening-worker': 'screening_queue',
  'case-manager-worker': 'case_queue',
  'screening-case-delivery-worker': null,
};
export const names = [...Object.keys(ports), ...Object.keys(queues)];
const positive = (n) => Number.isFinite(n) && n > 0;
const integer = (n) => Number.isSafeInteger(n) && n > 0;
const configured = (svc) => svc.scale ?? svc.deploy?.replicas ?? 1;

export function validate(policy, model) {
  if (!['observe', 'auto'].includes(policy.mode)) throw Error('Expected observe or auto mode');
  for (const key of [
    'intervalSeconds',
    'upSamples',
    'downSamples',
    'upCooldownSeconds',
    'downCooldownSeconds',
    'minimumRequests',
    'apiCpuPercent',
    'idleCpuPercent',
    'maxErrorPercent',
    'maxCheckoutMs',
    'hostReserveCpus',
    'hostReserveMiB',
    'maxHostMemoryPercent',
    'maxHostCpuPercent',
    'maxDatabaseCpus',
    'connectionBudget',
    'decisionJobBudget',
  ]) {
    if (!positive(policy[key]) || (key.endsWith('Percent') && policy[key] > 100))
      throw Error('Invalid ' + key);
  }
  if (
    policy.intervalSeconds < 3 ||
    policy.intervalSeconds > 60 ||
    policy.idleCpuPercent >= policy.apiCpuPercent ||
    !['upSamples', 'downSamples', 'connectionBudget', 'decisionJobBudget', 'minimumRequests'].every((k) =>
      integer(policy[k]),
    )
  )
    throw Error('Invalid timing, capacity or CPU thresholds');
  if (Object.keys(policy.services).some((k) => !names.includes(k))) throw Error('Unknown service in policy');
  for (const name of names) {
    const rule = policy.services[name],
      svc = model[name];
    if (!svc || !rule) throw Error('Missing ' + name + '. Include the screening-worker profile.');
    if (
      !integer(rule.min) ||
      !integer(rule.max) ||
      rule.max < Math.max(rule.min, configured(svc)) ||
      (rule.apiCpuPercent !== undefined &&
        (!ports[name] || !positive(rule.apiCpuPercent) || rule.apiCpuPercent <= policy.idleCpuPercent ||
          rule.apiCpuPercent > 100)) ||
      !positive(ports[name] ? rule.targetP95Ms : rule.oldestSeconds)
    )
      throw Error('Invalid policy for ' + name);
    if (!positive(+svc.cpus) || !positive(+svc.mem_limit) || svc.ports?.length || svc.container_name)
      throw Error('Check service limits and internal ports for ' + name);
  }
}

// Count all pools, including optional services. Compose scale values are startup
// counts, so use observed replicas for subsequent decisions.
export function budget(model, counts, host, policy, limits = {}) {
  const services = {};
  let cpu = 0,
    memory = 0;
  for (const [name, svc] of Object.entries(model)) {
    const scale = counts[name] ?? configured(svc);
    services[name] = { ...svc, scale };
    if (names.includes(name)) {
      cpu += Number(svc.cpus) * scale;
      memory += Number(svc.mem_limit) * scale;
    }
  }
  const pools = replicaBudget(services, {
    maxConnections: host.maxConnections,
    reservedConnections: host.reservedConnections,
    liveReserve: limits.liveReserve,
    reportingBudget: limits.reportingBudget,
    decisionJobBudget: Math.min(
      policy.decisionJobBudget,
      Number(limits.decisionJobBudget ?? policy.decisionJobBudget),
    ),
  });
  const ceiling = Math.min(pools.available, policy.connectionBudget);
  // Protect the deployment's live reservation even when the policy is
  // deliberately much tighter than the physical database limit.
  const workerCeiling = ceiling - Math.max(pools.live, Number(limits.liveReserve ?? 30));
  return { ...pools, cpu, memory, ceiling, workerCeiling };
}

export function capacity(next, current, host, policy, extraMemory = 0) {
  if (next.background > next.workerCeiling) return 'live connection reserve';
  if (next.required > next.ceiling || host.connections + next.required - current.required > next.ceiling)
    return 'connection budget';
  if (next.cpu + policy.hostReserveCpus > host.cpus || host.cpuPercent >= policy.maxHostCpuPercent)
    return 'host CPU';
  if (
    next.memory + policy.hostReserveMiB * 1048576 > host.memory ||
    host.memoryPercent >= policy.maxHostMemoryPercent ||
    host.freeMemory < extraMemory
  )
    return 'host memory';
  if (host.databaseCpus >= policy.maxDatabaseCpus || host.blocked > 0) return 'database pressure';
  return null;
}

export function evaluate(model, sample, policy, limits, state = {}) {
  const { host, services, time } = sample;
  const counts = Object.fromEntries(Object.entries(services).map(([name, m]) => [name, m.count]));
  const current = budget(model, counts, host, policy, limits);
  const actions = [],
    blocked = {},
    streaks = {};
  const recent = time > state.time && time - state.time <= policy.intervalSeconds * 2.5 + 5;
  for (const name of names) {
    const rule = policy.services[name],
      m = services[name],
      old = state.previous?.[name];
    const floor = Math.max(rule.min, configured(model[name]));
    const api = Boolean(ports[name]);
    if (!m.ready || !recent || old?.identity !== m.identity || (api && !m.window)) continue;
    const busy = api
      ? m.requests >= policy.minimumRequests &&
        m.p95 >= rule.targetP95Ms &&
        m.cpuPercent >= (rule.apiCpuPercent ?? policy.apiCpuPercent)
      : m.due > 0 && m.oldest >= rule.oldestSeconds && m.due >= old.due;
    // Automatic scale-in requires a quiet window, not merely low average CPU.
    const idle =
      m.cpuPercent <= policy.idleCpuPercent &&
      (api ? m.requests === 0 && m.active === 0 : m.due === 0 && m.running === 0);
    const sign = m.count < floor || busy ? 1 : idle && m.count > floor ? -1 : 0;
    const streak = sign && Math.sign(state.streaks?.[name]) === sign ? state.streaks[name] + sign : sign;
    streaks[name] = streak;
    if (!sign || (sign > 0 ? streak < policy.upSamples : -streak < policy.downSamples)) continue;
    const after = m.count + sign;
    const reason = sign < 0 ? 'idle' : m.count < floor ? 'minimum' : api ? 'CPU and latency' : 'queue age';
    let hold;
    if (after > rule.max) hold = 'service maximum';
    else if (sign > 0 && api && (m.checkoutMs >= policy.maxCheckoutMs || m.errors > policy.maxErrorPercent))
      hold = 'pool wait or errors';
    else if (
      time - (state.changedAt ?? 0) <
      (sign > 0 ? policy.upCooldownSeconds : policy.downCooldownSeconds)
    )
      hold = 'cooldown';
    else if (sign > 0) {
      try {
        const next = budget(model, { ...counts, [name]: after }, host, policy, limits);
        hold = capacity(next, current, host, policy, Number(model[name].mem_limit));
      } catch (error) {
        hold = error.message;
      }
    }
    if (hold) blocked[name] = hold;
    else actions.push({ name, before: m.count, after, reason });
  }
  // One change per interval. Do not shrink while another service is under pressure.
  const action =
    actions.find((a) => a.after > a.before) ??
    (Object.values(streaks).some((v) => v > 0) ? null : (actions[0] ?? null));
  return {
    current,
    action,
    blocked,
    state: { time, previous: services, changedAt: state.changedAt, streaks },
  };
}
