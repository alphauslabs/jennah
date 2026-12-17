package services

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"

	approvalpb "github.com/alphauslabs/jennah-sdk-go/jennah/approval/v1"
	gatewaypb "github.com/alphauslabs/jennah-sdk-go/jennah/gateway/v1"
	"github.com/alphauslabs/jennah/jennah/app"
	"github.com/alphauslabs/jennah/pkg/approvals"
	"github.com/alphauslabs/jennah/pkg/authctx"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// addressBook answers IsAddressable for one enterprise. Any other call panics.
type addressBook struct {
	approvals.Backend
	enterpriseID string
	external     map[string]bool // address to whether it is outside the enterprise
	err          error
}

func (b *addressBook) IsAddressable(_ context.Context, enterpriseID, email string) (bool, bool, error) {
	external, ok := b.external[email]
	return ok && enterpriseID == b.enterpriseID, ok && external, b.err
}

func TestUpsertGatewayPolicyApprovers(t *testing.T) {
	const member, guest = "dana@acme.example", "auditor@partner.example"
	book := &addressBook{enterpriseID: "ent-1", external: map[string]bool{member: false, guest: true}}
	st := newFakeGatewayStore()
	svc := NewGateway(context.Background(), &app.Data{GatewayStore: st, ApprovalStore: book})

	admin := &authctx.Identity{UserID: "u-admin", EnterpriseID: "ent-1"}
	trial := authctx.With(trialTierCtx(t), admin)
	open := authctx.With(context.Background(), admin)
	request := func(approvers ...string) *gatewaypb.UpsertGatewayPolicyRequest {
		return &gatewaypb.UpsertGatewayPolicyRequest{
			PolicyId: "refunds", Enabled: true, Effect: gatewaypb.GatewayEffect_GATEWAY_EFFECT_ALLOW,
			McpTools: []string{"refund:*"}, RequireApproval: true, Approvers: approvers,
		}
	}

	resp, err := svc.UpsertGatewayPolicy(trial, request(" Dana@Acme.example"))
	if err != nil {
		t.Fatalf("a member: %v", err)
	}
	list, err := svc.ListGatewayPolicies(trial, &gatewaypb.ListGatewayPoliciesRequest{})
	if err != nil || len(list.GetPolicies()) != 1 {
		t.Fatalf("ListGatewayPolicies = %v, %v", list, err)
	}
	for _, p := range []*gatewaypb.GatewayPolicy{resp.GetPolicy(), list.GetPolicies()[0]} {
		if !slices.Equal(p.GetApprovers(), []string{member}) || p.GetApprovalTtlSeconds() != 72*3600 ||
			p.GetApprovalQuorum() != gatewaypb.GatewayApprovalQuorum_GATEWAY_APPROVAL_QUORUM_ANY_ONE {
			t.Fatalf("unexpected terms: %v", p)
		}
	}

	all := request(member, guest)
	all.ApprovalQuorum = gatewaypb.GatewayApprovalQuorum_GATEWAY_APPROVAL_QUORUM_ALL
	all.ApprovalTtlSeconds = 600
	resp, err = svc.UpsertGatewayPolicy(open, all)
	if err != nil {
		t.Fatalf("an allowlisted address: %v", err)
	}
	if p := resp.GetPolicy(); p.GetApprovalTtlSeconds() != 600 || p.GetApprovalQuorum() != gatewaypb.GatewayApprovalQuorum_GATEWAY_APPROVAL_QUORUM_ALL {
		t.Fatalf("unexpected terms: %v", p)
	}

	unknownQuorum := request(member)
	unknownQuorum.ApprovalQuorum = 99
	tooLong := request(member)
	tooLong.ApprovalTtlSeconds = 30*24*3600 + 1
	for _, tc := range []struct {
		name string
		ctx  context.Context
		in   *gatewaypb.UpsertGatewayPolicyRequest
		code codes.Code
		text string
	}{
		{"no approvers", open, request(), codes.InvalidArgument, "approvers"},
		{"unknown address", open, request(member, "stranger@acme.example"), codes.FailedPrecondition, "stranger@acme.example"},
		{"plan without external approvers", trial, request(member, guest), codes.PermissionDenied, guest},
		{"unknown quorum", open, unknownQuorum, codes.InvalidArgument, "quorum"},
		{"lifetime over the limit", open, tooLong, codes.InvalidArgument, "30 days"},
	} {
		_, err := svc.UpsertGatewayPolicy(tc.ctx, tc.in)
		if status.Code(err) != tc.code || !strings.Contains(err.Error(), tc.text) {
			t.Errorf("%s: err = %v, want %v naming %q", tc.name, err, tc.code, tc.text)
		}
	}

	book.err = errors.New("dsn=secret")
	if _, err := svc.UpsertGatewayPolicy(open, request(member)); status.Code(err) != codes.Internal || strings.Contains(err.Error(), "secret") {
		t.Errorf("store failure: err = %v", err)
	}
	noStore := NewGateway(context.Background(), &app.Data{GatewayStore: st})
	if _, err := noStore.UpsertGatewayPolicy(open, request(member)); status.Code(err) != codes.FailedPrecondition {
		t.Errorf("without an approvals store: err = %v", err)
	}
	if got := st.policies["ent-1"]["refunds"].Approval.Approvers; !slices.Equal(got, []string{member, guest}) {
		t.Errorf("a refused write changed the stored policy: %v", got)
	}
}

func TestGatewayOperatorPolicyShowsApprovers(t *testing.T) {
	svc := NewGateway(context.Background(), &app.Data{GatewayStore: newFakeGatewayStore(), Config: app.Config{Gateway: &app.GatewayConfig{
		Enabled: true,
		Policies: []app.GatewayPolicyConfig{{
			ID: "refunds", MCPTools: []string{"refund:*"}, RequireApproval: true, OperatorEnforced: true,
			Approvers: []string{"Dana@acme.example"}, ApprovalQuorum: "all", ApprovalTTL: "1h",
		}},
	}}})
	ctx := authctx.With(context.Background(), &authctx.Identity{UserID: "u", EnterpriseID: "ent-1"})
	resp, err := svc.GetGatewayStatus(ctx, &gatewaypb.GetGatewayStatusRequest{})
	if err != nil || len(resp.GetOperatorPolicies()) != 1 {
		t.Fatalf("GetGatewayStatus = %v, %v", resp, err)
	}
	if p := resp.GetOperatorPolicies()[0]; !slices.Equal(p.GetApprovers(), []string{"dana@acme.example"}) || p.GetApprovalTtlSeconds() != 3600 ||
		p.GetApprovalQuorum() != gatewaypb.GatewayApprovalQuorum_GATEWAY_APPROVAL_QUORUM_ALL {
		t.Fatalf("unexpected terms: %v", p)
	}
}

func TestCreateApprovalRefusesGatewayRequestKey(t *testing.T) {
	svc := &approvalService{appdata: &app.Data{ApprovalStore: approvals.New(nil)}}
	ctx := authctx.With(context.Background(), &authctx.Identity{UserID: "u", EnterpriseID: "ent-1", ViaAPIKey: true, APIKeyID: "k"})
	_, err := svc.CreateApproval(ctx, &approvalpb.CreateApprovalRequest{
		RequestKey: approvals.GatewayRequestKeyPrefix + "x", Title: "Ship?", Quorum: approvalpb.Quorum_QUORUM_ANY_ONE,
		Approvers: []*approvalpb.ApproverSpec{{Email: "dana@acme.example"}},
	})
	if status.Code(err) != codes.InvalidArgument || !strings.Contains(err.Error(), approvals.GatewayRequestKeyPrefix) {
		t.Fatalf("err = %v, want InvalidArgument naming the prefix", err)
	}
}
