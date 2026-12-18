package gateway

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/alphauslabs/jennah/pkg/approvals"
	"github.com/alphauslabs/jennah/pkg/authctx"
	"github.com/alphauslabs/jennah/pkg/gatewaystore"
	authv3 "github.com/envoyproxy/go-control-plane/envoy/service/auth/v3"
	typev3 "github.com/envoyproxy/go-control-plane/envoy/type/v3"
	"github.com/hashicorp/golang-lru/simplelru"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// Why a request that an approval policy matches was not let through.
const (
	ReasonApprovalPending       = "approval_pending"
	ReasonApprovalRejected      = "approval_rejected"
	ReasonApprovalUsed          = "approval_used"
	ReasonApprovalRateLimited   = "approval_rate_limited"
	ReasonApprovalNotConfigured = "approval_not_configured"
	ReasonActionUnbindable      = "action_unbindable"
	// For a tool call that cannot be answered or shown to an approver.
	ReasonCallNotForwarded = "tool_call_not_forwarded"
	ReasonCallIDInvalid    = "tool_call_id_invalid"
	// For requests other than tool calls.
	ReasonApprovalMissing = "approval_missing"
	// ReasonApprovalAdmitted starts the reason of the allowed event ext_authz
	// records itself when an approval admits a request, followed by the
	// approval's ID. Usage summaries do not count these events as requests: the
	// gateway's trace of the same call is counted.
	ReasonApprovalAdmitted = gatewaystore.AdmissionReason
	ReasonApprovalMismatch = "approval_mismatch"
	ReasonApprovalExpired  = "approval_expired"
)

// hold is why a request may not proceed, and what its caller is told.
type hold struct {
	reason  string
	message string
	// approval is the one the caller waits for, or was refused by. May be nil.
	approval *approvals.Approval
	// badRequest marks a tool call that cannot be answered with a tool result.
	badRequest bool
}

// checkApproval returns a nil hold, and the ID of the approval that admits it,
// when the request that dec holds may proceed. An error means that the approval
// could not be read or written.
func (s *Server) checkApproval(ctx context.Context, id *authctx.Identity, dec Decision, info RequestInfo) (*hold, string, error) {
	var (
		h   *hold
		a   *approvals.Approval
		err error
	)
	if info.MCPMethod == methodToolsCall {
		h, a, err = s.holdToolCall(ctx, id, dec, info)
	} else {
		h, a, err = s.checkPresentedApproval(ctx, id, dec, info.ApprovalID)
	}
	if h != nil || err != nil || a == nil {
		return h, "", err
	}
	return nil, a.ApprovalID, nil
}

// holdToolCall admits a tool call once for each approval of exactly that call,
// and asks the policy's approvers when there is none.
func (s *Server) holdToolCall(ctx context.Context, id *authctx.Identity, dec Decision, info RequestInfo) (*hold, *approvals.Approval, error) {
	if info.call == nil {
		return &hold{reason: ReasonCallNotForwarded, badRequest: true,
			message: "This tool call needs approval, but the gateway sent Jennah only the tool's name. Configure includeRequestBody in the extAuthz policy of this MCP route."}, nil, nil
	}
	if !validCallID(info.call.id) {
		return &hold{reason: ReasonCallIDInvalid, badRequest: true,
			message: "This tool call needs approval, and its JSON-RPC id must be a string or an integer."}, nil, nil
	}
	notConfigured := &hold{reason: ReasonApprovalNotConfigured,
		message: fmt.Sprintf("Not executed: gateway policy %q requires approval, but it has no approvers who can be asked. An administrator must set its approvers.", dec.PolicyID)}
	if len(dec.Approval.Approvers) == 0 || s.cfg.Approvals == nil || s.cfg.Requester == nil {
		return notConfigured, nil, nil
	}
	act, err := newAction(info.Host, info.Path, info.call.tool, info.call.arguments)
	if err != nil {
		return &hold{reason: ReasonActionUnbindable,
			message: fmt.Sprintf("Not executed: this call needs approval, but it cannot be shown to an approver exactly: %v.", err)}, nil, nil
	}
	callerKind, callerID := "user", id.UserID
	if id.ViaAPIKey {
		callerKind, callerID = "api_key", id.APIKeyID
	}
	digest := act.digest(dec.PolicyID, dec.Approval, callerKind, callerID)

	latest, err := s.cfg.Approvals.LatestByGatewayAction(ctx, id.EnterpriseID, digest)
	if err != nil {
		return nil, nil, fmt.Errorf("look up approval: %w", err)
	}
	var previousID string
	if latest != nil {
		previousID = latest.ApprovalID
		if latest.UsedAt.IsZero() && s.cfg.Now().Before(latest.ExpiresAt) {
			switch latest.Status {
			case approvals.StatusPending:
				return pendingHold(latest.Approval, s.cfg.Now()), nil, nil
			case approvals.StatusRejected, approvals.StatusCancelled:
				return &hold{reason: ReasonApprovalRejected, approval: latest.Approval,
					message: fmt.Sprintf("Not executed: approval %s was refused. Do not repeat this call. It stays blocked for %s.",
						latest.ApprovalID, timeLeft(latest.Approval, s.cfg.Now()))}, nil, nil
			case approvals.StatusApproved:
				return s.useApproval(ctx, id.EnterpriseID, digest, latest.Approval)
			}
		}
	}

	if !s.asks.allow(id.EnterpriseID+"/"+callerKind+"/"+callerID, s.cfg.Now()) {
		return &hold{reason: ReasonApprovalRateLimited,
			message: "Not executed: this call needs approval, and this caller has asked for too many approvals in the last hour. Nobody was asked. Try again later."}, nil, nil
	}
	asked, err := s.cfg.Requester.RequestApproval(ctx, ApprovalRequest{
		Caller: id, PolicyID: dec.PolicyID, Terms: dec.Approval, Digest: digest, PreviousID: previousID,
		Host: act.host, Path: act.path, Tool: act.tool, Arguments: act.arguments,
	})
	switch {
	case errors.Is(err, ErrApprovalNotConfigured):
		return notConfigured, nil, nil
	case status.Code(err) == codes.ResourceExhausted:
		return &hold{reason: ReasonApprovalRateLimited,
			message: "Not executed: this call needs approval, and this enterprise has reached its approval limit. Nobody was asked."}, nil, nil
	case err != nil:
		return nil, nil, fmt.Errorf("request approval: %w", err)
	}
	return pendingHold(asked, s.cfg.Now()), nil, nil
}

// useApproval spends a on the call it covers. Only one of several identical calls
// succeeds.
func (s *Server) useApproval(ctx context.Context, enterpriseID, digest string, a *approvals.Approval) (*hold, *approvals.Approval, error) {
	err := s.cfg.Approvals.UseGatewayApproval(ctx, enterpriseID, a.ApprovalID, digest)
	if errors.Is(err, approvals.ErrAlreadyUsed) {
		return &hold{reason: ReasonApprovalUsed, approval: a,
			message: fmt.Sprintf("Not executed: an identical call has just used approval %s. Repeat this call only if it must run a second time, which needs a new approval.", a.ApprovalID)}, nil, nil
	}
	if err != nil {
		return nil, nil, fmt.Errorf("use approval: %w", err)
	}
	return nil, a, nil
}

func pendingHold(a *approvals.Approval, now time.Time) *hold {
	return &hold{reason: ReasonApprovalPending, approval: a,
		message: fmt.Sprintf("Not executed: waiting for human approval (%s), which can be given for %s. Repeat this exact call after it is approved.",
			a.ApprovalID, timeLeft(a, now))}
}

func deadline(a *approvals.Approval) string { return a.ExpiresAt.UTC().Format(time.RFC3339) }

// timeLeft is how long a has until its deadline, such as "another 60 minutes
// (until 2026-12-18T10:00:00Z)". A model often knows only the date, in another
// time zone, and takes a bare deadline for one that has passed.
func timeLeft(a *approvals.Approval, now time.Time) string {
	left := a.ExpiresAt.Sub(now).Round(time.Minute)
	n, unit := int(left/time.Minute), "minute"
	switch {
	case left > 72*time.Hour:
		n, unit = int(left.Round(24*time.Hour)/(24*time.Hour)), "day"
	case left >= 2*time.Hour:
		n, unit = int(left.Round(time.Hour)/time.Hour), "hour"
	}
	if n != 1 {
		unit += "s"
	}
	return fmt.Sprintf("another %d %s (until %s)", max(n, 0), unit, deadline(a))
}

// checkPresentedApproval checks the approval that the caller of a held request
// names in x-jennah-approval-id. It is neither single use nor tied to the content.
func (s *Server) checkPresentedApproval(ctx context.Context, id *authctx.Identity, dec Decision, approvalID string) (*hold, *approvals.Approval, error) {
	if approvalID == "" {
		return &hold{reason: ReasonApprovalMissing,
			message: "This request requires an approved Jennah approval ID in header x-jennah-approval-id."}, nil, nil
	}
	if s.cfg.Approvals == nil {
		return &hold{reason: ReasonApprovalNotConfigured, message: "Approval verification is not configured on this deployment."}, nil, nil
	}
	res, err := s.cfg.Approvals.Get(ctx, id.EnterpriseID, approvalID)
	if errors.Is(err, approvals.ErrNotFound) {
		return &hold{reason: ReasonApprovalMissing,
			message: fmt.Sprintf("Approval %q was not found for this enterprise.", approvalID)}, nil, nil
	}
	if err != nil {
		return nil, nil, fmt.Errorf("look up approval: %w", err)
	}
	a := res.Approval
	switch {
	case a.FromGateway():
		return &hold{reason: ReasonApprovalMismatch, approval: a,
			message: fmt.Sprintf("Approval %q covers one tool call and cannot be used for other requests.", approvalID)}, nil, nil
	case len(dec.Approval.Approvers) > 0 && !askedSamePeople(a, dec):
		return &hold{reason: ReasonApprovalMismatch, approval: a,
			message: fmt.Sprintf("Approval %q was not put to the approvers of gateway policy %q under its quorum.", approvalID, dec.PolicyID)}, nil, nil
	case a.Status == approvals.StatusPending && s.cfg.Now().Before(a.ExpiresAt):
		return &hold{reason: ReasonApprovalPending, approval: a,
			message: fmt.Sprintf("Approval %q is still waiting for a decision.", approvalID)}, nil, nil
	case a.Status == approvals.StatusRejected, a.Status == approvals.StatusCancelled:
		return &hold{reason: ReasonApprovalRejected, approval: a,
			message: fmt.Sprintf("Approval %q was refused.", approvalID)}, nil, nil
	case a.Status != approvals.StatusApproved, !s.cfg.Now().Before(a.ExpiresAt):
		return &hold{reason: ReasonApprovalExpired, approval: a,
			message: fmt.Sprintf("Approval %q has expired.", approvalID)}, nil, nil
	}
	return nil, a, nil
}

func askedSamePeople(a *approvals.Approval, dec Decision) bool {
	asked := make([]string, 0, len(a.Approvers))
	for _, ap := range a.Approvers {
		asked = append(asked, strings.ToLower(ap.Email))
	}
	slices.Sort(asked)
	return a.Quorum == dec.Approval.Quorum && slices.Equal(asked, slices.Sorted(slices.Values(dec.Approval.Approvers)))
}

var integerID = regexp.MustCompile(`^-?(0|[1-9][0-9]*)$`)

// validCallID reports whether a JSON-RPC id can be echoed in a result.
func validCallID(raw json.RawMessage) bool {
	if len(raw) > 0 && raw[0] == '"' {
		return checkUnicode(raw) == nil
	}
	return integerID.Match(raw)
}

// holdResponse answers a request that checkApproval did not let through, and
// returns the HTTP status to record. A tool call gets a tool result, because MCP
// clients show those to the model and not an HTTP error. The status in the
// CheckResponse is what stops the request.
func holdResponse(h *hold, dec Decision, info RequestInfo) (*authv3.CheckResponse, typev3.StatusCode) {
	const forbidden = typev3.StatusCode_Forbidden
	if h.badRequest {
		return deniedResponse(codes.InvalidArgument, typev3.StatusCode_BadRequest, "invalid_request_error", h.message, dec.PolicyID, ""), typev3.StatusCode_BadRequest
	}
	if info.MCPMethod != methodToolsCall {
		return deniedJSON(codes.PermissionDenied, forbidden, h.message, map[string]any{"error": map[string]any{
			"type": "approval_required", "reason": h.reason, "message": h.message, "policy_id": dec.PolicyID,
		}}, setHeader(HeaderApprovalRequired, "true")), forbidden
	}
	meta := map[string]any{"reason": h.reason, "policy_id": dec.PolicyID}
	if h.approval != nil {
		meta["approval_id"] = h.approval.ApprovalID
		meta["expires_at"] = deadline(h.approval)
	}
	return deniedJSON(codes.PermissionDenied, typev3.StatusCode_OK, h.message, map[string]any{
		"jsonrpc": "2.0",
		"id":      info.call.id,
		"result": map[string]any{
			"isError": true,
			"content": []any{map[string]any{"type": "text", "text": h.message}},
			"_meta":   map[string]any{"jennah/approval": meta},
		},
	}), forbidden
}

func compactJSON(v any) string {
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false) // a JSON-RPC id is echoed as it was sent
	_ = enc.Encode(v)
	return strings.TrimSuffix(b.String(), "\n")
}

// askLimiter limits how many approvals each caller causes in any hour.
type askLimiter struct {
	max     int // 0 is unlimited
	mu      sync.Mutex
	callers *simplelru.LRU // caller -> []time.Time, oldest first
}

func newAskLimiter(max int) (*askLimiter, error) {
	callers, err := simplelru.NewLRU(defaultRateLimiterCacheSize, nil)
	return &askLimiter{max: max, callers: callers}, err
}

// allow records one request at now, unless it is over the limit.
func (l *askLimiter) allow(caller string, now time.Time) bool {
	if l.max <= 0 {
		return true
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	v, _ := l.callers.Get(caller)
	asked, _ := v.([]time.Time)
	asked = slices.DeleteFunc(asked, func(t time.Time) bool { return now.Sub(t) >= time.Hour })
	ok := len(asked) < l.max
	if ok {
		asked = append(asked, now)
	}
	l.callers.Add(caller, asked)
	return ok
}
