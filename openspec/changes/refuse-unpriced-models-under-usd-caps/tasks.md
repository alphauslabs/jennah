## 1. Pricing

- [x] 1.1 Replace the built-in table with current prices for exact models, with long-prompt prices, and test it
- [x] 1.2 Charge cached input tokens once, and price a span by its requested model when the response model has no price

## 2. Refusal

- [x] 2.1 Refuse unpriced models under a USD budget with `model_unpriced`, and add `gateway.unpricedModels`
- [x] 2.2 Test every budget scope, the setting, and calls without a model

## 3. Documentation

- [x] 3.1 Update the self-hosting guide and the example configuration
