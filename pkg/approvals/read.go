package approvals

import (
	"context"
	"strings"
	"time"

	"cloud.google.com/go/spanner"
	"github.com/alphauslabs/jennah/pkg/pagetoken"
	"github.com/golang/glog"
	"google.golang.org/api/iterator"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// encodeCursor / decodeCursor wrap a single-column keyset cursor. Opaque to the
// caller on purpose: a page token that looks like data invites a client to
// construct one, and the encoding is internal/pagetoken's to change.
func encodeCursor(v string) string { return pagetoken.Encode([]byte(v)) }

func decodeCursor(tok string) (string, error) {
	raw, err := pagetoken.Decode(tok)
	if err != nil {
		return "", status.Error(codes.InvalidArgument, pagetoken.Message)
	}
	return string(raw), nil
}

// rowReader is the shared surface of a read-only transaction and a read-write one,
// so the row readers below can serve both a plain Get and the decision
// transaction's re-read without a second copy.
type rowReader interface {
	Query(ctx context.Context, stmt spanner.Statement) *spanner.RowIterator
}

// approvalColumns is the column list every approval read uses. One list, so a
// column added to the table cannot be picked up by some read paths and not others.
const approvalColumns = `EnterpriseId, ApprovalId, AgentId, RequestKey, ContentDigest,
	Title, Summary, PayloadJson, Quorum, RequiredApprovals, ApprovalsRecorded,
	RequireDistinctApprover, RequireAuthenticatedDecider, RecordToMemory,
	Status, DecidedAt, CreatedByUserId, CreatedByKeyId, CreatedAt, ExpiresAt, OnExpire,
	NotifyRunId, NotifySignalName, Kind, QuestionJson`

// scanApproval decodes the approvalColumns at the start of a row. extra receives
// any columns selected after them, in order: the nested child arrays of the
// single-statement reads.
func scanApproval(r *spanner.Row, extra ...any) (*Approval, error) {
	var (
		a                                             Approval
		agentID, createdByUser, createdByKey          spanner.NullString
		notifyRunID, notifySignal                     spanner.NullString
		summary, payload                              spanner.NullString
		kind, questionJSON                            spanner.NullString
		decidedAt, createdAt, expiresAt               spanner.NullTime
		requiredApprovals, approvalsRecorded          int64
		distinctApprover, authDecider, recordToMemory bool
	)
	dests := []any{
		&a.EnterpriseID, &a.ApprovalID, &agentID, &a.RequestKey, &a.ContentDigest,
		&a.Title, &summary, &payload, &a.Quorum, &requiredApprovals, &approvalsRecorded,
		&distinctApprover, &authDecider, &recordToMemory,
		&a.Status, &decidedAt, &createdByUser, &createdByKey, &createdAt, &expiresAt, &a.OnExpire,
		&notifyRunID, &notifySignal, &kind, &questionJSON,
	}
	if err := r.Columns(append(dests, extra...)...); err != nil {
		return nil, err
	}
	a.AgentID = nullString(agentID)
	a.Summary = nullString(summary)
	a.PayloadJSON = nullString(payload)
	a.RequiredApprovals = requiredApprovals
	a.ApprovalsRecorded = approvalsRecorded
	a.RequireDistinctApprover = distinctApprover
	a.RequireAuthenticatedDecider = authDecider
	a.RecordToMemory = recordToMemory
	a.DecidedAt = nullTime(decidedAt)
	a.CreatedByUserID = nullString(createdByUser)
	a.CreatedByKeyID = nullString(createdByKey)
	a.CreatedAt = nullTime(createdAt)
	a.ExpiresAt = nullTime(expiresAt)
	a.NotifyRunID = nullString(notifyRunID)
	a.NotifySignalName = nullString(notifySignal)

	// A NULL kind is a row written before kinds existed, and every such row is an
	// approval. That is a fact about the row's age, not an inference from its rule.
	// A non-NULL kind is kept as stored, recognized or not, so a kind this build
	// does not know stays unresolvable rather than becoming an approval.
	a.Kind = KindApproval
	if kind.Valid {
		a.Kind = kind.StringVal
	}
	// An unreadable question leaves Question nil, which the decision path refuses
	// as unresolvable. A read still reports the rest of the row.
	q, err := decodeQuestion(nullString(questionJSON))
	if err != nil {
		glog.Errorf("approvals: approval %s/%s: %v", a.EnterpriseID, a.ApprovalID, err)
	}
	a.Question = q
	return &a, nil
}

// readApproval reads one approval by key. It returns (nil, nil) when absent, so
// the caller decides whether an absence is an error — the same
// found-separate-from-error contract authstore's readers use.
func readApproval(ctx context.Context, r rowReader, enterpriseID, approvalID string) (*Approval, error) {
	iter := r.Query(ctx, spanner.Statement{
		SQL:    `SELECT ` + approvalColumns + ` FROM Approvals WHERE EnterpriseId = @ent AND ApprovalId = @id`,
		Params: map[string]any{"ent": enterpriseID, "id": approvalID},
	})
	defer iter.Stop()
	row, err := iter.Next()
	if err == iterator.Done {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return scanApproval(row)
}

// readApprovalByRequestKey resolves an idempotency key.
//
// AgentId is nullable and a NULL agent is a legitimate scope — most approvals name
// no agent — so the comparison must be null-safe. A plain `=` is never true against
// NULL and would miss every agent-less approval, which would make the common case
// non-idempotent: each retry would find nothing and mint a second approval.
//
// Spelled out as an explicit disjunction rather than `IS NOT DISTINCT FROM` (which
// Spanner rejects) or an IFNULL on both sides (which wraps the indexed column in a
// function and gives up the index).
func readApprovalByRequestKey(ctx context.Context, r rowReader, enterpriseID, agentID, requestKey string) (*Approval, error) {
	iter := r.Query(ctx, spanner.Statement{
		SQL: `SELECT ` + approvalColumns + ` FROM Approvals
		      WHERE EnterpriseId = @ent AND RequestKey = @key
		        AND (AgentId = @agent OR (AgentId IS NULL AND @agent IS NULL))`,
		Params: map[string]any{"ent": enterpriseID, "agent": stringParam(agentID), "key": requestKey},
	})
	defer iter.Stop()
	row, err := iter.Next()
	if err == iterator.Done {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return scanApproval(row)
}

// approverColumns and decisionColumns are the child-row column lists. Like
// approvalColumns, each is the ONE list every read of that table uses: the
// per-approval readers below and the nested arrays of the single-statement reads
// (getWithChildren, List), so a column added later reaches both or neither.
//
// Each matches its row struct field for field. ToStruct decodes strictly, so a
// column missing from the struct, or a field missing from the list, fails every
// read rather than silently dropping a value.
const (
	approverColumns = `ApproverId, Email, UserId, IsExternal, Channel, TokenSpentAt,
	DeliveryState, DeliveryAttempts, LastDeliveryError, LastAttemptAt, DeliverAfter`
	decisionColumns = `DecisionId, ApproverId, Decision, Comment, DecidedAt,
	ActorUserId, ViaToken, SourceIp, UserAgent, SeenDigest, AnswerJson`
)

// approverRow is one ApprovalApprovers row as read, whether from its own query or
// from a nested ARRAY(SELECT AS STRUCT ...).
type approverRow struct {
	ApproverId        string
	Email             string
	UserId            spanner.NullString
	IsExternal        bool
	Channel           string
	TokenSpentAt      spanner.NullTime
	DeliveryState     string
	DeliveryAttempts  int64
	LastDeliveryError spanner.NullString
	LastAttemptAt     spanner.NullTime
	DeliverAfter      spanner.NullTime
}

func (r *approverRow) toApprover() *Approver {
	return &Approver{
		ApproverID:        r.ApproverId,
		Email:             r.Email,
		UserID:            nullString(r.UserId),
		IsExternal:        r.IsExternal,
		Channel:           r.Channel,
		TokenSpentAt:      nullTime(r.TokenSpentAt),
		DeliveryState:     r.DeliveryState,
		DeliveryAttempts:  r.DeliveryAttempts,
		LastDeliveryError: nullString(r.LastDeliveryError),
		LastAttemptAt:     nullTime(r.LastAttemptAt),
		DeliverAfter:      nullTime(r.DeliverAfter),
	}
}

// decisionRow is one ApprovalDecisions row as read, whether from its own query or
// from a nested ARRAY(SELECT AS STRUCT ...).
type decisionRow struct {
	DecisionId  string
	ApproverId  string
	Decision    string
	Comment     spanner.NullString
	DecidedAt   spanner.NullTime
	ActorUserId spanner.NullString
	ViaToken    bool
	SourceIp    spanner.NullString
	UserAgent   spanner.NullString
	SeenDigest  spanner.NullString
	AnswerJson  spanner.NullString
}

func (r *decisionRow) toDecision() (*Decision, error) {
	d := &Decision{
		DecisionID:  r.DecisionId,
		ApproverID:  r.ApproverId,
		Decision:    r.Decision,
		Comment:     nullString(r.Comment),
		DecidedAt:   nullTime(r.DecidedAt),
		ActorUserID: nullString(r.ActorUserId),
		ViaToken:    r.ViaToken,
		SourceIP:    nullString(r.SourceIp),
		UserAgent:   nullString(r.UserAgent),
		SeenDigest:  nullString(r.SeenDigest),
	}
	ans, err := decodeAnswer(nullString(r.AnswerJson))
	if err != nil {
		return nil, err
	}
	if ans != nil {
		ans.ApproverID, ans.AnsweredAt = d.ApproverID, d.DecidedAt
	}
	d.Answer = ans
	return d, nil
}

func toApprovers(rows []*approverRow) []*Approver {
	var out []*Approver
	for _, r := range rows {
		out = append(out, r.toApprover())
	}
	return out
}

func toDecisions(rows []*decisionRow) ([]*Decision, error) {
	var out []*Decision
	for _, r := range rows {
		d, err := r.toDecision()
		if err != nil {
			return nil, err
		}
		out = append(out, d)
	}
	return out, nil
}

// Nested child arrays for the single-statement reads (batch-approval-reads). Each
// is a correlated subquery over an interleaved child table, so it reads rows
// co-located with the parent, and it correlates on BOTH key columns so the
// enterprise clamp holds inside the subquery as well as outside it. The outer
// query must alias Approvals as `a`. The orders match readApprovers and
// readDecisions exactly.
//
// One statement is one snapshot, so a read built from these sees an approval, its
// approvers, and its decisions at one instant, which is what lets it run on a
// single-use strong read instead of a multi-use snapshot and its BeginTransaction
// round trip.
const (
	approversArray = `ARRAY(SELECT AS STRUCT ` + approverColumns + `
		FROM ApprovalApprovers ap
		WHERE ap.EnterpriseId = a.EnterpriseId AND ap.ApprovalId = a.ApprovalId
		ORDER BY ap.ApproverId) AS Approvers`
	decisionsArray = `ARRAY(SELECT AS STRUCT ` + decisionColumns + `
		FROM ApprovalDecisions d
		WHERE d.EnterpriseId = a.EnterpriseId AND d.ApprovalId = a.ApprovalId
		ORDER BY d.DecidedAt, d.DecisionId) AS Decisions`
	// answerDecisionsArray is decisionsArray narrowed to ANSWER decisions, for
	// List, which returns only an answered question's answer and never the trail.
	// The filter only drops rows answerFrom would skip; whether an approval is
	// answered is still decided by answered() in Go, never here. Binds @answer.
	answerDecisionsArray = `ARRAY(SELECT AS STRUCT ` + decisionColumns + `
		FROM ApprovalDecisions d
		WHERE d.EnterpriseId = a.EnterpriseId AND d.ApprovalId = a.ApprovalId
		  AND d.Decision = @answer
		ORDER BY d.DecidedAt, d.DecisionId) AS Decisions`
)

// scanWithChildren decodes a row of approvalColumns followed by the two nested
// arrays, attaching the approvers to the approval and returning the decisions.
func scanWithChildren(r *spanner.Row) (*Approval, []*Decision, error) {
	var (
		aps  []*approverRow
		decs []*decisionRow
	)
	a, err := scanApproval(r, &aps, &decs)
	if err != nil {
		return nil, nil, err
	}
	a.Approvers = toApprovers(aps)
	decisions, err := toDecisions(decs)
	if err != nil {
		return nil, nil, err
	}
	return a, decisions, nil
}

// getWithChildren reads one approval with its approvers and full decision trail in
// one statement. It returns (nil, nil, nil) when absent, so each caller maps the
// absence to its own error.
func getWithChildren(ctx context.Context, r rowReader, enterpriseID, approvalID string) (*Approval, []*Decision, error) {
	iter := r.Query(ctx, spanner.Statement{
		SQL: `SELECT ` + approvalColumns + `, ` + approversArray + `, ` + decisionsArray + `
		      FROM Approvals a
		      WHERE a.EnterpriseId = @ent AND a.ApprovalId = @id`,
		Params: map[string]any{"ent": enterpriseID, "id": approvalID},
	})
	defer iter.Stop()
	row, err := iter.Next()
	if err == iterator.Done {
		return nil, nil, nil
	}
	if err != nil {
		return nil, nil, err
	}
	return scanWithChildren(row)
}

// readApprovers reads one approval's approver rows, ordered by id so a listing is
// stable across reads.
func readApprovers(ctx context.Context, r rowReader, enterpriseID, approvalID string) ([]*Approver, error) {
	iter := r.Query(ctx, spanner.Statement{
		SQL: `SELECT ` + approverColumns + `
		      FROM ApprovalApprovers
		      WHERE EnterpriseId = @ent AND ApprovalId = @id
		      ORDER BY ApproverId`,
		Params: map[string]any{"ent": enterpriseID, "id": approvalID},
	})
	defer iter.Stop()
	var rows []*approverRow
	for {
		row, err := iter.Next()
		if err == iterator.Done {
			return toApprovers(rows), nil
		}
		if err != nil {
			return nil, err
		}
		var ar approverRow
		if err := row.ToStruct(&ar); err != nil {
			return nil, err
		}
		rows = append(rows, &ar)
	}
}

// readDecisions reads one approval's audit trail, oldest first.
func readDecisions(ctx context.Context, r rowReader, enterpriseID, approvalID string) ([]*Decision, error) {
	iter := r.Query(ctx, spanner.Statement{
		SQL: `SELECT ` + decisionColumns + `
		      FROM ApprovalDecisions
		      WHERE EnterpriseId = @ent AND ApprovalId = @id
		      ORDER BY DecidedAt, DecisionId`,
		Params: map[string]any{"ent": enterpriseID, "id": approvalID},
	})
	defer iter.Stop()
	var rows []*decisionRow
	for {
		row, err := iter.Next()
		if err == iterator.Done {
			return toDecisions(rows)
		}
		if err != nil {
			return nil, err
		}
		var dr decisionRow
		if err := row.ToStruct(&dr); err != nil {
			return nil, err
		}
		rows = append(rows, &dr)
	}
}

// countDecisions counts recorded decisions of one value on one approval: the
// resolving decisions (APPROVE for an approval, ANSWER for a question).
//
// The decision path calls this INSIDE its transaction and compares the result
// against the stored RequiredApprovals. The rows are the authority; the
// ApprovalsRecorded column is a display copy written from this count, never
// incremented independently, so the two cannot drift into disagreeing.
func countDecisions(ctx context.Context, r rowReader, enterpriseID, approvalID, decision string) (int64, error) {
	iter := r.Query(ctx, spanner.Statement{
		SQL: `SELECT COUNT(*) FROM ApprovalDecisions
		      WHERE EnterpriseId = @ent AND ApprovalId = @id AND Decision = @decision`,
		Params: map[string]any{"ent": enterpriseID, "id": approvalID, "decision": decision},
	})
	defer iter.Stop()
	row, err := iter.Next()
	if err != nil {
		return 0, err
	}
	var n int64
	if err := row.Columns(&n); err != nil {
		return 0, err
	}
	return n, nil
}

// GetResult is one approval with its approvers and audit trail.
type GetResult struct {
	Approval  *Approval
	Decisions []*Decision
	// EffectiveStatus is the status with expiry applied as of the read. Reported
	// separately from Approval.Status so a caller cannot accidentally act on the
	// stored value — which may say PENDING for an approval whose deadline passed
	// before any sweep ran.
	EffectiveStatus string
}

// Get reads one approval with its approvers and decisions.
//
// STRONG READ. An approval is low-volume and correctness-sensitive, and the caller
// most likely to read one is the caller who just created it or just decided it. A
// weak read that missed their own write would be a worse trade than a cross-region
// hop.
//
// ONE STATEMENT, ONE ROUND TRIP. The approval, its approvers, and its decisions
// come from one statement (getWithChildren) on a single-use strong read, so they
// are read at one instant without a multi-use snapshot's BeginTransaction.
//
// EXPIRY IS APPLIED HERE, not by a sweep: a read after the deadline never reports
// PENDING, whether or not any background pass has run.
func (s *Store) Get(ctx context.Context, enterpriseID, approvalID string) (*GetResult, error) {
	start := time.Now()
	a, decisions, err := getWithChildren(ctx, s.sc.Single(), enterpriseID, approvalID)
	glog.Infof("[spanner] Approvals.Get ent=%s id=%s -> found=%t err=%v took=%v",
		enterpriseID, approvalID, a != nil, err, time.Since(start))
	if err != nil {
		return nil, err
	}
	if a == nil {
		// An approval belonging to another enterprise is reported exactly like one
		// that does not exist, so a caller cannot probe for its existence.
		return nil, ErrNotFound
	}
	a.Answer = answerFrom(a, decisions)
	return &GetResult{Approval: a, Decisions: decisions, EffectiveStatus: a.EffectiveStatus(s.clock())}, nil
}

// ListFilter narrows a listing.
type ListFilter struct {
	// Status, when set, restricts to approvals whose STORED status matches. Note
	// the subtlety this creates and does not hide: an approval past its deadline
	// still stores PENDING until a sweep materializes it, so filtering on PENDING
	// can return approvals whose effective status is terminal. The effective
	// status is reported per row, and ListApprovals drops rows whose effective
	// status no longer matches the requested filter (see below).
	Status string
	// AgentID, when set, restricts to approvals naming that agent.
	AgentID string
	// AwaitingUserID, when set, restricts to approvals that list this user as an
	// approver who has not yet decided — the personal inbox.
	AwaitingUserID string
	// RequestKeyPrefix, when set, restricts to approvals whose request key starts
	// with it, byte for byte (add-approval-list-filters).
	RequestKeyPrefix string
	// DecidedAfter, when set, switches the listing to settlement order: settled
	// approvals only, by (DecidedAt, ApprovalId) ascending, strictly after this
	// time. A settlement-order page token also selects this order, and its
	// position then governs.
	DecidedAfter time.Time
}

// ListItem is one approval in a listing, with its approvers (for delivery state)
// and its effective status.
type ListItem struct {
	Approval        *Approval
	EffectiveStatus string
}

// MaxRequestKeyLen is the longest request key the platform accepts: the width of
// Approvals.RequestKey (STRING(128)). A request key prefix longer than this can
// match nothing and is refused rather than answered with an empty page.
const MaxRequestKeyLen = 128

// ListPage is one page of a listing.
type ListPage struct {
	Items []*ListItem
	// Next is set only when another page is known to exist.
	Next string
	// Resume is set on every settlement-order page, including the last and an
	// empty one, and never in newest-first order. Passed back as the page token it
	// continues the walk after the last approval reached. When Next is set the two
	// are equal.
	Resume string
}

// Page token shapes. Both are opaque base64 (internal/pagetoken) of:
//
//	newest first:     "<CreatedAt RFC3339Nano>|<ApprovalId>"
//	settlement order: "d|<DecidedAt RFC3339Nano>|<ApprovalId>"
//
// The newest-first shape is unchanged from before settlement order existed, so
// every token already issued still resumes. A token is accepted only in the order
// that issued it.
const settlementTokenTag = "d"

// settlementStartID is the start position's id for a decided_after with no token:
// (decided_after, "~") is after every approval settled at exactly decided_after,
// because approval ids are UUIDs and every UUID byte sorts below '~'. That is what
// makes decided_after exclusive. TestApprovalIDsSortBelowTilde pins the alphabet.
const settlementStartID = "~"

// listPosition is a decoded page token.
type listPosition struct {
	settlement bool
	at         time.Time
	id         string
}

func decodeListToken(tok string) (*listPosition, error) {
	bad := status.Error(codes.InvalidArgument, pagetoken.Message)
	raw, err := pagetoken.Decode(tok)
	if err != nil {
		return nil, bad
	}
	parts := strings.Split(string(raw), "|")
	pos := &listPosition{}
	switch {
	case len(parts) == 3 && parts[0] == settlementTokenTag:
		pos.settlement = true
		parts = parts[1:]
	case len(parts) == 2:
	default:
		return nil, bad
	}
	t, err := time.Parse(time.RFC3339Nano, parts[0])
	if err != nil || parts[1] == "" {
		return nil, bad
	}
	pos.at, pos.id = t, parts[1]
	return pos, nil
}

func (p *listPosition) encode() string {
	s := p.at.UTC().Format(time.RFC3339Nano) + "|" + p.id
	if p.settlement {
		s = settlementTokenTag + "|" + s
	}
	return pagetoken.Encode([]byte(s))
}

// List returns one page of an enterprise's approvals, in one of two orders.
//
// NEWEST FIRST (the default): by (CreatedAt DESC, ApprovalId), with keyset
// pagination on the last row's position, which is the index's own order, so
// paging is stable under concurrent inserts rather than shifting rows between
// pages the way an OFFSET would.
//
// SETTLEMENT ORDER (DecidedAfter, or a settlement-order token): settled approvals
// by (DecidedAt, ApprovalId) ascending, strictly after the position, with a
// resume token on every page. A poller that follows the tokens is returned every
// settlement after its start exactly once; see the comment on the statement for
// why that depends on a strong read.
//
// Both statements are ONE statement per page: each row carries its approvers and
// its ANSWER decisions as nested arrays (batch-approval-reads), so a page of any
// size is one round trip on a single-use strong read, read at one instant. Each is
// built only from constant fragments with every value bound, so its EnterpriseId
// clamp can be read straight from the source. Unset filters bind as NULL and
// short-circuit their own term.
//
// pageSize is clamped to [1, 200] with a default of 50.
func (s *Store) List(ctx context.Context, enterpriseID string, f ListFilter, pageSize int32, pageToken string) (*ListPage, error) {
	limit := int64(pageSize)
	switch {
	case limit <= 0:
		limit = 50
	case limit > 200:
		limit = 200
	}

	var pos *listPosition
	if pageToken != "" {
		var err error
		if pos, err = decodeListToken(pageToken); err != nil {
			return nil, err
		}
	}
	settlement := !f.DecidedAfter.IsZero() || (pos != nil && pos.settlement)
	if settlement {
		// A newest-first token cannot position a settlement walk, and a settlement
		// walk lists only settled approvals, so PENDING can never match.
		if (pos != nil && !pos.settlement) || f.Status == StatusPending {
			return nil, status.Error(codes.InvalidArgument, pagetoken.Message)
		}
		if pos == nil {
			pos = &listPosition{settlement: true, at: f.DecidedAfter, id: settlementStartID}
		}
	}

	params := map[string]any{
		"ent":      enterpriseID,
		"status":   stringParam(f.Status),
		"agent":    stringParam(f.AgentID),
		"awaiting": stringParam(f.AwaitingUserID),
		"prefix":   stringParam(f.RequestKeyPrefix),
		"lim":      limit + 1,
		"answer":   DecisionAnswer,
	}
	var stmt spanner.Statement
	if settlement {
		params["afterTs"], params["afterId"] = pos.at, pos.id
		// MUST STAY A STRONG READ (add-approval-list-filters design D3). Spanner's
		// external consistency makes every commit at or below the read timestamp R
		// visible, and every commit the read missed lands above R. The token's
		// position is a row this read saw, so it is at or below R, and a settlement
		// the read missed sorts after it: the next resume returns it. A stale or
		// bounded-staleness read breaks that and can skip settlements.
		stmt = spanner.Statement{
			SQL: `SELECT ` + approvalColumns + `, ` + approversArray + `, ` + answerDecisionsArray + `
			      FROM Approvals@{FORCE_INDEX=ApprovalsByEnterpriseDecided,spanner_emulator.disable_query_null_filtered_index_check=true} a
			      WHERE a.EnterpriseId = @ent
			        AND a.DecidedAt IS NOT NULL
			        AND (@status IS NULL OR a.Status = @status)
			        AND (@agent IS NULL OR a.AgentId = @agent)
			        AND (@prefix IS NULL OR STARTS_WITH(a.RequestKey, @prefix))
			        AND (@awaiting IS NULL OR EXISTS (
			              SELECT 1 FROM ApprovalApprovers aw
			              WHERE aw.EnterpriseId = a.EnterpriseId
			                AND aw.ApprovalId = a.ApprovalId
			                AND aw.UserId = @awaiting
			                AND aw.TokenSpentAt IS NULL))
			        AND (a.DecidedAt > @afterTs OR (a.DecidedAt = @afterTs AND a.ApprovalId > @afterId))
			      ORDER BY a.DecidedAt, a.ApprovalId
			      LIMIT @lim`,
			Params: params,
		}
	} else {
		params["afterTs"], params["afterId"] = timeParam(time.Time{}), ""
		if pos != nil {
			params["afterTs"], params["afterId"] = timeParam(pos.at), pos.id
		}
		stmt = spanner.Statement{
			SQL: `SELECT ` + approvalColumns + `, ` + approversArray + `, ` + answerDecisionsArray + `
			      FROM Approvals a
			      WHERE a.EnterpriseId = @ent
			        AND (@status IS NULL OR a.Status = @status)
			        AND (@agent IS NULL OR a.AgentId = @agent)
			        AND (@prefix IS NULL OR STARTS_WITH(a.RequestKey, @prefix))
			        AND (@awaiting IS NULL OR EXISTS (
			              SELECT 1 FROM ApprovalApprovers aw
			              WHERE aw.EnterpriseId = a.EnterpriseId
			                AND aw.ApprovalId = a.ApprovalId
			                AND aw.UserId = @awaiting
			                AND aw.TokenSpentAt IS NULL))
			        AND (@afterTs IS NULL OR a.CreatedAt < @afterTs
			             OR (a.CreatedAt = @afterTs AND a.ApprovalId > @afterId))
			      ORDER BY a.CreatedAt DESC, a.ApprovalId
			      LIMIT @lim`,
			Params: params,
		}
	}

	start := time.Now()
	iter := s.sc.Single().Query(ctx, stmt)
	defer iter.Stop()

	now := s.clock()
	var (
		items   []*ListItem
		last    *listPosition
		scanned int64
	)
	for {
		row, err := iter.Next()
		if err == iterator.Done {
			break
		}
		if err != nil {
			return nil, err
		}
		scanned++
		if scanned > limit {
			// The extra row only tells us another page exists.
			break
		}
		a, answerDecisions, err := scanWithChildren(row)
		if err != nil {
			return nil, err
		}
		// The position is the last row SCANNED, not the last returned, so rows
		// dropped below (or by the caller, for agent reach) still advance it.
		last = &listPosition{settlement: settlement, at: a.CreatedAt, id: a.ApprovalID}
		if settlement {
			last.at = a.DecidedAt
		}

		eff := a.EffectiveStatus(now)
		// A status filter is answered on the EFFECTIVE status, not the stored one.
		// Without this, "show me what is still pending" would list approvals that
		// expired an hour ago and simply have not been swept — which is exactly the
		// question the filter exists to answer correctly. In settlement order every
		// row is stored terminal, so this never fires there.
		if f.Status != "" && eff != f.Status {
			continue
		}
		a.Answer = answerFrom(a, answerDecisions)
		items = append(items, &ListItem{Approval: a, EffectiveStatus: eff})
	}

	page := &ListPage{Items: items}
	if scanned > limit {
		page.Next = last.encode()
	}
	if settlement {
		// Every settlement page resumes: from the last row scanned, or, on a page
		// that scanned nothing, from the incoming position, which keeps an empty
		// first poll exclusive of decided_after.
		if last == nil {
			last = pos
		}
		page.Resume = last.encode()
	}
	glog.Infof("[spanner] Approvals.List ent=%s order=%s status=%q agent=%q awaiting=%q prefix=%q -> %d row(s) more=%t took=%v",
		enterpriseID, map[bool]string{false: "newest", true: "settlement"}[settlement],
		f.Status, f.AgentID, f.AwaitingUserID, f.RequestKeyPrefix, len(items), page.Next != "", time.Since(start))
	return page, nil
}
