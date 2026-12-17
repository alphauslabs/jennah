package conformance

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/alphauslabs/jennah/pkg/approvals"
	"github.com/alphauslabs/jennah/pkg/gatewaystore"
)

func testPolicyApproval(t *testing.T, env Env) {
	ctx := context.Background()
	const ent = "ent-approval-terms"
	policy := func(tools []string, terms gatewaystore.ApprovalTerms) gatewaystore.Policy {
		return gatewaystore.Policy{
			EnterpriseID: ent, PolicyID: "refunds", Enabled: true, Effect: gatewaystore.EffectAllow,
			MCPTools: tools, RequireApproval: true, Approval: terms,
		}
	}
	// save stores p and checks that the write and the next read agree on want.
	save := func(name string, p gatewaystore.Policy, want gatewaystore.ApprovalTerms) {
		t.Helper()
		saved, err := env.Store.UpsertPolicy(ctx, p)
		if err != nil {
			t.Fatalf("%s: UpsertPolicy: %v", name, err)
		}
		list, err := env.Store.ListPolicies(ctx, ent)
		if err != nil || len(list) != 1 {
			t.Fatalf("%s: ListPolicies = %d policies, %v", name, len(list), err)
		}
		if !reflect.DeepEqual(saved.Approval, want) || !reflect.DeepEqual(list[0].Approval, want) {
			t.Fatalf("%s: saved %+v, listed %+v, want %+v", name, saved.Approval, list[0].Approval, want)
		}
	}
	refund := []string{"refund:*"}

	save("defaults and clean addresses",
		policy(refund, gatewaystore.ApprovalTerms{Approvers: []string{" Dana@Acme.example ", "dana@acme.example", ""}}),
		gatewaystore.ApprovalTerms{Approvers: []string{"dana@acme.example"}, Quorum: approvals.QuorumAnyOne, TTL: 72 * time.Hour})
	save("every field",
		policy(refund, gatewaystore.ApprovalTerms{Approvers: []string{"lee@acme.example", "dana@acme.example"}, Quorum: approvals.QuorumAll, TTL: 30 * 24 * time.Hour}),
		gatewaystore.ApprovalTerms{Approvers: []string{"lee@acme.example", "dana@acme.example"}, Quorum: approvals.QuorumAll, TTL: 30 * 24 * time.Hour})

	many := make([]string, 26)
	for i := range many {
		many[i] = fmt.Sprintf("a%d@acme.example", i)
	}
	dana := []string{"dana@acme.example"}
	for name, p := range map[string]gatewaystore.Policy{
		"tools without approvers":    policy(refund, gatewaystore.ApprovalTerms{}),
		"tools with blank approvers": policy(refund, gatewaystore.ApprovalTerms{Approvers: []string{" "}}),
		"approvers without approval": func() gatewaystore.Policy {
			p := policy(refund, gatewaystore.ApprovalTerms{Approvers: dana})
			p.RequireApproval = false
			return p
		}(),
		"too many approvers":           policy(refund, gatewaystore.ApprovalTerms{Approvers: many}),
		"not an address":               policy(refund, gatewaystore.ApprovalTerms{Approvers: []string{"dana"}}),
		"address without a name":       policy(refund, gatewaystore.ApprovalTerms{Approvers: []string{"@acme.example"}}),
		"address with a header in it":  policy(refund, gatewaystore.ApprovalTerms{Approvers: []string{"dana@acme.example\r\nBcc: x"}}),
		"address too long":             policy(refund, gatewaystore.ApprovalTerms{Approvers: []string{strings.Repeat("a", 320) + "@acme.example"}}),
		"quorum of a question":         policy(refund, gatewaystore.ApprovalTerms{Approvers: dana, Quorum: approvals.QuorumFirstAnswer}),
		"lifetime over 30 days":        policy(refund, gatewaystore.ApprovalTerms{Approvers: dana, TTL: 30*24*time.Hour + time.Second}),
		"negative lifetime":            policy(refund, gatewaystore.ApprovalTerms{Approvers: dana, TTL: -time.Second}),
		"lifetime of part of a second": policy(refund, gatewaystore.ApprovalTerms{Approvers: dana, TTL: 1500 * time.Millisecond}),
		"quorum without approvers":     policy(nil, gatewaystore.ApprovalTerms{Quorum: approvals.QuorumAll}),
		"lifetime without approvers":   policy(nil, gatewaystore.ApprovalTerms{TTL: time.Hour}),
	} {
		if _, err := env.Store.UpsertPolicy(ctx, p); !errors.Is(err, gatewaystore.ErrInvalidRule) {
			t.Errorf("%s: err = %v, want ErrInvalidRule", name, err)
		}
	}

	// A policy that holds no named tools may leave the approvers out, and saving
	// it without them clears the old ones.
	save("cleared", policy(nil, gatewaystore.ApprovalTerms{}), gatewaystore.ApprovalTerms{})
}
