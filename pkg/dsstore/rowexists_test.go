package dsstore

import (
	"context"
	"errors"
	"testing"

	"cloud.google.com/go/spanner"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// fix-data-insert-already-exists §1.1: the wrap keeps the backend's status code,
// so code that asks spanner.ErrCode (the existing emulator assertions among them)
// still reads AlreadyExists, while errors.Is/As classify and attribute it.
func TestRowExistsErrorKeepsTheStatusCode(t *testing.T) {
	backend := status.Error(codes.AlreadyExists, "Row [e1,acme.prod,a1] in table ds_7f3a_accounts already exists")
	var err error = &RowExistsError{OpIndex: 0, Table: "accounts", err: backend}

	if got := spanner.ErrCode(err); got != codes.AlreadyExists {
		t.Errorf("spanner.ErrCode = %v, want AlreadyExists", got)
	}
	if !errors.Is(err, ErrRowExists) {
		t.Error("errors.Is(err, ErrRowExists) = false")
	}
	var re *RowExistsError
	if !errors.As(err, &re) || re.OpIndex != 0 || re.Table != "accounts" {
		t.Errorf("errors.As = %+v, want operation 0 on accounts", re)
	}
	if errors.Is(err, ErrPreconditionFailed) || errors.Is(err, ErrIdempotencyKeyReused) {
		t.Error("a row conflict classifies as another commit outcome")
	}
}

// §1.3: attribution is exact or absent, never guessed.
func TestRowExistsAtCommitAttribution(t *testing.T) {
	ops := []RowOp{
		{Table: "accounts", Type: OpInsert},  // 0
		{Table: "accounts", Type: OpUpdate},  // 1
		{Table: "accounts", Type: OpInsert},  // 2
		{Table: "audit_log", Type: OpInsert}, // 3
	}
	cases := []struct {
		name      string
		cands     []int
		wantIndex int
		wantTable string
	}{
		{"one candidate is exact", []int{3}, 3, "audit_log"},
		{"several on one table name the table only", []int{0, 2}, -1, "accounts"},
		{"several tables name neither", []int{0, 3}, -1, ""},
		{"no candidate names neither", nil, -1, ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			re := rowExistsAtCommit(ops, c.cands, errors.New("backend"))
			if re.OpIndex != c.wantIndex || re.Table != c.wantTable {
				t.Errorf("got (%d, %q), want (%d, %q)", re.OpIndex, re.Table, c.wantIndex, c.wantTable)
			}
		})
	}
}

// §1.3: the same three cases against real commits on the emulator, where the
// collision surfaces at COMMIT with no operation named.
func TestEmuDuplicateInsertIsRowExists(t *testing.T) {
	s := newEmuStore(t)
	ctx := context.Background()
	res := seedAccount(t, s, 7) // accounts row a1 exists

	commit := func(ops ...RowOp) *RowExistsError {
		t.Helper()
		receipt, err := s.CommitData(ctx, emuDBPath(), "e1", "acme.prod", res, ops, false, "")
		if err == nil {
			t.Fatalf("a colliding insert returned a receipt (%+v)", receipt)
		}
		var re *RowExistsError
		if !errors.As(err, &re) {
			t.Fatalf("err = %v, want a RowExistsError", err)
		}
		if spanner.ErrCode(err) != codes.AlreadyExists {
			t.Errorf("code = %v, want AlreadyExists", spanner.ErrCode(err))
		}
		return re
	}
	auditRow := func(id string) RowOp {
		return RowOp{Table: "audit_log", Type: OpInsert, Row: map[string]any{"audit_id": id, "note": "n"}}
	}
	dupAccount := RowOp{Table: "accounts", Type: OpInsert, Row: map[string]any{"account_id": "a1", "status": "dup"}}

	t.Run("a lone insert is attributed exactly", func(t *testing.T) {
		if re := commit(dupAccount); re.OpIndex != 0 || re.Table != "accounts" {
			t.Errorf("got (%d, %q), want (0, \"accounts\")", re.OpIndex, re.Table)
		}
	})
	t.Run("two inserts on one table name the table only", func(t *testing.T) {
		fresh := RowOp{Table: "accounts", Type: OpInsert, Row: map[string]any{"account_id": "a2", "status": "new"}}
		if re := commit(fresh, dupAccount); re.OpIndex != -1 || re.Table != "accounts" {
			t.Errorf("got (%d, %q), want (-1, \"accounts\")", re.OpIndex, re.Table)
		}
	})
	t.Run("inserts on two tables name neither", func(t *testing.T) {
		if re := commit(auditRow("x1"), dupAccount); re.OpIndex != -1 || re.Table != "" {
			t.Errorf("got (%d, %q), want (-1, \"\")", re.OpIndex, re.Table)
		}
		// All-or-nothing still holds: the other table's row did not land.
		audit, err := res.Table("audit_log")
		if err != nil {
			t.Fatalf("resolve audit_log: %v", err)
		}
		client, err := s.dataPlane(ctx, emuDBPath())
		if err != nil {
			t.Fatalf("data-plane client: %v", err)
		}
		row, err := client.Single().ReadRow(ctx, audit.PhysicalName,
			spanner.Key{"e1", "acme.prod", "x1"}, []string{"EnterpriseId"})
		if err == nil || spanner.ErrCode(err) != codes.NotFound {
			t.Errorf("the refused commit's other row was written (row=%v, err=%v)", row, err)
		}
	})
}
