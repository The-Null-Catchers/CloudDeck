# CloudDeck

CloudDeck is a production-oriented multi-server operations and observability platform for developers, DevOps engineers, and small teams. It combines server monitoring, Docker operations, Linux service control, deployments, logs, uptime monitoring, backups, alerts, secure remote access, and workspace collaboration in one control plane.

[![CloudDeck synthetic fleet dashboard](docs/images/portfolio/fleet-dashboard.png)](docs/images/portfolio/README.md)

[Genuine Chromium gallery and source revision](docs/images/portfolio/README.md): [server metrics](docs/images/portfolio/server-details.png), [Docker inventory](docs/images/portfolio/docker-inventory.png), [synthetic log snapshot](docs/images/portfolio/logs-snapshot.png), [deployment history](docs/images/portfolio/deployment-history.png), and [empty backup management](docs/images/portfolio/backup-management.png). These captures demonstrate synthetic UI behavior; they do not prove real infrastructure operations or backup execution.

[Portfolio demo instructions](docs/PORTFOLIO_DEMO.md) · [Engineering case study](docs/CASE_STUDY.md) · [Verification evidence](docs/PORTFOLIO_EVIDENCE.md)

## What is implemented

### Control plane
- Next.js web dashboard with centralized fleet, container, metrics, logs, deployment, backup, health, alert, domain, secrets, audit, member, and security surfaces.
- Fastify API with PostgreSQL, Redis, BullMQ, WebSockets, Argon2id passwords, short-lived JWTs, rotating/revocable refresh sessions, optional TOTP two-factor authentication, RBAC, audit logs, verification/reset flows, and workspace-scoped authorization.
- Personal/team workspaces with member invitations, invitation revocation/acceptance, role management, explicit owner-only ownership transfer, owner safeguards, and global workspace search.

### Server agent and realtime
- Go Linux agent with outbound authenticated WebSocket, one-time pairing, heartbeat telemetry, reconnect, and protected credential storage.
- CPU/RAM/disk/load/network collection with one-minute PostgreSQL aggregation and durable hourly rollups.
- Redis-backed cross-instance routing for agent commands, realtime logs, and browser terminal sessions.
- Browser terminal with explicit permission, one-time tickets, PTY lifecycle, resize/input channels, audit records, and a bounded session lifetime.

### Fleet and observability
- Centralized `/servers` fleet inventory with online/offline/pending status, current pressure, last-seen state, server creation, and one-time pairing-token display.
- Workspace-wide `/containers` Docker inventory with server attribution, search/filtering, compose context, and authorized lifecycle actions.
- Workspace-wide `/metrics` explorer with 1h/6h/24h/7d/30d ranges, fleet trends, per-server pressure, CPU/memory/disk/load/network aggregation, and 15-second refresh.
- Centralized `/logs` explorer for systemd and Docker sources, bounded snapshots, loaded-line filtering, and audited log reads.

### Docker and Linux operations
- Docker container inventory, inspect, stats, bounded logs, start/stop/restart/pause/unpause/remove actions, and Compose project/service management through typed agent commands.
- systemd service inventory plus audited start/stop/restart actions. Unit names are strictly validated and CloudDeck exposes no unrestricted shell-command endpoint.
- Realtime Docker/systemd log subscriptions using one-time WebSocket tickets and bounded in-memory UI buffers.

### Deployments
- GitHub App installation linking with installation-scoped repository/branch discovery.
- Application source configuration for Dockerfile and Compose deployments.
- BullMQ deployment queue and worker with per-application execution leases, cancellation, guarded state transitions, persisted progress/logs, and activation metadata.
- Agent-side clone/build/deploy/readiness execution with bounded typed inputs.

### Availability, domains, secrets, and backups
- Health checks, alert lifecycle, and email/in-app notification pipeline.
- Domain inventory and TLS certificate monitoring with expiry alerts and SSRF-safe public probing.
- Optional least-privilege Caddy/Nginx proxy automation through a separate root helper.
- Encrypted workspace secret storage using AES-256-GCM, metadata/value separation, audited rotation/deletion, and no plaintext list/read API.
- Verified backups for allowlisted directories, Docker volumes, PostgreSQL, and MySQL to local or S3-compatible targets, with SHA-256 manifests, post-write verification, retention cleanup, recurring schedules, encrypted credentials, and confirmed restore workflows.

### Mobile
- Flutter app foundation with rotating refresh-token sessions and secure device storage.
- Dashboard/server monitoring, historical metrics, alerts, notifications, deployment status, Docker inventory, bounded logs, and confirmed container restart for authorized operators.
- Android and iOS CI packaging.

## Architecture

```mermaid
flowchart LR
  Web[Next.js dashboard] --> API[Fastify API]
  Mobile[Flutter app] --> API
  API --> PG[(PostgreSQL)]
  API --> Redis[(Redis / BullMQ / realtime routing)]
  Agent[Go agent on managed host] -->|Outbound TLS WebSocket| API
  Agent --> Docker[Docker Engine Unix socket]
  Agent --> Systemd[systemd / journald]
```

CloudDeck deliberately separates the control plane from privileged host operations. Non-terminal host actions are explicitly typed, validated, authorized, and audited. There is no generic arbitrary-command API.

## Local development

Requires Node 22, npm 11.9.0, PostgreSQL 17, Redis 7, and Go 1.23. Mobile CI uses Flutter 3.47.6; browser verification uses Playwright 1.55.0.

```bash
cp .env.example .env
# Edit connection URLs and generate real local JWT/master keys first.
set -a; . ./.env; set +a
npm ci
npm run migrate
npm run dev
PORT=3000 npm run dev:web # second terminal, after exporting the same .env
```

Generate a local development master key once with `openssl rand -base64 32` and place it in `CLOUDDECK_MASTER_KEY`. Production deployments should inject it through the platform secret manager rather than committing it.

Before opening a PR run:

```bash
npm run lint
npm run typecheck
npm test
npm run build
cd services/agent && go test ./... && go build ./...
```

## Tests and what they prove

| Suite | Runs in CI job | Covers |
|---|---|---|
| `npm test` (API, web, shared) against PostgreSQL 17 and Redis 7 | `node` | Main API flows; workspace isolation (`workspace-isolation.test.ts`, `permissions.test.ts`); deployment leases and transition races; separate-process Redis routing |
| `go test ./...` in `services/agent` | `agent` | Typed Docker, systemd, deployment and backup operations; archive path safety; terminal sessions |
| Playwright (`apps/web/e2e`) | `e2e` | Sign-in and dashboard on a seeded synthetic workspace |
| `scripts/backup-integration.sh up && … test` | `backup-integration` | The real Go agent against disposable servers: S3, PostgreSQL and MySQL backup and restore, and the agent lifecycle (pairing, a killed agent going offline and recovering, a viewer denied and an owner allowed to restart a container, with audit) |

The integration script needs Docker, or rootless Podman with its socket started (`systemctl --user start podman.socket`). The `backup-integration` job uploads a redacted, timestamped record of the agent lifecycle run as `clouddeck-agent-lifecycle-evidence`. Results and the revisions they were taken at are in [portfolio evidence](docs/PORTFOLIO_EVIDENCE.md).

### Limits

- The agent is tested as a local process next to the API, not as an installed systemd service on a separate host.
- The gallery screenshots use a synthetic workspace; they show UI behaviour, not real infrastructure.
- Multi-instance failover, disaster-recovery drills, load tests and mobile signing are not verified (see [feature status](docs/FEATURE_STATUS.md) and the [recovery runbook](docs/RECOVERY_RUNBOOK.md)).
- Requests refused by role checks return 403 and are not written to the audit log.

## Backup encryption requirement

New local and S3 backup payloads require a base64-encoded 32-byte `CLOUDDECK_BACKUP_ENCRYPTION_KEY` in the **agent environment**. Set `CLOUDDECK_BACKUP_ENCRYPTION_KEY_VERSION` to a positive integer (default `1`). When rotating keys, retain older versions as `CLOUDDECK_BACKUP_ENCRYPTION_KEY_V<version>` until every backup encrypted with them has expired or been safely migrated. Do not commit keys to Git or include them in screenshots. Backups fail closed when the active key is absent or invalid.

## Pair an agent

Create a server in the dashboard and use its server ID and one-time pairing token:

```bash
cd services/agent
go build -o clouddeck-agent .
# Start a temporary root shell to avoid putting secrets in command-line arguments.
sudo bash
# From inside that root Bash shell, in the services/agent directory:
read -rs -p "One-time pairing token: " CLOUDDECK_PAIRING_TOKEN; echo
read -rs -p "Backup encryption key (base64, 32 bytes): " CLOUDDECK_BACKUP_ENCRYPTION_KEY; echo
export CLOUDDECK_PAIRING_TOKEN CLOUDDECK_BACKUP_ENCRYPTION_KEY
CLOUDDECK_API_URL=https://api.example.com CLOUDDECK_SERVER_ID=<server-uuid> CLOUDDECK_AGENT_BIN="$PWD/clouddeck-agent" ./install.sh
unset CLOUDDECK_PAIRING_TOKEN CLOUDDECK_BACKUP_ENCRYPTION_KEY
exit
```

The installer pairs once, saves the long-lived credential in a `0600` file, and starts a dedicated systemd service. Docker access is opt-in via `CLOUDDECK_DOCKER_SOCKET=/var/run/docker.sock`; Docker group membership is effectively root-equivalent. systemd service control should receive only the specific sudo/polkit permissions required by the deployment. Do not grant unrestricted passwordless sudo.

### Optional proxy helper

Managed Caddy/Nginx configuration is intentionally separate from the unprivileged Agent. Build and install the helper only on servers where CloudDeck should manage reverse-proxy fragments:

```bash
cd services/agent
go build -o clouddeck-proxy-helper ./proxyhelper
sudo env CLOUDDECK_PROXY_HELPER_BIN="$PWD/clouddeck-proxy-helper" ./install-proxy-helper.sh
```

For Caddy, add this import once to the server's main `/etc/caddy/Caddyfile`:

```caddy
import /etc/caddy/clouddeck.d/*
```

The helper refuses Caddy changes unless that import exists. Nginx apply verifies the generated `conf.d` file is present in `nginx -T` before reload.

## Documentation

- [Feature status](docs/FEATURE_STATUS.md)
- [Architecture](docs/ARCHITECTURE.md)
- [Agent protocol](docs/AGENT_PROTOCOL.md)
- [Security](docs/SECURITY.md)
- [Deployment](docs/DEPLOYMENT.md)
- [Engineering case study](docs/CASE_STUDY.md)
- [Portfolio demo](docs/PORTFOLIO_DEMO.md)
- [Portfolio evidence and remaining gates](docs/PORTFOLIO_EVIDENCE.md)
- [Recovery runbook and backup integration suite](docs/RECOVERY_RUNBOOK.md)
- [Glossary](docs/GLOSSARY.md)
- [Architecture decision records](docs/adr/README.md)

## Current roadmap

The main product surfaces and operational workflows are functional. Remaining work is focused on production hardening and release depth rather than placeholder construction:

1. End-to-end browser coverage for critical operator workflows.
2. Broader concurrency and failure-mode integration tests; the highest-value cross-workspace isolation paths now have dedicated integration coverage.
3. Control-plane metrics/tracing, queue dashboards, SLOs, and operational runbooks.
4. Validate authenticated local/S3 backup payload encryption, versioned keys, and isolated restore drills at the exact release SHA. Agent-level S3, PostgreSQL and MySQL recovery now runs against disposable real servers in the `backup-integration` CI job (`scripts/backup-integration.sh`); API/worker-driven drills, retention and production-like storage remain open.
5. Richer rollout strategies such as staged/canary/blue-green orchestration where appropriate.
6. Mobile release signing/store automation and deeper parity with the web console.
7. Disaster-recovery drills and larger multi-instance/load tests.

See [docs/FEATURE_STATUS.md](docs/FEATURE_STATUS.md) for the detailed implementation matrix and remaining gaps.

## Portfolio roadmap

See the [repository-specific portfolio roadmap](PORTFOLIO_ROADMAP.md) for priorities, acceptance criteria, demo scope, and release evidence. This complements the existing implementation and status documentation.

## Release status and licensing

See the [changelog](CHANGELOG.md), [release checklist](docs/RELEASE_CHECKLIST.md), and [operational recovery runbook](docs/RECOVERY_RUNBOOK.md). No top-level license has been authorized; maintainers must choose licensing before a public release. Android packaging and unsigned iOS CI do not establish device or store readiness.
