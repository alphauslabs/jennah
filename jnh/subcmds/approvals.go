package subcmds

import (
	"context"
	"encoding/json"
	"fmt"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"

	approvalpb "github.com/alphauslabs/jennah-sdk-go/jennah/approval/v1"
	"github.com/alphauslabs/jennah/jnh/mdtext"
	"github.com/spf13/cobra"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/structpb"
)

// ApprovalsCmd is the parent for the requesting side of human approvals, mapping
// to the ApprovalService REST surface under /v1/approvals.
//
// THE DECIDING SIDE IS DELIBERATELY ABSENT. There is no `jnh approvals decide`,
// and that is not an oversight to be filled in later: a decision must come from
// the emailed link or from a signed-in approver in the console, and the whole
// point of the feature is that the party who raised the request cannot satisfy
// it. A CLI subcommand that took a token on the command line would also put a
// live credential into shell history and process listings, which is exactly what
// the fragment-delivery design spends its effort avoiding.
func ApprovalsCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "approvals",
		Short: "Raise and track human approval requests",
		Long: `Create, inspect, list, cancel, and wait on approval requests.

An approval asks one or more named humans to approve something, and records
their answer. Jennah RECORDS the decision; it does not enforce it: acting on
the outcome is your code's job.

A question (approvals ask) asks "which?" or "what?" instead of "may I?": the
human picks from choices, writes an answer, or both, and the answer comes back
on the request.

Decisions are made from the emailed link or in the console, never from this
CLI: the party that raised a request may not satisfy it.`,
	}
	cmd.AddCommand(approvalCreateCmd(), approvalAskCmd(), approvalGetCmd(), approvalListCmd(),
		approvalCancelCmd(), approvalWaitCmd(), approvalResendCmd(),
		approverAllowlistCmd())
	return cmd
}

func approvalCreateCmd() *cobra.Command {
	var (
		requestKey  string
		title       string
		summary     string
		payloadJSON string
		approvers   []string
		agentID     string
		quorum      string
		ttl         time.Duration
		onExpire    string
		distinct    bool
		authDecider bool
		toMemory    bool
		wait        bool
		waitTimeout time.Duration
	)
	cmd := &cobra.Command{
		Use:   "create",
		Short: "Raise an approval request",
		Long: `Raise an approval request and notify its approvers.

Success means the request is DURABLY RECORDED, not that anyone was notified.
Read it back to see per-approver delivery state; "created" is not "delivered".

--request-key is required and is what makes a retry safe: replaying the same key
with the same content returns the original request and emails nobody twice.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			if requestKey == "" {
				return fmt.Errorf("--request-key is required: without one, a retried create emails every approver twice")
			}
			if len(approvers) == 0 {
				return fmt.Errorf("at least one --approver is required")
			}
			q, err := parseQuorum(quorum)
			if err != nil {
				return err
			}
			exp, err := parseOnExpire(onExpire)
			if err != nil {
				return err
			}
			payload, err := parsePayload(payloadJSON)
			if err != nil {
				return err
			}

			in := &approvalpb.CreateApprovalRequest{
				RequestKey:                  requestKey,
				AgentId:                     agentID,
				Title:                       title,
				Summary:                     summary,
				Payload:                     payload,
				Quorum:                      q,
				OnExpire:                    exp,
				RequireDistinctApprover:     distinct,
				RequireAuthenticatedDecider: authDecider,
				RecordToMemory:              toMemory,
				TtlSeconds:                  int32(ttl / time.Second),
			}
			for _, a := range approvers {
				in.Approvers = append(in.Approvers, &approvalpb.ApproverSpec{Email: strings.TrimSpace(a)})
			}

			return createApproval(cmd, in, wait, waitTimeout)
		},
	}
	f := cmd.Flags()
	f.SortFlags = false
	f.StringVar(&requestKey, "request-key", "", "Idempotency key, unique per enterprise and agent (required)")
	f.StringVar(&title, "title", "", "Short line the approver sees as the subject")
	f.StringVar(&summary, "summary", "", "Human-readable description of what is being asked")
	f.StringVar(&payloadJSON, "payload", "", "Structured detail as a JSON object, or @file to read from a file")
	f.StringArrayVar(&approvers, "approver", nil, "Approver email (repeatable). Non-members need an allowlist entry")
	f.StringVar(&agentID, "agent", "", "Agent this request is about (optional)")
	f.StringVar(&quorum, "quorum", "any", "Quorum rule: any (first answer decides) or all")
	f.DurationVar(&ttl, "ttl", 0, "How long approvers have to answer; server default when unset")
	f.StringVar(&onExpire, "on-expire", "deny", "What an unanswered request becomes: deny or expire. Never approve")
	f.BoolVar(&distinct, "distinct-approver", false, "Bar the creating user from deciding their own request (four-eyes)")
	f.BoolVar(&authDecider, "require-signin", false, "Refuse the emailed link; only a signed-in approver may decide")
	f.BoolVar(&toMemory, "record-to-memory", false, "Write the outcome into the named agent workspace's memory")
	f.BoolVar(&wait, "wait", false, "Block until the request is decided or the timeout elapses")
	f.DurationVar(&waitTimeout, "wait-timeout", 10*time.Minute, "How long --wait keeps waiting")
	return cmd
}

// createApproval sends a creation and prints the result, or with wait, blocks
// until it resolves. Shared by create and ask.
func createApproval(cmd *cobra.Command, in *approvalpb.CreateApprovalRequest, wait bool, waitTimeout time.Duration) error {
	cl, creds, err := session()
	if err != nil {
		return err
	}
	var out approvalpb.CreateApprovalResponse
	if err := withRefresh(cmd.Context(), cl, creds, func(tok string) (int, error) {
		return cl.createApproval(cmd.Context(), tok, in, &out)
	}); err != nil {
		return err
	}
	if !wait {
		return printApproval(out.GetApproval(), &out)
	}

	// --wait folds the bounded server-side poll into a loop, which is the
	// shape the API is designed for: each call returns at the platform
	// ceiling with the current status, and the client calls again.
	id := out.GetApproval().GetApprovalId()
	return waitForApproval(cmd, cl, creds, id, waitTimeout)
}

func approvalAskCmd() *cobra.Command {
	var (
		requestKey  string
		title       string
		summary     string
		payloadJSON string
		approvers   []string
		agentID     string
		choices     []string
		multi       bool
		freeText    bool
		ttl         time.Duration
		distinct    bool
		authDecider bool
		toMemory    bool
		wait        bool
		waitTimeout time.Duration
	)
	cmd := &cobra.Command{
		Use:   "ask",
		Short: "Ask one or more humans a question",
		Long: `Ask a question and notify the people asked.

Each --choice is "id=label" or "id=label: description", and the choices are
shown in the order given. The id is your handle on the answer; the label and
description are what the person reads. Add --free-text to accept an answer in
their own words, with or without choices.

The first answer resolves the question. A person may also decline, which ends
it as rejected. An unanswered question expires; it is never treated as a no.

--request-key is required and is what makes a retry safe: replaying the same key
with the same question returns the original and emails nobody twice.

With --wait, the answer is the result: the chosen ids and labels and the text.`,
		Example: `  jnh approvals ask --request-key plan-42 --title "Which rollout plan?" \
    --approver dana@example.com \
    --choice "canary=Canary first: 5% for an hour" --choice "all=All at once" \
    --free-text --wait`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			if requestKey == "" {
				return fmt.Errorf("--request-key is required: without one, a retried ask emails every approver twice")
			}
			if len(approvers) == 0 {
				return fmt.Errorf("at least one --approver is required")
			}
			if len(choices) == 0 && !freeText {
				return fmt.Errorf("a question needs at least one --choice, --free-text, or both")
			}
			q := &approvalpb.Question{MultiSelect: multi, AllowFreeText: freeText}
			for _, c := range choices {
				choice, err := parseChoice(c)
				if err != nil {
					return err
				}
				q.Choices = append(q.Choices, choice)
			}
			payload, err := parsePayload(payloadJSON)
			if err != nil {
				return err
			}

			// No rule and no expiry disposition: a question takes exactly one of
			// each (the first answer resolves it; unanswered, it expires), and the
			// platform selects them when they are left unset.
			in := &approvalpb.CreateApprovalRequest{
				Kind:                        approvalpb.ApprovalKind_APPROVAL_KIND_QUESTION,
				Question:                    q,
				RequestKey:                  requestKey,
				AgentId:                     agentID,
				Title:                       title,
				Summary:                     summary,
				Payload:                     payload,
				RequireDistinctApprover:     distinct,
				RequireAuthenticatedDecider: authDecider,
				RecordToMemory:              toMemory,
				TtlSeconds:                  int32(ttl / time.Second),
			}
			for _, a := range approvers {
				in.Approvers = append(in.Approvers, &approvalpb.ApproverSpec{Email: strings.TrimSpace(a)})
			}
			return createApproval(cmd, in, wait, waitTimeout)
		},
	}
	f := cmd.Flags()
	f.SortFlags = false
	f.StringVar(&requestKey, "request-key", "", "Idempotency key, unique per enterprise and agent (required)")
	f.StringVar(&title, "title", "", "The question, as a short line the person sees as the subject")
	f.StringVar(&summary, "summary", "", "Context the person needs to answer")
	f.StringArrayVar(&choices, "choice", nil, `A choice as "id=label" or "id=label: description" (repeatable, kept in order)`)
	f.BoolVar(&multi, "multi", false, "Allow more than one choice to be selected")
	f.BoolVar(&freeText, "free-text", false, "Accept an answer in the person's own words")
	f.StringVar(&payloadJSON, "payload", "", "Structured detail as a JSON object, or @file to read from a file")
	f.StringArrayVar(&approvers, "approver", nil, "Email of a person to ask (repeatable). Non-members need an allowlist entry")
	f.StringVar(&agentID, "agent", "", "Agent this question is about (optional)")
	f.DurationVar(&ttl, "ttl", 0, "How long people have to answer; server default when unset")
	f.BoolVar(&distinct, "distinct-approver", false, "Bar the asking user from answering their own question")
	f.BoolVar(&authDecider, "require-signin", false, "Refuse the emailed link; only a signed-in member may answer")
	f.BoolVar(&toMemory, "record-to-memory", false, "Write the answer into the named agent workspace's memory")
	f.BoolVar(&wait, "wait", false, "Block until the question is answered or the timeout elapses")
	f.DurationVar(&waitTimeout, "wait-timeout", 10*time.Minute, "How long --wait keeps waiting")
	return cmd
}

// parseChoice reads one --choice: an id, '=', a label, and optionally ': ' and a
// description. The id is required and comes first, so a label containing '=' or
// ':' still parses; only the first '=' and the first ': ' after it separate.
func parseChoice(v string) (*approvalpb.QuestionChoice, error) {
	const form = `want "id=label" or "id=label: description"`
	id, rest, ok := strings.Cut(v, "=")
	id = strings.TrimSpace(id)
	if !ok || id == "" {
		return nil, fmt.Errorf("--choice %q has no id; %s", v, form)
	}
	label, desc, _ := strings.Cut(rest, ": ")
	label, desc = strings.TrimSpace(label), strings.TrimSpace(desc)
	if label == "" {
		return nil, fmt.Errorf("--choice %q has no label; %s", v, form)
	}
	return &approvalpb.QuestionChoice{Id: id, Label: label, Description: desc}, nil
}

func approvalGetCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "get <approval-id>",
		Short: "Show one approval with its approvers and decisions",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			cl, creds, err := session()
			if err != nil {
				return err
			}
			var out approvalpb.GetApprovalResponse
			if err := withRefresh(cmd.Context(), cl, creds, func(tok string) (int, error) {
				return cl.getApproval(cmd.Context(), tok, args[0], &out)
			}); err != nil {
				return err
			}
			if err := printApproval(out.GetApproval(), &out); err != nil {
				return err
			}
			return printDecisions(&out)
		},
	}
}

// cliNow is the clock --decided-after durations are measured from. A variable so a
// test can fix it.
var cliNow = time.Now

// parseDecidedAfter reads --decided-after: an RFC 3339 time, or a duration such as
// 24h meaning that long before now. The result is absolute, so the platform sees a
// fixed cursor rather than a moving one.
func parseDecidedAfter(s string) (time.Time, error) {
	if t, err := time.Parse(time.RFC3339Nano, s); err == nil {
		return t, nil
	}
	if d, err := time.ParseDuration(s); err == nil && d >= 0 {
		return cliNow().Add(-d), nil
	}
	return time.Time{}, fmt.Errorf("--decided-after %q is not a time: use RFC 3339 (2026-11-01T00:00:00Z) or a duration ago (24h, 90m)", s)
}

// resumeNote is pageBoundaryNote's sibling for a settlement walk. While more pages
// are known to exist the next-page token is the one to follow (and equals the
// resume token); on the last page, including an empty one, the resume token is
// what to keep for the next poll.
func resumeNote(next, resume string) string {
	if next != "" || resume == "" {
		return pageBoundaryNote(next)
	}
	return "\nEnd of the settlement walk for now. On your next poll, pass --page-token " + resume
}

func approvalListCmd() *cobra.Command {
	var (
		statusFlag   string
		agentID      string
		awaitingMe   bool
		keyPrefix    string
		decidedAfter string
		pageSize     int32
		pageToken    string
	)
	cmd := &cobra.Command{
		Use:   "list",
		Short: "List approval requests",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			q := url.Values{}
			if statusFlag != "" {
				st, err := parseStatus(statusFlag)
				if err != nil {
					return err
				}
				q.Set("status", st.String())
			}
			if agentID != "" {
				q.Set("agentId", agentID)
			}
			if awaitingMe {
				q.Set("onlyAwaitingMe", "true")
			}
			if keyPrefix != "" {
				// Sent as given: the platform filters and refuses, never the CLI.
				q.Set("requestKeyPrefix", keyPrefix)
			}
			if decidedAfter != "" {
				t, err := parseDecidedAfter(decidedAfter)
				if err != nil {
					return err
				}
				q.Set("decidedAfter", t.UTC().Format(time.RFC3339Nano))
			}
			if pageSize > 0 {
				q.Set("pageSize", strconv.Itoa(int(pageSize)))
			}
			if pageToken != "" {
				q.Set("pageToken", pageToken)
			}
			cl, creds, err := session()
			if err != nil {
				return err
			}
			var out approvalpb.ListApprovalsResponse
			if err := withRefresh(cmd.Context(), cl, creds, func(tok string) (int, error) {
				return cl.listApprovals(cmd.Context(), tok, q, &out)
			}); err != nil {
				return err
			}
			// In a settlement walk the resume note follows the rows, and an empty
			// page states it too: an empty poll still has a position to keep.
			tail := resumeNote(out.GetNextPageToken(), out.GetResumeToken())
			empty := "No approvals match."
			if out.GetResumeToken() != "" {
				empty += tail
			}
			return printListing(approvalListView, out.GetApprovals(), &out,
				listNotes{empty: empty, truncated: tail})
		},
	}
	f := cmd.Flags()
	f.SortFlags = false
	f.StringVar(&statusFlag, "status", "", "Filter by status: pending, approved, rejected, answered, expired, cancelled")
	f.StringVar(&agentID, "agent", "", "Only approvals naming this agent")
	f.BoolVar(&awaitingMe, "awaiting-me", false, "Only approvals waiting on your decision")
	f.StringVar(&keyPrefix, "request-key-prefix", "", "Only approvals whose request key starts with this (case-sensitive)")
	f.StringVar(&decidedAfter, "decided-after", "", "Walk settlements recorded after this time, oldest first: RFC 3339 or a duration ago (24h)")
	f.Int32Var(&pageSize, "page-size", 0, "Maximum approvals to return")
	f.StringVar(&pageToken, "page-token", "", "next_page_token or resume_token from a prior response")
	return cmd
}

func approvalCancelCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "cancel <approval-id>",
		Short: "Withdraw a pending approval, voiding every outstanding link",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			cl, creds, err := session()
			if err != nil {
				return err
			}
			var out approvalpb.CancelApprovalResponse
			if err := withRefresh(cmd.Context(), cl, creds, func(tok string) (int, error) {
				return cl.cancelApproval(cmd.Context(), tok, args[0], &out)
			}); err != nil {
				return err
			}
			return printApproval(out.GetApproval(), &out)
		},
	}
}

func approvalWaitCmd() *cobra.Command {
	var timeout time.Duration
	cmd := &cobra.Command{
		Use:   "wait <approval-id>",
		Short: "Block until an approval is decided",
		Long: `Block until the approval reaches a terminal status.

The platform bounds each wait server-side and returns the current status when it
does; this command simply calls again until the request resolves or --timeout
elapses. A pending return is not an error.`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			cl, creds, err := session()
			if err != nil {
				return err
			}
			return waitForApproval(cmd, cl, creds, args[0], timeout)
		},
	}
	cmd.Flags().DurationVar(&timeout, "timeout", 10*time.Minute, "How long to keep waiting")
	return cmd
}

func approvalResendCmd() *cobra.Command {
	var approver string
	cmd := &cobra.Command{
		Use:   "resend <approval-id>",
		Short: "Re-arm delivery for a pending approval's approvers",
		Long: `Ask the platform to try again at reaching this request's approvers.

WITHOUT --approver this re-arms every approver who has not yet answered; with it,
that approver alone. The approval must still be pending: re-sending a link for
something already settled would invite somebody to act on a closed question.

IT RE-ARMS DELIVERY; IT DOES NOT REPORT A DELIVERY. What comes back is the
per-approver state after the re-arm, which is the same thing "created" does not
tell you. Read it again in a moment to see where it got to.

A resend does NOT invalidate a link already in a mailbox: an approver may act on
whichever copy they see first, and it still records their one decision.

A resend sends mail, so it counts against the same monthly notification ceiling a
creation does; the ceiling cannot be evaded by resending.`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx := cmd.Context()
			cl, creds, err := session()
			if err != nil {
				return err
			}
			approverID, err := resolveApproverID(ctx, cl, creds, args[0], approver)
			if err != nil {
				return err
			}
			in := &approvalpb.ResendApprovalNotificationRequest{
				ApprovalId: args[0],
				ApproverId: approverID,
			}
			var out approvalpb.ResendApprovalNotificationResponse
			if err := withRefresh(ctx, cl, creds, func(tok string) (int, error) {
				return cl.resendApproval(ctx, tok, args[0], in, &out)
			}); err != nil {
				return err
			}
			return printListing(approverView, out.GetApprovers(), &out, listNotes{
				// Not an error. The platform reports it this way, and a retry
				// script that found a request already answered would otherwise
				// fail on the most benign outcome there is.
				empty:  "Nothing was re-armed: no approver on this request is still waiting to be reached.",
				footer: approverFooter + "\nre-armed, not sent: read it back in a moment. Any link already in a mailbox stays usable.",
			})
		},
	}
	cmd.Flags().StringVar(&approver, "approver", "",
		"re-arm only this approver, by approver id or by the email it was addressed to")
	return cmd
}

// resolveApproverID turns the --approver flag into the approver id the API takes.
//
// The flag accepts an EMAIL as well, because the person reaching for this command
// is reading a bounce, not a table, and the id is a UUID they would have to go and
// find. Resolving it costs one read and is not racy: an approval's approver set is
// fixed at creation (no RPC adds one later), and a creation naming the same
// address twice is refused, so the mapping exists and is unique for the life of
// the approval.
//
// An address matching no approver is refused HERE, naming the addresses that are
// on the request. The platform would answer NotFound on an id it never saw, which
// is true but tells the caller nothing about what they should have typed.
func resolveApproverID(ctx context.Context, cl *apiClient, creds *Credentials, approvalID, approver string) (string, error) {
	approver = strings.TrimSpace(approver)
	if approver == "" || !strings.Contains(approver, "@") {
		return approver, nil
	}
	var got approvalpb.GetApprovalResponse
	if err := withRefresh(ctx, cl, creds, func(tok string) (int, error) {
		return cl.getApproval(ctx, tok, approvalID, &got)
	}); err != nil {
		return "", err
	}
	wanted := strings.ToLower(approver)
	var known []string
	for _, a := range got.GetApproval().GetApprovers() {
		if strings.EqualFold(a.GetEmail(), wanted) {
			return a.GetApproverId(), nil
		}
		known = append(known, a.GetEmail())
	}
	return "", refuse(ReasonError, "no approver on approval %s is addressed to %q", approvalID, approver).
		withHint("this request is addressed to: %s", strings.Join(known, ", "))
}

// waitForApproval loops the bounded server-side wait until the approval resolves
// or the caller's own deadline passes.
//
// The loop is the SDK's job in a real integration and this command's job here; the
// platform deliberately returns at its own ceiling with the current status rather
// than holding a connection open, so a client that treated that return as an error
// would thrash.
func waitForApproval(cmd *cobra.Command, cl *apiClient, creds *Credentials, id string, timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	for {
		remaining := time.Until(deadline)
		if remaining <= 0 {
			return fmt.Errorf("timed out after %v waiting for approval %s; it is still pending", timeout, id)
		}
		in := &approvalpb.WaitApprovalRequest{
			ApprovalId:     id,
			TimeoutSeconds: int32(waitPerCall(remaining) / time.Second),
		}
		var out approvalpb.WaitApprovalResponse
		if err := withRefresh(cmd.Context(), cl, creds, func(tok string) (int, error) {
			return cl.waitApproval(cmd.Context(), tok, id, in, &out)
		}); err != nil {
			return err
		}
		if !out.GetTimedOut() {
			// An answered question's answer IS the result, so the human rendering
			// leads with it. Structured formats already carry it on the approval.
			if err := printAnswerFirst(out.GetApproval()); err != nil {
				return err
			}
			return printApproval(out.GetApproval(), &out)
		}
		if err := cmd.Context().Err(); err != nil {
			return err
		}
	}
}

// approvalWaitPerCall is how long one wait call asks the platform to hold. It
// must stay under the HTTP client's own timeout (generalTimeout): the platform
// holds a wait for up to 30 seconds, and a call that asked for that much was cut
// off by a 30-second client a moment before the reply arrived, so every wait that
// outlasted one poll failed instead of polling again.
const approvalWaitPerCall = generalTimeout - 5*time.Second

// waitPerCall bounds one wait call by both the remaining budget and the per-call
// hold, never asking for less than a second.
func waitPerCall(remaining time.Duration) time.Duration {
	d := min(remaining, approvalWaitPerCall)
	return max(d, time.Second)
}

// parseQuorum maps the friendly flag value onto the enum. An unrecognized value is
// refused rather than defaulted, matching the server: a mistyped rule must not
// silently become "the first answer decides".
func parseQuorum(v string) (approvalpb.Quorum, error) {
	switch strings.ToLower(strings.TrimSpace(v)) {
	case "any", "any_one", "anyone":
		return approvalpb.Quorum_QUORUM_ANY_ONE, nil
	case "all":
		return approvalpb.Quorum_QUORUM_ALL, nil
	default:
		return approvalpb.Quorum_QUORUM_UNSPECIFIED, fmt.Errorf("unknown --quorum %q (want any or all)", v)
	}
}

// parseOnExpire maps the friendly flag value. Note there is no value that
// approves: an unanswered request is never granted, at any tier.
func parseOnExpire(v string) (approvalpb.OnExpire, error) {
	switch strings.ToLower(strings.TrimSpace(v)) {
	case "", "deny":
		return approvalpb.OnExpire_ON_EXPIRE_DENY, nil
	case "expire":
		return approvalpb.OnExpire_ON_EXPIRE_EXPIRE, nil
	default:
		return approvalpb.OnExpire_ON_EXPIRE_UNSPECIFIED,
			fmt.Errorf("unknown --on-expire %q (want deny or expire; nothing auto-approves)", v)
	}
}

func parseStatus(v string) (approvalpb.ApprovalStatus, error) {
	switch strings.ToLower(strings.TrimSpace(v)) {
	case "pending":
		return approvalpb.ApprovalStatus_APPROVAL_STATUS_PENDING, nil
	case "approved":
		return approvalpb.ApprovalStatus_APPROVAL_STATUS_APPROVED, nil
	case "rejected":
		return approvalpb.ApprovalStatus_APPROVAL_STATUS_REJECTED, nil
	case "expired":
		return approvalpb.ApprovalStatus_APPROVAL_STATUS_EXPIRED, nil
	case "cancelled", "canceled":
		return approvalpb.ApprovalStatus_APPROVAL_STATUS_CANCELLED, nil
	case "answered":
		return approvalpb.ApprovalStatus_APPROVAL_STATUS_ANSWERED, nil
	default:
		return approvalpb.ApprovalStatus_APPROVAL_STATUS_UNSPECIFIED, fmt.Errorf("unknown --status %q", v)
	}
}

// parsePayload accepts a JSON object inline or, with a leading '@', from a file.
// The file form exists because a payload worth a human's attention is usually
// bigger than a comfortable shell argument — and because shell quoting of JSON is
// where these commands otherwise go wrong.
func parsePayload(v string) (*structpb.Struct, error) {
	v = strings.TrimSpace(v)
	if v == "" {
		return nil, nil
	}
	raw := []byte(v)
	if strings.HasPrefix(v, "@") {
		b, err := os.ReadFile(v[1:])
		if err != nil {
			return nil, fmt.Errorf("read --payload file: %w", err)
		}
		raw = b
	}
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		return nil, fmt.Errorf("--payload must be a JSON object: %w", err)
	}
	return structpb.NewStruct(m)
}

// approvalView is the single declaration of how an approval presents. The
// payload is deliberately absent: it is caller-defined JSON of any shape, so it
// has no cell, and it is carried in full by the response.
var approvalView = view[*approvalpb.Approval]{
	id: "approvalId",
	cols: []column[*approvalpb.Approval]{
		{name: "approvalId", header: "APPROVAL", value: func(a *approvalpb.Approval) string { return a.GetApprovalId() }},
		{name: "kind", header: "KIND", value: func(a *approvalpb.Approval) string { return approvalKindLabel(a.GetKind()) }},
		{name: "title", header: "TITLE", value: func(a *approvalpb.Approval) string { return dashIfEmpty(a.GetTitle()) }},
		{name: "status", header: "STATUS", value: func(a *approvalpb.Approval) string { return approvalStatusLabel(a.GetStatus()) }},
		{name: "answer", header: "ANSWER", omitEmpty: true, value: func(a *approvalpb.Approval) string { return answerLabel(a.GetAnswer()) }},
		{name: "decisions", header: "DECISIONS", value: func(a *approvalpb.Approval) string {
			return fmt.Sprintf("%d/%d", a.GetApprovalsRecorded(), a.GetRequiredApprovals())
		}},
		{name: "agentId", header: "AGENT", omitEmpty: true, value: func(a *approvalpb.Approval) string { return a.GetAgentId() }},
		// The summary is markdown an agent wrote, so the table reads it as text
		// (see mdtext); every structured format carries it as written.
		{name: "summary", header: "SUMMARY", omitEmpty: true,
			value: func(a *approvalpb.Approval) string { return a.GetSummary() },
			human: func(a *approvalpb.Approval) string { return mdtext.Render(a.GetSummary()) }},
		{name: "requestKey", header: "REQUEST KEY", omitEmpty: true, value: func(a *approvalpb.Approval) string { return a.GetRequestKey() }},
		{name: "createdAt", header: "CREATED", value: func(a *approvalpb.Approval) string { return formatTimestamp(a.GetCreatedAt()) }},
		{name: "expiresAt", header: "EXPIRES", value: func(a *approvalpb.Approval) string { return dashIfEmpty(formatTimestamp(a.GetExpiresAt())) }},
		{name: "decidedAt", header: "DECIDED", omitEmpty: true, value: func(a *approvalpb.Approval) string { return formatTimestamp(a.GetDecidedAt()) }},
	},
}

// approvalListView drops the free-text and correlation fields, which are the
// ones with no bounded width.
var approvalListView = approvalView.selecting("approvalId", "kind", "title", "status", "decisions", "agentId", "expiresAt")

// choiceView is how one choice of a question presents, with whether the recorded
// answer chose it. answer is nil while the question is unanswered.
func choiceView(answer *approvalpb.Answer) view[*approvalpb.QuestionChoice] {
	chosen := map[string]bool{}
	for _, id := range answer.GetChoiceIds() {
		chosen[id] = true
	}
	return view[*approvalpb.QuestionChoice]{
		id: "id",
		cols: []column[*approvalpb.QuestionChoice]{
			{name: "id", header: "CHOICE", value: func(c *approvalpb.QuestionChoice) string { return c.GetId() }},
			{name: "label", header: "LABEL", value: func(c *approvalpb.QuestionChoice) string { return c.GetLabel() }},
			{name: "description", header: "DESCRIPTION", value: func(c *approvalpb.QuestionChoice) string {
				return dashIfEmpty(truncateCell(c.GetDescription(), choiceDescriptionCellMax))
			}},
			{name: "chosen", header: "CHOSEN", value: func(c *approvalpb.QuestionChoice) string { return yesNo(chosen[c.GetId()]) }},
		},
	}
}

// choiceDescriptionCellMax bounds the description cell, which is caller prose.
// The whole string is in the verbatim output.
const choiceDescriptionCellMax = 60

// approverView is how one approver presents: who was asked, whether they have
// answered, and the platform's record of the attempt to reach them.
//
// There is no token column and there never will be. The platform does not return
// one (a token is stored as a hash and is unrecoverable by design), and a
// rendering that appeared to offer one would teach a caller to look for a
// credential where none exists.
var approverView = view[*approvalpb.Approver]{
	id: "approverId",
	cols: []column[*approvalpb.Approver]{
		{name: "approverId", header: "APPROVER", value: func(a *approvalpb.Approver) string { return a.GetApproverId() }},
		{name: "email", header: "EMAIL", value: func(a *approvalpb.Approver) string { return a.GetEmail() }},
		{name: "external", header: "EXTERNAL", value: func(a *approvalpb.Approver) string { return yesNo(a.GetIsExternal()) }},
		{name: "decided", header: "DECIDED", value: func(a *approvalpb.Approver) string { return yesNo(a.GetDecided()) }},
		{name: "delivery", header: "DELIVERY", value: func(a *approvalpb.Approver) string {
			return deliveryStateLabel(a.GetDeliveryState())
		}},
		{name: "attempts", header: "ATTEMPTS", value: func(a *approvalpb.Approver) string {
			return strconv.Itoa(int(a.GetDeliveryAttempts()))
		}},
		{name: "lastAttempt", header: "LAST ATTEMPT", value: func(a *approvalpb.Approver) string {
			return dashIfEmpty(formatTimestamp(a.GetLastAttemptAt()))
		}},
		{name: "lastError", header: "LAST ERROR", value: func(a *approvalpb.Approver) string {
			return dashIfEmpty(truncateCell(a.GetLastDeliveryError(), approverErrorCellMax))
		}},
	},
}

// approverErrorCellMax bounds the delivery-error cell, which is a provider's
// prose and has no width of its own. A fixed constant rather than a fraction of
// the terminal, for the reason truncateCell documents. The whole string is in the
// verbatim output.
const approverErrorCellMax = 48

// printApproval renders one approval and, beneath it, the approvers it is
// addressed to.
//
// TWO SECTIONS, on the same terms as `jnh billing`. The approval's own row
// reports the REQUEST; it says nothing about whether anybody was reached. Since
// creating an approval succeeds when the request is durably recorded, the
// per-approver delivery state is the only thing separating a recorded request
// from a delivered one, and carrying it solely in the verbatim output would make
// the default rendering the reason a returned field is unreachable.
//
// A PROJECTION selects the approval and drops the section. Unlike the plan and
// subscriptions in `jnh billing`, these two are not peers: the approval is the
// record and its approvers are its detail, so a caller naming approval field
// names has already said which vocabulary they mean. Refusing instead would make
// --fields fail on every approval, since every approval has at least one
// approver.
//
// raw is the whole response, which holds fields the approval itself does not
// (whether a wait timed out, for one).
func printApproval(a *approvalpb.Approval, raw proto.Message) error {
	if pres.projecting() {
		// -o name lands here too, and reduces to the approval id: those are the
		// ids the other approval commands take as arguments. Emitting approver
		// ids into the same stream would produce arguments none of them accept.
		return printRecord(approvalView, a, raw)
	}
	switch pres.format {
	case FormatJSON:
		return printProto(raw)
	case FormatNDJSON:
		// The approval is emitted WITHOUT its approvers, which follow as records
		// of their own. A stream is records, and a record nesting the next
		// records inside itself would deliver each approver twice, once where a
		// reader is looking for it and once where they are not.
		bare, ok := proto.Clone(a).(*approvalpb.Approval)
		if !ok {
			bare = a
		}
		bare.Approvers = nil
		if err := streamTagged("approval", []*approvalpb.Approval{bare}); err != nil {
			return err
		}
		return streamTagged("approver", a.GetApprovers())
	}

	if err := printRecord(approvalView, a, raw); err != nil {
		return err
	}
	// A question's choices are part of what was asked, so they are shown with
	// it, and which of them the answer chose.
	if choices := a.GetQuestion().GetChoices(); len(choices) > 0 {
		sectionBreak()
		if err := printListing(choiceView(a.GetAnswer()), choices, raw, listNotes{}); err != nil {
			return err
		}
	}
	sectionBreak()
	return printListing(approverView, a.GetApprovers(), raw, listNotes{
		empty:  "No approvers are recorded on this request.",
		footer: approverFooter,
	})
}

// decisionView is how one recorded decision presents: who decided, what they
// said, and whether they were signed in or followed an emailed link.
var decisionView = view[*approvalpb.ApprovalDecision]{
	id: "decisionId",
	cols: []column[*approvalpb.ApprovalDecision]{
		{name: "decisionId", header: "DECISION ID", value: func(d *approvalpb.ApprovalDecision) string { return d.GetDecisionId() }},
		{name: "approverId", header: "APPROVER", value: func(d *approvalpb.ApprovalDecision) string { return d.GetApproverId() }},
		{name: "decision", header: "DECISION", value: func(d *approvalpb.ApprovalDecision) string {
			return decisionValueLabel(d.GetDecision())
		}},
		{name: "actor", header: "ACTOR", value: func(d *approvalpb.ApprovalDecision) string {
			// Only a signed-in decision records a user id; a token decision leaves it
			// empty whether the approver is internal or external.
			return dashIfEmpty(d.GetActorUserId())
		}},
		{name: "via", header: "VIA", value: func(d *approvalpb.ApprovalDecision) string {
			if d.GetViaToken() {
				return "token"
			}
			return "session"
		}},
		{name: "decidedAt", header: "DECIDED", value: func(d *approvalpb.ApprovalDecision) string {
			return dashIfEmpty(formatTimestamp(d.GetDecidedAt()))
		}},
		{name: "comment", header: "COMMENT", value: func(d *approvalpb.ApprovalDecision) string {
			return dashIfEmpty(truncateCell(d.GetComment(), decisionCellMax))
		}},
		{name: "answer", header: "ANSWER", value: func(d *approvalpb.ApprovalDecision) string {
			return dashIfEmpty(truncateCell(answerLabel(d.GetAnswer()), decisionCellMax))
		}},
	},
}

// decisionCellMax bounds the comment and answer cells, which are the approver's
// own prose. The whole strings are in the verbatim output.
const decisionCellMax = 48

// printDecisions adds the decisions on record beneath what printApproval wrote.
// Only a get returns them, so the other approval commands do not call this.
//
// It adds nothing under a projection, which selects approval fields, or in JSON,
// where the response already printed carries them.
func printDecisions(out *approvalpb.GetApprovalResponse) error {
	decisions := out.GetDecisions()
	if len(decisions) == 0 || pres.projecting() || pres.format == FormatJSON {
		return nil
	}
	if pres.format == FormatNDJSON {
		return streamTagged("decision", decisions)
	}
	v := decisionView
	if out.GetApproval().GetKind() != approvalpb.ApprovalKind_APPROVAL_KIND_QUESTION {
		v = v.without("answer")
	}
	sectionBreak()
	return printListing(v, decisions, out, listNotes{})
}

// decisionValueLabel maps a decision to a friendly label, passing anything
// unrecognized through as its enum name.
func decisionValueLabel(v approvalpb.DecisionValue) string {
	switch v {
	case approvalpb.DecisionValue_DECISION_VALUE_APPROVE:
		return "approve"
	case approvalpb.DecisionValue_DECISION_VALUE_REJECT:
		return "reject"
	case approvalpb.DecisionValue_DECISION_VALUE_ANSWER:
		return "answer"
	case approvalpb.DecisionValue_DECISION_VALUE_UNSPECIFIED:
		return "unknown"
	default:
		return v.String()
	}
}

// approverFooter says what a delivery state does and does not assert, once,
// where somebody reading one is looking.
const approverFooter = "\ndelivery is the platform's record of the attempt to reach an approver: \"delivered\" means the mail provider accepted it, not that anyone read it."

// deliveryStateLabel maps a delivery state to a friendly label, passing anything
// unrecognized through as its enum name so a newly added state is still shown.
func deliveryStateLabel(state approvalpb.DeliveryState) string {
	switch state {
	case approvalpb.DeliveryState_DELIVERY_STATE_PENDING:
		return "pending"
	case approvalpb.DeliveryState_DELIVERY_STATE_DELIVERED:
		return "delivered"
	case approvalpb.DeliveryState_DELIVERY_STATE_FAILED:
		return "failed"
	case approvalpb.DeliveryState_DELIVERY_STATE_UNSPECIFIED:
		return "-"
	default:
		return state.String()
	}
}

// approvalStatusLabel maps an approval status to a friendly label, passing
// anything unrecognized through as its enum name so a newly added status is
// still shown.
func approvalStatusLabel(status approvalpb.ApprovalStatus) string {
	switch status {
	case approvalpb.ApprovalStatus_APPROVAL_STATUS_PENDING:
		return "pending"
	case approvalpb.ApprovalStatus_APPROVAL_STATUS_APPROVED:
		return "approved"
	case approvalpb.ApprovalStatus_APPROVAL_STATUS_REJECTED:
		return "rejected"
	case approvalpb.ApprovalStatus_APPROVAL_STATUS_EXPIRED:
		return "expired"
	case approvalpb.ApprovalStatus_APPROVAL_STATUS_CANCELLED:
		return "cancelled"
	case approvalpb.ApprovalStatus_APPROVAL_STATUS_ANSWERED:
		return "answered"
	case approvalpb.ApprovalStatus_APPROVAL_STATUS_UNSPECIFIED:
		return "unknown"
	default:
		return status.String()
	}
}

// approvalKindLabel maps a kind to a friendly label, passing anything
// unrecognized through as its enum name. UNSPECIFIED is shown as unknown rather
// than as an approval: a kind is never inferred.
func approvalKindLabel(k approvalpb.ApprovalKind) string {
	switch k {
	case approvalpb.ApprovalKind_APPROVAL_KIND_APPROVAL:
		return "approval"
	case approvalpb.ApprovalKind_APPROVAL_KIND_QUESTION:
		return "question"
	case approvalpb.ApprovalKind_APPROVAL_KIND_UNSPECIFIED:
		return "unknown"
	default:
		return k.String()
	}
}

// answerLabel renders an answer on one line: each chosen label with its id, then
// the text, quoted. Empty when there is no answer.
func answerLabel(a *approvalpb.Answer) string {
	if a == nil {
		return ""
	}
	var parts []string
	for i, id := range a.GetChoiceIds() {
		label := id
		if i < len(a.GetChoiceLabels()) {
			label = fmt.Sprintf("%s (%s)", a.GetChoiceLabels()[i], id)
		}
		parts = append(parts, label)
	}
	if a.GetText() != "" {
		parts = append(parts, strconv.Quote(a.GetText()))
	}
	return strings.Join(parts, "; ")
}

// printAnswerFirst leads the human rendering of a resolved wait with the answer,
// because for a question the answer is the result. It prints nothing for anything
// without an answer, under a projection, or in a structured format, where the
// answer is already a field of the approval.
func printAnswerFirst(a *approvalpb.Approval) error {
	ans := a.GetAnswer()
	if ans == nil || pres.projecting() || pres.format != FormatTable {
		return nil
	}
	w := newTable()
	for i, id := range ans.GetChoiceIds() {
		label := ""
		if i < len(ans.GetChoiceLabels()) {
			label = ans.GetChoiceLabels()[i]
		}
		fmt.Fprintf(w, "CHOSEN\t%s\t%s\n", cell(id), cell(label))
	}
	if ans.GetText() != "" {
		fmt.Fprintf(w, "ANSWER\t%s\n", cell(ans.GetText()))
	}
	if err := w.Flush(); err != nil {
		return err
	}
	sectionBreak()
	return nil
}
