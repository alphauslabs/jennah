## MODIFIED Requirements

### Requirement: Enterprise gateway policies are stored per enterprise and evaluated in priority order
The platform SHALL persist ordered gateway policies scoped to an enterprise across both PostgreSQL and Cloud Spanner storage backends. When `ext_authz` evaluates an authenticated request, it SHALL apply operator-enforced static YAML rules first, then enabled enterprise database rules ordered by `priority ASC, policy_id ASC`, then non-enforced static YAML fallback rules, and finally the configured default effect.

#### Scenario: Enterprise deny rule overrides default allow
- **WHEN** an enterprise configures an enabled `deny` policy at priority `10` matching model glob `*opus*` while `gateway.defaultEffect` is `allow`
- **THEN** `ext_authz` rejects requests for `anthropic.claude-opus-4` with HTTP `403` and `policy_denied`, and allows requests for `anthropic.claude-sonnet-4`

#### Scenario: Operator-enforced guardrail cannot be bypassed by an enterprise rule
- **WHEN** the deployment configures an operator-enforced static `deny` rule for path `/v1/admin/*` and an enterprise creates a priority `1` `allow` rule for `*`
- **THEN** `ext_authz` denies requests to `/v1/admin/reset` under the operator-enforced rule

#### Scenario: Database failure fails closed
- **WHEN** `GatewayStore` is configured, `gateway.failureMode` is unset or `"deny"`, and a cache-miss policy lookup returns a storage error
- **THEN** `ext_authz` denies the request with HTTP `503` rather than allowing traffic without policy evaluation

## ADDED Requirements

### Requirement: Operators can configure control-plane gateway failure mode
The platform SHALL support `gateway.failureMode` in server configuration, accepting `"deny"` (default when omitted or empty) or `"allow"` (case-insensitive after trimming whitespace). Any other value SHALL fail startup with an error naming `gateway.failureMode`.

When `gateway.failureMode` is `"deny"`, storage errors during enterprise policy and budget lookup, plan grace lookup, or model price lookup SHALL deny the request with HTTP `503` (`gateway_store_unavailable`), and operational errors from an extension policy evaluator SHALL deny the request with HTTP `403`.

When `gateway.failureMode` is `"allow"`:
- Storage errors during enterprise policy and budget lookup, plan grace lookup, or model price lookup SHALL log a warning and allow evaluation to continue without returning HTTP `503`, recording `reason = "fail_open_store_unavailable"` on the emitted allow audit event when the request is admitted.
- Operational errors from an extension policy evaluator SHALL log a warning and allow evaluation to continue, recording `reason = "fail_open_extension_error"` on the emitted allow audit event when the request is admitted. Explicit denials returned by the extension policy evaluator without an error SHALL still deny the request with HTTP `403`.
- Static YAML policies (including operator-enforced guardrails and `gateway.defaultEffect`), auth-header stripping, gateway authentication, caller authentication, cross-enterprise isolation (`enterprise_mismatch`), rate limits, malformed-request rejections, and `requireApproval` hold checks (returning HTTP `503` on approval store failures) SHALL remain enforced and fail-closed regardless of `gateway.failureMode`.
- Default `agentgateway.yaml` deployment templates and console setup snippets SHALL remain `failureMode: deny`.

#### Scenario: Default or explicit deny fails closed on store error
- **WHEN** `gateway.failureMode` is unset or `"deny"` and a policy, budget, plan grace, or model price lookup returns a storage error
- **THEN** `ext_authz` rejects the request with HTTP `503` and `gateway_store_unavailable`

#### Scenario: Invalid failureMode fails startup
- **WHEN** `gateway.failureMode` is set to `"maybe"`
- **THEN** the server refuses to start with an error naming `gateway.failureMode`

#### Scenario: Allow mode admits request on policy or budget store error and strips credentials
- **WHEN** `gateway.failureMode` is `"allow"`, `gateway.defaultEffect` is `"allow"`, and a cache-miss policy or budget lookup returns a storage error
- **THEN** `ext_authz` allows the request, strips the caller's Jennah credential according to `gateway.stripAuthHeaders`, logs a warning, and emits an allow audit event with reason `"fail_open_store_unavailable"`

#### Scenario: Allow mode still enforces static YAML guardrails and default effect
- **WHEN** `gateway.failureMode` is `"allow"`, a policy store lookup returns a storage error, and either an operator-enforced static YAML deny rule matches or `gateway.defaultEffect` is `"deny"` with no matching allow rule
- **THEN** `ext_authz` rejects the request with HTTP `403` and `policy_denied`

#### Scenario: Allow mode degrades plan, pricing, and extension errors while honoring explicit extension denials
- **WHEN** `gateway.failureMode` is `"allow"` and a plan grace lookup or model price lookup returns a storage error, or an extension policy evaluator returns an error
- **THEN** `ext_authz` logs a warning, continues evaluation, and emits `"fail_open_store_unavailable"` (for store errors) or `"fail_open_extension_error"` (for extension errors) on the emitted allow audit event, while an explicit extension denial with no error still rejects with HTTP `403`

#### Scenario: Allow mode keeps approval holds, auth, isolation, and rate limits fail-closed
- **WHEN** `gateway.failureMode` is `"allow"` and either caller authentication fails, the caller belongs to another enterprise, the enterprise rate limit is exceeded, or an approval store lookup fails for a request matching a `requireApproval` rule
- **THEN** `ext_authz` still rejects the request with HTTP `401`, HTTP `403` (`enterprise_mismatch`), HTTP `429` (`rate_limited`), or HTTP `503` (`gateway_store_unavailable`) respectively
