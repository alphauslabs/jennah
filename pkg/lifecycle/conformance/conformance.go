// Package conformance verifies that any lifecycle.Backend satisfies the
// lifecycle-intent journal contract.
package conformance

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/alphauslabs/jennah/pkg/lifecycle"
	"github.com/google/uuid"
)

// Run executes the shared lifecycle.Backend conformance suite against stores
// produced by newBackend.
func Run(t *testing.T, newBackend func(t *testing.T) lifecycle.Backend) {
	t.Helper()
	ctx := context.Background()

	t.Run("RecordGetResolveIdempotent", func(t *testing.T) {
		b := newBackend(t)
		ent := "ent-" + uuid.NewString()
		deadline := time.Now().Add(5 * time.Minute).UTC().Truncate(time.Microsecond)

		if err := b.Record(ctx, lifecycle.IntentRecord{
			EnterpriseID: ent,
			Kind:         lifecycle.SubjectDataset,
			Key:          "ds1",
			Operation:    lifecycle.OpDelete,
			Scope:        "db-a",
			Deadline:     deadline,
		}); err != nil {
			t.Fatalf("Record: %v", err)
		}

		in, err := b.Get(ctx, ent, lifecycle.SubjectDataset, "ds1")
		if err != nil {
			t.Fatalf("Get: %v", err)
		}
		if in.Enterprise != ent || in.Kind != lifecycle.SubjectDataset || in.Key != "ds1" || in.Operation != lifecycle.OpDelete {
			t.Fatalf("round-trip mismatch: %+v", in)
		}
		if in.Scope != "db-a" || in.State != lifecycle.StatePending || in.Attempts != 0 {
			t.Fatalf("unexpected intent fields: %+v", in)
		}
		if !in.Deadline.Equal(deadline) {
			t.Fatalf("Deadline = %v, want %v", in.Deadline, deadline)
		}
		if in.CreatedAt.IsZero() {
			t.Fatal("CreatedAt is zero")
		}

		// Tenant isolation: another enterprise cannot read this intent.
		if _, err := b.Get(ctx, ent+"-other", lifecycle.SubjectDataset, "ds1"); !errors.Is(err, lifecycle.ErrNoIntent) {
			t.Fatalf("cross-enterprise Get err = %v, want ErrNoIntent", err)
		}

		// Resolving twice must be idempotent.
		res := lifecycle.IntentResolve{EnterpriseID: ent, Kind: lifecycle.SubjectDataset, Key: "ds1"}
		if err := b.Resolve(ctx, res); err != nil {
			t.Fatalf("first Resolve: %v", err)
		}
		if err := b.Resolve(ctx, res); err != nil {
			t.Fatalf("second Resolve: %v", err)
		}
		if _, err := b.Get(ctx, ent, lifecycle.SubjectDataset, "ds1"); !errors.Is(err, lifecycle.ErrNoIntent) {
			t.Fatalf("Get after Resolve err = %v, want ErrNoIntent", err)
		}
	})

	t.Run("OverdueInScopeSpansTenantsAndOrdersOldestFirst", func(t *testing.T) {
		b := newBackend(t)
		now := time.Now().UTC().Truncate(time.Microsecond)
		scopeA := "scope-a-" + uuid.NewString()
		scopeB := "scope-b-" + uuid.NewString()
		ent1 := "ent1-" + uuid.NewString()
		ent2 := "ent2-" + uuid.NewString()

		seed := []lifecycle.IntentRecord{
			{EnterpriseID: ent1, Kind: lifecycle.SubjectDataset, Key: "late2", Operation: lifecycle.OpDelete, Scope: scopeA, Deadline: now.Add(-time.Minute)},
			{EnterpriseID: ent1, Kind: lifecycle.SubjectDataset, Key: "late1", Operation: lifecycle.OpDelete, Scope: scopeA, Deadline: now.Add(-time.Hour)},
			{EnterpriseID: ent1, Kind: lifecycle.SubjectDataset, Key: "soon", Operation: lifecycle.OpDelete, Scope: scopeA, Deadline: now.Add(time.Hour)},
			{EnterpriseID: ent1, Kind: lifecycle.SubjectDataset, Key: "elsewhere", Operation: lifecycle.OpDelete, Scope: scopeB, Deadline: now.Add(-time.Hour)},
			{EnterpriseID: ent2, Kind: lifecycle.SubjectDataset, Key: "late3", Operation: lifecycle.OpDelete, Scope: scopeA, Deadline: now.Add(-2 * time.Hour)},
		}
		for _, rec := range seed {
			if err := b.Record(ctx, rec); err != nil {
				t.Fatalf("Record(%s): %v", rec.Key, err)
			}
		}

		got, err := b.OverdueInScope(ctx, scopeA, now, 100)
		if err != nil {
			t.Fatalf("OverdueInScope: %v", err)
		}
		if len(got) != 3 {
			t.Fatalf("got %d overdue, want 3", len(got))
		}
		if got[0].Key != "late3" || got[1].Key != "late1" || got[2].Key != "late2" {
			t.Fatalf("order = %q,%q,%q; want late3,late1,late2", got[0].Key, got[1].Key, got[2].Key)
		}
		if got[0].Enterprise != ent2 {
			t.Fatalf("first enterprise = %q, want %q", got[0].Enterprise, ent2)
		}

		limited, err := b.OverdueInScope(ctx, scopeA, now, 2)
		if err != nil || len(limited) != 2 {
			t.Fatalf("OverdueInScope(limit=2) = (%d, %v), want (2, nil)", len(limited), err)
		}

		other, err := b.OverdueInScope(ctx, scopeB, now, 100)
		if err != nil || len(other) != 1 || other[0].Key != "elsewhere" {
			t.Fatalf("OverdueInScope(scopeB) = (%+v, %v), want [elsewhere]", other, err)
		}
	})

	t.Run("ClaimExclusiveReleaseAndReclaim", func(t *testing.T) {
		b := newBackend(t)
		ent := "ent-" + uuid.NewString()
		deadline := time.Now().Add(-time.Hour).UTC().Truncate(time.Microsecond)
		if err := b.Record(ctx, lifecycle.IntentRecord{
			EnterpriseID: ent,
			Kind:         lifecycle.SubjectDataset,
			Key:          "ds1",
			Operation:    lifecycle.OpDelete,
			Scope:        "db-a",
			Deadline:     deadline,
		}); err != nil {
			t.Fatalf("Record: %v", err)
		}

		// Non-driving state must be rejected.
		if _, err := b.Claim(ctx, ent, lifecycle.SubjectDataset, "ds1", lifecycle.StatePending); err == nil {
			t.Fatal("Claim accepted StatePending")
		}

		ok, err := b.Claim(ctx, ent, lifecycle.SubjectDataset, "ds1", lifecycle.StateCompleting)
		if err != nil || !ok {
			t.Fatalf("first Claim = (%v, %v), want (true, nil)", ok, err)
		}
		ok, err = b.Claim(ctx, ent, lifecycle.SubjectDataset, "ds1", lifecycle.StateCompleting)
		if err != nil || ok {
			t.Fatalf("second Claim = (%v, %v), want (false, nil)", ok, err)
		}

		in, err := b.Get(ctx, ent, lifecycle.SubjectDataset, "ds1")
		if err != nil || in.State != lifecycle.StateCompleting || in.Attempts != 1 {
			t.Fatalf("Get after Claim = (%+v, %v), want COMPLETING attempts=1", in, err)
		}

		if err := b.Release(ctx, ent, lifecycle.SubjectDataset, "ds1", "drop failed: boom"); err != nil {
			t.Fatalf("Release: %v", err)
		}
		in, err = b.Get(ctx, ent, lifecycle.SubjectDataset, "ds1")
		if err != nil {
			t.Fatalf("Get after Release: %v", err)
		}
		if in.State != lifecycle.StatePending || in.LastError != "drop failed: boom" || !in.Deadline.Equal(deadline) {
			t.Fatalf("unexpected intent after Release: %+v", in)
		}

		ok, err = b.Claim(ctx, ent, lifecycle.SubjectDataset, "ds1", lifecycle.StateRollingBack)
		if err != nil || !ok {
			t.Fatalf("reclaim = (%v, %v), want (true, nil)", ok, err)
		}
		in, err = b.Get(ctx, ent, lifecycle.SubjectDataset, "ds1")
		if err != nil || in.Attempts != 2 || in.State != lifecycle.StateRollingBack {
			t.Fatalf("Get after reclaim = (%+v, %v), want ROLLING_BACK attempts=2", in, err)
		}
	})

	t.Run("ClaimAndReleaseAbsentAreNoOps", func(t *testing.T) {
		b := newBackend(t)
		ent := "ent-" + uuid.NewString()
		ok, err := b.Claim(ctx, ent, lifecycle.SubjectDataset, "missing", lifecycle.StateCompleting)
		if err != nil || ok {
			t.Fatalf("Claim absent = (%v, %v), want (false, nil)", ok, err)
		}
		if err := b.Release(ctx, ent, lifecycle.SubjectDataset, "missing", "ignored"); err != nil {
			t.Fatalf("Release absent err = %v, want nil", err)
		}
	})
}
