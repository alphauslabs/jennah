package approvals

import (
	"context"
	"time"
)

// Backend is the backend-neutral interface for the approvals control-plane
// store. Both the Cloud Spanner Store and internal/approvals/postgres.Store
// implement Backend and are verified by internal/approvals/conformance.
type Backend interface {
	SetClock(fn func() time.Time)

	Create(ctx context.Context, in CreateInput) (*CreateResult, error)
	Get(ctx context.Context, enterpriseID, approvalID string) (*GetResult, error)
	List(ctx context.Context, enterpriseID string, f ListFilter, pageSize int32, pageToken string) (*ListPage, error)

	ResolveToken(ctx context.Context, raw string) (*TokenRef, error)
	DescribeByToken(ctx context.Context, rawToken string) (*DescribeResult, error)
	Decide(ctx context.Context, in DecideInput) (*DecideResult, error)
	Cancel(ctx context.Context, enterpriseID, approvalID string) (*Approval, error)

	// LatestByGatewayAction returns the newest approval the gateway created for the
	// call with this digest, or nil when it has not asked yet.
	LatestByGatewayAction(ctx context.Context, enterpriseID, digest string) (*GatewayApproval, error)
	// UseGatewayApproval marks that approval as having admitted its call. Of any
	// number of concurrent uses exactly one succeeds; the others get ErrAlreadyUsed.
	// It returns ErrNotApproved unless the approval is approved and unexpired.
	UseGatewayApproval(ctx context.Context, enterpriseID, approvalID, digest string) error

	ClaimDeliveries(ctx context.Context, limit int) ([]*Delivery, error)
	ClaimApproval(ctx context.Context, enterpriseID, approvalID string, approverIDs []string) ([]*Delivery, error)
	MarkDelivered(ctx context.Context, enterpriseID, approvalID, approverID string) error
	MarkFailed(ctx context.Context, enterpriseID, approvalID, approverID string, attempts int64, kind DeliveryFailure, cause error) error
	ReleaseClaims(ctx context.Context, claims []*Delivery) (int, error)
	Resend(ctx context.Context, enterpriseID, approvalID, approverID string) ([]*Approver, error)
	ClaimExpiries(ctx context.Context, limit int) (int, error)

	CountPending(ctx context.Context, enterpriseID string) (int64, error)
	DeleteEnterprise(ctx context.Context, enterpriseID string) error
	CountNotificationsThisMonth(ctx context.Context, enterpriseID string) (int64, error)

	AddAllowlistEntry(ctx context.Context, enterpriseID, kind, value, addedByUserID string) (*AllowlistEntry, error)
	RemoveAllowlistEntry(ctx context.Context, enterpriseID, entryID string) error
	ListAllowlist(ctx context.Context, enterpriseID string, pageSize int32, pageToken string) ([]*AllowlistEntry, string, error)
	IsAddressable(ctx context.Context, enterpriseID, email string) (addressable, external bool, err error)
}

var _ Backend = (*Store)(nil)

// Shared pure-Go helpers exported for alternative storage drivers (such as
// internal/approvals/postgres) so validation, digests, quorum rules, delivery
// reasons, and opaque page tokens never diverge between backends.

// ResolvedApprover is one approver after membership and allowlist resolution.
type ResolvedApprover struct {
	Email    string
	UserID   string
	External bool
	Channel  string
}

// ValidateCreateInput validates and normalizes a CreateInput before database work.
func ValidateCreateInput(in *CreateInput) error { return validateCreate(in) }

// ComputeContentDigest computes the canonical idempotency digest for a creation.
func ComputeContentDigest(in *CreateInput, required int64, ttl time.Duration) string {
	return contentDigest(in, required, ttl)
}

// CheckDecidableApprovers refuses a creation that cannot reach its own threshold.
func CheckDecidableApprovers(in *CreateInput, resolved []ResolvedApprover, required int64) error {
	internal := make([]resolvedApprover, len(resolved))
	for i, r := range resolved {
		internal[i] = resolvedApprover{
			email:    r.Email,
			userID:   r.UserID,
			external: r.External,
			channel:  r.Channel,
		}
	}
	return checkDecidable(in, internal, required)
}

// DecisionAllowedForKind reports whether decision is accepted for kind.
func DecisionAllowedForKind(kind, decision string) bool { return decisionAllowed(kind, decision) }

// ResolvingDecisionForKind returns the resolving decision value and terminal
// status for kind.
func ResolvingDecisionForKind(kind string) (decision, resolved string, ok bool) {
	return resolvingDecision(kind)
}

// ValidateQuestionAnswer validates a submitted answer against the stored question.
func ValidateQuestionAnswer(q *Question, a *Answer) (*Answer, error) { return validateAnswer(q, a) }

// DecodeQuestionJSON decodes Approvals.QuestionJson.
func DecodeQuestionJSON(s string) (*Question, error) { return decodeQuestion(s) }

// DecodeAnswerJSON decodes ApprovalDecisions.AnswerJson.
func DecodeAnswerJSON(s string) (*Answer, error) { return decodeAnswer(s) }

// AnswerFromDecisions extracts the resolving Answer for an ANSWERED question.
func AnswerFromDecisions(a *Approval, decisions []*Decision) *Answer {
	return answerFrom(a, decisions)
}

// ResolveDeciderApprover resolves the approver row for a token or authenticated user.
func ResolveDeciderApprover(a *Approval, approvers []*Approver, ref *TokenRef, actorUserID string) (*Approver, error) {
	return resolveDecider(a, approvers, ref, actorUserID)
}

// EmailDomainOf returns the lower-cased domain part of an email address, or "".
func EmailDomainOf(email string) string { return emailDomain(email) }

// NormalizeAllowlist validates and normalizes an allowlist entry value.
func NormalizeAllowlist(kind, value string) (string, error) {
	return normalizeAllowlistValue(kind, value)
}

// DeliveryFailureReason returns the caller-facing failure message for kind.
func DeliveryFailureReason(kind DeliveryFailure, terminal bool) string {
	return deliveryReason(kind, terminal)
}

// DeliveryBackoff returns the retry delay before attempt attempts+1.
func DeliveryBackoff(attempts int64) time.Duration { return backoffFor(attempts) }

// DeliveryClaimUntil returns the truncated DeliverAfter claim hold timestamp.
func DeliveryClaimUntil(now time.Time) time.Time { return claimUntil(now) }

// NewInvalidRequestError constructs a caller-facing *InvalidRequestError.
func NewInvalidRequestError(format string, a ...any) error { return invalidRequest(format, a...) }

// EncodeAllowlistCursor encodes an allowlist pagination cursor.
func EncodeAllowlistCursor(v string) string { return encodeCursor(v) }

// DecodeAllowlistCursor decodes an allowlist pagination cursor.
func DecodeAllowlistCursor(tok string) (string, error) { return decodeCursor(tok) }

// SettlementStartID is the exclusive initial ApprovalID used with DecidedAfter.
const SettlementStartID = settlementStartID

// ListCursor represents a decoded approval listing page token.
type ListCursor struct {
	Settlement bool
	At         time.Time
	ID         string
}

// DecodeListCursor parses a newest-first or settlement-order page token.
func DecodeListCursor(tok string) (*ListCursor, error) {
	p, err := decodeListToken(tok)
	if err != nil {
		return nil, err
	}
	return &ListCursor{Settlement: p.settlement, At: p.at, ID: p.id}, nil
}

// Encode renders c as an opaque page token matching the Spanner driver's format.
func (c *ListCursor) Encode() string {
	return (&listPosition{settlement: c.Settlement, at: c.At, id: c.ID}).encode()
}
