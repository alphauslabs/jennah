package authstore_test

import (
	"context"
	"strings"
	"testing"
	"time"

	"cloud.google.com/go/spanner"
	"github.com/alphauslabs/jennah/pkg/authstore"
	"google.golang.org/grpc/codes"
)

// These cover the schema half of the single-root invariant: the
// MembershipsSingleRoot UNIQUE NULL_FILTERED index. The store's in-transaction
// checks are the first line of defense and are covered by TestTransferRoot /
// TestMemberManagement; the point here is what happens when a writer skips them, so
// both tests write through a raw Spanner client rather than the Store.

// rawClient returns a Spanner client to the test database, for writes that
// deliberately bypass the Store's guards.
func rawClient(t *testing.T, ctx context.Context, db string) *spanner.Client {
	t.Helper()
	sc, err := spanner.NewClient(ctx, db)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(sc.Close)
	return sc
}

// TestSingleRootIndexRejectsSecondRoot is the backstop test: with the code-level
// guard bypassed entirely, a second live root in one enterprise must fail at commit.
// If this passes for the wrong reason (the index missing), the DDL regressed.
func TestSingleRootIndexRejectsSecondRoot(t *testing.T) {
	db := testDB(t)
	ctx := context.Background()
	st := newStore(t, ctx, db)
	sc := rawClient(t, ctx, db)

	rootUser, entID := signup(t, ctx, st, uniq("sr-root")+"@x.com")
	memberUser, _ := signup(t, ctx, st, uniq("sr-mem")+"@x.com")
	joinEnterprise(t, ctx, st, entID, rootUser, memberUser, authstore.RoleMember)

	// Straight to Spanner: promote the member to root while the existing root is
	// still root. This is precisely what the in-transaction checks prevent.
	_, err := sc.Apply(ctx, []*spanner.Mutation{
		spanner.UpdateMap("Memberships", map[string]any{
			"UserId":       memberUser,
			"EnterpriseId": entID,
			"Role":         authstore.RoleRoot,
		}),
	})
	if err == nil {
		t.Fatal("second root committed: MembershipsSingleRoot is not enforcing")
	}
	if got := spanner.ErrCode(err); got != codes.AlreadyExists {
		t.Fatalf("second root: code = %v, want AlreadyExists (err=%v)", got, err)
	}
	if !strings.Contains(err.Error(), "MembershipsSingleRoot") {
		t.Fatalf("second root rejected by something other than the single-root index: %v", err)
	}

	// The rejection left the roles untouched.
	wantRole(t, ctx, st, rootUser, entID, authstore.RoleRoot)
	wantRole(t, ctx, st, memberUser, entID, authstore.RoleMember)
}

// TestSingleRootIndexAllowsTombstonedRootReplacement pins the marker definition:
// IsRoot is TRUE only for a LIVE root (Role='root' AND DeletedAt IS NULL), so a
// tombstoned root does not occupy the enterprise's single index slot. Memberships
// are soft-deleted and the enterprise-teardown cascade tombstones the root row, so a
// marker keyed on Role alone would reject this sequence for *satisfying* the
// invariant. This test fails if the marker ever regresses to Role-only.
func TestSingleRootIndexAllowsTombstonedRootReplacement(t *testing.T) {
	db := testDB(t)
	ctx := context.Background()
	st := newStore(t, ctx, db)
	sc := rawClient(t, ctx, db)

	rootUser, entID := signup(t, ctx, st, uniq("sr2-root")+"@x.com")
	newRoot, _ := signup(t, ctx, st, uniq("sr2-new")+"@x.com")

	// Tombstone the sitting root and install a replacement in ONE commit — both
	// rows carry Role='root' at commit time, and only the DeletedAt term in the
	// marker keeps that legal.
	_, err := sc.ReadWriteTransaction(ctx, func(ctx context.Context, txn *spanner.ReadWriteTransaction) error {
		return txn.BufferWrite([]*spanner.Mutation{
			spanner.UpdateMap("Memberships", map[string]any{
				"UserId":       rootUser,
				"EnterpriseId": entID,
				"DeletedAt":    time.Now(),
			}),
			spanner.InsertOrUpdateMap("Memberships", map[string]any{
				"UserId":       newRoot,
				"EnterpriseId": entID,
				"Role":         authstore.RoleRoot,
				"DeletedAt":    nil,
				"CreatedAt":    spanner.CommitTimestamp,
			}),
		})
	})
	if err != nil {
		t.Fatalf("tombstone-then-replace rejected — the IsRoot marker is likely keyed on Role alone: %v", err)
	}

	wantRole(t, ctx, st, newRoot, entID, authstore.RoleRoot)

	// The tombstoned row is gone from the live view even though its Role is still
	// 'root' — which is exactly why it no longer holds the index slot.
	if _, err := st.RoleFor(ctx, rootUser, entID); err == nil {
		t.Fatal("tombstoned root still resolves as a live member")
	}
}
