package postgres

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/alphauslabs/jennah/pkg/approvals"
	"github.com/alphauslabs/jennah/pkg/token"
	"github.com/golang/glog"
	"github.com/jackc/pgx/v5"
)

// Create records an approval, its approver outbox rows, its capability token
// hashes (unless authenticated deciders are required), and its initial send
// rows in a single ACID transaction.
func (s *Store) Create(ctx context.Context, in approvals.CreateInput) (*approvals.CreateResult, error) {
	if err := approvals.ValidateCreateInput(&in); err != nil {
		return nil, err
	}
	required, ok := approvals.RequiredFor(in.Quorum, len(in.Approvers))
	if !ok {
		return nil, approvals.ErrInvalidQuorum
	}
	if in.RequiredApprovals != 0 && in.RequiredApprovals != required {
		return nil, fmt.Errorf("%w: rule %s over %d approver(s) requires %d, caller asked for %d",
			approvals.ErrThresholdMismatch, in.Quorum, len(in.Approvers), required, in.RequiredApprovals)
	}

	now := s.clock().UTC().Truncate(time.Microsecond)
	expiresAt := now.Add(in.TTL).Truncate(time.Microsecond)
	digest := approvals.ComputeContentDigest(&in, required, in.TTL)

	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	// 1. Check idempotency key.
	prior, err := readApprovalByRequestKey(ctx, tx, in.EnterpriseID, in.AgentID, in.RequestKey)
	if err != nil {
		return nil, err
	}
	if prior != nil {
		if prior.ContentDigest != digest {
			return nil, approvals.ErrRequestKeyConflict
		}
		aps, err := readApprovers(ctx, tx, in.EnterpriseID, prior.ApprovalID)
		if err != nil {
			return nil, err
		}
		prior.Approvers = aps
		if err := tx.Commit(ctx); err != nil {
			return nil, err
		}
		return &approvals.CreateResult{Approval: prior, AlreadyExisted: true}, nil
	}

	// 2. Resolve approvers against enterprise memberships and allowlist.
	resolved, err := resolveApprovers(ctx, tx, in.EnterpriseID, in.Approvers)
	if err != nil {
		return nil, err
	}

	// 3. Ensure the approval is decidable.
	if err := approvals.CheckDecidableApprovers(&in, resolved, required); err != nil {
		return nil, err
	}

	approvalID := newID()
	var questionJSON any
	if in.Kind == approvals.KindQuestion {
		b, err := json.Marshal(in.Question)
		if err != nil {
			return nil, err
		}
		questionJSON = string(b)
	}

	var createdAt time.Time
	err = tx.QueryRow(ctx,
		`INSERT INTO approvals (
			enterprise_id, approval_id, agent_id, request_key, content_digest,
			title, summary, payload_json, quorum, required_approvals, approvals_recorded,
			require_distinct_approver, require_authenticated_decider, record_to_memory,
			status, created_by_user_id, created_by_key_id, created_at, expires_at,
			on_expire, expiry_sweep_at, notify_run_id, notify_signal_name, kind, question_json
		) VALUES (
			$1, $2, $3, $4, $5,
			$6, $7, $8, $9, $10, 0,
			$11, $12, $13,
			$14, $15, $16, now(), $17,
			$18, $19, $20, $21, $22, $23
		) RETURNING created_at`,
		in.EnterpriseID, approvalID, nullStrParam(in.AgentID), in.RequestKey, digest,
		in.Title, in.Summary, in.PayloadJSON, in.Quorum, required,
		in.RequireDistinctApprover, in.RequireAuthenticatedDecider, in.RecordToMemory,
		approvals.StatusPending, nullStrParam(in.CreatedByUserID), nullStrParam(in.CreatedByKeyID), expiresAt,
		in.OnExpire, expiresAt, nullStrParam(in.NotifyRunID), nullStrParam(in.NotifySignalName), in.Kind, questionJSON,
	).Scan(&createdAt)
	if err != nil {
		if isUniqueViolation(err) {
			_ = tx.Rollback(ctx)
			return s.resolveReplay(ctx, in, digest)
		}
		return nil, err
	}

	// Written only when set, so a gateway that is off never needs the column.
	if in.GatewayActionDigest != "" {
		if _, err := tx.Exec(ctx,
			`UPDATE approvals SET gateway_action_digest = $3 WHERE enterprise_id = $1 AND approval_id = $2`,
			in.EnterpriseID, approvalID, in.GatewayActionDigest,
		); err != nil {
			return nil, err
		}
	}

	deliverAfter := approvals.DeliveryClaimUntil(now)
	if in.RequireAuthenticatedDecider {
		deliverAfter = now.Truncate(time.Microsecond)
	}

	out := &approvals.Approval{
		EnterpriseID:                in.EnterpriseID,
		ApprovalID:                  approvalID,
		AgentID:                     in.AgentID,
		RequestKey:                  in.RequestKey,
		ContentDigest:               digest,
		Kind:                        in.Kind,
		Question:                    in.Question,
		Title:                       in.Title,
		Summary:                     in.Summary,
		PayloadJSON:                 in.PayloadJSON,
		Quorum:                      in.Quorum,
		RequiredApprovals:           required,
		RequireDistinctApprover:     in.RequireDistinctApprover,
		RequireAuthenticatedDecider: in.RequireAuthenticatedDecider,
		RecordToMemory:              in.RecordToMemory,
		Status:                      approvals.StatusPending,
		CreatedByUserID:             in.CreatedByUserID,
		CreatedByKeyID:              in.CreatedByKeyID,
		CreatedAt:                   createdAt,
		ExpiresAt:                   expiresAt,
		OnExpire:                    in.OnExpire,
		NotifyRunID:                 in.NotifyRunID,
		NotifySignalName:            in.NotifySignalName,
	}

	var tokens []approvals.MintedToken
	for _, r := range resolved {
		approverID := newID()
		if _, err := tx.Exec(ctx,
			`INSERT INTO approval_approvers (
				enterprise_id, approval_id, approver_id, email, user_id, is_external,
				channel, delivery_state, delivery_attempts, deliver_after, created_at
			) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, 0, $9, now())`,
			in.EnterpriseID, approvalID, approverID, r.Email, nullStrParam(r.UserID), r.External,
			r.Channel, approvals.DeliveryPending, deliverAfter,
		); err != nil {
			return nil, err
		}

		if !in.RequireAuthenticatedDecider {
			raw, hash, err := token.NewApprovalToken()
			if err != nil {
				return nil, err
			}
			if _, err := tx.Exec(ctx,
				`INSERT INTO approval_tokens (
					token_hash, enterprise_id, approval_id, approver_id, expires_at, created_at
				) VALUES ($1, $2, $3, $4, $5, now())`,
				hash, in.EnterpriseID, approvalID, approverID, expiresAt,
			); err != nil {
				return nil, err
			}
			tokens = append(tokens, approvals.MintedToken{
				ApproverID: approverID,
				Email:      r.Email,
				Raw:        raw,
			})
		}

		if _, err := tx.Exec(ctx,
			`INSERT INTO approval_sends (enterprise_id, sent_at, approval_id, approver_id, attempt)
			 VALUES ($1, now(), $2, $3, 0)`,
			in.EnterpriseID, approvalID, approverID,
		); err != nil {
			return nil, err
		}

		out.Approvers = append(out.Approvers, &approvals.Approver{
			ApproverID:    approverID,
			Email:         r.Email,
			UserID:        r.UserID,
			IsExternal:    r.External,
			Channel:       r.Channel,
			DeliveryState: approvals.DeliveryPending,
			DeliverAfter:  deliverAfter,
		})
	}

	if err := tx.Commit(ctx); err != nil {
		if isUniqueViolation(err) {
			return s.resolveReplay(ctx, in, digest)
		}
		return nil, err
	}
	return &approvals.CreateResult{Approval: out, Tokens: tokens}, nil
}

func (s *Store) resolveReplay(ctx context.Context, in approvals.CreateInput, digest string) (*approvals.CreateResult, error) {
	tx, err := s.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	prior, err := readApprovalByRequestKey(ctx, tx, in.EnterpriseID, in.AgentID, in.RequestKey)
	if err != nil {
		return nil, err
	}
	if prior == nil {
		return nil, fmt.Errorf("approvals: create conflicted but no approval holds request key %q", in.RequestKey)
	}
	if prior.ContentDigest != digest {
		return nil, approvals.ErrRequestKeyConflict
	}
	aps, err := readApprovers(ctx, tx, in.EnterpriseID, prior.ApprovalID)
	if err != nil {
		return nil, err
	}
	prior.Approvers = aps
	return &approvals.CreateResult{Approval: prior, AlreadyExisted: true}, nil
}

// ResolveToken resolves a raw capability token to its pointer row.
func (s *Store) ResolveToken(ctx context.Context, raw string) (*approvals.TokenRef, error) {
	hash := token.HashApprovalToken(raw)
	var ref approvals.TokenRef
	err := s.pool.QueryRow(ctx,
		`SELECT enterprise_id, approval_id, approver_id, expires_at
		 FROM approval_tokens
		 WHERE token_hash = $1`,
		hash,
	).Scan(&ref.EnterpriseID, &ref.ApprovalID, &ref.ApproverID, &ref.ExpiresAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, approvals.ErrTokenUnusable
	}
	if err != nil {
		return nil, err
	}
	if !ref.ExpiresAt.IsZero() && !s.clock().Before(ref.ExpiresAt) {
		return nil, approvals.ErrTokenUnusable
	}
	return &ref, nil
}

// DescribeByToken renders an approval to a token holder without mutating state.
func (s *Store) DescribeByToken(ctx context.Context, rawToken string) (*approvals.DescribeResult, error) {
	ref, err := s.ResolveToken(ctx, rawToken)
	if err != nil {
		return nil, err
	}
	tx, err := s.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	a, decisions, err := getWithChildren(ctx, tx, ref.EnterpriseID, ref.ApprovalID)
	if err != nil {
		return nil, err
	}
	if a == nil {
		return nil, approvals.ErrTokenUnusable
	}
	a.Answer = approvals.AnswerFromDecisions(a, decisions)

	var me *approvals.Approver
	for _, ap := range a.Approvers {
		if ap.ApproverID == ref.ApproverID {
			me = ap
			break
		}
	}
	if me == nil {
		return nil, approvals.ErrTokenUnusable
	}

	eff := a.EffectiveStatus(s.clock())
	return &approvals.DescribeResult{
		Approval:        a,
		Approver:        me,
		EffectiveStatus: eff,
		Decidable:       eff == approvals.StatusPending && !me.Decided() && !a.RequireAuthenticatedDecider,
	}, nil
}

// Decide records a single human decision, locking the parent approval row so
// concurrent decisions, cancellations, and expiries serialize cleanly.
func (s *Store) Decide(ctx context.Context, in approvals.DecideInput) (*approvals.DecideResult, error) {
	switch in.Decision {
	case approvals.DecisionApprove, approvals.DecisionReject, approvals.DecisionAnswer:
	default:
		return nil, fmt.Errorf("approvals: unrecognized decision %q", in.Decision)
	}
	if in.Answer != nil && in.Decision != approvals.DecisionAnswer {
		return nil, approvals.NewInvalidRequestError("an answer is accepted only with an ANSWER decision")
	}
	if in.RawToken == "" && (in.ActorUserID == "" || in.ApprovalID == "" || in.EnterpriseID == "") {
		return nil, fmt.Errorf("approvals: a decision needs either a capability token or an authenticated approver")
	}

	var tokenRef *approvals.TokenRef
	if in.RawToken != "" {
		ref, err := s.ResolveToken(ctx, in.RawToken)
		if err != nil {
			return nil, err
		}
		if in.ApprovalID != "" && in.ApprovalID != ref.ApprovalID {
			return nil, approvals.ErrTokenUnusable
		}
		tokenRef = ref
		in.EnterpriseID, in.ApprovalID = ref.EnterpriseID, ref.ApprovalID
	}

	now := s.clock()
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	// Lock the parent approval row to serialize concurrent decisions and cancels.
	a, err := readApprovalForUpdate(ctx, tx, in.EnterpriseID, in.ApprovalID)
	if err != nil {
		return nil, err
	}
	if a == nil {
		if tokenRef != nil {
			return nil, approvals.ErrTokenUnusable
		}
		return nil, approvals.ErrNotFound
	}

	if !approvals.ValidQuorum(a.Quorum) {
		return nil, fmt.Errorf("%w: stored rule %q", approvals.ErrInvalidQuorum, a.Quorum)
	}
	resolving, resolvedStatus, kindOK := approvals.ResolvingDecisionForKind(a.Kind)
	if !kindOK || !approvals.ValidKindRule(a.Kind, a.Quorum) || (a.Kind == approvals.KindQuestion && a.Question == nil) {
		return nil, fmt.Errorf("%w: kind %q, rule %q", approvals.ErrKindRuleMismatch, a.Kind, a.Quorum)
	}

	eff := a.EffectiveStatus(now)
	if eff != approvals.StatusPending {
		if tokenRef != nil && (eff == approvals.StatusExpired || eff == approvals.StatusRejected) && a.DecidedAt.IsZero() {
			return nil, approvals.ErrTokenUnusable
		}
		return nil, approvals.ErrAlreadyDecided
	}

	aps, err := readApprovers(ctx, tx, in.EnterpriseID, in.ApprovalID)
	if err != nil {
		return nil, err
	}

	me, err := approvals.ResolveDeciderApprover(a, aps, tokenRef, in.ActorUserID)
	if err != nil {
		return nil, err
	}
	if me.Decided() {
		return nil, approvals.ErrAlreadyDecided
	}

	if a.RequireDistinctApprover && a.CreatedByUserID != "" {
		decider := in.ActorUserID
		if decider == "" {
			decider = me.UserID
		}
		if decider != "" && decider == a.CreatedByUserID {
			return nil, approvals.ErrDistinctApproverRequired
		}
	}

	if !approvals.DecisionAllowedForKind(a.Kind, in.Decision) {
		return nil, approvals.NewInvalidRequestError("a %s does not accept the decision %s", strings.ToLower(a.Kind), in.Decision)
	}

	var (
		answer     *approvals.Answer
		answerJSON any
	)
	if in.Decision == approvals.DecisionAnswer {
		if answer, err = approvals.ValidateQuestionAnswer(a.Question, in.Answer); err != nil {
			return nil, err
		}
		b, err := json.Marshal(answer)
		if err != nil {
			return nil, err
		}
		answerJSON = string(b)
		answer.ApproverID = me.ApproverID
	}

	decisionID := newID()
	var decidedAt time.Time
	if err := tx.QueryRow(ctx,
		`INSERT INTO approval_decisions (
			enterprise_id, approval_id, decision_id, approver_id, decision, comment,
			decided_at, actor_user_id, via_token, source_ip, user_agent, seen_digest, answer_json
		) VALUES ($1, $2, $3, $4, $5, $6, now(), $7, $8, $9, $10, $11, $12)
		RETURNING decided_at`,
		in.EnterpriseID, in.ApprovalID, decisionID, me.ApproverID, in.Decision, nullStrParam(in.Comment),
		nullStrParam(in.ActorUserID), tokenRef != nil, nullStrParam(in.SourceIP),
		nullStrParam(in.UserAgent), nullStrParam(in.SeenDigest), answerJSON,
	).Scan(&decidedAt); err != nil {
		return nil, err
	}

	if _, err := tx.Exec(ctx,
		`UPDATE approval_approvers
		 SET token_spent_at = $4, deliver_after = NULL
		 WHERE enterprise_id = $1 AND approval_id = $2 AND approver_id = $3`,
		in.EnterpriseID, in.ApprovalID, me.ApproverID, decidedAt,
	); err != nil {
		return nil, err
	}
	me.TokenSpentAt = decidedAt
	me.DeliverAfter = time.Time{}

	// Count all resolving decisions including the one just inserted.
	var recordedApprovals int64
	if err := tx.QueryRow(ctx,
		`SELECT COUNT(*) FROM approval_decisions
		 WHERE enterprise_id = $1 AND approval_id = $2 AND decision = $3`,
		in.EnterpriseID, in.ApprovalID, resolving,
	).Scan(&recordedApprovals); err != nil {
		return nil, err
	}

	newStatus := approvals.StatusPending
	switch {
	case in.Decision == approvals.DecisionReject:
		newStatus = approvals.StatusRejected
	case recordedApprovals >= a.RequiredApprovals:
		newStatus = resolvedStatus
	}

	terminal := newStatus != approvals.StatusPending
	if terminal {
		if _, err := tx.Exec(ctx,
			`UPDATE approvals
			 SET approvals_recorded = $3, status = $4, decided_at = $5, expiry_sweep_at = NULL
			 WHERE enterprise_id = $1 AND approval_id = $2`,
			in.EnterpriseID, in.ApprovalID, recordedApprovals, newStatus, decidedAt,
		); err != nil {
			return nil, err
		}
		a.DecidedAt = decidedAt
	} else {
		if _, err := tx.Exec(ctx,
			`UPDATE approvals
			 SET approvals_recorded = $3
			 WHERE enterprise_id = $1 AND approval_id = $2`,
			in.EnterpriseID, in.ApprovalID, recordedApprovals,
		); err != nil {
			return nil, err
		}
	}

	if err := tx.Commit(ctx); err != nil {
		return nil, err
	}

	a.ApprovalsRecorded = recordedApprovals
	a.Status = newStatus
	a.Approvers = aps
	if answer != nil {
		answer.AnsweredAt = decidedAt
	}
	if newStatus == approvals.StatusAnswered {
		a.Answer = answer
	}
	recorded := &approvals.Decision{
		DecisionID:  decisionID,
		ApproverID:  me.ApproverID,
		Decision:    in.Decision,
		Comment:     in.Comment,
		DecidedAt:   decidedAt,
		ActorUserID: in.ActorUserID,
		ViaToken:    tokenRef != nil,
		SourceIP:    in.SourceIP,
		UserAgent:   in.UserAgent,
		SeenDigest:  in.SeenDigest,
		Answer:      answer,
	}
	glog.V(1).Infof("[postgres] Approvals.Decide ent=%s id=%s decision=%s -> status=%s",
		in.EnterpriseID, in.ApprovalID, in.Decision, newStatus)
	return &approvals.DecideResult{
		Approval: a,
		Decision: recorded,
		Status:   newStatus,
		Terminal: terminal,
	}, nil
}

// Cancel transitions a pending approval to CANCELLED, refusing already-terminal
// approvals with ErrNotPending.
func (s *Store) Cancel(ctx context.Context, enterpriseID, approvalID string) (*approvals.Approval, error) {
	now := s.clock()
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	a, err := readApprovalForUpdate(ctx, tx, enterpriseID, approvalID)
	if err != nil {
		return nil, err
	}
	if a == nil {
		return nil, approvals.ErrNotFound
	}
	if a.EffectiveStatus(now) != approvals.StatusPending {
		return nil, approvals.ErrNotPending
	}
	aps, err := readApprovers(ctx, tx, enterpriseID, approvalID)
	if err != nil {
		return nil, err
	}

	var decidedAt time.Time
	if err := tx.QueryRow(ctx,
		`UPDATE approvals
		 SET status = $3, decided_at = now(), expiry_sweep_at = NULL
		 WHERE enterprise_id = $1 AND approval_id = $2
		 RETURNING decided_at`,
		enterpriseID, approvalID, approvals.StatusCancelled,
	).Scan(&decidedAt); err != nil {
		return nil, err
	}

	if err := tx.Commit(ctx); err != nil {
		return nil, err
	}
	a.Approvers = aps
	a.Status = approvals.StatusCancelled
	a.DecidedAt = decidedAt
	return a, nil
}
