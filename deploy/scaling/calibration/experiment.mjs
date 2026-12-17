import { setTimeout as wait } from 'node:timers/promises';
import { change } from '../control.mjs';
import { budget, names, ports, validate } from '../policy.mjs';
import { baseline, checkCapacity, compare, safePoint, recommend, validatePlan } from './advisor.mjs';
import { workloadFor, window } from './workload.mjs';

function assertCounts(sample, counts) {
  for (const name of names) {
    if (sample.services[name].count !== counts[name] || !sample.services[name].ready)
      throw Error('Unexpected replica state for ' + name);
  }
}

export async function resize(ctx, counts, target, restoring = false) {
  const { client, policy, plan, signal, limits, record } = ctx;
  const order = names
    .filter((name) => target[name] < counts[name])
    .concat(names.filter((name) => target[name] > counts[name]));
  for (const name of order)
    while (counts[name] !== target[name]) {
      const before = counts[name],
        after = before + Math.sign(target[name] - before);
      if (after > policy.services[name].max || after < 1 || (restoring && after > before))
        throw Error('Invalid replica target');
      const until = Date.now() + plan.drainSeconds * 1000;
      for (;;) {
        if (!restoring) signal.throwIfAborted();
        const first = await client.collect();
        const sample = after > before ? await client.collect(first) : first;
        assertCounts(sample, counts);
        if (after > before) {
          const { reason } = checkCapacity(
            client.model,
            counts,
            { ...counts, [name]: after },
            sample.host,
            policy,
            limits,
          );
          if (reason) throw Error('Scale blocked by ' + reason);
        }
        if (!restoring) signal.throwIfAborted();
        const started = Date.now();
        const action = { name, before, after };
        record({ type: 'pending', ...action });
        if (await (ctx.change ?? change)(client, sample, action)) {
          counts[name] = after;
          record({ type: 'changed', ...action, seconds: (Date.now() - started) / 1000 });
          break;
        }
        if (Date.now() > until) throw Error('Could not drain ' + name + '. Check the isolated project.');
        await wait(1000);
      }
    }
}

export function validateMixed(before, after, plan) {
  const problems = [...after.holds];
  if (after.achieved_rps < plan.targetTps) problems.push('TPS target missed');
  if (before.workers !== after.workers || before.kind !== 'mixed' || after.kind !== 'mixed')
    problems.push('different workloads');
  if (before.holds.length) problems.push('unsafe mixed baseline');
  if (
    after.achieved_rps < before.achieved_rps * 0.95 ||
    after.latencies_ms.e2e.p95 > before.latencies_ms.e2e.p95 * 1.1
  )
    problems.push('mixed wallet regression');
  if (
    plan.readClients &&
    (!before.side ||
      !after.side ||
      after.side.achieved_rps < before.side.achieved_rps * 0.95 ||
      Object.entries(before.side.routes).some(([name, m]) => !(after.side.routes[name]?.p95 <= m.p95 * 1.1)))
  )
    problems.push('mixed read regression');
  for (const name of names)
    if (!ports[name]) {
      const m = after.services[name];
      if (m?.backlog && m.endDue && m.endOldest >= before.services[name].endOldest)
        problems.push('growing queue ' + name);
    }
  return problems;
}

export async function experiment(ctx) {
  const { client, policy, plan, limits, signal, smoke, record } = ctx;
  const { model } = client;
  validatePlan(plan);
  validate(policy, model);
  if (names.some((n) => policy.services[n].min !== 1))
    throw Error('Calibration needs one starting replica for each service');
  const counts = baseline(),
    chosen = baseline(),
    basis = {},
    readyTimes = [];
  const run = {
    ...ctx,
    record: (event) => {
      if (event.type === 'changed' && event.after > event.before) readyTimes.push(event.seconds);
      record(event);
    },
  };
  const first = await client.collect();
  assertCounts(first, counts);
  const host = first.host;
  const initial = budget(model, counts, host, policy, limits);
  const resources = Object.fromEntries(
    names.map((n) => [n, { cpus: +model[n].cpus, memoryMiB: model[n].mem_limit / 1048576 }]),
  );
  record({
    type: 'setup',
    resources,
    host: {
      cpus: host.cpus,
      memory: host.memory,
      maxConnections: host.maxConnections,
      reservedConnections: host.reservedConnections,
    },
    allocation: initial,
  });
  let peakConnections = 0;
  async function step(kind, workers, seconds, phase, repeat, warmup = false) {
    signal.throwIfAborted();
    const measure = ctx.window ?? window;
    const result = await measure(ctx, { kind, workers, seconds, counts: { ...counts }, warmup });
    if (!warmup) {
      peakConnections = Math.max(peakConnections, result.peaks.connections);
      record({ type: 'step', phase, repeat, counts: { ...counts }, result });
    }
    return result;
  }
  async function sweep(kind, phase, repeat) {
    if (plan.warmupSeconds) await step(kind, plan.steps[0], plan.warmupSeconds, phase, repeat, true);
    const rows = [];
    for (const n of plan.steps) {
      const row = await step(kind, n, plan.stepSeconds, phase, repeat);
      rows.push(row);
      if (
        row.holds.some((h) =>
          ['insufficient samples', 'replicas changed', 'stale measurements', 'incomplete step'].includes(h),
        )
      )
        throw Error('Incomplete evidence for ' + phase + '. Inspect the measured holds.');
      if (row.holds.length) break;
    }
    return rows;
  }
  try {
    // Establish a common, safe wallet load before changing any replica count.
    const reference = await sweep('wallet', 'reference', 1);
    const point =
      reference.find((s) => plan.targetTps && !s.holds.length && s.achieved_rps >= plan.targetTps) ??
      safePoint(reference);
    if (!point) throw Error('No safe wallet baseline. Inspect the measured holds.');
    const n = point.workers;
    const before = await step('mixed', n, plan.validationSeconds, 'mixed baseline', 1);
    if (before.holds.length) throw Error('Mixed baseline failed. Inspect the measured holds.');
    for (const name of plan.services) {
      const kind = workloadFor(name);
      if (
        !ports[name] &&
        !reference.some((s) => s.services[name]?.backlog) &&
        !before.services[name]?.backlog
      ) {
        record({
          type: 'comparison',
          name,
          after: 1,
          accepted: false,
          reason: 'no sustained queue pressure in reference load',
        });
        continue;
      }
      const max = smoke ? Math.min(2, policy.services[name].max) : policy.services[name].max;
      for (let after = 2; after <= max; after++) {
        const candidate = { ...chosen, [name]: after };
        const current = await client.collect();
        let hold;
        try {
          hold = checkCapacity(model, counts, candidate, current.host, policy, limits).reason;
        } catch (e) {
          hold = e.message;
        }
        if (hold) {
          record({ type: 'comparison', name, after, accepted: false, reason: hold });
          break;
        }
        const left = [],
          right = [];
        // Reverse the order on alternate repeats to reduce warm-cache and
        // steadily growing history bias. Change one service at a time.
        for (let rep = 1; rep <= plan.repeats; rep++) {
          for (const trial of rep % 2 ? [false, true] : [true, false]) {
            const target = trial ? candidate : chosen;
            await resize(run, counts, target);
            const rows = await sweep(kind, name + ' x' + target[name], rep);
            (trial ? right : left).push(rows);
          }
        }
        const comparison = compare(name, left, right, plan);
        record({ type: 'comparison', name, after, ...comparison });
        if (!comparison.accepted) break;
        basis[name] ??= comparison.basis;
        chosen[name] = after;
      }
      await resize(run, counts, chosen);
    }
    const proposal = recommend({
      model,
      policy,
      limits,
      host,
      counts: chosen,
      observations: basis,
      readyTimes,
      peakConnections,
    });
    const after = await step('mixed', n, plan.validationSeconds, 'mixed validation', 1);
    const problems = validateMixed(before, after, plan);
    if (after.peaks.connections > proposal.connectionBudget)
      problems.push('observed sessions exceed proposed budget');
    for (const [name, observations] of Object.entries(basis)) {
      if (!ports[name]) continue;
      const rule = proposal.services[name];
      const sustained = observations.every((m) => {
        let streak = 0;
        return m.windows.some((w) => {
          const busy =
            w.requests >= policy.minimumRequests &&
            w.p95 >= rule.targetP95Ms &&
            w.cpuPercent >= (rule.apiCpuPercent ?? proposal.apiCpuPercent);
          streak = busy ? streak + 1 : 0;
          return streak >= policy.upSamples;
        });
      });
      if (!sustained) problems.push(name + ' had no repeatable sustained CPU and latency signal');
    }
    if (smoke) problems.push('smoke test only');
    if (
      plan.repeats < 2 ||
      plan.minimumSamples < policy.upSamples ||
      plan.validationSeconds < policy.intervalSeconds * policy.upSamples
    )
      problems.push('insufficient repeats or observation time');
    signal.throwIfAborted();
    return { chosen, problems, proposal, allocation: budget(model, chosen, host, proposal, limits) };
  } finally {
    await resize(run, counts, baseline(), true);
    assertCounts(await client.collect(), baseline());
    record({ type: 'restored' });
  }
}
