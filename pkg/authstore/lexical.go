package authstore

import (
	"context"
	"time"

	"cloud.google.com/go/spanner"
	"google.golang.org/grpc/codes"
)

// SetLexicalEnabled records or clears an enterprise's adoption of the lexical
// retrieval channel (add-hybrid-retrieval), returning the value now stored.
//
// It is an OPERATOR action, reached from `jennah lexical-enable` / `lexical-disable`
// and from no public RPC. Adoption is a platform rollout decision (enable a tenant,
// measure them, then apply the identical operation fleet-wide once measurement
// justifies it) rather than something a tenant asks for, so it takes admin
// credentials and is never exposed on the gateway.
//
// Enabling stamps the CURRENT TIME rather than a commit timestamp. The value is
// compared against nothing that requires commit ordering; what it needs to be is a
// human-legible "since when", and a caller-supplied instant keeps this a plain
// mutation. Disabling writes NULL, which is the only non-adopted value the schema
// permits (never FALSE: see agentstore's ddl.go for why FALSE would cost the full
// index write while matching nothing).
//
// UpdatedAt is bumped so the control-plane cache's poller picks the change up.
// WITHOUT THAT the commit path would go on reading the old adoption state from cache
// until something else touched the row, which for an enable means chunks continuing
// to land unmarked, and for a disable means continuing to pay index writes. The
// enable path's backfill covers the former; nothing would have covered it silently.
func (s *Store) SetLexicalEnabled(ctx context.Context, enterpriseID string, enabled bool) (time.Time, error) {
	var stored time.Time
	err := s.readWriteTxn(ctx, "SetLexicalEnabled", func(ctx context.Context, txn *spanner.ReadWriteTransaction) error {
		stored = time.Time{} // reset on transaction retry
		// Existence is checked rather than assumed, so enabling a typo'd id fails
		// loudly instead of inserting a bare enterprise row that nothing else would
		// ever reconcile.
		row, rerr := txn.ReadRow(ctx, "Enterprises", spanner.Key{enterpriseID},
			[]string{"LexicalEnabledAt", "DeletedAt"})
		if spanner.ErrCode(rerr) == codes.NotFound {
			return ErrEnterpriseNotFound
		}
		if rerr != nil {
			return rerr
		}
		var existing, deletedAt spanner.NullTime
		if err := row.Columns(&existing, &deletedAt); err != nil {
			return err
		}
		if deletedAt.Valid {
			return ErrEnterpriseNotFound
		}

		val := spanner.NullTime{}
		switch {
		case enabled && existing.Valid:
			// Already adopted: keep the ORIGINAL instant. Re-running an enable is how an
			// operator repairs a partial backfill, and it must not rewrite when the
			// enterprise adopted the channel: that timestamp is the only record of it.
			val = existing
		case enabled:
			val = spanner.NullTime{Time: time.Now().UTC(), Valid: true}
		}
		stored = val.Time
		if !val.Valid {
			stored = time.Time{}
		}
		cols := map[string]any{
			"EnterpriseId":     enterpriseID,
			"LexicalEnabledAt": val,
			"UpdatedAt":        spanner.CommitTimestamp, // control-plane-cache poller
		}
		if !enabled {
			// A withdrawal clears readiness in the SAME transaction, so the two can never
			// disagree in the direction that matters: a cleared adoption with readiness
			// left standing would keep the read path serving a channel whose new chunks
			// are no longer being indexed.
			cols["LexicalReadyAt"] = spanner.NullTime{}
		}
		return txn.BufferWrite([]*spanner.Mutation{spanner.UpdateMap("Enterprises", cols)})
	})
	if err != nil {
		return time.Time{}, err
	}
	return stored, nil
}

// SetLexicalReady records or clears the enterprise's readiness to be SERVED the
// lexical channel, returning the value now stored.
//
// It is called by `jennah lexical-enable` only after it has counted zero unmarked
// chunks in EVERY configured region, so it is an assertion about verified state
// rather than an intention. Nothing else sets it.
//
// Readiness is cleared unconditionally by a disable, and clearing it is the half that
// actually stops the channel being served, since the read path gates on this column.
// It is NOT set by the same call that records adoption, because the interval between
// the two is precisely the backfill window during which the index is incomplete.
func (s *Store) SetLexicalReady(ctx context.Context, enterpriseID string, ready bool) (time.Time, error) {
	var stored time.Time
	err := s.readWriteTxn(ctx, "SetLexicalReady", func(ctx context.Context, txn *spanner.ReadWriteTransaction) error {
		stored = time.Time{} // reset on transaction retry
		row, rerr := txn.ReadRow(ctx, "Enterprises", spanner.Key{enterpriseID},
			[]string{"LexicalEnabledAt", "LexicalReadyAt", "DeletedAt"})
		if spanner.ErrCode(rerr) == codes.NotFound {
			return ErrEnterpriseNotFound
		}
		if rerr != nil {
			return rerr
		}
		var enabled, existing, deletedAt spanner.NullTime
		if err := row.Columns(&enabled, &existing, &deletedAt); err != nil {
			return err
		}
		if deletedAt.Valid {
			return ErrEnterpriseNotFound
		}
		// Readiness without adoption would be a state the read path reads as "serve the
		// lexical channel" for an enterprise whose new chunks are not being indexed. It
		// cannot be reached through the CLI, and it is refused here so it cannot be
		// reached at all.
		if ready && !enabled.Valid {
			return ErrLexicalNotEnabled
		}

		val := spanner.NullTime{}
		switch {
		case ready && existing.Valid:
			val = existing // keep the original instant; re-verifying is not a new event
		case ready:
			val = spanner.NullTime{Time: time.Now().UTC(), Valid: true}
		}
		stored = val.Time
		if !val.Valid {
			stored = time.Time{}
		}
		return txn.BufferWrite([]*spanner.Mutation{
			spanner.UpdateMap("Enterprises", map[string]any{
				"EnterpriseId":   enterpriseID,
				"LexicalReadyAt": val,
				"UpdatedAt":      spanner.CommitTimestamp, // control-plane-cache poller
			}),
		})
	})
	if err != nil {
		return time.Time{}, err
	}
	return stored, nil
}

// LexicalEnabledAt reports when the enterprise adopted the lexical channel and when
// it was verified ready to be served, either zero if not. It reads AUTHORITATIVELY rather than through the cache: an operator
// asking whether a tenant is enabled is asking about the record, not about what a
// server currently believes, and a stale answer here would be reported as fact.
func (s *Store) LexicalEnabledAt(ctx context.Context, enterpriseID string) (enabledAt, readyAt time.Time, err error) {
	row, err := s.sc.Single().ReadRow(ctx, "Enterprises", spanner.Key{enterpriseID},
		[]string{"LexicalEnabledAt", "LexicalReadyAt", "DeletedAt"})
	if spanner.ErrCode(err) == codes.NotFound {
		return time.Time{}, time.Time{}, ErrEnterpriseNotFound
	}
	if err != nil {
		return time.Time{}, time.Time{}, err
	}
	var at, ready, deletedAt spanner.NullTime
	if err := row.Columns(&at, &ready, &deletedAt); err != nil {
		return time.Time{}, time.Time{}, err
	}
	if deletedAt.Valid {
		return time.Time{}, time.Time{}, ErrEnterpriseNotFound
	}
	return at.Time, ready.Time, nil
}
