#!/usr/bin/env bash
# Tear down the local PostgreSQL + Dex + Jennah + agentgateway + Web Console stack.
set -euo pipefail

ROOT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
cd "$ROOT_DIR/deploy/postgres"
POSTGRES_PORT="${POSTGRES_PORT:-5432}" docker compose --profile mail down -v
