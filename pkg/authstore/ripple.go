package authstore

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"strings"
	"time"

	"cloud.google.com/go/spanner"
	"github.com/alphauslabs/jennah/pkg/entitlements"
	"google.golang.org/grpc/codes"
)

// ProviderRipple is the UserIdentities.Provider value for Ripple sign-ins
// (add-ripple-login).
const ProviderRipple = "ripple"

// ErrRippleOrgNotActivated is returned when a Ripple sub-user signs in before
// their org's Ripple root user has created the org's jennah enterprise.
var ErrRippleOrgNotActivated = errors.New("ripple org has no jennah enterprise yet")

// RippleUpsertInput identifies a verified Ripple sign-in.
type RippleUpsertInput struct {
	Subject     string // Ripple sub, the provider uid: "<org>" or "<org>.<username>"
	OrgID       string // the Ripple org (MSP) id
	IsRoot      bool   // the org's Ripple root user
	Email       string // as Ripple reports it; treated as verified
	DisplayName string
	// OrgName names the enterprise a root activation creates: the Ripple
	// company name for a root user. Empty falls back to OrgID.
	OrgName string
}

// UpsertRippleAccount finds or creates the jennah user for a Ripple identity
// and places them in their Ripple org's enterprise, in one read-write
// transaction:
//
//   - A returning identity behaves as UpsertAccount's returning branch: its
//     memberships are left as jennah has them (a member removed in jennah is
//     not re-added), and a user with no live membership gets ErrNoMembership.
//   - A new root identity whose org has no live enterprise creates one, with
//     the user as root, and records it in RippleOrgs.
//   - A new identity whose org has a live enterprise joins it as member,
//     subject to the enterprise's seat ceiling (ErrSeatCeilingReached).
//   - A new sub-user identity whose org has no live enterprise gets
//     ErrRippleOrgNotActivated, and nothing is written.
//
// Two racing first sign-ins from one org collide on the RippleOrgs (or
// UserIdentities) primary key; Spanner aborts one and its retry takes the
// "org has an enterprise" path, so one enterprise results.
func (s *Store) UpsertRippleAccount(ctx context.Context, in RippleUpsertInput) (*Account, error) {
	if in.Subject == "" || in.OrgID == "" {
		return nil, errors.New("ripple subject and org id are required")
	}
	var acc Account
	err := s.readWriteTxn(ctx, "UpsertRippleAccount", func(ctx context.Context, txn *spanner.ReadWriteTransaction) error {
		acc = Account{Email: in.Email, EmailVerified: true}
		now := time.Now()

		var userID string
		row, err := txn.ReadRow(ctx, "UserIdentities", spanner.Key{ProviderRipple, in.Subject}, []string{"UserId"})
		switch {
		case spanner.ErrCode(err) == codes.NotFound:
		case err != nil:
			return err
		default:
			if err := row.Column(0, &userID); err != nil {
				return err
			}
		}

		if userID != "" {
			// Returning identity: never touch memberships.
			active, err := activeEnterpriseInTxn(ctx, txn, userID)
			if err != nil {
				return err
			}
			muts := []*spanner.Mutation{spanner.UpdateMap("UserIdentities", map[string]any{
				"Provider":      ProviderRipple,
				"ProviderUid":   in.Subject,
				"Email":         in.Email,
				"EmailVerified": true,
			})}
			if m, err := touchEnterpriseInTxn(ctx, txn, active, now); err != nil {
				return err
			} else if m != nil {
				muts = append(muts, m)
			}
			acc.UserID = userID
			acc.ActiveEnterpriseID = active
			return txn.BufferWrite(muts)
		}

		entID, err := liveRippleOrgEnterpriseInTxn(ctx, txn, in.OrgID)
		if err != nil {
			return err
		}
		if entID == "" && !in.IsRoot {
			return ErrRippleOrgNotActivated
		}

		userID = newID()
		muts := []*spanner.Mutation{
			spanner.InsertMap("Users", map[string]any{
				"UserId":        userID,
				"PrimaryEmail":  in.Email,
				"EmailVerified": true,
				"DisplayName":   in.DisplayName,
				"CreatedAt":     spanner.CommitTimestamp,
			}),
			spanner.InsertMap("UserIdentities", map[string]any{
				"Provider":      ProviderRipple,
				"ProviderUid":   in.Subject,
				"UserId":        userID,
				"Email":         in.Email,
				"EmailVerified": true,
				"CreatedAt":     spanner.CommitTimestamp,
			}),
		}

		if entID == "" {
			// Root activation: create the org's enterprise, as UpsertAccount does
			// for a first sign-up, and record the mapping. InsertOrUpdate on
			// RippleOrgs replaces a mapping to a deleted enterprise; a live one
			// was ruled out above, inside this transaction.
			entID = newID()
			muts = append(muts,
				spanner.InsertMap("Enterprises", map[string]any{
					"LastActiveAt": now,
					"EnterpriseId": entID,
					"Name":         orgEnterpriseName(in),
					"RootUserId":   userID,
					"CreatedAt":    spanner.CommitTimestamp,
					"TrialEndsAt":  now.Add(TrialDuration),
					"Tier":         string(entitlements.TierTrial),
					"UpdatedAt":    spanner.CommitTimestamp,
				}),
				spanner.InsertMap("Memberships", map[string]any{
					"UserId":       userID,
					"EnterpriseId": entID,
					"Role":         RoleRoot,
					"CreatedAt":    spanner.CommitTimestamp,
					"UpdatedAt":    spanner.CommitTimestamp,
				}),
				spanner.InsertOrUpdateMap("RippleOrgs", map[string]any{
					"RippleOrgId":  in.OrgID,
					"EnterpriseId": entID,
					"CreatedAt":    spanner.CommitTimestamp,
				}),
			)
		} else {
			// Auto-join as member. The seat ceiling binds exactly as it does for
			// an accepted invitation (AcceptInvitation), counted inside this
			// transaction so racing joins cannot overfill it.
			if err := checkSeatInTxn(ctx, txn, entID); err != nil {
				return err
			}
			muts = append(muts, spanner.InsertMap("Memberships", map[string]any{
				"UserId":       userID,
				"EnterpriseId": entID,
				"Role":         RoleMember,
				"CreatedAt":    spanner.CommitTimestamp,
				"UpdatedAt":    spanner.CommitTimestamp,
			}))
			if m, err := touchEnterpriseInTxn(ctx, txn, entID, now); err != nil {
				return err
			} else if m != nil {
				muts = append(muts, m)
			}
		}

		acc.UserID = userID
		acc.IsNewUser = true
		acc.ActiveEnterpriseID = entID
		return txn.BufferWrite(muts)
	})
	if err != nil {
		return nil, err
	}
	return &acc, nil
}

// orgEnterpriseName is the display name for a newly activated org's
// enterprise.
func orgEnterpriseName(in RippleUpsertInput) string {
	if n := strings.TrimSpace(in.OrgName); n != "" {
		return n
	}
	return in.OrgID
}

// liveRippleOrgEnterpriseInTxn returns the org's enterprise id, or "" when the
// org has no mapping or its enterprise has been deleted.
func liveRippleOrgEnterpriseInTxn(ctx context.Context, txn *spanner.ReadWriteTransaction, orgID string) (string, error) {
	row, err := txn.ReadRow(ctx, "RippleOrgs", spanner.Key{orgID}, []string{"EnterpriseId"})
	if spanner.ErrCode(err) == codes.NotFound {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	var entID string
	if err := row.Column(0, &entID); err != nil {
		return "", err
	}
	entRow, err := txn.ReadRow(ctx, "Enterprises", spanner.Key{entID}, []string{"DeletedAt"})
	if spanner.ErrCode(err) == codes.NotFound {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	var deleted spanner.NullTime
	if err := entRow.Column(0, &deleted); err != nil {
		return "", err
	}
	if deleted.Valid {
		return "", nil
	}
	return entID, nil
}

// checkSeatInTxn returns ErrSeatCeilingReached when one more live membership
// would put the enterprise over its effective tier's seat ceiling.
func checkSeatInTxn(ctx context.Context, txn *spanner.ReadWriteTransaction, entID string) error {
	row, err := txn.ReadRow(ctx, "Enterprises", spanner.Key{entID}, []string{"Tier", "TrialEndsAt"})
	if err != nil {
		return err
	}
	var tier spanner.NullString
	var trialEnd spanner.NullTime
	if err := row.Columns(&tier, &trialEnd); err != nil {
		return err
	}
	est, _ := entitlements.NewState(tierOrTrial(tier.StringVal), trialEnd.Time)
	seats, err := countInTxn(ctx, txn, spanner.Statement{
		SQL:    `SELECT COUNT(*) FROM Memberships WHERE EnterpriseId = @ent AND DeletedAt IS NULL`,
		Params: map[string]any{"ent": entID},
	})
	if err != nil {
		return err
	}
	if entitlements.CeilingExceeded(entitlements.LimitSeats, est.Tier, seats, est.Ent().MaxSeats) {
		return ErrSeatCeilingReached
	}
	return nil
}

// --- Ripple sign-in throttle (add-ripple-login) ------------------------------

// RippleThrottle bounds failed Ripple sign-ins. UsernameMax stays below
// Ripple's own lockout threshold (5 in 30 minutes) so jennah stops relaying
// before Ripple locks the account.
type RippleThrottle struct {
	Window      time.Duration
	UsernameMax int64
	AddressMax  int64
}

// DefaultRippleThrottle is design D7: 3 per username and 20 per address in a
// 30-minute window.
var DefaultRippleThrottle = RippleThrottle{Window: 30 * time.Minute, UsernameMax: 3, AddressMax: 20}

// ErrRippleThrottled is returned when a key is at its failure limit.
var ErrRippleThrottled = errors.New("too many failed ripple sign-ins; try again later")

// RippleUsernameKey is the throttle key for a username. The username is
// lowercased and hashed so Ripple usernames are not stored.
func RippleUsernameKey(username string) string {
	sum := sha256.Sum256([]byte(strings.ToLower(strings.TrimSpace(username))))
	return "u:" + hex.EncodeToString(sum[:])
}

// RippleAddressKey is the throttle key for a client address, or "" when the
// address is unknown (no address limit applies then).
func RippleAddressKey(addr string) string {
	addr = strings.TrimSpace(addr)
	if addr == "" {
		return ""
	}
	if len(addr) > 120 {
		addr = addr[:120]
	}
	return "ip:" + addr
}

// CheckRippleThrottle returns ErrRippleThrottled when either key has reached
// its limit within the current window. An empty addrKey is ignored.
func (s *Store) CheckRippleThrottle(ctx context.Context, th RippleThrottle, userKey, addrKey string, now time.Time) error {
	check := func(key string, max int64) error {
		if key == "" {
			return nil
		}
		row, err := s.sc.Single().ReadRow(ctx, "RippleLoginAttempts", spanner.Key{key}, []string{"Failures", "WindowStart"})
		if spanner.ErrCode(err) == codes.NotFound {
			return nil
		}
		if err != nil {
			return err
		}
		var failures int64
		var start time.Time
		if err := row.Columns(&failures, &start); err != nil {
			return err
		}
		if now.Sub(start) < th.Window && failures >= max {
			return ErrRippleThrottled
		}
		return nil
	}
	if err := check(userKey, th.UsernameMax); err != nil {
		return err
	}
	return check(addrKey, th.AddressMax)
}

// RecordRippleFailure counts one failed attempt against each non-empty key,
// starting a new window when the previous one has passed.
func (s *Store) RecordRippleFailure(ctx context.Context, th RippleThrottle, userKey, addrKey string, now time.Time) error {
	_, err := s.sc.ReadWriteTransaction(ctx, func(ctx context.Context, txn *spanner.ReadWriteTransaction) error {
		var muts []*spanner.Mutation
		for _, key := range []string{userKey, addrKey} {
			if key == "" {
				continue
			}
			failures, start := int64(0), now
			row, err := txn.ReadRow(ctx, "RippleLoginAttempts", spanner.Key{key}, []string{"Failures", "WindowStart"})
			switch {
			case spanner.ErrCode(err) == codes.NotFound:
			case err != nil:
				return err
			default:
				var f int64
				var st time.Time
				if err := row.Columns(&f, &st); err != nil {
					return err
				}
				if now.Sub(st) < th.Window {
					failures, start = f, st
				}
			}
			muts = append(muts, spanner.InsertOrUpdateMap("RippleLoginAttempts", map[string]any{
				"Key":         key,
				"Failures":    failures + 1,
				"WindowStart": start,
			}))
		}
		return txn.BufferWrite(muts)
	})
	return err
}

// ClearRippleFailures resets a key's count, after a successful sign-in.
func (s *Store) ClearRippleFailures(ctx context.Context, key string) error {
	if key == "" {
		return nil
	}
	_, err := s.sc.Apply(ctx, []*spanner.Mutation{spanner.Delete("RippleLoginAttempts", spanner.Key{key})})
	return err
}
