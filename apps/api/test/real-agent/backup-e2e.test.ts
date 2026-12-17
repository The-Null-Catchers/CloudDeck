import assert from 'node:assert/strict';
import {spawn, type ChildProcess, execFile} from 'node:child_process';
import {createHash, createHmac, randomUUID} from 'node:crypto';
import {once} from 'node:events';
import {chmodSync, mkdtempSync, readdirSync, rmSync, writeFileSync} from 'node:fs';
import {tmpdir} from 'node:os';
import {join} from 'node:path';
import {test} from 'node:test';
import {promisify} from 'node:util';

// End-to-end backup workflow: real API (in this process) -> PostgreSQL control
// plane -> agent WebSocket -> real Go agent binary -> real pg_dump/pg_restore
// -> SeaweedFS over SigV4. Started by scripts/backup-integration.sh test, which
// provides disposable infrastructure and per-run synthetic credentials.

const run = promisify(execFile);

function required(name: string) {
  const value = process.env[name];
  if (!value) throw new Error(`${name} is not set; run scripts/backup-integration.sh up`);
  return value;
}

const env = {
  agentBin: required('CLOUDDECK_IT_AGENT_BIN'),
  s3Endpoint: required('CLOUDDECK_IT_S3_ENDPOINT'),
  s3Access: required('CLOUDDECK_IT_S3_ACCESS_KEY'),
  s3Secret: required('CLOUDDECK_IT_S3_SECRET_KEY'),
  bucket: required('CLOUDDECK_IT_E2E_BUCKET'),
  pgPort: Number(required('CLOUDDECK_IT_PG_PORT')),
  pgPassword: required('CLOUDDECK_IT_PG_PASSWORD'),
  keyV1: required('CLOUDDECK_IT_KEY_V1'),
  mysqlPort: Number(required('CLOUDDECK_IT_MYSQL_PORT')),
  mysqlPassword: required('CLOUDDECK_IT_MYSQL_PASSWORD'),
};
if (new URL(env.s3Endpoint).hostname !== '127.0.0.1') throw new Error('The workflow suite only targets loopback S3');
// The API reads these at import time, so they are set before importing it.
process.env.DATABASE_URL = required('CLOUDDECK_IT_CONTROL_DATABASE_URL');
process.env.JWT_SECRET = required('CLOUDDECK_IT_JWT_SECRET');
process.env.CLOUDDECK_MASTER_KEY = required('CLOUDDECK_IT_MASTER_KEY');
process.env.NODE_ENV = 'test';
delete process.env.REDIS_URL;

const {buildApp} = await import('../../src/index.ts');
const {pool} = await import('../../src/db.ts');
const {closeAgentRouter} = await import('../../src/commands.ts');

// ---- independent S3 verification (SigV4, path style) -------------------------
const hmac = (key: Buffer | string, value: string) => createHmac('sha256', key).update(value).digest();
async function s3Status(method: 'HEAD' | 'GET', key: string) {
  const url = new URL(`/${env.bucket}/${key.split('/').map(encodeURIComponent).join('/')}`, env.s3Endpoint);
  const now = new Date();
  const amzDate = now.toISOString().replace(/[-:]/g, '').replace(/\.\d{3}/, '');
  const date = amzDate.slice(0, 8);
  const payloadHash = createHash('sha256').update('').digest('hex');
  const canonical = [method, url.pathname, '', `host:${url.host}`, `x-amz-content-sha256:${payloadHash}`, `x-amz-date:${amzDate}`, '', 'host;x-amz-content-sha256;x-amz-date', payloadHash].join('\n');
  const scope = `${date}/us-east-1/s3/aws4_request`;
  const toSign = ['AWS4-HMAC-SHA256', amzDate, scope, createHash('sha256').update(canonical).digest('hex')].join('\n');
  const signingKey = hmac(hmac(hmac(hmac(`AWS4${env.s3Secret}`, date), 'us-east-1'), 's3'), 'aws4_request');
  const signature = createHmac('sha256', signingKey).update(toSign).digest('hex');
  const response = await fetch(url, {method, redirect: 'manual', headers: {
    'x-amz-date': amzDate, 'x-amz-content-sha256': payloadHash,
    authorization: `AWS4-HMAC-SHA256 Credential=${env.s3Access}/${scope}, SignedHeaders=host;x-amz-content-sha256;x-amz-date, Signature=${signature}`,
  }});
  const body = method === 'GET' ? Buffer.from(await response.arrayBuffer()) : Buffer.alloc(0);
  return {status: response.status, headers: response.headers, body};
}

// ---- disposable source database ---------------------------------------------
const work = mkdtempSync(join(tmpdir(), 'clouddeck-e2e-'));
chmodSync(work, 0o700);
const pgpass = join(work, '.pgpass');
writeFileSync(pgpass, `127.0.0.1:${env.pgPort}:*:clouddeck_it:${env.pgPassword.replace(/\\/g, '\\\\').replace(/:/g, '\\:')}\n`, {mode: 0o600});
const psqlBin = process.env.CLOUDDECK_IT_PSQL_BIN || '/usr/bin/psql';
const psqlArgs = ['-X', '-q', '-h', '127.0.0.1', '-p', String(env.pgPort), '-U', 'clouddeck_it', '-d', 'clouddeck_it_source', '-At', '-v', 'ON_ERROR_STOP=1'];
const psqlEnv = {...process.env, PGPASSFILE: pgpass, PGSSLMODE: 'disable'};
async function sql(statement: string) {
  const {stdout} = await run(psqlBin, [...psqlArgs, '-c', statement], {env: psqlEnv});
  return stdout.trim();
}
const fingerprint = () => sql(`SELECT count(*)||':'||md5(string_agg(id||'|'||label,',' ORDER BY id)) FROM e2e_fixture`);

const mysqlDefaults = join(work, 'mysql.cnf');
writeFileSync(mysqlDefaults, `[client]\npassword="${env.mysqlPassword.replace(/\\/g, '\\\\').replace(/"/g, '\\"')}"\n`, {mode: 0o600});
const mysqlBin = process.env.CLOUDDECK_MYSQL_BIN || '/usr/bin/mysql';
async function mysql(database: string, statement: string) {
  const {stdout} = await run(mysqlBin, [`--defaults-extra-file=${mysqlDefaults}`, '-h127.0.0.1', `-P${env.mysqlPort}`, '-uclouddeck_it', '--ssl-mode=REQUIRED', '-N', '-B', `--database=${database}`, '-e', statement]);
  return stdout.trim();
}
const mysqlFingerprint = (database: string) => mysql(database, `SELECT CONCAT(COUNT(*),':',MD5(GROUP_CONCAT(CONCAT_WS('|',id,label) ORDER BY id SEPARATOR ','))) FROM e2e_parent`);

// ---- real agent process -------------------------------------------------------
function startAgent(apiUrl: string, serverId: string, pairingToken?: string) {
  const agentEnv: Record<string, string> = {
    PATH: process.env.PATH ?? '/usr/bin:/bin',
    CLOUDDECK_API_URL: apiUrl,
    CLOUDDECK_SERVER_ID: serverId,
    CLOUDDECK_CREDENTIAL_FILE: join(work, 'agent-credential.json'),
    CLOUDDECK_BACKUP_DIR: join(work, 'agent-staging'),
    CLOUDDECK_BACKUP_ENCRYPTION_KEY: env.keyV1,
    CLOUDDECK_BACKUP_ENCRYPTION_KEY_VERSION: '1',
  };
  for (const name of ['CLOUDDECK_PG_DUMP_BIN', 'CLOUDDECK_PG_RESTORE_BIN', 'CLOUDDECK_MYSQL_BIN', 'CLOUDDECK_MYSQLDUMP_BIN']) if (process.env[name]) agentEnv[name] = process.env[name]!;
  if (pairingToken) agentEnv.CLOUDDECK_PAIRING_TOKEN = pairingToken;
  const child = spawn(env.agentBin, [], {env: agentEnv, stdio: ['ignore', 'ignore', 'pipe']});
  let stderr = '';
  child.stderr!.on('data', chunk => { stderr = (stderr + chunk).slice(-4000); });
  return {child, output: () => stderr};
}

async function waitFor<T>(probe: () => Promise<T | undefined | false>, label: string, timeoutMs = 20_000): Promise<T> {
  const deadline = Date.now() + timeoutMs;
  for (;;) {
    const value = await probe();
    if (value) return value;
    if (Date.now() > deadline) throw new Error(`timed out waiting for ${label}`);
    await new Promise(resolve => setTimeout(resolve, 100));
  }
}

test('API-driven PostgreSQL backups reach real S3, enforce retention and restore exact data through the real agent', {timeout: 300_000}, async t => {
  const app = buildApp();
  let agent: ReturnType<typeof startAgent> | undefined;
  let lockSession: ChildProcess | undefined;
  const suffix = randomUUID();
  const ownerEmail = `e2e-owner-${suffix}@example.com`;
  const viewerEmail = `e2e-viewer-${suffix}@example.com`;
  t.after(async () => {
    lockSession?.kill('SIGKILL');
    agent?.child.kill('SIGKILL');
    await app.close();
    await closeAgentRouter();
    await pool.end();
    rmSync(work, {recursive: true, force: true});
  });

  const listening = await app.listen({host: '127.0.0.1', port: 0});
  const register = async (email: string) => {
    const response = await app.inject({method: 'POST', url: '/api/v1/auth/register', payload: {email, password: 'synthetic end-to-end passphrase 2026'}});
    assert.equal(response.statusCode, 201, response.body);
    const {organizationId, accessToken} = response.json();
    return {organizationId, headers: {authorization: `Bearer ${accessToken}`}};
  };
  const owner = await register(ownerEmail);
  const viewer = await register(viewerEmail);
  await pool.query(`INSERT INTO organization_members(organization_id,user_id,role) SELECT $1,id,'viewer' FROM users WHERE email=$2`, [owner.organizationId, viewerEmail]);

  const server = await app.inject({method: 'POST', url: '/api/v1/servers', headers: owner.headers, payload: {organizationId: owner.organizationId, name: 'Disposable backup host'}});
  assert.equal(server.statusCode, 201);
  const {id: serverId, pairingToken} = server.json();
  const serverStatus = async () => (await pool.query('SELECT status FROM servers WHERE id=$1', [serverId])).rows[0].status as string;
  agent = startAgent(listening, serverId, pairingToken);
  await waitFor(async () => (await serverStatus()) === 'online', 'agent pairing and connection');

  const secret = async (name: string, value: object) => {
    const response = await app.inject({method: 'POST', url: `/api/v1/organizations/${owner.organizationId}/secrets`, headers: owner.headers, payload: {name, kind: 'backup', value: JSON.stringify(value)}});
    assert.equal(response.statusCode, 201, response.body);
    return response.json().id as string;
  };
  const prefix = `e2e/${suffix.slice(0, 8)}`;
  const s3SecretId = await secret('e2e-s3-target', {endpoint: env.s3Endpoint, region: 'us-east-1', bucket: env.bucket, accessKey: env.s3Access, secretKey: env.s3Secret, prefix});
  const dbSecretId = await secret('e2e-postgres-source', {host: '127.0.0.1', port: env.pgPort, username: 'clouddeck_it', password: env.pgPassword, sslMode: 'disable'});
  const wrongDbSecretId = await secret('e2e-postgres-wrong-password', {host: '127.0.0.1', port: env.pgPort, username: 'clouddeck_it', password: 'synthetic-wrong-password', sslMode: 'disable'});

  const createJob = async (name: string, sourceSecretId: string) => {
    const response = await app.inject({method: 'POST', url: `/api/v1/organizations/${owner.organizationId}/backup-jobs`, headers: owner.headers, payload: {
      name, serverId, kind: 'postgres', source: 'clouddeck_it_source', sourceSecretId, targetType: 's3', targetSecretId: s3SecretId, retentionCount: 2,
    }});
    assert.equal(response.statusCode, 201, response.body);
    return response.json().id as string;
  };
  const jobId = await createJob('E2E PostgreSQL to S3', dbSecretId);
  const runJob = (id: string, headers = owner.headers) => app.inject({method: 'POST', url: `/api/v1/backup-jobs/${id}/run`, headers});
  const auditActions = async (resourceId: string) => (await pool.query('SELECT action FROM audit_logs WHERE resource_id=$1 ORDER BY id', [resourceId])).rows.map(row => row.action as string);

  await sql('DROP TABLE IF EXISTS e2e_fixture; CREATE TABLE e2e_fixture(id integer PRIMARY KEY, label text NOT NULL)');
  const snapshots: Array<{backupId: string; storageKey: string; fingerprint: string}> = [];

  await t.test('three API-driven backups are verified in S3 and retention keeps the newest two', async () => {
    for (let generation = 1; generation <= 3; generation++) {
      await sql(`TRUNCATE e2e_fixture; INSERT INTO e2e_fixture SELECT i, 'generation-${generation}-'||i FROM generate_series(1,${1000 * generation}) i`);
      const expected = await fingerprint();
      const response = await runJob(jobId);
      assert.equal(response.statusCode, 201, response.body);
      const backup = response.json();
      assert.equal(backup.status, 'successful');
      assert.equal(backup.storage_key, `${prefix}/${backup.id}.tar.gz`);
      assert.equal(backup.manifest.verification, 'archive-read+sha256+s3-head');
      const head = await s3Status('HEAD', backup.storage_key);
      assert.equal(head.status, 200);
      assert.equal(head.headers.get('x-amz-meta-clouddeck-sha256'), backup.sha256);
      assert.equal(head.headers.get('x-amz-meta-clouddeck-encryption'), 'aes-256-gcm-chunked-v2');
      assert.equal(Number(head.headers.get('content-length')), Number(backup.size_bytes));
      const object = await s3Status('GET', backup.storage_key);
      assert.ok(object.body.subarray(0, 8).equals(Buffer.from('CDBKENC2')), 'stored object is encrypted');
      assert.ok(!object.body.includes(Buffer.from(`generation-${generation}-1`)), 'stored object holds no plaintext rows');
      snapshots.push({backupId: backup.id, storageKey: backup.storage_key, fingerprint: expected});
    }
    assert.equal((await s3Status('HEAD', snapshots[0].storageKey)).status, 404, 'retention removed the oldest object');
    assert.equal((await pool.query('SELECT 1 FROM backups WHERE id=$1', [snapshots[0].backupId])).rowCount, 0);
    assert.deepEqual((await auditActions(snapshots[0].backupId)).slice(-1), ['backup.retention.deleted']);
    for (const kept of snapshots.slice(1)) assert.equal((await s3Status('HEAD', kept.storageKey)).status, 200);
    assert.deepEqual(readdirSync(join(work, 'agent-staging')), [], 'the agent left no staging files');
  });

  await t.test('a viewer cannot run or restore, and an owner restore recovers exact data', async () => {
    assert.equal((await runJob(jobId, viewer.headers)).statusCode, 403);
    const target = snapshots[1];
    const restore = (headers: {authorization: string}) => app.inject({method: 'POST', url: `/api/v1/backups/${target.backupId}/restore`, headers, payload: {confirm: true}});
    assert.equal((await restore(viewer.headers)).statusCode, 403);
    await sql(`UPDATE e2e_fixture SET label='mutated' WHERE id<=50; DELETE FROM e2e_fixture WHERE id>2500`);
    assert.notEqual(await fingerprint(), target.fingerprint);
    const response = await restore(owner.headers);
    assert.equal(response.statusCode, 201, response.body);
    assert.equal(await fingerprint(), target.fingerprint, 'restored rows and content match the backup');
    assert.deepEqual(await auditActions(response.json().id), ['backup.restore.requested', 'backup.restore.completed']);
    assert.deepEqual(readdirSync(join(work, 'agent-staging')), []);
  });

  await t.test('wrong database credentials fail the run without exposing the password', async () => {
    const badJob = await createJob('E2E wrong credentials', wrongDbSecretId);
    const response = await runJob(badJob);
    assert.equal(response.statusCode, 502);
    assert.ok(!response.body.includes('synthetic-wrong-password'));
    const row = (await pool.query('SELECT id,status,error FROM backups WHERE job_id=$1', [badJob])).rows[0];
    assert.equal(row.status, 'failed');
    assert.equal(row.error, 'database dump command failed');
    const metadata = (await pool.query('SELECT metadata::text FROM audit_logs WHERE resource_id=$1', [row.id])).rows.map(r => r.metadata).join(' ');
    assert.ok(!metadata.includes('synthetic-wrong-password') && !metadata.includes(env.pgPassword) && !metadata.includes(env.s3Secret));
    assert.equal((await s3Status('HEAD', `${prefix}/${row.id}.tar.gz`)).status, 404);
  });

  await t.test('killing the agent mid-backup fails the run, leaves no object and the agent reconnects with its stored credential', async () => {
    // Hold a lock so pg_dump blocks inside the agent, then kill the agent process.
    lockSession = spawn(psqlBin, psqlArgs, {env: psqlEnv, stdio: ['pipe', 'pipe', 'ignore']});
    lockSession.stdin!.write("BEGIN; LOCK TABLE e2e_fixture IN ACCESS EXCLUSIVE MODE; SELECT 'locked';\n");
    await new Promise<void>((resolve, reject) => {
      let seen = '';
      const timer = setTimeout(() => reject(new Error('table lock was not acquired')), 10_000);
      lockSession!.stdout!.on('data', chunk => {
        seen += String(chunk);
        if (seen.includes('locked')) { clearTimeout(timer); resolve(); }
      });
    });
    const pending = runJob(jobId);
    const running = await waitFor(async () => (await pool.query(`SELECT id FROM backups WHERE job_id=$1 AND status='running'`, [jobId])).rows[0]?.id as string | undefined, 'running backup row');
    await new Promise(resolve => setTimeout(resolve, 500));
    const exited = once(agent!.child, 'exit');
    agent!.child.kill('SIGKILL');
    await exited;
    const response = await pending;
    assert.ok(response.statusCode >= 500, response.body);
    const row = (await pool.query('SELECT status,error FROM backups WHERE id=$1', [running])).rows[0];
    assert.equal(row.status, 'failed');
    assert.equal(row.error, 'Agent disconnected');
    assert.deepEqual(await auditActions(running), ['backup.run.requested', 'backup.run.failed']);
    lockSession.stdin!.end('ROLLBACK;\n');
    await once(lockSession, 'exit');
    lockSession = undefined;
    assert.equal((await s3Status('HEAD', `${prefix}/${running}.tar.gz`)).status, 404, 'no object for the interrupted backup');

    agent = startAgent(listening, serverId);
    await waitFor(async () => {
      const result = await runJob(jobId);
      return result.statusCode === 201 ? result : undefined;
    }, 'a backup after the agent reconnects with its stored credential', 30_000);
  });

  await t.test('a MySQL restore through the API is staged, exact and keeps an inspectable recovery point', async () => {
    await mysql('clouddeck_it_source', `SET SESSION cte_max_recursion_depth=10000;
      DROP TABLE IF EXISTS e2e_child, e2e_parent;
      CREATE TABLE e2e_parent(id INT PRIMARY KEY, label VARCHAR(64) NOT NULL) ENGINE=InnoDB;
      CREATE TABLE e2e_child(id INT PRIMARY KEY, parent_id INT NOT NULL, FOREIGN KEY (parent_id) REFERENCES e2e_parent(id)) ENGINE=InnoDB;
      INSERT INTO e2e_parent WITH RECURSIVE seq(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM seq WHERE i<2000) SELECT i, CONCAT('mysql-',i) FROM seq;
      INSERT INTO e2e_child SELECT id, id FROM e2e_parent WHERE id<=500;`);
    const expected = await mysqlFingerprint('clouddeck_it_source');
    const mysqlSecretId = await secret('e2e-mysql-source', {host: '127.0.0.1', port: env.mysqlPort, username: 'clouddeck_it', password: env.mysqlPassword, sslMode: 'require'});
    const created = await app.inject({method: 'POST', url: `/api/v1/organizations/${owner.organizationId}/backup-jobs`, headers: owner.headers, payload: {
      name: 'E2E MySQL local', serverId, kind: 'mysql', source: 'clouddeck_it_source', sourceSecretId: mysqlSecretId, targetType: 'local', retentionCount: 2,
    }});
    assert.equal(created.statusCode, 201, created.body);
    const backup = await runJob(created.json().id);
    assert.equal(backup.statusCode, 201, backup.body);

    await mysql('clouddeck_it_source', `DELETE FROM e2e_child WHERE id>100; UPDATE e2e_parent SET label='mutated' WHERE id<=10;`);
    const mutated = await mysqlFingerprint('clouddeck_it_source');
    assert.notEqual(mutated, expected);
    const restored = await app.inject({method: 'POST', url: `/api/v1/backups/${backup.json().id}/restore`, headers: owner.headers, payload: {confirm: true}});
    assert.equal(restored.statusCode, 201, restored.body);
    assert.equal(await mysqlFingerprint('clouddeck_it_source'), expected, 'restored rows and content match the backup');
    assert.equal(await mysql('clouddeck_it_source', 'SELECT COUNT(*) FROM e2e_child'), '500');
    const pre = restored.json().pre_restore_database as string;
    assert.match(pre, /^clouddeck_restore_[a-f0-9]{12}_pre$/);
    assert.equal(await mysqlFingerprint(pre), mutated, 'the recovery point holds the replaced data');
    const audit = (await pool.query(`SELECT metadata FROM audit_logs WHERE resource_id=$1 AND action='backup.restore.completed'`, [restored.json().id])).rows[0];
    assert.equal(audit.metadata.preRestoreDatabase, pre);
    const leftovers = await mysql('clouddeck_it_source', `SELECT COALESCE(GROUP_CONCAT(schema_name),'') FROM information_schema.schemata WHERE schema_name LIKE 'clouddeck\\\\_restore\\\\_%' AND schema_name<>'${pre}'`);
    assert.equal(leftovers, '', 'no staging database remains');
    await mysql('clouddeck_it_source', `DROP DATABASE \`${pre}\`; DROP TABLE e2e_child, e2e_parent;`);
    const removed = await app.inject({method: 'DELETE', url: `/api/v1/backup-jobs/${created.json().id}`, headers: owner.headers, payload: {confirm: true}});
    assert.equal(removed.statusCode, 200, removed.body);
  });

  await t.test('deleting the job removes every stored S3 object', async () => {
    const stored = (await pool.query('SELECT storage_key FROM backups WHERE job_id=$1 AND storage_key IS NOT NULL', [jobId])).rows.map(row => row.storage_key as string);
    assert.ok(stored.length >= 2);
    const response = await app.inject({method: 'DELETE', url: `/api/v1/backup-jobs/${jobId}`, headers: owner.headers, payload: {confirm: true}});
    assert.equal(response.statusCode, 200, response.body);
    for (const key of stored) assert.equal((await s3Status('HEAD', key)).status, 404, `${key} was removed`);
    assert.deepEqual(readdirSync(join(work, 'agent-staging')), []);
  });
});
