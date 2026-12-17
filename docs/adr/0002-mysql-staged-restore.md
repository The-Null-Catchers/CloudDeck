# 0002. Restore MySQL through a staging database and one atomic table swap

- **Status:** Accepted (chosen by the owner on 2026-12-17; pending PR review)
- **Date:** 2026-12-17

## Context

MySQL restores replayed `mysqldump` output straight into the target database. MySQL DDL (`DROP TABLE`, `CREATE TABLE`) commits implicitly, so an interrupted or failing replay could leave the target half-restored: some tables replaced, others dropped or missing. A failed restore must never be reported as successful, and it should not destroy the data it was meant to replace. PostgreSQL already restores in one transaction (`pg_restore --single-transaction`).

## Decision

The agent restores MySQL in three steps:

1. **Stage.** Create `clouddeck_restore_<12 hex>` and replay the dump into it. A streaming filter drops the dump's `CREATE DATABASE` and `USE` statements, refuses a `USE` of any database other than the backup's own, and refuses lines that create or alter views, routines, events, triggers or the database itself. Nothing reaches the target in this step.
2. **Validate.** The number of base tables in staging must equal the number of `CREATE TABLE` statements in the dump. Staging must contain no views, routines, events or triggers. Target tables that would be replaced must have no triggers.
3. **Activate.** Create `clouddeck_restore_<id>_pre` and run one `RENAME TABLE` that moves each replaced target table into it and each staged table into the target. InnoDB atomic DDL (MySQL 8.0+) applies all renames or none.

Every MySQL statement runs on a connection whose ID the agent records. If the restore is cancelled or times out, the agent issues `KILL <id>` before killing the client process. Killing only the client is not enough: a blocked server-side `RENAME TABLE` would complete later, after the agent had reported failure. The integration suite demonstrated this.

On success the staging database is dropped. The pre-restore database is kept as a recovery point, and its name is returned to the API, stored in the `backup.restore.completed` audit metadata and shown in the API response. On any failure before activation, both databases are dropped and the target is unchanged.

The agent's MySQL account needs the same database-level privileges on `` `clouddeck\_restore\_%`.* `` as on the target, granted by the operator. No global privileges are needed.

## Alternatives considered

- **Keep direct replay; add verification and a mandatory snapshot step.** No new privileges, but the restore stays non-atomic. The owner chose the staging design instead.
- **Restore into staging, then copy rows with `INSERT … SELECT` inside a transaction.** This loses non-data DDL changes, doubles I/O, and copying many tables in one transaction is slow and lock-heavy.
- **Rename whole databases.** MySQL has no `RENAME DATABASE`.

## Consequences

- An interrupted, failed or refused MySQL restore leaves the target exactly as it was. This is verified against MySQL 8.4 with a lock that stalls activation.
- Dumps with views, stored routines, events or triggers, and targets whose replaced tables have triggers, are **refused** with an explicit error. They need a manual restore. `RENAME TABLE` cannot move those objects between databases.
- Tables in the target that are not in the backup are left as they are, as with the previous replay. If such a table has a foreign key to a replaced table, that key follows the replaced table into the `_pre` database.
- Recovery points accumulate until an operator drops them (`DROP DATABASE clouddeck_restore_<id>_pre`). They hold the replaced production data and must be protected like the source.
- Restores need roughly twice the table storage while staging exists.

## Risks

- If the agent process is killed (not cancelled) mid-restore, it cannot drop the staging database or kill its server-side connection. The staging database `clouddeck_restore_<id>` (without `_pre`) then remains for the operator to drop. The target is still unchanged unless the stalled `RENAME` was already granted its locks.
- Detection of unsupported objects relies on mysqldump's output format, backed by a post-replay `information_schema` check. A future mysqldump format change should be re-verified with the integration suite.

## References

- `services/agent/mysql_staged_restore.go`, `services/agent/database_restore.go`
- Tests: `services/agent/backup_integration_test.go` (`TestIntegrationMySQLRecovery`), `services/agent/database_restore_test.go`, `apps/api/test/real-agent/backup-e2e.test.ts`
- [ADR 0001](0001-backup-operation-reconciliation.md) and the [recovery runbook](../RECOVERY_RUNBOOK.md)
