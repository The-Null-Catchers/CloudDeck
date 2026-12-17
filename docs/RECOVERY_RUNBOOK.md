# Recovery rehearsal and operational limits

This is a repeatable lab procedure, not a record of a completed control-plane disaster recovery drill. Use isolated PostgreSQL 17, Redis 7, object storage, and a disposable Linux agent. Never run it against production.

## Preserve before a failure

Record the exact Git SHA, migration level, OS, CPU/RAM, tool versions, replica count, workspace/agent count, dataset sizes, and UTC timestamps. Take a consistent PostgreSQL dump using a protected credentials file. Back up persistent local/S3 objects independently. Preserve the control-plane master key, agent credentials, active backup key and every retained historical key in protected offline storage; do not put keys in the evidence log. Losing a key can make otherwise intact ciphertext unrecoverable.

Redis stores dispatch and ephemeral routing state. PostgreSQL stores deployment/notification state, identities, workspace metadata, backup manifests and history. Redis Pub/Sub traffic cannot be replayed. Preserve Redis persistence where configured, but do not treat a Redis snapshot as a substitute for PostgreSQL or backup objects.

## Rehearsal sequence

1. Start a clean isolated control plane at the recorded revision with matching configuration. Disable external notifications, health probes, auto-deploy and scheduled backups until verification finishes.
2. Restore PostgreSQL into a separate empty database. Apply only migrations required by the selected application revision. Validate organization/member counts, server identities, deployments, backup manifests, restore history and secret metadata.
3. Restore persistent object/local backup data and compare object count, byte count, plaintext and ciphertext checksums with the recorded manifest. Configure the retained keyring without printing it.
4. Start private Redis and one API replica. PostgreSQL reconcilers enqueue **queued** deployments and pending notifications. Inspect retained BullMQ completed/failed job IDs: a reconciler calling `add` does not itself reset an existing completed job. Preserve evidence before removing any stale lab queue entry.
5. Review active deployments and running backup/restore rows manually. Automatic safe completion after a crash is not established: active deployment state is not replayed by the queued-only reconciler; backup/restore rows left `running` by a lost API process are failed automatically about 35 minutes after they started, and `expiring` retention rows are retried (ADR 0001). Until then the job returns HTTP 409. A lease expiry alone does not prove a host process stopped. Inspect the disposable agent/runtime before resolving state; never blindly retry a destructive operation.
6. Reconnect the lab agent with its original protected credential. Verify a new heartbeat, fresh metric bucket, offline-to-online behavior and authorized read. Confirm a viewer cannot restart a container or open a terminal.
7. Check API/web readiness, workspace counts and deployment history. Test terminal/log subscriptions with HTTP-to-WebSocket replica affinity. Restart one API, then Redis, and record reconnect behavior and any lost transient stream data.
8. Restore one encrypted directory backup into its original **disposable** source path; verify contents, root/nested/file permissions and unrelated files. Rotate keys and repeat with the historical key. Reject missing/wrong keys and corrupt ciphertext without target changes. Assert no plaintext staging remains.
9. Repeat database restores against separate disposable PostgreSQL/MySQL sources with deterministic row counts and content hashes. Exercise wrong credentials and interruption. PostgreSQL restores run in a single transaction, so an interrupted or failed restore rolls back. MySQL restores are staged (ADR 0002): the dump is replayed into `clouddeck_restore_<id>`, validated, then swapped in with one atomic `RENAME TABLE`. The replaced tables are kept in `clouddeck_restore_<id>_pre`. Dumps with views, routines, events or triggers are refused and need a manual restore.
10. Repeat S3 PUT/HEAD/GET/delete against an isolated MinIO or equivalent service that verifies actual SigV4 signatures. The repository HTTP fixture checks protocol shape but is not an independent S3 implementation. Steps 9 and 10 are automated by the integration suite below.

## Automated disposable integration suite

`scripts/backup-integration.sh` starts real servers in loopback-only containers with data on tmpfs:

| Service | Image (pinned by digest in the script) | Role |
| --- | --- | --- |
| SeaweedFS 4.58 S3 gateway | `chrislusf/seaweedfs:4.58` | S3-compatible store that enforces SigV4. Used because public MinIO images are no longer pullable from Docker Hub or quay.io. |
| PostgreSQL 16 (CI) or 17 (`CLOUDDECK_IT_PG_MAJOR=17`) | `postgres:16` / `postgres:17` | Source and sibling databases owned by a non-superuser role |
| MySQL 8.4 | `mysql:8.4` | Source and sibling databases. The account holds only database-level grants and connects over TLS (`sslMode: require`). |

Every credential (S3 keys, database passwords, two backup encryption keys) is generated with `openssl rand` per run. Credentials are written to 0600 files and passed through `--env-file` or stdin, never through command-line arguments. In GitHub Actions they are also registered with `::add-mask::`. `down` removes the containers and credential state, then fails if any container remains.

```sh
scripts/backup-integration.sh all   # up, test, then down (down always runs)
# or step by step: up / test / down
```

`test` runs `go test -tags integration -race -run '^TestIntegration'` in `services/agent`. The suite fails, rather than skips, when the infrastructure is missing. It refuses any S3 endpoint other than `127.0.0.1`. The host needs `pg_dump`, `pg_restore` and `psql` matching the PostgreSQL major version, plus the Oracle MySQL client (`mysql`, `mysqldump`). The MariaDB client lacks `--ssl-mode`. Point the agent at non-default tools with `CLOUDDECK_PG_DUMP_BIN`, `CLOUDDECK_PG_RESTORE_BIN`, `CLOUDDECK_MYSQL_BIN`, `CLOUDDECK_MYSQLDUMP_BIN` and, for the test's own queries, `CLOUDDECK_IT_PSQL_BIN`.

Covered scenarios:

- **S3:** SigV4-authenticated encrypted upload, HEAD metadata verification and GET. The stored ciphertext is format 2, contains no plaintext and matches the reported size and cipher checksum. Decrypted content matches the source byte for byte. Further checks:
  - wrong secret and unknown access key (upload, download and delete all return HTTP 403 with no leftovers)
  - missing object
  - ciphertext with a flipped byte, with and without recomputed metadata, and truncated ciphertext
  - wrong plaintext-checksum metadata
  - key rotation: historical-key recovery, refusal when that key is missing, and refusal of a wrong historical key
  - upload cut mid-body by a TCP fault proxy
  - redirect refusal
  - removal of an object that fails HEAD verification
  - prefix-scoped and traversal-safe deletion

  Each test bucket must be deletable at the end, which proves no object leaked. The suite first confirms that the server refuses to delete a non-empty bucket.
- **PostgreSQL and MySQL:** 5,000 deterministic fixture rows, 1,500 ledger rows with a foreign key, and 25 audit rows, compared by per-table counts and MD5 content hashes. Each engine is checked for:
  - wrong-credential backup and restore
  - a backup interrupted by a held table lock
  - checksum mismatch for S3 and local backups
  - invalid archives (not gzip, traversal entry, extra entry, corrupt dump)
  - a restore refused when the historical key is missing
  - S3 and local restore after key rotation
  - a restore interrupted by a held lock
  - an unchanged sibling database throughout
  - no staging leftovers after every step

## API workflow suite (real API + real agent)

`scripts/backup-integration.sh test` also builds the Go agent binary, migrates a separate disposable control-plane database (`clouddeck_control`, owned by its own role) and runs `apps/api/test/real-agent/*.test.ts`. The test starts the real API in-process. The agent pairs over HTTP with a one-time token passed through its environment, then connects over WebSocket. Backups, retention, restores and job deletion are driven only through the HTTP API, and S3 objects are checked with an independent SigV4 client.

| Scenario | Verified |
| --- | --- |
| Three PostgreSQL → S3 runs, retention count 2 | Each run `successful` only after S3 HEAD; stored object is `CDBKENC2` with no plaintext; the oldest object returns HTTP 404 and its row is gone; `backup.retention.deleted` audited |
| Owner restore of the 2nd backup after mutation | Row count and content hash match that backup exactly; restore requested/completed audited; viewer gets 403 for run and restore |
| Wrong database password secret | Run `failed` with `database dump command failed`; neither response, row nor audit metadata contains any credential; no S3 object |
| Agent SIGKILLed while `pg_dump` is blocked | Run `failed` with `Agent disconnected`; no S3 object; the restarted agent reconnects with its stored credential (no re-pairing), removes the leftover staging directory and the next run succeeds |
| Job deletion | Every stored S3 object returns 404; agent staging empty |

`apps/api/test/backup-workflow.test.ts` (in the required `node` job, with a synthetic WebSocket agent) covers the control-plane rules: RBAC for owner, operator, viewer and other workspaces; audit for every step; failed and unverified agent results; concurrent-run rejection; retention failure and retry; retention skipping a backup under restore; refusing restores of expiring backups; agent disconnect; reconciliation of abandoned backups, restores and expiring rows; at-most-once scheduler claiming under concurrent ticks; audited skipped scheduled runs; and job deletion.

### Recovering from an interrupted backup or restore

- **Job returns HTTP 409 "already running" after an API crash.** Wait for reconciliation, which happens 35 minutes after the run started. Do not edit rows by hand while any API replica could still be waiting.
- **Restore marked "Interrupted".** The agent may have finished, partly applied, or never started the restore. Inspect the target. For PostgreSQL the restore is transactional, and MySQL activation is one atomic `RENAME TABLE`, so for both the target is either fully restored or unchanged. If the agent process was killed during a MySQL restore, drop any leftover `clouddeck_restore_<id>` staging database (the name without `_pre`).
- **Backup marked failed or interrupted.** The agent may still have produced an archive. Look for an S3 object `<prefix>/<backup-id>.tar.gz`, or a local `<backup-id>.tar.gz` in `CLOUDDECK_BACKUP_DIR`, for that backup ID. If you find one, delete it manually: no row references it and retention will not remove it. A local file starting with gzip magic (`1f 8b`) rather than `CDBKENC2` is a plaintext archive from an S3 upload that was interrupted before encryption.

## Findings from real infrastructure

- **Unverified S3 objects were left behind (fixed).** When a PUT succeeded but HEAD verification failed, or the connection broke after the request was sent, the object stayed in the bucket. The API marked the backup as failed and never tracked the object. The agent now issues a scoped best-effort DELETE and says so in the error if the cleanup fails.
- **Interrupted PostgreSQL restores were destructive (fixed).** Without a transaction, `pg_restore --clean` had already dropped tables when it was killed. The test reproduced `relation "recovery_audit" does not exist` after interruption. Restores now use `--single-transaction`, and the same interruption leaves the database unchanged.
- **PostgreSQL client/server versions must match.** `pg_restore` 17 and later emits `SET transaction_timeout`, which a PostgreSQL 16 server rejects under `--exit-on-error`, so every restore fails. Older `pg_dump` refuses newer servers. Install client tools of the server's major version and point `CLOUDDECK_PG_*_BIN` at them.
- **MySQL `sslMode: disable` cannot authenticate default MySQL 8.4 accounts.** `caching_sha2_password` refuses unencrypted connections without RSA key exchange (`ERROR 2061`). Use `require`. The agent deliberately does not request the server's public key over an unauthenticated channel.
- **Interrupted MySQL restores were not atomic (fixed by ADR 0002).** Direct replay could leave a partly restored database. MySQL restores are now staged and activated atomically. The suite holds a lock that stalls activation, cancels the restore and verifies that the target is unchanged and no staging database remains. With the server-side `KILL` disabled, the same test showed the stalled `RENAME TABLE` completing after the agent had reported failure. That is why cancellation kills the server connection, not just the client.
- **MySQL recovery points.** A successful MySQL restore returns `preRestoreDatabase` (also in the `backup.restore.completed` audit metadata and the API response as `pre_restore_database`). It holds the replaced tables; the suite verifies it holds exactly the pre-restore data. To roll back, rename its tables back, for example `RENAME TABLE app.t TO scratch.t, clouddeck_restore_<id>_pre.t TO app.t`. Drop it when no longer needed: it contains production data.
- **Least-privilege MySQL works.** `mysqldump --single-transaction --routines --events` and the restore succeeded with only database-level grants: `SELECT, INSERT, UPDATE, DELETE, CREATE, DROP, ALTER, INDEX, REFERENCES, CREATE VIEW, SHOW VIEW, TRIGGER, EVENT, LOCK TABLES, CREATE ROUTINE, ALTER ROUTINE, EXECUTE`. Staged restore needs the same grants on `` `clouddeck\_restore\_%`.* ``. The disposable MySQL server runs with `--log-bin-trust-function-creators=ON` only so the non-SUPER test account can create the trigger used to verify that trigger-bearing dumps are refused.

## Limits of the automated suite

The suite targets one SeaweedFS node, not AWS S3, MinIO or a replicated store. It uses plain HTTP on loopback, which production validation allows only for loopback. S3 TLS, virtual-hosted addressing, multipart uploads, object lock, versioning and lifecycle rules are not exercised. PostgreSQL TLS and retention cleanup through the API worker are also not exercised. The API, BullMQ worker and WebSocket command path are bypassed: tests call agent functions directly. Datasets are small, so durations are not RPO/RTO or throughput figures. Passing these tests does not establish production readiness.

## Measurement record

For every operation record start/end monotonic duration, outcome, object/row/file counts, dataset size, checksum results, permissions, failure injection and cleanup. Record backup duration, restore duration and time until application readiness separately. Measure multiple runs and report failures alongside successes. No RPO/RTO or production throughput is established by this runbook.

## Candidate SLOs (unmeasured)

Potential pilot objectives: 99.9% successful authenticated read availability over 30 days; p95 read latency below 300 ms at a declared workload; 99% of valid agent samples visible within 30 seconds; 99% of queued deployments claimed within 30 seconds while dependencies are healthy. These are proposed targets, not compliance claims. Measure request/error counts, latency histograms, oldest queued job age, failed jobs and worker/reconciler activity before adopting them.

Fastify emits structured request logs with request IDs. Review request URL sensitivity, access controls and retention before shipping logs to shared storage. Dedicated Prometheus metrics, OpenTelemetry traces and a worker health dashboard remain unimplemented.
