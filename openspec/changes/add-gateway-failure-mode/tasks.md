# Tasks

## 1. Gateway Failure Mode Support (`pkg/gateway`)

- [ ] 1.1 Define `type FailureMode string` (`FailureModeDeny = "deny"`, `FailureModeAllow = "allow"`), `ParseFailureMode(raw string) (FailureMode, error)`, and `(m FailureMode) IsAllow() bool` in `pkg/gateway`, and add `FailureMode` to `gateway.Config` in `pkg/gateway/extauthz.go`. Verify with unit tests confirming `""` and `"deny"` resolve to `FailureModeDeny`, `"allow"` (trimmed, case-insensitive) resolves to `FailureModeAllow`, invalid strings return an error, and the zero value returns `IsAllow() == false`.
- [ ] 1.2 Update `Server.Check` in `pkg/gateway/extauthz.go` to track the first `failOpenReason` and, when `s.cfg.FailureMode.IsAllow()`, log a warning and continue on errors from `planStopped`, `loadEnterpriseSnapshot`, `Extensions.EvaluatePolicy` (`extErr != nil`), and `checkPriced`, passing `failOpenReason` (`"fail_open_store_unavailable"` or `"fail_open_extension_error"`) to `s.emitAudit` on final allow. Keep auth, cross-enterprise checks, rate limits, request-extraction validation, static YAML guardrails, `defaultEffect`, explicit extension denials (`extErr == nil && !extDec.Allowed`), `stripAuthHeaders`, and `checkApproval` fail-closed. Add unit tests in `pkg/gateway/extauthz_dynamic_test.go`, `pkg/gateway/plan_test.go`, `pkg/gateway/pricing_test.go`, and `pkg/gateway/hold_test.go` covering both `"deny"` and `"allow"` paths and run `go test -count=1 ./pkg/gateway/...`.

## 2. Server Configuration Wiring (`jennah/app` and `jennah/subcmds`)

- [ ] 2.1 Add `FailureMode string` (`yaml:"failureMode"`) to `GatewayConfig` and `FailureMode gateway.FailureMode` to `ResolvedGatewayConfig` in `jennah/app/config.go`, validate via `gateway.ParseFailureMode` in `ResolveGateway` (wrapping errors with `gateway.failureMode`), and wire `FailureMode: gwCfg.FailureMode` into `gateway.NewServer` in `jennah/subcmds/run.go`. Verify by adding `TestResolveGatewayFailureMode` in `jennah/app/gateway_config_test.go` (unset, `"deny"`, `"allow"`, mixed case with whitespace, and invalid value naming `gateway.failureMode`) and running `go test -count=1 ./jennah/app/...`.

## 3. Example Config and Documentation

- [ ] 3.1 Add a commented `failureMode: "deny"` entry with concise explanation to `deploy/postgres/config.example.yaml`, and document the control-plane `gateway.failureMode` option alongside the data-plane `agentgateway.yaml` `failureMode: deny` guidance in `docs/docs/gateway.md` and `docs/docs/self-hosting.md` (keeping all `agentgateway.yaml` templates and snippets at `failureMode: deny`). Verify with `mkdocs build -f docs/mkdocs.yml -d /tmp/docs-site --strict`.

## 4. Integration Verification

- [ ] 4.1 Format modified Go files with `goimports` (or `go fmt ./...` if `goimports` is unavailable), run `make` from the `jennah` repo root, and confirm `go test -p 1 -count=1 ./pkg/gateway/... ./jennah/app/... ./jennah/services/...` exits `0`.

## Workflow follow-up

- Archive the change once implemented and reviewed, syncing delta specs into `openspec/specs/gateway-governance/spec.md`.
- Note the new `gateway.failureMode` option in the release notes without changing existing default behavior.
