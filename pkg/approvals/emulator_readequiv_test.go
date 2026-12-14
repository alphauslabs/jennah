package approvals

import (
	"context"
	"errors"
	"reflect"
	"sort"
	"testing"
	"time"

	"cloud.google.com/go/spanner"
)

// Equivalence of the single-statement reads (batch-approval-reads) with the
// per-approval readers they replaced. The reference is built from readApproval,
// readApprovers, and readDecisions on one snapshot, which is exactly what Get did
// before the change, so these tests pinned the old behavior first and now hold the
// new statements to it.
//
//	SPANNER_EMULATOR_HOST=localhost:9010 go test ./internal/approvals/ -run TestEmuReadEquiv -v

// referenceGet is the pre-change Get: three queries on one snapshot.
func referenceGet(t *testing.T, s *Store, entID, approvalID string) *GetResult {
	t.Helper()
	ctx := context.Background()
	txn := s.snapshot()
	defer txn.Close()
	a, err := readApproval(ctx, txn, entID, approvalID)
	if err != nil || a == nil {
		t.Fatalf("reference readApproval %s: %v (found=%t)", approvalID, err, a != nil)
	}
	if a.Approvers, err = readApprovers(ctx, txn, entID, approvalID); err != nil {
		t.Fatalf("reference readApprovers: %v", err)
	}
	decisions, err := readDecisions(ctx, txn, entID, approvalID)
	if err != nil {
		t.Fatalf("reference readDecisions: %v", err)
	}
	a.Answer = answerFrom(a, decisions)
	return &GetResult{Approval: a, Decisions: decisions, EffectiveStatus: a.EffectiveStatus(s.clock())}
}

// seedReadFixtures creates the approvals every equivalence test reads: a pending
// approval whose approvers include an external one (NULL UserId) and never-attempted
// deliveries (NULL delivery fields), an ALL approval approved then rejected (two
// decisions to order), an answered question, and an untouched approval with no
// decisions. It returns their ids in that order, plus the question's tokens.
func seedReadFixtures(t *testing.T, s *Store) (ids []string, questionTokens []MintedToken) {
	t.Helper()
	ctx := context.Background()
	seedMember(t, s, entA, "u-a", "a@acme.example")
	seedMember(t, s, entA, "u-b", "b@acme.example")
	seedMember(t, s, entA, "u-c", "c@acme.example")
	if _, err := s.AddAllowlistEntry(ctx, entA, AllowlistEmail, "ext@partner.example", "u-a"); err != nil {
		t.Fatalf("allowlist: %v", err)
	}

	pending, err := s.Create(ctx, baseInput(entA, "eq-pending", "c@acme.example", "ext@partner.example", "a@acme.example"))
	if err != nil {
		t.Fatalf("create pending: %v", err)
	}

	allIn := baseInput(entA, "eq-rejected", "a@acme.example", "b@acme.example")
	allIn.Quorum = QuorumAll
	rejected, err := s.Create(ctx, allIn)
	if err != nil {
		t.Fatalf("create rejected: %v", err)
	}
	if _, err := s.Decide(ctx, DecideInput{RawToken: rejected.Tokens[0].Raw, Decision: DecisionApprove, Comment: "ok by me"}); err != nil {
		t.Fatalf("approve: %v", err)
	}
	if _, err := s.Decide(ctx, DecideInput{RawToken: rejected.Tokens[1].Raw, Decision: DecisionReject}); err != nil {
		t.Fatalf("reject: %v", err)
	}

	q := abQuestion()
	q.AllowFreeText = true
	question, err := s.Create(ctx, questionInput(entA, "eq-question", q, "a@acme.example", "b@acme.example"))
	if err != nil {
		t.Fatalf("create question: %v", err)
	}
	if _, err := s.Decide(ctx, DecideInput{
		RawToken: question.Tokens[1].Raw, Decision: DecisionAnswer,
		Answer: &Answer{ChoiceIDs: []string{"b"}, Text: "ship it"},
	}); err != nil {
		t.Fatalf("answer: %v", err)
	}

	untouched, err := s.Create(ctx, baseInput(entA, "eq-untouched", "b@acme.example"))
	if err != nil {
		t.Fatalf("create untouched: %v", err)
	}

	return []string{
		pending.Approval.ApprovalID, rejected.Approval.ApprovalID,
		question.Approval.ApprovalID, untouched.Approval.ApprovalID,
	}, question.Tokens
}

func TestEmuReadEquivGet(t *testing.T) {
	s := newEmulatorStore(t)
	ctx := context.Background()
	ids, _ := seedReadFixtures(t, s)

	for i, id := range ids {
		want := referenceGet(t, s, entA, id)
		got, err := s.Get(ctx, entA, id)
		if err != nil {
			t.Fatalf("fixture %d: Get: %v", i, err)
		}
		if !reflect.DeepEqual(got, want) {
			t.Errorf("fixture %d: Get differs from the per-query reference\n got: %+v\nwant: %+v", i, got, want)
		}
	}

	// The fixtures cover what they claim to, so a pass is not vacuous.
	pending := referenceGet(t, s, entA, ids[0])
	var external bool
	for _, ap := range pending.Approval.Approvers {
		external = external || (ap.IsExternal && ap.UserID == "")
	}
	if len(pending.Approval.Approvers) != 3 || !external {
		t.Errorf("pending fixture lacks three approvers with an external one: %+v", pending.Approval.Approvers)
	}
	if n := len(referenceGet(t, s, entA, ids[1]).Decisions); n != 2 {
		t.Errorf("rejected fixture has %d decisions, want 2", n)
	}
	if referenceGet(t, s, entA, ids[2]).Approval.Answer == nil {
		t.Error("question fixture carries no answer")
	}
	if n := len(referenceGet(t, s, entA, ids[3]).Decisions); n != 0 {
		t.Errorf("untouched fixture has %d decisions, want 0", n)
	}

	if _, err := s.Get(ctx, entB, ids[0]); !errors.Is(err, ErrNotFound) {
		t.Errorf("cross-enterprise Get = %v, want ErrNotFound", err)
	}
	if _, err := s.Get(ctx, entA, "00000000-0000-4000-8000-000000000000"); !errors.Is(err, ErrNotFound) {
		t.Errorf("missing Get = %v, want ErrNotFound", err)
	}
}

// walkList pages through List to the end and returns every item in order.
func walkList(t *testing.T, s *Store, f ListFilter, pageSize int32) []*ListItem {
	t.Helper()
	var (
		all []*ListItem
		tok string
	)
	for pages := 0; ; pages++ {
		if pages > 100 {
			t.Fatalf("List walk at page size %d did not end", pageSize)
		}
		items, next, err := unpage(s.List(context.Background(), entA, f, pageSize, tok))
		if err != nil {
			t.Fatalf("List(%+v, %d): %v", f, pageSize, err)
		}
		all = append(all, items...)
		if next == "" {
			return all
		}
		tok = next
	}
}

// referenceList is what List must return: every approval in the enterprise,
// newest first then by id, with its approvers and answer, filtered the way List
// documents (a status filter answers on the EFFECTIVE status).
func referenceList(t *testing.T, s *Store, ids []string, f ListFilter) []*ListItem {
	t.Helper()
	var out []*ListItem
	for _, id := range ids {
		g := referenceGet(t, s, entA, id)
		a := g.Approval
		if f.Status != "" && (a.Status != f.Status || g.EffectiveStatus != f.Status) {
			continue
		}
		if f.AgentID != "" && a.AgentID != f.AgentID {
			continue
		}
		if f.AwaitingUserID != "" {
			awaiting := false
			for _, ap := range a.Approvers {
				awaiting = awaiting || (ap.UserID == f.AwaitingUserID && ap.TokenSpentAt.IsZero())
			}
			if !awaiting {
				continue
			}
		}
		out = append(out, &ListItem{Approval: a, EffectiveStatus: g.EffectiveStatus})
	}
	sort.Slice(out, func(i, j int) bool {
		ai, aj := out[i].Approval, out[j].Approval
		if !ai.CreatedAt.Equal(aj.CreatedAt) {
			return ai.CreatedAt.After(aj.CreatedAt)
		}
		return ai.ApprovalID < aj.ApprovalID
	})
	return out
}

func TestEmuReadEquivList(t *testing.T) {
	s := newEmulatorStore(t)
	ctx := context.Background()
	ids, _ := seedReadFixtures(t, s)

	// Three more, for seven: one naming an agent, one lapsed but unswept, and one
	// more pending so the PENDING filter has more than one row to return.
	agentIn := baseInput(entA, "eq-agent", "a@acme.example")
	agentIn.AgentID = "agent-7"
	lapsedIn := baseInput(entA, "eq-lapsed", "c@acme.example")
	moreIn := baseInput(entA, "eq-more", "c@acme.example", "b@acme.example")
	for _, in := range []CreateInput{agentIn, lapsedIn, moreIn} {
		res, err := s.Create(ctx, in)
		if err != nil {
			t.Fatalf("create %s: %v", in.RequestKey, err)
		}
		ids = append(ids, res.Approval.ApprovalID)
	}
	lapsedID := ids[5]
	// Past its deadline with no sweep run: still stored PENDING, effectively not.
	if _, err := s.sc.Apply(ctx, []*spanner.Mutation{spanner.Update("Approvals",
		[]string{"EnterpriseId", "ApprovalId", "ExpiresAt"},
		[]any{entA, lapsedID, time.Now().Add(-time.Minute)})}); err != nil {
		t.Fatalf("lapse approval: %v", err)
	}

	cases := []struct {
		name string
		f    ListFilter
		min  int // a floor, so a case cannot pass by matching nothing
	}{
		{"unfiltered", ListFilter{}, 7},
		{"pending", ListFilter{Status: StatusPending}, 3},
		{"agent", ListFilter{AgentID: "agent-7"}, 1},
		{"awaiting", ListFilter{AwaitingUserID: "u-c"}, 3},
	}
	for _, c := range cases {
		want := referenceList(t, s, ids, c.f)
		if len(want) < c.min {
			t.Fatalf("%s: reference has %d rows, want at least %d", c.name, len(want), c.min)
		}
		for _, size := range []int32{1, 3, 50} {
			got := walkList(t, s, c.f, size)
			if !reflect.DeepEqual(got, want) {
				t.Errorf("%s at page size %d: List differs from the reference\n got: %d rows\nwant: %d rows",
					c.name, size, len(got), len(want))
				for i := range max(len(got), len(want)) {
					if i >= len(got) || i >= len(want) || !reflect.DeepEqual(got[i], want[i]) {
						t.Logf("first difference at row %d", i)
						break
					}
				}
			}
		}
	}

	// The PENDING filter drops the lapsed approval even though it stores PENDING.
	for _, it := range walkList(t, s, ListFilter{Status: StatusPending}, 50) {
		if it.Approval.ApprovalID == lapsedID {
			t.Error("the lapsed, unswept approval was listed as PENDING")
		}
	}
	// The answered question carries its answer in a listing.
	var answered bool
	for _, it := range walkList(t, s, ListFilter{}, 50) {
		if it.Approval.ApprovalID == ids[2] {
			answered = it.Approval.Answer != nil
		}
	}
	if !answered {
		t.Error("the answered question was listed without its answer")
	}
}

func TestEmuReadEquivDescribeByToken(t *testing.T) {
	s := newEmulatorStore(t)
	ctx := context.Background()
	ids, tokens := seedReadFixtures(t, s)
	questionID := ids[2]

	// The token whose holder did NOT answer still describes the answered question.
	got, err := s.DescribeByToken(ctx, tokens[0].Raw)
	if err != nil {
		t.Fatalf("DescribeByToken: %v", err)
	}
	ref := referenceGet(t, s, entA, questionID)
	if !reflect.DeepEqual(got.Approval, ref.Approval) {
		t.Errorf("described approval differs from the reference\n got: %+v\nwant: %+v", got.Approval, ref.Approval)
	}
	if got.Approver == nil || got.Approver.ApproverID != tokens[0].ApproverID {
		t.Errorf("described approver = %+v, want %s", got.Approver, tokens[0].ApproverID)
	}
	if got.EffectiveStatus != StatusAnswered || got.Decidable {
		t.Errorf("status = %s decidable = %t, want ANSWERED and not decidable", got.EffectiveStatus, got.Decidable)
	}

	// The token outlives its approval row (ApprovalTokens is not interleaved), and
	// a describe of it must refuse rather than render nothing.
	if _, err := s.sc.Apply(ctx, []*spanner.Mutation{
		spanner.Delete("Approvals", spanner.Key{entA, questionID}),
	}); err != nil {
		t.Fatalf("delete approval: %v", err)
	}
	if _, err := s.DescribeByToken(ctx, tokens[0].Raw); !errors.Is(err, ErrTokenUnusable) {
		t.Errorf("describe of a deleted approval = %v, want ErrTokenUnusable", err)
	}
}

// unpage adapts List's page to the (items, next, err) shape the older tests use.
func unpage(p *ListPage, err error) ([]*ListItem, string, error) {
	if err != nil {
		return nil, "", err
	}
	return p.Items, p.Next, nil
}
