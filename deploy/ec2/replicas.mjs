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

const backgroundServices = new Set([
  'data-model-worker', 'ingestion-worker', 'decision-engine-worker', 'case-manager-worker',
  'screening-worker', 'screening-case-delivery-worker', 'screening-source-worker',
  'anomaly-trainer', 'adaptation-review-service',
]);

export function replicaBudget(services, {
  schema, legacy, maxConnections, reservedConnections, trainerJobs = 8, reviewerJobs = 10,
  liveReserve = 30, decisionJobBudget, reportingBudget,
}) {
  if (!Number.isSafeInteger(maxConnections) || maxConnections < 1 ||
      !Number.isSafeInteger(reservedConnections) || reservedConnections < 0 ||
      !positiveInteger(liveReserve)) {
    throw new Error('Invalid database connection or live traffic reserve settings.');
  }
  const counts = new Map(Object.entries(services).map(([name, service]) => [name, service.scale ?? service.deploy?.replicas ?? 1]));
  let highestRequested = 1;
  for (const [name, count] of counts) {
    if (!Number.isSafeInteger(count) || count < 1) throw new Error(`${name} requires a positive whole-number replica count.`);
    if (scalable.has(name) && count > 1 && (services[name].ports?.length || services[name].container_name)) {
      throw new Error(`${name} needs internal-only ports and unique container names before deployment.`);
    }
    highestRequested = Math.max(highestRequested, count);
  }
  if (counts.get('auth-service') > 1 && (schema !== 9 || legacy)) {
    throw new Error('Complete the Auth v9 cutover with one replica before adding Auth replicas.');
  }

  let required = 0;
  let background = 0;
  let decisionJobs = 0;
  for (const [name, service] of Object.entries(services)) {
    const cap = servicePool(name, service, trainerJobs, reviewerJobs);
    if (!Number.isSafeInteger(cap) || cap < 0) throw new Error(`Set or account for the database pool limit for ${name} before deployment.`);
    const total = counts.get(name) * cap;
    if (!Number.isSafeInteger(total)) throw new Error(`Invalid pool total for ${name}.`);
    required += total;
    if (backgroundServices.has(name)) background += total;
    if (name === 'ingestion-worker' && service.environment?.ENABLE_ROLLUP_AGGREGATES === 'true') {
      const scans = positiveInteger(service.environment.ROLLUP_QUEUE_WORKERS ?? 1);
      const applies = positiveInteger(service.environment.ROLLUP_APPLY_QUEUE_WORKERS ?? 1);
      if (!scans || !applies || cap < 3 + scans + applies) {
        throw new Error('Ingestion worker pool must cover both rollup queues and three additional connections.');
      }
    }
    if (name === 'decision-engine-worker') {
      const limit = service.environment?.WORKER_ACTIVE_JOB_LIMIT;
      const slots = limit == null ? cap - 2 : positiveInteger(limit);
      if (!slots || slots < 1 || slots > cap - 2) {
        throw new Error('Decision worker needs a positive active job limit and two extra connections for River.');
      }
      decisionJobs = slots * counts.get(name);
    }
  }
  for (const name of ['decision-engine-service', 'decision-engine-worker']) {
    const env = services[name]?.environment ?? {};
    const enabled = value => /^(true|1|yes|on)$/i.test(value);
    if (!enabled(env.ENABLE_ROLLUP_AGGREGATES) && !enabled(env.ROLLUP_SHADOW_MODE)) continue;
    if (env.TENANT_DATA_READ_MODE !== 'direct_db' ||
        ['ingestion-service', 'ingestion-worker'].some(key =>
          services[key]?.environment?.ENABLE_ROLLUP_AGGREGATES?.toLowerCase() !== 'true')) {
      throw new Error(`${name} rollups require direct_db and enabled Ingestion API and worker rollups.`);
    }
    if (!/^[1-9]/.test(env.AGGREGATE_SQL_STATEMENT_TIMEOUT ?? '')) {
      throw new Error(`${name} rollups need a bounded aggregate SQL timeout.`);
    }
  }
  const available = maxConnections - Math.max(20, reservedConnections);
  if (required > available) {
    throw new Error(`Configured pool limits require ${required} connections. PostgreSQL allows ${available} after its deployment reserve.`);
  }
  const live = required - background;
  const backgroundLimit = available - Math.max(live, Number(liveReserve));
  if (background > backgroundLimit) {
    throw new Error(`Background pools require ${background} connections. Only ${backgroundLimit} remain after protecting live traffic.`);
  }
  if (decisionJobBudget != null && (!positiveInteger(decisionJobBudget) || decisionJobs > Number(decisionJobBudget))) {
    throw new Error(`Decision workers allow ${decisionJobs} concurrent jobs. Check EC2_DECISION_JOB_BUDGET.`);
  }
  const budget = { required, available, highestRequested, live, background, backgroundLimit, decisionJobs };
  const reporting = services['decision-engine-service']?.environment;
  if (reporting?.REPORTING_DATABASE_URL) {
    const size = positiveInteger(reporting.REPORTING_DATABASE_MAX_CONNS ?? 2);
    const total = counts.get('decision-engine-service') * size;
    if (!size || !Number.isSafeInteger(total) || !positiveInteger(reportingBudget) || total > Number(reportingBudget)) {
      throw new Error('Reporting pools exceed the reader allocation or lack a valid EC2_REPORTING_CONNECTION_BUDGET.');
    }
    budget.reporting = total;
  }
  return budget;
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
    const budget = replicaBudget(model.services, {
      schema, legacy, maxConnections, reservedConnections, trainerJobs, reviewerJobs,
      liveReserve: process.env.EC2_LIVE_CONNECTION_RESERVE,
      decisionJobBudget: process.env.EC2_DECISION_JOB_BUDGET,
      reportingBudget: process.env.EC2_REPORTING_CONNECTION_BUDGET,
    });
    console.log(`Configured steady-state pools: ${budget.required} of ${budget.available} PostgreSQL connections after reserve.`);
    console.log(`Live pools: ${budget.live}. Background pools: ${budget.background} of ${budget.backgroundLimit}. Decision job slots: ${budget.decisionJobs}.`);
    console.log(`Highest requested replica count: ${budget.highestRequested}. Highest verified locally: ${locallyVerifiedReplicas} replicas per service.`);
    if (budget.reporting) console.log(`Reporting pools: ${budget.reporting} of ${process.env.EC2_REPORTING_CONNECTION_BUDGET} reader connections.`);
    if (budget.highestRequested > locallyVerifiedReplicas) {
      console.warn('The requested replica count exceeds the local failover tests. Validate it under load in the target environment.');
    }
  } catch (error) {
    console.error(error.message);
    process.exitCode = 1;
  }
}
