package approvals

import (
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"
)

// TestValidateCreateRefusalsAreInvalidRequest verifies every refusal a caller
// can cause with the request's own content is an *InvalidRequestError, so the
// service reports it as INVALID_ARGUMENT rather than INTERNAL.
func TestValidateCreateRefusalsAreInvalidRequest(t *testing.T) {
	valid := func() *CreateInput {
		return &CreateInput{
			EnterpriseID: "ent-1",
			RequestKey:   "key-1",
			Title:        "Ship it?",
			Quorum:       QuorumAnyOne,
			Approvers:    []ApproverInput{{Email: "a@example.com"}},
		}
	}
	tooMany := make([]ApproverInput, MaxApprovers+1)
	for i := range tooMany {
		tooMany[i] = ApproverInput{Email: fmt.Sprintf("a%d@example.com", i)}
	}

	for _, tc := range []struct {
		name   string
		mutate func(*CreateInput)
		want   string
	}{
		{"missing request_key", func(in *CreateInput) { in.RequestKey = " " }, "request_key"},
		{"missing title", func(in *CreateInput) { in.Title = "" }, "title"},
		{"title too long", func(in *CreateInput) { in.Title = strings.Repeat("x", MaxTitleLen+1) }, "maximum of 256"},
		{"title too long in characters", func(in *CreateInput) { in.Title = strings.Repeat("é", MaxTitleLen+1) }, "257 characters"},
		{"summary too long", func(in *CreateInput) { in.Summary = strings.Repeat("x", MaxSummaryLen+1) }, "maximum of 16000"},
		{"no approvers", func(in *CreateInput) { in.Approvers = nil }, "at least one approver"},
		{"too many approvers", func(in *CreateInput) { in.Approvers = tooMany }, "cap of 25"},
		{"bad on_expire", func(in *CreateInput) { in.OnExpire = "maybe" }, "on_expire"},
		{"ttl over max", func(in *CreateInput) { in.TTL = MaxTTL + time.Second }, "ttl_seconds"},
		{"unusable email", func(in *CreateInput) { in.Approvers = []ApproverInput{{Email: "nobody"}} }, "usable email"},
		{"duplicate approver", func(in *CreateInput) {
			in.Approvers = []ApproverInput{{Email: "a@example.com"}, {Email: " A@example.com"}}
		}, "listed twice"},
		{"bad channel", func(in *CreateInput) { in.Approvers = []ApproverInput{{Email: "a@example.com", Channel: "pager"}} }, "channel"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			in := valid()
			tc.mutate(in)
			err := validateCreate(in)
			var ir *InvalidRequestError
			if !errors.As(err, &ir) || !errors.Is(err, ErrInvalidRequest) {
				t.Fatalf("err = %v, want an *InvalidRequestError", err)
			}
			if !strings.Contains(ir.Reason, tc.want) {
				t.Errorf("reason = %q, want it to mention %q", ir.Reason, tc.want)
			}
		})
	}

	if err := validateCreate(valid()); err != nil {
		t.Fatalf("valid input refused: %v", err)
	}
}

// TestValidateCreateQuestions covers every human-approvals creation scenario that
// is about a question's kind, shape, bounds, rule, and expiry disposition.
func TestValidateCreateQuestions(t *testing.T) {
	question := func() *CreateInput {
		return &CreateInput{
			EnterpriseID: "ent-1",
			RequestKey:   "key-1",
			Title:        "Which design?",
			Kind:         KindQuestion,
			Approvers:    []ApproverInput{{Email: "a@example.com"}},
			Question: &Question{Choices: []Choice{
				{ID: "a", Label: "Option A"},
				{ID: "b", Label: "Option B", Description: "the slower one"},
			}},
		}
	}
	tooManyChoices := make([]Choice, MaxQuestionChoices+1)
	for i := range tooManyChoices {
		tooManyChoices[i] = Choice{ID: fmt.Sprintf("c%d", i), Label: "x"}
	}

	for _, tc := range []struct {
		name   string
		mutate func(*CreateInput)
		want   string
	}{
		{"unknown kind", func(in *CreateInput) { in.Kind = "POLL" }, "unrecognized kind"},
		{"no question", func(in *CreateInput) { in.Question = nil }, "choices, free text, or both"},
		{"neither choices nor free text", func(in *CreateInput) { in.Question = &Question{} }, "choices, free text, or both"},
		{"multi-select without choices", func(in *CreateInput) {
			in.Question = &Question{MultiSelect: true, AllowFreeText: true}
		}, "multi_select requires choices"},
		{"too many choices", func(in *CreateInput) { in.Question.Choices = tooManyChoices }, "maximum of 10"},
		{"duplicate choice id", func(in *CreateInput) { in.Question.Choices[1].ID = "a" }, `"a" is listed twice`},
		{"choice without id", func(in *CreateInput) { in.Question.Choices[0].ID = "" }, "has no id"},
		{"choice id pattern", func(in *CreateInput) { in.Question.Choices[0].ID = "a b" }, "may contain only"},
		{"choice id too long", func(in *CreateInput) { in.Question.Choices[0].ID = strings.Repeat("a", MaxChoiceIDLen+1) }, "maximum of 64"},
		{"choice without label", func(in *CreateInput) { in.Question.Choices[0].Label = " " }, "has no label"},
		{"label too long", func(in *CreateInput) { in.Question.Choices[0].Label = strings.Repeat("x", MaxChoiceLabelLen+1) }, "maximum of 200"},
		{"description too long", func(in *CreateInput) {
			in.Question.Choices[0].Description = strings.Repeat("x", MaxChoiceDescriptionLen+1)
		}, "maximum of 1000"},
		{"question with rule ALL", func(in *CreateInput) { in.Quorum = QuorumAll }, "does not accept quorum ALL"},
		{"question with rule ANY_ONE", func(in *CreateInput) { in.Quorum = QuorumAnyOne }, "does not accept quorum ANY_ONE"},
		{"question denied on expiry", func(in *CreateInput) { in.OnExpire = OnExpireDeny }, "on_expire DENY"},
		{"approval with choices", func(in *CreateInput) {
			in.Kind, in.Quorum = KindApproval, QuorumAnyOne
		}, "only on kind QUESTION"},
		{"approval with free-text flag", func(in *CreateInput) {
			in.Kind, in.Quorum, in.Question = KindApproval, QuorumAnyOne, &Question{AllowFreeText: true}
		}, "only on kind QUESTION"},
		{"approval with the question rule", func(in *CreateInput) {
			in.Kind, in.Quorum, in.Question = KindApproval, QuorumFirstAnswer, nil
		}, "does not accept quorum FIRST_ANSWER"},
		{"no kind with the question rule", func(in *CreateInput) {
			in.Kind, in.Quorum, in.Question = "", QuorumFirstAnswer, nil
		}, "does not accept quorum FIRST_ANSWER"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			in := question()
			tc.mutate(in)
			err := validateCreate(in)
			var ir *InvalidRequestError
			if !errors.As(err, &ir) || !errors.Is(err, ErrInvalidRequest) {
				t.Fatalf("err = %v, want an *InvalidRequestError", err)
			}
			if !strings.Contains(ir.Reason, tc.want) {
				t.Errorf("reason = %q, want it to mention %q", ir.Reason, tc.want)
			}
		})
	}

	// A question naming no rule and no disposition takes its only permitted ones.
	in := question()
	if err := validateCreate(in); err != nil {
		t.Fatalf("valid question refused: %v", err)
	}
	if in.Quorum != QuorumFirstAnswer || in.OnExpire != OnExpireExpire {
		t.Errorf("question defaults = (%s, %s), want (FIRST_ANSWER, EXPIRE)", in.Quorum, in.OnExpire)
	}
	if req, ok := RequiredFor(in.Quorum, len(in.Approvers)); !ok || req != 1 {
		t.Errorf("RequiredFor(FIRST_ANSWER) = (%d, %t), want (1, true)", req, ok)
	}

	// A free-text-only question is a question.
	in = question()
	in.Question = &Question{AllowFreeText: true}
	if err := validateCreate(in); err != nil {
		t.Errorf("free-text-only question refused: %v", err)
	}

	// A creation naming no kind is an approval, with its defaults unchanged.
	ap := &CreateInput{EnterpriseID: "e", RequestKey: "k", Title: "t", Quorum: QuorumAnyOne,
		Approvers: []ApproverInput{{Email: "a@example.com"}}}
	if err := validateCreate(ap); err != nil {
		t.Fatalf("approval refused: %v", err)
	}
	if ap.Kind != KindApproval || ap.OnExpire != OnExpireDeny || ap.Question != nil {
		t.Errorf("approval normalized to kind=%s on_expire=%s question=%v", ap.Kind, ap.OnExpire, ap.Question)
	}
}

func TestValidateAnswer(t *testing.T) {
	single := &Question{Choices: []Choice{{ID: "a", Label: "A"}, {ID: "b", Label: "B"}}}
	multi := &Question{Choices: single.Choices, MultiSelect: true}
	both := &Question{Choices: single.Choices, AllowFreeText: true}
	textOnly := &Question{AllowFreeText: true}

	for _, tc := range []struct {
		name string
		q    *Question
		a    *Answer
		want string
	}{
		{"missing answer", single, nil, "requires an answer"},
		{"unoffered choice", single, &Answer{ChoiceIDs: []string{"z"}}, "was not offered"},
		{"two choices on single-select", single, &Answer{ChoiceIDs: []string{"a", "b"}}, "exactly one"},
		{"same choice twice", multi, &Answer{ChoiceIDs: []string{"a", "a"}}, "selected twice"},
		{"free text not accepted", single, &Answer{ChoiceIDs: []string{"a"}, Text: "also"}, "does not accept free text"},
		{"empty", both, &Answer{}, "select a choice or carry text"},
		{"whitespace text only", textOnly, &Answer{Text: "  "}, "select a choice or carry text"},
		{"text too long", textOnly, &Answer{Text: strings.Repeat("x", MaxAnswerTextLen+1)}, "maximum of 4000"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := validateAnswer(tc.q, tc.a)
			var ir *InvalidRequestError
			if !errors.As(err, &ir) {
				t.Fatalf("err = %v, want an *InvalidRequestError", err)
			}
			if !strings.Contains(ir.Reason, tc.want) {
				t.Errorf("reason = %q, want it to mention %q", ir.Reason, tc.want)
			}
		})
	}

	// Labels are filled from the question in the order the ids were given.
	got, err := validateAnswer(multi, &Answer{ChoiceIDs: []string{"b", "a"}, ChoiceLabels: []string{"forged"}})
	if err != nil {
		t.Fatalf("multi answer refused: %v", err)
	}
	if strings.Join(got.ChoiceLabels, ",") != "B,A" {
		t.Errorf("labels = %v, want [B A] from the stored question, not the submission", got.ChoiceLabels)
	}
	// A choice and text together, where both are offered.
	if got, err := validateAnswer(both, &Answer{ChoiceIDs: []string{"a"}, Text: "because"}); err != nil || got.Text != "because" {
		t.Errorf("choice plus text = (%v, %v)", got, err)
	}
}

// The bounds count characters, so a title at the stored width in multi-byte
// characters is admitted, and the summary bound sits exactly at its limit.
func TestTitleAndSummaryBoundsAdmitTheLimit(t *testing.T) {
	in := &CreateInput{
		EnterpriseID: "e", RequestKey: "k", Quorum: QuorumAnyOne,
		Title:     strings.Repeat("é", MaxTitleLen),
		Summary:   strings.Repeat("x", MaxSummaryLen),
		Approvers: []ApproverInput{{Email: "a@example.com"}},
	}
	if err := validateCreate(in); err != nil {
		t.Fatalf("a title and summary at their limits were refused: %v", err)
	}
}
