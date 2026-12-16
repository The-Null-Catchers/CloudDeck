# 0001. Reconcile abandoned backup operations by elapsed time, and stage retention deletions

- **Status:** Accepted (proposed in the Phase 2 backup-workflow PR; pending owner review)
- **Date:** 2026-12-17

## Context

A backup or restore is executed synchronously inside the API process that received the request (or the in-process scheduler tick). That process inserts a `running` row, sends one agent command and waits up to 30 minutes (`BACKUP_COMMAND_TIMEOUT_MS`) before marking the row `successful` or `failed`. Partial unique indexes allow only one running backup and one running restore per job.

If the API process dies while waiting (crash, deploy, OOM, node loss), nothing ever finishes the row. Before this decision the row stayed `running` forever. Manual runs of that job returned HTTP 409 permanently, and scheduled runs were skipped without any record. Backup rows carry no owner or heartbeat, so a surviving replica cannot tell an abandoned row from one that another replica is still waiting on.

Retention had a related race. It deleted archives of old backups while a restore of the same backup could be starting, because the restore checked the backup status before taking the job lock.

## Decision

1. **Time-based reconciliation.** A running backup or restore whose `started_at` is older than `STALE_OPERATION_MS` (the 30-minute command timeout plus a 5-minute grace) is marked `failed` with an explicit "Interrupted" error and audited as `backup.run.interrupted` or `backup.restore.interrupted`. After that threshold no API process can still complete the row: the waiting process has either timed out and recorded the failure itself, or it is gone. The reconciler runs at the start of every scheduler tick (every 30 s) on every replica. Running it on several replicas is idempotent.
2. **Abandoned work is never reported as successful.** Reconciliation only moves rows to `failed`. A restore marked interrupted tells the operator to verify the target, because the agent may have completed it after the API stopped waiting.
3. **Staged retention deletion.** Under the job row lock, retention skips any backup with a running restore (audited `backup.retention.skipped`). Otherwise it marks the backup `expiring` (new status, with `expiring_since`), then asks the agent to delete the archive. On success the row is deleted (`backup.retention.deleted`). On failure it returns to `successful` (`backup.retention.failed`) and is retried after the next successful run. The restore endpoint re-checks `successful` under the same lock, so it can no longer start on an archive being deleted. `expiring` rows older than `STALE_EXPIRING_MS` (the 60-second delete timeout plus 5 minutes) are returned to `successful` and retried.
4. Jobs with a running backup, running restore or expiring backup cannot be deleted (HTTP 409).

## Alternatives considered

- **Per-row lease with heartbeat** (owner instance ID plus a renewed `lease_expires_at`), as deployments use. This gives faster recovery (seconds, not about 35 minutes) but needs a renewal loop per in-flight command, fencing and a schema change on two tables. It was rejected for now as disproportionate. It remains the upgrade path if 35-minute recovery is too slow.
- **Fail all running rows at API start-up.** This is unsafe with several replicas: a restarting replica would fail rows another replica is still waiting on.
- **Move backups onto BullMQ** like deployments. That is a larger redesign of the execution model, and it would still need agent-side idempotency. It is out of scope.
- **Hold the job lock during the agent delete call.** This blocks restores and runs for up to 60 seconds per archive inside an open database transaction. It was rejected in favour of the `expiring` state.

## Consequences

- After an API crash, a job is blocked for at most about 35 minutes plus one scheduler tick, not forever.
- Every abandoned operation leaves a durable `failed` row and an audit entry.
- The agent is not told that the API stopped waiting. If it finishes later, an archive can exist in storage that no row references: an S3 object under the job prefix, or a local `<backup-id>.tar.gz`. These need periodic reconciliation against the bucket listing, which is not yet implemented.
- Clients see one more status value, `expiring`. The web UI shows it as "Removing per retention policy".

## Risks

- A clock skew larger than the 5-minute grace between replicas and PostgreSQL could fail a row early. Timestamps come from `now()` in PostgreSQL and the reconciler's clock, so keep NTP on API hosts.
- Raising `BACKUP_COMMAND_TIMEOUT_MS` without also raising `STALE_OPERATION_MS` would break the safety argument. Both are derived from the same constant.

## References

- `apps/api/src/backups.ts` (`reconcileStaleBackupOperations`, `applyBackupRetention`) and `apps/api/src/backup-runner.ts`
- `apps/api/migrations/030_backup_retention_state.sql`
- Tests: `apps/api/test/backup-workflow.test.ts` and `apps/api/test/real-agent/backup-e2e.test.ts`
- [Recovery runbook](../RECOVERY_RUNBOOK.md)
