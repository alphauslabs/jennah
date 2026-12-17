package gatewaystore

import (
	"fmt"
	"strings"
	"time"
	"unicode"

	"github.com/alphauslabs/jennah/pkg/approvals"
)

// maxApproverEmailLength is the stored width of an approver's address.
const maxApproverEmailLength = 320

// ApprovalTerms is who a policy asks when it holds a request, and on what terms.
// It is the zero value when the policy names nobody.
type ApprovalTerms struct {
	Approvers []string
	// Quorum is approvals.QuorumAnyOne or approvals.QuorumAll.
	Quorum string
	// TTL covers both deciding and using the approval, from when it was asked for.
	TTL time.Duration
}

// Normalize checks the terms of a policy with the given requireApproval and
// mcpTools, and returns them with clean addresses and the defaults filled in.
func (t ApprovalTerms) Normalize(requireApproval bool, mcpTools []string) (ApprovalTerms, error) {
	fail := func(format string, args ...any) (ApprovalTerms, error) {
		return ApprovalTerms{}, fmt.Errorf("%w: %s", ErrInvalidRule, fmt.Sprintf(format, args...))
	}
	var emails []string
	seen := map[string]bool{}
	for _, raw := range NormalizeStringSlice(t.Approvers) {
		email, err := approvals.NormalizeAllowlist(approvals.AllowlistEmail, raw)
		if err != nil || strings.HasPrefix(email, "@") || len(email) > maxApproverEmailLength || strings.ContainsFunc(email, func(r rune) bool {
			return unicode.IsSpace(r) || unicode.IsControl(r)
		}) {
			return fail("approver %q is not a valid email address", raw)
		}
		if !seen[email] {
			seen[email] = true
			emails = append(emails, email)
		}
	}
	if len(emails) == 0 {
		switch {
		case requireApproval && len(NormalizeStringSlice(mcpTools)) > 0:
			return fail("a policy that requires approval for MCP tools must name approvers")
		case t.Quorum != "" || t.TTL != 0:
			return fail("an approval quorum or lifetime needs approvers")
		}
		return ApprovalTerms{}, nil
	}
	if !requireApproval {
		return fail("approvers need a policy that requires approval")
	}
	if len(emails) > approvals.MaxApprovers {
		return fail("a policy can name at most %d approvers, got %d", approvals.MaxApprovers, len(emails))
	}
	out := ApprovalTerms{Approvers: emails, Quorum: t.Quorum, TTL: t.TTL}
	switch out.Quorum {
	case "":
		out.Quorum = approvals.QuorumAnyOne
	case approvals.QuorumAnyOne, approvals.QuorumAll:
	default:
		return fail("approval quorum must be %s or %s, got %q", approvals.QuorumAnyOne, approvals.QuorumAll, out.Quorum)
	}
	switch {
	case out.TTL == 0:
		out.TTL = approvals.DefaultTTL
	case out.TTL < time.Second || out.TTL > approvals.MaxTTL || out.TTL%time.Second != 0:
		return fail("approval lifetime must be whole seconds, up to 30 days")
	}
	return out, nil
}
