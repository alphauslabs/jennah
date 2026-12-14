package approvals

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"cloud.google.com/go/spanner"
)

// Emulator verification of questions (add-approval-questions): storage of the
// kind and question, the decide-time refusals that must leave the token
// spendable, first-answer resolution, and the answer on every read path.
//
//	SPANNER_EMULATOR_HOST=localhost:9010 go test ./internal/approvals/ -run TestEmuQuestion -v

func questionInput(entID, key string, q *Question, emails ...string) CreateInput {
	in := baseInput(entID, key, emails...)
	in.Kind = KindQuestion
	in.Quorum = ""
	in.OnExpire = ""
	in.Title = "Which rollout plan?"
	in.Question = q
	return in
}

func abQuestion() *Question {
	return &Question{Choices: []Choice{
		{ID: "a", Label: "Canary first", Description: "5% for an hour"},
		{ID: "b", Label: "All at once"},
	}}
}

// assertUntouched checks a refused decision left nothing behind: the approval is
// PENDING, no decision row exists, and no approver's token is spent.
func assertUntouched(t *testing.T, s *Store, approvalID, what string) {
	t.Helper()
	got, err := s.Get(context.Background(), entA, approvalID)
	if err != nil {
		t.Fatalf("%s: Get: %v", what, err)
	}
	if got.EffectiveStatus != StatusPending {
		t.Errorf("%s: status = %s, want PENDING", what, got.EffectiveStatus)
	}
	if len(got.Decisions) != 0 {
		t.Errorf("%s: %d decision row(s) recorded", what, len(got.Decisions))
	}
	for _, ap := range got.Approval.Approvers {
		if ap.Decided() {
			t.Errorf("%s: approver %s has a spent token", what, ap.Email)
		}
	}
}

func TestEmuQuestionCreateAndRead(t *testing.T) {
	s := newEmulatorStore(t)
	ctx := context.Background()
	seedMember(t, s, entA, "u-a", "a@acme.example")
	seedMember(t, s, entA, "u-b", "b@acme.example")
	seedMember(t, s, entA, "u-c", "c@acme.example")

	res, err := s.Create(ctx, questionInput(entA, "k-q", abQuestion(), "a@acme.example", "b@acme.example", "c@acme.example"))
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	got, err := s.Get(ctx, entA, res.Approval.ApprovalID)
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	a := got.Approval
	if a.Kind != KindQuestion || a.Quorum != QuorumFirstAnswer || a.OnExpire != OnExpireExpire {
		t.Errorf("stored (kind, quorum, on_expire) = (%s, %s, %s)", a.Kind, a.Quorum, a.OnExpire)
	}
	// Three approvers, one answer resolves it.
	if a.RequiredApprovals != 1 {
		t.Errorf("required = %d, want 1", a.RequiredApprovals)
	}
	if a.Question == nil || len(a.Question.Choices) != 2 || a.Question.Choices[0].Description != "5% for an hour" {
		t.Errorf("question read back as %+v", a.Question)
	}
	if a.Answer != nil {
		t.Errorf("a pending question carries an answer: %+v", a.Answer)
	}

	// Replay with the same question is the first approval; a changed choice under
	// the same key is a different question and refused.
	again, err := s.Create(ctx, questionInput(entA, "k-q", abQuestion(), "a@acme.example", "b@acme.example", "c@acme.example"))
	if err != nil || !again.AlreadyExisted || again.Approval.ApprovalID != a.ApprovalID {
		t.Fatalf("replay = (%+v, %v), want the first question", again, err)
	}
	changed := abQuestion()
	changed.Choices[1].Label = "Big bang"
	if _, err := s.Create(ctx, questionInput(entA, "k-q", changed, "a@acme.example", "b@acme.example", "c@acme.example")); !errors.Is(err, ErrRequestKeyConflict) {
		t.Errorf("replay with a changed choice = %v, want ErrRequestKeyConflict", err)
	}

	// The token holder is shown the question and may answer it.
	d, err := s.DescribeByToken(ctx, res.Tokens[0].Raw)
	if err != nil {
		t.Fatalf("DescribeByToken: %v", err)
	}
	if d.Approval.Kind != KindQuestion || d.Approval.Question == nil || !d.Decidable {
		t.Errorf("describe = kind %s question %v decidable %t", d.Approval.Kind, d.Approval.Question, d.Decidable)
	}
}

// Every refusal at decide time leaves the token spendable and the question
// PENDING, which the final valid answer proves by spending that same token.
func TestEmuQuestionRefusalsSpendNothing(t *testing.T) {
	s := newEmulatorStore(t)
	ctx := context.Background()
	seedMember(t, s, entA, "u-a", "a@acme.example")

	res, err := s.Create(ctx, questionInput(entA, "k-refuse", abQuestion(), "a@acme.example"))
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	id, raw := res.Approval.ApprovalID, res.Tokens[0].Raw

	for _, tc := range []struct {
		name string
		in   DecideInput
	}{
		{"approve on a question", DecideInput{RawToken: raw, Decision: DecisionApprove}},
		{"answer with no answer", DecideInput{RawToken: raw, Decision: DecisionAnswer}},
		{"unoffered choice", DecideInput{RawToken: raw, Decision: DecisionAnswer, Answer: &Answer{ChoiceIDs: []string{"z"}}}},
		{"two choices on single-select", DecideInput{RawToken: raw, Decision: DecisionAnswer, Answer: &Answer{ChoiceIDs: []string{"a", "b"}}}},
		{"free text not accepted", DecideInput{RawToken: raw, Decision: DecisionAnswer, Answer: &Answer{ChoiceIDs: []string{"a"}, Text: "x"}}},
		{"empty answer", DecideInput{RawToken: raw, Decision: DecisionAnswer, Answer: &Answer{}}},
		{"answer carried by a reject", DecideInput{RawToken: raw, Decision: DecisionReject, Answer: &Answer{ChoiceIDs: []string{"a"}}}},
	} {
		if _, err := s.Decide(ctx, tc.in); !errors.Is(err, ErrInvalidRequest) {
			t.Errorf("%s: Decide = %v, want ErrInvalidRequest", tc.name, err)
		}
		assertUntouched(t, s, id, tc.name)
	}

	dec, err := s.Decide(ctx, DecideInput{RawToken: raw, Decision: DecisionAnswer, Answer: &Answer{ChoiceIDs: []string{"b"}}})
	if err != nil {
		t.Fatalf("valid answer after refusals: %v", err)
	}
	if dec.Status != StatusAnswered || !dec.Terminal {
		t.Errorf("status = %s terminal = %t, want ANSWERED", dec.Status, dec.Terminal)
	}
}

func TestEmuQuestionFreeTextBound(t *testing.T) {
	s := newEmulatorStore(t)
	ctx := context.Background()
	seedMember(t, s, entA, "u-a", "a@acme.example")

	res, err := s.Create(ctx, questionInput(entA, "k-text", &Question{AllowFreeText: true}, "a@acme.example"))
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	long := &Answer{Text: strings.Repeat("x", MaxAnswerTextLen+1)}
	if _, err := s.Decide(ctx, DecideInput{RawToken: res.Tokens[0].Raw, Decision: DecisionAnswer, Answer: long}); !errors.Is(err, ErrInvalidRequest) {
		t.Errorf("over-long text = %v, want ErrInvalidRequest", err)
	}
	assertUntouched(t, s, res.Approval.ApprovalID, "over-long text")

	dec, err := s.Decide(ctx, DecideInput{RawToken: res.Tokens[0].Raw, Decision: DecisionAnswer, Answer: &Answer{Text: "use the blue one"}})
	if err != nil || dec.Approval.Answer == nil || dec.Approval.Answer.Text != "use the blue one" {
		t.Fatalf("free-text answer = (%+v, %v)", dec, err)
	}
}

func TestEmuQuestionFirstAnswerWins(t *testing.T) {
	s := newEmulatorStore(t)
	ctx := context.Background()
	seedMember(t, s, entA, "u-a", "a@acme.example")
	seedMember(t, s, entA, "u-b", "b@acme.example")
	seedMember(t, s, entA, "u-c", "c@acme.example")

	q := abQuestion()
	q.AllowFreeText = true
	res, err := s.Create(ctx, questionInput(entA, "k-first", q, "a@acme.example", "b@acme.example", "c@acme.example"))
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	id := res.Approval.ApprovalID

	dec, err := s.Decide(ctx, DecideInput{
		RawToken: res.Tokens[1].Raw, Decision: DecisionAnswer,
		Answer: &Answer{ChoiceIDs: []string{"a"}, ChoiceLabels: []string{"forged"}, Text: "safer"},
	})
	if err != nil {
		t.Fatalf("answer: %v", err)
	}
	if dec.Status != StatusAnswered || !dec.Terminal {
		t.Fatalf("status = %s terminal = %t, want ANSWERED", dec.Status, dec.Terminal)
	}
	if dec.Decision.Answer == nil || dec.Decision.Answer.AnsweredAt.IsZero() {
		t.Errorf("recorded answer = %+v, want one with its commit instant", dec.Decision.Answer)
	}

	// Every other approver's token is now refused.
	for _, i := range []int{0, 2} {
		_, err := s.Decide(ctx, DecideInput{RawToken: res.Tokens[i].Raw, Decision: DecisionAnswer, Answer: &Answer{ChoiceIDs: []string{"b"}}})
		if !errors.Is(err, ErrAlreadyDecided) {
			t.Errorf("approver %d answering after resolution = %v, want ErrAlreadyDecided", i, err)
		}
		if _, err := s.Decide(ctx, DecideInput{RawToken: res.Tokens[i].Raw, Decision: DecisionReject}); !errors.Is(err, ErrAlreadyDecided) {
			t.Errorf("approver %d declining after resolution = %v, want ErrAlreadyDecided", i, err)
		}
	}

	// The answer is on the approval for every read path, with the labels from the
	// stored question rather than the submission.
	got, err := s.Get(ctx, entA, id)
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	ans := got.Approval.Answer
	if ans == nil {
		t.Fatal("Get carries no answer")
	}
	if strings.Join(ans.ChoiceIDs, ",") != "a" || strings.Join(ans.ChoiceLabels, ",") != "Canary first" || ans.Text != "safer" {
		t.Errorf("answer = %+v", ans)
	}
	if ans.ApproverID != res.Tokens[1].ApproverID || ans.AnsweredAt.IsZero() {
		t.Errorf("answer approver = %s at %v, want %s with an instant", ans.ApproverID, ans.AnsweredAt, res.Tokens[1].ApproverID)
	}
	if got.Approval.ApprovalsRecorded != 1 {
		t.Errorf("recorded = %d, want 1", got.Approval.ApprovalsRecorded)
	}
	if len(got.Decisions) != 1 || got.Decisions[0].Answer == nil {
		t.Errorf("decision rows = %+v, want one carrying the answer", got.Decisions)
	}

	items, _, err := unpage(s.List(ctx, entA, ListFilter{}, 50, ""))
	if err != nil || len(items) != 1 || items[0].Approval.Answer == nil || items[0].Approval.Answer.Text != "safer" {
		t.Errorf("List = (%+v, %v), want the question with its answer", items, err)
	}

	d, err := s.DescribeByToken(ctx, res.Tokens[0].Raw)
	if err != nil {
		t.Fatalf("DescribeByToken after resolution: %v", err)
	}
	if d.Decidable || d.Approval.Answer == nil || d.Approval.Answer.Text != "safer" {
		t.Errorf("describe after answer: decidable %t answer %+v", d.Decidable, d.Approval.Answer)
	}
}

func TestEmuQuestionConcurrentAnswersYieldOne(t *testing.T) {
	s := newEmulatorStore(t)
	ctx := context.Background()
	seedMember(t, s, entA, "u-a", "a@acme.example")
	seedMember(t, s, entA, "u-b", "b@acme.example")

	res, err := s.Create(ctx, questionInput(entA, "k-race", abQuestion(), "a@acme.example", "b@acme.example"))
	if err != nil {
		t.Fatalf("Create: %v", err)
	}

	errs := make(chan error, 2)
	start := make(chan struct{})
	for i, choice := range []string{"a", "b"} {
		go func(tok, choice string) {
			<-start
			_, err := s.Decide(ctx, DecideInput{RawToken: tok, Decision: DecisionAnswer, Answer: &Answer{ChoiceIDs: []string{choice}}})
			errs <- err
		}(res.Tokens[i].Raw, choice)
	}
	close(start)

	accepted := 0
	for i := 0; i < 2; i++ {
		err := <-errs
		if err == nil {
			accepted++
		} else if !errors.Is(err, ErrAlreadyDecided) {
			t.Errorf("losing answer failed with %v, want ErrAlreadyDecided", err)
		}
	}
	if accepted != 1 {
		t.Fatalf("%d answers accepted, want exactly 1", accepted)
	}
	got, err := s.Get(ctx, entA, res.Approval.ApprovalID)
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if len(got.Decisions) != 1 || got.Approval.Answer == nil {
		t.Errorf("%d decision rows, answer %+v; want one of each", len(got.Decisions), got.Approval.Answer)
	}
}

func TestEmuQuestionDeclineEndsIt(t *testing.T) {
	s := newEmulatorStore(t)
	ctx := context.Background()
	seedMember(t, s, entA, "u-a", "a@acme.example")
	seedMember(t, s, entA, "u-b", "b@acme.example")

	res, err := s.Create(ctx, questionInput(entA, "k-decline", abQuestion(), "a@acme.example", "b@acme.example"))
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	dec, err := s.Decide(ctx, DecideInput{RawToken: res.Tokens[0].Raw, Decision: DecisionReject, Comment: "not my call"})
	if err != nil {
		t.Fatalf("decline: %v", err)
	}
	if dec.Status != StatusRejected || !dec.Terminal {
		t.Errorf("status = %s, want REJECTED", dec.Status)
	}
	if _, err := s.Decide(ctx, DecideInput{RawToken: res.Tokens[1].Raw, Decision: DecisionAnswer, Answer: &Answer{ChoiceIDs: []string{"a"}}}); !errors.Is(err, ErrAlreadyDecided) {
		t.Errorf("answer after a decline = %v, want ErrAlreadyDecided", err)
	}
	got, err := s.Get(ctx, entA, res.Approval.ApprovalID)
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if got.EffectiveStatus != StatusRejected || got.Approval.Answer != nil {
		t.Errorf("declined question reads %s with answer %+v; want REJECTED and none", got.EffectiveStatus, got.Approval.Answer)
	}
}

func TestEmuQuestionExpiresUnanswered(t *testing.T) {
	s := newEmulatorStore(t)
	ctx := context.Background()
	seedMember(t, s, entA, "u-a", "a@acme.example")

	base := time.Now()
	s.SetClock(func() time.Time { return base })
	res, err := s.Create(ctx, questionInput(entA, "k-expire", abQuestion(), "a@acme.example"))
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	s.SetClock(func() time.Time { return base.Add(2 * time.Hour) })

	got, err := s.Get(ctx, entA, res.Approval.ApprovalID)
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if got.EffectiveStatus != StatusExpired {
		t.Errorf("effective status = %s, want EXPIRED with no sweep run", got.EffectiveStatus)
	}
	if _, err := s.Decide(ctx, DecideInput{RawToken: res.Tokens[0].Raw, Decision: DecisionAnswer, Answer: &Answer{ChoiceIDs: []string{"a"}}}); err == nil {
		t.Error("an answer after the deadline was accepted")
	}
}

func TestEmuQuestionAnswerOnApprovalRefused(t *testing.T) {
	s := newEmulatorStore(t)
	ctx := context.Background()
	seedMember(t, s, entA, "u-a", "a@acme.example")

	res, err := s.Create(ctx, baseInput(entA, "k-ans-approval", "a@acme.example"))
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	if _, err := s.Decide(ctx, DecideInput{RawToken: res.Tokens[0].Raw, Decision: DecisionAnswer, Answer: &Answer{Text: "yes"}}); !errors.Is(err, ErrInvalidRequest) {
		t.Errorf("answer on an approval = %v, want ErrInvalidRequest", err)
	}
	assertUntouched(t, s, res.Approval.ApprovalID, "answer on an approval")
}

// A STORED KIND AND RULE THAT DO NOT PAIR ARE UNRESOLVABLE, like an unrecognized
// rule. The rows are written directly because no creation can produce them.
func TestEmuQuestionMismatchedStoredPairRefused(t *testing.T) {
	s := newEmulatorStore(t)
	ctx := context.Background()
	seedMember(t, s, entA, "u-a", "a@acme.example")

	for _, tc := range []struct {
		name    string
		create  CreateInput
		rewrite map[string]any
		decide  DecideInput
	}{
		{
			name:    "question under ANY_ONE",
			create:  questionInput(entA, "k-mm-1", abQuestion(), "a@acme.example"),
			rewrite: map[string]any{"Quorum": QuorumAnyOne},
			decide:  DecideInput{Decision: DecisionAnswer, Answer: &Answer{ChoiceIDs: []string{"a"}}},
		},
		{
			name:    "approval under FIRST_ANSWER",
			create:  baseInput(entA, "k-mm-2", "a@acme.example"),
			rewrite: map[string]any{"Quorum": QuorumFirstAnswer},
			decide:  DecideInput{Decision: DecisionApprove},
		},
		{
			name:    "kind this build does not know",
			create:  questionInput(entA, "k-mm-3", abQuestion(), "a@acme.example"),
			rewrite: map[string]any{"Kind": "POLL"},
			decide:  DecideInput{Decision: DecisionReject},
		},
		{
			name:    "question whose choices cannot be read",
			create:  questionInput(entA, "k-mm-4", abQuestion(), "a@acme.example"),
			rewrite: map[string]any{"QuestionJson": "{not json"},
			decide:  DecideInput{Decision: DecisionReject},
		},
	} {
		res, err := s.Create(ctx, tc.create)
		if err != nil {
			t.Fatalf("%s: Create: %v", tc.name, err)
		}
		row := map[string]any{"EnterpriseId": entA, "ApprovalId": res.Approval.ApprovalID}
		for k, v := range tc.rewrite {
			row[k] = v
		}
		if _, err := s.sc.Apply(ctx, []*spanner.Mutation{spanner.UpdateMap("Approvals", row)}); err != nil {
			t.Fatalf("%s: rewrite: %v", tc.name, err)
		}
		tc.decide.RawToken = res.Tokens[0].Raw
		if _, err := s.Decide(ctx, tc.decide); !errors.Is(err, ErrKindRuleMismatch) {
			t.Errorf("%s: Decide = %v, want ErrKindRuleMismatch", tc.name, err)
		}
		assertUntouched(t, s, res.Approval.ApprovalID, tc.name)
	}
}

// A ROW WRITTEN BEFORE KINDS EXISTED has a NULL Kind and no question, and reads
// as an approval that decides exactly as before.
func TestEmuPreKindRowReadsAsApproval(t *testing.T) {
	s := newEmulatorStore(t)
	ctx := context.Background()
	seedMember(t, s, entA, "u-a", "a@acme.example")

	res, err := s.Create(ctx, baseInput(entA, "k-old", "a@acme.example"))
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	if _, err := s.sc.Apply(ctx, []*spanner.Mutation{spanner.UpdateMap("Approvals", map[string]any{
		"EnterpriseId": entA, "ApprovalId": res.Approval.ApprovalID,
		"Kind": spanner.NullString{}, "QuestionJson": spanner.NullString{},
	})}); err != nil {
		t.Fatalf("clear kind: %v", err)
	}
	got, err := s.Get(ctx, entA, res.Approval.ApprovalID)
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if got.Approval.Kind != KindApproval || got.Approval.Question != nil || got.Approval.Answer != nil {
		t.Errorf("pre-kind row read as kind %q question %v answer %v", got.Approval.Kind, got.Approval.Question, got.Approval.Answer)
	}
	dec, err := s.Decide(ctx, DecideInput{RawToken: res.Tokens[0].Raw, Decision: DecisionApprove})
	if err != nil || dec.Status != StatusApproved {
		t.Fatalf("approve pre-kind row = (%v, %v), want APPROVED", dec, err)
	}
	got, err = s.Get(ctx, entA, res.Approval.ApprovalID)
	if err != nil {
		t.Fatalf("Get after decide: %v", err)
	}
	if len(got.Decisions) != 1 || got.Decisions[0].Answer != nil {
		t.Errorf("approval decision rows = %+v, want one with no answer", got.Decisions)
	}
}

// A pending question counts against the pending ceiling exactly as an approval
// does, and stops counting once answered.
func TestEmuQuestionCountsAsPending(t *testing.T) {
	s := newEmulatorStore(t)
	ctx := context.Background()
	seedMember(t, s, entA, "u-a", "a@acme.example")

	if _, err := s.Create(ctx, baseInput(entA, "k-pend-ap", "a@acme.example")); err != nil {
		t.Fatalf("Create approval: %v", err)
	}
	res, err := s.Create(ctx, questionInput(entA, "k-pend-q", abQuestion(), "a@acme.example"))
	if err != nil {
		t.Fatalf("Create question: %v", err)
	}
	if n, err := s.CountPending(ctx, entA); err != nil || n != 2 {
		t.Fatalf("CountPending = (%d, %v), want 2: a question is a pending approval", n, err)
	}
	if _, err := s.Decide(ctx, DecideInput{RawToken: res.Tokens[0].Raw, Decision: DecisionAnswer, Answer: &Answer{ChoiceIDs: []string{"a"}}}); err != nil {
		t.Fatalf("answer: %v", err)
	}
	if n, err := s.CountPending(ctx, entA); err != nil || n != 1 {
		t.Errorf("CountPending after the answer = (%d, %v), want 1", n, err)
	}
}

// The decision result carries its commit instant, and a terminal one stamps the
// approval's DecidedAt, so the response and the memory record are not empty.
func TestEmuDecideResultCarriesTheCommitInstant(t *testing.T) {
	s := newEmulatorStore(t)
	ctx := context.Background()
	seedMember(t, s, entA, "u-a", "a@acme.example")
	seedMember(t, s, entA, "u-b", "b@acme.example")

	in := baseInput(entA, "k-ts", "a@acme.example", "b@acme.example")
	in.Quorum = QuorumAll
	res, err := s.Create(ctx, in)
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	first, err := s.Decide(ctx, DecideInput{RawToken: res.Tokens[0].Raw, Decision: DecisionApprove})
	if err != nil {
		t.Fatalf("first approve: %v", err)
	}
	if first.Decision.DecidedAt.IsZero() || !first.Approval.DecidedAt.IsZero() {
		t.Errorf("non-terminal: decision at %v, approval decided at %v; want the first set and the second empty",
			first.Decision.DecidedAt, first.Approval.DecidedAt)
	}
	last, err := s.Decide(ctx, DecideInput{RawToken: res.Tokens[1].Raw, Decision: DecisionApprove})
	if err != nil {
		t.Fatalf("second approve: %v", err)
	}
	got, err := s.Get(ctx, entA, res.Approval.ApprovalID)
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if !last.Approval.DecidedAt.Equal(got.Approval.DecidedAt) || !last.Decision.DecidedAt.Equal(got.Approval.DecidedAt) {
		t.Errorf("result decided at %v / %v, stored %v; want all equal", last.Approval.DecidedAt, last.Decision.DecidedAt, got.Approval.DecidedAt)
	}
}

// A title past the stored width is refused by validation, as invalid, and never
// reaches the database to be refused there with an error naming its internals.
func TestEmuOverlongTitleIsInvalidNotAStorageError(t *testing.T) {
	s := newEmulatorStore(t)
	seedMember(t, s, entA, "u-a", "a@acme.example")
	in := questionInput(entA, "k-long-title", abQuestion(), "a@acme.example")
	in.Title = strings.Repeat("x", 300)
	_, err := s.Create(context.Background(), in)
	if !errors.Is(err, ErrInvalidRequest) {
		t.Fatalf("Create = %v, want ErrInvalidRequest", err)
	}
	if strings.Contains(err.Error(), "Approvals.Title") {
		t.Errorf("the refusal discloses storage: %v", err)
	}
}
