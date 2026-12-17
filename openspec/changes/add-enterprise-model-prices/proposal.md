## Why

Model prices belong to the Jennah server: a built-in table, then `gateway.modelPricing` in the server configuration. Enterprise admins can set USD caps but not prices. In Jennah Cloud, an enterprise with a USD cap cannot use a newly released or private model until Alphaus adds its price and redeploys, and an enterprise with negotiated rates is metered at list price.

## What Changes

- Enterprise admins can set, list, and delete their own model prices, as an exact model name or a `*` pattern, with optional cached-input and long-prompt rates.
- Prices are looked up in the enterprise's own prices first, then the server configuration, then the built-in table. The same lookup serves the `model_unpriced` refusal and cost recording.
- Admins can check which price a model gets, and where it comes from.
- Every price change is recorded with who made it, when, and the old and new rates.
- The `model_unpriced` message tells the caller to ask an enterprise admin, not only the server operator.
- `gateway.modelPricing` accepts long-prompt rates too, because an override without them undercharges long prompts.

## Capabilities

### New Capabilities

None.

### Modified Capabilities

- `gateway-governance`: adds per-enterprise prices, their lookup order, their management RPCs, and their change history.
- `web-console`: adds a model prices panel.

## Impact

- `alphauslabs/jennah-api`: four new RPCs, one new query field, and a new release of the Go, TypeScript, and Python SDKs.
- `alphauslabs/jennah`: `pkg/gatewaystore` (two new tables for PostgreSQL and Spanner), `pkg/gateway`, `pkg/authz`, `pkg/entitlemw`, `jennah/services`, `jennah/app` config, `jnh`, the console, and the self-hosting guide.
- Operators run `jennah migrate` before starting the new version.
- Recorded spend is not recomputed. With no enterprise prices set, nothing changes.
