import { names, ports } from '../policy.mjs';

const num = (n) => Number(n.toFixed(2));

export function markdown(report) {
  const { project, fixture, rules, plan, events, proposal, allocation, failure, problems } = report;
  const setup = events.find((e) => e.type === 'setup');
  const lines = [
    '# Docker calibration for ' + project,
    '',
    failure
      ? '**Stopped**  ' + failure
      : problems.length
        ? '**Policy withheld**  ' + problems.join(', ')
        : '**Ready for observation**  Review policy.json on a matching deployment before enabling automatic changes.',
    '',
    events.some((e) => e.type === 'restored')
      ? 'All managed replicas returned to one.'
      : 'Replica restoration was not confirmed. Inspect the project.',
    '',
    'Wallet ' +
      fixture +
      ' with ' +
      rules +
      ' rules. Each transaction includes ingestion and a decision. The other API tests cover list reads only.',
    '',
    'The plan uses ' +
      plan.repeats +
      ' repeat(s), ' +
      plan.stepSeconds +
      ' seconds per load level and ' +
      plan.validationSeconds +
      ' seconds per mixed check. The p95 target is ' +
      plan.maxP95Ms +
      ' ms and the error ceiling is ' +
      plan.maxErrorPct +
      '%.' +
      (plan.targetTps
        ? ' Target throughput is ' + plan.targetTps + ' transactions/s.'
        : ' No minimum TPS was specified.'),
    '',
  ];
  if (setup) {
    lines.push(
      '## Host and shared database',
      '',
      setup.host.cpus +
        ' logical CPUs, ' +
        num(setup.host.memory / 2 ** 30) +
        ' GiB RAM, PostgreSQL max_connections ' +
        setup.host.maxConnections +
        '.',
      '',
      'Baseline pools allow ' +
        setup.allocation.required +
        ' connections. The test ceiling is ' +
        setup.allocation.ceiling +
        '.',
    );
    if (allocation)
      lines.push(
        '',
        'At the selected counts the pools allow ' +
          allocation.required +
          ' connections. Live APIs use up to ' +
          allocation.live +
          ', background processes ' +
          allocation.background +
          '. Proposed ceiling ' +
          allocation.ceiling +
          '. Decision job slots ' +
          allocation.decisionJobs +
          '.',
      );
    lines.push(
      '',
      '## Service settings',
      '',
      'Counts are provisional whenever the policy is withheld. CPU limits and pool sizes stayed fixed for this run.',
      '',
      '| Service | CPUs per copy | Selected max | Scale-out conditions | Evidence |',
      '|---|---:|---:|---|---|',
    );
    for (const name of names) {
      const tested = events.filter((e) => e.type === 'comparison' && e.name === name);
      const evidence =
        tested
          .map(
            (e) =>
              (e.after > 1 ? '×' + e.after + ' ' : '') +
              e.reason +
              (e.gain == null ? '' : ' (' + (e.metric ?? 'gain') + ' ' + num(e.gain) + '%)'),
          )
          .join(', ') || 'No comparison';
      const r = proposal?.services[name];
      const threshold =
        !r || r.max === 1
          ? 'Held'
          : ports[name]
            ? 'CPU ≥ ' + (r.apiCpuPercent ?? proposal.apiCpuPercent) + '%, p95 ≥ ' + r.targetP95Ms + ' ms'
            : 'Oldest job ≥ ' + r.oldestSeconds + ' s';
      lines.push(
        '| ' + [name, setup.resources[name].cpus, r?.max ?? '—', threshold, evidence].join(' | ') + ' |',
      );
    }
  }
  const mixed = events.filter((e) => e.type === 'step' && e.result.kind === 'mixed');
  if (mixed.length === 2) {
    const [base, trial] = mixed.map((e) => e.result);
    const metric = (label, a, b) => {
      lines.push('| ' + [label, num(a), num(b)].join(' | ') + ' |');
    };
    lines.push(
      '',
      '## Mixed workload',
      '',
      '| Metric | One of each | Selected counts |',
      '|---|---:|---:|',
    );
    metric('Wallet transactions/s', base.achieved_rps, trial.achieved_rps);
    metric('Wallet p95 ms', base.latencies_ms.e2e.p95, trial.latencies_ms.e2e.p95);
    if (base.side && trial.side) {
      metric('Reads/s', base.side.achieved_rps, trial.side.achieved_rps);
      for (const [name, route] of Object.entries(base.side.routes)) {
        const next = trial.side.routes[name];
        if (next) metric(name + ' read p95 ms', route.p95, next.p95);
      }
    }
    for (const name of names) {
      if (ports[name]) continue;
      const a = base.services[name], b = trial.services[name];
      if (!a || !b || !(a.due || b.due)) continue;
      metric(name + ' jobs waiting at end', a.endDue, b.endDue);
      metric(name + ' oldest wait at end (s)', a.endOldest, b.endOldest);
    }
    lines.push('', 'A throughput drop above 5% or a p95 increase above 10% fails the mixed comparison. Queue counts include jobs ready to run and are capped at 1,000.');
  }
  lines.push(
    '',
    '## Measurements',
    '',
    'Throughput counts successful transactions per second for Wallet and mixed tests, or reads per second for individual list tests. p95 is client time. Sessions and CPU are sampled peaks.',
    '',
    '| Phase | Repeat | Clients | OK | Errors | Throughput | p95 ms | Host CPU % | DB cores | Sessions | Holds |',
    '|---|---:|---:|---:|---:|---:|---:|---:|---:|---:|---|',
  );
  for (const { phase, repeat, result: s } of events.filter((e) => e.type === 'step')) {
    lines.push(
      '| ' +
        [
          phase,
          repeat,
          s.workers,
          s.ok_requests,
          s.error_requests,
          num(s.achieved_rps),
          s.latencies_ms.e2e.p95,
          num(s.peaks.cpuPercent),
          num(s.peaks.databaseCpus),
          s.peaks.connections,
          s.holds.join(', ') || '—',
        ].join(' | ') +
        ' |',
    );
  }
  lines.push(
    '',
    'Use report.json for per-service CPU, queue and pool measurements and the full timing breakdown. These measurements apply to this fixture, machine and workload only.',
    '',
  );
  return lines.join('\n');
}
