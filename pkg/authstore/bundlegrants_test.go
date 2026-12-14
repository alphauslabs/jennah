package authstore_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/alphauslabs/jennah/pkg/authstore"
)

// Emulator tests for add-ripple-bundle-grant (same harness as store_test.go).

func grantIn(entID string, starts, ends time.Time) authstore.BundleGrantInput {
	return authstore.BundleGrantInput{
		EnterpriseID: entID, Grant: authstore.GrantManagedAgents, Source: authstore.GrantSourceRipple,
		ContractRef: "CRM-123", StartsAt: starts, EndsAt: ends,
		GrantedBy: "ops@example.com", Reason: "Ripple contract includes managed agents",
	}
}

func TestBundleGrantInEffectByStartEndAndRevocation(t *testing.T) {
	db := testDB(t)
	ctx := context.Background()
	st := newStore(t, ctx, db)
	_, entID := signup(t, ctx, st, uniq("g")+"@example.com")

	now := time.Now().UTC().Truncate(time.Second)
	future, err := st.SetBundleGrant(ctx, grantIn(entID, now.Add(24*time.Hour), now.Add(48*time.Hour)))
	if err != nil {
		t.Fatal(err)
	}
	active, err := st.SetBundleGrant(ctx, grantIn(entID, now.Add(-time.Hour), now.Add(time.Hour)))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.SetBundleGrant(ctx, grantIn(entID, now.Add(-48*time.Hour), now.Add(-24*time.Hour))); err != nil {
		t.Fatal(err)
	}

	got, err := st.BundleGrantsInEffect(ctx, entID, now)
	if err != nil || len(got) != 1 || got[0].GrantID != active.GrantID {
		t.Fatalf("in effect now: %+v %v", got, err)
	}
	if got, _ := st.BundleGrantsInEffect(ctx, entID, now.Add(30*time.Hour)); len(got) != 1 || got[0].GrantID != future.GrantID {
		t.Fatalf("in effect tomorrow: %+v", got)
	}

	if err := st.RevokeBundleGrant(ctx, entID, active.GrantID, "ops@example.com", "contract cancelled"); err != nil {
		t.Fatal(err)
	}
	if got, _ := st.BundleGrantsInEffect(ctx, entID, now); len(got) != 0 {
		t.Fatalf("revoked grant still in effect: %+v", got)
	}
	if err := st.RevokeBundleGrant(ctx, entID, active.GrantID, "ops@example.com", "again"); !errors.Is(err, authstore.ErrGrantAlreadyRevoked) {
		t.Fatalf("second revoke: %v", err)
	}

	all, err := st.ListBundleGrants(ctx, entID)
	if err != nil || len(all) != 3 {
		t.Fatalf("history: %d %v", len(all), err)
	}
	for _, g := range all {
		if g.GrantID == active.GrantID && (g.RevokedAt.IsZero() || g.RevokedBy != "ops@example.com" || g.RevokeReason != "contract cancelled") {
			t.Fatalf("revocation not kept: %+v", g)
		}
	}
}

func TestBundleGrantRefusesUnknownAndIncomplete(t *testing.T) {
	db := testDB(t)
	ctx := context.Background()
	st := newStore(t, ctx, db)
	_, entID := signup(t, ctx, st, uniq("g")+"@example.com")
	now := time.Now()

	in := grantIn(entID, now, now.Add(time.Hour))
	in.Grant = "managed-agent"
	if _, err := st.SetBundleGrant(ctx, in); !errors.Is(err, authstore.ErrGrantUnknown) {
		t.Fatalf("unknown grant: %v", err)
	}
	in = grantIn(entID, now, now.Add(time.Hour))
	in.Source = "rippel"
	if _, err := st.SetBundleGrant(ctx, in); !errors.Is(err, authstore.ErrGrantSourceUnknown) {
		t.Fatalf("unknown source: %v", err)
	}
	in = grantIn(entID, now, now)
	if _, err := st.SetBundleGrant(ctx, in); err == nil {
		t.Fatal("a grant ending when it starts was accepted")
	}
	in = grantIn(entID, now, now.Add(time.Hour))
	in.Reason = " "
	if _, err := st.SetBundleGrant(ctx, in); err == nil {
		t.Fatal("a grant without a reason was accepted")
	}
	if _, err := st.SetBundleGrant(ctx, grantIn("no-such-enterprise", now, now.Add(time.Hour))); !errors.Is(err, authstore.ErrEnterpriseNotFound) {
		t.Fatalf("missing enterprise: %v", err)
	}
	if err := st.RevokeBundleGrant(ctx, entID, "no-such-grant", "ops@example.com", "x"); !errors.Is(err, authstore.ErrGrantNotFound) {
		t.Fatalf("missing grant: %v", err)
	}
}

func TestBundleGrantAlertStepsAndEndingBy(t *testing.T) {
	db := testDB(t)
	ctx := context.Background()
	st := newStore(t, ctx, db)
	_, entID := signup(t, ctx, st, uniq("g")+"@example.com")
	now := time.Now().UTC()

	g, err := st.SetBundleGrant(ctx, grantIn(entID, now.Add(-time.Hour), now.Add(5*24*time.Hour)))
	if err != nil {
		t.Fatal(err)
	}
	ending, err := st.BundleGrantsEndingBy(ctx, now.Add(30*24*time.Hour))
	if err != nil || !containsGrant(ending, g.GrantID) {
		t.Fatalf("ending by: %v", err)
	}
	for i := 0; i < 2; i++ {
		if err := st.MarkBundleGrantAlerted(ctx, entID, g.GrantID, authstore.GrantAlert7Days); err != nil {
			t.Fatal(err)
		}
	}
	all, _ := st.ListBundleGrants(ctx, entID)
	if len(all) != 1 || len(all[0].AlertedSteps) != 1 || all[0].AlertedSteps[0] != authstore.GrantAlert7Days {
		t.Fatalf("alert steps: %+v", all)
	}
	if err := st.RevokeBundleGrant(ctx, entID, g.GrantID, "ops@example.com", "cancelled"); err != nil {
		t.Fatal(err)
	}
	ending, _ = st.BundleGrantsEndingBy(ctx, now.Add(30*24*time.Hour))
	if containsGrant(ending, g.GrantID) {
		t.Fatal("a revoked grant is still due an alert")
	}
}

func containsGrant(gs []authstore.BundleGrant, id string) bool {
	for _, g := range gs {
		if g.GrantID == id {
			return true
		}
	}
	return false
}
