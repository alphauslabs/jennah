package authstore

import (
	"context"
	"errors"
	"testing"
	"time"

	"cloud.google.com/go/spanner"
	"github.com/alphauslabs/jennah/pkg/cpcache"
)

// storeWithCache builds a cache-backed Store with no Spanner client. Only the
// cache-first branches are exercised (handled==true / definitive miss), never
// the live fall-through, so sc==nil is safe here.
func storeWithCache(budget time.Duration) (*Store, *cpcache.Cache) {
	s := New(nil)
	c := cpcache.New()
	s.UseCache(c, budget)
	return s, c
}

func at(sec int) time.Time { return time.Unix(int64(sec), 0).UTC() }

func keyDelta(hash, keyID, entID string, revoked, expires time.Time, commit time.Time) cpcache.Delta {
	return cpcache.Delta{
		Table: cpcache.TableApiKeys, Key: hash, Op: cpcache.OpUpsert,
		Row:      cpcache.Row{KeyID: keyID, EnterpriseID: entID, CreatedByUserID: "u1", RevokedAt: revoked, ExpiresAt: expires},
		CommitTs: commit,
	}
}

func entDelta(entID string, trialEndsAt time.Time, commit time.Time) cpcache.Delta {
	return cpcache.Delta{
		Table: cpcache.TableEnterprises, Key: entID, Op: cpcache.OpUpsert,
		Row: cpcache.Row{EnterpriseID: entID, TrialEndsAt: trialEndsAt}, CommitTs: commit,
	}
}

// A valid, recently-validated key with its enterprise cached resolves from cache
// with no fall-through.
func TestResolveAPIKeyCacheHit(t *testing.T) {
	s, c := storeWithCache(5 * time.Second)
	c.Apply(keyDelta("h", "k1", "e1", time.Time{}, time.Time{}, at(10)))
	c.Apply(entDelta("e1", at(9999), at(10)))
	s.keyCheck.Store("h", at(100)) // validated at t=100

	rk, err, handled := s.resolveAPIKeyCache("h", at(102)) // within budget
	if !handled || err != nil {
		t.Fatalf("want handled valid, got handled=%v err=%v", handled, err)
	}
	if rk.KeyID != "k1" || rk.EnterpriseID != "e1" || !rk.TrialEndsAt.Equal(at(9999)) {
		t.Fatalf("resolved key wrong: %+v", rk)
	}
}

// A revoked key in cache is rejected immediately regardless of freshness
// (monotonic), even when the last re-validation is stale.
func TestResolveAPIKeyCacheRevokedIsImmediate(t *testing.T) {
	s, c := storeWithCache(5 * time.Second)
	c.Apply(keyDelta("h", "k1", "e1", at(50), time.Time{}, at(60)))
	// No keyCheck entry at all (never re-validated): still rejected.
	rk, err, handled := s.resolveAPIKeyCache("h", at(1000))
	if !handled || !errors.Is(err, ErrAPIKeyInvalid) || rk != nil {
		t.Fatalf("want handled invalid, got handled=%v err=%v rk=%v", handled, err, rk)
	}
}

// An expired key (ExpiresAt <= now) is rejected from cache immediately.
func TestResolveAPIKeyCacheExpired(t *testing.T) {
	s, c := storeWithCache(5 * time.Second)
	c.Apply(keyDelta("h", "k1", "e1", time.Time{}, at(100), at(10)))
	_, err, handled := s.resolveAPIKeyCache("h", at(100)) // now == ExpiresAt → expired
	if !handled || !errors.Is(err, ErrAPIKeyInvalid) {
		t.Fatalf("want handled invalid (expired), got handled=%v err=%v", handled, err)
	}
	// Before expiry it is not rejected on the expiry ground.
	c.Apply(entDelta("e1", time.Time{}, at(10)))
	s.keyCheck.Store("h", at(99))
	_, err, handled = s.resolveAPIKeyCache("h", at(99))
	if !handled || err != nil {
		t.Fatalf("pre-expiry should resolve, got handled=%v err=%v", handled, err)
	}
}

// A cache miss is not handled (falls through to Spanner).
func TestResolveAPIKeyCacheMiss(t *testing.T) {
	s, _ := storeWithCache(5 * time.Second)
	if _, _, handled := s.resolveAPIKeyCache("absent", at(1)); handled {
		t.Fatal("miss should not be handled")
	}
}

// A valid key whose last re-validation is older than the budget falls through
// (this is the D8 guarantee: a dropped revocation delta cannot be honored past
// the budget because the cache stops answering and forces a live re-read).
func TestResolveAPIKeyCacheStaleFallsThrough(t *testing.T) {
	s, c := storeWithCache(5 * time.Second)
	c.Apply(keyDelta("h", "k1", "e1", time.Time{}, time.Time{}, at(10)))
	c.Apply(entDelta("e1", at(9999), at(10)))
	s.keyCheck.Store("h", at(100))

	// now is 6s after the last check (> 5s budget) → stale → fall through.
	if _, _, handled := s.resolveAPIKeyCache("h", at(106)); handled {
		t.Fatal("stale valid entry should fall through, not be served from cache")
	}
}

// A valid, fresh key whose enterprise is not cached falls through (needs the
// enterprise for the trial deadline + existence).
func TestResolveAPIKeyCacheEnterpriseMissingFallsThrough(t *testing.T) {
	s, c := storeWithCache(5 * time.Second)
	c.Apply(keyDelta("h", "k1", "e1", time.Time{}, time.Time{}, at(10)))
	s.keyCheck.Store("h", at(100))
	if _, _, handled := s.resolveAPIKeyCache("h", at(101)); handled {
		t.Fatal("missing enterprise should fall through")
	}
}

func TestCheckedRecently(t *testing.T) {
	s, _ := storeWithCache(5 * time.Second)
	s.keyCheck.Store("h", at(100))
	if !s.checkedRecently(&s.keyCheck, "h", at(104)) {
		t.Fatal("within budget should be fresh")
	}
	if s.checkedRecently(&s.keyCheck, "h", at(106)) {
		t.Fatal("beyond budget should be stale")
	}
	if s.checkedRecently(&s.keyCheck, "absent", at(100)) {
		t.Fatal("never-checked should be stale")
	}

	// A non-positive budget disables cache hits entirely.
	s2, _ := storeWithCache(0)
	s2.keyCheck.Store("h", at(100))
	if s2.checkedRecently(&s2.keyCheck, "h", at(100)) {
		t.Fatal("zero budget must never be fresh")
	}
}

func TestCacheEnterprisePreservesOptionalTimestamps(t *testing.T) {
	s, c := storeWithCache(5 * time.Second)
	trial := at(1000)
	lexEnabled := at(2000)
	lexReady := at(3000)
	gwEnded := at(4000)
	invalidBefore := at(5000)
	updated := at(6000)

	s.cacheEnterprise(
		"ent-1",
		spanner.NullTime{Time: trial, Valid: true},
		spanner.NullString{StringVal: "pro", Valid: true},
		spanner.NullTime{Time: invalidBefore, Valid: true},
		spanner.NullTime{Time: lexEnabled, Valid: true},
		spanner.NullTime{Time: lexReady, Valid: true},
		spanner.NullTime{Time: gwEnded, Valid: true},
		spanner.NullTime{},
		spanner.NullTime{Time: updated, Valid: true},
	)

	row, ok := c.LookupEnterprise("ent-1")
	if !ok {
		t.Fatal("expected cached enterprise row")
	}
	if !row.TrialEndsAt.Equal(trial) ||
		row.Tier != "pro" ||
		!row.AccessTokensInvalidBefore.Equal(invalidBefore) ||
		!row.LexicalEnabledAt.Equal(lexEnabled) ||
		!row.LexicalReadyAt.Equal(lexReady) ||
		!row.GatewayPlanEndedAt.Equal(gwEnded) {
		t.Fatalf("cached enterprise row mismatch: %+v", row)
	}
}

func TestGatewayGraceStartCacheFirst(t *testing.T) {
	s, c := storeWithCache(5 * time.Second)
	trial := at(1000)
	gwEnded := at(2000)

	// GatewayPlanEndedAt takes precedence over TrialEndsAt.
	c.Apply(cpcache.Delta{
		Table: cpcache.TableEnterprises,
		Key:   "ent-ended",
		Op:    cpcache.OpUpsert,
		Row: cpcache.Row{
			EnterpriseID:       "ent-ended",
			TrialEndsAt:        trial,
			GatewayPlanEndedAt: gwEnded,
		},
		CommitTs: at(10),
	})
	got, err := s.GatewayGraceStart(context.Background(), "ent-ended")
	if err != nil || !got.Equal(gwEnded) {
		t.Fatalf("GatewayGraceStart(ent-ended) = (%v, %v), want %v", got, err, gwEnded)
	}

	// Zero GatewayPlanEndedAt falls back to TrialEndsAt.
	c.Apply(entDelta("ent-trial", trial, at(10)))
	got, err = s.GatewayGraceStart(context.Background(), "ent-trial")
	if err != nil || !got.Equal(trial) {
		t.Fatalf("GatewayGraceStart(ent-trial) = (%v, %v), want %v", got, err, trial)
	}
}

func TestEntitlementForCachedHit(t *testing.T) {
	s, c := storeWithCache(5 * time.Second)
	trial := at(1500)

	c.Apply(cpcache.Delta{
		Table: cpcache.TableEnterprises,
		Key:   "ent-pro",
		Op:    cpcache.OpUpsert,
		Row: cpcache.Row{
			EnterpriseID: "ent-pro",
			Tier:         "pro",
			TrialEndsAt:  trial,
		},
		CommitTs: at(10),
	})
	got, err := s.EntitlementForCached(context.Background(), "ent-pro")
	if err != nil {
		t.Fatalf("EntitlementForCached(ent-pro): %v", err)
	}
	if got.Tier != "pro" || !got.TrialEndsAt.Equal(trial) {
		t.Fatalf("EntitlementForCached(ent-pro) = %+v, want tier=pro trial=%v", got, trial)
	}

	// Empty tier falls back via tierOrTrial to trial tier.
	c.Apply(entDelta("ent-default", trial, at(10)))
	got, err = s.EntitlementForCached(context.Background(), "ent-default")
	if err != nil {
		t.Fatalf("EntitlementForCached(ent-default): %v", err)
	}
	if got.Tier != tierOrTrial("") || !got.TrialEndsAt.Equal(trial) {
		t.Fatalf("EntitlementForCached(ent-default) = %+v, want tier=%s trial=%v", got, tierOrTrial(""), trial)
	}
}

func TestRoleForCache(t *testing.T) {
	s, c := storeWithCache(5 * time.Second)
	key := cpcache.MembershipKey("u1", "e1")
	c.Apply(cpcache.Delta{
		Table:    cpcache.TableMemberships,
		Key:      key,
		Op:       cpcache.OpUpsert,
		Row:      cpcache.Row{EnterpriseID: "e1", MembershipRole: RoleAdmin},
		CommitTs: at(10),
	})
	s.mbrCheck.Store(key, at(100))

	// Fresh membership hit.
	role, err, handled := s.roleForCache("u1", "e1", at(103))
	if !handled || err != nil || role != RoleAdmin {
		t.Fatalf("fresh hit = (%q, %v, %v), want (admin, nil, true)", role, err, handled)
	}

	// Stale membership falls through.
	if _, _, handled := s.roleForCache("u1", "e1", at(106)); handled {
		t.Fatal("stale membership should fall through")
	}

	// Fresh confirmed absence returns ErrNotMember from cache.
	absKey := cpcache.MembershipKey("u2", "e1")
	s.mbrCheck.Store(absKey, at(100))
	_, err, handled = s.roleForCache("u2", "e1", at(102))
	if !handled || !errors.Is(err, ErrNotMember) {
		t.Fatalf("absent memo = (%v, %v), want (ErrNotMember, true)", err, handled)
	}
}
