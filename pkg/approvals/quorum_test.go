package approvals

import (
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"
)

func TestValidQuorumAcceptsOnlyTheKnownRules(t *testing.T) {
	for _, q := range []string{QuorumAnyOne, QuorumAll, QuorumFirstAnswer} {
		if !ValidQuorum(q) {
			t.Errorf("ValidQuorum(%q) = false", q)
		}
	}
	// Everything else fails closed, INCLUDING a rule a later version will add. A
	// node that predates N_OF_M must refuse an approval written under it, not guess.
	for _, q := range []string{"", "any_one", "ANY", "N_OF_M", "MAJORITY", "unknown"} {
		if ValidQuorum(q) {
			t.Errorf("ValidQuorum(%q) = true; unrecognized rules must fail closed", q)
		}
	}
}

func TestRequiredForDerivesTheThreshold(t *testing.T) {
	for _, tc := range []struct {
		quorum    string
		approvers int
		want      int64
		ok        bool
	}{
		{QuorumAnyOne, 1, 1, true},
		{QuorumAnyOne, 5, 1, true},
		{QuorumAll, 1, 1, true},
		{QuorumAll, 3, 3, true},
		{QuorumFirstAnswer, 1, 1, true},
		{QuorumFirstAnswer, 3, 1, true},
		{"N_OF_M", 3, 0, false},
		{"", 3, 0, false},
	} {
		got, ok := RequiredFor(tc.quorum, tc.approvers)
		if ok != tc.ok || got != tc.want {
			t.Errorf("RequiredFor(%q, %d) = (%d, %t), want (%d, %t)",
				tc.quorum, tc.approvers, got, ok, tc.want, tc.ok)
		}
	}
}

// No accepted expiry disposition approves an undecided request. This asserts the
// vocabulary itself, not a code path: the guarantee is that no such value EXISTS to
// be configured, at any tier, in any deployment.
func TestNoExpiryDispositionApproves(t *testing.T) {
	for _, onExpire := range []string{OnExpireDeny, OnExpireExpire, "", "garbage"} {
		if got := TerminalOnExpiry(onExpire); got == StatusApproved {
			t.Fatalf("TerminalOnExpiry(%q) = APPROVED; an undecided request must never auto-approve", onExpire)
		}
	}
	// And the unrecognized case denies, which is the fail-closed direction.
	if got := TerminalOnExpiry("something-new"); got != StatusRejected {
		t.Errorf("TerminalOnExpiry(unknown) = %s, want REJECTED", got)
	}
}

func TestEffectiveStatusAppliesExpiry(t *testing.T) {
	now := time.Now()
	pendingPast := &Approval{Status: StatusPending, ExpiresAt: now.Add(-time.Minute), OnExpire: OnExpireDeny}
	if got := pendingPast.EffectiveStatus(now); got != StatusRejected {
		t.Errorf("past-deadline PENDING reports %s, want REJECTED", got)
	}
	pendingFuture := &Approval{Status: StatusPending, ExpiresAt: now.Add(time.Minute), OnExpire: OnExpireDeny}
	if got := pendingFuture.EffectiveStatus(now); got != StatusPending {
		t.Errorf("live PENDING reports %s, want PENDING", got)
	}
	// A recorded outcome is never overridden by a later deadline: a human decided.
	approvedPast := &Approval{Status: StatusApproved, ExpiresAt: now.Add(-time.Hour), OnExpire: OnExpireDeny}
	if got := approvedPast.EffectiveStatus(now); got != StatusApproved {
		t.Errorf("decided-then-expired reports %s, want APPROVED", got)
	}
	// A status this build does not recognize is treated as terminal, not as open.
	if !IsTerminal("SOMETHING_NEW") {
		t.Error("an unrecognized status is treated as non-terminal; it must fail closed")
	}
}

// THE ROLLING-DEPLOY GUARD. A branch that reads "not ANY_ONE" as ALL (or the
// reverse) would resolve an approval written under a rule this build does not know —
// recording a decision nobody authorized. The rule is that every accepted rule is
// matched EXPLICITLY, so this scans the package's own source for the shape that
// would violate it.
//
// It is a source scan rather than a behavioural test because the defect is a
// *missing* case: no input can demonstrate the absence of a branch that was never
// written, and by the time one could, the wrong decision is already recorded.
func TestNoRuleIsInferredByExclusion(t *testing.T) {
	// A comparison against a quorum constant that is NOT an equality test: `!=`,
	// or a negated equality. Matching the constants by name catches the literal
	// strings too, since the constants are the only spelling used in code.
	//
	// Kinds are held to the same rule: no branch may read "not APPROVAL" as a
	// question or the reverse, and no branch may derive one from the other.
	bad := regexp.MustCompile(`(!=\s*(Quorum(AnyOne|All|FirstAnswer)|Kind(Approval|Question))\b)|` +
		`((Quorum(AnyOne|All|FirstAnswer)|Kind(Approval|Question))\s*!=)|` +
		`(!\s*\(?\s*[\w.]+\s*==\s*(Quorum(AnyOne|All|FirstAnswer)|Kind(Approval|Question))\b)`)

	entries, err := os.ReadDir(".")
	if err != nil {
		t.Fatalf("read package dir: %v", err)
	}
	for _, e := range entries {
		name := e.Name()
		if e.IsDir() || !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			continue
		}
		b, err := os.ReadFile(filepath.Join(".", name))
		if err != nil {
			t.Fatalf("read %s: %v", name, err)
		}
		for i, line := range strings.Split(string(b), "\n") {
			code := line
			if idx := strings.Index(code, "//"); idx >= 0 {
				code = code[:idx] // a comment may legitimately discuss the shape
			}
			if bad.MatchString(code) {
				t.Errorf("%s:%d infers a quorum rule by exclusion, which would mis-resolve a rule "+
					"added by a newer node:\n\t%s", name, i+1, strings.TrimSpace(line))
			}
		}
	}

	// The positive half: the decision path must consult the STORED threshold, not
	// re-derive one. RequiredFor is creation-only.
	b, err := os.ReadFile("decide.go")
	if err != nil {
		t.Fatalf("read decide.go: %v", err)
	}
	if strings.Contains(stripComments(string(b)), "RequiredFor(") {
		t.Error("decide.go calls RequiredFor: the decision path must compare against the stored " +
			"RequiredApprovals, never re-derive a threshold from the rule name")
	}
	if !strings.Contains(string(b), "RequiredApprovals") {
		t.Error("decide.go never reads RequiredApprovals; quorum resolution must be a count comparison")
	}
}

func stripComments(src string) string {
	var out strings.Builder
	for _, line := range strings.Split(src, "\n") {
		if idx := strings.Index(line, "//"); idx >= 0 {
			line = line[:idx]
		}
		out.WriteString(line)
		out.WriteByte('\n')
	}
	return out.String()
}

func TestContentDigestCoversWhatTheApproverIsAsked(t *testing.T) {
	base := func() CreateInput {
		return CreateInput{
			AgentID:     "agent-1",
			Title:       "t",
			Summary:     "s",
			PayloadJSON: `{"a":1}`,
			Approvers:   []ApproverInput{{Email: "a@x.example", Channel: ChannelEmail}, {Email: "b@x.example", Channel: ChannelEmail}},
			Quorum:      QuorumAll,
			OnExpire:    OnExpireDeny,
		}
	}
	ref := contentDigest(ptr(base()), 2, time.Hour)

	// Stable for the same question, including a reordered approver set: listing the
	// same people in a different order is the same question.
	same := base()
	same.Approvers = []ApproverInput{{Email: "b@x.example", Channel: ChannelEmail}, {Email: "a@x.example", Channel: ChannelEmail}}
	if got := contentDigest(&same, 2, time.Hour); got != ref {
		t.Error("reordering the approver set changed the digest")
	}

	// Every field that changes what the approver is asked must move it. A digest
	// that missed one would hand a replay the wrong receipt.
	for name, mutate := range map[string]func(*CreateInput){
		"title":       func(in *CreateInput) { in.Title = "t2" },
		"summary":     func(in *CreateInput) { in.Summary = "s2" },
		"payload":     func(in *CreateInput) { in.PayloadJSON = `{"a":2}` },
		"agent":       func(in *CreateInput) { in.AgentID = "agent-2" },
		"quorum":      func(in *CreateInput) { in.Quorum = QuorumAnyOne },
		"onExpire":    func(in *CreateInput) { in.OnExpire = OnExpireExpire },
		"approverSet": func(in *CreateInput) { in.Approvers[0].Email = "c@x.example" },
		"distinct":    func(in *CreateInput) { in.RequireDistinctApprover = true },
		"authDecider": func(in *CreateInput) { in.RequireAuthenticatedDecider = true },
	} {
		in := base()
		mutate(&in)
		if got := contentDigest(&in, 2, time.Hour); got == ref {
			t.Errorf("changing %s did not change the digest", name)
		}
	}
	// The threshold and the lifetime move it too.
	if got := contentDigest(ptr(base()), 1, time.Hour); got == ref {
		t.Error("changing the required count did not change the digest")
	}
	if got := contentDigest(ptr(base()), 2, 2*time.Hour); got == ref {
		t.Error("changing the ttl did not change the digest")
	}

	// A question covers its kind and its question: the choices in order, each
	// choice's text, and both flags.
	q := func() CreateInput {
		in := base()
		in.Kind, in.Quorum, in.OnExpire = KindQuestion, QuorumFirstAnswer, OnExpireExpire
		in.Question = &Question{Choices: []Choice{{ID: "a", Label: "A"}, {ID: "b", Label: "B", Description: "d"}}}
		return in
	}
	qref := contentDigest(ptr(q()), 1, time.Hour)
	if got := contentDigest(ptr(q()), 1, time.Hour); got != qref {
		t.Error("the same question hashed differently")
	}
	for name, mutate := range map[string]func(*CreateInput){
		"choice order": func(in *CreateInput) {
			in.Question.Choices[0], in.Question.Choices[1] = in.Question.Choices[1], in.Question.Choices[0]
		},
		"choice id":          func(in *CreateInput) { in.Question.Choices[0].ID = "a2" },
		"choice label":       func(in *CreateInput) { in.Question.Choices[0].Label = "A2" },
		"choice description": func(in *CreateInput) { in.Question.Choices[1].Description = "d2" },
		"choice added":       func(in *CreateInput) { in.Question.Choices = append(in.Question.Choices, Choice{ID: "c", Label: "C"}) },
		"multi flag":         func(in *CreateInput) { in.Question.MultiSelect = true },
		"free-text flag":     func(in *CreateInput) { in.Question.AllowFreeText = true },
	} {
		in := q()
		mutate(&in)
		if got := contentDigest(&in, 1, time.Hour); got == qref {
			t.Errorf("changing the question's %s did not change the digest", name)
		}
	}
	// A question and an approval with otherwise equal fields are different asks.
	ap := q()
	ap.Kind, ap.Question = KindApproval, nil
	if contentDigest(&ap, 1, time.Hour) == qref {
		t.Error("a question and an approval share a digest")
	}
}

func TestBackoffGrowsAndIsCapped(t *testing.T) {
	prev := time.Duration(0)
	for i := int64(0); i < 20; i++ {
		d := backoffFor(i)
		if d < prev {
			t.Errorf("backoffFor(%d) = %v went backwards from %v", i, d, prev)
		}
		if d > deliveryBackoffMax {
			t.Errorf("backoffFor(%d) = %v exceeds the cap %v", i, d, deliveryBackoffMax)
		}
		prev = d
	}
}

func TestEmailDomain(t *testing.T) {
	for in, want := range map[string]string{
		"a@b.example":      "b.example",
		"A@B.EXAMPLE":      "b.example",
		"no-at-sign":       "",
		"two@at@example":   "",
		"trailing@":        "",
		"@leading.example": "leading.example",
	} {
		if got := emailDomain(in); got != want {
			t.Errorf("emailDomain(%q) = %q, want %q", in, got, want)
		}
	}
}

func ptr(in CreateInput) *CreateInput { return &in }

// resolveDecider is the authority check both decision origins pass through. These
// cases are unit tests rather than emulator ones because two of them describe
// states a creation cannot produce — which is exactly why they are worth pinning:
// a defensive branch that no test exercises is a branch that quietly stops working.
func TestResolveDeciderAuthority(t *testing.T) {
	approvers := []*Approver{
		{ApproverID: "ap-1", Email: "a@x.example", UserID: "u-a"},
		{ApproverID: "ap-2", Email: "b@x.example"}, // external: no user id
	}

	// The token path picks the approver the token was minted for, and nobody else.
	a := &Approval{}
	got, err := resolveDecider(a, approvers, &TokenRef{ApproverID: "ap-2"}, "")
	if err != nil || got.ApproverID != "ap-2" {
		t.Fatalf("token path resolved to %v (err %v), want ap-2", got, err)
	}

	// A token naming an approver who is not on this approval is unusable, rather
	// than falling through to some other row.
	if _, err := resolveDecider(a, approvers, &TokenRef{ApproverID: "ap-nope"}, ""); !errors.Is(err, ErrTokenUnusable) {
		t.Errorf("unknown approver id = %v, want ErrTokenUnusable", err)
	}

	// THE CAPABILITY PATH IS REFUSED when the approval demands a signed-in decider.
	// No creation can produce this state — such an approval mints no token at all —
	// so this branch exists for the case where one is reached by another route, and
	// it must stay closed.
	authOnly := &Approval{RequireAuthenticatedDecider: true}
	if _, err := resolveDecider(authOnly, approvers, &TokenRef{ApproverID: "ap-1"}, ""); !errors.Is(err, ErrAuthenticatedDeciderRequired) {
		t.Errorf("token against an authenticated-decider approval = %v, want ErrAuthenticatedDeciderRequired", err)
	}

	// The authenticated path matches on user id.
	got, err = resolveDecider(a, approvers, nil, "u-a")
	if err != nil || got.ApproverID != "ap-1" {
		t.Fatalf("authenticated path resolved to %v (err %v), want ap-1", got, err)
	}

	// An authenticated human who is not a listed approver is refused — being able to
	// administer an enterprise is not being the person the question was put to.
	if _, err := resolveDecider(a, approvers, nil, "u-admin"); !errors.Is(err, ErrNotAnApprover) {
		t.Errorf("non-approver = %v, want ErrNotAnApprover", err)
	}

	// An EXTERNAL approver has no user id, so an authenticated caller with an empty
	// user id must not match them by accident. This is the null-matching bug the
	// external-approver row invites, and it would let any signed-in caller decide.
	if _, err := resolveDecider(a, approvers, nil, ""); !errors.Is(err, ErrNotAnApprover) {
		t.Errorf("empty actor matched an external approver: %v", err)
	}
}

// TestKindAndRuleArePairedNotInferred pins the permitted pairs and that anything
// else, including a kind or rule a later version adds, is unresolvable.
func TestKindAndRuleArePairedNotInferred(t *testing.T) {
	for _, tc := range []struct {
		kind, quorum string
		ok           bool
	}{
		{KindApproval, QuorumAnyOne, true},
		{KindApproval, QuorumAll, true},
		{KindQuestion, QuorumFirstAnswer, true},
		{KindApproval, QuorumFirstAnswer, false},
		{KindQuestion, QuorumAnyOne, false},
		{KindQuestion, QuorumAll, false},
		{KindQuestion, "N_OF_M", false},
		{"POLL", QuorumFirstAnswer, false},
		{"", QuorumAnyOne, false},
		{"", QuorumFirstAnswer, false},
	} {
		if got := ValidKindRule(tc.kind, tc.quorum); got != tc.ok {
			t.Errorf("ValidKindRule(%q, %q) = %t, want %t", tc.kind, tc.quorum, got, tc.ok)
		}
	}

	// The resolving decision and terminal status come from the kind alone, and an
	// unknown kind has neither.
	for kind, want := range map[string][2]string{
		KindApproval: {DecisionApprove, StatusApproved},
		KindQuestion: {DecisionAnswer, StatusAnswered},
	} {
		d, st, ok := resolvingDecision(kind)
		if !ok || d != want[0] || st != want[1] {
			t.Errorf("resolvingDecision(%s) = (%s, %s, %t)", kind, d, st, ok)
		}
	}
	if _, _, ok := resolvingDecision("POLL"); ok {
		t.Error("resolvingDecision accepted an unknown kind")
	}

	// Approve is not an answer to a question, and an answer is not an approval.
	for _, tc := range []struct {
		kind, decision string
		ok             bool
	}{
		{KindApproval, DecisionApprove, true},
		{KindApproval, DecisionReject, true},
		{KindApproval, DecisionAnswer, false},
		{KindQuestion, DecisionAnswer, true},
		{KindQuestion, DecisionReject, true},
		{KindQuestion, DecisionApprove, false},
		{"POLL", DecisionReject, false},
	} {
		if got := decisionAllowed(tc.kind, tc.decision); got != tc.ok {
			t.Errorf("decisionAllowed(%q, %q) = %t, want %t", tc.kind, tc.decision, got, tc.ok)
		}
	}
}

// An approval's content digest is pinned to the value the pre-question code
// produced for the same input, so every stored digest still matches its replay.
func TestApprovalContentDigestUnchangedByQuestions(t *testing.T) {
	in := CreateInput{
		AgentID: "agent-1", Title: "Deploy?", Summary: "ship v2", PayloadJSON: `{"a":1}`,
		Approvers: []ApproverInput{{Email: "a@x.example", Channel: ChannelEmail}, {Email: "b@x.example", Channel: ChannelEmail}},
		Quorum:    QuorumAll, OnExpire: OnExpireDeny, RequireDistinctApprover: true,
	}
	const golden = "390f9f25f9bfc73866ae57dbd463f3d4be2ef813c4f9e72800eb45fae7d1dbf9"
	if got := contentDigest(&in, 2, time.Hour); got != golden {
		t.Errorf("approval digest = %s, want the pre-change %s", got, golden)
	}
	in.Kind = KindApproval
	if got := contentDigest(&in, 2, time.Hour); got != golden {
		t.Errorf("an explicit APPROVAL kind moved the digest to %s", got)
	}
}
