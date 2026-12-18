#!/usr/bin/env bash
# Tear down the local PostgreSQL + Dex + Jennah + agentgateway + Web Console stack,
# whether it runs on PostgreSQL or YugabyteDB (dev-up.sh --yugabyte).
# Preserves named volumes (postgres_data, yugabyte_data, jennah_keys) by default;
# pass --volumes (or run `make dev-clean`) to delete all local data.
set -euo pipefail

ROOT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
DOWN_ARGS=(--profile mail --profile embed down)

for arg in "$@"; do
  case "$arg" in
    -v|--volumes) DOWN_ARGS+=(-v) ;;
    -h|--help)
      echo "Usage: scripts/dev-down.sh [--volumes]"
      echo "  -v, --volumes   Also remove named volumes (postgres_data, yugabyte_data, jennah_keys)"
      exit 0
      ;;
    *)
      echo "Unknown argument: $arg" >&2
      exit 2
      ;;
  esac
done

cd "$ROOT_DIR/deploy/postgres"
# Once per database: merged, the YugabyteDB file replaces the postgres service's
# volume, so a single run with both files would leave postgres_data behind.
export POSTGRES_PORT="${POSTGRES_PORT:-5432}"
COMPOSE_FILE="docker-compose.yml" docker compose "${DOWN_ARGS[@]}"
COMPOSE_FILE="docker-compose.yml:docker-compose.yugabyte.yml" docker compose "${DOWN_ARGS[@]}"
