// Package spannertest applies test schema to a shared Spanner emulator database
// once per test binary.
//
// The emulator keeps every schema version of a database until the database is
// dropped, and records a new one for every UpdateDatabaseDdl, even when every
// statement is an IF NOT EXISTS no-op. Tests that each re-apply the same DDL to
// the shared TEST_SPANNER_DB grow the emulator by about 16 MB per authstore.DDL
// pass, to several GB for one package. So each test still asks for the full
// schema it needs, and this package sends only the statements this binary has
// not yet applied to that database.
//
// The rules that keep the record true:
//   - Mark a statement only after its operation's Wait succeeds, so a failed
//     statement is sent again by the next test that needs it. ApplyDDL does this.
//   - A test that drops a database, or drops a table or index from one, calls
//     Forget for it right after, so the next test sets it up again in full.
//   - A test that checks re-applying DDL is a no-op sends its second pass
//     directly, not through this package.
//
// Import it only from _test.go files.
package spannertest

import (
	"context"
	"strings"
	"sync"

	database "cloud.google.com/go/spanner/admin/database/apiv1"
	"cloud.google.com/go/spanner/admin/database/apiv1/databasepb"
)

// applied holds db + "\x00" + statement for every statement applied by this
// binary.
var applied sync.Map

func key(db, stmt string) string { return db + "\x00" + stmt }

// Pending returns the statements of stmts not yet applied to db, in order.
func Pending(db string, stmts []string) []string {
	var out []string
	for _, s := range stmts {
		if _, ok := applied.Load(key(db, s)); !ok {
			out = append(out, s)
		}
	}
	return out
}

// Mark records stmts as applied to db. Call it only once they are.
func Mark(db string, stmts ...string) {
	for _, s := range stmts {
		applied.Store(key(db, s), struct{}{})
	}
}

// Forget clears the record for db. Call it right after dropping db or dropping
// schema from it.
func Forget(db string) {
	prefix := db + "\x00"
	applied.Range(func(k, _ any) bool {
		if strings.HasPrefix(k.(string), prefix) {
			applied.Delete(k)
		}
		return true
	})
}

// ApplyDDL applies the statements of stmts not yet applied to db in one
// UpdateDatabaseDdl, waits for it, and records them. It sends nothing when all
// are applied.
func ApplyDDL(ctx context.Context, admin *database.DatabaseAdminClient, db string, stmts []string) error {
	pending := Pending(db, stmts)
	if len(pending) == 0 {
		return nil
	}
	op, err := admin.UpdateDatabaseDdl(ctx, &databasepb.UpdateDatabaseDdlRequest{Database: db, Statements: pending})
	if err != nil {
		return err
	}
	if err := op.Wait(ctx); err != nil {
		return err
	}
	Mark(db, pending...)
	return nil
}
