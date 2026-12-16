import assert from 'node:assert/strict';
import {once} from 'node:events';
import {test} from 'node:test';
import WebSocket from 'ws';
import {closeAgentRouter} from '../src/commands.ts';
import {pool} from '../src/db.ts';
import {buildApp} from '../src/index.ts';
import {STALE_EXPIRING_MS, STALE_OPERATION_MS, reconcileStaleBackupOperations} from '../src/backups.ts';
import {runDueBackupJobs} from '../src/backup-runner.ts';

// Drives the real API backup workflow (authorization, PostgreSQL state, audit,
// retention, scheduler, reconciliation) against a synthetic WebSocket agent
// whose replies each test step controls. No host operation is performed.

type Command = {type: string; requestId: string; action: string; payload: Record<string, unknown>};
type Reply = {data: unknown} | {error: string} | 'hang';

test('backup workflow enforces RBAC, audits every step, applies retention safely and recovers abandoned operations', {timeout: 60_000}, async t => {
  const app = buildApp();
  const suffix = crypto.randomUUID();
  const emails = ['owner', 'operator', 'viewer', 'stranger'].map(role => `backup-${role}-${suffix}@example.com`);
  let agent: WebSocket | undefined;
  t.after(async () => {
    if (agent && agent.readyState !== agent.CLOSED) agent.terminate();
    try {
      await app.close();
      await pool.query('DELETE FROM notifications WHERE user_id IN (SELECT id FROM users WHERE email=ANY($1))', [emails]);
      await pool.query('DELETE FROM users WHERE email=ANY($1)', [emails]);
    } finally {
      await closeAgentRouter();
    }
  });

  const address = new URL(await app.listen({host: '127.0.0.1', port: 0}));
  address.protocol = 'ws:';
  const register = async (email: string) => {
    const response = await app.inject({method: 'POST', url: '/api/v1/auth/register', payload: {email, password: 'synthetic backup workflow passphrase 2026'}});
    assert.equal(response.statusCode, 201);
    const {organizationId, accessToken} = response.json();
    return {organizationId, headers: {authorization: `Bearer ${accessToken}`}};
  };
  const [owner, operator, viewer, stranger] = await Promise.all(emails.map(register));
  for (const [email, role] of [[emails[1], 'operator'], [emails[2], 'viewer']]) {
    await pool.query(`INSERT INTO organization_members(organization_id,user_id,role) SELECT $1,id,$3 FROM users WHERE email=$2`, [owner.organizationId, email, role]);
  }

  const createdServer = await app.inject({method: 'POST', url: '/api/v1/servers', headers: owner.headers, payload: {organizationId: owner.organizationId, name: 'Synthetic backup server'}});
  assert.equal(createdServer.statusCode, 201);
  const {id: serverId, pairingToken} = createdServer.json();
  const paired = await app.inject({method: 'POST', url: '/api/v1/agent/pair', payload: {serverId, token: pairingToken}});
  assert.equal(paired.statusCode, 201);
  const {credential} = paired.json();

  // Fixture agent: records commands and answers from a per-action queue.
  const received: Command[] = [];
  const replies = new Map<string, Reply[]>();
  const held = new Map<string, Command>();
  const respond = (socket: WebSocket, command: Command, reply: Exclude<Reply, 'hang'>) => {
    socket.send(JSON.stringify('error' in reply
      ? {type: 'command.result', requestId: command.requestId, success: false, error: reply.error}
      : {type: 'command.result', requestId: command.requestId, success: true, data: reply.data}));
  };
  const connect = async () => {
    const socket = new WebSocket(new URL(`/api/v1/agent/connect/${serverId}`, address), {headers: {authorization: `Bearer ${credential}`}});
    agent = socket;
    await once(socket, 'open', {signal: AbortSignal.timeout(3_000)});
    const ack = once(socket, 'message', {signal: AbortSignal.timeout(3_000)});
    socket.send(JSON.stringify({type: 'hello', hostname: 'synthetic-backup-agent', operatingSystem: 'linux', architecture: 'amd64', agentVersion: 'test'}));
    await ack;
    const deadline = Date.now() + 3_000;
    while (Date.now() < deadline) {
      const status = await pool.query('SELECT status FROM servers WHERE id=$1', [serverId]);
      if (status.rows[0]?.status === 'online') return socket;
      await new Promise(resolve => setTimeout(resolve, 50));
    }
    throw new Error('fixture agent did not come online');
  };
  const queue = (action: string, ...items: Reply[]) => replies.set(action, [...(replies.get(action) ?? []), ...items]);
  const verified = (backupId: string) => ({data: {
    storageKey: `${backupId}.tar.gz`, sizeBytes: 2048, sha256: 'a'.repeat(64), verified: true, entryCount: 3,
    encryption: {algorithm: 'AES-256-GCM-CHUNKED', keyVersion: 1, cipherSha256: 'b'.repeat(64)},
  }});
  // backup.execute replies need the backup ID from the command, so they are built lazily.
  const queueVerifiedBackup = () => queue('backup.execute', {data: 'VERIFIED'});
  const attach = (target: WebSocket) => target.on('message', raw => {
    const message = JSON.parse(raw.toString());
    if (message.type !== 'command') return;
    received.push(message);
    const pending = replies.get(message.action) ?? [];
    let reply = pending.shift() ?? {error: `no fixture reply for ${message.action}`};
    if (reply === 'hang') {
      held.set(message.action, message);
      return;
    }
    if ('data' in reply && reply.data === 'VERIFIED') reply = verified(String(message.payload.backupId));
    respond(target, message, reply);
  });
  let socket = await connect();
  attach(socket);

  const auditFor = async (resourceId: string) => (await pool.query(
    'SELECT action,ip,actor_id,metadata FROM audit_logs WHERE resource_id=$1 ORDER BY id', [resourceId])).rows as Array<{action: string; ip: string | null; actor_id: string | null; metadata: Record<string, unknown>}>;
  const backupRows = async (jobId: string) => (await pool.query(
    'SELECT id,status,storage_key,error,triggered_by FROM backups WHERE job_id=$1 ORDER BY created_at', [jobId])).rows as Array<{id: string; status: string; storage_key: string | null; error: string | null; triggered_by: string | null}>;

  const jobBody = {name: 'Synthetic directory backup', serverId, kind: 'directory', source: '/srv/synthetic', retentionCount: 2, targetType: 'local'};
  const createJob = (headers: {authorization: string}, orgId = owner.organizationId, body: object = jobBody) =>
    app.inject({method: 'POST', url: `/api/v1/organizations/${orgId}/backup-jobs`, headers, payload: body});
  const run = (jobId: string, headers = owner.headers) => app.inject({method: 'POST', url: `/api/v1/backup-jobs/${jobId}/run`, headers});

  await t.test('only backup managers in the workspace can create jobs', async () => {
    assert.equal((await createJob(viewer.headers)).statusCode, 403);
    assert.equal((await createJob(operator.headers)).statusCode, 403);
    assert.equal((await createJob(stranger.headers)).statusCode, 403);
    assert.equal((await createJob(stranger.headers, stranger.organizationId)).statusCode, 404, 'another workspace cannot target this server');
  });

  const created = await createJob(owner.headers);
  assert.equal(created.statusCode, 201);
  const jobId: string = created.json().id;
  assert.deepEqual((await auditFor(jobId)).map(row => row.action), ['backup.job.create']);

  await t.test('a verified run succeeds and is audited; viewers can read but not run', async () => {
    queueVerifiedBackup();
    const response = await run(jobId);
    assert.equal(response.statusCode, 201, response.body);
    assert.equal(response.json().status, 'successful');
    assert.deepEqual((await auditFor(response.json().id)).map(row => row.action), ['backup.run.requested', 'backup.run.completed']);
    const command = received.at(-1)!;
    assert.equal(command.action, 'backup.execute');
    assert.deepEqual(command.payload, {backupId: response.json().id, kind: 'directory', source: '/srv/synthetic', targetType: 'local'});
    assert.equal((await run(jobId, viewer.headers)).statusCode, 403);
    assert.equal((await run(jobId, operator.headers)).statusCode, 403);
    assert.equal((await run(jobId, stranger.headers)).statusCode, 403);
    const listed = await app.inject({url: `/api/v1/backup-jobs/${jobId}/backups`, headers: viewer.headers});
    assert.equal(listed.statusCode, 200);
    assert.equal((await app.inject({url: `/api/v1/backup-jobs/${jobId}/backups`, headers: stranger.headers})).statusCode, 403);
  });

  await t.test('agent failures and unverified results are recorded as failed, never successful', async () => {
    queue('backup.execute', {error: 'database dump command failed'});
    const failed = await run(jobId);
    assert.equal(failed.statusCode, 502);
    queue('backup.execute', {data: {storageKey: 'x.tar.gz', sizeBytes: 1, sha256: 'a'.repeat(64), verified: false, entryCount: 1}});
    const unverified = await run(jobId);
    assert.equal(unverified.statusCode, 502);
    const rows = (await backupRows(jobId)).slice(-2);
    assert.deepEqual(rows.map(row => row.status), ['failed', 'failed']);
    assert.equal(rows[0].error, 'database dump command failed');
    assert.deepEqual((await auditFor(rows[0].id)).map(row => row.action), ['backup.run.requested', 'backup.run.failed']);
  });

  await t.test('concurrent runs of one job are rejected while the first is in progress', async () => {
    queue('backup.execute', 'hang');
    const first = run(jobId);
    await waitFor(() => held.has('backup.execute'));
    const second = await run(jobId);
    assert.equal(second.statusCode, 409);
    assert.match(second.json().message ?? second.body, /already running/);
    const command = held.get('backup.execute')!;
    held.delete('backup.execute');
    respond(socket, command, verified(String(command.payload.backupId)));
    assert.equal((await first).statusCode, 201);
  });

  await t.test('retention deletes only archives beyond the count, audits it and retries failures', async () => {
    // Two successful backups exist; a failing deletion keeps the oldest one.
    queueVerifiedBackup();
    queue('backup.deleteLocal', {error: 'unable to remove backup archive'});
    assert.equal((await run(jobId)).statusCode, 201);
    let successful = (await backupRows(jobId)).filter(row => row.status === 'successful');
    assert.equal(successful.length, 3, 'failed deletion keeps the backup restorable');
    const oldest = successful[0];
    assert.deepEqual((await auditFor(oldest.id)).map(row => row.action).slice(-1), ['backup.retention.failed']);
    const failedEntry = (await auditFor(oldest.id)).at(-1)!;
    assert.equal(failedEntry.ip, null);
    assert.equal(failedEntry.metadata.error, 'unable to remove backup archive');

    queueVerifiedBackup();
    queue('backup.deleteLocal', {data: {ok: true}}, {data: {ok: true}});
    assert.equal((await run(jobId)).statusCode, 201);
    successful = (await backupRows(jobId)).filter(row => row.status === 'successful');
    assert.equal(successful.length, 2);
    assert.ok(!successful.some(row => row.id === oldest.id));
    const deletions = received.filter(command => command.action === 'backup.deleteLocal').slice(-2);
    assert.ok(deletions.some(command => command.payload.storageKey === oldest.storage_key), 'the retried archive was deleted');
    assert.deepEqual((await auditFor(oldest.id)).map(row => row.action).slice(-1), ['backup.retention.deleted']);
    // Failed runs are never counted or deleted by retention.
    assert.ok((await backupRows(jobId)).some(row => row.status === 'failed'));
  });

  await t.test('retention never deletes a backup that is being restored, and expiring backups cannot be restored', async () => {
    const [oldest] = (await backupRows(jobId)).filter(row => row.status === 'successful');
    const restore = await pool.query(`INSERT INTO backup_restores(backup_id,job_id,status) VALUES($1,$2,'running') RETURNING id`, [oldest.id, jobId]);
    queueVerifiedBackup();
    // The job is "restoring", so a new run is refused before anything else happens.
    assert.equal((await run(jobId)).statusCode, 409);
    // Retention itself must also skip the archive while the restore runs.
    const {applyBackupRetention} = await import('../src/backups.ts');
    const outcome = await applyBackupRetention({id: jobId, organization_id: owner.organizationId, server_id: serverId, target_type: 'local', retention_count: 1}, undefined);
    assert.equal(outcome.skipped, 1);
    assert.equal((await pool.query('SELECT status FROM backups WHERE id=$1', [oldest.id])).rows[0].status, 'successful');
    assert.equal((await auditFor(oldest.id)).at(-1)!.action, 'backup.retention.skipped');
    await pool.query(`UPDATE backup_restores SET status='failed',finished_at=now() WHERE id=$1`, [restore.rows[0].id]);
    replies.delete('backup.execute');

    await pool.query(`UPDATE backups SET status='expiring',expiring_since=now() WHERE id=$1`, [oldest.id]);
    const blocked = await app.inject({method: 'POST', url: `/api/v1/backups/${oldest.id}/restore`, headers: owner.headers, payload: {confirm: true}});
    assert.equal(blocked.statusCode, 409);
    const deletion = await app.inject({method: 'DELETE', url: `/api/v1/backup-jobs/${jobId}`, headers: owner.headers, payload: {confirm: true}});
    assert.equal(deletion.statusCode, 409, 'a job cannot be deleted while retention is removing an archive');
    await pool.query(`UPDATE backups SET status='successful',expiring_since=NULL WHERE id=$1`, [oldest.id]);
  });

  await t.test('restores are authorized, audited and fail closed', async () => {
    const [latest] = (await backupRows(jobId)).filter(row => row.status === 'successful').reverse();
    const restore = (headers: {authorization: string}) => app.inject({method: 'POST', url: `/api/v1/backups/${latest.id}/restore`, headers, payload: {confirm: true}});
    assert.equal((await restore(viewer.headers)).statusCode, 403);
    assert.equal((await restore(stranger.headers)).statusCode, 403);
    queue('backup.restoreFilesystem', {error: 'backup archive checksum mismatch'});
    const failed = await restore(owner.headers);
    assert.equal(failed.statusCode, 502);
    queue('backup.restoreFilesystem', {data: {restored: false}});
    assert.equal((await restore(owner.headers)).statusCode, 502, 'a restore the agent did not confirm is not successful');
    queue('backup.restoreFilesystem', {data: {restored: true}});
    const succeeded = await restore(owner.headers);
    assert.equal(succeeded.statusCode, 201, succeeded.body);
    const statuses = (await pool.query('SELECT status FROM backup_restores WHERE backup_id=$1 ORDER BY created_at', [latest.id])).rows.map(row => row.status);
    assert.deepEqual(statuses, ['failed', 'failed', 'successful']);
    assert.deepEqual((await auditFor(succeeded.json().id)).map(row => row.action), ['backup.restore.requested', 'backup.restore.completed']);

    // MySQL staged restores report where the replaced tables were kept.
    queue('backup.restoreFilesystem', {data: {restored: true, preRestoreDatabase: 'clouddeck_restore_0123456789ab_pre'}});
    const staged = await restore(owner.headers);
    assert.equal(staged.statusCode, 201, staged.body);
    assert.equal(staged.json().pre_restore_database, 'clouddeck_restore_0123456789ab_pre');
    assert.equal((await auditFor(staged.json().id)).at(-1)!.metadata.preRestoreDatabase, 'clouddeck_restore_0123456789ab_pre');
    queue('backup.restoreFilesystem', {data: {restored: true, preRestoreDatabase: 'appdb`; DROP DATABASE x'}});
    assert.equal((await restore(owner.headers)).statusCode, 502, 'a malformed recovery-point name is not accepted');
  });

  await t.test('an agent disconnect during a backup fails the run instead of leaving it running', async () => {
    queue('backup.execute', 'hang');
    const pending = run(jobId);
    await waitFor(() => held.has('backup.execute'));
    held.delete('backup.execute');
    const closed = once(socket, 'close', {signal: AbortSignal.timeout(3_000)});
    socket.terminate();
    await closed;
    const response = await pending;
    assert.ok(response.statusCode >= 500);
    const last = (await backupRows(jobId)).at(-1)!;
    assert.equal(last.status, 'failed');
    assert.equal(last.error, 'Agent disconnected');
    socket = await connect();
    attach(socket);
  });

  await t.test('rows abandoned by a crashed API process are failed, audited and unblock the job', async () => {
    const now = new Date();
    const abandoned = await pool.query(`INSERT INTO backups(job_id,status,started_at) VALUES($1,'running',$2) RETURNING id`, [jobId, new Date(now.getTime() - STALE_OPERATION_MS - 1_000)]);
    queueVerifiedBackup();
    assert.equal((await run(jobId)).statusCode, 409, 'the abandoned row blocks the job before reconciliation');
    replies.delete('backup.execute');
    const [latest] = (await backupRows(jobId)).filter(row => row.status === 'successful');
    const staleRestore = await pool.query(`INSERT INTO backup_restores(backup_id,job_id,status,started_at) VALUES($1,$2,'running',$3) RETURNING id`, [latest.id, jobId, new Date(now.getTime() - STALE_OPERATION_MS - 1_000)]);
    await pool.query(`UPDATE backups SET status='expiring',expiring_since=$2 WHERE id=$1`, [latest.id, new Date(now.getTime() - STALE_EXPIRING_MS - 1_000)]);

    const recentJob = await createJob(owner.headers, owner.organizationId, {...jobBody, name: 'Recent running job'});
    const recent = await pool.query(`INSERT INTO backups(job_id,status,started_at) VALUES($1,'running',$2) RETURNING id`, [recentJob.json().id, new Date(now.getTime() - 60_000)]);

    await reconcileStaleBackupOperations(now);
    const reconciled = (await pool.query('SELECT status,error FROM backups WHERE id=$1', [abandoned.rows[0].id])).rows[0];
    assert.equal(reconciled.status, 'failed');
    assert.match(reconciled.error, /^Interrupted:/);
    const interrupted = (await auditFor(abandoned.rows[0].id)).at(-1)!;
    assert.equal(interrupted.action, 'backup.run.interrupted');
    assert.equal(interrupted.ip, null);
    assert.equal((await pool.query('SELECT status FROM backup_restores WHERE id=$1', [staleRestore.rows[0].id])).rows[0].status, 'failed');
    assert.equal((await auditFor(staleRestore.rows[0].id)).at(-1)!.action, 'backup.restore.interrupted');
    assert.equal((await pool.query('SELECT status FROM backups WHERE id=$1', [latest.id])).rows[0].status, 'successful', 'interrupted retention is retried, not lost');
    assert.equal((await pool.query('SELECT status FROM backups WHERE id=$1', [recent.rows[0].id])).rows[0].status, 'running', 'in-flight work is untouched');
    await pool.query(`UPDATE backups SET status='failed',finished_at=now() WHERE id=$1`, [recent.rows[0].id]);

    queueVerifiedBackup();
    queue('backup.deleteLocal', {data: {ok: true}}, {data: {ok: true}});
    assert.equal((await run(jobId)).statusCode, 201, 'the job runs again after reconciliation');
  });

  await t.test('the scheduler runs due jobs once, records them and audits skipped runs', async () => {
    const scheduled = await createJob(owner.headers, owner.organizationId, {...jobBody, name: 'Scheduled job', schedule: 'hourly', retentionCount: 5});
    assert.equal(scheduled.statusCode, 201);
    const scheduledId: string = scheduled.json().id;
    const due = new Date(Date.now() - 1_000);
    await pool.query('UPDATE backup_jobs SET next_run_at=$2 WHERE id=$1', [scheduledId, due]);
    queueVerifiedBackup();
    await Promise.all([runDueBackupJobs(), runDueBackupJobs()]);
    const rows = await backupRows(scheduledId);
    assert.equal(rows.length, 1, 'concurrent scheduler ticks claim a due job once');
    assert.equal(rows[0].status, 'successful');
    assert.equal(rows[0].triggered_by, null);
    const completed = (await auditFor(rows[0].id)).at(-1)!;
    assert.equal(completed.action, 'backup.run.completed');
    assert.equal(completed.metadata.trigger, 'schedule');
    const job = (await pool.query('SELECT next_run_at FROM backup_jobs WHERE id=$1', [scheduledId])).rows[0];
    assert.ok(job.next_run_at > new Date(), 'the next run moves forward');

    await pool.query(`UPDATE servers SET status='offline' WHERE id=$1`, [serverId]);
    await pool.query('UPDATE backup_jobs SET next_run_at=$2 WHERE id=$1', [scheduledId, new Date(Date.now() - 1_000)]);
    await runDueBackupJobs();
    assert.equal((await backupRows(scheduledId)).length, 1);
    const skipped = (await auditFor(scheduledId)).at(-1)!;
    assert.equal(skipped.action, 'backup.run.skipped');
    assert.equal(skipped.metadata.reason, 'server offline');
    await pool.query(`UPDATE servers SET status='online' WHERE id=$1`, [serverId]);
  });

  await t.test('deleting a job removes each stored archive and is audited', async () => {
    const before = received.length;
    const stored = (await backupRows(jobId)).filter(row => row.storage_key);
    queue('backup.deleteLocal', ...stored.map(() => ({data: {ok: true}})));
    assert.equal((await app.inject({method: 'DELETE', url: `/api/v1/backup-jobs/${jobId}`, headers: viewer.headers, payload: {confirm: true}})).statusCode, 403);
    const deleted = await app.inject({method: 'DELETE', url: `/api/v1/backup-jobs/${jobId}`, headers: owner.headers, payload: {confirm: true}});
    assert.equal(deleted.statusCode, 200, deleted.body);
    const deletions = received.slice(before).filter(command => command.action === 'backup.deleteLocal').map(command => command.payload.storageKey);
    assert.deepEqual(deletions.sort(), stored.map(row => row.storage_key).sort());
    assert.equal((await auditFor(jobId)).at(-1)!.action, 'backup.job.delete');
  });
});

async function waitFor(condition: () => boolean, timeoutMs = 5_000) {
  const deadline = Date.now() + timeoutMs;
  while (!condition()) {
    if (Date.now() > deadline) throw new Error('condition not reached');
    await new Promise(resolve => setTimeout(resolve, 20));
  }
}
