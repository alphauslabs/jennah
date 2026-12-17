package approvals

import (
	"errors"
	"time"

	"cloud.google.com/go/spanner"
)

// Store is the approvals data layer over MainDB.
//
// readMaxStaleness mirrors authstore's: the one hot, unauthenticated read in this
// package (token resolution) may be served by a caller-local replica, and a MISS on
// that read is re-confirmed authoritatively before the link is called unusable.
// Everything else here reads strong — approvals are low-volume and
// correctness-sensitive, and a listing that misses the approval the caller just
// created is a worse trade than a cross-region read.
type Store struct {
	sc *spanner.Client

	// readMaxStaleness bounds the staleness of the first token-resolution read.
	// <= 0 means read strong, in which case there is nothing to confirm on a miss.
	readMaxStaleness time.Duration

	// now is the clock, injectable so expiry and backoff are testable without
	// sleeping. Nil means time.Now.
	now func() time.Time

	// onTokenRead, when set, reports the mode of every token-resolution read. A
	// TEST SEAM: the emulator serves every read from one process and cannot
	// manufacture a lagging replica, so the property under test is the read
	// PATTERN — one weak read on a hit, weak-then-strong on a miss — which is
	// otherwise unobservable. Nil in production.
	onTokenRead func(readMode)
}

// defaultReadMaxStaleness matches authstore's default: bounded staleness, the safe
// mode for a MIG far from the leader.
const defaultReadMaxStaleness = 15 * time.Second

// New returns a Store backed by sc (a client to MainDB).
func New(sc *spanner.Client) *Store {
	return &Store{sc: sc, readMaxStaleness: defaultReadMaxStaleness}
}

// SetReadMaxStaleness sets the token-resolution read mode. Called once at startup
// from the resolved config, alongside the equivalent authstore call.
func (s *Store) SetReadMaxStaleness(d time.Duration) { s.readMaxStaleness = d }

// SetClock installs a clock. Tests use it to cross an expiry boundary without
// sleeping; production leaves it nil.
func (s *Store) SetClock(fn func() time.Time) { s.now = fn }

func (s *Store) clock() time.Time {
	if s.now != nil {
		return s.now()
	}
	return time.Now()
}

// readMode selects the freshness of one read. Same two-value shape as authstore's
// and agentstore's, and deliberately an ARGUMENT rather than a store property: both
// of those packages produced the same defect when the mode was baked in, because
// every read then inherited bounded staleness including the ones whose ANSWER a
// caller can contradict from their own completed write.
type readMode int

const (
	// readWeak reads at the configured bounded staleness. Sound for an answer that
	// FINDS its row.
	readWeak readMode = iota
	// readStrong reads the latest committed state. Required before an ABSENCE may
	// be reported.
	readStrong
)

func (m readMode) String() string {
	if m == readWeak {
		return "weak"
	}
	return "strong"
}

// tokenRead returns a single-use read-only transaction for token resolution in the
// requested mode. readWeak collapses to strong when readMaxStaleness <= 0, which is
// what strongByDefault reports: there is nothing to confirm when the first read was
// already authoritative.
func (s *Store) tokenRead(m readMode) *spanner.ReadOnlyTransaction {
	if s.onTokenRead != nil {
		s.onTokenRead(m)
	}
	txn := s.sc.Single()
	if m == readWeak && s.readMaxStaleness > 0 {
		txn = txn.WithTimestampBound(spanner.MaxStaleness(s.readMaxStaleness))
	}
	return txn
}

// strongByDefault reports whether readWeak is already strong for this deployment.
func (s *Store) strongByDefault() bool { return s.readMaxStaleness <= 0 }

// snapshot returns a MULTI-USE read-only transaction, for the read paths that issue
// more than one query.
//
// `Single()` is single-use — a second query on it fails with "cannot use a closed
// transaction" — so a read path that issues several queries and needs them to see
// ONE snapshot needs this.
//
// The cost is an explicit BeginTransaction round trip, which the Spanner client
// issues eagerly for a multi-use read-only transaction. So a read that can be ONE
// statement should be, and run on `Single()` instead: Get, DescribeByToken, and
// List read an approval with its approvers and decisions as nested arrays in one
// statement (batch-approval-reads), which keeps the one-instant property without
// this hop. Token resolution, the one hot unauthenticated read, also uses a
// single-use transaction (see tokenRead).
//
// Callers must Close it.
func (s *Store) snapshot() *spanner.ReadOnlyTransaction { return s.sc.ReadOnlyTransaction() }

// Approval statuses, as PERSISTED in Approvals.Status. These strings are the
// stored form and must not be renamed without a migration.
//
// PENDING is the only non-terminal value. The other four never change once
// reached — not by a decision, not by a sweep, not by an operator path, because
// none exists.
const (
	StatusPending   = "PENDING"
	StatusApproved  = "APPROVED"
	StatusRejected  = "REJECTED"
	StatusExpired   = "EXPIRED"
	StatusCancelled = "CANCELLED"
	// StatusAnswered is a question that received its answer. Only kind QUESTION
	// reaches it.
	StatusAnswered = "ANSWERED"
)

// IsTerminal reports whether a status can still change. Everything that is not
// PENDING is terminal, INCLUDING a status this build does not recognize — an
// unknown status is not treated as open for business.
func IsTerminal(status string) bool { return status != StatusPending }

// Quorum rules, as persisted in Approvals.Quorum.
//
// N-of-M is deliberately not here. Adding it is a new accepted value plus a
// validation range, and NOTHING in the counting path: resolution already compares
// recorded approvals against the stored RequiredApprovals.
const (
	QuorumAnyOne = "ANY_ONE"
	QuorumAll    = "ALL"
	// QuorumFirstAnswer is the rule of a question: the first answer is terminal.
	// Stored as the quorum so a node that predates questions, which refuses any
	// rule it does not recognize, can never resolve one (see ValidKindRule).
	QuorumFirstAnswer = "FIRST_ANSWER"
)

// ValidQuorum reports whether the platform accepts a rule.
//
// EVERY ACCEPTED RULE IS MATCHED EXPLICITLY, and that is a hard requirement rather
// than a style choice: the platform runs as a rolling fleet, so a node will read
// approvals written by a node one version newer. A path that inferred a rule by
// exclusion — reading "not ANY_ONE" as ALL — would resolve an N_OF_M approval as if
// every approver had to agree, or as if one were enough, and record a decision
// nobody authorized. There is a guard test (TestNoRuleIsInferredByExclusion) that
// reads this package's source looking for exactly that shape.
func ValidQuorum(q string) bool {
	switch q {
	case QuorumAnyOne, QuorumAll, QuorumFirstAnswer:
		return true
	default:
		return false
	}
}

// RequiredFor returns the approval threshold a rule implies for an approver set of
// the given size: 1 for ANY_ONE, all of them for ALL. ok is false for a rule the
// platform does not accept — the caller must refuse rather than pick a default.
//
// This function runs at CREATION ONLY. The decision path never calls it; it reads
// the stored RequiredApprovals instead, which is what keeps a rolling deploy from
// re-deriving a threshold under a rule name it does not know.
func RequiredFor(quorum string, approvers int) (int64, bool) {
	switch quorum {
	case QuorumAnyOne:
		return 1, true
	case QuorumAll:
		return int64(approvers), true
	case QuorumFirstAnswer:
		return 1, true
	default:
		return 0, false
	}
}

// Expiry dispositions, as persisted in Approvals.OnExpire.
//
// There is no third value, and there never will be one that approves. An
// auto-approve-on-timeout disposition is not offered at any tier, in any
// configuration — the alternative is approving things nobody saw.
const (
	OnExpireDeny   = "DENY"   // resolve as REJECTED: the deadline is the refusal
	OnExpireExpire = "EXPIRE" // resolve as EXPIRED: nobody answered, distinguishably
)

// TerminalOnExpiry returns the status an undecided approval takes at its deadline.
// An unrecognized disposition denies, which is the fail-closed direction.
func TerminalOnExpiry(onExpire string) string {
	if onExpire == OnExpireExpire {
		return StatusExpired
	}
	return StatusRejected
}

// Decision values, as persisted in ApprovalDecisions.Decision.
const (
	DecisionApprove = "APPROVE"
	DecisionReject  = "REJECT"
	// DecisionAnswer is an answer to a question; the decision row carries it.
	DecisionAnswer = "ANSWER"
)

// Delivery states, as persisted in ApprovalApprovers.DeliveryState.
const (
	// DeliveryPending: owed but not accepted by a provider — not yet attempted, or
	// awaiting a retry after a transient failure.
	DeliveryPending = "PENDING"
	// DeliveryDelivered: accepted by the provider. Handoff, not proof of arrival;
	// nothing here processes bounces.
	DeliveryDelivered = "DELIVERED"
	// DeliveryFailed: terminally undeliverable. LastDeliveryError is retained.
	DeliveryFailed = "FAILED"
)

// Notification channels, as persisted in ApprovalApprovers.Channel.
const ChannelEmail = "EMAIL"

// Allowlist entry kinds, as persisted in ApproverAllowlist.Kind.
const (
	AllowlistEmail  = "EMAIL"
	AllowlistDomain = "DOMAIN"
)

// Approval is one request put to humans.
type Approval struct {
	EnterpriseID  string
	ApprovalID    string
	AgentID       string
	RequestKey    string
	ContentDigest string

	// Kind is KindApproval or KindQuestion, or as stored when this build does not
	// recognize it (then ValidKindRule refuses every decision).
	Kind string
	// Question is set for kind QUESTION.
	Question *Question
	// Answer is the resolving answer of an ANSWERED question, assembled on read
	// from its decision row. Nil otherwise.
	Answer *Answer

	Title       string
	Summary     string
	PayloadJSON string

	Quorum                      string
	RequiredApprovals           int64
	ApprovalsRecorded           int64
	RequireDistinctApprover     bool
	RequireAuthenticatedDecider bool
	RecordToMemory              bool

	// Status as STORED. Callers must not read this directly to decide whether an
	// approval is still answerable — use EffectiveStatus, which applies expiry at
	// read so correctness never waits on the sweep.
	Status    string
	DecidedAt time.Time

	CreatedByUserID string
	CreatedByKeyID  string
	CreatedAt       time.Time
	ExpiresAt       time.Time
	OnExpire        string

	// Recorded at creation, returned on read, interpreted by nothing.
	NotifyRunID      string
	NotifySignalName string

	Approvers []*Approver
}

// EffectiveStatus is the approval's status as of now, with expiry applied.
//
// THIS IS THE ONLY STATUS A CALLER SHOULD ACT ON. A stored PENDING past the
// deadline is terminal from that instant, whether or not the sweep has
// materialized it — the sweep flips a column and drives notifications; it does not
// decide anything. Every read path and the decision transaction itself go through
// here, so an approval cannot be answered after its deadline even on a node that
// has never run a sweep.
func (a *Approval) EffectiveStatus(now time.Time) string {
	if a.Status != StatusPending {
		return a.Status
	}
	if !a.ExpiresAt.IsZero() && !now.Before(a.ExpiresAt) {
		return TerminalOnExpiry(a.OnExpire)
	}
	return StatusPending
}

// Expired reports whether the deadline has passed, independent of what the stored
// status says.
func (a *Approval) Expired(now time.Time) bool {
	return !a.ExpiresAt.IsZero() && !now.Before(a.ExpiresAt)
}

// Approver is one human asked, together with the delivery state of their
// notification. The capability token is never carried here — only its hash is
// stored, and that hash never leaves the store.
type Approver struct {
	ApproverID string
	Email      string
	UserID     string
	IsExternal bool
	Channel    string

	TokenSpentAt time.Time

	DeliveryState     string
	DeliveryAttempts  int64
	LastDeliveryError string
	LastAttemptAt     time.Time
	DeliverAfter      time.Time
}

// Decided reports whether this approver has already spent their token. Spending
// the token and recording the decision are the same transaction, so there is no
// state where one happened and not the other.
func (a *Approver) Decided() bool { return !a.TokenSpentAt.IsZero() }

// Decision is one recorded answer. Append-only: nothing in this package updates or
// deletes one.
type Decision struct {
	DecisionID  string
	ApproverID  string
	Decision    string
	Comment     string
	DecidedAt   time.Time
	ActorUserID string
	ViaToken    bool
	SourceIP    string
	UserAgent   string
	SeenDigest  string
	// Answer is set when Decision is DecisionAnswer.
	Answer *Answer
}

// AllowlistEntry is one non-member address or domain this enterprise's agents may
// put approvals to.
type AllowlistEntry struct {
	EntryID       string
	Kind          string
	Value         string
	AddedByUserID string
	CreatedAt     time.Time
}

// TokenRef is what a presented capability token resolves to: the approval and
// approver it was minted for. It grants nothing on its own — every authority check
// re-reads the approver row and its parent approval.
type TokenRef struct {
	EnterpriseID string
	ApprovalID   string
	ApproverID   string
	ExpiresAt    time.Time
}

var (
	// ErrNotFound is an approval that does not exist, or exists under another
	// enterprise. The two are deliberately indistinguishable to a caller.
	ErrNotFound = errors.New("approval not found")

	// ErrRequestKeyConflict is a replayed request key carrying DIFFERENT content.
	// Not a hand-back of the earlier receipt: the caller asked a different
	// question under a key that already names one.
	ErrRequestKeyConflict = errors.New("request key already used with different content")

	// ErrTokenUnusable covers every reason a presented token cannot be spent —
	// unknown, expired, already spent, or belonging to a decided or cancelled
	// approval. ONE error for all of them, on purpose: distinguishing them lets a
	// caller probe which tokens exist.
	ErrTokenUnusable = errors.New("this link is no longer usable")

	// ErrAlreadyDecided is a decision presented against a terminal approval,
	// including one whose presented value matches the recorded outcome.
	ErrAlreadyDecided = errors.New("already decided")

	// ErrNotPending is a cancel (or resend) against an approval that is no longer
	// pending.
	ErrNotPending = errors.New("approval is not pending")

	// ErrNotApproved is a use of an approval that is not approved, or no longer.
	ErrNotApproved = errors.New("approval is not approved")

	// ErrAlreadyUsed is a use of an approval that has already admitted its call.
	ErrAlreadyUsed = errors.New("approval was already used")

	// ErrInvalidQuorum is a rule the platform does not accept, at creation; or a
	// STORED rule this build does not recognize, at decision time. Both fail
	// closed rather than defaulting.
	ErrInvalidQuorum = errors.New("unrecognized quorum rule")

	// ErrInvalidRequest is a creation refused for its own content (a missing field,
	// a cap exceeded, a duplicate approver). Returned as an *InvalidRequestError,
	// which carries the caller-facing reason.
	ErrInvalidRequest = errors.New("invalid request")

	// ErrThresholdMismatch is an explicitly-supplied required-approvals count that
	// disagrees with the rule's derived value.
	ErrThresholdMismatch = errors.New("required_approvals disagrees with the quorum rule")

	// ErrUndecidable is a creation whose eligible approvers are fewer than its
	// threshold — an approval nobody could resolve.
	ErrUndecidable = errors.New("fewer eligible approvers than required approvals")

	// ErrApproverNotAddressable is an email that is neither a member's nor on the
	// enterprise's approver allowlist. The caller-facing error names the address.
	ErrApproverNotAddressable = errors.New("approver address is not addressable by this enterprise")

	// ErrExternalApproverNeedsAuth is require_authenticated_decider together with a
	// non-member approver: an approval its own approver could never decide.
	ErrExternalApproverNeedsAuth = errors.New("an external approver cannot be required to authenticate")

	// ErrExternalApproversNotEntitled is a non-member approver on a tier that does
	// not grant them. Distinct from ErrApproverNotAddressable, because the two need
	// different answers: the allowlist error is fixed by an administrator adding an
	// entry, this one by changing plan.
	ErrExternalApproversNotEntitled = errors.New("this plan cannot address approvers outside the enterprise")

	// ErrNotAnApprover is an authenticated caller deciding an approval they are not
	// listed on — enterprise admin or not.
	ErrNotAnApprover = errors.New("caller is not a listed approver on this approval")

	// ErrDistinctApproverRequired is the creating user deciding their own approval
	// under the four-eyes rule.
	ErrDistinctApproverRequired = errors.New("the requester may not decide their own request (distinct-approver rule)")

	// ErrAuthenticatedDeciderRequired is the capability-token path used on an
	// approval that refuses it.
	ErrAuthenticatedDeciderRequired = errors.New("this approval must be decided by a signed-in approver")
)

// nullTime converts a Spanner nullable timestamp to a plain time, with NULL as the
// zero value. Every nullable timestamp in this package reads back through here, so
// "unset" has one representation.
func nullTime(t spanner.NullTime) time.Time {
	if !t.Valid {
		return time.Time{}
	}
	return t.Time
}

// nullString converts a Spanner nullable string, with NULL as "".
func nullString(s spanner.NullString) string {
	if !s.Valid {
		return ""
	}
	return s.StringVal
}

// timeParam renders a time for binding, mapping the zero value to NULL so a
// cleared work marker is genuinely absent from a NULL_FILTERED index rather than
// present with a far-past value.
func timeParam(t time.Time) spanner.NullTime {
	if t.IsZero() {
		return spanner.NullTime{}
	}
	return spanner.NullTime{Time: t, Valid: true}
}

// stringParam maps "" to NULL, so an absent agent id does not occupy the
// request-key uniqueness index as an empty string distinct from NULL.
func stringParam(s string) spanner.NullString {
	if s == "" {
		return spanner.NullString{}
	}
	return spanner.NullString{StringVal: s, Valid: true}
}
