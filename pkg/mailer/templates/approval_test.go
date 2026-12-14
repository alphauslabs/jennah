package templates

import (
	"crypto/sha256"
	"fmt"
	"html"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/alphauslabs/jennah/pkg/redact"
)

func sample() ApprovalRequest {
	return ApprovalRequest{
		EnterpriseName:    "Acme",
		ApprovalID:        "apr-1",
		Title:             "Refund order 1234",
		Summary:           "Customer requested a full refund.",
		Payload:           "{\n  \"amount\": 4200\n}",
		ApproverEmail:     "dana@acme.example",
		ExpiresAt:         time.Date(2026, 8, 13, 9, 0, 0, 0, time.UTC),
		OnExpireDenies:    true,
		RequiredApprovals: 1,
		TotalApprovers:    1,
		ConsoleURL:        "https://app.example.com/approvals",
		Token:             "jennah_apr_abc123",
	}
}

// THE CENTRAL SECURITY PROPERTY OF THE WHOLE FEATURE. The token goes in the URL
// fragment and nowhere else: browsers do not send a fragment to servers, so a
// token in the path or query would land in the console's access log, in a referrer
// header, and in every link-rewriting proxy between the sender and the approver.
func TestTokenAppearsOnlyInTheFragment(t *testing.T) {
	d := sample()
	m, err := d.Render(redact.None{})
	if err != nil {
		t.Fatalf("Render: %v", err)
	}

	u, err := url.Parse(d.Link())
	if err != nil {
		t.Fatalf("parse link %q: %v", d.Link(), err)
	}
	if u.Fragment != "t="+d.Token {
		t.Errorf("fragment = %q, want %q", u.Fragment, "t="+d.Token)
	}
	if strings.Contains(u.Path, d.Token) {
		t.Errorf("token is in the URL path: %q", u.Path)
	}
	if strings.Contains(u.RawQuery, d.Token) {
		t.Errorf("token is in the query string: %q", u.RawQuery)
	}

	// And in the rendered bodies, every occurrence of the token must be preceded
	// by the fragment marker — an HTML rewrite that moved it into a query
	// parameter would still "contain the token" and must fail here.
	for name, body := range map[string]string{"text": m.Text, "html": m.HTML} {
		for _, idx := range indexesOf(body, d.Token) {
			prefix := body[:idx]
			hash := strings.LastIndexByte(prefix, '#')
			slash := strings.LastIndexAny(prefix, "?&")
			if hash < 0 || (slash > hash) {
				t.Errorf("%s body carries the token outside a fragment near: %q",
					name, snippet(body, idx))
			}
		}
	}
}

// A caller with no token and no sign-in requirement would produce a message whose
// link cannot be used. Better to fail rendering than to mail it.
func TestRenderRefusesAnUnusableNotification(t *testing.T) {
	d := sample()
	d.Token = ""
	if _, err := d.Render(redact.None{}); err == nil {
		t.Fatal("Render() = nil error for a notification with no token and no sign-in requirement")
	}

	d = sample()
	d.ConsoleURL = ""
	if _, err := d.Render(redact.None{}); err == nil {
		t.Fatal("Render() = nil error for a notification with no console URL")
	}

	d = sample()
	d.ConsoleURL = "https://app.example.com/approvals#already"
	if _, err := d.Render(redact.None{}); err == nil {
		t.Fatal("Render() = nil error for a console URL that already carries a fragment")
	}
}

// When the approval refuses the capability path, the message must not offer a link
// that will be refused — it directs the approver to sign in, and no token exists to
// leak.
func TestAuthenticatedDeciderGetsNoToken(t *testing.T) {
	d := sample()
	d.RequireAuthenticatedDecider = true
	d.Token = ""
	m, err := d.Render(redact.None{})
	if err != nil {
		t.Fatalf("Render: %v", err)
	}
	if strings.Contains(m.Text, "#t=") || strings.Contains(m.HTML, "#t=") {
		t.Error("message offers a capability link on an approval that refuses the token path")
	}
	if !strings.Contains(strings.ToLower(m.Text), "sign in") {
		t.Error("message does not direct the approver to sign in")
	}
}

// A title is caller-supplied, and a newline in a subject is header injection in
// every mail system ever built.
func TestSubjectIsSingleLine(t *testing.T) {
	d := sample()
	d.Title = "Refund\r\nBcc: attacker@evil.example"
	m, err := d.Render(redact.None{})
	if err != nil {
		t.Fatalf("Render: %v", err)
	}
	if strings.ContainsAny(m.Subject, "\r\n") {
		t.Errorf("subject contains a line break: %q", m.Subject)
	}
}

// The HTML alternative must escape caller content. html/template does this, and
// the test pins it: the templates are edited by hand and a misplaced `template.HTML`
// conversion would silently open an injection.
func TestHTMLEscapesCallerContent(t *testing.T) {
	d := sample()
	d.Summary = `<script>alert(1)</script>`
	m, err := d.Render(redact.None{})
	if err != nil {
		t.Fatalf("Render: %v", err)
	}
	if strings.Contains(m.HTML, "<script>") {
		t.Errorf("caller content was not escaped in the HTML body:\n%s", m.HTML)
	}
	// The text part carries it verbatim, which is correct — it is not markup there.
	if !strings.Contains(m.Text, "<script>") {
		t.Error("text body should carry the summary verbatim")
	}
}

// Both renderings come from the same data and must agree on the facts a reader
// would act on.
func TestTextAndHTMLAgree(t *testing.T) {
	d := sample()
	m, err := d.Render(redact.None{})
	if err != nil {
		t.Fatalf("Render: %v", err)
	}
	for _, fact := range []string{d.Title, d.ApprovalID, d.ApproverEmail, d.Deadline()} {
		if !strings.Contains(m.Text, fact) {
			t.Errorf("text body is missing %q", fact)
		}
		if !strings.Contains(m.HTML, fact) {
			t.Errorf("html body is missing %q", fact)
		}
	}
	// "Not answering is a no" is the fact most likely to change how urgently a
	// human treats the message.
	if !strings.Contains(m.Text, "DENIED") {
		t.Error("text body does not say that not answering denies the request")
	}
}

func TestQuorumWording(t *testing.T) {
	for _, tc := range []struct {
		required, total int
		want            string
	}{
		{1, 1, ""},
		{1, 3, "the first answer decides"},
		{3, 3, "all 3 must approve"},
		{2, 3, "2 must approve"},
	} {
		d := sample()
		d.RequiredApprovals, d.TotalApprovers = tc.required, tc.total
		got := d.Quorum()
		if tc.want == "" {
			if got != "" {
				t.Errorf("Quorum(%d of %d) = %q, want empty", tc.required, tc.total, got)
			}
			continue
		}
		if !strings.Contains(got, tc.want) {
			t.Errorf("Quorum(%d of %d) = %q, want it to contain %q", tc.required, tc.total, got, tc.want)
		}
	}
}

// fakeScrubber records what it was handed and masks a fixed marker, so the test can
// prove Render actually routes content through the seam.
type fakeScrubber struct {
	seen []string
}

func (f *fakeScrubber) Scrub(s string) (string, int) {
	f.seen = append(f.seen, s)
	if strings.Contains(s, "SECRET") {
		return strings.ReplaceAll(s, "SECRET", "[masked]"), 1
	}
	return s, 0
}

// The seam is only worth having if it is actually on the path. This proves every
// caller-supplied field goes through it and that what comes back is what gets
// rendered, which is the whole of what the email-delivery seam requirement asks for:
// no detector exists (see drop-secrets-redaction), so if one is ever supplied, wiring
// it in is all that is needed for it to take effect.
func TestRenderRoutesCallerContentThroughTheScrubber(t *testing.T) {
	d := sample()
	d.Title = "Refund SECRET order"
	d.Summary = "summary with SECRET inside"
	d.Payload = `{"key":"SECRET"}`
	d.Requester = "its API key SECRET writer (ending a1b2)"

	f := &fakeScrubber{}
	m, err := d.Render(f)
	if err != nil {
		t.Fatalf("Render: %v", err)
	}

	// The three caller-supplied fields and the requester, and nothing else.
	for _, want := range []string{d.Title, d.Summary, d.Payload, d.Requester} {
		found := false
		for _, got := range f.seen {
			if got == want {
				found = true
			}
		}
		if !found {
			t.Errorf("field %q never reached the scrubber", want)
		}
	}
	if len(f.seen) != 4 {
		t.Errorf("scrubber saw %d field(s), want exactly the 3 caller-supplied ones and the requester: %q", len(f.seen), f.seen)
	}

	// The masked text is what was rendered, in BOTH bodies and in the subject.
	for name, body := range map[string]string{"subject": m.Subject, "text": m.Text, "html": m.HTML} {
		if strings.Contains(body, "SECRET") {
			t.Errorf("%s carries unmasked content the scrubber replaced:\n%s", name, body)
		}
	}
	if !strings.Contains(m.Text, "[masked]") {
		t.Error("text body does not carry the scrubber's replacement")
	}
}

// A nil scrubber would silently mean "no scrub". Refusing is louder than
// defaulting, and opting out has to be written down.
func TestRenderRefusesANilScrubber(t *testing.T) {
	if _, err := sample().Render(nil); err == nil {
		t.Fatal("Render(nil) = nil error; a missing scrubber must not silently mean no scrubbing")
	}
	if _, err := sample().Render(redact.None{}); err != nil {
		t.Fatalf("Render(None{}) = %v; opting out deliberately must be allowed", err)
	}
}

func indexesOf(s, sub string) []int {
	var out []int
	for i := 0; ; {
		j := strings.Index(s[i:], sub)
		if j < 0 {
			return out
		}
		out = append(out, i+j)
		i += j + len(sub)
	}
}

func snippet(s string, at int) string {
	lo := max(0, at-40)
	hi := min(len(s), at+40)
	return s[lo:hi]
}

func sampleQuestion() ApprovalRequest {
	d := sample()
	d.Title = "Which rollout plan?"
	d.OnExpireDenies = false
	d.RequiredApprovals, d.TotalApprovers = 1, 2
	d.Question = &QuestionMail{
		Choices: []QuestionMailChoice{
			{Label: "Canary first", Description: "5% for an hour"},
			{Label: "All at once"},
		},
		AllowFreeText: true,
	}
	return d
}

// A question mail asks a question: no approve, reject, or deny wording anywhere a
// reader sees, an answer as its call to action, and an expiry that is not a no.
func TestQuestionMailIsWordedAsAQuestion(t *testing.T) {
	for name, d := range map[string]ApprovalRequest{
		"link": sampleQuestion(),
		"sign-in": func() ApprovalRequest {
			d := sampleQuestion()
			d.RequireAuthenticatedDecider, d.Token = true, ""
			return d
		}(),
		"deny-flag": func() ApprovalRequest { d := sampleQuestion(); d.OnExpireDenies = true; return d }(),
	} {
		m, err := d.Render(redact.None{})
		if err != nil {
			t.Fatalf("%s: Render: %v", name, err)
		}
		for part, body := range map[string]string{"subject": m.Subject, "text": m.Text, "html": m.HTML} {
			lower := strings.ToLower(body)
			for _, word := range []string{"approve", "reject", "deny", "denied", "not answering is a no"} {
				if strings.Contains(lower, word) {
					t.Errorf("%s %s contains %q:\n%s", name, part, word, body)
				}
			}
			if !strings.Contains(lower, "expires unanswered") && part != "subject" {
				t.Errorf("%s %s has no unanswered-expiry note", name, part)
			}
		}
		if !strings.Contains(m.Subject, "Question: Which rollout plan?") {
			t.Errorf("%s subject = %q", name, m.Subject)
		}
		if !strings.Contains(m.Text, "Canary first: 5% for an hour") || !strings.Contains(m.Text, "Choose one:") {
			t.Errorf("%s text does not list the choices:\n%s", name, m.Text)
		}
		if !strings.Contains(m.Text, "own words") {
			t.Errorf("%s text does not mention free text:\n%s", name, m.Text)
		}
	}

	link, _ := sampleQuestion().Render(redact.None{})
	if !strings.Contains(link.HTML, ">Answer</a>") || !strings.Contains(link.Text, "Open the question to answer it") {
		t.Error("the call to action is not to answer")
	}
	if !strings.Contains(link.Text, "#t="+sample().Token) {
		t.Error("question mail carries no fragment link")
	}

	multi := sampleQuestion()
	multi.Question.MultiSelect = true
	if m, _ := multi.Render(redact.None{}); !strings.Contains(m.Text, "Choose one or more:") {
		t.Errorf("multi-select question does not say so:\n%s", m.Text)
	}
}

// Choice labels and descriptions are caller content and go through the seam.
func TestQuestionChoicesGoThroughTheScrubber(t *testing.T) {
	d := sampleQuestion()
	d.Question.Choices[0].Label = "Use key SECRET"
	d.Question.Choices[1].Description = "SECRET in the description"
	f := &fakeScrubber{}
	m, err := d.Render(f)
	if err != nil {
		t.Fatalf("Render: %v", err)
	}
	if len(f.seen) != 3+2*len(d.Question.Choices) {
		t.Errorf("scrubber saw %d field(s), want title, summary, payload, and each choice's label and description: %q", len(f.seen), f.seen)
	}
	for part, body := range map[string]string{"text": m.Text, "html": m.HTML} {
		if strings.Contains(body, "SECRET") {
			t.Errorf("%s carries an unmasked choice:\n%s", part, body)
		}
		if !strings.Contains(body, "Use key [masked]") {
			t.Errorf("%s does not carry the scrubbed label", part)
		}
	}
	// The caller's question is not written through.
	if d.Question.Choices[0].Label != "Use key SECRET" {
		t.Error("Render modified the caller's question")
	}
}

// An approval's message is byte-identical to the rendering before questions
// existed, except for the opening line improve-approval-email rewrote: the new
// opening is put back to the old one before hashing, so any other difference
// still fails. The hashes were taken from the pre-question templates.
func TestApprovalMailUnchangedByQuestions(t *testing.T) {
	for auth, want := range map[bool]string{
		false: "8a50b7deafcbfdbbc5a3cb84e90f6d6cd9f9229aac6ed082c4751654be2d142e",
		true:  "89a1a63ae5afa06c1890e4176f3659cb26af4777ad197034de4cf14af2cfdcc3",
	} {
		d := ApprovalRequest{
			EnterpriseName: "Acme", ApprovalID: "apr-1", AgentID: "agent-7", Title: "Refund order 1234",
			Summary: "Customer requested a full refund.", Payload: "{\n  \"amount\": 4200\n}",
			ApproverEmail: "dana@acme.example", ExpiresAt: time.Date(2026, 8, 13, 9, 0, 0, 0, time.UTC),
			OnExpireDenies: true, RequiredApprovals: 2, TotalApprovers: 3,
			ConsoleURL: "https://app.example.com/approvals", Token: "jennah_apr_abc123",
		}
		if auth {
			d.RequireAuthenticatedDecider, d.Token, d.OnExpireDenies = true, "", false
		}
		m, err := d.Render(redact.None{})
		if err != nil {
			t.Fatalf("Render: %v", err)
		}
		text := strings.Replace(m.Text, "Acme asks you to approve a request.", "Acme is asking you to approve something.", 1)
		html := strings.Replace(m.HTML, "<strong>Acme</strong> asks you to approve a request.", "<strong>Acme</strong> is asking you to approve something.", 1)
		got := fmt.Sprintf("%x", sha256.Sum256([]byte(m.Subject+"\x00"+text+"\x00"+html+"\x00"+m.To)))
		if got != want {
			t.Errorf("approval mail (auth=%t) changed: hash %s, want %s\n%s", auth, got, want, m.Text)
		}
	}
}

// The console renders a summary as markdown; email does not. The message carries
// the summary's source, line breaks and markup characters included, so the
// approver reading the email sees exactly what the agent wrote: verbatim in the
// text part, and HTML-escaped (shown, never interpreted) in the HTML part.
func TestMarkdownSummaryIsMailedAsSource(t *testing.T) {
	const md = "# Refund\n\nCustomer **Globex** wants `$1,200` & a note.\n\n- order 1234\n- [ticket](https://support.example/t/9)\n\n| a | b |\n|---|---|\n| 1 | 2 |\n\n<!-- note -->"
	approval := sample()
	approval.Summary = md
	question := sample()
	question.Summary = md
	question.Question = &QuestionMail{Choices: []QuestionMailChoice{{Label: "Yes"}, {Label: "No"}}}
	for name, d := range map[string]ApprovalRequest{"approval": approval, "question": question} {
		m, err := d.Render(redact.None{})
		if err != nil {
			t.Fatalf("%s: Render: %v", name, err)
		}
		if !strings.Contains(m.Text, md) {
			t.Errorf("%s: text body does not carry the summary source verbatim:\n%s", name, m.Text)
		}
		if want := html.EscapeString(md); !strings.Contains(m.HTML, want) {
			t.Errorf("%s: html body does not carry the escaped summary source %q:\n%s", name, want, m.HTML)
		}
		if strings.Contains(m.HTML, "<h1>Refund") || strings.Contains(m.HTML, "<strong>Globex") || strings.Contains(m.HTML, "<!-- note") {
			t.Errorf("%s: html body rendered or interpreted the summary:\n%s", name, m.HTML)
		}
	}
}

// The opening names who asked, for both kinds and both parts, and never says
// "something" (improve-approval-email, task 1.1).
func TestOpeningNamesTheRequester(t *testing.T) {
	for _, tc := range []struct {
		name, requester, want string
		question              bool
	}{
		{"key", "its API key guardrail e2e writer (ending a1b2)", "Acme asks you to approve a request from its API key guardrail e2e writer (ending a1b2).", false},
		{"older key", "an API key created by ops@acme.example", "Acme asks you to approve a request from an API key created by ops@acme.example.", false},
		{"member", "ops@acme.example", "Acme asks you a question from ops@acme.example.", true},
		{"unknown approval", "", "Acme asks you to approve a request.", false},
		{"unknown question", "", "Acme asks you a question.", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := sample()
			if tc.question {
				d = sampleQuestion()
			}
			d.Requester = tc.requester
			m, err := d.Render(redact.None{})
			if err != nil {
				t.Fatal(err)
			}
			if !strings.HasPrefix(m.Text, tc.want+"\n") {
				t.Fatalf("text opening:\n%s", strings.SplitN(m.Text, "\n", 2)[0])
			}
			if !strings.Contains(m.HTML, "<strong>Acme</strong>"+strings.TrimPrefix(tc.want, "Acme")) {
				t.Fatalf("html opening missing %q:\n%s", tc.want, m.HTML)
			}
			for _, body := range []string{m.Text, m.HTML} {
				if strings.Contains(body, "something") {
					t.Fatalf("says something:\n%s", body)
				}
			}
		})
	}
}
