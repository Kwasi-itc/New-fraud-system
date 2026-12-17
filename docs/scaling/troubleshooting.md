# Troubleshooting autoscaling and Grafana

[Overview](../../deploy/scaling/README.md) · [Local setup](getting-started.md) · [Dashboard tour](grafana.md) · [Practice](practice.md)

## The dashboard is blank or stale

Start with the first failing check. Commands here use the [beginner lab](getting-started.md). For a different installation, use its actual application project, monitoring project and ports.

| Check | What to do |
| --- | --- |
| Grafana won't open | On the Docker host, visit [Grafana health](http://127.0.0.1:13000/api/health). If it does not respond, check the Grafana container and host port. |
| Grafana opens but shows **No data** | Set the time range to **Last 15 minutes** and refresh. Open [Prometheus targets](http://127.0.0.1:19090/targets). The `fraud` target should be **UP**. |
| Target is UP but readings are missing | In [Prometheus](http://127.0.0.1:19090/query), run `fraud_collector_healthy`. A value of 0 means the controller reported a failure. An empty result suggests a missing or unreadable metrics file. |
| Collector appears healthy but graphs are frozen | Run `time() - fraud_snapshot_timestamp_seconds`. A rising value above 90 seconds means you should check the controller. The exporter can serve an old file after the controller stops. |
| Graphs show another lab | Check `SCALING_PROJECT`. It must match the application project passed with `-p`. Give each lab its own monitoring project and history volume. The series identify services without a project label. |
| Charts show zero traffic | Confirm the controller has taken at least two samples. Browse the application. Health checks, admin requests and dashboard refreshes do not count as business traffic. |
| New panel descriptions are missing | Refresh the browser. If needed, recreate only the Grafana container with the monitoring command below. This briefly interrupts dashboard access. |

In a second terminal, set `SCALING_PROJECT` to `fraud-scaling-lab` again if necessary. Use `$env:SCALING_PROJECT='fraud-scaling-lab'` in PowerShell or `export SCALING_PROJECT=fraud-scaling-lab` in Bash. Restore any custom port settings as well.

```text
docker compose -p fraud-lab-monitor -f deploy/scaling/monitoring.yml ps
docker compose -p fraud-lab-monitor -f deploy/scaling/monitoring.yml logs --tail 40
docker compose -p fraud-scaling-lab ps
```

To reload only Grafana's provisioned dashboard after a file change, run the following on your own lab.

```text
docker compose -p fraud-lab-monitor -f deploy/scaling/monitoring.yml up -d --no-deps --force-recreate grafana
```

### What a collection failure looks like

![Local Grafana dashboard with Healthy falling from 1 to 0 and the other charts stopping around 05:09 UTC](grafana-collection-gap.png)

In this local run the yellow **Healthy** line dropped to zero. **Collector age** and the service graphs stopped receiving points. The controller rejected slow samples and Prometheus raised `ScalingMonitorUnavailable`. Blank graphs here mean missing measurements, not that all the containers stopped.

The controller rejects a collection that takes over 25 seconds. On Docker Desktop, **Host resources** measures the Linux virtual machine. Check the physical computer in Task Manager or Activity Monitor as well. If `docker ps` is slow, reduce competing workloads you control and watch for fresh samples. Avoid enabling automatic changes while readings are unreliable.

### Ports

The dashboard and Prometheus bind to the Docker host's loopback address. On a remote host, use an approved private connection such as an SSH tunnel. Keep the ports private. A browser on a different computer treats `127.0.0.1` as that computer.

For a second local monitoring stack, choose different ports before running its monitoring commands. Keep the same settings on restart.

| Shell | Grafana | Prometheus |
| --- | --- | --- |
| PowerShell | `$env:SCALING_GRAFANA_PORT='13001'` | `$env:SCALING_PROMETHEUS_PORT='19091'` |
| Bash | `export SCALING_GRAFANA_PORT=13001` | `export SCALING_PROMETHEUS_PORT=19091` |

Then open [Grafana on 13001](http://127.0.0.1:13001/d/fraud-scaling) and [Prometheus on 19091](http://127.0.0.1:19091/alerts).

## Why didn't the count change?

Read the latest controller line in the terminal where you started it. The controller runs on the host, so its output is separate from the container logs.

| What you see | Meaning and next check |
| --- | --- |
| `"mode":"observe"` | Recommendations only. Only use `--apply` with a reviewed policy that sets `"mode":"auto"`. |
| `"action":null`, empty `blocked` | No eligible change. Check sample count, traffic, queue age, CPU and the minimum count. Recent restarts reset the observation window. |
| `"action"` with a service name | A proposal. Wait for a `changed` record and confirm the new replica count in Docker and Grafana. |
| `cooldown` | Wait at least 90 seconds after a change to grow or 300 seconds to shrink. This applies across the project. |
| `service maximum` | The service reached its configured limit. Check the host and database before considering a higher limit. |
| `host CPU` or `host memory` | Check both actual usage and reserved resources. Even an idle machine can have too little capacity for the proposed quotas. |
| `connection budget`, `live connection reserve` or job limit | Check configured pool sizes, application budget and worker concurrency. Adding workers can consume connections reserved for live requests. |
| `database pressure` or `pool wait or errors` | Check PostgreSQL CPU, locks, checkout times and HTTP errors. More replicas can add pressure. |
| `skipped` or a count stays above one | New activity can cancel a removal. Check ongoing requests, ready jobs, running jobs and both the Compose and policy minima. |
| `hold` | The controller could not use this sample. Check the reason and the next successful measurement. A continuous run tries again. A bounded test stops on collection failure. |

If the controller reports a mismatched configuration, use the exact same project, files, profiles and environment as the deployment. For repeated slow samples, check Docker host resources and database response times.

## Stop safely and recover

1. Stop the foreground controller with **Ctrl+C** and wait for the current change to finish. For a background controller, create the file `.local/scaling/<project>/stop`, replacing `<project>` with the application project name. Remove the marker before the next start.
2. Check `docker compose -p fraud-scaling-lab ps` and the last operation in `.local/scaling/fraud-scaling-lab/last-change.json`. That file exists only after an attempted automatic change.
3. If the count is unexpected, check for active requests and running jobs before changing it. A failed readiness check triggers a rollback attempt. Verify the result yourself. A pending operation blocks automatic mode until counts and health are reconciled.
4. If startup reports an existing `controller.lock`, check the PID inside the file. Keep the lock while the process is alive. Follow the [recovery procedure](../auto-scaling.md#apply-stop-and-recover) for stale locks or unfinished operations.
5. Restart in observation mode. Confirm fresh data and the expected counts before considering automatic mode again.

Avoid deleting volumes to troubleshoot missing measurements. The application database and monitoring history are separate from the controller process.
