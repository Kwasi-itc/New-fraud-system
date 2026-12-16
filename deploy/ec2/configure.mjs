import { provisionPlatformKeys, validatePlatformKeys } from '../../backend/auth-service/scripts/platform-keys.mjs';
import { randomBytes, generateKeyPairSync, createPublicKey } from 'node:crypto';
import { existsSync, mkdirSync, readFileSync, writeFileSync, chmodSync } from 'node:fs';
import path from 'node:path';
import { fileURLToPath } from 'node:url';
import { isIPv4 } from 'node:net';

export const project = 'fraud-ec2';
export const defaultVolume = 'fraud-ec2_postgres_data';
const serviceProfiles = JSON.parse(readFileSync(fileURLToPath(new URL('../../backend/platform-auth/services.json',import.meta.url)),'utf8'));
const baseIdentityFiles = ['auth.env','keycloak.env','database.env','platform.env','invitations.env','platform-private.pem'];
export const identityFiles = [...baseIdentityFiles,'public-keys.json','platform-public.json',...serviceProfiles.flatMap(profile=>[`${profile.id}.env`,`${profile.id}-private.pem`])];
const secret = () => randomBytes(32).toString('hex');
const retiredIntegrationKeys = ['SERVICE_AUTH_TOKEN', 'CASE_SERVICE_AUTH_TOKEN', 'WORKFLOW_AUTHORING_TOKEN', 'SCREENING_AUTHORING_TOKEN', 'SCREENING_INTAKE_TOKEN', 'SCREENING_CALLBACK_TOKEN', 'SCREENING_OPERATOR_TOKEN','CASE_SERVICE_TENANT_IDS'];
const read = file => readFileSync(file, 'utf8');
// Pinned on every run: the pool must cover the queue concurrency it serves.
export const decisionWorkerSizing = Object.freeze({
  DECISION_SCHEDULED_EXECUTION_QUEUE_WORKERS: '2', DECISION_ASYNC_EXECUTION_QUEUE_WORKERS: '2',
  DECISION_ASYNC_EXECUTION_CALLBACK_QUEUE_WORKERS: '1', DECISION_WORKFLOW_DISPATCH_QUEUE_WORKERS: '1',
  DECISION_SCREENING_DISPATCH_QUEUE_WORKERS: '1', DECISION_SCORING_DISPATCH_QUEUE_WORKERS: '1',
  DECISION_OUTBOX_QUEUE_WORKERS: '1', DECISION_MONITOR_QUEUE_WORKERS: '2', DECISION_MONITOR_REPLAY_QUEUE_WORKERS: '1',
  DECISION_WORKER_DATABASE_MAX_CONNS: '22', DECISION_WORKER_ACTIVE_JOB_LIMIT: '20',
});

export function readEnv(file) {
  if (!existsSync(file)) return {};
  const result = {};
  for (const line of read(file).split(/\r?\n/)) {
    if (!line.trim() || line.startsWith('#')) continue;
    const match = line.match(/^([A-Z][A-Z0-9_]*)=(.*)$/);
    if (!match || Object.hasOwn(result, match[1])) throw new Error('Invalid or duplicate deployment configuration key.');
    let value = match[2];
    if (value.startsWith("'") && value.endsWith("'")) value = value.slice(1, -1).replaceAll("\\'", "'");
    result[match[1]] = value;
  }
  return result;
}

export function serializeEnv(values) {
  return Object.entries(values).map(([key, value]) => {
    if (/[\r\n\0]/.test(value)) throw new Error('Configuration values must be single-line.');
    return `${key}='${value.replaceAll("'", "\\'")}'`;
  }).join('\n') + '\n';
}

export function validateDomain(domain) {
  if (typeof domain !== 'string' || domain.length > 253 || domain !== domain.toLowerCase() || !domain.includes('.') || /^\d+\.\d+\.\d+\.\d+$/.test(domain) || domain.endsWith('.localhost') || !domain.split('.').every(label => /^[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?$/.test(label))) {
    throw new Error('Use a lowercase DNS hostname without scheme, port, path or IP address.');
  }
  return domain;
}

export function renderGateway(base, domain) {
  validateDomain(domain);
  return renderFixedGateway(base, domain, 'https', '443');
}

const rfc1918 = /^(10\.|192\.168\.|172\.(1[6-9]|2[0-9]|3[01])\.)/;

function privateOrigin(ip, port, publicIp) {
  if (typeof ip !== 'string' || !isIPv4(ip) || !rfc1918.test(ip)) {
    throw new Error('Use a private IPv4 address (10/8, 172.16/12 or 192.168/16).');
  }
  if (publicIp && (!isIPv4(publicIp) || rfc1918.test(publicIp) || /^(0\.|127\.|169\.254\.)/.test(publicIp) || Number(publicIp.split('.')[0]) >= 224)) {
    throw new Error('Use the EC2 public IPv4 address for --public-ip.');
  }
  if (port !== '80' && (!/^[1-9][0-9]{3,4}$/.test(port) || Number(port) < 1024 || Number(port) > 65535)) throw new Error('Use HTTP port 80 or a port between 1024 and 65535.');
  return new URL(`http://${publicIp || ip}:${port}`).origin;
}

function renderFixedGateway(base, authority, scheme, port) {
  for (const marker of ['proxy_set_header Host $http_host;', 'proxy_set_header X-Forwarded-Proto $scheme;', 'proxy_set_header X-Forwarded-Port $forwarded_port;']) {
    if (!base.includes(marker)) throw new Error('Gateway template changed; review HTTPS forwarding before deployment.');
  }
  return base
    .replace('proxy_set_header Connection "";', 'proxy_set_header Connection "";\n        proxy_set_header Forwarded "";')
    .replaceAll('proxy_set_header Host $http_host;', `proxy_set_header Host ${authority};`)
    .replaceAll('proxy_set_header X-Forwarded-Host $http_host;', `proxy_set_header X-Forwarded-Host ${authority};`)
    .replaceAll('proxy_set_header X-Forwarded-Proto $scheme;', `proxy_set_header X-Forwarded-Proto ${scheme};`)
    .replaceAll('proxy_set_header X-Forwarded-Port $forwarded_port;', `proxy_set_header X-Forwarded-Port ${port};`)
    // Stock nginx diagnostic errors can include entire OAuth callback URLs.
    // Sanitized access logs still record upstream status and duration.
    .replace('error_log /dev/stderr warn;', 'error_log /dev/stderr crit;');
}

function validateExisting(root, values) {
  const dir = path.join(root, '.local/auth-provider');
  const auth = readEnv(path.join(dir, 'auth.env'));
  const platform = readEnv(path.join(dir, 'platform.env'));
  const provider = readEnv(path.join(dir, 'keycloak.env'));
  const db = readEnv(path.join(dir, 'database.env'));
  const authEnv = values.EC2_ACCESS_MODE === 'private-http' ? 'development' : 'production';
  if (auth.AUTH_ENV !== authEnv || auth.OIDC_ISSUER_URL !== `${values.EC2_PUBLIC_ORIGIN}/identity/realms/fraud` || auth.OIDC_REDIRECT_URL !== `${values.EC2_PUBLIC_ORIGIN}/api/auth/callback`) throw new Error('Existing identity material belongs to another origin/environment. Use a separate checkout or an explicit identity migration.');
  if (!auth.OIDC_CLIENT_SECRET || auth.OIDC_CLIENT_SECRET !== provider.FRAUD_OIDC_CLIENT_SECRET || db.KC_DB_PASSWORD !== provider.KC_DB_PASSWORD) throw new Error('Existing identity credentials disagree; restore matching configuration.');
  const publicKeys = JSON.parse(read(path.join(dir, 'platform-public.json')));
  const actual = createPublicKey(read(path.join(dir, 'platform-private.pem'))).export({ type: 'spki', format: 'pem' });
  if ((publicKeys.keys?.find(key=>key.kid===platform.PLATFORM_JWT_KEY_ID)?.public_key_pem ?? publicKeys[platform.PLATFORM_JWT_KEY_ID]) !== actual) throw new Error('Platform signing keys do not match.');
  if (read(path.join(root, '.local/ec2/postgres-password.txt')).trim() !== values.EC2_POSTGRES_PASSWORD) throw new Error('PostgreSQL credentials disagree; no password will be regenerated.');
  const connection = new URL(values.EC2_DATABASE_URL);
  if (connection.protocol !== 'postgres:' || connection.hostname !== 'postgres' || connection.pathname !== '/fraud' || decodeURIComponent(connection.password) !== values.EC2_POSTGRES_PASSWORD) throw new Error('Expected the shared PostgreSQL deployment connection.');
}

export function checkConfiguration(root) {
  const values = readEnv(path.join(root, '.local/ec2/compose.env'));
  const mode = values.EC2_ACCESS_MODE ?? 'https';
  if (!['https', 'private-http'].includes(mode)) throw new Error('Unsupported deployment access mode.');
  const origin = mode === 'private-http' ? privateOrigin(values.EC2_PRIVATE_IP, values.EC2_HTTP_PORT, values.EC2_PUBLIC_IP) : `https://${validateDomain(values.EC2_DOMAIN)}`;
  if (values.EC2_PUBLIC_ORIGIN !== origin || values.COMPOSE_PROJECT_NAME !== project || values.FRAUD_INTERNAL_NETWORK !== `${project}_internal`) throw new Error('Deployment origin/project/network is inconsistent.');
  const dir = path.join(root, '.local/auth-provider');
  if (identityFiles.some(file => !existsSync(path.join(dir, file)))) throw new Error('Incomplete identity material; restore the original matching files.');
  validateExisting(root, values);
  validatePlatformKeys(dir);
  return values;
}

function migrationDatabaseURL(databaseURL) {
  const url = new URL(databaseURL);
  // lib/pq forwards unknown URI settings to PostgreSQL; pool settings are pgx-only.
  for (const key of [...url.searchParams.keys()]) if (key.startsWith('pool_')) url.searchParams.delete(key);
  return url.href;
}

export function configure({ root, domain, email, privateIp, publicIp, httpPort, caseTenants, volume } = {}) {
  const dir = path.join(root, '.local/auth-provider');
  const state = path.join(root, '.local/ec2');
  const previous = readEnv(path.join(state, 'compose.env'));
  const privateHttp = privateIp !== undefined || publicIp !== undefined || (previous.EC2_ACCESS_MODE === 'private-http' && domain === undefined);
  let origin;
  if (privateHttp) {
    if (domain !== undefined || email !== undefined) throw new Error('Use --private-ip without --domain or --email.');
    privateIp ??= previous.EC2_PRIVATE_IP;
    publicIp ??= previous.EC2_PUBLIC_IP;
    httpPort ??= previous.EC2_HTTP_PORT || '8088';
    origin = privateOrigin(privateIp, httpPort, publicIp);
    domain = '';
    email = '';
  } else {
    if (httpPort !== undefined) throw new Error('--http-port requires --private-ip.');
    domain = validateDomain(domain ?? previous.EC2_DOMAIN);
    email ??= previous.EC2_ACME_EMAIL;
    if (typeof email !== 'string' || !/^[a-zA-Z0-9._+-]+@[a-zA-Z0-9.-]+\.[a-zA-Z]{2,}$/.test(email)) throw new Error('Supply a certificate contact email with --email.');
    origin = `https://${domain}`;
  }
  if (caseTenants !== undefined) throw new Error("--case-tenants was retired; each signed service request carries its tenant.");
  volume ??= previous.EC2_POSTGRES_VOLUME ?? defaultVolume;
  if (!/^[a-zA-Z0-9][a-zA-Z0-9_.-]{0,99}$/.test(volume)) throw new Error('Invalid PostgreSQL volume name.');
  const present = baseIdentityFiles.filter(file => existsSync(path.join(dir, file))).length;
  if ((present && present !== baseIdentityFiles.length) || (present > 0) !== (Object.keys(previous).length > 0)) throw new Error('Incomplete deployment state; restore identity files and deployment configuration together.');
  if (present && (previous.EC2_PUBLIC_ORIGIN !== origin || previous.EC2_POSTGRES_VOLUME !== volume)) throw new Error('Origin or data-volume change requires an explicit migration; configuration was not changed.');
  if (present) validateExisting(root,previous);

  const values = {
    ...previous,
    EC2_DOMAIN: domain, EC2_PUBLIC_ORIGIN: origin, EC2_ACME_EMAIL: email,
    EC2_ACCESS_MODE: privateHttp ? 'private-http' : 'https', EC2_PRIVATE_IP: privateIp ?? '', EC2_PUBLIC_IP: publicIp ?? '', EC2_HTTP_PORT: httpPort ?? '',
    EC2_POSTGRES_VOLUME: volume, COMPOSE_PROJECT_NAME: project, FRAUD_INTERNAL_NETWORK: `${project}_internal`,
    COMPOSE_PROFILES: 'local-idp,screening-worker', PLATFORM_AUTH_DIRECTORY:'./.local/auth-provider',
    CASE_SESSION_COOKIE: privateHttp ? 'fraud_session' : '__Host-fraud_session',
    CASE_DB_POOL_MAX_CONNS: '4', DECISION_DATABASE_MAX_CONNS: '4',
    INGESTION_DATABASE_MAX_CONNS: '4', INGESTION_WORKER_DATABASE_MAX_CONNS: '5',
    // Decision-engine worker pool = queue workers + monitor-replay + housekeeping
    // + LISTEN connection + maintenance (guide section 4.2):
    // execution 2+2+1+1+1+1+1 = 9, monitor 2 (evaluation) + 1 (maintenance)
    // + 1 (delivery) + 1 (replay) = 5, housekeeping 6, plus 2 = 22.
    ...decisionWorkerSizing,
  };
  for (const key of retiredIntegrationKeys) delete values[key];
  values.EC2_POSTGRES_PASSWORD ||= secret();
  values.EC2_DATABASE_URL ||= `postgres://fraud:${values.EC2_POSTGRES_PASSWORD}@postgres:5432/fraud?sslmode=disable&pool_max_conns=4&pool_min_conns=0`;
  const baseGateway = read(path.join(root, 'docker/gateway/nginx.conf'));
  values.EC2_MIGRATION_DATABASE_URL = migrationDatabaseURL(values.EC2_DATABASE_URL);
  const generatedGateway = privateHttp ? renderFixedGateway(baseGateway, new URL(origin).host, 'http', httpPort) : renderGateway(baseGateway, domain);
  mkdirSync(state, { recursive: true, mode: 0o700 });
  chmodSync(state, 0o700);
  if (!present) {
    mkdirSync(dir, { recursive: true, mode: 0o700 });
    chmodSync(dir, 0o700);
    const client = secret(), providerPassword = secret();
    const keyID = `platform-${randomBytes(8).toString('hex')}`;
    const keys = generateKeyPairSync('rsa', { modulusLength: 3072, publicKeyEncoding: { type: 'spki', format: 'pem' }, privateKeyEncoding: { type: 'pkcs8', format: 'pem' } });
    const files = {
      'auth.env': serializeEnv({ AUTH_ENV: privateHttp ? 'development' : 'production', OIDC_ISSUER_URL: `${values.EC2_PUBLIC_ORIGIN}/identity/realms/fraud`, OIDC_CLIENT_ID: 'fraud-auth', OIDC_CLIENT_SECRET: client, OIDC_REDIRECT_URL: `${values.EC2_PUBLIC_ORIGIN}/api/auth/callback`, OIDC_POST_LOGOUT_REDIRECT_URL: `${values.EC2_PUBLIC_ORIGIN}/api/auth/logged-out` }),
      'keycloak.env': serializeEnv({ KC_BOOTSTRAP_ADMIN_USERNAME: 'ec2-admin', KC_BOOTSTRAP_ADMIN_PASSWORD: secret(), KC_DB_PASSWORD: providerPassword, FRAUD_OIDC_CLIENT_SECRET: client, FRAUD_AUTH_REDIRECT_URI: `${values.EC2_PUBLIC_ORIGIN}/api/auth/callback`, FRAUD_AUTH_POST_LOGOUT_REDIRECT_URI: `${values.EC2_PUBLIC_ORIGIN}/api/auth/logged-out` }),
      'database.env': serializeEnv({ KC_DB_PASSWORD: providerPassword }),
      'platform.env': serializeEnv({ PLATFORM_JWT_KEY_ID: keyID, PLATFORM_JWT_ISSUER: 'urn:fraud:identity', PLATFORM_JWT_AUDIENCE: 'case-manager', PLATFORM_JWT_PRIVATE_KEY_FILE: '/run/secrets/platform-private.pem' }),
      'invitations.env': serializeEnv({ AUTH_INVITATIONS_ENABLED: 'false', AUTH_INVITATION_KEY: randomBytes(32).toString('base64'), AUTH_APP_ORIGIN: values.EC2_PUBLIC_ORIGIN }),
      'platform-private.pem': keys.privateKey,
      'platform-public.json': JSON.stringify({ [keyID]: keys.publicKey }, null, 2) + '\n',
    };
    for (const [file, content] of Object.entries(files)) writeFileSync(path.join(dir, file), content, { flag: 'wx', mode: 0o600 });
    writeFileSync(path.join(state, 'postgres-password.txt'), values.EC2_POSTGRES_PASSWORD + '\n', { flag: 'wx', mode: 0o600 });
  }
  provisionPlatformKeys(dir,{tokenEndpointURL:`${values.EC2_PUBLIC_ORIGIN}/oauth/token`});
  writeFileSync(path.join(state, 'compose.env'), serializeEnv(values), { mode: 0o600 });
  // This domain-only file must be readable by nginx's unprivileged container UID.
  writeFileSync(path.join(state, 'nginx.conf'), generatedGateway, { mode: 0o644 });
  chmodSync(path.join(state, 'nginx.conf'), 0o644);
  chmodSync(path.join(state, 'compose.env'), 0o600);
  return checkConfiguration(root);
}

const root = fileURLToPath(new URL('../../', import.meta.url));
if (process.argv[1] && path.resolve(process.argv[1]) === fileURLToPath(import.meta.url)) {
  try {
    const options = {};
    for (let i = 2; i < process.argv.length; i++) {
      const key = process.argv[i];
      if (key === '--check' || key === '--migration-url') options[key.slice(2)] = true;
      else if (['--domain', '--email', '--case-tenants', '--volume', '--private-ip', '--public-ip', '--http-port'].includes(key) && process.argv[i + 1] && !process.argv[i + 1].startsWith('--')) options[key.slice(2)] = process.argv[++i];
      else throw new Error('Usage: configure [--domain DNS_NAME --email EMAIL | --private-ip IP [--public-ip IP] [--http-port PORT]] [--volume VOLUME] or --check');
    }
    const values = options.check || options['migration-url'] ? checkConfiguration(root) : configure({ root, domain: options.domain, email: options.email, privateIp: options['private-ip'], publicIp: options['public-ip'], httpPort: options['http-port'], caseTenants: options['case-tenants'], volume: options.volume });
    if (options['migration-url']) process.stdout.write(migrationDatabaseURL(values.EC2_DATABASE_URL));
    else console.log(`EC2 configuration ready for ${values.EC2_PUBLIC_ORIGIN}. Private files remain under .local/.`);
  } catch (error) {
    console.error(error.message);
    process.exitCode = 1;
  }
}
