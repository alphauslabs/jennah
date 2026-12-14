package agentstore

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"cloud.google.com/go/spanner"
	"cloud.google.com/go/spanner/admin/database/apiv1/databasepb"
	"github.com/alphauslabs/jennah/pkg/entitlements"
	"github.com/google/uuid"
)

// The data-plane schema DDL re-applies cleanly to a database that already has it.
//
// This is the property `jennah migrate` depends on: it applies the whole batch on
// every run, against every region, whether or not the objects are there. A statement
// missing its IF NOT EXISTS would make the second migration of a live region fail
// partway through the batch, leaving that region behind on whatever followed the
// failing statement.
//
// The interesting statement is the one this change added (a CREATE TABLE with an
// INTERLEAVE clause, where the parent already exists and already has children), but
// the test re-applies the whole batch rather than that one statement, because a
// per-statement test would pass while the batch it actually ships in failed.
func TestEmulatorDataPlaneSchemaIsIdempotent(t *testing.T) {
	s, dbPath := newEmulatorStore(t)
	ctx := context.Background()
	mustSpawn(t, s, dbPath, entA, "agent-1")

	// Data written before the re-migration, so this also catches a statement that
	// re-provisions by replacing rather than by leaving alone.
	if _, err := s.CommitMemory(ctx, dbPath, entA, newScopeSet("agent-1"), &MemoryCommit{
		Log:     &LogStep{StepID: "s1"},
		Vectors: []VectorUpsert{{ChunkID: "c1", RawContent: "x", Embedding: vec(embWidth, 0.3), ModelVersion: EmbeddingModelName}},
	}); err != nil {
		t.Fatalf("commit: %v", err)
	}
	writeFormationKey(t, s, ctx, entA, "agent-1", "fk-1")

	// newEmulatorStore already provisioned once; this is the second migration.
	provisionDataPlane(t, s, dbPath)

	for _, tbl := range []string{"AgentExecutionLogs", "AgentVectorContext", "AgentFormationKeys"} {
		if n := countRows(t, s, ctx, tbl, entA, "agent-1"); n != 1 {
			t.Errorf("%s has %d rows after re-applying the schema, want 1", tbl, n)
		}
	}
}

// Formation-key rows cascade away with the workspace, so formation needs no
// teardown path of its own.
//
// The row is written with a raw mutation rather than through a formation, and
// deliberately: this asserts a property of the SCHEMA, which has to hold before the
// write path that will populate the table exists. It is the same reasoning
// TestEmulatorMetadataChildrenCascade was written on.
//
// It matters more here than it looks. The table holds a caller-supplied key and a
// stored receipt for a workspace that was destroyed; a row surviving the cascade
// would let a formation key from a reclaimed id answer a formation against the new
// occupant of that id, with the previous occupant's receipt.
func TestEmulatorFormationKeysCascade(t *testing.T) {
	s, dbPath := newEmulatorStore(t)
	ctx := context.Background()
	mustSpawn(t, s, dbPath, entA, "agent-1")

	writeFormationKey(t, s, ctx, entA, "agent-1", "fk-1")
	if n := countRows(t, s, ctx, "AgentFormationKeys", entA, "agent-1"); n != 1 {
		t.Fatalf("AgentFormationKeys has %d rows before the destroy, want 1", n)
	}

	if _, err := s.DestroyAgent(ctx, dbPath, entA, "agent-1"); err != nil {
		t.Fatalf("destroy: %v", err)
	}

	if n := countRows(t, s, ctx, "AgentFormationKeys", entA, "agent-1"); n != 0 {
		t.Fatalf("cascade failed: AgentFormationKeys still has %d rows for the destroyed workspace", n)
	}
}

// writeFormationKey inserts one formation-key record directly, standing in for the
// formation write path until it exists.
func writeFormationKey(t *testing.T, s *Store, ctx context.Context, entID, agentID, key string) {
	t.Helper()
	if _, err := s.cp.Apply(ctx, []*spanner.Mutation{
		spanner.InsertOrUpdate("AgentFormationKeys",
			[]string{"EnterpriseId", "AgentInstanceId", "FormationKey", "Fingerprint", "Receipt", "CreatedAt"},
			[]any{entID, agentID, key, "fp", []byte("receipt"), spanner.CommitTimestamp}),
	}); err != nil {
		t.Fatalf("write formation key: %v", err)
	}
}

// The formation key and the memory it describes land in ONE transaction, which is
// the whole reason FormationKeyWrite is a field on MemoryCommit rather than a
// second call.
func TestEmulatorFormationKeyCommitsWithItsMemory(t *testing.T) {
	s, dbPath := newEmulatorStore(t)
	ctx := context.Background()
	mustSpawn(t, s, dbPath, entA, "agent-1")
	sc := newScopeSet("agent-1")

	rendered := 0
	r, err := s.CommitMemory(ctx, dbPath, entA, sc, &MemoryCommit{
		Vectors: []VectorUpsert{{ChunkID: "c1", RawContent: "x", Embedding: vec(embWidth, 0.3), ModelVersion: EmbeddingModelName}},
		FormationKey: &FormationKeyWrite{
			Key: "fk-1", Fingerprint: "fp-1",
			Render: func(rc *CommitReceipt) ([]byte, error) {
				rendered++
				// The counts are final by the time this runs, which is the reason it
				// is a closure rather than pre-rendered bytes.
				if rc.VectorRows != 1 {
					t.Errorf("render saw VectorRows=%d, want the final count 1", rc.VectorRows)
				}
				// And the commit timestamp is NOT yet knowable, which is why the
				// stored blob must not carry one.
				if !rc.CommitTimestamp.IsZero() {
					t.Error("render saw a commit timestamp; it cannot exist before the transaction commits")
				}
				return []byte("receipt-one"), nil
			},
		},
	})
	if err != nil {
		t.Fatalf("commit: %v", err)
	}
	if rendered != 1 {
		t.Errorf("receipt rendered %d times, want 1", rendered)
	}

	blob, ts, err := s.LookupFormationReceipt(ctx, dbPath, entA, sc, "fk-1", "fp-1")
	if err != nil {
		t.Fatalf("lookup: %v", err)
	}
	if string(blob) != "receipt-one" {
		t.Errorf("stored receipt = %q", blob)
	}
	// The timestamp comes from the row's own commit-timestamp column and is the
	// commit's, so a replay reports when the write actually happened.
	if !ts.Equal(r.CommitTimestamp) {
		t.Errorf("recorded timestamp %v != commit timestamp %v", ts, r.CommitTimestamp)
	}
}

// A commit that FAILS leaves no formation-key row. This is the property two
// transactions could not provide, and the reason the record rides in the commit:
// a key row for a formation that did not happen would answer a resend with a
// receipt for memory nobody holds.
func TestEmulatorFormationKeyRollsBackWithItsCommit(t *testing.T) {
	s, dbPath := newEmulatorStore(t)
	ctx := context.Background()
	mustSpawn(t, s, dbPath, entA, "agent-1")
	sc := newScopeSet("agent-1")

	// A supersession naming a prior chunk that does not exist aborts the whole
	// commit, taking the key claim with it.
	now := time.Now()
	_, err := s.CommitMemory(ctx, dbPath, entA, sc, &MemoryCommit{
		ChunkSupersessions: []ChunkSupersession{{
			PriorChunkID: "no-such-chunk",
			NewChunk: VectorUpsert{
				ChunkID: "c2", RawContent: "y", Embedding: vec(embWidth, 0.4),
				ModelVersion: EmbeddingModelName,
				ValidAt:      &now,
			},
		}},
		FormationKey: &FormationKeyWrite{
			Key: "fk-2", Fingerprint: "fp-2",
			Render: func(*CommitReceipt) ([]byte, error) { return []byte("never"), nil },
		},
	})
	if err == nil {
		t.Fatal("a supersession naming an absent chunk reported success")
	}

	if _, _, err := s.LookupFormationReceipt(ctx, dbPath, entA, sc, "fk-2", "fp-2"); !errors.Is(err, ErrFormationKeyNotFound) {
		t.Fatalf("after a failed commit the key lookup = %v, want ErrFormationKeyNotFound", err)
	}
	if n := countRows(t, s, ctx, "AgentFormationKeys", entA, "agent-1"); n != 0 {
		t.Errorf("AgentFormationKeys has %d rows after a failed commit, want 0", n)
	}
}

// Resubmitting under a key already spent is reported as ErrFormationKeyClaimed and
// writes nothing a second time, so the workspace holds the memory of ONE formation.
func TestEmulatorFormationKeyRefusesASecondCommit(t *testing.T) {
	s, dbPath := newEmulatorStore(t)
	ctx := context.Background()
	mustSpawn(t, s, dbPath, entA, "agent-1")
	sc := newScopeSet("agent-1")

	commit := func(chunkID string) error {
		_, err := s.CommitMemory(ctx, dbPath, entA, sc, &MemoryCommit{
			Vectors: []VectorUpsert{{ChunkID: chunkID, RawContent: "x", Embedding: vec(embWidth, 0.3), ModelVersion: EmbeddingModelName}},
			FormationKey: &FormationKeyWrite{
				Key: "fk-3", Fingerprint: "fp-3",
				Render: func(*CommitReceipt) ([]byte, error) { return []byte("receipt-" + chunkID), nil },
			},
		})
		return err
	}

	if err := commit("c1"); err != nil {
		t.Fatalf("first commit: %v", err)
	}
	// A SECOND formation under the same key. Extraction is nondeterministic, so the
	// resend carries different content, which is exactly the case the key exists to
	// stop: without it the workspace would end up holding both.
	if err := commit("c2"); !errors.Is(err, ErrFormationKeyClaimed) {
		t.Fatalf("second commit = %v, want ErrFormationKeyClaimed", err)
	}
	if n := countRows(t, s, ctx, "AgentVectorContext", entA, "agent-1"); n != 1 {
		t.Errorf("workspace holds %d chunks, want the 1 the first formation wrote", n)
	}
	// The stored receipt is still the FIRST formation's.
	blob, _, err := s.LookupFormationReceipt(ctx, dbPath, entA, sc, "fk-3", "fp-3")
	if err != nil {
		t.Fatalf("lookup: %v", err)
	}
	if string(blob) != "receipt-c1" {
		t.Errorf("stored receipt = %q, want the first formation's", blob)
	}
}

// A key presented with a DIFFERENT request is refused rather than answered from
// the record. Without this, a client recycling one key is quietly told its second
// conversation was formed when nothing was.
func TestEmulatorFormationKeyFingerprintMismatchRefuses(t *testing.T) {
	s, dbPath := newEmulatorStore(t)
	ctx := context.Background()
	mustSpawn(t, s, dbPath, entA, "agent-1")
	sc := newScopeSet("agent-1")

	if _, err := s.CommitMemory(ctx, dbPath, entA, sc, &MemoryCommit{
		Vectors: []VectorUpsert{{ChunkID: "c1", RawContent: "x", Embedding: vec(embWidth, 0.3), ModelVersion: EmbeddingModelName}},
		FormationKey: &FormationKeyWrite{
			Key: "fk-4", Fingerprint: "fp-conversation-one",
			Render: func(*CommitReceipt) ([]byte, error) { return []byte("receipt"), nil },
		},
	}); err != nil {
		t.Fatalf("commit: %v", err)
	}

	if _, _, err := s.LookupFormationReceipt(ctx, dbPath, entA, sc, "fk-4", "fp-conversation-two"); !errors.Is(err, ErrFormationKeyReused) {
		t.Fatalf("mismatched fingerprint = %v, want ErrFormationKeyReused", err)
	}
	// The matching fingerprint still gets its receipt.
	if _, _, err := s.LookupFormationReceipt(ctx, dbPath, entA, sc, "fk-4", "fp-conversation-one"); err != nil {
		t.Fatalf("matching fingerprint: %v", err)
	}
}

// An ordinary commit carries no formation key and behaves exactly as it did before
// the field existed, including writing no row to the key table.
func TestEmulatorCommitWithoutFormationKeyWritesNoKeyRow(t *testing.T) {
	s, dbPath := newEmulatorStore(t)
	ctx := context.Background()
	mustSpawn(t, s, dbPath, entA, "agent-1")

	if _, err := s.CommitMemory(ctx, dbPath, entA, newScopeSet("agent-1"), &MemoryCommit{
		Vectors: []VectorUpsert{{ChunkID: "c1", RawContent: "x", Embedding: vec(embWidth, 0.3), ModelVersion: EmbeddingModelName}},
	}); err != nil {
		t.Fatalf("commit: %v", err)
	}
	if n := countRows(t, s, ctx, "AgentFormationKeys", entA, "agent-1"); n != 0 {
		t.Errorf("a commit with no formation key wrote %d key rows, want 0", n)
	}
}

// Formation usage counts ACROSS an enterprise's scopes, because the ceiling it
// feeds is declared per enterprise. A per-scope count would bound each scope
// separately, which is a looser bound than the entitlement promises and loose in
// the expensive direction.
func TestEmulatorFormationUsageCountsPerEnterprise(t *testing.T) {
	s, dbPath := newEmulatorStore(t)
	ctx := context.Background()
	mustSpawn(t, s, dbPath, entA, "agent-1")
	mustSpawn(t, s, dbPath, entA, "agent-2")
	mustSpawn(t, s, dbPath, entB, "agent-3")
	since := entitlements.WindowMonth.Since(time.Now())

	if n, _, err := windowSums(ctx, s, entA, since, false); err != nil || n != 0 {
		t.Fatalf("initial units = %d, %v; want 0", n, err)
	}

	for _, f := range []struct {
		ent, scope, id string
		units          int64
	}{
		{entA, "agent-1", "t1", 1},
		{entA, "agent-1", "t2", 3},
		{entA, "agent-2", "t3", 1},
		{entB, "agent-3", "t4", 2},
	} {
		if err := s.RecordFormation(ctx, f.ent, f.scope, "ap-northeast-1", f.id, f.units); err != nil {
			t.Fatalf("record %s: %v", f.id, err)
		}
	}

	// Five units across two scopes for A, and B's formation is not among them.
	if n, _, err := windowSums(ctx, s, entA, since, false); err != nil || n != 5 {
		t.Errorf("enterprise A units = %d, %v; want 5 across both its scopes", n, err)
	}
	if n, _, err := windowSums(ctx, s, entB, since, false); err != nil || n != 2 {
		t.Errorf("enterprise B units = %d, %v; want 2", n, err)
	}
}

// The ceiling sums stored units, counts a row from before units existed as 1 (what
// it counted when the ceiling counted formations), and reads only the window, in
// both statement forms (add-formation-units, design D2).
func TestEmulatorFormationWindowUsageSumsUnits(t *testing.T) {
	s, _ := newEmulatorStore(t)
	ctx := context.Background()
	since := time.Now().Add(-time.Hour)
	insert := func(id string, at time.Time, units any) {
		t.Helper()
		if _, err := s.cp.Apply(ctx, []*spanner.Mutation{spanner.Insert("AgentFormationUsage",
			[]string{"EnterpriseId", "CreatedAt", "FormationId", "ScopeId", "Region", "Units"},
			[]any{entA, at, id, "agent-1", "ap-northeast-1", units})}); err != nil {
			t.Fatalf("insert %s: %v", id, err)
		}
	}
	inside, outside := time.Now().Add(-time.Minute), time.Now().Add(-2*time.Hour)
	insert("legacy-in", inside, spanner.NullInt64{})
	insert("set-in", inside.Add(time.Second), int64(4))
	insert("legacy-out", outside, spanner.NullInt64{})
	insert("set-out", outside.Add(time.Second), int64(9))

	for _, withOutput := range []bool{false, true} {
		n, _, err := windowSums(ctx, s, entA, since, withOutput)
		if err != nil || n != 5 {
			t.Errorf("withOutput=%v: units = %d, %v; want 5 (a legacy row as 1, plus 4, nothing outside the window)", withOutput, n, err)
		}
	}
}

// A token row reads back with its input and output counts as two distinct values,
// whether or not the formation committed, and the control-plane DDL that creates
// the table re-applies cleanly (jennah migrate runs the whole batch every time).
func TestEmulatorFormationTokensRoundTrip(t *testing.T) {
	s, dbPath := newEmulatorStore(t)
	ctx := context.Background()

	op, err := s.admin.UpdateDatabaseDdl(ctx, &databasepb.UpdateDatabaseDdlRequest{Database: dbPath, Statements: ControlPlaneDDL})
	if err == nil {
		err = op.Wait(ctx)
	}
	if err != nil {
		t.Fatalf("re-apply control-plane DDL: %v", err)
	}

	committed := time.Date(2026, 9, 28, 1, 2, 3, 456000000, time.UTC)
	rows := []FormationTokens{
		{EnterpriseID: entA, FormationID: "f-committed", ScopeID: "agent-1", Region: "asia-northeast1",
			Model: "gemini-3.8-flash", CallerKind: CallerKindAPIKey, CallerID: "key-1",
			InputTokens: 1200, OutputTokens: 345, Units: 1, CommittedAt: committed},
		{EnterpriseID: entA, FormationID: "f-failed", ScopeID: "agent-1", Region: "asia-northeast1",
			Model: "gemini-3.8-flash", CallerKind: CallerKindUser, CallerID: "user-1",
			InputTokens: 800, OutputTokens: 17000, Units: 3},
	}
	for _, r := range rows {
		if err := s.RecordFormationTokens(ctx, r); err != nil {
			t.Fatalf("record %s: %v", r.FormationID, err)
		}
		if err := s.RecordFormation(ctx, r.EnterpriseID, r.ScopeID, r.Region, r.FormationID, r.Units); err != nil {
			t.Fatalf("record usage %s: %v", r.FormationID, err)
		}
	}

	// Both rows of one formation carry the same units (add-formation-units, D2).
	for _, want := range rows {
		iter := s.cp.Single().Query(ctx, spanner.Statement{
			SQL: `SELECT u.Units, t.Units FROM AgentFormationUsage u JOIN AgentFormationTokens t
			        ON t.EnterpriseId = u.EnterpriseId AND t.FormationId = u.FormationId
			      WHERE u.EnterpriseId = @e AND u.FormationId = @f`,
			Params: map[string]any{"e": entA, "f": want.FormationID},
		})
		row, err := iter.Next()
		if err != nil {
			iter.Stop()
			t.Fatalf("read units %s: %v", want.FormationID, err)
		}
		var meter, token spanner.NullInt64
		if err := row.Columns(&meter, &token); err != nil {
			iter.Stop()
			t.Fatalf("decode units %s: %v", want.FormationID, err)
		}
		iter.Stop()
		if meter.Int64 != want.Units || token.Int64 != want.Units || !meter.Valid || !token.Valid {
			t.Errorf("%s: meter units %v, token units %v, want both %d", want.FormationID, meter, token, want.Units)
		}
	}

	for _, want := range rows {
		iter := s.cp.Single().Query(ctx, spanner.Statement{
			SQL: `SELECT ScopeId, Region, Model, CallerKind, CallerId, InputTokens, OutputTokens, CommittedAt
			      FROM AgentFormationTokens WHERE EnterpriseId = @e AND FormationId = @f`,
			Params: map[string]any{"e": entA, "f": want.FormationID},
		})
		row, err := iter.Next()
		if err != nil {
			iter.Stop()
			t.Fatalf("read %s: %v", want.FormationID, err)
		}
		var scope, model, kind, caller string
		var region spanner.NullString
		var in, out int64
		var at spanner.NullTime
		if err := row.Columns(&scope, &region, &model, &kind, &caller, &in, &out, &at); err != nil {
			iter.Stop()
			t.Fatalf("decode %s: %v", want.FormationID, err)
		}
		iter.Stop()
		if scope != want.ScopeID || region.StringVal != want.Region || model != want.Model ||
			kind != want.CallerKind || caller != want.CallerID {
			t.Errorf("%s: got scope=%q region=%q model=%q caller=%s/%s", want.FormationID, scope, region.StringVal, model, kind, caller)
		}
		if in != want.InputTokens || out != want.OutputTokens {
			t.Errorf("%s: tokens in=%d out=%d, want in=%d out=%d", want.FormationID, in, out, want.InputTokens, want.OutputTokens)
		}
		if want.CommittedAt.IsZero() {
			if at.Valid {
				t.Errorf("%s: CommittedAt = %v, want NULL for a formation that did not commit", want.FormationID, at.Time)
			}
		} else if !at.Valid || !at.Time.Equal(want.CommittedAt) {
			t.Errorf("%s: CommittedAt = %v, want %v", want.FormationID, at, want.CommittedAt)
		}
	}
}

// usageRow is one AgentFormationTokens row for the usage aggregation tests,
// written at an explicit instant (a commit-timestamp column accepts any past one).
type usageRow struct {
	ent, scope, region, model, kind, caller string
	at                                      time.Time
	in, out                                 int64
}

func writeUsageRows(t *testing.T, s *Store, rows ...usageRow) {
	t.Helper()
	var ms []*spanner.Mutation
	for i, r := range rows {
		var region any
		if r.region != "" {
			region = r.region
		}
		ms = append(ms, spanner.Insert("AgentFormationTokens",
			[]string{"EnterpriseId", "CreatedAt", "FormationId", "ScopeId", "Region", "Model",
				"CallerKind", "CallerId", "InputTokens", "OutputTokens"},
			[]any{r.ent, r.at, fmt.Sprintf("f-%d", i), r.scope, region, r.model, r.kind, r.caller, r.in, r.out}))
	}
	if _, err := s.cp.Apply(context.Background(), ms); err != nil {
		t.Fatalf("write usage rows: %v", err)
	}
}

// The usage aggregation groups by each dimension, narrows by each filter, keys a
// caller as kind:id, reads a NULL region as empty, stays inside one enterprise,
// and refuses rather than truncates past its cap.
func TestEmulatorFormationTokenUsage(t *testing.T) {
	s, _ := newEmulatorStore(t)
	ctx := context.Background()
	d1 := time.Date(2026, 9, 1, 3, 0, 0, 0, time.UTC)
	d2 := time.Date(2026, 9, 2, 3, 0, 0, 0, time.UTC)
	writeUsageRows(t, s,
		usageRow{entA, "s1", "ap-northeast-1", "m1", CallerKindUser, "u1", d1, 100, 10},
		usageRow{entA, "s1", "ap-northeast-1", "m2", CallerKindAPIKey, "k1", d1, 200, 20},
		usageRow{entA, "s2", "", "m1", CallerKindAPIKey, "k1", d2, 300, 30},
		// Another enterprise, same day and dimensions: must never be counted.
		usageRow{entB, "s1", "ap-northeast-1", "m1", CallerKindUser, "u1", d1, 9999, 9999},
	)
	base := TokenUsageQuery{
		Start: time.Date(2026, 9, 1, 0, 0, 0, 0, time.UTC), End: time.Date(2026, 9, 3, 0, 0, 0, 0, time.UTC),
		TimeZone: "UTC", RowCap: 100,
	}
	type key struct {
		day, k string
	}
	run := func(t *testing.T, q TokenUsageQuery) map[key][3]int64 {
		t.Helper()
		rows, err := s.FormationTokenUsage(ctx, entA, q)
		if err != nil {
			t.Fatalf("FormationTokenUsage: %v", err)
		}
		out := map[key][3]int64{}
		for _, r := range rows {
			out[key{r.Day.String(), r.Key}] = [3]int64{r.Formations, r.InputTokens, r.OutputTokens}
		}
		return out
	}
	with := func(f func(*TokenUsageQuery)) TokenUsageQuery {
		q := base
		f(&q)
		return q
	}

	cases := []struct {
		name string
		q    TokenUsageQuery
		want map[key][3]int64
	}{
		{"no dimension", base, map[key][3]int64{
			{"2026-09-01", ""}: {2, 300, 30}, {"2026-09-02", ""}: {1, 300, 30}}},
		{"by scope", with(func(q *TokenUsageQuery) { q.GroupBy = TokenUsageByScope }), map[key][3]int64{
			{"2026-09-01", "s1"}: {2, 300, 30}, {"2026-09-02", "s2"}: {1, 300, 30}}},
		{"by caller", with(func(q *TokenUsageQuery) { q.GroupBy = TokenUsageByCaller }), map[key][3]int64{
			{"2026-09-01", "user:u1"}: {1, 100, 10}, {"2026-09-01", "api_key:k1"}: {1, 200, 20},
			{"2026-09-02", "api_key:k1"}: {1, 300, 30}}},
		{"by model", with(func(q *TokenUsageQuery) { q.GroupBy = TokenUsageByModel }), map[key][3]int64{
			{"2026-09-01", "m1"}: {1, 100, 10}, {"2026-09-01", "m2"}: {1, 200, 20}, {"2026-09-02", "m1"}: {1, 300, 30}}},
		{"by region, NULL is empty", with(func(q *TokenUsageQuery) { q.GroupBy = TokenUsageByRegion }), map[key][3]int64{
			{"2026-09-01", "ap-northeast-1"}: {2, 300, 30}, {"2026-09-02", ""}: {1, 300, 30}}},
		{"scope filter", with(func(q *TokenUsageQuery) { q.Scope = "s2" }), map[key][3]int64{
			{"2026-09-02", ""}: {1, 300, 30}}},
		{"caller filter", with(func(q *TokenUsageQuery) { q.CallerKind, q.CallerID = CallerKindAPIKey, "k1" }), map[key][3]int64{
			{"2026-09-01", ""}: {1, 200, 20}, {"2026-09-02", ""}: {1, 300, 30}}},
		{"caller filter needs both halves", with(func(q *TokenUsageQuery) { q.CallerKind, q.CallerID = CallerKindUser, "k1" }), map[key][3]int64{}},
		{"model filter", with(func(q *TokenUsageQuery) { q.Model = "m2" }), map[key][3]int64{
			{"2026-09-01", ""}: {1, 200, 20}}},
		{"region filter excludes a NULL region", with(func(q *TokenUsageQuery) { q.GroupBy = TokenUsageByScope; q.Region = "ap-northeast-1" }), map[key][3]int64{
			{"2026-09-01", "s1"}: {2, 300, 30}}},
		{"half-open end", with(func(q *TokenUsageQuery) { q.End = d2 }), map[key][3]int64{
			{"2026-09-01", ""}: {2, 300, 30}}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := run(t, c.q)
			if len(got) != len(c.want) {
				t.Fatalf("got %v, want %v", got, c.want)
			}
			for k, v := range c.want {
				if got[k] != v {
					t.Errorf("%v = %v, want %v (all: %v)", k, got[k], v, got)
				}
			}
		})
	}

	t.Run("over the cap is refused", func(t *testing.T) {
		q := with(func(q *TokenUsageQuery) { q.GroupBy = TokenUsageByCaller; q.RowCap = 2 })
		if _, err := s.FormationTokenUsage(ctx, entA, q); !errors.Is(err, ErrTokenUsageTooLarge) {
			t.Fatalf("3 rows under a cap of 2 = %v, want ErrTokenUsageTooLarge", err)
		}
		q.RowCap = 3
		if _, err := s.FormationTokenUsage(ctx, entA, q); err != nil {
			t.Fatalf("3 rows under a cap of 3 = %v, want success", err)
		}
	})
}

// One statement returns both the formation units and the output sum for one
// enterprise's window: output from every token row, committed or not, nothing from
// another enterprise, and no sum when it is not asked for (add-free-cost-bounds).
func TestEmulatorFormationWindowUsage(t *testing.T) {
	s, _ := newEmulatorStore(t)
	ctx := context.Background()
	since := entitlements.WindowDay.Since(time.Now())
	if n, out, err := windowSums(ctx, s, entA, since, true); err != nil || n != 0 || out != 0 {
		t.Fatalf("empty = %d, %d, %v; want 0, 0", n, out, err)
	}
	for _, r := range []FormationTokens{
		{EnterpriseID: entA, FormationID: "o1", ScopeID: "agent-1", Model: "m", CallerKind: CallerKindUser, CallerID: "u",
			InputTokens: 2700, OutputTokens: 1700, Units: 1, CommittedAt: time.Now()},
		{EnterpriseID: entA, FormationID: "o2", ScopeID: "agent-1", Model: "m", CallerKind: CallerKindUser, CallerID: "u",
			InputTokens: 2400, OutputTokens: 20000, Units: 3}, // stored nothing: still counts
		{EnterpriseID: entB, FormationID: "o3", ScopeID: "agent-3", Model: "m", CallerKind: CallerKindUser, CallerID: "u",
			InputTokens: 100, OutputTokens: 999, Units: 1},
	} {
		if err := s.RecordFormationTokens(ctx, r); err != nil {
			t.Fatalf("record %s: %v", r.FormationID, err)
		}
		if err := s.RecordFormation(ctx, r.EnterpriseID, r.ScopeID, "ap-northeast-1", r.FormationID, r.Units); err != nil {
			t.Fatalf("record usage %s: %v", r.FormationID, err)
		}
	}
	if n, out, err := windowSums(ctx, s, entA, since, true); err != nil || n != 4 || out != 21700 {
		t.Fatalf("enterprise A = %d units, %d output, %v; want 4, 21700", n, out, err)
	}
	if n, out, err := windowSums(ctx, s, entA, since, false); err != nil || n != 4 || out != 0 {
		t.Fatalf("without output = %d, %d, %v; want 4, 0", n, out, err)
	}
	if n, out, err := windowSums(ctx, s, entA, time.Now().Add(time.Hour), true); err != nil || n != 0 || out != 0 {
		t.Fatalf("after the rows = %d, %d, %v; want 0, 0", n, out, err)
	}
}

// Units in a usage bucket are summed per formation, not computed from the bucket's
// summed tokens (add-formation-units, "Units are summed per formation").
func TestEmulatorFormationTokenUsageSumsUnitsPerFormation(t *testing.T) {
	s, _ := newEmulatorStore(t)
	ctx := context.Background()
	for _, id := range []string{"u1", "u2", "u3"} {
		if err := s.RecordFormationTokens(ctx, FormationTokens{EnterpriseID: entA, FormationID: id, ScopeID: "s1",
			Model: "m", CallerKind: CallerKindUser, CallerID: "u", InputTokens: 2000, OutputTokens: 1000, Units: 1}); err != nil {
			t.Fatalf("record %s: %v", id, err)
		}
	}
	rows, err := s.FormationTokenUsage(ctx, entA, TokenUsageQuery{
		Start: time.Now().Add(-time.Hour), End: time.Now().Add(time.Minute), TimeZone: "UTC", RowCap: 10,
	})
	if err != nil {
		t.Fatalf("FormationTokenUsage: %v", err)
	}
	if len(rows) != 1 || rows[0].Formations != 3 || rows[0].OutputTokens != 3000 || rows[0].Units != 3 {
		t.Fatalf("buckets = %+v, want one bucket of 3 formations, 3000 output, 3 units (not 1)", rows)
	}
}

// windowSums is FormationWindowUsage reduced to its two sums, for the tests that
// predate the overage fields and check only the counts.
func windowSums(ctx context.Context, s *Store, ent string, since time.Time, withOutput bool) (units, output int64, err error) {
	w, err := s.FormationWindowUsage(ctx, ent, since, withOutput, nil)
	return w.Units, w.Output, err
}

// The window read also answers the two overage questions (add-marketplace-
// overage-metering, design D1, task 4.2): the stored multiple, and whether the
// enterprise holds an ACTIVE subscription on a consumption product. Only `active`
// counts: a subscription awaiting verification or cancelled is not billable, and
// neither is one on a product with no consumption dimension.
func TestEmulatorFormationWindowOverageStanding(t *testing.T) {
	s, _ := newEmulatorStore(t)
	ctx := context.Background()
	const consumption, entitlementOnly = "prod-consumption", "prod-contracts"
	products := []string{consumption}

	ent := func(name string, halves any) string {
		t.Helper()
		id := name + "-" + uuid.NewString()
		if _, err := s.cp.Apply(ctx, []*spanner.Mutation{spanner.InsertMap("Enterprises", map[string]any{
			"EnterpriseId": id, "RootUserId": "u", "CreatedAt": spanner.CommitTimestamp,
			"OverageMultipleHalves": halves,
		})}); err != nil {
			t.Fatalf("insert enterprise %s: %v", name, err)
		}
		return id
	}
	sub := func(entID, product, state string) {
		t.Helper()
		if _, err := s.cp.Apply(ctx, []*spanner.Mutation{spanner.InsertMap("BillingSubscriptions", map[string]any{
			"Source": "aws-marketplace", "SubscriptionId": "arn:" + uuid.NewString(),
			"ProductRef": product, "EnterpriseId": entID, "State": state,
			"CreatedAt": spanner.CommitTimestamp,
		})}); err != nil {
			t.Fatalf("insert subscription: %v", err)
		}
	}

	none := ent("none", spanner.NullInt64{})
	active := ent("active", spanner.NullInt64{})
	sub(active, consumption, "active")
	contracts := ent("contracts", spanner.NullInt64{})
	sub(contracts, entitlementOnly, "active")
	pending := ent("pending", spanner.NullInt64{})
	sub(pending, consumption, "pending_verification")
	cancelled := ent("cancelled", spanner.NullInt64{})
	sub(cancelled, consumption, "cancelled")
	set := ent("set", int64(6))
	sub(set, consumption, "active")

	since := entitlements.WindowMonth.Since(time.Now())
	for _, c := range []struct {
		name     string
		ent      string
		billable bool
		halves   int64 // with a default of 4
	}{
		{"no subscription", none, false, 4},
		{"active on the consumption product", active, true, 4},
		{"active on the entitlement-only product", contracts, false, 4},
		{"consumption, pending verification", pending, false, 4},
		{"consumption, cancelled", cancelled, false, 4},
		{"a set multiple of 3x", set, true, 6},
	} {
		for _, withOutput := range []bool{false, true} {
			w, err := s.FormationWindowUsage(ctx, c.ent, since, withOutput, products)
			if err != nil {
				t.Fatalf("%s (withOutput=%v): %v", c.name, withOutput, err)
			}
			if w.Billable != c.billable || w.MultipleHalves(4) != c.halves {
				t.Errorf("%s (withOutput=%v): billable=%v halves=%d, want %v %d",
					c.name, withOutput, w.Billable, w.MultipleHalves(4), c.billable, c.halves)
			}
		}
	}

	// No consumption products configured makes nobody billable, even an enterprise
	// with an active subscription.
	if w, err := s.FormationWindowUsage(ctx, active, since, false, nil); err != nil || w.Billable {
		t.Errorf("no consumption products: billable=%v, %v; want false", w.Billable, err)
	}
	// An enterprise with no row at all reads as no multiple set, not an error.
	if w, err := s.FormationWindowUsage(ctx, "missing-"+uuid.NewString(), since, false, products); err != nil || w.OverageMultipleSet || w.Billable {
		t.Errorf("unknown enterprise: %+v, %v; want nothing set and not billable", w, err)
	}
}

// The per-hour read counts [h, h+1): a row committed at exactly h+1 belongs to the
// next hour and never to both (add-marketplace-overage-metering, task 5.1). The
// same statement serves the month-to-date fallback.
func TestEmulatorFormationUnitsBetween(t *testing.T) {
	s, _ := newEmulatorStore(t)
	ctx := context.Background()
	h := time.Now().UTC().Truncate(time.Hour).Add(-3 * time.Hour)
	insert := func(ent, id string, at time.Time, units any) {
		t.Helper()
		if _, err := s.cp.Apply(ctx, []*spanner.Mutation{spanner.Insert("AgentFormationUsage",
			[]string{"EnterpriseId", "CreatedAt", "FormationId", "ScopeId", "Region", "Units"},
			[]any{ent, at, id, "agent-1", "ap-northeast-1", units})}); err != nil {
			t.Fatalf("insert %s: %v", id, err)
		}
	}
	insert(entA, "at-h", h, int64(2))
	insert(entA, "mid", h.Add(30*time.Minute), spanner.NullInt64{}) // legacy row: 1
	insert(entA, "at-h1", h.Add(time.Hour), int64(5))
	insert(entA, "before", h.Add(-time.Microsecond), int64(7))
	insert(entB, "other-ent", h, int64(100)) // another enterprise's hour is never counted

	for _, c := range []struct {
		name     string
		from, to time.Time
		want     int64
	}{
		{"the hour [h, h+1)", h, h.Add(time.Hour), 3},
		{"the next hour, which owns the row at exactly h+1", h.Add(time.Hour), h.Add(2 * time.Hour), 5},
		{"to date before h", h.Add(-24 * time.Hour), h, 7},
	} {
		got, err := s.FormationUnitsBetween(ctx, entA, c.from, c.to)
		if err != nil || got != c.want {
			t.Errorf("%s: %d, %v; want %d", c.name, got, err, c.want)
		}
	}
}

// TestEmulatorBYOFormationIsVisibleButNotCounted pins design D9: a formation on the
// enterprise's own model is metered once, with 0 units and Byo set, and leaves the
// ceiling's units, the output budget's sum and the overage reporter's units exactly
// where the platform-model formations put them, while its token record is still
// readable under its provider-qualified model.
func TestEmulatorBYOFormationIsVisibleButNotCounted(t *testing.T) {
	s, _ := newEmulatorStore(t)
	ctx := context.Background()
	start := time.Now().Add(-time.Minute)

	platform := FormationTokens{EnterpriseID: entA, FormationID: "p1", ScopeID: "agent-1", Model: "gemini-3.8-flash",
		CallerKind: CallerKindUser, CallerID: "u", InputTokens: 2700, OutputTokens: 9000, Units: 2, CommittedAt: time.Now()}
	if err := s.RecordFormationTokens(ctx, platform); err != nil {
		t.Fatal(err)
	}
	if err := s.RecordFormation(ctx, entA, "agent-1", "ap-northeast-1", "p1", 2); err != nil {
		t.Fatal(err)
	}
	// A large BYO formation: 9 units' worth of tokens on the platform's model.
	byo := FormationTokens{EnterpriseID: entA, FormationID: "b1", ScopeID: "agent-1",
		Model: "bedrock:ap-southeast-5/global.anthropic.claude-sonnet-5-5", CallerKind: CallerKindUser, CallerID: "u",
		InputTokens: 16552, OutputTokens: 70000, Units: 0, Byo: true}
	if err := s.RecordFormationTokens(ctx, byo); err != nil {
		t.Fatal(err)
	}
	if err := s.RecordBYOFormation(ctx, entA, "agent-1", "ap-northeast-1", "b1"); err != nil {
		t.Fatal(err)
	}

	since := entitlements.WindowMonth.Since(time.Now())
	if n, out, err := windowSums(ctx, s, entA, since, true); err != nil || n != 2 || out != 9000 {
		t.Fatalf("window = %d units, %d output, %v; want the platform formation's 2 and 9000 only", n, out, err)
	}
	if u, err := s.FormationUnitsBetween(ctx, entA, start, time.Now().Add(time.Minute)); err != nil || u != 2 {
		t.Fatalf("overage units = %d, %v; want 2", u, err)
	}
	if n, err := s.BYOFormationsSince(ctx, entA, since); err != nil || n != 1 {
		t.Fatalf("BYO formations = %d, %v; want 1", n, err)
	}

	rows, err := s.FormationTokenUsage(ctx, entA, TokenUsageQuery{
		Start: start, End: time.Now().Add(time.Minute), TimeZone: "UTC", GroupBy: TokenUsageByModel, RowCap: 10,
	})
	if err != nil {
		t.Fatal(err)
	}
	byModel := map[string]TokenUsageRow{}
	for _, r := range rows {
		byModel[r.Key] = r
	}
	if r, ok := byModel[byo.Model]; !ok || r.OutputTokens != 70000 || r.Units != 0 {
		t.Errorf("BYO bucket = %+v (present %v), want 70000 output and 0 units", r, ok)
	}
	if r := byModel[platform.Model]; r.Units != 2 {
		t.Errorf("platform bucket = %+v", r)
	}
}
