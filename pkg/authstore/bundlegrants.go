package authstore

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"cloud.google.com/go/spanner"
	"github.com/google/uuid"
	"google.golang.org/api/iterator"
	"google.golang.org/grpc/codes"
)

// Bundle grants record what Alphaus provides an enterprise under a contract
// made outside jennah, such as the managed agents included with a Ripple
// contract (add-ripple-bundle-grant). They are written only by operator
// commands, never by an API, and are separate from the tier: the tier stays
// the only input entitlements read.

// Grants and sources a bundle grant may name. A fixed list, so a typo can't
// create a grant nothing reads.
const (
	GrantManagedAgents = "managed-agents"
	GrantSourceRipple  = "ripple"
)

var (
	knownGrants       = []string{GrantManagedAgents}
	knownGrantSources = []string{GrantSourceRipple}
)

// Alert steps for a grant nearing its end, in the order they fall due.
const (
	GrantAlert30Days = "30d"
	GrantAlert7Days  = "7d"
	GrantAlertLapsed = "lapsed"
)

var (
	ErrGrantUnknown        = errors.New("unknown bundle grant")
	ErrGrantSourceUnknown  = errors.New("unknown bundle grant source")
	ErrGrantNotFound       = errors.New("bundle grant not found")
	ErrGrantAlreadyRevoked = errors.New("bundle grant already revoked")
)

// BundleGrant is one grant as stored.
type BundleGrant struct {
	EnterpriseID string
	GrantID      string
	Grant        string
	Source       string
	ContractRef  string
	StartsAt     time.Time
	EndsAt       time.Time
	TierSet      string // the tier grant-set applied, or ""
	GrantedBy    string
	Reason       string
	RevokedAt    time.Time // zero when not revoked
	RevokedBy    string
	RevokeReason string
	AlertedSteps []string
	CreatedAt    time.Time
}

// InEffect reports whether the grant applies at t: started, not ended, not
// revoked.
func (g BundleGrant) InEffect(t time.Time) bool {
	return !t.Before(g.StartsAt) && t.Before(g.EndsAt) && g.RevokedAt.IsZero()
}

// BundleGrantInput is a new grant.
type BundleGrantInput struct {
	EnterpriseID string
	Grant        string
	Source       string
	ContractRef  string
	StartsAt     time.Time
	EndsAt       time.Time
	TierSet      string
	GrantedBy    string
	Reason       string
}

func (in BundleGrantInput) validate() error {
	switch {
	case in.EnterpriseID == "":
		return errors.New("enterprise id is required")
	case !slices.Contains(knownGrants, in.Grant):
		return fmt.Errorf("%w: %q (known: %s)", ErrGrantUnknown, in.Grant, strings.Join(knownGrants, ", "))
	case !slices.Contains(knownGrantSources, in.Source):
		return fmt.Errorf("%w: %q (known: %s)", ErrGrantSourceUnknown, in.Source, strings.Join(knownGrantSources, ", "))
	case strings.TrimSpace(in.ContractRef) == "":
		return errors.New("a contract reference is required")
	case !in.EndsAt.After(in.StartsAt):
		return errors.New("the grant must end after it starts")
	case strings.TrimSpace(in.GrantedBy) == "":
		return errors.New("the operator (granted by) is required")
	case strings.TrimSpace(in.Reason) == "":
		return errors.New("a reason is required")
	}
	return nil
}

var bundleGrantColumns = []string{
	"EnterpriseId", "GrantId", "GrantName", "Source", "ContractRef", "StartsAt", "EndsAt", "TierSet",
	"GrantedBy", "Reason", "RevokedAt", "RevokedBy", "RevokeReason", "AlertedSteps", "CreatedAt",
}

// SetBundleGrant writes a new grant for an existing enterprise and returns it.
// Grants are never overwritten: each call adds a row.
func (s *Store) SetBundleGrant(ctx context.Context, in BundleGrantInput) (BundleGrant, error) {
	if err := in.validate(); err != nil {
		return BundleGrant{}, err
	}
	id, err := uuid.NewV7() // time-ordered, so history sorts by when it was granted
	if err != nil {
		return BundleGrant{}, err
	}
	g := BundleGrant{
		EnterpriseID: in.EnterpriseID, GrantID: id.String(), Grant: in.Grant, Source: in.Source,
		ContractRef: strings.TrimSpace(in.ContractRef), StartsAt: in.StartsAt.UTC(), EndsAt: in.EndsAt.UTC(),
		TierSet: in.TierSet, GrantedBy: strings.TrimSpace(in.GrantedBy), Reason: strings.TrimSpace(in.Reason),
	}
	err = s.readWriteTxn(ctx, "SetBundleGrant", func(ctx context.Context, txn *spanner.ReadWriteTransaction) error {
		if _, err := txn.ReadRow(ctx, "Enterprises", spanner.Key{in.EnterpriseID}, []string{"EnterpriseId"}); err != nil {
			if spanner.ErrCode(err) == codes.NotFound {
				return ErrEnterpriseNotFound
			}
			return err
		}
		return txn.BufferWrite([]*spanner.Mutation{spanner.InsertMap("BundleGrants", map[string]any{
			"EnterpriseId": g.EnterpriseID, "GrantId": g.GrantID, "GrantName": g.Grant, "Source": g.Source,
			"ContractRef": g.ContractRef, "StartsAt": g.StartsAt, "EndsAt": g.EndsAt,
			"TierSet":   spanner.NullString{StringVal: g.TierSet, Valid: g.TierSet != ""},
			"GrantedBy": g.GrantedBy, "Reason": g.Reason, "AlertedSteps": []string{},
			"CreatedAt": spanner.CommitTimestamp,
		})})
	})
	if err != nil {
		return BundleGrant{}, err
	}
	return g, nil
}

// RevokeBundleGrant ends a grant now, keeping its record.
func (s *Store) RevokeBundleGrant(ctx context.Context, enterpriseID, grantID, by, reason string) error {
	if strings.TrimSpace(by) == "" || strings.TrimSpace(reason) == "" {
		return errors.New("the operator and a reason are required")
	}
	return s.readWriteTxn(ctx, "RevokeBundleGrant", func(ctx context.Context, txn *spanner.ReadWriteTransaction) error {
		row, err := txn.ReadRow(ctx, "BundleGrants", spanner.Key{enterpriseID, grantID}, []string{"RevokedAt"})
		if spanner.ErrCode(err) == codes.NotFound {
			return ErrGrantNotFound
		}
		if err != nil {
			return err
		}
		var revoked spanner.NullTime
		if err := row.Column(0, &revoked); err != nil {
			return err
		}
		if revoked.Valid {
			return ErrGrantAlreadyRevoked
		}
		return txn.BufferWrite([]*spanner.Mutation{spanner.UpdateMap("BundleGrants", map[string]any{
			"EnterpriseId": enterpriseID, "GrantId": grantID, "RevokedAt": spanner.CommitTimestamp,
			"RevokedBy": strings.TrimSpace(by), "RevokeReason": strings.TrimSpace(reason),
		})})
	})
}

// ListBundleGrants returns grants, oldest first: one enterprise's, or every
// enterprise's when enterpriseID is empty.
func (s *Store) ListBundleGrants(ctx context.Context, enterpriseID string) ([]BundleGrant, error) {
	stmt := spanner.Statement{SQL: "SELECT " + strings.Join(bundleGrantColumns, ", ") + " FROM BundleGrants"}
	if enterpriseID != "" {
		stmt.SQL += " WHERE EnterpriseId = @ent"
		stmt.Params = map[string]any{"ent": enterpriseID}
	}
	stmt.SQL += " ORDER BY EnterpriseId, GrantId"
	return s.queryBundleGrants(ctx, stmt)
}

// BundleGrantsInEffect returns an enterprise's grants in effect at t.
func (s *Store) BundleGrantsInEffect(ctx context.Context, enterpriseID string, t time.Time) ([]BundleGrant, error) {
	all, err := s.queryBundleGrants(ctx, spanner.Statement{
		SQL: "SELECT " + strings.Join(bundleGrantColumns, ", ") +
			" FROM BundleGrants WHERE EnterpriseId = @ent AND RevokedAt IS NULL AND EndsAt > @t AND StartsAt <= @t ORDER BY GrantId",
		Params: map[string]any{"ent": enterpriseID, "t": t},
	})
	return all, err
}

// BundleGrantsEndingBy returns grants not revoked whose end falls before
// horizon, including those already ended, for the expiry alerts.
func (s *Store) BundleGrantsEndingBy(ctx context.Context, horizon time.Time) ([]BundleGrant, error) {
	return s.queryBundleGrants(ctx, spanner.Statement{
		SQL: "SELECT " + strings.Join(bundleGrantColumns, ", ") +
			" FROM BundleGrants WHERE RevokedAt IS NULL AND EndsAt <= @h ORDER BY EndsAt",
		Params: map[string]any{"h": horizon},
	})
}

// MarkBundleGrantAlerted records that an expiry alert step went out.
func (s *Store) MarkBundleGrantAlerted(ctx context.Context, enterpriseID, grantID, step string) error {
	return s.readWriteTxn(ctx, "MarkBundleGrantAlerted", func(ctx context.Context, txn *spanner.ReadWriteTransaction) error {
		row, err := txn.ReadRow(ctx, "BundleGrants", spanner.Key{enterpriseID, grantID}, []string{"AlertedSteps"})
		if spanner.ErrCode(err) == codes.NotFound {
			return ErrGrantNotFound
		}
		if err != nil {
			return err
		}
		var steps []string
		if err := row.Column(0, &steps); err != nil {
			return err
		}
		if slices.Contains(steps, step) {
			return nil
		}
		return txn.BufferWrite([]*spanner.Mutation{spanner.UpdateMap("BundleGrants", map[string]any{
			"EnterpriseId": enterpriseID, "GrantId": grantID, "AlertedSteps": append(steps, step),
		})})
	})
}

func (s *Store) queryBundleGrants(ctx context.Context, stmt spanner.Statement) ([]BundleGrant, error) {
	it := s.sc.Single().Query(ctx, stmt)
	defer it.Stop()
	var out []BundleGrant
	for {
		row, err := it.Next()
		if errors.Is(err, iterator.Done) {
			return out, nil
		}
		if err != nil {
			return nil, err
		}
		var (
			g                             BundleGrant
			tier, revokedBy, revokeReason spanner.NullString
			revokedAt                     spanner.NullTime
		)
		if err := row.Columns(&g.EnterpriseID, &g.GrantID, &g.Grant, &g.Source, &g.ContractRef, &g.StartsAt, &g.EndsAt,
			&tier, &g.GrantedBy, &g.Reason, &revokedAt, &revokedBy, &revokeReason, &g.AlertedSteps, &g.CreatedAt); err != nil {
			return nil, err
		}
		g.TierSet, g.RevokedBy, g.RevokeReason = tier.StringVal, revokedBy.StringVal, revokeReason.StringVal
		if revokedAt.Valid {
			g.RevokedAt = revokedAt.Time
		}
		out = append(out, g)
	}
}
