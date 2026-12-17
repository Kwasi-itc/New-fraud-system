# Practice adding and removing one replica

[Overview](../../deploy/scaling/README.md) · [Local setup](getting-started.md) · [Read Grafana](grafana.md) · [Troubleshooting](troubleshooting.md)

**Goal** — watch the Decision Engine API go from one running container to two and back to one. You will change the requested minimum in a temporary policy. This tests the controller without generating heavy traffic. It does not measure how many fraud decisions the system can process.

Use only the [isolated lab](getting-started.md) with synthetic tenants. Keep its terminal, environment and Compose settings. This exercise assumes one replica per service. Leave production, EC2 and other Docker projects alone.

## 1. Check capacity and prepare a copy

Open [Grafana](http://127.0.0.1:13000/d/fraud-scaling). Set the time range to **Last 15 minutes**. Check **Healthy = 1** and confirm that **Replicas** shows one `decision-engine-service`. Note the current **Configured pools** and **Application budget**.

With the supplied lab settings, this exercise needs Docker to see at least **14 logical CPUs** and **6,336 MiB of total memory**. The host must also have spare capacity. On a smaller machine you can still preview the decision and see why growth was blocked. Keep the safety checks in place.

Stop the foreground observer with **Ctrl+C**. In the same terminal, run this command once. It creates a new private file and refuses to overwrite an existing one.

```text
node -e "const p=require('./deploy/scaling/policy.json'); for(const s of Object.values(p.services)) s.max=1; const api=p.services['decision-engine-service']; api.min=2; api.max=2; p.mode='auto'; require('node:fs').writeFileSync('.local/scaling-exercise.json',JSON.stringify(p,null,2),{flag:'wx'})"
```

The copy sets the Decision Engine minimum and maximum to two, caps other services at one, and keeps the normal resource and timing rules. The original [policy](../../deploy/scaling/policy.json) stays unchanged.

## 2. Preview the change

Choose the command for your terminal. Without `--apply`, this run only observes, even with `"mode": "auto"` in the file.

**PowerShell**

```powershell
node deploy/scaling/run.mjs --policy .local/scaling-exercise.json --samples 4 -- @stack
```

**Bash**

```bash
node deploy/scaling/run.mjs --policy .local/scaling-exercise.json --samples 4 -- "${stack[@]}"
```

The first sample establishes a baseline. After three qualifying intervals, look for an `action` with `"before":1`, `"after":2` and `"reason":"minimum"`. The **Scaling recommendations** line can show +1 while **Replicas** stays at one. If you see `blocked` or `hold`, [check the reason](troubleshooting.md) before continuing.

## 3. Apply it to the lab

**PowerShell**

```powershell
node deploy/scaling/run.mjs --policy .local/scaling-exercise.json --apply -- @stack
```

**Bash**

```bash
node deploy/scaling/run.mjs --policy .local/scaling-exercise.json --apply -- "${stack[@]}"
```

Wait for `changed` in the terminal, then allow another measurement and dashboard refresh. Expect **Automatic = 1**, **Replicas = 2** for this API, and **Configured pools** to rise by four. The lab with default pool sizes goes from 61 to 65. The number of open database sessions can differ.

## 4. Return to one and leave automation off

1. Press **Ctrl+C** after the change completes. Wait for the command to exit.
2. In `.local/scaling-exercise.json`, change only the `min` under `decision-engine-service` from `2` to `1`. Save it. The controller reads the file when it starts.
3. Stop sending requests to this API. Rerun the **same command from step 3**. Keep Grafana open. It reads Prometheus without generating Decision Engine traffic.
4. Wait through the five-minute cooldown measured from the last change. The controller also needs 12 consecutive quiet intervals, about three minutes. The timers can overlap. New work can restart the quiet period.
5. Confirm `changed` from two to one, followed by **Replicas = 1** and the original configured pool count. If it stays at two, [check active work and cooldowns](troubleshooting.md).
6. Press **Ctrl+C**. Resume observation with `node deploy/scaling/run.mjs -- @stack` in PowerShell or `node deploy/scaling/run.mjs -- "${stack[@]}"` in Bash. Confirm **Automatic = 0**.

## What would prove a performance gain?

Repeat the same representative workload with fixed counts of one and two, using the same data and background jobs. Compare successful decisions per second, end-to-end p95, errors, queue age and database load. Check for missing or duplicate work. An extra replica alone is no evidence of higher capacity. See the [measured results and remaining tests](../auto-scaling.md#verification-and-limits).
