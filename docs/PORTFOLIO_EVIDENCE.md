# CloudDeck verification evidence

This log distinguishes implementation, synthetic integration evidence and actual disposable infrastructure. It is not a production-readiness certificate.

## Source and GitHub scope

- Initial main: `b5b9ece8643a01a2eb639080a774563b1b9e55ed`.
- Initial feature head: `42d836fcc65f9994d447ae1959930908599ad914`.
- Continued branch: `portfolio/clouddeck-completion`; existing [PR #84](https://github.com/The-Null-Catchers/CloudDeck/pull/84), open and unmerged.
- Connected account verified as `MohammedEmad333`. No duplicate branch/PR, merge, external deployment, signing, license change or release.

## Historical CI and screenshot provenance

[Run 45998307131](https://github.com/The-Null-Catchers/CloudDeck/actions/runs/45998307131) passed `node`, `agent`, `e2e`, `mobile` and `mobile-ios` for source head `42d836fcc65f9994d447ae1959930908599ad914`. Its E2E checkout log records merge revision `96cabed69d6f2345e58985cfc161c184a89298fc` against the initial main above. These results establish that revision, not later changes.

[Artifact 15197650400](https://github.com/The-Null-Catchers/CloudDeck/actions/runs/45998307131/artifacts/15197650400) was downloaded, unpacked and all six images visually inspected. The [historical gallery](images/portfolio/historical-42d836f/README.md) retains the unmodified artifact images and SHA-256 checksums; the main gallery now contains the later local captures. No credentials or loading/broken states were visible. The log image is a three-line synthetic snapshot; the backup image is an honest empty/read-only state. Neither proves a real host operation.

The same source head's [push run 45998298769](https://github.com/The-Null-Catchers/CloudDeck/actions/runs/45998298769) failed waiting five seconds for the demo banner. The test called `isVisible()` before asynchronous workspace loading completed, skipped demo initialization and then asserted its result. The fix waits for either the initialized banner or the creation button, checks the creation response, and uses a separate portfolio account so demo-first workspace ordering cannot affect operator fixtures. A deliberate response delay exercises this race.

CI now triggers on main pushes, PRs and explicit dispatch; feature pushes no longer create duplicate conflicting check sets. Required job names remain unchanged. The active repository ruleset `27353822` requires these five contexts from GitHub Actions, an up-to-date branch and resolved review threads, with no bypass actors. The initial PR rollup contained both a failed push `e2e` and successful PR `e2e` and reported BLOCKED. No protections were altered. Re-check the final head rather than inferring mergeability from the historical green run.

## November 27 local verification

The environment is a local Linux workstation, not a VPS: Linux `7.2.15-4-omarchy`, x86_64, Intel Core i5-1035G1, eight logical CPUs, approximately 15 GiB RAM. Disposable PostgreSQL 17.12 and Redis 7.4.2 run on loopback ports 55432/56379 under `/tmp`, separate from other projects. Node 22.23.5, npm 11.9.0 and Go 1.23.12 were prepared in temporary directories. Host PostgreSQL client tools are 18.6; that client/server difference is explicitly part of the database evidence. Flutter is not installed locally; unsigned iOS requires CI macOS.

Executed successfully:

- Locked dependency installation; registry audit reports zero known npm advisories after Next.js 15.5.29, Nodemailer 10.6.1 and PostCSS 8.5.28. `npm ls` still diagnoses the upstream exact PostCSS edge as invalid despite the root override and installed patched bytes; this tooling diagnostic remains open. See [dependency review](DEPENDENCY_REVIEW.md).
- All 29 database migrations, lint and typecheck.
- API test suite: 78 pass, zero fail/skip. Includes real PostgreSQL-backed workspace/session/lease/state tests, separate-process Redis command/log/terminal routing, synthetic agent heartbeat recovery, direct demo mutation denial and disposable SMTP delivery.
- Browser client tests: two pass, covering shared rotating refresh, transport recovery and revoked-session refusal.
- Go test/build and race checks pass, including isolated installer validation, rotated-key filesystem recovery, archive rejection, root/nested/file modes and S3 fixture redirect/interruption/key-version failures.
- Production API/web build; Docker Compose configuration validation (configuration only, no Docker daemon access).

Initial Node attempts failed because validation began before dependency installation/migrations completed. Those setup failures were discarded and the sequential checks above rerun. No product assertions were weakened.

## Actual disposable PostgreSQL recovery

`TestDisposablePostgresEncryptedRecovery` creates a fixed synthetic table in the explicitly provisioned loopback-only `clouddeck_recovery` database, records 100 rows and a deterministic content hash, runs the real pg_dump/pg_restore tools, and verifies encrypted local backup, wrong-credential refusal, pre-cancelled restore refusal, historical-key recovery after rotation and staging cleanup.

The initial observed run took 198.221 ms to back up and 51.279 ms to restore, recovered one 1,349-byte encrypted object, and matched row/content hash `100:ace2109d029a4a53b1240f942bd8aa4f`. These are tiny local measurements, not RPO/RTO or production backup throughput. The opt-in test records fresh checksums and durations on every run; the archive includes fresh authenticated-encryption randomness.

Provision only a disposable cluster/role/database, then run:

```sh
cd services/agent
# The database and role must both be clouddeck_recovery on loopback.
# Set a nonprivileged disposable port and its password through protected env input.
CLOUDDECK_PG_REHEARSAL=1 go test -run TestDisposablePostgresEncryptedRecovery -v
```

Required environment variables: `CLOUDDECK_PG_REHEARSAL_PORT` and `CLOUDDECK_PG_REHEARSAL_PASSWORD`. This test never accepts a remote hostname. MySQL, a mid-restore database interruption and control-plane disaster recovery are not established by it.

## Performance scope

`go test -run '^$' -bench BenchmarkBackupPayload -benchtime=3x -count=3` measures 8 MiB deterministic incompressible local payload encryption/decryption including file sync/deletion on `/tmp` tmpfs. The initial observed encrypt range was 538.77–571.80 MB/s and decrypt 531.63–548.78 MB/s. Three iterations per sample and a memory-backed filesystem do not establish physical-disk, S3 or production throughput. This is a microbenchmark, not end-to-end backup throughput or encryption-overhead isolation.

`scripts/benchmark-local.mjs` provides a bounded local synthetic dashboard/fleet workload with 60 requests, concurrency four, ten warmup requests and measured percentiles/error counts. It refuses external endpoints and requires synthetic credentials from the environment. No unexecuted API latency figures are claimed here.

## Remaining gates and limitations

- Final-head CI must be checked before delivery; the local browser and measurement results below are already recorded.
- Independent S3 SigV4 verification, S3 recovery and interruption, and MySQL recovery: verified at agent level against disposable real servers (see the December 16 section below). S3 retention through the API worker, TLS object storage, AWS S3/MinIO themselves and multipart uploads: not verified.
- Real Docker/systemd/volume operations, disposable Linux VM pairing and real deployment activation/rollback: not verified in this session.
- Active worker crash recovery, Redis interruption and full control-plane DR: incomplete. Queued-only reconciliation does not recover all active states; backup/restore rows can remain running after API loss. See [recovery runbook](RECOVERY_RUNBOOK.md).
- Log/terminal tickets remain process-local and require HTTP/upgrade affinity. Redis routing tests do not establish arbitrary load-balancer behavior or fault-tolerant Pub/Sub replay. Metrics are database-persisted, not a distributed browser push stream.
- Physical mobile-device checks, signing and store readiness: not verified. Android and unsigned iOS builds are packaging evidence only.
- Prometheus metrics, traces, queue/worker dashboard and measured SLO compliance: not implemented by this work. Canary/blue-green modes are deliberately not added without safe orchestration tests.
- The [90-second shot list](PORTFOLIO_DEMO.md) is documentation, not a fabricated video recording.

The [release checklist](RELEASE_CHECKLIST.md) tracks remaining gates. No production infrastructure or customer data was used.


## Later exact-source local results

At source `95ff51f7e902d7cb066b915c90184327448af2b7`, the full Chromium suite passed **4/4** from a fresh migrated/seeded database in 11.4 s. The six-screen capture also passed **3/3 consecutive runs** in 20.5 s with deliberately delayed workspace responses, without retries. The initial stronger error check incorrectly matched Next.js’s empty ARIA route announcer; it was corrected to assert absence of application notices while preserving loaded-content/read-only assertions. All six new images were visually inspected and committed in the [current gallery](images/portfolio/README.md); original CI PNGs remain archived separately.

At clean source `2ae580f6bbefabc2b8427d1df90707af6d76cf72`, [raw measurements](evidence/2026-11-27/README.md) record a 60-request loopback burst (concurrency 4, ten warmups): p50 **19.746 ms**, p95 **26.015 ms**, p99 **27.638 ms**, **196.455 requests/s**, **0/60 errors**, measured over **305.413 ms**. The short run is not steady-state capacity or a production claim. A fresh real PostgreSQL rehearsal backed up in **170.011 ms** and restored in **40.547 ms**, recovered 100 rows/one 1,349-byte object and matched content/checksums. The fresh 8 MiB tmpfs crypto sample ranges are encrypt **528.82–538.69 MB/s**, decrypt **526.05–544.25 MB/s**; they do not isolate encryption overhead.

CI [46050085841](https://github.com/The-Null-Catchers/CloudDeck/actions/runs/46050085841) at source `95ff51f7e902d7cb066b915c90184327448af2b7` passed Node, agent and E2E. Flutter analysis and all **10 tests** passed; APK packaging failed on Maven Central **HTTP 429** while fetching Kotlin artifacts. The subsequent CI change pins Ubuntu 24.04 and JDK 17 and caches Gradle dependencies. This does not hide the network failure or relax any tests; verify final packaging independently.

Final restore review added a repeated read-only-directory restoration regression: cleanup now removes the preserved read-only previous tree without following links, and explicitly reports cleanup failure after activation. Go test/race/build were rerun successfully after this fix.

## December 16 disposable S3, PostgreSQL and MySQL integration

Branch `test/backup-integration-infra`, based on main `8afdd6be687d0c96bccabc7b66ed1aed26fea6c2`. Local host: Linux `7.3.6-17-omarchy`, Intel Core i5-1035G1, 8 logical CPUs, ~15 GiB RAM, rootless Podman 6.2.1 (Docker socket access is denied to this user). Go 1.23.12, host `pg_dump`/`pg_restore`/`psql` 18.7 against a PostgreSQL 17 container (`CLOUDDECK_IT_PG_MAJOR=17`), Oracle MySQL 8.4.13 client tools against MySQL 8.4, SeaweedFS 4.58 as the S3 server. Public MinIO images could not be pulled: `docker.io/minio/minio` returned access denied and `quay.io/minio/minio` returned unauthorized.

`CLOUDDECK_IT_PG_MAJOR=17 scripts/backup-integration.sh all` passed with 45 tests and subtests, 0 failures, in 74 s wall time including container start-up. Afterwards no `clouddeck-it-*` containers and no credential state remained. Scanning the run log for credential-shaped strings found no matches. Representative timings from that run, on 5,000 + 1,500 + 25 synthetic rows (not RPO/RTO):

| Engine | Backup to S3 | Restore from S3 | Restore from local | Encrypted object |
| --- | --- | --- | --- | --- |
| PostgreSQL 17 | 1.181 s | 308 ms | 325 ms | 135,792 bytes |
| MySQL 8.4 | 1.106 s | 684 ms | 924 ms | 148,657 bytes |

Restored per-table counts and MD5 content hashes matched the pre-backup fingerprint exactly. The sibling database fingerprint was unchanged throughout.

Each production fix was checked by reverting it and rerunning the affected test against the same servers:

- Without the S3 cleanup, `TestIntegrationS3VerificationFailureRemovesUploadedObject` saw 1 PUT and 0 DELETE, and the bucket-leak check returned HTTP 409 (bucket not empty).
- Without `--single-transaction`, the interrupted PostgreSQL restore left the database missing `recovery_audit`.

Both tests pass with the fixes. Further findings (PostgreSQL client/server version skew, MySQL `sslMode: disable` versus `caching_sha2_password`, non-atomic MySQL replay) and the suite's limits are in the [recovery runbook](RECOVERY_RUNBOOK.md#findings-from-real-infrastructure).

Other local checks at this branch: Go `test`, `test -race`, `build` and `vet`, with and without `-tags integration`; npm lint, typecheck, migrations, 79 API tests, 2 browser-client tests and the production build, against disposable PostgreSQL 17 and Redis 7 on Node 26.15.0 (CI uses Node 22). Flutter is not installed locally, so mobile checks rely on CI. The `backup-integration` CI job runs the same suite on ubuntu-24.04 with PostgreSQL 16 and the runner's native client tools. The PR records its exact-head CI result.

## December 17 API backup workflow (Phase 2)

Branch `fix/backup-workflow-recovery`, based on main `c6d1b2f876290fc6eab16791685cb963d9a526ac`. Post-merge [CI run 49814708026](https://github.com/The-Null-Catchers/CloudDeck/actions/runs/49814708026) at that main passed all six jobs, including `mobile-ios` and `backup-integration`. This closes the PR #87 `mobile-ios` question: earlier attempts never acquired a macOS runner. Same host as December 16. Rootless Podman, Go 1.23.12, host PostgreSQL clients 18.7 against PostgreSQL 17 (`CLOUDDECK_IT_PG_MAJOR=17`), Node 26.15.0 locally (CI uses 22).

Defects found by tests that exercise the real API path for the first time:

| Defect | Effect before the fix | How it was confirmed |
| --- | --- | --- |
| `jsonb_build_object('entryCount',$5,…)` with an untyped parameter | PostgreSQL rejected the success update, so every agent-verified backup was recorded as `failed` | Reverting the cast makes `a verified run succeeds…` fail with `could not determine data type of parameter $5` |
| Scheduler passed `'scheduler'` as the audit IP (`inet` column) | Every scheduled run failed before creating a row; the error was swallowed, so scheduled backups never ran | Reverting makes the scheduler subtest fail |
| No reconciliation of `running` rows | An API crash blocked the job permanently (HTTP 409), and scheduled runs were skipped without any record | Abandoned-row subtest |
| Retention vs restore race; swallowed, unaudited retention errors | An archive could be deleted while it was being restored; failures were invisible | Retention subtests |
| Agent SIGKILL during a backup | Left the plaintext dump staging directory and its `.pgpass` file on disk | Real-agent E2E scenario failed with `.database-backup-*` remaining; passes with start-up cleanup |

Results for `CLOUDDECK_IT_PG_MAJOR=17 scripts/backup-integration.sh all` (79 s wall time including start-up and teardown):

- Go agent suite: 45 tests and subtests passed, 0 failed.
- Real API + real agent suite: 6 of 6 passed (3 S3 backups with retention, exact restore, wrong credentials, agent crash and reconnect, job deletion).
- No containers left afterwards. The log scan for credential-shaped strings found 0 matches.

Other local checks: Go test, race, build and vet (with and without the integration tag); npm lint and typecheck; **91/91 API tests** (79 previous + 12 new), 2/2 web tests and the production build, against disposable PostgreSQL 17 and Redis 7.

Not covered by this phase: MySQL through the API (agent-level only); directory and Docker-volume jobs against a real host; TLS object storage; AWS S3 and MinIO; multiple API replicas during a crash; a real API process crash (simulated by abandoned rows; ADR 0001 explains why the time threshold is safe); and orphaned objects produced by an agent finishing after the API stopped waiting. Timings are from tiny synthetic datasets and are not RPO/RTO.

## December 17 MySQL staged restore (Phase 3)

Branch `feat/mysql-staged-restore`, stacked on PR #88. The owner chose the staging-database design (ADR 0002). Same host and tools as above: MySQL 8.4 server, MySQL 8.4.13 client locally (CI uses the runner's 8.0 client).

`CLOUDDECK_IT_PG_MAJOR=17 scripts/backup-integration.sh all` passed with 46 Go tests and subtests and **7/7** real-agent API tests in 86 s. No containers remained afterwards, and the credential scan found 0 matches. MySQL-specific results:

- The interrupted MySQL restore (a lock stalls activation, then the context is cancelled) now leaves the target **unchanged**, with no staging database left. This matches PostgreSQL.
- Every successful restore leaves exactly one `clouddeck_restore_<id>_pre` database, holding exactly the replaced state (fingerprint compared).
- A dump containing a trigger is refused before replay, with the target unchanged.
- Through the API and the real agent, a 2,000 + 500 row parent/child dataset with a foreign key restored exactly. The API response and audit log carry the recovery-point name, and no staging database remained.
- With the server-side `KILL` disabled, the interrupted-restore test failed. The stalled `RENAME TABLE` applied the restore after failure was reported, so the kill is required, not defensive.

Unit tests cover the dump filter: it drops `CREATE DATABASE`/`USE`; refuses foreign `USE`, `DELIMITER`, views, triggers, events and `ALTER DATABASE`; doesn't flag the same text inside row data; and keeps passwords out of every `mysql` invocation. Also passing: Go test, race, build and vet; npm lint and typecheck; **91/91 API tests**; 2/2 web tests; and the production build.

Not covered: MySQL 8.0 servers (CI only uses the 8.0 client), dumps with views/routines/events/triggers (refused by design), cross-table foreign keys from tables outside the backup, and an agent killed mid-restore (leaves a staging database; see the runbook).

## December 18 agent lifecycle and access roles

`apps/api/test/real-agent/agent-lifecycle-e2e.test.ts` runs in the `backup-integration` job: the real API in the test process, the disposable PostgreSQL control plane, and the real Go agent binary talking to the container engine's Docker API. It covers the three portfolio milestones:

1. **Pairing and metrics.** A synthetic owner creates a server and the agent pairs with the one-time token. The token is then consumed (`pairing_hash` cleared; reusing it returns 401). The agent sends its hello (version, OS, architecture), and its first metrics sample is returned by `GET /servers/:id/metrics` to the owner and to a viewer.
2. **Offline and online.** The agent process is killed. A closed connection alone leaves the server `online`; after the 90 s heartbeat threshold the offline sweep (the same function production runs every 30 s) marks it `offline` and opens a `server.offline` alert. No measurements arrive while it is down. Restarted from its saved credential, without a pairing token, the agent reconnects; the server is `online` again, the alert is `resolved`, and a new per-minute metrics bucket appears.
3. **Authorized operation and read-only denial.** The target is a disposable container that only loops. A viewer's restart request returns 403: the container's `State.StartedAt` is unchanged and no `docker.restart.*` audit entry exists for the viewer, because the request is refused before the operation starts. The owner's identical request returns 200; `StartedAt` changes (read through the engine's own CLI, independent of the agent), and the audit log records `docker.restart.requested` then `docker.restart.succeeded`.

The test writes a redacted record of each step with timestamps (`CLOUDDECK_IT_EVIDENCE_FILE`), which CI uploads as `clouddeck-agent-lifecycle-evidence`. It names the roles, never the pairing token or credential.

Local run on 2026-12-18 at `b624fac` plus this change: rootless Podman (the agent used Podman's Docker-compatible socket), PostgreSQL 17, Go 1.23, Node 26. All five tests passed in 124 s; the server went offline 92 s after the agent stopped.

Limits: the agent ran as a local process, not as an installed systemd service on a separate host. Denied requests are not written to the audit log (they are refused with 403 before any operation); this test records that behaviour rather than changing it.
