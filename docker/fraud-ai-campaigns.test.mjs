import test from 'node:test';
import assert from 'node:assert/strict';
import { readFile } from 'node:fs/promises';
import { portableModel } from './provision-fraud-scenarios-ec2.mjs';
import { createContinuousGenerator, parseArgs } from './test-fraud-scenarios-ec2.mjs';
import { AI_CAMPAIGNS, campaignAnnotation, campaignPhase } from './fraud-ai-campaigns.mjs';
import { SimulationMonitor } from './fraud-simulation-monitor.mjs';

const model = portableModel(JSON.parse(await readFile(new URL('../fraud-data-model.json', import.meta.url), 'utf8')).data_model);
const start = Date.parse('2026-12-02T00:00:00Z');
function create(campaigns = AI_CAMPAIGNS.map(item => item.id), seed = 'repeatable') {
  const options = { aiAssist: true, runId: 'campaign-test', durationMs: 100_000, campaigns, fraudShare: 1, seed, structuringLimit: 1000, nearLimitPercent: 10 };
  const result = createContinuousGenerator(options, model);
  result.generator.startedAt = start;
  return { ...result, options };
}
function sequence(id, length, spacing = 2000) {
  const { generator } = create([id]);
  return Array.from({ length }, (_, i) => generator.generateBatch(1, new Date(start + 50_000 + spacing * i))[0]);
}

test('campaign CLI preserves existing modes and validates only campaign options', () => {
  const options = parseArgs(['--ai-assist', '--dry-run', '--no-ui', '--campaigns', 'failure-migration,new-wallet-cashout', '--fraud-share', '0.2', '--seed', 'repeat']);
  assert.deepEqual(options.campaigns, ['failure-migration','new-wallet-cashout']);
  assert.equal(options.fraudShare,0.2);
  assert.equal(options.seed,'repeat');
  assert.equal(parseArgs(['--dry-run']).aiAssist,false);
  for (const args of [['--ai-assist','--deterministic'], ['--campaigns','all'], ['--ai-assist','--campaigns','unknown'], ['--ai-assist','--campaigns','failure-migration,failure-migration'], ['--ai-assist','--fraud-share','1.1'], ['--ai-assist','--fraud-share','NaN']]) {
    assert.throws(()=>parseArgs(['--dry-run',...args]));
  }
});

test('baseline precedes campaigns and seeded values replay under the same timeline', () => {
  const first = create();
  const second = create();
  for (const offset of [0,5000,20000,55000,85000]) {
    const now = new Date(start+offset);
    const a = first.generator.generateBatch(40,now);
    const b = second.generator.generateBatch(40,now);
    assert.deepEqual(a,b);
    if (offset < 10000) assert.ok(a.every(tx=>campaignAnnotation(tx).intentional===false));
  }
  assert.equal(campaignPhase(0,100000).id,'baseline');
  assert.equal(campaignPhase(20000,100000).id,'emergence');
  assert.equal(campaignPhase(55000,100000).id,'escalation');
  assert.equal(campaignPhase(85000,100000).id,'evasion');
  assert.ok(first.generator.snapshot(new Date(start+85000)).campaignGenerated>0);
});

test('all campaign recipes emit valid model records and keep labels out of payloads', () => {
  for (const {id} of AI_CAMPAIGNS) {
    const {pool,generator}=create([id]);
    const transactions=generator.generateBatch(20,new Date(start+50000));
    generator.stampBatch(transactions,new Date(start+50000));
    for (const [table,records] of [['customers',pool.customers],['wallets',pool.wallets],['transactions',transactions]]) {
      const fields=model.tables.find(item=>item.name===table).fields;
      const names=new Set(fields.map(field=>field.name));
      for (const record of records) {
        for (const key of Object.keys(record)) assert.ok(key==='object_id'||names.has(key),`${id}: unexpected ${table}.${key}`);
        for (const field of fields) {
          const value=record[field.name];
          if (!field.nullable) assert.notEqual(value,undefined,`${id}: missing ${table}.${field.name}`);
          if (value!=null && field.data_type==='int') assert.ok(Number.isInteger(value),`${id}: integer ${field.name}`);
          if (value!=null && field.is_enum) assert.ok(field.enum_values.some(option=>option.value===value),`${id}: enum ${field.name}`);
        }
      }
    }
    assert.ok(transactions.some(tx=>campaignAnnotation(tx).intentional),id);
    assert.ok(!JSON.stringify(transactions).includes('intentional'));
    assert.ok(!JSON.stringify(transactions).includes('"campaign":'));
  }
});

test('campaigns preserve cross-transaction ownership, failure migration and varied probes', () => {
  const failures=sequence('failure-migration',6);
  assert.deepEqual(failures.map(tx=>tx.state),['failed','failed','failed','settled','settled','settled']);
  assert.equal(new Set(failures.map(tx=>tx.user_id)).size,1);
  assert.notEqual(failures[0].wallet_id,failures[3].wallet_id);
  const probes=sequence('probe-escalation',8);
  assert.ok(probes.slice(0,3).every(tx=>tx.amount>=10 && tx.amount<20));
  assert.ok(probes.slice(3).every(tx=>tx.amount>100 && tx.amount<500));
  const splitting=sequence('multi-wallet-splitting',8);
  assert.equal(new Set(splitting.map(tx=>tx.user_id)).size,1);
  assert.equal(new Set(splitting.map(tx=>tx.wallet_id)).size,4);
  const funnel=sequence('destination-funnel',8);
  assert.equal(new Set(funnel.map(tx=>tx.user_id)).size,4);
  assert.equal(new Set(funnel.map(tx=>tx.destination_ref)).size,1);
  assert.ok(funnel.every(tx=>tx.leg==='debit'));
  assert.equal(new Set(sequence('coordinated-bursts',12).map(tx=>tx.destination_ref)).size,4);
});

test('slow campaigns respect elapsed time and dispatch counters track actual rolling activity', () => {
  const {generator}=create(['low-slow-draining']);
  const now=new Date(start+50000);
  const batch=generator.generateBatch(30,now);
  assert.equal(batch.filter(tx=>campaignAnnotation(tx).intentional).length,1);
  assert.equal(batch[0].user_txn_count_24h,1);
  assert.equal(generator.history.size,0,'preview does not commit activity counts');
  generator.stampBatch(batch,now);
  const user=batch[0].user_id;
  const expected=batch.filter(tx=>tx.user_id===user).length;
  assert.equal(batch.filter(tx=>tx.user_id===user).at(-1).user_txn_count_24h,expected);
  const later={...batch[0],object_id:'later'};
  generator.stampBatch([later],new Date(now.getTime()+86400_001));
  assert.equal(later.user_txn_count_24h,1);
  assert.equal(later.initiated_at,new Date(now.getTime()+86400_001).toISOString());
});

test('new cash-out wallets are submitted just before use and annotations stay local to the dashboard', () => {
  const {pool,generator,options}=create(['new-wallet-cashout']);
  const now=new Date(start+50000);
  const batch=generator.generateBatch(1,now);
  assert.ok(!pool.wallets.some(wallet=>wallet.object_id===batch[0].wallet_id));
  const pending=generator.pendingWallets(batch,now);
  assert.equal(pending.length,1);
  assert.equal(pending[0].attached_at,now.toISOString());
  assert.equal(pending[0].user_id,batch[0].user_id);
  generator.acceptWallets(pending);
  assert.deepEqual(generator.pendingWallets(batch,now),[]);
  const monitor=new SimulationMonitor(options);
  monitor.setCampaignTraffic(generator.snapshot(now));
  monitor.queue(batch);
  monitor.event({type:'ingestion_started',transactions:batch});
  assert.equal(monitor.snapshot().mode,'ai-assist');
  assert.equal(monitor.snapshot().active[0].campaign,'New-wallet cash-out');
  assert.equal(monitor.snapshot().campaignTraffic.phase,'Campaign escalation');
  assert.ok(!monitor.detail(batch[0].object_id).ingestionRequest.json.includes('intentional'));
});


test('campaign controls allow normal-only traffic and change recipes during evasion', () => {
  const {generator}=create(['destination-rotation']);
  generator.fraudShare=0;
  const normal=generator.generateBatch(100,new Date(start+50000));
  assert.ok(normal.every(tx=>!campaignAnnotation(tx).intentional));
  const before=create(['destination-rotation']).generator.generateBatch(1,new Date(start+50000))[0];
  const after=create(['destination-rotation']).generator.generateBatch(1,new Date(start+85000))[0];
  assert.ok(after.amount<before.amount);
  assert.notEqual(after.destination_ref,before.destination_ref);
});
