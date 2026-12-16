import { fileURLToPath } from 'node:url';
import { checkConfiguration } from './configure.mjs';

const root = fileURLToPath(new URL('../../', import.meta.url));
const config = checkConfiguration(root);
const origin = config.EC2_PUBLIC_ORIGIN;
const privateHttp = config.EC2_ACCESS_MODE === 'private-http';
// The private gateway fixes upstream headers to the configured client-facing origin.
const probeOrigin = privateHttp ? 'http://api-gateway:8080' : origin;
const waiting = process.argv.includes('--wait');
const pause = ms => new Promise(resolve => setTimeout(resolve, ms));

async function check() {
  for (const [route, status] of [['/tenants', 200], ['/services/data-model/v1/tenants', 200], ['/services/data-model/healthz', 200], ['/services/ingestion/healthz', 200], ['/services/decisions/healthz', 200], ['/services/screening/healthz', 200], ['/services/cases/healthz', 200]]) {
    const result = await fetch(probeOrigin + route, { redirect: 'manual', signal: AbortSignal.timeout(10000) });
    if (result.status !== status) throw new Error('An application readiness check failed.');
    await result.body?.cancel();
  }

}

let lastError;
for (let attempt = 0; attempt < (waiting ? 30 : 1); attempt++) {
  try {
    await check();
    console.log('Verified the tenant directory and application APIs.');
    process.exit(0);
  } catch (error) {
    lastError = error;
    if (waiting && attempt < 29) await pause(3000);
  }
}
console.error(lastError?.message === 'fetch failed' ? (privateHttp ? 'Private HTTP probe failed; check gateway and service readiness.' : 'HTTPS probe failed; check DNS, certificate issuance and service readiness.') : lastError?.message);
process.exitCode = 1;
