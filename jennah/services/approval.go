package services

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode"
	"unicode/utf16"

	approvalpb "github.com/alphauslabs/jennah-sdk-go/jennah/approval/v1"
	"github.com/alphauslabs/jennah/jennah/app"
	"github.com/alphauslabs/jennah/pkg/approvals"
	"github.com/alphauslabs/jennah/pkg/authctx"
	"github.com/alphauslabs/jennah/pkg/authstore"
	"github.com/alphauslabs/jennah/pkg/authz"
	"github.com/alphauslabs/jennah/pkg/entitlements"
	"github.com/alphauslabs/jennah/pkg/mailer"
	"github.com/alphauslabs/jennah/pkg/mailer/templates"
	"github.com/alphauslabs/jennah/pkg/redact"
	"github.com/golang/glog"
	"google.golang.org/genproto/googleapis/rpc/errdetails"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/peer"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/structpb"
)

// approvalService implements the jennah/approval/v1 ApprovalService.
//
// TWO CLASSES OF CALLER share this service, and keeping them apart is most of
// what the file does:
//
//   - The REQUESTING side (create/get/list/cancel/wait/resend, and the approver
//     allowlist) is ordinary authenticated traffic, gated by the registry and
//     scoped to the caller's enterprise from their verified credential.
//   - The DECIDING side (:describe, :decide) is a human holding a token that was
//     emailed to them, who may have no jennah account at all. Those two methods
//     are on authmw's unauthenticated allowlist and authorize themselves.
//
// The invariant that ties them together: a caller who can raise a request can
// never satisfy it. An API-key principal may create and may never decide.
type approvalService struct {
	ctx     context.Context
	appdata *app.Data

	approvalpb.UnimplementedApprovalServiceServer
}

// NewApproval returns the ApprovalService implementation, for registration on the
// gRPC server.
func NewApproval(ctx context.Context, appdata *app.Data) approvalpb.ApprovalServiceServer {
	return &approvalService{ctx: ctx, appdata: appdata}
}

// store returns the approvals data layer, or a typed error when the deployment has
// none (no control-plane config). A FailedPrecondition rather than a panic: an
// unconfigured surface reports that it is unconfigured.
func (s *approvalService) store() (approvals.Backend, error) {
	if s.appdata.ApprovalStore == nil {
		return nil, status.Error(codes.FailedPrecondition, "Approvals are not configured on this deployment.")
	}
	return s.appdata.ApprovalStore, nil
}

// CreateApproval records the request and attempts to notify its approvers.
//
// Success means the approval is DURABLY RECORDED — not that anyone was notified.
// Delivery is attempted inline after commit so an approver gets mail in about a
// second rather than at the next sweep, but a failure there does not fail the call:
// the obligation is already committed on the approver row, and the sweep owns it.
func (s *approvalService) CreateApproval(ctx context.Context, in *approvalpb.CreateApprovalRequest) (*approvalpb.CreateApprovalResponse, error) {
	id, ok := authctx.From(ctx)
	if !ok {
		return nil, status.Error(codes.Unauthenticated, "No caller identity was found.")
	}
	st, err := s.store()
	if err != nil {
		return nil, err
	}

	agentID := strings.TrimSpace(in.GetAgentId())
	if agentID != "" {
		// Agent reach is checked here as well as by the selector interceptor,
		// because approval authority must not be a way around it: a key that cannot
		// reach agent X must not be able to raise approvals about agent X.
		if !canReachAgent(ctx, agentID) {
			glog.Infof("CreateApproval: DENY ent=%s agent=%s: no selector covers the id", id.EnterpriseID, agentID)
			return nil, status.Error(codes.PermissionDenied, "You do not have access to agents with that ID.")
		}
	}

	payloadJSON, err := payloadToJSON(in.GetPayload())
	if err != nil {
		return nil, status.Errorf(codes.InvalidArgument, "The payload could not be encoded: %v.", err)
	}

	approversIn := make([]approvals.ApproverInput, 0, len(in.GetApprovers()))
	for _, a := range in.GetApprovers() {
		approversIn = append(approversIn, approvals.ApproverInput{
			Email:   a.GetEmail(),
			Channel: channelFromProto(a.GetChannel()),
		})
	}

	kind, err := kindFromProto(in.GetKind())
	if err != nil {
		return nil, err
	}
	// The release gate (design D8). It refuses CREATION only: every read and
	// decide path for questions is live regardless, so turning it off strands
	// nothing already asked.
	if kind == approvals.KindQuestion && !s.appdata.Config.QuestionsEnabled() {
		return nil, status.Error(codes.FailedPrecondition, "Questions are not enabled on this platform yet.")
	}
	quorum, err := quorumFromProto(in.GetQuorum(), kind)
	if err != nil {
		return nil, err
	}
	onExpire, err := onExpireFromProto(in.GetOnExpire())
	if err != nil {
		return nil, err
	}

	create := approvals.CreateInput{
		RequestKey:                  in.GetRequestKey(),
		AgentID:                     agentID,
		Kind:                        kind,
		Question:                    questionFromProto(in.GetQuestion()),
		Title:                       in.GetTitle(),
		Summary:                     in.GetSummary(),
		PayloadJSON:                 payloadJSON,
		Approvers:                   approversIn,
		Quorum:                      quorum,
		RequiredApprovals:           int64(in.GetRequiredApprovals()),
		RequireDistinctApprover:     in.GetRequireDistinctApprover(),
		RequireAuthenticatedDecider: in.GetRequireAuthenticatedDecider(),
		RecordToMemory:              in.GetRecordToMemory(),
		TTL:                         time.Duration(in.GetTtlSeconds()) * time.Second,
		OnExpire:                    onExpire,
		NotifyRunID:                 in.GetNotifyRunId(),
		NotifySignalName:            in.GetNotifySignalName(),
	}
	setCreator(ctx, id, &create)

	// Counted ceilings, checked before the write so a refused creation writes
	// nothing and mails nobody.
	if err := s.checkApprovalCeilings(ctx, id.EnterpriseID, len(approversIn)); err != nil {
		return nil, err
	}
	res, err := st.Create(ctx, create)
	if err != nil {
		return nil, approvalError(err)
	}

	// A replay must send nothing: the first creation already did.
	if !res.AlreadyExisted && len(res.Tokens) > 0 {
		s.deliverInline(ctx, res.Approval, res.Tokens)
	}

	// Re-read so the response carries the commit timestamp and the delivery state
	// the inline attempt just produced, rather than the pre-commit projection.
	got, err := st.Get(ctx, id.EnterpriseID, res.Approval.ApprovalID)
	if err != nil {
		// The approval exists; failing the call now would tell the caller their
		// request was refused when it was not, and a retry would hand back the same
		// approval anyway.
		glog.Warningf("CreateApproval: read-back failed for %s: %v", res.Approval.ApprovalID, err)
		return &approvalpb.CreateApprovalResponse{
			Approval:       approvalToProto(res.Approval, res.Approval.EffectiveStatus(time.Now())),
			AlreadyExisted: res.AlreadyExisted,
		}, nil
	}
	return &approvalpb.CreateApprovalResponse{
		Approval:       approvalToProto(got.Approval, got.EffectiveStatus),
		AlreadyExisted: res.AlreadyExisted,
	}, nil
}

// setCreator fills what the caller's identity and plan decide.
func setCreator(ctx context.Context, id *authctx.Identity, in *approvals.CreateInput) {
	in.EnterpriseID = id.EnterpriseID
	in.CreatedByUserID = creatorUserID(id)
	in.CreatedByKeyID = creatorKeyID(id)
	// The tier grant for addressing non-members. Resolved here (entitlements are
	// the service layer's business) and enforced in the store (only it knows,
	// inside the creating transaction, which approvers turned out to be external).
	in.AllowExternalApprovers = externalApproversAllowed(ctx)
}

// deliverInline attempts each approver's notification immediately after commit and
// records the outcome.
//
// Best-effort by construction. Every failure path leaves the obligation armed on
// the approver row, so the sweep retries; nothing here can fail the creation. This
// is the "approver gets mail in a second, not at the next sweep" half of the
// delivery design — the sweep is the correctness half.
//
// Creation committed each row CLAIMED for this attempt (its DeliverAfter is the
// claim hold, carried on the created approver), so this is a claimed send like any
// other and goes through sendClaims: the same budget and per-send timeout, and an
// approver this request cannot reach in time is released to the sweep rather than
// sent while the sweep may also send it (fix-delivery-double-send).
func (s *approvalService) deliverInline(ctx context.Context, a *approvals.Approval, tokens []approvals.MintedToken) {
	s.sendClaims(ctx, createdClaims(a, tokens))
}

// createdClaims returns the notifications that creating a claimed for its caller.
func createdClaims(a *approvals.Approval, tokens []approvals.MintedToken) []*approvals.Delivery {
	byID := map[string]*approvals.Approver{}
	for _, ap := range a.Approvers {
		byID[ap.ApproverID] = ap
	}
	claims := make([]*approvals.Delivery, 0, len(tokens))
	for _, t := range tokens {
		ap := byID[t.ApproverID]
		if ap == nil {
			continue
		}
		claims = append(claims, &approvals.Delivery{
			EnterpriseID: a.EnterpriseID,
			ApprovalID:   a.ApprovalID,
			ApproverID:   ap.ApproverID,
			Email:        ap.Email,
			Attempts:     0,
			RawToken:     t.Raw,
			ClaimedUntil: ap.DeliverAfter,
			Approval:     a,
		})
	}
	return claims
}

// requester names who in the enterprise raised an approval, for the opening of
// its email (improve-approval-email, design D1): the creating API key by label and
// last 4, or the creating member by email. An approval recorded before the key id
// was holds the key creator's user id in CreatedByKeyID, so a key id that finds no
// key is tried as a user. Any lookup failure gives "", and the email names the
// enterprise alone: naming the requester must never block delivery.
func (s *approvalService) requester(ctx context.Context, a *approvals.Approval) string {
	st := s.appdata.AuthStore
	if st == nil {
		return ""
	}
	userEmail := func(userID string) string {
		info, err := st.UserInfo(ctx, userID)
		if err != nil || info == nil {
			if err != nil {
				glog.Infof("approvals: requester user %s for %s: %v", userID, a.ApprovalID, err)
			}
			return ""
		}
		return strings.TrimSpace(info.Email)
	}
	switch {
	case a.CreatedByKeyID != "":
		k, err := st.GetAPIKey(ctx, a.CreatedByKeyID)
		if err == nil && k != nil && k.EnterpriseID == a.EnterpriseID {
			label := strings.TrimSpace(k.Label)
			if label == "" {
				label = "with no label"
			}
			return fmt.Sprintf("its API key %s (ending %s)", label, k.Last4)
		}
		if err != nil && !errors.Is(err, authstore.ErrAPIKeyNotFound) {
			glog.Infof("approvals: requester key for %s: %v", a.ApprovalID, err)
			return ""
		}
		if e := userEmail(a.CreatedByKeyID); e != "" {
			return "an API key created by " + e
		}
		return ""
	case a.CreatedByUserID != "":
		return userEmail(a.CreatedByUserID)
	}
	return ""
}

// renderApproval builds one approver's notification.
//
// redact.None{} is passed deliberately and visibly: the platform has no secrets
// detector and none is planned (add-secrets-redaction was withdrawn; see
// drop-secrets-redaction), so agent-authored content is mailed as written. Callers are
// told this in docs/docs/approvals.md. Grep for redact.None to find every site that
// would change if a detector were ever supplied.
func (s *approvalService) renderApproval(ctx context.Context, a *approvals.Approval, ap *approvals.Approver, rawToken string) (mailer.Message, error) {
	cfg := s.appdata.Config.Mail
	if cfg == nil || cfg.ConsoleApprovalURL == "" {
		return mailer.Message{}, fmt.Errorf("mail.consoleApprovalURL is not configured")
	}
	name := s.enterpriseName(ctx, a.EnterpriseID)
	return templates.ApprovalRequest{
		EnterpriseName:              name,
		Requester:                   s.requester(ctx, a),
		ApprovalID:                  a.ApprovalID,
		AgentID:                     a.AgentID,
		Title:                       a.Title,
		Summary:                     a.Summary,
		Payload:                     prettyJSON(a.PayloadJSON),
		ApproverEmail:               ap.Email,
		ExpiresAt:                   a.ExpiresAt,
		OnExpireDenies:              a.OnExpire != approvals.OnExpireExpire,
		RequiredApprovals:           int(a.RequiredApprovals),
		TotalApprovers:              len(a.Approvers),
		ConsoleURL:                  cfg.ConsoleApprovalURL,
		Token:                       rawToken,
		RequireAuthenticatedDecider: a.RequireAuthenticatedDecider,
		Question:                    questionMail(a),
	}.Render(redact.None{})
}

// enterpriseName resolves the display name for the message, falling back to the id.
// An approver deciding on a request from an organization they do not recognize
// should see who is asking, so this is worth a read; failing it is not worth
// failing the mail over.
func (s *approvalService) enterpriseName(ctx context.Context, enterpriseID string) string {
	if s.appdata.AuthStore == nil {
		return enterpriseID
	}
	if name := strings.TrimSpace(s.appdata.AuthStore.EnterpriseName(ctx, enterpriseID)); name != "" {
		return name
	}
	return enterpriseID
}

// GetApproval reads one approval.
//
// Authority is either the read permission OR being a listed approver: answering
// what was addressed to you must not require a grant, or a plain member cannot use
// the feature at all. The method is on the no-permission list, so this handler is
// the whole check.
func (s *approvalService) GetApproval(ctx context.Context, in *approvalpb.GetApprovalRequest) (*approvalpb.GetApprovalResponse, error) {
	id, ok := authctx.From(ctx)
	if !ok {
		return nil, status.Error(codes.Unauthenticated, "No caller identity was found.")
	}
	readAll := hasPermission(ctx, authz.ApprovalRequestsRead)
	if !readAll && id.IsDelegated() {
		// A delegated credential is never an approver, and its identity carries a
		// human user id, so the approver path would lend it that user's standing.
		return nil, errApprovalReadDenied
	}
	st, err := s.store()
	if err != nil {
		return nil, err
	}
	got, err := readApprovalAs(ctx, st, id, strings.TrimSpace(in.GetApprovalId()), readAll)
	if err != nil {
		return nil, err
	}
	return &approvalpb.GetApprovalResponse{
		Approval:  approvalToProto(got.Approval, got.EffectiveStatus),
		Decisions: decisionsToProto(got.Decisions),
	}, nil
}

// ListApprovals lists the enterprise's approvals, or just the caller's queue.
//
// A caller WITHOUT approval.requests:read still gets a useful answer — the
// approvals that list them as an approver — because enumerating what is waiting on
// you is not a privileged act. The permission is what widens the listing to the
// enterprise at large. The method is on the no-permission list, so this narrowing
// is the whole check.
func (s *approvalService) ListApprovals(ctx context.Context, in *approvalpb.ListApprovalsRequest) (*approvalpb.ListApprovalsResponse, error) {
	id, ok := authctx.From(ctx)
	if !ok {
		return nil, status.Error(codes.Unauthenticated, "No caller identity was found.")
	}
	st, err := s.store()
	if err != nil {
		return nil, err
	}

	f := approvals.ListFilter{
		Status:  approvalStatusFromProto(in.GetStatus()),
		AgentID: strings.TrimSpace(in.GetAgentId()),
		// Not trimmed: the prefix is compared byte for byte, spaces included.
		RequestKeyPrefix: in.GetRequestKeyPrefix(),
	}
	if len(f.RequestKeyPrefix) > approvals.MaxRequestKeyLen {
		return nil, status.Errorf(codes.InvalidArgument,
			"The request_key_prefix is longer than the longest request key (%d bytes), so it can match nothing.",
			approvals.MaxRequestKeyLen)
	}
	if da := in.GetDecidedAfter(); da != nil {
		if err := da.CheckValid(); err != nil {
			return nil, status.Errorf(codes.InvalidArgument, "The decided_after time is not valid: %v.", err)
		}
		f.DecidedAfter = da.AsTime()
		if f.Status == approvals.StatusPending {
			// Settlement order lists settled approvals only, so PENDING can only
			// ever return nothing; the caller has almost certainly mixed the modes.
			return nil, status.Error(codes.InvalidArgument,
				"The decided_after setting lists settled approvals only, so it cannot be combined with a PENDING status filter.")
		}
	}
	switch {
	case in.GetOnlyAwaitingMe():
		if id.IsDelegated() {
			// A delegated credential can never be an approver, so "awaiting me" is
			// empty by construction rather than an error.
			return &approvalpb.ListApprovalsResponse{}, nil
		}
		f.AwaitingUserID = id.UserID
	case !hasPermission(ctx, authz.ApprovalRequestsRead):
		if id.IsDelegated() {
			// Narrowing to "awaiting me" would key on the user id and list their
			// queue to the delegated credential. Refused instead.
			return nil, errApprovalReadDenied
		}
		f.AwaitingUserID = id.UserID
	}

	page, err := st.List(ctx, id.EnterpriseID, f, in.GetPageSize(), in.GetPageToken())
	if err != nil {
		return nil, approvalError(err)
	}
	out := make([]*approvalpb.Approval, 0, len(page.Items))
	for _, it := range page.Items {
		// Agent-scoped approvals outside the caller's reach are omitted, exactly as
		// ListAgents omits agents they cannot see.
		if it.Approval.AgentID != "" && !canReachAgent(ctx, it.Approval.AgentID) {
			continue
		}
		out = append(out, approvalToProto(it.Approval, it.EffectiveStatus))
	}
	// The tokens come from the last row SCANNED, so approvals dropped above for
	// reach still advance a settlement walk past them.
	return &approvalpb.ListApprovalsResponse{Approvals: out, NextPageToken: page.Next, ResumeToken: page.Resume}, nil
}

// CancelApproval withdraws a pending approval, voiding every outstanding link.
func (s *approvalService) CancelApproval(ctx context.Context, in *approvalpb.CancelApprovalRequest) (*approvalpb.CancelApprovalResponse, error) {
	id, ok := authctx.From(ctx)
	if !ok {
		return nil, status.Error(codes.Unauthenticated, "No caller identity was found.")
	}
	st, err := s.store()
	if err != nil {
		return nil, err
	}
	approvalID := strings.TrimSpace(in.GetApprovalId())

	// Read first so agent reach is enforced before the write: a caller who cannot
	// see an agent's approvals must not be able to cancel one.
	got, err := st.Get(ctx, id.EnterpriseID, approvalID)
	if err != nil {
		return nil, approvalError(err)
	}
	if got.Approval.AgentID != "" && !canReachAgent(ctx, got.Approval.AgentID) {
		return nil, status.Error(codes.NotFound, "That approval was not found.")
	}

	a, err := st.Cancel(ctx, id.EnterpriseID, approvalID)
	if err != nil {
		return nil, approvalError(err)
	}
	return &approvalpb.CancelApprovalResponse{Approval: approvalToProto(a, approvals.StatusCancelled)}, nil
}

// waitPollMin / waitPollMax bound the poll backoff, and waitCeiling bounds the whole
// call. 30s sits comfortably under the load balancer's idle timeout, which a
// streaming RPC or a minutes-long hold would not.
const (
	waitPollMin = 250 * time.Millisecond
	waitPollMax = 2 * time.Second
	waitCeiling = 30 * time.Second
)

// WaitApproval blocks until the approval is terminal or the wait elapses.
//
// REACHING THE CEILING IS A SUCCESS, not an error: the response carries the
// still-pending approval and the caller calls again. A caller that treated a
// pending return as a failure would thrash, which is why the response also carries
// an explicit timed_out rather than making the caller infer it from the status.
func (s *approvalService) WaitApproval(ctx context.Context, in *approvalpb.WaitApprovalRequest) (*approvalpb.WaitApprovalResponse, error) {
	id, ok := authctx.From(ctx)
	if !ok {
		return nil, status.Error(codes.Unauthenticated, "No caller identity was found.")
	}
	// Authorized exactly as GetApproval is: the permission, or a listed approver.
	readAll := hasPermission(ctx, authz.ApprovalRequestsRead)
	if !readAll && id.IsDelegated() {
		return nil, errApprovalReadDenied
	}
	st, err := s.store()
	if err != nil {
		return nil, err
	}
	approvalID := strings.TrimSpace(in.GetApprovalId())

	budget := waitCeiling
	if secs := in.GetTimeoutSeconds(); secs > 0 && time.Duration(secs)*time.Second < budget {
		budget = time.Duration(secs) * time.Second
	}
	// Also respect the request's own deadline, so the handler never outlives the
	// caller it is answering.
	if dl, ok := ctx.Deadline(); ok {
		if remaining := time.Until(dl) - 500*time.Millisecond; remaining < budget {
			budget = remaining
		}
	}
	deadline := time.Now().Add(budget)

	backoff := waitPollMin
	for {
		got, err := readApprovalAs(ctx, st, id, approvalID, readAll)
		if err != nil {
			return nil, err
		}
		if approvals.IsTerminal(got.EffectiveStatus) {
			return &approvalpb.WaitApprovalResponse{
				Approval: approvalToProto(got.Approval, got.EffectiveStatus),
			}, nil
		}
		if !time.Now().Add(backoff).Before(deadline) {
			return &approvalpb.WaitApprovalResponse{
				Approval: approvalToProto(got.Approval, got.EffectiveStatus),
				TimedOut: true,
			}, nil
		}
		select {
		case <-ctx.Done():
			return nil, status.FromContextError(ctx.Err()).Err()
		case <-time.After(backoff):
		}
		if backoff < waitPollMax {
			backoff *= 2
		}
	}
}

// ResendApprovalNotification re-arms delivery for a pending approval's approvers.
func (s *approvalService) ResendApprovalNotification(ctx context.Context, in *approvalpb.ResendApprovalNotificationRequest) (*approvalpb.ResendApprovalNotificationResponse, error) {
	id, ok := authctx.From(ctx)
	if !ok {
		return nil, status.Error(codes.Unauthenticated, "No caller identity was found.")
	}
	st, err := s.store()
	if err != nil {
		return nil, err
	}
	approvalID := strings.TrimSpace(in.GetApprovalId())

	got, err := st.Get(ctx, id.EnterpriseID, approvalID)
	if err != nil {
		return nil, approvalError(err)
	}
	if got.Approval.AgentID != "" && !canReachAgent(ctx, got.Approval.AgentID) {
		return nil, status.Error(codes.NotFound, "That approval was not found.")
	}
	// A resend sends mail, so it counts against the same monthly ceiling a creation
	// does — otherwise the ceiling would be trivially evaded by resending.
	if err := s.checkNotificationCeiling(ctx, id.EnterpriseID, 1); err != nil {
		return nil, err
	}

	rearmed, err := st.Resend(ctx, id.EnterpriseID, approvalID, strings.TrimSpace(in.GetApproverId()))
	if err != nil {
		return nil, approvalError(err)
	}

	// Send now rather than waiting for the sweep: a human asked for this to happen.
	// The claim mints the fresh token, which is what makes the resend renderable at
	// all — the original value is unrecoverable by design. It claims only the rows
	// just re-armed: the sweep's claim would take older mail owed anywhere on the
	// platform first.
	ids := make([]string, 0, len(rearmed))
	for _, ap := range rearmed {
		ids = append(ids, ap.ApproverID)
	}
	claims, err := st.ClaimApproval(ctx, id.EnterpriseID, approvalID, ids)
	if err != nil {
		glog.Warningf("ResendApprovalNotification: claim failed for %s (the sweep will retry): %v", approvalID, err)
	} else {
		s.sendClaims(ctx, claims)
	}

	after, err := st.Get(ctx, id.EnterpriseID, approvalID)
	if err != nil {
		return nil, approvalError(err)
	}
	return &approvalpb.ResendApprovalNotificationResponse{
		Approvers: approversToProto(after.Approval.Approvers),
	}, nil
}

// sendFailure maps a mailer error to the delivery failure kind that picks the
// reason a reader sees: retryable, the address refused, or the platform's own
// sending refused.
func sendFailure(err error) approvals.DeliveryFailure {
	switch {
	case mailer.Transient(err):
		return approvals.FailureTransient
	case mailer.Recipient(err):
		return approvals.FailureRecipient
	}
	return approvals.FailurePlatform
}

// Send timing (fix-delivery-double-send). A claim keeps a row from every other
// sender for the store's claim hold (5 minutes); sending runs under these bounds so
// no claimed attempt can still be in flight when the hold ends and another sweeper
// takes the row. Variables, not constants, so a test can shorten them.
var (
	// sendBudget bounds one call of sendClaims. Claims it does not reach in time
	// are given back, not sent late. It must stay well under the claim hold, which
	// also covers the outcome write and clock skew between nodes.
	sendBudget = 2 * time.Minute
	// sendTimeout bounds one message's call to the provider. A send that runs
	// out is a temporary failure, retried after the backoff.
	sendTimeout = 20 * time.Second
	// outcomeTimeout bounds each delivery-state write, which runs detached from
	// the caller so that a message that went out is recorded even when the
	// request or the budget has ended.
	outcomeTimeout = 10 * time.Second
)

// sendClaims renders and sends a batch of claimed deliveries, recording each
// outcome, and returns how many it attempted. Shared by creation (deliverInline),
// the resend path, and the sweep pass, so every message goes out the same way.
//
// It runs under sendBudget. Before each message it checks the budget; once it is
// spent, the claims not yet attempted are released (made due now) without being
// sent, so the next pass takes them while their claim can still exclude everyone
// else. A send in flight when the budget ends is cut off and recorded as a
// temporary failure.
func (s *approvalService) sendClaims(ctx context.Context, claims []*approvals.Delivery) int {
	bctx, cancel := context.WithTimeout(ctx, sendBudget)
	defer cancel()

	for i, d := range claims {
		if bctx.Err() != nil {
			s.releaseClaims(ctx, claims[i:])
			return i
		}
		var ap *approvals.Approver
		for _, a := range d.Approval.Approvers {
			if a.ApproverID == d.ApproverID {
				ap = a
			}
		}
		if ap == nil {
			ap = &approvals.Approver{ApproverID: d.ApproverID, Email: d.Email}
		}
		if s.appdata.Config.Mail == nil {
			s.recordFailure(ctx, d, approvals.FailureUnconfigured, errors.New("outbound mail is not configured"))
			continue
		}
		msg, err := s.renderApproval(bctx, d.Approval, ap, d.RawToken)
		if err != nil {
			s.recordFailure(ctx, d, approvals.FailureRender, fmt.Errorf("render failed: %w", err))
			continue
		}
		if err := s.sendOne(bctx, msg); err != nil {
			// The classification decides whether the sweep will try again; the
			// message itself is never logged, because it carries the token.
			s.recordFailure(ctx, d, sendFailure(err), err)
			continue
		}
		octx, ocancel := context.WithTimeout(context.WithoutCancel(ctx), outcomeTimeout)
		err = s.appdata.ApprovalStore.MarkDelivered(octx, d.EnterpriseID, d.ApprovalID, d.ApproverID)
		ocancel()
		if err != nil {
			// The mail went out; only the bookkeeping failed. The row stays claimed,
			// and the sweep sends a second copy when the claim hold ends. Both links
			// work and the first one acted on wins, but the copy counts against
			// the enterprise's monthly notification ceiling.
			glog.Warningf("delivery: mark-delivered failed for approval=%s approver=%s: %v", d.ApprovalID, d.ApproverID, err)
		}
	}
	return len(claims)
}

// sendOne hands one message to the provider under sendTimeout. The call runs in
// its own goroutine, so a client that ignores its context still cannot hold the
// batch past the timeout; it is abandoned, and the attempt counts as a temporary
// failure. A provider that accepted the message just before the timeout can then
// lead to a second copy on retry, which no client-side bound can prevent.
func (s *approvalService) sendOne(ctx context.Context, msg mailer.Message) error {
	sctx, cancel := context.WithTimeout(ctx, sendTimeout)
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- s.appdata.Mailer.Send(sctx, msg) }()
	select {
	case err := <-done:
		if err != nil && sctx.Err() != nil {
			return mailer.Transientf("send", fmt.Errorf("mail provider did not answer in time: %w", err))
		}
		return err
	case <-sctx.Done():
		// An answer that arrived together with the deadline still counts.
		select {
		case err := <-done:
			if err == nil {
				return nil
			}
		default:
		}
		return mailer.Transientf("send", fmt.Errorf("mail provider did not answer in time: %w", sctx.Err()))
	}
}

// recordFailure writes a failed attempt's outcome, detached from the caller and
// the budget, which may both have ended.
func (s *approvalService) recordFailure(ctx context.Context, d *approvals.Delivery, kind approvals.DeliveryFailure, cause error) {
	octx, cancel := context.WithTimeout(context.WithoutCancel(ctx), outcomeTimeout)
	defer cancel()
	if err := s.appdata.ApprovalStore.MarkFailed(octx, d.EnterpriseID, d.ApprovalID, d.ApproverID, d.Attempts, kind, cause); err != nil {
		glog.Warningf("delivery: mark-failed failed for approval=%s approver=%s: %v", d.ApprovalID, d.ApproverID, err)
	}
}

// releaseClaims gives back claims sendClaims did not attempt. If the release
// itself fails, the rows are sent after the claim hold instead.
func (s *approvalService) releaseClaims(ctx context.Context, claims []*approvals.Delivery) {
	octx, cancel := context.WithTimeout(context.WithoutCancel(ctx), outcomeTimeout)
	defer cancel()
	n, err := s.appdata.ApprovalStore.ReleaseClaims(octx, claims)
	if err != nil {
		glog.Warningf("delivery: releasing %d unsent claim(s) failed (sent after the claim hold): %v", len(claims), err)
		return
	}
	glog.Warningf("delivery: released %d of %d unsent claim(s)", n, len(claims))
}

// DescribeApprovalByToken renders one approval to the holder of its emailed token.
//
// UNAUTHENTICATED in the bearer sense and STRICTLY READ-ONLY. It spends nothing and
// changes nothing, which is what makes a mail scanner's prefetch of the emailed URL
// harmless. Safe to call repeatedly.
//
// It returns a deliberately narrow view — not an Approval — because the holder of a
// mailed token is authorized to see the question put to THEM, not the enterprise's
// internal record: no approver roster, no creator identity, no delivery state.
func (s *approvalService) DescribeApprovalByToken(ctx context.Context, in *approvalpb.DescribeApprovalByTokenRequest) (*approvalpb.DescribeApprovalByTokenResponse, error) {
	st, err := s.store()
	if err != nil {
		return nil, err
	}
	// An API-key caller is refused before the token is even considered, mirroring
	// the platform's refusal of invitation acceptance by a key: a service principal
	// may not stand in for a human, and holding a valid token does not change that.
	if id, ok := authctx.From(ctx); ok && id.IsDelegated() {
		return nil, status.Error(codes.PermissionDenied, "A delegated credential cannot open a human approval request.")
	}
	tok := strings.TrimSpace(in.GetToken())
	if tok == "" {
		return nil, status.Error(codes.InvalidArgument, "A token is required.")
	}

	got, err := st.DescribeByToken(ctx, tok)
	if err != nil {
		return nil, approvalError(err)
	}
	payload, _ := jsonToPayload(got.Approval.PayloadJSON)
	resp := &approvalpb.DescribeApprovalByTokenResponse{
		ApprovalId:                  got.Approval.ApprovalID,
		EnterpriseName:              s.enterpriseName(ctx, got.Approval.EnterpriseID),
		Title:                       got.Approval.Title,
		Summary:                     got.Approval.Summary,
		Payload:                     payload,
		ApproverEmail:               got.Approver.Email,
		Status:                      approvalStatusToProto(got.EffectiveStatus),
		RequiredApprovals:           int32(got.Approval.RequiredApprovals),
		ApprovalsRecorded:           int32(got.Approval.ApprovalsRecorded),
		ExpiresAt:                   tsOrNil(got.Approval.ExpiresAt),
		DecidedAt:                   tsOrNil(got.Approval.DecidedAt),
		Decidable:                   got.Decidable,
		RequireAuthenticatedDecider: got.Approval.RequireAuthenticatedDecider,
		Kind:                        kindToProto(got.Approval.Kind),
		Question:                    questionToProto(got.Approval.Question),
		Answer:                      answerToProto(got.Approval.Answer),
	}
	// The digest of what we just rendered, echoed back on the decision so the audit
	// row records what the approver was shown rather than only that they approved
	// an identifier.
	resp.RenderedDigest = renderedDigest(resp)
	return resp, nil
}

// SubmitApprovalDecision records a decision, once.
//
// Two origins and no others: a valid unspent capability token, or an authenticated
// human who is a listed approver. A KEY-authenticated caller is refused
// unconditionally — with or without a valid token — because an agent may raise a
// request and may never satisfy its own, and a human decision may not be rendered
// by a service principal.
func (s *approvalService) SubmitApprovalDecision(ctx context.Context, in *approvalpb.SubmitApprovalDecisionRequest) (*approvalpb.SubmitApprovalDecisionResponse, error) {
	st, err := s.store()
	if err != nil {
		return nil, err
	}
	id, authenticated := authctx.From(ctx)
	if authenticated && id.IsDelegated() {
		return nil, status.Error(codes.PermissionDenied,
			"A delegated credential cannot decide an approval. A decision must come from the emailed link or a signed-in approver.")
	}

	decision, err := decisionFromProto(in.GetDecision())
	if err != nil {
		return nil, err
	}
	tok := strings.TrimSpace(in.GetToken())
	approvalID := strings.TrimSpace(in.GetApprovalId())
	if tok == "" && !authenticated {
		return nil, status.Error(codes.Unauthenticated,
			"A decision requires either the emailed link's token or a signed-in approver.")
	}

	din := approvals.DecideInput{
		RawToken:   tok,
		ApprovalID: approvalID,
		Decision:   decision,
		Answer:     answerFromProto(in.GetAnswer()),
		Comment:    in.GetComment(),
		SeenDigest: in.GetSeenDigest(),
		SourceIP:   peerIP(ctx),
		UserAgent:  userAgent(ctx),
	}
	if tok == "" {
		din.EnterpriseID = id.EnterpriseID
		din.ActorUserID = id.UserID
	}

	res, err := st.Decide(ctx, din)
	if err != nil {
		return nil, approvalError(err)
	}

	// The outcome may be recorded into the agent's memory. Deliberately after the
	// decision transaction and deliberately best-effort: a memory failure must not
	// be able to un-approve something a human approved.
	if res.Terminal && res.Approval.RecordToMemory && res.Approval.AgentID != "" {
		s.recordDecisionToMemory(ctx, res)
	}

	return &approvalpb.SubmitApprovalDecisionResponse{
		Status:            approvalStatusToProto(res.Status),
		RequiredApprovals: int32(res.Approval.RequiredApprovals),
		ApprovalsRecorded: int32(res.Approval.ApprovalsRecorded),
		DecidedAt:         tsOrNil(res.Approval.DecidedAt),
		Decision:          decisionToProto(res.Decision),
	}, nil
}

// ListApprovers lists the enterprise's approver allowlist.
func (s *approvalService) ListApprovers(ctx context.Context, in *approvalpb.ListApproversRequest) (*approvalpb.ListApproversResponse, error) {
	id, ok := authctx.From(ctx)
	if !ok {
		return nil, status.Error(codes.Unauthenticated, "No caller identity was found.")
	}
	st, err := s.store()
	if err != nil {
		return nil, err
	}
	entries, next, err := st.ListAllowlist(ctx, id.EnterpriseID, in.GetPageSize(), in.GetPageToken())
	if err != nil {
		return nil, approvalError(err)
	}
	out := make([]*approvalpb.ApproverAllowlistEntry, 0, len(entries))
	for _, e := range entries {
		out = append(out, allowlistEntryToProto(e))
	}
	return &approvalpb.ListApproversResponse{Entries: out, NextPageToken: next}, nil
}

// AddApprover admits a non-member address or domain.
//
// A key-authenticated caller is refused here as well as by the scope system. The
// management-class permission already keeps this out of every key's scope, so this
// check is redundant today — and it is written anyway, because it is the invariant
// the whole anti-abuse story rests on and it should not depend on a classification
// in a different file staying the way it is.
func (s *approvalService) AddApprover(ctx context.Context, in *approvalpb.AddApproverRequest) (*approvalpb.AddApproverResponse, error) {
	id, ok := authctx.From(ctx)
	if !ok {
		return nil, status.Error(codes.Unauthenticated, "No caller identity was found.")
	}
	if id.IsDelegated() {
		return nil, status.Error(codes.PermissionDenied,
			"A delegated credential cannot change the approver allowlist. Only a human administrator can widen who this enterprise may email.")
	}
	st, err := s.store()
	if err != nil {
		return nil, err
	}
	kind, err := allowlistKindFromProto(in.GetKind())
	if err != nil {
		return nil, err
	}
	entry, err := st.AddAllowlistEntry(ctx, id.EnterpriseID, kind, in.GetValue(), id.UserID)
	if err != nil {
		return nil, approvalError(err)
	}
	return &approvalpb.AddApproverResponse{Entry: allowlistEntryToProto(entry)}, nil
}

// RemoveApprover withdraws an allowlist entry.
func (s *approvalService) RemoveApprover(ctx context.Context, in *approvalpb.RemoveApproverRequest) (*approvalpb.RemoveApproverResponse, error) {
	id, ok := authctx.From(ctx)
	if !ok {
		return nil, status.Error(codes.Unauthenticated, "No caller identity was found.")
	}
	if id.IsDelegated() {
		return nil, status.Error(codes.PermissionDenied, "A delegated credential cannot change the approver allowlist.")
	}
	st, err := s.store()
	if err != nil {
		return nil, err
	}
	if err := st.RemoveAllowlistEntry(ctx, id.EnterpriseID, strings.TrimSpace(in.GetEntryId())); err != nil {
		return nil, approvalError(err)
	}
	return &approvalpb.RemoveApproverResponse{}, nil
}

// --- helpers ---

// creatorUserID / creatorKeyID split the creating identity, so an audit reader can
// tell a human's request from an agent's. Exactly one is set.
func creatorUserID(id *authctx.Identity) string {
	if id.ViaAPIKey {
		return ""
	}
	return id.UserID
}

func creatorKeyID(id *authctx.Identity) string {
	if !id.ViaAPIKey {
		return ""
	}
	// The key's own id, as the field's name and proto comment say
	// (improve-approval-email). Approvals created before this recorded the key's
	// creator's user id here, from before the identity carried the key id; the
	// creator of a new row's key is on the key itself. The user id is a fallback
	// only for an identity built without the key id, so a key-created approval
	// never loses its attribution.
	if id.APIKeyID != "" {
		return id.APIKeyID
	}
	return id.UserID
}

// errApprovalReadDenied refuses a caller who may not read an approval. It is the
// message the interceptor gave while the reads were permission-gated, and it is
// returned whether or not the approval exists, so a refusal reveals nothing.
var errApprovalReadDenied = status.Errorf(codes.PermissionDenied, "caller lacks the %q permission", authz.ApprovalRequestsRead)

// readApprovalAs reads one approval for a caller already known to be either a
// holder of approval.requests:read (readAll) or a signed-in human. Without the
// permission only a listed approver is admitted, and an absent approval is refused
// exactly like one the caller is not on. Agent reach applies on top, as NotFound,
// whichever way the caller was admitted.
func readApprovalAs(ctx context.Context, st approvals.Backend, id *authctx.Identity, approvalID string, readAll bool) (*approvals.GetResult, error) {
	got, err := st.Get(ctx, id.EnterpriseID, approvalID)
	if err != nil {
		if !readAll && errors.Is(err, approvals.ErrNotFound) {
			return nil, errApprovalReadDenied
		}
		return nil, approvalError(err)
	}
	if !readAll && !isListedApprover(got.Approval, id.UserID) {
		return nil, errApprovalReadDenied
	}
	if got.Approval.AgentID != "" && !canReachAgent(ctx, got.Approval.AgentID) {
		return nil, status.Error(codes.NotFound, "That approval was not found.")
	}
	return got, nil
}

// isListedApprover reports whether userID is a member approver on a. External
// approvers carry no user id, so an empty userID never matches.
func isListedApprover(a *approvals.Approval, userID string) bool {
	if userID == "" {
		return false
	}
	for _, ap := range a.Approvers {
		if ap.UserID == userID {
			return true
		}
	}
	return false
}

// hasPermission reports whether the caller's resolved grant carries p. A context
// with no attached set reports false, which narrows a listing or admits only a
// listed approver: fail-closed, same direction as the interceptor.
func hasPermission(ctx context.Context, p authz.Permission) bool {
	set, ok := authz.FromContext(ctx)
	if !ok {
		return false
	}
	return set.Has(p)
}

// peerIP returns the caller's network origin for the audit row, preferring the
// forwarded header the load balancer sets. Weak evidence, recorded anyway: it is
// the only thing distinguishing a decision made from an approver's own device from
// one made from somewhere they have never been.
func peerIP(ctx context.Context) string {
	if md, ok := metadata.FromIncomingContext(ctx); ok {
		if v := md.Get("x-forwarded-for"); len(v) > 0 && v[0] != "" {
			// The left-most entry is the original client.
			if i := strings.IndexByte(v[0], ','); i > 0 {
				return strings.TrimSpace(v[0][:i])
			}
			return strings.TrimSpace(v[0])
		}
	}
	if p, ok := peer.FromContext(ctx); ok && p.Addr != nil {
		return p.Addr.String()
	}
	return ""
}

func userAgent(ctx context.Context) string {
	md, ok := metadata.FromIncomingContext(ctx)
	if !ok {
		return ""
	}
	for _, k := range []string{"x-user-agent", "user-agent", "grpcgateway-user-agent"} {
		if v := md.Get(k); len(v) > 0 && v[0] != "" {
			return truncate(v[0], 512)
		}
	}
	return ""
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n]
}

// payloadToJSON encodes the structured payload for storage. An absent payload is
// stored as empty rather than "null", so a reader can tell "no payload" from "the
// JSON value null".
func payloadToJSON(p *structpb.Struct) (string, error) {
	if p == nil || len(p.GetFields()) == 0 {
		return "", nil
	}
	b, err := p.MarshalJSON()
	if err != nil {
		return "", err
	}
	return string(b), nil
}

func jsonToPayload(s string) (*structpb.Struct, error) {
	if strings.TrimSpace(s) == "" {
		return nil, nil
	}
	var out structpb.Struct
	if err := out.UnmarshalJSON([]byte(s)); err != nil {
		return nil, err
	}
	return &out, nil
}

// prettyJSON re-indents the stored payload for a human reading it in an email. A
// single-line JSON blob in a message body is technically complete and practically
// unreadable, and the whole point is that a person understands what they are
// approving. Unparseable content is passed through as-is rather than dropped.
func prettyJSON(s string) string {
	if strings.TrimSpace(s) == "" {
		return ""
	}
	var v any
	if err := json.Unmarshal([]byte(s), &v); err != nil {
		return s
	}
	// No HTML escaping: the text part shows the payload as the caller wrote it
	// (`->`, not `-\u003e`), and the HTML part is escaped by html/template
	// (improve-approval-email, design D3).
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", "  ")
	if err := enc.Encode(v); err != nil {
		return s
	}
	return escapeInvisible(strings.TrimSuffix(b.String(), "\n"))
}

// escapeInvisible writes characters that do not show, or that reorder the text
// around them, as \uXXXX, so a payload cannot look like something it is not. s is
// JSON, where these occur only inside strings.
func escapeInvisible(s string) string {
	hidden := func(r rune) bool {
		return r != '\n' && unicode.In(r, unicode.Cc, unicode.Cf, unicode.Co, unicode.Zl, unicode.Zp)
	}
	if !strings.ContainsFunc(s, hidden) {
		return s
	}
	var b strings.Builder
	for _, r := range s {
		if !hidden(r) {
			b.WriteRune(r)
			continue
		}
		for _, unit := range utf16.Encode([]rune{r}) {
			fmt.Fprintf(&b, `\u%04x`, unit)
		}
	}
	return b.String()
}

// approvalError maps the store's typed errors onto gRPC codes and caller-facing
// messages.
//
// Every token failure collapses to ONE message. That is deliberate: distinguishing
// "expired" from "already spent" from "never existed" lets a caller probe which
// tokens exist, and none of the distinctions helps the legitimate approver, who
// needs to contact whoever asked them either way.
// ReasonApprovalInvalid is the ErrorInfo reason on a request refused for its own
// content: a creation, or a decision whose value or answer does not fit the
// approval. A client keys on it to tell "fix what you sent" apart from a refusal
// that also reaches it as a bad request, such as an approval already decided.
const ReasonApprovalInvalid = "APPROVAL_REQUEST_INVALID"

// invalidApprovalStatus renders an invalid-request refusal with its ErrorInfo
// reason, falling back to the bare status if the detail cannot attach.
func invalidApprovalStatus(msg string) error {
	base := status.New(codes.InvalidArgument, msg)
	withDetail, err := base.WithDetails(&errdetails.ErrorInfo{Reason: ReasonApprovalInvalid, Domain: entitlements.Domain})
	if err != nil {
		return base.Err()
	}
	return withDetail.Err()
}

func approvalError(err error) error {
	var ua *approvals.UnaddressableError
	var ir *approvals.InvalidRequestError
	switch {
	case err == nil:
		return nil
	case errors.As(err, &ir):
		return invalidApprovalStatus(fmt.Sprintf("That approval request is invalid: %s.", ir.Reason))
	case errors.Is(err, approvals.ErrNotFound):
		return status.Error(codes.NotFound, "That approval was not found.")
	case errors.Is(err, approvals.ErrTokenUnusable):
		return status.Error(codes.PermissionDenied,
			"This approval link is no longer usable. It may have been used already, withdrawn, or passed its deadline.")
	case errors.Is(err, approvals.ErrAlreadyDecided):
		return status.Error(codes.FailedPrecondition, "This approval has already been decided.")
	case errors.Is(err, approvals.ErrNotPending):
		return status.Error(codes.FailedPrecondition, "That approval is no longer pending.")
	case errors.Is(err, approvals.ErrRequestKeyConflict):
		return status.Error(codes.AlreadyExists,
			"That request_key was already used for a different request. Use a new key, or resend the original request unchanged.")
	case errors.As(err, &ua):
		return status.Errorf(codes.FailedPrecondition,
			"%s cannot be sent approvals by this enterprise. Add the address or its domain to the approver allowlist, "+
				"or name a member instead.", ua.Email)
	case errors.Is(err, approvals.ErrExternalApproversNotEntitled):
		return status.Errorf(codes.PermissionDenied,
			"Your plan cannot send approvals to %s, who is not a member of this enterprise. "+
				"Name a member instead, or upgrade to a plan that allows external approvers.", externalEmail(err))
	case errors.Is(err, approvals.ErrExternalApproverNeedsAuth):
		return status.Error(codes.InvalidArgument,
			"An approval requiring a signed-in approver cannot name an external address, because a non-member has no account to sign in with.")
	case errors.Is(err, approvals.ErrUndecidable):
		return status.Error(codes.InvalidArgument,
			"That approval could never be decided: fewer approvers are eligible than it requires.")
	case errors.Is(err, approvals.ErrThresholdMismatch):
		return status.Errorf(codes.InvalidArgument, "%v.", err)
	case errors.Is(err, approvals.ErrKindRuleMismatch):
		return status.Error(codes.FailedPrecondition,
			"This request cannot be decided by this version of the platform. It can still be read or cancelled.")
	case errors.Is(err, approvals.ErrInvalidQuorum):
		return status.Error(codes.InvalidArgument, "That quorum rule is not one this platform accepts.")
	case errors.Is(err, approvals.ErrNotAnApprover):
		return status.Error(codes.PermissionDenied, "You are not an approver on that request.")
	case errors.Is(err, approvals.ErrDistinctApproverRequired):
		return status.Error(codes.PermissionDenied,
			"You raised this request, and it requires a different person to decide it.")
	case errors.Is(err, approvals.ErrAuthenticatedDeciderRequired):
		return status.Error(codes.PermissionDenied,
			"This request must be decided by a signed-in approver. Sign in and open your approvals.")
	}
	if s, ok := status.FromError(err); ok && s.Code() != codes.Unknown {
		return err
	}
	glog.Errorf("approvals: unmapped store error: %v", err)
	return status.Error(codes.Internal, "The approval could not be processed.")
}

// questionMail is what a question's notification shows of it. Nil for an
// approval, which keeps its message exactly as it was.
func questionMail(a *approvals.Approval) *templates.QuestionMail {
	if a.Kind == approvals.KindQuestion && a.Question != nil {
		q := &templates.QuestionMail{MultiSelect: a.Question.MultiSelect, AllowFreeText: a.Question.AllowFreeText}
		for _, c := range a.Question.Choices {
			q.Choices = append(q.Choices, templates.QuestionMailChoice{Label: c.Label, Description: c.Description})
		}
		return q
	}
	return nil
}
