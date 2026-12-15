# EC2 host availability review

The current EC2 template creates one instance and one Elastic IP. Caddy,
the Nginx gateway, Keycloak, and the application containers run on that
instance. The local PostgreSQL mode keeps the writer and backups on the same
host. The RDS overlay can put the writer on a separate database instance or
deployment. It still runs the gateway, Keycloak, and application containers
on one EC2 instance. The selected RDS instance's availability configuration
is an operator setting.

| Component | Failure on the current deployment | Target for a new staging deployment |
| --- | --- | --- |
| Ingress | Losing the EC2 host removes the public route and OIDC discovery. | Give a managed HTTPS Application Load Balancer a private gateway target in each of two Availability Zones. Retain a single application origin, verify forwarded headers, and gate traffic on per-target readiness. |
| Keycloak | Losing its process or host interrupts authentication and identity-provider callbacks. | Run a single Keycloak cluster on separate hosts, using one shared Keycloak schema and verified inter-node discovery and cache transport. Use the same realm issuer on both nodes. |
| PostgreSQL | Losing the local writer interrupts application reads, writes, queues and identity operations. | Use one RDS PostgreSQL Multi-AZ writer endpoint with verified TLS. Preserve per-service schema ownership, migration histories and least-privilege roles in one logical database. |

The ALB needs targets in separate Availability Zones to survive a host or zone
loss. It can route to unhealthy targets when every target is unhealthy, so the
application must still return dependency errors accurately during a database
outage. Select an internet-facing or internal load balancer to match the
current access policy. [AWS load balancing and Availability Zones](https://docs.aws.amazon.com/elasticloadbalancing/latest/userguide/how-elastic-load-balancing-works.html) · [AWS target health checks](https://docs.aws.amazon.com/elasticloadbalancing/latest/application/target-group-health-checks.html)

RDS Multi-AZ DB instance deployments keep a synchronous standby in another
Availability Zone. Budget pools against the surviving writer and count the
connection caps on both application hosts, including Keycloak, workers,
optional services and rollout overlap. Exercise real driver reconnects and
verify the writer endpoint and CA from each host. [Amazon RDS Multi-AZ DB instances](https://docs.aws.amazon.com/AmazonRDS/latest/UserGuide/Concepts.MultiAZSingleStandby.html)

Keycloak's single-cluster approach can span Availability Zones when the nodes
have suitable network latency and connectivity. Configure and test cluster
membership before treating separate processes as redundant. Keep the public
issuer, callback and logout URLs stable during node replacement. [Keycloak high availability](https://www.keycloak.org/high-availability/introduction) · [Keycloak scaling](https://www.keycloak.org/getting-started/getting-started-scaling-and-tuning)

## Staging implementation order

1. Inventory the running EC2 deployment, including access mode, domain,
   Availability Zone, database mode, recent backups, and live replica counts.
   Agree recovery time and acceptable data loss before starting fault tests.
2. Set up a recoverable Multi-AZ PostgreSQL staging database and restore a
   representative snapshot. Confirm extension availability, owner roles,
   TLS validation, migration history, and database-wide resource headroom.
   Verify an off-host backup by restoring it into an isolated database.
3. Provision two application targets and the clustered Keycloak deployment.
   Build each release once and distribute the same images and intended signing
   key ring. Replace host-only identity and secret files with repeatable secure
   provisioning. Inventory shared artifacts, reference datasets and generated
   configuration before removing a host. The existing deployment lock lives
   on one host. Use a single release job for shared migrations before starting
   containers on both hosts.
4. Register both targets and verify origin headers, TLS, readiness and
   per-target routing on a staging domain. Size the surviving host and
   database for the intended failure workload. Promote only after the staged
   failure tests pass.

## Failure tests before rollout

- Under a fixed arrival rate, remove one gateway target and then stop one
  application host. Record failed requests, p95 latency, in-flight work,
  recovery time and whether the remaining target stays within resource limits.
- Start login on one Keycloak node, remove it, and finish login and logout
  through the surviving node. Verify an existing browser session and a fresh
  machine token exchange as separate checks.
- Trigger a controlled failover of the staging PostgreSQL writer. Check
  transaction recovery, tenant-scoped reads and writes, queue backlog, and
  duplicate side effects. Submit the same signed Auth proof before and after
  failover to verify the committed receipt remains effective. For a restore
  that can lose receipts, follow the proof-expiry cutover guidance before
  reopening token exchanges.
- Restore a backup independently. Verify tenant counts, signing-key
  continuity, schema compatibility and worker recovery. Compare measured
  recovery time and data loss with the agreed objectives.

The current `run.sh`, `rds.py`, and `instance.json` still describe a
single-host application deployment. The staging topology and its failure
tests are required before claiming host-level availability.
