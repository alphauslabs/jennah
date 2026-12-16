# Proposal: Tier 2 Gateway Governance and LLM Proxy Console

## Why

Jennah's Tier 1 `agentgateway` integration (`pkg/gateway` Envoy v3 `ext_authz` on `:8085`) already authenticates callers, evaluates static YAML policies, enforces approval gates, and scrubs upstream headers. Three critical gaps prevent teams from operating it as a production AI governance gateway:

1. **No dynamic control plane:** Policies live in static `config.yaml` and require server restarts to change. There are no per-enterprise or per-API-key token or USD budgets.
2. **No persisted telemetry or dataset capture:** Denied and allowed gateway calls are logged only to `glog` (and optional extension hooks). `agentgateway` token usage, latency, and USD cost are never recorded, and `x-jennah-capture-dataset` is stamped as a header without writing traces into any Jennah Dataset.
3. **Empty Web Console landing page:** The `/` (**LLM proxy**) page in `app/src/app/page.tsx` is a static `"Coming soon"` placeholder, even though it is the first screen every user sees after signing in.

## What Changes

- **Dual-storage gateway store (`pkg/gatewaystore`):** Add `Backend` interface, PostgreSQL 16+ and Cloud Spanner implementations, static tenancy guards, TTL retention sweeps, and a shared conformance suite for enterprise gateway policies, token/USD budgets, budget usage counters, and gateway audit events.
- **Dynamic `ext_authz` policy and budget enforcement (`pkg/gateway`):** Upgrade `ext_authz` to evaluate per-enterprise database policies (with cached lookups and static YAML operator guardrails/fallbacks) and enforce daily and monthly token and USD budgets fail-closed (HTTP `429`, `budget_exceeded`). Record denied `ext_authz` decisions directly as audit events.
- **OTLP/gRPC telemetry ingestion, cost attribution, and `captureDataset`:** Serve `opentelemetry.proto.collector.trace.v1.TraceService` on Jennah's internal gateway gRPC listener to ingest `agentgateway` LLM and MCP spans, compute USD spend from a configurable pricing table, update atomic budget counters, optionally flush immutable JSONL audit batches to S3, and write opt-in captured traces through `pkg/redact.Scrubber` into target Jennah Datasets.
- **Canonical API, RBAC, and CLI:** Add `jennah/gateway/v1` (`GatewayService`) in `jennah-api` and SDKs (`jennah-sdk-go`, `jennah-sdk-ts`, and `jennah-sdk-py`), RBAC permissions (`gateway.policies:{read,manage}`, `gateway.budgets:{read,manage}`, and `gateway.events:read`), grpc-gateway routes in `jennah-proxy`, and `jnh gateway` subcommands.
- **Live Web Console `/` ("LLM proxy") page:** Replace the placeholder in `app/` with gateway status, usage and spend summary, filterable recent traffic log, ordered policy editor, and budget editor, with a clean disabled-state setup card when `gateway.enabled` is false.
- **Local Docker Compose wiring:** Wire `agentgateway` OTLP trace export to `jennah` in `deploy/postgres/agentgateway.example.yaml` so `make dev-up` exercises the full governance and observability loop out of the box.

## Non-Goals

- Replacing `agentgateway` or introducing non-Apache-2.0 gateway components (`agentgateway` remains a stateless Rust data plane).
- Kubernetes CRD, `HTTPRoute`, or `InferencePool` controller reconciliation on EKS (covered by Step D1 and Step D3).
- Building a new regex/ML PII detector inside `pkg/redact` (this change wires the mandatory `pkg/redact.Scrubber` seam on `captureDataset` and defaults body capture to off; supplying a concrete detector remains an explicit separate change).
- Fine-tuning job orchestration or LoRA adapter promotion (Step D3).

## Capabilities

### New Capabilities

- `gateway-governance`: DB-backed enterprise gateway policies, token and USD budgets, OTLP/gRPC telemetry ingestion, opt-in dataset trace capture, optional S3 audit batching, `GatewayService` RPCs, and `jnh gateway` CLI commands.

### Modified Capabilities

- `web-console`: Replace the `/` ("LLM proxy") placeholder with a live governance dashboard (gateway status, usage and spend summary, recent events log, policy editor, and budget controls).

## Impact

- **API / SDKs:** New `jennah/gateway/v1` package in `jennah-api`; minor release bumps for `jennah-sdk-go`, `jennah-sdk-ts`, and `jennah-sdk-py`.
- **Server (`alphauslabs/jennah`):** New `pkg/gatewaystore` (Postgres + Spanner + conformance), `pkg/gateway` OTLP receiver and budget gate, `pkg/authz` gateway permissions, `jennah/services/gateway.go`, `jennah-proxy` gateway registration, `jnh/subcmds/gateway.go`, and `deploy/postgres/` updates.
- **Console (`app/`):** Replace `app/src/app/page.tsx`, add `app/src/app/api/gateway/*` BFF routes, `app/src/components/LlmProxy.tsx`, and unit/structural tests. Hosted Jennah Cloud deployments without `gateway.enabled` show an unconfigured setup state without errors.
