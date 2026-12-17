// Package conformance verifies that any approvals.Backend satisfies the
// approvals control-plane contract across Cloud Spanner and PostgreSQL.
package conformance

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/alphauslabs/jennah/pkg/approvals"
	"github.com/google/uuid"
)

// Env provides a fresh approvals.Backend plus a helper to seed enterprise
// members for membership-based addressability tests.
type Env struct {
	Store      approvals.Backend
	SeedMember func(t *testing.T, enterpriseID, userID, email string)
}

// Run executes the shared approvals.Backend conformance suite.
func Run(t *testing.T, newEnv func(t *testing.T) Env) {
	t.Helper()
	ctx := context.Background()

	t.Run("AllowlistAndAddressability", func(t *testing.T) {
		env := newEnv(t)
		ent := "ent-" + uuid.NewString()
		env.SeedMember(t, ent, "u-alice", "Alice@Corp.example")

		addr, ext, err := env.Store.IsAddressable(ctx, ent, "alice@corp.example")
		if err != nil || !addr || ext {
			t.Fatalf("member IsAddressable = (%v, %v, %v), want (true, false, nil)", addr, ext, err)
		}
		addr, ext, err = env.Store.IsAddressable(ctx, ent, "outsider@partner.example")
		if err != nil || addr || ext {
			t.Fatalf("unlisted outsider IsAddressable = (%v, %v, %v), want (false, false, nil)", addr, ext, err)
		}

		// Adding a domain entry normalizes leading "@".
		e1, err := env.Store.AddAllowlistEntry(ctx, ent, approvals.AllowlistDomain, "@Partner.Example", "u-alice")
		if err != nil {
			t.Fatalf("AddAllowlistEntry domain: %v", err)
		}
		if e1.Value != "partner.example" {
			t.Fatalf("normalized domain = %q, want partner.example", e1.Value)
		}
		// Idempotent re-add returns the same entry.
		e1Dup, err := env.Store.AddAllowlistEntry(ctx, ent, approvals.AllowlistDomain, "partner.example", "u-alice")
		if err != nil || e1Dup.EntryID != e1.EntryID {
			t.Fatalf("idempotent re-add = (%+v, %v), want EntryID=%s", e1Dup, err, e1.EntryID)
		}

		e2, err := env.Store.AddAllowlistEntry(ctx, ent, approvals.AllowlistEmail, "Bob@Vendor.Example", "u-alice")
		if err != nil {
			t.Fatalf("AddAllowlistEntry email: %v", err)
		}

		addr, ext, err = env.Store.IsAddressable(ctx, ent, "someone@partner.example")
		if err != nil || !addr || !ext {
			t.Fatalf("domain-allowlisted IsAddressable = (%v, %v, %v), want (true, true, nil)", addr, ext, err)
		}
		addr, ext, err = env.Store.IsAddressable(ctx, ent, "bob@vendor.example")
		if err != nil || !addr || !ext {
			t.Fatalf("email-allowlisted IsAddressable = (%v, %v, %v), want (true, true, nil)", addr, ext, err)
		}

		// Paginate with pageSize=1 across the 2 entries.
		p1, tok, err := env.Store.ListAllowlist(ctx, ent, 1, "")
		if err != nil || len(p1) != 1 || tok == "" {
			t.Fatalf("ListAllowlist page1 = (%d, %q, %v)", len(p1), tok, err)
		}
		p2, tok2, err := env.Store.ListAllowlist(ctx, ent, 1, tok)
		if err != nil || len(p2) != 1 || tok2 != "" {
			t.Fatalf("ListAllowlist page2 = (%d, %q, %v)", len(p2), tok2, err)
		}

		if err := env.Store.RemoveAllowlistEntry(ctx, ent, e2.EntryID); err != nil {
			t.Fatalf("RemoveAllowlistEntry: %v", err)
		}
		if err := env.Store.RemoveAllowlistEntry(ctx, ent, e2.EntryID); !errors.Is(err, approvals.ErrNotFound) {
			t.Fatalf("RemoveAllowlistEntry twice err = %v, want ErrNotFound", err)
		}
	})

	t.Run("GatewayApprovals", func(t *testing.T) { testGatewayApprovals(t, newEnv(t)) })

	t.Run("CreateReplayConflictAndConcurrentRace", func(t *testing.T) {
		env := newEnv(t)
		ent := "ent-" + uuid.NewString()
		env.SeedMember(t, ent, "u-alice", "alice@corp.example")

		// Agent-less approval (AgentID == "") verifies NULL uniqueness handling.
		in := approvals.CreateInput{
			EnterpriseID: ent,
			RequestKey:   "req-null-agent",
			Title:        "Approve prod deploy",
			Summary:      "Release v2.0",
			Approvers:    []approvals.ApproverInput{{Email: "alice@corp.example"}},
			Quorum:       approvals.QuorumAnyOne,
			TTL:          time.Hour,
		}
		r1, err := env.Store.Create(ctx, in)
		if err != nil {
			t.Fatalf("Create: %v", err)
		}
		if r1.AlreadyExisted || len(r1.Tokens) != 1 {
			t.Fatalf("unexpected CreateResult: existed=%v tokens=%d", r1.AlreadyExisted, len(r1.Tokens))
		}

		// Exact replay returns the same approval with no new tokens.
		r2, err := env.Store.Create(ctx, in)
		if err != nil {
			t.Fatalf("Create replay: %v", err)
		}
		if !r2.AlreadyExisted || r2.Approval.ApprovalID != r1.Approval.ApprovalID || len(r2.Tokens) != 0 {
			t.Fatalf("unexpected replay result: %+v", r2)
		}

		// Same key with changed content returns ErrRequestKeyConflict.
		changed := in
		changed.Title = "Different question"
		if _, err := env.Store.Create(ctx, changed); !errors.Is(err, approvals.ErrRequestKeyConflict) {
			t.Fatalf("changed replay err = %v, want ErrRequestKeyConflict", err)
		}

		// Concurrent creates with the same key mint exactly one approval.
		raceIn := in
		raceIn.RequestKey = "req-race-" + uuid.NewString()
		const workers = 6
		var wg sync.WaitGroup
		ids := make(chan string, workers)
		errs := make(chan error, workers)
		for i := 0; i < workers; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				res, err := env.Store.Create(ctx, raceIn)
				if err != nil {
					errs <- err
					return
				}
				ids <- res.Approval.ApprovalID
			}()
		}
		wg.Wait()
		close(ids)
		close(errs)
		for err := range errs {
			t.Fatalf("concurrent Create failed: %v", err)
		}
		seenID := ""
		for id := range ids {
			if seenID == "" {
				seenID = id
			} else if id != seenID {
				t.Fatalf("concurrent Create minted two distinct approvals: %s vs %s", seenID, id)
			}
		}
	})

	t.Run("DecideAllQuorumVetoAndFourEyes", func(t *testing.T) {
		env := newEnv(t)
		ent := "ent-" + uuid.NewString()
		env.SeedMember(t, ent, "u-creator", "creator@corp.example")
		env.SeedMember(t, ent, "u-alice", "alice@corp.example")
		env.SeedMember(t, ent, "u-bob", "bob@corp.example")

		// ALL quorum with two approvers plus four-eyes rule.
		res, err := env.Store.Create(ctx, approvals.CreateInput{
			EnterpriseID:            ent,
			RequestKey:              "req-all-1",
			Title:                   "Wire transfer",
			Approvers:               []approvals.ApproverInput{{Email: "alice@corp.example"}, {Email: "bob@corp.example"}},
			Quorum:                  approvals.QuorumAll,
			RequireDistinctApprover: true,
			CreatedByUserID:         "u-creator",
			TTL:                     time.Hour,
		})
		if err != nil {
			t.Fatalf("Create ALL: %v", err)
		}

		// DescribeByToken is read-only and never spends the token.
		aliceTok := tokenFor(t, res.Tokens, "alice@corp.example")
		bobTok := tokenFor(t, res.Tokens, "bob@corp.example")
		desc, err := env.Store.DescribeByToken(ctx, aliceTok)
		if err != nil || !desc.Decidable || desc.EffectiveStatus != approvals.StatusPending {
			t.Fatalf("DescribeByToken = (%+v, %v)", desc, err)
		}

		// Cross-tenant Get must return ErrNotFound.
		if _, err := env.Store.Get(ctx, ent+"-other", res.Approval.ApprovalID); !errors.Is(err, approvals.ErrNotFound) {
			t.Fatalf("cross-tenant Get err = %v, want ErrNotFound", err)
		}

		// First approval keeps status PENDING (1/2).
		d1, err := env.Store.Decide(ctx, approvals.DecideInput{
			RawToken: aliceTok,
			Decision: approvals.DecisionApprove,
			Comment:  "looks good",
		})
		if err != nil || d1.Terminal || d1.Status != approvals.StatusPending || d1.Approval.ApprovalsRecorded != 1 {
			t.Fatalf("first Decide = (%+v, %v)", d1, err)
		}
		// Alice cannot spend her token a second time.
		if _, err := env.Store.Decide(ctx, approvals.DecideInput{
			RawToken: aliceTok,
			Decision: approvals.DecisionApprove,
		}); !errors.Is(err, approvals.ErrAlreadyDecided) {
			t.Fatalf("repeat Alice Decide err = %v, want ErrAlreadyDecided", err)
		}

		// Non-approver authenticated user is refused with ErrNotAnApprover.
		if _, err := env.Store.Decide(ctx, approvals.DecideInput{
			EnterpriseID: ent,
			ApprovalID:   res.Approval.ApprovalID,
			ActorUserID:  "u-creator",
			Decision:     approvals.DecisionApprove,
		}); !errors.Is(err, approvals.ErrNotAnApprover) {
			t.Fatalf("non-approver Decide err = %v, want ErrNotAnApprover", err)
		}

		// Second approval completes the ALL quorum (2/2 -> APPROVED).
		d2, err := env.Store.Decide(ctx, approvals.DecideInput{
			RawToken: bobTok,
			Decision: approvals.DecisionApprove,
		})
		if err != nil || !d2.Terminal || d2.Status != approvals.StatusApproved || d2.Approval.DecidedAt.IsZero() {
			t.Fatalf("second Decide = (%+v, %v)", d2, err)
		}

		got, err := env.Store.Get(ctx, ent, res.Approval.ApprovalID)
		if err != nil || got.EffectiveStatus != approvals.StatusApproved || len(got.Decisions) != 2 {
			t.Fatalf("Get after APPROVED = (%+v, %v)", got, err)
		}

		// Cancel on terminal approval returns ErrNotPending.
		if _, err := env.Store.Cancel(ctx, ent, res.Approval.ApprovalID); !errors.Is(err, approvals.ErrNotPending) {
			t.Fatalf("Cancel settled err = %v, want ErrNotPending", err)
		}

		// Four-eyes refusal when creator is one of two ANY_ONE approvers.
		feRes, err := env.Store.Create(ctx, approvals.CreateInput{
			EnterpriseID:            ent,
			RequestKey:              "req-four-eyes",
			Title:                   "Self-check",
			Approvers:               []approvals.ApproverInput{{Email: "creator@corp.example"}, {Email: "alice@corp.example"}},
			Quorum:                  approvals.QuorumAnyOne,
			RequireDistinctApprover: true,
			CreatedByUserID:         "u-creator",
			TTL:                     time.Hour,
		})
		if err != nil {
			t.Fatalf("Create four-eyes: %v", err)
		}
		if _, err := env.Store.Decide(ctx, approvals.DecideInput{
			EnterpriseID: ent,
			ApprovalID:   feRes.Approval.ApprovalID,
			ActorUserID:  "u-creator",
			Decision:     approvals.DecisionApprove,
		}); !errors.Is(err, approvals.ErrDistinctApproverRequired) {
			t.Fatalf("four-eyes self-decide err = %v, want ErrDistinctApproverRequired", err)
		}
	})

	t.Run("QuestionAnswerAndConcurrentDecisionSerialization", func(t *testing.T) {
		env := newEnv(t)
		ent := "ent-" + uuid.NewString()
		env.SeedMember(t, ent, "u-alice", "alice@corp.example")
		env.SeedMember(t, ent, "u-bob", "bob@corp.example")

		qRes, err := env.Store.Create(ctx, approvals.CreateInput{
			EnterpriseID: ent,
			RequestKey:   "req-question-1",
			Kind:         approvals.KindQuestion,
			Title:        "Which region?",
			Question: &approvals.Question{
				Choices: []approvals.Choice{
					{ID: "us", Label: "US East"},
					{ID: "jp", Label: "Tokyo"},
				},
				AllowFreeText: true,
			},
			Approvers: []approvals.ApproverInput{{Email: "alice@corp.example"}, {Email: "bob@corp.example"}},
			TTL:       time.Hour,
		})
		if err != nil {
			t.Fatalf("Create question: %v", err)
		}

		// Concurrent opposing decisions: exactly one must win, the other gets ErrAlreadyDecided.
		var wg sync.WaitGroup
		results := make(chan error, 2)
		wg.Add(2)
		go func() {
			defer wg.Done()
			_, err := env.Store.Decide(ctx, approvals.DecideInput{
				RawToken: tokenFor(t, qRes.Tokens, "alice@corp.example"),
				Decision: approvals.DecisionAnswer,
				Answer:   &approvals.Answer{ChoiceIDs: []string{"jp"}, Text: "low latency"},
			})
			results <- err
		}()
		go func() {
			defer wg.Done()
			_, err := env.Store.Decide(ctx, approvals.DecideInput{
				RawToken: tokenFor(t, qRes.Tokens, "bob@corp.example"),
				Decision: approvals.DecisionReject,
			})
			results <- err
		}()
		wg.Wait()
		close(results)

		wins, already := 0, 0
		for err := range results {
			switch {
			case err == nil:
				wins++
			case errors.Is(err, approvals.ErrAlreadyDecided):
				already++
			default:
				t.Fatalf("unexpected concurrent Decide error: %v", err)
			}
		}
		if wins != 1 || already != 1 {
			t.Fatalf("concurrent Decide outcomes: wins=%d already=%d, want 1 and 1", wins, already)
		}

		got, err := env.Store.Get(ctx, ent, qRes.Approval.ApprovalID)
		if err != nil {
			t.Fatalf("Get question: %v", err)
		}
		if got.EffectiveStatus == approvals.StatusAnswered {
			if got.Approval.Answer == nil || len(got.Approval.Answer.ChoiceLabels) != 1 || got.Approval.Answer.ChoiceLabels[0] != "Tokyo" {
				t.Fatalf("expected hydrated answer label Tokyo, got %+v", got.Approval.Answer)
			}
		}
	})

	t.Run("ExpiryDeliveryOutboxListAndCounts", func(t *testing.T) {
		env := newEnv(t)
		base := time.Now().UTC().Truncate(time.Microsecond)
		now := base
		env.Store.SetClock(func() time.Time { return now })

		ent := "ent-" + uuid.NewString()
		env.SeedMember(t, ent, "u-alice", "alice@corp.example")

		// Auth-decider approval has no inline token and is immediately due for ClaimDeliveries.
		rAuth, err := env.Store.Create(ctx, approvals.CreateInput{
			EnterpriseID:                ent,
			AgentID:                     "agent-1",
			RequestKey:                  "deploy/a",
			Title:                       "Auth required deploy",
			Approvers:                   []approvals.ApproverInput{{Email: "alice@corp.example"}},
			Quorum:                      approvals.QuorumAnyOne,
			RequireAuthenticatedDecider: true,
			TTL:                         10 * time.Minute,
			OnExpire:                    approvals.OnExpireExpire,
		})
		if err != nil {
			t.Fatalf("Create auth-decider: %v", err)
		}
		if len(rAuth.Tokens) != 0 {
			t.Fatalf("expected 0 tokens for RequireAuthenticatedDecider, got %d", len(rAuth.Tokens))
		}

		// ClaimDeliveries claims it, ReleaseClaims returns it, ClaimApproval re-claims it.
		claims, err := env.Store.ClaimDeliveries(ctx, 10)
		if err != nil {
			t.Fatalf("ClaimDeliveries: %v", err)
		}
		var mine *approvals.Delivery
		for _, c := range claims {
			if c.ApprovalID == rAuth.Approval.ApprovalID {
				mine = c
				break
			}
		}
		if mine == nil {
			t.Fatalf("expected ClaimDeliveries to claim %s", rAuth.Approval.ApprovalID)
		}
		rel, err := env.Store.ReleaseClaims(ctx, []*approvals.Delivery{mine})
		if err != nil || rel != 1 {
			t.Fatalf("ReleaseClaims = (%d, %v), want (1, nil)", rel, err)
		}
		reclaimed, err := env.Store.ClaimApproval(ctx, ent, rAuth.Approval.ApprovalID, []string{mine.ApproverID})
		if err != nil || len(reclaimed) != 1 {
			t.Fatalf("ClaimApproval = (%d, %v), want (1, nil)", len(reclaimed), err)
		}

		// MarkDelivered must not be overwritten by a subsequent MarkFailed.
		if err := env.Store.MarkDelivered(ctx, ent, rAuth.Approval.ApprovalID, mine.ApproverID); err != nil {
			t.Fatalf("MarkDelivered: %v", err)
		}
		if err := env.Store.MarkFailed(ctx, ent, rAuth.Approval.ApprovalID, mine.ApproverID, 1, approvals.FailureRecipient, fmt.Errorf("late bounce")); err != nil {
			t.Fatalf("MarkFailed after delivered: %v", err)
		}
		gotDelivered, err := env.Store.Get(ctx, ent, rAuth.Approval.ApprovalID)
		if err != nil || gotDelivered.Approval.Approvers[0].DeliveryState != approvals.DeliveryDelivered {
			t.Fatalf("expected DeliveryState to stay DELIVERED, got %+v (%v)", gotDelivered, err)
		}

		// Resend re-arms delivery to PENDING.
		rearmed, err := env.Store.Resend(ctx, ent, rAuth.Approval.ApprovalID, mine.ApproverID)
		if err != nil || len(rearmed) != 1 || rearmed[0].DeliveryState != approvals.DeliveryPending {
			t.Fatalf("Resend = (%+v, %v)", rearmed, err)
		}

		// Counts before expiry.
		pending, err := env.Store.CountPending(ctx, ent)
		if err != nil || pending != 1 {
			t.Fatalf("CountPending = (%d, %v), want (1, nil)", pending, err)
		}
		sends, err := env.Store.CountNotificationsThisMonth(ctx, ent)
		if err != nil || sends < 2 {
			t.Fatalf("CountNotificationsThisMonth = (%d, %v), want >= 2", sends, err)
		}

		// List newest-first with filters (AgentID + RequestKeyPrefix + AwaitingUserID).
		page, err := env.Store.List(ctx, ent, approvals.ListFilter{
			AgentID:          "agent-1",
			RequestKeyPrefix: "deploy/",
			AwaitingUserID:   "u-alice",
			Status:           approvals.StatusPending,
		}, 10, "")
		if err != nil || len(page.Items) != 1 || page.Items[0].Approval.ApprovalID != rAuth.Approval.ApprovalID {
			t.Fatalf("List filtered = (%+v, %v)", page, err)
		}

		// Advance clock past deadline and materialize expiry.
		beforeExpire := time.Now().UTC().Add(-time.Second)
		now = base.Add(15 * time.Minute)
		pendingAfter, err := env.Store.CountPending(ctx, ent)
		if err != nil || pendingAfter != 0 {
			t.Fatalf("CountPending past deadline = (%d, %v), want (0, nil)", pendingAfter, err)
		}
		expired, err := env.Store.ClaimExpiries(ctx, 50)
		if err != nil || expired < 1 {
			t.Fatalf("ClaimExpiries = (%d, %v), want >= 1", expired, err)
		}

		// Settlement-order List with DecidedAfter returns the materialized EXPIRED row and a Resume token.
		settled, err := env.Store.List(ctx, ent, approvals.ListFilter{
			DecidedAfter: beforeExpire,
		}, 10, "")
		if err != nil || len(settled.Items) != 1 || settled.Items[0].EffectiveStatus != approvals.StatusExpired || settled.Resume == "" {
			t.Fatalf("settlement List = (%+v, %v)", settled, err)
		}

		// DeleteEnterprise cleans up all rows for the enterprise.
		if err := env.Store.DeleteEnterprise(ctx, ent); err != nil {
			t.Fatalf("DeleteEnterprise: %v", err)
		}
		if _, err := env.Store.Get(ctx, ent, rAuth.Approval.ApprovalID); !errors.Is(err, approvals.ErrNotFound) {
			t.Fatalf("Get after DeleteEnterprise err = %v, want ErrNotFound", err)
		}
	})
}

func tokenFor(t *testing.T, tokens []approvals.MintedToken, email string) string {
	t.Helper()
	for _, tok := range tokens {
		if tok.Email == email {
			return tok.Raw
		}
	}
	t.Fatalf("no minted token for %s", email)
	return ""
}
