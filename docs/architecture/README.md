# Current production architecture

Open [the editable draw.io file](current-production-architecture.drawio), or copy the self-contained draw.io URL from [current-production-architecture.url.txt](current-production-architecture.url.txt).

The diagram has two tabs:

- **Production deployment:** the supported EC2, Docker Compose, HTTPS and RDS configuration, with the local PostgreSQL alternative documented separately.
- **Runtime flows and optional components:** ingestion and decision read contracts, durable jobs, case intake and configuration-gated integrations.

This is a repository-derived view as of 15 December 2026, not an inspection of a live deployment. It does not establish which profiles, replica counts, providers, database variant or feature flags are currently active. One logical PostgreSQL database is shared by all platform services, including Keycloak; queue schemas do not represent separate databases. In the RDS variant, connections validate the database certificate and hostname. The local PostgreSQL alternative runs inside the EC2 deployment and replaces the RDS node.

The topology has one application host. RDS availability, off-instance backups, monitoring, source permissions and workload capacity require operational configuration and verification. The diagram does not assume a load balancer, Kubernetes cluster, cache, external message broker, or automatic host failover. Mailpit is a test-only add-on and is omitted from the production view.

Sources checked:

- [EC2 deployment and operational contract](../../deploy/ec2/README.md), [HTTPS overlay](../../deploy/ec2/compose.yml), [RDS overlay](../../deploy/ec2/compose.rds.yml), [Caddy edge](../../deploy/ec2/Caddyfile) and [nginx gateway](../../docker/gateway/nginx.conf).
- [Base service configuration](../../docker-compose.yml) and [gateway overlay](../../docker-compose.gateway.yml).
- [Authentication contract](../authentication/README.md), [per-service River schemas](../../backend/platform-queue/README.md), and [case intake contract](../../backend/case-manager-service/INTAKE_CONTRACT.md).
- [Statistical intelligence deployment](../statistical-intelligence-deployment.md), [trainer overlay](../../docker-compose.anomaly-trainer.yml), and [AI Assist overlay](../../docker-compose.adaptation-review.yml).
- [Integrated shared-database provider](../../docker-compose.provider-integrated.yml), [source worker overlay](../../docker-compose.screening-sources.yml), and [screening activation boundaries](../../backend/screening-service/POSTGRESQL_PORT_STATUS.md).

Validation: XML structure, unique identifiers, connector endpoints and parent containers, positive geometry and page bounds; URL decompression must reproduce the diagram byte for byte. Application code and runtime configuration are unchanged. Rendering in the live draw.io editor is not covered by these structural checks.
