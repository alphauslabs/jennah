# Proposal

## Why

Agent Gateway (LLM and MCP traffic governance, policies, token and USD budgets, model pricing, audit events, usage analytics, and remote gateway tokens) is Jennah's main feature, yet Jennah's MCP surface (`pkg/mcpsurface`) currently exposes only memory, application datasets, approvals, and (in Enterprise) managed agents. Operators and AI hosts connected over `/mcp` or `jnh mcp` cannot inspect gateway health, active rules, budget headroom, spend breakdowns, audit trails, or why a model failed closed as unpriced. All eight gateway read RPCs already exist in `github.com/alphauslabs/jennah-sdk-go` and already use data-plane permissions (`gateway.policies:read`, `gateway.budgets:read`, and `gateway.events:read`) that API keys may hold, while all gateway mutations remain management-class and reject API keys server-side.

## What Changes

- Extend `mcpsurface.Backend` and add 8 always-published, read-only OSS MCP tools in `pkg/mcpsurface/gatewaytools.go` (not Enterprise-gated and requiring no new URL query parameter, matching existing read tools):
  - `get_gateway_status`
  - `list_gateway_policies`
  - `list_gateway_tokens`
  - `list_gateway_budgets`
  - `list_gateway_prices`
  - `resolve_gateway_price`
  - `get_gateway_usage`
  - `list_gateway_events`
- Extend `describe_reach` (`ReachOutput.Gateway` and actionable `Notes` for missing `gateway.*:read` permissions) and update server `Instructions` and tool descriptions in `pkg/mcpsurface/descriptions.go`.
- Wire `gatewaypb.GatewayServiceClient` into `jennah-proxy/mcpbackend.go` using per-request bearer forwarding. Because `jnh mcp` relays stdio to `/mcp`, local stdio hosts receive all 8 tools with no `jnh` release required.
- Add an opt-in **Read Agent Gateway** checkbox (`gatewayRead: boolean`, defaulting to `false`) to the Web Console's **Connect via MCP** flow (`app/src/lib/mcpconnect.ts`, `app/src/components/ConnectMcp.tsx`, and `app/src/app/mcp/page.tsx`) that grants `gateway.policies:read`, `gateway.budgets:read`, and `gateway.events:read`, and permits minting a gateway-only MCP API key without requiring memory or dataset selectors.
- Document the Gateway MCP tool group, required permissions, **Connect via MCP** gateway toggle, and `#<tool_name>` reference sections in `docs/docs/mcp.md`.

## Capabilities

### New Capabilities

- `gateway-mcp-reads`: Read-only MCP tools for inspecting Agent Gateway status, policies, remote gateway token metadata, budgets, model prices, usage analytics, and audit events, plus reach reporting and least-privilege MCP key setup.

### Modified Capabilities

<!-- None. Existing gateway-governance and web-console specs are unchanged. -->

## Impact

- **MCP surface (`pkg/mcpsurface/`):** `surface.go`, `gatewaytools.go` (new), `reachtools.go`, `descriptions.go`, `surface_test.go`, and `tools_test.go`.
- **Proxy and CLI tests:** `jennah-proxy/mcpbackend.go`, `jennah-proxy/mcphttp_test.go`, and `jnh/subcmds/mcpbridge_test.go` (`surfaceBackend` stub methods).
- **Web Console (`app/`):** `app/src/lib/mcpconnect.ts`, `app/src/lib/mcpconnect.test.ts`, `app/src/components/ConnectMcp.tsx`, and `app/src/app/mcp/page.tsx`.
- **Documentation:** `docs/docs/mcp.md`.
- **Dependencies and compatibility:** Zero backend RPC, protobuf, DDL, SDK, or wire-format changes. All 8 read RPCs already exist in `github.com/alphauslabs/jennah-sdk-go`. Coordinate with the open `improve-jnh-observability-and-workflows` change (`jnh mcp connect`), which can later add an additive `--gateway` flag mirroring `gatewayRead`.
