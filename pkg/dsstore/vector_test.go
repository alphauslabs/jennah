package dsstore

import (
	"errors"
	"strings"
	"testing"

	"cloud.google.com/go/spanner"
	"github.com/alphauslabs/jennah/pkg/agentstore"
)

// The duplicated model constants must stay equal to the memory plane's. They are
// duplicated rather than imported because the two data surfaces are peers, but a
// silent divergence would mean the application plane invoking a model that does
// not exist — or worse, a different one.
func TestEmbeddingConstantsMatchMemoryPlane(t *testing.T) {
	if embeddingModelName != agentstore.EmbeddingModelName {
		t.Errorf("model name %q != memory plane's %q", embeddingModelName, agentstore.EmbeddingModelName)
	}
}

func vectorCatalog(dims int64, source string) Resolver {
	return NewResolver([]*Table{{
		EnterpriseID: "e1", DatasetID: "acme.prod", LogicalName: "docs",
		PhysicalName: MintTableName("e1", "acme.prod", "docs"),
		Status:       SchemaReady,
		PrimaryKey:   []string{"doc_id"},
		Columns: []ColumnDecl{
			{Name: "doc_id", Type: TypeString},
			{Name: "body", Type: TypeString, Nullable: true},
			{Name: "lang", Type: TypeString, Nullable: true},
			{Name: "embedding", Type: TypeVector, Nullable: true, VectorDims: dims, SourceColumn: source},
		},
	}})
}

func vec(n int) []float32 { return make([]float32, n) }

// The KNN statement is clamped like every other, and every caller value binds.
func TestVectorSearchIsClamped(t *testing.T) {
	res := vectorCatalog(8, "body")
	for _, tc := range []struct {
		name string
		vq   *VectorQuery
	}{
		{"supplied vector", &VectorQuery{Table: "docs", Column: "embedding", Embedding: vec(8)}},
		// The query text is embedded in its OWN statement now
		// (fix-query-embedding-per-row), so what this case checks is that a query-text
		// request still compiles to the same clamped, fully-bound search. The text
		// itself no longer reaches this statement at all.
		{"query text (vector resolved separately)", &VectorQuery{Table: "docs", Column: "embedding", QueryText: "find me"}},
		{"with predicates", &VectorQuery{Table: "docs", Column: "embedding", Embedding: vec(8),
			Where: []Predicate{{Column: "lang", Op: OpEquals, Value: "english-lang-value"}}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stmt, err := CompileVectorSearch(res, "e1", "acme.prod", tc.vq, 8, vec(8))
			if err != nil {
				t.Fatalf("compile: %v", err)
			}
			assertClamped(t, stmt.SQL, stmt.Params)
			assertNoCallerStrings(t, stmt.SQL, "find me", "english-lang-value")
			if !strings.Contains(stmt.SQL, "COSINE_DISTANCE") {
				t.Errorf("ranking is not exact COSINE_DISTANCE:\n%s", stmt.SQL)
			}
		})
	}
}

// §6.3: a predicate is evaluated in the WHERE, BEFORE ranking — never as a
// post-filter over an already-ranked, already-limited set. The difference is
// visible in the statement's structure, so it is asserted there.
func TestVectorPredicatesRankAfterFiltering(t *testing.T) {
	stmt, err := CompileVectorSearch(vectorCatalog(8, ""), "e1", "acme.prod", &VectorQuery{
		Table: "docs", Column: "embedding", Embedding: vec(8), Limit: 5,
		Where: []Predicate{{Column: "lang", Op: OpEquals, Value: "en"}},
	}, 0, vec(8))
	if err != nil {
		t.Fatalf("compile: %v", err)
	}
	whereAt := strings.Index(stmt.SQL, " WHERE ")
	orderAt := strings.Index(stmt.SQL, " ORDER BY ")
	limitAt := strings.Index(stmt.SQL, " LIMIT ")
	if whereAt < 0 || orderAt < 0 || limitAt < 0 {
		t.Fatalf("statement is missing a clause:\n%s", stmt.SQL)
	}
	if !(whereAt < orderAt && orderAt < limitAt) {
		t.Fatalf("clauses are out of order; the filter must narrow BEFORE the ranking:\n%s", stmt.SQL)
	}
	// The predicate must be inside the WHERE, not wrapped around the ranked set.
	if !strings.Contains(stmt.SQL[whereAt:orderAt], "lang") {
		t.Errorf("the predicate is not in the WHERE; it would post-filter a ranked set:\n%s", stmt.SQL)
	}
	// A NULL embedding cannot be ranked and is excluded in the same WHERE.
	if !strings.Contains(stmt.SQL[whereAt:orderAt], "IS NOT NULL") {
		t.Errorf("NULL embeddings are not excluded before ranking:\n%s", stmt.SQL)
	}
}

// §6.4: a query vector whose width differs from the column's is refused, so a
// later re-embed is detectable instead of silently returning confident nonsense.
func TestQueryVectorWidthIsChecked(t *testing.T) {
	res := vectorCatalog(8, "body")
	for _, w := range []int{4, 7, 9, 16} {
		_, err := CompileVectorSearch(res, "e1", "acme.prod",
			&VectorQuery{Table: "docs", Column: "embedding", Embedding: vec(w)}, 8, vec(8))
		if !errors.Is(err, ErrInvalidQuery) {
			t.Errorf("query vector of width %d against a width-8 column: err = %v, want refusal", w, err)
		}
	}
	if _, err := CompileVectorSearch(res, "e1", "acme.prod",
		&VectorQuery{Table: "docs", Column: "embedding", Embedding: vec(8)}, 8, vec(8)); err != nil {
		t.Errorf("matching width was refused: %v", err)
	}
}

// query_text requires the column to declare a source column: the platform will not
// guess which model to embed a query with for vectors it did not produce.
func TestQueryTextRequiresASourceColumn(t *testing.T) {
	if _, err := CompileVectorSearch(vectorCatalog(8, ""), "e1", "acme.prod",
		&VectorQuery{Table: "docs", Column: "embedding", QueryText: "hello"}, 8, vec(8)); !errors.Is(err, ErrInvalidQuery) {
		t.Errorf("query_text against a caller-supplied-only column: err = %v, want refusal", err)
	}
	// Exactly one of embedding / query_text.
	for _, vq := range []*VectorQuery{
		{Table: "docs", Column: "embedding"},
		{Table: "docs", Column: "embedding", Embedding: vec(8), QueryText: "both"},
	} {
		if _, err := CompileVectorSearch(vectorCatalog(8, "body"), "e1", "acme.prod", vq, 8, vec(8)); err == nil {
			t.Error("accepted a vector section with neither or both of embedding/query_text")
		}
	}
	// A non-vector column cannot be ranked.
	if _, err := CompileVectorSearch(vectorCatalog(8, "body"), "e1", "acme.prod",
		&VectorQuery{Table: "docs", Column: "body", Embedding: vec(8)}, 8, vec(8)); !errors.Is(err, ErrColumnNotFound) {
		t.Error("accepted a ranking over a non-vector column")
	}
}

// §6.5: the three-way branch, asserted directly.
func TestDualEmbeddingPath(t *testing.T) {
	managed := vectorCatalog(8, "body")
	callerOnly := vectorCatalog(8, "")
	tblManaged, _ := managed.Table("docs")
	tblCallerOnly, _ := callerOnly.Table("docs")

	// SUPPLIED -> stored as given; nothing to generate, so the mutation path.
	gen, err := planVectors(tblManaged, RowOp{Table: "docs", Type: OpInsert,
		Row: map[string]any{"doc_id": "d1", "body": "x", "embedding": vec(8)}})
	if err != nil {
		t.Fatalf("supplied vector: %v", err)
	}
	if len(gen) != 0 {
		t.Errorf("a supplied vector still asked the model to generate; it must be stored as given")
	}

	// OMITTED + source column -> generated.
	gen, err = planVectors(tblManaged, RowOp{Table: "docs", Type: OpInsert,
		Row: map[string]any{"doc_id": "d1", "body": "x"}})
	if err != nil {
		t.Fatalf("managed generation: %v", err)
	}
	if len(gen) != 1 || gen[0].Name != "embedding" {
		t.Fatalf("expected one generated column, got %v", gen)
	}

	// OMITTED + NO source column -> typed error, never a silent NULL.
	_, err = planVectors(tblCallerOnly, RowOp{Table: "docs", Type: OpInsert,
		Row: map[string]any{"doc_id": "d1", "body": "x"}})
	if !errors.Is(err, ErrVectorRequired) {
		t.Fatalf("omitted vector on a caller-supplied-only column: err = %v, want ErrVectorRequired", err)
	}

	// A supplied vector is dimension-checked too, not only the generated path.
	_, err = planVectors(tblManaged, RowOp{Table: "docs", Type: OpInsert,
		Row: map[string]any{"doc_id": "d1", "body": "x", "embedding": vec(16)}})
	if !errors.Is(err, ErrInvalidQuery) {
		t.Fatalf("supplied vector of the wrong width: err = %v, want refusal", err)
	}
}

// The managed insert invokes the model ONCE per column and reads its vector AND
// statistics from that same row — referencing it twice would bill twice.
func TestManagedInsertInvokesTheModelOnce(t *testing.T) {
	res := vectorCatalog(8, "body")
	tbl, _ := res.Table("docs")
	gen, err := planVectors(tbl, RowOp{Table: "docs", Type: OpUpsert, Row: map[string]any{"doc_id": "d1", "body": "hello"}})
	if err != nil {
		t.Fatalf("plan: %v", err)
	}
	stmt, err := CompileManagedInsert(res, "e1", "acme.prod", "docs", OpUpsert,
		map[string]any{"doc_id": "d1", "body": "hello"}, gen)
	if err != nil {
		t.Fatalf("compile: %v", err)
	}
	if n := strings.Count(stmt.SQL, "ML.PREDICT"); n != 1 {
		t.Errorf("ML.PREDICT appears %d times for one column; it must be invoked once:\n%s", n, stmt.SQL)
	}
	for _, want := range []string{"embeddings.values", "embeddings.statistics.truncated", "embeddings.statistics.token_count"} {
		if !strings.Contains(stmt.SQL, want) {
			t.Errorf("the managed insert does not read %s from the model's row:\n%s", want, stmt.SQL)
		}
	}
	// The clamp columns are written as key VALUES, bound.
	if !strings.Contains(stmt.SQL, "EnterpriseId, DatasetId") {
		t.Errorf("the managed insert does not write the clamp columns:\n%s", stmt.SQL)
	}
	assertNoCallerStrings(t, stmt.SQL, "hello")

	// §7.4b: the target is the CATALOG-MINTED name, not the caller's logical one.
	//
	// A substring check cannot express this — a minted name ends with the logical
	// name by construction (t_<hash>_docs), so searching for "docs" always matches.
	// The real property is that the table reference IS the minted name, so assert
	// that directly.
	const prefix = "INSERT OR UPDATE INTO "
	at := strings.Index(stmt.SQL, prefix)
	if at < 0 {
		t.Fatalf("not an INSERT OR UPDATE:\n%s", stmt.SQL)
	}
	rest := stmt.SQL[at+len(prefix):]
	ref := rest
	if i := strings.IndexAny(rest, " \n\t("); i >= 0 {
		ref = rest[:i]
	}
	if ref != tbl.PhysicalName {
		t.Errorf("the managed insert targets %q, want the catalog-minted %q:\n%s", ref, tbl.PhysicalName, stmt.SQL)
	}
}

// A managed vector column must not change what the OPERATION means: an INSERT
// compiles to an INSERT and still collides on a duplicate key, an UPSERT merges.
//
// This is the compile-level half of the property. The mutation path settles its own
// half on the emulator (TestEmuCommitIsAtomic, on a table with no vector column),
// and the duplicate key actually being REFUSED by the managed statement can only be
// observed live, since the emulator registers no embedding model — `jennah
// spike-embed` is where that half runs. What is checkable here is the verb, which is
// the whole of what went wrong: the statement was INSERT OR UPDATE unconditionally,
// so an insert into a managed-vector table silently overwrote instead of failing.
func TestManagedInsertVerbFollowsTheOperation(t *testing.T) {
	res := vectorCatalog(8, "body")
	tbl, _ := res.Table("docs")
	row := map[string]any{"doc_id": "d1", "body": "hello"}

	for _, tc := range []struct {
		op   OpType
		want string
		deny string
	}{
		{op: OpInsert, want: "INSERT INTO " + tbl.PhysicalName, deny: "INSERT OR UPDATE"},
		{op: OpUpsert, want: "INSERT OR UPDATE INTO " + tbl.PhysicalName},
	} {
		gen, err := planVectors(tbl, RowOp{Table: "docs", Type: tc.op, Row: row})
		if err != nil {
			t.Fatalf("%s: plan: %v", tc.op, err)
		}
		stmt, err := CompileManagedInsert(res, "e1", "acme.prod", "docs", tc.op, row, gen)
		if err != nil {
			t.Fatalf("%s: compile: %v", tc.op, err)
		}
		if !strings.HasPrefix(stmt.SQL, tc.want) {
			t.Errorf("%s compiled to a statement not starting with %q:\n%s", tc.op, tc.want, stmt.SQL)
		}
		if tc.deny != "" && strings.Contains(stmt.SQL, tc.deny) {
			t.Errorf("%s compiled to %q — a managed vector must not turn an insert into an upsert:\n%s",
				tc.op, tc.deny, stmt.SQL)
		}
	}

	// UPDATE and DELETE select by predicate and generate no vector, so neither is a
	// statement this compiler can render. Refused rather than defaulted to a write.
	for _, op := range []OpType{OpUpdate, OpDelete, OpType("BOGUS"), OpType("")} {
		gen, err := planVectors(tbl, RowOp{Table: "docs", Type: OpUpsert, Row: row})
		if err != nil {
			t.Fatalf("plan: %v", err)
		}
		if _, err := CompileManagedInsert(res, "e1", "acme.prod", "docs", op, row, gen); !errors.Is(err, ErrInvalidQuery) {
			t.Errorf("operation %q: err = %v, want ErrInvalidQuery", op, err)
		}
	}
}

// The truncation check is clamped and keyed, so it can only ever read back the row
// this commit just wrote.
func TestTruncationCheckIsClamped(t *testing.T) {
	res := vectorCatalog(8, "body")
	tbl, _ := res.Table("docs")
	stmt, err := CompileTruncationCheck(res, "e1", "acme.prod", "docs", tbl.Columns[3:4], map[string]any{"doc_id": "d1"})
	if err != nil {
		t.Fatalf("compile: %v", err)
	}
	assertClamped(t, stmt.SQL, stmt.Params)
	assertNoCallerStrings(t, stmt.SQL, "d1")
	if !strings.Contains(stmt.SQL, ManagedTruncatedColumn("embedding")) {
		t.Errorf("the check does not read the managed truncation column:\n%s", stmt.SQL)
	}
}

// twoVectorCatalog declares a table carrying TWO managed vector columns, each
// generated from its own source. One vector column cannot show whether a count is
// attributed to the right column, which is the whole risk in reading counts back.
func twoVectorCatalog() Resolver {
	return NewResolver([]*Table{{
		EnterpriseID: "e1", DatasetID: "acme.prod", LogicalName: "docs",
		PhysicalName: MintTableName("e1", "acme.prod", "docs"),
		Status:       SchemaReady,
		PrimaryKey:   []string{"doc_id"},
		Columns: []ColumnDecl{
			{Name: "doc_id", Type: TypeString},
			{Name: "body", Type: TypeString, Nullable: true},
			{Name: "summary", Type: TypeString, Nullable: true},
			{Name: "body_vec", Type: TypeVector, Nullable: true, VectorDims: 8, SourceColumn: "body"},
			{Name: "summary_vec", Type: TypeVector, Nullable: true, VectorDims: 8, SourceColumn: "summary"},
		},
	}})
}

// fix-truncation-token-count §2.1 — THE CHECK READS THE COUNT, PER COLUMN.
//
// Before this change the statement answered one question for the whole row — "did
// anything truncate?" — by OR-ing every managed column's flag into a single boolean,
// and never selected the token count that CompileManagedInsert had already stored
// beside the flag. The number sat in the row and nothing read it, which is why the
// receipt reported `token_count: 0` for content the model had measured; the defect
// survived add-vector-chunk-fidelity because the write path was tested and the read
// path was not.
//
// Two things are pinned here, and the second is the one that could go wrong
// silently: that the count is selected at all, and that each column's pair is
// selected SEPARATELY rather than collapsed, so no count can be reported against a
// column that did not produce it.
func TestTruncationCheckSelectsPerColumnPairs(t *testing.T) {
	res := twoVectorCatalog()
	tbl, _ := res.Table("docs")
	stmt, err := CompileTruncationCheck(res, "e1", "acme.prod", "docs", tbl.Columns[3:5], map[string]any{"doc_id": "d1"})
	if err != nil {
		t.Fatalf("compile: %v", err)
	}
	for _, col := range []string{
		ManagedTruncatedColumn("body_vec"), ManagedTokenCountColumn("body_vec"),
		ManagedTruncatedColumn("summary_vec"), ManagedTokenCountColumn("summary_vec"),
	} {
		if !strings.Contains(stmt.SQL, col) {
			t.Errorf("the check does not read %s:\n%s", col, stmt.SQL)
		}
	}
	// No OR: a count cannot be collapsed across columns, so the flag must not be
	// either — they are read as one pair per column, in the order passed.
	if strings.Contains(stmt.SQL, " OR ") {
		t.Errorf("the check still collapses columns; a per-column count cannot survive that:\n%s", stmt.SQL)
	}
	sel := stmt.SQL[:strings.Index(stmt.SQL, " FROM ")]
	first, second := strings.Index(sel, TokenCountAlias(0)), strings.Index(sel, TokenCountAlias(1))
	if first < 0 || second < 0 || first > second {
		t.Errorf("the count aliases are not projected in the order the columns were passed:\n%s", sel)
	}
	// The count is NOT IFNULL-ed: an unmeasured count has to stay distinguishable
	// from a measured one at the decode, which is where the distinction is handled.
	if strings.Contains(sel, "IFNULL("+"r0."+ManagedTokenCountColumn("body_vec")) {
		t.Errorf("the count is coalesced in SQL, which hides the never-measured case:\n%s", sel)
	}
}

// A managed vector column brings exactly two managed columns, and a
// caller-supplied-only one brings none — the cost belongs to the table that opted
// into managed embedding, not to every table.
func TestManagedColumnsOnlyForGeneratedVectors(t *testing.T) {
	withSource := []ColumnDecl{{Name: "v", Type: TypeVector, VectorDims: 8, SourceColumn: "body"}}
	if got := ManagedColumnsFor(withSource); len(got) != 2 {
		t.Errorf("managed columns = %d, want 2", len(got))
	}
	noSource := []ColumnDecl{{Name: "v", Type: TypeVector, VectorDims: 8}}
	if got := ManagedColumnsFor(noSource); len(got) != 0 {
		t.Errorf("a caller-supplied-only column brought %d managed columns, want 0", len(got))
	}
}

// Absent and explicitly-NULL are different inputs with different meanings, and
// conflating them would make a nullable vector column unusable: every
// insert-now-embed-later row would be refused.
func TestAbsentAndExplicitNullDiffer(t *testing.T) {
	tbl, _ := vectorCatalog(8, "").Table("docs")

	// ABSENT -> refused. The row would be written unsearchable for a reason the
	// caller cannot see.
	if _, err := planVectors(tbl, RowOp{Table: "docs", Type: OpInsert,
		Row: map[string]any{"doc_id": "d1"}}); !errors.Is(err, ErrVectorRequired) {
		t.Errorf("absent vector: err = %v, want ErrVectorRequired", err)
	}
	// EXPLICIT NULL -> accepted. The caller named the column and said so.
	if _, err := planVectors(tbl, RowOp{Table: "docs", Type: OpInsert,
		Row: map[string]any{"doc_id": "d1", "embedding": nil}}); err != nil {
		t.Errorf("explicit null vector was refused: %v", err)
	}
	// A MANAGED column takes the generation path when absent, and honours an
	// explicit null too — saying "no vector" must not be overridden by the model.
	managed, _ := vectorCatalog(8, "body").Table("docs")
	gen, err := planVectors(managed, RowOp{Table: "docs", Type: OpInsert,
		Row: map[string]any{"doc_id": "d1", "body": "x", "embedding": nil}})
	if err != nil {
		t.Fatalf("explicit null on a managed column: %v", err)
	}
	if len(gen) != 0 {
		t.Error("an explicit null on a managed column still invoked the model; the caller said there is no vector")
	}
}

// A default projection includes the platform-MANAGED truncation columns and
// excludes the vector. Both halves are deliberate and neither is obvious, so both
// are pinned: the vector is excluded because it is large and rarely wanted, while
// the truncation flag is included because "this row's embedding is incomplete" is
// exactly what a caller needs told without knowing to ask for it.
//
// This came out of the live run (§1.3): the emitted projection was 5 columns wide
// where the spike harness assumed 2, which made a harness bug look like a product
// failure. Pinning the rule here means a change to it shows up as a real failure.
func TestDefaultProjectionIncludesManagedColumns(t *testing.T) {
	tbl := &Table{
		EnterpriseID: "e1", DatasetID: "acme.prod", LogicalName: "docs",
		PhysicalName: MintTableName("e1", "acme.prod", "docs"),
		Status:       SchemaReady,
		PrimaryKey:   []string{"doc_id"},
		Columns: []ColumnDecl{
			{Name: "doc_id", Type: TypeString},
			{Name: "body", Type: TypeString, Nullable: true},
			{Name: "embedding", Type: TypeVector, Nullable: true, VectorDims: 8, SourceColumn: "body"},
			{Name: ManagedTruncatedColumn("embedding"), Type: TypeBool, Nullable: true, Managed: true},
			{Name: ManagedTokenCountColumn("embedding"), Type: TypeInt64, Nullable: true, Managed: true},
		},
	}
	res := NewResolver([]*Table{tbl})

	for _, tc := range []struct {
		name string
		sql  func() (spanner.Statement, error)
	}{
		{"relational", func() (spanner.Statement, error) {
			return CompileSelect(res, "e1", "acme.prod", &Query{Table: "docs"})
		}},
		{"vector", func() (spanner.Statement, error) {
			return CompileVectorSearch(res, "e1", "acme.prod",
				&VectorQuery{Table: "docs", Column: "embedding", Embedding: vec(8)}, 8, vec(8))
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stmt, err := tc.sql()
			if err != nil {
				t.Fatalf("compile: %v", err)
			}
			sel := stmt.SQL[:strings.Index(stmt.SQL, " FROM ")]
			if !strings.Contains(sel, ManagedTruncatedColumn("embedding")) {
				t.Errorf("the truncation flag is not projected; a caller cannot tell an incomplete embedding from a complete one:\n%s", sel)
			}
			// The vector itself stays out of the projection.
			//
			// The ranking expression legitimately NAMES the vector —
			// COSINE_DISTANCE(r0.embedding, @p) — so it must be removed before this
			// check, or the assertion fires on the one place the column is supposed
			// to appear.
			cols := sel
			if i := strings.Index(cols, "COSINE_DISTANCE("); i >= 0 {
				cols = cols[:i]
			}
			if strings.Contains(cols, "embedding,") || strings.HasSuffix(strings.TrimSpace(cols), "embedding") {
				t.Errorf("the vector column is projected by default:\n%s", sel)
			}
		})
	}
}

// THE REGRESSION fix-query-embedding-per-row EXISTS TO PREVENT (task 3.1): no search
// statement may reference the embedding model.
//
// This plane built the defect independently of the memory plane, and carried a
// comment asserting the model was "invoked ONCE, not per row" while Spanner planned
// it with execution_method: Row. Measured against the identically-shaped memory-plane
// statement on live db0001: 1,518 rows scanned took 39.7s and 5,183 took 132s, linear
// at ~26ms per row. Reshaping as a single uncorrelated scalar subquery measured 127s.
//
// Structural rather than a latency assertion, for the reason the memory plane's twin
// gives: a latency test needs a large table, real model calls, and a threshold that
// becomes a flake. A statement that cannot name the model cannot be planned per row.
func TestVectorSearchNamesNoModel(t *testing.T) {
	res := vectorCatalog(8, "body")
	for _, tc := range []struct {
		name string
		vq   *VectorQuery
	}{
		{"supplied vector", &VectorQuery{Table: "docs", Column: "embedding", Embedding: vec(8)}},
		{"query text", &VectorQuery{Table: "docs", Column: "embedding", QueryText: "find me"}},
	} {
		stmt, err := CompileVectorSearch(res, "e1", "acme.prod", tc.vq, 8, vec(8))
		if err != nil {
			t.Fatalf("%s: compile: %v", tc.name, err)
		}
		for _, forbidden := range []string{"ML.PREDICT", embeddingModelName} {
			if strings.Contains(stmt.SQL, forbidden) {
				t.Errorf("%s: the search names %q. A search statement that references the "+
					"embedding model is evaluated per scanned row (measured: ~26ms x rows). "+
					"Resolve the query vector with CompileQueryEmbedding and bind it.:\n%s",
					tc.name, forbidden, stmt.SQL)
			}
		}
	}

	// The WRITE path still embeds inline, so this cannot be misread as "remove
	// ML.PREDICT from everything" (task 3.3). There the model sits in a statement that
	// scans no table, so it runs once per row written.
	tbl, _ := res.Table("docs")
	gen, err := planVectors(tbl, RowOp{Table: "docs", Type: OpUpsert, Row: map[string]any{"doc_id": "d1", "body": "hello"}})
	if err != nil {
		t.Fatalf("plan: %v", err)
	}
	ins, err := CompileManagedInsert(res, "e1", "acme.prod", "docs", OpUpsert,
		map[string]any{"doc_id": "d1", "body": "hello"}, gen)
	if err != nil {
		t.Fatalf("compile managed insert: %v", err)
	}
	if !strings.Contains(ins.SQL, "ML.PREDICT") {
		t.Errorf("the managed write no longer embeds inline; a row and its embedding must be "+
			"written in one statement:\n%s", ins.SQL)
	}
}

// The query-embedding statement reads no table, which is what makes its absent
// tenant clamp correct rather than missing: there is no row for a clamp to select.
func TestQueryEmbeddingReadsNoTable(t *testing.T) {
	for _, hostile := range []string{`x' OR '1'='1`, `'); DROP TABLE t_x; --`, "@queryText-injected"} {
		stmt := CompileQueryEmbedding(hostile)
		if stmt.Params["queryText"] != hostile {
			t.Errorf("query text %q is not bound (got %v)", hostile, stmt.Params["queryText"])
		}
		if strings.Contains(stmt.SQL, hostile) {
			t.Errorf("query text %q was interpolated into the SQL:\n%s", hostile, stmt.SQL)
		}
		// No table, no clamp needed. Physical dataset tables are all t_-prefixed.
		if strings.Contains(stmt.SQL, "t_") || strings.Contains(stmt.SQL, "FROM t") {
			t.Errorf("the query-embedding statement reaches a dataset table:\n%s", stmt.SQL)
		}
		if n := strings.Count(stmt.SQL, "ML.PREDICT"); n != 1 {
			t.Errorf("query embedding invokes ML.PREDICT %d times, want 1:\n%s", n, stmt.SQL)
		}
		if !strings.Contains(stmt.SQL, taskTypeQuery) {
			t.Errorf("query embedding does not pass task_type %s:\n%s", taskTypeQuery, stmt.SQL)
		}
		if n := len(stmt.Params); n != 1 {
			t.Errorf("query embedding binds %d parameters, want exactly the query text: %v", n, stmt.Params)
		}
	}
}
