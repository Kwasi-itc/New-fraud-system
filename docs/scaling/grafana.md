# How to read the autoscaling dashboard

If you used [one-command startup](start.md) for the full demo, open [Grafana on port 13001](http://127.0.0.1:13001/d/fraud-scaling). The default links below use port 13000 for the separate practice lab or regular deployment.

To choose thresholds for your hardware, [run a calibration alongside Grafana](calibration.md).

[Overview](../../deploy/scaling/README.md) · [Setup](getting-started.md) · [Practice](practice.md) · [Troubleshooting](troubleshooting.md)

Open [Fraud services · scaling](http://127.0.0.1:13000/d/fraud-scaling) on the Docker host. The local dashboard is read-only and opens without signing in. The fraud application's tenant dashboard is a separate page. Grafana combines measurements across tenants for this Docker project.

## Your first minute

1. Set the time range at the top right to **Last 15 minutes**. The dashboard normally opens with 30 minutes of history and refreshes every 10 seconds.
2. Check **Collector age** first. The line should rise and fall as fresh measurements arrive. If it keeps climbing past 90 seconds or disappears, [check collection](troubleshooting.md) before trusting the other numbers.
3. Read **Controller**. The three lines can overlap. Use the legend to isolate one at a time and hover near the right side of the chart to see recent values.
4. Compare **Scaling recommendations** with **Replicas** for the same service. A recommendation shows what the controller wants to do. A new replica count shows what it observed after the change.
5. Check **API latency**, **HTTP 5xx** and **Oldest due job** after a change. A successful change should help users or reduce waiting work. A higher replica count alone can't show that.

| Controller line | 0 | 1 |
| --- | --- | --- |
| Healthy | Collection failed. Check the controller terminal. | Last collection succeeded. Check its age as well. |
| Automatic | Recommendations only. | The controller may change running replicas. |
| Blocked | No proposed change was held. | At least one change was held. Read `blocked` in the controller output. |

A missing line means there is no current reading. Don't interpret it as zero. For a healthy, quiet lab in observation mode, look for **Healthy 1, Automatic 0, Blocked 0**.

## What a real scale-up looks like

![Grafana showing the Decision Engine and Ingestion worker replica changes, recommendations, configured database pools and a gap in collection](grafana-replicas.png)

Start at the bottom right. The red **+1** recommendation near 00:29 comes before the red **Replicas** line on the left rises to two. The later yellow change belongs to the Ingestion worker. The gap across several charts lines up with **Healthy** dropping to zero. Treat that period as missing data.

During the local Decision Engine exercise, the following values appeared in Prometheus. Times are approximate and in UTC. Your browser normally displays local time.

| Time | Recommendation | Decision Engine API replicas | Configured pool total |
| --- | ---: | ---: | ---: |
| 00:28:30 | 0 | 1 | 61 |
| 00:29:00 | +1 | 1 | 61 |
| 00:29:30 | 0 | 2 | 65 |
| 00:30:10 | −1 | 2 | 65 |
| 00:32:50 | 0 | 1 | 61 |

The new API replica could open four additional database connections. Its pool increased the configured total from 61 to 65. Actual open sessions depended on demand. The test used shorter timing rules than the defaults. The collector also missed a sample during this run, so use the terminal's `changed` record to find when a change finished.

## Choose a chart by the question you have

The charts use Docker service names. For instance, `decision-engine-service` handles requests while `decision-engine-worker` processes background jobs. Select the same name on each chart to compare them over the same time period. A panel's information icon explains its units and how to read it.

### Is the backend keeping up?

| Panel | How to read it |
| --- | --- |
| API requests per second | Completed requests across all replicas of each API. A rise means more requests are finishing. One user action can cause several requests. |
| API latency · p95 bucket | Approximate time within which 95 out of 100 requests finished. A value of 250 ms means the 95th percentile fell in the bucket ending at 250 ms. Check traffic alongside latency. |
| HTTP 5xx | Percentage of requests that returned a server error inside the API. If users report failures while this reads zero, also check gateway logs. |
| Due jobs · capped at 1,000 | Work a worker can pick up now. A value of 1,000 means at least 1,000. Future retries and jobs already running are excluded. |
| Oldest due job | How long the oldest ready job has waited. A growing age alongside a flat or growing backlog suggests the worker is falling behind. |

### Is there room for another replica?

| Panel | How to read it |
| --- | --- |
| Host resources | CPU and memory across the whole Docker host, including unrelated containers. The default policy holds growth when either reaches 85%. |
| CPU per service / quota | Share of the service's combined CPU allowance in use. An API using 1.4 of its two allocated cores reads 70%. |
| CPU consumption | Actual logical cores used by each service and PostgreSQL. At three database cores the default policy blocks growth. |
| Service memory | Memory used by all replicas of each service combined. Check whether growth coincides with a new replica or continues at a steady count. |

### Is PostgreSQL slowing requests?

| Panel | How to read it |
| --- | --- |
| PostgreSQL connections | **Connected** counts open client sessions. **Active** counts sessions running queries. **Configured pools** is how many connections services could open. **Application budget** is the allowed ceiling for scaling. |
| Checked out connections | Connections currently borrowed from each API's main pool. These can be lower than the total open connections. |
| Average pool checkout | How long an API waits on average to borrow a connection. At 15 ms or higher the default policy holds growth for that API. Compare it with latency and database CPU. |

A slow API with high CPU, low checkout time and few errors may benefit from another replica. If latency rises together with checkout time or database CPU, inspect the database first. The graphs help narrow down the cause. They cannot identify a slow SQL statement on their own.

## Check alerts

Open [Prometheus alerts](http://127.0.0.1:19090/alerts). **Inactive** means the condition is clear, **Pending** means the condition is present but still within the waiting period, and **Firing** means it persisted long enough to trigger the rule.

| Alert | When it fires | First action |
| --- | --- | --- |
| ScalingMonitorUnavailable | Missing, failed or unreadable collection, a failed scrape or a snapshot older than 90 seconds, persisting for 30 seconds | Check the controller terminal and [scrape target](http://127.0.0.1:19090/targets). |
| ScalingBlocked | At least one change remains blocked for 1 minute | Read the reason. A cooldown can be normal. |
| QueueBacklog | A worker's oldest ready job has waited over 60 seconds for 2 minutes | Check the worker, queue trend and database pressure. |

Alerts are visible locally. No email, Slack or pager delivery is configured.

## Where do these numbers come from?

Every 15 seconds the host controller reads Docker usage, API counters and PostgreSQL queue and session data. It writes a snapshot to `.local/scaling/<project>/metrics/fraud.prom`. The **exporter** makes that file available to **Prometheus**, which reads it every 10 seconds, keeps up to seven days or 1 GB of history and evaluates alerts every 15 seconds. **Grafana** queries Prometheus to draw the charts.

The controller can run without Grafana. Closing the browser has no effect on scaling. If the controller stops, the exporter can keep returning an old file. That is why **Collector age** is the first panel to check.
