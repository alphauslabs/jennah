package postgres

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"github.com/alphauslabs/jennah/pkg/approvals"
	"github.com/alphauslabs/jennah/pkg/pagetoken"
	"github.com/alphauslabs/jennah/pkg/token"
	"github.com/golang/glog"
	"github.com/jackc/pgx/v5"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

const approvalSelectColumns = `enterprise_id, approval_id, agent_id, request_key, content_digest,
	title, summary, payload_json, quorum, required_approvals, approvals_recorded,
	require_distinct_approver, require_authenticated_decider, record_to_memory,
	status, decided_at, created_by_user_id, created_by_key_id, created_at, expires_at, on_expire,
	notify_run_id, notify_signal_name, kind, question_json`

// scanApproval decodes the approvalSelectColumns at the start of a row. extra
// receives any columns selected after them, in order.
func scanApproval(row pgx.Row, extra ...any) (*approvals.Approval, error) {
	var (
		a                                    approvals.Approval
		agentID, createdByUser, createdByKey sql.NullString
		notifyRunID, notifySignal            sql.NullString
		summary, payload                     sql.NullString
		kind, questionJSON                   sql.NullString
		decidedAt, createdAt, expiresAt      sql.NullTime
	)
	dests := []any{
		&a.EnterpriseID, &a.ApprovalID, &agentID, &a.RequestKey, &a.ContentDigest,
		&a.Title, &summary, &payload, &a.Quorum, &a.RequiredApprovals, &a.ApprovalsRecorded,
		&a.RequireDistinctApprover, &a.RequireAuthenticatedDecider, &a.RecordToMemory,
		&a.Status, &decidedAt, &createdByUser, &createdByKey, &createdAt, &expiresAt, &a.OnExpire,
		&notifyRunID, &notifySignal, &kind, &questionJSON,
	}
	if err := row.Scan(append(dests, extra...)...); err != nil {
		return nil, err
	}
	a.AgentID = strVal(agentID)
	a.Summary = strVal(summary)
	a.PayloadJSON = strVal(payload)
	a.DecidedAt = timeVal(decidedAt)
	a.CreatedByUserID = strVal(createdByUser)
	a.CreatedByKeyID = strVal(createdByKey)
	a.CreatedAt = timeVal(createdAt)
	a.ExpiresAt = timeVal(expiresAt)
	a.NotifyRunID = strVal(notifyRunID)
	a.NotifySignalName = strVal(notifySignal)
	a.Kind = approvals.KindApproval
	if kind.Valid {
		a.Kind = kind.String
	}
	q, err := approvals.DecodeQuestionJSON(strVal(questionJSON))
	if err != nil {
		glog.Errorf("approvals/postgres: approval %s/%s: %v", a.EnterpriseID, a.ApprovalID, err)
	}
	a.Question = q
	return &a, nil
}

func readApproval(ctx context.Context, q querier, enterpriseID, approvalID string) (*approvals.Approval, error) {
	a, err := scanApproval(q.QueryRow(ctx,
		`SELECT `+approvalSelectColumns+` FROM approvals WHERE enterprise_id = $1 AND approval_id = $2`,
		enterpriseID, approvalID,
	))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	return a, err
}

func readApprovalForUpdate(ctx context.Context, q querier, enterpriseID, approvalID string) (*approvals.Approval, error) {
	a, err := scanApproval(q.QueryRow(ctx,
		`SELECT `+approvalSelectColumns+` FROM approvals WHERE enterprise_id = $1 AND approval_id = $2 FOR UPDATE`,
		enterpriseID, approvalID,
	))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	return a, err
}

func readApprovalByRequestKey(ctx context.Context, q querier, enterpriseID, agentID, requestKey string) (*approvals.Approval, error) {
	a, err := scanApproval(q.QueryRow(ctx,
		`SELECT `+approvalSelectColumns+`
		 FROM approvals
		 WHERE enterprise_id = $1 AND request_key = $2 AND agent_id IS NOT DISTINCT FROM $3`,
		enterpriseID, requestKey, nullStrParam(agentID),
	))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	return a, err
}

func scanApprover(rows pgx.Rows) (approvalID string, ap *approvals.Approver, err error) {
	var (
		a                                 approvals.Approver
		userID, lastErr                   sql.NullString
		tokenSpent, lastAttempt, delAfter sql.NullTime
	)
	if err := rows.Scan(
		&approvalID, &a.ApproverID, &a.Email, &userID, &a.IsExternal, &a.Channel,
		&tokenSpent, &a.DeliveryState, &a.DeliveryAttempts, &lastErr, &lastAttempt, &delAfter,
	); err != nil {
		return "", nil, err
	}
	a.UserID = strVal(userID)
	a.TokenSpentAt = timeVal(tokenSpent)
	a.LastDeliveryError = strVal(lastErr)
	a.LastAttemptAt = timeVal(lastAttempt)
	a.DeliverAfter = timeVal(delAfter)
	return approvalID, &a, nil
}

func readApprovers(ctx context.Context, q querier, enterpriseID, approvalID string) ([]*approvals.Approver, error) {
	rows, err := q.Query(ctx,
		`SELECT approval_id, approver_id, email, user_id, is_external, channel,
		        token_spent_at, delivery_state, delivery_attempts, last_delivery_error,
		        last_attempt_at, deliver_after
		 FROM approval_approvers
		 WHERE enterprise_id = $1 AND approval_id = $2
		 ORDER BY approver_id`,
		enterpriseID, approvalID,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []*approvals.Approver
	for rows.Next() {
		_, ap, err := scanApprover(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, ap)
	}
	return out, rows.Err()
}

func scanDecision(rows pgx.Rows) (approvalID string, d *approvals.Decision, err error) {
	var (
		dec                                                 approvals.Decision
		comment, actorUser, sourceIP, userAgent, seen, ansJ sql.NullString
		decidedAt                                           sql.NullTime
	)
	if err := rows.Scan(
		&approvalID, &dec.DecisionID, &dec.ApproverID, &dec.Decision, &comment,
		&decidedAt, &actorUser, &dec.ViaToken, &sourceIP, &userAgent, &seen, &ansJ,
	); err != nil {
		return "", nil, err
	}
	dec.Comment = strVal(comment)
	dec.DecidedAt = timeVal(decidedAt)
	dec.ActorUserID = strVal(actorUser)
	dec.SourceIP = strVal(sourceIP)
	dec.UserAgent = strVal(userAgent)
	dec.SeenDigest = strVal(seen)
	ans, err := approvals.DecodeAnswerJSON(strVal(ansJ))
	if err != nil {
		return "", nil, err
	}
	if ans != nil {
		ans.ApproverID, ans.AnsweredAt = dec.ApproverID, dec.DecidedAt
	}
	dec.Answer = ans
	return approvalID, &dec, nil
}

func readDecisions(ctx context.Context, q querier, enterpriseID, approvalID string) ([]*approvals.Decision, error) {
	rows, err := q.Query(ctx,
		`SELECT approval_id, decision_id, approver_id, decision, comment, decided_at,
		        actor_user_id, via_token, source_ip, user_agent, seen_digest, answer_json
		 FROM approval_decisions
		 WHERE enterprise_id = $1 AND approval_id = $2
		 ORDER BY decided_at, decision_id`,
		enterpriseID, approvalID,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []*approvals.Decision
	for rows.Next() {
		_, d, err := scanDecision(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, d)
	}
	return out, rows.Err()
}

func getWithChildren(ctx context.Context, q querier, enterpriseID, approvalID string) (*approvals.Approval, []*approvals.Decision, error) {
	a, err := readApproval(ctx, q, enterpriseID, approvalID)
	if err != nil || a == nil {
		return nil, nil, err
	}
	aps, err := readApprovers(ctx, q, enterpriseID, approvalID)
	if err != nil {
		return nil, nil, err
	}
	decs, err := readDecisions(ctx, q, enterpriseID, approvalID)
	if err != nil {
		return nil, nil, err
	}
	a.Approvers = aps
	return a, decs, nil
}

// Get reads one approval, its approvers, and its full decision trail inside a
// single REPEATABLE READ snapshot.
func (s *Store) Get(ctx context.Context, enterpriseID, approvalID string) (*approvals.GetResult, error) {
	tx, err := s.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	a, decisions, err := getWithChildren(ctx, tx, enterpriseID, approvalID)
	if err != nil {
		return nil, err
	}
	if a == nil {
		return nil, approvals.ErrNotFound
	}
	a.Answer = approvals.AnswerFromDecisions(a, decisions)
	return &approvals.GetResult{
		Approval:        a,
		Decisions:       decisions,
		EffectiveStatus: a.EffectiveStatus(s.clock()),
	}, nil
}

// List returns one page of an enterprise's approvals in newest-first or
// settlement order, reading parents and children in a single REPEATABLE READ
// snapshot.
func (s *Store) List(ctx context.Context, enterpriseID string, f approvals.ListFilter, pageSize int32, pageToken string) (*approvals.ListPage, error) {
	limit := int64(pageSize)
	switch {
	case limit <= 0:
		limit = 50
	case limit > 200:
		limit = 200
	}

	var pos *approvals.ListCursor
	if pageToken != "" {
		var err error
		if pos, err = approvals.DecodeListCursor(pageToken); err != nil {
			return nil, err
		}
	}
	settlement := !f.DecidedAfter.IsZero() || (pos != nil && pos.Settlement)
	if settlement {
		if (pos != nil && !pos.Settlement) || f.Status == approvals.StatusPending {
			return nil, status.Error(codes.InvalidArgument, pagetoken.Message)
		}
		if pos == nil {
			pos = &approvals.ListCursor{Settlement: true, At: f.DecidedAfter, ID: approvals.SettlementStartID}
		}
	}

	tx, err := s.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	var rows pgx.Rows
	if settlement {
		rows, err = tx.Query(ctx,
			`SELECT `+approvalSelectColumns+`
			 FROM approvals a
			 WHERE a.enterprise_id = $1
			   AND a.decided_at IS NOT NULL
			   AND ($2::text IS NULL OR a.status = $2)
			   AND ($3::text IS NULL OR a.agent_id = $3)
			   AND ($4::text IS NULL OR starts_with(a.request_key, $4))
			   AND ($5::text IS NULL OR EXISTS (
			         SELECT 1 FROM approval_approvers aw
			         WHERE aw.enterprise_id = a.enterprise_id
			           AND aw.approval_id = a.approval_id
			           AND aw.user_id = $5
			           AND aw.token_spent_at IS NULL))
			   AND (a.decided_at > $6 OR (a.decided_at = $6 AND a.approval_id > $7))
			 ORDER BY a.decided_at, a.approval_id
			 LIMIT $8`,
			enterpriseID, nullStrParam(f.Status), nullStrParam(f.AgentID),
			nullStrParam(f.RequestKeyPrefix), nullStrParam(f.AwaitingUserID),
			pos.At.UTC(), pos.ID, limit+1,
		)
	} else {
		var afterTs any
		afterID := ""
		if pos != nil {
			afterTs, afterID = pos.At.UTC(), pos.ID
		}
		rows, err = tx.Query(ctx,
			`SELECT `+approvalSelectColumns+`
			 FROM approvals a
			 WHERE a.enterprise_id = $1
			   AND ($2::text IS NULL OR a.status = $2)
			   AND ($3::text IS NULL OR a.agent_id = $3)
			   AND ($4::text IS NULL OR starts_with(a.request_key, $4))
			   AND ($5::text IS NULL OR EXISTS (
			         SELECT 1 FROM approval_approvers aw
			         WHERE aw.enterprise_id = a.enterprise_id
			           AND aw.approval_id = a.approval_id
			           AND aw.user_id = $5
			           AND aw.token_spent_at IS NULL))
			   AND ($6::timestamptz IS NULL OR a.created_at < $6
			        OR (a.created_at = $6 AND a.approval_id > $7))
			 ORDER BY a.created_at DESC, a.approval_id
			 LIMIT $8`,
			enterpriseID, nullStrParam(f.Status), nullStrParam(f.AgentID),
			nullStrParam(f.RequestKeyPrefix), nullStrParam(f.AwaitingUserID),
			afterTs, afterID, limit+1,
		)
	}
	if err != nil {
		return nil, err
	}

	var (
		scannedList []*approvals.Approval
		approvalIDs []string
		scanned     int64
	)
	for rows.Next() {
		a, err := scanApproval(rows)
		if err != nil {
			rows.Close()
			return nil, err
		}
		scanned++
		if scanned > limit {
			break
		}
		scannedList = append(scannedList, a)
		approvalIDs = append(approvalIDs, a.ApprovalID)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}

	// Batch-load approvers and ANSWER decisions for all scanned approvals.
	approversByID := make(map[string][]*approvals.Approver, len(approvalIDs))
	answersByID := make(map[string][]*approvals.Decision, len(approvalIDs))
	if len(approvalIDs) > 0 {
		apRows, err := tx.Query(ctx,
			`SELECT approval_id, approver_id, email, user_id, is_external, channel,
			        token_spent_at, delivery_state, delivery_attempts, last_delivery_error,
			        last_attempt_at, deliver_after
			 FROM approval_approvers
			 WHERE enterprise_id = $1 AND approval_id = ANY($2::text[])
			 ORDER BY approval_id, approver_id`,
			enterpriseID, approvalIDs,
		)
		if err != nil {
			return nil, err
		}
		for apRows.Next() {
			aid, ap, err := scanApprover(apRows)
			if err != nil {
				apRows.Close()
				return nil, err
			}
			approversByID[aid] = append(approversByID[aid], ap)
		}
		apRows.Close()
		if err := apRows.Err(); err != nil {
			return nil, err
		}

		decRows, err := tx.Query(ctx,
			`SELECT approval_id, decision_id, approver_id, decision, comment, decided_at,
			        actor_user_id, via_token, source_ip, user_agent, seen_digest, answer_json
			 FROM approval_decisions
			 WHERE enterprise_id = $1 AND approval_id = ANY($2::text[]) AND decision = $3
			 ORDER BY approval_id, decided_at, decision_id`,
			enterpriseID, approvalIDs, approvals.DecisionAnswer,
		)
		if err != nil {
			return nil, err
		}
		for decRows.Next() {
			aid, d, err := scanDecision(decRows)
			if err != nil {
				decRows.Close()
				return nil, err
			}
			answersByID[aid] = append(answersByID[aid], d)
		}
		decRows.Close()
		if err := decRows.Err(); err != nil {
			return nil, err
		}
	}

	now := s.clock()
	var (
		items []*approvals.ListItem
		last  *approvals.ListCursor
	)
	for _, a := range scannedList {
		a.Approvers = approversByID[a.ApprovalID]
		last = &approvals.ListCursor{Settlement: settlement, At: a.CreatedAt, ID: a.ApprovalID}
		if settlement {
			last.At = a.DecidedAt
		}
		eff := a.EffectiveStatus(now)
		if f.Status != "" && eff != f.Status {
			continue
		}
		a.Answer = approvals.AnswerFromDecisions(a, answersByID[a.ApprovalID])
		items = append(items, &approvals.ListItem{Approval: a, EffectiveStatus: eff})
	}

	page := &approvals.ListPage{Items: items}
	if scanned > limit {
		page.Next = last.Encode()
	}
	if settlement {
		if last == nil {
			last = pos
		}
		page.Resume = last.Encode()
	}
	return page, nil
}

type dueClaim struct {
	entID, approvalID, approverID, email string
	attempts                             int64
}

// ClaimDeliveries claims up to limit due notification rows using FOR UPDATE SKIP LOCKED.
func (s *Store) ClaimDeliveries(ctx context.Context, limit int) ([]*approvals.Delivery, error) {
	if limit <= 0 {
		limit = 50
	}
	now := s.clock().UTC()

	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	rows, err := tx.Query(ctx,
		`SELECT enterprise_id, approval_id, approver_id, email, delivery_attempts
		 FROM approval_approvers
		 WHERE deliver_after IS NOT NULL AND deliver_after <= $1 AND token_spent_at IS NULL
		 ORDER BY deliver_after
		 LIMIT $2
		 FOR UPDATE SKIP LOCKED`,
		now, int64(limit),
	)
	if err != nil {
		return nil, err
	}
	var claims []dueClaim
	for rows.Next() {
		var c dueClaim
		if err := rows.Scan(&c.entID, &c.approvalID, &c.approverID, &c.email, &c.attempts); err != nil {
			rows.Close()
			return nil, err
		}
		claims = append(claims, c)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}

	out, err := claimRows(ctx, tx, claims, now)
	if err != nil {
		return nil, err
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, err
	}
	return out, nil
}

// ClaimApproval claims due notification rows scoped to one approval and approverIDs.
func (s *Store) ClaimApproval(ctx context.Context, enterpriseID, approvalID string, approverIDs []string) ([]*approvals.Delivery, error) {
	if len(approverIDs) == 0 {
		return nil, nil
	}
	now := s.clock().UTC()

	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	rows, err := tx.Query(ctx,
		`SELECT enterprise_id, approval_id, approver_id, email, delivery_attempts
		 FROM approval_approvers
		 WHERE enterprise_id = $1 AND approval_id = $2
		   AND approver_id = ANY($3::text[])
		   AND deliver_after IS NOT NULL AND deliver_after <= $4
		   AND token_spent_at IS NULL
		 FOR UPDATE`,
		enterpriseID, approvalID, approverIDs, now,
	)
	if err != nil {
		return nil, err
	}
	var claims []dueClaim
	for rows.Next() {
		var c dueClaim
		if err := rows.Scan(&c.entID, &c.approvalID, &c.approverID, &c.email, &c.attempts); err != nil {
			rows.Close()
			return nil, err
		}
		claims = append(claims, c)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}

	out, err := claimRows(ctx, tx, claims, now)
	if err != nil {
		return nil, err
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, err
	}
	return out, nil
}

func claimRows(ctx context.Context, tx pgx.Tx, claims []dueClaim, now time.Time) ([]*approvals.Delivery, error) {
	var out []*approvals.Delivery
	for _, c := range claims {
		a, err := readApproval(ctx, tx, c.entID, c.approvalID)
		if err != nil {
			return nil, err
		}
		if a == nil || a.EffectiveStatus(now) != approvals.StatusPending {
			if _, err := tx.Exec(ctx,
				`UPDATE approval_approvers
				 SET deliver_after = NULL
				 WHERE enterprise_id = $1 AND approval_id = $2 AND approver_id = $3`,
				c.entID, c.approvalID, c.approverID,
			); err != nil {
				return nil, err
			}
			continue
		}

		claimedUntil := approvals.DeliveryClaimUntil(now)
		d := &approvals.Delivery{
			EnterpriseID: c.entID,
			ApprovalID:   c.approvalID,
			ApproverID:   c.approverID,
			Email:        c.email,
			Attempts:     c.attempts,
			ClaimedUntil: claimedUntil,
			Approval:     a,
		}
		if !a.RequireAuthenticatedDecider {
			raw, hash, err := token.NewApprovalToken()
			if err != nil {
				return nil, err
			}
			if _, err := tx.Exec(ctx,
				`INSERT INTO approval_tokens (
					token_hash, enterprise_id, approval_id, approver_id, expires_at, created_at
				) VALUES ($1, $2, $3, $4, $5, now())`,
				hash, c.entID, c.approvalID, c.approverID, a.ExpiresAt,
			); err != nil {
				return nil, err
			}
			d.RawToken = raw
		}

		if _, err := tx.Exec(ctx,
			`UPDATE approval_approvers
			 SET delivery_attempts = $4, last_attempt_at = $5, deliver_after = $6
			 WHERE enterprise_id = $1 AND approval_id = $2 AND approver_id = $3`,
			c.entID, c.approvalID, c.approverID, c.attempts+1, now, claimedUntil,
		); err != nil {
			return nil, err
		}
		if _, err := tx.Exec(ctx,
			`INSERT INTO approval_sends (enterprise_id, sent_at, approval_id, approver_id, attempt)
			 VALUES ($1, now(), $2, $3, $4)`,
			c.entID, c.approvalID, c.approverID, c.attempts+1,
		); err != nil {
			return nil, err
		}
		out = append(out, d)
	}
	return out, nil
}

// MarkDelivered marks an approver's notification as delivered and clears its sweep marker.
func (s *Store) MarkDelivered(ctx context.Context, enterpriseID, approvalID, approverID string) error {
	_, err := s.pool.Exec(ctx,
		`UPDATE approval_approvers
		 SET delivery_state = $4, last_delivery_error = NULL, deliver_after = NULL
		 WHERE enterprise_id = $1 AND approval_id = $2 AND approver_id = $3`,
		enterpriseID, approvalID, approverID, approvals.DeliveryDelivered,
	)
	return err
}

// MarkFailed records a failed delivery attempt without overwriting an already
// DELIVERED row.
func (s *Store) MarkFailed(ctx context.Context, enterpriseID, approvalID, approverID string, attempts int64, kind approvals.DeliveryFailure, cause error) error {
	transient := kind == approvals.FailureTransient
	terminal := !transient || attempts+1 >= approvals.MaxDeliveryAttempts
	now := s.clock().UTC()
	reason := approvals.DeliveryFailureReason(kind, terminal)

	glog.Warningf("[postgres] Approvals.MarkFailed ent=%s id=%s approver=%s attempts=%d kind=%d terminal=%t: %v",
		enterpriseID, approvalID, approverID, attempts+1, kind, terminal, cause)

	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	var state string
	err = tx.QueryRow(ctx,
		`SELECT delivery_state FROM approval_approvers
		 WHERE enterprise_id = $1 AND approval_id = $2 AND approver_id = $3
		 FOR UPDATE`,
		enterpriseID, approvalID, approverID,
	).Scan(&state)
	if err != nil {
		return err
	}
	if state == approvals.DeliveryDelivered {
		return nil
	}

	if terminal {
		if _, err := tx.Exec(ctx,
			`UPDATE approval_approvers
			 SET delivery_state = $4, last_delivery_error = $5, deliver_after = NULL
			 WHERE enterprise_id = $1 AND approval_id = $2 AND approver_id = $3`,
			enterpriseID, approvalID, approverID, approvals.DeliveryFailed, reason,
		); err != nil {
			return err
		}
	} else {
		if _, err := tx.Exec(ctx,
			`UPDATE approval_approvers
			 SET last_delivery_error = $4, deliver_after = $5
			 WHERE enterprise_id = $1 AND approval_id = $2 AND approver_id = $3`,
			enterpriseID, approvalID, approverID, reason, now.Add(approvals.DeliveryBackoff(attempts)),
		); err != nil {
			return err
		}
	}
	return tx.Commit(ctx)
}

// ReleaseClaims returns unattempted claims whose deliver_after still matches
// ClaimedUntil, making them immediately due for the next sweep.
func (s *Store) ReleaseClaims(ctx context.Context, claims []*approvals.Delivery) (int, error) {
	if len(claims) == 0 {
		return 0, nil
	}
	now := s.clock().UTC()

	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return 0, err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	released := 0
	for _, d := range claims {
		tag, err := tx.Exec(ctx,
			`UPDATE approval_approvers
			 SET deliver_after = $4
			 WHERE enterprise_id = $1 AND approval_id = $2 AND approver_id = $3
			   AND deliver_after = $5`,
			d.EnterpriseID, d.ApprovalID, d.ApproverID, now, d.ClaimedUntil.UTC(),
		)
		if err != nil {
			return 0, err
		}
		if tag.RowsAffected() == 1 {
			released++
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return 0, err
	}
	return released, nil
}

// Resend re-arms delivery for undecided approvers on a pending approval.
func (s *Store) Resend(ctx context.Context, enterpriseID, approvalID, approverID string) ([]*approvals.Approver, error) {
	now := s.clock().UTC()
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

	var out []*approvals.Approver
	for _, ap := range aps {
		if approverID != "" && ap.ApproverID != approverID {
			continue
		}
		if ap.Decided() {
			continue
		}
		if _, err := tx.Exec(ctx,
			`UPDATE approval_approvers
			 SET deliver_after = $4, delivery_state = $5
			 WHERE enterprise_id = $1 AND approval_id = $2 AND approver_id = $3`,
			enterpriseID, approvalID, ap.ApproverID, now, approvals.DeliveryPending,
		); err != nil {
			return nil, err
		}
		ap.DeliverAfter = now
		ap.DeliveryState = approvals.DeliveryPending
		out = append(out, ap)
	}
	if approverID != "" && len(out) == 0 {
		return nil, approvals.ErrNotFound
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, err
	}
	return out, nil
}

// ClaimExpiries materializes up to limit overdue approvals using FOR UPDATE SKIP LOCKED.
func (s *Store) ClaimExpiries(ctx context.Context, limit int) (int, error) {
	if limit <= 0 {
		limit = 100
	}
	now := s.clock().UTC()

	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return 0, err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	rows, err := tx.Query(ctx,
		`SELECT enterprise_id, approval_id, status, on_expire
		 FROM approvals
		 WHERE expiry_sweep_at IS NOT NULL AND expiry_sweep_at <= $1
		 ORDER BY expiry_sweep_at
		 LIMIT $2
		 FOR UPDATE SKIP LOCKED`,
		now, int64(limit),
	)
	if err != nil {
		return 0, err
	}
	type item struct {
		entID, approvalID, status, onExpire string
	}
	var items []item
	for rows.Next() {
		var it item
		if err := rows.Scan(&it.entID, &it.approvalID, &it.status, &it.onExpire); err != nil {
			rows.Close()
			return 0, err
		}
		items = append(items, it)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return 0, err
	}

	for _, it := range items {
		if it.status == approvals.StatusPending {
			if _, err := tx.Exec(ctx,
				`UPDATE approvals
				 SET status = $3, decided_at = now(), expiry_sweep_at = NULL
				 WHERE enterprise_id = $1 AND approval_id = $2`,
				it.entID, it.approvalID, approvals.TerminalOnExpiry(it.onExpire),
			); err != nil {
				return 0, err
			}
		} else {
			if _, err := tx.Exec(ctx,
				`UPDATE approvals
				 SET expiry_sweep_at = NULL
				 WHERE enterprise_id = $1 AND approval_id = $2`,
				it.entID, it.approvalID,
			); err != nil {
				return 0, err
			}
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return 0, err
	}
	return len(items), nil
}
