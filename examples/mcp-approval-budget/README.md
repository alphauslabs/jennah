# 3-minute recipe: daily USD cap and human approval gate for Claude Code or local MCP

Put a fail-closed daily USD budget and a gateway-enforced MCP human approval gate in front of Claude Code or any local MCP client using `agentgateway` and open-source Jennah.

## What you will see

1. An MCP `tools/call` matching your policy is **not executed**. `agentgateway` returns an MCP tool result with `isError: true` and `reason: "approval_pending"`, keeping the call out of the tool server until a human approves.
2. Under a USD budget, requests to an unpriced model fail closed with HTTP `403` (`model_unpriced`). Exhausted token or USD caps fail closed with HTTP `429` (`budget_exceeded`).
3. Decisions happen in the Web Console or via the emailed approval link (never from the CLI, so the caller cannot approve its own request).
4. Repeating the exact same MCP call after approval runs it **once** (`approval_admitted`), bound via SHA-256 over the caller, host, path, tool name, and canonical JSON arguments. Repeating it a second time requires a new approval.

## Step 1: Start the local stack

From the repository root:

```bash
make dev-up
```

Sign in to the Web Console at `http://localhost:3001` with **Continue with Local SSO (Dex)** (`dev@localhost` / `dev`).

## Step 2: Sign in with `jnh` and mint an API key

Gateway policies and budgets require a user session (not an API key):

```bash
# Use ./bin/jnh if you built from source with `make`
jnh login --provider oidc --endpoint http://127.0.0.1:8090
```

Then open **Settings -> API keys** in the Web Console (`http://localhost:3001`) and create a key inside the same Dex enterprise, exporting it as `DEMO_API_KEY`:

```bash
export DEMO_API_KEY="jennah_sk_..."
```

## Step 3: Run the reproducible demo

```bash
./examples/mcp-approval-budget/demo.sh
```

The script:

- Sets a `create_agent` MCP approval policy (`demo-mcp-approval`) and a `$5.00` daily enterprise USD budget (`demo-daily-usd`).
- Waits 6 seconds for `policyCacheTTL` (`5s`).
- Sends `tools/call` for `create_agent` to `http://127.0.0.1:3000/mcp` and prints the real `approval_pending` JSON-RPC response:

```json
{
  "id": 7,
  "jsonrpc": "2.0",
  "result": {
    "_meta": {
      "jennah/approval": {
        "approval_id": "87a92d0d-641e-4aa9-bd0f-0e0de341fc72",
        "expires_at": "2026-12-19T18:49:56Z",
        "policy_id": "demo-mcp-approval",
        "reason": "approval_pending"
      }
    },
    "content": [
      {
        "text": "Not executed: waiting for human approval (87a92d0d-641e-4aa9-bd0f-0e0de341fc72), which can be given for another 60 minutes (until 2026-12-19T18:49:56Z). Repeat this exact call after it is approved.",
        "type": "text"
      }
    ],
    "isError": true
  }
}
```

- Sends an unpriced model request (`demo-unpriced-model`) to `http://127.0.0.1:3000/v1/chat/completions` and prints HTTP `403`:

```json
{
  "error": {
    "budget_id": "demo-daily-usd",
    "message": "Model \"demo-unpriced-model\" has no price in Jennah, so USD budget \"demo-daily-usd\" cannot limit it. Use a priced model, or ask an enterprise admin to add its price in the Jennah console or with \"jnh gateway prices set\".",
    "policy_id": "default-allow",
    "type": "model_unpriced"
  }
}
```

- Pauses until you approve the request at `http://localhost:3001/approvals`.
- Replays the identical MCP call so it runs once (`approval_admitted`), replays it again to prove single-use consumption, and prints `jnh gateway events --limit 10`.
- Cleans up `demo-mcp-approval` and `demo-daily-usd` automatically on exit (set `KEEP_DEMO_RULES=1` to leave them active).

When cumulative usage from OTLP/gRPC spans reaches the daily USD or token cap, subsequent calls return HTTP `429`:

```json
{
  "error": {
    "budget_id": "demo-daily-usd",
    "message": "Gateway enterprise daily USD budget \"demo-daily-usd\" exhausted ($5.0012 / $5.0000).",
    "policy_id": "default-allow",
    "type": "budget_exceeded"
  }
}
```

## Pointing Claude Code or an MCP client at the gateway

To route Claude Code through `agentgateway` (after adding an Anthropic route as shown in [docs/docs/gateway.md](../../docs/docs/gateway.md)):

```bash
export ANTHROPIC_BASE_URL="http://127.0.0.1:3000"
export ANTHROPIC_AUTH_TOKEN="$DEMO_API_KEY"
claude
```

For any Streamable HTTP MCP client, point it at `http://127.0.0.1:3000/mcp` with `Authorization: Bearer $DEMO_API_KEY`. Keep the `extAuthz` cache disabled on routes whose tools require approval so a cached answer cannot reuse one approval across calls.

## Notes

- To inspect approval emails locally instead of using the Web Console, uncomment the Mailpit `mail:` block in `deploy/postgres/config.example.yaml` and start the stack with `scripts/dev-up.sh --mail` (`http://localhost:8025`).
- Set `jnh gateway policies set` with `--mcp-tools '*'` to gate every MCP tool, or match specific destructive tool globs (for example, `delete_*`, `issue_refund`, or `deploy_*`).
