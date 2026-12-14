#!/usr/bin/env bash
#
# spanner-emulator.sh: manage a local Cloud Spanner emulator for integration
# and conformance tests (gated on SPANNER_EMULATOR_HOST and TEST_SPANNER_DB).
#
# Usage:
#   scripts/spanner-emulator.sh up     # start container, create instance and testdb
#   scripts/spanner-emulator.sh test   # up (if needed) + run Go tests
#   scripts/spanner-emulator.sh down   # stop and remove the container
#
# Requires: docker, curl, and go.
set -euo pipefail

CONTAINER=jennah-spanner-emu
IMAGE=gcr.io/cloud-spanner-emulator/emulator:latest
GRPC_PORT=9010
REST_PORT=9020
PROJECT=test-project
INSTANCE=test-instance
DATABASE=testdb
HOSTPORT="localhost:${GRPC_PORT}"
DB_PATH="projects/${PROJECT}/instances/${INSTANCE}/databases/${DATABASE}"

up() {
  if ! docker ps --filter "name=^/${CONTAINER}$" --format '{{.Names}}' | grep -q "^${CONTAINER}$"; then
    docker rm -f "${CONTAINER}" >/dev/null 2>&1 || true
    docker pull "${IMAGE}" >/dev/null
    docker run -d --name "${CONTAINER}" -p ${GRPC_PORT}:${GRPC_PORT} -p ${REST_PORT}:${REST_PORT} "${IMAGE}" >/dev/null
    for _ in $(seq 1 30); do
      if curl -sf "http://127.0.0.1:${REST_PORT}/v1/projects/${PROJECT}/instances" >/dev/null 2>&1; then
        break
      fi
      sleep 0.5
    done
    echo "emulator running on ${HOSTPORT}"
  else
    echo "emulator already running on ${HOSTPORT}"
  fi

  # Create the instance and test database via the emulator REST API (idempotent).
  curl -s -X POST "http://127.0.0.1:${REST_PORT}/v1/projects/${PROJECT}/instances" \
    -H "Content-Type: application/json" \
    -d "{\"instanceId\":\"${INSTANCE}\",\"instance\":{\"config\":\"projects/${PROJECT}/instanceConfigs/emulator-config\",\"displayName\":\"jennah emulator\",\"nodeCount\":1}}" \
    >/dev/null || true
  curl -s -X POST "http://127.0.0.1:${REST_PORT}/v1/projects/${PROJECT}/instances/${INSTANCE}/databases" \
    -H "Content-Type: application/json" \
    -d "{\"createStatement\":\"CREATE DATABASE ${DATABASE}\"}" \
    >/dev/null || true
  echo "database ${DB_PATH} ready"
}

run_tests() {
  up
  shift || true
  if [ "$#" -eq 0 ]; then
    set -- ./pkg/agentstore/... ./pkg/dsstore/... ./pkg/authstore/... ./pkg/approvals/... ./pkg/lifecycle/... ./pkg/querygate/...
  fi
  CGO_ENABLED="${CGO_ENABLED:-0}" SPANNER_EMULATOR_HOST="${HOSTPORT}" TEST_SPANNER_DB="${DB_PATH}" \
    go test -p 1 -count=1 "$@"
}

down() {
  docker rm -f "${CONTAINER}" >/dev/null 2>&1 && echo "emulator removed" || echo "no emulator container"
}

case "${1:-test}" in
  up)   up ;;
  test) run_tests "$@" ;;
  down) down ;;
  *) echo "usage: $0 {up|test [go test args...]|down}" >&2; exit 2 ;;
esac
