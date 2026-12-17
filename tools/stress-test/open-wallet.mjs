import { parseServerTiming } from './app.mjs';

// Only use this client for a deliberately selected open workspace. Never
// downgrade an authenticated request or follow a redirect to another host.
export class OpenWalletSession {
  constructor(origin, tenantId, { signal, timeoutMs = 10000 } = {}) {
    const url = new URL(origin);
    if (
      url.origin !== origin ||
      url.protocol !== 'http:' ||
      !['localhost', '127.0.0.1', '[::1]'].includes(url.hostname)
    ) {
      throw new Error('Open workload needs an explicit loopback HTTP gateway origin');
    }
    if (!/^[a-f0-9]{8}-(?:[a-f0-9]{4}-){3}[a-f0-9]{12}$/i.test(tenantId)) {
      throw new Error('Expected a tenant UUID');
    }
    this.origin = origin;
    this.tenantId = tenantId;
    this.signal = signal;
    this.timeoutMs = timeoutMs;
  }

  async request(service, path, body) {
    const timeout = AbortSignal.timeout(this.timeoutMs);
    const response = await fetch(this.origin + '/services/' + service + path, {
      method: body === undefined ? 'GET' : 'POST',
      headers: {
        'X-Tenant-ID': this.tenantId,
        'Content-Type': 'application/json',
        Accept: 'application/json',
      },
      body: body === undefined ? undefined : JSON.stringify(body),
      redirect: 'error',
      signal: this.signal ? AbortSignal.any([timeout, this.signal]) : timeout,
    });
    if (!response.ok) {
      await response.body?.cancel();
      throw new Error(service + ' HTTP ' + response.status);
    }
    const data = await response.json();
    // The list handler encodes an empty slice as JSON null.
    if (
      data === null &&
      service === 'screening' &&
      body === undefined &&
      path === '/v1/tenants/' + this.tenantId + '/dataset-update-jobs'
    )
      return { data: [] };
    if (!data || typeof data !== 'object' || data.error) throw new Error(service + ' invalid response');
    return { data, serverTiming: parseServerTiming(response.headers.get('server-timing')) };
  }

  async postWithTiming(service, path, body) {
    const prefix = '/v1/tenants/' + this.tenantId;
    if (
      !(service === 'ingestion' && path === prefix + '/ingest/wallet_transactions') &&
      !(service === 'decisions' && path === prefix + '/decisions/all')
    ) {
      throw new Error('Unexpected workload tenant or operation');
    }
    const result = await this.request(service, path, body);
    if (service === 'decisions') {
      const rows = result.data.result?.results;
      if (
        !Array.isArray(rows) ||
        !rows.some((row) => row.decision?.outcome) ||
        rows.some((row) => row.error || (row.decision?.tenant_id && row.decision.tenant_id !== this.tenantId))
      ) {
        throw new Error('Expected a scored Wallet decision for this tenant');
      }
    }
    return result;
  }
}
