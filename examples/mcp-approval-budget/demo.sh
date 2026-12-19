#!/usr/bin/env bash
# Reproducible local demo for gateway-enforced MCP human approvals and fail-closed
# USD budgets through agentgateway (:3000).
#
# Prerequisites:
#   1. Start the local stack: `make dev-up` from the repository root.
#   2. Sign in with the bundled Dex IdP so `jnh` holds a user JWT (policies and
#      budgets require a user session, not an API key):
#        jnh login --provider oidc --endpoint http://127.0.0.1:8090
#      (Default local Dex credentials: dev@localhost / dev)
#
# Optional env overrides:
#   JENNAH_ENDPOINT      (default: http://127.0.0.1:8090)
#   AGENTGATEWAY_URL     (default: http://127.0.0.1:3000)
#   JENNAH_CONSOLE_URL   (default: http://localhost:3001)
#   DEMO_APPROVER        (default: dev@localhost)
#   DEMO_AGENT_ID        (default: demo-refund-bot)
#   DEMO_POLICY_ID       (default: demo-mcp-approval)
#   DEMO_BUDGET_ID       (default: demo-daily-usd)
#   DEMO_MAX_USD         (default: 5.00)
#   DEMO_API_KEY         (optional: API key in the SAME Dex OIDC enterprise;
#                         otherwise `jnh`'s saved session token is read from config
#                         or prompted via JENNAH_CALLER_TOKEN)
#   KEEP_DEMO_RULES      (set to 1 to keep policy/budget after exit)
set -euo pipefail

ROOT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
ENDPOINT="${JENNAH_ENDPOINT:-http://127.0.0.1:8090}"
GATEWAY="${AGENTGATEWAY_URL:-http://127.0.0.1:3000}"
CONSOLE="${JENNAH_CONSOLE_URL:-http://localhost:3001}"
APPROVER="${DEMO_APPROVER:-dev@localhost}"
AGENT_ID="${DEMO_AGENT_ID:-demo-refund-bot}"
POLICY_ID="${DEMO_POLICY_ID:-demo-mcp-approval}"
BUDGET_ID="${DEMO_BUDGET_ID:-demo-daily-usd}"
MAX_USD="${DEMO_MAX_USD:-5.00}"

if command -v jnh >/dev/null 2>&1; then
  JNH=(jnh)
elif [ -x "$ROOT_DIR/bin/jnh" ]; then
  JNH=("$ROOT_DIR/bin/jnh")
else
  echo "error: jnh not found. Run 'make' from the repo root or install jnh." >&2
  exit 1
fi

CALLER_TOKEN="${JENNAH_CALLER_TOKEN:-${DEMO_API_KEY:-}}"
if [ -z "$CALLER_TOKEN" ]; then
  echo "error: set DEMO_API_KEY (or JENNAH_CALLER_TOKEN) to an API key or JWT from your Dex OIDC enterprise." >&2
  echo "Create one in ${CONSOLE} -> Settings -> API keys after signing in as dev@localhost / dev." >&2
  exit 1
fi

cleanup() {
  if [ "${KEEP_DEMO_RULES:-0}" = "1" ]; then
    echo "Keeping ${POLICY_ID} and ${BUDGET_ID} (KEEP_DEMO_RULES=1)."
    return
  fi
  echo
  echo "Cleaning up temporary demo policy and budget..."
  "${JNH[@]}" --endpoint "$ENDPOINT" gateway policies delete "$POLICY_ID" >/dev/null 2>&1 || true
  "${JNH[@]}" --endpoint "$ENDPOINT" gateway budgets delete "$BUDGET_ID" >/dev/null 2>&1 || true
}
trap cleanup EXIT

echo "==> 1. Verifying user session and configuring policy + budget"
"${JNH[@]}" --endpoint "$ENDPOINT" whoami >/dev/null
"${JNH[@]}" --endpoint "$ENDPOINT" gateway policies set "$POLICY_ID" \
  --mcp-tools 'create_agent' \
  --require-approval \
  --approvers "$APPROVER" \
  --approval-quorum any \
  --approval-ttl 1h \
  --priority 10

"${JNH[@]}" --endpoint "$ENDPOINT" gateway budgets set "$BUDGET_ID" \
  --scope enterprise \
  --period daily \
  --max-usd "$MAX_USD"

echo "==> Waiting 6s for gateway policyCacheTTL (5s)..."
sleep 6

MCP_PAYLOAD="$(cat <<EOF
{"jsonrpc":"2.0","id":7,"method":"tools/call","params":{"name":"create_agent","arguments":{"agent_id":"${AGENT_ID}"}}}
EOF
)"

echo
echo "==> 2. Calling MCP tool 'create_agent' through agentgateway (${GATEWAY}/mcp)"
RESP1="$(curl -sS -X POST "${GATEWAY}/mcp" \
  -H "Authorization: Bearer ${CALLER_TOKEN}" \
  -H "Content-Type: application/json" \
  -H "Accept: application/json, text/event-stream" \
  -d "$MCP_PAYLOAD")"
echo "$RESP1"

APPROVAL_ID="$(printf '%s' "$RESP1" | python3 -c '
import json, sys
data = json.load(sys.stdin)
print(data.get("result", {}).get("_meta", {}).get("jennah/approval", {}).get("approval_id", ""))
')"

if [ -z "$APPROVAL_ID" ]; then
  echo "error: expected approval_pending with an approval_id in response." >&2
  exit 1
fi

echo
echo "==> 3. Testing unpriced-model fail-closed guard under USD budget"
HTTP_CODE="$(curl -sS -o /tmp/jennah-unpriced.json -w '%{http_code}' \
  -X POST "${GATEWAY}/v1/chat/completions" \
  -H "Authorization: Bearer ${CALLER_TOKEN}" \
  -H "Content-Type: application/json" \
  -d '{"model":"demo-unpriced-model","messages":[{"role":"user","content":"hi"}]}')"
echo "HTTP ${HTTP_CODE}: $(cat /tmp/jennah-unpriced.json)"
rm -f /tmp/jennah-unpriced.json

echo
echo "==> 4. Approve the held call in the Web Console (the CLI cannot self-approve)"
echo "    Open: ${CONSOLE}/approvals"
echo "    Approval ID: ${APPROVAL_ID}"
echo "    Waiting for approval (press Ctrl+C to abort)..."

while true; do
  STATUS="$("${JNH[@]}" --endpoint "$ENDPOINT" approvals get "$APPROVAL_ID" -o json 2>/dev/null \
    | python3 -c 'import json, sys; print(json.load(sys.stdin).get("status", ""))' 2>/dev/null || true)"
  case "$STATUS" in
    APPROVAL_STATUS_APPROVED)
      echo "    Approved."
      break
      ;;
    APPROVAL_STATUS_REJECTED|APPROVAL_STATUS_CANCELLED|APPROVAL_STATUS_EXPIRED)
      echo "    Ended with status: ${STATUS}"
      exit 1
      ;;
  esac
  sleep 2
done

echo
echo "==> 5. Replaying the EXACT same MCP tool call (single-use execution)"
RESP2="$(curl -sS -X POST "${GATEWAY}/mcp" \
  -H "Authorization: Bearer ${CALLER_TOKEN}" \
  -H "Content-Type: application/json" \
  -H "Accept: application/json, text/event-stream" \
  -d "$MCP_PAYLOAD")"
echo "$RESP2"

echo
echo "==> 6. Replaying again to prove the approval was consumed (single-use)"
RESP3="$(curl -sS -X POST "${GATEWAY}/mcp" \
  -H "Authorization: Bearer ${CALLER_TOKEN}" \
  -H "Content-Type: application/json" \
  -H "Accept: application/json, text/event-stream" \
  -d "$MCP_PAYLOAD")"
echo "$RESP3"

echo
echo "==> 7. Inspecting attributed traffic events"
"${JNH[@]}" --endpoint "$ENDPOINT" gateway events --limit 10
echo
echo "Done. When a daily USD or token budget reaches 100%, subsequent calls return HTTP 429:"
echo '  {"error":{"budget_id":"demo-daily-usd","message":"Gateway enterprise daily USD budget \"demo-daily-usd\" exhausted (...)","policy_id":"default-allow","type":"budget_exceeded"}}'
