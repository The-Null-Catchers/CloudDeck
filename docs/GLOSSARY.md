# Glossary

Terms used in CloudDeck's backup, recovery and verification documents.

**Agent** — The Go service (`services/agent`) that runs on a managed host and executes backup, restore, deployment and terminal commands sent by the control plane.

**Backup ID** — The UUID the API assigns to a backup. The archive is stored as `<backup-id>.tar.gz`, optionally under an S3 prefix.

**Cipher checksum** — SHA-256 of the encrypted payload, stored as `x-amz-meta-clouddeck-cipher-sha256` and in the backup manifest. A download is rejected before decryption if it does not match.

**Disposable infrastructure** — Containers started for one test run, bound to `127.0.0.1`, with data on tmpfs and freshly generated synthetic credentials, then removed. See `scripts/backup-integration.sh`.

**Expiring backup** — A verified backup that retention is deleting. It cannot be restored. If the deletion fails it returns to `successful` and is retried.

**Format 2 (`CDBKENC2`)** — The current encrypted backup format: AES-256-GCM in 1 MiB authenticated chunks, with the key version in the header. S3 metadata labels it `aes-256-gcm-chunked-v2`.

**HEAD verification** — After an S3 upload, the agent issues a signed HEAD request and checks size, plaintext checksum, cipher checksum, encryption format and key version. The backup is reported as successful only if every value matches. If any check fails, the agent deletes the uploaded object.

**Historical key** — A previous backup encryption key kept as `CLOUDDECK_BACKUP_ENCRYPTION_KEY_V<n>` so backups written under version `n` stay recoverable after rotation.

**Integration test (agent)** — A Go test built with `-tags integration` that exercises real servers rather than fixtures. These tests fail rather than skip when the disposable infrastructure is absent.

**Key rotation** — Changing `CLOUDDECK_BACKUP_ENCRYPTION_KEY_VERSION` and `CLOUDDECK_BACKUP_ENCRYPTION_KEY` to a new version while retaining older keys as historical keys.

**Plaintext checksum** — SHA-256 of the unencrypted `.tar.gz` archive, stored as `x-amz-meta-clouddeck-sha256` and in the manifest. It is verified again after decryption and before a restore touches its target.

**Pre-restore database** — `clouddeck_restore_<id>_pre`, where a MySQL staged restore moves the tables it replaced. It is the recovery point for undoing that restore. See ADR 0002.

**Reconciler** — The step at the start of each backup scheduler tick that fails abandoned `running` backups and restores (older than the command timeout plus grace) and retries stale `expiring` deletions. See ADR 0001.

**Restore target** — The database (or directory) a restore writes into. The API restores a database backup into the database it was taken from. Integration tests confirm that a sibling database on the same server is not modified.

**Retention** — Keeping only the newest *retention count* successful backups of a job. It runs after each successful run. Failed runs are never counted or deleted.

**Scoped deletion** — S3 deletion that only accepts object keys under the configured prefix and ending in a valid backup file name, so one target's credentials cannot remove another prefix's backups through CloudDeck.

**SigV4** — AWS Signature Version 4, the request-signing scheme the agent implements for S3-compatible storage. The integration suite verifies it against a server that actually checks signatures.

**Staging directory** — `CLOUDDECK_BACKUP_DIR`. Temporary dumps, ciphertext and downloads are written here and removed on success and on failure; only retained local backups remain.

**Skipped run** — A due scheduled run that did not start because the server was offline, the job was already running or a restore was in progress. It is audited as `backup.run.skipped`, and no backup row is created.

**Stale operation** — A backup or restore row still `running` after `STALE_OPERATION_MS` (35 minutes). No API process can still complete it, so the reconciler marks it failed.

**Staged restore (MySQL)** — Replaying a dump into a temporary `clouddeck_restore_<id>` database, validating it, then swapping its tables into the target with one atomic `RENAME TABLE`.

**Synthetic data** — Deterministic generated rows and files used for verification. No production or customer data is used in tests or evidence.
