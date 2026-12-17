import { parseArgs } from 'node:util';
import {
  chmodSync,
  mkdirSync,
  readFileSync,
  writeFileSync,
  existsSync,
  renameSync,
  appendFileSync,
} from 'node:fs';
import { resolve } from 'node:path';
import { lab, root } from './calibration/lab.mjs';
import { experiment } from './calibration/experiment.mjs';
import { markdown } from './calibration/report.mjs';
import { validatePlan } from './calibration/advisor.mjs';
import { evaluate } from './policy.mjs';
import { exposition } from './control.mjs';
import { serverTimingCsv } from '../../tools/stress-test/find-breaking-point.mjs';

const read = (path) => JSON.parse(readFileSync(path, 'utf8').replace(/^\uFEFF/, ''));
function write(path, data) {
  writeFileSync(path + '.tmp', data);
  if (path.endsWith('.prom') && process.platform !== 'win32') chmodSync(path + '.tmp', 0o644);
  renameSync(path + '.tmp', path);
}

function timingCsv(events) {
  // Phase labels are internal strings and validated service names.
  const rows = ['phase,repeat,' + serverTimingCsv([]).trim()];
  for (const e of events) {
    if (!e.result?.server_latencies_ms) continue;
    for (const line of serverTimingCsv([e.result]).trim().split('\n').slice(1))
      rows.push([e.phase, e.repeat, line].join(','));
  }
  return rows.join('\n') + '\n';
}
async function main() {
  const { values: options } = parseArgs({
    options: {
      project: { type: 'string', default: 'fraud-cal-' + Date.now() },
      port: { type: 'string', default: '18280' },
      plan: { type: 'string' },
      policy: { type: 'string' },
      smoke: { type: 'boolean' },
      full: { type: 'boolean' },
      overlay: { type: 'string' },
      reuse: { type: 'boolean' },
      help: { type: 'boolean' },
    },
  });
  if (options.help) {
    console.log(
      'node deploy/scaling/calibrate.mjs [--smoke] [--project fraud-cal-NAME] [--port 18280] [--reuse] [--plan FILE] [--policy FILE] [--overlay FILE] [--full]',
    );
    return;
  }
  const policy = read(options.policy ?? new URL('policy.json', import.meta.url));
  const plan = read(options.plan ?? new URL('calibration/plan.json', import.meta.url));
  validatePlan(plan);
  if (options.smoke) {
    Object.assign(plan, {
      steps: [2],
      stepSeconds: 14,
      warmupSeconds: 0,
      validationSeconds: 16,
      repeats: 1,
      minimumSamples: 1,
      sampleSeconds: 5,
      minCompleted: 1,
      maxP95Ms: 3000,
      services: ['decision-engine-service'],
      readClients: 1,
    });
    validatePlan(plan);
  }
  const limits = {
    liveReserve: process.env.EC2_LIVE_CONNECTION_RESERVE,
    reportingBudget: process.env.EC2_REPORTING_CONNECTION_BUDGET,
    decisionJobBudget: process.env.EC2_DECISION_JOB_BUDGET,
  };
  const abort = new AbortController();
  for (const s of ['SIGTERM', 'SIGINT']) process.on(s, () => abort.abort());
  if (options.overlay) options.overlay = resolve(options.overlay);
  process.chdir(root);
  const stop = resolve('.local/scaling', options.project, 'stop');
  const watch = setInterval(() => {
    if (existsSync(stop)) abort.abort();
  }, 1000);
  try {
    await lab({ ...options, port: Number(options.port), signal: abort.signal }, async (labCtx) => {
      const { client, dir, tenant } = labCtx;
      const out = resolve(dir, 'run-' + Date.now());
      mkdirSync(out);
      mkdirSync(resolve(dir, 'metrics'), { recursive: true });
      if (process.platform !== 'win32') chmodSync(resolve(dir, 'metrics'), 0o755);
      const metrics = resolve(dir, 'metrics/fraud.prom');
      console.log('Report directory', out);
      const events = [];
      const report = {
        project: client.project,
        fixture: tenant.fixture,
        rules: tenant.rules,
        plan,
        policy,
        limits,
        smoke: Boolean(options.smoke),
        events,
      };
      function record(e) {
        events.push(e);
        appendFileSync(resolve(out, 'events.jsonl'), JSON.stringify(e) + '\n');
        if (e.type === 'step') {
          const s = e.result;
          console.log(
            e.phase,
            e.repeat,
            s.workers + ' clients',
            s.achieved_rps + ' per second',
            s.latencies_ms.e2e.p95 + ' ms p95',
            s.holds.join(', '),
          );
        } else console.log(e.type, e.name ?? '', e.after ?? '', e.reason ?? '');
      }
      function publish(sample) {
        const decision = evaluate(client.model, sample, policy, limits);
        write(metrics, exposition(sample, decision, false));
      }
      try {
        const result = await experiment({
          ...labCtx,
          signal: abort.signal,
          smoke: report.smoke,
          plan,
          policy,
          limits,
          record,
          publish,
        });
        Object.assign(report, result);
        if (!result.problems.length) {
          write(resolve(out, 'policy.json'), JSON.stringify(result.proposal, null, 2) + '\n');
          console.log('Observe-only policy written');
        } else {
          console.log('Policy withheld', result.problems.join(', '));
          if (!options.smoke) process.exitCode = 2;
        }
      } catch (error) {
        report.failure = error.message;
        throw error;
      } finally {
        write(metrics, 'fraud_collector_healthy 0\n');
        write(resolve(out, 'report.json'), JSON.stringify(report, null, 2) + '\n');
        write(resolve(out, 'report.md'), markdown(report));
        write(resolve(out, 'server-timing.csv'), timingCsv(events));
      }
    });
  } finally {
    clearInterval(watch);
  }
}

main().catch((e) => {
  console.error(e.message);
  process.exitCode = 1;
});
