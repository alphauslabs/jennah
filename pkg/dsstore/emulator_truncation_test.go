package dsstore

import (
	"context"
	"testing"

	"cloud.google.com/go/spanner"
)

// fix-truncation-token-count — reading the recorded token count back out.
//
// THE LOCAL GUARD IS ALL THAT RUNS HERE. A real truncation needs ML.PREDICT and a
// real model, which the emulator does not have, so no test in this package can
// produce one. What the emulator CAN do is hold the two managed sidecar columns and
// let the read path run against planted values — which is precisely where the defect
// lived: the write recorded the count, the read never selected it.
//
// The live assertion that a REAL truncation reports a real count is `jennah
// ds-smoke`'s, in both its reject-on-truncation and keyed-truncation steps. This
// file cannot replace it, and is not trying to.

// declareEmuTwoVectorDocs declares a table with TWO managed vector columns, each
// generated from its own source column. One column cannot show whether a count was
// attributed to the right column, which is the failure this change could introduce.
func declareEmuTwoVectorDocs(t *testing.T, s *Store, ent, ds string) *Table {
	t.Helper()
	return declareEmuSimple(t, s, ent, ds, &TableDecl{
		Name: "docs",
		Columns: []ColumnDecl{
			{Name: "doc_id", Type: TypeString},
			{Name: "body", Type: TypeString, Nullable: true},
			{Name: "summary", Type: TypeString, Nullable: true},
			{Name: "body_vec", Type: TypeVector, Nullable: true, VectorDims: 4, SourceColumn: "body"},
			{Name: "summary_vec", Type: TypeVector, Nullable: true, VectorDims: 4, SourceColumn: "summary"},
		},
		PrimaryKey: []string{"doc_id"},
	}, 4)
}

// plantTruncatedRow writes a row with its managed truncation sidecars set directly,
// bypassing CommitData. That is not a shortcut around the write path — the write
// path needs a model the emulator does not register. The values planted here are the
// ones a real ML.PREDICT would have written, and what is under test is everything
// downstream of them.
//
// A nil count plants SQL NULL, which is the "never measured" case: the column is
// nullable so a row predating the recorded count stays distinguishable.
func plantTruncatedRow(t *testing.T, s *Store, tbl *Table, docID string, counts map[string]*int64) {
	t.Helper()
	ctx := context.Background()
	client, err := s.dataPlane(ctx, emuDBPath())
	if err != nil {
		t.Fatalf("data-plane client: %v", err)
	}
	cols := []string{"EnterpriseId", "DatasetId", "doc_id"}
	vals := []any{tbl.EnterpriseID, tbl.DatasetID, docID}
	for _, vc := range []string{"body_vec", "summary_vec"} {
		count, truncated := counts[vc]
		cols = append(cols, ManagedTruncatedColumn(vc), ManagedTokenCountColumn(vc))
		vals = append(vals, truncated, spanner.NullInt64{Int64: derefOrZero(count), Valid: count != nil})
	}
	if _, err := client.Apply(ctx, []*spanner.Mutation{
		spanner.InsertOrUpdate(tbl.PhysicalName, cols, vals),
	}); err != nil {
		t.Fatalf("plant %s: %v", docID, err)
	}
}

func derefOrZero(p *int64) int64 {
	if p == nil {
		return 0
	}
	return *p
}

func i64(n int64) *int64 { return &n }

// readPlantedTruncations runs the real read path — the same call CommitData makes
// after a managed write — inside a read-write transaction.
func readPlantedTruncations(t *testing.T, s *Store, res Resolver, tbl *Table, docID string, generated []ColumnDecl) []Truncation {
	t.Helper()
	ctx := context.Background()
	client, err := s.dataPlane(ctx, emuDBPath())
	if err != nil {
		t.Fatalf("data-plane client: %v", err)
	}
	var out []Truncation
	if _, err := client.ReadWriteTransaction(ctx, func(ctx context.Context, txn *spanner.ReadWriteTransaction) error {
		got, rerr := s.readTruncations(ctx, txn, res, tbl.EnterpriseID, tbl.DatasetID, tbl,
			RowOp{Table: tbl.LogicalName, Type: OpUpsert, Row: map[string]any{"doc_id": docID}}, generated)
		if rerr != nil {
			return rerr
		}
		out = got
		return nil
	}); err != nil {
		t.Fatalf("readTruncations: %v", err)
	}
	return out
}

// §2.3 — THE RECORDED COUNT REACHES THE REPORT. Before the fix this read yielded
// TokenCount == 0 for a row whose sidecar held a real number: the statement never
// selected the column and the decode never looked for it, which is exactly what
// prod reported — `0 tokens submitted` on content the model had measured.
func TestEmuTruncationCarriesTheTokenCount(t *testing.T) {
	s := newEmuStore(t)
	mustInsert(t, s, "e1", "acme.prod")
	docs := declareEmuTwoVectorDocs(t, s, "e1", "acme.prod")
	res := NewResolver([]*Table{docs})

	plantTruncatedRow(t, s, docs, "d1", map[string]*int64{"body_vec": i64(41234)})

	got := readPlantedTruncations(t, s, res, docs, "d1", docs.Columns[3:4])
	if len(got) != 1 {
		t.Fatalf("read %d truncations, want 1: %+v", len(got), got)
	}
	if got[0].TokenCount != 41234 {
		t.Errorf("TokenCount = %d, want 41234 — a truncation reported without its count tells the caller to split and withholds the basis for deciding how",
			got[0].TokenCount)
	}
	if got[0].Column != "body_vec" || got[0].PrimaryKey["doc_id"] != "d1" {
		t.Errorf("truncation = %+v, want body_vec on doc d1", got[0])
	}
}

// §2.4 — EACH COLUMN REPORTS ITS OWN COUNT. This is the failure the fix could
// introduce and the reason the check stopped OR-ing columns together: a count
// attributed to the wrong column sends the caller to split the wrong text, and it
// would look entirely plausible in a receipt.
//
// The two counts are deliberately far apart and neither is a prefix of the other,
// so a swap cannot pass by coincidence.
func TestEmuTruncationAttributesCountsPerColumn(t *testing.T) {
	s := newEmuStore(t)
	mustInsert(t, s, "e1", "acme.prod")
	docs := declareEmuTwoVectorDocs(t, s, "e1", "acme.prod")
	res := NewResolver([]*Table{docs})

	plantTruncatedRow(t, s, docs, "d2", map[string]*int64{
		"body_vec":    i64(41234),
		"summary_vec": i64(9871),
	})

	got := readPlantedTruncations(t, s, res, docs, "d2", docs.Columns[3:5])
	if len(got) != 2 {
		t.Fatalf("read %d truncations, want 2: %+v", len(got), got)
	}
	want := map[string]int64{"body_vec": 41234, "summary_vec": 9871}
	for _, tr := range got {
		w, ok := want[tr.Column]
		if !ok {
			t.Errorf("unexpected column %q in %+v", tr.Column, tr)
			continue
		}
		if tr.TokenCount != w {
			t.Errorf("%s reported %d tokens, want %d — one column's count was attributed to another",
				tr.Column, tr.TokenCount, w)
		}
		delete(want, tr.Column)
	}
	for col := range want {
		t.Errorf("%s truncated but was not reported", col)
	}
}

// §2.2 — UNMEASURED IS NOT ZERO-BY-ACCIDENT. A truncated column whose recorded
// count is NULL — a row predating the recorded count, or a model that reported no
// statistics — decodes to zero, which the field documents as NOT MEASURED. That is
// only defensible because a real truncation cannot have measured zero tokens: the
// model shortened something, so whatever it counted was positive.
//
// The column beside it is measured in the same read, so this also pins that a NULL
// in one column does not erase its neighbour's number.
func TestEmuTruncationUnmeasuredCountIsZero(t *testing.T) {
	s := newEmuStore(t)
	mustInsert(t, s, "e1", "acme.prod")
	docs := declareEmuTwoVectorDocs(t, s, "e1", "acme.prod")
	res := NewResolver([]*Table{docs})

	plantTruncatedRow(t, s, docs, "d3", map[string]*int64{
		"body_vec":    nil, // truncated, count never recorded
		"summary_vec": i64(9871),
	})

	got := readPlantedTruncations(t, s, res, docs, "d3", docs.Columns[3:5])
	if len(got) != 2 {
		t.Fatalf("read %d truncations, want 2: %+v", len(got), got)
	}
	for _, tr := range got {
		switch tr.Column {
		case "body_vec":
			if tr.TokenCount != 0 {
				t.Errorf("an unrecorded count decoded to %d, want 0 (not measured)", tr.TokenCount)
			}
		case "summary_vec":
			if tr.TokenCount != 9871 {
				t.Errorf("summary_vec reported %d tokens, want 9871; a NULL beside it must not erase it", tr.TokenCount)
			}
		}
	}
}
