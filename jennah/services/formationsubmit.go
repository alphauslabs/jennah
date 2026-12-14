package services

// Submitted formations (add-remote-mcp): SubmitFormation accepts a formation and
// returns before any model is called, a runner forms it under the submitter's
// authority as it stands when it runs, and GetFormation reads where it stands.
//
// THE RUN IS FormMemory'S OWN. prepareFormation and runFormation are the two
// halves FormMemory is made of, so a submitted formation is refused for what a
// formation is refused for, metered as one is metered, and forms memory exactly as
// one does. What differs is only around them: who is asking (a principal
// re-established from the record rather than a live request), and where the
// outcome goes (the formation's record, finished in the commit that writes its
// memory, rather than a response).

import (
	"context"
	"errors"
	"time"

	agentpb "github.com/alphauslabs/jennah-sdk-go/jennah/agent/v1"
	"github.com/alphauslabs/jennah/pkg/agentstore"
	"github.com/alphauslabs/jennah/pkg/authctx"
	"github.com/alphauslabs/jennah/pkg/authmw"
	"github.com/alphauslabs/jennah/pkg/cognition"
	"github.com/golang/glog"
	"google.golang.org/genproto/googleapis/rpc/errdetails"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"
)

const (
	// formationClaimLease holds a claim while the runner re-establishes authority
	// and resolves the model, before the formation's own worst case is known. It
	// is replaced by formationLease once it is.
	formationClaimLease = 2 * time.Minute

	// formationLeaseOverhead is what a formation spends outside its two model
	// calls: recall, the commit, and the reads around them.
	formationLeaseOverhead = 2 * time.Minute

	// formationMaxAttempts bounds how often a formation is attempted before it is
	// failed with its last reason. A formation waiting for an in-flight slot is not
	// counted against it: that is the enterprise being busy, not the formation
	// failing.
	formationMaxAttempts = 3

	// formationWorkTimeout bounds one store call the runner makes outside the
	// formation itself.
	formationWorkTimeout = 10 * time.Second
)

// formationRequeueDelay is how long a transiently failed attempt waits before
// recovery picks it up again. A variable so tests can drive several attempts
// without waiting for it.
var formationRequeueDelay = 30 * time.Second

// Reasons a submitted formation fails with, beside the ErrorInfo reasons a
// formation's own refusals already carry.
const (
	// ReasonFormationAuthority: the submitter can no longer perform the formation.
	ReasonFormationAuthority = "FORMATION_AUTHORITY_LOST"
	// ReasonFormationUnreadable: the stored submission could not be read back.
	ReasonFormationUnreadable = "FORMATION_UNREADABLE"
)

// formationLease is how long an attempt may hold a formation once its model is
// known: both model calls at the endpoint's bound, plus the overhead around them.
func formationLease(e cognition.Endpoint) time.Duration {
	return 2*e.Bound() + formationLeaseOverhead
}

// SubmitFormation accepts a formation and returns before any model is called.
func (s *memoryService) SubmitFormation(ctx context.Context, in *agentpb.SubmitFormationRequest) (*agentpb.SubmitFormationResponse, error) {
	req := formRequestOf(in)
	// Everything a formation is refused for on the request alone is refused HERE,
	// so a submission is never accepted only to fail on a check that could have
	// answered the caller directly.
	p, err := s.prepareFormation(ctx, req)
	if err != nil {
		return nil, err
	}
	id, ok := authctx.From(ctx)
	if !ok {
		return nil, status.Error(codes.Unauthenticated, "Submitting a formation requires an authenticated caller.")
	}
	blob, err := proto.Marshal(req)
	if err != nil {
		glog.Errorf("formation: marshal submission ent=%s scope=%s: %v", p.rs.entID, p.route, err)
		return nil, status.Error(codes.Internal, "Failed to record the formation.")
	}
	sub := agentstore.FormationSubmission{
		Key:         req.GetFormationKey(),
		Fingerprint: p.fingerprint,
		Request:     blob,
		Principal:   principalOf(id),
	}
	f, created, err := s.appdata.AgentStore.AcceptFormation(ctx, p.rs.dbPath, p.rs.entID, p.scopes, sub)
	switch {
	case errors.Is(err, agentstore.ErrFormationKeyReused):
		return nil, formationKeyReusedError(req.GetFormationKey())
	case err != nil:
		glog.Errorf("formation: accept ent=%s scope=%s: %v", p.rs.entID, p.route, err)
		return nil, status.Error(codes.Internal, "Failed to record the formation.")
	}
	if created {
		go s.runSubmitted(p.rs.dbPath, f.Ref)
	}
	out, err := formationOf(f)
	if err != nil {
		return nil, err
	}
	return &agentpb.SubmitFormationResponse{Formation: out}, nil
}

// GetFormation reads a submitted formation. It never waits for one to finish.
func (s *memoryService) GetFormation(ctx context.Context, in *agentpb.GetFormationRequest) (*agentpb.GetFormationResponse, error) {
	route := in.GetScopeId()
	rs, err := s.resolveTarget(ctx, route)
	if err != nil {
		return nil, err
	}
	scopes, err := s.admitScopes(ctx, rs.ns, route)
	if err != nil {
		return nil, err
	}
	f, err := s.appdata.AgentStore.GetFormation(ctx, rs.dbPath, rs.entID, scopes, in.GetFormationId())
	switch {
	case errors.Is(err, agentstore.ErrFormationNotFound):
		return nil, status.Error(codes.NotFound, "No such formation in this workspace. A formation's record is kept for 7 days after it ends.")
	case err != nil:
		glog.Errorf("formation: read ent=%s scope=%s formation=%s: %v", rs.entID, route, in.GetFormationId(), err)
		return nil, status.Error(codes.Internal, "Failed to read the formation.")
	}
	out, err := formationOf(f)
	if err != nil {
		return nil, err
	}
	return &agentpb.GetFormationResponse{Formation: out}, nil
}

// ResumeFormation runs a formation recovery found owed. It is what the region
// leader's recovery loop calls; see app.Data.SubmittedFormations.
func (s *memoryService) ResumeFormation(dbPath string, ref agentstore.FormationRef) {
	s.runSubmitted(dbPath, ref)
}

// runSubmitted makes one attempt at a submitted formation: claim it, re-establish
// its submitter's authority, form it, and record the outcome. Every path out of it
// leaves the formation finished, failed, requeued, or owned by another attempt;
// none leaves it running under this attempt's lease with nobody working on it,
// except this process stopping, which is what the lease and recovery are for.
func (s *memoryService) runSubmitted(dbPath string, ref agentstore.FormationRef) {
	ctx := s.ctx
	if ctx == nil {
		ctx = context.Background()
	}
	store := s.appdata.AgentStore

	cctx, cancel := context.WithTimeout(ctx, formationWorkTimeout)
	f, err := store.ClaimFormation(cctx, dbPath, ref, formationClaimLease)
	cancel()
	if errors.Is(err, agentstore.ErrFormationNotClaimable) {
		return // another attempt owns it, or it is already done
	}
	if err != nil {
		glog.Errorf("formation: claim %s/%s/%s: %v", ref.EnterpriseID(), ref.ScopeID(), ref.FormationID(), err)
		return // recovery retries once the lease it may hold lapses
	}
	attempt := f.Attempts
	// interrupted reports that the server is shutting down. A formation the
	// shutdown cut off has not failed: it was stopped, and another attempt can
	// finish it. So nothing is recorded for it, and the row stays owed under this
	// attempt's lease for recovery to resume once the lease lapses. Recording the
	// cancellation instead (it surfaces as Internal, which is not retryable) would
	// make every deploy permanently fail the formations it caught in flight; the
	// 9.3 restart check found exactly that, saved only by the process exiting first.
	interrupted := func() bool {
		if ctx.Err() == nil {
			return false
		}
		glog.Infof("formation: %s interrupted by shutdown on attempt %d; left for recovery", ref.FormationID(), attempt)
		return true
	}
	fail := func(reason, message string) {
		if interrupted() {
			return
		}
		wctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), formationWorkTimeout)
		defer cancel()
		if err := store.FailFormation(wctx, dbPath, ref, attempt, reason, message); err != nil && !errors.Is(err, agentstore.ErrFormationFenced) {
			glog.Errorf("formation: fail %s: %v", ref.FormationID(), err)
		}
	}
	requeue := func(delay time.Duration) {
		if interrupted() {
			return
		}
		wctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), formationWorkTimeout)
		defer cancel()
		if err := store.RequeueFormation(wctx, dbPath, ref, attempt, delay); err != nil && !errors.Is(err, agentstore.ErrFormationFenced) {
			glog.Errorf("formation: requeue %s: %v", ref.FormationID(), err)
		}
	}

	var req agentpb.FormMemoryRequest
	if err := proto.Unmarshal(f.Request, &req); err != nil {
		glog.Errorf("formation: unreadable submission %s: %v", ref.FormationID(), err)
		fail(ReasonFormationUnreadable, "The submitted conversation could not be read back, so nothing was formed. Submit it again.")
		return
	}

	if s.appdata.Authority == nil {
		// Not configured to re-establish anyone, so the formation is not run at all
		// rather than run without authority.
		fail(ReasonFormationAuthority, "This deployment cannot run submitted formations.")
		return
	}
	actx, err := s.appdata.Authority.Establish(ctx, authmw.Principal{
		EnterpriseID: ref.EnterpriseID(), UserID: f.Principal.ID, APIKeyID: f.Principal.APIKeyID,
	}, agentpb.MemoryService_SubmitFormation_FullMethodName, &agentpb.SubmitFormationRequest{ScopeId: ref.ScopeID()})
	if err != nil {
		fail(ReasonFormationAuthority, "The credential that submitted this formation can no longer perform it ("+
			status.Convert(err).Message()+"), so nothing was formed.")
		return
	}

	p, err := s.prepareFormation(actx, &req)
	if err != nil {
		s.settle(err, attempt, fail, requeue)
		return
	}
	lctx, cancel := context.WithTimeout(ctx, formationWorkTimeout)
	err = store.ExtendFormationLease(lctx, dbPath, ref, attempt, formationLease(p.endpoint))
	cancel()
	if errors.Is(err, agentstore.ErrFormationFenced) {
		return
	}
	if err != nil {
		glog.Warningf("formation: extend lease %s: %v (forming under the claim's lease)", ref.FormationID(), err)
	}

	receipt, err := s.runFormation(actx, p, &req, &agentstore.FormationFinishWrite{Ref: ref, Attempt: attempt})
	if errors.Is(err, agentstore.ErrFormationFenced) {
		return // a newer attempt owns it; this one wrote nothing
	}
	if err != nil {
		s.settle(err, attempt, fail, requeue)
		return
	}
	if receipt.GetCommitTimestamp() != nil {
		return // finished in the commit that wrote its memory
	}
	// Formed and wrote nothing: there was no commit to finish it in.
	blob, err := proto.Marshal(receipt)
	if err != nil {
		fail(ReasonFormationUnreadable, "The formation's receipt could not be recorded.")
		return
	}
	wctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), formationWorkTimeout)
	defer cancel()
	if err := store.FinishFormationWithoutCommit(wctx, dbPath, ref, attempt, blob); err != nil && !errors.Is(err, agentstore.ErrFormationFenced) {
		glog.Errorf("formation: finish %s: %v", ref.FormationID(), err)
	}
}

// settle records a failed attempt: requeued when another attempt could succeed,
// failed when none could.
func (s *memoryService) settle(err error, attempt int64, fail func(string, string), requeue func(time.Duration)) {
	reason, message := failureOf(err)
	switch {
	case reason == ReasonFormationInProgress:
		// The enterprise has as many formations in flight as its plan allows. Not
		// this formation's failure, so not counted against its attempts.
		requeue(formationRetryDelay)
	case retryable(err) && attempt < formationMaxAttempts:
		requeue(formationRequeueDelay)
	default:
		fail(reason, message)
	}
}

// retryable reports whether another attempt could succeed where this one failed:
// a slow or interrupted model, or a conflicting write.
func retryable(err error) bool {
	switch status.Code(err) {
	case codes.DeadlineExceeded, codes.Aborted, codes.Unavailable:
		return true
	}
	return false
}

// failureOf extracts the machine-readable reason and the message a failed
// formation is recorded with: the ErrorInfo reason a formation's refusal already
// carries, or its status code when it carries none.
func failureOf(err error) (reason, message string) {
	st := status.Convert(err)
	for _, d := range st.Details() {
		if info, ok := d.(*errdetails.ErrorInfo); ok && info.GetReason() != "" {
			return info.GetReason(), st.Message()
		}
	}
	return st.Code().String(), st.Message()
}

// formRequestOf is the FormMemory request a submission stands for. The two carry
// the same fields, so a submitted formation is fingerprinted, keyed and formed
// exactly as the awaited one would be.
func formRequestOf(in *agentpb.SubmitFormationRequest) *agentpb.FormMemoryRequest {
	return &agentpb.FormMemoryRequest{
		ScopeId:      in.GetScopeId(),
		Turns:        in.GetTurns(),
		FormationKey: in.GetFormationKey(),
		ObservedAt:   in.GetObservedAt(),
	}
}

func principalOf(id *authctx.Identity) agentstore.FormationPrincipal {
	if id.ViaAPIKey {
		return agentstore.FormationPrincipal{Kind: agentstore.CallerKindAPIKey, ID: id.UserID, APIKeyID: id.APIKeyID}
	}
	return agentstore.FormationPrincipal{Kind: agentstore.CallerKindUser, ID: id.UserID}
}

var formationStates = map[agentstore.FormationState]agentpb.FormationState{
	agentstore.FormationAccepted: agentpb.FormationState_FORMATION_STATE_ACCEPTED,
	agentstore.FormationRunning:  agentpb.FormationState_FORMATION_STATE_RUNNING,
	agentstore.FormationFinished: agentpb.FormationState_FORMATION_STATE_FINISHED,
	agentstore.FormationFailed:   agentpb.FormationState_FORMATION_STATE_FAILED,
}

// formationOf renders a stored formation for the wire.
func formationOf(f *agentstore.Formation) (*agentpb.Formation, error) {
	out := &agentpb.Formation{
		FormationId:    f.Ref.FormationID(),
		ScopeId:        f.Ref.ScopeID(),
		State:          formationStates[f.State],
		FailureReason:  f.FailureReason,
		FailureMessage: f.FailureMessage,
		AcceptedAt:     timestamppb.New(f.AcceptedAt),
	}
	if !f.FinishedAt.IsZero() {
		out.FinishedAt = timestamppb.New(f.FinishedAt)
	}
	if f.State == agentstore.FormationFinished {
		r, err := cognition.DecodeReceipt(f.Receipt, f.CommittedAt)
		if err != nil {
			glog.Errorf("formation: stored receipt for %s is unreadable: %v", f.Ref.FormationID(), err)
			return nil, status.Error(codes.Internal, "The stored formation receipt could not be read.")
		}
		// A formation that wrote nothing has no commit: its receipt says so by
		// carrying no commit timestamp, exactly as FormMemory's would.
		if f.CommittedAt.IsZero() {
			r.CommitTimestamp = nil
		}
		out.Receipt = r
	}
	return out, nil
}
