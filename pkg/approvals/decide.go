package approvals

import (
	"context"
	"fmt"
	"strings"
	"time"

	"cloud.google.com/go/spanner"
	"github.com/alphauslabs/jennah/pkg/token"
	"github.com/golang/glog"
	"google.golang.org/api/iterator"
)

// ResolveToken resolves a presented capability token to the approval and approver
// it was minted for.
//
// IT CONFIRMS A NEGATIVE BEFORE REPORTING ONE. The first read may be served at
// bounded staleness by a caller-local replica; if it finds nothing, the absence is
// re-read authoritatively before the link is called unusable. This is the
// stale-negative doctrine in its unauthenticated form, and the asymmetry is the
// whole point: the presenter holds no other credential, so a wrongly-refused link
// is an unrecoverable dead end — and the approval it guards then expires fail-closed
// on that false negative. A stale HIT costs nothing, because the decision
// transaction re-reads everything anyway.
//
// It returns ErrTokenUnusable for every failure — unknown, expired, spent,
// cancelled, decided — because distinguishing them lets a caller probe which
// tokens exist.
func (s *Store) ResolveToken(ctx context.Context, raw string) (*TokenRef, error) {
	hash := token.HashApprovalToken(raw)

	ref, found, err := s.readTokenRef(ctx, readWeak, hash)
	if err != nil {
		return nil, err
	}
	if !found && !s.strongByDefault() {
		// The miss might be staleness rather than absence. One authoritative read
		// settles it, and only then may the link be refused.
		ref, found, err = s.readTokenRef(ctx, readStrong, hash)
		if err != nil {
			return nil, err
		}
	}
	if !found {
		return nil, ErrTokenUnusable
	}
	// A token past its own expiry is refused without a second read. This is a cheap
	// pre-check, not the authority: the decision transaction re-evaluates expiry
	// against the parent approval, which is the row that actually governs.
	if !ref.ExpiresAt.IsZero() && !s.clock().Before(ref.ExpiresAt) {
		return nil, ErrTokenUnusable
	}
	return ref, nil
}

func (s *Store) readTokenRef(ctx context.Context, m readMode, hash string) (*TokenRef, bool, error) {
	start := time.Now()
	txn := s.tokenRead(m)
	defer txn.Close()

	iter := txn.Query(ctx, spanner.Statement{
		SQL: `SELECT EnterpriseId, ApprovalId, ApproverId, ExpiresAt FROM ApprovalTokens
		      WHERE TokenHash = @hash`,
		Params: map[string]any{"hash": hash},
	})
	defer iter.Stop()

	row, err := iter.Next()
	if err == iterator.Done {
		glog.Infof("[spanner] ApprovalTokens.get mode=%s latency=%v found=false", m, time.Since(start))
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	var (
		ref       TokenRef
		expiresAt spanner.NullTime
	)
	if err := row.Columns(&ref.EnterpriseID, &ref.ApprovalID, &ref.ApproverID, &expiresAt); err != nil {
		return nil, false, err
	}
	ref.ExpiresAt = nullTime(expiresAt)
	glog.Infof("[spanner] ApprovalTokens.get mode=%s latency=%v found=true", m, time.Since(start))
	return &ref, true, nil
}

// DescribeResult is the read-only render of one approval to a token holder.
type DescribeResult struct {
	Approval *Approval
	Approver *Approver
	// EffectiveStatus applies expiry as of the read.
	EffectiveStatus string
	// Decidable is true when this approver may still spend this token: the approval
	// is pending, the deadline has not passed, this approver has not decided, and
	// the approval accepts the capability path.
	Decidable bool
}

// DescribeByToken renders one approval to the holder of its token.
//
// STRICTLY READ-ONLY, and that is a security requirement rather than a nicety: mail
// scanners, corporate link-rewriting proxies, and client prefetchers fetch every URL
// in a message, so nothing reachable by a fetch may record a decision or spend a
// token. Calling this a hundred times changes nothing.
func (s *Store) DescribeByToken(ctx context.Context, rawToken string) (*DescribeResult, error) {
	ref, err := s.ResolveToken(ctx, rawToken)
	if err != nil {
		return nil, err
	}

	// One statement on a single-use strong read, as Get (batch-approval-reads).
	a, decisions, err := getWithChildren(ctx, s.sc.Single(), ref.EnterpriseID, ref.ApprovalID)
	if err != nil {
		return nil, err
	}
	if a == nil {
		return nil, ErrTokenUnusable
	}
	a.Answer = answerFrom(a, decisions)

	var me *Approver
	for _, ap := range a.Approvers {
		if ap.ApproverID == ref.ApproverID {
			me = ap
			break
		}
	}
	if me == nil {
		return nil, ErrTokenUnusable
	}

	eff := a.EffectiveStatus(s.clock())
	return &DescribeResult{
		Approval:        a,
		Approver:        me,
		EffectiveStatus: eff,
		// A token on an approval that refuses the capability path is NOT decidable,
		// but the request still renders: showing the approver what they are being
		// asked is the point, and the caller directs them to sign in.
		Decidable: eff == StatusPending && !me.Decided() && !a.RequireAuthenticatedDecider,
	}, nil
}

// DecideInput is one submitted decision.
type DecideInput struct {
	// Exactly one origin. RawToken is the capability path; ActorUserID with
	// EnterpriseID/ApprovalID is the authenticated-approver path.
	RawToken string

	EnterpriseID string
	ApprovalID   string
	ActorUserID  string

	Decision string
	// Answer is required with DecisionAnswer and refused with any other value.
	// Only ChoiceIDs and Text are read; labels come from the stored question.
	Answer     *Answer
	Comment    string
	SeenDigest string
	SourceIP   string
	UserAgent  string
}

// DecideResult reports the approval's state after a decision was recorded.
type DecideResult struct {
	Approval *Approval
	Decision *Decision
	// Status after this decision. Under ALL with approvals still outstanding this
	// is still PENDING: the decision was recorded and the request has not resolved.
	Status string
	// Terminal is true when THIS decision resolved the approval.
	Terminal bool
}

// Decide records one decision in a single serializable transaction.
//
// THE ORDER OF THE STEPS IS THE CORRECTNESS ARGUMENT:
//
//	resolve the origin to an approver row
//	re-read the parent approval's status      (terminal is terminal)
//	re-evaluate expiry against this txn's read (fail closed, no sweep required)
//	check the origin's authority               (four-eyes, authenticated-decider)
//	check the value belongs to the kind         (and an answer fits the question)
//	insert the decision row                     (append-only audit)
//	COUNT the resolving decisions, including this one
//	compare that count against the STORED threshold
//	conditionally write the terminal status
//	mark the token spent
//
// Spanner's serializability gives the single-writer property with no lease and no
// lock: two approvers submitting opposing decisions at the same instant cannot both
// commit, so exactly one outcome is recorded and the other caller is told the
// approval is already decided. The quorum count reads the decision children inside
// the same transaction, so ALL cannot be satisfied twice and a veto cannot lose a
// race with a final approval.
func (s *Store) Decide(ctx context.Context, in DecideInput) (*DecideResult, error) {
	switch in.Decision {
	case DecisionApprove, DecisionReject, DecisionAnswer:
	default:
		return nil, fmt.Errorf("approvals: unrecognized decision %q", in.Decision)
	}
	if in.Answer != nil && in.Decision != DecisionAnswer {
		return nil, invalidRequest("an answer is accepted only with an ANSWER decision")
	}
	if in.RawToken == "" && (in.ActorUserID == "" || in.ApprovalID == "" || in.EnterpriseID == "") {
		return nil, fmt.Errorf("approvals: a decision needs either a capability token or an authenticated approver")
	}

	// The token resolves OUTSIDE the transaction so its confirm-the-negative read
	// is not repeated on every transaction retry. It grants nothing on its own —
	// everything it names is re-read inside.
	var tokenRef *TokenRef
	if in.RawToken != "" {
		ref, err := s.ResolveToken(ctx, in.RawToken)
		if err != nil {
			return nil, err
		}
		if in.ApprovalID != "" && in.ApprovalID != ref.ApprovalID {
			// The token's authority is bound to the approval it was minted for.
			// Presenting it against a different one is refused rather than silently
			// resolved to the token's own approval.
			return nil, ErrTokenUnusable
		}
		tokenRef = ref
		in.EnterpriseID, in.ApprovalID = ref.EnterpriseID, ref.ApprovalID
	}

	now := s.clock()
	var (
		out      Approval
		recorded Decision
		terminal bool
		status   string
	)
	commitTS, err := s.sc.ReadWriteTransaction(ctx, func(ctx context.Context, txn *spanner.ReadWriteTransaction) error {
		out, recorded, terminal, status = Approval{}, Decision{}, false, ""

		a, err := readApproval(ctx, txn, in.EnterpriseID, in.ApprovalID)
		if err != nil {
			return err
		}
		if a == nil {
			if tokenRef != nil {
				return ErrTokenUnusable
			}
			return ErrNotFound
		}

		// A stored rule this build does not recognize is UNRESOLVABLE. Not treated
		// as ANY_ONE, not treated as ALL, not inferred by exclusion — refused. In a
		// rolling fleet an older node reads approvals written by a newer one, and a
		// node that guesses records a decision nobody authorized.
		if !ValidQuorum(a.Quorum) {
			return fmt.Errorf("%w: stored rule %q", ErrInvalidQuorum, a.Quorum)
		}
		// The kind and rule are resolved as a PAIR. A question stored under an
		// approval's rule, an approval under the question rule, a kind this build
		// does not know, or a question whose choices cannot be read: each is
		// unresolvable, and refused before anything is written.
		resolving, resolvedStatus, kindOK := resolvingDecision(a.Kind)
		if !kindOK || !ValidKindRule(a.Kind, a.Quorum) || (a.Kind == KindQuestion && a.Question == nil) {
			return fmt.Errorf("%w: kind %q, rule %q", ErrKindRuleMismatch, a.Kind, a.Quorum)
		}

		// Terminal is terminal — including expiry, evaluated against this
		// transaction's own read rather than against whatever a sweep has managed
		// to materialize.
		eff := a.EffectiveStatus(now)
		if eff != StatusPending {
			if tokenRef != nil && (eff == StatusExpired || eff == StatusRejected) && a.DecidedAt.IsZero() {
				// Expired undecided: the link is dead, and saying so as "unusable"
				// keeps the token surface uniform.
				return ErrTokenUnusable
			}
			return ErrAlreadyDecided
		}

		approvers, err := readApprovers(ctx, txn, in.EnterpriseID, in.ApprovalID)
		if err != nil {
			return err
		}

		me, err := resolveDecider(a, approvers, tokenRef, in.ActorUserID)
		if err != nil {
			return err
		}
		if me.Decided() {
			return ErrAlreadyDecided
		}

		// The four-eyes rule, checked at decision time as well as at creation:
		// creation refuses an approval nobody can decide, and this refuses the one
		// person who may not.
		if a.RequireDistinctApprover && a.CreatedByUserID != "" {
			decider := in.ActorUserID
			if decider == "" {
				decider = me.UserID
			}
			if decider != "" && decider == a.CreatedByUserID {
				return ErrDistinctApproverRequired
			}
		}

		// The value must belong to the kind, and an answer must fit the STORED
		// question. Both refuse before anything is buffered, so the token stays
		// spendable and the status unchanged.
		if !decisionAllowed(a.Kind, in.Decision) {
			return invalidRequest("a %s does not accept the decision %s", strings.ToLower(a.Kind), in.Decision)
		}
		var (
			answer     *Answer
			answerJSON any = spanner.NullString{}
		)
		if in.Decision == DecisionAnswer {
			if answer, err = validateAnswer(a.Question, in.Answer); err != nil {
				return err
			}
			if answerJSON, err = encodeJSON(answer); err != nil {
				return err
			}
			answer.ApproverID = me.ApproverID
		}

		decisionID := newID()
		ms := []*spanner.Mutation{
			spanner.InsertMap("ApprovalDecisions", map[string]any{
				"EnterpriseId": in.EnterpriseID,
				"ApprovalId":   in.ApprovalID,
				"DecisionId":   decisionID,
				"ApproverId":   me.ApproverID,
				"Decision":     in.Decision,
				"Comment":      stringParam(in.Comment),
				"DecidedAt":    spanner.CommitTimestamp,
				"ActorUserId":  stringParam(in.ActorUserID),
				"ViaToken":     tokenRef != nil,
				"SourceIp":     stringParam(in.SourceIP),
				"UserAgent":    stringParam(in.UserAgent),
				"SeenDigest":   stringParam(in.SeenDigest),
				"AnswerJson":   answerJSON,
			}),
			// Spending the token and recording the decision are the SAME write, so
			// there is no state where one happened and not the other.
			spanner.UpdateMap("ApprovalApprovers", map[string]any{
				"EnterpriseId": in.EnterpriseID,
				"ApprovalId":   in.ApprovalID,
				"ApproverId":   me.ApproverID,
				"TokenSpentAt": spanner.CommitTimestamp,
				// Nothing more is owed to this approver.
				"DeliverAfter": spanner.NullTime{},
			}),
		}

		// Count the resolving decisions ALREADY recorded (approvals for an
		// approval, answers for a question), then add this one if it is one.
		// Counting the rows rather than trusting a counter is what keeps the column
		// from ever becoming a second authority.
		priorApprovals, err := countDecisions(ctx, txn, in.EnterpriseID, in.ApprovalID, resolving)
		if err != nil {
			return err
		}
		recordedApprovals := priorApprovals
		if in.Decision == resolving {
			recordedApprovals++
		}

		newStatus := StatusPending
		switch {
		case in.Decision == DecisionReject:
			// THE VETO, expressed without reference to any rule's counting. One
			// refusal ends the request however many approvals preceded it, and a
			// rule added later inherits this unchanged because it never asks the
			// rule anything.
			newStatus = StatusRejected
		case recordedApprovals >= a.RequiredApprovals:
			// Resolution is a COUNT COMPARISON against the stored threshold. The
			// accepted rules of one kind are indistinguishable here, which is
			// precisely why N-of-M is a new input rather than a migration. The
			// terminal status comes from the kind, never from the rule name.
			newStatus = resolvedStatus
		}

		update := map[string]any{
			"EnterpriseId":      in.EnterpriseID,
			"ApprovalId":        in.ApprovalID,
			"ApprovalsRecorded": recordedApprovals,
		}
		if newStatus != StatusPending {
			update["Status"] = newStatus
			update["DecidedAt"] = spanner.CommitTimestamp
			// Terminal: the expiry sweep owes this approval nothing now.
			update["ExpirySweepAt"] = spanner.NullTime{}
			terminal = true
		}
		ms = append(ms, spanner.UpdateMap("Approvals", update))

		a.ApprovalsRecorded = recordedApprovals
		a.Status = newStatus
		a.Approvers = approvers
		out, status = *a, newStatus
		recorded = Decision{
			DecisionID:  decisionID,
			ApproverID:  me.ApproverID,
			Decision:    in.Decision,
			Comment:     in.Comment,
			ActorUserID: in.ActorUserID,
			ViaToken:    tokenRef != nil,
			SourceIP:    in.SourceIP,
			UserAgent:   in.UserAgent,
			SeenDigest:  in.SeenDigest,
			Answer:      answer,
		}
		if newStatus == StatusAnswered {
			out.Answer = answer
		}
		return txn.BufferWrite(ms)
	})
	if err != nil {
		return nil, err
	}
	// The decision's instant is the commit, which only exists now. Without this
	// the result would carry the pre-write row's empty DecidedAt.
	recorded.DecidedAt = commitTS
	if terminal {
		out.DecidedAt = commitTS
	}
	if recorded.Answer != nil {
		recorded.Answer.AnsweredAt = commitTS
	}
	glog.Infof("[spanner] Approvals.Decide ent=%s id=%s decision=%s via_token=%t -> status=%s recorded=%d/%d",
		in.EnterpriseID, in.ApprovalID, in.Decision, tokenRef != nil, status, out.ApprovalsRecorded, out.RequiredApprovals)
	return &DecideResult{Approval: &out, Decision: &recorded, Status: status, Terminal: terminal}, nil
}

// resolveDecider picks the approver row a decision is being rendered against, and
// refuses an origin that has no authority.
//
// Exactly two origins are accepted, and neither is a permission: authority to
// decide is CAPABILITY-based — holding the emailed token, or being a listed
// approver — which is why the permission catalog has no decide action at all.
func resolveDecider(a *Approval, approvers []*Approver, ref *TokenRef, actorUserID string) (*Approver, error) {
	if ref != nil {
		if a.RequireAuthenticatedDecider {
			// A capability link is exactly as strong as the approver's mailbox, and
			// this approval said that is not acceptable proof.
			return nil, ErrAuthenticatedDeciderRequired
		}
		for _, ap := range approvers {
			if ap.ApproverID == ref.ApproverID {
				return ap, nil
			}
		}
		return nil, ErrTokenUnusable
	}
	for _, ap := range approvers {
		if ap.UserID != "" && ap.UserID == actorUserID {
			return ap, nil
		}
	}
	// An authenticated human who is not a listed approver is refused, enterprise
	// admin or not: being able to administer an enterprise is not being the person
	// its approval was addressed to.
	return nil, ErrNotAnApprover
}

// Cancel withdraws a pending approval.
//
// Every outstanding token becomes unspendable through the SAME status check the
// decision path already performs — there is no separate revocation to write and
// therefore no way for the two to disagree. Cancelling an already-terminal approval
// is refused rather than silently accepted: the caller asked to stop something that
// had already happened and needs to know which.
//
// The result is the whole approval as Get returns it, approvers included, so the
// caller can show who was asked and what each was sent.
func (s *Store) Cancel(ctx context.Context, enterpriseID, approvalID string) (*Approval, error) {
	now := s.clock()
	var out Approval
	ts, err := s.sc.ReadWriteTransaction(ctx, func(ctx context.Context, txn *spanner.ReadWriteTransaction) error {
		out = Approval{}
		a, err := readApproval(ctx, txn, enterpriseID, approvalID)
		if err != nil {
			return err
		}
		if a == nil {
			return ErrNotFound
		}
		if a.EffectiveStatus(now) != StatusPending {
			return ErrNotPending
		}
		approvers, err := readApprovers(ctx, txn, enterpriseID, approvalID)
		if err != nil {
			return err
		}
		a.Approvers = approvers
		a.Status = StatusCancelled
		out = *a
		return txn.BufferWrite([]*spanner.Mutation{
			spanner.UpdateMap("Approvals", map[string]any{
				"EnterpriseId": enterpriseID,
				"ApprovalId":   approvalID,
				"Status":       StatusCancelled,
				"DecidedAt":    spanner.CommitTimestamp,
				// Terminal: nothing is owed to the expiry sweep.
				"ExpirySweepAt": spanner.NullTime{},
			}),
		})
	})
	if err != nil {
		return nil, err
	}
	// DecidedAt is the commit timestamp the write recorded.
	out.DecidedAt = ts
	glog.Infof("[spanner] Approvals.Cancel ent=%s id=%s", enterpriseID, approvalID)
	return &out, nil
}
