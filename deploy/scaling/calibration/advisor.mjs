import { names, ports, budget, capacity, validate } from '../policy.mjs';

export const baseline = () => Object.fromEntries(names.map((name) => [name, 1]));
export const quantile = (values, q) => {
  if (!values.length || !values.every(Number.isFinite)) throw Error('Missing numeric measurements');
  return [...values].sort((a, b) => a - b)[Math.ceil(q * values.length) - 1];
};
const median = (values) => quantile(values, 0.5);

export function validatePlan(plan) {
  const ranges = {
    stepSeconds: [5, 600],
    warmupSeconds: [0, 120],
    repeats: [1, 10],
    validationSeconds: [10, 3600],
    sampleSeconds: [3, 60],
    targetTps: [0, 1000000],
    maxP95Ms: [1, 60000],
    maxErrorPct: [0, 10],
    minGainPct: [1, 100],
    minCompleted: [1, 100000],
    minimumSamples: [1, 100],
    workerDelayMs: [0, 10000],
    maxRequests: [1, 500000],
    readClients: [0, 64],
    drainSeconds: [5, 900],
  };
  for (const [key, [min, max]] of Object.entries(ranges)) {
    if (
      !Number.isFinite(plan[key]) ||
      (key !== 'maxErrorPct' && !Number.isInteger(plan[key])) ||
      plan[key] < min ||
      plan[key] > max
    )
      throw Error('Invalid calibration setting ' + key);
  }
  for (const k of Object.keys(plan))
    if (!Object.hasOwn(ranges, k) && !['steps', 'services'].includes(k))
      throw Error('Unknown calibration setting ' + k);
  if (
    !Array.isArray(plan.steps) ||
    !plan.steps.length ||
    plan.steps.length > 32 ||
    plan.steps.some((v, i) => !Number.isInteger(v) || v > 256 || v <= (plan.steps[i - 1] ?? 0))
  )
    throw Error('Expected increasing client counts from 1 to 256');
  if (
    !Array.isArray(plan.services) ||
    !plan.services.length ||
    new Set(plan.services).size !== plan.services.length ||
    plan.services.some((n) => !names.includes(n))
  )
    throw Error('Expected unique managed services');
  if (
    plan.minimumSamples * plan.sampleSeconds > Math.min(plan.stepSeconds, plan.validationSeconds) ||
    plan.minCompleted > plan.maxRequests
  )
    throw Error('Measurement windows cannot satisfy the sampling plan');
}

// Every decision uses the deployed pool sizes, including each additional
// worker's active job limit. Do not multiply independent maxima after testing.
export function checkCapacity(model, before, after, host, policy, limits) {
  const current = budget(model, before, host, policy, limits);
  const next = budget(model, after, host, policy, limits);
  return { next, reason: capacity(next, current, host, policy, Math.max(0, next.memory - current.memory)) };
}

// Use the same consecutive age and depth conditions as the running controller.
function sustainedBacklog(values, rule, needed) {
  let streak = 0;
  return values.some((m, i) => {
    const busy =
      i > 0 && m.due > 0 && m.due >= values[i - 1].due && m.oldest >= rule.oldestSeconds;
    streak = busy ? streak + 1 : 0;
    return streak >= needed;
  });
}

export function measure(step, samples, model, counts, policy, limits, plan) {
  const holds = new Set();
  if (samples.length < plan.minimumSamples) holds.add('insufficient samples');
  if (
    samples.some(
      (s, i) =>
        i && (s.time <= samples[i - 1].time || s.time - samples[i - 1].time > 2.5 * plan.sampleSeconds + 5),
    )
  )
    holds.add('stale measurements');
  if (step.duration_seconds + 0.05 < step.expectedSeconds || step.ok_requests < plan.minCompleted)
    holds.add('incomplete step');
  if (step.error_requests * 100 > plan.maxErrorPct * step.total_requests) holds.add('request errors');
  if (!(step.latencies_ms.e2e.p95 > 0 && step.latencies_ms.e2e.p95 <= plan.maxP95Ms))
    holds.add('latency target');
  if (!Number.isFinite(step.achieved_rps) || step.achieved_rps <= 0) holds.add('no throughput');
  if (
    ![step.duration_seconds, step.ok_requests, step.total_requests, step.error_requests].every(
      Number.isFinite,
    ) ||
    step.total_requests !== step.ok_requests + step.error_requests
  )
    holds.add('invalid request counts');
  const services = {};
  for (const sample of samples) {
    const { reason } = checkCapacity(model, counts, counts, sample.host, policy, limits);
    if (reason) holds.add(reason);
    for (const name of names) {
      const m = sample.services[name];
      if (
        m.count !== counts[name] ||
        !m.ready ||
        m.identity !== samples[0].services[name].identity ||
        (ports[name] && !m.window)
      )
        holds.add('replicas changed');
      if (ports[name] && (m.errors > policy.maxErrorPercent || m.checkoutMs >= policy.maxCheckoutMs))
        holds.add('API errors or pool wait');
    }
  }
  if (samples.length)
    for (const name of names) {
      const values = samples.map((s) => s.services[name]);
      const valid = ports[name] ? values.filter((m) => m.requests > 0) : values;
      const max = (k) => Math.max(0, ...values.map((m) => m[k]));
      services[name] = {
        cpu: max('cpu'),
        memory: max('memory'),
        cpuPercent: valid.length ? median(valid.map((m) => m.cpuPercent)) : 0,
        ...(ports[name]
          ? {
              windows: values.map((m) => ({ requests: m.requests, cpuPercent: m.cpuPercent, p95: m.p95 })),
              requests: values.reduce((sum, m) => sum + m.requests, 0),
              p95: valid.length ? median(valid.map((m) => m.p95)) : 0,
              checkoutMs: max('checkoutMs'),
              errors: max('errors'),
              active: max('active'),
              peakAcquired: max('acquired'),
            }
          : {
              due: max('due'),
              oldest: max('oldest'),
              running: max('running'),
              endDue: values.at(-1).due,
              endOldest: values.at(-1).oldest,
              backlog: sustainedBacklog(values, policy.services[name], policy.upSamples),
            }),
      };
    }
  const peaks = Object.fromEntries(
    ['cpuPercent', 'memoryPercent', 'connections', 'activeConnections', 'databaseCpus', 'blocked'].map(
      (key) => [key, Math.max(0, ...samples.map((s) => s.host[key]))],
    ),
  );
  return { ...step, services, peaks, samples: samples.length, holds: [...holds] };
}

export function safePoint(steps) {
  let best;
  for (const s of steps) {
    if (s.holds.length) break;
    if (!best || s.achieved_rps > best.achieved_rps) best = s;
  }
  return best;
}

// Compare paired runs at the same offered concurrency. Avoid selecting a
// lucky peak or rewarding a faster response generated by dropped work.
export function compare(name, before, after, plan) {
  if (!before.length || before.length !== after.length || before.length !== plan.repeats)
    throw Error('Incomplete comparison');
  const pairs = [];
  for (const [i, steps] of before.entries()) {
    const base = safePoint(steps);
    const next = safePoint(after[i]);
    if (!base || !next) return { accepted: false, reason: 'no safe capacity' };
    const same = after[i].find((s) => s.workers === base.workers);
    if (
      !same ||
      same.holds.length ||
      same.achieved_rps < base.achieved_rps * 0.95 ||
      same.latencies_ms.e2e.p95 > base.latencies_ms.e2e.p95 * 1.1
    )
      return { accepted: false, reason: 'regression at matched load' };
    const old = base.services[name],
      fresh = same.services[name];
    const tps = 100 * (next.achieved_rps / base.achieved_rps - 1);
    const latency = 100 * (1 - same.latencies_ms.e2e.p95 / Math.max(1, base.latencies_ms.e2e.p95));
    if (ports[name]) {
      if (old.requests < plan.minCompleted || fresh.requests < plan.minCompleted)
        return { accepted: false, reason: 'insufficient service traffic' };
      pairs.push({ tps, latency, old });
    } else {
      if (!old.backlog || old.oldest <= 0) return { accepted: false, reason: 'no sustained queue pressure' };
      const age = 100 * (1 - fresh.oldest / old.oldest);
      if (fresh.endDue > old.endDue) return { accepted: false, reason: 'queue depth regressed' };
      pairs.push({ tps, latency, age, old });
    }
  }
  // A throughput win in one trial and a latency win in the next are
  // different hypotheses. Require repeatability on a single metric.
  const metrics = ports[name] ? ['tps', 'latency'] : ['age'];
  const scores = metrics
    .map((metric) => ({
      metric,
      value: median(pairs.map((p) => p[metric])),
      consistent: pairs.every((p) => p[metric] > 0),
    }))
    .sort((a, b) => b.value - a.value);
  const winner = scores.find((s) => s.consistent) ?? scores[0];
  const gain = winner.value;
  const accepted = gain >= plan.minGainPct && winner.consistent;
  return {
    accepted,
    reason: accepted ? 'repeatable improvement' : 'insufficient repeatable gain',
    gain,
    metric: winner.metric,
    basis: pairs.map((p) => p.old),
    tpsGain: median(pairs.map((p) => p.tps)),
    latencyGain: median(pairs.map((p) => p.latency)),
  };
}

export function recommend({
  model,
  policy,
  limits,
  host,
  counts,
  observations,
  readyTimes,
  peakConnections,
}) {
  const proposed = structuredClone(policy);
  proposed.mode = 'observe';
  const allocation = budget(model, counts, host, policy, limits);
  const needed = Math.max(
    allocation.required,
    allocation.background + Number(limits.liveReserve ?? 30),
    peakConnections,
  );
  if (needed > allocation.ceiling)
    throw Error('Combined allocation would exceed the shared connection budget');
  proposed.connectionBudget = Math.min(allocation.ceiling, Math.ceil(needed * 1.1));
  proposed.decisionJobBudget = allocation.decisionJobs;
  // Use the first demonstrated need for scaling, before the initial
  // replica saturated. Never relax an operator's latency or error target.
  for (const name of names) {
    const rule = proposed.services[name];
    rule.max = counts[name];
    rule.min = 1;
    const basis = observations[name];
    if (!basis?.length || rule.max === 1) continue;
    if (ports[name]) {
      const cpu = Math.floor(median(basis.map((m) => m.cpuPercent)) * 0.9);
      const p95 = median(basis.map((m) => m.p95));
      if (cpu > policy.idleCpuPercent && p95 > 0) {
        rule.apiCpuPercent = Math.min(cpu, rule.apiCpuPercent ?? policy.apiCpuPercent);
        rule.targetP95Ms = Math.min(p95, rule.targetP95Ms);
      }
    } else {
      rule.oldestSeconds = Math.max(
        1,
        Math.min(rule.oldestSeconds, Math.floor(median(basis.map((m) => m.oldest)) * 0.8)),
      );
    }
  }
  if (readyTimes.length) {
    const recovery = Math.ceil(quantile(readyTimes, 0.95) + policy.intervalSeconds);
    proposed.upCooldownSeconds = Math.max(policy.upCooldownSeconds, recovery);
    proposed.downCooldownSeconds = Math.max(policy.downCooldownSeconds, 2 * recovery);
  }
  validate(proposed, model);
  return proposed;
}
