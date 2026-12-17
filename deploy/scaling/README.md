# Backend autoscaling

**[Start everything with one command](../../docs/scaling/start.md)** using `bash tools/local-demo/demo.sh up --monitor` for the full demo. Open [demo Grafana](http://127.0.0.1:13001/d/fraud-scaling) or [regular Grafana](http://127.0.0.1:13000/d/fraud-scaling). Check **Collector age** first. A healthy controller takes a fresh reading about every 15 seconds. Then check **Controller** for **Healthy = 1** and **Automatic = 0** in observation mode.

| I want to… | Where to go |
| --- | --- |
| Start from a fresh checkout | [Set up Docker and the dashboard](../../docs/scaling/getting-started.md) |
| Understand a graph or alert | [Read Grafana, panel by panel](../../docs/scaling/grafana.md) |
| See a replica added and removed | [Run a controlled local exercise](../../docs/scaling/practice.md) |
| Find settings for my hardware | [Run an isolated calibration and review the measured policy](../../docs/scaling/calibration.md) |
| Fix missing data or a blocked change | [Troubleshoot the system](../../docs/scaling/troubleshooting.md) |
| Tune limits, deploy to EC2 or review test evidence | [Operations and readiness](../../docs/auto-scaling.md) |

## Who does what?

A **replica** is one running copy of a service. The controller watches five APIs and six background workers on one Docker host. It can change one service by one replica at a time. Grafana displays what happened. Only the controller can apply scaling decisions.

```mermaid
flowchart LR
    A[Docker, APIs and PostgreSQL] -->|Measurements| B[Controller]
    B -->|Metrics file| C[Exporter]
    C -->|Scraped every 10 seconds| D[Prometheus]
    D -->|History| E[Grafana]
    B -->|Only in automatic mode| F[Docker Compose]
    F -->|Adjust replicas| A
```

## When does it scale?

| Change | Default rule |
| --- | --- |
| Add an API replica | For 3 consecutive intervals, at least 25 requests per interval, at least 70% of the CPU quota and p95 latency at or above the service target. |
| Add a worker | For 3 consecutive intervals, the oldest ready job has reached its age threshold and the backlog stays flat or grows. |
| Remove a replica | For 12 consecutive intervals, CPU stays at or below 20% with no new requests or active work. Workers must also have no ready jobs. |

For the Decision Engine, the p95 target is **250 ms**. That means the aim is for 95% of measured requests to finish within 250 ms. High latency alone won't add a replica.

The controller checks host resources, database pressure and configured limits. Even if PostgreSQL allows 1,000 connections, the default application budget is **150**. After a change, it waits at least 90 seconds before adding a replica or 5 minutes before removing one.

**Observation is the default.** Automatic changes require both `"mode": "auto"` in a copy of [policy.json](policy.json) and the `--apply` flag. Ctrl+C stops a foreground controller and preserves the running replicas. Closing Grafana leaves the controller running.

## How much has been tested?

Local Docker tests exercised the Decision Engine API and Ingestion worker. The remaining nine services still need individual load tests. The EC2 configuration was checked locally. Live EC2 capacity, host failover and a throughput improvement remain unverified. The controller requires PostgreSQL on the same Compose host.
