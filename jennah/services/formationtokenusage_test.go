package services

import (
	"context"
	"testing"
	"time"

	"cloud.google.com/go/spanner"
	billingpb "github.com/alphauslabs/jennah-sdk-go/jennah/billing/v1"
	"github.com/alphauslabs/jennah/pkg/authctx"
	"github.com/alphauslabs/jennah/pkg/authorizemw"
	"github.com/alphauslabs/jennah/pkg/authz"
	"github.com/google/uuid"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// add-formation-token-usage-cli: GetFormationTokenUsage through the REAL
// authorization interceptor, over rows in AgentFormationTokens on the emulator.
// The billing service is built with no billing store or adapter, which is a
// deployment with no billing integration configured: every case here is also the
// "answers without a billing provider" scenario.

// grantResolver answers every user principal with one fixed grant.
type grantResolver struct{ g authz.Grant }

func (r grantResolver) ResolveForUser(context.Context, string, string) (authz.Grant, error) {
	return r.g, nil
}

type usageFixture struct {
	svc   *billingService
	entID string
	now   time.Time
}

func newUsageFixture(t *testing.T) *usageFixture {
	t.Helper()
	ctx := context.Background()
	agentSvc, db := newAgentServiceForKind(t, ctx)
	fx := &usageFixture{
		svc:   &billingService{ctx: ctx, appdata: agentSvc.appdata},
		entID: uuid.NewString(),
		now:   time.Now(),
	}
	sc, err := spanner.NewClient(ctx, db)
	if err != nil {
		t.Fatal(err)
	}
	defer sc.Close()
	var ms []*spanner.Mutation
	for i, r := range []struct {
		scope, model, kind, caller string
		ago                        time.Duration
		in, out                    int64
	}{
		{"bot-a", "m1", "user", "u1", 3 * time.Hour, 100, 10},
		{"bot-a", "m2", "api_key", "k1", 2 * time.Hour, 200, 20},
		{"bot-b", "m1", "api_key", "k1", 1 * time.Hour, 300, 30},
	} {
		ms = append(ms, spanner.Insert("AgentFormationTokens",
			[]string{"EnterpriseId", "CreatedAt", "FormationId", "ScopeId", "Region", "Model",
				"CallerKind", "CallerId", "InputTokens", "OutputTokens"},
			[]any{fx.entID, fx.now.Add(-r.ago), uuid.NewString() + string(rune('a'+i)), r.scope, "us-east-1", r.model,
				r.kind, r.caller, r.in, r.out}))
	}
	if _, err := sc.Apply(ctx, ms); err != nil {
		t.Fatalf("write usage rows: %v", err)
	}
	return fx
}

// call runs one request through authorizemw and the handler, as the server does.
func (fx *usageFixture) call(ctx context.Context, res authorizemw.Resolver, in *billingpb.GetFormationTokenUsageRequest) (*billingpb.GetFormationTokenUsageResponse, error) {
	if in.StartTime == nil {
		in.StartTime = timestamppb.New(fx.now.Add(-24 * time.Hour))
	}
	info := &grpc.UnaryServerInfo{FullMethod: billingpb.BillingService_GetFormationTokenUsage_FullMethodName}
	out, err := authorizemw.UnaryInterceptor(res)(ctx, in, info, func(ctx context.Context, req any) (any, error) {
		return fx.svc.GetFormationTokenUsage(ctx, req.(*billingpb.GetFormationTokenUsageRequest))
	})
	if err != nil {
		return nil, err
	}
	return out.(*billingpb.GetFormationTokenUsageResponse), nil
}

func (fx *usageFixture) user() context.Context {
	return authctx.With(context.Background(), &authctx.Identity{UserID: uuid.NewString(), EnterpriseID: fx.entID})
}

// key is an API-key caller with the given scopes and agent/subject selectors. Its
// grant is built from the identity itself; no resolver is consulted.
func (fx *usageFixture) key(scopes, agents, subjects []string) context.Context {
	return authctx.With(context.Background(), &authctx.Identity{
		UserID: uuid.NewString(), EnterpriseID: fx.entID, ViaAPIKey: true, APIKeyID: "key-" + uuid.NewString()[:8],
		Scopes: scopes, AgentSelectors: agents, SubjectSelectors: subjects,
	})
}

func roleResolver(t *testing.T, role string) grantResolver {
	t.Helper()
	perms, ok := authz.Expand(role)
	if !ok {
		t.Fatalf("Expand(%s)", role)
	}
	sel, _ := authz.ExpandSelectors(role)
	return grantResolver{authz.Grant{Permissions: perms, Selectors: sel}}
}

var usageRead = []string{string(authz.BillingUsageRead)}

func bucketsByKey(r *billingpb.GetFormationTokenUsageResponse) map[string][3]int64 {
	out := map[string][3]int64{}
	for _, b := range r.GetBuckets() {
		out[b.GetKey()] = [3]int64{b.GetFormations(), b.GetInputTokens(), b.GetOutputTokens()}
	}
	return out
}

func TestTokenUsageMemberIsDenied(t *testing.T) {
	fx := newUsageFixture(t)
	_, err := fx.call(fx.user(), roleResolver(t, authz.RoleMember), &billingpb.GetFormationTokenUsageRequest{})
	if status.Code(err) != codes.PermissionDenied {
		t.Fatalf("member = %v, want PermissionDenied", err)
	}
	// A key with no explicit scope carries the member bundle, so it is denied too.
	if _, err := fx.call(fx.key(nil, nil, nil), nil, &billingpb.GetFormationTokenUsageRequest{}); status.Code(err) != codes.PermissionDenied {
		t.Fatalf("default-scoped key = %v, want PermissionDenied", err)
	}
}

// A scoped key with no reach at all reads an unscoped breakdown.
func TestTokenUsageScopedKeyByModel(t *testing.T) {
	fx := newUsageFixture(t)
	out, err := fx.call(fx.key(usageRead, nil, nil), nil, &billingpb.GetFormationTokenUsageRequest{
		GroupBy: billingpb.TokenUsageDimension_TOKEN_USAGE_DIMENSION_MODEL,
	})
	if err != nil {
		t.Fatalf("scoped key by model: %v", err)
	}
	got := bucketsByKey(out)
	if got["m1"] != [3]int64{2, 400, 40} || got["m2"] != [3]int64{1, 200, 20} || len(got) != 2 {
		t.Fatalf("by model = %v", got)
	}
	// Each formation here is small, so each is 1 unit, summed per formation.
	for _, b := range out.GetBuckets() {
		if b.GetUnits() != b.GetFormations() {
			t.Errorf("bucket %q units = %d, want %d (1 per formation)", b.GetKey(), b.GetUnits(), b.GetFormations())
		}
	}
	if out.GetTimeZone() != "UTC" || out.GetEndTime() == nil {
		t.Errorf("response did not echo the resolved zone and end: %+v", out)
	}
}

// An administrator breaks down by scope, including a scope with no directory row
// (the destroyed-scope case: usage outlives the scope it was spent on).
func TestTokenUsageAdminByScope(t *testing.T) {
	fx := newUsageFixture(t)
	out, err := fx.call(fx.user(), roleResolver(t, authz.RoleAdmin), &billingpb.GetFormationTokenUsageRequest{
		GroupBy: billingpb.TokenUsageDimension_TOKEN_USAGE_DIMENSION_SCOPE,
	})
	if err != nil {
		t.Fatalf("admin by scope: %v", err)
	}
	got := bucketsByKey(out)
	if got["bot-a"] != [3]int64{2, 300, 30} || got["bot-b"] != [3]int64{1, 300, 30} {
		t.Fatalf("by scope = %v", got)
	}
}

// A scope breakdown needs blanket reach in BOTH namespaces, and the refusal is
// identical for an existing and an absent scope id.
func TestTokenUsageScopeBreakdownNeedsBlanketReach(t *testing.T) {
	fx := newUsageFixture(t)
	byScope := func() *billingpb.GetFormationTokenUsageRequest {
		return &billingpb.GetFormationTokenUsageRequest{GroupBy: billingpb.TokenUsageDimension_TOKEN_USAGE_DIMENSION_SCOPE}
	}
	filterScope := func(id string) *billingpb.GetFormationTokenUsageRequest {
		return &billingpb.GetFormationTokenUsageRequest{Filter: &billingpb.TokenUsageFilter{ScopeId: id}}
	}

	if _, err := fx.call(fx.key(usageRead, []string{"bot.*"}, []string{"*"}), nil, byScope()); status.Code(err) != codes.PermissionDenied {
		t.Errorf("partial agent reach, by scope = %v, want PermissionDenied", err)
	}
	agentOnly := fx.key(usageRead, []string{"*"}, nil)
	_, errExisting := fx.call(agentOnly, nil, filterScope("bot-a"))
	_, errAbsent := fx.call(agentOnly, nil, filterScope("no-such-scope"))
	if status.Code(errExisting) != codes.PermissionDenied {
		t.Fatalf("agent-only reach, scope filter = %v, want PermissionDenied", errExisting)
	}
	if status.Convert(errExisting).Message() != status.Convert(errAbsent).Message() || status.Code(errAbsent) != codes.PermissionDenied {
		t.Errorf("refusals differ: existing %v, absent %v", errExisting, errAbsent)
	}

	// Blanket in both: the same key shape is admitted.
	out, err := fx.call(fx.key(usageRead, []string{"*"}, []string{"*"}), nil, filterScope("bot-b"))
	if err != nil {
		t.Fatalf("blanket reach, scope filter: %v", err)
	}
	if got := bucketsByKey(out)[""]; got != [3]int64{1, 300, 30} {
		t.Errorf("filtered to bot-b = %v", got)
	}
}

func TestTokenUsageRefusesBadRequests(t *testing.T) {
	fx := newUsageFixture(t)
	admin := roleResolver(t, authz.RoleAdmin)
	cases := map[string]*billingpb.GetFormationTokenUsageRequest{
		"past retention": {StartTime: timestamppb.New(fx.now.Add(-401 * 24 * time.Hour))},
		"inverted":       {StartTime: timestamppb.New(fx.now.Add(-time.Hour)), EndTime: timestamppb.New(fx.now.Add(-2 * time.Hour))},
		"unknown zone":   {TimeZone: "Mars/Olympus"},
		"half a caller":  {Filter: &billingpb.TokenUsageFilter{CallerKind: "api_key"}},
	}
	for name, in := range cases {
		if _, err := fx.call(fx.user(), admin, in); status.Code(err) != codes.InvalidArgument {
			t.Errorf("%s = %v, want InvalidArgument", name, err)
		}
	}
}
