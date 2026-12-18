#!/usr/bin/env bash
# Disposable backup/restore integration infrastructure for the CloudDeck agent.
#
#   scripts/backup-integration.sh up     start S3 (SeaweedFS), PostgreSQL, MySQL and a
#                                        target container for agent lifecycle tests
#   scripts/backup-integration.sh test   run the Go agent suite, then the API workflow
#                                        suite (real API + real agent binary)
#   scripts/backup-integration.sh down   remove containers and the credential state
#   scripts/backup-integration.sh all    up + test + down (down always runs)
#
# Every credential is random, synthetic and generated per run. Secrets are
# written to 0600 files and passed through --env-file or stdin, never as command-line arguments. Containers publish only on 127.0.0.1
# and keep their data on tmpfs, so nothing survives `down`.
set -euo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
STATE="${CLOUDDECK_IT_STATE_DIR:-${RUNNER_TEMP:-${TMPDIR:-/tmp}}/clouddeck-backup-it}"
S3_PORT="${CLOUDDECK_IT_S3_PORT:-18333}"
PG_PORT="${CLOUDDECK_IT_PG_PORT:-15432}"
MYSQL_PORT="${CLOUDDECK_IT_MYSQL_PORT:-13306}"
NAME="clouddeck-it"

# Pinned by digest so CI and local runs use the same server builds.
S3_IMAGE="docker.io/chrislusf/seaweedfs:4.58@sha256:58259df0b7271a0143c8e98f0faf0326a6049d8791cb26bb93457d13fab8c485"
# The PostgreSQL major must match the host's pg_dump/pg_restore: newer clients
# emit settings (e.g. transaction_timeout) that older servers reject, and older
# pg_dump refuses newer servers. CI uses 16 to match ubuntu-24.04's client.
case "${CLOUDDECK_IT_PG_MAJOR:-16}" in
  16) PG_IMAGE="docker.io/library/postgres:16@sha256:a58e0deb74f7f4e9241cabc21dc18b9ba9d1e6d311fe099edbfd52fc8692c811" ;;
  17) PG_IMAGE="docker.io/library/postgres:17@sha256:453e9d90d9d4b57b9d83871a4dcbf0e1f54e1e5b86d7fbe88164610933e64d66" ;;
  *) echo "CLOUDDECK_IT_PG_MAJOR must be 16 or 17" >&2; exit 2 ;;
esac
MYSQL_IMAGE="docker.io/library/mysql:8.4@sha256:2eefa37102820b382a2655dd5f0d3c237dc9e7101881cf8606f0552b134676ac"

engine() {
  if [[ -n "${CLOUDDECK_IT_ENGINE:-}" ]]; then echo "$CLOUDDECK_IT_ENGINE"; return; fi
  if command -v docker >/dev/null 2>&1 && docker info >/dev/null 2>&1; then echo docker; return; fi
  if command -v podman >/dev/null 2>&1; then echo podman; return; fi
  echo "No usable docker or podman engine" >&2
  exit 1
}
ENGINE="$(engine)"

secret() { openssl rand -hex "$1"; }

# The agent talks to the Docker Engine API; rootless Podman serves the same API
# on its user socket (systemctl --user start podman.socket).
docker_socket() {
  if [[ "$ENGINE" == docker ]]; then echo /var/run/docker.sock; return; fi
  echo "${XDG_RUNTIME_DIR:-/run/user/$(id -u)}/podman/podman.sock"
}

mask() {
  # GitHub Actions hides registered values in every later log line.
  if [[ "${GITHUB_ACTIONS:-}" == "true" ]]; then echo "::add-mask::$1"; fi
}

wait_for() {
  local label="$1"; shift
  for _ in $(seq 1 90); do
    if "$@" >/dev/null 2>&1; then return 0; fi
    sleep 1
  done
  echo "$label did not become ready" >&2
  "$ENGINE" logs --tail 50 "$NAME-${label}" >&2 || true
  return 1
}

up() {
  if [[ -e "$STATE" ]]; then echo "State directory $STATE exists; run 'down' first" >&2; exit 1; fi
  umask 077
  mkdir -p "$STATE"

  local s3_access="GKIT$(secret 10)" s3_secret="$(secret 24)"
  local pg_admin="$(secret 24)" pg_app="$(secret 24)"
  local mysql_root="$(secret 24)" mysql_app="$(secret 24)"
  local control_db="$(secret 24)" jwt_secret="$(secret 32)"
  local key_v1 key_v2 master_key
  key_v1="$(openssl rand -base64 32)"
  key_v2="$(openssl rand -base64 32)"
  master_key="$(openssl rand -base64 32)"
  for value in "$s3_access" "$s3_secret" "$pg_admin" "$pg_app" "$mysql_root" "$mysql_app" "$key_v1" "$key_v2" "$control_db" "$jwt_secret" "$master_key"; do mask "$value"; done

  # SeaweedFS reads its admin identity from AWS_ACCESS_KEY_ID/AWS_SECRET_ACCESS_KEY.
  printf 'AWS_ACCESS_KEY_ID=%s\nAWS_SECRET_ACCESS_KEY=%s\n' "$s3_access" "$s3_secret" >"$STATE/s3.env"
  printf 'POSTGRES_PASSWORD=%s\n' "$pg_admin" >"$STATE/postgres.env"
  printf 'MYSQL_ROOT_PASSWORD=%s\n' "$mysql_root" >"$STATE/mysql.env"

  "$ENGINE" run -d --name "$NAME-s3" -p "127.0.0.1:$S3_PORT:8333" --tmpfs /data \
    --env-file "$STATE/s3.env" "$S3_IMAGE" \
    server -dir=/data -ip.bind=0.0.0.0 -master.volumeSizeLimitMB=32 -volume.max=128 -s3 -s3.port=8333 >/dev/null
  "$ENGINE" run -d --name "$NAME-postgres" -p "127.0.0.1:$PG_PORT:5432" --tmpfs /var/lib/postgresql/data \
    --env-file "$STATE/postgres.env" "$PG_IMAGE" >/dev/null
  # Binary logging is on in MySQL 8.4; this lets the non-SUPER test account
  # create the trigger used to verify that trigger-bearing dumps are refused.
  "$ENGINE" run -d --name "$NAME-mysql" -p "127.0.0.1:$MYSQL_PORT:3306" --tmpfs /var/lib/mysql \
    --env-file "$STATE/mysql.env" "$MYSQL_IMAGE" --log-bin-trust-function-creators=ON >/dev/null

  # A harmless target for the agent's Docker lifecycle test: it only loops, and
  # exits at once on SIGTERM so a restart takes about a second.
  "$ENGINE" run -d --name "$NAME-target" --entrypoint sh "$PG_IMAGE" \
    -c 'trap "exit 0" TERM; while :; do sleep 1; done' >/dev/null

  wait_for postgres "$ENGINE" exec "$NAME-postgres" pg_isready -U postgres -h 127.0.0.1
  wait_for mysql "$ENGINE" exec "$NAME-mysql" sh -c 'MYSQL_PWD="$MYSQL_ROOT_PASSWORD" exec mysql -uroot -h127.0.0.1 -e "SELECT 1"'
  wait_for s3 curl --silent --output /dev/null "http://127.0.0.1:$S3_PORT/"
  # SeaweedFS answers HTTP before its volume server accepts writes.
  sleep 3

  # Application roles own only their disposable databases. SQL travels on stdin.
  "$ENGINE" exec -i "$NAME-postgres" psql -X -q -v ON_ERROR_STOP=1 -U postgres >/dev/null <<SQL
CREATE ROLE clouddeck_it LOGIN PASSWORD '$pg_app';
CREATE DATABASE clouddeck_it_source OWNER clouddeck_it;
CREATE DATABASE clouddeck_it_sibling OWNER clouddeck_it;
-- The control plane gets its own role: the agent's database credentials can
-- never read CloudDeck's own state.
CREATE ROLE clouddeck_control LOGIN PASSWORD '$control_db';
CREATE DATABASE clouddeck_control OWNER clouddeck_control;
SQL
  # Bucket for the API workflow suite; the agent suite creates its own buckets.
  echo "s3.bucket.create -name clouddeck-e2e" | "$ENGINE" exec -i "$NAME-s3" weed shell -master=localhost:9333 >/dev/null
  # Least privilege for mysqldump --single-transaction --routines --events and
  # for replaying the dump; no global privileges are granted.
  "$ENGINE" exec -i "$NAME-mysql" sh -c 'MYSQL_PWD="$MYSQL_ROOT_PASSWORD" exec mysql -uroot' <<SQL
CREATE USER 'clouddeck_it'@'%' IDENTIFIED BY '$mysql_app';
CREATE DATABASE clouddeck_it_source;
CREATE DATABASE clouddeck_it_sibling;
GRANT SELECT, INSERT, UPDATE, DELETE, CREATE, DROP, ALTER, INDEX, REFERENCES, CREATE VIEW, SHOW VIEW,
  TRIGGER, EVENT, LOCK TABLES, CREATE ROUTINE, ALTER ROUTINE, EXECUTE ON clouddeck_it_source.* TO 'clouddeck_it'@'%';
GRANT SELECT, INSERT, UPDATE, DELETE, CREATE, DROP, ALTER, INDEX, REFERENCES, CREATE VIEW, SHOW VIEW,
  TRIGGER, EVENT, LOCK TABLES, CREATE ROUTINE, ALTER ROUTINE, EXECUTE ON clouddeck_it_sibling.* TO 'clouddeck_it'@'%';
-- Staged restore: the agent creates clouddeck_restore_<id> (staging) and
-- clouddeck_restore_<id>_pre (pre-restore recovery point) databases.
GRANT SELECT, INSERT, UPDATE, DELETE, CREATE, DROP, ALTER, INDEX, REFERENCES, CREATE VIEW, SHOW VIEW,
  TRIGGER, EVENT, LOCK TABLES, CREATE ROUTINE, ALTER ROUTINE, EXECUTE ON \`clouddeck\_restore\_%\`.* TO 'clouddeck_it'@'%';
SQL

  cat >"$STATE/test.env" <<ENV
CLOUDDECK_IT_S3_ENDPOINT=http://127.0.0.1:$S3_PORT
CLOUDDECK_IT_S3_ACCESS_KEY=$s3_access
CLOUDDECK_IT_S3_SECRET_KEY=$s3_secret
CLOUDDECK_IT_PG_PORT=$PG_PORT
CLOUDDECK_IT_PG_PASSWORD=$pg_app
CLOUDDECK_IT_MYSQL_PORT=$MYSQL_PORT
CLOUDDECK_IT_MYSQL_PASSWORD=$mysql_app
CLOUDDECK_IT_KEY_V1=$key_v1
CLOUDDECK_IT_KEY_V2=$key_v2
CLOUDDECK_IT_E2E_BUCKET=clouddeck-e2e
CLOUDDECK_IT_CONTROL_DATABASE_URL=postgres://clouddeck_control:$control_db@127.0.0.1:$PG_PORT/clouddeck_control
CLOUDDECK_IT_JWT_SECRET=$jwt_secret
CLOUDDECK_IT_MASTER_KEY=$master_key
CLOUDDECK_IT_ENGINE=$ENGINE
CLOUDDECK_IT_DOCKER_SOCKET=$(docker_socket)
CLOUDDECK_IT_TARGET_CONTAINER=$("$ENGINE" inspect --format '{{.Id}}' "$NAME-target")
ENV
  rm -f "$STATE/s3.env" "$STATE/postgres.env" "$STATE/mysql.env"
  echo "Disposable backup infrastructure is ready ($ENGINE): S3 127.0.0.1:$S3_PORT, PostgreSQL 127.0.0.1:$PG_PORT, MySQL 127.0.0.1:$MYSQL_PORT"
}

run_tests() {
  if [[ ! -f "$STATE/test.env" ]]; then echo "Run 'up' first" >&2; exit 1; fi
  set -a
  # shellcheck disable=SC1091
  . "$STATE/test.env"
  set +a
  (cd "$ROOT/services/agent" && go test -tags integration -race -count=1 -timeout 15m -run '^TestIntegration' -v ./...)

  # API workflow suite: migrate the disposable control-plane database, build the
  # real agent binary and drive it through the HTTP API.
  go build -C "$ROOT/services/agent" -o "$STATE/clouddeck-agent" .
  (cd "$ROOT" && DATABASE_URL="$CLOUDDECK_IT_CONTROL_DATABASE_URL" npm run --silent migrate -w @clouddeck/api >/dev/null)
  (cd "$ROOT/apps/api" && CLOUDDECK_IT_AGENT_BIN="$STATE/clouddeck-agent" \
    node --import tsx --test --test-concurrency=1 --test-timeout=600000 test/real-agent/*.test.ts)
}

down() {
  local ids
  "$ENGINE" rm -f -v "$NAME-s3" "$NAME-postgres" "$NAME-mysql" "$NAME-target" >/dev/null 2>&1 || true
  rm -rf "$STATE"
  ids="$("$ENGINE" ps -a --filter "name=$NAME-" --format '{{.Names}}')"
  if [[ -n "$ids" ]]; then echo "Containers were not removed: $ids" >&2; exit 1; fi
  echo "Disposable backup infrastructure removed"
}

case "${1:-}" in
  up) up ;;
  test) run_tests ;;
  down) down ;;
  all) trap down EXIT; up; run_tests ;;
  *) echo "usage: $0 up|test|down|all" >&2; exit 2 ;;
esac
