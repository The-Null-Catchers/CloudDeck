# Architecture

The web frontend and API are the public services; PostgreSQL and Redis must remain private. Agents initiate outbound WebSocket connections. PostgreSQL owns identity, sessions, membership, inventory, metrics, durable notification delivery state, and append-only audit history. Redis backs BullMQ deployment execution and notification email delivery queues. The web client keeps its access token in memory and refreshes through an HttpOnly SameSite cookie.

Metric samples arrive every 15 seconds and are aggregated into one row per server per minute. A distributed-safe periodic rollup worker recomputes completed hours into `server_metrics_hourly`, then deletes minute rows only after the matching hourly bucket exists and the configured raw-retention window has elapsed. Hourly history has its own configurable retention window.

The defaults keep 48 hours of minute data and 90 days of hourly data. `METRICS_RAW_RETENTION_HOURS` is bounded to 24–168 hours and `METRICS_HOURLY_RETENTION_DAYS` to 30–365 days. Short API ranges (1h/6h/24h) read minute buckets; 7d/30d read hourly rollups and fill any not-yet-persisted recent hour from remaining raw rows. This keeps 30-day responses near hundreds rather than tens of thousands of points while avoiding gaps if the rollup runner is briefly delayed.

The rollup is idempotent and safe across multiple API replicas because each run derives hourly rows deterministically with upserts; raw deletion requires a corresponding hourly row. PostgreSQL can later migrate these tables to TimescaleDB without changing endpoint shapes.

All multi-tenant reads join or check organization membership before accessing server resources. Only owners/admins may create servers. Agents have per-server credentials hashed in storage; they cannot call user routes. The API sends only typed, allowlisted Docker, systemd, log, terminal-session, and deployment actions after resource authorization, validation, and audit checks. See `AGENT_PROTOCOL.md`.

Some database tables still reserve schema for later modules; schema existence alone does not imply a completed product surface.


## Health checks and alerts

CloudDeck runs external HTTP, HTTPS, and TCP health checks from the API tier. Due checks are claimed in PostgreSQL using `FOR UPDATE SKIP LOCKED`, and `next_check_at` is advanced before network I/O. This makes scheduling safe across multiple API replicas without a single in-memory scheduler owner.

Each result records latency, success, HTTP status when applicable, and a bounded error. Consecutive failures are tracked on the check. Once `failure_threshold` is reached, CloudDeck opens one health-check alert and creates notifications for workspace members. A later successful probe resolves the alert and creates recovery notifications.

The central runner is intended for public endpoints. Private-network checks should use the managed-server Agent in a later phase rather than turning the CloudDeck API into a private-network proxy.


## Notification delivery

In-app notifications are inserted in the same PostgreSQL transaction that opens or resolves an alert. Verified recipients also receive a row in the durable `notification_deliveries` outbox. A reconciler places pending delivery IDs onto the `clouddeck-notifications` BullMQ queue, and an email worker delivers them with bounded exponential retries.

The queue payload contains only the delivery ID; email addresses, titles, bodies, and links remain in PostgreSQL. Workers claim a pending row before delivery, persist attempt state, and mark terminal failures after the configured BullMQ attempts are exhausted. Stale `sending` rows are returned to `pending` after a lease-style timeout so worker crashes do not permanently strand mail.

Operational email links accept only internal CloudDeck paths and are expanded against `APP_ORIGIN`. SMTP failures do not roll back health results or alert creation. The delivery model is intentionally channel-oriented so webhook, Slack, and Telegram adapters can be added later without changing alert generation.


## Domains and TLS monitoring

Domains are attached to applications and record the intended reverse-proxy type plus a validated loopback target port. The API normalizes hostnames to ASCII DNS form and stores certificate status separately from proxy configuration state.

A distributed TLS runner claims due domains with PostgreSQL `FOR UPDATE SKIP LOCKED`, advances `next_tls_check_at` before network I/O, and checks each public hostname on port 443 every six hours. DNS answers are rejected if any address is private, loopback, link-local, carrier-grade NAT, multicast, documentation, benchmark, or otherwise reserved. The TLS socket connects to the validated address while retaining the original hostname for SNI and certificate verification context.

Certificate expiry warnings use the normal alert and notification pipeline. The default warning window is 14 days and can be bounded with `SSL_EXPIRY_WARNING_DAYS`. Expiry alerts are de-duplicated per domain and resolve automatically after a later valid certificate has more than the warning window remaining.

Reverse-proxy mutation is never performed directly by the unprivileged Agent. The Agent keeps `NoNewPrivileges=true` and a strict writable-path sandbox. Optional Caddy/Nginx automation crosses a separate local Unix-socket boundary to `clouddeck-proxy-helper`, a root service that accepts only typed hostname/proxy/port apply/remove requests.

The helper owns only CloudDeck-generated fragments under `/etc/caddy/clouddeck.d` or `/etc/nginx/conf.d`. It does not accept raw configuration, paths, shell commands, certificate paths, arbitrary service names, or reload arguments. Caddy apply requires the main Caddyfile to contain the exact CloudDeck import. Nginx apply runs `nginx -t` and then requires `nginx -T` to prove the generated fragment is part of the active config.

Every mutation snapshots the prior CloudDeck fragment, writes/removes atomically, validates the complete proxy configuration, and reloads only the selected fixed service. Validation or reload failure restores the previous fragment and attempts to reload the previous working configuration. Domain rows track `proxy_status`, the latest bounded error, and application time. Hostname/proxy/target changes are blocked while a managed fragment is applied to avoid database/server drift.


## Encrypted secret storage

Secret metadata is stored in `secrets` while encrypted values live in the separate `secret_values` table. Values use AES-256-GCM with a fresh 96-bit IV per write and a versioned key reference. The API never returns plaintext secret values; list/create/update responses expose metadata and a configured-value marker only.

The current key provider reads a 32-byte base64 master key from `CLOUDDECK_MASTER_KEY` at encryption/decryption time. This keeps the crypto boundary isolated behind `secret-crypto.ts` so a KMS/Vault provider and multi-version key rotation can replace local key material later without changing the database or public API contract. Server-side consumers must resolve values through the internal service helper rather than adding a reveal endpoint.


## Verified backups

Backup jobs belong to an organization and target one managed server. Jobs support allowlisted directories, local Docker volumes, PostgreSQL, and MySQL with either Agent-local storage or an S3-compatible target. Database sources and S3 destinations reference encrypted workspace backup secrets instead of storing credentials on the job row. Job metadata lives in PostgreSQL; backup payloads remain on the managed server for local targets or in the configured S3 bucket for remote targets.

A run creates a durable `backups` row before dispatch. The API then issues the typed `backup.execute` action over the already-authenticated outbound Agent channel. The Agent creates a gzip/tar archive under its configured backup directory, computes SHA-256, closes and syncs the file, reopens the archive, and reads every entry for structural verification. Only a result containing `verified:true` can transition the durable row to `successful`; failures transition it to `failed` with a bounded error.

Retention never deletes only PostgreSQL metadata. Once the configured successful-backup count is exceeded, CloudDeck marks each surplus backup `expiring` under the job lock, skipping any backup with a restore in progress. Then it asks the Agent to remove the UUID-derived local archive or the prefix-scoped S3 object, and deletes the row only after the constrained delete succeeds. A failed deletion returns the backup to `successful` and is retried after the next successful run. Every outcome is audited (`backup.retention.deleted`, `.failed` or `.skipped`). See [ADR 0001](adr/0001-backup-operation-reconciliation.md). PostgreSQL uses direct `pg_dump` plus `pg_restore --list` validation; MySQL uses direct `mysqldump`. Neither path invokes a shell. Database passwords are delivered to the Agent only for the active command and written into temporary 0600 client credential files inside the Agent staging directory, which is removed after archival.

For S3-compatible targets the Agent first creates and fully verifies the archive locally, then uploads it with AWS Signature V4 using transient encrypted credentials supplied for that command. CloudDeck stores a SHA-256 value in S3 object metadata and does not report success until a signed HEAD request confirms both the exact object size and matching checksum metadata. Automatic redirects are disabled. S3 staging files are removed after upload success or failure. New local and S3 archives require AES-256-GCM chunked authenticated encryption. Format 2 authenticates the key version, format, salt, chunk counter and plaintext length; a final authenticated marker detects truncation. Manifests retain both plaintext archive SHA-256 and ciphertext SHA-256. Historical key versions are resolved from the agent keyring before any target mutation. Local and S3 restore workflows are implemented; isolated real object-store and database failure rehearsals remain release gates.


### Backup scheduling

Backup jobs may be manual, hourly, daily, or weekly. The API stores the next due timestamp and a lightweight runner atomically claims due rows with PostgreSQL `FOR UPDATE SKIP LOCKED`, advances their next due time, and then invokes the same typed verified backup execution path used by manual runs. This prevents two API replicas from claiming the same due job while keeping scheduling state durable across restarts. Scheduled runs use a null actor and null IP, with `trigger: schedule` in the audit metadata. User-triggered runs preserve the requesting actor. Scheduled runs skipped because the server is offline, the job is already running or a restore is in progress are audited as `backup.run.skipped`. (Before December 2026 the scheduler passed a non-IP string into the `inet` audit column, so every scheduled run failed before creating a row. This is now covered by `backup-workflow.test.ts`.)

Each scheduler tick first reconciles abandoned work. A backup or restore still `running` 35 minutes after it started (the command timeout plus a grace period) is marked `failed` as interrupted and audited. An `expiring` backup older than about 6 minutes returns to `successful` so its deletion is retried. Abandoned operations are never reported as successful. See [ADR 0001](adr/0001-backup-operation-reconciliation.md).


### Database backup restore

Verified PostgreSQL and MySQL backup rows can be restored only to the database source recorded on the owning backup job. The API requires `backup.manage`, an explicit `{"confirm":true}` body, an online Agent, and a previously successful verified backup with persisted SHA-256 metadata.

Restore requests are durable in `backup_restores`. The API locks the owning `backup_jobs` row before starting either a backup or restore so a restore cannot begin while a backup is starting/running on the same job, and vice versa. A partial unique index prevents two restores for one job from being marked running concurrently.

The Agent never receives arbitrary restore paths or SQL text. Local restores resolve only the UUID-derived archive already recorded for the backup. S3 restores issue a signed GET for the recorded prefix-scoped object, require the persisted SHA-256 metadata, stream into a bounded 0600 staging file, and verify the full downloaded checksum before extraction. The tar reader accepts only the expected `dump/database.dump` or `dump/database.sql` layout.

PostgreSQL restoration invokes the fixed `pg_restore` binary with `--clean --if-exists --no-owner --no-privileges --exit-on-error` and temporary 0600 pgpass credentials. MySQL restoration invokes the fixed `mysql` client and streams the verified SQL dump through stdin with temporary client credentials. No shell is used. Restore request/completion/failure are audited. Filesystem and Docker-volume restores use the staged rename/rollback boundary described below. Database restores do not provide atomic filesystem-style rollback: interrupted database clients may leave partial changes and require operator recovery.


### Filesystem and Docker-volume restore

Verified directory and Docker-volume backups use the same durable `backup_restores` workflow as database restores. The browser still submits only the backup ID plus explicit confirmation; source path, volume name, storage key, checksum, server, and S3 target are read from persisted backup/job state.

The Agent verifies the complete archive checksum before touching the live target. It rejects absolute/traversal archive paths, symlinks, special files, unexpected top-level roots, excessive entry counts, and content beyond the configured restore size limit. Extraction happens into a hidden sibling staging directory on the same filesystem as the target.

Activation uses a rollback rename sequence: the current target is renamed to a hidden rollback path, the fully extracted staging directory is renamed into the live path, and the original is removed only after activation succeeds. If activation fails, the Agent restores the preserved original path. Directory sources still must resolve inside `CLOUDDECK_BACKUP_SOURCE_ROOTS`.

Docker-volume restores add another safety gate: the local named volume must not be referenced by any Docker container, including stopped containers. The restore operates only on the already-validated local-driver mountpoint under `CLOUDDECK_DOCKER_VOLUME_ROOT`; it does not create/delete volumes or accept mount paths from the API.


## Two-factor login flow

CloudDeck's existing session model is unchanged after authentication: web clients use an HttpOnly rotating refresh cookie while native mobile clients use a rotating refresh token held in platform secure storage. TOTP adds a pre-session gate in front of both flows.

When a TOTP-enabled user supplies a valid password, the API inserts a hashed five-minute `two_factor_challenges` token tagged as `web` or `mobile`. Only the matching completion endpoint can exchange that challenge after validating the authenticator code or atomically consuming one recovery code. Session creation happens only after challenge completion.

The TOTP secret lives in `user_totp` as AES-GCM ciphertext/IV/tag/key-version fields. Recovery codes live separately as one-way hashes with individual `used_at` timestamps. This keeps factor material independent from normal session rows and avoids putting reusable second-factor values into JWTs, cookies, mobile storage, audit metadata, or logs.

## Distributed routing limits

Redis routes typed commands, log traffic and terminal envelopes between the browser-serving API and the agent-owning API. Integration tests exercise separate processes. Log and terminal tickets themselves remain process-local, so ticket issuance and WebSocket upgrade require session affinity to the same API replica. Deployment log tickets are persisted in PostgreSQL. Redis Pub/Sub is transient, not a replay log; interruption requires client reconnect/resubscription. Agent telemetry is persisted to PostgreSQL; it is not a cross-instance browser metrics push stream. See the [recovery runbook](RECOVERY_RUNBOOK.md) for recovery limits.
