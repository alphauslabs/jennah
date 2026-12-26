// Package gateway implements Jennah's Tier 1 agentgateway integration: an
// Envoy v3 external authorization (ext_authz) gRPC server that authenticates
// callers using Jennah JWTs and API keys, evaluates model/MCP-tool RBAC and
// approval policies, enforces per-enterprise request rate limits, injects
// verified x-jennah-* governance headers, scrubs upstream credentials, and
// emits structured audit events.
package gateway

import (
	"fmt"
	"path"
	"strings"

	"github.com/alphauslabs/jennah/pkg/gatewaystore"
)

// Effect is the outcome of a gateway policy rule or default policy.
type Effect string

const (
	EffectAllow Effect = "allow"
	EffectDeny  Effect = "deny"
)

// ParseEffect validates and normalizes an effect string ("allow" or "deny").
func ParseEffect(raw string) (Effect, error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "", string(EffectAllow):
		return EffectAllow, nil
	case string(EffectDeny):
		return EffectDeny, nil
	default:
		return "", fmt.Errorf("unknown gateway policy effect %q (want %q or %q)", raw, EffectAllow, EffectDeny)
	}
}

// FailureMode controls how ext_authz handles transient storage and extension
// policy evaluator errors. The zero value fails closed (FailureModeDeny).
type FailureMode string

const (
	FailureModeDeny  FailureMode = "deny"
	FailureModeAllow FailureMode = "allow"
)

// ParseFailureMode validates and normalizes a failureMode string ("deny" or "allow").
// Empty input resolves to FailureModeDeny.
func ParseFailureMode(raw string) (FailureMode, error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "", string(FailureModeDeny):
		return FailureModeDeny, nil
	case string(FailureModeAllow):
		return FailureModeAllow, nil
	default:
		return "", fmt.Errorf("unknown gateway failureMode %q (want %q or %q)", raw, FailureModeDeny, FailureModeAllow)
	}
}

// IsAllow reports whether m is configured to fail open on transient store and
// extension evaluator errors. The zero value returns false (fail-closed).
func (m FailureMode) IsAllow() bool {
	return m == FailureModeAllow
}

// TelemetryGapAction controls how ext_authz reacts when a gateway token hits
// a rolling OTLP telemetry gap. The zero value warns only (TelemetryGapActionWarn).
type TelemetryGapAction string

const (
	TelemetryGapActionWarn TelemetryGapAction = "warn"
	TelemetryGapActionDeny TelemetryGapAction = "deny"
)

// ParseTelemetryGapAction validates and normalizes a telemetryGapAction string
// ("warn" or "deny"). Empty input resolves to TelemetryGapActionWarn.
func ParseTelemetryGapAction(raw string) (TelemetryGapAction, error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "", string(TelemetryGapActionWarn):
		return TelemetryGapActionWarn, nil
	case string(TelemetryGapActionDeny):
		return TelemetryGapActionDeny, nil
	default:
		return "", fmt.Errorf("unknown gateway telemetryGapAction %q (want %q or %q)", raw, TelemetryGapActionWarn, TelemetryGapActionDeny)
	}
}

// IsDeny reports whether a is configured to refuse new LLM calls when a
// gateway token has prolonged OTLP silence.
func (a TelemetryGapAction) IsDeny() bool {
	return a == TelemetryGapActionDeny
}

// Rule is one ordered governance rule evaluated by PolicySet. A rule matches a
// request when every non-empty matcher slice matches at least one pattern.
// Patterns support '*' wildcards (see GlobMatch).
type Rule struct {
	ID               string
	Effect           Effect
	Description      string
	EnterpriseIDs    []string
	Roles            []string
	KeyIDs           []string
	Models           []string
	MCPTools         []string
	Paths            []string
	RequireApproval  bool
	Approval         gatewaystore.ApprovalTerms
	CaptureDataset   string
	CaptureBodies    bool
	OperatorEnforced bool
}

// PolicyInput is the resolved caller and request context evaluated against a PolicySet.
type PolicyInput struct {
	EnterpriseID string
	UserID       string
	Role         string
	KeyID        string
	ViaAPIKey    bool
	Method       string
	Path         string
	Model        string
	MCPMethod    string
	MCPTool      string
}

// Decision is the result of evaluating a PolicySet against a PolicyInput.
type Decision struct {
	Allowed         bool
	PolicyID        string
	Reason          string
	RequireApproval bool
	Approval        gatewaystore.ApprovalTerms
	CaptureDataset  string
	CaptureBodies   bool
}

// PolicySet evaluates an ordered list of Rules with a fallback DefaultEffect.
// The first matching rule wins.
type PolicySet struct {
	DefaultEffect Effect
	Rules         []Rule
}

// Evaluate runs the static ordered policy rules against in.
func (p PolicySet) Evaluate(in PolicyInput) Decision {
	return p.EvaluateWithDynamic(in, nil)
}

// EvaluateWithDynamic runs ordered governance rules against in with strict
// precedence:
//  1. Operator-enforced static rules (OperatorEnforced == true).
//  2. Enabled enterprise database rules (ordered by priority ASC, policy_id ASC).
//  3. Non-enforced static fallback rules (OperatorEnforced == false).
//  4. DefaultEffect (allow or deny).
func (p PolicySet) EvaluateWithDynamic(in PolicyInput, enterpriseRules []Rule) Decision {
	if dec, matched := evalRules(p.Rules, in, func(r Rule) bool { return r.OperatorEnforced }, "operator-rule"); matched {
		return dec
	}
	if dec, matched := evalRules(enterpriseRules, in, nil, "enterprise-rule"); matched {
		return dec
	}
	if dec, matched := evalRules(p.Rules, in, func(r Rule) bool { return !r.OperatorEnforced }, "rule"); matched {
		return dec
	}
	if p.DefaultEffect == EffectDeny {
		return Decision{
			Allowed:  false,
			PolicyID: "default-deny",
			Reason:   "request did not match any allow policy",
		}
	}
	return Decision{
		Allowed:  true,
		PolicyID: "default-allow",
	}
}

func evalRules(rules []Rule, in PolicyInput, keep func(Rule) bool, prefix string) (Decision, bool) {
	for i, r := range rules {
		if keep != nil && !keep(r) {
			continue
		}
		if !r.matches(in) {
			continue
		}
		id := r.ID
		if id == "" {
			id = fmt.Sprintf("%s-%d", prefix, i+1)
		}
		if r.Effect == EffectDeny {
			return Decision{
				Allowed:  false,
				PolicyID: id,
				Reason:   fmt.Sprintf("denied by gateway policy %q", id),
			}, true
		}
		return Decision{
			Allowed:         true,
			PolicyID:        id,
			RequireApproval: r.RequireApproval,
			Approval:        r.Approval,
			CaptureDataset:  r.CaptureDataset,
			CaptureBodies:   r.CaptureBodies,
		}, true
	}
	return Decision{}, false
}

func (r Rule) matches(in PolicyInput) bool {
	if !matchAny(r.EnterpriseIDs, in.EnterpriseID) {
		return false
	}
	if !matchAny(r.Roles, in.Role) {
		return false
	}
	if !matchAny(r.KeyIDs, in.KeyID) {
		return false
	}
	if !matchAny(r.Models, in.Model) {
		return false
	}
	if !matchAny(r.MCPTools, in.MCPTool) {
		return false
	}
	if !matchAny(r.Paths, in.Path) {
		return false
	}
	return true
}

func matchAny(patterns []string, value string) bool {
	if len(patterns) == 0 {
		return true
	}
	if value == "" {
		return false
	}
	for _, p := range patterns {
		if GlobMatch(p, value) {
			return true
		}
	}
	return false
}

// GlobMatch performs wildcard matching where '*' matches zero or more
// characters (including '/'). It is case-sensitive and allocation-free.
func GlobMatch(pattern, value string) bool {
	if pattern == "*" {
		return true
	}
	if !strings.Contains(pattern, "*") {
		return pattern == value
	}
	// Greedy iterative glob matcher supporting multiple '*' segments across '/'.
	pi, vi := 0, 0
	starIdx, matchIdx := -1, 0
	for vi < len(value) {
		if pi < len(pattern) && pattern[pi] == value[vi] {
			pi++
			vi++
		} else if pi < len(pattern) && pattern[pi] == '*' {
			starIdx = pi
			matchIdx = vi
			pi++
		} else if starIdx != -1 {
			pi = starIdx + 1
			matchIdx++
			vi = matchIdx
		} else {
			return false
		}
	}
	for pi < len(pattern) && pattern[pi] == '*' {
		pi++
	}
	return pi == len(pattern)
}

// pathExcluded reports whether reqPath matches any path prefix or glob in excludes.
func pathExcluded(reqPath string, excludes []string) bool {
	clean := reqPath
	if idx := strings.IndexByte(clean, '?'); idx >= 0 {
		clean = clean[:idx]
	}
	clean = path.Clean("/" + clean)
	for _, ex := range excludes {
		ex = strings.TrimSpace(ex)
		if ex == "" {
			continue
		}
		if strings.Contains(ex, "*") {
			if GlobMatch(ex, clean) {
				return true
			}
			continue
		}
		exClean := path.Clean("/" + ex)
		if clean == exClean || strings.HasPrefix(clean, exClean+"/") {
			return true
		}
	}
	return false
}
