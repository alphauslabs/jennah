# Tasks

## 1. API and Proto (`alphauslabs/jennah-api`)

- [x] 1.1 Add optional additive field `string actor_id = 11;` to `ListGatewayEventsRequest` in `jennah/gateway/v1/gateway.proto`, and verify proto lint/generation passes cleanly.
- [x] 1.2 Commit, push, and tag `alphauslabs/jennah-api`, wait for `main.yml` (`Publish`) to publish `jennah-sdk-go`, `jennah-sdk-py`, and `jennah-sdk-ts`, and verify the new `ActorId` / `actorId` field is present in the published Go and TypeScript SDKs.
- [x] 1.3 Bump `github.com/alphauslabs/jennah-sdk-go` in `go.mod` and `jennah-sdk-ts` in `app/package.json` in `alphauslabs/jennah`, and verify `go mod tidy` and `npm install` succeed cleanly.

## 2. Gateway Store and Conformance (`alphauslabs/jennah`)

- [x] 2.1 Add `ActorID string` to `gatewaystore.EventFilter` in `pkg/gatewaystore/backend.go` and implement `ActorId` / `actor_id` filtering in Cloud Spanner (`ListEvents` and `ListEventsHot` in `pkg/gatewaystore/store.go`) and PostgreSQL (`ListEvents` in `pkg/gatewaystore/postgres/events.go`) without any DDL changes, and verify both packages compile with `go build ./pkg/gatewaystore/...`.
- [x] 2.2 Extend `testListEvents` in `pkg/gatewaystore/conformance/conformance.go` to cover filtering by `ActorID` (including events with empty `KeyID`) and combining `ActorID` with `Outcome` and `GatewayTokenID`, and verify the conformance suite passes against the available store backends.

## 3. Gateway Service, Read Cache, CLI, and MCP Surface (`alphauslabs/jennah`)

- [x] 3.1 Wire `ActorID: strings.TrimSpace(in.GetActorId())` in `ListGatewayEvents` in `jennah/services/gateway.go` and include `f.ActorID` in `eventsCacheKey` in `jennah/services/gateway_readcache.go`, and verify with new unit tests in `jennah/services/gateway_readcache_test.go` that distinct `ActorID` values and unfiltered queries produce distinct cache keys.
- [x] 3.2 Add `--actor-id` flag forwarding to `jnh gateway events` in `jnh/subcmds/gateway.go` (and optional `actorId` support in `ListGatewayEventsInput` in `pkg/mcpsurface/gatewaytools.go` for parity), and verify with `go test ./jnh/... ./pkg/mcpsurface/...`.

## 4. Console BFF and Lib Helpers (`alphauslabs/jennah/app`)

- [x] 4.1 Add `GET /api/apikeys` in `app/src/app/api/apikeys/route.ts` following the existing BFF auth and error-relay pattern (`401` on missing session token, `403` on forbidden, `502` on upstream failure), returning `{ keys: [{ keyId, label, revokedAt }] }`, and verify with route structural/unit tests.
- [x] 4.2 Forward `actorId` in `app/src/app/api/gateway/events/route.ts` and `backend.listGatewayEvents` in `app/src/lib/backend.ts`, and update `app/src/app/api/gateway/gateway.test.ts` to assert `actorId` forwarding and run `npm test` in `app/`.
- [x] 4.3 Update `callerLabel` in `app/src/lib/gateway.ts` to preserve email-shaped `actorId` values containing `@` without 8-character truncation (keeping 8-character truncation for UUIDs and opaque IDs), add pure helpers `parseCallerFilterValue` and `buildCallerFilterOptions` for composite `key:<keyId>` / `actor:<actorId>` values and two-group (`Observed callers` and `Other API keys`) ordering, and verify with unit tests in `app/src/lib/gateway.test.ts` covering emails, UUIDs, passive OTLP callers, JWT callers, and zero-traffic API keys.

## 5. Console Component (`alphauslabs/jennah/app`)

- [x] 5.1 Update `app/src/components/AgentGateway.tsx` to make `apiKeys` stateful, fetch `GET /api/apikeys` inside `refreshLive` on the `overview` tab with a session-scoped `403` latch that stops further polling on forbidden responses, and verify no `403` loop occurs when the endpoint returns `403`.
- [x] 5.2 Update `app/src/components/AgentGateway.tsx` to maintain a cumulative observed-caller registry seeded from `initialEvents` and `initialUsage?.byKey` and merged on every `events` or `usage` update, render `<optgroup label="Observed callers">` and `<optgroup label="Other API keys">` (omitted when empty), keep the `<select>` visible whenever any observed caller or API key exists, and send `keyId` or `actorId` according to `parseCallerFilterValue` on **Apply**, **Load more**, and live refresh.
- [x] 5.3 Add structural guard tests in `app/src/components/AgentGateway.test.ts` covering `GET /api/apikeys` live refresh and `403` latch, cumulative observed-caller retention, grouped caller `<select>` options, and `actorId` query forwarding, and verify with `npm test` in `app/`.

## 6. Verification and Cross-Repo Release

- [x] 6.1 Run Go formatting (`goimports` or `go fmt ./...`) and `go test ./pkg/gatewaystore/... ./jennah/services/... ./jnh/... ./pkg/mcpsurface/...` in `alphauslabs/jennah`, and verify all tests pass.
- [x] 6.2 Run `npm test` and `npm run build` in `alphauslabs/jennah/app`, and verify the console test suite and production build succeed cleanly.
- [x] 6.3 Push `alphauslabs/jennah`, wait for OSS `default.yml` CI (all seven checks) to pass, cut an OSS release tag via `./scripts/release-tag.sh`, verify it from `jennah-enterprise` via `./scripts/check-oss-ci.sh <tag>`, and bump `go.mod` and `app-overlay/OSS_REF` in `jennah-enterprise`.

## Workflow follow-up

- Archive the `align-recent-traffic-caller-filter` OpenSpec change after implementation and review are complete.
- Verify the archived specs under `openspec/specs/web-console/spec.md` and `openspec/specs/gateway-governance/spec.md`.
