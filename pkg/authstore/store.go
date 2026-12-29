// Package authstore is the control-plane data layer over Spanner MainDB: users,
// social identities, enterprises, memberships, refresh sessions, and CLI oauth
// flow state. It holds no provider (OAuth2/OIDC) logic — that lives in the auth
// RPC handlers; this package only reads and writes the tables defined in ddl.go.
package authstore

import (
	"context"
	"crypto/rand"
	"errors"
	"strings"
	"sync"
	"time"

	"cloud.google.com/go/spanner"
	"github.com/alphauslabs/jennah/pkg/aesgcm"
	"github.com/alphauslabs/jennah/pkg/authz"
	"github.com/alphauslabs/jennah/pkg/cpcache"
	"github.com/alphauslabs/jennah/pkg/entitlements"
	"github.com/golang/glog"
	"github.com/google/uuid"
	"google.golang.org/api/iterator"
	"google.golang.org/grpc/codes"
)

// Membership roles. Exactly one root per enterprise (its creator/owner).
const (
	RoleRoot   = "root"
	RoleAdmin  = "admin"
	RoleMember = "member"
)

// Invitation states, persisted in Invitations.Status. An invite starts pending
// and moves once to accepted (consumed) or revoked; both are terminal.
const (
	InviteStatusPending  = "pending"
	InviteStatusAccepted = "accepted"
	InviteStatusRevoked  = "revoked"
)

// InviteTTL is how long a pending invitation stays acceptable before it expires.
const InviteTTL = 7 * 24 * time.Hour

// isGrantableRole reports whether a role may be granted by invite or role-change.
// root is never grantable — an enterprise has exactly one root, set at signup.
func isGrantableRole(r string) bool { return r == RoleAdmin || r == RoleMember }

// TrialDuration is the trial window granted to every enterprise at creation: 30
// days at Pro's allowances, after which the enterprise is on Free rather than
// blocked (add-free-tier). The deadline (creation + TrialDuration) is stamped once
// and never recomputed, so changing this length never moves a deadline already
// stamped.
const TrialDuration = 30 * 24 * time.Hour

// Device-grant states. Pending/Approved/Denied are persisted in the
// DeviceGrants.Status column; Expired is a poll-time-only sentinel returned by
// PollDeviceGrant (never stored) so the RPC layer can map it to STATUS_EXPIRED.
const (
	DeviceStatusPending  = "pending"
	DeviceStatusApproved = "approved"
	DeviceStatusDenied   = "denied"
	DeviceStatusExpired  = "expired"
)

// deviceUserCodeAlphabet excludes visually ambiguous characters (no 0/O, 1/I/L)
// so a user can read the code off one screen and type it into another.
const deviceUserCodeAlphabet = "ABCDEFGHJKMNPQRSTUVWXYZ23456789"

var (
	// ErrNotMember is returned by RoleFor when the user has no membership in the enterprise.
	ErrNotMember = errors.New("user is not a member of the enterprise")
	// ErrNoMembership is returned when a user has no memberships at all (should not happen post-signup).
	ErrNoMembership = errors.New("user has no memberships")
	// ErrStateExpired is returned when an OAuth state row is missing or past its TTL.
	ErrStateExpired = errors.New("oauth state expired")
	// ErrSessionInvalid is returned when a refresh session is missing, expired, or revoked.
	ErrSessionInvalid = errors.New("session invalid")
	// ErrUserNotFound is returned when a user id resolves to no Users row.
	ErrUserNotFound = errors.New("user not found")
	// ErrEnterpriseNotFound is returned when an enterprise id resolves to no Enterprises row.
	ErrEnterpriseNotFound = errors.New("enterprise not found")
	// ErrLexicalNotEnabled refuses recording lexical-channel READINESS for an
	// enterprise that has not adopted the channel (add-hybrid-retrieval). Ready
	// without enabled is a state the read path would serve while the commit path was
	// not indexing new chunks, so it is refused rather than merely avoided by
	// convention.
	ErrLexicalNotEnabled = errors.New("the enterprise has not enabled the lexical channel")
	// ErrDeviceGrantNotFound is returned when a device grant is missing, expired,
	// or already collected.
	ErrDeviceGrantNotFound = errors.New("device grant not found or expired")
	// ErrAPIKeyInvalid is returned by ResolveAPIKey when a presented key is
	// unknown, revoked, expired, or its enterprise no longer exists.
	ErrAPIKeyInvalid = errors.New("api key invalid")
	// ErrAPIKeyNotFound is returned by RevokeAPIKey when the key does not exist in
	// the caller's enterprise.
	ErrAPIKeyNotFound = errors.New("api key not found")
	// ErrInvalidRole is returned when a grant/role-change targets a role other
	// than admin or member (root is never grantable).
	ErrInvalidRole = errors.New("role must be admin or member")
	// ErrAlreadyMember is returned by InviteMember when the invited email already
	// belongs to a member of the enterprise.
	ErrAlreadyMember = errors.New("email already belongs to a member of the enterprise")
	// ErrSeatCeilingReached is returned by AcceptInvitation when granting the
	// membership would put the enterprise over its tier's seat ceiling. It is checked
	// at accept time (not only at invite time) because accepting is the moment a seat
	// is actually taken: several invites issued under the ceiling can all be accepted,
	// and only a check here — inside the granting transaction — can bound the total.
	ErrSeatCeilingReached = errors.New("enterprise is at its seat ceiling")
	// ErrInvitePending is returned by InviteMember when a pending invitation for
	// the same (enterprise, email) already exists.
	ErrInvitePending = errors.New("a pending invitation already exists for this email")
	// ErrInvitationInvalid is returned by AcceptInvitation when the presented
	// token matches no invitation, or one that is expired, revoked, or already used.
	ErrInvitationInvalid = errors.New("invitation not found, expired, revoked, or already used")
	// ErrInvitationNotFound is returned by RevokeInvitation when the invitation
	// does not exist in the caller's enterprise.
	ErrInvitationNotFound = errors.New("invitation not found")
	// ErrRootImmutable is returned when an operation would demote, remove, or
	// duplicate an enterprise's root membership.
	ErrRootImmutable = errors.New("the enterprise root cannot be changed or removed")
	// ErrNotRoot is returned by TransferRoot when the caller is not the enterprise's
	// live root. Distinct from ErrRootImmutable: that one means "this operation may
	// never touch the root", while this one means "only the root may do this".
	ErrNotRoot = errors.New("the caller is not the enterprise root")
	// ErrSameUser is returned by TransferRoot when the target is the caller — a
	// transfer to yourself is a no-op the caller almost certainly did not intend.
	ErrSameUser = errors.New("the transfer target is the caller")
	// ErrSingleRootViolation means a write would have left an enterprise with two
	// live roots and was rejected by the MembershipsSingleRoot index at commit.
	//
	// No caller should ever see this: every membership and transfer path checks the
	// invariant inside its transaction and returns a meaningful error (ErrRootImmutable,
	// ErrNotRoot, ...) first. Reaching the index means a writer skipped those checks,
	// so this is a bug in this package, not caller error — it is mapped to Internal at
	// the RPC edge, and the raw Spanner text is logged rather than returned.
	ErrSingleRootViolation = errors.New("write would leave two roots in one enterprise")
)

// singleRootIndex is the UNIQUE NULL_FILTERED index that enforces the single-root
// invariant in the schema (see DDL). Matched by name in mapSingleRootViolation.
const singleRootIndex = "MembershipsSingleRoot"

// Store is the control-plane data layer, backed by a Spanner client to MainDB.
//
// When a control-plane cache is wired in (UseCache), the security-sensitive hot
// resolvers — ResolveAPIKey and ResolveForUser — become cache-first with Spanner
// fall-through on miss, subject to a per-entry re-validation TTL (the D8
// staleness budget) so a revoked credential can never be honored from cache
// beyond the budget even if its invalidation delta was dropped. The *Check maps
// record the last time this node re-validated an entry against Spanner (a cache
// hit is served only while that check is within the budget).
type Store struct {
	sc              *spanner.Client
	cache           *cpcache.Cache // nil when the cache feature is disabled
	stalenessBudget time.Duration  // D8 TTL for the sensitive resolvers
	keyCheck        sync.Map       // keyHash -> time.Time last Spanner re-validation
	mbrCheck        sync.Map       // MembershipKey -> time.Time last Spanner re-validation
	roleCheck       sync.Map       // RoleKey -> time.Time last Spanner re-validation
	touchSeen       sync.Map       // keyID -> time.Time last LastUsedAt write (touch coalescing)
	// activitySeen coalescing map for enterprise LastActiveAt updates.
	activitySeen sync.Map // enterpriseID -> time.Time last LastActiveAt write (coalescing)

	// rotCol* cache whether the optional Sessions.RotatedAt column exists in the
	// live schema (missing until `jennah migrate` runs). A positive result is
	// kept for the life of the process; a negative result is re-checked after
	// rotationColumnRecheck so a live migration takes effect without a restart.
	rotColMu      sync.Mutex
	rotColKnown   bool
	rotColPresent bool
	rotColChecked time.Time
	clock         func() time.Time

	// touchCoalesceWindow bounds how often a single key's LastUsedAt is written
	// back. TouchAPIKey fires on every API-key-authenticated request; each write
	// is a control-plane mutation that commits through the Paxos leader (nam), so
	// without coalescing an API-key-heavy client generates one cross-region write
	// per request. Collapsing to at most one write per key per window turns that
	// churn into a trickle; the cost is that LastUsedAt is only accurate to within
	// the window, which is fine for a best-effort, purely informational timestamp.
	// Defaulted by New and overridable via SetTouchCoalesceWindow (config-driven).
	touchCoalesceWindow time.Duration

	// readMaxStaleness is the read mode for the cache-fronted hot resolvers
	// (ResolveAPIKey, ResolveForUser — see controlPlaneRead). When > 0 they
	// read at bounded staleness of this duration, served by a caller-local replica
	// with no cross-region hop to the nam leader; when <= 0 they read strong. A
	// weak read is the right default for a MIG far from the leader (e.g. asia); a
	// leader-local deployment (e.g. a US MIG co-located with nam) may prefer strong
	// for up-to-the-moment reads at near-zero latency. Defaulted by New, overridden
	// from config via SetReadMaxStaleness.
	readMaxStaleness time.Duration

	// onControlPlaneRead, when set, is called with the mode of every read issued
	// through controlPlaneRead. A TEST SEAM: the emulator serves every read from
	// one process and cannot manufacture a lagging replica, so the property under
	// test is the read PATTERN — one weak read when the row is found, a weak read
	// followed by one strong confirmation when it is not — which is otherwise
	// unobservable. Nil in production.
	onControlPlaneRead func(readMode)

	// publishKey, when set, publishes a newly minted API key to the fleet's
	// control-plane cache (apply locally + broadcast) so other nodes can resolve it
	// without waiting for the leader's next poll. Injected at startup because the
	// broadcast lives in jennah/fleet and this package must not import upward.
	//
	// Best-effort by construction: a publish that is dropped leaves the key to
	// arrive by the leader's poll, with the periodic reload behind that. It NARROWS
	// the mint-to-use window; it does not close it.
	//
	// This is the whole reason key resolution needs no confirming read. That path
	// runs PRE-AUTH — any party can present an arbitrary bearer token and drive it,
	// and nothing rate-limits it — so a confirming read there would let an
	// anonymous caller pull control-plane reads toward the leader region. The cost
	// belongs on the mint (rare, authenticated, already writing to Spanner).
	publishKey func(cpcache.Delta)
}

// SetKeyPublisher installs the mint-time key publisher (see the publishKey
// field). Called once at startup when the control-plane cache is enabled; left
// nil, the mint simply relies on the leader's poll, which is today's behaviour.
//
// It takes a cpcache.Delta rather than an authstore-specific struct because this
// package already depends on cpcache: a translation type would add a second place
// for the published row's field set to drift from what the resolver reads.
func (s *Store) SetKeyPublisher(fn func(cpcache.Delta)) { s.publishKey = fn }

// defaultTouchCoalesceWindow is the fallback LastUsedAt write-back gap when the
// store is built without an explicit override (New). Kept in sync with the
// config default (app.defaultCacheTouchCoalesceWindow).
const defaultTouchCoalesceWindow = 5 * time.Minute

// defaultReadMaxStaleness is the fallback read mode for the hot resolvers: a
// bounded-staleness (weak) read, the safe default for a leader-remote MIG. Kept
// in sync with the config default (app.defaultCacheReadMaxStaleness).
const defaultReadMaxStaleness = 15 * time.Second

// New returns a Store backed by sc (a client to MainDB).
func New(sc *spanner.Client) *Store {
	return &Store{sc: sc, touchCoalesceWindow: defaultTouchCoalesceWindow, readMaxStaleness: defaultReadMaxStaleness}
}

// SetReadMaxStaleness sets the read mode for the cache-fronted hot resolvers (see
// the readMaxStaleness field). Called once at startup from the resolved config.
// A positive d selects bounded staleness of that duration; d <= 0 selects strong
// reads. A leader-local deployment sets it to 0 to opt into strong reads.
func (s *Store) SetReadMaxStaleness(d time.Duration) { s.readMaxStaleness = d }

// SetClock overrides the clock used for schema-cache re-check intervals (nil
// restores time.Now). Intended for tests.
func (s *Store) SetClock(fn func() time.Time) {
	s.rotColMu.Lock()
	s.clock = fn
	s.rotColMu.Unlock()
}

func (s *Store) nowClock() time.Time {
	if s.clock != nil {
		return s.clock()
	}
	return time.Now()
}

// readMode selects the freshness of one control-plane read.
//
// It is an argument rather than a property of a conveniently-named accessor
// deliberately. When the mode was baked in, every cache fall-through read
// inherited bounded staleness — including the ones whose ANSWER a caller can
// contradict from their own completed write. `agentstore` had the same accessor
// shape and produced the same defect independently, which is why the fix here is
// the same shape. (A third store adopting this would justify extracting it; two
// parallel copies is cheaper than a package for a two-value enum.)
type readMode int

const (
	// readWeak reads at the configured bounded staleness: a caller-local replica,
	// no hop to the nam leader. Sound for an answer that FINDS its row.
	readWeak readMode = iota

	// readStrong reads the latest committed state, reflecting every completed
	// write. Required before an ABSENCE may be returned or memoized.
	readStrong
)

// String renders a read mode for logs and test failures.
func (m readMode) String() string {
	if m == readWeak {
		return "weak"
	}
	return "strong"
}

// controlPlaneRead returns a single-use read-only transaction for the
// cache-fronted hot resolvers in the requested mode. readWeak collapses to a
// strong read when readMaxStaleness <= 0 (a leader-local deployment), which is
// what strongByDefault reports: there is nothing to confirm when the first read
// was already authoritative. Only the cache fall-through resolvers use this —
// other control-plane reads stay strong.
func (s *Store) controlPlaneRead(m readMode) *spanner.ReadOnlyTransaction {
	if s.onControlPlaneRead != nil {
		s.onControlPlaneRead(m)
	}
	txn := s.sc.Single()
	if m == readWeak && s.readMaxStaleness > 0 {
		txn = txn.WithTimestampBound(spanner.MaxStaleness(s.readMaxStaleness))
	}
	return txn
}

// strongByDefault reports whether readWeak is already a strong read, i.e. this
// deployment is configured with no staleness bound.
func (s *Store) strongByDefault() bool { return s.readMaxStaleness <= 0 }

// logModeRead reports one control-plane read's mode, outcome and latency,
// following the same `latency=` convention as apply and logRead.
//
// The mode is in the line so the cost of a strong read is comparable against a
// weak one from the same process against the same instance. `agentstore`'s
// equivalent is how this change's ~39ms-weak / ~218ms-strong figures were
// obtained; those were measured there, not here, so this exists to measure them
// here rather than carry them over as assumptions.
//
// `found=` carries the outcome so a normal absence is not logged as a failure —
// an absent row is an ANSWER, not an error, which is the same distinction the
// confirmation logic rests on.
func logModeRead(op string, m readMode, start time.Time, found bool, err error) {
	glog.Infof("[spanner] Read %s: mode=%v found=%v latency=%v err=%v", op, m, found, time.Since(start), err)
}

// SetTouchCoalesceWindow overrides the API-key LastUsedAt write-back gap (see
// the touchCoalesceWindow field). Called once at startup from the resolved
// config; a non-positive d is ignored so the New default stands.
func (s *Store) SetTouchCoalesceWindow(d time.Duration) {
	if d > 0 {
		s.touchCoalesceWindow = d
	}
}

// UseCache enables cache-first resolution on this store, backed by c with a
// per-entry re-validation budget. Called once at startup when the control-plane
// cache is enabled; a nil cache leaves the store on live Spanner reads.
func (s *Store) UseCache(c *cpcache.Cache, stalenessBudget time.Duration) {
	s.cache = c
	s.stalenessBudget = stalenessBudget
}

// checkedRecently reports whether key in m was re-validated against Spanner
// within the staleness budget (the D8 freshness gate). A non-positive budget
// disables cache hits (always re-validate).
func (s *Store) checkedRecently(m *sync.Map, key string, now time.Time) bool {
	if s.stalenessBudget <= 0 {
		return false
	}
	v, ok := m.Load(key)
	if !ok {
		return false
	}
	return now.Sub(v.(time.Time)) < s.stalenessBudget
}

// apply runs sc.Apply and logs the write latency under op. All single-shot
// Spanner writes route through here so latency is measured uniformly.
func (s *Store) apply(ctx context.Context, op string, muts []*spanner.Mutation) error {
	start := time.Now()
	_, err := s.sc.Apply(ctx, muts)
	glog.Infof("[spanner] Apply %s: latency=%v err=%v", op, time.Since(start), err)
	return err
}

// readWriteTxn runs sc.ReadWriteTransaction and logs the total commit latency
// under op. All read-write transactions route through here so latency is
// measured uniformly.
func (s *Store) readWriteTxn(ctx context.Context, op string, f func(context.Context, *spanner.ReadWriteTransaction) error) error {
	_, err := s.readWriteTxnAt(ctx, op, f)
	return err
}

// readWriteTxnAt is readWriteTxn that also returns the transaction's COMMIT
// TIMESTAMP.
//
// It exists for write paths that publish the row they just wrote to the
// control-plane cache. A published delta is ordered last-writer-wins against the
// leader's own stream by that timestamp, and the leader will later re-read the same
// row and broadcast it with the row's `UpdatedAt` — which IS this commit timestamp.
// Publishing under any other value (an app-side `now`, for instance) would order the
// two against each other incorrectly.
func (s *Store) readWriteTxnAt(ctx context.Context, op string, f func(context.Context, *spanner.ReadWriteTransaction) error) (time.Time, error) {
	start := time.Now()
	ts, err := s.sc.ReadWriteTransaction(ctx, f)
	glog.Infof("[spanner] ReadWriteTransaction %s: latency=%v err=%v", op, time.Since(start), err)
	return ts, mapSingleRootViolation(op, err)
}

// mapSingleRootViolation converts a MembershipsSingleRoot index violation into
// ErrSingleRootViolation, so a schema-level rejection never leaves this package as a
// raw Spanner error. Every write op funnels through readWriteTxn, which is why the
// mapping lives there rather than in each membership/transfer method.
//
// Spanner reports a unique-index violation as AlreadyExists, which on these paths is
// also the honest code for "already a member" — so the code alone cannot discriminate
// and the index name is matched instead. The raw text is logged (it names the
// enterprise) and dropped from the returned error.
func mapSingleRootViolation(op string, err error) error {
	if err == nil || spanner.ErrCode(err) != codes.AlreadyExists {
		return err
	}
	if !strings.Contains(err.Error(), singleRootIndex) {
		return err
	}
	// Loud: the in-transaction checks were supposed to make this unreachable.
	glog.Errorf("[spanner] %s: single-root invariant enforced by %s — a writer bypassed "+
		"the in-transaction root checks: %v", op, singleRootIndex, err)
	return ErrSingleRootViolation
}

// logRead logs the latency of a Spanner read under op. Defer it at the top of a
// read method that has a named error return, capturing the start time and a
// pointer to that return so the final error is logged too:
//
//	defer logRead("UserInfo", readWeak, time.Now(), &err)
//
// THE MODE IS IN THE LINE because it is the first thing worth knowing about a slow
// read: weak is a caller-local replica, strong is a hop to the control-plane leader,
// and on a leader-remote MIG the two differ by roughly a factor of five. Without it,
// a latency that is simply what a strong read costs from asia is indistinguishable
// from one that regressed. It is passed rather than derived because the mode is a
// per-read argument here (see readMode) — a method issuing reads in both modes must
// name the one whose cost this line reports.
//
// It reports no `found=`, which is the only thing separating it from logModeRead: a
// deferred logger sees an error pointer and cannot say whether a row was there. A
// read whose ABSENCE is a meaningful answer should use logModeRead instead, so a
// normal not-found is not read as a failure.
func logRead(op string, m readMode, start time.Time, err *error) {
	glog.Infof("[spanner] Read %s: mode=%v latency=%v err=%v", op, m, time.Since(start), *err)
}

// newID returns a random UUIDv4 (36 chars, fits STRING(64)). Random — not
// time-ordered — so it does not create a Spanner key-range write hotspot.
func newID() string { return uuid.NewString() }

// UpsertInput identifies a social login and the profile fields to persist.
type UpsertInput struct {
	Provider       string // "google" | "github"
	ProviderUID    string // stable provider id (Google sub / GitHub numeric id), never email
	Email          string
	EmailVerified  bool
	DisplayName    string
	EnterpriseName string // name for the enterprise created on first signup (may be empty)
	HostedDomain   string // Google Workspace `hd` claim; empty for other providers/consumer accounts
}

// Account is the result of UpsertAccount.
type Account struct {
	UserID             string
	Email              string
	EmailVerified      bool
	IsNewUser          bool
	ActiveEnterpriseID string // enterprise the caller's access token should be scoped to
}

// UpsertAccount finds-or-creates the user for (Provider, ProviderUID) and, on
// first signup, creates a new enterprise plus a root membership — all in one
// read-write transaction. For a returning identity it refreshes the stored
// email/verified flag and selects the active enterprise (the one the user is
// root of, else their first membership). Account linking by email is
// deliberately NOT done here (a hardening item); a new provider identity always
// yields a new user + its own root enterprise.
func (s *Store) UpsertAccount(ctx context.Context, in UpsertInput) (*Account, error) {
	var acc Account
	err := s.readWriteTxn(ctx, "UpsertAccount", func(ctx context.Context, txn *spanner.ReadWriteTransaction) error {
		// Reset on transaction retry so a re-run starts clean.
		acc = Account{Email: in.Email, EmailVerified: in.EmailVerified}

		var userID string
		row, err := txn.ReadRow(ctx, "UserIdentities",
			spanner.Key{in.Provider, in.ProviderUID}, []string{"UserId"})
		switch {
		case spanner.ErrCode(err) == codes.NotFound:
			// new identity -> signup path below
		case err != nil:
			return err
		default:
			if err := row.Column(0, &userID); err != nil {
				return err
			}
		}

		var muts []*spanner.Mutation
		if userID == "" {
			// Signup: new user + identity + enterprise + root membership.
			userID = newID()
			entID := newID()
			// TrialEndsAt is stamped client-side as now + TrialDuration. CreatedAt
			// uses the server commit timestamp; the sub-second gap between the two
			// is immaterial for a multi-day window, and this keeps the deadline in one
			// place rather than reading the committed row back to add to it.
			trialEndsAt := time.Now().Add(TrialDuration)
			enterprise := map[string]any{
				"LastActiveAt": time.Now(), // signing up is activity (add-free-tier)
				"EnterpriseId": entID,
				"Name":         in.EnterpriseName,
				"RootUserId":   userID,
				"CreatedAt":    spanner.CommitTimestamp,
				"TrialEndsAt":  trialEndsAt,
				// Every new enterprise starts on the trial tier; a paid tier only ever
				// arrives through the tier-change path, never at signup.
				"Tier":      string(entitlements.TierTrial),
				"UpdatedAt": spanner.CommitTimestamp, // control-plane-cache poller
			}
			muts = append(muts,
				spanner.InsertMap("Users", map[string]any{
					"UserId":        userID,
					"PrimaryEmail":  in.Email,
					"EmailVerified": in.EmailVerified,
					"DisplayName":   in.DisplayName,
					"CreatedAt":     spanner.CommitTimestamp,
				}),
				spanner.InsertMap("UserIdentities", map[string]any{
					"Provider":       in.Provider,
					"ProviderUid":    in.ProviderUID,
					"UserId":         userID,
					"Email":          in.Email,
					"EmailVerified":  in.EmailVerified,
					"VerifiedDomain": nullableDomainString(ComputeVerifiedDomain(in.Provider, in.EmailVerified, in.Email, in.HostedDomain)),
					"CreatedAt":      spanner.CommitTimestamp,
				}),
				spanner.InsertMap("Enterprises", enterprise),
				spanner.InsertMap("Memberships", map[string]any{
					"UserId":       userID,
					"EnterpriseId": entID,
					"Role":         RoleRoot,
					"CreatedAt":    spanner.CommitTimestamp,
					"UpdatedAt":    spanner.CommitTimestamp, // control-plane-cache poller
				}),
			)
			acc.IsNewUser = true
			acc.ActiveEnterpriseID = entID
		} else {
			// Returning: refresh the identity's email/verified, pick active enterprise.
			muts = append(muts, spanner.UpdateMap("UserIdentities", map[string]any{
				"Provider":       in.Provider,
				"ProviderUid":    in.ProviderUID,
				"Email":          in.Email,
				"EmailVerified":  in.EmailVerified,
				"VerifiedDomain": nullableDomainString(ComputeVerifiedDomain(in.Provider, in.EmailVerified, in.Email, in.HostedDomain)),
			}))
			active, err := activeEnterpriseInTxn(ctx, txn, userID)
			if err != nil {
				return err
			}
			acc.ActiveEnterpriseID = active
			// A sign-in is activity for the enterprise it lands in (add-free-tier).
			if m, err := touchEnterpriseInTxn(ctx, txn, active, time.Now()); err != nil {
				return err
			} else if m != nil {
				muts = append(muts, m)
			}
		}
		acc.UserID = userID
		return txn.BufferWrite(muts)
	})
	if err != nil {
		return nil, err
	}
	return &acc, nil
}

// activeEnterpriseInTxn picks the enterprise a returning user's token is scoped
// to: the one they are root of, else their first membership.
func activeEnterpriseInTxn(ctx context.Context, txn *spanner.ReadWriteTransaction, userID string) (string, error) {
	iter := txn.Read(ctx, "Memberships",
		spanner.KeyRange{Start: spanner.Key{userID}, End: spanner.Key{userID}, Kind: spanner.ClosedClosed},
		[]string{"EnterpriseId", "Role", "DeletedAt"})
	defer iter.Stop()
	var first, root string
	if err := iter.Do(func(r *spanner.Row) error {
		var ent, role string
		var deletedAt spanner.NullTime
		if err := r.Columns(&ent, &role, &deletedAt); err != nil {
			return err
		}
		if deletedAt.Valid {
			return nil // tombstoned membership (left/removed) — not active
		}
		if first == "" {
			first = ent
		}
		if role == RoleRoot && root == "" {
			root = ent
		}
		return nil
	}); err != nil {
		return "", err
	}
	switch {
	case root != "":
		return root, nil
	case first != "":
		return first, nil
	default:
		return "", ErrNoMembership
	}
}

// RoleFor returns the user's role in the enterprise, or ErrNotMember. This is
// the point read control-plane RPCs use to authorize the caller.
func (s *Store) RoleFor(ctx context.Context, userID, enterpriseID string) (role string, err error) {
	defer logRead("RoleFor", readStrong, time.Now(), &err)
	var row *spanner.Row
	row, err = s.sc.Single().ReadRow(ctx, "Memberships",
		spanner.Key{userID, enterpriseID}, []string{"Role", "DeletedAt"})
	if spanner.ErrCode(err) == codes.NotFound {
		return "", ErrNotMember
	}
	if err != nil {
		return "", err
	}
	var deletedAt spanner.NullTime
	if err = row.Columns(&role, &deletedAt); err != nil {
		return "", err
	}
	if deletedAt.Valid {
		return "", ErrNotMember // tombstoned membership (left/removed)
	}
	return role, nil
}

// TrialEndsAtFor returns the enterprise's trial deadline, used by the token
// mint/refresh paths to stamp the access token so the data-plane hot path can
// evaluate trial state without a DB lookup. A NULL column (a row created before
// the trial column existed and not yet backfilled) yields the zero time, which
// callers treat as "no known deadline" (fail-open). The interceptor must NOT
// call this — it reads the deadline from the verified token instead.
func (s *Store) TrialEndsAtFor(ctx context.Context, enterpriseID string) (t time.Time, err error) {
	defer logRead("TrialEndsAtFor", readStrong, time.Now(), &err)
	var row *spanner.Row
	row, err = s.sc.Single().ReadRow(ctx, "Enterprises", spanner.Key{enterpriseID}, []string{"TrialEndsAt"})
	if err != nil {
		return time.Time{}, err
	}
	var nt spanner.NullTime
	if err = row.Column(0, &nt); err != nil {
		return time.Time{}, err
	}
	if !nt.Valid {
		return time.Time{}, nil
	}
	return nt.Time, nil
}

// EnterpriseEntitlement is an enterprise's entitlement state as stored on its
// row: which tier it is on and, for the time-bounded trial tier, when that tier
// lapses. It is what the token-mint path stamps into an access token so the
// data-plane hot path can resolve entitlements with no DB lookup.
type EnterpriseEntitlement struct {
	// Tier is the enterprise's persisted tier. A NULL column (a row created before
	// the Tier column existed and not yet backfilled) yields the trial tier, which
	// is what every identity site hardcoded before the column existed.
	Tier entitlements.Tier
	// TrialEndsAt is the trial deadline, or the zero time when the column is NULL
	// (treated by consumers as "no known deadline" — fail-open).
	TrialEndsAt time.Time
}

// tierOrTrial maps a stored Tier column to a tier value, treating NULL/empty as
// the trial tier. That is not a guess: it is exactly the tier every identity site
// hardcoded before the column existed, so an un-backfilled row keeps the
// entitlements it already had rather than resolving to an unknown tier.
func tierOrTrial(stored string) entitlements.Tier {
	if stored == "" {
		return entitlements.TierTrial
	}
	return entitlements.Tier(stored)
}

// EntitlementFor returns the enterprise's entitlement state in one read, used by
// the token mint/refresh paths. The interceptor must NOT call this — it resolves
// the caller's state from the verified token instead (a normative no-DB-lookup
// requirement), which is the whole reason the tier rides the credential.
func (s *Store) EntitlementFor(ctx context.Context, enterpriseID string) (out EnterpriseEntitlement, err error) {
	defer logRead("EntitlementFor", readStrong, time.Now(), &err)
	var row *spanner.Row
	row, err = s.sc.Single().ReadRow(ctx, "Enterprises", spanner.Key{enterpriseID}, []string{"TrialEndsAt", "Tier"})
	if err != nil {
		return EnterpriseEntitlement{}, err
	}
	var (
		trialEndsAt spanner.NullTime
		tier        spanner.NullString
	)
	if err = row.Columns(&trialEndsAt, &tier); err != nil {
		return EnterpriseEntitlement{}, err
	}
	out.Tier = tierOrTrial(tier.StringVal)
	if trialEndsAt.Valid {
		out.TrialEndsAt = trialEndsAt.Time
	}
	return out, nil
}

// SetTrialEndsAt overwrites a single enterprise's trial deadline, used by the
// `jennah trial-extend` admin command to reset/extend a lapsed trial and by
// `jennah trial-end` to expire one on demand (deadline = now). It
// returns the previous deadline (zero if it was NULL) for logging, or
// ErrEnterpriseNotFound if the enterprise does not exist. The change only takes
// effect for a caller at their next token mint (refresh/login), since the
// data-plane gate reads the deadline from the token, not this row.
func (s *Store) SetTrialEndsAt(ctx context.Context, enterpriseID string, deadline time.Time) (prev time.Time, err error) {
	err = s.readWriteTxn(ctx, "SetTrialEndsAt", func(ctx context.Context, txn *spanner.ReadWriteTransaction) error {
		prev = time.Time{} // reset on transaction retry
		row, rerr := txn.ReadRow(ctx, "Enterprises", spanner.Key{enterpriseID}, []string{"TrialEndsAt"})
		if spanner.ErrCode(rerr) == codes.NotFound {
			return ErrEnterpriseNotFound
		}
		if rerr != nil {
			return rerr
		}
		var nt spanner.NullTime
		if cerr := row.Column(0, &nt); cerr != nil {
			return cerr
		}
		if nt.Valid {
			prev = nt.Time
		}
		return txn.BufferWrite([]*spanner.Mutation{
			spanner.UpdateMap("Enterprises", map[string]any{
				"EnterpriseId": enterpriseID,
				"TrialEndsAt":  deadline,
				"UpdatedAt":    spanner.CommitTimestamp, // control-plane-cache poller
			}),
		})
	})
	return prev, err
}

// BackfillTrialEndsAt sets TrialEndsAt on every enterprise that has none yet,
// giving each a fresh trial window ending at deadline. It is the one-off
// rollout step run after the TrialEndsAt column is added (see MigrateCmd): it
// only touches rows where the column is NULL, so newly-created enterprises
// (which get a deadline at insert) are untouched and re-running is safe.
// Returns the number of rows updated.
func (s *Store) BackfillTrialEndsAt(ctx context.Context, deadline time.Time) (count int64, err error) {
	start := time.Now()
	count, err = s.sc.PartitionedUpdate(ctx, spanner.Statement{
		SQL:    `UPDATE Enterprises SET TrialEndsAt = @deadline WHERE TrialEndsAt IS NULL`,
		Params: map[string]any{"deadline": deadline},
	})
	glog.Infof("[spanner] PartitionedUpdate BackfillTrialEndsAt: rows=%d latency=%v err=%v", count, time.Since(start), err)
	return count, err
}

// BackfillTier sets Tier on every enterprise that has none yet, to the trial
// tier. It is the one-off rollout step run after the Tier column is added (see
// MigrateCmd). "trial" is exactly what every identity-construction site
// hardcoded before the column existed, so the backfill is behavior-neutral: an
// existing enterprise keeps the entitlements it already had. It only touches
// rows where the column is NULL, so newly-created enterprises (stamped at
// insert) are untouched and re-running is safe. Returns the rows updated.
func (s *Store) BackfillTier(ctx context.Context) (count int64, err error) {
	start := time.Now()
	count, err = s.sc.PartitionedUpdate(ctx, spanner.Statement{
		SQL:    `UPDATE Enterprises SET Tier = @tier WHERE Tier IS NULL`,
		Params: map[string]any{"tier": string(entitlements.TierTrial)},
	})
	glog.Infof("[spanner] PartitionedUpdate BackfillTier: rows=%d latency=%v err=%v", count, time.Since(start), err)
	return count, err
}

// backfillTS is the explicit past timestamp stamped into UpdatedAt for rows that
// predate the control-plane-cache columns (add-controlplane-cache). It is
// deliberately far in the past so it is a legal write to the allow_commit_timestamp
// column (which rejects future values) and so the leader poller picks every
// pre-existing row up on its first pass (UpdatedAt > the epoch start watermark).
var backfillTS = time.Date(2000, 1, 1, 0, 0, 0, 0, time.UTC)

// BackfillCacheColumns stamps UpdatedAt on every Enterprises, ApiKeys,
// Memberships, and Roles row that has none yet (rows created before the
// control-plane-cache columns existed), so the polling puller can see them. It
// only touches rows where UpdatedAt IS NULL, so newly-written rows (stamped at
// write time) and re-runs are unaffected. Returns the per-table row counts.
func (s *Store) BackfillCacheColumns(ctx context.Context) (enterprises, apiKeys, memberships, roles int64, err error) {
	start := time.Now()
	backfill := func(table string) (int64, error) {
		return s.sc.PartitionedUpdate(ctx, spanner.Statement{
			SQL:    "UPDATE " + table + " SET UpdatedAt = @ts WHERE UpdatedAt IS NULL",
			Params: map[string]any{"ts": backfillTS},
		})
	}
	if enterprises, err = backfill("Enterprises"); err != nil {
		return enterprises, 0, 0, 0, err
	}
	if apiKeys, err = backfill("ApiKeys"); err != nil {
		return enterprises, apiKeys, 0, 0, err
	}
	if memberships, err = backfill("Memberships"); err != nil {
		return enterprises, apiKeys, memberships, 0, err
	}
	roles, err = backfill("Roles")
	glog.Infof("[spanner] PartitionedUpdate BackfillCacheColumns: enterprises=%d apiKeys=%d memberships=%d roles=%d latency=%v err=%v",
		enterprises, apiKeys, memberships, roles, time.Since(start), err)
	return enterprises, apiKeys, memberships, roles, err
}

// EnterpriseDeletion reports what DeleteEnterprise removed, for logging.
type EnterpriseDeletion struct {
	Memberships int // Memberships rows deleted (one per member of the enterprise)
	Users       int // member Users deleted because they had no other membership
	Identities  int // UserIdentities rows deleted (for those orphaned users)
	Sessions    int // refresh Sessions deleted (for those orphaned users)
	APIKeys     int // ApiKeys rows deleted (the enterprise owns them directly)
	Invitations int // Invitations rows deleted (all statuses; the enterprise owns them)
	Roles       int // custom Roles tombstoned (the enterprise owns them)
	Domains     int // EnterpriseDomains rows deleted (the enterprise owns them)
}

// DeleteEnterprise tears down an enterprise in one read-write transaction: it
// deletes the Enterprises row, every Membership in it, the enterprise's ApiKeys
// and Invitations, and — for each member left with no membership in any other
// enterprise — that user's Users row, their UserIdentities, and their refresh
// Sessions. Returns ErrEnterpriseNotFound if no such enterprise exists.
//
// The orphan cleanup is what makes the same account re-onboardable: without it,
// deleting the enterprise leaves the user + social identity behind, so a repeat
// sign-up matches the surviving identity, takes the returning-user path, finds no
// membership, and fails ("account setup failed"). Members who belong to another
// enterprise are kept, preserving the many-to-many model — only genuinely
// orphaned users are removed.
//
// All lookups are keyed or index-backed (no table scans): members via
// MembershipsByEnterprise, the orphan check via the Memberships PK prefix,
// identities via UserIdentitiesByUser, sessions via SessionsByUser, api keys via
// ApiKeysByEnterprise, and invitations via InvitationsByEnterprise.
func (s *Store) DeleteEnterprise(ctx context.Context, enterpriseID string) (out EnterpriseDeletion, err error) {
	err = s.readWriteTxn(ctx, "DeleteEnterprise", func(ctx context.Context, txn *spanner.ReadWriteTransaction) error {
		out = EnterpriseDeletion{} // reset on transaction retry
		now := time.Now()          // app-side tombstone time (DeletedAt is not a commit-ts column)

		// A tombstoned enterprise (DeletedAt set) is already deleted; treat it as
		// not-found so a repeat teardown is a clean idempotent no-op rather than
		// re-tombstoning rows that survive in the (soft-deleted) key index.
		exRow, rerr := txn.ReadRow(ctx, "Enterprises", spanner.Key{enterpriseID}, []string{"DeletedAt"})
		if spanner.ErrCode(rerr) == codes.NotFound {
			return ErrEnterpriseNotFound
		} else if rerr != nil {
			return rerr
		}
		var exDeleted spanner.NullTime
		if cerr := exRow.Column(0, &exDeleted); cerr != nil {
			return cerr
		}
		if exDeleted.Valid {
			return ErrEnterpriseNotFound
		}

		// Members of this enterprise, via the by-enterprise index. UserId is part of
		// the base PK, so it's readable through the index.
		var memberIDs []string
		mit := txn.ReadUsingIndex(ctx, "Memberships", "MembershipsByEnterprise", spanner.Key{enterpriseID}, []string{"UserId"})
		if derr := mit.Do(func(r *spanner.Row) error {
			var userID string
			if cerr := r.Column(0, &userID); cerr != nil {
				return cerr
			}
			memberIDs = append(memberIDs, userID)
			return nil
		}); derr != nil {
			return derr
		}

		var muts []*spanner.Mutation
		for _, userID := range memberIDs {
			// Tombstone (soft-delete) rather than hard-delete, for the same
			// control-plane-cache reason as the API keys/enterprise below: the poller
			// emits a delete delta and followers evict the cached membership.
			muts = append(muts, spanner.UpdateMap("Memberships", map[string]any{
				"UserId":       userID,
				"EnterpriseId": enterpriseID,
				"DeletedAt":    now,                     // app-side; DeletedAt has no allow_commit_timestamp
				"UpdatedAt":    spanner.CommitTimestamp, // commit-ts drives the poller
			}))
			out.Memberships++
		}

		// A member with a membership in some *other* enterprise is kept; one whose
		// only membership was in this enterprise is now orphaned and gets removed
		// (user + identities + sessions), so the account can sign up fresh later.
		// The reads below run before BufferWrite, so they still see this
		// enterprise's membership row — hence the ent != enterpriseID test.
		for _, userID := range memberIDs {
			hasOther := false
			oit := txn.Read(ctx, "Memberships",
				spanner.KeyRange{Start: spanner.Key{userID}, End: spanner.Key{userID}, Kind: spanner.ClosedClosed},
				[]string{"EnterpriseId", "DeletedAt"})
			if derr := oit.Do(func(r *spanner.Row) error {
				var ent string
				var deletedAt spanner.NullTime
				if cerr := r.Columns(&ent, &deletedAt); cerr != nil {
					return cerr
				}
				if ent != enterpriseID && !deletedAt.Valid {
					hasOther = true
				}
				return nil
			}); derr != nil {
				return derr
			}
			if hasOther {
				continue
			}

			// Identities (Provider, ProviderUid are the base PK, readable via index).
			iit := txn.ReadUsingIndex(ctx, "UserIdentities", "UserIdentitiesByUser", spanner.Key{userID}, []string{"Provider", "ProviderUid"})
			if derr := iit.Do(func(r *spanner.Row) error {
				var provider, providerUID string
				if cerr := r.Columns(&provider, &providerUID); cerr != nil {
					return cerr
				}
				muts = append(muts, spanner.Delete("UserIdentities", spanner.Key{provider, providerUID}))
				out.Identities++
				return nil
			}); derr != nil {
				return derr
			}

			// Sessions (TokenHash is the base PK, readable via the by-user index).
			sit := txn.ReadUsingIndex(ctx, "Sessions", "SessionsByUser", spanner.Key{userID}, []string{"TokenHash"})
			if derr := sit.Do(func(r *spanner.Row) error {
				var tokenHash string
				if cerr := r.Column(0, &tokenHash); cerr != nil {
					return cerr
				}
				muts = append(muts, spanner.Delete("Sessions", spanner.Key{tokenHash}))
				out.Sessions++
				return nil
			}); derr != nil {
				return derr
			}

			muts = append(muts, spanner.Delete("Users", spanner.Key{userID}))
			out.Users++
		}

		// API keys are owned directly by the enterprise (not per-user), so remove
		// them all via the by-enterprise index — otherwise a deleted enterprise
		// would leave dangling keys behind. Tombstone (soft-delete) rather than
		// hard-delete so the control-plane-cache poller sees the removal as an
		// update and broadcasts a delete delta; a background GC reaps the row
		// later. The ApiKeysByHash unique index still holds the tombstoned row, but
		// key hashes are random so this can never collide with a future key.
		kit := txn.ReadUsingIndex(ctx, "ApiKeys", "ApiKeysByEnterprise", spanner.Key{enterpriseID}, []string{"KeyId"})
		if derr := kit.Do(func(r *spanner.Row) error {
			var keyID string
			if cerr := r.Column(0, &keyID); cerr != nil {
				return cerr
			}
			muts = append(muts, spanner.UpdateMap("ApiKeys", map[string]any{
				"KeyId":     keyID,
				"DeletedAt": now,                     // app-side; DeletedAt has no allow_commit_timestamp
				"UpdatedAt": spanner.CommitTimestamp, // commit-ts drives the poller
			}))
			out.APIKeys++
			return nil
		}); derr != nil {
			return derr
		}

		// Invitations are owned by the enterprise (standalone table, not
		// interleaved, so no cascade). Delete them all via the by-enterprise
		// index — otherwise a still-pending invite would outlive its enterprise
		// and, if accepted, mint a membership into a tenant that no longer exists.
		vit := txn.ReadUsingIndex(ctx, "Invitations", "InvitationsByEnterprise", spanner.Key{enterpriseID}, []string{"InvitationId"})
		if derr := vit.Do(func(r *spanner.Row) error {
			var invID string
			if cerr := r.Column(0, &invID); cerr != nil {
				return cerr
			}
			muts = append(muts, spanner.Delete("Invitations", spanner.Key{invID}))
			out.Invitations++
			return nil
		}); derr != nil {
			return derr
		}

		// EnterpriseDomains are owned by the enterprise; hard-delete them in the
		// same transaction so a deleted enterprise never remains discoverable.
		dit := txn.Query(ctx, spanner.Statement{
			SQL:    `SELECT DomainId FROM EnterpriseDomains WHERE EnterpriseId = @ent`,
			Params: map[string]any{"ent": enterpriseID},
		})
		if derr := dit.Do(func(r *spanner.Row) error {
			var domID string
			if cerr := r.Column(0, &domID); cerr != nil {
				return cerr
			}
			muts = append(muts, spanner.Delete("EnterpriseDomains", spanner.Key{domID}))
			out.Domains++
			return nil
		}); derr != nil {
			return derr
		}

		// Custom roles are owned by the enterprise. Tombstone them (and mangle Name to
		// free the unique name) for the same cache reason; a role's RoleId is random,
		// so the RolesByName tombstone can never collide with a future role.
		rit := txn.Read(ctx, "Roles",
			spanner.KeyRange{Start: spanner.Key{enterpriseID}, End: spanner.Key{enterpriseID}, Kind: spanner.ClosedClosed},
			[]string{"RoleId"})
		if derr := rit.Do(func(r *spanner.Row) error {
			var roleID string
			if cerr := r.Column(0, &roleID); cerr != nil {
				return cerr
			}
			muts = append(muts, spanner.UpdateMap("Roles", map[string]any{
				"EnterpriseId": enterpriseID,
				"RoleId":       roleID,
				"Name":         roleID, // free the human name; tombstoned rows keep a unique Name
				"DeletedAt":    now,
				"UpdatedAt":    spanner.CommitTimestamp,
			}))
			out.Roles++
			return nil
		}); derr != nil {
			return derr
		}

		// Tombstone the enterprise (soft-delete) rather than hard-delete it, for the
		// same control-plane-cache reason as the API keys above: the poller emits a
		// delete delta and followers evict the cached trial entry. The account is
		// still fully re-onboardable — the user, identities, sessions, and
		// memberships are hard-deleted above, so a repeat signup mints a fresh
		// enterprise. Reads that gate on liveness (ResolveAPIKey's enterprise check,
		// TrialEndsAtFor, the AcceptInvitation existence guard) treat
		// DeletedAt IS NOT NULL as not-found.
		muts = append(muts, spanner.UpdateMap("Enterprises", map[string]any{
			"EnterpriseId": enterpriseID,
			"DeletedAt":    now,                     // app-side; DeletedAt has no allow_commit_timestamp
			"UpdatedAt":    spanner.CommitTimestamp, // commit-ts drives the poller
		}))
		return txn.BufferWrite(muts)
	})
	return out, err
}

// Membership is one (enterprise, role) a user belongs to.
type Membership struct {
	EnterpriseID   string
	Role           string
	EnterpriseName string // display name from the Enterprises row; "" when unset
}

// UserInfo is the identity fields needed to re-mint an access token on refresh
// and to enrich WhoAmI (the JWT claims don't carry EmailVerified).
type UserInfo struct {
	Email         string
	EmailVerified bool
	Provider      string // provider of the user's identity (unambiguous today; account linking is deferred)
}

// UserInfo returns the user's primary email, verified flag, and provider, used
// to re-mint an access token on RefreshToken (the session row carries only user
// + enterprise) and to enrich WhoAmI. Provider comes from the user's identity;
// until account linking (§9.4) a user has exactly one identity, so this is exact.
// Once linking lands a user may have several identities — the LEFT JOIN then
// returns one row per identity and we keep the first non-empty Provider, matching
// the previous by-user-index scan's take-first behavior.
//
// The Users row and the identity are fetched in a single LEFT JOIN so the whole
// call is one Spanner round-trip. The join is left so a user with no identity row
// still returns (Provider comes back NULL); zero rows means no such user.
//
// Reads use the configured mode (controlPlaneRead): weak on a leader-remote MIG,
// strong on a leader-local one. These fields (email/provider) are established at
// signup and do not change within the staleness window, so weak is immaterial for
// both callers; note RefreshToken's actual membership gate is RoleFor (a separate,
// always-strong read), not this.
func (s *Store) UserInfo(ctx context.Context, userID string) (info *UserInfo, err error) {
	defer logRead("UserInfo", readWeak, time.Now(), &err)
	// Provider is part of UserIdentities' PK, so it's covered by the by-user index;
	// Spanner resolves the join without a back-read to the base identity table.
	iter := s.controlPlaneRead(readWeak).Query(ctx, spanner.Statement{
		SQL: `SELECT u.PrimaryEmail, u.EmailVerified, i.Provider
		      FROM Users u
		      LEFT JOIN UserIdentities i ON i.UserId = u.UserId
		      WHERE u.UserId = @uid`,
		Params: map[string]any{"uid": userID},
	})
	defer iter.Stop()
	if err = iter.Do(func(r *spanner.Row) error {
		if info == nil {
			info = &UserInfo{}
			var provider spanner.NullString
			if err := r.Columns(&info.Email, &info.EmailVerified, &provider); err != nil {
				return err
			}
			info.Provider = provider.StringVal // "" when the user has no identity
			return nil
		}
		// Additional identity rows (account linking): keep the first non-empty Provider.
		if info.Provider == "" {
			var provider spanner.NullString
			if err := r.Column(2, &provider); err != nil {
				return err
			}
			info.Provider = provider.StringVal
		}
		return nil
	}); err != nil {
		return nil, err
	}
	if info == nil {
		return nil, ErrUserNotFound
	}
	return info, nil
}

// MembershipsFor lists every enterprise the user belongs to (for WhoAmI and
// default-enterprise selection at login). It LEFT JOINs Enterprises to carry
// each enterprise's display name; the join is left so a membership never drops
// out if its Enterprises row is somehow absent (the name is just left empty).
//
// Read uses the configured mode (controlPlaneRead): weak on a leader-remote MIG,
// strong on a leader-local one. This is display enrichment, not an authorization
// gate, so bounded staleness is safe — the only visible effect is a just-changed
// membership (a fresh invite accept, an enterprise rename) lagging by up to the
// staleness window; strong mode gives read-your-writes.
func (s *Store) MembershipsFor(ctx context.Context, userID string) (out []Membership, err error) {
	defer logRead("MembershipsFor", readWeak, time.Now(), &err)
	// readWeak, but KNOWN TO BE THE SAME DEFECT FAMILY and deliberately out of this
	// change's scope: this is a SET-valued read, so it cannot use the confirm-the-
	// negative structure below (a list short by one row is indistinguishable from a
	// correct one), and a just-accepted invite can be missing from it exactly as a
	// just-spawned agent used to be missing from ListAgents. It is display
	// enrichment rather than a denial, so fix-authstore-stale-negatives leaves it —
	// its spec deltas cover denials and key resolution, not listings.
	iter := s.controlPlaneRead(readWeak).Query(ctx, spanner.Statement{
		SQL: `SELECT m.EnterpriseId, m.Role, e.Name
		      FROM Memberships m
		      LEFT JOIN Enterprises e ON e.EnterpriseId = m.EnterpriseId
		      WHERE m.UserId = @uid AND m.DeletedAt IS NULL`,
		Params: map[string]any{"uid": userID},
	})
	defer iter.Stop()
	err = iter.Do(func(r *spanner.Row) error {
		var m Membership
		var name spanner.NullString
		if err := r.Columns(&m.EnterpriseID, &m.Role, &name); err != nil {
			return err
		}
		m.EnterpriseName = name.StringVal // "" when NULL
		out = append(out, m)
		return nil
	})
	return out, err
}

// UpdateEnterpriseName sets the display name of an existing enterprise. The
// caller is responsible for trimming/validating the name (the service rejects
// blank). A missing Enterprises row surfaces as ErrEnterpriseNotFound rather
// than a raw Spanner error.
func (s *Store) UpdateEnterpriseName(ctx context.Context, enterpriseID, name string) error {
	err := s.apply(ctx, "UpdateEnterpriseName", []*spanner.Mutation{
		spanner.UpdateMap("Enterprises", map[string]any{
			"EnterpriseId": enterpriseID,
			"Name":         name,
			"UpdatedAt":    spanner.CommitTimestamp, // control-plane-cache poller
		}),
	})
	if spanner.ErrCode(err) == codes.NotFound {
		return ErrEnterpriseNotFound
	}
	return err
}

// EnterpriseName returns an enterprise's display name, or "" when it has none or
// the row is gone.
//
// A DISPLAY read, and it reports no error for an absent row on purpose: its
// callers are rendering something — an approval notification's "who is asking" line
// — where a missing name means fall back to the id, not fail the operation. A
// caller that needs to know whether the enterprise exists should not use this.
func (s *Store) EnterpriseName(ctx context.Context, enterpriseID string) string {
	row, err := s.sc.Single().ReadRow(ctx, "Enterprises", spanner.Key{enterpriseID}, []string{"Name"})
	if err != nil {
		return ""
	}
	var name spanner.NullString
	if err := row.Columns(&name); err != nil || !name.Valid {
		return ""
	}
	return name.StringVal
}

// --- Invitations & membership management ------------------------------------

// Invitation is a pending/terminal enterprise invite's non-secret metadata. It
// never carries the raw or hashed token — the raw token is returned by the RPC
// layer once, at creation, and the hash is only ever used internally for lookup.
type Invitation struct {
	InvitationID    string
	EnterpriseID    string
	Email           string
	Role            string
	InvitedByUserID string
	Status          string
	CreatedAt       time.Time
	ExpiresAt       time.Time
}

// Member is one member of an enterprise, for ListMembers.
type Member struct {
	UserID   string
	Email    string
	Role     string
	JoinedAt time.Time
}

// InviteInput is what InviteMember persists. The caller (RPC handler) generates
// the opaque token via token.NewInviteToken and passes only its hash, mirroring
// CreateAPIKey — the store never sees the raw secret. Email is normalized to
// lower-case before use.
type InviteInput struct {
	EnterpriseID    string
	Email           string
	Role            string // must be admin or member
	InvitedByUserID string
	TokenHash       string
	ExpiresAt       time.Time
}

// InviteMember creates a pending invitation for (EnterpriseID, Email) granting
// Role, bound to the caller-supplied TokenHash. In one transaction it rejects a
// non-grantable role, an email that already belongs to a member, and a second
// pending invite for the same (enterprise, email). The pending-uniqueness and
// already-member checks run inside the txn so concurrent invites can't both
// pass. Returns the stored invitation (read back so CreatedAt is the commit
// timestamp).
func (s *Store) InviteMember(ctx context.Context, in InviteInput) (*Invitation, error) {
	if !isGrantableRole(in.Role) {
		return nil, ErrInvalidRole
	}
	email := strings.ToLower(strings.TrimSpace(in.Email))
	invID := newID()
	err := s.readWriteTxn(ctx, "InviteMember", func(ctx context.Context, txn *spanner.ReadWriteTransaction) error {
		// Already a member? Email is an addressing label, not a key, so this is a
		// best-effort match on the members' primary emails — enough to stop the
		// common "invite someone already on the team" mistake.
		mit := txn.Query(ctx, spanner.Statement{
			SQL: `SELECT m.UserId FROM Memberships m JOIN Users u ON u.UserId = m.UserId
			      WHERE m.EnterpriseId = @ent AND LOWER(u.PrimaryEmail) = @email LIMIT 1`,
			Params: map[string]any{"ent": in.EnterpriseID, "email": email},
		})
		already := false
		if err := mit.Do(func(*spanner.Row) error { already = true; return nil }); err != nil {
			return err
		}
		if already {
			return ErrAlreadyMember
		}
		// A pending invite for this (enterprise, email) already outstanding?
		pit := txn.Query(ctx, spanner.Statement{
			SQL: `SELECT InvitationId FROM Invitations
			      WHERE EnterpriseId = @ent AND Email = @email AND Status = @pending LIMIT 1`,
			Params: map[string]any{"ent": in.EnterpriseID, "email": email, "pending": InviteStatusPending},
		})
		pending := false
		if err := pit.Do(func(*spanner.Row) error { pending = true; return nil }); err != nil {
			return err
		}
		if pending {
			return ErrInvitePending
		}
		return txn.BufferWrite([]*spanner.Mutation{
			spanner.InsertMap("Invitations", map[string]any{
				"InvitationId":    invID,
				"EnterpriseId":    in.EnterpriseID,
				"Email":           email,
				"Role":            in.Role,
				"TokenHash":       in.TokenHash,
				"InvitedByUserId": in.InvitedByUserID,
				"Status":          InviteStatusPending,
				"CreatedAt":       spanner.CommitTimestamp,
				"ExpiresAt":       in.ExpiresAt,
			}),
		})
	})
	if err != nil {
		return nil, err
	}
	return s.getInvitation(ctx, invID)
}

// getInvitation reads one invitation's non-secret metadata by id.
func (s *Store) getInvitation(ctx context.Context, invID string) (*Invitation, error) {
	row, err := s.sc.Single().ReadRow(ctx, "Invitations", spanner.Key{invID},
		[]string{"InvitationId", "EnterpriseId", "Email", "Role", "InvitedByUserId", "Status", "CreatedAt", "ExpiresAt"})
	if spanner.ErrCode(err) == codes.NotFound {
		return nil, ErrInvitationNotFound
	}
	if err != nil {
		return nil, err
	}
	return scanInvitation(row)
}

// scanInvitation maps a row of the standard invitation column set to Invitation.
func scanInvitation(row *spanner.Row) (*Invitation, error) {
	var inv Invitation
	if err := row.Columns(&inv.InvitationID, &inv.EnterpriseID, &inv.Email, &inv.Role,
		&inv.InvitedByUserID, &inv.Status, &inv.CreatedAt, &inv.ExpiresAt); err != nil {
		return nil, err
	}
	return &inv, nil
}

// ListInvitations returns an enterprise's pending invitations, most-recent
// first. It never exposes any token value.
func (s *Store) ListInvitations(ctx context.Context, enterpriseID string) (out []*Invitation, err error) {
	defer logRead("ListInvitations", readStrong, time.Now(), &err)
	iter := s.sc.Single().Query(ctx, spanner.Statement{
		SQL: `SELECT InvitationId, EnterpriseId, Email, Role, InvitedByUserId, Status, CreatedAt, ExpiresAt
		      FROM Invitations WHERE EnterpriseId = @ent AND Status = @pending ORDER BY CreatedAt DESC`,
		Params: map[string]any{"ent": enterpriseID, "pending": InviteStatusPending},
	})
	defer iter.Stop()
	err = iter.Do(func(r *spanner.Row) error {
		inv, serr := scanInvitation(r)
		if serr != nil {
			return serr
		}
		out = append(out, inv)
		return nil
	})
	return out, err
}

// RevokeInvitation marks a pending invitation revoked so its token can never be
// accepted, scoped to enterpriseID so a caller cannot touch another enterprise's
// invite (a cross-tenant id reads as not found). Revoking an already-revoked
// invite is an idempotent no-op; an already-accepted invite cannot be revoked
// (ErrInvitationInvalid). Returns ErrInvitationNotFound if no such invite exists.
func (s *Store) RevokeInvitation(ctx context.Context, enterpriseID, invitationID string) error {
	return s.readWriteTxn(ctx, "RevokeInvitation", func(ctx context.Context, txn *spanner.ReadWriteTransaction) error {
		row, err := txn.ReadRow(ctx, "Invitations", spanner.Key{invitationID}, []string{"EnterpriseId", "Status"})
		if spanner.ErrCode(err) == codes.NotFound {
			return ErrInvitationNotFound
		}
		if err != nil {
			return err
		}
		var ent, status string
		if err := row.Columns(&ent, &status); err != nil {
			return err
		}
		if ent != enterpriseID {
			return ErrInvitationNotFound
		}
		switch status {
		case InviteStatusRevoked:
			return nil // idempotent
		case InviteStatusAccepted:
			return ErrInvitationInvalid // already consumed; cannot un-grant via revoke
		}
		return txn.BufferWrite([]*spanner.Mutation{
			spanner.UpdateMap("Invitations", map[string]any{
				"InvitationId": invitationID,
				"Status":       InviteStatusRevoked,
			}),
		})
	})
}

// AcceptInvitation grants the caller (callerUserID) membership in the invited
// enterprise. It resolves the invite by the presented token's hash, rejecting a
// missing, expired, revoked, or already-used invite with ErrInvitationInvalid.
// If the caller is already a member the invite is consumed with no duplicate
// Memberships row; otherwise a Memberships row with the invited role is inserted.
// Either way the invite is marked accepted so its token cannot be reused. The
// caller's email is deliberately NOT required to match the invite's email — the
// token is the capability. Returns the accepted invitation (enterprise + role)
// and alreadyMember=true when the caller was already a member (no row inserted).
func (s *Store) AcceptInvitation(ctx context.Context, tokenHash, callerUserID string, now time.Time) (inv *Invitation, alreadyMember bool, err error) {
	var acc Invitation
	err = s.readWriteTxn(ctx, "AcceptInvitation", func(ctx context.Context, txn *spanner.ReadWriteTransaction) error {
		acc = Invitation{}    // reset on transaction retry
		alreadyMember = false // reset on transaction retry

		// Resolve the invitation id from the token hash via the unique index.
		var invID string
		found := false
		it := txn.ReadUsingIndex(ctx, "Invitations", "InvitationsByTokenHash", spanner.Key{tokenHash}, []string{"InvitationId"})
		if err := it.Do(func(r *spanner.Row) error {
			if found {
				return nil // unique index; ignore any impossible extra row
			}
			found = true
			return r.Column(0, &invID)
		}); err != nil {
			return err
		}
		if !found {
			return ErrInvitationInvalid
		}

		row, err := txn.ReadRow(ctx, "Invitations", spanner.Key{invID},
			[]string{"InvitationId", "EnterpriseId", "Email", "Role", "InvitedByUserId", "Status", "CreatedAt", "ExpiresAt"})
		if spanner.ErrCode(err) == codes.NotFound {
			return ErrInvitationInvalid
		}
		if err != nil {
			return err
		}
		got, err := scanInvitation(row)
		if err != nil {
			return err
		}
		if got.Status != InviteStatusPending || !now.Before(got.ExpiresAt) {
			return ErrInvitationInvalid
		}

		// The invited enterprise must still exist and not be tombstoned.
		// DeleteEnterprise removes an enterprise's invitations in the same
		// transaction (and soft-deletes the enterprise row), so a live pending
		// invite normally implies a live enterprise; this guards the race where a
		// delete commits between resolving the invite and inserting the membership,
		// which would otherwise mint a ghost membership into a deleted tenant.
		// Tier is read here, not taken from the caller's token: the invitee's token
		// carries THEIR active enterprise's tier, which is a different enterprise than
		// the one they are joining. The seat ceiling belongs to the enterprise being
		// joined, so it can only come from that enterprise's row.
		entRow, rerr := txn.ReadRow(ctx, "Enterprises", spanner.Key{got.EnterpriseID}, []string{"DeletedAt", "Tier", "TrialEndsAt"})
		if spanner.ErrCode(rerr) == codes.NotFound {
			return ErrInvitationInvalid
		} else if rerr != nil {
			return rerr
		}
		var (
			entDeleted  spanner.NullTime
			entTier     spanner.NullString
			entTrialEnd spanner.NullTime
		)
		if cerr := entRow.Columns(&entDeleted, &entTier, &entTrialEnd); cerr != nil {
			return cerr
		}
		if entDeleted.Valid {
			return ErrInvitationInvalid
		}

		muts := []*spanner.Mutation{
			spanner.UpdateMap("Invitations", map[string]any{
				"InvitationId":     invID,
				"Status":           InviteStatusAccepted,
				"AcceptedByUserId": callerUserID,
				"AcceptedAt":       now,
			}),
		}
		// Grant membership idempotently. Three cases: no row → insert; a tombstoned
		// row (the caller previously left/was removed) → revive with the invited
		// role (InsertOrUpdate clears DeletedAt and bumps UpdatedAt so the cache
		// re-adds it); a live row → already a member, no-op.
		//
		// addsSeat tracks whether this accept actually occupies a NEW seat, which is
		// what the ceiling below bounds: a live membership already holds its seat, so
		// re-accepting must never be refused, while reviving a tombstone re-takes one.
		addsSeat := false
		mRow, rerr := txn.ReadRow(ctx, "Memberships", spanner.Key{callerUserID, got.EnterpriseID}, []string{"DeletedAt"})
		switch {
		case spanner.ErrCode(rerr) == codes.NotFound:
			addsSeat = true
			muts = append(muts, spanner.InsertMap("Memberships", map[string]any{
				"UserId":       callerUserID,
				"EnterpriseId": got.EnterpriseID,
				"Role":         got.Role,
				"CreatedAt":    spanner.CommitTimestamp,
				"UpdatedAt":    spanner.CommitTimestamp, // control-plane-cache poller
			}))
		case rerr != nil:
			return rerr
		default:
			var mDeleted spanner.NullTime
			if cerr := mRow.Column(0, &mDeleted); cerr != nil {
				return cerr
			}
			if mDeleted.Valid {
				// Revive a tombstoned membership (re-join after leaving).
				addsSeat = true
				muts = append(muts, spanner.UpdateMap("Memberships", map[string]any{
					"UserId":       callerUserID,
					"EnterpriseId": got.EnterpriseID,
					"Role":         got.Role,
					"DeletedAt":    spanner.NullTime{}, // clear the tombstone
					"UpdatedAt":    spanner.CommitTimestamp,
				}))
			} else {
				alreadyMember = true
			}
		}

		// The authoritative seat check. Counting inside this read-write transaction is
		// what makes the ceiling hold: Spanner locks the read range, so two accepts
		// racing for the last seat conflict and one retries against the other's result
		// rather than both seeing room. An invite-time check alone cannot do this — any
		// number of invites can be issued while there is room and then all accepted.
		if addsSeat {
			// The EFFECTIVE tier (add-free-tier): a lapsed trial is judged as Free.
			est, _ := entitlements.NewState(tierOrTrial(entTier.StringVal), entTrialEnd.Time)
			ent := est.Ent()
			seats, cerr := countInTxn(ctx, txn, spanner.Statement{
				SQL:    `SELECT COUNT(*) FROM Memberships WHERE EnterpriseId = @ent AND DeletedAt IS NULL`,
				Params: map[string]any{"ent": got.EnterpriseID},
			})
			if cerr != nil {
				return cerr
			}
			if entitlements.CeilingExceeded(entitlements.LimitSeats, est.Tier, seats, ent.MaxSeats) {
				return ErrSeatCeilingReached
			}
		}

		acc = *got
		return txn.BufferWrite(muts)
	})
	if err != nil {
		return nil, false, err
	}
	return &acc, alreadyMember, nil
}

// countInTxn runs a single-value COUNT(*) inside a read-write transaction, so the
// count participates in that transaction's locking and cannot be raced by a
// concurrent write to the same range.
func countInTxn(ctx context.Context, txn *spanner.ReadWriteTransaction, stmt spanner.Statement) (int64, error) {
	iter := txn.Query(ctx, stmt)
	defer iter.Stop()
	row, err := iter.Next()
	if err != nil {
		return 0, err
	}
	var n int64
	if err := row.Column(0, &n); err != nil {
		return 0, err
	}
	return n, nil
}

// CountPendingInvitations returns how many of the enterprise's invitations are still
// acceptable at now — pending and unexpired. An expired or revoked invite can never
// be accepted, so it reserves no seat.
//
// This exists so the invite-time seat check counts committed seats AND outstanding
// claims on them. Without it, an enterprise one seat under its ceiling could issue
// any number of invites and have them all accepted; the accept-time check would then
// refuse the surplus, which is correct but tells the invitee — not the admin who
// over-invited — that something is wrong.
func (s *Store) CountPendingInvitations(ctx context.Context, enterpriseID string, now time.Time) (n int64, err error) {
	defer logRead("CountPendingInvitations", readWeak, time.Now(), &err)
	return s.countOne(ctx, spanner.Statement{
		SQL: `SELECT COUNT(*) FROM Invitations
		      WHERE EnterpriseId = @ent AND Status = @pending AND ExpiresAt > @now`,
		Params: map[string]any{"ent": enterpriseID, "pending": InviteStatusPending, "now": now},
	})
}

// ListMembers returns the enterprise's members (user id, primary email, role,
// join time), oldest first. Visible to any member (roster is not sensitive
// within a team).
func (s *Store) ListMembers(ctx context.Context, enterpriseID string) (out []*Member, err error) {
	defer logRead("ListMembers", readStrong, time.Now(), &err)
	iter := s.sc.Single().Query(ctx, spanner.Statement{
		SQL: `SELECT m.UserId, u.PrimaryEmail, m.Role, m.CreatedAt
		      FROM Memberships m JOIN Users u ON u.UserId = m.UserId
		      WHERE m.EnterpriseId = @ent AND m.DeletedAt IS NULL ORDER BY m.CreatedAt`,
		Params: map[string]any{"ent": enterpriseID},
	})
	defer iter.Stop()
	err = iter.Do(func(r *spanner.Row) error {
		var (
			m     Member
			email spanner.NullString
		)
		if err := r.Columns(&m.UserID, &email, &m.Role, &m.JoinedAt); err != nil {
			return err
		}
		m.Email = email.StringVal
		out = append(out, &m)
		return nil
	})
	return out, err
}

// ChangeMemberRole sets a member's role to admin or member. It refuses a
// non-grantable target role (ErrInvalidRole), a non-member (ErrNotMember), and
// any attempt to change the enterprise's root (ErrRootImmutable) — the single
// root is fixed at signup.
func (s *Store) ChangeMemberRole(ctx context.Context, enterpriseID, targetUserID, role string) error {
	// role is either a built-in name or a custom RoleId in this enterprise. root
	// is never grantable (ErrInvalidRole); a non-built-in value must resolve to an
	// existing custom role, checked in-txn to avoid a TOCTOU with DeleteRole.
	if authz.IsBuiltinRole(role) && role == RoleRoot {
		return ErrInvalidRole
	}
	return s.readWriteTxn(ctx, "ChangeMemberRole", func(ctx context.Context, txn *spanner.ReadWriteTransaction) error {
		cur, err := liveMembershipRole(ctx, txn, targetUserID, enterpriseID)
		if err != nil {
			return err
		}
		if cur == RoleRoot {
			return ErrRootImmutable
		}
		if !authz.IsBuiltinRole(role) {
			if _, rerr := txn.ReadRow(ctx, "Roles", spanner.Key{enterpriseID, role}, []string{"RoleId"}); rerr != nil {
				if spanner.ErrCode(rerr) == codes.NotFound {
					return ErrRoleNotFound
				}
				return rerr
			}
		}
		return txn.BufferWrite([]*spanner.Mutation{
			spanner.UpdateMap("Memberships", map[string]any{
				"UserId":       targetUserID,
				"EnterpriseId": enterpriseID,
				"Role":         role,
				"UpdatedAt":    spanner.CommitTimestamp, // control-plane-cache poller
			}),
		})
	})
}

// liveMembershipRole reads a member's role within a read-write transaction,
// returning ErrNotMember when the row is missing OR tombstoned (left/removed).
func liveMembershipRole(ctx context.Context, txn *spanner.ReadWriteTransaction, userID, enterpriseID string) (string, error) {
	row, err := txn.ReadRow(ctx, "Memberships", spanner.Key{userID, enterpriseID}, []string{"Role", "DeletedAt"})
	if spanner.ErrCode(err) == codes.NotFound {
		return "", ErrNotMember
	}
	if err != nil {
		return "", err
	}
	var (
		role      string
		deletedAt spanner.NullTime
	)
	if err := row.Columns(&role, &deletedAt); err != nil {
		return "", err
	}
	if deletedAt.Valid {
		return "", ErrNotMember
	}
	return role, nil
}

// RemoveMember removes a member from the enterprise and revokes their refresh
// sessions scoped to it, so they can mint no new access token for it (any
// already-issued access token stays valid only until it expires). It refuses to
// remove the enterprise's root (ErrRootImmutable) and returns ErrNotMember if
// the target is not a member. A user may remove themselves (leave), except the
// root. Removing does not delete the user's account or their other memberships.
func (s *Store) RemoveMember(ctx context.Context, enterpriseID, targetUserID string, now time.Time) error {
	return s.readWriteTxn(ctx, "RemoveMember", func(ctx context.Context, txn *spanner.ReadWriteTransaction) error {
		cur, err := liveMembershipRole(ctx, txn, targetUserID, enterpriseID)
		if err != nil {
			return err
		}
		if cur == RoleRoot {
			return ErrRootImmutable
		}
		// Tombstone (soft-delete) rather than hard-delete so the control-plane-cache
		// poller emits a delete delta and every node evicts the cached membership —
		// the removed member loses access within the staleness budget even if the
		// broadcast delta is dropped.
		muts := []*spanner.Mutation{spanner.UpdateMap("Memberships", map[string]any{
			"UserId":       targetUserID,
			"EnterpriseId": enterpriseID,
			"DeletedAt":    now,                     // app-side; DeletedAt has no allow_commit_timestamp
			"UpdatedAt":    spanner.CommitTimestamp, // commit-ts drives the poller
		})}
		// Revoke the member's refresh sessions for this enterprise so no new access
		// token can be minted for it.
		sit := txn.Query(ctx, spanner.Statement{
			SQL:    `SELECT TokenHash FROM Sessions WHERE UserId = @u AND EnterpriseId = @e AND RevokedAt IS NULL`,
			Params: map[string]any{"u": targetUserID, "e": enterpriseID},
		})
		if err := sit.Do(func(r *spanner.Row) error {
			var th string
			if cerr := r.Column(0, &th); cerr != nil {
				return cerr
			}
			muts = append(muts, spanner.UpdateMap("Sessions", map[string]any{"TokenHash": th, "RevokedAt": now}))
			return nil
		}); err != nil {
			return err
		}
		return txn.BufferWrite(muts)
	})
}

// --- Root (ownership) transfer ----------------------------------------------
//
// Root is the enterprise's owner. It holds the same permission set as admin
// (see internal/authz.Expand) and differs from it in exactly one authority: only
// root may hand ownership to someone else. Because the two roles are
// permission-identical, that authority CANNOT be expressed as a catalog
// permission — granting it to admin would make ownership meaningless, and
// granting it only to root would both break "admin holds every permission" and
// let a root mint a custom role carrying it. So it is an identity check, and it
// lives here, inside the transaction that performs the swap, rather than in the
// service layer: a handler-side check would race a concurrent transfer, and the
// role a handler can cheaply read is the cache-backed one, which is only
// approximately current. This is the one authorization decision in the system
// that must be exact, so it reads live state under serializable isolation.

// TransferRoot hands the enterprise's root membership to newRootUserID: the
// target becomes root and callerUserID (who must BE the current root) becomes
// admin, atomically, together with Enterprises.RootUserId.
//
// The outgoing root lands on admin rather than member deliberately: admin is
// permission-identical to root, so the only thing the transfer changes is
// ownership itself, and the person best placed to notice a mistake keeps the
// ability to fix it. Offboarding is then two explicit steps — transfer, then the
// new root calls RemoveMember.
//
// Errors: ErrNotRoot (caller is not the live root), ErrNotMember (target is not a
// live member), ErrSameUser (target is the caller).
func (s *Store) TransferRoot(ctx context.Context, enterpriseID, callerUserID, newRootUserID string) error {
	if callerUserID == "" {
		// Never treat an empty caller as "skip the check" — the operator path is a
		// separate, explicitly-named method (ForceTransferRoot). A bug that lost the
		// caller id must fail, not silently escalate.
		return ErrNotRoot
	}
	if callerUserID == newRootUserID {
		return ErrSameUser
	}
	return s.readWriteTxn(ctx, "TransferRoot", func(ctx context.Context, txn *spanner.ReadWriteTransaction) error {
		return transferRootInTxn(ctx, txn, enterpriseID, callerUserID, newRootUserID, false)
	})
}

// ForceTransferRoot performs the same atomic swap as TransferRoot WITHOUT the
// caller-is-root check. It exists for the case the authorized path cannot serve
// by construction: the root is gone (left the company, lost their identity
// provider account), so nobody can authorize the transfer.
//
// It is reachable only from the operator CLI and is never wired to an RPC, so no
// API caller can reach a transfer that skips the root check.
//
// allowNonMember additionally permits promoting a user who has no membership in
// the enterprise, creating one — for the orphan case where the departing root was
// the enterprise's sole member and there is no existing member to transfer to.
// This is the only path that grants a membership without an invitation, which is
// why it is off the API surface and behind its own flag.
func (s *Store) ForceTransferRoot(ctx context.Context, enterpriseID, newRootUserID string, allowNonMember bool) error {
	return s.readWriteTxn(ctx, "ForceTransferRoot", func(ctx context.Context, txn *spanner.ReadWriteTransaction) error {
		return transferRootInTxn(ctx, txn, enterpriseID, "", newRootUserID, allowNonMember)
	})
}

// transferRootInTxn is the shared body of TransferRoot and ForceTransferRoot. An
// empty callerUserID skips the caller-is-root check; only ForceTransferRoot may
// pass one, and TransferRoot rejects an empty caller before reaching here.
//
// The outgoing root is discovered from Enterprises.RootUserId rather than assumed
// to be the caller, so the operator path works with no caller at all and the two
// paths share one code path.
func transferRootInTxn(ctx context.Context, txn *spanner.ReadWriteTransaction, enterpriseID, callerUserID, newRootUserID string, allowNonMember bool) error {
	if newRootUserID == "" {
		return ErrNotMember
	}
	if callerUserID != "" {
		role, err := liveMembershipRole(ctx, txn, callerUserID, enterpriseID)
		if err != nil {
			// Not a member at all reads as "not the root" to the caller: whether they
			// were never a member or were removed is not information they need, and
			// both mean the same thing here.
			if errors.Is(err, ErrNotMember) {
				return ErrNotRoot
			}
			return err
		}
		if role != RoleRoot {
			return ErrNotRoot
		}
	}

	// The authoritative outgoing root. Reading it (rather than trusting the caller)
	// is also what keeps RootUserId and Memberships from drifting: both are written
	// from the same observation, in the same commit.
	entRow, err := txn.ReadRow(ctx, "Enterprises", spanner.Key{enterpriseID}, []string{"RootUserId"})
	if err != nil {
		if spanner.ErrCode(err) == codes.NotFound {
			return ErrEnterpriseNotFound
		}
		return err
	}
	var oldRootUserID string
	if err := entRow.Column(0, &oldRootUserID); err != nil {
		return err
	}
	if oldRootUserID == newRootUserID {
		return ErrSameUser
	}

	// The target must be a live member, unless the operator explicitly allowed
	// promoting a non-member.
	targetIsMember := true
	if _, err := liveMembershipRole(ctx, txn, newRootUserID, enterpriseID); err != nil {
		if !errors.Is(err, ErrNotMember) {
			return err
		}
		if !allowNonMember {
			return ErrNotMember
		}
		targetIsMember = false
	}

	muts := make([]*spanner.Mutation, 0, 3)
	if targetIsMember {
		muts = append(muts, spanner.UpdateMap("Memberships", map[string]any{
			"UserId":       newRootUserID,
			"EnterpriseId": enterpriseID,
			"Role":         RoleRoot,
			"UpdatedAt":    spanner.CommitTimestamp, // control-plane-cache poller
		}))
	} else {
		// InsertOrUpdate rather than Insert: a tombstoned row already exists for a
		// member who left, and this revives it as root with DeletedAt cleared.
		muts = append(muts, spanner.InsertOrUpdateMap("Memberships", map[string]any{
			"UserId":       newRootUserID,
			"EnterpriseId": enterpriseID,
			"Role":         RoleRoot,
			"DeletedAt":    nil,
			"CreatedAt":    spanner.CommitTimestamp,
			"UpdatedAt":    spanner.CommitTimestamp,
		}))
		glog.Warningf("ForceTransferRoot: creating membership for non-member: enterprise=%s user=%s",
			enterpriseID, newRootUserID)
	}

	// Demote the outgoing root. Skipped when their membership is already gone (an
	// operator repairing an enterprise whose root row was deleted by hand): the
	// point of the operation is that the new root exists, not that the old one is
	// tidied.
	if _, err := liveMembershipRole(ctx, txn, oldRootUserID, enterpriseID); err == nil {
		muts = append(muts, spanner.UpdateMap("Memberships", map[string]any{
			"UserId":       oldRootUserID,
			"EnterpriseId": enterpriseID,
			"Role":         RoleAdmin,
			"UpdatedAt":    spanner.CommitTimestamp, // control-plane-cache poller
		}))
	} else if !errors.Is(err, ErrNotMember) {
		return err
	} else {
		glog.Warningf("transferRootInTxn: outgoing root has no live membership, nothing to demote: enterprise=%s user=%s",
			enterpriseID, oldRootUserID)
	}

	muts = append(muts, spanner.UpdateMap("Enterprises", map[string]any{
		"EnterpriseId": enterpriseID,
		"RootUserId":   newRootUserID,
		"UpdatedAt":    spanner.CommitTimestamp, // control-plane-cache poller
	}))

	actor := "operator"
	if callerUserID != "" {
		actor = "self-service by " + callerUserID
	}
	glog.Infof("TransferRoot: enterprise=%s root=%s->%s (%s) createdMembership=%v",
		enterpriseID, oldRootUserID, newRootUserID, actor, !targetIsMember)
	return txn.BufferWrite(muts)
}

// RootUserID returns the enterprise's owner from Enterprises.RootUserId — the
// single-row answer to "who owns this enterprise", without scanning memberships.
// The column is kept in step with the root Memberships row by
// transferRootInTxn, which writes both in one commit. Returns
// ErrEnterpriseNotFound when the enterprise does not exist.
func (s *Store) RootUserID(ctx context.Context, enterpriseID string) (userID string, err error) {
	defer logRead("RootUserID", readStrong, time.Now(), &err)
	row, err := s.sc.Single().ReadRow(ctx, "Enterprises", spanner.Key{enterpriseID}, []string{"RootUserId"})
	if spanner.ErrCode(err) == codes.NotFound {
		return "", ErrEnterpriseNotFound
	}
	if err != nil {
		return "", err
	}
	if err := row.Column(0, &userID); err != nil {
		return "", err
	}
	return userID, nil
}

// UserByEmail resolves a user id from a primary email, case-insensitively. It
// serves the operator CLI, where a support request names an email and not a user
// id. Returns ErrUserNotFound when no account matches.
func (s *Store) UserByEmail(ctx context.Context, email string) (userID string, err error) {
	defer logRead("UserByEmail", readStrong, time.Now(), &err)
	norm := strings.ToLower(strings.TrimSpace(email))
	iter := s.sc.Single().Query(ctx, spanner.Statement{
		SQL:    `SELECT UserId FROM Users WHERE LOWER(PrimaryEmail) = @email LIMIT 1`,
		Params: map[string]any{"email": norm},
	})
	defer iter.Stop()
	row, err := iter.Next()
	if err == iterator.Done {
		return "", ErrUserNotFound
	}
	if err != nil {
		return "", err
	}
	if err := row.Column(0, &userID); err != nil {
		return "", err
	}
	return userID, nil
}

// --- Sessions (opaque refresh tokens; only the hash is stored) --------------

// RotationGrace is how long a rotated refresh token continues to work after
// its first rotation, so parallel refreshes started with the same token all
// succeed. Later refreshes using that old token do not extend the grace.
const RotationGrace = 30 * time.Second

// rotationColumnRecheck is how long the store caches the absence of the
// RotatedAt column before checking INFORMATION_SCHEMA again.
const rotationColumnRecheck = 5 * time.Minute

// sessionValid reports whether a stored session row is usable at now.
func sessionValid(now, expiresAt time.Time, revoked, rotated bool, rotatedAt time.Time) bool {
	if revoked || !now.Before(expiresAt) {
		return false
	}
	if rotated && !now.Before(rotatedAt.Add(RotationGrace)) {
		return false
	}
	return true
}

// hasRotatedAtColumn reports whether Sessions.RotatedAt exists in MainDB.
// It uses a strong single-use read and must be called outside a read-write
// transaction (Spanner forbids INFORMATION_SCHEMA inside read-write txns).
// Query errors are never cached.
func (s *Store) hasRotatedAtColumn(ctx context.Context) (bool, error) {
	s.rotColMu.Lock()
	if s.rotColKnown && s.rotColPresent {
		s.rotColMu.Unlock()
		return true, nil
	}
	if s.rotColKnown && !s.rotColPresent && s.nowClock().Sub(s.rotColChecked) < rotationColumnRecheck {
		s.rotColMu.Unlock()
		return false, nil
	}
	s.rotColMu.Unlock()

	iter := s.sc.Single().Query(ctx, spanner.Statement{
		SQL: `SELECT COLUMN_NAME
		        FROM INFORMATION_SCHEMA.COLUMNS
		       WHERE TABLE_SCHEMA = ''
		         AND TABLE_NAME = 'Sessions'
		         AND COLUMN_NAME = 'RotatedAt'`,
	})
	defer iter.Stop()
	found := false
	err := iter.Do(func(_ *spanner.Row) error {
		found = true
		return nil
	})
	if err != nil {
		return false, err
	}

	s.rotColMu.Lock()
	s.rotColKnown = true
	s.rotColPresent = found
	s.rotColChecked = s.nowClock()
	s.rotColMu.Unlock()
	return found, nil
}

// CreateSession stores a refresh token by hash, scoped to (userID, enterpriseID).
func (s *Store) CreateSession(ctx context.Context, tokenHash, userID, enterpriseID string, expiresAt time.Time) error {
	return s.apply(ctx, "CreateSession", []*spanner.Mutation{
		spanner.InsertMap("Sessions", map[string]any{
			"TokenHash":    tokenHash,
			"UserId":       userID,
			"EnterpriseId": enterpriseID,
			"CreatedAt":    spanner.CommitTimestamp,
			"ExpiresAt":    expiresAt,
		}),
	})
}

// Session is a stored refresh session's scope.
type Session struct {
	UserID       string
	EnterpriseID string
}

// VerifySession returns the session for a refresh-token hash if it exists, is
// neither expired (relative to now) nor revoked, and (when rotated and the
// RotatedAt column exists) is still within RotationGrace of its first rotation;
// otherwise ErrSessionInvalid.
func (s *Store) VerifySession(ctx context.Context, tokenHash string, now time.Time) (*Session, error) {
	hasRot, err := s.hasRotatedAtColumn(ctx)
	if err != nil {
		return nil, err
	}
	cols := []string{"UserId", "EnterpriseId", "ExpiresAt", "RevokedAt"}
	if hasRot {
		cols = append(cols, "RotatedAt")
	}
	row, err := s.sc.Single().ReadRow(ctx, "Sessions", spanner.Key{tokenHash}, cols)
	if spanner.ErrCode(err) == codes.NotFound {
		return nil, ErrSessionInvalid
	}
	if err != nil {
		return nil, err
	}
	var (
		sess      Session
		expiresAt time.Time
		revokedAt spanner.NullTime
		rotatedAt spanner.NullTime
	)
	if hasRot {
		if err := row.Columns(&sess.UserID, &sess.EnterpriseID, &expiresAt, &revokedAt, &rotatedAt); err != nil {
			return nil, err
		}
	} else {
		if err := row.Columns(&sess.UserID, &sess.EnterpriseID, &expiresAt, &revokedAt); err != nil {
			return nil, err
		}
	}
	if !sessionValid(now, expiresAt, revokedAt.Valid, hasRot && rotatedAt.Valid, rotatedAt.Time) {
		return nil, ErrSessionInvalid
	}
	return &sess, nil
}

// RevokeSession marks a refresh session revoked (idempotent; no error if absent
// or already revoked).
func (s *Store) RevokeSession(ctx context.Context, tokenHash string, now time.Time) error {
	err := s.apply(ctx, "RevokeSession", []*spanner.Mutation{
		spanner.UpdateMap("Sessions", map[string]any{
			"TokenHash": tokenHash,
			"RevokedAt": now,
		}),
	})
	// An UPDATE mutation on a missing row returns NotFound; treat logout of an
	// unknown/expired session as a no-op so it stays idempotent.
	if spanner.ErrCode(err) == codes.NotFound {
		return nil
	}
	return err
}

// RotateSession atomically inserts a fresh session under newHash (same user,
// re-scoped to enterpriseID, inheriting the old row's ExpiresAt so rotation is
// lifetime-neutral). When Sessions.RotatedAt exists, the old row is kept and
// marked with RotatedAt on its first rotation so parallel refreshes started
// with oldHash continue to succeed for RotationGrace without extending the
// grace on later uses; on that first rotation it also deletes the user's rows
// that are past ExpiresAt or past RotatedAt + RotationGrace. When RotatedAt
// does not yet exist, it deletes oldHash immediately. Returns ErrSessionInvalid
// if the old session is missing, expired, revoked, or past its rotation grace.
func (s *Store) RotateSession(ctx context.Context, oldHash, newHash, enterpriseID string, now time.Time) error {
	hasRot, err := s.hasRotatedAtColumn(ctx)
	if err != nil {
		return err
	}
	return s.readWriteTxn(ctx, "RotateSession", func(ctx context.Context, txn *spanner.ReadWriteTransaction) error {
		cols := []string{"UserId", "ExpiresAt", "RevokedAt"}
		if hasRot {
			cols = append(cols, "RotatedAt")
		}
		row, err := txn.ReadRow(ctx, "Sessions", spanner.Key{oldHash}, cols)
		if spanner.ErrCode(err) == codes.NotFound {
			return ErrSessionInvalid
		}
		if err != nil {
			return err
		}
		var (
			userID    string
			expiresAt time.Time
			revokedAt spanner.NullTime
			rotatedAt spanner.NullTime
		)
		if hasRot {
			if err := row.Columns(&userID, &expiresAt, &revokedAt, &rotatedAt); err != nil {
				return err
			}
		} else {
			if err := row.Columns(&userID, &expiresAt, &revokedAt); err != nil {
				return err
			}
		}
		if !sessionValid(now, expiresAt, revokedAt.Valid, hasRot && rotatedAt.Valid, rotatedAt.Time) {
			return ErrSessionInvalid
		}
		muts := []*spanner.Mutation{
			spanner.InsertMap("Sessions", map[string]any{
				"TokenHash":    newHash,
				"UserId":       userID,
				"EnterpriseId": enterpriseID,
				"CreatedAt":    spanner.CommitTimestamp,
				"ExpiresAt":    expiresAt, // inherit the original hard expiry
			}),
		}
		if !hasRot {
			muts = append(muts, spanner.Delete("Sessions", spanner.Key{oldHash}))
		} else if !rotatedAt.Valid {
			muts = append(muts, spanner.UpdateMap("Sessions", map[string]any{
				"TokenHash": oldHash,
				"RotatedAt": now,
			}))
			// Delete this user's spent rows only on the first rotation of oldHash
			// so parallel retries inside RotationGrace skip the index lookup and
			// base-table reads.
			sit := txn.Query(ctx, spanner.Statement{
				SQL:    `SELECT TokenHash, ExpiresAt, RotatedAt FROM Sessions@{FORCE_INDEX=SessionsByUser} WHERE UserId = @uid`,
				Params: map[string]any{"uid": userID},
			})
			if derr := sit.Do(func(r *spanner.Row) error {
				var (
					th    string
					exp   time.Time
					rotAt spanner.NullTime
				)
				if cerr := r.Columns(&th, &exp, &rotAt); cerr != nil {
					return cerr
				}
				if th == oldHash {
					return nil
				}
				if !now.Before(exp) || (rotAt.Valid && !now.Before(rotAt.Time.Add(RotationGrace))) {
					muts = append(muts, spanner.Delete("Sessions", spanner.Key{th}))
				}
				return nil
			}); derr != nil {
				return derr
			}
		}
		// A refresh, including a switch to another enterprise, is activity for the
		// enterprise the new session is scoped to (add-free-tier).
		m, err := touchEnterpriseInTxn(ctx, txn, enterpriseID, now)
		if err != nil {
			return err
		}
		if m != nil {
			muts = append(muts, m)
		}
		return txn.BufferWrite(muts)
	})
}

// CountUserSessions returns the number of stored session rows for userID.
func (s *Store) CountUserSessions(ctx context.Context, userID string) (int, error) {
	iter := s.sc.Single().ReadUsingIndex(ctx, "Sessions", "SessionsByUser",
		spanner.Key{userID}, []string{"TokenHash"})
	defer iter.Stop()
	count := 0
	if err := iter.Do(func(_ *spanner.Row) error {
		count++
		return nil
	}); err != nil {
		return 0, err
	}
	return count, nil
}

// --- API keys (opaque, enterprise-scoped; only the hash is stored) ----------

// APIKey is an API key's non-secret metadata. It never carries the raw secret
// or its hash — the secret is returned only once, at creation. Zero-value
// times mean "unset": LastUsedAt (never used), ExpiresAt (non-expiring),
// RevokedAt (active).
type APIKey struct {
	KeyID           string
	EnterpriseID    string
	Label           string
	Last4           string // non-secret display fragment (last 4 chars)
	CreatedByUserID string
	Scopes          []string // RBAC scope set; nil/empty = member-equivalent default
	// AgentSelectors is the key's agent reach. Unlike Scopes, nil/empty is NOT a
	// member-equivalent default — it means the key reaches NO agent, because a key
	// never borrows the selectors of the user who created it.
	AgentSelectors []string
	// DatasetSelectors is the key's dataset reach, under the same no-default rule.
	// A key whose DatasetSelectors names one dataset is what a "per-project key" is.
	DatasetSelectors []string
	// SubjectSelectors is the key's SUBJECT reach (add-memory-scopes), under the
	// same no-default rule. Empty is what every key minted before the namespace
	// existed carries, so no live credential gains reach over a person's memory.
	SubjectSelectors []string
	CreatedAt        time.Time
	LastUsedAt       time.Time
	ExpiresAt        time.Time
	RevokedAt        time.Time
}

// CreateAPIKeyInput is the data CreateAPIKey persists. KeyHash/Last4 come from
// token.NewAPIKey (the store never sees the raw secret). ExpiresAt is optional;
// nil means the key never expires.
type CreateAPIKeyInput struct {
	EnterpriseID    string
	CreatedByUserID string
	Label           string
	Last4           string
	KeyHash         string
	ExpiresAt       *time.Time
	// Scopes is the key's RBAC scope set (concrete catalog permissions). Empty
	// leaves the column NULL, so the key resolves to the member-equivalent default.
	Scopes []string
	// AgentSelectors is the key's agent reach. Empty leaves the column NULL, which
	// means the key reaches no agent — deliberately NOT a blanket default.
	AgentSelectors []string
	// DatasetSelectors is the key's dataset reach, under the same rule: empty leaves
	// the column NULL and the key reaches no dataset.
	DatasetSelectors []string
	// SubjectSelectors is the key's SUBJECT reach (add-memory-scopes), under the
	// same rule: empty leaves the column NULL and the key reaches no subject scope.
	SubjectSelectors []string
}

// ResolvedAPIKey is what a valid key resolves to on the request hot path: the
// tenancy (EnterpriseID), the minting user for attribution (CreatedByUserID),
// and the enterprise's entitlement state — Tier and TrialEndsAt — joined in,
// since the opaque key carries no entitlement claims the way a JWT does.
// TrialEndsAt is zero when the enterprise has no known deadline (fail-open,
// matching the token path).
type ResolvedAPIKey struct {
	KeyID           string
	EnterpriseID    string
	CreatedByUserID string
	// Tier is the enterprise's tier, read from its row at validation time so a key
	// on a paid enterprise resolves to that paid tier. A NULL/empty column (a row
	// not yet backfilled) resolves to the trial tier, matching what the key path
	// hardcoded before the column existed.
	Tier        entitlements.Tier
	TrialEndsAt time.Time
	// Scopes is the key's RBAC scope set, used by the authorization interceptor as
	// the key principal's effective permissions. Empty resolves to the
	// member-equivalent default (see internal/authz.DefaultAPIKeyScopes).
	Scopes []string
	// AgentSelectors is the key's agent reach, used by the selector interceptor as
	// the key principal's reachable agents. Empty means NO agent — there is no
	// default to fall back on, by design.
	AgentSelectors []string
	// DatasetSelectors is the key's dataset reach, used by the same interceptor in
	// the dataset namespace. Empty means NO dataset, under the same no-default rule.
	DatasetSelectors []string
	// SubjectSelectors is the key's SUBJECT reach (add-memory-scopes), the third
	// namespace, under the same no-default rule. Empty means NO subject scope, which
	// is what every key minted before the namespace existed carries: the column is
	// deliberately not backfilled, so no live credential gains reach over a person's
	// memory at deploy.
	SubjectSelectors []string
}

// CreateAPIKey inserts a new API-key row (hash-only) and returns its non-secret
// metadata, reading the row back so CreatedAt reflects the server commit
// timestamp.
func (s *Store) CreateAPIKey(ctx context.Context, in CreateAPIKeyInput) (*APIKey, error) {
	keyID := newID()
	row := map[string]any{
		"KeyId":           keyID,
		"KeyHash":         in.KeyHash,
		"EnterpriseId":    in.EnterpriseID,
		"CreatedByUserId": in.CreatedByUserID,
		"Label":           in.Label,
		"Last4":           in.Last4,
		"CreatedAt":       spanner.CommitTimestamp,
		"UpdatedAt":       spanner.CommitTimestamp, // control-plane-cache poller
	}
	// Omit ExpiresAt entirely when non-expiring so the column stays NULL.
	if in.ExpiresAt != nil {
		row["ExpiresAt"] = *in.ExpiresAt
	}
	// Omit Scopes when empty so the column stays NULL (→ member-equivalent default).
	if len(in.Scopes) > 0 {
		row["Scopes"] = in.Scopes
	}
	// Omit AgentSelectors when empty so the column stays NULL. NULL here means "no
	// agent access", so unlike Scopes there is no default the key falls back to.
	if len(in.AgentSelectors) > 0 {
		row["AgentSelectors"] = in.AgentSelectors
	}
	// Same for DatasetSelectors: NULL means "no dataset access", never a default.
	if len(in.DatasetSelectors) > 0 {
		row["DatasetSelectors"] = in.DatasetSelectors
	}
	// And for SubjectSelectors: NULL means "no subject access", never a default.
	if len(in.SubjectSelectors) > 0 {
		row["SubjectSelectors"] = in.SubjectSelectors
	}
	if err := s.apply(ctx, "CreateAPIKey", []*spanner.Mutation{spanner.InsertMap("ApiKeys", row)}); err != nil {
		return nil, err
	}
	k, err := s.GetAPIKey(ctx, keyID)
	if err != nil {
		return nil, err
	}
	// Publish the key so OTHER nodes can resolve it without waiting for the leader's
	// poll. The caller's very next request is the one that uses this key, and it may
	// land on any node; before this, that node's weak read could miss the row and
	// reject a credential the platform had just issued.
	//
	// Deliberately at the WRITE side. Key resolution runs pre-auth and unrate-limited
	// (see resolveAPIKeyLive), so the cost belongs here — on a rare, authenticated
	// operation that is already writing to Spanner — not on every anonymous request.
	//
	// GetAPIKey read the row back, so CreatedAt is the real commit timestamp; it and
	// UpdatedAt are the same mutation's commit, which is what the leader's stream
	// orders on. Best-effort: a dropped publish leaves the key to arrive by the
	// leader's poll, so a failure here must never fail the mint.
	s.publishAPIKey(in.KeyHash, k)
	return k, nil
}

// publishAPIKey hands the newly minted key to the fleet publisher, if one is
// installed. It carries every field resolveAPIKeyLive reads — including the scope
// and selector columns, since a published row that resolved permissions but not
// selectors would reach nothing at all.
func (s *Store) publishAPIKey(keyHash string, k *APIKey) {
	if s.publishKey == nil || keyHash == "" || k == nil {
		return
	}
	s.publishKey(cpcache.Delta{
		Table: cpcache.TableApiKeys,
		Key:   keyHash, // the ApiKeys cache keys directly on the hash
		Op:    cpcache.OpUpsert,
		Row: cpcache.Row{
			KeyID:            k.KeyID,
			EnterpriseID:     k.EnterpriseID,
			CreatedByUserID:  k.CreatedByUserID,
			ExpiresAt:        k.ExpiresAt,
			RevokedAt:        k.RevokedAt,
			Scopes:           k.Scopes,
			AgentSelectors:   k.AgentSelectors,
			DatasetSelectors: k.DatasetSelectors,
			SubjectSelectors: k.SubjectSelectors,
		},
		CommitTs: k.CreatedAt,
	})
}

// GetAPIKey reads one key's metadata by id. It returns ErrAPIKeyNotFound
// when there is no such key.
func (s *Store) GetAPIKey(ctx context.Context, keyID string) (*APIKey, error) {
	row, err := s.sc.Single().ReadRow(ctx, "ApiKeys", spanner.Key{keyID},
		[]string{"KeyId", "EnterpriseId", "Label", "Last4", "CreatedByUserId", "Scopes", "AgentSelectors", "DatasetSelectors", "SubjectSelectors", "CreatedAt", "LastUsedAt", "ExpiresAt", "RevokedAt"})
	if spanner.ErrCode(err) == codes.NotFound {
		return nil, ErrAPIKeyNotFound
	}
	if err != nil {
		return nil, err
	}
	return scanAPIKey(row)
}

// scanAPIKey maps a Spanner row (the standard metadata column set) to an APIKey,
// collapsing NULL Label/Last4/times to zero values.
func scanAPIKey(row *spanner.Row) (*APIKey, error) {
	var (
		k                          APIKey
		label, last4               spanner.NullString
		lastUsed, expires, revoked spanner.NullTime
		createdAt                  time.Time
	)
	if err := row.Columns(&k.KeyID, &k.EnterpriseID, &label, &last4, &k.CreatedByUserID, &k.Scopes, &k.AgentSelectors, &k.DatasetSelectors, &k.SubjectSelectors, &createdAt, &lastUsed, &expires, &revoked); err != nil {
		return nil, err
	}
	k.Label = label.StringVal
	k.Last4 = last4.StringVal
	k.CreatedAt = createdAt
	if lastUsed.Valid {
		k.LastUsedAt = lastUsed.Time
	}
	if expires.Valid {
		k.ExpiresAt = expires.Time
	}
	if revoked.Valid {
		k.RevokedAt = revoked.Time
	}
	return &k, nil
}

// ListAPIKeys returns an enterprise's keys as non-secret metadata, most-recent
// first. It returns every key (active and revoked) so the console can show
// revoked keys too; the raw secret and hash are never returned.
func (s *Store) ListAPIKeys(ctx context.Context, enterpriseID string) (out []*APIKey, err error) {
	defer logRead("ListAPIKeys", readStrong, time.Now(), &err)
	iter := s.sc.Single().Query(ctx, spanner.Statement{
		SQL: `SELECT KeyId, EnterpriseId, Label, Last4, CreatedByUserId, Scopes, AgentSelectors, DatasetSelectors, SubjectSelectors, CreatedAt, LastUsedAt, ExpiresAt, RevokedAt
		      FROM ApiKeys WHERE EnterpriseId = @ent ORDER BY CreatedAt DESC`,
		Params: map[string]any{"ent": enterpriseID},
	})
	defer iter.Stop()
	err = iter.Do(func(r *spanner.Row) error {
		k, serr := scanAPIKey(r)
		if serr != nil {
			return serr
		}
		out = append(out, k)
		return nil
	})
	return out, err
}

// RevokeAPIKey marks a key revoked (RevokedAt = now), scoped to enterpriseID so
// a caller cannot revoke another enterprise's key. Returns ErrAPIKeyNotFound if
// no such key exists in the enterprise. Effective on the next request, since
// validation is a per-request lookup.
func (s *Store) RevokeAPIKey(ctx context.Context, enterpriseID, keyID string, now time.Time) (time.Time, error) {
	// Captured inside the transaction so the revoked row can be PUBLISHED after it
	// commits. Reset per attempt: Spanner may replay the closure, and values carried
	// over from a discarded attempt would be published as though they had committed.
	var pub cpcache.Row
	var keyHash string
	commitTs, err := s.readWriteTxnAt(ctx, "RevokeAPIKey", func(ctx context.Context, txn *spanner.ReadWriteTransaction) error {
		pub, keyHash = cpcache.Row{}, ""
		// THE WHOLE CACHED COLUMN SET, not just the tenancy check.
		//
		// The publish below must reproduce the row the LEADER would broadcast, field
		// for field. Cache.Apply is last-writer-wins and ignores a delta whose commit
		// timestamp is not NEWER than the cached one — so the leader's later re-read of
		// this same row, carrying the identical UpdatedAt, is DROPPED. Whatever this
		// publish puts in the cache is what stays there until the next write to the key.
		// A partial row would therefore be pinned, not corrected.
		row, rerr := txn.ReadRow(ctx, "ApiKeys", spanner.Key{keyID},
			[]string{"EnterpriseId", "KeyHash", "CreatedByUserId", "ExpiresAt", "Scopes", "AgentSelectors", "DatasetSelectors"})
		if spanner.ErrCode(rerr) == codes.NotFound {
			return ErrAPIKeyNotFound
		}
		if rerr != nil {
			return rerr
		}
		var (
			ent, hash                      string
			createdBy                      spanner.NullString
			expiresAt                      spanner.NullTime
			scopes, agentSels, datasetSels []string
		)
		if cerr := row.Columns(&ent, &hash, &createdBy, &expiresAt, &scopes, &agentSels, &datasetSels); cerr != nil {
			return cerr
		}
		// Cross-tenant key: treat as not found so revoke never confirms a key's
		// existence in another enterprise.
		if ent != enterpriseID {
			return ErrAPIKeyNotFound
		}
		keyHash = hash
		pub = cpcache.Row{
			KeyID:            keyID,
			EnterpriseID:     ent,
			CreatedByUserID:  createdBy.StringVal,
			ExpiresAt:        expiresAt.Time, // zero when NULL, which is what a non-expiring key means
			RevokedAt:        now,            // the value this transaction is about to store
			Scopes:           scopes,
			AgentSelectors:   agentSels,
			DatasetSelectors: datasetSels,
		}
		return txn.BufferWrite([]*spanner.Mutation{
			spanner.UpdateMap("ApiKeys", map[string]any{"KeyId": keyID, "RevokedAt": now, "UpdatedAt": spanner.CommitTimestamp}),
		})
	})
	if err != nil {
		return now, err
	}
	// AFTER the commit, never inside it. A publish from a transaction that then
	// aborted would tell the fleet a live key was dead — the one direction of error
	// this path must not produce, since it is indistinguishable from a real
	// revocation and no later delta would correct it.
	s.publishRevokedAPIKey(keyHash, pub, commitTs)
	return now, nil
}

// publishRevokedAPIKey hands a just-revoked key to the fleet publisher, so other
// nodes reject it without waiting for the leader's next poll.
//
// AN UPSERT, NOT A DELETE. The resolver's free rejection depends on FINDING the row
// and seeing RevokedAt set; a delete would evict it, turning the next request into a
// cache miss and a live read — slower, and it would lose the property that a cached
// invalid is authoritative regardless of freshness.
//
// commitTs MUST be the transaction's commit timestamp, which is what the row's
// UpdatedAt holds, so this delta and the leader's eventual re-read of the same row
// order identically.
//
// Best-effort, and it NARROWS the window in which a revoked key is still honored
// elsewhere — it does not close it. The staleness budget remains the bound: a node
// that misses this publish must still stop honoring the key within that budget, which
// is why nothing here may be read as licensing a longer one.
func (s *Store) publishRevokedAPIKey(keyHash string, row cpcache.Row, commitTs time.Time) {
	if s.publishKey == nil || keyHash == "" {
		return
	}
	s.publishKey(cpcache.Delta{
		Table:    cpcache.TableApiKeys,
		Key:      keyHash, // the ApiKeys cache keys directly on the hash
		Op:       cpcache.OpUpsert,
		Row:      row,
		CommitTs: commitTs,
	})
}

// resolveAPIKeyLive validates a presented key by hash directly against Spanner
// and returns its tenancy. It rejects an unknown, revoked, or expired key (and
// one whose enterprise is missing or tombstoned) with ErrAPIKeyInvalid. The key
// row is read from the unique STORING hash index in one hit; the enterprise read
// pulls the full cached column set so it can populate the cache (with the row's
// real commit timestamp) and record the key's re-validation time. It is the
// fall-through for the cache-first ResolveAPIKey (see cache.go).
func (s *Store) resolveAPIKeyLive(ctx context.Context, keyHash string, now time.Time) (rk *ResolvedAPIKey, err error) {
	defer logRead("ResolveAPIKey", readWeak, time.Now(), &err)
	// Every read in this function is readWeak: on a leader-remote MIG (e.g. asia) a
	// caller-local replica serves them without the cross-region hop to the nam
	// leader (control-plane is nam-eur-asia1); on a leader-local MIG they are strong
	// anyway. Because the cache-first path (see cache.go) re-validates only once per
	// D8 stalenessBudget, the state behind a served answer can lag the leader by up
	// to stalenessBudget + readMaxStaleness. Safe for the REVOCATION direction:
	// revoke/expiry are monotonic (a stale read never resurrects a dead key), and a
	// revocation is also propagated out-of-band by the cpcache invalidation delta.
	//
	// THE READS STAY WEAK ON PURPOSE — DO NOT ADD A CONFIRMING READ HERE.
	//
	// The reasoning above was silent on the CREATION direction: a key minted moments
	// ago may be absent from a weak read, and this function would then reject a valid
	// credential as invalid. That is a real defect, and it is fixed at the WRITE side
	// instead — CreateAPIKey publishes the new key to the control-plane cache (see
	// publishKey) so other nodes resolve it without waiting for the leader's poll.
	//
	// It is not fixed here because this function runs BEFORE the caller is
	// authenticated: any party can present an arbitrary bearer token and drive it,
	// and nothing in the repo rate-limits that path. A confirming read would let an
	// anonymous caller pull extra control-plane reads toward the leader region — on
	// measured numbers, a strong read is ~218ms against ~39ms weak, so it would also
	// hold a bogus request open roughly six times longer. The confirm-the-negative
	// pattern applied to the membership and role resolvers (cache.go) is correct
	// there precisely because those callers are authenticated, so the extra read is
	// attributable to a known principal. Completing the pattern here would undo that
	// distinction.
	iter := s.controlPlaneRead(readWeak).ReadUsingIndex(ctx, "ApiKeys", "ApiKeysByHash", spanner.Key{keyHash},
		[]string{"KeyId", "EnterpriseId", "CreatedByUserId", "ExpiresAt", "RevokedAt"})
	defer iter.Stop()
	var (
		found                   bool
		keyID, entID, createdBy string
		expiresAt, revokedAt    spanner.NullTime
	)
	if err = iter.Do(func(r *spanner.Row) error {
		if found {
			return nil // unique index; ignore any impossible extra row
		}
		found = true
		return r.Columns(&keyID, &entID, &createdBy, &expiresAt, &revokedAt)
	}); err != nil {
		return nil, err
	}
	// An ABSENT row is where a published key is recovered. A cache entry is evidence
	// the row committed — strictly better evidence than a stale read's absence — and
	// the lookup is in-memory, so the pre-auth constraint above is preserved: no
	// Spanner read is added. Without this the mint-time publish would be inert, since
	// resolveAPIKeyCache gates on keyCheck, which only this function sets on success.
	var cached *cpcache.Row
	if !found && s.cache != nil {
		if kr, ok := s.cache.LookupAPIKey(keyHash); ok {
			cached = &kr
			keyID, entID, createdBy = kr.KeyID, kr.EnterpriseID, kr.CreatedByUserID
			expiresAt = spanner.NullTime{Time: kr.ExpiresAt, Valid: !kr.ExpiresAt.IsZero()}
			revokedAt = spanner.NullTime{Time: kr.RevokedAt, Valid: !kr.RevokedAt.IsZero()}
			found = true
			glog.Infof("cpcache: recovered ApiKeys row from cache for a key absent from a weak read (hash=%s)", keyHash)
		}
	}
	if !found || revokedAt.Valid || (expiresAt.Valid && !now.Before(expiresAt.Time)) {
		return nil, ErrAPIKeyInvalid
	}
	// THE REMAINING TWO READS ARE INDEPENDENT AND ARE ISSUED AT ONCE. The enterprise
	// row is keyed by entID and the key's base row by keyID; both keys are already in
	// hand from the index read, neither read feeds the other. They also already ran on
	// SEPARATE single-use transactions at possibly different instants, so overlapping
	// them weakens no guarantee that existed — it only stops paying two leader-remote
	// round trips end to end where one would do.
	//
	// A plain WaitGroup, not an errgroup: cancelling one read because the other failed
	// would replace a real error with a context cancellation, and the REJECTION
	// PRECEDENCE below is load-bearing — a missing or tombstoned enterprise must still
	// reject the key as ErrAPIKeyInvalid even if the scopes read also failed. Both run
	// to completion and are judged in the original order.
	//
	// The scopes read is launched ONLY when the key came from Spanner. A cache-
	// recovered key must not issue it at all (see the branch below), so this is not
	// merely an optimization: a base-row read by KeyId would miss for exactly the
	// reason the index read did.
	//
	// The pre-auth constraint documented above is preserved. Both reads are still
	// gated behind a key hash that resolved to a live, unrevoked, unexpired row, so an
	// anonymous caller presenting a bogus token still costs exactly the one index read
	// it always did.
	var (
		entRow, scRow *spanner.Row
		rerr, serr    error
		wg            sync.WaitGroup
	)
	wg.Add(1)
	go func() {
		defer wg.Done()
		entRow, rerr = s.controlPlaneRead(readWeak).ReadRow(ctx, "Enterprises", spanner.Key{entID},
			[]string{"TrialEndsAt", "Tier", "AccessTokensInvalidBefore", "LexicalEnabledAt", "LexicalReadyAt", "GatewayPlanEndedAt", "DeletedAt", "UpdatedAt"})
	}()
	if cached == nil {
		wg.Add(1)
		go func() {
			defer wg.Done()
			scRow, serr = s.controlPlaneRead(readWeak).ReadRow(ctx, "ApiKeys", spanner.Key{keyID},
				[]string{"Scopes", "AgentSelectors", "DatasetSelectors", "SubjectSelectors"})
		}()
	}
	wg.Wait()

	if spanner.ErrCode(rerr) == codes.NotFound {
		return nil, ErrAPIKeyInvalid
	}
	if rerr != nil {
		return nil, rerr
	}
	var (
		te, entInvalidBefore, entLexicalEnabled, entLexicalReady, entGatewayEnded, entDeleted, entUpdated spanner.NullTime
		entTier                                                                                           spanner.NullString
	)
	if err = entRow.Columns(&te, &entTier, &entInvalidBefore, &entLexicalEnabled, &entLexicalReady, &entGatewayEnded, &entDeleted, &entUpdated); err != nil {
		return nil, err
	}
	s.cacheEnterprise(entID, te, entTier, entInvalidBefore, entLexicalEnabled, entLexicalReady, entGatewayEnded, entDeleted, entUpdated)
	// A tombstoned enterprise (deleted, which also tombstones its keys) rejects
	// the key just as a hard-deleted one used to — see DeleteEnterprise.
	if entDeleted.Valid {
		return nil, ErrAPIKeyInvalid
	}
	// This node has now re-validated the key against Spanner; the cache-first path
	// serves it (once the puller/reload populates the key row) until the budget
	// lapses. See resolveAPIKeyCache.
	//
	// NOT recorded when the key was recovered from cache: this record means
	// "re-validated against Spanner within the budget", and a cache consult is not
	// that. Borrowing it would quietly extend the D8 revocation budget, which is the
	// one invariant here that is security-load-bearing. The next request re-reads
	// weakly and, by then, will normally find the row.
	if s.cache != nil && cached == nil {
		s.keyCheck.Store(keyHash, now)
	}
	rk = &ResolvedAPIKey{KeyID: keyID, EnterpriseID: entID, CreatedByUserID: createdBy, Tier: tierOrTrial(entTier.StringVal)}
	if te.Valid {
		rk.TrialEndsAt = te.Time
	}
	// Scopes and the selector columns are not stored on the ApiKeysByHash index, so
	// they come from the base row by KeyId — the read issued alongside the enterprise
	// read above (cache hits carry them in the cached row; this is the miss path). All
	// must come from the same read: a key that resolved its permissions but not its
	// selectors would reach nothing at all.
	// When the key came from cache, its scopes and selectors come from that SAME
	// cached row: a base-row read by KeyId would miss for exactly the reason the
	// index read did. Taking them from one row also preserves the invariant this read
	// already documents — permissions and selectors must never come from two
	// different instants.
	if cached != nil {
		rk.Scopes, rk.AgentSelectors, rk.DatasetSelectors, rk.SubjectSelectors =
			cached.Scopes, cached.AgentSelectors, cached.DatasetSelectors, cached.SubjectSelectors
		return rk, nil
	}
	if serr != nil {
		return nil, serr
	}
	if serr = scRow.Columns(&rk.Scopes, &rk.AgentSelectors, &rk.DatasetSelectors, &rk.SubjectSelectors); serr != nil {
		return nil, serr
	}
	return rk, nil
}

// ResolveAPIKeyByID resolves a key by its id rather than its secret, for work the
// platform runs later on a caller's behalf (add-remote-mcp: a submitted formation
// re-establishes its submitter's authority when it runs). It answers exactly what
// ResolveAPIKey answers for the same key: ErrAPIKeyInvalid for a key that is
// revoked, expired, or whose enterprise is deleted, and otherwise the key's CURRENT
// scopes and selectors, so a key narrowed after it submitted work runs that work
// under its narrowed reach.
//
// STRONG, unlike ResolveAPIKey. That function runs before the caller is
// authenticated and keeps its reads weak for that reason; this one is driven only
// by the platform, for a principal that already authenticated once, and the
// property it exists for is that a revocation made a moment ago is honored.
func (s *Store) ResolveAPIKeyByID(ctx context.Context, keyID string, now time.Time) (rk *ResolvedAPIKey, err error) {
	defer logRead("ResolveAPIKeyByID", readStrong, time.Now(), &err)
	row, err := s.sc.Single().ReadRow(ctx, "ApiKeys", spanner.Key{keyID},
		[]string{"EnterpriseId", "CreatedByUserId", "ExpiresAt", "RevokedAt",
			"Scopes", "AgentSelectors", "DatasetSelectors", "SubjectSelectors"})
	if spanner.ErrCode(err) == codes.NotFound {
		return nil, ErrAPIKeyInvalid
	}
	if err != nil {
		return nil, err
	}
	rk = &ResolvedAPIKey{KeyID: keyID}
	var expiresAt, revokedAt spanner.NullTime
	if err = row.Columns(&rk.EnterpriseID, &rk.CreatedByUserID, &expiresAt, &revokedAt,
		&rk.Scopes, &rk.AgentSelectors, &rk.DatasetSelectors, &rk.SubjectSelectors); err != nil {
		return nil, err
	}
	if revokedAt.Valid || (expiresAt.Valid && !now.Before(expiresAt.Time)) {
		return nil, ErrAPIKeyInvalid
	}
	entRow, err := s.sc.Single().ReadRow(ctx, "Enterprises", spanner.Key{rk.EnterpriseID},
		[]string{"TrialEndsAt", "Tier", "DeletedAt"})
	if spanner.ErrCode(err) == codes.NotFound {
		return nil, ErrAPIKeyInvalid
	}
	if err != nil {
		return nil, err
	}
	var te, deleted spanner.NullTime
	var tier spanner.NullString
	if err = entRow.Columns(&te, &tier, &deleted); err != nil {
		return nil, err
	}
	if deleted.Valid {
		return nil, ErrAPIKeyInvalid
	}
	rk.Tier = tierOrTrial(tier.StringVal)
	if te.Valid {
		rk.TrialEndsAt = te.Time
	}
	return rk, nil
}

// TouchAPIKey records a key's last-use time (best-effort). It is called off the
// request path: any failure (including a key deleted between validation and the
// touch) is logged and swallowed, never surfaced to the caller.
//
// ITS LOG LINES SAY "(async)" BECAUSE ITS LATENCY IS NOT THE CALLER'S. The write is
// driven from a goroutine on a detached context (see authmw.identityFromAPIKey), so
// it commits alongside the response rather than before it — but it lands in the same
// [spanner] stream as the blocking reads, where an unlabelled cross-region write is
// easy to mistake for time the request actually spent.
//
// It deliberately does NOT stamp UpdatedAt (unlike every other ApiKeys write):
// LastUsedAt is not a cached field, and bumping UpdatedAt on every key use would
// make the control-plane-cache poller re-broadcast an actively-used key on every
// single request — exactly the Spanner-read churn the cache exists to remove.
//
// It also coalesces: at most one write per key per touchCoalesceWindow, so a
// steady stream of requests on one key does not become a steady stream of
// cross-region control-plane writes (see touchCoalesceWindow). The window
// timestamp is recorded optimistically before the write, so a burst of
// concurrent requests collapses to a single write; a failed write is not
// retried until the window lapses (fail-closed on write volume — LastUsedAt is
// informational, so lagging it under a transient error is acceptable).
func (s *Store) TouchAPIKey(ctx context.Context, keyID string) {
	now := time.Now()
	if v, ok := s.touchSeen.Load(keyID); ok && now.Sub(v.(time.Time)) < s.touchCoalesceWindow {
		return
	}
	s.touchSeen.Store(keyID, now)
	err := s.apply(ctx, "TouchAPIKey (async)", []*spanner.Mutation{
		spanner.UpdateMap("ApiKeys", map[string]any{"KeyId": keyID, "LastUsedAt": now}),
	})
	if err != nil && spanner.ErrCode(err) != codes.NotFound {
		glog.Warningf("TouchAPIKey (async) key=%s: %v", keyID, err)
	}
}

// activityCoalesceWindow bounds how often one process writes one enterprise's
// LastActiveAt. The dormancy thresholds are months, so a 6-hour precision costs
// nothing, and it keeps the write rate at a few per enterprise per process per day.
const activityCoalesceWindow = 6 * time.Hour

// TouchEnterprise records that an enterprise was active (add-free-tier), off the
// request path and coalesced per process. Best-effort: a failure is logged, never
// returned. It never writes UpdatedAt, so it is invisible to the control-plane cache
// poller; a missing enterprise is not an error.
func (s *Store) TouchEnterprise(ctx context.Context, enterpriseID string) {
	if enterpriseID == "" {
		return
	}
	now := time.Now()
	if v, ok := s.activitySeen.Load(enterpriseID); ok && now.Sub(v.(time.Time)) < activityCoalesceWindow {
		return
	}
	s.activitySeen.Store(enterpriseID, now)
	err := s.apply(ctx, "TouchEnterprise (async)", []*spanner.Mutation{
		spanner.UpdateMap("Enterprises", map[string]any{"EnterpriseId": enterpriseID, "LastActiveAt": now}),
	})
	if err != nil && spanner.ErrCode(err) != codes.NotFound {
		glog.Warningf("TouchEnterprise (async) enterprise=%s: %v", enterpriseID, err)
	}
}

// touchEnterpriseInTxn returns the LastActiveAt update for an enterprise inside a
// transaction that is already running (sign-in, refresh), or nil when the
// enterprise row does not exist, so a missing row can never fail the caller's
// transaction.
func touchEnterpriseInTxn(ctx context.Context, txn *spanner.ReadWriteTransaction, enterpriseID string, now time.Time) (*spanner.Mutation, error) {
	if enterpriseID == "" {
		return nil, nil
	}
	_, err := txn.ReadRow(ctx, "Enterprises", spanner.Key{enterpriseID}, []string{"EnterpriseId"})
	if spanner.ErrCode(err) == codes.NotFound {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return spanner.UpdateMap("Enterprises", map[string]any{"EnterpriseId": enterpriseID, "LastActiveAt": now}), nil
}

// LastActiveFor reads an enterprise's LastActiveAt; the zero time means never
// recorded.
func (s *Store) LastActiveFor(ctx context.Context, enterpriseID string) (t time.Time, err error) {
	defer logRead("LastActiveFor", readStrong, time.Now(), &err)
	row, err := s.sc.Single().ReadRow(ctx, "Enterprises", spanner.Key{enterpriseID}, []string{"LastActiveAt"})
	if spanner.ErrCode(err) == codes.NotFound {
		return time.Time{}, ErrEnterpriseNotFound
	}
	if err != nil {
		return time.Time{}, err
	}
	var v spanner.NullTime
	if err := row.Column(0, &v); err != nil {
		return time.Time{}, err
	}
	return v.Time, nil
}

// --- OAuth flow state (CLI/device; web uses an encrypted cookie instead) ----

// CreateOAuthState encrypts payload under key (AES-256-GCM, bound to the state
// id via AAD) and stores it under a fresh random state id with a TTL. Returns
// the state id the caller round-trips through the provider.
func (s *Store) CreateOAuthState(ctx context.Context, key, payload []byte, ttl time.Duration, now time.Time) (string, error) {
	stateID := newID()
	sealed, err := aesgcm.Encrypt(key, payload, []byte(stateID))
	if err != nil {
		return "", err
	}
	err = s.apply(ctx, "CreateOAuthState", []*spanner.Mutation{
		spanner.InsertMap("OAuthState", map[string]any{
			"StateId":   stateID,
			"Payload":   sealed,
			"CreatedAt": spanner.CommitTimestamp,
			"ExpiresAt": now.Add(ttl),
		}),
	})
	if err != nil {
		return "", err
	}
	return stateID, nil
}

// ConsumeOAuthState reads, decrypts, and deletes (single-use) the state row,
// returning ErrStateExpired if it is missing or past its TTL. The row is
// deleted even when expired so it can't be retried.
func (s *Store) ConsumeOAuthState(ctx context.Context, key []byte, stateID string, now time.Time) ([]byte, error) {
	var plaintext []byte
	err := s.readWriteTxn(ctx, "ConsumeOAuthState", func(ctx context.Context, txn *spanner.ReadWriteTransaction) error {
		row, err := txn.ReadRow(ctx, "OAuthState", spanner.Key{stateID}, []string{"Payload", "ExpiresAt"})
		if spanner.ErrCode(err) == codes.NotFound {
			return ErrStateExpired
		}
		if err != nil {
			return err
		}
		var (
			sealed    []byte
			expiresAt time.Time
		)
		if err := row.Columns(&sealed, &expiresAt); err != nil {
			return err
		}
		if err := txn.BufferWrite([]*spanner.Mutation{spanner.Delete("OAuthState", spanner.Key{stateID})}); err != nil {
			return err
		}
		if !now.Before(expiresAt) {
			return ErrStateExpired
		}
		pt, err := aesgcm.Decrypt(key, sealed, []byte(stateID))
		if err != nil {
			return err
		}
		plaintext = pt
		return nil
	})
	if err != nil {
		return nil, err
	}
	return plaintext, nil
}

// --- Device-login grants (jennah-hosted CLI device flow) --------------------

// newUserCode returns a short, human-typeable code like "ABCD-2345" drawn from
// an unambiguous alphabet. ~8 chars over a 31-symbol alphabet is ~40 bits —
// infeasible to guess within the grant's short TTL.
func newUserCode() (string, error) {
	const n = 8
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	out := make([]byte, 0, n+1)
	for i := 0; i < n; i++ {
		if i == n/2 {
			out = append(out, '-')
		}
		out = append(out, deviceUserCodeAlphabet[int(b[i])%len(deviceUserCodeAlphabet)])
	}
	return string(out), nil
}

// CreateDeviceGrant mints a device_code (the CLI's poll secret) and a short
// user_code, stores a pending grant with a TTL, and returns both. provider is
// advisory (the user picks the provider on the verification page); it may be "".
func (s *Store) CreateDeviceGrant(ctx context.Context, provider string, ttl time.Duration, now time.Time) (deviceCode, userCode string, err error) {
	deviceCode = newID()
	userCode, err = newUserCode()
	if err != nil {
		return "", "", err
	}
	err = s.apply(ctx, "CreateDeviceGrant", []*spanner.Mutation{
		spanner.InsertMap("DeviceGrants", map[string]any{
			"DeviceCode": deviceCode,
			"UserCode":   userCode,
			"Provider":   provider,
			"Status":     DeviceStatusPending,
			"CreatedAt":  spanner.CommitTimestamp,
			"ExpiresAt":  now.Add(ttl),
		}),
	})
	if err != nil {
		return "", "", err
	}
	return deviceCode, userCode, nil
}

// ApproveDeviceGrant binds a completed login's tokens to the pending grant named
// by userCode: it seals payload (AAD-bound to the grant's device_code) and flips
// the grant to approved so the polling CLI can collect it exactly once. Fails
// with ErrDeviceGrantNotFound if the grant is missing, expired, or no longer
// pending (so a code can be approved only once).
func (s *Store) ApproveDeviceGrant(ctx context.Context, key []byte, userCode string, payload []byte, now time.Time) error {
	return s.readWriteTxn(ctx, "ApproveDeviceGrant", func(ctx context.Context, txn *spanner.ReadWriteTransaction) error {
		// The index yields the base-table PK (DeviceCode) for this user_code.
		var deviceCode string
		found := false
		it := txn.ReadUsingIndex(ctx, "DeviceGrants", "DeviceGrantsByUserCode", spanner.Key{userCode}, []string{"DeviceCode"})
		if err := it.Do(func(r *spanner.Row) error {
			if found {
				return nil // ignore the vanishingly unlikely user_code collision
			}
			found = true
			return r.Column(0, &deviceCode)
		}); err != nil {
			return err
		}
		if !found {
			return ErrDeviceGrantNotFound
		}
		// Status/ExpiresAt aren't in the index, so read them off the base row.
		row, err := txn.ReadRow(ctx, "DeviceGrants", spanner.Key{deviceCode}, []string{"Status", "ExpiresAt"})
		if spanner.ErrCode(err) == codes.NotFound {
			return ErrDeviceGrantNotFound
		}
		if err != nil {
			return err
		}
		var (
			st        string
			expiresAt time.Time
		)
		if err := row.Columns(&st, &expiresAt); err != nil {
			return err
		}
		if !now.Before(expiresAt) || st != DeviceStatusPending {
			return ErrDeviceGrantNotFound
		}
		sealed, err := aesgcm.Encrypt(key, payload, []byte(deviceCode))
		if err != nil {
			return err
		}
		return txn.BufferWrite([]*spanner.Mutation{
			spanner.UpdateMap("DeviceGrants", map[string]any{
				"DeviceCode": deviceCode,
				"Status":     DeviceStatusApproved,
				"Tokens":     sealed,
			}),
		})
	})
}

// PollDeviceGrant reports the state of the grant identified by deviceCode. While
// pending it returns (DeviceStatusPending, nil, nil). On approval it decrypts the
// sealed payload, deletes the grant (single-use delivery), and returns
// (DeviceStatusApproved, payload, nil). An expired grant is deleted and returns
// (DeviceStatusExpired, nil, nil); a missing one returns ErrDeviceGrantNotFound.
func (s *Store) PollDeviceGrant(ctx context.Context, key []byte, deviceCode string, now time.Time) (grantStatus string, payload []byte, err error) {
	err = s.readWriteTxn(ctx, "PollDeviceGrant", func(ctx context.Context, txn *spanner.ReadWriteTransaction) error {
		row, e := txn.ReadRow(ctx, "DeviceGrants", spanner.Key{deviceCode}, []string{"Status", "Tokens", "ExpiresAt"})
		if spanner.ErrCode(e) == codes.NotFound {
			return ErrDeviceGrantNotFound
		}
		if e != nil {
			return e
		}
		var (
			st        string
			sealed    []byte
			expiresAt time.Time
		)
		if e := row.Columns(&st, &sealed, &expiresAt); e != nil {
			return e
		}
		if !now.Before(expiresAt) {
			grantStatus = DeviceStatusExpired
			return txn.BufferWrite([]*spanner.Mutation{spanner.Delete("DeviceGrants", spanner.Key{deviceCode})})
		}
		grantStatus = st
		if st == DeviceStatusApproved {
			pt, e := aesgcm.Decrypt(key, sealed, []byte(deviceCode))
			if e != nil {
				return e
			}
			payload = pt
			return txn.BufferWrite([]*spanner.Mutation{spanner.Delete("DeviceGrants", spanner.Key{deviceCode})})
		}
		return nil
	})
	if err != nil {
		return "", nil, err
	}
	return grantStatus, payload, nil
}
