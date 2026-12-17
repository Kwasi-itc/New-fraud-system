# Set up your first autoscaling lab

For the full demo, regular Compose project or EC2, use [one-command startup](start.md). The instructions below create a separate practice project.

[Overview](../../deploy/scaling/README.md) · [Read Grafana](grafana.md) · [Practice](practice.md) · [Troubleshooting](troubleshooting.md)

If [Grafana](http://127.0.0.1:13000/d/fraud-scaling) already opens and shows recent measurements, go straight to [reading the dashboard](grafana.md). You can follow that guide without changing any containers.

These steps create an isolated local Docker project with two synthetic tenants. The controller starts in **observation mode**. The application allows anyone who can reach it to change tenant data. Keep the lab on your own machine and use synthetic records.

## 1. Check your tools

Open a terminal in the repository root, where `docker-compose.yml` lives. Start Docker Desktop in Linux container mode or use a Linux Docker host. Use Node.js 22 or newer. Run each command separately.

```text
node --version
docker info
docker compose version
docker compose config --help
docker compose scale --help
```

Docker must show a running server. Check that the last two commands list `--hash` and `--no-deps`, respectively. Keep this terminal open. Stop at the first error and check [troubleshooting](troubleshooting.md).

## 2. Choose one setup

Use **PowerShell** on Windows or **Bash** on Linux and macOS. Both start the same lab. Keep the same project, network, volume and file list every time you use this lab. Run the environment and array definitions again whenever you open a new terminal.

The extra PostgreSQL file sets a lab-only ceiling of 1,000 connections. The controller still limits the application to 150 by default. Use a new lab volume. Never point these commands at an existing application database.

### PowerShell

```powershell
$env:SCALING_PROJECT = 'fraud-scaling-lab'
$env:FRAUD_INTERNAL_NETWORK = 'fraud-scaling-lab_internal'
$env:POSTGRES_DATA_VOLUME_NAME = 'fraud-scaling-lab-data'
$env:POSTGRES_GATEWAY_PORT = '18128'
$env:SCALING_POSTGRES_MAX_CONNECTIONS = '1000'
$stack = @('-p', $env:SCALING_PROJECT, '-f', 'docker-compose.yml',
  '-f', 'docker-compose.gateway.yml', '-f', 'deploy/scaling/services.yml',
  '-f', 'deploy/scaling/postgres-lab.yml', '--profile', 'screening-worker')
docker compose @stack up -d --build --wait --wait-timeout 600
node tools/local-demo/open.mjs seed
node deploy/scaling/run.mjs --once -- @stack
```

### Bash

```bash
export SCALING_PROJECT=fraud-scaling-lab
export FRAUD_INTERNAL_NETWORK=fraud-scaling-lab_internal
export POSTGRES_DATA_VOLUME_NAME=fraud-scaling-lab-data
export POSTGRES_GATEWAY_PORT=18128
export SCALING_POSTGRES_MAX_CONNECTIONS=1000
stack=(-p "$SCALING_PROJECT" -f docker-compose.yml
  -f docker-compose.gateway.yml -f deploy/scaling/services.yml
  -f deploy/scaling/postgres-lab.yml --profile screening-worker)
docker compose "${stack[@]}" up -d --build --wait --wait-timeout 600
node tools/local-demo/open.mjs seed
node deploy/scaling/run.mjs --once -- "${stack[@]}"
```

The first build can take several minutes. Open [the lab](http://localhost:18128/tenants). You should see North Demo and South Demo. The one-time check prints the project, `"mode":"observe"` and a measurement. It creates the metrics file, then exits. You need a running controller for live charts.

## 3. Start monitoring

Run this in the same terminal in either shell. Use a dedicated monitoring project per lab to keep the histories separate. If ports 13000 or 19090 are already in use, see [port settings](troubleshooting.md#ports).

```text
docker compose -p fraud-lab-monitor -f deploy/scaling/monitoring.yml up -d
docker compose -p fraud-lab-monitor -f deploy/scaling/monitoring.yml ps
```

Expect three running containers named **exporter**, **prometheus** and **grafana**. Start the continuous controller and leave it running.

**PowerShell**

```powershell
node deploy/scaling/run.mjs -- @stack
```

**Bash**

```bash
node deploy/scaling/run.mjs -- "${stack[@]}"
```

Each output line describes one check. With the default lab, `"connections":61` is the sum of configured pool sizes and `"ceiling":150` is the budget. `"action":null` means there is no recommendation this time.

## 4. Prove that the charts are live

1. Open [Grafana](http://127.0.0.1:13000/d/fraud-scaling). No login is needed for this local viewer. Allow about a minute for the first readings.
2. Check that **Collector age** repeatedly falls, **Healthy** is 1, and **Automatic** is 0. Check [Prometheus targets](http://127.0.0.1:19090/targets) for the `fraud` target in the UP state.
3. In the lab, open a tenant and browse the scenarios a few times. Watch **API requests per second** over the next two refreshes. A brief rise confirms the path from the app to the dashboard. A few page loads rarely trigger scaling.
4. Follow the [dashboard tour](grafana.md) or try the [one-replica exercise](practice.md).

## 5. Stop and resume

Press **Ctrl+C** in the controller terminal and wait for it to exit. This preserves replica counts. Stop monitoring first, then the application if you are finished with the lab.

```text
docker compose -p fraud-lab-monitor -f deploy/scaling/monitoring.yml stop
```

Use `docker compose @stack stop` in PowerShell or `docker compose "${stack[@]}" stop` in Bash. These commands keep the data volumes. To resume, restore the same environment and array from step 2, run the application `up` command again and repeat step 3. You can skip seeding if the tenants already exist. A new deployment can restore Compose's starting replica counts.

For the existing demo with the trainer, or an EC2 installation, use the [operations guide](../auto-scaling.md). Those projects have different names and settings.
