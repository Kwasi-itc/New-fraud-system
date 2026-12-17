# Start the fraud system with live monitoring

From the repository root, choose **one** deployment. Use Docker with Linux containers, Compose with `scale --no-deps`, and Node.js 22 or newer on the Docker host. These open workspaces allow anyone with access to change tenant data. Keep them private.

| Deployment | Start the application, controller, Prometheus and Grafana together | Dashboard on the host |
| --- | --- | --- |
| Full local demo with the trainer | `bash tools/local-demo/demo.sh up --monitor` | [Grafana on 13001](http://127.0.0.1:13001/d/fraud-scaling) |
| Regular local Compose deployment | `node docker/setup-postgres.mjs --monitor` | [Grafana on 13000](http://127.0.0.1:13000/d/fraud-scaling) |
| Configured EC2 Compose host with local PostgreSQL | `bash deploy/ec2/run.sh up --monitor` | [Grafana on 13000](http://127.0.0.1:13000/d/fraud-scaling) through an SSH tunnel |

The commands build the application and start in **observation mode**. Add `--skip-build` when the correct application images are already built locally. A deployment can recreate containers or restore their configured starting counts. Use **monitor** to resume without redeploying.

## 1. Start the full demo on Windows

In PowerShell use Git Bash explicitly if `bash` opens WSL on your machine.

```powershell
$bash = 'C:\Program Files\Git\bin\bash.exe'
& $bash tools/local-demo/demo.sh up --monitor
```

Wait for **Grafana ready**. Keep the terminal open. The launcher verifies the provisioned dashboard and a new controller reading in both Prometheus and Grafana before enabling automatic actions. The [application](http://localhost:8099/tenants) and [monitoring dashboard](http://127.0.0.1:13001/d/fraud-scaling) are separate pages.

The launcher does not create tenant records. On an empty synthetic demo, run the following in another terminal to create demo tenants and scenarios. Seeding can take several minutes. Use `python3` on Linux.

```powershell
python -B tools/local-demo/demo.py seed
```

Open a tenant and browse the scenarios to generate API requests. On a seeded full demo, you can also run a short synthetic workload.

```powershell
python -B tools/local-demo/demo.py live --duration 120
```

## 2. Check Grafana

Select **Last 15 minutes**. Allow a minute for the first samples.

| Panel | What to check |
| --- | --- |
| Collector age | It should fall repeatedly. If it stays above 90 seconds the charts may be stale. |
| Controller | Healthy should be 1. Automatic is 0 for observation and 1 for automatic changes. |
| Replicas | The current container count for each of the 11 managed services. Look for the actual line moving from 1 to 2 or back. |
| Scaling recommendations | +1 or −1 is a proposal. Confirm the change in Replicas and the controller's `changed` log. |
| API latency and CPU | With default settings an API needs at least 25 requests, 70% of its CPU allowance and elevated p95 for three consecutive intervals. |
| Due jobs and Oldest due job | A worker needs old jobs and a queue that stays flat or grows. |
| PostgreSQL connections and Host resources | Check the shared pool allowance and spare CPU and memory when a change is blocked. |

Light traffic may leave every count at one. See the [panel guide](grafana.md) and [troubleshooting](troubleshooting.md).

## 3. Pause, resume or stop

**Ctrl+C** stops the foreground controller and leaves the containers running. Alternatively use `pause` from another terminal. This waits for a pending controller change to finish. Grafana retains history and stops receiving live data. Use the same environment and port settings when resuming.

| Action | Full demo in Git Bash | EC2 |
| --- | --- | --- |
| Pause the controller | `bash tools/local-demo/demo.sh pause` | `bash deploy/ec2/run.sh pause` |
| Resume live monitoring | `bash tools/local-demo/demo.sh monitor` | `bash deploy/ec2/run.sh monitor` |
| Stop the project after pausing, preserving volumes | `bash tools/local-demo/demo.sh stop` | `bash deploy/ec2/run.sh stop` |

For the regular local deployment, use Ctrl+C and `node docker/setup-postgres.mjs --monitor-only`. To stop its containers, use `docker compose -p fraud-open-monitor -f deploy/scaling/monitoring.yml stop` with `SCALING_PROJECT=fraud-open`, then `docker compose -p fraud-open --profile screening-worker stop`.

Avoid `demo.sh down` when you want to keep demo data. It deletes the application database volume. A stopped controller preserves the current replica counts. Starting the application again can reset them.

## 4. Enable actual changes deliberately

The supplied policy observes. [Calibrate](calibration.md) on representative data and review the result, including the maximum counts for untested services. A withheld policy means the comparison did not pass. For a controlled exercise without a qualified policy, follow the [isolated practice lab](practice.md).

To enable automatic changes with a reviewed policy, copy it to `.local/reviewed-auto.json`, set its `"mode"` to `"auto"`, then pause the observer. Use one command below. Omitting `--apply` previews a policy. An explicit `--apply` also requires an auto-mode policy file.

```bash
# Switch modes on the running demo
bash tools/local-demo/demo.sh monitor --policy .local/reviewed-auto.json --apply

# Or deploy and enable automatic changes in a single command
bash tools/local-demo/demo.sh up --monitor --policy .local/reviewed-auto.json --apply
```

The same policy flags work with the regular Node launcher and EC2. Use the policy validated for that specific host. Automatic mode changes container counts on that host. It does not provision additional EC2 instances.

### Watch one change safely on a synthetic demo

Use this optional exercise only on an idle, private demo with **one replica of each service**. It deliberately raises the Decision Engine minimum so you can see a real change without generating a traffic spike. Budget and readiness checks still apply. The temporary files are created once and refuse to overwrite an existing file.

In Git Bash, pause the observer and create two demo policies.

```bash
bash tools/local-demo/demo.sh pause
node -e "const p=require('./deploy/scaling/policy.json');p.mode='auto';for(const r of Object.values(p.services))r.max=1;const api=p.services['decision-engine-service'];api.max=2;for(const n of [2,1]){api.min=n;require('node:fs').writeFileSync('.local/demo-min-'+n+'.json',JSON.stringify(p,null,2),{flag:'wx'})}"
bash tools/local-demo/demo.sh monitor --policy .local/demo-min-2.json --apply
```

Watch **Automatic = 1** and the **Replicas** line for `decision-engine-service`. After the first sample and three qualifying intervals the controller should add one copy if capacity allows. When you see two, press Ctrl+C and run the following.

```bash
bash tools/local-demo/demo.sh monitor --policy .local/demo-min-1.json --apply
```

Keep the demo idle. Allow at least five minutes for the cooldown and twelve quiet intervals. Wait for **Replicas** to return to one, then press Ctrl+C and resume observation with `bash tools/local-demo/demo.sh monitor`. The test demonstrates a minimum change and idle scale-in. Use calibration to measure scaling under real traffic.

## Ports and deployment limits

The full demo uses `fraud-open-demo-monitor` on Grafana 13001 and Prometheus 19091. Regular local and EC2 deployments use their own monitor projects on 13000 and 19090. Override `SCALING_GRAFANA_PORT` and `SCALING_PROMETHEUS_PORT` if needed. Each monitoring project reads only its own metrics directory. The launcher leaves existing manual dashboards untouched.

The monitored full demo uses a dedicated PostgreSQL volume and defaults to 170 connections, allowing 150 for the application and 20 reserved. The existing `SCALING_POSTGRES_MAX_CONNECTIONS` override applies to the demo. Changing this setting can restart its database. The standard local and EC2 launchers keep their existing PostgreSQL configuration. RDS is unsupported by this controller.

For EC2, use a configured private deployment. The launcher retains the backup, connection check and deployment lock. Keep the foreground session alive, for example in tmux. Pause before deploying or backing up. From your workstation, forward the dashboard through your configured SSH alias.

```bash
ssh -N -L 13002:127.0.0.1:13000 YOUR_EC2_ALIAS
```

Open [the forwarded dashboard](http://127.0.0.1:13002/d/fraud-scaling). Keep the monitoring ports bound to loopback.
