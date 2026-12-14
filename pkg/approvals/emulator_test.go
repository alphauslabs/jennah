package approvals

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"cloud.google.com/go/spanner"
	database "cloud.google.com/go/spanner/admin/database/apiv1"
	"cloud.google.com/go/spanner/admin/database/apiv1/databasepb"
	"github.com/alphauslabs/jennah/pkg/authstore"
)

// End-to-end verification of the approvals store against a Spanner emulator. It
// covers what unit tests cannot: the real DDL, the idempotency index (including the
// NULL-agent case), serializable decision transitions, and the additive-token
// redelivery path.
//
//	SPANNER_EMULATOR_HOST=localhost:9010 go test ./internal/approvals/ -run TestEmu -v

const (
	entA = "11111111-1111-4111-8111-111111111111"
	entB = "22222222-2222-4222-8222-222222222222"
)

func newEmulatorStore(t *testing.T) *Store {
	t.Helper()
	skipIfNoEmulator(t)
	ctx := context.Background()

	dac, err := database.NewDatabaseAdminClient(ctx)
	if err != nil {
		t.Fatalf("db admin client: %v", err)
	}
	t.Cleanup(func() { dac.Close() })

	dbID := "approvals_store_db"
	parent := "projects/" + emuProject + "/instances/" + emuInstance
	dbPath := parent + "/databases/" + dbID
	_ = dac.DropDatabase(ctx, &databasepb.DropDatabaseRequest{Database: dbPath})
	cop, err := dac.CreateDatabase(ctx, &databasepb.CreateDatabaseRequest{
		Parent:          parent,
		CreateStatement: "CREATE DATABASE `" + dbID + "`",
	})
	if err != nil {
		t.Fatalf("create database: %v", err)
	}
	if _, err := cop.Wait(ctx); err != nil {
		t.Fatalf("wait create database: %v", err)
	}

	// The auth schema too: approver resolution reads Users and Memberships, and it
	// has to read the real tables to prove the join works.
	stmts := append(append([]string{}, authstore.DDL...), ControlPlaneDDL...)
	tctx, cancel := context.WithTimeout(ctx, 180*time.Second)
	defer cancel()
	op, err := dac.UpdateDatabaseDdl(tctx, &databasepb.UpdateDatabaseDdlRequest{Database: dbPath, Statements: stmts})
	if err == nil {
		err = op.Wait(tctx)
	}
	if err != nil {
		t.Fatalf("apply DDL: %v", err)
	}

	sc, err := spanner.NewClient(ctx, dbPath)
	if err != nil {
		t.Fatalf("spanner client: %v", err)
	}
	t.Cleanup(func() { sc.Close() })
	return New(sc)
}

// seedMember creates a user and a live membership, so the address resolves as a
// member rather than needing an allowlist entry.
func seedMember(t *testing.T, s *Store, entID, userID, email string) {
	t.Helper()
	ctx := context.Background()
	_, err := s.sc.Apply(ctx, []*spanner.Mutation{
		spanner.InsertOrUpdateMap("Users", map[string]any{
			"UserId": userID, "PrimaryEmail": email, "EmailVerified": true,
			"CreatedAt": spanner.CommitTimestamp,
		}),
		spanner.InsertOrUpdateMap("Memberships", map[string]any{
			"UserId": userID, "EnterpriseId": entID, "Role": "member",
			"CreatedAt": spanner.CommitTimestamp,
		}),
	})
	if err != nil {
		t.Fatalf("seed member %s: %v", email, err)
	}
}

func baseInput(entID, key string, emails ...string) CreateInput {
	aps := make([]ApproverInput, 0, len(emails))
	for _, e := range emails {
		aps = append(aps, ApproverInput{Email: e})
	}
	return CreateInput{
		EnterpriseID:   entID,
		RequestKey:     key,
		Title:          "Refund order 1234",
		Summary:        "Customer asked for a full refund.",
		PayloadJSON:    `{"amount":4200}`,
		Approvers:      aps,
		Quorum:         QuorumAnyOne,
		TTL:            time.Hour,
		OnExpire:       OnExpireDeny,
		CreatedByKeyID: "key-1",
		// The tier gate defaults to REFUSING external approvers, which is the
		// fail-closed direction for a zero-value input. Tests that exercise
		// addressing opt in; TestEmuExternalApproversNeedTheTierGrant turns it back
		// off to prove the refusal.
		AllowExternalApprovers: true,
	}
}

func TestEmuCreateAndGet(t *testing.T) {
	s := newEmulatorStore(t)
	ctx := context.Background()
	seedMember(t, s, entA, "u-dana", "dana@acme.example")

	res, err := s.Create(ctx, baseInput(entA, "k-create", "dana@acme.example"))
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	if res.AlreadyExisted {
		t.Error("a first create reported AlreadyExisted")
	}
	if len(res.Tokens) != 1 {
		t.Fatalf("got %d tokens, want 1", len(res.Tokens))
	}

	got, err := s.Get(ctx, entA, res.Approval.ApprovalID)
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if got.EffectiveStatus != StatusPending {
		t.Errorf("status = %s, want PENDING", got.EffectiveStatus)
	}
	if got.Approval.RequiredApprovals != 1 {
		t.Errorf("RequiredApprovals = %d, want 1 for ANY_ONE", got.Approval.RequiredApprovals)
	}
	if len(got.Approval.Approvers) != 1 {
		t.Fatalf("got %d approvers, want 1", len(got.Approval.Approvers))
	}
	ap := got.Approval.Approvers[0]
	// A member resolves to their user id and is NOT external — no allowlist entry
	// was needed.
	if ap.UserID != "u-dana" || ap.IsExternal {
		t.Errorf("member approver = {user:%q external:%t}, want {u-dana false}", ap.UserID, ap.IsExternal)
	}
	if ap.DeliveryState != DeliveryPending || ap.DeliverAfter.IsZero() {
		t.Errorf("approver row is not armed for delivery: state=%s deliverAfter=%v", ap.DeliveryState, ap.DeliverAfter)
	}

	// Cross-tenant reads disclose nothing.
	if _, err := s.Get(ctx, entB, res.Approval.ApprovalID); !errors.Is(err, ErrNotFound) {
		t.Errorf("cross-enterprise Get = %v, want ErrNotFound", err)
	}
}

// A replay returns the first approval, mints no second token, and leaves nothing to
// send — which is what stops a retried create from emailing everyone twice.
func TestEmuReplayIsIdempotent(t *testing.T) {
	s := newEmulatorStore(t)
	ctx := context.Background()
	seedMember(t, s, entA, "u-dana", "dana@acme.example")

	first, err := s.Create(ctx, baseInput(entA, "k-replay", "dana@acme.example"))
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	second, err := s.Create(ctx, baseInput(entA, "k-replay", "dana@acme.example"))
	if err != nil {
		t.Fatalf("replayed Create: %v", err)
	}
	if !second.AlreadyExisted {
		t.Error("replay did not report AlreadyExisted")
	}
	if second.Approval.ApprovalID != first.Approval.ApprovalID {
		t.Errorf("replay created a second approval: %s != %s", second.Approval.ApprovalID, first.Approval.ApprovalID)
	}
	if len(second.Tokens) != 0 {
		t.Errorf("replay minted %d token(s); it must mint none", len(second.Tokens))
	}
}

// A reused key carrying a DIFFERENT question is refused rather than handed the
// first question's receipt.
func TestEmuReusedKeyWithChangedContentIsRefused(t *testing.T) {
	s := newEmulatorStore(t)
	ctx := context.Background()
	seedMember(t, s, entA, "u-dana", "dana@acme.example")

	if _, err := s.Create(ctx, baseInput(entA, "k-conflict", "dana@acme.example")); err != nil {
		t.Fatalf("Create: %v", err)
	}
	for _, mutate := range []func(*CreateInput){
		func(in *CreateInput) { in.Title = "Refund order 9999" },
		func(in *CreateInput) { in.Summary = "different" },
		func(in *CreateInput) { in.PayloadJSON = `{"amount":99}` },
		func(in *CreateInput) { in.Quorum = QuorumAll },
		func(in *CreateInput) { in.RequireDistinctApprover = true },
		func(in *CreateInput) { in.OnExpire = OnExpireExpire },
		func(in *CreateInput) { in.TTL = 2 * time.Hour },
	} {
		in := baseInput(entA, "k-conflict", "dana@acme.example")
		mutate(&in)
		if _, err := s.Create(ctx, in); !errors.Is(err, ErrRequestKeyConflict) {
			t.Errorf("changed-content replay = %v, want ErrRequestKeyConflict", err)
		}
	}
}

// The idempotency index must cover approvals with NO agent, which is the common
// case. Spanner treats NULLs as equal in a UNIQUE index; this pins that, because if
// it did not hold, every agent-less create would mint a duplicate.
func TestEmuRequestKeyUniquenessCoversNullAgent(t *testing.T) {
	s := newEmulatorStore(t)
	ctx := context.Background()
	seedMember(t, s, entA, "u-dana", "dana@acme.example")

	in := baseInput(entA, "k-null-agent", "dana@acme.example") // AgentID empty
	first, err := s.Create(ctx, in)
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	second, err := s.Create(ctx, in)
	if err != nil {
		t.Fatalf("second Create: %v", err)
	}
	if second.Approval.ApprovalID != first.Approval.ApprovalID {
		t.Fatalf("agent-less replay minted a second approval (%s != %s): the UNIQUE index does not "+
			"constrain NULL agents, so every retry would email the approvers again",
			second.Approval.ApprovalID, first.Approval.ApprovalID)
	}

	// The same key under a DIFFERENT agent is a different approval — that is what
	// the agent component of the key is for.
	scoped := baseInput(entA, "k-null-agent", "dana@acme.example")
	scoped.AgentID = "agent-x"
	third, err := s.Create(ctx, scoped)
	if err != nil {
		t.Fatalf("agent-scoped Create: %v", err)
	}
	if third.Approval.ApprovalID == first.Approval.ApprovalID {
		t.Error("the same key under a different agent collided with the agent-less approval")
	}
}

// The full happy path over the capability token, and the immutability of the result.
func TestEmuDescribeThenDecide(t *testing.T) {
	s := newEmulatorStore(t)
	ctx := context.Background()
	seedMember(t, s, entA, "u-dana", "dana@acme.example")

	res, err := s.Create(ctx, baseInput(entA, "k-decide", "dana@acme.example"))
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	raw := res.Tokens[0].Raw

	// Describing is side-effect-free and repeatable — this is the property that
	// makes a mail scanner's prefetch harmless.
	for i := 0; i < 3; i++ {
		d, err := s.DescribeByToken(ctx, raw)
		if err != nil {
			t.Fatalf("DescribeByToken #%d: %v", i, err)
		}
		if !d.Decidable {
			t.Errorf("describe #%d says not decidable", i)
		}
		if d.Approver.Decided() {
			t.Errorf("describe #%d spent the token", i)
		}
	}

	dec, err := s.Decide(ctx, DecideInput{
		RawToken: raw, Decision: DecisionApprove, Comment: "ok",
		SeenDigest: "sha-of-render", SourceIP: "203.0.113.7", UserAgent: "Mozilla/5.0",
	})
	if err != nil {
		t.Fatalf("Decide: %v", err)
	}
	if dec.Status != StatusApproved || !dec.Terminal {
		t.Fatalf("status = %s terminal = %t, want APPROVED true", dec.Status, dec.Terminal)
	}

	// A second decision is refused, including one matching the recorded outcome.
	if _, err := s.Decide(ctx, DecideInput{RawToken: raw, Decision: DecisionApprove}); !errors.Is(err, ErrAlreadyDecided) {
		t.Errorf("repeat decide = %v, want ErrAlreadyDecided", err)
	}
	if _, err := s.Decide(ctx, DecideInput{RawToken: raw, Decision: DecisionReject}); !errors.Is(err, ErrAlreadyDecided) {
		t.Errorf("late flip = %v, want ErrAlreadyDecided", err)
	}

	got, err := s.Get(ctx, entA, res.Approval.ApprovalID)
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if got.EffectiveStatus != StatusApproved {
		t.Errorf("status = %s, want APPROVED", got.EffectiveStatus)
	}
	if len(got.Decisions) != 1 {
		t.Fatalf("got %d decisions, want exactly 1", len(got.Decisions))
	}
	d := got.Decisions[0]
	if !d.ViaToken || d.SeenDigest != "sha-of-render" || d.SourceIP != "203.0.113.7" || d.UserAgent != "Mozilla/5.0" {
		t.Errorf("audit row lost evidence: %+v", d)
	}
	if d.ActorUserID != "" {
		t.Errorf("token-path decision recorded an actor user id %q", d.ActorUserID)
	}
}

// Under ALL, one rejection is terminal immediately however many approvals preceded
// it — and the count comparison is what resolves the approve case.
func TestEmuQuorumAllAndVeto(t *testing.T) {
	s := newEmulatorStore(t)
	ctx := context.Background()
	for _, m := range []struct{ id, email string }{
		{"u-a", "a@acme.example"}, {"u-b", "b@acme.example"}, {"u-c", "c@acme.example"},
	} {
		seedMember(t, s, entA, m.id, m.email)
	}

	in := baseInput(entA, "k-all", "a@acme.example", "b@acme.example", "c@acme.example")
	in.Quorum = QuorumAll
	res, err := s.Create(ctx, in)
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	if res.Approval.RequiredApprovals != 3 {
		t.Fatalf("RequiredApprovals = %d, want 3 for ALL over 3 approvers", res.Approval.RequiredApprovals)
	}

	// Two approvals leave it pending, with progress legible.
	for i := 0; i < 2; i++ {
		d, err := s.Decide(ctx, DecideInput{RawToken: res.Tokens[i].Raw, Decision: DecisionApprove})
		if err != nil {
			t.Fatalf("Decide #%d: %v", i, err)
		}
		if d.Status != StatusPending {
			t.Fatalf("after %d approval(s) status = %s, want PENDING", i+1, d.Status)
		}
		if d.Approval.ApprovalsRecorded != int64(i+1) {
			t.Errorf("ApprovalsRecorded = %d, want %d", d.Approval.ApprovalsRecorded, i+1)
		}
	}

	// The third is a rejection: terminal at once, and it does not matter that two
	// approvals are already recorded.
	d, err := s.Decide(ctx, DecideInput{RawToken: res.Tokens[2].Raw, Decision: DecisionReject})
	if err != nil {
		t.Fatalf("veto Decide: %v", err)
	}
	if d.Status != StatusRejected || !d.Terminal {
		t.Fatalf("veto produced %s terminal=%t, want REJECTED true", d.Status, d.Terminal)
	}
}

func TestEmuQuorumAllReachesApproved(t *testing.T) {
	s := newEmulatorStore(t)
	ctx := context.Background()
	seedMember(t, s, entA, "u-a", "a@acme.example")
	seedMember(t, s, entA, "u-b", "b@acme.example")

	in := baseInput(entA, "k-all2", "a@acme.example", "b@acme.example")
	in.Quorum = QuorumAll
	res, err := s.Create(ctx, in)
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	if _, err := s.Decide(ctx, DecideInput{RawToken: res.Tokens[0].Raw, Decision: DecisionApprove}); err != nil {
		t.Fatalf("Decide 1: %v", err)
	}
	d, err := s.Decide(ctx, DecideInput{RawToken: res.Tokens[1].Raw, Decision: DecisionApprove})
	if err != nil {
		t.Fatalf("Decide 2: %v", err)
	}
	if d.Status != StatusApproved {
		t.Fatalf("status = %s, want APPROVED once the stored threshold is met", d.Status)
	}
}

// Expiry is terminal at the deadline WITHOUT any sweep having run — that is the
// property that keeps correctness off the background pass.
func TestEmuExpiryIsAppliedAtRead(t *testing.T) {
	s := newEmulatorStore(t)
	ctx := context.Background()
	seedMember(t, s, entA, "u-dana", "dana@acme.example")

	base := time.Now()
	s.SetClock(func() time.Time { return base })
	res, err := s.Create(ctx, baseInput(entA, "k-expiry", "dana@acme.example"))
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	raw := res.Tokens[0].Raw

	// Step past the deadline. No sweep runs in this test at all.
	s.SetClock(func() time.Time { return base.Add(2 * time.Hour) })

	got, err := s.Get(ctx, entA, res.Approval.ApprovalID)
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if got.Approval.Status != StatusPending {
		t.Fatalf("stored status = %s; the test is meaningless unless the row is still PENDING", got.Approval.Status)
	}
	if got.EffectiveStatus != StatusRejected {
		t.Errorf("effective status = %s, want REJECTED (on_expire=DENY) with no sweeper run", got.EffectiveStatus)
	}

	// And a decision after the deadline is refused.
	if _, err := s.Decide(ctx, DecideInput{RawToken: raw, Decision: DecisionApprove}); err == nil {
		t.Error("a decision after the deadline was accepted")
	}

	// The sweep only materializes what reads already reported.
	n, err := s.ClaimExpiries(ctx, 10)
	if err != nil {
		t.Fatalf("ClaimExpiries: %v", err)
	}
	if n != 1 {
		t.Errorf("ClaimExpiries materialized %d, want 1", n)
	}
	got, err = s.Get(ctx, entA, res.Approval.ApprovalID)
	if err != nil {
		t.Fatalf("Get after sweep: %v", err)
	}
	if got.Approval.Status != StatusRejected {
		t.Errorf("stored status after sweep = %s, want REJECTED", got.Approval.Status)
	}
	// Idempotent: the marker is cleared, so a second pass finds nothing.
	if n, err := s.ClaimExpiries(ctx, 10); err != nil || n != 0 {
		t.Errorf("second ClaimExpiries = (%d, %v), want (0, nil)", n, err)
	}
}

// THE ADDITIVE-MINTING CONTRACT. A redelivery issues a second token without
// invalidating the first; either resolves; the first one ACTED ON spends the
// approver's single decision and kills the other.
func TestEmuRedeliveryMintsAdditiveToken(t *testing.T) {
	s := newEmulatorStore(t)
	ctx := context.Background()
	seedMember(t, s, entA, "u-dana", "dana@acme.example")

	res, err := s.Create(ctx, baseInput(entA, "k-additive", "dana@acme.example"))
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	original := res.Tokens[0].Raw

	// A resend re-arms delivery; the claim mints the second token.
	if _, err := s.Resend(ctx, entA, res.Approval.ApprovalID, ""); err != nil {
		t.Fatalf("Resend: %v", err)
	}
	claims, err := s.ClaimDeliveries(ctx, 10)
	if err != nil {
		t.Fatalf("ClaimDeliveries: %v", err)
	}
	if len(claims) != 1 {
		t.Fatalf("claimed %d deliveries, want 1", len(claims))
	}
	resent := claims[0].RawToken
	if resent == "" || resent == original {
		t.Fatalf("redelivery did not mint a distinct token (got %q)", resent)
	}

	// BOTH resolve: nothing was invalidated.
	for name, tok := range map[string]string{"original": original, "resent": resent} {
		if _, err := s.DescribeByToken(ctx, tok); err != nil {
			t.Errorf("%s token no longer resolves: %v", name, err)
		}
	}

	// Deciding with the ORIGINAL spends the approver's one decision.
	if _, err := s.Decide(ctx, DecideInput{RawToken: original, Decision: DecisionApprove}); err != nil {
		t.Fatalf("decide with the original token: %v", err)
	}
	// The sibling is now dead — one approver, one decision, regardless of how many
	// tokens were issued to them.
	if _, err := s.Decide(ctx, DecideInput{RawToken: resent, Decision: DecisionReject}); !errors.Is(err, ErrAlreadyDecided) {
		t.Errorf("sibling token after a decision = %v, want ErrAlreadyDecided", err)
	}
}

// A claimed delivery is not re-claimed by a concurrent sweeper, because the claim
// holds the row in the same write that takes it.
func TestEmuDeliveryClaimIsNotDoubleTaken(t *testing.T) {
	s := newEmulatorStore(t)
	ctx := context.Background()
	seedMember(t, s, entA, "u-dana", "dana@acme.example")

	if _, err := s.Create(ctx, baseInput(entA, "k-claim", "dana@acme.example")); err != nil {
		t.Fatalf("Create: %v", err)
	}
	pastHold(s, time.Now())
	first, err := s.ClaimDeliveries(ctx, 10)
	if err != nil {
		t.Fatalf("ClaimDeliveries: %v", err)
	}
	if len(first) != 1 {
		t.Fatalf("first claim took %d, want 1", len(first))
	}
	second, err := s.ClaimDeliveries(ctx, 10)
	if err != nil {
		t.Fatalf("second ClaimDeliveries: %v", err)
	}
	if len(second) != 0 {
		t.Errorf("second claim took %d; a concurrent sweeper would double-send", len(second))
	}

	// Marking it delivered clears the marker for good.
	d := first[0]
	if err := s.MarkDelivered(ctx, d.EnterpriseID, d.ApprovalID, d.ApproverID); err != nil {
		t.Fatalf("MarkDelivered: %v", err)
	}
	got, err := s.Get(ctx, entA, d.ApprovalID)
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if got.Approval.Approvers[0].DeliveryState != DeliveryDelivered {
		t.Errorf("delivery state = %s, want DELIVERED", got.Approval.Approvers[0].DeliveryState)
	}
	if !got.Approval.Approvers[0].DeliverAfter.IsZero() {
		t.Error("DeliverAfter still set after delivery: the row never leaves the sweep index")
	}
}

// A permanent failure ends terminally with the reason retained, so an operator sees
// "was never reached" rather than inferring it from silence.
func TestEmuPermanentFailureIsTerminalAndRetained(t *testing.T) {
	s := newEmulatorStore(t)
	ctx := context.Background()
	seedMember(t, s, entA, "u-dana", "dana@acme.example")

	res, err := s.Create(ctx, baseInput(entA, "k-fail", "dana@acme.example"))
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	pastHold(s, time.Now())
	claims, err := s.ClaimDeliveries(ctx, 10)
	if err != nil {
		t.Fatalf("ClaimDeliveries: %v", err)
	}
	d := claims[0]
	if err := s.MarkFailed(ctx, d.EnterpriseID, d.ApprovalID, d.ApproverID, d.Attempts, FailureRecipient, errors.New("550 mailbox unavailable")); err != nil {
		t.Fatalf("MarkFailed: %v", err)
	}

	got, err := s.Get(ctx, entA, res.Approval.ApprovalID)
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	ap := got.Approval.Approvers[0]
	if ap.DeliveryState != DeliveryFailed {
		t.Errorf("delivery state = %s, want FAILED", ap.DeliveryState)
	}
	// The reader gets the platform's reason; the provider's raw text goes to the log
	// (fix-approval-delivery-error-text).
	if ap.LastDeliveryError != reasonRecipientText {
		t.Errorf("LastDeliveryError = %q, want the recipient reason", ap.LastDeliveryError)
	}
	if !ap.DeliverAfter.IsZero() {
		t.Error("a terminally failed delivery is still armed; it would retry forever")
	}
	// The approval itself is unaffected: undelivered is not undecided.
	if got.EffectiveStatus != StatusPending {
		t.Errorf("approval status = %s, want PENDING despite the failed notification", got.EffectiveStatus)
	}
}

// Addressing: a member needs nothing, an arbitrary external is refused in full, and
// an allowlisted domain is admitted as external.
func TestEmuApproverAddressing(t *testing.T) {
	s := newEmulatorStore(t)
	ctx := context.Background()
	seedMember(t, s, entA, "u-dana", "dana@acme.example")

	// External with no entry: refused, naming the address, creating nothing.
	in := baseInput(entA, "k-ext", "dana@acme.example", "outside@partner.example")
	_, err := s.Create(ctx, in)
	var ua *UnaddressableError
	if !errors.As(err, &ua) {
		t.Fatalf("Create with an unlisted external = %v, want UnaddressableError", err)
	}
	if ua.Email != "outside@partner.example" {
		t.Errorf("error names %q, want the refused address", ua.Email)
	}
	if !errors.Is(err, ErrApproverNotAddressable) {
		t.Error("UnaddressableError does not unwrap to ErrApproverNotAddressable")
	}
	// Nothing was created — the refusal is in full.
	items, _, err := unpage(s.List(ctx, entA, ListFilter{}, 10, ""))
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if len(items) != 0 {
		t.Errorf("a refused creation left %d approval(s) behind", len(items))
	}

	// Allowlist the domain, and the same creation succeeds with the approver
	// recorded as external.
	if _, err := s.AddAllowlistEntry(ctx, entA, AllowlistDomain, "partner.example", "u-dana"); err != nil {
		t.Fatalf("AddAllowlistEntry: %v", err)
	}
	res, err := s.Create(ctx, in)
	if err != nil {
		t.Fatalf("Create after allowlisting: %v", err)
	}
	var ext *Approver
	for _, ap := range res.Approval.Approvers {
		if ap.Email == "outside@partner.example" {
			ext = ap
		}
	}
	if ext == nil || !ext.IsExternal || ext.UserID != "" {
		t.Errorf("allowlisted approver = %+v, want external with no user id", ext)
	}
}

// The tier grant is a SECOND gate, independent of the allowlist: an admin may have
// admitted the address and the plan may still refuse to mail it.
func TestEmuExternalApproversNeedTheTierGrant(t *testing.T) {
	s := newEmulatorStore(t)
	ctx := context.Background()
	seedMember(t, s, entA, "u-dana", "dana@acme.example")
	if _, err := s.AddAllowlistEntry(ctx, entA, AllowlistDomain, "partner.example", "u-dana"); err != nil {
		t.Fatalf("AddAllowlistEntry: %v", err)
	}

	in := baseInput(entA, "k-tier-ext", "outside@partner.example")
	in.AllowExternalApprovers = false
	if _, err := s.Create(ctx, in); !errors.Is(err, ErrExternalApproversNotEntitled) {
		t.Fatalf("Create = %v, want ErrExternalApproversNotEntitled", err)
	}
	// Nothing was created.
	items, _, err := unpage(s.List(ctx, entA, ListFilter{}, 10, ""))
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if len(items) != 0 {
		t.Errorf("a tier-refused creation left %d approval(s) behind", len(items))
	}

	// A MEMBER is addressable on every tier — the grant is only about non-members.
	member := baseInput(entA, "k-tier-member", "dana@acme.example")
	member.AllowExternalApprovers = false
	if _, err := s.Create(ctx, member); err != nil {
		t.Errorf("a member approver was refused on a tier without external approvers: %v", err)
	}
}

// An allowlist entry must record the human who added it — the invariant the whole
// anti-abuse mechanism rests on.
func TestEmuAllowlistRequiresAHuman(t *testing.T) {
	s := newEmulatorStore(t)
	ctx := context.Background()
	if _, err := s.AddAllowlistEntry(ctx, entA, AllowlistEmail, "x@partner.example", ""); err == nil {
		t.Fatal("AddAllowlistEntry accepted an entry with no human attributed to it")
	}
}

// Cancellation is terminal and voids outstanding links through the same status
// check the decision path already performs.
func TestEmuCancelVoidsLinks(t *testing.T) {
	s := newEmulatorStore(t)
	ctx := context.Background()
	seedMember(t, s, entA, "u-dana", "dana@acme.example")

	res, err := s.Create(ctx, baseInput(entA, "k-cancel", "dana@acme.example"))
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	cancelled, err := s.Cancel(ctx, entA, res.Approval.ApprovalID)
	if err != nil {
		t.Fatalf("Cancel: %v", err)
	}
	// The result is the whole approval, approvers included, so a caller can show
	// who was asked (the CLI printed "No approvers are recorded" without them).
	if cancelled.Status != StatusCancelled || cancelled.DecidedAt.IsZero() {
		t.Errorf("Cancel = {status:%s decidedAt:%v}, want CANCELLED with a decision time", cancelled.Status, cancelled.DecidedAt)
	}
	if len(cancelled.Approvers) != 1 || cancelled.Approvers[0].Email != "dana@acme.example" {
		t.Errorf("Cancel returned %d approver(s), want dana", len(cancelled.Approvers))
	}
	if _, err := s.Decide(ctx, DecideInput{RawToken: res.Tokens[0].Raw, Decision: DecisionApprove}); err == nil {
		t.Error("a cancelled approval accepted a decision")
	}
	// Cancelling twice is a failed precondition, not a silent success.
	if _, err := s.Cancel(ctx, entA, res.Approval.ApprovalID); !errors.Is(err, ErrNotPending) {
		t.Errorf("second Cancel = %v, want ErrNotPending", err)
	}
}

// require_authenticated_decider: no token is issued at all, and the authenticated
// approver path is the only way in.
func TestEmuAuthenticatedDeciderPath(t *testing.T) {
	s := newEmulatorStore(t)
	ctx := context.Background()
	seedMember(t, s, entA, "u-dana", "dana@acme.example")

	in := baseInput(entA, "k-authdecider", "dana@acme.example")
	in.RequireAuthenticatedDecider = true
	res, err := s.Create(ctx, in)
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	if len(res.Tokens) != 0 {
		t.Fatalf("minted %d token(s) for an approval that refuses the token path", len(res.Tokens))
	}

	// A non-approver human is refused even though they are in the enterprise.
	if _, err := s.Decide(ctx, DecideInput{
		EnterpriseID: entA, ApprovalID: res.Approval.ApprovalID,
		ActorUserID: "u-somebody-else", Decision: DecisionApprove,
	}); !errors.Is(err, ErrNotAnApprover) {
		t.Errorf("non-approver decide = %v, want ErrNotAnApprover", err)
	}

	// The listed approver, signed in, is admitted, and the audit row names them.
	d, err := s.Decide(ctx, DecideInput{
		EnterpriseID: entA, ApprovalID: res.Approval.ApprovalID,
		ActorUserID: "u-dana", Decision: DecisionApprove,
	})
	if err != nil {
		t.Fatalf("authenticated Decide: %v", err)
	}
	if d.Status != StatusApproved {
		t.Errorf("status = %s, want APPROVED", d.Status)
	}
	if d.Decision.ActorUserID != "u-dana" || d.Decision.ViaToken {
		t.Errorf("audit row = {actor:%q viaToken:%t}, want {u-dana false}", d.Decision.ActorUserID, d.Decision.ViaToken)
	}
}

// An external approver cannot be required to authenticate: they have no account, so
// the approval would list someone who could never decide it.
func TestEmuExternalApproverCannotRequireAuth(t *testing.T) {
	s := newEmulatorStore(t)
	ctx := context.Background()
	seedMember(t, s, entA, "u-dana", "dana@acme.example")
	if _, err := s.AddAllowlistEntry(ctx, entA, AllowlistEmail, "outside@partner.example", "u-dana"); err != nil {
		t.Fatalf("AddAllowlistEntry: %v", err)
	}

	in := baseInput(entA, "k-ext-auth", "outside@partner.example")
	in.RequireAuthenticatedDecider = true
	if _, err := s.Create(ctx, in); !errors.Is(err, ErrExternalApproverNeedsAuth) {
		t.Errorf("Create = %v, want ErrExternalApproverNeedsAuth", err)
	}
}

// Four-eyes: refused at creation when it would leave nobody, and refused at
// decision time for the one person who may not answer.
func TestEmuDistinctApproverRule(t *testing.T) {
	s := newEmulatorStore(t)
	ctx := context.Background()
	seedMember(t, s, entA, "u-dana", "dana@acme.example")
	seedMember(t, s, entA, "u-sam", "sam@acme.example")

	// Sole approver is the creator: no eligible approver, so no approval.
	solo := baseInput(entA, "k-4eyes-solo", "dana@acme.example")
	solo.RequireDistinctApprover = true
	solo.CreatedByUserID = "u-dana"
	solo.CreatedByKeyID = ""
	if _, err := s.Create(ctx, solo); !errors.Is(err, ErrUndecidable) {
		t.Errorf("Create = %v, want ErrUndecidable", err)
	}

	// Two approvers, one of them the creator: creatable, and the creator is barred.
	in := baseInput(entA, "k-4eyes", "dana@acme.example", "sam@acme.example")
	in.RequireDistinctApprover = true
	in.CreatedByUserID = "u-dana"
	in.CreatedByKeyID = ""
	res, err := s.Create(ctx, in)
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	if _, err := s.Decide(ctx, DecideInput{
		EnterpriseID: entA, ApprovalID: res.Approval.ApprovalID,
		ActorUserID: "u-dana", Decision: DecisionApprove,
	}); !errors.Is(err, ErrDistinctApproverRequired) {
		t.Errorf("creator decide = %v, want ErrDistinctApproverRequired", err)
	}
	// The other approver can.
	if _, err := s.Decide(ctx, DecideInput{
		EnterpriseID: entA, ApprovalID: res.Approval.ApprovalID,
		ActorUserID: "u-sam", Decision: DecisionApprove,
	}); err != nil {
		t.Errorf("non-creator approver decide: %v", err)
	}
}

// The threshold above the eligible count is refused as a COUNT comparison, which is
// what makes the check inherit N-of-M unchanged.
func TestEmuThresholdMismatchAndEligibility(t *testing.T) {
	s := newEmulatorStore(t)
	ctx := context.Background()
	seedMember(t, s, entA, "u-a", "a@acme.example")
	seedMember(t, s, entA, "u-b", "b@acme.example")

	in := baseInput(entA, "k-threshold", "a@acme.example", "b@acme.example")
	in.Quorum = QuorumAnyOne
	in.RequiredApprovals = 2 // disagrees with ANY_ONE's derived 1
	if _, err := s.Create(ctx, in); !errors.Is(err, ErrThresholdMismatch) {
		t.Errorf("Create = %v, want ErrThresholdMismatch", err)
	}

	// ALL over two approvers where the creator is one of them and four-eyes removes
	// him: 1 eligible, 2 required.
	in2 := baseInput(entA, "k-threshold2", "a@acme.example", "b@acme.example")
	in2.Quorum = QuorumAll
	in2.RequireDistinctApprover = true
	in2.CreatedByUserID = "u-a"
	in2.CreatedByKeyID = ""
	if _, err := s.Create(ctx, in2); !errors.Is(err, ErrUndecidable) {
		t.Errorf("Create = %v, want ErrUndecidable", err)
	}
}

// An unknown, spent, or foreign token is refused with ONE indistinguishable error,
// so a caller cannot probe which tokens exist.
func TestEmuUnknownTokenIsIndistinguishable(t *testing.T) {
	s := newEmulatorStore(t)
	ctx := context.Background()
	seedMember(t, s, entA, "u-dana", "dana@acme.example")

	if _, err := s.DescribeByToken(ctx, "jennah_apr_never-issued"); !errors.Is(err, ErrTokenUnusable) {
		t.Errorf("unknown token = %v, want ErrTokenUnusable", err)
	}

	res, err := s.Create(ctx, baseInput(entA, "k-tokenhygiene", "dana@acme.example"))
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	// A token presented against a different approval is refused, not resolved to
	// its own.
	other, err := s.Create(ctx, baseInput(entA, "k-tokenhygiene2", "dana@acme.example"))
	if err != nil {
		t.Fatalf("Create 2: %v", err)
	}
	if _, err := s.Decide(ctx, DecideInput{
		RawToken: res.Tokens[0].Raw, ApprovalID: other.Approval.ApprovalID,
		EnterpriseID: entA, Decision: DecisionApprove,
	}); !errors.Is(err, ErrTokenUnusable) {
		t.Errorf("cross-approval token = %v, want ErrTokenUnusable", err)
	}
}

// A freshly created approval's link must work IMMEDIATELY, even when the first read
// is served stale. The emulator cannot manufacture a lagging replica, so the
// property under test is the read PATTERN: weak, then a strong confirmation before
// any refusal.
func TestEmuTokenResolutionConfirmsTheNegative(t *testing.T) {
	s := newEmulatorStore(t)
	ctx := context.Background()
	seedMember(t, s, entA, "u-dana", "dana@acme.example")

	var modes []readMode
	s.onTokenRead = func(m readMode) { modes = append(modes, m) }

	res, err := s.Create(ctx, baseInput(entA, "k-stale", "dana@acme.example"))
	if err != nil {
		t.Fatalf("Create: %v", err)
	}

	// A HIT needs one weak read and no confirmation — the cost belongs on the miss.
	modes = nil
	if _, err := s.DescribeByToken(ctx, res.Tokens[0].Raw); err != nil {
		t.Fatalf("DescribeByToken: %v", err)
	}
	if len(modes) != 1 || modes[0] != readWeak {
		t.Errorf("a resolvable token read %v, want exactly one weak read", modes)
	}

	// A MISS must be confirmed strong before the link is called unusable: for an
	// unauthenticated presenter a false negative is an unrecoverable dead end.
	modes = nil
	if _, err := s.DescribeByToken(ctx, "jennah_apr_definitely-not-real"); !errors.Is(err, ErrTokenUnusable) {
		t.Fatalf("unknown token = %v, want ErrTokenUnusable", err)
	}
	if len(modes) != 2 || modes[0] != readWeak || modes[1] != readStrong {
		t.Errorf("an unresolvable token read %v, want [weak strong]", modes)
	}
}

func TestEmuListPagesAndFilters(t *testing.T) {
	s := newEmulatorStore(t)
	ctx := context.Background()
	seedMember(t, s, entA, "u-dana", "dana@acme.example")

	const n = 5
	var ids []string
	for i := 0; i < n; i++ {
		res, err := s.Create(ctx, baseInput(entA, fmt.Sprintf("k-list-%d", i), "dana@acme.example"))
		if err != nil {
			t.Fatalf("Create %d: %v", i, err)
		}
		ids = append(ids, res.Approval.ApprovalID)
	}

	seen := map[string]bool{}
	tok := ""
	for pages := 0; ; pages++ {
		if pages > n+2 {
			t.Fatal("pagination did not terminate")
		}
		items, next, err := unpage(s.List(ctx, entA, ListFilter{}, 2, tok))
		if err != nil {
			t.Fatalf("List: %v", err)
		}
		for _, it := range items {
			if seen[it.Approval.ApprovalID] {
				t.Errorf("approval %s appeared on two pages", it.Approval.ApprovalID)
			}
			seen[it.Approval.ApprovalID] = true
		}
		if next == "" {
			break
		}
		tok = next
	}
	if len(seen) != n {
		t.Errorf("paged through %d approvals, want %d", len(seen), n)
	}

	// The personal inbox returns only what awaits this user.
	items, _, err := unpage(s.List(ctx, entA, ListFilter{AwaitingUserID: "u-dana"}, 50, ""))
	if err != nil {
		t.Fatalf("List(awaiting): %v", err)
	}
	if len(items) != n {
		t.Errorf("awaiting-me returned %d, want %d", len(items), n)
	}
	items, _, err = unpage(s.List(ctx, entA, ListFilter{AwaitingUserID: "u-nobody"}, 50, ""))
	if err != nil {
		t.Fatalf("List(awaiting other): %v", err)
	}
	if len(items) != 0 {
		t.Errorf("awaiting-somebody-else returned %d, want 0", len(items))
	}

	// Deciding one removes it from that user's queue.
	if _, err := s.Decide(ctx, DecideInput{
		EnterpriseID: entA, ApprovalID: ids[0], ActorUserID: "u-dana", Decision: DecisionApprove,
	}); err != nil {
		t.Fatalf("Decide: %v", err)
	}
	items, _, err = unpage(s.List(ctx, entA, ListFilter{AwaitingUserID: "u-dana"}, 50, ""))
	if err != nil {
		t.Fatalf("List(awaiting after decide): %v", err)
	}
	if len(items) != n-1 {
		t.Errorf("awaiting-me returned %d after one decision, want %d", len(items), n-1)
	}

	// A status filter answers on the EFFECTIVE status.
	items, _, err = unpage(s.List(ctx, entA, ListFilter{Status: StatusApproved}, 50, ""))
	if err != nil {
		t.Fatalf("List(approved): %v", err)
	}
	if len(items) != 1 || items[0].Approval.ApprovalID != ids[0] {
		t.Errorf("approved filter returned %d items, want just the decided one", len(items))
	}
}

// Concurrent sweepers must not double-send. The claim holds the row in the same
// write that takes it, so a second sweeper sees a claimed row as not yet due, and
// there is no lock to leak.
//
// The emulator cannot place these on separate nodes, but it can run them as
// concurrent transactions against one database, which is the mechanism under test:
// the claim is a read-write transaction, so two of them racing must serialize.
func TestEmuConcurrentSweepersDoNotDoubleSend(t *testing.T) {
	s := newEmulatorStore(t)
	ctx := context.Background()

	const approvers = 6
	emails := make([]string, 0, approvers)
	for i := 0; i < approvers; i++ {
		e := fmt.Sprintf("a%d@acme.example", i)
		seedMember(t, s, entA, fmt.Sprintf("u-%d", i), e)
		emails = append(emails, e)
	}
	in := baseInput(entA, "k-concurrent", emails...)
	in.Quorum = QuorumAll
	if _, err := s.Create(ctx, in); err != nil {
		t.Fatalf("Create: %v", err)
	}
	pastHold(s, time.Now())

	// Several sweepers claim at once. Every message must be claimed exactly once
	// across all of them: a message claimed twice is a message SENT twice.
	const sweepers = 4
	type result struct {
		claims []*Delivery
		err    error
	}
	results := make(chan result, sweepers)
	start := make(chan struct{})
	for i := 0; i < sweepers; i++ {
		go func() {
			<-start
			c, err := s.ClaimDeliveries(ctx, 50)
			results <- result{claims: c, err: err}
		}()
	}
	close(start)

	seen := map[string]int{}
	total := 0
	for i := 0; i < sweepers; i++ {
		r := <-results
		if r.err != nil {
			// A losing transaction may abort; that is the mechanism working, not a
			// failure. What must not happen is two sweepers both claiming one row.
			t.Logf("sweeper %d: %v", i, r.err)
			continue
		}
		for _, d := range r.claims {
			seen[d.ApproverID]++
			total++
		}
	}
	for id, n := range seen {
		if n != 1 {
			t.Errorf("approver %s was claimed %d times; each claim sends a message", id, n)
		}
	}
	if total > approvers {
		t.Errorf("claimed %d messages for %d approvers", total, approvers)
	}

	// And every token minted along the way resolves to a DISTINCT approver — a
	// claim must never mint a token against somebody else's row.
	for _, d := range func() []*Delivery { c, _ := s.ClaimDeliveries(ctx, 50); return c }() {
		t.Errorf("a follow-up claim took %s again while its claim was still held", d.ApproverID)
	}
}

// Concurrent expiry passes must materialize exactly one terminal status, and must
// never overwrite a decision a human already recorded.
func TestEmuConcurrentExpiryMaterializesOnce(t *testing.T) {
	s := newEmulatorStore(t)
	ctx := context.Background()
	seedMember(t, s, entA, "u-dana", "dana@acme.example")

	base := time.Now()
	s.SetClock(func() time.Time { return base })
	if _, err := s.Create(ctx, baseInput(entA, "k-concurrent-exp", "dana@acme.example")); err != nil {
		t.Fatalf("Create: %v", err)
	}
	s.SetClock(func() time.Time { return base.Add(2 * time.Hour) })

	const sweepers = 4
	counts := make(chan int, sweepers)
	start := make(chan struct{})
	for i := 0; i < sweepers; i++ {
		go func() {
			<-start
			n, err := s.ClaimExpiries(ctx, 50)
			if err != nil {
				n = 0
			}
			counts <- n
		}()
	}
	close(start)

	total := 0
	for i := 0; i < sweepers; i++ {
		total += <-counts
	}
	if total != 1 {
		t.Errorf("materialized %d times, want exactly 1", total)
	}
}

// STEADY STATE IS EMPTY. Both sweep indexes are NULL_FILTERED on a work marker, so
// once every approval is resolved and every message delivered they hold nothing —
// which is what keeps the sweep's cost proportional to outstanding work rather than
// to how many approvals the platform has ever recorded.
//
// A regression here would be silent: the sweep would still be correct, just
// progressively slower forever.
func TestEmuSweepIndexesAreEmptyAtSteadyState(t *testing.T) {
	s := newEmulatorStore(t)
	ctx := context.Background()
	seedMember(t, s, entA, "u-dana", "dana@acme.example")

	// One decided, one cancelled, one expired: the three ways an approval ends.
	decided, err := s.Create(ctx, baseInput(entA, "k-steady-1", "dana@acme.example"))
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	pastHold(s, time.Now())
	claims, err := s.ClaimDeliveries(ctx, 10)
	if err != nil {
		t.Fatalf("ClaimDeliveries: %v", err)
	}
	for _, d := range claims {
		if err := s.MarkDelivered(ctx, d.EnterpriseID, d.ApprovalID, d.ApproverID); err != nil {
			t.Fatalf("MarkDelivered: %v", err)
		}
	}
	if _, err := s.Decide(ctx, DecideInput{RawToken: decided.Tokens[0].Raw, Decision: DecisionApprove}); err != nil {
		t.Fatalf("Decide: %v", err)
	}

	cancelled, err := s.Create(ctx, baseInput(entA, "k-steady-2", "dana@acme.example"))
	if err != nil {
		t.Fatalf("Create 2: %v", err)
	}
	if _, err := s.Cancel(ctx, entA, cancelled.Approval.ApprovalID); err != nil {
		t.Fatalf("Cancel: %v", err)
	}

	base := time.Now()
	s.SetClock(func() time.Time { return base })
	if _, err := s.Create(ctx, baseInput(entA, "k-steady-3", "dana@acme.example")); err != nil {
		t.Fatalf("Create 3: %v", err)
	}
	s.SetClock(func() time.Time { return base.Add(2 * time.Hour) })

	// Drain: the sweep discharges what the terminal transitions left owed.
	for i := 0; i < 5; i++ {
		if _, err := s.ClaimExpiries(ctx, 100); err != nil {
			t.Fatalf("ClaimExpiries: %v", err)
		}
		claims, err := s.ClaimDeliveries(ctx, 100)
		if err != nil {
			t.Fatalf("ClaimDeliveries: %v", err)
		}
		if len(claims) == 0 {
			break
		}
		// A claim whose approval is no longer pending is discharged by the claim
		// itself (marker cleared, nothing sent); anything still owed is delivered.
		for _, d := range claims {
			if err := s.MarkDelivered(ctx, d.EnterpriseID, d.ApprovalID, d.ApproverID); err != nil {
				t.Fatalf("MarkDelivered: %v", err)
			}
		}
	}

	for _, probe := range []struct{ name, sql string }{
		{"ApproversPendingDelivery", `SELECT COUNT(*) FROM ApprovalApprovers WHERE DeliverAfter IS NOT NULL`},
		{"ApprovalsPendingExpiry", `SELECT COUNT(*) FROM Approvals WHERE ExpirySweepAt IS NOT NULL`},
	} {
		txn := s.snapshot()
		iter := txn.Query(ctx, spanner.Statement{SQL: probe.sql})
		row, err := iter.Next()
		if err != nil {
			iter.Stop()
			txn.Close()
			t.Fatalf("%s probe: %v", probe.name, err)
		}
		var n int64
		if err := row.Columns(&n); err != nil {
			iter.Stop()
			txn.Close()
			t.Fatalf("%s scan: %v", probe.name, err)
		}
		iter.Stop()
		txn.Close()
		if n != 0 {
			t.Errorf("%s holds %d row(s) at steady state; the sweep's cost would grow with table size", probe.name, n)
		}
	}
}

// TWO CONCURRENT CREATES CARRYING ONE REQUEST KEY YIELD ONE APPROVAL. This is the
// property the UNIQUE index exists for, and the one a caller depends on when it
// retries a create it never saw the answer to: without it, a retry that races the
// original emails every approver twice.
func TestEmuConcurrentCreatesYieldOneApproval(t *testing.T) {
	s := newEmulatorStore(t)
	ctx := context.Background()
	seedMember(t, s, entA, "u-dana", "dana@acme.example")

	const racers = 4
	type outcome struct {
		res *CreateResult
		err error
	}
	results := make(chan outcome, racers)
	start := make(chan struct{})
	for i := 0; i < racers; i++ {
		go func() {
			<-start
			r, err := s.Create(ctx, baseInput(entA, "k-race", "dana@acme.example"))
			results <- outcome{res: r, err: err}
		}()
	}
	close(start)

	ids := map[string]bool{}
	tokens := 0
	for i := 0; i < racers; i++ {
		o := <-results
		if o.err != nil {
			t.Fatalf("racer %d failed: %v", i, o.err)
		}
		ids[o.res.Approval.ApprovalID] = true
		tokens += len(o.res.Tokens)
	}
	if len(ids) != 1 {
		t.Errorf("%d distinct approvals created for one request key: %v", len(ids), ids)
	}
	// Exactly one racer minted; every other one absorbed its create as a replay. A
	// token minted per racer would mean a message per racer.
	if tokens != 1 {
		t.Errorf("racers minted %d tokens for one approval; each token is one email", tokens)
	}

	// And the store agrees: one approval, one approver, one live token.
	items, _, err := unpage(s.List(ctx, entA, ListFilter{}, 10, ""))
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if len(items) != 1 {
		t.Errorf("List returned %d approvals, want 1", len(items))
	}
}

// TWO APPROVERS SUBMITTING OPPOSING DECISIONS AT THE SAME INSTANT PRODUCE ONE
// OUTCOME. Serializability gives the single-writer property with no lease and no
// lock; this proves it end to end rather than trusting the transaction shape.
func TestEmuConcurrentOpposingDecisionsYieldOneOutcome(t *testing.T) {
	s := newEmulatorStore(t)
	ctx := context.Background()
	seedMember(t, s, entA, "u-a", "a@acme.example")
	seedMember(t, s, entA, "u-b", "b@acme.example")

	res, err := s.Create(ctx, baseInput(entA, "k-opposing", "a@acme.example", "b@acme.example"))
	if err != nil {
		t.Fatalf("Create: %v", err)
	}

	type outcome struct {
		res *DecideResult
		err error
	}
	results := make(chan outcome, 2)
	start := make(chan struct{})
	for i, d := range []string{DecisionApprove, DecisionReject} {
		go func(tok, decision string) {
			<-start
			r, err := s.Decide(ctx, DecideInput{RawToken: tok, Decision: decision})
			results <- outcome{res: r, err: err}
		}(res.Tokens[i].Raw, d)
	}
	close(start)

	accepted := 0
	var winner string
	for i := 0; i < 2; i++ {
		o := <-results
		if o.err == nil {
			accepted++
			if o.res.Terminal {
				winner = o.res.Status
			}
			continue
		}
		if !errors.Is(o.err, ErrAlreadyDecided) {
			t.Errorf("the losing decision failed with %v, want ErrAlreadyDecided", o.err)
		}
	}
	if accepted != 1 {
		t.Fatalf("%d decisions were accepted; exactly one must win", accepted)
	}

	got, err := s.Get(ctx, entA, res.Approval.ApprovalID)
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if got.EffectiveStatus != winner {
		t.Errorf("stored status %s does not match the accepted decision %s", got.EffectiveStatus, winner)
	}
	// One decision row: the loser recorded nothing at all, rather than recording a
	// decision that did not take effect.
	if len(got.Decisions) != 1 {
		t.Errorf("%d decision rows, want exactly 1", len(got.Decisions))
	}
}

// AN APPROVAL WHOSE STORED RULE THIS BUILD DOES NOT RECOGNIZE IS UNRESOLVABLE. In a
// rolling fleet an older node reads approvals written by a newer one, and a node
// that guessed would record a decision nobody authorized.
//
// The rule is written directly to the row, because a creation cannot produce one —
// which is the point: this is the state a NEWER node creates and this one inherits.
func TestEmuUnrecognizedStoredRuleRefusesTheDecision(t *testing.T) {
	s := newEmulatorStore(t)
	ctx := context.Background()
	seedMember(t, s, entA, "u-dana", "dana@acme.example")

	res, err := s.Create(ctx, baseInput(entA, "k-future-rule", "dana@acme.example"))
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	if _, err := s.sc.Apply(ctx, []*spanner.Mutation{
		spanner.UpdateMap("Approvals", map[string]any{
			"EnterpriseId": entA, "ApprovalId": res.Approval.ApprovalID, "Quorum": "N_OF_M",
		}),
	}); err != nil {
		t.Fatalf("write future rule: %v", err)
	}

	_, err = s.Decide(ctx, DecideInput{RawToken: res.Tokens[0].Raw, Decision: DecisionApprove})
	if !errors.Is(err, ErrInvalidQuorum) {
		t.Fatalf("Decide against an unrecognized stored rule = %v, want ErrInvalidQuorum", err)
	}
	// And the approval is untouched — not resolved under some default.
	got, err := s.Get(ctx, entA, res.Approval.ApprovalID)
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if got.EffectiveStatus != StatusPending {
		t.Errorf("status is %s; an unrecognized rule must leave the approval unresolved", got.EffectiveStatus)
	}
	if len(got.Decisions) != 0 {
		t.Errorf("%d decision row(s) recorded against an unresolvable approval", len(got.Decisions))
	}
}

// A TRANSIENT FAILURE RETRIES AND THEN SUCCEEDS; an exhausted attempt budget ends
// terminally with the reason retained.
func TestEmuTransientDeliveryRetriesThenSucceeds(t *testing.T) {
	s := newEmulatorStore(t)
	ctx := context.Background()
	seedMember(t, s, entA, "u-dana", "dana@acme.example")

	base := time.Now()
	s.SetClock(func() time.Time { return base })
	res, err := s.Create(ctx, baseInput(entA, "k-transient", "dana@acme.example"))
	if err != nil {
		t.Fatalf("Create: %v", err)
	}

	claimedAt := pastHold(s, base)
	claims, err := s.ClaimDeliveries(ctx, 10)
	if err != nil || len(claims) != 1 {
		t.Fatalf("ClaimDeliveries = (%d, %v)", len(claims), err)
	}
	d := claims[0]
	if err := s.MarkFailed(ctx, d.EnterpriseID, d.ApprovalID, d.ApproverID, d.Attempts, FailureTransient, errors.New("throttled")); err != nil {
		t.Fatalf("MarkFailed: %v", err)
	}

	// Still owed, and not yet due: the failure scheduled the backoff.
	if again, err := s.ClaimDeliveries(ctx, 10); err != nil || len(again) != 0 {
		t.Fatalf("a transiently failed row was re-claimed before its backoff elapsed (%d, %v)", len(again), err)
	}
	// Past the backoff, it comes due again on its own — no operator action.
	s.SetClock(func() time.Time { return claimedAt.Add(backoffFor(0) + time.Second) })
	retry, err := s.ClaimDeliveries(ctx, 10)
	if err != nil || len(retry) != 1 {
		t.Fatalf("the transiently failed row did not come due again (%d, %v)", len(retry), err)
	}
	if retry[0].RawToken == d.RawToken {
		t.Error("the retry re-used the first attempt's token; each claim mints its own")
	}
	if err := s.MarkDelivered(ctx, d.EnterpriseID, d.ApprovalID, d.ApproverID); err != nil {
		t.Fatalf("MarkDelivered: %v", err)
	}

	got, err := s.Get(ctx, entA, res.Approval.ApprovalID)
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	ap := got.Approval.Approvers[0]
	if ap.DeliveryState != DeliveryDelivered {
		t.Errorf("state = %s, want DELIVERED after a successful retry", ap.DeliveryState)
	}
	if ap.DeliveryAttempts < 2 {
		t.Errorf("attempts = %d, want at least 2 (the failure and the retry)", ap.DeliveryAttempts)
	}
	// BOTH tokens still resolve: nothing a retry minted invalidated what came before.
	for name, tok := range map[string]string{"first": d.RawToken, "retry": retry[0].RawToken} {
		if _, err := s.DescribeByToken(ctx, tok); err != nil {
			t.Errorf("%s attempt's token no longer resolves: %v", name, err)
		}
	}
}

// An exhausted attempt budget ends terminally, with the provider's reason kept.
func TestEmuExhaustedAttemptsEndTerminally(t *testing.T) {
	s := newEmulatorStore(t)
	ctx := context.Background()
	seedMember(t, s, entA, "u-dana", "dana@acme.example")

	base := time.Now()
	s.SetClock(func() time.Time { return base })
	// A LONG TTL, deliberately: the attempt budget takes tens of minutes of
	// simulated time to exhaust, and an approval that expired part-way through
	// would have its remaining obligations discharged by the claim rather than
	// retried — which is correct behaviour, and would silently make this test
	// measure the wrong thing.
	in := baseInput(entA, "k-exhausted", "dana@acme.example")
	in.TTL = MaxTTL
	res, err := s.Create(ctx, in)
	if err != nil {
		t.Fatalf("Create: %v", err)
	}

	// The first claim waits out the creating request's hold on its inline attempt.
	elapsed := deliveryClaimHold
	for attempt := int64(0); attempt < MaxDeliveryAttempts; attempt++ {
		elapsed += backoffFor(attempt) + time.Second
		at := base.Add(elapsed)
		s.SetClock(func() time.Time { return at })
		claims, err := s.ClaimDeliveries(ctx, 10)
		if err != nil {
			t.Fatalf("claim %d: %v", attempt, err)
		}
		if len(claims) == 0 {
			break
		}
		d := claims[0]
		if err := s.MarkFailed(ctx, d.EnterpriseID, d.ApprovalID, d.ApproverID, d.Attempts, FailureTransient, errors.New("throttled again")); err != nil {
			t.Fatalf("MarkFailed %d: %v", attempt, err)
		}
	}

	got, err := s.Get(ctx, entA, res.Approval.ApprovalID)
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	ap := got.Approval.Approvers[0]
	if ap.DeliveryState != DeliveryFailed {
		t.Errorf("state = %s after %d attempts, want FAILED", ap.DeliveryState, MaxDeliveryAttempts)
	}
	if ap.LastDeliveryError == "" {
		t.Error("the provider's reason was not retained; an operator sees only silence")
	}
	if !ap.DeliverAfter.IsZero() {
		t.Error("a terminally failed delivery is still armed; it would retry forever")
	}
	// The APPROVAL is unaffected: undelivered is not undecided.
	if got.EffectiveStatus != StatusPending {
		t.Errorf("approval status = %s; a failed notification must not decide anything", got.EffectiveStatus)
	}
}

// The pending ceiling counts what is genuinely outstanding: a slot frees the moment
// an approval becomes terminal, and — critically — the moment its deadline passes,
// without waiting for a sweep. Counting stored PENDING would hold a slot hostage to
// a background pass.
func TestEmuPendingCountFreesOnTerminalAndOnExpiry(t *testing.T) {
	s := newEmulatorStore(t)
	ctx := context.Background()
	seedMember(t, s, entA, "u-dana", "dana@acme.example")

	base := time.Now()
	s.SetClock(func() time.Time { return base })

	decided, err := s.Create(ctx, baseInput(entA, "k-count-1", "dana@acme.example"))
	if err != nil {
		t.Fatalf("Create 1: %v", err)
	}
	if _, err := s.Create(ctx, baseInput(entA, "k-count-2", "dana@acme.example")); err != nil {
		t.Fatalf("Create 2: %v", err)
	}
	assertPending := func(want int64, why string) {
		t.Helper()
		got, err := s.CountPending(ctx, entA)
		if err != nil {
			t.Fatalf("CountPending: %v", err)
		}
		if got != want {
			t.Errorf("CountPending = %d, want %d (%s)", got, want, why)
		}
	}
	assertPending(2, "two live approvals")

	if _, err := s.Decide(ctx, DecideInput{RawToken: decided.Tokens[0].Raw, Decision: DecisionApprove}); err != nil {
		t.Fatalf("Decide: %v", err)
	}
	assertPending(1, "a decided approval frees its slot")

	// Past the deadline, with NO sweep run: the remaining approval is terminal, so
	// its slot is free too.
	s.SetClock(func() time.Time { return base.Add(2 * time.Hour) })
	assertPending(0, "an expired approval frees its slot without a sweeper")
}

// The notification ceiling counts RESENDS, or it would be trivially evadable.
func TestEmuNotificationCountIncludesResends(t *testing.T) {
	s := newEmulatorStore(t)
	ctx := context.Background()
	seedMember(t, s, entA, "u-a", "a@acme.example")
	seedMember(t, s, entA, "u-b", "b@acme.example")

	res, err := s.Create(ctx, baseInput(entA, "k-notif", "a@acme.example", "b@acme.example"))
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	n, err := s.CountNotificationsThisMonth(ctx, entA)
	if err != nil {
		t.Fatalf("CountNotificationsThisMonth: %v", err)
	}
	if n != 2 {
		t.Fatalf("count = %d after a two-approver creation, want 2", n)
	}

	if _, err := s.Resend(ctx, entA, res.Approval.ApprovalID, ""); err != nil {
		t.Fatalf("Resend: %v", err)
	}
	if _, err := s.ClaimDeliveries(ctx, 10); err != nil {
		t.Fatalf("ClaimDeliveries: %v", err)
	}
	after, err := s.CountNotificationsThisMonth(ctx, entA)
	if err != nil {
		t.Fatalf("CountNotificationsThisMonth: %v", err)
	}
	if after != 4 {
		t.Errorf("count = %d after resending to both approvers, want 4; a resend that did not "+
			"count would make the ceiling evadable", after)
	}
}

// An approval requiring an authenticated decider mints no token, and its messages
// count exactly as a link-decided approval's do: the first send and a resend each
// count (add-free-tier, design D6e). Before ApprovalSends they counted nothing.
func TestEmuNotificationCountIncludesAuthenticatedDecider(t *testing.T) {
	s := newEmulatorStore(t)
	ctx := context.Background()
	seedMember(t, s, entB, "u-ed", "ed@acme.example")

	in := baseInput(entB, "k-authnotif", "ed@acme.example")
	in.RequireAuthenticatedDecider = true
	res, err := s.Create(ctx, in)
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	if len(res.Tokens) != 0 {
		t.Fatalf("precondition: an authenticated-decider approval must mint no token, got %d", len(res.Tokens))
	}
	if n, _ := s.CountNotificationsThisMonth(ctx, entB); n != 1 {
		t.Fatalf("count = %d after creating an authenticated-decider approval, want 1", n)
	}
	if _, err := s.Resend(ctx, entB, res.Approval.ApprovalID, ""); err != nil {
		t.Fatalf("Resend: %v", err)
	}
	if _, err := s.ClaimDeliveries(ctx, 10); err != nil {
		t.Fatalf("ClaimDeliveries: %v", err)
	}
	if n, _ := s.CountNotificationsThisMonth(ctx, entB); n != 2 {
		t.Fatalf("count = %d after a resend, want 2; the decider requirement must not hide mail", n)
	}

	// A send claimed last month is outside this month's window.
	now := time.Now().UTC()
	lastMonth := time.Date(now.Year(), now.Month(), 1, 0, 0, 0, 0, time.UTC).Add(-time.Hour)
	if _, err := s.sc.Apply(ctx, []*spanner.Mutation{spanner.Insert("ApprovalSends",
		[]string{"EnterpriseId", "SentAt", "ApprovalId", "ApproverId", "Attempt"},
		[]any{entB, lastMonth, "old-approval", "old-approver", int64(0)})}); err != nil {
		t.Fatalf("insert last month's send: %v", err)
	}
	if n, _ := s.CountNotificationsThisMonth(ctx, entB); n != 2 {
		t.Fatalf("count = %d, want 2: last month's send must not count this month", n)
	}
}
