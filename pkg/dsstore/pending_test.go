package dsstore

import (
	"context"
	"errors"
	"os"
	"regexp"
	"strings"
	"testing"
)

// These are the tests for add-async-schema-declaration's resolution gate.
//
// The gate exists because a declaration now records its catalog entry BEFORE its
// schema change lands, which inverts the property every reader in this package used
// to rely on: presence in the catalog is no longer proof the physical object exists.
// Everything here asserts the two halves of that — a non-READY entry never reaches
// query text, and it is never reported as a table that was not declared.

// pendingTable is the declared-but-not-settled fixture. It is deliberately COMPLETE
// in every other respect (columns, key, a vector column, a minted physical name), so
// that nothing a compile path refuses can be blamed on a malformed declaration.
func pendingTable(logical string) *Table {
	return &Table{
		EnterpriseID: "e1", DatasetID: "acme.prod", LogicalName: logical,
		PhysicalName: MintTableName("e1", "acme.prod", logical),
		Status:       SchemaPending,
		PrimaryKey:   []string{"id"},
		Columns: []ColumnDecl{
			{Name: "id", Type: TypeString},
			{Name: "total", Type: TypeInt64, Nullable: true},
			{Name: "body", Type: TypeString, Nullable: true},
			{Name: "embedding", Type: TypeVector, Nullable: true, VectorDims: 8, SourceColumn: "body"},
		},
	}
}

func readyFrom(t *Table) *Table {
	c := *t
	c.Status = SchemaReady
	return &c
}

// 1.6 — a PENDING entry yields no physical identifier from ANY compile path.
//
// Every exported Compile* function is covered, and TestEveryCompilePathIsGatedForPending
// below fails if one is added and not listed here. That guard is the point: the gate
// is only as good as its least-covered entry point, and a new compiler that resolves
// through the Resolver would inherit the hole silently.
func TestPendingTableNeverReachesQueryText(t *testing.T) {
	pend := pendingTable("orders")
	res := NewResolver([]*Table{pend})
	physical := pend.PhysicalName

	for _, tc := range []struct {
		name string
		call func() (string, error)
	}{
		{"CompileSelect", func() (string, error) {
			s, err := CompileSelect(res, "e1", "acme.prod", &Query{Table: "orders"})
			return s.SQL, err
		}},
		{"CompileSelect join", func() (string, error) {
			// The joined table is the one a root-only gate would miss, exactly as the
			// clamp test treats joins as its hardest case.
			ready := readyFrom(pendingTable("customers"))
			two := NewResolver([]*Table{ready, pend})
			s, err := CompileSelect(two, "e1", "acme.prod", &Query{
				Table: "customers",
				Joins: []Join{mkJoin("orders", "", "id", "id", false)},
			})
			return s.SQL, err
		}},
		{"CompileDelete", func() (string, error) {
			s, err := CompileDelete(res, "e1", "acme.prod", "orders",
				[]Predicate{{Column: "id", Op: OpEquals, Value: "x"}})
			return s.SQL, err
		}},
		{"CompileUpdate", func() (string, error) {
			s, err := CompileUpdate(res, "e1", "acme.prod", "orders",
				map[string]any{"total": int64(1)}, nil,
				[]Predicate{{Column: "id", Op: OpEquals, Value: "x"}})
			return s.SQL, err
		}},
		{"CompileVectorSearch", func() (string, error) {
			s, err := CompileVectorSearch(res, "e1", "acme.prod",
				&VectorQuery{Table: "orders", Column: "embedding", Embedding: make([]float32, 8)}, 8, vec(8))
			return s.SQL, err
		}},
		{"CompileManagedInsert", func() (string, error) {
			s, err := CompileManagedInsert(res, "e1", "acme.prod", "orders", OpInsert,
				map[string]any{"id": "x", "body": "hello"},
				[]ColumnDecl{{Name: "embedding", Type: TypeVector, VectorDims: 8, SourceColumn: "body"}})
			return s.SQL, err
		}},
		{"CompileTruncationCheck", func() (string, error) {
			s, err := CompileTruncationCheck(res, "e1", "acme.prod", "orders",
				[]ColumnDecl{{Name: "embedding", Type: TypeVector, VectorDims: 8, SourceColumn: "body"}},
				map[string]any{"id": "x"})
			return s.SQL, err
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sql, err := tc.call()
			if !errors.Is(err, ErrTablePending) {
				t.Fatalf("a PENDING table must be refused as pending, got err=%v", err)
			}
			// The refusal is not enough on its own: the whole purpose of the gate is
			// that the physical identifier never appears in emitted text.
			if strings.Contains(sql, physical) {
				t.Fatalf("the physical identifier %q reached query text of a refused compile:\n%s", physical, sql)
			}
		})
	}
}

// A PENDING refusal must never be reported as not-found, in either direction. The
// two conditions have different remedies and the caller acts on which one it gets.
func TestPendingIsNotReportedAsNotFound(t *testing.T) {
	res := NewResolver([]*Table{pendingTable("orders")})

	_, err := CompileSelect(res, "e1", "acme.prod", &Query{Table: "orders"})
	if errors.Is(err, ErrTableNotFound) {
		t.Fatalf("an in-flight declaration was reported as a table that does not exist: %v", err)
	}
	if !errors.Is(err, ErrTablePending) {
		t.Fatalf("want ErrTablePending, got %v", err)
	}

	// And the inverse: an undeclared name stays not-found rather than being absorbed
	// into the in-flight condition.
	_, err = CompileSelect(res, "e1", "acme.prod", &Query{Table: "never_declared"})
	if !errors.Is(err, ErrTableNotFound) {
		t.Fatalf("an undeclared table must stay not-found, got %v", err)
	}
	if errors.Is(err, ErrTablePending) {
		t.Fatalf("an undeclared table was reported as still being created: %v", err)
	}
}

// A status this build does not recognize is refused, not admitted. The gate tests
// for READY rather than enumerating the states it rejects, so a value written by a
// newer binary, or a zero value from a partially-populated read, cannot resolve.
func TestUnknownStatusDoesNotResolve(t *testing.T) {
	for _, st := range []string{"", "FAILED", "SOMETHING_NEWER"} {
		tbl := pendingTable("orders")
		tbl.Status = st
		if _, err := NewResolver([]*Table{tbl}).Table("orders"); !errors.Is(err, ErrTablePending) {
			t.Fatalf("status %q resolved or failed wrongly: %v", st, err)
		}
	}
}

// The teardown path is status-BLIND on purpose: it acts on physical objects, and a
// table whose declaration had not settled still has an object to drop. Refusing it
// there would abort the teardown rather than protect anyone.
func TestPhysicalResolverIgnoresStatus(t *testing.T) {
	pend := pendingTable("orders")
	res := newPhysicalResolver([]*Table{pend})

	got, err := res.Table("orders")
	if err != nil {
		t.Fatalf("the physical resolver must resolve a PENDING table: %v", err)
	}
	if got.PhysicalName != pend.PhysicalName {
		t.Fatalf("physical name = %q, want %q", got.PhysicalName, pend.PhysicalName)
	}
	// It is status-blind, not name-blind.
	if _, err := res.Table("never_declared"); !errors.Is(err, ErrTableNotFound) {
		t.Fatalf("want ErrTableNotFound for an undeclared table, got %v", err)
	}
}

// 1.7 — a PENDING entry is CONFIRMABLE. This is the half that separates it from an
// absence in mechanism though not in treatment: PENDING is the catalog's first
// non-monotone answer, so a stale or cached view showing it may already be wrong.
func TestPendingIsConfirmedBeforeItIsRefused(t *testing.T) {
	pend := pendingTable("orders")
	fresh := []*Table{readyFrom(pend)}
	cat, reads := staleCatalog([]*Table{pend}, fresh)

	_, err := cat.Table("orders")
	if !errors.Is(err, ErrTablePending) {
		t.Fatalf("the stale view holds a PENDING entry, got %v", err)
	}
	if !ConfirmMiss(context.Background(), cat, err) {
		t.Fatal("a PENDING entry must be worth confirming: it may already be READY")
	}
	if *reads != 1 {
		t.Fatalf("confirming reads = %d, want exactly 1", *reads)
	}
	if _, err := cat.Table("orders"); err != nil {
		t.Fatalf("after confirmation the table must resolve, got %v", err)
	}
}

// The other side of it: confirmation cannot PROMOTE a table. If the authoritative
// read still says pending, the refusal stands and no identifier is emitted.
func TestConfirmationDoesNotPromoteAStillPendingTable(t *testing.T) {
	pend := pendingTable("orders")
	cat, reads := staleCatalog([]*Table{pend}, []*Table{pend})

	_, err := cat.Table("orders")
	if !errors.Is(err, ErrTablePending) {
		t.Fatalf("want ErrTablePending, got %v", err)
	}
	// ConfirmMiss re-reads and retries; the answer must survive it.
	if ConfirmMiss(context.Background(), cat, err) {
		if _, again := cat.Table("orders"); !errors.Is(again, ErrTablePending) {
			t.Fatalf("a still-pending table must stay refused after confirmation, got %v", again)
		}
	}
	if *reads != 1 {
		t.Fatalf("confirming reads = %d, want exactly 1", *reads)
	}
	stmt, err := CompileSelect(cat, "e1", "acme.prod", &Query{Table: "orders"})
	if !errors.Is(err, ErrTablePending) {
		t.Fatalf("compile after a failed confirmation must still refuse, got %v", err)
	}
	if strings.Contains(stmt.SQL, pend.PhysicalName) {
		t.Fatalf("physical identifier reached query text after a failed confirmation:\n%s", stmt.SQL)
	}
}

// A READY entry costs no confirming read. The gate must not turn every resolution
// into a control-plane round trip — that allowance is what keeps the hot path off a
// cross-region hop.
func TestReadyTableCostsNoConfirmingRead(t *testing.T) {
	ready := readyFrom(pendingTable("orders"))
	cat, reads := staleCatalog([]*Table{ready}, []*Table{ready})

	if _, err := cat.Table("orders"); err != nil {
		t.Fatalf("a READY table must resolve: %v", err)
	}
	if *reads != 0 {
		t.Fatalf("a successful resolution issued %d confirming reads, want 0", *reads)
	}
}

// 1.8 — the in-flight condition is scoped to the caller's OWN dataset. A table that
// is pending elsewhere is simply absent here, and says nothing about the other
// tenant.
func TestPendingInAnotherDatasetIsNotFoundHere(t *testing.T) {
	// The caller's catalog holds one settled table and nothing else.
	mine := readyFrom(pendingTable("orders"))
	res := NewResolver([]*Table{mine})

	// "secrets" is PENDING in some other enterprise's dataset. It is not in this
	// resolver at all, which is the only thing the caller may learn.
	_, err := res.Table("secrets")
	if !errors.Is(err, ErrTableNotFound) {
		t.Fatalf("a table pending in another dataset must be not-found here, got %v", err)
	}
	if errors.Is(err, ErrTablePending) {
		t.Fatalf("the in-flight condition leaked across datasets: %v", err)
	}
	if strings.Contains(err.Error(), MintTableName("e2", "other.ds", "secrets")) {
		t.Fatalf("another dataset's physical name appeared in the refusal: %v", err)
	}
}

// The guard. Every exported Compile* function in this package must be exercised by
// TestPendingTableNeverReachesQueryText, because the gate is only as strong as its
// least-covered entry point and a new compiler inherits the hole silently.
func TestEveryCompilePathIsGatedForPending(t *testing.T) {
	src, err := os.ReadFile("query.go")
	if err != nil {
		t.Fatalf("read query.go: %v", err)
	}
	// EXEMPT: CompileQueryEmbedding takes no Resolver and names no table
	// (fix-query-embedding-per-row). It embeds a string and returns a vector, so there
	// is no table whose PENDING state could be reached and nothing for the gate to
	// refuse. Every other Compile* function resolves a table and must be covered.
	//
	// Listed rather than pattern-matched away, so exempting the next one is a decision
	// somebody writes down.
	exempt := map[string]bool{"CompileQueryEmbedding": true}

	declared := map[string]bool{}
	for _, m := range regexp.MustCompile(`(?m)^func (Compile\w+)\(`).FindAllSubmatch(src, -1) {
		if name := string(m[1]); !exempt[name] {
			declared[name] = true
		}
	}
	if len(declared) == 0 {
		t.Fatal("found no Compile* functions; this guard has stopped guarding anything")
	}

	covered, err := os.ReadFile("pending_test.go")
	if err != nil {
		t.Fatalf("read pending_test.go: %v", err)
	}
	for name := range declared {
		if !strings.Contains(string(covered), name+"(") {
			t.Errorf("%s resolves through the Resolver but is not covered by the PENDING gate test; "+
				"add a case to TestPendingTableNeverReachesQueryText", name)
		}
	}
}
