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

// Rule is one ordered governance rule evaluated by PolicySet. A rule matches a
// request when every non-empty matcher slice matches at least one pattern.
// Patterns support '*' wildcards (see GlobMatch).
type Rule struct {
	ID              string
	Effect          Effect
	EnterpriseIDs   []string
	Roles           []string
	KeyIDs          []string
	Models          []string
	MCPTools        []string
	Paths           []string
	RequireApproval bool
	CaptureDataset  string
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
	CaptureDataset  string
}

// PolicySet evaluates an ordered list of Rules with a fallback DefaultEffect.
// The first matching rule wins.
type PolicySet struct {
	DefaultEffect Effect
	Rules         []Rule
}

// Evaluate runs the ordered policy rules against in. The first matching rule
// determines the decision; if none match, DefaultEffect applies (default allow).
func (p PolicySet) Evaluate(in PolicyInput) Decision {
	for i, r := range p.Rules {
		if !r.matches(in) {
			continue
		}
		id := r.ID
		if id == "" {
			id = fmt.Sprintf("rule-%d", i+1)
		}
		if r.Effect == EffectDeny {
			return Decision{
				Allowed:  false,
				PolicyID: id,
				Reason:   fmt.Sprintf("denied by gateway policy %q", id),
			}
		}
		return Decision{
			Allowed:         true,
			PolicyID:        id,
			RequireApproval: r.RequireApproval,
			CaptureDataset:  r.CaptureDataset,
		}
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
