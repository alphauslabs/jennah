package dsstore

import (
	"context"
	"testing"
)

// A table's retention is read back from the data plane after each change: set at
// create, lengthened, moved to another column, and removed.
func TestEmulatorRetentionReadsBack(t *testing.T) {
	s := newEmuStore(t)
	ctx := context.Background()
	db := emuDBPath()
	tbl := eventsTable(nil)
	tbl.PhysicalName = MintTableName("e1", "ret.test", "events")
	d := eventsDecl(&Retention{Column: "occurred_at", Days: 30}, ColumnDecl{Name: "received_at", Type: TypeTimestamp, Nullable: true})
	tbl.Columns = d.Columns

	if err := s.ApplyDDL(ctx, db, "retention-create", []string{CreateTableDDL(tbl.PhysicalName, d, nil)}); err != nil {
		t.Fatalf("create: %v", err)
	}
	read := func() *Retention {
		t.Helper()
		got, err := s.ReadRetentions(ctx, db, []*Table{tbl})
		if err != nil {
			t.Fatalf("read: %v", err)
		}
		return got["events"]
	}
	if got := read(); got == nil || *got != (Retention{Column: "occurred_at", Days: 30}) {
		t.Fatalf("after create: %+v", got)
	}

	steps := []struct {
		next *Retention
		want *Retention
	}{
		{&Retention{Column: "occurred_at", Days: 400}, &Retention{Column: "occurred_at", Days: 400}},
		{&Retention{Column: "received_at", Days: 7}, &Retention{Column: "received_at", Days: 7}},
		{&Retention{Days: 0}, nil},
		{&Retention{Column: "occurred_at", Days: 1}, &Retention{Column: "occurred_at", Days: 1}},
	}
	for i, st := range steps {
		ch := RetentionChangeOf(read(), st.next)
		if ch == nil {
			t.Fatalf("step %d: no change planned", i)
		}
		if err := s.ApplyDDL(ctx, db, "retention-step", []string{RetentionDDL(tbl.PhysicalName, ch)}); err != nil {
			t.Fatalf("step %d: %v", i, err)
		}
		got := read()
		if (got == nil) != (st.want == nil) || (got != nil && *got != *st.want) {
			t.Fatalf("step %d: got %+v, want %+v", i, got, st.want)
		}
	}

	// A table the caller doesn't list is never read: the answer covers only the
	// bound input.
	other := &Table{LogicalName: "other", PhysicalName: MintTableName("e2", "x", "other")}
	got, err := s.ReadRetentions(ctx, db, []*Table{other})
	if err != nil || len(got) != 0 {
		t.Fatalf("unlisted table: %v %v", got, err)
	}
}
