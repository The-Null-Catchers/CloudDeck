# CloudDeck: engineering case study

## Problem and users
CloudDeck is a self-hosted control plane for developers and small DevOps teams managing multiple Linux servers. It consolidates telemetry, alerting, Docker and systemd inventory, deployments, logs, backups, and audited operator workflows across workspaces.

## Architecture and boundaries
- **Next.js** supplies the web operations console; **Flutter** supplies mobile monitoring and scoped actions.
- **Fastify/Node.js** handles identity, workspace authorization, APIs, WebSocket connections, orchestration, and audit records.
- **PostgreSQL** is the durable source of truth for application state, telemetry aggregates, and operational history.
- **Redis/BullMQ** supports asynchronous work and distributed routing. Redis is not the durable source of truth.
- A **Go Linux agent** maintains an outbound authenticated WebSocket to the control plane. Go offers a compact native executable and access to Linux host APIs without a Node runtime on managed hosts.

Privileged host operations are separate from the control plane. Typed actions have validated payloads; the agent does not accept arbitrary command strings. Docker socket access is opt-in and effectively root-equivalent, so it requires an explicit threat-model decision. systemd permissions must be narrowly scoped.

## Security decisions
- One-time pairing token exchange and protected agent credential storage.
- Rotating/revocable sessions, optional TOTP, workspace RBAC, and auditable sensitive actions.
- One-time browser realtime/terminal tickets and a time-limited terminal session. Terminal contents are not stored as persistent audit records.
- Secrets are encrypted and plaintext values are not exposed through metadata APIs.
- Backups use AES-256-GCM chunked authenticated encryption at rest, with key version metadata and ciphertext SHA-256. The plaintext archive is separately checksummed and validated before restore. Key rotation requires retention of old keys until dependent backups expire.

## Monitoring and realtime
Agents emit heartbeats and CPU/memory/disk/load/network telemetry. The API persists minute aggregates and hourly rollups. The control plane handles offline detection and recovery alerts. Realtime log subscriptions use bounded messages and a distinct lifecycle from short request-response commands.

## Deployment lifecycle
An authorized GitHub App installation scopes repository and branch discovery. A deployment resolves a commit, enters a persisted state machine, and is handled by a BullMQ worker with an application-scoped execution lease. The agent performs typed Dockerfile/Compose actions, reports bounded progress/logs, checks readiness, and attempts controlled rollback where supported. Retries and worker crashes must be tested for duplicate execution before production scaling.

## Backup and recovery
Allowlisted directories, local Docker volumes, and PostgreSQL/MySQL sources can be archived to local or S3-compatible storage. Archives are validated, encrypted, and accompanied by checksums and versioned key metadata. Filesystem restoration stages data before replacement, preserving a rollback path. Database restore is sensitive and must be rehearsed only against disposable databases. The opt-in PostgreSQL rehearsal exercises real dump/restore tools against 100 synthetic rows, rejects wrong credentials and verifies historical-key recovery. It does not prove MySQL or atomic interrupted-database recovery. Root and nested directory modes are applied after extraction so read-only directory permissions cannot prevent writing their contents; malformed and duplicate archive paths fail before activation.

## Engineering trade-offs
- **Outbound agent versus inbound SSH:** outbound TLS avoids opening management ports on every host, at the cost of WebSocket reconnection and distributed routing complexity.
- **Typed operations versus arbitrary shell:** narrower flexibility but a smaller attack surface and more precise authorization/audit behavior.
- **PostgreSQL plus Redis versus Redis-only queues/state:** durable history and recovery at the cost of maintaining two stateful services.
- **Single-target rollout versus canary orchestration:** a smaller reproducible first milestone, with rollout sophistication deferred until measurable deployment needs justify it.

## An actual failure: losing an agent

The failure CloudDeck must handle most often is an agent that disappears without saying goodbye: the host reboots, the process is killed, or the network drops. The integration test reproduces this with the real Go agent and `SIGKILL`, so the agent sends nothing on the way out.

**Decision: heartbeats, not the socket, decide liveness.** A closed WebSocket does not mark a server offline. Only the absence of heartbeats for 90 s does, checked by a sweep every 30 s. The alternative, marking the server offline as soon as its socket closes, reacts faster but raises an alert on every API restart, load-balancer reconnect or brief network blip. The cost is detection latency: in the recorded run the server went offline 92 s after the kill, and an alert opened at the same moment.

**Recovery without operator action.** The agent restarts from the credential it saved during pairing; the one-time pairing token is already consumed and is refused if replayed. On its first heartbeat the server returns to online, the offline alert resolves, and measurements resume in a new per-minute bucket. Nothing in between is backfilled: the gap in the metrics is the honest record of the outage.

**Decision: authorization before dispatch.** In the same run a viewer asks the agent to restart a container and an owner makes the identical request. Role checks run in the API before any command reaches the agent, so the viewer's request returns 403 and the container's start time is unchanged, while the owner's request is audited as requested and then succeeded. The alternative, letting the agent enforce roles, would need role data on every host and would leave a compromised control-plane path able to reach the agent anyway. A consequence worth noting: denied requests are refused before anything is recorded, so they do not appear in the audit log.

The timestamps for each step are in [portfolio evidence](PORTFOLIO_EVIDENCE.md#december-18-agent-lifecycle-and-access-roles).

## Known limitations and evidence
See [Feature status](FEATURE_STATUS.md), [Agent protocol](AGENT_PROTOCOL.md), and [Portfolio evidence](PORTFOLIO_EVIDENCE.md). CI results do not replace production-host permission testing, disaster-recovery drills, multi-instance failure injection, or mobile signing. The project is not claimed production-ready until these gates are verified.

## Operational evidence and recovery limits

The [gallery](images/portfolio/README.md) proves genuine synthetic UI rendering at its recorded revision. PostgreSQL-backed API tests exercise session/workspace isolation and execution-lease fencing; separate-process Redis tests exercise command/log/terminal envelope routing. Process-local ticket consumption still requires affinity. Pub/Sub does not replay missed messages, and queued-only deployment reconciliation does not resolve every active execution after a crash. The [recovery runbook](RECOVERY_RUNBOOK.md) makes these limits explicit rather than claiming automatic disaster recovery. Local `/tmp` crypto benchmarks measure memory-backed filesystem behavior; they are not production throughput evidence.
