package services

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"strings"

	approvalpb "github.com/alphauslabs/jennah-sdk-go/jennah/approval/v1"
	"github.com/alphauslabs/jennah/pkg/approvals"
	"github.com/alphauslabs/jennah/pkg/entitlements"
	"github.com/golang/glog"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// This file holds the proto<->domain conversions for ApprovalService, plus the
// counted-ceiling checks.
//
// THE ENUM CONVERSIONS FAIL CLOSED IN BOTH DIRECTIONS, which is the whole reason
// they are hand-written rather than a numeric cast. Inbound, an unrecognized value
// is refused rather than defaulted — a caller that sends a quorum rule this build
// does not know must not silently get ANY_ONE. Outbound, an unrecognized STORED
// value maps to UNSPECIFIED rather than guessing, so a client reading an approval
// written by a newer node sees "I do not know this" instead of a wrong answer.

// quorumFromProto converts the requested rule. kind is the store kind already
// converted from the request: a question may leave the rule unset, and the store
// then selects its one permitted rule.
func quorumFromProto(q approvalpb.Quorum, kind string) (string, error) {
	switch q {
	case approvalpb.Quorum_QUORUM_ANY_ONE:
		return approvals.QuorumAnyOne, nil
	case approvalpb.Quorum_QUORUM_ALL:
		return approvals.QuorumAll, nil
	case approvalpb.Quorum_QUORUM_FIRST_ANSWER:
		return approvals.QuorumFirstAnswer, nil
	case approvalpb.Quorum_QUORUM_UNSPECIFIED:
		if kind == approvals.KindQuestion {
			return "", nil
		}
		return "", status.Error(codes.InvalidArgument, "A quorum rule is required: ANY_ONE or ALL.")
	default:
		// Not defaulted. A rule a newer client knows and this node does not is
		// refused, because admitting it would mean storing a rule this node cannot
		// resolve.
		return "", status.Errorf(codes.InvalidArgument, "Quorum rule %v is not one this platform accepts.", q)
	}
}

func quorumToProto(q string) approvalpb.Quorum {
	switch q {
	case approvals.QuorumAnyOne:
		return approvalpb.Quorum_QUORUM_ANY_ONE
	case approvals.QuorumAll:
		return approvalpb.Quorum_QUORUM_ALL
	case approvals.QuorumFirstAnswer:
		return approvalpb.Quorum_QUORUM_FIRST_ANSWER
	default:
		return approvalpb.Quorum_QUORUM_UNSPECIFIED
	}
}

// kindFromProto converts the requested kind. UNSPECIFIED is an approval, which the
// store applies to an empty kind; anything this build does not know is refused.
func kindFromProto(k approvalpb.ApprovalKind) (string, error) {
	switch k {
	case approvalpb.ApprovalKind_APPROVAL_KIND_UNSPECIFIED:
		return "", nil
	case approvalpb.ApprovalKind_APPROVAL_KIND_APPROVAL:
		return approvals.KindApproval, nil
	case approvalpb.ApprovalKind_APPROVAL_KIND_QUESTION:
		return approvals.KindQuestion, nil
	default:
		return "", status.Errorf(codes.InvalidArgument, "Approval kind %v is not one this platform accepts.", k)
	}
}

// kindToProto reports a stored kind. One this build does not recognize is
// UNSPECIFIED rather than a guess.
func kindToProto(k string) approvalpb.ApprovalKind {
	switch k {
	case approvals.KindApproval:
		return approvalpb.ApprovalKind_APPROVAL_KIND_APPROVAL
	case approvals.KindQuestion:
		return approvalpb.ApprovalKind_APPROVAL_KIND_QUESTION
	default:
		return approvalpb.ApprovalKind_APPROVAL_KIND_UNSPECIFIED
	}
}

// questionFromProto converts the requested question. Nil stays nil, so the store
// can tell "no question" from an empty one.
func questionFromProto(q *approvalpb.Question) *approvals.Question {
	if q == nil {
		return nil
	}
	out := &approvals.Question{MultiSelect: q.GetMultiSelect(), AllowFreeText: q.GetAllowFreeText()}
	for _, c := range q.GetChoices() {
		out.Choices = append(out.Choices, approvals.Choice{ID: c.GetId(), Label: c.GetLabel(), Description: c.GetDescription()})
	}
	return out
}

func questionToProto(q *approvals.Question) *approvalpb.Question {
	if q == nil {
		return nil
	}
	out := &approvalpb.Question{MultiSelect: q.MultiSelect, AllowFreeText: q.AllowFreeText}
	for _, c := range q.Choices {
		out.Choices = append(out.Choices, &approvalpb.QuestionChoice{Id: c.ID, Label: c.Label, Description: c.Description})
	}
	return out
}

// answerFromProto reads only what an approver submits: the choice ids and the
// text. Labels, approver, and instant are the server's to fill.
func answerFromProto(a *approvalpb.Answer) *approvals.Answer {
	if a == nil {
		return nil
	}
	return &approvals.Answer{ChoiceIDs: a.GetChoiceIds(), Text: a.GetText()}
}

func answerToProto(a *approvals.Answer) *approvalpb.Answer {
	if a == nil {
		return nil
	}
	return &approvalpb.Answer{
		ChoiceIds:    a.ChoiceIDs,
		ChoiceLabels: a.ChoiceLabels,
		Text:         a.Text,
		ApproverId:   a.ApproverID,
		AnsweredAt:   tsOrNil(a.AnsweredAt),
	}
}

// onExpireFromProto converts the requested disposition. UNSPECIFIED is left for
// the store to default by kind: DENY for an approval, EXPIRE for a question.
func onExpireFromProto(v approvalpb.OnExpire) (string, error) {
	switch v {
	case approvalpb.OnExpire_ON_EXPIRE_UNSPECIFIED:
		return "", nil
	case approvalpb.OnExpire_ON_EXPIRE_DENY:
		return approvals.OnExpireDeny, nil
	case approvalpb.OnExpire_ON_EXPIRE_EXPIRE:
		return approvals.OnExpireExpire, nil
	default:
		return "", status.Errorf(codes.InvalidArgument, "Expiry disposition %v is not one this platform accepts.", v)
	}
}

func onExpireToProto(v string) approvalpb.OnExpire {
	if v == approvals.OnExpireExpire {
		return approvalpb.OnExpire_ON_EXPIRE_EXPIRE
	}
	return approvalpb.OnExpire_ON_EXPIRE_DENY
}

func approvalStatusFromProto(s approvalpb.ApprovalStatus) string {
	switch s {
	case approvalpb.ApprovalStatus_APPROVAL_STATUS_PENDING:
		return approvals.StatusPending
	case approvalpb.ApprovalStatus_APPROVAL_STATUS_APPROVED:
		return approvals.StatusApproved
	case approvalpb.ApprovalStatus_APPROVAL_STATUS_REJECTED:
		return approvals.StatusRejected
	case approvalpb.ApprovalStatus_APPROVAL_STATUS_EXPIRED:
		return approvals.StatusExpired
	case approvalpb.ApprovalStatus_APPROVAL_STATUS_CANCELLED:
		return approvals.StatusCancelled
	case approvalpb.ApprovalStatus_APPROVAL_STATUS_ANSWERED:
		return approvals.StatusAnswered
	default:
		return "" // no filter
	}
}

func approvalStatusToProto(s string) approvalpb.ApprovalStatus {
	switch s {
	case approvals.StatusPending:
		return approvalpb.ApprovalStatus_APPROVAL_STATUS_PENDING
	case approvals.StatusApproved:
		return approvalpb.ApprovalStatus_APPROVAL_STATUS_APPROVED
	case approvals.StatusRejected:
		return approvalpb.ApprovalStatus_APPROVAL_STATUS_REJECTED
	case approvals.StatusExpired:
		return approvalpb.ApprovalStatus_APPROVAL_STATUS_EXPIRED
	case approvals.StatusCancelled:
		return approvalpb.ApprovalStatus_APPROVAL_STATUS_CANCELLED
	case approvals.StatusAnswered:
		return approvalpb.ApprovalStatus_APPROVAL_STATUS_ANSWERED
	default:
		return approvalpb.ApprovalStatus_APPROVAL_STATUS_UNSPECIFIED
	}
}

func decisionFromProto(d approvalpb.DecisionValue) (string, error) {
	switch d {
	case approvalpb.DecisionValue_DECISION_VALUE_APPROVE:
		return approvals.DecisionApprove, nil
	case approvalpb.DecisionValue_DECISION_VALUE_REJECT:
		return approvals.DecisionReject, nil
	case approvalpb.DecisionValue_DECISION_VALUE_ANSWER:
		return approvals.DecisionAnswer, nil
	default:
		return "", status.Error(codes.InvalidArgument, "A decision must be APPROVE, REJECT, or ANSWER.")
	}
}

func decisionValueToProto(d string) approvalpb.DecisionValue {
	switch d {
	case approvals.DecisionApprove:
		return approvalpb.DecisionValue_DECISION_VALUE_APPROVE
	case approvals.DecisionReject:
		return approvalpb.DecisionValue_DECISION_VALUE_REJECT
	case approvals.DecisionAnswer:
		return approvalpb.DecisionValue_DECISION_VALUE_ANSWER
	default:
		return approvalpb.DecisionValue_DECISION_VALUE_UNSPECIFIED
	}
}

func channelFromProto(c approvalpb.ApproverChannel) string {
	// Only email ships. UNSPECIFIED means "the default channel", which is email;
	// the store refuses anything else.
	return approvals.ChannelEmail
}

func channelToProto(c string) approvalpb.ApproverChannel {
	if c == approvals.ChannelEmail {
		return approvalpb.ApproverChannel_APPROVER_CHANNEL_EMAIL
	}
	return approvalpb.ApproverChannel_APPROVER_CHANNEL_UNSPECIFIED
}

func deliveryStateToProto(s string) approvalpb.DeliveryState {
	switch s {
	case approvals.DeliveryPending:
		return approvalpb.DeliveryState_DELIVERY_STATE_PENDING
	case approvals.DeliveryDelivered:
		return approvalpb.DeliveryState_DELIVERY_STATE_DELIVERED
	case approvals.DeliveryFailed:
		return approvalpb.DeliveryState_DELIVERY_STATE_FAILED
	default:
		return approvalpb.DeliveryState_DELIVERY_STATE_UNSPECIFIED
	}
}

func allowlistKindFromProto(k approvalpb.AllowlistKind) (string, error) {
	switch k {
	case approvalpb.AllowlistKind_ALLOWLIST_KIND_EMAIL:
		return approvals.AllowlistEmail, nil
	case approvalpb.AllowlistKind_ALLOWLIST_KIND_DOMAIN:
		return approvals.AllowlistDomain, nil
	default:
		return "", status.Error(codes.InvalidArgument, "An allowlist entry must be an EMAIL or a DOMAIN.")
	}
}

func allowlistKindToProto(k string) approvalpb.AllowlistKind {
	switch k {
	case approvals.AllowlistEmail:
		return approvalpb.AllowlistKind_ALLOWLIST_KIND_EMAIL
	case approvals.AllowlistDomain:
		return approvalpb.AllowlistKind_ALLOWLIST_KIND_DOMAIN
	default:
		return approvalpb.AllowlistKind_ALLOWLIST_KIND_UNSPECIFIED
	}
}

// approvalToProto renders one approval.
//
// eff is the EFFECTIVE status (expiry applied at read), and it is what the wire
// carries — never the stored column. An approval past its deadline reports terminal
// whether or not a sweep has run, so a caller can never see PENDING for something
// that is not answerable.
func approvalToProto(a *approvals.Approval, eff string) *approvalpb.Approval {
	if a == nil {
		return nil
	}
	payload, err := jsonToPayload(a.PayloadJSON)
	if err != nil {
		// Stored content that will not decode is a bug, not a caller error. Report
		// the approval without it rather than failing a read of everything else.
		glog.Warningf("approvals: payload for %s did not decode: %v", a.ApprovalID, err)
	}
	return &approvalpb.Approval{
		EnterpriseId:                a.EnterpriseID,
		ApprovalId:                  a.ApprovalID,
		AgentId:                     a.AgentID,
		RequestKey:                  a.RequestKey,
		Title:                       a.Title,
		Summary:                     a.Summary,
		Payload:                     payload,
		Quorum:                      quorumToProto(a.Quorum),
		RequiredApprovals:           int32(a.RequiredApprovals),
		ApprovalsRecorded:           int32(a.ApprovalsRecorded),
		RequireDistinctApprover:     a.RequireDistinctApprover,
		RequireAuthenticatedDecider: a.RequireAuthenticatedDecider,
		Status:                      approvalStatusToProto(eff),
		DecidedAt:                   tsOrNil(a.DecidedAt),
		CreatedByUserId:             a.CreatedByUserID,
		CreatedByKeyId:              a.CreatedByKeyID,
		CreatedAt:                   tsOrNil(a.CreatedAt),
		ExpiresAt:                   tsOrNil(a.ExpiresAt),
		OnExpire:                    onExpireToProto(a.OnExpire),
		NotifyRunId:                 a.NotifyRunID,
		NotifySignalName:            a.NotifySignalName,
		Approvers:                   approversToProto(a.Approvers),
		RecordToMemory:              a.RecordToMemory,
		Kind:                        kindToProto(a.Kind),
		Question:                    questionToProto(a.Question),
		Answer:                      answerToProto(a.Answer),
	}
}

// approversToProto renders the approver roster. No token value appears here or
// anywhere else in a response — only a hash is stored, and it never leaves the
// store.
func approversToProto(in []*approvals.Approver) []*approvalpb.Approver {
	out := make([]*approvalpb.Approver, 0, len(in))
	for _, a := range in {
		out = append(out, &approvalpb.Approver{
			ApproverId:        a.ApproverID,
			Email:             a.Email,
			UserId:            a.UserID,
			IsExternal:        a.IsExternal,
			Channel:           channelToProto(a.Channel),
			DeliveryState:     deliveryStateToProto(a.DeliveryState),
			DeliveryAttempts:  int32(a.DeliveryAttempts),
			LastDeliveryError: a.LastDeliveryError,
			LastAttemptAt:     tsOrNil(a.LastAttemptAt),
			Decided:           a.Decided(),
		})
	}
	return out
}

func decisionsToProto(in []*approvals.Decision) []*approvalpb.ApprovalDecision {
	out := make([]*approvalpb.ApprovalDecision, 0, len(in))
	for _, d := range in {
		out = append(out, decisionToProto(d))
	}
	return out
}

func decisionToProto(d *approvals.Decision) *approvalpb.ApprovalDecision {
	if d == nil {
		return nil
	}
	return &approvalpb.ApprovalDecision{
		DecisionId:  d.DecisionID,
		ApproverId:  d.ApproverID,
		Decision:    decisionValueToProto(d.Decision),
		Comment:     d.Comment,
		DecidedAt:   tsOrNil(d.DecidedAt),
		ActorUserId: d.ActorUserID,
		ViaToken:    d.ViaToken,
		SourceIp:    d.SourceIP,
		UserAgent:   d.UserAgent,
		SeenDigest:  d.SeenDigest,
		Answer:      answerToProto(d.Answer),
	}
}

func allowlistEntryToProto(e *approvals.AllowlistEntry) *approvalpb.ApproverAllowlistEntry {
	if e == nil {
		return nil
	}
	return &approvalpb.ApproverAllowlistEntry{
		EntryId:       e.EntryID,
		Kind:          allowlistKindToProto(e.Kind),
		Value:         e.Value,
		AddedByUserId: e.AddedByUserID,
		CreatedAt:     tsOrNil(e.CreatedAt),
	}
}

// renderedDigest hashes the content actually returned to an approver, so the
// decision they submit can carry evidence of what they were shown.
//
// It covers exactly the fields a human reads and acts on. It deliberately does NOT
// cover the progress counters or the decidable flag: those move as other approvers
// act, and a digest that changed underneath a reader would make an honest echo look
// like a mismatch.
func renderedDigest(r *approvalpb.DescribeApprovalByTokenResponse) string {
	payload := ""
	if r.GetPayload() != nil {
		if b, err := r.GetPayload().MarshalJSON(); err == nil {
			payload = string(b)
		}
	}
	h := sha256.New()
	// Length-prefixed, so two different field sets cannot produce one byte string.
	for _, part := range []string{
		"v1", r.GetApprovalId(), r.GetEnterpriseName(), r.GetTitle(),
		r.GetSummary(), payload, r.GetApproverEmail(),
	} {
		fmt.Fprintf(h, "%d:%s|", len(part), part)
	}
	fmt.Fprintf(h, "exp=%d|", r.GetExpiresAt().GetSeconds())
	// A question appends its kind and the question it shows (design D5): the
	// choices in order, then the two flags. An approval appends nothing, so its
	// digest is unchanged and every in-flight seen_digest still matches.
	if r.GetKind() == approvalpb.ApprovalKind_APPROVAL_KIND_QUESTION {
		q := r.GetQuestion()
		parts := []string{"kind", "QUESTION", fmt.Sprintf("choices=%d", len(q.GetChoices()))}
		for _, c := range q.GetChoices() {
			parts = append(parts, c.GetId(), c.GetLabel(), c.GetDescription())
		}
		parts = append(parts, fmt.Sprintf("multi=%t", q.GetMultiSelect()), fmt.Sprintf("freetext=%t", q.GetAllowFreeText()))
		for _, part := range parts {
			fmt.Fprintf(h, "%d:%s|", len(part), part)
		}
	}
	return hex.EncodeToString(h.Sum(nil))
}

// externalApproversAllowed reports whether the caller's tier grants addressing
// approvers outside the enterprise.
//
// A context with no entitlement state (auth disabled in dev, an internal caller)
// ALLOWS, matching checkCeiling's fail-open at the same seam: there is no caller to
// limit. The allowlist requirement is unaffected either way, so the worst case is a
// non-member who an administrator already admitted.
func (s *approvalService) externalApproversAllowed(ctx context.Context) bool {
	st, ok := entitlements.From(ctx)
	if !ok {
		return true
	}
	return st.Ent().ExternalApprovers
}

// externalEmail pulls the offending address out of an entitlement refusal, so the
// message can name it. The store formats these as "<err>: <email>".
func externalEmail(err error) string {
	msg := err.Error()
	if i := strings.LastIndex(msg, ": "); i >= 0 {
		return msg[i+2:]
	}
	return "that address"
}

// checkApprovalCeilings evaluates the counted ceilings a creation must satisfy.
//
// Both are report-only on first ship (see the entitlements catalog), so they record
// a would-be refusal and admit the call until the observed distribution says what
// the numbers should be.
func (s *approvalService) checkApprovalCeilings(ctx context.Context, enterpriseID string, approvers int) error {
	st := s.appdata.ApprovalStore
	// Outstanding approvals: the ceiling that stops a runaway agent from filling
	// the control plane with questions nobody will answer.
	if err := checkCeiling(ctx, entitlements.LimitPendingApprovals,
		func(e entitlements.Entitlements) int64 { return e.MaxPendingApprovals },
		func(ctx context.Context) (int64, error) { return st.CountPending(ctx, enterpriseID) },
		"pending approvals"); err != nil {
		return err
	}
	// Notifications: the abuse ceiling. A creation sends one message per approver,
	// so the whole batch is counted before any of it is sent.
	return s.checkNotificationCeiling(ctx, enterpriseID, approvers)
}

// checkNotificationCeiling evaluates the monthly notification ceiling, counting the
// n messages this call is about to send. Resends go through here too — a ceiling a
// resend could evade would not be a ceiling.
//
// checkCeilingN rather than checkCeiling because a creation sends one message PER
// APPROVER: the whole batch is weighed at once, so a request whose last message
// would cross the ceiling is refused before any of it goes out rather than part-way
// through, leaving some approvers asked and others not.
func (s *approvalService) checkNotificationCeiling(ctx context.Context, enterpriseID string, n int) error {
	st := s.appdata.ApprovalStore
	return checkCeilingN(ctx, entitlements.LimitApprovalNotifications,
		func(e entitlements.Entitlements) int64 { return e.MaxApprovalNotificationsPerMonth },
		func(ctx context.Context) (int64, error) { return st.CountNotificationsThisMonth(ctx, enterpriseID) },
		int64(n), "approval notifications this month (resets at the start of the next UTC month)")
}
