import { execFile } from 'node:child_process';
import { fileURLToPath } from 'node:url';
import { promisify } from 'node:util';
import { setTimeout as delay } from 'node:timers/promises';

const exec = promisify(execFile);
const file = fileURLToPath(new URL('monitoring.yml', import.meta.url));
const dashboard = 'fraud-scaling';

function port(value) {
  if (!/^[1-9]\d{3,4}$/.test(value) || +value < 1024 || +value > 65535)
    throw Error('Choose a monitoring port from 1024 to 65535');
  return Number(value);
}

export function monitoring(project, env = process.env) {
  if (!/^[a-z0-9][a-z0-9_-]*$/.test(project)) throw Error('Invalid monitoring project');
  const demo = project === 'fraud-open-demo';
  const grafana = port(env.SCALING_GRAFANA_PORT || (demo ? '13001' : '13000'));
  const prometheus = port(env.SCALING_PROMETHEUS_PORT || (demo ? '19091' : '19090'));
  if (grafana === prometheus) throw Error('Grafana and Prometheus need different ports');
  const base = 'http://127.0.0.1:' + grafana;
  return {
    project,
    grafana,
    prometheus,
    base,
    url: base + '/d/' + dashboard,
    args: ['compose', '-p', project + '-monitor', '-f', file],
    env: {
      ...env,
      SCALING_PROJECT: project,
      SCALING_GRAFANA_PORT: String(grafana),
      SCALING_PROMETHEUS_PORT: String(prometheus),
    },
  };
}

async function compose(config, ...args) {
  try {
    return (
      await exec('docker', [...config.args, ...args], {
        env: config.env,
        windowsHide: true,
        timeout: 180000,
      })
    ).stdout.trim();
  } catch (error) {
    const reason = /port is already allocated|address already in use|ports are not available/i.test(
      error.stderr,
    )
      ? 'Port in use. Choose SCALING_GRAFANA_PORT and SCALING_PROMETHEUS_PORT.'
      : 'Check Docker, monitoring images and project ' + config.project + '-monitor.';
    throw Error('Monitoring ' + args[0] + ' failed. ' + reason);
  }
}

export async function checkMonitoring(config, model, run = compose) {
  const ports = [config.grafana, config.prometheus];
  for (const [name, service] of Object.entries(model)) {
    if (service.ports?.some((p) => ports.includes(Number(p.published))))
      throw Error('Monitoring port overlaps ' + name + '. Choose separate monitoring ports.');
  }
  await run(config, 'config', '--quiet');
}

// Verify the provisioned dashboard and a scrape of THIS controller's first
// snapshot. A previous run's healthy gauge can be hours out of date.
export async function verifyMonitoring(config, timestamp, get = fetch) {
  async function json(url) {
    const response = await get(url, { signal: AbortSignal.timeout(3000), redirect: 'error' });
    if (!response.ok) throw Error('HTTP ' + response.status);
    return response.json();
  }
  const query = '/api/v1/query?query=fraud_snapshot_timestamp_seconds';
  const [board, direct, proxied] = await Promise.all([
    json(config.base + '/api/dashboards/uid/' + dashboard),
    json('http://127.0.0.1:' + config.prometheus + query),
    json(config.base + '/api/datasources/proxy/uid/fraud' + query),
  ]);
  const fresh = (result) =>
    result?.status === 'success' &&
    result.data?.result?.length === 1 &&
    Number(result.data.result[0].value?.[1]) === timestamp;
  return board?.dashboard?.uid === dashboard && fresh(direct) && fresh(proxied);
}

export async function startMonitoring(
  config,
  timestamp,
  signal,
  { run = compose, verify = verifyMonitoring, pause = delay, attempts = 30 } = {},
) {
  console.log(
    'Starting monitoring for ' + config.project + ' on ports ' + config.grafana + ' and ' + config.prometheus,
  );
  await run(config, 'up', '-d', '--wait', '--wait-timeout', '90');
  let reason = 'No matching controller snapshot';
  for (let i = 0; i < attempts; i++) {
    signal.throwIfAborted();
    try {
      if (await verify(config, timestamp)) return;
      reason = 'No matching controller snapshot';
    } catch (e) {
      reason = e.message;
    }
    if (i + 1 < attempts) await pause(2000, undefined, { signal });
  }
  throw Error(
    'Monitoring did not become ready. ' +
      reason +
      '. Check ' +
      config.project +
      '-monitor and retry monitor.',
  );
}
