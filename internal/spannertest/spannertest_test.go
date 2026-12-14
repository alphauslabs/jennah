package spannertest

import (
	"context"
	"fmt"
	"os"
	"slices"
	"sync"
	"testing"
	"time"

	database "cloud.google.com/go/spanner/admin/database/apiv1"
	"cloud.google.com/go/spanner/admin/database/apiv1/databasepb"
)

// clean forgets dbs now and when t ends. The record is package-wide and
// outlives a test, so with -count=2 a second run would otherwise start with
// the first run's marks.
func clean(t *testing.T, dbs ...string) {
	t.Helper()
	forget := func() {
		for _, db := range dbs {
			Forget(db)
		}
	}
	forget()
	t.Cleanup(forget)
}

func TestPendingFiltersAndKeepsOrder(t *testing.T) {
	db := "projects/p/instances/i/databases/pending"
	clean(t, db)
	Mark(db, "B")
	got := Pending(db, []string{"A", "B", "C"})
	if !slices.Equal(got, []string{"A", "C"}) {
		t.Fatalf("Pending = %q, want [A C]", got)
	}
	Mark(db, "A", "C")
	if got := Pending(db, []string{"A", "B", "C"}); len(got) != 0 {
		t.Fatalf("Pending after marking all = %q, want none", got)
	}
}

func TestMarksArePerDatabase(t *testing.T) {
	a := "projects/p/instances/i/databases/per_a"
	b := "projects/p/instances/i/databases/per_b"
	clean(t, a, b)
	Mark(a, "S")
	if got := Pending(b, []string{"S"}); !slices.Equal(got, []string{"S"}) {
		t.Fatalf("Pending on another database = %q, want [S]", got)
	}
}

func TestForgetClearsOnlyThatDatabase(t *testing.T) {
	db := "projects/p/instances/i/databases/forget"
	longer := db + "_b" // shares db's name as a prefix
	clean(t, db, longer)
	Mark(db, "S", "T")
	Mark(longer, "S")
	Forget(db)
	if got := Pending(db, []string{"S", "T"}); !slices.Equal(got, []string{"S", "T"}) {
		t.Fatalf("Pending after Forget = %q, want [S T]", got)
	}
	if got := Pending(longer, []string{"S"}); len(got) != 0 {
		t.Fatalf("Forget cleared %s too: Pending = %q", longer, got)
	}
}

func TestConcurrentMarkAndPending(t *testing.T) {
	db := "projects/p/instances/i/databases/concurrent"
	clean(t, db, db+"_other")
	stmts := make([]string, 50)
	for i := range stmts {
		stmts[i] = fmt.Sprintf("S%d", i)
	}
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for _, s := range stmts {
				Pending(db, stmts)
				Mark(db, s)
				Forget(db + "_other")
			}
		}()
	}
	wg.Wait()
	if got := Pending(db, stmts); len(got) != 0 {
		t.Fatalf("Pending = %q, want none", got)
	}
}

// TestEmulatorApplyDDL checks ApplyDDL against the emulator on a database it
// creates and drops. The tables are created without IF NOT EXISTS, so sending a
// statement a second time fails: a later call succeeding proves it was not sent.
//
//	SPANNER_EMULATOR_HOST=localhost:9010 go test ./internal/spannertest/ -run TestEmulator -v
func TestEmulatorApplyDDL(t *testing.T) {
	if os.Getenv("SPANNER_EMULATOR_HOST") == "" {
		t.Skip("SPANNER_EMULATOR_HOST not set")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	admin, err := database.NewDatabaseAdminClient(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer admin.Close()

	parent := "projects/test-project/instances/test-instance"
	db := parent + "/databases/spannertest_db"
	_ = admin.DropDatabase(ctx, &databasepb.DropDatabaseRequest{Database: db})
	cop, err := admin.CreateDatabase(ctx, &databasepb.CreateDatabaseRequest{
		Parent: parent, CreateStatement: "CREATE DATABASE `spannertest_db`",
	})
	if err == nil {
		_, err = cop.Wait(ctx)
	}
	if err != nil {
		t.Fatalf("create database: %v", err)
	}
	t.Cleanup(func() {
		_ = admin.DropDatabase(context.Background(), &databasepb.DropDatabaseRequest{Database: db})
		Forget(db)
	})

	a := "CREATE TABLE A (Id STRING(36) NOT NULL) PRIMARY KEY (Id)"
	b := "CREATE TABLE B (Id STRING(36) NOT NULL) PRIMARY KEY (Id)"
	bad := "CREATE INDEX MissingIdx ON NoSuchTable (Id)"

	if err := ApplyDDL(ctx, admin, db, []string{a}); err != nil {
		t.Fatalf("first apply: %v", err)
	}
	if err := ApplyDDL(ctx, admin, db, []string{a}); err != nil {
		t.Fatalf("second apply sent the statement again: %v", err)
	}
	if err := ApplyDDL(ctx, admin, db, []string{a, b}); err != nil {
		t.Fatalf("apply with one more statement: %v", err)
	}
	if err := ApplyDDL(ctx, admin, db, []string{a, b, bad}); err == nil {
		t.Fatal("applying a bad statement returned no error")
	}
	if got := Pending(db, []string{a, b, bad}); !slices.Equal(got, []string{bad}) {
		t.Fatalf("Pending after a failed apply = %q, want only the bad statement", got)
	}

	// The premise: sending A directly again does fail.
	op, err := admin.UpdateDatabaseDdl(ctx, &databasepb.UpdateDatabaseDdlRequest{Database: db, Statements: []string{a}})
	if err == nil {
		err = op.Wait(ctx)
	}
	if err == nil {
		t.Fatal("re-sending CREATE TABLE A succeeded, so this test can't tell whether ApplyDDL re-sent it")
	}

	ddl, err := admin.GetDatabaseDdl(ctx, &databasepb.GetDatabaseDdlRequest{Database: db})
	if err != nil {
		t.Fatal(err)
	}
	if n := len(ddl.Statements); n != 2 {
		t.Fatalf("database has %d statements, want 2 (A and B): %q", n, ddl.Statements)
	}
}
