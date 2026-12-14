#!/usr/bin/env bash
#
# postgres-test.sh: manage a local PostgreSQL 16 + pgvector container for
# Jennah's PostgreSQL conformance, driver, and end-to-end gRPC server tests
# (gated on TEST_POSTGRES_DSN).
#
# Usage:
#   scripts/postgres-test.sh up                    # start pgvector/pgvector:pg16 container
#   scripts/postgres-test.sh test [pkg...]         # up (if needed) + run PostgreSQL tests
#   scripts/postgres-test.sh down                  # stop and remove the container
#
# Requires: docker and go.
set -euo pipefail

CONTAINER=jennah-pg-test
IMAGE=pgvector/pgvector:pg16
PORT=5432
PG_USER=jennah
PG_PASS=jennah
PG_DB=jennah_test
DSN="postgres://${PG_USER}:${PG_PASS}@127.0.0.1:${PORT}/${PG_DB}?sslmode=disable"

up() {
  if ! docker ps --filter "name=^/${CONTAINER}$" --format '{{.Names}}' | grep -q "^${CONTAINER}$"; then
    docker rm -f "${CONTAINER}" >/dev/null 2>&1 || true
    docker pull "${IMAGE}" >/dev/null
    docker run -d --name "${CONTAINER}" \
      -e "POSTGRES_USER=${PG_USER}" \
      -e "POSTGRES_PASSWORD=${PG_PASS}" \
      -e "POSTGRES_DB=${PG_DB}" \
      -p "${PORT}:5432" \
      "${IMAGE}" >/dev/null
    for _ in $(seq 1 40); do
      if docker exec "${CONTAINER}" pg_isready -U "${PG_USER}" -d "${PG_DB}" >/dev/null 2>&1; then
        break
      fi
      sleep 0.5
    done
    echo "postgres running on 127.0.0.1:${PORT} (${PG_DB})"
  else
    echo "postgres already running on 127.0.0.1:${PORT} (${PG_DB})"
  fi
}

run_tests() {
  up
  shift || true
  if [ "$#" -eq 0 ]; then
    set -- ./pkg/.../postgres ./pkg/cluster/hedgecb ./jennah/subcmds
  fi
  CGO_ENABLED="${CGO_ENABLED:-0}" TEST_POSTGRES_DSN="${DSN}" go test -p 1 -count=1 "$@"
}

down() {
  docker rm -f "${CONTAINER}" >/dev/null 2>&1 && echo "postgres container removed" || echo "no postgres container"
}

case "${1:-test}" in
  up)   up ;;
  test) run_tests "$@" ;;
  down) down ;;
  *) echo "usage: $0 {up|test [go test args...]|down}" >&2; exit 2 ;;
esac
