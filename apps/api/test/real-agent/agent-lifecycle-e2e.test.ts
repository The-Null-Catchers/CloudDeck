import assert from 'node:assert/strict';
import {spawn, execFile} from 'node:child_process';
import {randomUUID} from 'node:crypto';
import {once} from 'node:events';
import {mkdtempSync, rmSync, writeFileSync} from 'node:fs';
import {tmpdir} from 'node:os';
import {join} from 'node:path';
import {test} from 'node:test';
import {promisify} from 'node:util';

// Agent lifecycle and access roles, end to end: real API (in this process) ->
// PostgreSQL control plane -> agent WebSocket -> real Go agent binary -> the
// container engine's Docker API. Started by scripts/backup-integration.sh test.
//
// 1. Pair an agent and read its metrics through the API.
// 2. Stop it, let the 90 s heartbeat threshold pass, and confirm the server goes
//    offline with an alert; restart it from its saved credential and confirm it
//    comes back online, the alert resolves and new measurements arrive.
// 3. An owner restarts a test container through the agent; a read-only member
//    (viewer) is refused, and the container is left untouched.
//
// Set CLOUDDECK_IT_EVIDENCE_FILE to write a redacted JSON record of the run.

const run = promisify(execFile);

function required(name: string) {
  const value = process.env[name];
  if (!value) throw new Error(`${name} is not set; run scripts/backup-integration.sh up`);
  return value;
}

const env = {
  agentBin: required('CLOUDDECK_IT_AGENT_BIN'),
  engine: required('CLOUDDECK_IT_ENGINE'),
  dockerSocket: required('CLOUDDECK_IT_DOCKER_SOCKET'),
  target: required('CLOUDDECK_IT_TARGET_CONTAINER'),
};
// The API reads these at import time, so they are set before importing it.
process.env.DATABASE_URL = required('CLOUDDECK_IT_CONTROL_DATABASE_URL');
process.env.JWT_SECRET = required('CLOUDDECK_IT_JWT_SECRET');
process.env.CLOUDDECK_MASTER_KEY = required('CLOUDDECK_IT_MASTER_KEY');
process.env.NODE_ENV = 'test';
delete process.env.REDIS_URL;

const {buildApp} = await import('../../src/index.ts');
const {pool} = await import('../../src/db.ts');
const {closeAgentRouter} = await import('../../src/commands.ts');
const {sweepOffline} = await import('../../src/offline.ts');

const OFFLINE_THRESHOLD_MS = 90_000;
const work = mkdtempSync(join(tmpdir(), 'clouddeck-agent-lifecycle-'));

function startAgent(apiUrl: string, serverId: string, pairingToken?: string) {
  const agentEnv: Record<string, string> = {
    PATH: process.env.PATH ?? '/usr/bin:/bin',
    CLOUDDECK_API_URL: apiUrl,
    CLOUDDECK_SERVER_ID: serverId,
    CLOUDDECK_CREDENTIAL_FILE: join(work, 'agent-credential.json'),
    CLOUDDECK_DOCKER_SOCKET: env.dockerSocket,
  };
  if (pairingToken) agentEnv.CLOUDDECK_PAIRING_TOKEN = pairingToken;
  const child = spawn(env.agentBin, [], {env: agentEnv, stdio: ['ignore', 'ignore', 'pipe']});
  let stderr = '';
  child.stderr!.on('data', chunk => { stderr = (stderr + chunk).slice(-4000); });
  return {child, output: () => stderr};
}

async function stopAgent(agent: ReturnType<typeof startAgent>) {
  if (agent.child.exitCode !== null || agent.child.signalCode !== null) return;
  agent.child.kill('SIGKILL');
  await once(agent.child, 'exit');
}

async function waitFor<T>(probe: () => Promise<T | undefined | false>, label: string, timeoutMs = 45_000): Promise<T> {
  const deadline = Date.now() + timeoutMs;
  for (;;) {
    const value = await probe();
    if (value) return value;
    if (Date.now() > deadline) throw new Error(`timed out waiting for ${label}`);
    await new Promise(resolve => setTimeout(resolve, 250));
  }
}

const startedAt = async () => (await run(env.engine, ['inspect', '--format', '{{.State.StartedAt}}', env.target])).stdout.trim();

test('a real agent pairs, reports metrics, goes offline and back online, and runs only authorized operations', {timeout: 360_000}, async t => {
  const app = buildApp();
  let agent: ReturnType<typeof startAgent> | undefined;
  t.after(async () => {
    if (agent) await stopAgent(agent);
    await app.close();
    await closeAgentRouter();
    await pool.end();
    rmSync(work, {recursive: true, force: true});
  });

  const listening = await app.listen({host: '127.0.0.1', port: 0});
  const suffix = randomUUID();
  const register = async (email: string) => {
    const response = await app.inject({method: 'POST', url: '/api/v1/auth/register', payload: {email, password: 'synthetic end-to-end passphrase 2026'}});
    assert.equal(response.statusCode, 201, response.body);
    const {organizationId, accessToken} = response.json();
    const user = await pool.query('SELECT id FROM users WHERE email=$1', [email]);
    return {organizationId, userId: user.rows[0].id as string, headers: {authorization: `Bearer ${accessToken}`}};
  };
  const owner = await register(`e2e-lifecycle-owner-${suffix}@example.com`);
  const viewer = await register(`e2e-lifecycle-viewer-${suffix}@example.com`);
  await pool.query(`INSERT INTO organization_members(organization_id,user_id,role) VALUES($1,$2,'viewer')`, [owner.organizationId, viewer.userId]);

  const created = await app.inject({method: 'POST', url: '/api/v1/servers', headers: owner.headers, payload: {organizationId: owner.organizationId, name: 'Synthetic lifecycle host'}});
  assert.equal(created.statusCode, 201, created.body);
  const {id: serverId, pairingToken} = created.json() as {id: string; pairingToken: string};

  const server = async () => (await pool.query('SELECT status,last_seen_at,agent_version,operating_system,architecture FROM servers WHERE id=$1', [serverId])).rows[0];
  const metrics = async (headers = owner.headers) => app.inject({method: 'GET', url: `/api/v1/servers/${serverId}/metrics?range=1h`, headers});
  const latestBucket = async () => (await pool.query('SELECT max(bucket_at) AS at, sum(sample_count)::int AS samples FROM server_metrics WHERE server_id=$1', [serverId])).rows[0] as {at: Date | null; samples: number | null};
  const offlineAlert = async () => (await pool.query(`SELECT state FROM alerts WHERE server_id=$1 AND kind='server.offline' ORDER BY created_at DESC LIMIT 1`, [serverId])).rows[0]?.state as string | undefined;
  const stamp = () => new Date().toISOString();
  const timeline: Array<{at: string; event: string; detail?: unknown}> = [];

  const evidence: Record<string, unknown> = {
    schema: 'clouddeck-agent-lifecycle-evidence-v1',
    revision: process.env.GITHUB_SHA ?? null,
    head_revision: process.env.CLOUDDECK_IT_HEAD_SHA ?? null,
    container_engine: env.engine,
    roles: {owner: 'owner (synthetic e2e-lifecycle-owner-*@example.com)', viewer: 'viewer (synthetic e2e-lifecycle-viewer-*@example.com)'},
    pairing_token: 'redacted',
    offline_threshold_seconds: OFFLINE_THRESHOLD_MS / 1000,
    timeline,
  };

  await t.test('pairing: the one-time token is exchanged for a credential and metrics arrive', async () => {
    agent = startAgent(listening, serverId, pairingToken);
    timeline.push({at: stamp(), event: 'agent started with pairing token'});
    await waitFor(async () => (await server()).status === 'online', 'agent pairing and connection');
    const paired = await pool.query('SELECT paired_at,pairing_hash FROM server_agents WHERE server_id=$1', [serverId]);
    assert.ok(paired.rows[0].paired_at, 'pairing recorded');
    assert.equal(paired.rows[0].pairing_hash, null, 'pairing token consumed');
    const reuse = await app.inject({method: 'POST', url: '/api/v1/agent/pair', payload: {serverId, token: pairingToken}});
    assert.equal(reuse.statusCode, 401, 'a used pairing token is refused');
    const hello = await server();
    timeline.push({at: stamp(), event: 'online', detail: {agent_version: hello.agent_version, os: hello.operating_system, arch: hello.architecture}});
    timeline.push({at: stamp(), event: 'pairing token reuse refused', detail: {status: reuse.statusCode}});

    const first = await waitFor(async () => {
      const response = await metrics();
      const points = response.json().points;
      return response.statusCode === 200 && Array.isArray(points) && points.length > 0 && points;
    }, 'first metrics sample', 60_000);
    const viewerMetrics = await metrics(viewer.headers);
    assert.equal(viewerMetrics.statusCode, 200, 'a viewer may read metrics');
    timeline.push({at: stamp(), event: 'metrics visible through the API', detail: {points: first.length, viewer_status: viewerMetrics.statusCode}});
  });

  await t.test('stop: no heartbeats for 90 s marks the server offline and opens an alert', async () => {
    const before = await latestBucket();
    await stopAgent(agent!);
    const stoppedAt = Date.now();
    timeline.push({at: stamp(), event: 'agent process stopped (SIGKILL)'});
    // A closed socket alone does not change the status; only the heartbeat threshold does.
    assert.equal((await server()).status, 'online');
    const lastSeen = new Date((await server()).last_seen_at).getTime();
    await new Promise(resolve => setTimeout(resolve, Math.max(0, lastSeen + OFFLINE_THRESHOLD_MS + 2_000 - Date.now())));
    // Production runs this sweep every 30 s; the test calls it once the threshold has passed.
    await sweepOffline();
    assert.equal((await server()).status, 'offline');
    assert.equal(await offlineAlert(), 'open');
    const after = await latestBucket();
    assert.equal(after.samples, before.samples, 'no measurements while the agent is down');
    timeline.push({at: stamp(), event: 'offline', detail: {seconds_after_stop: Math.round((Date.now() - stoppedAt) / 1000), alert: 'server.offline open'}});
    evidence.last_bucket_before_restart = after.at?.toISOString() ?? null;
  });

  await t.test('restart: the saved credential reconnects, the alert resolves and measurements resume', async () => {
    const before = await latestBucket();
    agent = startAgent(listening, serverId);
    timeline.push({at: stamp(), event: 'agent restarted from saved credential (no pairing token)'});
    await waitFor(async () => (await server()).status === 'online', 'agent reconnection');
    await waitFor(async () => (await offlineAlert()) === 'resolved', 'offline alert resolution');
    timeline.push({at: stamp(), event: 'online again', detail: {alert: 'server.offline resolved'}});
    const resumed = await waitFor(async () => {
      const latest = await latestBucket();
      return latest.at && before.at && latest.at > before.at && latest;
    }, 'a new metrics bucket after restart', 60_000);
    timeline.push({at: stamp(), event: 'measurements resumed', detail: {new_bucket: resumed.at!.toISOString()}});
  });

  await t.test('roles: an owner restarts the test container; a viewer is refused and changes nothing', async () => {
    const action = (headers: Record<string, string>) => app.inject({
      method: 'POST', url: `/api/v1/servers/${serverId}/docker/containers/${env.target}/action`, headers, payload: {action: 'restart', confirm: true},
    });
    const auditFor = async (actorId: string) => (await pool.query(
      `SELECT action FROM audit_logs WHERE resource_id=$1 AND actor_id=$2 AND action LIKE 'docker.restart.%' ORDER BY id`, [env.target, actorId],
    )).rows.map(row => row.action as string);

    const untouched = await startedAt();
    const denied = await action(viewer.headers);
    assert.equal(denied.statusCode, 403, denied.body);
    assert.equal(await startedAt(), untouched, 'the viewer request did not reach the container');
    assert.deepEqual(await auditFor(viewer.userId), [], 'a refused request never reaches the operation');
    timeline.push({at: stamp(), event: 'viewer restart refused', detail: {status: denied.statusCode, container_started_at_unchanged: true}});

    const allowed = await action(owner.headers);
    assert.equal(allowed.statusCode, 200, allowed.body);
    assert.deepEqual(allowed.json(), {ok: true});
    const restarted = await startedAt();
    assert.notEqual(restarted, untouched, 'the container really restarted');
    assert.deepEqual(await auditFor(owner.userId), ['docker.restart.requested', 'docker.restart.succeeded']);
    timeline.push({at: stamp(), event: 'owner restart succeeded', detail: {status: allowed.statusCode, audit: ['docker.restart.requested', 'docker.restart.succeeded']}});
    evidence.container_started_at = {before: untouched, after_owner_restart: restarted};
  });

  const file = process.env.CLOUDDECK_IT_EVIDENCE_FILE;
  if (file) writeFileSync(file, `${JSON.stringify(evidence, null, 2)}\n`);
});
