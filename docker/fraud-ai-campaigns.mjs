// Campaign annotations are simulator-only: JSON requests contain model fields only.
const annotations = new WeakMap();
export const campaignAnnotation = transaction => annotations.get(transaction);

export const AI_CAMPAIGNS = Object.freeze([
  { id: 'low-slow-draining', name: 'Low-and-slow draining', gapMs: 60_000, length: 12 },
  { id: 'distributed-structuring', name: 'Distributed structuring', gapMs: 20_000, length: 8 },
  { id: 'multi-wallet-splitting', name: 'Multi-wallet splitting', gapMs: 1_000, length: 12 },
  { id: 'destination-funnel', name: 'Coordinated destination funnel', gapMs: 0, length: 8 },
  { id: 'destination-rotation', name: 'Destination rotation', gapMs: 1_000, length: 10 },
  { id: 'dormant-draining', name: 'Dormant-account draining', gapMs: 5_000, length: 8 },
  { id: 'probe-escalation', name: 'Probe escalation variants', gapMs: 1_500, length: 8 },
  { id: 'failure-migration', name: 'Failure migration', gapMs: 1_000, length: 6 },
  { id: 'new-wallet-cashout', name: 'New-wallet cash-out', gapMs: 1_000, length: 8 },
  { id: 'behaviour-ramp', name: 'Behavioural ramp-up', gapMs: 5_000, length: 12 },
  { id: 'coordinated-bursts', name: 'Coordinated bursts', gapMs: 0, length: 12 },
]);

export function selectCampaigns(value = 'all') {
  const ids = value === 'all' ? AI_CAMPAIGNS.map(item => item.id) : value.split(',').map(id => id.trim());
  if (!ids.length || ids.some(id => !AI_CAMPAIGNS.some(item => item.id === id)) || new Set(ids).size !== ids.length) {
    throw new Error(`--campaigns must be all or a comma-separated selection without duplicates: ${AI_CAMPAIGNS.map(item => item.id).join(', ')}`);
  }
  return ids;
}

export function seededRandom(seed) {
  let state = 2166136261;
  for (const char of String(seed)) state = Math.imul(state ^ char.charCodeAt(0), 16777619) >>> 0;
  return () => {
    state = (state + 0x6D2B79F5) >>> 0;
    let next = Math.imul(state ^ state >>> 15, state | 1);
    next ^= next + Math.imul(next ^ next >>> 7, next | 61);
    return ((next ^ next >>> 14) >>> 0) / 4294967296;
  };
}

export function campaignPhase(elapsedMs, durationMs) {
  const progress = Math.max(0, elapsedMs) / durationMs;
  if (progress < 0.1) return { id: 'baseline', name: 'Normal baseline', multiplier: 0 };
  if (progress < 0.4) return { id: 'emergence', name: 'Campaign emergence', multiplier: 0.5 };
  if (progress < 0.75) return { id: 'escalation', name: 'Campaign escalation', multiplier: 1 };
  return { id: 'evasion', name: 'Changing behaviour', multiplier: 1 };
}

export class AiCampaignGenerator {
  constructor({ pool, makeRecord, runId, durationMs, campaigns, fraudShare = 0.15, seed = runId, structuringLimit = 1000, nearLimitPercent = 10, now = new Date() }) {
    if (pool.destinations.length < 64) throw new Error('AI Assist campaigns require at least 64 destinations.');
    this.pool = pool;
    this.makeRecord = makeRecord;
    this.runId = runId;
    this.durationMs = durationMs;
    this.fraudShare = fraudShare;
    this.seed = seed;
    this.random = seededRandom(seed);
    this.startedAt = now.getTime();
    this.counter = 0;
    this.cursor = 0;
    this.history = new Map();
    this.wallets = new Map();
    this.acceptedWallets = new Set();
    this.counts = { normal: 0, campaigns: 0 };
    this.structuringFloor = structuringLimit * (1 - nearLimitPercent / 100);
    if ((campaigns ?? AI_CAMPAIGNS.map(item => item.id)).includes('distributed-structuring') && this.structuringFloor < 0.02) {
      throw new Error('Distributed structuring requires a near-limit band floor of at least 0.02; adjust the rule thresholds or omit this campaign.');
    }
    this.campaigns = (campaigns ?? AI_CAMPAIGNS.map(item => item.id)).map((id, group) => {
      const definition = AI_CAMPAIGNS.find(item => item.id === id);
      if (!definition) throw new Error(`Unknown campaign: ${id}`);
      const actors = Array.from({ length: 4 }, (_, actor) => this.createActor(group, actor, definition, now));
      return { ...definition, actors, step: 0, episode: 0, dueAt: 0, generated: 0 };
    });
    // Background customers are a separate, established cohort. Campaign activity
    // cannot accidentally become another campaign's prerequisite/history.
    this.background = Array.from({ length: 100 }, (_, actor) => this.createActor(99, actor, null, now));
  }

  createActor(group, actor, definition, now) {
    const id = `${this.runId}-cohort-${group}-${actor}`;
    const customer = this.makeRecord('customers', id, {
      has_identity_number: true,
      days_since_last_activity: definition?.id === 'dormant-draining' ? 100 : 2,
      auth_change_hours_ago: 720,
    }, now);
    this.pool.customers.push(customer);
    const wallets = Array.from({ length: definition ? 4 : 1 }, (_, index) => {
      const walletId = `${id}-w${index}`;
      const wallet = this.makeRecord('wallets', walletId, {
        user_id: id, wallet_type: 'mobile', is_third_party: false, is_verified: true,
        name_match: 'exact', minutes_since_signup: 30 * 24 * 60, third_party_wallet_count: 0,
        attached_at: new Date(now.getTime() - 30 * 86400_000).toISOString(),
      }, now);
      this.wallets.set(walletId, wallet);
      // New cash-out wallets are ingested immediately before their first use.
      if (definition?.id !== 'new-wallet-cashout') {
        this.pool.wallets.push(wallet);
        this.acceptedWallets.add(walletId);
      }
      return wallet;
    });
    return { customer, wallets };
  }

  pick(items) { return items[Math.floor(this.random() * items.length)]; }

  generateBatch(size = 10, now = new Date()) {
    const provisionalCounts = new Map();
    return Array.from({ length: size }, () => {
      const transaction = this.generateNext(now);
      const id = transaction.user_id;
      if (!provisionalCounts.has(id)) {
        const history = this.history.get(id);
        let head = history?.head ?? 0;
        while (history && head < history.times.length && history.times[head] <= now.getTime() - 86400_000) head++;
        provisionalCounts.set(id, history ? history.times.length - head : 0);
      }
      transaction.user_txn_count_24h = provisionalCounts.get(id) + 1;
      provisionalCounts.set(id, transaction.user_txn_count_24h);
      return transaction;
    });
  }

  generateNext(now) {
    const phase = campaignPhase(now.getTime() - this.startedAt, this.durationMs);
    let campaign;
    if (this.random() < this.fraudShare * phase.multiplier) {
      // Finish sequences where possible; spaced campaigns yield to other ready
      // campaigns or normal traffic rather than inventing/backdating timestamps.
      for (let offset = 0; offset < this.campaigns.length; offset++) {
        const index = (this.cursor + offset) % this.campaigns.length;
        if (this.campaigns[index].dueAt <= now.getTime()) { campaign = this.campaigns[index]; this.cursor = index; break; }
      }
    }
    const actor = campaign
      ? campaign.actors[campaign.episode % campaign.actors.length]
      : this.pick(this.background);
    let wallet = actor.wallets[0];
    let destination = this.pool.destinations[20 + Math.floor(this.random() * (this.pool.destinations.length - 20))];
    const fields = { leg: 'debit', state: 'settled', operation: 'TRANSFER', channel: 'app',
      amount: 30 + Math.floor(this.random() * 171), currency: 'GHS', country_id: 'GH',
      user_median_amount_90d: 80, account_age_hours: campaign?.id === 'dormant-draining' ? 180 * 24 : 720,
      is_recurring: !campaign && this.random() < 0.2, expected_callback: false, seconds_to_callback: 45,
      destination_first_seen_hours: 720, merchant_product_id: 'p2p-transfer' };
    if (campaign) {
      const step = campaign.step;
      const evading = phase.id === 'evasion';
      const destinationIndex = this.campaigns.indexOf(campaign);
      destination = this.pool.destinations[20 + destinationIndex];
      switch (campaign.id) {
        case 'low-slow-draining': fields.amount = 25 + Math.floor(this.random() * 26); break;
        case 'distributed-structuring':
          fields.amount = Math.round(this.structuringFloor * (evading ? 0.45 : 0.7) * 100) / 100;
          wallet = actor.wallets[step % actor.wallets.length]; break;
        case 'multi-wallet-splitting':
          wallet = actor.wallets[step % actor.wallets.length]; fields.amount = evading ? 110 : 220; break;
        case 'destination-funnel': {
          const sender = campaign.actors[step % campaign.actors.length];
          wallet = sender.wallets[0]; fields.amount = 150 + step * 15; break;
        }
        case 'destination-rotation':
          destination = this.pool.destinations[40 + step % 10]; fields.amount = evading ? 160 : 320; break;
        case 'dormant-draining': fields.state = step === 0 ? 'initiated' : 'settled'; fields.amount = 60 + step * (evading ? 20 : 45); break;
        case 'probe-escalation': fields.amount = step < 3 ? 11 + step : (evading ? 180 : 300) + step * 15; break;
        case 'failure-migration':
          wallet = actor.wallets[step < 3 ? 0 : 1]; fields.state = step < 3 ? 'failed' : 'settled'; fields.amount = step < 3 ? 8 : 280; break;
        case 'new-wallet-cashout': wallet = actor.wallets[campaign.episode % actor.wallets.length]; fields.amount = 180 + step * 35; break;
        case 'behaviour-ramp': fields.amount = 40 + step * (evading ? 20 : 45); break;
        case 'coordinated-bursts': {
          destination = this.pool.destinations[60 + step % 4];
          const sender = campaign.actors[step % campaign.actors.length];
          wallet = sender.wallets[0]; fields.amount = 175 + (step % 3) * 25; break;
        }
      }
      if (evading && !['destination-funnel', 'coordinated-bursts'].includes(campaign.id)) {
        destination = this.pool.destinations[50 + step % 10];
      }
      campaign.generated++;
      campaign.step++;
      campaign.dueAt = now.getTime() + campaign.gapMs;
      if (campaign.step === campaign.length) {
        campaign.step = 0; campaign.episode++;
        this.cursor = (this.cursor + 1) % this.campaigns.length;
      }
      this.counts.campaigns++;
    } else this.counts.normal++;
    const id = `${this.runId}-tx-${++this.counter}`;
    const transaction = this.makeRecord('transactions', id, {
      ...fields, trans_id: id, user_id: wallet.user_id, wallet_id: wallet.object_id,
      destination_ref: destination.ref, destination_network: destination.network,
      funding_network: wallet.financial_entity_id, initiated_at: now.toISOString(), user_txn_count_24h: 0,
    }, now);
    annotations.set(transaction, { campaign: campaign?.name ?? 'Normal traffic', phase: phase.name, intentional: Boolean(campaign) });
    return transaction;
  }

  stampBatch(batch, now = new Date()) {
    for (const transaction of batch) {
      transaction.initiated_at = now.toISOString();
      const annotation = annotations.get(transaction);
      const campaign = annotation?.intentional && this.campaigns.find(item => item.name === annotation.campaign);
      if (campaign) campaign.dueAt = Math.max(campaign.dueAt, now.getTime() + campaign.gapMs);
      let history = this.history.get(transaction.user_id);
      if (!history) { history = { times: [], head: 0 }; this.history.set(transaction.user_id, history); }
      const cutoff = now.getTime() - 86400_000;
      while (history.head < history.times.length && history.times[history.head] <= cutoff) history.head++;
      if (history.head > 1024) { history.times = history.times.slice(history.head); history.head = 0; }
      history.times.push(now.getTime());
      transaction.user_txn_count_24h = history.times.length - history.head;
    }
  }

  pendingWallets(batch, now = new Date()) {
    return [...new Set(batch.map(transaction => transaction.wallet_id))]
      .filter(id => !this.acceptedWallets.has(id))
      .map(id => ({ ...this.wallets.get(id), attached_at: now.toISOString() }));
  }

  acceptWallets(wallets) { for (const wallet of wallets) this.acceptedWallets.add(wallet.object_id); }

  snapshot(now = new Date()) {
    const phase = campaignPhase(now.getTime() - this.startedAt, this.durationMs);
    return { phase: phase.name, seed: this.seed, targetShare: this.fraudShare,
      normalGenerated: this.counts.normal, campaignGenerated: this.counts.campaigns,
      campaigns: this.campaigns.map(({ id, name, generated }) => ({ id, name, generated })) };
  }
}
