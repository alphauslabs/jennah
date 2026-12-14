package approvals

import (
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"
)

// Approval kinds, as persisted in Approvals.Kind. A NULL column is a row written
// before kinds existed, and the reader maps it to KindApproval (see scanApproval).
//
// The kind is the authority for the SHAPE of the ask and for which decision
// values are accepted. It is checked as a pair with the stored rule (ValidKindRule)
// and never inferred from it, nor the rule from it.
const (
	KindApproval = "APPROVAL"
	KindQuestion = "QUESTION"
)

// ValidKind reports whether the platform accepts a kind. Every kind is matched
// explicitly; an unrecognized one is refused, never defaulted.
func ValidKind(k string) bool {
	switch k {
	case KindApproval, KindQuestion:
		return true
	default:
		return false
	}
}

// ValidKindRule reports whether a kind and a resolution rule form a permitted
// pair: an approval resolves under ANY_ONE or ALL, a question under FIRST_ANSWER.
// Any other pair, including one with a kind or rule this build does not know, is
// unresolvable. Both halves are matched explicitly, so a rule added later is
// refused here until a build names it.
func ValidKindRule(kind, quorum string) bool {
	switch kind {
	case KindApproval:
		switch quorum {
		case QuorumAnyOne, QuorumAll:
			return true
		}
	case KindQuestion:
		switch quorum {
		case QuorumFirstAnswer:
			return true
		}
	}
	return false
}

// decisionAllowed reports whether a decision value belongs to a kind. Reject is
// accepted by both: on a question it records that the approver declined.
func decisionAllowed(kind, decision string) bool {
	switch kind {
	case KindApproval:
		return decision == DecisionApprove || decision == DecisionReject
	case KindQuestion:
		return decision == DecisionAnswer || decision == DecisionReject
	default:
		return false
	}
}

// resolvingDecision is the decision value counted against RequiredApprovals for
// a kind, and resolvedStatus the terminal status reaching that count produces.
// Both are keyed on the KIND, never on the rule name, so the rules of one kind
// stay indistinguishable to the counting path. ok is false for a kind this build
// does not know, which the decision path refuses before it gets here.
func resolvingDecision(kind string) (decision, resolved string, ok bool) {
	switch kind {
	case KindApproval:
		return DecisionApprove, StatusApproved, true
	case KindQuestion:
		return DecisionAnswer, StatusAnswered, true
	default:
		return "", "", false
	}
}

// Question bounds (design D6). Reported in the API documentation; lengths are in
// characters, not bytes.
const (
	MaxQuestionChoices      = 10
	MaxChoiceIDLen          = 64
	MaxChoiceLabelLen       = 200
	MaxChoiceDescriptionLen = 1000
	MaxAnswerTextLen        = 4000
)

// choiceIDPattern keeps a caller-chosen id safe to echo in CLI output and HTML
// attributes without escaping rules of its own.
var choiceIDPattern = regexp.MustCompile(`^[A-Za-z0-9_.-]+$`)

// Choice is one option a question offers.
type Choice struct {
	ID          string `json:"id"`
	Label       string `json:"label"`
	Description string `json:"description,omitempty"`
}

// Question is what a question asks, stored whole as Approvals.QuestionJson. The
// choice order is part of the question: the decision page presents them in it.
type Question struct {
	Choices       []Choice `json:"choices,omitempty"`
	MultiSelect   bool     `json:"multiSelect,omitempty"`
	AllowFreeText bool     `json:"allowFreeText,omitempty"`
}

// empty reports whether q carries nothing a question would ask.
func (q *Question) empty() bool {
	return q == nil || (len(q.Choices) == 0 && !q.MultiSelect && !q.AllowFreeText)
}

// Answer is a recorded answer to a question. ChoiceIDs, ChoiceLabels, and Text are
// stored as ApprovalDecisions.AnswerJson; ApproverID and AnsweredAt come from the
// decision row itself.
type Answer struct {
	ChoiceIDs    []string `json:"choiceIds,omitempty"`
	ChoiceLabels []string `json:"choiceLabels,omitempty"`
	Text         string   `json:"text,omitempty"`

	ApproverID string    `json:"-"`
	AnsweredAt time.Time `json:"-"`
}

// ErrKindRuleMismatch is a stored approval whose kind and rule are not a
// permitted pair, or whose question cannot be read. Unresolvable: a read reports
// it as stored, and a decision against it is refused.
var ErrKindRuleMismatch = errors.New("stored kind and resolution rule do not match")

// validateQuestion checks a question's shape and bounds at creation.
func validateQuestion(q *Question) error {
	if q == nil || (len(q.Choices) == 0 && !q.AllowFreeText) {
		return invalidRequest("a question must offer choices, free text, or both")
	}
	if q.MultiSelect && len(q.Choices) == 0 {
		return invalidRequest("multi_select requires choices")
	}
	if len(q.Choices) > MaxQuestionChoices {
		return invalidRequest("%d choices exceeds the maximum of %d", len(q.Choices), MaxQuestionChoices)
	}
	seen := make(map[string]bool, len(q.Choices))
	for i, c := range q.Choices {
		switch {
		case c.ID == "":
			return invalidRequest("choice %d has no id", i)
		case utf8.RuneCountInString(c.ID) > MaxChoiceIDLen:
			return invalidRequest("choice id %q exceeds the maximum of %d characters", c.ID, MaxChoiceIDLen)
		case !choiceIDPattern.MatchString(c.ID):
			return invalidRequest("choice id %q may contain only letters, digits, '_', '.', and '-'", c.ID)
		case seen[c.ID]:
			return invalidRequest("choice id %q is listed twice", c.ID)
		case strings.TrimSpace(c.Label) == "":
			return invalidRequest("choice %q has no label", c.ID)
		case utf8.RuneCountInString(c.Label) > MaxChoiceLabelLen:
			return invalidRequest("choice %q label exceeds the maximum of %d characters", c.ID, MaxChoiceLabelLen)
		case utf8.RuneCountInString(c.Description) > MaxChoiceDescriptionLen:
			return invalidRequest("choice %q description exceeds the maximum of %d characters", c.ID, MaxChoiceDescriptionLen)
		}
		seen[c.ID] = true
	}
	return nil
}

// validateAnswer checks an answer against the question it answers and returns it
// with the offered labels filled in, in the order the ids were given. It runs
// inside the decision transaction against the STORED question, so a forged
// submission cannot name a choice the question never offered.
func validateAnswer(q *Question, a *Answer) (*Answer, error) {
	if a == nil {
		return nil, invalidRequest("an ANSWER decision requires an answer")
	}
	labels := make(map[string]string, len(q.Choices))
	for _, c := range q.Choices {
		labels[c.ID] = c.Label
	}
	out := &Answer{Text: a.Text}
	if strings.TrimSpace(out.Text) == "" {
		out.Text = ""
	}
	picked := make(map[string]bool, len(a.ChoiceIDs))
	for _, id := range a.ChoiceIDs {
		label, offered := labels[id]
		if !offered {
			return nil, invalidRequest("choice %q was not offered by this question", id)
		}
		if picked[id] {
			return nil, invalidRequest("choice %q is selected twice", id)
		}
		picked[id] = true
		out.ChoiceIDs = append(out.ChoiceIDs, id)
		out.ChoiceLabels = append(out.ChoiceLabels, label)
	}
	if !q.MultiSelect && len(out.ChoiceIDs) > 1 {
		return nil, invalidRequest("this question accepts exactly one choice")
	}
	if out.Text != "" && !q.AllowFreeText {
		return nil, invalidRequest("this question does not accept free text")
	}
	if len(out.ChoiceIDs) == 0 && out.Text == "" {
		return nil, invalidRequest("an answer must select a choice or carry text; to decline, reject instead")
	}
	if n := utf8.RuneCountInString(out.Text); n > MaxAnswerTextLen {
		return nil, invalidRequest("the answer text is %d characters, over the maximum of %d", n, MaxAnswerTextLen)
	}
	return out, nil
}

// encodeJSON renders a stored JSON column, with nil as NULL.
func encodeJSON(v any) (any, error) {
	b, err := json.Marshal(v)
	if err != nil {
		return nil, err
	}
	return stringParam(string(b)), nil
}

// decodeQuestion parses Approvals.QuestionJson. An empty column is no question.
func decodeQuestion(s string) (*Question, error) {
	if s == "" {
		return nil, nil
	}
	var q Question
	if err := json.Unmarshal([]byte(s), &q); err != nil {
		return nil, fmt.Errorf("approvals: unreadable question: %w", err)
	}
	return &q, nil
}

// decodeAnswer parses ApprovalDecisions.AnswerJson. An empty column is no answer.
func decodeAnswer(s string) (*Answer, error) {
	if s == "" {
		return nil, nil
	}
	var a Answer
	if err := json.Unmarshal([]byte(s), &a); err != nil {
		return nil, fmt.Errorf("approvals: unreadable answer: %w", err)
	}
	return &a, nil
}

// writeQuestion appends the canonical encoding of a question to a digest: the
// choices in order (id, label, description), then the two flags. Order matters,
// because the same choices in a different order are a different question.
func writeQuestion(write func(...string), q *Question) {
	if q == nil {
		q = &Question{}
	}
	write(fmt.Sprintf("choices=%d", len(q.Choices)))
	for _, c := range q.Choices {
		write(c.ID, c.Label, c.Description)
	}
	write(fmt.Sprintf("multi=%t", q.MultiSelect), fmt.Sprintf("freetext=%t", q.AllowFreeText))
}

// answerFrom picks the resolving answer of an ANSWERED question out of its
// decisions. Nil for anything else.
func answerFrom(a *Approval, decisions []*Decision) *Answer {
	if !answered(a) {
		return nil
	}
	for _, d := range decisions {
		if d.Decision == DecisionAnswer && d.Answer != nil {
			return d.Answer
		}
	}
	return nil
}

// answered reports whether a is a question that received its answer. Both halves
// are positive matches, so nothing else is read as one.
func answered(a *Approval) bool {
	return a.Kind == KindQuestion && a.Status == StatusAnswered
}
