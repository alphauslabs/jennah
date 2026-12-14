package agentstore

import (
	"context"
	"errors"
	"fmt"
	"time"

	"cloud.google.com/go/spanner"
	"google.golang.org/api/iterator"
	"google.golang.org/grpc/codes"
)

// Formation-key errors.
//
// ErrFormationKeyReused and errFormationKeyClaimed describe opposite outcomes and
// must never share a code path, exactly as their DatasetCommitKeys counterparts do
// not: a key claimed by an IDENTICAL request means "your formation already
// happened, here is its receipt", while a key spent on a DIFFERENT request means
// "you reused a key, mint a new one". Answering the second with the first would
// hand a caller another formation's receipt as if it were their own, which is the
// silent failure the fingerprint exists to prevent.
var (
	// ErrFormationKeyReused is a formation key already spent on a different
	// request. Refused rather than answered from the record.
	ErrFormationKeyReused = errors.New("formation key already used for a different formation")
	// ErrFormationKeyNotFound is returned by LookupFormationReceipt when the key has
	// never been used. It is the ordinary case on a first formation, not a fault.
	ErrFormationKeyNotFound = errors.New("formation key not found")
	// ErrFormationKeyClaimed marks the commit's OWN key insert as the statement that
	// collided, meaning an IDENTICAL formation already happened under this key.
	//
	// It is not a failure. The caller answers it from the stored receipt
	// (LookupFormationReceipt), because the transaction that raised it wrote nothing.
	//
	// It exists as its own sentinel because the status code cannot tell that story.
	// AlreadyExists is also what a reused execution-log step id and a supersession's
	// reused replacement id return, and those demand the opposite answer. Tagging the
	// error where it is raised keeps the distinction while it is still known, rather
	// than inferring it afterwards from a code three statements could have produced.
	ErrFormationKeyClaimed = errors.New("formation key already claimed")
)

// FormationKeyWrite is the idempotency record a formation asks a commit to carry.
//
// IT RIDES IN THE COMMIT'S OWN TRANSACTION, which is the whole reason it is a field
// on MemoryCommit rather than a separate call. The guarantee it exists to provide is
// that the key row exists IF AND ONLY IF the formation it describes committed, and
// that is not something two transactions can promise: a crash between them leaves a
// formation that happened with no record saying so, and the retry then forms a
// SECOND, DIFFERENT set of memory, because extraction is not deterministic. A
// duplicate row would be tolerable; two divergent accounts of one conversation
// reported as two successes is not.
//
// Nothing about it is reachable from the public commit surface. There is no proto
// field for it, so a caller cannot set one; it is populated only by the in-process
// formation path.
type FormationKeyWrite struct {
	// Key is the caller-supplied formation key, already length-checked by the
	// caller against MaxFormationKeyLen.
	Key string
	// Fingerprint is a hash of the request behind the key, computed by the caller.
	// The store stores and compares it and never interprets it.
	Fingerprint string
	// Render produces the bytes to store, and is called INSIDE the transaction once
	// the counts are final.
	//
	// A CLOSURE RATHER THAN BYTES, for two reasons that pull the same way. The row
	// counts do not exist until every section has run, and a caller that
	// pre-computed them would be duplicating a rule that lives in this file (the
	// managed-embedding path counts a DML result, not a slice length), so a
	// pre-rendered receipt could silently disagree with what was actually written.
	// And the store learns nothing about the receipt's shape: it calls this and
	// stores an opaque blob.
	//
	// The CommitReceipt it is given has a ZERO CommitTimestamp, because that value
	// does not exist until this transaction commits. The timestamp is recorded in
	// the row's own commit-timestamp column instead, and a replay reassembles the
	// full receipt from the column plus these bytes. A renderer that writes a
	// timestamp into the blob would be writing a lie.
	Render func(*CommitReceipt) ([]byte, error)
}

// claimFormationKey inserts the key row, tagging a collision as
// errFormationKeyClaimed. Issued as DML rather than buffered as a mutation, so the
// collision surfaces HERE, inside the transaction, where it can be classified;
// a buffered mutation would not fail until commit, by which point the statement
// that collided is no longer known.
//
// Claimed EARLY in the transaction, before the sections do their work: a
// concurrent duplicate then aborts having done nothing rather than after paying for
// every write in the commit.
func claimFormationKey(ctx context.Context, txn *spanner.ReadWriteTransaction, entID, agentID string, fk *FormationKeyWrite) error {
	if _, err := txn.Update(ctx, formationKeyClaimStmt(entID, agentID, fk.Key, fk.Fingerprint)); err != nil {
		if spanner.ErrCode(err) == codes.AlreadyExists {
			return fmt.Errorf("%w: %q", ErrFormationKeyClaimed, fk.Key)
		}
		return err
	}
	return nil
}

// recordFormationReceipt fills in the receipt on the row claimed above.
//
// LAST in the transaction, because the counts it renders do not exist until every
// section has run, and rendered from THIS attempt's values so the stored receipt
// describes the attempt that committed rather than one Spanner discarded and
// retried.
func recordFormationReceipt(ctx context.Context, txn *spanner.ReadWriteTransaction, entID, agentID string, fk *FormationKeyWrite, r *CommitReceipt) error {
	blob, err := fk.Render(r)
	if err != nil {
		return fmt.Errorf("agentstore: render formation receipt for key %q: %w", fk.Key, err)
	}
	if _, err := txn.Update(ctx, formationReceiptStmt(entID, agentID, fk.Key, blob)); err != nil {
		return err
	}
	return nil
}

// The three statements this file issues, as builders so the adversarial guard can
// exercise them directly. See TestFormationKeyStmtsAlwaysClamped, which is this
// file's substitute for the package-wide static scan: the claim is a DML INSERT
// that binds the tenant keys as INSERT VALUES rather than a WHERE clamp, which the
// scan's regexp cannot recognize even though the write can only land in the
// caller's own slice. That is the same exemption embedding.go carries, on the same
// terms and for the same reason.
func formationKeyClaimStmt(entID, agentID, key, fingerprint string) spanner.Statement {
	return spanner.Statement{
		SQL: `INSERT INTO AgentFormationKeys (EnterpriseId, AgentInstanceId, FormationKey, Fingerprint, CreatedAt)
		      VALUES (@ent, @agent, @key, @fp, PENDING_COMMIT_TIMESTAMP())`,
		Params: map[string]any{"ent": entID, "agent": agentID, "key": key, "fp": fingerprint},
	}
}

func formationReceiptStmt(entID, agentID, key string, blob []byte) spanner.Statement {
	return spanner.Statement{
		SQL: `UPDATE AgentFormationKeys SET Receipt = @receipt
		      WHERE EnterpriseId = @ent AND AgentInstanceId = @agent AND FormationKey = @key`,
		Params: map[string]any{"ent": entID, "agent": agentID, "key": key, "receipt": blob},
	}
}

func formationKeyLookupStmt(entID, agentID, key string) spanner.Statement {
	return spanner.Statement{
		SQL: `SELECT Fingerprint, Receipt, CreatedAt FROM AgentFormationKeys
		      WHERE EnterpriseId = @ent AND AgentInstanceId = @agent AND FormationKey = @key`,
		Params: map[string]any{"ent": entID, "agent": agentID, "key": key},
	}
}

// LookupFormationReceipt reads the receipt a previous formation stored under key,
// returning the stored bytes and the commit timestamp of the transaction that
// wrote them.
//
// The commit timestamp comes from the ROW'S OWN COLUMN rather than from the stored
// bytes, because it did not exist when those bytes were rendered. Returning "now"
// instead would let a caller conclude a write happened at a moment when nothing
// did.
//
// A fingerprint mismatch is ErrFormationKeyReused, never a receipt: the key was
// spent on a different conversation, and answering with that conversation's
// outcome would tell the caller their formation succeeded when it never ran.
//
// It is the read behind both idempotency paths: the pre-check a formation does
// before spending anything, and the answer to a claim collision.
func (s *Store) LookupFormationReceipt(ctx context.Context, dbPath, entID string, sc ScopeSet, key, fingerprint string) ([]byte, time.Time, error) {
	agentID, err := sc.writeTarget()
	if err != nil {
		return nil, time.Time{}, err
	}
	dp, err := s.dp(ctx, dbPath)
	if err != nil {
		return nil, time.Time{}, fmt.Errorf("data-plane client for %s: %w", dbPath, err)
	}
	iter := dp.Single().Query(ctx, formationKeyLookupStmt(entID, agentID, key))
	defer iter.Stop()
	row, err := iter.Next()
	if err != nil {
		// Any iteration error other than exhaustion is a real failure; exhaustion
		// means the key has never been used, which is the ordinary first-formation
		// case.
		if errors.Is(err, iterator.Done) {
			return nil, time.Time{}, ErrFormationKeyNotFound
		}
		return nil, time.Time{}, err
	}
	var storedFP string
	var blob []byte
	var ts time.Time
	if err := row.Columns(&storedFP, &blob, &ts); err != nil {
		return nil, time.Time{}, err
	}
	if storedFP != fingerprint {
		return nil, time.Time{}, fmt.Errorf("%w: %q", ErrFormationKeyReused, key)
	}
	if len(blob) == 0 {
		// The claim and the receipt write are one transaction, so a claimed key
		// always carries a receipt. A row without one cannot answer the question it
		// exists to answer, and synthesizing an empty receipt would attest to a
		// formation nothing has a record of.
		return nil, time.Time{}, fmt.Errorf("agentstore: formation key %q has no recorded receipt", key)
	}
	return blob, ts, nil
}
