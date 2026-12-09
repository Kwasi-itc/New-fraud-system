# Continuous AI Assist campaign traffic

Use the existing simulator with `--ai-assist`. This mode only seeds its own
customers/wallets, ingests transactions and requests normal decision evaluations.
It does not request AI reviews, inspect proposals, approve changes or publish rules.

```sh
node docker/test-fraud-scenarios-ec2.mjs \
  --host "http://localhost:8088" \
  --tenant-id "TENANT_UUID" \
  --client-id "CLIENT_UUID" \
  --key-dir ".local/client-auth-script" \
  --confirm-write \
  --ai-assist \
  --campaigns all \
  --fraud-share 0.2 \
  --seed "behaviour-change-1" \
  --total-transactions 200000 \
  --duration-hours 24 \
  --batch-size 10 \
  --ui-port 8099
```

All existing authentication, model, gateway, duration, batch and dashboard options
remain available. Use `--no-ui` for console-only traffic. `--deterministic` and
`--ai-assist` are separate modes. `--help` lists the 11 campaign IDs; select a
subset with, for example, `--campaigns failure-migration,new-wallet-cashout`.

The timeline is 10% normal baseline, 30% emergence, 35% escalation and 25% changed
behaviour. During emergence the campaign probability is half `--fraud-share`;
later it is the configured share. Spaced campaigns yield to normal traffic or
other ready campaigns, so the realised share can be lower. Low-and-slow draining
uses at least a minute between generated campaign records. Dispatch timestamps
are real; elapsed hours are not fabricated or backdated for the reviewer.

Campaign cohorts have related customers, wallets and destinations. Recipes cover
low-and-slow draining, distributed structuring, wallet splitting, debit funnels,
destination rotation, dormant-account draining, varied probing, failure migration,
new-wallet cash-out, gradual ramp-up and coordinated bursts. Their activity may
also match existing rules; these are synthetic traffic recipes, not assertions
that the traffic escaped detection or that an AI proposal must be produced.

Labels and phase information stay in the local dashboard and checkpoint, outside
model payloads. Dashboard recipe counts include queued previews and are labelled
as generated; ingestion/evaluation totals remain observed responses. Wallets for
new-wallet cash-out are ingested immediately before their first use. The 24-hour
user count is calculated from this run's dispatched transactions; historical
median values are synthetic profile inputs. Normal profiles include recurring
payments and can legitimately match velocity rules as volume grows.

`--seed` controls random choices and pacing. Replay of identical generated values
also depends on the same run ID, model and timeline; network timings affect phase
and spacing eligibility. Checkpoints remain non-resumable, as in existing modes.

Preview locally without credentials or API calls:

```sh
node docker/test-fraud-scenarios-ec2.mjs --ai-assist --dry-run --no-ui --seed preview
node docker/test-fraud-scenarios-ec2.mjs --ai-assist --demo --fraud-share 0.5 --ui-port 8099
```

A short run checks traffic generation and submission. AI Assist still needs its
normal eligible completed review windows and configured evidence fields; this
mode does not bypass those requirements or alter the reviewer configuration.
