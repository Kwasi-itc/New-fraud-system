import { existsSync, mkdirSync, readFileSync, writeFileSync, createWriteStream } from 'node:fs';
import { spawn, spawnSync } from 'node:child_process';
import { pipeline } from 'node:stream/promises';
import path from 'node:path';
import { fileURLToPath } from 'node:url';
import { parseArgs } from 'node:util';

const root = fileURLToPath(new URL('../', import.meta.url));
const { values: options } = parseArgs({ options: {
  port: { type: 'string' }, 'prepare-only': { type: 'boolean' }, 'skip-build': { type: 'boolean' },
  monitor: { type: 'boolean' }, 'monitor-only': { type: 'boolean' },
  policy: { type: 'string' }, apply: { type: 'boolean' },
} });
const requestedPort = options.port;
const resume = options['monitor-only'];
const monitored = options.monitor || resume;
if ((options.apply || options.policy) && !monitored) throw Error('Use --monitor or --monitor-only with --policy and --apply');
if (resume && (options.monitor || requestedPort || options['prepare-only'] || options['skip-build']))
  throw Error('Use --monitor-only with the existing deployment settings');
if (existsSync(path.join(root, '.local/scaling/fraud-open/controller.lock'))) {
  throw Error('Stop the fraud-open controller before changing this deployment.');
}
function parse(file) {
  if (!existsSync(file)) return {};
  return Object.fromEntries(readFileSync(file, 'utf8').split(/\r?\n/).flatMap(line => {
    const match = line.match(/^([A-Z][A-Z0-9_]*)=(.*)$/);
    if (!match) return [];
    let value = match[2].trim();
    if (/^(['"]).*\1$/.test(value)) value = value.slice(1, -1);
    return [[match[1], value]];
  }));
}
const directory = path.join(root, '.local/postgres-open');
const envFile = path.join(directory, 'compose.env');
if (resume && !existsSync(envFile)) throw Error('Run setup-postgres.mjs --monitor first');
const config = parse(envFile);
const port = Number(requestedPort ?? config.POSTGRES_GATEWAY_PORT ?? 8088);
if (!Number.isInteger(port) || port < 1024 || port > 65535) throw new Error('Port must be between 1024 and 65535.');
Object.assign(config, {
  COMPOSE_PROJECT_NAME: 'fraud-open',
  COMPOSE_PROFILES: 'screening-worker',
  POSTGRES_GATEWAY_PORT: String(port),
  POSTGRES_DATA_VOLUME_NAME: 'fraud-open_postgres_data',
  FRAUD_INTERNAL_NETWORK: 'fraud-open_internal',
});
mkdirSync(directory, { recursive: true });
const quote = value => `'${value.replaceAll("'", "\\'")}'`;
if (!resume) writeFileSync(envFile, Object.entries(config).map(([key, value]) => `${key}=${quote(value)}`).join('\n') + '\n', { mode: 0o600 });
console.log('Open workspace configured in .local/postgres-open. Anyone who can reach it can modify all tenants.');
const compose = ['compose', '--env-file', envFile, '-p', 'fraud-open', '-f', 'docker-compose.yml', '-f', 'docker-compose.gateway.yml'];
if (monitored) compose.push('-f', 'deploy/scaling/services.yml', '--profile', 'screening-worker');
const policy = options.policy ? ['--policy', path.resolve(options.policy)] : [];
async function controller(preflight = false) {
  const { runController } = await import('../deploy/scaling/run.mjs');
  process.chdir(root);
  Object.assign(process.env, config);
  await runController(['--monitor', ...(preflight ? ['--preflight'] : []), ...policy,
    ...(options.apply ? ['--apply'] : []), '--', ...compose.slice(1)]);
}
function docker(extra, options = {}) {
  const result = spawnSync('docker', [...compose, ...extra], { cwd: root, stdio: 'inherit', ...options, env: { ...process.env, ...options.env, ...config } });
  if (result.error) throw result.error;
  if (result.status !== 0) throw new Error('Docker command failed; no data volumes were removed.');
  return result;
}
docker(['config', '--quiet']);
if (resume) {
  await controller();
  process.exit(0);
}
if (monitored) await controller(true);
if (options['prepare-only']) process.exit(0);
docker(['up', '-d', '--wait', 'postgres']);
// Back up the PostgreSQL application database before additive service migrations.
const backup = path.join(directory, `before-start-${new Date().toISOString().replaceAll(/[:.]/g, '-')}.dump`);
const dump = spawn('docker', [...compose, 'exec', '-T', 'postgres', 'pg_dump', '-U', 'fraud', '-d', 'fraud', '-Fc'], { cwd: root, stdio: ['ignore', 'pipe', 'inherit'], env: { ...process.env, ...config } });
const completion = new Promise((resolve, reject) => {
  dump.once('error', reject);
  dump.once('exit', code => code === 0 ? resolve() : reject(new Error('PostgreSQL backup failed. Startup halted before migrations.')));
});
await Promise.all([pipeline(dump.stdout, createWriteStream(backup, { mode: 0o600, flags: 'wx' })), completion]);
console.log('Private PostgreSQL backup saved before service migrations.');
if (!options['skip-build']) docker(['build', '--parallel'], { env: { ...process.env, COMPOSE_PARALLEL_LIMIT: '2' } });
docker(['up', '-d', '--wait', '--wait-timeout', '300']);
console.log(`Open http://localhost:${port}/tenants to select a tenant.`);
if (monitored) await controller();
