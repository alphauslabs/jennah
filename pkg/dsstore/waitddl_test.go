package dsstore

import (
	"context"
	"errors"
	"testing"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// The wait classifier (add-async-schema-declaration, task 2.2).
//
// A bounded wait has three outcomes and they must never be confused. Every branch
// here returns a plausible-looking error, so a wrong precedence is invisible at the
// call site and shows up somewhere else entirely: a request the caller abandoned
// recorded as a live in-flight declaration, or a genuine schema failure reported as
// in-flight and left for reconciliation to rediscover fifteen minutes later.

func TestClassifyWaitErr(t *testing.T) {
	boom := errors.New("schema change failed")
	alreadyExists := status.Error(codes.AlreadyExists, "table already exists")

	for _, tc := range []struct {
		name                          string
		waitErr, parentErr, budgetErr error
		want                          error
		wantIs                        func(error) bool
	}{
		{
			name: "landed",
			want: nil,
		},
		{
			// The object exists, which is what the declaration wanted. This outranks every
			// context check: whoever won the race, the outcome is the one asked for.
			name:    "already exists is success even with both contexts expired",
			waitErr: alreadyExists, parentErr: context.Canceled, budgetErr: context.DeadlineExceeded,
			want: nil,
		},
		{
			name:    "budget elapsed, caller still waiting",
			waitErr: context.DeadlineExceeded, budgetErr: context.DeadlineExceeded,
			wantIs: func(e error) bool { return errors.Is(e, ErrSchemaChangeInFlight) },
		},
		{
			// THE case the precedence exists for. Imposing a budget with a child context
			// means the caller's own deadline expires the child too, so read off the child
			// alone this is indistinguishable from our budget elapsing.
			name:    "caller deadline expired, not our budget",
			waitErr: context.DeadlineExceeded, parentErr: context.DeadlineExceeded, budgetErr: context.DeadlineExceeded,
			want: context.DeadlineExceeded,
			wantIs: func(e error) bool {
				return errors.Is(e, context.DeadlineExceeded) && !errors.Is(e, ErrSchemaChangeInFlight)
			},
		},
		{
			name:    "caller cancelled",
			waitErr: context.Canceled, parentErr: context.Canceled, budgetErr: context.Canceled,
			wantIs: func(e error) bool {
				return errors.Is(e, context.Canceled) && !errors.Is(e, ErrSchemaChangeInFlight)
			},
		},
		{
			// A real failure must stay a real failure. Reporting it as in-flight would
			// leave a declaration that can never settle for reconciliation to find.
			name:    "genuine failure with no context expiry",
			waitErr: boom,
			want:    boom,
		},
		{
			// An expired budget wins over an unclassified error, and the asymmetry is
			// deliberate. The two ways to be wrong here do not cost the same:
			//
			//   - Calling a slow change FAILED, when it lands a moment later, leaves the
			//     catalog permanently contradicting a database that holds the object.
			//   - Calling a failed change IN-FLIGHT leaves an entry PENDING that
			//     reconciliation resolves once its deadline passes, having confirmed the
			//     object is absent. Self-correcting, at the cost of one deadline.
			//
			// So when the budget has expired the outcome is in-flight regardless of what
			// the wait reported, because at that point the wait's error is as likely to
			// describe the abandoned poll as the operation.
			name:    "an expired budget classifies as in-flight even alongside an error",
			waitErr: boom, budgetErr: context.DeadlineExceeded,
			wantIs: func(e error) bool { return errors.Is(e, ErrSchemaChangeInFlight) },
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := classifyWaitErr(tc.waitErr, tc.parentErr, tc.budgetErr)
			if tc.wantIs != nil {
				if !tc.wantIs(got) {
					t.Fatalf("classification %v did not satisfy the case's requirement", got)
				}
				return
			}
			if !errors.Is(got, tc.want) {
				t.Fatalf("got %v, want %v", got, tc.want)
			}
		})
	}
}

// An in-flight result must never be mistaken for a failure by the code that acts on
// it. The service layer branches on exactly this to decide whether a table is
// recorded PENDING or the declaration is reported FAILED.
func TestInFlightIsNotAFailure(t *testing.T) {
	err := classifyWaitErr(context.DeadlineExceeded, nil, context.DeadlineExceeded)
	if !errors.Is(err, ErrSchemaChangeInFlight) {
		t.Fatalf("want ErrSchemaChangeInFlight, got %v", err)
	}
	// It must not masquerade as any of the errors the declaration path treats as
	// terminal.
	for _, terminal := range []error{ErrInvalidDeclaration, ErrDestructiveChange, ErrTableNotFound} {
		if errors.Is(err, terminal) {
			t.Fatalf("in-flight was classifiable as the terminal error %v", terminal)
		}
	}
}

// A nil op is a no-op, not a panic: IssueDDL returns (nil, nil) when a plan has no
// statements, and a caller that waits on the whole batch must be able to pass that
// through without special-casing it.
func TestWaitOnNothingIsNil(t *testing.T) {
	var s Store
	if err := s.WaitDDL(context.Background(), nil, time.Second); err != nil {
		t.Fatalf("waiting on a nil op: %v", err)
	}
	if err := s.WaitDDL(context.Background(), &SchemaOp{label: "x"}, time.Second); err != nil {
		t.Fatalf("waiting on an op with no operation: %v", err)
	}
	errs := s.WaitDDLAll(context.Background(), []*SchemaOp{nil, {label: "x"}}, time.Second)
	if len(errs) != 2 {
		t.Fatalf("want one result per input op, got %d", len(errs))
	}
	for i, err := range errs {
		if err != nil {
			t.Fatalf("errs[%d] = %v, want nil", i, err)
		}
	}
}

// IssueDDL with no statements issues nothing and reports no error, which is what
// lets the declaration path build a plan per table and skip the ones that need no
// schema change at all.
func TestIssueNothingIsANoOp(t *testing.T) {
	var s Store
	sop, err := s.IssueDDL(context.Background(), "db", "empty", nil)
	if err != nil || sop != nil {
		t.Fatalf("IssueDDL with no statements = (%v, %v), want (nil, nil)", sop, err)
	}
	if sop.Label() != "" {
		t.Fatalf("a nil op must report an empty label, got %q", sop.Label())
	}
}

// The budget constant must stay under the deadline callers actually set. This is a
// guard, not a preference: the whole design collapses if a caller's transport
// deadline fires before the platform can answer "still applying", because then the
// in-flight answer never reaches anyone and the request fails exactly as it did
// before this change.
func TestDeclareWaitBudgetLeavesHeadroomUnderACommonClientDeadline(t *testing.T) {
	const commonClientDeadline = 60 * time.Second
	if DeclareWaitBudget >= commonClientDeadline {
		t.Fatalf("DeclareWaitBudget %v does not sit under the common %v client default; "+
			"a caller would abort at the moment the platform returned PENDING",
			DeclareWaitBudget, commonClientDeadline)
	}
	if headroom := commonClientDeadline - DeclareWaitBudget; headroom < 5*time.Second {
		t.Fatalf("headroom under a %v client deadline is only %v; the rest of the request "+
			"(authorization, catalog read, ceilings, intent writes, issuing the DDL) needs room too",
			commonClientDeadline, headroom)
	}
	// And it must stay well inside the load balancer's own ceiling.
	const backendCeiling = 300 * time.Second
	if DeclareWaitBudget >= backendCeiling {
		t.Fatalf("DeclareWaitBudget %v exceeds the %v backend ceiling", DeclareWaitBudget, backendCeiling)
	}
}

// The real path, against the emulator: issuing and waiting are genuinely separable,
// and the schema change lands.
//
// WHAT THIS TEST DELIBERATELY DOES NOT COVER, and why it cannot: the emulator applies
// DDL SYNCHRONOUSLY. Its UpdateDatabaseDdl returns an operation that is already done,
// so op.Wait short-circuits before it ever consults the context — a one-nanosecond
// budget and a cancelled context both return success, correctly, because the work is
// finished. Neither the in-flight branch nor the caller-cancellation branch is
// observable here, and a test asserting them against this backend would be asserting
// something the environment cannot produce.
//
// Those branches are covered where they are decidable: TestClassifyWaitErr exercises
// the precedence directly, and the ds-smoke step against a real data-plane database
// is where a genuinely queued schema change can be observed returning PENDING.
func TestEmuIssueAndWaitAreSeparable(t *testing.T) {
	s := newEmuStore(t)
	ctx := context.Background()

	decl := &TableDecl{
		Name:       "waitprobe",
		Columns:    []ColumnDecl{{Name: "id", Type: TypeString}},
		PrimaryKey: []string{"id"},
	}
	physical := MintTableName("e1", "acme.prod", "waitprobe")

	sop, err := s.IssueDDL(ctx, emuDBPath(), "declare waitprobe", []string{CreateTableDDL(physical, decl, nil)})
	if err != nil {
		t.Fatalf("IssueDDL: %v", err)
	}
	if sop == nil || sop.Label() != "declare waitprobe" {
		t.Fatalf("IssueDDL returned %+v, want a labelled op", sop)
	}

	if err := s.WaitDDL(ctx, sop, DeclareWaitBudget); err != nil {
		t.Fatalf("WaitDDL: %v", err)
	}

	// Waiting again is safe and still reports success. This is what lets a poll and a
	// reconciliation sweep both settle the same declaration without coordinating.
	if err := s.WaitDDL(ctx, sop, DeclareWaitBudget); err != nil {
		t.Fatalf("a second wait on a settled op: %v", err)
	}

	// And it really is there. Asked of the DATABASE, not of the catalog: no catalog
	// row was ever written here, and the object's existence is the fact under test.
	sc, err := s.dataPlane(ctx, "db0001")
	if err != nil {
		t.Fatalf("data plane: %v", err)
	}
	present, err := presentTables(ctx, sc, []*Table{{PhysicalName: physical}})
	if err != nil {
		t.Fatalf("presentTables: %v", err)
	}
	if !present[physical] {
		t.Fatalf("the table %q did not land", physical)
	}
}

// Several changes issued before any is waited on all land, under one shared budget.
// This is the shape a multi-table declaration uses, and the reason issue and wait
// were separated at all: waiting per table made a declaration's wall clock the SUM of
// its tables' schema changes.
func TestEmuWaitDDLAllSettlesEveryOp(t *testing.T) {
	s := newEmuStore(t)
	ctx := context.Background()

	names := []string{"batch_a", "batch_b", "batch_c"}
	ops := make([]*SchemaOp, 0, len(names))
	physicals := make([]*Table, 0, len(names))
	for _, n := range names {
		decl := &TableDecl{
			Name:       n,
			Columns:    []ColumnDecl{{Name: "id", Type: TypeString}},
			PrimaryKey: []string{"id"},
		}
		physical := MintTableName("e1", "acme.prod", n)
		sop, err := s.IssueDDL(ctx, emuDBPath(), "declare "+n, []string{CreateTableDDL(physical, decl, nil)})
		if err != nil {
			t.Fatalf("IssueDDL %s: %v", n, err)
		}
		ops = append(ops, sop)
		physicals = append(physicals, &Table{PhysicalName: physical})
	}

	errs := s.WaitDDLAll(ctx, ops, DeclareWaitBudget)
	if len(errs) != len(ops) {
		t.Fatalf("want one result per op, got %d for %d ops", len(errs), len(ops))
	}
	for i, err := range errs {
		if err != nil {
			t.Fatalf("%s: %v", names[i], err)
		}
	}

	sc, err := s.dataPlane(ctx, "db0001")
	if err != nil {
		t.Fatalf("data plane: %v", err)
	}
	present, err := presentTables(ctx, sc, physicals)
	if err != nil {
		t.Fatalf("presentTables: %v", err)
	}
	for i, tbl := range physicals {
		if !present[tbl.PhysicalName] {
			t.Fatalf("%s did not land", names[i])
		}
	}
}
