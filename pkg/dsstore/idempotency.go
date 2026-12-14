package dsstore

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"

	"cloud.google.com/go/spanner"
	"github.com/golang/glog"
	"google.golang.org/grpc/codes"
)

// Commit idempotency (add-commit-idempotency): the platform-owned record that makes
// a data:commit safely resendable. This file owns the record's lifecycle —
// provisioning, the statements that write it, the request fingerprint, and purge.
// CommitData issues those statements inside its own transaction.

// ErrInvalidIdempotencyKey is a key the platform cannot store as given. The only
// property enforced is that it fits the column: a key is otherwise opaque, and
// silently truncating one would let two distinct intents collide on the stored
// prefix, so one caller would be handed the other's receipt.
var ErrInvalidIdempotencyKey = errors.New("invalid idempotency key")

// ErrIdempotencyKeyReused is a key already spent on a DIFFERENT request. The commit
// is refused rather than answered from the stored receipt, because handing a caller
// another operation's outcome as if it were its own is a silent failure, where this
// is a loud one that names the fix: mint a new key.
//
// Deliberately NOT AlreadyExists at the wire (the service maps it to
// InvalidArgument). An identical resend is a SUCCESS carrying the original receipt
// and this is an error; the two outcomes are exactly what the fingerprint exists to
// separate, so they must not share a status code.
var ErrIdempotencyKeyReused = errors.New("idempotency key already used for a different commit")

// errKeyClaimed marks the commit's OWN key insert as the statement that collided.
//
// It exists because the status code cannot tell that story. AlreadyExists is also
// what a caller's own duplicate primary key returns, and the two demand opposite
// answers: a claimed key means "your commit already happened, here is its receipt",
// while a duplicate row means "your data conflicts". Classifying by code alone would
// answer a genuine row conflict with a replayed receipt for an unrelated commit —
// precisely the attribution failure this change exists to remove. So the key
// statement's error is tagged at the point it is raised, where the distinction is
// still known, rather than inferred afterwards.
var errKeyClaimed = errors.New("dsstore: idempotency key already claimed")

// claimCommitKey issues the key insert and tags a collision as errKeyClaimed. Any
// other failure propagates unchanged.
func claimCommitKey(ctx context.Context, txn *spanner.ReadWriteTransaction, enterpriseID, datasetID, key, fingerprint string) error {
	if _, err := txn.Update(ctx, insertCommitKeyStmt(enterpriseID, datasetID, key, fingerprint)); err != nil {
		if spanner.ErrCode(err) == codes.AlreadyExists {
			return fmt.Errorf("%w: %q", errKeyClaimed, key)
		}
		return err
	}
	return nil
}

// replayCommitReceipt answers a duplicate key from the record the winner left.
//
// The read is guaranteed to find the row: a duplicate-key failure can only happen
// once the winning transaction has COMMITTED, so its record is visible by the time
// this runs. That is what lets a concurrent duplicate be answered with a receipt
// rather than an error.
//
// The receipt returned is the ORIGINAL's, in full — its commit timestamp, its counts,
// its truncations. A timestamp of "now" would let a caller conclude a write happened
// at a moment when nothing did, and omitted truncations would report a clean commit
// for one whose embedding was shortened. There is no replay flag: the honest answer to
// "was my intent carried out" is the receipt for the commit that carried it out.
func (s *Store) replayCommitReceipt(ctx context.Context, client *spanner.Client, enterpriseID, datasetID, key, fingerprint string) (*CommitReceipt, error) {
	row, err := client.Single().ReadRow(ctx, CommitKeysTable,
		spanner.Key{enterpriseID, datasetID, key},
		[]string{"Fingerprint", "CommitTimestamp", "Receipt"})
	if err != nil {
		if spanner.ErrCode(err) == codes.NotFound {
			// Unreachable through the duplicate path, and reported rather than
			// smoothed over: answering with a synthesized receipt would attest to a
			// commit nothing in the system has a record of.
			return nil, fmt.Errorf("dsstore: idempotency key %q collided but its record is absent", key)
		}
		return nil, err
	}
	var storedFP string
	var ts time.Time
	var raw spanner.NullJSON
	if err := row.Columns(&storedFP, &ts, &raw); err != nil {
		return nil, err
	}
	if storedFP != fingerprint {
		return nil, fmt.Errorf("%w: %q", ErrIdempotencyKeyReused, key)
	}
	if !raw.Valid {
		// The insert and the receipt write are one transaction, so a claimed key
		// always has a receipt. A row without one is a record that cannot answer the
		// question it exists to answer, and reporting zero rows would be a lie about
		// what was written.
		return nil, fmt.Errorf("dsstore: idempotency key %q has no recorded receipt", key)
	}
	blob, err := json.Marshal(raw.Value)
	if err != nil {
		return nil, fmt.Errorf("dsstore: re-encode stored receipt for key %q: %w", key, err)
	}
	var sr storedReceipt
	if err := json.Unmarshal(blob, &sr); err != nil {
		return nil, fmt.Errorf("dsstore: decode stored receipt for key %q: %w", key, err)
	}
	if sr.RowsByTable == nil {
		sr.RowsByTable = map[string]int64{}
	}
	glog.Infof("[spanner] CommitData ent=%v ds=%v key=%v: replayed the original receipt ts=%v",
		enterpriseID, datasetID, key, ts)
	return &CommitReceipt{CommitTimestamp: ts, RowsByTable: sr.RowsByTable, Truncations: sr.Truncations}, nil
}

// storedReceipt is the receipt material persisted with a key, as JSON.
//
// The RENDERED receipt rather than enough to rebuild one: a replayed receipt must be
// identical to the original, and rebuilding it from parts drifts the moment
// receipt-building changes. The commit timestamp is NOT here — it lives in its own
// column, because it is also the retention policy's anchor.
//
// Truncations are carried in full. A replay that reported none for a commit that
// truncated an embedding would tell the caller its content is fully searchable when
// part of it is unreachable, which is the receipt attesting to something that did not
// happen.
type storedReceipt struct {
	RowsByTable map[string]int64 `json:"rows_by_table"`
	Truncations []Truncation     `json:"truncations,omitempty"`
}

// insertCommitKeyStmt claims the key. Issued as the FIRST statement of the commit's
// transaction, which is what makes a resend cheap: a duplicate fails HERE, before any
// of the caller's operations are issued, rather than at commit after all of them have
// run and must be rolled back.
//
// Tenancy is carried by the bound VALUES, not by a predicate — an insert has no rows
// to select, so there is nothing a missing clamp could widen. TestEveryStatementClampsTenancy
// verifies exactly that for this shape: both tenancy columns present in the column
// list and bound as parameters.
func insertCommitKeyStmt(enterpriseID, datasetID, key, fingerprint string) spanner.Statement {
	return spanner.Statement{
		SQL: `INSERT INTO DatasetCommitKeys
		      (EnterpriseId, DatasetId, IdempotencyKey, Fingerprint, CommitTimestamp)
		      VALUES (@ent, @ds, @key, @fp, PENDING_COMMIT_TIMESTAMP())`,
		Params: map[string]any{
			"ent": enterpriseID,
			"ds":  datasetID,
			"key": key,
			"fp":  fingerprint,
		},
	}
}

// recordCommitReceiptStmt fills in what the commit returned. Issued as the LAST
// statement, because the counts and truncations it records are not known until every
// operation has run.
//
// Split from the insert deliberately. Writing the receipt first is impossible (it
// does not exist yet) and writing the key last would surrender the early duplicate
// failure above; both statements are in the SAME transaction, so the record is still
// atomic with the operations it describes either way.
func recordCommitReceiptStmt(enterpriseID, datasetID, key, receiptJSON string) spanner.Statement {
	return spanner.Statement{
		SQL: `UPDATE DatasetCommitKeys SET Receipt = PARSE_JSON(@receipt)
		      WHERE EnterpriseId = @ent AND DatasetId = @ds AND IdempotencyKey = @key`,
		Params: map[string]any{
			"ent":     enterpriseID,
			"ds":      datasetID,
			"key":     key,
			"receipt": receiptJSON,
		},
	}
}

// commitFingerprint hashes what the commit DOES, so a key presented with a different
// body can be refused rather than answered with another operation's outcome.
func commitFingerprint(ops []RowOp, rejectOnTruncation bool) string {
	sum := sha256.Sum256([]byte(canonicalCommitEncoding(ops, rejectOnTruncation)))
	return hex.EncodeToString(sum[:])
}

// canonicalCommitEncoding renders a commit's semantic content as a deterministic
// string.
//
// EXPLICITLY CONSTRUCTED, never `proto.Marshal` bytes. A commit carries maps (a row
// is column name -> value), protobuf map ordering is unspecified, and the Go
// implementation's Deterministic option is stable only within a build. Hashing wire
// bytes would therefore produce FALSE MISMATCHES during a rolling deploy — two nodes
// on different binaries fingerprinting one request differently — turning a legitimate
// resend into an error at exactly the moment a caller is already retrying.
//
// It excludes the key itself (the key names this content; including it would be
// circular) and includes everything that changes what the commit does,
// reject_on_truncation included, since it decides whether the same operations commit
// at all.
func canonicalCommitEncoding(ops []RowOp, rejectOnTruncation bool) string {
	var b strings.Builder
	fmt.Fprintf(&b, "v1\nreject_on_truncation=%t\nops=%d\n", rejectOnTruncation, len(ops))
	for i, op := range ops {
		// Operations are positional: the same operations in a different order are a
		// different commit, so the index is part of the encoding.
		fmt.Fprintf(&b, "op[%d] table=%s type=%s\n", i, op.Table, op.Type)
		for _, col := range sortedKeys(op.Row) {
			fmt.Fprintf(&b, "  set %s=%s\n", col, canonicalValue(op.Row[col]))
		}
		// Expressions are part of what the commit DOES, so they must be part of what
		// identifies it: `total + 50` and `total + 999` under one key are different
		// commits, and without this the second would be answered from the first's
		// receipt - reporting success while adding nothing. That is the exact silent
		// double-application failure the key exists to prevent, inverted.
		//
		// Emitted only when the map is non-empty, so a commit that carries no
		// expression encodes byte-identically to how it did before this capability
		// existed. Every key already recorded keeps its fingerprint, which is why this
		// is not a "v2".
		if len(op.SetExpressions) > 0 {
			cols := make([]string, 0, len(op.SetExpressions))
			for col := range op.SetExpressions {
				cols = append(cols, col)
			}
			sort.Strings(cols)
			for _, col := range cols {
				e := op.SetExpressions[col]
				fmt.Fprintf(&b, "  expr %s=%s %s %s\n", col, e.Column, e.Operator, canonicalValue(e.Operand))
			}
		}
		for j, p := range op.Where {
			fmt.Fprintf(&b, "  where[%d] %s %s %s\n", j, p.Column, p.Op, canonicalValue(p.Value))
		}
		// Presence matters, not just the value: no expectation and exactly-zero are
		// different commits.
		if op.Expect == nil {
			b.WriteString("  expect=none\n")
			continue
		}
		fmt.Fprintf(&b, "  expect=%s:%d\n", op.Expect.Kind, op.Expect.Count)
	}
	return b.String()
}

// Column names are ordered through query.go's sortedKeys, so Go's randomized map
// iteration cannot change a fingerprint between two encodings of the same request.

// canonicalValue renders one column value with its TYPE, so values that share a
// printed form but differ in type cannot collide: the string "1" and the int64 1 are
// different commits, and a fingerprint that could not tell them apart would answer
// one with the other's receipt.
func canonicalValue(v any) string {
	switch t := v.(type) {
	case nil:
		return "null"
	case string:
		return fmt.Sprintf("str(%q)", t)
	case int64:
		return fmt.Sprintf("i64(%d)", t)
	case float64:
		// -1 keeps the shortest representation that round-trips, so the same float
		// always renders identically.
		return "f64(" + strconv.FormatFloat(t, 'g', -1, 64) + ")"
	case bool:
		return fmt.Sprintf("bool(%t)", t)
	case time.Time:
		// UTC and nanosecond precision: the same instant carried in two zones is one
		// value, and truncating would merge instants a column keeps apart.
		return "ts(" + t.UTC().Format(time.RFC3339Nano) + ")"
	case []byte:
		return "bytes(" + hex.EncodeToString(t) + ")"
	case []float32:
		var b strings.Builder
		b.WriteString("vec(")
		for i, f := range t {
			if i > 0 {
				b.WriteByte(',')
			}
			b.WriteString(strconv.FormatFloat(float64(f), 'g', -1, 32))
		}
		b.WriteByte(')')
		return b.String()
	default:
		// Deliberately type-tagged and %#v rather than %v: an unfamiliar type must not
		// silently render the same as a familiar one. Any value that reaches here has
		// already passed validateRowOp, so this is a forward-compatibility path rather
		// than an error case.
		return fmt.Sprintf("%T(%#v)", v, v)
	}
}

// EnsureDataPlaneCommitKeys provisions (idempotently) the commit-key table on one
// data-plane database, with the retention window the deployment configured. Applied
// once per database by `jennah migrate`, exactly like agentstore's agent-platform
// schema, because tenancy is row-level.
//
// TWO statements, not one, and the second is not optional. The CREATE is
// `IF NOT EXISTS`, which on an already-provisioned database keeps whatever policy is
// there — including a window from an older configuration. The REPLACE is therefore
// issued every time, so the deployed window always matches the configured one. A
// database that was already correct pays one no-op schema change per migrate.
func (s *Store) EnsureDataPlaneCommitKeys(ctx context.Context, dbPath string, retentionDays int) error {
	if retentionDays < MinCommitKeyRetentionDays {
		return fmt.Errorf("provision commit keys in %s: retention must be at least %d day(s), got %d",
			dbPath, MinCommitKeyRetentionDays, retentionDays)
	}
	if err := s.ApplyDDL(ctx, dbPath, "DataPlaneCommitKeys", DataPlaneDDL(retentionDays)); err != nil {
		return err
	}
	return s.ApplyDDL(ctx, dbPath, "CommitKeyRetention",
		[]string{ReplaceCommitKeyRetentionDDL(retentionDays)})
}

// PurgeDatasetCommitKeys removes a dataset's commit-key records.
//
// Teardown MUST do this. Physical identifiers are derived from
// (EnterpriseId, DatasetId), so a re-created dataset occupies its predecessor's
// namespace: a surviving key row would make a fresh dataset's first commit a silent
// no-op, answered from a receipt describing a commit against data that no longer
// exists. That is the same class of defect fix-dataset-teardown closed, recurring
// here for the same reason.
//
// A range delete on the key prefix rather than DML, matching purgeDatasetCatalog:
// there is no statement to clamp, and a key range cannot be widened by a missing
// predicate.
//
// A database with no such table yet is NOT an error. Provisioning is a separate,
// operator-driven step (`jennah migrate`), so a dataset can predate it, and failing
// teardown over a table that has no rows to purge would block the erasure a caller
// asked for. Logged rather than silent, because it also means keyed commits are not
// yet being recorded on that database.
func (s *Store) PurgeDatasetCommitKeys(ctx context.Context, dbPath, enterpriseID, datasetID string) error {
	client, err := s.dataPlane(ctx, dbPath)
	if err != nil {
		return err
	}
	prefix := spanner.Key{enterpriseID, datasetID}
	_, err = client.Apply(ctx, []*spanner.Mutation{
		spanner.Delete(CommitKeysTable, spanner.KeyRange{Start: prefix, End: prefix, Kind: spanner.ClosedClosed}),
	})
	if err != nil {
		if spanner.ErrCode(err) == codes.NotFound {
			glog.Warningf("[spanner] PurgeDatasetCommitKeys ent=%v dataset=%v db=%v: %s is absent; nothing to purge (database not migrated for commit idempotency)",
				enterpriseID, datasetID, dbPath, CommitKeysTable)
			return nil
		}
		return err
	}
	glog.Infof("[spanner] PurgeDatasetCommitKeys ent=%v dataset=%v db=%v", enterpriseID, datasetID, dbPath)
	return nil
}
