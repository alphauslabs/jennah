package lifecycle

import (
	"context"
	"errors"
	"os"
	"testing"
	"time"

	"cloud.google.com/go/spanner"
	database "cloud.google.com/go/spanner/admin/database/apiv1"
	databasepb "cloud.google.com/go/spanner/admin/database/apiv1/databasepb"
)

// Emulator-backed tests for the lifecycle-intent journal.
//
// These answer what the static guard cannot: whether ControlPlaneDDL is valid DDL
// (including the (Scope, Deadline) index), whether the commit-timestamp columns
// accept what the mutations write, and whether Claim's compare-and-set actually
// refuses a second claimant rather than merely intending to.
//
// Run with a Docker emulator:
//
//	docker run -d --rm -p 9010:9010 -p 9020:9020 gcr.io/cloud-spanner-emulator/emulator
//	curl -s -X POST http://localhost:9020/v1/projects/test-project/instances \
//	  -H 'Content-Type: application/json' \
//	  -d '{"instanceId":"test-instance","instance":{"config":"emulator-config","displayName":"t","nodeCount":1}}'
//	SPANNER_EMULATOR_HOST=localhost:9010 go test ./internal/lifecycle/
const (
	emuProject  = "test-project"
	emuInstance = "test-instance"
)

func newEmuStore(t *testing.T) *Store {
	t.Helper()
	if os.Getenv("SPANNER_EMULATOR_HOST") == "" {
		t.Skip("SPANNER_EMULATOR_HOST not set; skipping lifecycle emulator test")
	}
	ctx := context.Background()
	dac, err := database.NewDatabaseAdminClient(ctx)
	if err != nil {
		t.Fatalf("db admin client: %v", err)
	}
	t.Cleanup(func() { dac.Close() })

	parent := "projects/" + emuProject + "/instances/" + emuInstance
	dbPath := parent + "/databases/lifecycle_db"
	_ = dac.DropDatabase(ctx, &databasepb.DropDatabaseRequest{Database: dbPath})
	op, err := dac.CreateDatabase(ctx, &databasepb.CreateDatabaseRequest{
		Parent:          parent,
		CreateStatement: "CREATE DATABASE lifecycle_db",
		// The real DDL, verbatim — the point is to prove THIS is valid, not a
		// hand-copied approximation that could drift from it.
		ExtraStatements: ControlPlaneDDL,
	})
	if err != nil {
		t.Fatalf("create database: %v", err)
	}
	if _, err := op.Wait(ctx); err != nil {
		t.Fatalf("create database wait: %v", err)
	}
	sc, err := spanner.NewClient(ctx, dbPath)
	if err != nil {
		t.Fatalf("spanner client: %v", err)
	}
	t.Cleanup(sc.Close)
	return New(sc)
}

// TestEmulatorMigrateIsIdempotent covers task 2.5: applying ControlPlaneDDL to a
// database that already has it must be a no-op rather than an error, because
// `jennah migrate` is run repeatedly against live databases.
func TestEmulatorMigrateIsIdempotent(t *testing.T) {
	s := newEmuStore(t)
	ctx := context.Background()
	dac, err := database.NewDatabaseAdminClient(ctx)
	if err != nil {
		t.Fatalf("db admin client: %v", err)
	}
	defer dac.Close()

	// Re-apply the same DDL to the database newEmuStore already created it on.
	op, err := dac.UpdateDatabaseDdl(ctx, &databasepb.UpdateDatabaseDdlRequest{
		Database:   s.sc.DatabaseName(),
		Statements: ControlPlaneDDL,
	})
	if err != nil {
		t.Fatalf("re-apply DDL: %v", err)
	}
	if err := op.Wait(ctx); err != nil {
		t.Fatalf("re-apply DDL wait: %v", err)
	}

	// And the table still works afterwards, so "idempotent" means the schema is
	// intact rather than merely that the call did not error.
	if err := record(ctx, s, "ent1", SubjectDataset, "ds1", OpDelete, "db-a", time.Now()); err != nil {
		t.Fatalf("record after re-apply: %v", err)
	}
	if _, err := s.Get(ctx, "ent1", SubjectDataset, "ds1"); err != nil {
		t.Fatalf("get after re-apply: %v", err)
	}
}

func TestEmulatorRecordGetResolve(t *testing.T) {
	s := newEmuStore(t)
	ctx := context.Background()
	deadline := time.Now().Add(5 * time.Minute).UTC().Truncate(time.Microsecond)

	if err := record(ctx, s, "ent1", SubjectDataset, "ds1", OpDelete, "db-a", deadline); err != nil {
		t.Fatalf("record: %v", err)
	}
	in, err := s.Get(ctx, "ent1", SubjectDataset, "ds1")
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if in.Enterprise != "ent1" || in.Kind != SubjectDataset || in.Key != "ds1" || in.Operation != OpDelete {
		t.Errorf("round-trip mismatch: %+v", in)
	}
	if in.Scope != "db-a" {
		t.Errorf("Scope = %q, want db-a", in.Scope)
	}
	if in.State != StatePending {
		t.Errorf("State = %q, want %q", in.State, StatePending)
	}
	if !in.Deadline.Equal(deadline) {
		t.Errorf("Deadline = %v, want %v", in.Deadline, deadline)
	}
	if in.Attempts != 0 {
		t.Errorf("Attempts = %d, want 0", in.Attempts)
	}
	if in.CreatedAt.IsZero() {
		t.Error("CreatedAt is zero; the commit-timestamp column did not populate")
	}

	// Resolve, then resolve again. The second is the one that matters: a teardown
	// finished by the handler and then swept, or swept twice, must not fail.
	if _, err := s.sc.Apply(ctx, []*spanner.Mutation{ResolveMutation("ent1", SubjectDataset, "ds1")}); err != nil {
		t.Fatalf("resolve: %v", err)
	}
	if _, err := s.sc.Apply(ctx, []*spanner.Mutation{ResolveMutation("ent1", SubjectDataset, "ds1")}); err != nil {
		t.Fatalf("resolve twice: %v", err)
	}
	if _, err := s.Get(ctx, "ent1", SubjectDataset, "ds1"); !errors.Is(err, ErrNoIntent) {
		t.Errorf("after resolve, Get error = %v, want ErrNoIntent", err)
	}
}

// TestEmulatorRecordCommitsWithTheCallersWrite is the D3 property: the intent is
// written by a mutation the CALLER commits, so it lands in the same transaction as
// the directory write that begins the transition. If either mutation is rejected the
// whole commit fails and neither is applied — which is what closes the window where a
// transition has started and nothing records it.
func TestEmulatorRecordCommitsWithTheCallersWrite(t *testing.T) {
	s := newEmuStore(t)
	ctx := context.Background()

	// Two intents in ONE commit stands in for "intent + directory row in one commit":
	// this test database has no DatasetDirectory, but the property under test is that
	// RecordMutation composes into a caller's mutation set rather than applying itself.
	_, err := s.sc.Apply(ctx, []*spanner.Mutation{
		RecordMutation("ent1", SubjectDataset, "ds1", OpDelete, "db-a", time.Now()),
		RecordMutation("ent1", SubjectSchema, "ds1/orders", OpDeclare, "db-a", time.Now()),
	})
	if err != nil {
		t.Fatalf("apply both: %v", err)
	}
	for _, want := range []struct{ kind, key string }{
		{SubjectDataset, "ds1"},
		{SubjectSchema, "ds1/orders"},
	} {
		if _, err := s.Get(ctx, "ent1", want.kind, want.key); err != nil {
			t.Errorf("Get(%s,%s): %v", want.kind, want.key, err)
		}
	}
}

func TestEmulatorOverdueInScope(t *testing.T) {
	s := newEmuStore(t)
	ctx := context.Background()
	now := time.Now()

	muts := []*spanner.Mutation{
		// Overdue in db-a, two of them, out of deadline order on purpose.
		RecordMutation("ent1", SubjectDataset, "late2", OpDelete, "db-a", now.Add(-time.Minute)),
		RecordMutation("ent1", SubjectDataset, "late1", OpDelete, "db-a", now.Add(-time.Hour)),
		// Not yet due in db-a.
		RecordMutation("ent1", SubjectDataset, "soon", OpDelete, "db-a", now.Add(time.Hour)),
		// Overdue but in ANOTHER scope.
		RecordMutation("ent1", SubjectDataset, "elsewhere", OpDelete, "db-b", now.Add(-time.Hour)),
		// Overdue in db-a but owned by ANOTHER enterprise. A sweep is scoped to a
		// database, not a tenant, so this one MUST come back — it is the cross-tenant
		// property the operator path depends on, and an accidental enterprise clamp
		// on this read would silently hide another tenant's stuck teardown.
		RecordMutation("ent2", SubjectDataset, "late3", OpDelete, "db-a", now.Add(-2*time.Hour)),
	}
	if _, err := s.sc.Apply(ctx, muts); err != nil {
		t.Fatalf("seed: %v", err)
	}

	got, err := s.OverdueInScope(ctx, "db-a", now, 100)
	if err != nil {
		t.Fatalf("OverdueInScope: %v", err)
	}
	if len(got) != 3 {
		t.Fatalf("got %d overdue, want 3: %+v", len(got), got)
	}
	// Oldest deadline first, so an operator sees the longest-stuck work at the top.
	if got[0].Key != "late3" || got[1].Key != "late1" || got[2].Key != "late2" {
		t.Errorf("order = %q,%q,%q; want late3,late1,late2 (oldest deadline first)", got[0].Key, got[1].Key, got[2].Key)
	}
	// And the sweep genuinely spans tenants within the scope.
	if got[0].Enterprise != "ent2" {
		t.Errorf("cross-tenant sweep lost ent2's intent: %+v", got)
	}
	for _, in := range got {
		if in.Scope != "db-a" {
			t.Errorf("scope leaked: %+v", in)
		}
		if !in.Overdue(now) {
			t.Errorf("returned an intent that is not overdue: %+v", in)
		}
	}

	// The within-deadline intent is left alone — the sweep must not touch work that
	// is legitimately in progress.
	for _, in := range got {
		if in.Key == "soon" {
			t.Error("returned an intent still within its deadline")
		}
	}

	// And the other scope is genuinely reachable, so the absence above is a scope
	// filter rather than the seed having failed.
	other, err := s.OverdueInScope(ctx, "db-b", now, 100)
	if err != nil {
		t.Fatalf("OverdueInScope(db-b): %v", err)
	}
	if len(other) != 1 || other[0].Key != "elsewhere" {
		t.Errorf("db-b overdue = %+v, want just elsewhere", other)
	}
}

func TestEmulatorClaimIsExclusive(t *testing.T) {
	s := newEmuStore(t)
	ctx := context.Background()
	if err := record(ctx, s, "ent1", SubjectDataset, "ds1", OpDelete, "db-a", time.Now().Add(-time.Hour)); err != nil {
		t.Fatalf("record: %v", err)
	}

	ok, err := s.Claim(ctx, "ent1", SubjectDataset, "ds1", StateCompleting)
	if err != nil {
		t.Fatalf("first claim: %v", err)
	}
	if !ok {
		t.Fatal("first claim was refused")
	}

	// The second sweep must be told no, not silently overwrite the first's claim.
	ok, err = s.Claim(ctx, "ent1", SubjectDataset, "ds1", StateCompleting)
	if err != nil {
		t.Fatalf("second claim: %v", err)
	}
	if ok {
		t.Error("second claim was granted; two sweeps would drive one intent at once")
	}

	in, err := s.Get(ctx, "ent1", SubjectDataset, "ds1")
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if in.State != StateCompleting {
		t.Errorf("State = %q, want %q", in.State, StateCompleting)
	}
	if in.Attempts != 1 {
		t.Errorf("Attempts = %d, want 1 (the refused claim must not bump it)", in.Attempts)
	}

	// Release puts it back for the next sweep and records why, without moving the
	// deadline — a repeatedly-failing intent must not drift out of every report.
	before := in.Deadline
	if err := s.Release(ctx, "ent1", SubjectDataset, "ds1", "drop failed: boom"); err != nil {
		t.Fatalf("release: %v", err)
	}
	in, err = s.Get(ctx, "ent1", SubjectDataset, "ds1")
	if err != nil {
		t.Fatalf("get after release: %v", err)
	}
	if in.State != StatePending {
		t.Errorf("State after release = %q, want %q", in.State, StatePending)
	}
	if in.LastError != "drop failed: boom" {
		t.Errorf("LastError = %q", in.LastError)
	}
	if !in.Deadline.Equal(before) {
		t.Errorf("Release moved the deadline from %v to %v", before, in.Deadline)
	}

	// Reclaimable, and the attempt count accumulates across attempts.
	ok, err = s.Claim(ctx, "ent1", SubjectDataset, "ds1", StateCompleting)
	if err != nil || !ok {
		t.Fatalf("reclaim after release: ok=%v err=%v", ok, err)
	}
	in, _ = s.Get(ctx, "ent1", SubjectDataset, "ds1")
	if in.Attempts != 2 {
		t.Errorf("Attempts = %d, want 2", in.Attempts)
	}
}

func TestEmulatorClaimAbsentAndReleaseAbsent(t *testing.T) {
	s := newEmuStore(t)
	ctx := context.Background()

	// Claiming an intent that was resolved underneath the sweep is "no", not an error:
	// the transition finished, which is the outcome the sweep wanted.
	ok, err := s.Claim(ctx, "ent1", SubjectDataset, "gone", StateCompleting)
	if err != nil {
		t.Fatalf("claim absent: %v", err)
	}
	if ok {
		t.Error("claimed an intent that does not exist")
	}
	// Same for releasing one.
	if err := s.Release(ctx, "ent1", SubjectDataset, "gone", "whatever"); err != nil {
		t.Fatalf("release absent: %v", err)
	}
}

func TestEmulatorClaimRejectsNonDrivingState(t *testing.T) {
	s := newEmuStore(t)
	ctx := context.Background()
	if err := record(ctx, s, "ent1", SubjectDataset, "ds1", OpDelete, "db-a", time.Now()); err != nil {
		t.Fatalf("record: %v", err)
	}
	// Claiming "into PENDING" is not a claim at all; it would look like a claim and
	// leave the intent free for a second sweep.
	if _, err := s.Claim(ctx, "ent1", SubjectDataset, "ds1", StatePending); err == nil {
		t.Error("Claim accepted StatePending as a driving state")
	}
}

// record is the test-side stand-in for a caller committing an intent alongside its
// own write.
func record(ctx context.Context, s *Store, ent, kind, key, op, scope string, deadline time.Time) error {
	_, err := s.sc.Apply(ctx, []*spanner.Mutation{RecordMutation(ent, kind, key, op, scope, deadline)})
	return err
}
