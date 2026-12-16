import { existsSync, mkdirSync, readFileSync, writeFileSync, createWriteStream } from 'node:fs';
import { spawn, spawnSync } from 'node:child_process';
import { pipeline } from 'node:stream/promises';
import path from 'node:path';
import { fileURLToPath } from 'node:url';

const root = fileURLToPath(new URL('../', import.meta.url));
const args = process.argv.slice(2);
const portIndex = args.indexOf('--port');
const requestedPort = portIndex >= 0 ? args[portIndex + 1] : undefined;
if ((portIndex >= 0 && requestedPort === undefined) || args.some((arg, i) => !['--port', '--prepare-only', '--skip-build'].includes(arg) && !(portIndex >= 0 && i === portIndex + 1))) {
  throw new Error('Usage: node docker/setup-postgres.mjs [--port 8088] [--prepare-only] [--skip-build]');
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
writeFileSync(envFile, Object.entries(config).map(([key, value]) => `${key}=${quote(value)}`).join('\n') + '\n', { mode: 0o600 });
console.log('Open workspace configured in .local/postgres-open. Anyone who can reach it can modify all tenants.');
const compose = ['compose', '--env-file', envFile, '-p', 'fraud-open', '-f', 'docker-compose.yml', '-f', 'docker-compose.gateway.yml'];
function docker(extra, options = {}) {
  const result = spawnSync('docker', [...compose, ...extra], { cwd: root, stdio: 'inherit', ...options, env: { ...process.env, ...options.env, ...config } });
  if (result.error) throw result.error;
  if (result.status !== 0) throw new Error('Docker command failed; no data volumes were removed.');
  return result;
}
docker(['config', '--quiet']);
if (args.includes('--prepare-only')) process.exit(0);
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
if (!args.includes('--skip-build')) docker(['build', '--parallel'], { env: { ...process.env, COMPOSE_PARALLEL_LIMIT: '2' } });
docker(['up', '-d', '--wait', '--wait-timeout', '300']);
console.log(`Open http://localhost:${port}/tenants to select a tenant.`);
