package approvals

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	"cloud.google.com/go/spanner"
	"github.com/alphauslabs/jennah/pkg/token"
	"github.com/golang/glog"
	"github.com/google/uuid"
	"google.golang.org/grpc/codes"
)

func newID() string { return uuid.NewString() }

// ApproverInput is one human named on a creation request. Membership and
// addressability are resolved by the store, inside the creating transaction — a
// caller cannot pre-declare someone external.
type ApproverInput struct {
	Email   string
	Channel string // defaults to ChannelEmail
}

// CreateInput is one approval creation.
type CreateInput struct {
	EnterpriseID string
	RequestKey   string
	AgentID      string

	// Kind is KindApproval (the default when empty) or KindQuestion.
	Kind string
	// Question is required for KindQuestion and refused on KindApproval.
	Question *Question

	Title       string
	Summary     string
	PayloadJSON string

	Approvers []ApproverInput
	// Quorum is required for an approval. A question takes QuorumFirstAnswer,
	// which an empty value selects; any other rule is refused.
	Quorum string
	// RequiredApprovals is optional. Zero means "derive it from the rule"; any
	// other value MUST equal the derived one, or the creation is refused rather
	// than quietly corrected.
	RequiredApprovals int64

	RequireDistinctApprover     bool
	RequireAuthenticatedDecider bool
	RecordToMemory              bool

	// AllowExternalApprovers is the caller's tier grant for addressing NON-MEMBERS.
	// It is passed in rather than resolved here because entitlements are the
	// service layer's business, and it is enforced here rather than there because
	// whether an approver is external is only known once membership has been
	// resolved — inside this transaction.
	//
	// Note this is a SECOND gate, not the first: a non-member still needs an
	// allowlist entry regardless of tier. The tier decides whether the enterprise
	// may reach outside itself at all; the allowlist decides who.
	AllowExternalApprovers bool

	// TTL is the lifetime from now. The deadline is computed server-side; an
	// absolute instant is deliberately not accepted, because a replaying caller
	// recomputes "now + an hour" differently on every attempt, which would change
	// the content digest and turn a legitimate retry into a conflict.
	TTL time.Duration
	// OnExpire defaults to OnExpireDeny for an approval and OnExpireExpire for a
	// question, which refuses OnExpireDeny (design D7).
	OnExpire string

	NotifyRunID      string
	NotifySignalName string

	CreatedByUserID string
	CreatedByKeyID  string

	// GatewayActionDigest identifies the exact call a gateway policy holds, and
	// only the gateway sets it. It goes with a RequestKey that starts with
	// GatewayRequestKeyPrefix, and neither is accepted without the other.
	GatewayActionDigest string
}

// MintedToken is one approver's raw capability token, returned from Create so the
// caller can send it. It exists ONLY in this return value and in the message that
// carries it — the store keeps a hash, and no read path can recover it.
type MintedToken struct {
	ApproverID string
	Email      string
	Raw        string
}

// CreateResult is what a creation produced.
type CreateResult struct {
	Approval *Approval
	// Tokens is empty when AlreadyExisted, because a replay must not mint a second
	// token, and empty when the approval requires an authenticated decider, because
	// no capability token is issued at all.
	Tokens []MintedToken
	// AlreadyExisted is true when the request key resolved to an existing approval.
	// The caller uses it to skip the delivery attempt: a replay must send no mail.
	AlreadyExisted bool
}

// UnaddressableError names the address a creation was refused for. The address is
// in the error on purpose — an operator who cannot see which one failed cannot fix
// the allowlist.
type UnaddressableError struct{ Email string }

func (e *UnaddressableError) Error() string {
	return fmt.Sprintf("approvals: %s is not addressable by this enterprise", e.Email)
}
func (e *UnaddressableError) Unwrap() error { return ErrApproverNotAddressable }

// InvalidRequestError is a creation refused for its own content: a required field
// missing, or a value outside what the platform accepts. Reason is written for the
// caller and names the request field at fault.
type InvalidRequestError struct{ Reason string }

func (e *InvalidRequestError) Error() string { return "approvals: " + e.Reason }
func (e *InvalidRequestError) Unwrap() error { return ErrInvalidRequest }

func invalidRequest(format string, a ...any) error {
	return &InvalidRequestError{Reason: fmt.Sprintf(format, a...)}
}

// Create records an approval and mints one capability token per approver, in a
// single read-write transaction.
//
// EVERYTHING IS IN ONE TRANSACTION FOR A REASON. The request-key resolution, the
// membership and allowlist checks, the token rows, and the per-approver delivery
// obligations all commit together or not at all. That is what makes a replay
// return the first approval instead of a second one, what makes an unaddressable
// approver leave nothing behind, and what removes the dual write between "the
// approval exists" and "a message is owed" — the approver row IS the outbox, so
// there is no enqueue that can fail after commit.
//
// A crash immediately after commit therefore loses no notification: the obligation
// is a committed column, and the delivery sweep finds it once the creating
// request's claim on the inline attempt ends (deliveryClaimHold).
func (s *Store) Create(ctx context.Context, in CreateInput) (*CreateResult, error) {
	if err := validateCreate(&in); err != nil {
		return nil, err
	}

	// The threshold is derived ONCE, here, from the rule. The decision path never
	// re-derives it — it reads the stored column — which is what lets a later
	// N-of-M change add a rule without touching any counting logic.
	required, ok := RequiredFor(in.Quorum, len(in.Approvers))
	if !ok {
		return nil, ErrInvalidQuorum
	}
	if in.RequiredApprovals != 0 && in.RequiredApprovals != required {
		return nil, fmt.Errorf("%w: rule %s over %d approver(s) requires %d, caller asked for %d",
			ErrThresholdMismatch, in.Quorum, len(in.Approvers), required, in.RequiredApprovals)
	}

	// `now` is fixed BEFORE the transaction, not inside it. A Spanner read-write
	// transaction can retry, and a deadline recomputed on retry would move — which
	// matters because the deadline is bound into the content digest, so a retried
	// attempt would hash differently from the one that raced it and be refused as a
	// conflicting replay of itself.
	now := s.clock()
	expiresAt := now.Add(in.TTL)
	digest := contentDigest(&in, required, expiresAt.Sub(now))

	var (
		out     Approval
		tokens  []MintedToken
		existed bool
	)
	_, err := s.sc.ReadWriteTransaction(ctx, func(ctx context.Context, txn *spanner.ReadWriteTransaction) error {
		// Reset per attempt: a retry must not append to the previous attempt's
		// slices, and must not report a stale "already existed".
		out, tokens, existed = Approval{}, nil, false

		// 1. Resolve the request key. Found with the SAME content is a replay and
		// returns the first approval; found with DIFFERENT content is a conflict,
		// because the caller asked a different question under a key that already
		// names one — handing back the earlier receipt would answer the wrong
		// question.
		prior, err := readApprovalByRequestKey(ctx, txn, in.EnterpriseID, in.AgentID, in.RequestKey)
		if err != nil {
			return err
		}
		if prior != nil {
			if prior.ContentDigest != digest {
				return ErrRequestKeyConflict
			}
			approvers, err := readApprovers(ctx, txn, in.EnterpriseID, prior.ApprovalID)
			if err != nil {
				return err
			}
			prior.Approvers = approvers
			out, existed = *prior, true
			return nil
		}

		// 2. Resolve every approver against membership, then the allowlist. A
		// member is always addressable; anyone else needs an entry, or the whole
		// creation is refused naming that address.
		resolved, err := s.resolveApprovers(ctx, txn, in.EnterpriseID, in.Approvers)
		if err != nil {
			return err
		}

		// 3. An approval nobody could decide must not exist.
		if err := checkDecidable(&in, resolved, required); err != nil {
			return err
		}

		approvalID := newID()
		var questionJSON any = spanner.NullString{}
		if in.Kind == KindQuestion {
			if questionJSON, err = encodeJSON(in.Question); err != nil {
				return err
			}
		}
		ms := []*spanner.Mutation{
			spanner.InsertMap("Approvals", map[string]any{
				"EnterpriseId":                in.EnterpriseID,
				"ApprovalId":                  approvalID,
				"AgentId":                     stringParam(in.AgentID),
				"RequestKey":                  in.RequestKey,
				"ContentDigest":               digest,
				"Title":                       in.Title,
				"Summary":                     in.Summary,
				"PayloadJson":                 in.PayloadJSON,
				"Quorum":                      in.Quorum,
				"RequiredApprovals":           required,
				"ApprovalsRecorded":           int64(0),
				"RequireDistinctApprover":     in.RequireDistinctApprover,
				"RequireAuthenticatedDecider": in.RequireAuthenticatedDecider,
				"RecordToMemory":              in.RecordToMemory,
				"Status":                      StatusPending,
				"CreatedByUserId":             stringParam(in.CreatedByUserID),
				"CreatedByKeyId":              stringParam(in.CreatedByKeyID),
				"CreatedAt":                   spanner.CommitTimestamp,
				"ExpiresAt":                   expiresAt,
				"OnExpire":                    in.OnExpire,
				// Armed at creation: the expiry sweep's work marker, cleared by
				// whatever makes the approval terminal first.
				"ExpirySweepAt":    expiresAt,
				"NotifyRunId":      stringParam(in.NotifyRunID),
				"NotifySignalName": stringParam(in.NotifySignalName),
				"Kind":             in.Kind,
				"QuestionJson":     questionJSON,
			}),
		}

		// Written only when set, so a gateway that is off never needs the column.
		if in.GatewayActionDigest != "" {
			ms = append(ms, spanner.UpdateMap("Approvals", map[string]any{
				"EnterpriseId":        in.EnterpriseID,
				"ApprovalId":          approvalID,
				"GatewayActionDigest": in.GatewayActionDigest,
			}))
		}

		// The first message is owed from the commit, so a crash before the inline
		// send still ends in delivery. Where the creating request makes that inline
		// attempt (a token is minted to link to), the row is armed as CLAIMED by it
		// for deliveryClaimHold, so the sweep cannot send a second copy while the
		// first is in flight; if the process dies, the sweep takes it when the hold
		// ends (fix-delivery-double-send). An approval requiring an authenticated
		// decider has no inline attempt, so its row is due now and the sweep sends
		// its first message.
		deliverAfter := claimUntil(now)
		if in.RequireAuthenticatedDecider {
			deliverAfter = now
		}

		for _, r := range resolved {
			approverID := newID()
			row := map[string]any{
				"EnterpriseId":     in.EnterpriseID,
				"ApprovalId":       approvalID,
				"ApproverId":       approverID,
				"Email":            r.email,
				"UserId":           stringParam(r.userID),
				"IsExternal":       r.external,
				"Channel":          r.channel,
				"DeliveryState":    DeliveryPending,
				"DeliveryAttempts": int64(0),
				"DeliverAfter":     deliverAfter,
				"CreatedAt":        spanner.CommitTimestamp,
			}

			// An approval requiring an authenticated decider ISSUES NO TOKEN at all:
			// the capability path would be refused, and a credential minted only to
			// be rejected is a leak with no upside. Nothing points at this approver
			// in ApprovalTokens, so token resolution — which goes only through that
			// table — cannot reach it.
			if !in.RequireAuthenticatedDecider {
				raw, mut, err := mintToken(in.EnterpriseID, approvalID, approverID, expiresAt)
				if err != nil {
					return err
				}
				ms = append(ms, mut)
				tokens = append(tokens, MintedToken{ApproverID: approverID, Email: r.email, Raw: raw})
			}
			ms = append(ms, spanner.InsertMap("ApprovalApprovers", row))
			// The first message is owed by this creation whatever the decider
			// requirement, so it is counted here (add-free-tier, design D6e).
			ms = append(ms, sendRow(in.EnterpriseID, approvalID, approverID, 0))

			out.Approvers = append(out.Approvers, &Approver{
				ApproverID:    approverID,
				Email:         r.email,
				UserID:        r.userID,
				IsExternal:    r.external,
				Channel:       r.channel,
				DeliveryState: DeliveryPending,
				// The caller's claim on the inline attempt, which it gives back
				// with ReleaseClaims if it does not make the attempt.
				DeliverAfter: deliverAfter,
			})
		}

		out.EnterpriseID = in.EnterpriseID
		out.ApprovalID = approvalID
		out.AgentID = in.AgentID
		out.RequestKey = in.RequestKey
		out.ContentDigest = digest
		out.Kind = in.Kind
		out.Question = in.Question
		out.Title = in.Title
		out.Summary = in.Summary
		out.PayloadJSON = in.PayloadJSON
		out.Quorum = in.Quorum
		out.RequiredApprovals = required
		out.RequireDistinctApprover = in.RequireDistinctApprover
		out.RequireAuthenticatedDecider = in.RequireAuthenticatedDecider
		out.RecordToMemory = in.RecordToMemory
		out.Status = StatusPending
		out.CreatedByUserID = in.CreatedByUserID
		out.CreatedByKeyID = in.CreatedByKeyID
		out.ExpiresAt = expiresAt
		out.OnExpire = in.OnExpire
		out.NotifyRunID = in.NotifyRunID
		out.NotifySignalName = in.NotifySignalName

		return txn.BufferWrite(ms)
	})
	if err != nil {
		// A concurrent create carrying the same request key loses the UNIQUE index
		// race. That is the idempotency guarantee working, not a failure: re-read
		// and hand back the winner, so both callers see one approval and the
		// approvers were emailed once.
		if spanner.ErrCode(err) == codes.AlreadyExists {
			return s.resolveReplay(ctx, in, digest)
		}
		return nil, err
	}
	if existed {
		glog.Infof("[spanner] Approvals.Create ent=%s key=%q: replay, returning %s",
			in.EnterpriseID, in.RequestKey, out.ApprovalID)
		return &CreateResult{Approval: &out, AlreadyExisted: true}, nil
	}
	// CreatedAt is the commit timestamp and is not known to the buffered mutation;
	// the caller sees it on the next read. Stamping `now` would be a lie of at most
	// a few milliseconds, which is still a lie in an audit record.
	glog.Infof("[spanner] Approvals.Create ent=%s id=%s approvers=%d quorum=%s required=%d expires=%s",
		in.EnterpriseID, out.ApprovalID, len(out.Approvers), out.Quorum, out.RequiredApprovals,
		expiresAt.UTC().Format(time.RFC3339))
	return &CreateResult{Approval: &out, Tokens: tokens}, nil
}

// resolveReplay handles the concurrent-create race: the loser of the UNIQUE index
// re-reads the winner and returns it as a replay, minting nothing and sending
// nothing.
func (s *Store) resolveReplay(ctx context.Context, in CreateInput, digest string) (*CreateResult, error) {
	txn := s.snapshot()
	defer txn.Close()
	prior, err := readApprovalByRequestKey(ctx, txn, in.EnterpriseID, in.AgentID, in.RequestKey)
	if err != nil {
		return nil, err
	}
	if prior == nil {
		// The unique-index violation was not the request key. Report it rather than
		// inventing a replay.
		return nil, fmt.Errorf("approvals: create conflicted but no approval holds request key %q", in.RequestKey)
	}
	if prior.ContentDigest != digest {
		return nil, ErrRequestKeyConflict
	}
	approvers, err := readApprovers(ctx, txn, in.EnterpriseID, prior.ApprovalID)
	if err != nil {
		return nil, err
	}
	prior.Approvers = approvers
	return &CreateResult{Approval: prior, AlreadyExisted: true}, nil
}

// validateCreate checks what can be checked without reading anything.
func validateCreate(in *CreateInput) error {
	if in.EnterpriseID == "" {
		return fmt.Errorf("approvals: enterprise id is required")
	}
	if strings.TrimSpace(in.RequestKey) == "" {
		// Without a key a retried create emails everyone twice, so it is required
		// rather than defaulted to a generated value — a server-generated key would
		// be different on every attempt and idempotent for nobody.
		return invalidRequest("request_key is required")
	}
	// Refused here, where every creation passes, so that a caller can neither take
	// a key the gateway will need nor make an approval look like one of its own.
	if strings.HasPrefix(in.RequestKey, GatewayRequestKeyPrefix) != (in.GatewayActionDigest != "") {
		return invalidRequest("request_key may not start with %q", GatewayRequestKeyPrefix)
	}
	if strings.TrimSpace(in.Title) == "" {
		return invalidRequest("title is required")
	}
	// Bounded here rather than left to the stored column, which would refuse an
	// over-long title with a storage error naming its own internals. Agents asking
	// questions routinely put the whole question in the title.
	if n := utf8.RuneCountInString(in.Title); n > MaxTitleLen {
		return invalidRequest("title is %d characters, over the maximum of %d; put the detail in summary", n, MaxTitleLen)
	}
	if n := utf8.RuneCountInString(in.Summary); n > MaxSummaryLen {
		return invalidRequest("summary is %d characters, over the maximum of %d", n, MaxSummaryLen)
	}
	if len(in.Approvers) == 0 {
		return invalidRequest("at least one approver is required")
	}
	if len(in.Approvers) > MaxApprovers {
		return invalidRequest("%d approvers exceeds the per-approval cap of %d", len(in.Approvers), MaxApprovers)
	}
	if err := validateKind(in); err != nil {
		return err
	}
	// An unrecognized rule is refused here rather than admitted under a default.
	if !ValidQuorum(in.Quorum) {
		return fmt.Errorf("%w: %q", ErrInvalidQuorum, in.Quorum)
	}
	// A recognized rule on the wrong kind is refused too: the pair is what the
	// decision path resolves under, and it must be one it can resolve.
	if !ValidKindRule(in.Kind, in.Quorum) {
		return invalidRequest("kind %s does not accept quorum %s", in.Kind, in.Quorum)
	}
	switch in.OnExpire {
	case OnExpireDeny, OnExpireExpire:
	case "":
		in.OnExpire = OnExpireDeny
		if in.Kind == KindQuestion {
			in.OnExpire = OnExpireExpire
		}
	default:
		return invalidRequest("unrecognized on_expire %q", in.OnExpire)
	}
	if in.Kind == KindQuestion && in.OnExpire == OnExpireDeny {
		// "Nobody answered" is not a refusal of "which?", and resolving it as
		// REJECTED would make it read like an approver declined.
		return invalidRequest("a question expires unanswered; on_expire DENY is not accepted")
	}
	if in.TTL <= 0 {
		in.TTL = DefaultTTL
	}
	if in.TTL > MaxTTL {
		// Stated in seconds because the request carries ttl_seconds.
		return invalidRequest("ttl_seconds %d exceeds the maximum of %d (30 days)",
			int64(in.TTL/time.Second), int64(MaxTTL/time.Second))
	}

	seen := make(map[string]bool, len(in.Approvers))
	for i := range in.Approvers {
		e := strings.ToLower(strings.TrimSpace(in.Approvers[i].Email))
		if e == "" || !strings.Contains(e, "@") {
			return invalidRequest("approver %d has no usable email", i)
		}
		if seen[e] {
			// One person, one token, one decision. A duplicated address under ALL
			// would otherwise let one human satisfy two shares of the quorum.
			return invalidRequest("approver %s is listed twice", e)
		}
		seen[e] = true
		in.Approvers[i].Email = e
		if in.Approvers[i].Channel == "" {
			in.Approvers[i].Channel = ChannelEmail
		}
		if in.Approvers[i].Channel != ChannelEmail {
			return invalidRequest("unsupported approver channel %q", in.Approvers[i].Channel)
		}
	}
	return nil
}

// validateKind normalizes and checks the kind and the question it carries, and
// selects a question's one permitted rule when none was named.
func validateKind(in *CreateInput) error {
	if in.Kind == "" {
		in.Kind = KindApproval
	}
	switch in.Kind {
	case KindApproval:
		if !in.Question.empty() {
			// Refused rather than dropped: the caller meant to ask something the
			// approval would never show.
			return invalidRequest("choices and free text are accepted only on kind QUESTION")
		}
		in.Question = nil
	case KindQuestion:
		if err := validateQuestion(in.Question); err != nil {
			return err
		}
		if in.Quorum == "" {
			in.Quorum = QuorumFirstAnswer
		}
	default:
		return invalidRequest("unrecognized kind %q", in.Kind)
	}
	return nil
}

// Creation limits. MaxApprovers is a cap that must exist — an approval addressing
// hundreds of people is a mail blast wearing a feature's clothes — rather than a
// number with deep justification.
const (
	// MaxTitleLen is the stored width of a title, in characters.
	MaxTitleLen = 256
	// MaxSummaryLen leaves room for a long explanation while keeping a runaway
	// agent from mailing a book.
	MaxSummaryLen = 16000
	MaxApprovers  = 25
	DefaultTTL    = 72 * time.Hour
	MaxTTL        = 30 * 24 * time.Hour
)

// mintToken issues one capability token for an approver and returns the raw value
// together with the mutation that records its hash.
//
// It is ADDITIVE by construction — an insert, never an update — and that is the
// whole redelivery story in one function. A retry or a resend calls this again and
// gets a second live token for the same approver, because hash-only storage means
// no node can re-render a token it did not mint. Nothing is invalidated: a message
// already in a mailbox keeps working, and the first copy the approver acts on
// spends their single decision, after which every sibling token resolves to an
// approver who has already decided.
//
// The raw value is returned to exactly one caller and travels to exactly one place —
// the message for this approver. It is never stored, logged, or returned by a read.
func mintToken(enterpriseID, approvalID, approverID string, expiresAt time.Time) (string, *spanner.Mutation, error) {
	raw, hash, err := token.NewApprovalToken()
	if err != nil {
		return "", nil, err
	}
	return raw, spanner.InsertMap("ApprovalTokens", map[string]any{
		"TokenHash":    hash,
		"EnterpriseId": enterpriseID,
		"ApprovalId":   approvalID,
		"ApproverId":   approverID,
		"ExpiresAt":    expiresAt,
		// One row per message that carries a link, which is what makes this table
		// the notification log the monthly ceiling counts.
		"CreatedAt": spanner.CommitTimestamp,
	}), nil
}

// resolvedApprover is one approver after membership and allowlist resolution.
type resolvedApprover struct {
	email    string
	userID   string
	external bool
	channel  string
}

// checkDecidable refuses a creation that could never reach its own threshold.
//
// IT IS EXPRESSED AS A COUNT COMPARISON, not as a single-approver special case,
// and that is what makes it inherit N-of-M unchanged: with a threshold of 3 and 4
// approvers, one of whom is the creator under the four-eyes rule, the check still
// asks "are there at least 3 approvers eligible to decide" and gets the right
// answer without knowing the rule's name.
func checkDecidable(in *CreateInput, resolved []resolvedApprover, required int64) error {
	for _, r := range resolved {
		if !r.external {
			continue
		}
		if in.RequireAuthenticatedDecider {
			// A non-member has no account to sign in with, so this approval
			// would list an approver who could never decide it.
			return fmt.Errorf("%w: %s", ErrExternalApproverNeedsAuth, r.email)
		}
		if !in.AllowExternalApprovers {
			// The tier gate. Checked here rather than as a capability on the whole
			// method, because refusing CreateApproval outright would also refuse the
			// ordinary case of asking your own colleague.
			return fmt.Errorf("%w: %s", ErrExternalApproversNotEntitled, r.email)
		}
	}

	eligible := int64(0)
	for _, r := range resolved {
		// Today the distinct-approver rule is the only thing that removes an
		// approver from consideration. Anything added later belongs here, before
		// the count, rather than as a second check somewhere else.
		if in.RequireDistinctApprover && in.CreatedByUserID != "" && r.userID == in.CreatedByUserID {
			continue
		}
		eligible++
	}
	if eligible < required {
		return fmt.Errorf("%w: %d eligible, %d required", ErrUndecidable, eligible, required)
	}
	return nil
}

// contentDigest covers every field that changes WHAT THE APPROVER IS ASKED.
//
// This is the lesson dsstore learned with commit fingerprints: a digest that omits
// a semantically significant field hands a replay the wrong receipt. So the
// approver set, the rule, the threshold, the expiry disposition, the lifetime, and
// both integrity flags are all in here — a caller that reuses a request key while
// changing any of them is asking a different question and is refused.
//
// WHAT IS DELIBERATELY NOT IN IT: the absolute deadline (the LIFETIME is, so a
// retry an hour later still matches), the notification fields (inert, and changing
// them changes nothing the approver sees), and RecordToMemory (a side effect of the
// answer, not part of the question).
//
// The approver set is sorted before hashing, so listing the same people in a
// different order is the same question.
func contentDigest(in *CreateInput, required int64, ttl time.Duration) string {
	emails := make([]string, 0, len(in.Approvers))
	for _, a := range in.Approvers {
		emails = append(emails, a.Email+"|"+a.Channel)
	}
	sort.Strings(emails)

	h := sha256.New()
	// Length-prefixed rather than delimiter-joined: two different field sets must
	// not be able to produce one byte string ("ab"+"c" vs "a"+"bc").
	write := func(parts ...string) {
		for _, p := range parts {
			fmt.Fprintf(h, "%d:%s|", len(p), p)
		}
	}
	write("v1", in.AgentID, in.Title, in.Summary, in.PayloadJSON, in.Quorum, in.OnExpire)
	write(emails...)
	fmt.Fprintf(h, "req=%d|ttl=%d|distinct=%t|authdecider=%t|",
		required, int64(ttl/time.Second), in.RequireDistinctApprover, in.RequireAuthenticatedDecider)
	// A question appends its kind and its question (design D5). An approval
	// appends nothing, so its input is byte-identical to before kinds existed and
	// every stored digest still matches its replay.
	if in.Kind == KindQuestion {
		write("kind", in.Kind)
		writeQuestion(write, in.Question)
	}
	return hex.EncodeToString(h.Sum(nil))
}
