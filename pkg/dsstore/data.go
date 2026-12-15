package dsstore

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"sort"
	"strings"
	"time"

	"cloud.google.com/go/spanner"
	"github.com/golang/glog"
	"google.golang.org/api/iterator"
	"google.golang.org/grpc/codes"
)

// The row transport (add-app-datastore §5.3/§5.4): data:commit and data:query
// over a dataset's application tables.
//
// WRITES TAKE TWO SHAPES, and the split is deliberate rather than incidental:
//
//   - INSERT and UPSERT go through Spanner MUTATIONS, addressed by key. A mutation
//     carries the clamp as part of the row's KEY VALUES, so it can only ever land
//     inside the caller's own slice — there is no WHERE clause to forget, and no
//     query text at all, hence no injection surface to reason about.
//   - UPDATE and DELETE go through compiled DML, because they select rows by
//     PREDICATE and a mutation can only address an exact key. Those carry the clamp
//     as a bound WHERE term (see query.go), which is why the compiler exists and
//     why it has an adversarial test.
//
// Using mutations wherever they suffice keeps the compiled-DML surface as small as
// it can be, which is the surface an attacker would have to get through.

// OpType is the kind of a row operation.
type OpType string

const (
	OpInsert OpType = "INSERT"
	OpUpsert OpType = "UPSERT"
	OpUpdate OpType = "UPDATE"
	OpDelete OpType = "DELETE"
)

// RowOp is one structured row operation in a commit.
type RowOp struct {
	Table string
	Type  OpType
	// Row maps logical column names to values, for INSERT/UPSERT/UPDATE.
	Row map[string]any
	// Where selects rows for UPDATE/DELETE, combined conjunctively with the clamp.
	Where []Predicate
	// AllRows is the caller's statement that an UPDATE or DELETE is meant to affect
	// every row of the table in the dataset. Required when Where is empty and
	// refused otherwise (require-explicit-all-rows): with no predicates the compiled
	// statement is bounded only by the clamp, so an empty Where that was lost rather
	// than intended would rewrite or clear the table.
	AllRows bool
	// Expect makes this operation's OWN effect a precondition of the whole commit.
	// Nil is no precondition, which is how every operation behaved before the
	// field existed. A POINTER rather than a value because an exact count of zero
	// is a real precondition — assert-absence — and must be distinguishable from
	// "no precondition", exactly as it must on the wire.
	Expect *RowExpectation
	// SetExpressions maps logical column names to assignments computed from that
	// column's own current value. UPDATE only; see ColumnExpression.
	//
	// A SECOND MAP beside Row rather than a variant within it, which makes it a
	// second door into the SET clause. Every refusal Row's path applies -
	// tenancy column, platform-managed column, unknown column - must apply here
	// too, which is why both go through columnWritable rather than each
	// re-deriving the rule.
	SetExpressions map[string]ColumnExpression
}

// ErrArithmeticOverflow is an expression whose result the column's type cannot
// represent. The whole commit aborted and nothing was written - in particular
// nothing wrapped or saturated, which is the outcome the type restriction and this
// classification exist together to prevent.
//
// Classified here rather than left to the backend's raw error because the service's
// default mapping is Internal with a generic message, and "the request could not be
// completed" tells a caller nothing about a counter that hit its ceiling. The wrap
// adds the table and the columns responsible, which Spanner's own message
// ("int64 overflow: <a> + <b>") does not name.
var ErrArithmeticOverflow = errors.New("arithmetic result exceeds the column's range")

// ErrInvalidJSON is a JSON column value the backend refused to parse, most often
// a number that cannot be stored as a double without losing precision. The whole
// commit was refused and nothing was written.
//
// Classified because the service's default mapping is Internal, which a
// retrying caller reads as transient. The refusal is deterministic: the same
// document fails the same way on every attempt, so the caller must change it.
var ErrInvalidJSON = errors.New("a JSON value could not be stored")

// jsonNumberRe extracts the refused number from Spanner's JSON parse error. The
// number is the caller's own data, so naming it discloses nothing.
var jsonNumberRe = regexp.MustCompile(`Input number: (\S+) cannot round-trip`)

// classifyJSON converts the backend's JSON parse refusal into ErrInvalidJSON.
// The backend's message is not forwarded: it can echo generated SQL.
func classifyJSON(err error) error {
	if err == nil {
		return nil
	}
	if c := spanner.ErrCode(err); c != codes.OutOfRange && c != codes.InvalidArgument {
		return err
	}
	msg := err.Error()
	if !strings.Contains(msg, "parsing JSON") && !strings.Contains(msg, "JSON literal") {
		return err
	}
	if m := jsonNumberRe.FindStringSubmatch(msg); m != nil {
		return fmt.Errorf("%w: the number %s cannot be stored as a double without losing precision; send it with at most 17 significant digits, or as a string",
			ErrInvalidJSON, m[1])
	}
	return fmt.Errorf("%w: the backend refused to parse it", ErrInvalidJSON)
}

// ExprOp is the arithmetic a ColumnExpression applies.
type ExprOp string

const (
	ExprAdd      ExprOp = "ADD"
	ExprSubtract ExprOp = "SUBTRACT"
)

// ColumnExpression assigns a column its own current value combined with one
// bound literal: `column = column ± Operand`.
//
// Closed by construction rather than by validation: one column reference, one
// operator from a two-value set, one literal. There is no nesting and no way to
// name a second column, so the compiler emits an identifier it resolved through
// the catalog, an operator it chose from a switch, and a bound parameter - the
// same three ingredients a predicate already reduces to.
type ColumnExpression struct {
	// Column must equal the map key this expression is stored under. Carried
	// redundantly because the wire carries it redundantly, and checked rather
	// than ignored so the two can never disagree about which column is written.
	Column   string
	Operator ExprOp
	Operand  any
}

// ExpectKind is the form a precondition takes.
type ExpectKind string

const (
	// ExpectExactly requires the operation to affect exactly RowExpectation.Count
	// rows. This is the keyed compare-and-set at Count 1, and assert-absence at 0.
	ExpectExactly ExpectKind = "EXACTLY"
	// ExpectAtLeastOne requires one or more affected rows, whatever the number —
	// the predicate-selected write whose count is not knowable in advance.
	ExpectAtLeastOne ExpectKind = "AT_LEAST_ONE"
)

// RowExpectation is a precondition on how many rows an operation affects.
type RowExpectation struct {
	Kind  ExpectKind
	Count int64 // read only for ExpectExactly
}

// PreconditionError reports an operation whose effect did not satisfy its
// precondition. The whole commit was refused and nothing was written.
//
// It carries the operation's position, its LOGICAL table, and both counts so the
// handler can build the wire detail without re-deriving anything — a caller
// running an optimistic-concurrency loop has to be able to act on this without
// parsing prose, and has to be able to tell it apart from a rejected truncation,
// which reports the same status code on the same method.
type PreconditionError struct {
	OpIndex  int
	Table    string
	Kind     ExpectKind
	Expected int64 // meaningful for ExpectExactly
	Observed int64
}

func (e *PreconditionError) Error() string {
	if e.Kind == ExpectAtLeastOne {
		return fmt.Sprintf("dsstore: operation %d on table %q required at least one affected row and affected %d", e.OpIndex, e.Table, e.Observed)
	}
	return fmt.Sprintf("dsstore: operation %d on table %q required exactly %d affected rows and affected %d", e.OpIndex, e.Table, e.Expected, e.Observed)
}

// Unwrap lets errors.Is(err, ErrPreconditionFailed) classify it while errors.As
// recovers the counts.
func (e *PreconditionError) Unwrap() error { return ErrPreconditionFailed }

// ErrPreconditionFailed classifies a commit refused by an unmet precondition.
// It is NEVER reported as a transaction conflict: a blind replay either fails
// identically or, if the contended row changed again in the interval, succeeds
// against a state the caller never evaluated — a lost update caused by the
// error's shape rather than by the caller's logic.
var ErrPreconditionFailed = errors.New("a commit precondition was not met")

// ErrRowExists classifies a commit refused because one of the CALLER'S inserts
// named a primary key already present in its table. It is the answer
// insert-if-absent depends on, so it must never be confused with a platform
// failure, and never with a collision on the platform's own bookkeeping (a
// claimed idempotency key is answered from its receipt instead).
var ErrRowExists = errors.New("a row with this primary key already exists")

// RowExistsError is ErrRowExists with whatever the store can attribute WITH
// CERTAINTY. A mutation-path insert collides only when the transaction commits,
// and Spanner then names no operation, so attribution is partial by design:
// OpIndex is -1 and Table is "" whenever they cannot be known without parsing the
// backend's message, which is not a contract and carries physical identifiers.
type RowExistsError struct {
	OpIndex int    // -1 when the collision is not attributable to one operation
	Table   string // logical name; "" when not attributable to one table
	err     error  // the backend's error, kept so spanner.ErrCode still reads AlreadyExists
}

func (e *RowExistsError) Error() string {
	switch {
	case e.OpIndex >= 0:
		return fmt.Sprintf("dsstore: operation %d on table %q: a row with this primary key already exists", e.OpIndex, e.Table)
	case e.Table != "":
		return fmt.Sprintf("dsstore: an insert on table %q: a row with this primary key already exists", e.Table)
	}
	return "dsstore: an insert in this commit: a row with this primary key already exists"
}

// NewRowExistsError builds the error the way CommitData does, for callers that
// must render one (the service layer's tests among them). Pass opIndex -1 and an
// empty table when neither is attributable.
func NewRowExistsError(opIndex int, table string, err error) *RowExistsError {
	return &RowExistsError{OpIndex: opIndex, Table: table, err: err}
}

// Unwrap returns the backend error, so the status code survives the wrap.
func (e *RowExistsError) Unwrap() error { return e.err }

// Is lets errors.Is(err, ErrRowExists) classify it while errors.As recovers the
// attribution.
func (e *RowExistsError) Is(target error) bool { return target == ErrRowExists }

// rowExistsAtCommit attributes a collision that surfaced when the transaction
// committed, which only a buffered (mutation-path) INSERT can produce: UPSERT
// cannot collide, and a managed-vector insert collides at its own statement.
// cands are the indices of those inserts, in request order.
func rowExistsAtCommit(ops []RowOp, cands []int, err error) *RowExistsError {
	re := &RowExistsError{OpIndex: -1, err: err}
	if len(cands) == 0 {
		return re
	}
	if len(cands) == 1 {
		re.OpIndex, re.Table = cands[0], ops[cands[0]].Table
		return re
	}
	table := ops[cands[0]].Table
	for _, i := range cands[1:] {
		if ops[i].Table != table {
			return re
		}
	}
	re.Table = table
	return re
}

// satisfied reports whether an observed count meets the expectation.
func (x *RowExpectation) satisfied(n int64) bool {
	if x == nil {
		return true
	}
	if x.Kind == ExpectAtLeastOne {
		return n >= 1
	}
	return n == x.Count
}

// CommitReceipt reports what an atomic commit persisted.
type CommitReceipt struct {
	CommitTimestamp time.Time
	RowsByTable     map[string]int64
	// Truncations names the SERVER-GENERATED embeddings the model truncated. The
	// commit succeeded: the stored content is complete, the stored embedding is
	// not, so the tail of the source column is unreachable by vector search.
	//
	// Never populated for a caller-supplied vector — the platform embedded nothing
	// there and has nothing to report about it.
	Truncations []Truncation
}

// Truncation is one server-generated embedding the model shortened.
type Truncation struct {
	Table      string
	Column     string
	PrimaryKey map[string]any
	// TokenCount is the number of tokens the model counted in the content it was
	// GIVEN, not in the prefix it embedded — so it EXCEEDS the model's input limit
	// rather than equalling it, which makes it directly useful for sizing.
	//
	// ZERO MEANS NOT MEASURED, never "the model saw no tokens". The recorded column
	// is nullable — a row written before the count was recorded, or one the model
	// reported no statistics for, has no number to give — and a truncation with a
	// genuine count of zero is impossible: the model truncated something, so
	// whatever it measured was positive. Zero is therefore unambiguous in the only
	// context this field appears in, which is why it carries the "unknown" case
	// rather than a presence wrapper the wire has no room for.
	//
	// If TokenCount is ever reported outside a truncation, this reasoning stops
	// holding and the field needs explicit presence instead.
	TokenCount int64
}

// ErrTruncated is returned when reject-on-truncation is set and a managed
// embedding came back truncated. The commit is rolled back, so no row from any
// table in it is written.
var ErrTruncated = errors.New("a managed embedding was truncated and the commit rejected it")

// ErrVectorRequired is returned when a row omits a vector for a column that
// declares no source column. It is a typed error rather than a silent NULL: a
// column declared to hold an embedding that silently holds nothing is invisible to
// search for a reason the caller cannot see.
var ErrVectorRequired = errors.New("vector column requires a supplied vector")

// ErrUncatalogedTable is returned when a commit names a table absent from the
// dataset's catalog. It rejects the WHOLE commit — a partially-applied write is
// exactly what the all-or-nothing guarantee exists to prevent.
var ErrUncatalogedTable = errors.New("commit references a table not in this dataset")

// CommitData applies every operation in ONE Spanner read-write transaction,
// all-or-nothing, clamped to (EnterpriseId, DatasetId).
//
// This is the atomic multi-table write a split stack cannot offer: a row in one
// table and a row in another land together or not at all. Because the transaction
// is the unit, an operation naming an uncataloged table aborts the whole commit
// rather than skipping that one operation.
//
// A non-empty idempotencyKey makes the commit applied AT MOST ONCE
// (add-commit-idempotency): the key and its receipt are recorded inside this same
// transaction, so the record exists if and only if the commit it describes
// committed. An empty key is the historical behavior in every respect, including
// that a resend applies again.
func (s *Store) CommitData(ctx context.Context, dbPath, enterpriseID, datasetID string, res Resolver, ops []RowOp, rejectOnTruncation bool, idempotencyKey string) (*CommitReceipt, error) {
	if len(idempotencyKey) > MaxIdempotencyKeyLen {
		return nil, fmt.Errorf("%w: %d characters exceeds the %d-character maximum",
			ErrInvalidIdempotencyKey, len(idempotencyKey), MaxIdempotencyKeyLen)
	}
	if len(ops) == 0 {
		// A no-op commit records no key. There is nothing for a resend to apply twice,
		// so there is nothing to protect — and recording one would spend a key on a
		// request that wrote nothing, so a later commit carrying the caller's real
		// operations under that key would be answered from an empty receipt.
		return &CommitReceipt{RowsByTable: map[string]int64{}}, nil
	}
	client, err := s.dataPlane(ctx, dbPath)
	if err != nil {
		return nil, err
	}
	// Validate and resolve EVERYTHING before opening the transaction, so a
	// malformed commit never starts one and can never leave a partial write behind.
	type resolved struct {
		op    RowOp
		table *Table
		// generate names the vector columns this row leaves to the platform. A
		// non-empty list routes the row through the inline ML.PREDICT write instead
		// of a mutation.
		generate []ColumnDecl
	}
	buildPlan := func() ([]resolved, error) {
		plan := make([]resolved, 0, len(ops))
		for _, op := range ops {
			t, err := res.Table(op.Table)
			if err != nil {
				// A table still being created is reported AS THAT, not flattened into
				// "not in this dataset". The caller declared it; telling them it does not
				// exist would send them to declare it again instead of to wait, and the
				// remedies differ. Every other resolution failure keeps the commit path's
				// own uncataloged-table error, which callers already handle.
				if errors.Is(err, ErrTablePending) {
					return nil, err
				}
				return nil, fmt.Errorf("%w: %q", ErrUncatalogedTable, op.Table)
			}
			if err := validateRowOp(t, op); err != nil {
				return nil, err
			}
			if err := validateExpectation(op); err != nil {
				return nil, err
			}
			// D1 - a write whose REPETITION changes the result may not be committed
			// unkeyed. Every other write here is naturally idempotent: INSERT collides
			// on its key, UPSERT and UPDATE assign absolute values, so a caller whose
			// request timed out with an unknown outcome may resend it safely. An
			// expression is the first write that breaks that, and a double application
			// is silent - the second receipt looks exactly like the first.
			//
			// This change owns only the RULE. What a key means, how long it is honored,
			// and how a repeat is answered belong to add-commit-idempotency.
			if len(op.SetExpressions) > 0 && idempotencyKey == "" {
				return nil, fmt.Errorf("%w: table %q carries a column expression, whose repetition would change the result; supply an idempotency key so a resend after an unknown outcome cannot apply it twice",
					ErrInvalidQuery, op.Table)
			}
			gen, err := planVectors(t, op)
			if err != nil {
				return nil, err
			}
			plan = append(plan, resolved{op: op, table: t, generate: gen})
		}
		return plan, nil
	}
	// A refusal a lagging catalog read could have caused is confirmed and the plan
	// rebuilt once. Safe by construction rather than by care: planning happens BEFORE
	// the read-write transaction opens (that is what the paragraph above requires of
	// it), so a rebuild runs with no transaction open and nothing written, and cannot
	// apply anything twice. The idempotency key is untouched — the fingerprint below
	// is computed from the request, never from the plan.
	plan, err := buildPlan()
	if err != nil && ConfirmMiss(ctx, res, err) {
		plan, err = buildPlan()
	}
	if err != nil {
		return nil, err
	}
	// The inserts a commit-time collision can belong to: buffered ones only. The
	// plan is one entry per operation in request order, so its index IS the
	// operation index the caller sees.
	var mutationInserts []int
	for i, r := range plan {
		if r.op.Type == OpInsert && len(r.generate) == 0 {
			mutationInserts = append(mutationInserts, i)
		}
	}

	// Fingerprinted OUTSIDE the transaction: it is a pure function of the request, so
	// a replay of the closure must produce the same value, and computing it per
	// attempt would only invite it not to.
	fingerprint := ""
	if idempotencyKey != "" {
		fingerprint = commitFingerprint(ops, rejectOnTruncation)
	}

	counts := map[string]int64{}
	var truncations []Truncation
	// Timed from the transaction, matching QueryData and VectorSearch: the number is
	// the data-plane commit, not the validation and catalog resolution ahead of it.
	// Note it spans EVERY attempt — Spanner may retry the closure, and a commit that
	// aborted and replayed genuinely cost the caller that time.
	start := time.Now()
	ts, err := client.ReadWriteTransaction(ctx, func(ctx context.Context, txn *spanner.ReadWriteTransaction) error {
		// Reset per attempt: Spanner may retry the closure, and a count accumulated
		// across attempts would over-report what the successful one wrote.
		for k := range counts {
			delete(counts, k)
		}
		truncations = truncations[:0]
		var muts []*spanner.Mutation

		// Claim the key BEFORE any operation runs. A resend then fails on this
		// statement and issues nothing else, instead of executing the whole commit and
		// rolling it back. Inside the closure, so a Spanner-internal replay re-claims
		// it against the attempt that will actually commit: the discarded attempt's
		// insert is discarded with it, which is why a replay cannot leave two key rows
		// or one stale one.
		if idempotencyKey != "" {
			if err := claimCommitKey(ctx, txn, enterpriseID, datasetID, idempotencyKey, fingerprint); err != nil {
				return err
			}
		}
		for i, r := range plan {
			switch r.op.Type {
			case OpInsert, OpUpsert:
				if len(r.generate) == 0 {
					// No managed vector: the mutation path, addressed by key, with no
					// query text at all.
					m, err := rowMutation(enterpriseID, datasetID, r.table, r.op)
					if err != nil {
						return err
					}
					muts = append(muts, m)
					counts[r.op.Table]++
					continue
				}
				// A managed vector forces compiled DML, because the value is produced
				// by the backend inside the statement rather than supplied by the
				// caller. The row and its vector still land in THIS transaction, so
				// they remain all-or-nothing with everything else in the commit.
				stmt, err := CompileManagedInsert(res, enterpriseID, datasetID, r.op.Table, r.op.Type, r.op.Row, r.generate)
				if err != nil {
					return err
				}
				n, err := txn.Update(ctx, stmt)
				if err != nil {
					// Unlike a buffered mutation, this statement IS the operation, so
					// the collision is attributable exactly.
					if r.op.Type == OpInsert && spanner.ErrCode(err) == codes.AlreadyExists {
						return &RowExistsError{OpIndex: i, Table: r.op.Table, err: err}
					}
					return err
				}
				counts[r.op.Table] += n
				tr, err := s.readTruncations(ctx, txn, res, enterpriseID, datasetID, r.table, r.op, r.generate)
				if err != nil {
					return err
				}
				if len(tr) > 0 {
					truncations = append(truncations, tr...)
					if rejectOnTruncation {
						// Returning an error aborts the transaction, so NO row from ANY
						// table in this commit is written — the whole-commit semantics the
						// memory plane already applies, not a per-row skip.
						return fmt.Errorf("%w: %s.%s", ErrTruncated, tr[0].Table, tr[0].Column)
					}
				}
			case OpUpdate:
				stmt, err := CompileUpdate(res, enterpriseID, datasetID, r.op.Table, r.op.Row, r.op.SetExpressions, r.op.Where)
				if err != nil {
					return err
				}
				n, err := txn.Update(ctx, stmt)
				if err != nil {
					return classifyOverflow(r.op, err)
				}
				counts[r.op.Table] += n
				if err := checkExpectation(i, r.op, n); err != nil {
					return err
				}
			case OpDelete:
				stmt, err := CompileDelete(res, enterpriseID, datasetID, r.op.Table, r.op.Where)
				if err != nil {
					return err
				}
				n, err := txn.Update(ctx, stmt)
				if err != nil {
					return err
				}
				counts[r.op.Table] += n
				if err := checkExpectation(i, r.op, n); err != nil {
					return err
				}
			default:
				return fmt.Errorf("%w: unknown operation %q", ErrInvalidQuery, r.op.Type)
			}
		}

		// Record what this commit returns, so a resend can be answered from the record
		// without re-applying anything. Last, because the counts and truncations do not
		// exist until every operation above has run — and built from the per-attempt
		// values, so the stored receipt describes the attempt that COMMITTED rather
		// than one that was discarded.
		if idempotencyKey != "" {
			payload, err := json.Marshal(storedReceipt{RowsByTable: counts, Truncations: truncations})
			if err != nil {
				return fmt.Errorf("dsstore: render commit receipt for idempotency key: %w", err)
			}
			if _, err := txn.Update(ctx, recordCommitReceiptStmt(enterpriseID, datasetID, idempotencyKey, string(payload))); err != nil {
				return err
			}
		}
		return txn.BufferWrite(muts)
	})
	if err != nil {
		// A collision on the commit's OWN key is not a failure: this exact intent was
		// already carried out, and the transaction that just aborted applied nothing.
		// Answer it with the original commit's receipt.
		//
		// Only errKeyClaimed takes this path. A caller's own duplicate primary key
		// carries the same status code and must NOT be answered from a record — it is a
		// conflict in the caller's data, not evidence that this commit already ran.
		if errors.Is(err, errKeyClaimed) {
			return s.replayCommitReceipt(ctx, client, enterpriseID, datasetID, idempotencyKey, fingerprint)
		}
		// Any OTHER AlreadyExists is the caller's row. That holds because every
		// buffered mutation above is a caller row, the key claim converts its own
		// collision to errKeyClaimed inside the closure, and the receipt write is an
		// UPDATE. A platform-owned INSERT added to this transaction must convert its
		// own collision the same way, or it will be reported as the caller's.
		if spanner.ErrCode(err) == codes.AlreadyExists && !errors.Is(err, ErrRowExists) {
			return nil, rowExistsAtCommit(ops, mutationInserts, err)
		}
		return nil, classifyJSON(err)
	}
	glog.Infof("[spanner] CommitData ent=%v ds=%v ops=%d truncated=%d latency=%v", enterpriseID, datasetID, len(ops), len(truncations), time.Since(start))
	return &CommitReceipt{CommitTimestamp: ts, RowsByTable: counts, Truncations: truncations}, nil
}

// planVectors decides, per vector column on the table, which of the two embedding
// paths a row takes — and refuses the third case outright.
//
// The rule is the memory plane's, applied per column rather than per store:
//
//	vector SUPPLIED               -> stored exactly as given; the model is not
//	                                 invoked, so a caller may use its own model
//	                                 provided the width matches.
//	vector OMITTED, source column -> generated server-side, inline, in the same
//	                                 statement as the row.
//	vector OMITTED, no source     -> ErrVectorRequired. NEVER a silent generation,
//	                                 and never a silent NULL.
//
// ABSENT AND EXPLICITLY NULL ARE DIFFERENT, and the distinction is what keeps the
// last rule from making a nullable vector column unusable.
//
// Absent means "I did not mention this column", which for a vector is almost
// always an oversight — the row would be written unsearchable, invisible to the
// one operation the column exists for, for a reason the caller cannot see. That is
// the case ErrVectorRequired catches.
//
// An EXPLICIT null is a different statement: the caller named the column and said
// it has no vector yet. That is a legitimate pattern (insert rows now, embed them
// in a later pass) and is accepted, because the caller has said so rather than
// omitted it. The proto carries this distinction natively as Value.null_value, so
// nothing about the wire format needed inventing to express it.
func planVectors(t *Table, op RowOp) ([]ColumnDecl, error) {
	if op.Type != OpInsert && op.Type != OpUpsert {
		return nil, nil
	}
	var generate []ColumnDecl
	for _, c := range t.Columns {
		if c.Type != TypeVector {
			continue
		}
		supplied, present := op.Row[c.Name]
		if present {
			if supplied == nil {
				// Explicitly NULL: the caller named the column and said it holds no
				// vector yet. Nothing to generate and nothing to width-check.
				continue
			}
			vec, ok := supplied.([]float32)
			if !ok {
				return nil, fmt.Errorf("%w: table %q column %q expects a vector value", ErrInvalidQuery, op.Table, c.Name)
			}
			// Dimension-checked on the SUPPLIED path too, not only the generated one:
			// a width mismatch here would store vectors that rank as confident
			// nonsense against everything else in the column.
			if int64(len(vec)) != c.VectorDims {
				return nil, fmt.Errorf("%w: table %q column %q stores width %d but the supplied vector has width %d",
					ErrInvalidQuery, op.Table, c.Name, c.VectorDims, len(vec))
			}
			continue
		}
		if c.SourceColumn == "" {
			return nil, fmt.Errorf("%w: table %q column %q declares no source column, so a vector must be supplied",
				ErrVectorRequired, op.Table, c.Name)
		}
		generate = append(generate, c)
	}
	return generate, nil
}

// readTruncations reads back the truncation flags AND the recorded token counts a
// managed write just produced, INSIDE the commit transaction.
//
// Reading after the write is not a compromise: truncation is the MODEL's own
// report and is knowable only once it has run. An estimated token count would
// refuse content the model would in fact have accepted, which is the failure the
// memory plane deliberately avoided.
//
// The loop issues ONE check per managed column, and that is what makes attribution
// safe: each statement selects one column's pair, so a count cannot be reported
// against a column it did not measure. The cost is unchanged — the loop already
// ran one query per column; only what it selects grew.
func (s *Store) readTruncations(ctx context.Context, txn *spanner.ReadWriteTransaction, res Resolver, enterpriseID, datasetID string, t *Table, op RowOp, generated []ColumnDecl) ([]Truncation, error) {
	var out []Truncation
	for _, vc := range generated {
		stmt, err := CompileTruncationCheck(res, enterpriseID, datasetID, op.Table, []ColumnDecl{vc}, op.Row)
		if err != nil {
			return nil, err
		}
		iter := txn.Query(ctx, stmt)
		row, err := iter.Next()
		iter.Stop()
		if errors.Is(err, iterator.Done) {
			continue
		}
		if err != nil {
			return nil, err
		}
		// One column was checked, so the statement returns exactly its pair: the
		// flag first, then the count the model recorded for THAT column.
		var truncated spanner.NullBool
		if err := row.Column(0, &truncated); err != nil {
			return nil, err
		}
		if !truncated.Valid || !truncated.Bool {
			continue
		}
		var tokens spanner.NullInt64
		if err := row.Column(1, &tokens); err != nil {
			return nil, err
		}
		key := map[string]any{}
		for _, k := range t.PrimaryKey {
			key[k] = op.Row[k]
		}
		// An invalid (NULL) count leaves TokenCount at zero, which the field
		// documents as NOT MEASURED rather than as a measurement of nothing.
		out = append(out, Truncation{
			Table: op.Table, Column: vc.Name, PrimaryKey: key, TokenCount: tokens.Int64,
		})
	}
	return out, nil
}

// validateAllRows refuses an UPDATE or DELETE that would affect every row of the
// table without saying so (require-explicit-all-rows). With no predicates, the
// compiled statement is bounded only by the clamp: one lost predicate list (a
// filter that emptied it, an agent that left it off) would rewrite or clear the
// table. AllRows makes that a stated intention; it is refused where it contradicts
// the predicates or cannot apply, rather than ignored, as Expect is.
func validateAllRows(op RowOp) error {
	switch op.Type {
	case OpUpdate, OpDelete:
		verb := "update"
		if op.Type == OpDelete {
			verb = "delete"
		}
		switch {
		case len(op.Where) == 0 && !op.AllRows:
			return fmt.Errorf("%w: table %q %s names no predicates, so it would affect every row of the table; add predicates to \"where\", or set \"all_rows\" if every row is intended",
				ErrInvalidQuery, op.Table, verb)
		case len(op.Where) > 0 && op.AllRows:
			return fmt.Errorf("%w: table %q %s sets \"all_rows\" and also names predicates in \"where\"; use one or the other",
				ErrInvalidQuery, op.Table, verb)
		}
	default:
		if op.AllRows {
			return fmt.Errorf("%w: table %q: \"all_rows\" is valid only on UPDATE and DELETE; %s addresses one row by its primary key",
				ErrInvalidQuery, op.Table, op.Type)
		}
	}
	return nil
}

// validateRowOp checks an operation against the table's catalog entry before any
// transaction opens.
func validateRowOp(t *Table, op RowOp) error {
	known := map[string]ColumnDecl{}
	for _, c := range t.Columns {
		known[c.Name] = c
	}
	// UPDATE only, refused before the transaction opens rather than ignored. An
	// expression reads the row it writes, and INSERT/UPSERT are mutations addressed
	// by key that carry no reference to a current value; DELETE assigns nothing.
	// There is no upsert-with-expression to offer instead, because Spanner's
	// INSERT-OR-UPDATE is mutation-only - deciding between insert and update would
	// mean reading inside the transaction.
	if len(op.SetExpressions) > 0 && op.Type != OpUpdate {
		return fmt.Errorf("%w: table %q: a column expression is valid only on UPDATE, which assigns by predicate against an existing row; %s addresses a row by key and has no current value to compute from",
			ErrInvalidQuery, op.Table, op.Type)
	}
	switch op.Type {
	case OpInsert, OpUpsert:
		for _, k := range t.PrimaryKey {
			if _, ok := op.Row[k]; !ok {
				return fmt.Errorf("%w: table %q insert omits primary-key column %q", ErrInvalidQuery, op.Table, k)
			}
		}
	case OpUpdate:
		// Either map satisfies this: `total = total + 1` names no literal, and is the
		// shape this capability exists for.
		if len(op.Row) == 0 && len(op.SetExpressions) == 0 {
			return fmt.Errorf("%w: table %q update sets no columns", ErrInvalidQuery, op.Table)
		}
	case OpDelete:
		if len(op.Row) > 0 {
			return fmt.Errorf("%w: table %q delete carries column values", ErrInvalidQuery, op.Table)
		}
	}
	for name := range op.Row {
		if _, err := columnWritable(known, op.Table, name); err != nil {
			return err
		}
	}
	for name, expr := range op.SetExpressions {
		c, err := columnWritable(known, op.Table, name)
		if err != nil {
			return err
		}
		if err := validateExpression(op.Table, name, c, expr); err != nil {
			return err
		}
		// Two assignments to one column is not a contract the platform can state, so
		// it is refused rather than resolved by precedence. Spanner would refuse it
		// too - "Update item %s assigned more than once" - but that refusal arrives
		// after a transaction has opened and quotes the GENERATED SQL back at the
		// caller, which is internal query text they should never see.
		if _, dup := op.Row[name]; dup {
			return fmt.Errorf("%w: table %q assigns column %q both a literal and an expression; a column takes one assignment per operation",
				ErrInvalidQuery, op.Table, name)
		}
	}
	// Last, so a refusal about what the operation writes is reported before one about
	// which rows it addresses.
	return validateAllRows(op)
}

// classifyOverflow recognises an arithmetic overflow raised by an expression and
// gives it a sentinel the service can map to a precise status code.
//
// Scoped to operations that CARRIED an expression: OutOfRange is not exclusive to
// arithmetic, and claiming an unrelated range error was a counter overflow would be
// a confident wrong answer. Anything else passes through untouched.
//
// THE BACKEND'S MESSAGE IS DISCARDED, not appended. This is the only place in the
// commit path where a raw backend string could reach a caller, and the filter above
// selects on the STATUS CODE, not on the message - so including it would rest the
// platform's "a minted physical identifier never leaves here" rule on Spanner's
// message format rather than on anything in this repo. Spanner's overflow text
// happens to carry only operand values today, but its duplicate-assignment error
// echoes the generated SQL back with a caret, so the shape is clearly not a
// guarantee it offers.
//
// Nothing actionable is lost. Every component below is already the caller's: the
// LOGICAL table name they sent, the column they named, and the operand they chose.
// What is withheld is the column's stored value, which the backend's message would
// have disclosed to a principal that may hold write without read.
func classifyOverflow(op RowOp, err error) error {
	if err == nil || len(op.SetExpressions) == 0 || spanner.ErrCode(err) != codes.OutOfRange {
		return err
	}
	cols := make([]string, 0, len(op.SetExpressions))
	for name := range op.SetExpressions {
		cols = append(cols, name)
	}
	sort.Strings(cols)
	// Which expression overflowed is knowable only from the message being discarded,
	// so every expression on the operation is named. In the shape this feature is for
	// there is exactly one.
	parts := make([]string, 0, len(cols))
	for _, col := range cols {
		e := op.SetExpressions[col]
		sym := "+"
		if e.Operator == ExprSubtract {
			sym = "-"
		}
		parts = append(parts, fmt.Sprintf("%s = %s %s %v", col, col, sym, e.Operand))
	}
	return fmt.Errorf("%w: table %q, %s: the result lies outside the range of %s",
		ErrArithmeticOverflow, op.Table, strings.Join(parts, ", "), TypeInt64)
}

// columnWritable is THE eligibility rule for any column a caller assigns, and
// exists so the two maps that reach the SET clause cannot drift apart. A third
// door into it inherits this instead of re-deriving it.
func columnWritable(known map[string]ColumnDecl, table, name string) (ColumnDecl, error) {
	// BEFORE the catalog lookup, matching the compiler's ordering. A clamp column
	// is never in the catalog, so checked after the lookup this refusal was
	// unreachable and a caller writing EnterpriseId was told the column did not
	// exist. Two consequences, both wrong in small ways: the message the platform
	// wrote for this case never fired, and - since an absent column is exactly the
	// answer a lagging catalog read can be wrong about - the write spent a
	// confirming authoritative read to arrive at the same refusal.
	if isClampColumn(name) {
		return ColumnDecl{}, fmt.Errorf("%w: column %q is a tenancy column and cannot be written", ErrInvalidQuery, name)
	}
	c, ok := known[name]
	if !ok {
		return ColumnDecl{}, fmt.Errorf("%w: table %q has no column %q", ErrColumnNotFound, table, name)
	}
	// A managed column is maintained by the platform in the same transaction as
	// the row it describes. Letting a caller write one would let them assert a
	// truncation state the platform never measured.
	if c.Managed {
		return ColumnDecl{}, fmt.Errorf("%w: column %q is platform-managed and cannot be written", ErrInvalidQuery, name)
	}
	return c, nil
}

// validateExpression applies the cuts that keep an expression's result trustworthy.
// Each refusal here is a value the platform would otherwise store that the caller
// did not ask for.
func validateExpression(table, key string, c ColumnDecl, expr ColumnExpression) error {
	// The wire carries the column name twice. Checked rather than ignored, so the
	// two can never disagree about which column is written.
	if expr.Column != "" && expr.Column != key {
		return fmt.Errorf("%w: table %q expression under key %q names column %q; they must match",
			ErrInvalidQuery, table, key, expr.Column)
	}
	switch expr.Operator {
	case ExprAdd, ExprSubtract:
	default:
		// Not defaulted to ADD. Guessing the operator would store a number the caller
		// cannot re-derive from what they sent.
		return fmt.Errorf("%w: table %q expression on column %q names no operator", ErrInvalidQuery, table, key)
	}
	// INT64 only. FLOAT64 overflow is a silent +Inf rather than an error, and
	// accumulated float addition is order-dependent, so a rollup's value would
	// depend on how its commits interleaved.
	if c.Type != TypeInt64 {
		return fmt.Errorf("%w: table %q column %q is %s; an expression requires an %s column",
			ErrInvalidQuery, table, key, c.Type, TypeInt64)
	}
	// NOT NULL only. NULL + 1 is NULL, and the backend reports success: the emulator
	// confirms such a statement affects its row, commits, and leaves the column NULL.
	// Nothing downstream can catch it, so it is refused here. The platform does NOT
	// coalesce absent to zero either - that would make absent and zero
	// indistinguishable, and absence is never coerced on this surface.
	if c.Nullable {
		return fmt.Errorf("%w: table %q column %q is nullable; an expression requires a NOT NULL column, because arithmetic over an absent value would silently erase it",
			ErrInvalidQuery, table, key)
	}
	if _, ok := expr.Operand.(int64); !ok {
		return fmt.Errorf("%w: table %q expression on column %q requires an %s operand, got %T",
			ErrInvalidQuery, table, key, TypeInt64, expr.Operand)
	}
	return nil
}

// checkExpectation evaluates one operation's precondition against the count THAT
// STATEMENT just returned, inside the transaction and immediately after the
// statement that produced it.
//
// Three properties, none of them incidental:
//
//   - Against the STATEMENT's own count, not the table's accumulated total. A
//     precondition is over the operation's own effect, so two updates to one
//     table each answer for themselves rather than for their sum.
//   - Inside the closure, so returning an error aborts the transaction. After it
//     would be after the commit, which is the whole defect this exists to close.
//   - Per attempt, for free. Spanner may replay the closure, and a replay
//     re-issues the statement and re-reads the contended row; evaluating against
//     this attempt's own return value means the replay re-decides from scratch
//     rather than inheriting an earlier attempt's verdict. That is why nothing
//     here consults the accumulated counts map, which is reset per attempt for
//     the receipt's sake.
//
// Fail-fast: the transaction is doomed either way, so later operations are not
// issued. Reporting the FIRST unmet precondition is also more useful than
// reporting all of them, since the rest would be evaluated against a state the
// failure has already invalidated.
func checkExpectation(idx int, op RowOp, n int64) error {
	if op.Expect.satisfied(n) {
		return nil
	}
	return &PreconditionError{
		OpIndex:  idx,
		Table:    op.Table,
		Kind:     op.Expect.Kind,
		Expected: op.Expect.Count,
		Observed: n,
	}
}

// validateExpectation refuses a precondition placed where the affected count is
// PREDICTED rather than OBSERVED, before any transaction opens.
//
// The reason is mechanical rather than conservative. INSERT and UPSERT go through
// mutations, and the count is incremented when the mutation is BUFFERED: Spanner
// applies mutations at commit and reports no per-mutation count, so there is
// nothing to compare an expectation against. Honouring it would assert over a
// number no one measured.
//
// Refused rather than ignored, following the same habit as the operator set: a
// condition that silently means nothing is worse than one that is rejected,
// because a caller cannot tell a condition that HELD from one that was never
// evaluated. A caller wanting insert-if-absent already has it — a duplicate
// primary key aborts the whole commit, which is a precondition in every respect
// except that it is not spelled as one.
//
// The managed-vector INSERT/UPSERT path is the awkward case: it goes through
// txn.Update and therefore DOES observe a count. It is refused anyway, because
// accepting it there would make validity depend on whether a table happens to
// declare a managed vector column — the same logical operation would be accepted
// on one table and rejected on another for a reason invisible in the request.
func validateExpectation(op RowOp) error {
	if op.Expect == nil {
		return nil
	}
	switch op.Type {
	case OpUpdate, OpDelete:
	default:
		return fmt.Errorf("%w: table %q: a row expectation is valid only on UPDATE and DELETE, where the affected count is observed; %s reports a predicted count and cannot be checked against one",
			ErrInvalidQuery, op.Table, op.Type)
	}
	switch op.Expect.Kind {
	case ExpectAtLeastOne:
	case ExpectExactly:
		if op.Expect.Count < 0 {
			return fmt.Errorf("%w: table %q: a row expectation cannot require %d affected rows", ErrInvalidQuery, op.Table, op.Expect.Count)
		}
	default:
		return fmt.Errorf("%w: table %q: row expectation names no kind", ErrInvalidQuery, op.Table)
	}
	return nil
}

// rowMutation builds an INSERT or INSERT-OR-UPDATE mutation with the clamp
// columns written as KEY VALUES.
//
// That is the whole isolation argument for the mutation path: the row's key
// begins with the caller's own (EnterpriseId, DatasetId), taken from the verified
// credential and the route, so the write cannot land in another slice. There is no
// predicate to omit and no query text to inspect.
func rowMutation(enterpriseID, datasetID string, t *Table, op RowOp) (*spanner.Mutation, error) {
	cols := map[string]any{
		"EnterpriseId": enterpriseID,
		"DatasetId":    datasetID,
	}
	for name, v := range op.Row {
		cols[PhysicalColumnName(name)] = spannerParamValue(v)
	}
	if op.Type == OpInsert {
		return spanner.InsertMap(t.PhysicalName, cols), nil
	}
	return spanner.InsertOrUpdateMap(t.PhysicalName, cols), nil
}

// QueryData evaluates a structured query at ONE read snapshot and returns the
// result rows plus the timestamp they were read at.
//
// staleness selects the read mode for THIS read. The default (zero) is a STRONG,
// externally consistent read; a bound trades that for replica-local latency.
//
// One read, one instant — that is the whole of what this guarantees. It cannot
// promise that several reads share an instant, because a bound like max staleness
// or exact staleness resolves per read: two calls with the same bound land on two
// timestamps. Making the SECTIONS of one query agree is therefore the caller's
// composition, not this bound's property, and the returned timestamp is what makes
// it possible — the handler pins each later section to the instant reported here.
// See readSnapshot in jennah/services/data.go.
func (s *Store) QueryData(ctx context.Context, dbPath, enterpriseID, datasetID string, res Resolver, q *Query, staleness ReadStaleness) ([]map[string]ColumnValue, time.Time, error) {
	client, err := s.dataPlane(ctx, dbPath)
	if err != nil {
		return nil, time.Time{}, err
	}
	// A compile refusal that a lagging catalog read could have caused is confirmed
	// before it is returned: the catalog is re-read authoritatively and the statement
	// compiled once more. This is where "declare a table, then query it" stops
	// answering not-found for a table the caller has already been told exists.
	stmt, err := CompileSelect(res, enterpriseID, datasetID, q)
	if err != nil && ConfirmMiss(ctx, res, err) {
		stmt, err = CompileSelect(res, enterpriseID, datasetID, q)
	}
	if err != nil {
		return nil, time.Time{}, err
	}
	// Timed from HERE, not from function entry, so the number is the DATA-PLANE read
	// and nothing else. A confirming catalog re-read above is a CONTROL-plane round
	// trip to a different database — folding it in would report it as data-plane cost
	// and hide the very distinction these lines exist to make. It already has its own
	// [spanner] Read DatasetCatalog.list line, so nothing goes unmeasured.
	start := time.Now()
	txn := client.Single()
	if bound, ok := staleness.toTimestampBound(); ok {
		txn = txn.WithTimestampBound(bound)
	}
	defer txn.Close()

	iter := txn.Query(ctx, stmt)
	defer iter.Stop()
	var out []map[string]ColumnValue
	for {
		row, err := iter.Next()
		if errors.Is(err, iterator.Done) {
			break
		}
		if err != nil {
			return nil, time.Time{}, err
		}
		m, err := rowToMap(row)
		if err != nil {
			return nil, time.Time{}, err
		}
		out = append(out, m)
	}
	// Read after iteration: the timestamp is only known once the read has begun.
	ts, tsErr := txn.Timestamp()
	if tsErr != nil {
		// Not fatal — the rows are valid; the caller simply learns no timestamp.
		glog.Warningf("[spanner] QueryData ent=%v ds=%v: read timestamp unavailable: %v", enterpriseID, datasetID, tsErr)
	}
	glog.Infof("[spanner] QueryData ent=%v ds=%v table=%v rows=%d latency=%v", enterpriseID, datasetID, q.Table, len(out), time.Since(start))
	return out, ts, nil
}

// rowToMap converts a result row to a column->ColumnValue map, keyed by the
// column name in the result set.
func rowToMap(row *spanner.Row) (map[string]ColumnValue, error) {
	out := make(map[string]ColumnValue, row.Size())
	for i, name := range row.ColumnNames() {
		var v spanner.GenericColumnValue
		if err := row.Column(i, &v); err != nil {
			return nil, err
		}
		cv, err := DecodeGenericValue(v)
		if err != nil {
			return nil, fmt.Errorf("column %q: %w", name, err)
		}
		out[name] = cv
	}
	return out, nil
}

// dataPlane returns a Spanner client for a data-plane database path.
func (s *Store) dataPlane(ctx context.Context, dbPath string) (*spanner.Client, error) {
	if s.dpClient == nil {
		return nil, fmt.Errorf("dsstore: no data-plane client resolver configured")
	}
	return s.dpClient(ctx, dbPath)
}

// VectorMatch is one exact-KNN hit: the projected row and its distance.
type VectorMatch struct {
	Row      map[string]ColumnValue
	Distance float64
}

// resolveQueryVector embeds a vector section's query text and returns the vector.
//
// A separate single-use read, for the reason VectorSearch's own read is single-use:
// one query each. It scans no table, so it holds no snapshot anyone needs, and the
// timestamp callers are given remains the search's.
func resolveQueryVector(ctx context.Context, client *spanner.Client, queryText string) ([]float32, error) {
	iter := client.Single().Query(ctx, CompileQueryEmbedding(queryText))
	defer iter.Stop()
	row, err := iter.Next()
	if errors.Is(err, iterator.Done) {
		// An error rather than an empty vector: an empty vector would rank every row
		// identically and return an arbitrary top-k that looked like a real answer.
		return nil, fmt.Errorf("%w: the embedding model returned no vector for the query text", ErrInvalidQuery)
	}
	if err != nil {
		return nil, fmt.Errorf("embed query text: %w", err)
	}
	var vec []float32
	if err := row.Columns(&vec); err != nil {
		return nil, fmt.Errorf("scan query vector: %w", err)
	}
	if len(vec) == 0 {
		return nil, fmt.Errorf("%w: the embedding model returned an empty vector for the query text", ErrInvalidQuery)
	}
	return vec, nil
}

// VectorSearch runs an exact-COSINE_DISTANCE ranking at one read snapshot. The
// staleness argument carries the same one-read-one-instant meaning as QueryData's,
// and the returned timestamp is likewise what lets a later section be pinned to
// the instant this one read at.
func (s *Store) VectorSearch(ctx context.Context, dbPath, enterpriseID, datasetID string, res Resolver, vq *VectorQuery, modelWidth int64, staleness ReadStaleness) ([]VectorMatch, time.Time, error) {
	client, err := s.dataPlane(ctx, dbPath)
	if err != nil {
		return nil, time.Time{}, err
	}
	// The query vector is resolved FIRST when the caller supplied text rather than a
	// vector (fix-query-embedding-per-row). It is its own statement so the search can
	// bind a parameter and never reference the embedding model: a model reference
	// inside a statement that scans the table is evaluated per row.
	//
	// It runs as its own single-use read, because this section's read is also
	// single-use and a single-use transaction serves one query. That costs nothing in
	// consistency: the embedding statement scans no table, so it has no snapshot worth
	// sharing, and the timestamp this function returns is still the SEARCH's, which is
	// what a later section gets pinned to.
	queryVec := vq.Embedding
	if len(queryVec) == 0 && vq.QueryText != "" {
		var err error
		if queryVec, err = resolveQueryVector(ctx, client, vq.QueryText); err != nil {
			return nil, time.Time{}, err
		}
	}
	// Confirmed on a catalog miss, exactly as the relational section is: a vector
	// column declared moments ago is as searchable as one declared last week.
	stmt, err := CompileVectorSearch(res, enterpriseID, datasetID, vq, modelWidth, queryVec)
	if err != nil && ConfirmMiss(ctx, res, err) {
		stmt, err = CompileVectorSearch(res, enterpriseID, datasetID, vq, modelWidth, queryVec)
	}
	if err != nil {
		return nil, time.Time{}, err
	}
	// Timed from the read, not from function entry — same reason as QueryData's.
	//
	// This number is the SEARCH only. The server-side embedding, when there is one,
	// happens in its own statement above and is NOT included here.
	//
	// That is a correction: this comment used to explain that the embedding was inside
	// the read and that a managed search was therefore "expected to be substantially
	// slower", which rationalised a defect rather than describing a cost. The model
	// was being invoked once per scanned row (fix-query-embedding-per-row), so the
	// slowness was linear in table size and was not inherent to managed embedding at
	// all. A managed search now costs one extra round trip over a supplied-vector one.
	start := time.Now()
	txn := client.Single()
	if bound, ok := staleness.toTimestampBound(); ok {
		txn = txn.WithTimestampBound(bound)
	}
	defer txn.Close()

	iter := txn.Query(ctx, stmt)
	defer iter.Stop()
	var out []VectorMatch
	for {
		row, err := iter.Next()
		if errors.Is(err, iterator.Done) {
			break
		}
		if err != nil {
			return nil, time.Time{}, err
		}
		m, err := rowToMap(row)
		if err != nil {
			return nil, time.Time{}, err
		}
		// The distance rides in a managed-namespace column so it can never collide
		// with a tenant's own; it is lifted out of the row rather than returned as
		// one of its columns.
		var dist float64
		if cv, ok := m[DistanceColumn]; ok && !cv.Null && cv.Type == TypeFloat64 {
			dist = cv.Float64
		}
		delete(m, DistanceColumn)
		out = append(out, VectorMatch{Row: m, Distance: dist})
	}
	ts, _ := txn.Timestamp()
	glog.Infof("[spanner] VectorSearch ent=%v ds=%v table=%v col=%v hits=%d latency=%v", enterpriseID, datasetID, vq.Table, vq.Column, len(out), time.Since(start))
	return out, ts, nil
}
