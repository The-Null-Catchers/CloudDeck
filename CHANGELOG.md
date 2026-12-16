# Changelog

## Unreleased — MySQL staged restore

- Restore MySQL through a `clouddeck_restore_<id>` staging database with one atomic `RENAME TABLE` activation; keep replaced tables in `clouddeck_restore_<id>_pre`, reported to the API and audit log (ADR 0002).
- Kill the server-side MySQL connection on cancellation, so a stalled statement cannot complete after the agent reports failure.
- Refuse dumps with views, routines, events or triggers, and foreign `USE` statements, before they execute.

## Unreleased — API backup workflow reliability

- Fix scheduled backups, which never ran: the scheduler passed `'scheduler'` into the `inet` audit IP column, so every due run failed before creating a row and the error was swallowed.
- Fix backup completion: an untyped `jsonb_build_object` parameter made PostgreSQL reject the success update, so every agent-verified backup was recorded as failed.
- Fail backups and restores abandoned by a lost API process after the command timeout plus grace, with audit, instead of blocking the job forever (ADR 0001).
- Stage retention deletions through a new `expiring` state; skip backups under restore; audit deleted, failed and skipped deletions; retry failures.
- Refuse job deletion while a backup, restore or retention deletion is in progress; audit skipped scheduled runs.
- Remove leftover agent staging entries (plaintext dumps, credential files) at agent start-up.
- Add database-backed API workflow tests and a real API + real agent + SeaweedFS + PostgreSQL end-to-end suite; add the ADR index.

## Unreleased — disposable backup integration infrastructure

- Run agent backup/restore against real disposable infrastructure: SeaweedFS (S3-compatible, SigV4), PostgreSQL 16/17 and MySQL 8.4, using per-run synthetic credentials (`scripts/backup-integration.sh`, non-required `backup-integration` CI job).
- Delete an uploaded S3 object when HEAD verification fails or the connection breaks after the PUT is sent, so unverified objects are not left in the bucket.
- Run PostgreSQL restores with `--single-transaction`, so an interrupted or failed restore rolls back instead of leaving dropped tables.
- Record PostgreSQL client/server version, MySQL TLS-mode and MySQL atomicity findings in the recovery runbook; add a glossary.

## Unreleased — PR #84 portfolio continuation

- Prevent pairing-token exposure in installer process arguments; validate malformed/short/long keys, bounded versions and missing inputs before pairing with isolated installer tests.
- Preserve restored root and nested directory permissions, including read-only directories; remove read-only previous trees after activation and report cleanup failures explicitly; reject duplicate/traversal archive entries and verify failed-restore staging cleanup.
- Enforce synthetic-workspace read-only permissions in the API, including owner host-operation requests.
- Remove the synthetic-demo hydration race; isolate portfolio fixtures from operator fixtures and assert loaded/read-only states before genuine captures.
- Run CI on main pushes and PRs without duplicate feature-push runs; pin npm 11.9.0 and retain the five required job names.
- Share browser refresh requests so parallel reads cannot race rotating cookies.
- Bound mobile API waits and cover timeout, interrupted-network and concurrent-refresh behavior.
- Update Next.js to 15.5.29 and Nodemailer to 10.6.1; exercise mail delivery against a disposable local SMTP server and repair the existing PostCSS override in the lockfile.
- Clarify the synthetic log snapshot; improve log-source form layout and visible keyboard focus.
- Add opt-in real local PostgreSQL encrypted recovery, local crypto benchmarks and a bounded synthetic API measurement script.
- Publish the six inspected historical Chromium screenshots with source/run/checksum provenance; correct stale encryption, restore, worker and routing documentation.
- Add recovery procedures and a release checklist. Real S3/MySQL, disposable host operations, full crash recovery, physical-device checks and production performance remain separate gates. No license, release, deployment or merge is authorized by these changes.
