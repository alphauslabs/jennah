package approvals

import (
	"context"
	"os"
	"strings"
	"testing"
	"time"

	database "cloud.google.com/go/spanner/admin/database/apiv1"
	"cloud.google.com/go/spanner/admin/database/apiv1/databasepb"
)

const (
	emuProject  = "test-project"
	emuInstance = "test-instance"
)

func skipIfNoEmulator(t *testing.T) {
	t.Helper()
	if os.Getenv("SPANNER_EMULATOR_HOST") == "" {
		t.Skip("SPANNER_EMULATOR_HOST not set; skipping emulator integration test")
	}
}

// Every statement must be IF NOT EXISTS, which is what makes `jennah migrate`
// re-runnable and lets the DDL be applied ahead of the code. A statement that
// forgets it turns the second migrate of a fleet into a failed one.
func TestDDLIsIdempotentByConstruction(t *testing.T) {
	for _, s := range ControlPlaneDDL {
		if !strings.Contains(s, "IF NOT EXISTS") {
			t.Errorf("statement is not IF NOT EXISTS: %s", firstLine(s))
		}
	}
}

// The two sweep indexes MUST be NULL_FILTERED. This is not a style preference: the
// sweeps scan them on every pass, and an unfiltered index would carry every decided
// approval and every delivered notification forever, so the scan cost would track
// table size rather than outstanding work. Asserting it here keeps a later "simplify
// the DDL" edit from silently reintroducing an unbounded scan.
func TestSweepIndexesAreNullFiltered(t *testing.T) {
	for _, name := range []string{"ApproversPendingDelivery", "ApprovalsPendingExpiry", "ApprovalsByEnterpriseDecided"} {
		s := findStmt(t, name)
		if !strings.Contains(s, "NULL_FILTERED") {
			t.Errorf("sweep index %s is not NULL_FILTERED, so it would scan proportional to table size: %s", name, firstLine(s))
		}
	}
}

// The request-key index is what makes creation idempotent, and UNIQUE is the whole
// mechanism: without it two concurrent creates both commit and the approvers are
// emailed twice.
func TestRequestKeyIndexIsUnique(t *testing.T) {
	s := findStmt(t, "ApprovalsByRequestKey")
	if !strings.Contains(s, "CREATE UNIQUE INDEX") {
		t.Errorf("ApprovalsByRequestKey must be UNIQUE or replayed creates mint a second approval: %s", firstLine(s))
	}
}

// ApprovalTokens is looked up by hash with no tenant in hand, so it must be a root
// table. Interleaving it under Approvals would require knowing the enterprise before
// resolving the token, which is exactly what the presenter cannot supply.
func TestTokenTableIsUninterleaved(t *testing.T) {
	s := findStmt(t, "CREATE TABLE IF NOT EXISTS ApprovalTokens")
	if strings.Contains(s, "INTERLEAVE") {
		t.Errorf("ApprovalTokens must be a root table (a click carries no tenant context): %s", firstLine(s))
	}
	if !strings.Contains(s, "PRIMARY KEY (TokenHash)") {
		t.Errorf("ApprovalTokens must be keyed by TokenHash alone: %s", firstLine(s))
	}
}

// Applies the schema to a fresh emulator database twice. The first pass proves the
// DDL is valid Spanner — interleave parents declared before children, index targets
// that exist, column types the server accepts. The second proves re-running
// `jennah migrate` is a no-op rather than an error, which is the property the
// rollout depends on when the DDL is applied ahead of the code.
//
//	SPANNER_EMULATOR_HOST=localhost:9010 go test ./internal/approvals/ -run TestEmulator -v
func TestEmulatorDDLAppliesAndReapplies(t *testing.T) {
	skipIfNoEmulator(t)
	ctx := context.Background()

	dac, err := database.NewDatabaseAdminClient(ctx)
	if err != nil {
		t.Fatalf("db admin client: %v", err)
	}
	defer dac.Close()

	dbID := "approvals_ddl_db"
	parent := "projects/" + emuProject + "/instances/" + emuInstance
	dbPath := parent + "/databases/" + dbID
	_ = dac.DropDatabase(ctx, &databasepb.DropDatabaseRequest{Database: dbPath})
	cop, err := dac.CreateDatabase(ctx, &databasepb.CreateDatabaseRequest{
		Parent:          parent,
		CreateStatement: "CREATE DATABASE `" + dbID + "`",
	})
	if err != nil {
		t.Fatalf("create database: %v", err)
	}
	if _, err := cop.Wait(ctx); err != nil {
		t.Fatalf("wait create database: %v", err)
	}

	apply := func(pass string) {
		t.Helper()
		ctx, cancel := context.WithTimeout(context.Background(), 120*time.Second)
		defer cancel()
		op, err := dac.UpdateDatabaseDdl(ctx, &databasepb.UpdateDatabaseDdlRequest{
			Database:   dbPath,
			Statements: ControlPlaneDDL,
		})
		if err == nil {
			err = op.Wait(ctx)
		}
		if err != nil {
			t.Fatalf("%s: apply approvals DDL: %v", pass, err)
		}
	}
	apply("first pass")
	apply("re-run")

	// The re-run must not have changed the schema — every object present once.
	ddl, err := dac.GetDatabaseDdl(ctx, &databasepb.GetDatabaseDdlRequest{Database: dbPath})
	if err != nil {
		t.Fatalf("GetDatabaseDdl: %v", err)
	}
	for _, obj := range []string{
		"Approvals", "ApprovalApprovers", "ApprovalDecisions",
		"ApprovalTokens", "ApproverAllowlist",
		"ApprovalsByRequestKey", "ApprovalsByEnterpriseStatus", "ApprovalsByEnterpriseDecided", "ApprovalsPendingExpiry",
		"ApproversPendingDelivery", "ApproversByUser", "ApproverAllowlistByValue",
	} {
		var n int
		for _, s := range ddl.GetStatements() {
			if strings.Contains(s, " "+obj+" ") || strings.Contains(s, "`"+obj+"`") {
				n++
			}
		}
		if n == 0 {
			t.Errorf("object %s missing from the applied schema", obj)
		}
	}

	// The question columns are added by ALTER, and a re-run leaves each one there
	// exactly once, nullable, in the table its CREATE names.
	for table, cols := range map[string][]string{
		"Approvals":         {"Kind STRING(16)", "QuestionJson STRING(MAX)"},
		"ApprovalDecisions": {"AnswerJson STRING(MAX)"},
	} {
		var create string
		for _, s := range ddl.GetStatements() {
			if strings.HasPrefix(s, "CREATE TABLE "+table+" ") {
				create = s
			}
		}
		for _, col := range cols {
			if n := strings.Count(create, col); n != 1 {
				t.Errorf("%s has %q %d time(s) after the re-run, want 1:\n%s", table, col, n, create)
			}
			if strings.Contains(create, col+" NOT NULL") {
				t.Errorf("%s.%s is NOT NULL; rows written before it existed must stay readable", table, col)
			}
		}
	}
}

func findStmt(t *testing.T, needle string) string {
	t.Helper()
	for _, s := range ControlPlaneDDL {
		if strings.Contains(s, needle) {
			return s
		}
	}
	t.Fatalf("no DDL statement containing %q", needle)
	return ""
}

func firstLine(s string) string {
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		return s[:i]
	}
	return s
}
