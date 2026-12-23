# Tasks

## 1. MCP surface backend and gateway tool handlers

- [ ] 1.1 Extend `mcpsurface.Backend` in `pkg/mcpsurface/surface.go` with `GetGatewayStatus`, `ListGatewayPolicies`, `ListGatewayTokens`, `ListGatewayBudgets`, `ListGatewayPrices`, `ResolveGatewayPrice`, `GetGatewayUsage`, and `ListGatewayEvents`, and verify `pkg/mcpsurface` compiles once stubs are added.
- [ ] 1.2 Add the 8 tool name constants, "when to call" descriptions ending with `docsurl.Base + "mcp/#<tool_name>"`, and updated `Instructions(cfg)` in `pkg/mcpsurface/descriptions.go`.
- [ ] 1.3 Implement `pkg/mcpsurface/gatewaytools.go` (micro-USD and `$%.4f` formatting helpers, RFC 3339 and `outcome`/`allTime`/`limit`/`top`/`model` validation, and all 8 read-only handlers) and register them unconditionally with `ReadOnlyHint: true` in `Published(cfg)` and `addTools` in `pkg/mcpsurface/surface.go`.
- [ ] 1.4 Extend `fakeBackend` and update `TestToolsArePublishedPerConfiguration`, `TestToolDescriptionsStateWhenToCall`, and `TestNoWriteToolTakesATarget` in `pkg/mcpsurface/surface_test.go`, and add unit tests in `pkg/mcpsurface/tools_test.go` covering all 8 gateway tools (happy paths, `allTime` with `since`/`until` rejection, `top` truncation, `limit` bounds, invalid `outcome` and timestamps, empty `model`, unpriced model resolution, permission denials vs. empty data, and unconfigured storage `FailedPrecondition`). Verify with `go test -v ./pkg/mcpsurface/...`.

## 2. Reach reporting

- [ ] 2.1 Add `Gateway []string` to `ReachOutput` in `pkg/mcpsurface/reachtools.go`, compute effective `gateway.policies:read`, `gateway.budgets:read`, and `gateway.events:read` reach from `WhoAmI` (intersecting enterprise permissions with API key scopes when `who.GetApiKey() != nil`), and append a `Notes` entry naming any missing `gateway.*:read` permissions.
- [ ] 2.2 Update `TestDescribeReachSaysWhatIsAndIsNotAvailable` (and add partial/full gateway reach cases) in `pkg/mcpsurface/tools_test.go`, and verify with `go test -v ./pkg/mcpsurface/... -run TestDescribeReach`.

## 3. Remote proxy wiring and bridge test stubs

- [ ] 3.1 Wire `gatewaypb.NewGatewayServiceClient(conn)` into `mcpBackend` in `jennah-proxy/mcpbackend.go` and implement all 8 gateway read methods using `b.out(ctx)` for per-request bearer forwarding.
- [ ] 3.2 Add the 8 stub methods to `surfaceBackend` in `jnh/subcmds/mcpbridge_test.go` so the bridge tests implement the expanded `mcpsurface.Backend` interface.
- [ ] 3.3 Extend `fakePlatform` in `jennah-proxy/mcphttp_test.go` with `gatewaypb.UnimplementedGatewayServiceServer` and add tests verifying `tools/list` publishes all 8 gateway tools and concurrent `/mcp` requests isolate bearer credentials on `GatewayService` calls. Verify with `go test -v ./jennah-proxy/... ./jnh/subcmds/... -run 'TestMCP|TestBridge'`.

## 4. Web Console Connect via MCP

- [ ] 4.1 Add `MCP_GATEWAY_SCOPES`, optional `gatewayRead: boolean` (default `false`) parsing, scope/label derivation, and `mcpConnectable` support for gateway-only keys in `app/src/lib/mcpconnect.ts`, preserving existing behavior when `gatewayRead` is omitted or `false`.
- [ ] 4.2 Add unit tests in `app/src/lib/mcpconnect.test.ts` covering gateway-only keys, combined memory/dataset/gateway keys, and backward-compatible omission of `gatewayRead`, and verify with `npm --prefix app test -- mcpconnect`.
- [ ] 4.3 Add the unchecked-by-default **Read Agent Gateway** checkbox in `app/src/components/ConnectMcp.tsx` and update the page summary in `app/src/app/mcp/page.tsx` to mention Agent Gateway read access. Verify with `npm --prefix app test -- mcpconnect`.

## 5. Documentation

- [ ] 5.1 Update `docs/docs/mcp.md` to document the 8 Gateway tools in the tool table, required `gateway.*:read` permissions, the **Connect via MCP** gateway toggle, and reference sections matching the `#<tool_name>` anchors used in `pkg/mcpsurface/descriptions.go`. Verify all anchor links match tool constants.

## 6. Integration verification

- [ ] 6.1 Run Go formatting (`goimports` if installed, else `go fmt ./...`), `go test ./pkg/mcpsurface/... ./jennah-proxy/... ./jnh/subcmds/...`, `npm --prefix app test -- mcpconnect`, and `make` from the repository root, confirming all checks and builds pass with zero errors.
