// Package templates renders the platform's outbound notifications into
// mailer.Messages.
//
// ONE DATA STRUCT, TWO RENDERINGS. Each notification has a text body and an
// optional HTML alternative built from the SAME input, so the two can never say
// different things — which matters more than it sounds, because the recipient's
// client picks one and the audit conversation afterwards is about "what the email
// said". The text part is the message; the HTML is a nicer rendering of it, not a
// richer one.
//
// The templates live here rather than in internal/approvals because a template
// produces a mailer.Message and knows nothing about Spanner, and because
// enterprise invitations migrate onto this path next — the second template belongs
// beside the first, not inside a feature package the first one does not import.
package templates

import (
	"bytes"
	"fmt"
	htmltemplate "html/template"
	"strings"
	texttemplate "text/template"
	"time"

	"github.com/alphauslabs/jennah/pkg/mailer"
	"github.com/alphauslabs/jennah/pkg/redact"
	"github.com/golang/glog"
)

// Message is the seam's message type, aliased so a template's signature reads as
// what it produces. An alias rather than a wrapper: a template renders a message
// the sender can take, not a thing that must be converted into one.
type Message = mailer.Message

// ApprovalRequest is everything an approval notification renders from.
//
// Title, Summary, and Payload are CALLER-SUPPLIED CONTENT — text an agent composed,
// about to leave the platform in a message. Render puts them through a
// redact.Scrubber on the way out; see its contract for why that is a required
// argument rather than an internal step.
type ApprovalRequest struct {
	// EnterpriseName is the organization asking. It leads the message because an
	// approver deciding on a request from an organization they do not recognize
	// should see that before they read anything else — it is the only handle they
	// have on whether this mail is legitimate.
	EnterpriseName string
	// ApprovalID identifies the request. Included in the body deliberately: an
	// approver whose browser blocks the link, or whose link has expired, can quote
	// this to someone who can look it up.
	ApprovalID string
	// AgentID is the agent the request is about, if any.
	AgentID string
	// Requester names who in the enterprise asked, as the end of "... from
	// <Requester>.": "its API key <label> (ending <last4>)", "an API key created
	// by <email>", or a member's email. Empty when unknown, and the opening then
	// names the enterprise alone (improve-approval-email).
	Requester string

	Title   string
	Summary string
	// Payload is the structured detail, already rendered to a human-readable form
	// (pretty-printed JSON) by the caller. Empty is fine and common.
	Payload string

	// ApproverEmail is who this copy is addressed to. One message, one approver,
	// one token — there is no batched form of this notification.
	ApproverEmail string
	// ExpiresAt is the deadline. Stated in the body because the failure mode this
	// feature has is a request that quietly expires; a human who knows the deadline
	// can act on it.
	ExpiresAt time.Time
	// OnExpireDenies is true when reaching the deadline undecided REJECTS the
	// request rather than merely expiring it. Worth saying plainly: "not answering
	// is a no" changes how urgently a person treats the mail.
	OnExpireDenies bool

	// RequiredApprovals and TotalApprovers let the body say "you are one of three
	// approvers, and all three must approve" — which is the difference between an
	// approver who acts and one who assumes a colleague will.
	RequiredApprovals int
	TotalApprovers    int

	// ConsoleURL is the configured console approvals page, absolute and https,
	// with no fragment of its own.
	ConsoleURL string
	// Token is the capability token. It is appended to ConsoleURL as a URL
	// FRAGMENT and appears nowhere else — browsers do not send a fragment to
	// servers, so the token reaches the approver's browser and neither the
	// console's access log, a referrer header, a link-rewriting proxy's telemetry,
	// nor jennah's own logs.
	//
	// Empty when RequireAuthenticatedDecider is set: there is no link to hand out,
	// because the token path would be refused.
	Token string
	// RequireAuthenticatedDecider is true when a capability link is not accepted as
	// authority for this request. The message then directs the approver to sign in
	// rather than offering an action that will be refused.
	RequireAuthenticatedDecider bool

	// Question is set when the request is a question rather than an approval. The
	// message is then worded as a question with an answer to give: no approve,
	// reject, or deny wording, and an expiry note that does not call silence a no.
	// Its choice labels and descriptions are caller-supplied content, scrubbed like
	// Title, Summary, and Payload.
	Question *QuestionMail
}

// QuestionMail is what a question notification shows of the question.
type QuestionMail struct {
	Choices       []QuestionMailChoice
	MultiSelect   bool
	AllowFreeText bool
}

// QuestionMailChoice is one choice as the notification lists it. The id is not
// shown: it is the caller's handle, not something the person answering reads.
type QuestionMailChoice struct {
	Label       string
	Description string
}

// Link returns the URL the approver opens: the console page with the capability
// token in the fragment. Empty when the approval requires an authenticated
// decider, since no token is issued to be spent.
func (d ApprovalRequest) Link() string {
	if d.RequireAuthenticatedDecider || d.Token == "" {
		return d.ConsoleURL
	}
	return d.ConsoleURL + "#t=" + d.Token
}

// Deadline renders the expiry for humans, in UTC. UTC rather than a guessed local
// zone: the platform does not know the approver's, and a wrong timezone on a
// deadline is worse than an explicit one.
func (d ApprovalRequest) Deadline() string {
	return d.ExpiresAt.UTC().Format("2006-01-02 15:04 MST")
}

// Quorum renders the approver's share of the decision, or empty when they are the
// only one asked.
func (d ApprovalRequest) Quorum() string {
	switch {
	case d.TotalApprovers <= 1:
		return ""
	case d.RequiredApprovals <= 1:
		return fmt.Sprintf("%d people were asked; the first answer decides.", d.TotalApprovers)
	case d.RequiredApprovals >= d.TotalApprovers:
		return fmt.Sprintf("%d people were asked, and all %d must approve.", d.TotalApprovers, d.RequiredApprovals)
	default:
		return fmt.Sprintf("%d people were asked, and %d must approve.", d.TotalApprovers, d.RequiredApprovals)
	}
}

// ExpiryNote states what happens if nobody answers. A question only expires: it
// is never described as denied, whatever the request says.
func (d ApprovalRequest) ExpiryNote() string {
	if d.Question != nil {
		return "If nobody answers by then, the question expires unanswered."
	}
	if d.OnExpireDenies {
		return "If nobody answers by then, the request is DENIED. Not answering is a no."
	}
	return "If nobody answers by then, the request expires undecided. It is never approved automatically."
}

// The question templates are separate from the approval ones rather than
// conditionals inside them, so an approval's message stays byte-identical to what
// it was before questions existed.
const questionTextTmpl = `{{.EnterpriseName}} asks you a question{{if .Requester}} from {{.Requester}}{{end}}.

{{.Title}}
{{if .Summary}}
{{.Summary}}
{{end}}{{if .Payload}}
Details:
{{.Payload}}
{{end}}{{with .Question}}{{if .Choices}}
{{if .MultiSelect}}Choose one or more:{{else}}Choose one:{{end}}
{{range .Choices}}  - {{.Label}}{{if .Description}}: {{.Description}}{{end}}
{{end}}{{end}}{{if .AllowFreeText}}
{{if .Choices}}You can also answer in your own words.{{else}}Answer in your own words.{{end}}
{{end}}{{end}}
{{if .RequireAuthenticatedDecider}}This question must be answered by a signed-in
member, so there is no one-click link. Sign in to answer it:

  {{.ConsoleURL}}
{{else}}Open the question to answer it:

  {{.Link}}

Opening the link only shows you the question. Nothing is recorded until you
submit an answer and confirm it.
{{end}}
Deadline: {{.Deadline}}
{{.ExpiryNote}}
{{with .Quorum}}{{.}}
{{end}}
{{if .AgentID}}Agent: {{.AgentID}}
{{end}}Request: {{.ApprovalID}}
Addressed to: {{.ApproverEmail}}

You are receiving this because {{.EnterpriseName}} asked you this question.
`

const questionHTMLTmpl = `<div style="font-family:-apple-system,Segoe UI,Roboto,Helvetica,Arial,sans-serif;font-size:15px;line-height:1.5;color:#111;max-width:600px">
  <p><strong>{{.EnterpriseName}}</strong> asks you a question{{if .Requester}} from {{.Requester}}{{end}}.</p>
  <h2 style="font-size:18px;margin:20px 0 8px">{{.Title}}</h2>
  {{if .Summary}}<p style="white-space:pre-wrap">{{.Summary}}</p>{{end}}
  {{if .Payload}}<pre style="background:#f5f5f5;padding:12px;border-radius:6px;overflow-x:auto;font-size:13px">{{.Payload}}</pre>{{end}}
  {{with .Question}}{{if .Choices}}
  <p style="margin-bottom:4px">{{if .MultiSelect}}Choose one or more:{{else}}Choose one:{{end}}</p>
  <ul style="margin-top:0">{{range .Choices}}<li><strong>{{.Label}}</strong>{{if .Description}}<br><span style="color:#555">{{.Description}}</span>{{end}}</li>{{end}}</ul>
  {{end}}{{if .AllowFreeText}}<p>{{if .Choices}}You can also answer in your own words.{{else}}Answer in your own words.{{end}}</p>{{end}}{{end}}
  {{if .RequireAuthenticatedDecider}}
  <p>This question must be answered by a signed-in member, so there is no one-click link.</p>
  <p><a href="{{.ConsoleURL}}" style="display:inline-block;padding:10px 18px;background:#111;color:#fff;text-decoration:none;border-radius:6px">Sign in to answer</a></p>
  {{else}}
  <p><a href="{{.Link}}" style="display:inline-block;padding:10px 18px;background:#111;color:#fff;text-decoration:none;border-radius:6px">Answer</a></p>
  <p style="color:#555;font-size:13px">Opening the link only shows you the question. Nothing is recorded until you submit an answer and confirm it.</p>
  {{end}}
  <p><strong>Deadline:</strong> {{.Deadline}}<br>{{.ExpiryNote}}</p>
  {{with .Quorum}}<p style="color:#555;font-size:13px">{{.}}</p>{{end}}
  <hr style="border:none;border-top:1px solid #e5e5e5;margin:20px 0">
  <p style="color:#777;font-size:12px">
    {{if .AgentID}}Agent: {{.AgentID}}<br>{{end}}
    Request: {{.ApprovalID}}<br>
    Addressed to: {{.ApproverEmail}}<br>
    You are receiving this because {{.EnterpriseName}} asked you this question.
  </p>
</div>
`

const approvalTextTmpl = `{{.EnterpriseName}} asks you to approve a request{{if .Requester}} from {{.Requester}}{{end}}.

{{.Title}}
{{if .Summary}}
{{.Summary}}
{{end}}{{if .Payload}}
Details:
{{.Payload}}
{{end}}
{{if .RequireAuthenticatedDecider}}This request must be decided by a signed-in
approver, so there is no one-click link. Sign in and open your approvals:

  {{.ConsoleURL}}
{{else}}Open the request to review it and decide:

  {{.Link}}

Opening the link only shows you the request. Nothing is decided until you
choose approve or reject and confirm it.
{{end}}
Deadline: {{.Deadline}}
{{.ExpiryNote}}
{{with .Quorum}}{{.}}
{{end}}
{{if .AgentID}}Agent: {{.AgentID}}
{{end}}Request: {{.ApprovalID}}
Addressed to: {{.ApproverEmail}}

You are receiving this because {{.EnterpriseName}} listed you as an approver.
`

// The HTML alternative is deliberately plain: inline styles only, no images, no
// tracking pixel, no external stylesheet. A message asking someone to authorize an
// action should look like a message, and every remote asset is one more thing a
// corporate mail gateway strips or blocks.
const approvalHTMLTmpl = `<div style="font-family:-apple-system,Segoe UI,Roboto,Helvetica,Arial,sans-serif;font-size:15px;line-height:1.5;color:#111;max-width:600px">
  <p><strong>{{.EnterpriseName}}</strong> asks you to approve a request{{if .Requester}} from {{.Requester}}{{end}}.</p>
  <h2 style="font-size:18px;margin:20px 0 8px">{{.Title}}</h2>
  {{if .Summary}}<p style="white-space:pre-wrap">{{.Summary}}</p>{{end}}
  {{if .Payload}}<pre style="background:#f5f5f5;padding:12px;border-radius:6px;overflow-x:auto;font-size:13px">{{.Payload}}</pre>{{end}}
  {{if .RequireAuthenticatedDecider}}
  <p>This request must be decided by a signed-in approver, so there is no one-click link.</p>
  <p><a href="{{.ConsoleURL}}" style="display:inline-block;padding:10px 18px;background:#111;color:#fff;text-decoration:none;border-radius:6px">Sign in to review</a></p>
  {{else}}
  <p><a href="{{.Link}}" style="display:inline-block;padding:10px 18px;background:#111;color:#fff;text-decoration:none;border-radius:6px">Review the request</a></p>
  <p style="color:#555;font-size:13px">Opening the link only shows you the request. Nothing is decided until you choose approve or reject and confirm it.</p>
  {{end}}
  <p><strong>Deadline:</strong> {{.Deadline}}<br>{{.ExpiryNote}}</p>
  {{with .Quorum}}<p style="color:#555;font-size:13px">{{.}}</p>{{end}}
  <hr style="border:none;border-top:1px solid #e5e5e5;margin:20px 0">
  <p style="color:#777;font-size:12px">
    {{if .AgentID}}Agent: {{.AgentID}}<br>{{end}}
    Request: {{.ApprovalID}}<br>
    Addressed to: {{.ApproverEmail}}<br>
    You are receiving this because {{.EnterpriseName}} listed you as an approver.
  </p>
</div>
`

var (
	approvalText = texttemplate.Must(texttemplate.New("approval.txt").Parse(approvalTextTmpl))
	approvalHTML = htmltemplate.Must(htmltemplate.New("approval.html").Parse(approvalHTMLTmpl))
	questionText = texttemplate.Must(texttemplate.New("question.txt").Parse(questionTextTmpl))
	questionHTML = htmltemplate.Must(htmltemplate.New("question.html").Parse(questionHTMLTmpl))
)

// Render builds the notification for one approver, scrubbing caller-supplied
// content on the way.
//
// THE SCRUBBER IS A REQUIRED ARGUMENT, and that is the point. Title, Summary, and
// Payload are text an AGENT composed — routinely pasted from tool output, error
// messages, or a user's prompt, which is where stray credentials live — and this
// function is the last thing they pass through before they leave the platform in an
// envelope. Making the scrub a parameter rather than an internal step means a caller
// that wants to skip it has to write redact.None{} and be seen doing it.
//
// EVERY CALLER PASSES redact.None{}, so nothing is masked: the platform has no secrets
// detector and none is planned (add-secrets-redaction was withdrawn; see
// drop-secrets-redaction). That is the documented contract, stated to callers in
// docs/docs/approvals.md, not a gap awaiting a fix. This function stays built for the
// swap anyway, so that if the decision is ever revisited it is a one-line change here
// and visible at every call site rather than invisible in a comment.
//
// It scrubs INDEPENDENTLY of whatever the storage path did with the same values.
// The storage policy is the enterprise's choice about their own database and may
// legitimately be off; that choice does not extend to what the platform mails to a
// third party, who may be an external approver outside the enterprise entirely.
//
// The scrub does not touch the link, the deadline, or the approver's own address —
// only the three caller-supplied fields. Masking our own rendering would be a bug,
// not caution.
func (d ApprovalRequest) Render(sc redact.Scrubber) (Message, error) {
	if d.ConsoleURL == "" {
		return Message{}, fmt.Errorf("templates: approval notification has no console URL")
	}
	if strings.Contains(d.ConsoleURL, "#") {
		// The token goes in the fragment; a console URL carrying one of its own
		// would be silently overwritten.
		return Message{}, fmt.Errorf("templates: console URL must not carry a fragment: %q", d.ConsoleURL)
	}
	if !d.RequireAuthenticatedDecider && d.Token == "" {
		return Message{}, fmt.Errorf("templates: approval notification has no capability token and does not require sign-in")
	}
	if sc == nil {
		// A nil interface would silently mean "no scrub". Refusing is louder than
		// defaulting, and no legitimate caller has nothing to pass.
		return Message{}, fmt.Errorf("templates: a scrubber is required (pass redact.None{} to opt out deliberately)")
	}

	// Scrub before templating, so neither rendering can carry what the other masks.
	var masked int
	d.Title, masked = scrubCount(sc, d.Title, &masked)
	d.Summary, masked = scrubCount(sc, d.Summary, &masked)
	d.Payload, masked = scrubCount(sc, d.Payload, &masked)
	if d.Requester != "" {
		// The key label is enterprise-controlled text, like the title.
		d.Requester, masked = scrubCount(sc, d.Requester, &masked)
	}
	if d.Question != nil {
		// A copy, so scrubbing never writes through to the caller's slice.
		q := QuestionMail{MultiSelect: d.Question.MultiSelect, AllowFreeText: d.Question.AllowFreeText}
		for _, c := range d.Question.Choices {
			c.Label, masked = scrubCount(sc, c.Label, &masked)
			c.Description, masked = scrubCount(sc, c.Description, &masked)
			q.Choices = append(q.Choices, c)
		}
		d.Question = &q
	}
	if masked > 0 {
		// Logged without the matched values, obviously: the whole point is that they
		// do not travel. The count tells an operator this happened at all.
		glog.Warningf("[mail] redacted %d likely credential(s) from approval %s before sending", masked, d.ApprovalID)
	}

	textTmpl, htmlTmpl, lead := approvalText, approvalHTML, "Approval needed"
	if d.Question != nil {
		textTmpl, htmlTmpl, lead = questionText, questionHTML, "Question"
	}
	var text, html bytes.Buffer
	if err := textTmpl.Execute(&text, d); err != nil {
		return Message{}, fmt.Errorf("templates: render approval text: %w", err)
	}
	if err := htmlTmpl.Execute(&html, d); err != nil {
		return Message{}, fmt.Errorf("templates: render approval html: %w", err)
	}

	subject := fmt.Sprintf("%s: %s", lead, d.Title)
	if d.EnterpriseName != "" {
		subject = fmt.Sprintf("[%s] %s: %s", d.EnterpriseName, lead, d.Title)
	}
	return Message{
		To:      d.ApproverEmail,
		Subject: collapse(subject),
		Text:    text.String(),
		HTML:    html.String(),
	}, nil
}

// scrubCount masks one field and accumulates the replacement count.
func scrubCount(sc redact.Scrubber, s string, total *int) (string, int) {
	masked, n := sc.Scrub(s)
	*total += n
	return masked, *total
}

// collapse folds newlines and runs of whitespace out of a subject line. A subject
// containing a newline is header injection in every mail system ever built, and a
// title is caller-supplied.
func collapse(s string) string {
	s = strings.Map(func(r rune) rune {
		if r == '\n' || r == '\r' || r == '\t' {
			return ' '
		}
		return r
	}, s)
	return strings.Join(strings.Fields(s), " ")
}
