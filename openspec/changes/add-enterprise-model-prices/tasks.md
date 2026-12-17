## 1. API and SDKs (`alphauslabs/jennah-api`)

- [ ] 1.1 Add the price messages and `ListGatewayPrices`, `SetGatewayPrice`, `DeleteGatewayPrice`, and `ResolveGatewayPrice` (design D1, D6), and check `buf lint`, `buf breaking`, and code generation
- [ ] 1.2 Release the SDKs and update `jennah-sdk-go` in `go.mod`

## 2. Storage (`pkg/gatewaystore`)

- [ ] 2.1 Add the prices and price changes tables for PostgreSQL and Spanner, with list, set, delete, and history in one transaction, the 500 price limit, and validation
- [ ] 2.2 Cover both backends in the conformance suite: history content, unchanged sets, limits, concurrent sets, and enterprise isolation

## 3. Pricing (`pkg/gateway`)

- [ ] 3.1 Add `PriceSource` with the lookup order, match order, and cache from D2 and D3
- [ ] 3.2 Use it in `ext_authz` and OTLP ingestion, with the failure behavior from D4 and the new `model_unpriced` message
- [ ] 3.3 Add long-prompt rates to `gateway.modelPricing` and the example configuration

## 4. Service and CLI

- [ ] 4.1 Implement the four RPCs, their permissions, and the entitlement, and clear the price cache on changes
- [ ] 4.2 Add `jnh gateway prices list|set|delete|check|history`, with rates in USD per 1M tokens

## 5. Console and documentation

- [ ] 5.1 Add the model prices panel with add, edit, delete, check, and history, and the link from unpriced models
- [ ] 5.2 Document enterprise prices, the lookup order, and the migration in the self-hosting guide

## 6. Verification

- [ ] 6.1 Run the full Go suite on PostgreSQL and Spanner, the console tests and build, and the docs build
- [ ] 6.2 With a real `agentgateway`: an unpriced model is refused under a USD budget, setting its price allows it, its cost is recorded at that price, and another enterprise is not affected
