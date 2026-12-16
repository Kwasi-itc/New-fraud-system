import { readFileSync } from 'node:fs';
import { isAbsolute, relative, resolve } from 'node:path';
import { pathToFileURL } from 'node:url';

const scalable = new Set([
  'frontend', 'auth-service', 'data-model-service', 'data-model-worker',
  'ingestion-service', 'ingestion-worker', 'decision-engine-service', 'decision-engine-worker',
  'case-manager-service', 'case-manager-worker',
  'screening-service', 'screening-worker', 'screening-case-delivery-worker',
]);
const locallyVerifiedReplicas = 2;

function positiveInteger(value) {
  const number = Number(value);
  return Number.isSafeInteger(number) && number > 0 ? number : undefined;
}

function urlPool(url) {
  try {
    return positiveInteger(new URL(url).searchParams.get('pool_max_conns'));
  } catch {
    return undefined;
  }
}

function servicePool(name, service, trainerJobs, reviewerJobs) {
  const env = service.environment ?? {};
  const databasePool = urlPool(env.DATABASE_URL);
  switch (name) {
    case 'auth-service': return 5;
    case 'keycloak': return positiveInteger(env.KC_DB_POOL_MAX_SIZE);
    case 'anomaly-trainer': return 2 + trainerJobs;
    case 'screening-source-worker': return 4;
    // Scheduler scan, manual listener and reservation, plus one per active review.
    case 'adaptation-review-service': return 3 + reviewerJobs;
    case 'case-manager-service':
    case 'case-manager-worker': return positiveInteger(env.DB_POOL_MAX_CONNS);
    case 'data-model-service':
    case 'data-model-worker': return databasePool;
    case 'decision-engine-service':
    case 'decision-engine-worker': return positiveInteger(env.DATABASE_MAX_CONNS) ?? databasePool;
    case 'ingestion-service': {
      const writer = positiveInteger(env.DATABASE_MAX_CONNS) ?? databasePool;
      const reader = env.READ_DATABASE_URL
        ? positiveInteger(env.READ_DATABASE_MAX_CONNS) ?? urlPool(env.READ_DATABASE_URL)
        : 0;
      return writer + reader;
    }
    case 'ingestion-worker': return positiveInteger(env.WORKER_DATABASE_MAX_CONNS)
        ?? urlPool(env.WORKER_DATABASE_URL || env.DATABASE_URL);
    case 'screening-service':
    case 'screening-worker':
    case 'screening-case-delivery-worker': {
      const primary = positiveInteger(env.DATABASE_MAX_CONNS) ?? databasePool;
      const privateLists = env.PRIVATE_LIST_DATABASE_URL || env.PRIVATE_LIST_DATABASE_URL_FILE ? 2 : 0;
      return primary + privateLists;
    }
    default:
      if (name.endsWith('-migrate') || name === 'keycloak-db-init') return 0;
      return Object.entries(env).some(([key, value]) => value && /DATABASE_URL(?:_FILE)?$/.test(key)) ? undefined : 0;
  }
}

export function replicaBudget(services, { schema, legacy, maxConnections, reservedConnections, trainerJobs = 8, reviewerJobs = 10 }) {
  const counts = new Map(Object.entries(services).map(([name, service]) => [name, service.scale ?? service.deploy?.replicas ?? 1]));
  let highestRequested = 1;
  for (const name of scalable) {
    if (!counts.has(name)) continue;
    const count = counts.get(name);
    if (!Number.isSafeInteger(count) || count < 1) throw new Error(`${name} requires a positive whole-number replica count.`);
    if (count > 1 && (services[name].ports?.length || services[name].container_name)) {
      throw new Error(`${name} needs internal-only ports and unique container names before adding a replica.`);
    }
    highestRequested = Math.max(highestRequested, count);
  }
  if (counts.get('auth-service') > 1 && (schema !== 9 || legacy)) {
    throw new Error('Complete the Auth v9 cutover with one replica before adding Auth replicas.');
  }
  if (highestRequested === 1) return;

  let required = 0;
  for (const [name, service] of Object.entries(services)) {
    const cap = servicePool(name, service, trainerJobs, reviewerJobs);
    if (!Number.isSafeInteger(cap)) throw new Error(`Set or account for the database pool limit for ${name} before adding a replica.`);
    required += counts.get(name) * cap;
  }
  const available = maxConnections - Math.max(20, reservedConnections);
  if (required > available) {
    throw new Error(`Configured pool limits require ${required} connections. PostgreSQL allows ${available} after its deployment reserve.`);
  }
  return { required, available, highestRequested };
}

function jobLimit(service, hostRoot, target, key, max) {
  const mount = service?.volumes?.find(volume => volume.target === target);
  if (!mount || !hostRoot) return max;
  const source = relative(hostRoot, mount.source);
  if (source === '..' || source.startsWith('../') || isAbsolute(source)) return max;
  try {
    const config = JSON.parse(readFileSync(resolve('/workspace', source), 'utf8'));
    return positiveInteger(config[key] ?? 1) ?? max;
  } catch {
    return max;
  }
}

if (process.argv[1] && import.meta.url === pathToFileURL(process.argv[1]).href) {
  const [schema, legacy, maxConnections, reservedConnections] = process.argv.slice(2).map(Number);
  let model;
  try {
    model = JSON.parse(readFileSync(0, 'utf8'));
  } catch {
    console.error('Could not read the resolved EC2 Compose model.');
    process.exit(1);
  }
  try {
    const hostRoot = process.argv[6];
    const trainerJobs = jobLimit(model.services['anomaly-trainer'], hostRoot, '/etc/anomaly-trainer/service.json', 'max_concurrent_jobs', 8);
    const reviewerJobs = jobLimit(model.services['adaptation-review-service'], hostRoot, '/etc/adaptation-review/service.json', 'max_concurrent_tenants', 10);
    const budget = replicaBudget(model.services, { schema, legacy, maxConnections, reservedConnections, trainerJobs, reviewerJobs });
    if (budget) {
      console.log(`Configured steady-state pools: ${budget.required} of ${budget.available} PostgreSQL connections after reserve.`);
      console.log(`Highest requested replica count: ${budget.highestRequested}. Highest verified locally: ${locallyVerifiedReplicas} replicas per service.`);
      if (budget.highestRequested > locallyVerifiedReplicas) {
        console.warn('The requested replica count exceeds the local failover tests. Validate it under load in the target environment.');
      }
    }
  } catch (error) {
    console.error(error.message);
    process.exitCode = 1;
  }
}
