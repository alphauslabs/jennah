## Why

A model with no price counts as $0, so a USD cap never stops it. The built-in table had no Gemini, no Claude 5, and no OpenAI models newer than GPT-4.1, so a USD cap silently did nothing for most current traffic. It also charged cached input tokens twice: agentgateway's input count already includes them.

## What Changes

- **BREAKING** When an enabled USD budget covers the caller, `ext_authz` refuses a model that has no price with HTTP `403` (`model_unpriced`). `gateway.unpricedModels: "allow"` restores the old behavior.
- The built-in table carries current Claude, OpenAI, Gemini, and Amazon Nova list prices, including Bedrock's regional prices and long-prompt prices. It names exact models, so a new model is unpriced instead of taking an older model's price.
- Cached input tokens are charged once, at the cached rate, or at the input rate when no cached rate is known.
- A span whose response model has no price is priced by its requested model.

## Capabilities

### New Capabilities

None.

### Modified Capabilities

- `gateway-governance`: refuses unpriced models under a USD budget, and defines how cached, long-prompt, and renamed-model usage is priced.

## Impact

- `pkg/gateway` (pricing, ext_authz, OTLP), `jennah/app` config, `deploy/postgres/config.example.yaml`, and the self-hosting guide.
- Self-hosted installs with USD budgets: calls to unpriced models start to fail with `403` after the upgrade until an operator adds a price or sets `unpricedModels: "allow"`. This needs a release note.
- No database or API change. Recorded spend is not recomputed.
