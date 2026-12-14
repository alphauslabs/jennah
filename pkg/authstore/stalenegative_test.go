package authstore

import (
	"context"
	"errors"
	"os"
	"testing"
	"time"

	"cloud.google.com/go/spanner"
	database "cloud.google.com/go/spanner/admin/database/apiv1"
	"github.com/alphauslabs/jennah/internal/spannertest"
	"github.com/alphauslabs/jennah/pkg/cpcache"
	"github.com/google/uuid"
)

// fix-authstore-stale-negatives — an absence is confirmed before it is returned or
// memoized, and the pre-auth key resolver gains no strong read.
//
// WHY THE ASSERTIONS ARE ABOUT READ MODES AND ORDERING. The defect only manifests
// when a replica lags, and the emulator serves every read from one process, so a
// weak read here can never disagree with a strong one — the failure is not
// reproducible at all. What IS observable is the read PATTERN (weak, then a strong
// confirmation only on a negative) and, for the memoization, the ORDER: the seam
// fires before each read, so a test can check that the re-validation record is
// still unset at the moment the confirming read is issued. Under the old code the
// record was written before anything confirmed the absence, so that check fails.
//
// These are internal-package tests because the seam, the read modes and the
// *Check maps are unexported — the properties are internal by nature.

// uniq makes a collision-proof id: the emulator database persists across `go test`
// invocations, so fixed keys would collide with rows left by a prior run.
func uniq(prefix string) string { return prefix + "-" + uuid.NewString() }

// applyAuthDDL applies the real authstore DDL (idempotent) to db unless this test
// binary already has. Every caller gets the error, and a failed apply is retried by
// the next caller rather than remembered.
func applyAuthDDL(ctx context.Context, db string) error {
	admin, err := database.NewDatabaseAdminClient(ctx)
	if err != nil {
		return err
	}
	defer admin.Close()
	return spannertest.ApplyDDL(ctx, admin, db, DDL)
}

// emuStore builds a Store against the emulator database and applies the real DDL.
// Skipped unless both env vars are set (same contract as store_test.go):
//
//	SPANNER_EMULATOR_HOST=localhost:9010
//	TEST_SPANNER_DB=projects/<p>/instances/<i>/databases/<d>
func emuStore(t *testing.T) *Store {
	t.Helper()
	if os.Getenv("SPANNER_EMULATOR_HOST") == "" {
		t.Skip("SPANNER_EMULATOR_HOST not set; skipping authstore emulator test")
	}
	db := os.Getenv("TEST_SPANNER_DB")
	if db == "" {
		t.Skip("TEST_SPANNER_DB not set; skipping authstore emulator test")
	}
	ctx := context.Background()
	// ONCE per test binary, not once per test. The emulator serializes schema
	// changes, so re-applying identical DDL for every test both wastes time and
	// contends with the other tests in this package that apply it themselves —
	// enough to fail an unrelated test with "a concurrent schema change operation
	// or read-write transaction is already in progress".
	if err := applyAuthDDL(ctx, db); err != nil {
		t.Fatalf("apply DDL: %v", err)
	}
	sc, err := spanner.NewClient(ctx, db)
	if err != nil {
		t.Fatalf("spanner client: %v", err)
	}
	t.Cleanup(sc.Close)
	return New(sc)
}

// recordCPModes attaches the seam and returns the accumulating modes.
func recordCPModes(s *Store) *[]readMode {
	var got []readMode
	s.onControlPlaneRead = func(m readMode) { got = append(got, m) }
	return &got
}

func cpModeNames(ms []readMode) []string {
	out := make([]string, 0, len(ms))
	for _, m := range ms {
		out = append(out, m.String())
	}
	return out
}

func seedMembership(t *testing.T, s *Store, userID, entID, role string, deleted bool) {
	t.Helper()
	row := map[string]any{
		"UserId": userID, "EnterpriseId": entID, "Role": role,
		"CreatedAt": spanner.CommitTimestamp, "UpdatedAt": spanner.CommitTimestamp,
	}
	if deleted {
		row["DeletedAt"] = time.Now()
	}
	if _, err := s.sc.Apply(context.Background(), []*spanner.Mutation{spanner.InsertOrUpdateMap("Memberships", row)}); err != nil {
		t.Fatalf("seed membership: %v", err)
	}
}

// A membership that is FOUND costs exactly one weak read: the authorization hot
// path must not pay for the confirmation.
func TestEmuMembershipFoundIssuesOneWeakRead(t *testing.T) {
	s := emuStore(t)
	ctx := context.Background()
	user, ent := uniq("u"), uniq("e")
	seedMembership(t, s, user, ent, "admin", false)

	got := recordCPModes(s)
	if _, err := s.resolveForUserLive(ctx, user, ent, time.Now()); err != nil {
		t.Fatalf("resolveForUserLive: %v", err)
	}
	if len(*got) != 1 || (*got)[0] != readWeak {
		t.Errorf("read modes = %v, want exactly [weak] — a found membership must not pay for a confirmation", cpModeNames(*got))
	}
}

// An absent membership is confirmed strongly before ErrNotMember is returned, and
// THE RE-VALIDATION RECORD IS WRITTEN ONLY AFTER THAT CONFIRMATION.
//
// The ordering assertion is the one that matters. Before this change the store
// happened on the unconfirmed absence, which is what turned one stale read into
// every answer on the node until the budget lapsed.
func TestEmuAbsentMembershipConfirmsBeforeMemoizing(t *testing.T) {
	s := emuStore(t)
	ctx := context.Background()
	user, ent := uniq("u"), uniq("e")
	memoKey := cpcache.MembershipKey(user, ent)

	var got []readMode
	memoizedBeforeConfirm := false
	s.onControlPlaneRead = func(m readMode) {
		if m == readStrong {
			// Fires BEFORE the confirming read runs: the record must not exist yet.
			if _, ok := s.mbrCheck.Load(memoKey); ok {
				memoizedBeforeConfirm = true
			}
		}
		got = append(got, m)
	}

	if _, err := s.resolveForUserLive(ctx, user, ent, time.Now()); !errors.Is(err, ErrNotMember) {
		t.Fatalf("resolveForUserLive = %v, want ErrNotMember", err)
	}
	if len(got) != 2 || got[0] != readWeak || got[1] != readStrong {
		t.Errorf("read modes = %v, want [weak strong]", cpModeNames(got))
	}
	if memoizedBeforeConfirm {
		t.Error("the absence was memoized BEFORE it was confirmed — one stale read would deny this caller for the whole staleness budget")
	}
	if _, ok := s.mbrCheck.Load(memoKey); !ok {
		t.Error("a CONFIRMED absence was not memoized; the cache-first path would re-read every time")
	}
}

// Same for a custom role: a role created moments ago must not produce a memoized
// ErrRoleNotFound.
func TestEmuAbsentRoleConfirmsBeforeMemoizing(t *testing.T) {
	s := emuStore(t)
	ctx := context.Background()
	ent, role := uniq("e"), uniq("r")
	memoKey := cpcache.RoleKey(ent, role)

	var got []readMode
	memoizedBeforeConfirm := false
	s.onControlPlaneRead = func(m readMode) {
		if m == readStrong {
			if _, ok := s.roleCheck.Load(memoKey); ok {
				memoizedBeforeConfirm = true
			}
		}
		got = append(got, m)
	}

	if _, err := s.resolveCustomRoleLive(ctx, ent, role, time.Now()); !errors.Is(err, ErrRoleNotFound) {
		t.Fatalf("resolveCustomRoleLive = %v, want ErrRoleNotFound", err)
	}
	if len(got) != 2 || got[0] != readWeak || got[1] != readStrong {
		t.Errorf("read modes = %v, want [weak strong]", cpModeNames(got))
	}
	if memoizedBeforeConfirm {
		t.Error("the role's absence was memoized before it was confirmed")
	}
	if _, ok := s.roleCheck.Load(memoKey); !ok {
		t.Error("a confirmed role absence was not memoized")
	}
}

// With no staleness bound configured the first read is already authoritative, so
// confirming would be a second identical read.
func TestEmuStrongByDefaultIssuesOneRead(t *testing.T) {
	s := emuStore(t)
	ctx := context.Background()
	s.SetReadMaxStaleness(0)

	got := recordCPModes(s)
	if _, err := s.resolveForUserLive(ctx, uniq("u"), uniq("e"), time.Now()); !errors.Is(err, ErrNotMember) {
		t.Fatalf("resolveForUserLive = %v, want ErrNotMember", err)
	}
	if len(*got) != 1 {
		t.Errorf("read modes = %v, want exactly one read — nothing to confirm when the read was already strong", cpModeNames(*got))
	}
}

// A tombstoned membership still denies after confirmation: the confirming read must
// not resurrect a removed grant.
func TestEmuTombstonedMembershipStillDenies(t *testing.T) {
	s := emuStore(t)
	ctx := context.Background()
	user, ent := uniq("u"), uniq("e")
	seedMembership(t, s, user, ent, "admin", true)

	if _, err := s.resolveForUserLive(ctx, user, ent, time.Now()); !errors.Is(err, ErrNotMember) {
		t.Fatalf("a tombstoned membership resolved to %v, want ErrNotMember", err)
	}
}

// The PRE-AUTH resolver issues no strong read on any path. A guard, so the
// analysis that shaped this design cannot be undone silently by a later edit:
// key resolution runs before the caller is authenticated and nothing rate-limits
// it, so a confirming read here would hand an anonymous caller a lever on
// control-plane reads against the leader region.
func TestEmuAPIKeyResolutionNeverReadsStrongly(t *testing.T) {
	s := emuStore(t)
	ctx := context.Background()

	got := recordCPModes(s)
	if _, err := s.resolveAPIKeyLive(ctx, uniq("nosuchhash"), time.Now()); !errors.Is(err, ErrAPIKeyInvalid) {
		t.Fatalf("resolveAPIKeyLive = %v, want ErrAPIKeyInvalid", err)
	}
	for _, m := range *got {
		if m == readStrong {
			t.Fatalf("resolveAPIKeyLive issued a STRONG read (modes=%v) — the pre-auth path must not, see its doc comment", cpModeNames(*got))
		}
	}
	if len(*got) == 0 {
		t.Error("no read was recorded; the seam is not wired")
	}
}

// A minted key is published once, carrying the fields the resolver needs and the
// row's real commit timestamp, and a missing publisher is safe.
func TestEmuMintedKeyIsPublished(t *testing.T) {
	s := emuStore(t)
	ctx := context.Background()

	var published []cpcache.Delta
	s.SetKeyPublisher(func(d cpcache.Delta) { published = append(published, d) })

	hash := uniq("hash")
	k, err := s.CreateAPIKey(ctx, CreateAPIKeyInput{
		EnterpriseID: uniq("e"), CreatedByUserID: uniq("u"), Label: "t", Last4: "abcd", KeyHash: hash,
		Scopes: []string{"agent.agents:read"}, AgentSelectors: []string{"support.*"}, DatasetSelectors: []string{"acme.*"},
	})
	if err != nil {
		t.Fatalf("CreateAPIKey: %v", err)
	}
	if len(published) != 1 {
		t.Fatalf("published %d deltas, want exactly 1", len(published))
	}
	d := published[0]
	if d.Table != cpcache.TableApiKeys || d.Key != hash || d.Op != cpcache.OpUpsert {
		t.Errorf("delta addressed %s/%q op=%v, want ApiKeys keyed on the hash with an upsert", d.Table, d.Key, d.Op)
	}
	if !d.CommitTs.Equal(k.CreatedAt) {
		t.Errorf("delta CommitTs = %v, want the row's real commit timestamp %v", d.CommitTs, k.CreatedAt)
	}
	// Scopes AND selectors must ride along: a published row that resolved
	// permissions but not selectors would reach nothing at all.
	if len(d.Row.Scopes) != 1 || len(d.Row.AgentSelectors) != 1 || len(d.Row.DatasetSelectors) != 1 {
		t.Errorf("delta row scopes=%v agentSelectors=%v datasetSelectors=%v, want all three carried",
			d.Row.Scopes, d.Row.AgentSelectors, d.Row.DatasetSelectors)
	}
	if d.Row.KeyID != k.KeyID || d.Row.EnterpriseID != k.EnterpriseID {
		t.Errorf("delta row identifies %s/%s, want %s/%s", d.Row.KeyID, d.Row.EnterpriseID, k.KeyID, k.EnterpriseID)
	}

	// No publisher installed: the mint still succeeds (best-effort by construction).
	s.SetKeyPublisher(nil)
	if _, err := s.CreateAPIKey(ctx, CreateAPIKeyInput{
		EnterpriseID: uniq("e"), CreatedByUserID: uniq("u"), Label: "t", Last4: "abcd", KeyHash: uniq("hash"),
	}); err != nil {
		t.Fatalf("mint with no publisher installed failed: %v", err)
	}
}

// A published key resolves even when a weak read cannot see it yet — which is what
// makes the mint-time publish effective. Without the cache fallback the publish is
// inert, because resolveAPIKeyCache gates on keyCheck and only the live path sets it.
//
// Simulated by publishing a key whose row is NOT in Spanner at all: that is the
// same shape as a row a lagging replica cannot see, and it is the only way to
// produce that shape in one process.
func TestEmuPublishedKeyResolvesWhenReadCannotSeeIt(t *testing.T) {
	s := emuStore(t)
	ctx := context.Background()
	c := cpcache.New()
	s.UseCache(c, time.Minute)

	hash, keyID, entID := uniq("hash"), uniq("k"), uniq("e")
	// The enterprise must exist: only the KEY's visibility is under test here.
	if _, err := s.sc.Apply(ctx, []*spanner.Mutation{spanner.InsertOrUpdateMap("Enterprises", map[string]any{
		"EnterpriseId": entID, "Name": "t", "RootUserId": uniq("u"),
		"CreatedAt": spanner.CommitTimestamp, "UpdatedAt": spanner.CommitTimestamp,
	})}); err != nil {
		t.Fatalf("seed enterprise: %v", err)
	}
	c.Apply(cpcache.Delta{
		Table: cpcache.TableApiKeys, Key: hash, Op: cpcache.OpUpsert,
		Row: cpcache.Row{
			KeyID: keyID, EnterpriseID: entID, CreatedByUserID: uniq("u"),
			Scopes: []string{"agent.agents:read"}, AgentSelectors: []string{"support.*"},
		},
		CommitTs: time.Now(),
	})

	rk, err := s.resolveAPIKeyLive(ctx, hash, time.Now())
	if err != nil {
		t.Fatalf("a published key that no read can see was rejected: %v", err)
	}
	if rk.KeyID != keyID || rk.EnterpriseID != entID {
		t.Errorf("resolved %s/%s, want %s/%s", rk.KeyID, rk.EnterpriseID, keyID, entID)
	}
	if len(rk.Scopes) != 1 || len(rk.AgentSelectors) != 1 {
		t.Errorf("scopes=%v agentSelectors=%v, want both from the cached row", rk.Scopes, rk.AgentSelectors)
	}
	// The D8 re-validation record must NOT be borrowed: a cache consult is not a
	// Spanner re-validation, and writing it would quietly extend the revocation budget.
	if _, ok := s.keyCheck.Load(hash); ok {
		t.Error("a cache-recovered key recorded a Spanner re-validation, extending the revocation budget it never earned")
	}
}

// A revoked key recovered from cache is still refused: the fallback cannot serve a
// key the cache already knows is dead.
func TestEmuPublishedRevokedKeyStillRefused(t *testing.T) {
	s := emuStore(t)
	ctx := context.Background()
	c := cpcache.New()
	s.UseCache(c, time.Minute)

	hash := uniq("hash")
	c.Apply(cpcache.Delta{
		Table: cpcache.TableApiKeys, Key: hash, Op: cpcache.OpUpsert,
		Row:      cpcache.Row{KeyID: uniq("k"), EnterpriseID: uniq("e"), RevokedAt: time.Now().Add(-time.Minute)},
		CommitTs: time.Now(),
	})
	if _, err := s.resolveAPIKeyLive(ctx, hash, time.Now()); !errors.Is(err, ErrAPIKeyInvalid) {
		t.Fatalf("a revoked cached key resolved to %v, want ErrAPIKeyInvalid", err)
	}
}

// A revocation is published once, carrying the COMPLETE row and the transaction's
// real commit timestamp (add-apikey-event-invalidation §3).
//
// Completeness is not tidiness — it is required by Cache.Apply's ordering rule. Apply
// ignores a delta whose commit timestamp is not NEWER than the cached one, so the
// leader's later re-read of this same row, carrying the identical UpdatedAt, is
// DROPPED. Whatever this publish puts in the cache stays there until the next write to
// the key: a partial row would be pinned, not corrected.
func TestEmuRevokedKeyIsPublished(t *testing.T) {
	s := emuStore(t)
	ctx := context.Background()

	ent, user, hash := uniq("e"), uniq("u"), uniq("hash")
	k, err := s.CreateAPIKey(ctx, CreateAPIKeyInput{
		EnterpriseID: ent, CreatedByUserID: user, Label: "t", Last4: "abcd", KeyHash: hash,
		Scopes: []string{"agent.agents:read"}, AgentSelectors: []string{"support.*"}, DatasetSelectors: []string{"acme.*"},
	})
	if err != nil {
		t.Fatalf("CreateAPIKey: %v", err)
	}

	// Install the publisher only now, so the mint's own delta is not in the way.
	var published []cpcache.Delta
	s.SetKeyPublisher(func(d cpcache.Delta) { published = append(published, d) })

	now := time.Now().UTC()
	if _, rerr := s.RevokeAPIKey(ctx, ent, k.KeyID, now); rerr != nil {
		t.Fatalf("RevokeAPIKey: %v", rerr)
	}
	if len(published) != 1 {
		t.Fatalf("published %d deltas, want exactly 1", len(published))
	}
	d := published[0]
	if d.Table != cpcache.TableApiKeys || d.Key != hash || d.Op != cpcache.OpUpsert {
		t.Errorf("delta addressed %s/%q op=%v, want ApiKeys keyed on the hash with an UPSERT (a delete would evict the row the rejection depends on finding)",
			d.Table, d.Key, d.Op)
	}
	if d.Row.RevokedAt.IsZero() {
		t.Fatal("published row carries no RevokedAt; a receiver would treat the key as live")
	}
	// THE COMPLETENESS PROPERTY. Every field the leader would broadcast must be here,
	// because the leader's re-delivery of this row will be ignored as not-newer.
	if d.Row.KeyID != k.KeyID || d.Row.EnterpriseID != ent || d.Row.CreatedByUserID != user {
		t.Errorf("published row identity = %s/%s/%s, want %s/%s/%s",
			d.Row.KeyID, d.Row.EnterpriseID, d.Row.CreatedByUserID, k.KeyID, ent, user)
	}
	if len(d.Row.Scopes) != 1 || len(d.Row.AgentSelectors) != 1 || len(d.Row.DatasetSelectors) != 1 {
		t.Errorf("published row scopes=%v agentSelectors=%v datasetSelectors=%v — a partial row would be PINNED by the not-newer rule",
			d.Row.Scopes, d.Row.AgentSelectors, d.Row.DatasetSelectors)
	}
	// The commit timestamp, not the app-side `now`: the leader will order its own
	// re-read of this row by UpdatedAt, which is the commit timestamp.
	if d.CommitTs.IsZero() || d.CommitTs.Equal(now) {
		t.Errorf("delta CommitTs = %v, want the transaction's commit timestamp (not the app-side now=%v)", d.CommitTs, now)
	}
	if !d.CommitTs.After(k.CreatedAt) {
		t.Errorf("delta CommitTs %v must be newer than the mint's %v, or Apply drops it as not-newer", d.CommitTs, k.CreatedAt)
	}

	// A revoke that FAILS publishes nothing: telling the fleet a live key is dead is
	// the one error direction this path must never produce.
	published = nil
	if _, rerr := s.RevokeAPIKey(ctx, uniq("other-ent"), k.KeyID, now); rerr != ErrAPIKeyNotFound {
		t.Fatalf("cross-tenant revoke = %v, want ErrAPIKeyNotFound", rerr)
	}
	if len(published) != 0 {
		t.Fatalf("a refused revoke published %d delta(s), want 0", len(published))
	}

	// No publisher installed: revoke still succeeds (best-effort by construction).
	s.SetKeyPublisher(nil)
	if _, rerr := s.RevokeAPIKey(ctx, ent, k.KeyID, now); rerr != nil {
		t.Fatalf("revoke with no publisher installed: %v", rerr)
	}
}

// The published revocation is what makes another node reject the key — without
// waiting for the leader's poll. This is the asymmetry the change exists to close:
// minting already published, revoking did not.
func TestEmuRevocationRejectsOnAnotherNode(t *testing.T) {
	a := emuStore(t)
	ctx := context.Background()

	ent, hash := uniq("e"), uniq("hash")
	k, err := a.CreateAPIKey(ctx, CreateAPIKeyInput{
		EnterpriseID: ent, CreatedByUserID: uniq("u"), Label: "t", Last4: "abcd", KeyHash: hash,
		Scopes: []string{"agent.agents:read"},
	})
	if err != nil {
		t.Fatalf("CreateAPIKey: %v", err)
	}

	// Node B: a second Store over the SAME database, with its own cache — an
	// in-process stand-in for another node of the fleet.
	b := New(a.sc)
	bCache := cpcache.New()
	b.UseCache(bCache, time.Minute)
	bCache.Apply(cpcache.Delta{
		Table: cpcache.TableApiKeys, Key: hash, Op: cpcache.OpUpsert,
		Row:      cpcache.Row{KeyID: k.KeyID, EnterpriseID: ent, Scopes: []string{"agent.agents:read"}},
		CommitTs: k.CreatedAt,
	})
	bCache.Apply(cpcache.Delta{
		Table: cpcache.TableEnterprises, Key: ent, Op: cpcache.OpUpsert,
		Row:      cpcache.Row{EnterpriseID: ent, Tier: "trial", TrialEndsAt: time.Now().Add(time.Hour)},
		CommitTs: k.CreatedAt,
	})
	// The freshness gate is per-node and only resolveAPIKeyLive sets it. Marking it
	// directly is what puts B in the state this test is about: holding a cached key it
	// is entitled to serve without touching Spanner.
	b.keyCheck.Store(hash, time.Now())

	if _, err := b.ResolveAPIKey(ctx, hash, time.Now()); err != nil {
		t.Fatalf("node B should resolve the live key from its cache: %v", err)
	}

	// A revokes, and its publisher reaches B — standing in for the hedge broadcast.
	a.SetKeyPublisher(func(d cpcache.Delta) { bCache.Apply(d) })
	if _, err := a.RevokeAPIKey(ctx, ent, k.KeyID, time.Now().UTC()); err != nil {
		t.Fatalf("RevokeAPIKey: %v", err)
	}

	// B rejects WITHOUT a Spanner read: the cached row now carries RevokedAt, and a
	// cached invalid is authoritative regardless of freshness.
	if _, err := b.ResolveAPIKey(ctx, hash, time.Now()); err != ErrAPIKeyInvalid {
		t.Fatalf("node B resolve after revocation = %v, want ErrAPIKeyInvalid", err)
	}
}
