## ADDED Requirements

### Requirement: Enterprise prices are looked up before server prices
Jennah SHALL look up a model's price in the enterprise's own prices, then `gateway.modelPricing`, then the built-in table, and use the first match. Within the enterprise's prices, an exact name SHALL win, then the same name without a release date, then the pattern with the most literal characters. The `model_unpriced` refusal and cost recording SHALL use the same lookup.

#### Scenario: Negotiated rate replaces a list price
- **WHEN** an enterprise sets its own price for `gpt-6.2-sol` and a span reports usage of that model
- **THEN** the event's `usd_micros` is computed from the enterprise's price

#### Scenario: Enterprise price makes a new model usable under a USD budget
- **WHEN** an enterprise with a USD budget sets a price for a model that no server price matches
- **THEN** `ext_authz` stops refusing that model with `model_unpriced` within the policy cache lifetime on every node

#### Scenario: Exact name wins over a pattern
- **WHEN** an enterprise has prices for `gemini-*` and `gemini-4-neon`
- **THEN** usage of `gemini-4-neon` takes the second price

#### Scenario: Provider answers with a dated model name
- **WHEN** an enterprise sets a price for `gpt-5.5` and a span reports usage of `gpt-5.5-2026-04-23`
- **THEN** usage takes the enterprise's price and not the list price

#### Scenario: Prices do not cross enterprises
- **WHEN** enterprise `ent-a` sets a price for `my-model` and enterprise `ent-b` does not
- **THEN** usage of `my-model` in `ent-b` is `unpriced`

#### Scenario: Prices cannot be read
- **WHEN** the enterprise's prices cannot be loaded while recording a span
- **THEN** the span is rejected like any other storage failure, and no cost is recorded from a server price

### Requirement: Admins manage enterprise prices
The platform SHALL let callers list prices with `gateway.budgets:read`, and set or delete them with `gateway.budgets:manage`, which API keys never hold. Setting a price SHALL require `GatewayGovernance`. It SHALL require input and output rates, accept zero for a free model, and reject negative rates, rates above `1000000000` micro-USD per 1M tokens, and patterns without a letter or digit. An enterprise SHALL hold at most `500` prices.

#### Scenario: Missing output rate
- **WHEN** an admin sets a price with an input rate and no output rate
- **THEN** the call fails with `InvalidArgument` and stores nothing

#### Scenario: API key cannot change prices
- **WHEN** a caller with a `jennah_sk_` API key sets or deletes a price
- **THEN** the call fails with `PermissionDenied`

#### Scenario: A pattern that matches everything
- **WHEN** an admin sets a price for `*`
- **THEN** the call fails with `InvalidArgument`, because it would replace every built-in price

### Requirement: Admins can see which price a model gets
The platform SHALL return, for a model name and the caller's enterprise, the matching pattern, its rates, and whether it came from the enterprise, the server configuration, or the built-in table, or that no price matches.

#### Scenario: Model with a built-in price
- **WHEN** an admin checks `claude-opus-5-5` and neither the enterprise nor the server configuration prices it
- **THEN** the response has the built-in rates and names the built-in table as the source

#### Scenario: Model with no price
- **WHEN** an admin checks a model that nothing matches
- **THEN** the response says the model has no price

### Requirement: Price changes are recorded
Every set or delete of an enterprise price SHALL add one history entry, in the same transaction, with the actor, the time, and the rates before and after. Entries SHALL NOT be changed or removed through the API.

#### Scenario: Price is lowered
- **WHEN** an admin lowers the price of `gpt-6.2-sol`
- **THEN** the history shows who changed it, when, and both the old and the new rates

#### Scenario: Price is set to the value it already has
- **WHEN** an admin sets a price to its current rates
- **THEN** no history entry is added
