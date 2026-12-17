## Context

`ext_authz` decides before the call, and OTLP records cost after it. A USD budget can only stop models whose cost is recorded, so both sides must use the same price table.

## Goals / Non-Goals

**Goals:** a USD cap that limits every model it covers, current prices, and correct cached token cost.

**Non-Goals:** prompt cache write rates, batch, priority, or fast mode rates, audio rates, per-region prices beyond Bedrock's regional premium, and fetching prices at run time.

## Decisions

- **D1: Refuse only under a USD budget.** Without one, no promise is broken, so nothing changes. Token caps count every model and do not trigger the refusal.
- **D2: Refuse by default, with an operator setting.** A cap that does not limit spend is worse than a clear error. The setting is server-wide because prices are too.
- **D3: HTTP `403`, not `429`.** Retrying or waiting for the next window does not help.
- **D4: Exact model names in the built-in table.** A family pattern such as `*claude-opus-4*` gave Opus 4.5 and later three times their price. Operators can still use globs.
- **D5: Cached tokens are part of input tokens.** This is the OpenTelemetry GenAI definition, and agentgateway reports it for every provider. When a sender reports more cached than input tokens, the two are counted separately.
- **D6: Prices err on the high side when the model name does not decide them.** Bedrock names without `global.` take the regional price. Gemini 3.6, 3.7, and 3.8 Flash use the price that starts on 2027-01-01, twice the introductory one.

## Risks / Trade-offs

- List prices go stale. The table states its sources and date, and operators can override any entry.
- Non-global Vertex endpoints, cache writes, audio, and fast mode cost more than recorded, so a USD cap can be passed by that difference.
