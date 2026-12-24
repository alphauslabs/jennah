#!/usr/bin/env bash
# Bring up the local PostgreSQL + Dex + Jennah + agentgateway + Web Console stack,
# wait until every HTTP endpoint is ready, mint a local bootstrap API key, and
# print copy-pasteable environment variables and URLs.
set -euo pipefail

ROOT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
COMPOSE_DIR="$ROOT_DIR/deploy/postgres"

PROFILES=()
DB_LABEL="PostgreSQL:  "
for arg in "$@"; do
  case "$arg" in
    --mail) PROFILES+=(--profile mail) ;;
    --embed) PROFILES+=(--profile embed) ;;
    --yugabyte)
      # Same stack and config, on YugabyteDB YSQL (docker-compose.yugabyte.yml).
      export COMPOSE_FILE="docker-compose.yml:docker-compose.yugabyte.yml"
      DB_LABEL="YugabyteDB:  "
      ;;
    -h|--help)
      echo "Usage: scripts/dev-up.sh [--mail] [--embed] [--yugabyte]"
      echo "  --mail      Also start Mailpit (SMTP :1025, web inbox http://localhost:8025)"
      echo "  --embed     Also start Hugging Face TEI CPU embedder (http://127.0.0.1:8088/v1)"
      echo "  --yugabyte  Run the database on YugabyteDB YSQL instead of PostgreSQL"
      exit 0
      ;;
    *)
      echo "Unknown argument: $arg" >&2
      exit 2
      ;;
  esac
done

port_in_use() {
  local port="$1"
  if command -v ss >/dev/null 2>&1; then
    ss -ltn "( sport = :$port )" 2>/dev/null | grep -q ":$port"
  elif command -v lsof >/dev/null 2>&1; then
    lsof -iTCP:"$port" -sTCP:LISTEN -Pn >/dev/null 2>&1
  else
    return 1
  fi
}

# Avoid colliding with an existing host PostgreSQL on :5432 unless explicitly set.
if [ -z "${POSTGRES_PORT:-}" ]; then
  if port_in_use 5432; then
    export POSTGRES_PORT=5433
    echo "dev-up: host port 5432 is already in use; binding Compose PostgreSQL to 127.0.0.1:${POSTGRES_PORT}"
  else
    export POSTGRES_PORT=5432
  fi
fi

PROXY_PORT="${JENNAH_PROXY_PORT:-8090}"
CONSOLE_PORT="${JENNAH_CONSOLE_PORT:-3001}"
DEX_PORT="${DEX_PORT:-5556}"
GATEWAY_PORT="${AGENTGATEWAY_PORT:-3000}"
GRPC_PORT="${JENNAH_GRPC_PORT:-8080}"

cd "$COMPOSE_DIR"
# ${arr[@]+"${arr[@]}"} keeps an empty array from tripping set -u on bash 3.2 (macOS default).
docker compose ${PROFILES[@]+"${PROFILES[@]}"} up -d --build

wait_http() {
  local name="$1"
  local url="$2"
  local attempts=60
  for ((i = 1; i <= attempts; i++)); do
    if curl -fsS -o /dev/null "$url" 2>/dev/null; then
      return 0
    fi
    sleep 1
  done
  echo "dev-up: timed out waiting for $name at $url" >&2
  docker compose ps >&2 || true
  exit 1
}

wait_http "jennah-proxy" "http://127.0.0.1:${PROXY_PORT}/healthz"
wait_http "dex" "http://127.0.0.1:${DEX_PORT}/dex/.well-known/openid-configuration"
wait_http "jennah-console" "http://127.0.0.1:${CONSOLE_PORT}/login"

API_KEY="$(
  docker compose run --rm --no-deps jennah bootstrap \
    --config /etc/jennah/config.yaml --raw
)"

JNH_BIN="jnh"
JNH_HINT=""
if ! command -v jnh >/dev/null 2>&1; then
  JNH_BIN="\"${ROOT_DIR}/bin/jnh\""
  if [ ! -x "${ROOT_DIR}/bin/jnh" ]; then
    JNH_HINT=$'\n  # Build jnh from source first if `jnh` is not installed on PATH:\n  make -C "'"${ROOT_DIR}"'" jnh'
  fi
fi

cat <<EOF

Jennah local dev stack is ready.

Web Console:   http://localhost:${CONSOLE_PORT}
  Local SSO:   Click "Continue with Local SSO (Dex)" -> dev@localhost / dev
HTTP / MCP:    http://127.0.0.1:${PROXY_PORT} (MCP: http://127.0.0.1:${PROXY_PORT}/mcp)
OAuth meta:    http://127.0.0.1:${PROXY_PORT}/.well-known/oauth-authorization-server
gRPC (h2c):    localhost:${GRPC_PORT} (plaintext; reflection enabled)
agentgateway:  http://127.0.0.1:${GATEWAY_PORT}
${DB_LABEL}  postgres://jennah:jennah@127.0.0.1:${POSTGRES_PORT}/jennah?sslmode=disable

For CLI / API-key scripting (note: bootstrap uses a 'local' enterprise separate
from Dex OIDC login; sign in with \`${JNH_BIN} login --provider oidc --endpoint http://localhost:${PROXY_PORT}\` to share the same
enterprise as the Web Console):
${JNH_HINT}
  export JENNAH_ENDPOINT="http://127.0.0.1:${PROXY_PORT}"
  export JENNAH_API_KEY="${API_KEY}"
  ${JNH_BIN} doctor --gateway "http://127.0.0.1:${GATEWAY_PORT}" --require-auth
  ${JNH_BIN} whoami

Seed sample memory, subjects, datasets, vocabulary, approvals, and gateway
policies, budgets, prices, and traffic (optional, after signing in via Dex as
dev@localhost / dev):
  env -u JENNAH_API_KEY ${JNH_BIN} login --provider oidc --endpoint http://localhost:${PROXY_PORT}
  make dev-seed

Tear down (keeps Postgres data and signing key):
  make dev-down
Wipe containers and volumes:
  make dev-clean
EOF
