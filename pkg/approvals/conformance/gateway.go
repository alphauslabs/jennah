package conformance

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/alphauslabs/jennah/pkg/approvals"
	"github.com/google/uuid"
)

func testGatewayApprovals(t *testing.T, env Env) {
	ctx := context.Background()
	st := env.Store
	ent, other := "ent-"+uuid.NewString(), "ent-"+uuid.NewString()
	for _, e := range []string{ent, other} {
		env.SeedMember(t, e, "u-dana-"+e, e+"@corp.example")
	}
	now := time.Now().UTC().Truncate(time.Microsecond)
	st.SetClock(func() time.Time { return now })
	defer st.SetClock(nil)

	digest := func(c string) string { return strings.Repeat(c, 64) }
	n := 0
	create := func(e, dig string) *approvals.CreateResult {
		t.Helper()
		n++
		res, err := st.Create(ctx, approvals.CreateInput{
			EnterpriseID: e, RequestKey: fmt.Sprintf("%s%d", approvals.GatewayRequestKeyPrefix, n), GatewayActionDigest: dig,
			Title: "Approve tool call: refund", Approvers: []approvals.ApproverInput{{Email: e + "@corp.example"}},
			Quorum: approvals.QuorumAnyOne, OnExpire: approvals.OnExpireExpire, TTL: time.Hour,
		})
		if err != nil {
			t.Fatalf("Create: %v", err)
		}
		return res
	}
	decide := func(res *approvals.CreateResult, decision string) {
		t.Helper()
		if _, err := st.Decide(ctx, approvals.DecideInput{RawToken: res.Tokens[0].Raw, Decision: decision}); err != nil {
			t.Fatalf("Decide: %v", err)
		}
	}
	latest := func(e, dig string) *approvals.GatewayApproval {
		t.Helper()
		a, err := st.LatestByGatewayAction(ctx, e, dig)
		if err != nil {
			t.Fatalf("LatestByGatewayAction: %v", err)
		}
		return a
	}
	use := func(e, id, dig string, want error) {
		t.Helper()
		if err := st.UseGatewayApproval(ctx, e, id, dig); !errors.Is(err, want) {
			t.Errorf("UseGatewayApproval = %v, want %v", err, want)
		}
	}

	// Only the gateway's approvals are found, the newest first, and only by the
	// enterprise they belong to.
	if a := latest(ent, digest("a")); a != nil {
		t.Fatalf("found %+v before any was created", a)
	}
	first := create(ent, digest("a"))
	second := create(ent, digest("a"))
	create(ent, digest("b"))
	if a := latest(ent, digest("a")); a == nil || a.ApprovalID != second.Approval.ApprovalID || !a.FromGateway() || !a.UsedAt.IsZero() || a.Status != approvals.StatusPending {
		t.Fatalf("latest = %+v, want unused %s", a, second.Approval.ApprovalID)
	}
	if a := latest(other, digest("a")); a != nil {
		t.Fatalf("another enterprise found %+v", a)
	}

	// Nothing but a current approval admits a call.
	use(ent, first.Approval.ApprovalID, digest("a"), approvals.ErrNotApproved)
	decide(first, approvals.DecisionReject)
	use(ent, first.Approval.ApprovalID, digest("a"), approvals.ErrNotApproved)
	if _, err := st.Cancel(ctx, ent, second.Approval.ApprovalID); err != nil {
		t.Fatalf("Cancel: %v", err)
	}
	use(ent, second.Approval.ApprovalID, digest("a"), approvals.ErrNotApproved)

	approved := create(ent, digest("c"))
	decide(approved, approvals.DecisionApprove)
	id := approved.Approval.ApprovalID
	use(other, id, digest("c"), approvals.ErrNotFound)
	use(ent, id, digest("a"), approvals.ErrNotFound)
	use(ent, "no-such-approval", digest("c"), approvals.ErrNotFound)

	before, err := st.Get(ctx, ent, id)
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	// Of 20 calls at once, one is admitted.
	var wg sync.WaitGroup
	errs := make([]error, 20)
	for i := range errs {
		wg.Go(func() { errs[i] = st.UseGatewayApproval(ctx, ent, id, digest("c")) })
	}
	wg.Wait()
	admitted := 0
	for _, err := range errs {
		switch {
		case err == nil:
			admitted++
		case !errors.Is(err, approvals.ErrAlreadyUsed):
			t.Errorf("concurrent use: %v", err)
		}
	}
	if admitted != 1 {
		t.Fatalf("%d of %d concurrent uses succeeded, want 1", admitted, len(errs))
	}
	if a := latest(ent, digest("c")); !a.UsedAt.Equal(now) || a.Status != approvals.StatusApproved {
		t.Fatalf("after use: used at %v, status %s", a.UsedAt, a.Status)
	}
	after, err := st.Get(ctx, ent, id)
	if err != nil || !reflect.DeepEqual(before, after) {
		t.Fatalf("use changed what is read:\nbefore %+v\nafter  %+v (%v)", before.Approval, after.Approval, err)
	}

	// An approval stops admitting at its deadline.
	late := create(ent, digest("d"))
	decide(late, approvals.DecisionApprove)
	now = late.Approval.ExpiresAt
	use(ent, late.Approval.ApprovalID, digest("d"), approvals.ErrNotApproved)
	now = now.Add(-time.Second)
	use(ent, late.Approval.ApprovalID, digest("d"), nil)

	// The key prefix and the digest come together or not at all.
	plain := approvals.CreateInput{
		EnterpriseID: ent, RequestKey: "mine", Title: "Deploy", Approvers: []approvals.ApproverInput{{Email: ent + "@corp.example"}},
		Quorum: approvals.QuorumAnyOne, TTL: time.Hour,
	}
	taken, unkeyed := plain, plain
	taken.RequestKey = approvals.GatewayRequestKeyPrefix + "x"
	unkeyed.GatewayActionDigest = digest("e")
	for _, in := range []approvals.CreateInput{taken, unkeyed} {
		if _, err := st.Create(ctx, in); !errors.Is(err, approvals.ErrInvalidRequest) {
			t.Errorf("Create key=%q digest=%q: err = %v, want ErrInvalidRequest", in.RequestKey, in.GatewayActionDigest, err)
		}
	}
	res, err := st.Create(ctx, plain)
	if err != nil || res.Approval.FromGateway() {
		t.Fatalf("a caller's own approval: %+v, %v", res, err)
	}
}

// BeforeGateway exercises a store whose schema has no gateway columns yet, as
// when the binary runs ahead of the migration. It returns the approval it made.
func BeforeGateway(t *testing.T, env Env) (enterpriseID, approvalID string) {
	t.Helper()
	ctx := context.Background()
	ent := "ent-" + uuid.NewString()
	env.SeedMember(t, ent, "u-"+ent, ent+"@corp.example")
	res, err := env.Store.Create(ctx, approvals.CreateInput{
		EnterpriseID: ent, RequestKey: "old", Title: "Deploy", Approvers: []approvals.ApproverInput{{Email: ent + "@corp.example"}},
		Quorum: approvals.QuorumAnyOne, TTL: time.Hour,
	})
	if err != nil {
		t.Fatalf("Create before the migration: %v", err)
	}
	id := res.Approval.ApprovalID
	if _, err := env.Store.Get(ctx, ent, id); err != nil {
		t.Fatalf("Get before the migration: %v", err)
	}
	if page, err := env.Store.List(ctx, ent, approvals.ListFilter{}, 10, ""); err != nil || len(page.Items) != 1 {
		t.Fatalf("List before the migration = %+v, %v", page, err)
	}
	if _, err := env.Store.Decide(ctx, approvals.DecideInput{RawToken: res.Tokens[0].Raw, Decision: approvals.DecisionApprove}); err != nil {
		t.Fatalf("Decide before the migration: %v", err)
	}
	return ent, id
}

// AfterGateway checks an approval from BeforeGateway once the schema is migrated:
// it is still readable, and can never admit a gateway call.
func AfterGateway(t *testing.T, env Env, enterpriseID, approvalID string) {
	t.Helper()
	ctx := context.Background()
	if _, err := env.Store.Get(ctx, enterpriseID, approvalID); err != nil {
		t.Fatalf("Get after the migration: %v", err)
	}
	for _, digest := range []string{"", strings.Repeat("a", 64)} {
		if a, err := env.Store.LatestByGatewayAction(ctx, enterpriseID, digest); err != nil || a != nil {
			t.Errorf("LatestByGatewayAction(%q) = %+v, %v", digest, a, err)
		}
		if err := env.Store.UseGatewayApproval(ctx, enterpriseID, approvalID, digest); !errors.Is(err, approvals.ErrNotFound) {
			t.Errorf("UseGatewayApproval(%q) = %v, want ErrNotFound", digest, err)
		}
	}
}
