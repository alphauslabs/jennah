## Context

`PricingTable` is built once at startup from the server configuration and the built-in table. `ext_authz` uses it to refuse unpriced models under a USD budget, and OTLP ingestion uses it to record cost. Both run in the same process and neither looks at the enterprise.

## Goals / Non-Goals

**Goals:** prices an enterprise controls, one lookup for refusal and cost, and a record of changes.

**Non-Goals:** percentage discounts across a provider, prices with a start date, cache write, audio, or fast mode rates, prices per API key or per gateway, recomputing past spend, and a change history for budgets and policies.

## Decisions

### D1: The pattern is the key
`(enterprise_id, pattern)` identifies a price, stored in lowercase. Patterns contain `*` and `/`, so they travel in the body or query string and never in the URL path:
- `GET /v1/gateway/prices` (`ListGatewayPrices`)
- `PUT /v1/gateway/prices` (`SetGatewayPrice`)
- `DELETE /v1/gateway/prices?pattern=` (`DeleteGatewayPrice`)
- `GET /v1/gateway/prices:resolve?model=` (`ResolveGatewayPrice`)
- `GET /v1/gateway/prices?include_history=true` returns the newest 100 changes with the list.

A separate price ID, as budgets have, would allow two entries for one pattern and an undefined winner.

### D2: Exact name, then the dated name, then the longest pattern
The server configuration uses list order, but stored prices have none. The most literal characters wins, and ties go to alphabetical order, so the result never depends on storage order.

Providers often answer a request for `gpt-5.5` as `gpt-5.5-2026-04-23`. The built-in table lists dated versions, so without the middle step a negotiated price would lose to the list price. The same step applies to exact names in `gateway.modelPricing`.

### D3: One shared price source with its own cache
A `PriceSource` in `pkg/gateway` holds each enterprise's prices for `policyCacheTTL` and is used by both `Server` and `OTLPReceiver`. It is separate from the policy and budget snapshot, because every recorded span clears that snapshot. Setting or deleting a price clears it on the node that handled the call, and other nodes follow within the cache lifetime.

### D4: No fallback to server prices on a read failure
Recorded cost is permanent, so a wrong price is worse than a rejected span. `ext_authz` already fails closed with HTTP `503` when it cannot read policies, and does the same here, but only for a caller under a USD budget, where the price matters.

### D5: Existing permissions and entitlement
Whoever can raise or delete a USD cap can already undo it, so `gateway.budgets:manage` gives them no new power over spend. Setting needs `GatewayGovernance`. Listing, resolving, and deleting do not, so a downgraded enterprise can clean up.

### D6: Input and output are required, and zero means free
The rates are `optional` in the API so that a missing one is an error and not a free model. A cached rate that is not set uses the input rate, as in the built-in table. Long-prompt rates are set together with their threshold. An override without them charges one rate at every length, and `ResolveGatewayPrice` shows that.

### D7: History is a second, append-only table
`gateway_price_changes` is written in the same transaction. Keeping only the history and deriving current prices from it would save a table, but would make the cached read grow with every change.

## Risks / Trade-offs

- **[Risk] An admin sets a price too low and weakens their own cap** -> Accepted, as in D5, and visible in the history.
- **[Risk] An enterprise price hides a later correction of the built-in table** -> Checking a model in the console or with `jnh` shows the server's price that the enterprise price replaces.
- **[Risk] Resolving a price shows tenants the operator's configured rates** -> They can already work these out from their recorded spend.

## Migration Plan

Run `jennah migrate`, then start the new version. The old version ignores the new tables, so rolling back is safe, but spend is then recorded at server prices. In Jennah Cloud this joins the gateway tables that must be created before the gateway is turned on.
