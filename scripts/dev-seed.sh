#!/usr/bin/env bash
# Seed the local Jennah stack with demo vocabulary, agent and subject scopes,
# memory (vector chunks, knowledge graph nodes and edges, and execution log
# steps), application datasets (schemas and rows), pending approvals, and Agent
# Gateway demo state (policies, budget, model price, and sample allowed, held,
# and denied traffic through agentgateway).
#
# Idempotent: safe to run multiple times against the same enterprise.
#
# Prerequisites:
#   1. Start the local stack: `make dev-up` from the repository root.
#   2. Sign in with the bundled Dex IdP (or set SEED_API_KEY):
#        env -u JENNAH_API_KEY jnh login --provider oidc --endpoint http://localhost:8090
#      (Default local Dex credentials: dev@localhost / dev)
#
# Optional env overrides:
#   JENNAH_ENDPOINT   (default: http://localhost:8090)
#   AGENTGATEWAY_URL  (default: http://127.0.0.1:3000; falls back to JENNAH_GATEWAY_URL)
#   SEED_APPROVER     (default: dev@localhost)
#   SEED_API_KEY      (optional: use an API key instead of the saved OIDC session)
#   SEED_CALLER_TOKEN (optional: bearer token for agentgateway demo traffic)
#   EMBEDDING_DIMS    (default: 3072, matching deploy/postgres/config.example.yaml)
set -euo pipefail

ROOT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
ENDPOINT="${JENNAH_ENDPOINT:-http://localhost:8090}"
GATEWAY="${AGENTGATEWAY_URL:-${JENNAH_GATEWAY_URL:-http://127.0.0.1:3000}}"
APPROVER="${SEED_APPROVER:-dev@localhost}"
API_KEY="${SEED_API_KEY:-}"
EMBEDDING_DIMS="${EMBEDDING_DIMS:-3072}"
CONSOLE_URL="${JENNAH_CONSOLE_URL:-http://localhost:3001}"

if command -v jnh >/dev/null 2>&1; then
  JNH_BIN="jnh"
elif [ -x "$ROOT_DIR/bin/jnh" ]; then
  JNH_BIN="$ROOT_DIR/bin/jnh"
else
  echo "error: jnh not found. Run 'make -C ${ROOT_DIR} jnh' or install jnh." >&2
  exit 1
fi

if ! command -v python3 >/dev/null 2>&1; then
  echo "error: python3 is required to generate deterministic embedding vectors." >&2
  exit 1
fi

# Always unset ambient JENNAH_API_KEY so an exported key for another environment
# cannot override the local OIDC session or SEED_API_KEY.
run_jnh() {
  if [ -n "$API_KEY" ]; then
    env -u JENNAH_API_KEY "$JNH_BIN" --endpoint "$ENDPOINT" --api-key "$API_KEY" "$@"
  else
    env -u JENNAH_API_KEY "$JNH_BIN" --endpoint "$ENDPOINT" "$@"
  fi
}

resolve_caller_token() {
  if [ -n "${SEED_CALLER_TOKEN:-}" ]; then
    printf '%s' "$SEED_CALLER_TOKEN"
    return
  fi
  if [ -n "$API_KEY" ]; then
    printf '%s' "$API_KEY"
    return
  fi
  local creds_file=""
  case "$(uname -s)" in
    Darwin)
      creds_file="${HOME}/Library/Application Support/jennah/credentials"
      ;;
    MINGW*|MSYS*|CYGWIN*)
      if [ -n "${APPDATA:-}" ]; then
        creds_file="${APPDATA}/jennah/credentials"
      fi
      ;;
    *)
      creds_file="${XDG_CONFIG_HOME:-${HOME}/.config}/jennah/credentials"
      ;;
  esac
  if [ -n "$creds_file" ] && [ -f "$creds_file" ]; then
    python3 -c '
import json, sys
try:
    with open(sys.argv[1], "r", encoding="utf-8") as fh:
        data = json.load(fh)
    print(data.get("access_token") or "", end="")
except Exception:
    pass
' "$creds_file"
  fi
}

echo "==> Checking endpoint health (${ENDPOINT})"
if ! curl -fsS -o /dev/null "${ENDPOINT}/healthz"; then
  echo "error: Jennah endpoint ${ENDPOINT} is not reachable. Start it with 'make dev-up' first." >&2
  exit 1
fi

echo "==> Checking authentication"
if ! WHOAMI_JSON="$(run_jnh whoami -o json 2>&1)"; then
  cat >&2 <<EOF
error: authentication failed against ${ENDPOINT}.

Sign in to your local Dex enterprise first (credentials: dev@localhost / dev):
  env -u JENNAH_API_KEY jnh login --provider oidc --endpoint ${ENDPOINT}

Then re-run:
  make dev-seed

(Or pass SEED_API_KEY=<key> to seed using an API key instead.)
EOF
  exit 1
fi

ENT_LABEL="$(printf '%s' "$WHOAMI_JSON" | python3 -c '
import json, sys
try:
    d = json.load(sys.stdin)
    ent = d.get("activeEnterprise") or d.get("active_enterprise") or d.get("enterprise") or {}
    name = ent.get("name") or d.get("enterpriseName") or ""
    eid = ent.get("enterpriseId") or ent.get("enterprise_id") or d.get("enterpriseId") or ""
    print(f"{name} ({eid})" if name and eid else (eid or name or "active enterprise"))
except Exception:
    print("active enterprise")
')"
echo "    Authenticated for: ${ENT_LABEL}"

WORKDIR="$(mktemp -d)"
trap 'rm -rf "$WORKDIR"' EXIT

# ---------------------------------------------------------------------------
# 1. Enterprise Memory Vocabulary
# ---------------------------------------------------------------------------
if [ -z "$API_KEY" ]; then
  echo
  echo "==> 1. Declaring enterprise memory vocabulary"
  run_jnh vocabulary declare --yes \
    --class Person="A named human being, customer contact, or operator" \
    --class Organization="A company, team, or business unit" \
    --class Account="A cloud or billing account identifier" \
    --class Preference="A stated customer or operational preference" \
    --class Incident="An operational alert, anomaly, or support incident" \
    --relation WORKS_AT="Employment or membership in an organization" \
    --signature WORKS_AT=Person:Organization \
    --relation OWNS_ACCOUNT="Cloud or billing account ownership" \
    --signature OWNS_ACCOUNT=Organization:Account \
    --relation PREFERS="A durable preference held by a person or team" \
    --signature PREFERS=Person:Preference \
    --relation AFFECTED="An incident impacting a cloud account" \
    --signature AFFECTED=Incident:Account
else
  echo
  echo "==> 1. Skipping vocabulary declaration (requires a user session, not SEED_API_KEY)"
fi

# ---------------------------------------------------------------------------
# 2. Memory Scopes (Agents and Subjects)
# ---------------------------------------------------------------------------
ensure_scope() {
  local id="$1"
  local kind="$2"
  local name="$3"
  if run_jnh scopes get "$id" >/dev/null 2>&1; then
    echo "    exists: ${id} (${kind})"
  else
    run_jnh scopes create "$id" --kind "$kind" --name "$name" >/dev/null
    echo "    created: ${id} (${kind})"
  fi
}

echo
echo "==> 2. Ensuring agent and subject memory scopes"
ensure_scope "support.triage-01" "agent" "Support Triage Agent"
ensure_scope "finops.guardrail-01" "agent" "FinOps Spend Guardrail"
ensure_scope "acme.user.alice" "subject" "Alice Tanaka (Acme Corp)"
ensure_scope "acme.user.bob" "subject" "Bob Sato (Globex)"

# ---------------------------------------------------------------------------
# 3. Memory Commits (Vectors, Knowledge Graph, and Execution Log Steps)
# ---------------------------------------------------------------------------
echo
echo "==> 3. Generating deterministic embedding vectors (${EMBEDDING_DIMS} dims) and committing memory"
python3 - "$WORKDIR" "$EMBEDDING_DIMS" <<'PY'
import hashlib
import json
import math
import os
import struct
import sys

workdir = sys.argv[1]
dims = int(sys.argv[2])

def make_vec(seed: str, n: int):
    # Deterministic unit-normalized float vector derived from SHA-256 blocks.
    raw = []
    counter = 0
    while len(raw) < n:
        digest = hashlib.sha256(f"{seed}:{counter}".encode("utf-8")).digest()
        counter += 1
        for i in range(0, len(digest), 4):
            val = struct.unpack(">I", digest[i:i+4])[0]
            raw.append((val / 2147483647.5) - 1.0)
            if len(raw) == n:
                break
    norm = math.sqrt(sum(x * x for x in raw)) or 1.0
    return [round(x / norm, 6) for x in raw]

def chunk(chunk_id: str, text: str, meta: dict):
    return {
        "chunk_id": chunk_id,
        "raw_content": text,
        "embedding": make_vec(chunk_id, dims),
        "metadata": meta,
    }

payloads = {
    "support.triage-01": {
        "vectors": [
            chunk(
                "chk-refund-policy",
                "Refund escalation policy: duplicate charges under $500 require Tier-1 billing verification and one human approval before issuing credit.",
                {"source": "runbook", "topic": "refunds"},
            ),
            chunk(
                "chk-acme-sla",
                "Acme Corp is on the Enterprise SLA tier with 1-hour response targets for P1 billing and webhook delivery incidents.",
                {"source": "crm", "customer": "acme"},
            ),
            chunk(
                "chk-eu-webhook-runbook",
                "EU webhook retry runbook: idempotency keys expire after 24 hours; verify order_id in the billing ledger before retrying failed settlement callbacks.",
                {"source": "runbook", "region": "eu-west-1"},
            ),
        ],
        "graph": {
            "nodes": [
                {
                    "node_id": "person-alice",
                    "label": "Alice Tanaka",
                    "node_type": "Person",
                    "properties": {"email": "alice@acme.example", "role": "VP Engineering"},
                    "metadata": {"source": "seed"},
                },
                {
                    "node_id": "org-acme",
                    "label": "Acme Corp",
                    "node_type": "Organization",
                    "properties": {"plan": "enterprise", "region": "ap-northeast-1"},
                    "metadata": {"source": "seed"},
                },
                {
                    "node_id": "acct-aws-prod-01",
                    "label": "aws-prod-01",
                    "node_type": "Account",
                    "properties": {"provider": "aws", "env": "production"},
                    "metadata": {"source": "seed"},
                },
                {
                    "node_id": "inc-402",
                    "label": "inc-402",
                    "node_type": "Incident",
                    "properties": {"title": "Duplicate invoice during EU webhook retry", "severity": "P2"},
                    "metadata": {"source": "seed"},
                },
            ],
            "edges": [
                {
                    "edge_id": "edge-alice-acme",
                    "source_node_id": "person-alice",
                    "target_node_id": "org-acme",
                    "relationship_type": "WORKS_AT",
                    "properties": {"since": "2024-03"},
                    "metadata": {"source": "seed"},
                },
                {
                    "edge_id": "edge-acme-prod",
                    "source_node_id": "org-acme",
                    "target_node_id": "acct-aws-prod-01",
                    "relationship_type": "OWNS_ACCOUNT",
                    "properties": {"primary_owner": "platform-team"},
                    "metadata": {"source": "seed"},
                },
                {
                    "edge_id": "edge-inc402-prod",
                    "source_node_id": "inc-402",
                    "target_node_id": "acct-aws-prod-01",
                    "relationship_type": "AFFECTED",
                    "properties": {"order_id": "9042", "amount_usd": 420.0},
                    "metadata": {"source": "seed"},
                },
            ],
        },
    },
    "finops.guardrail-01": {
        "vectors": [
            chunk(
                "chk-gpu-thresholds",
                "GPU spot spend guardrail: alert at $1,200/day, require human approval above $1,500/day for p5.48xlarge training clusters in aws-ml-train.",
                {"source": "policy", "env": "ml"},
            ),
            chunk(
                "chk-useast-baseline",
                "us-east-1 daily baseline across compute and storage averages $1,150/day on weekdays and $620/day on weekends.",
                {"source": "baseline", "region": "us-east-1"},
            ),
        ],
        "graph": {
            "nodes": [
                {
                    "node_id": "org-acme",
                    "label": "Acme Corp",
                    "node_type": "Organization",
                    "properties": {"plan": "enterprise"},
                    "metadata": {"source": "seed"},
                },
                {
                    "node_id": "acct-aws-ml-train",
                    "label": "aws-ml-train",
                    "node_type": "Account",
                    "properties": {"provider": "aws", "workload": "ml-training"},
                    "metadata": {"source": "seed"},
                },
                {
                    "node_id": "inc-spend-88",
                    "label": "inc-spend-88",
                    "node_type": "Incident",
                    "properties": {"title": "Daily GPU spend +42% above baseline", "usd_cost": 1640.5},
                    "metadata": {"source": "seed"},
                },
            ],
            "edges": [
                {
                    "edge_id": "edge-acme-ml",
                    "source_node_id": "org-acme",
                    "target_node_id": "acct-aws-ml-train",
                    "relationship_type": "OWNS_ACCOUNT",
                    "properties": {"cost_center": "applied-ai"},
                    "metadata": {"source": "seed"},
                },
                {
                    "edge_id": "edge-inc88-ml",
                    "source_node_id": "inc-spend-88",
                    "target_node_id": "acct-aws-ml-train",
                    "relationship_type": "AFFECTED",
                    "properties": {"instance_type": "p5.48xlarge", "idle_hours": 4},
                    "metadata": {"source": "seed"},
                },
            ],
        },
    },
    "acme.user.alice": {
        "vectors": [
            chunk(
                "chk-alice-prefs",
                "Alice Tanaka prefers concise bilingual (English and Japanese) incident summaries and Slack notifications for P1 alerts.",
                {"source": "subject_profile", "channel": "slack"},
            ),
            chunk(
                "chk-alice-accounts",
                "Alice oversees AWS production account aws-prod-01 and ML training account aws-ml-train for Acme Corp.",
                {"source": "subject_profile", "org": "acme"},
            ),
        ],
        "graph": {
            "nodes": [
                {
                    "node_id": "person-alice",
                    "label": "Alice Tanaka",
                    "node_type": "Person",
                    "properties": {"email": "alice@acme.example", "timezone": "Asia/Tokyo"},
                    "metadata": {"source": "seed"},
                },
                {
                    "node_id": "org-acme",
                    "label": "Acme Corp",
                    "node_type": "Organization",
                    "properties": {"plan": "enterprise"},
                    "metadata": {"source": "seed"},
                },
                {
                    "node_id": "pref-concise-bilingual",
                    "label": "concise-bilingual-slack-p1",
                    "node_type": "Preference",
                    "properties": {"languages": ["en", "ja"], "p1_channel": "slack"},
                    "metadata": {"source": "seed"},
                },
            ],
            "edges": [
                {
                    "edge_id": "edge-alice-acme",
                    "source_node_id": "person-alice",
                    "target_node_id": "org-acme",
                    "relationship_type": "WORKS_AT",
                    "properties": {"title": "VP Engineering"},
                    "metadata": {"source": "seed"},
                },
                {
                    "edge_id": "edge-alice-pref",
                    "source_node_id": "person-alice",
                    "target_node_id": "pref-concise-bilingual",
                    "relationship_type": "PREFERS",
                    "properties": {"confirmed": True},
                    "metadata": {"source": "seed"},
                },
            ],
        },
    },
    "acme.user.bob": {
        "vectors": [
            chunk(
                "chk-bob-profile",
                "Bob Sato is a Platform Architect at Globex on the Pro plan, focused on Kubernetes cost optimization.",
                {"source": "subject_profile", "org": "globex"},
            ),
            chunk(
                "chk-bob-digest",
                "Bob prefers a single daily email digest sent at 09:00 JST summarizing spend deltas and resolved tickets.",
                {"source": "subject_profile", "channel": "email"},
            ),
        ],
        "graph": {
            "nodes": [
                {
                    "node_id": "person-bob",
                    "label": "Bob Sato",
                    "node_type": "Person",
                    "properties": {"email": "bob@globex.example", "timezone": "Asia/Tokyo"},
                    "metadata": {"source": "seed"},
                },
                {
                    "node_id": "org-globex",
                    "label": "Globex",
                    "node_type": "Organization",
                    "properties": {"plan": "pro"},
                    "metadata": {"source": "seed"},
                },
                {
                    "node_id": "pref-daily-digest",
                    "label": "daily-email-digest-0900-jst",
                    "node_type": "Preference",
                    "properties": {"channel": "email", "schedule": "09:00 JST"},
                    "metadata": {"source": "seed"},
                },
            ],
            "edges": [
                {
                    "edge_id": "edge-bob-globex",
                    "source_node_id": "person-bob",
                    "target_node_id": "org-globex",
                    "relationship_type": "WORKS_AT",
                    "properties": {"title": "Platform Architect"},
                    "metadata": {"source": "seed"},
                },
                {
                    "edge_id": "edge-bob-pref",
                    "source_node_id": "person-bob",
                    "target_node_id": "pref-daily-digest",
                    "relationship_type": "PREFERS",
                    "properties": {"confirmed": True},
                    "metadata": {"source": "seed"},
                },
            ],
        },
    },
}

for scope_id, data in payloads.items():
    path = os.path.join(workdir, f"memory-{scope_id}.json")
    with open(path, "w", encoding="utf-8") as f:
        json.dump(data, f)
PY

for scope_id in support.triage-01 finops.guardrail-01 acme.user.alice acme.user.bob; do
  run_jnh scopes memory commit "$scope_id" --from-file "$WORKDIR/memory-${scope_id}.json" >/dev/null
  echo "    committed vectors and graph: ${scope_id}"
done

ensure_step() {
  local scope_id="$1"
  local step_id="$2"
  shift 2
  local err
  if err="$(run_jnh scopes memory add-step "$scope_id" --step-id "$step_id" "$@" 2>&1)"; then
    echo "    added step: ${scope_id}/${step_id}"
  elif printf '%s' "$err" | grep -qiE "already exists|AlreadyExists"; then
    echo "    step exists: ${scope_id}/${step_id}"
  else
    echo "error adding step ${scope_id}/${step_id}: ${err}" >&2
    exit 1
  fi
}

ensure_step "support.triage-01" "step-triage-001" \
  --thought "Looked up Acme Corp order #9042 after duplicate webhook alert inc-402." \
  --tool "datasets.query" \
  --tool-input '{"dataset":"support-ops","table":"tickets","ticket_id":"tkt-1001"}' \
  --tool-output '{"status":"pending_approval","amount_usd":420.0,"customer":"Acme Corp"}' \
  --metadata "ticket=tkt-1001" --metadata "source=seed"

ensure_step "support.triage-01" "step-triage-002" \
  --thought "Amount is below \$500 Tier-1 threshold; raising human approval request before refunding." \
  --tool "approvals.create" \
  --tool-input '{"request_key":"demo-seed-refund-9042","amount_usd":420.0}' \
  --tool-output '{"status":"pending","approver":"dev@localhost"}' \
  --metadata "ticket=tkt-1001" --metadata "source=seed"

ensure_step "finops.guardrail-01" "step-finops-001" \
  --thought "Detected idle p5.48xlarge training nodes in aws-ml-train exceeding \$1,500 daily threshold." \
  --tool "datasets.query" \
  --tool-input '{"dataset":"finops-ledger","table":"daily_spend","account_id":"aws-ml-train"}' \
  --tool-output '{"usd_cost":1640.5,"anomaly":true,"idle_hours":4}' \
  --metadata "incident=inc-spend-88" --metadata "source=seed"

ensure_step "acme.user.alice" "step-alice-001" \
  --thought "Recorded Alice Tanaka's preference for concise bilingual incident summaries." \
  --tool "subject.profile" \
  --tool-input '{"subject_id":"acme.user.alice"}' \
  --tool-output '{"languages":["en","ja"],"p1_channel":"slack"}' \
  --metadata "source=seed"

# ---------------------------------------------------------------------------
# 4. Application Datasets (Schemas and Rows)
# ---------------------------------------------------------------------------
ensure_dataset() {
  local id="$1"
  local name="$2"
  if run_jnh datasets get "$id" >/dev/null 2>&1; then
    echo "    exists: ${id}"
  else
    run_jnh datasets create "$id" --name "$name" >/dev/null
    echo "    created: ${id}"
  fi
}

echo
echo "==> 4. Creating datasets, declaring schemas, and upserting rows"
ensure_dataset "support-ops" "Support Operations"
ensure_dataset "finops-ledger" "FinOps Spend Ledger"

cat >"$WORKDIR/support-ops-schema.yaml" <<'YAML'
tables:
  - name: tickets
    columns:
      - name: ticket_id
        type: string
      - name: customer_email
        type: string
      - name: subject_id
        type: string
        nullable: true
      - name: priority
        type: int64
      - name: status
        type: string
      - name: summary
        type: string
      - name: amount_usd
        type: float64
        nullable: true
      - name: escalated
        type: bool
    primary_key:
      - ticket_id
    indexes:
      - name: idx_tickets_status
        columns:
          - status
          - priority
  - name: customers
    columns:
      - name: customer_id
        type: string
      - name: org_name
        type: string
      - name: plan
        type: string
      - name: contact_email
        type: string
      - name: active
        type: bool
    primary_key:
      - customer_id
YAML

cat >"$WORKDIR/support-ops-rows.yaml" <<'YAML'
operations:
  - table: customers
    type: upsert
    row:
      columns:
        customer_id: { string_value: "cust-acme" }
        org_name: { string_value: "Acme Corp" }
        plan: { string_value: "enterprise" }
        contact_email: { string_value: "alice@acme.example" }
        active: { bool_value: true }
  - table: customers
    type: upsert
    row:
      columns:
        customer_id: { string_value: "cust-globex" }
        org_name: { string_value: "Globex" }
        plan: { string_value: "pro" }
        contact_email: { string_value: "bob@globex.example" }
        active: { bool_value: true }
  - table: customers
    type: upsert
    row:
      columns:
        customer_id: { string_value: "cust-initech" }
        org_name: { string_value: "Initech" }
        plan: { string_value: "free" }
        contact_email: { string_value: "ops@initech.example" }
        active: { bool_value: true }
  - table: tickets
    type: upsert
    row:
      columns:
        ticket_id: { string_value: "tkt-1001" }
        customer_email: { string_value: "alice@acme.example" }
        subject_id: { string_value: "acme.user.alice" }
        priority: { int64_value: 1 }
        status: { string_value: "pending_approval" }
        summary: { string_value: "Duplicate invoice on order #9042 during EU webhook retry" }
        amount_usd: { float64_value: 420.0 }
        escalated: { bool_value: true }
  - table: tickets
    type: upsert
    row:
      columns:
        ticket_id: { string_value: "tkt-1002" }
        customer_email: { string_value: "bob@globex.example" }
        subject_id: { string_value: "acme.user.bob" }
        priority: { int64_value: 2 }
        status: { string_value: "open" }
        summary: { string_value: "Request daily cost digest schedule shift to 09:00 JST" }
        amount_usd: { null_value: true }
        escalated: { bool_value: false }
  - table: tickets
    type: upsert
    row:
      columns:
        ticket_id: { string_value: "tkt-1003" }
        customer_email: { string_value: "alice@acme.example" }
        subject_id: { string_value: "acme.user.alice" }
        priority: { int64_value: 1 }
        status: { string_value: "investigating" }
        summary: { string_value: "Idle p5.48xlarge training cluster flagged by FinOps guardrail" }
        amount_usd: { float64_value: 1640.5 }
        escalated: { bool_value: true }
  - table: tickets
    type: upsert
    row:
      columns:
        ticket_id: { string_value: "tkt-1004" }
        customer_email: { string_value: "ops@initech.example" }
        subject_id: { null_value: true }
        priority: { int64_value: 3 }
        status: { string_value: "resolved" }
        summary: { string_value: "API key rotation walkthrough completed" }
        amount_usd: { null_value: true }
        escalated: { bool_value: false }
YAML

cat >"$WORKDIR/finops-ledger-schema.yaml" <<'YAML'
tables:
  - name: daily_spend
    columns:
      - name: spend_date
        type: date
      - name: account_id
        type: string
      - name: service
        type: string
      - name: usd_cost
        type: float64
      - name: anomaly
        type: bool
    primary_key:
      - spend_date
      - account_id
      - service
YAML

cat >"$WORKDIR/finops-ledger-rows.yaml" <<'YAML'
operations:
  - table: daily_spend
    type: upsert
    row:
      columns:
        spend_date: { date_value: "2026-12-18" }
        account_id: { string_value: "aws-prod-01" }
        service: { string_value: "AmazonRDS" }
        usd_cost: { float64_value: 312.4 }
        anomaly: { bool_value: false }
  - table: daily_spend
    type: upsert
    row:
      columns:
        spend_date: { date_value: "2026-12-18" }
        account_id: { string_value: "aws-ml-train" }
        service: { string_value: "AmazonEC2-GPU" }
        usd_cost: { float64_value: 1142.8 }
        anomaly: { bool_value: false }
  - table: daily_spend
    type: upsert
    row:
      columns:
        spend_date: { date_value: "2026-12-19" }
        account_id: { string_value: "aws-prod-01" }
        service: { string_value: "AmazonEKS" }
        usd_cost: { float64_value: 289.15 }
        anomaly: { bool_value: false }
  - table: daily_spend
    type: upsert
    row:
      columns:
        spend_date: { date_value: "2026-12-19" }
        account_id: { string_value: "aws-ml-train" }
        service: { string_value: "AmazonEC2-GPU" }
        usd_cost: { float64_value: 1185.0 }
        anomaly: { bool_value: false }
  - table: daily_spend
    type: upsert
    row:
      columns:
        spend_date: { date_value: "2026-12-20" }
        account_id: { string_value: "aws-ml-train" }
        service: { string_value: "AmazonEC2-GPU" }
        usd_cost: { float64_value: 1640.5 }
        anomaly: { bool_value: true }
YAML

run_jnh datasets schema declare support-ops --from-file "$WORKDIR/support-ops-schema.yaml" >/dev/null
echo "    declared schema: support-ops"
run_jnh datasets commit support-ops --from-file "$WORKDIR/support-ops-rows.yaml" >/dev/null
echo "    upserted rows: support-ops (3 customers, 4 tickets)"

run_jnh datasets schema declare finops-ledger --from-file "$WORKDIR/finops-ledger-schema.yaml" >/dev/null
echo "    declared schema: finops-ledger"
run_jnh datasets commit finops-ledger --from-file "$WORKDIR/finops-ledger-rows.yaml" >/dev/null
echo "    upserted rows: finops-ledger (5 daily_spend rows)"

# ---------------------------------------------------------------------------
# 5. Approvals
# ---------------------------------------------------------------------------
echo
echo "==> 5. Raising pending approval requests (approver: ${APPROVER})"
run_jnh approvals create \
  --request-key "demo-seed-refund-9042" \
  --agent "support.triage-01" \
  --approver "$APPROVER" \
  --title "Approve \$420.00 refund for Acme Corp (order #9042)" \
  --summary "Duplicate invoice charged during EU webhook retry. Verified against billing ledger and within Tier-1 escalation SLA." \
  --payload '{"order_id":"9042","customer":"Acme Corp","amount_usd":420.0,"reason":"duplicate_charge"}' \
  --ttl 72h \
  --record-to-memory >/dev/null
echo "    ensured approval: demo-seed-refund-9042"

run_jnh approvals create \
  --request-key "demo-seed-scale-down-gpu" \
  --agent "finops.guardrail-01" \
  --approver "$APPROVER" \
  --title "Scale down idle p5.48xlarge training nodes in aws-ml-train" \
  --summary "Daily GPU spend reached \$1,640.50 (+42% over baseline) with 0% utilization for 4 hours." \
  --payload '{"account_id":"aws-ml-train","instance_type":"p5.48xlarge","idle_hours":4,"est_daily_savings_usd":980}' \
  --ttl 72h \
  --record-to-memory >/dev/null
echo "    ensured approval: demo-seed-scale-down-gpu"

if ASK_ERR="$(run_jnh approvals ask \
  --request-key "demo-seed-rollout-strategy" \
  --agent "finops.guardrail-01" \
  --approver "$APPROVER" \
  --title "How should FinOps Guardrail enforce the \$1,500 daily cap?" \
  --summary "Choose the enforcement mode for aws-ml-train before the next training window." \
  --choice "alert=Alert only: Post to Slack and log an incident without blocking" \
  --choice "approve=Require approval: Hold new GPU launches until a human approves" \
  --choice "hardcap=Hard cap: Deny requests automatically above \$1,500/day" \
  --free-text \
  --ttl 72h \
  --record-to-memory 2>&1)"; then
  echo "    ensured question approval: demo-seed-rollout-strategy"
elif printf '%s' "$ASK_ERR" | grep -qiE "not enabled|questionsEnabled|FailedPrecondition"; then
  echo "    skipped question approval (approvals.questionsEnabled is disabled in server config)"
else
  echo "    warning: could not create question approval: ${ASK_ERR}" >&2
fi

# ---------------------------------------------------------------------------
# 6. Agent Gateway (Policies, Budgets, Model Prices, and Demo Traffic)
# ---------------------------------------------------------------------------
echo
GW_SEEDED=0
GW_APPROVAL_ID=""
if [ -n "$API_KEY" ]; then
  echo "==> 6. Skipping Agent Gateway seeding (policies, budgets, and prices require a user session, not SEED_API_KEY)"
else
  echo "==> 6. Configuring Agent Gateway policies, budget, and model price"
  run_jnh gateway policies set demo-mcp-approval \
    --mcp-tools 'create_agent' \
    --require-approval \
    --approvers "$APPROVER" \
    --approval-quorum any \
    --approval-ttl 72h \
    --priority 10 \
    --description "Require human approval before creating agents via MCP" >/dev/null
  echo "    ensured policy: demo-mcp-approval"

  run_jnh gateway policies set demo-deny-opus \
    --models '*opus*' \
    --effect deny \
    --priority 20 \
    --description "Block frontier opus models under the local dev budget" >/dev/null
  echo "    ensured policy: demo-deny-opus"

  EXISTING_DAILY_BUDGET="$(
    run_jnh gateway budgets list -o json 2>/dev/null | python3 -c '
import json, sys
try:
    data = json.load(sys.stdin)
    for b in data.get("budgets") or []:
        scope = str(b.get("scopeKind") or b.get("scope_kind") or b.get("scope") or "").lower()
        period = str(b.get("period") or "").lower()
        if "enterprise" in scope and "daily" in period:
            print(b.get("budgetId") or b.get("budget_id") or "", end="")
            break
except Exception:
    pass
' || true
  )"
  if [ -z "$EXISTING_DAILY_BUDGET" ] || [ "$EXISTING_DAILY_BUDGET" = "demo-daily-usd" ]; then
    run_jnh gateway budgets set demo-daily-usd \
      --scope enterprise \
      --period daily \
      --max-usd 5.00 >/dev/null
    echo "    ensured budget: demo-daily-usd (\$5.00/day)"
    GW_BUDGET_SUMMARY="demo-daily-usd"
  else
    echo "    keeping existing enterprise daily budget: ${EXISTING_DAILY_BUDGET}"
    GW_BUDGET_SUMMARY="${EXISTING_DAILY_BUDGET} (existing)"
  fi

  run_jnh gateway prices set 'local-vllm-*' \
    --input-usd 0 \
    --output-usd 0 >/dev/null
  echo "    ensured price: local-vllm-* (\$0/1M tokens)"
  GW_SEEDED=1

  GW_BASE="${GATEWAY%/}"
  if ! curl -sS -o /dev/null --max-time 2 "${GW_BASE}/"; then
    echo "    agentgateway not reachable at ${GW_BASE}; skipping sample traffic probes"
  else
    CALLER_TOKEN="$(resolve_caller_token)"
    if [ -z "$CALLER_TOKEN" ]; then
      echo "    warning: could not read saved session token; skipping sample traffic probes" >&2
    else
      echo "    waiting 6s for gateway policyCacheTTL (5s)..."
      sleep 6

      ALLOW_BODY="$WORKDIR/gw-allow.json"
      ALLOW_CODE="$(curl -sS -o "$ALLOW_BODY" -w '%{http_code}' \
        -X POST "${GW_BASE}/mcp" \
        -H "Authorization: Bearer ${CALLER_TOKEN}" \
        -H "Content-Type: application/json" \
        -H "Accept: application/json, text/event-stream" \
        -d '{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"list_datasets","arguments":{}}}')"
      echo "    allowed /mcp list_datasets: HTTP ${ALLOW_CODE}"
      if [ "$ALLOW_CODE" != "200" ]; then
        echo "    warning: expected HTTP 200 for list_datasets, got: $(cat "$ALLOW_BODY")" >&2
      fi

      HOLD_BODY="$WORKDIR/gw-hold.json"
      HOLD_CODE="$(curl -sS -o "$HOLD_BODY" -w '%{http_code}' \
        -X POST "${GW_BASE}/mcp" \
        -H "Authorization: Bearer ${CALLER_TOKEN}" \
        -H "Content-Type: application/json" \
        -H "Accept: application/json, text/event-stream" \
        -d '{"jsonrpc":"2.0","id":7,"method":"tools/call","params":{"name":"create_agent","arguments":{"agent_id":"demo-refund-bot"}}}')"
      HOLD_INFO="$(python3 -c '
import json, sys
try:
    with open(sys.argv[1], "r", encoding="utf-8") as fh:
        data = json.load(fh)
    meta = data.get("result", {}).get("_meta", {}).get("jennah/approval", {})
    reason = meta.get("reason", "")
    approval_id = meta.get("approval_id", "")
    print(f"{reason} {approval_id}".strip())
except Exception:
    pass
' "$HOLD_BODY")"
      HOLD_REASON="$(printf '%s' "$HOLD_INFO" | awk '{print $1}')"
      GW_APPROVAL_ID="$(printf '%s' "$HOLD_INFO" | awk '{print $2}')"
      if [ -n "$GW_APPROVAL_ID" ]; then
        echo "    held /mcp create_agent: HTTP ${HOLD_CODE} (${HOLD_REASON}, approval ${GW_APPROVAL_ID})"
      else
        echo "    warning: expected approval_pending for create_agent (HTTP ${HOLD_CODE}): $(cat "$HOLD_BODY")" >&2
      fi

      UNPRICED_BODY="$WORKDIR/gw-unpriced.json"
      UNPRICED_CODE="$(curl -sS -o "$UNPRICED_BODY" -w '%{http_code}' \
        -X POST "${GW_BASE}/v1/chat/completions" \
        -H "Authorization: Bearer ${CALLER_TOKEN}" \
        -H "Content-Type: application/json" \
        -d '{"model":"demo-unpriced-model","messages":[{"role":"user","content":"hi"}]}')"
      UNPRICED_TYPE="$(python3 -c '
import json, sys
try:
    with open(sys.argv[1], "r", encoding="utf-8") as fh:
        print(json.load(fh).get("error", {}).get("type", ""))
except Exception:
    pass
' "$UNPRICED_BODY")"
      echo "    denied /v1/chat/completions demo-unpriced-model: HTTP ${UNPRICED_CODE} (${UNPRICED_TYPE:-unknown})"
      if [ "$UNPRICED_CODE" != "403" ]; then
        echo "    warning: expected HTTP 403 for demo-unpriced-model, got: $(cat "$UNPRICED_BODY")" >&2
      fi

      OPUS_BODY="$WORKDIR/gw-opus.json"
      OPUS_CODE="$(curl -sS -o "$OPUS_BODY" -w '%{http_code}' \
        -X POST "${GW_BASE}/v1/chat/completions" \
        -H "Authorization: Bearer ${CALLER_TOKEN}" \
        -H "Content-Type: application/json" \
        -d '{"model":"claude-opus-5-5","messages":[{"role":"user","content":"hi"}]}')"
      OPUS_TYPE="$(python3 -c '
import json, sys
try:
    with open(sys.argv[1], "r", encoding="utf-8") as fh:
        print(json.load(fh).get("error", {}).get("type", ""))
except Exception:
    pass
' "$OPUS_BODY")"
      echo "    denied /v1/chat/completions claude-opus-5-5: HTTP ${OPUS_CODE} (${OPUS_TYPE:-unknown})"
      if [ "$OPUS_CODE" != "403" ]; then
        echo "    warning: expected HTTP 403 for claude-opus-5-5, got: $(cat "$OPUS_BODY")" >&2
      fi
    fi
  fi
fi

GW_SUMMARY=""
if [ "$GW_SEEDED" = "1" ]; then
  GW_SUMMARY=$'\n'"  Gateway:     policies (demo-mcp-approval, demo-deny-opus), budget (${GW_BUDGET_SUMMARY:-demo-daily-usd}), price (local-vllm-*)"
  if [ -n "$GW_APPROVAL_ID" ]; then
    GW_SUMMARY="${GW_SUMMARY}"$'\n'"               held MCP approval: ${GW_APPROVAL_ID} (create_agent)"
  fi
fi

cat <<EOF

Local demo data is ready.

Inspect in the Web Console (${CONSOLE_URL}):
  Gateway:     ${CONSOLE_URL}/
  Agents:      ${CONSOLE_URL}/agents
  Subjects:    ${CONSOLE_URL}/subjects
  Datasets:    ${CONSOLE_URL}/datasets
  Approvals:   ${CONSOLE_URL}/approvals
  Vocabulary:  ${CONSOLE_URL}/vocabulary

Seeded resources:
  Agents:      support.triage-01, finops.guardrail-01
  Subjects:    acme.user.alice, acme.user.bob
  Datasets:    support-ops (customers, tickets), finops-ledger (daily_spend)
  Approvals:   demo-seed-refund-9042, demo-seed-scale-down-gpu (approver: ${APPROVER})${GW_SUMMARY}
EOF
