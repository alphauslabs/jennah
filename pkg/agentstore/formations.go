package agentstore

import (
	"context"
	"errors"
	"fmt"
	"time"

	"cloud.google.com/go/spanner"
	"github.com/google/uuid"
	"google.golang.org/api/iterator"
	"google.golang.org/grpc/codes"
)

// Submitted formations (add-remote-mcp): the record a formation carries between
// the request that submitted it and the attempt that finishes it. See the
// AgentFormations DDL for why it is a data-plane table and why it expires.
//
// THE LIFECYCLE, and the one rule every transition below keeps:
//
//	ACCEPTED --claim--> RUNNING --finish--> FINISHED
//	    ^                  |  \---fail----> FAILED
//	    +----requeue-------+
//
// Every transition out of RUNNING is FENCED on the attempt number the claim
// returned. A claim increments Attempts, so an attempt that outlived its lease (a
// stopped instance, a stalled model call) and comes back to finish finds the number
// moved on and changes nothing. That is what lets recovery reclaim a lapsed lease
// without knowing whether its holder is dead or merely slow.
//
// The memory commit that finishes a formation lives in memory.go (FormationFinish
// on MemoryCommit), because it must be the SAME transaction as the memory. The
// transitions here are the ones that write no memory.

// FormationState is where a submitted formation stands. The values are stored.
type FormationState string

const (
	FormationAccepted FormationState = "ACCEPTED"
	FormationRunning  FormationState = "RUNNING"
	FormationFinished FormationState = "FINISHED"
	FormationFailed   FormationState = "FAILED"
)

// Terminal reports whether no further transition can happen.
func (st FormationState) Terminal() bool {
	return st == FormationFinished || st == FormationFailed
}

var (
	// ErrFormationNotFound is a formation id the scope does not hold, including
	// one whose record has expired. Never a fault: the caller answers NOT_FOUND.
	ErrFormationNotFound = errors.New("formation not found")
	// ErrFormationNotClaimable is a claim that found the formation terminal, or
	// held by an attempt whose lease has not lapsed. Another attempt owns it; the
	// claimer walks away.
	ErrFormationNotClaimable = errors.New("formation is not claimable")
	// ErrFormationFenced is a transition refused because the formation's attempt
	// number moved past the caller's: a newer attempt owns it now. Nothing was
	// written, and nothing should be.
	ErrFormationFenced = errors.New("formation was claimed by a newer attempt")
)

// FormationPrincipal names who submitted a formation. It names WHO, never what
// they could do: the runner re-reads that principal's authority when the
// formation runs.
type FormationPrincipal struct {
	// Kind is the caller kind as authctx reports it ("user" or "api_key").
	Kind string
	// ID is the user id. For a key, it is the id of the user who created it, as
	// the request identity carries it.
	ID string
	// APIKeyID is set when the submitter authenticated with an API key.
	APIKeyID string
}

// FormationRef addresses one submitted formation. Its fields are unexported, so a
// ref can only come from this package: from AcceptFormation, GetFormation or
// ListOwedFormations. That is the evidence a transition needs that the
// (enterprise, scope) it clamps to was resolved by the platform rather than taken
// from a request, the same discipline ScopeSet keeps for per-request statements.
type FormationRef struct {
	ent, agent, id string
}

func (r FormationRef) EnterpriseID() string { return r.ent }
func (r FormationRef) ScopeID() string      { return r.agent }
func (r FormationRef) FormationID() string  { return r.id }

// Formation is a submitted formation's stored record.
type Formation struct {
	Ref         FormationRef
	Key         string
	Fingerprint string
	State       FormationState
	// Request is the serialized submission, held only until the formation is
	// terminal.
	Request   []byte
	Principal FormationPrincipal
	Attempts  int64
	// LeaseUntil is zero once the formation is terminal.
	LeaseUntil time.Time
	// Receipt is the serialized receipt, set when FINISHED. Like an
	// AgentFormationKeys receipt it carries no commit timestamp; CommittedAt does.
	Receipt        []byte
	FailureReason  string
	FailureMessage string
	AcceptedAt     time.Time
	// FinishedAt is zero until the formation is terminal.
	FinishedAt time.Time
	// CommittedAt is the commit timestamp of the memory the formation wrote, and
	// zero when it wrote none.
	CommittedAt time.Time
}

// FormationSubmission is what AcceptFormation records.
type FormationSubmission struct {
	// Key is the caller's formation key, or empty. Length-checked by the caller
	// against MaxFormationKeyLen.
	Key string
	// Fingerprint is the request hash, computed by the caller exactly as for
	// FormMemory, so the key space is shared and comparable.
	Fingerprint string
	// Request is the serialized submission. Opaque here.
	Request   []byte
	Principal FormationPrincipal
}

// AcceptFormation records a submission and returns the formation it resolves to.
//
// With a key, the submission resolves to ONE formation per scope:
//   - a formation already submitted under the key is returned as it stands when
//     it is accepted, running or finished, and nothing new is recorded;
//   - a FAILED one is replaced by a new formation, since it wrote nothing;
//   - a key FormMemory already completed is adopted: a FINISHED formation carrying
//     that receipt is recorded and returned, so the submit path answers content a
//     synchronous call formed;
//   - a key spent on different content is ErrFormationKeyReused, from either
//     table, exactly as FormMemory refuses it.
//
// A new formation is ACCEPTED and due at once (LeaseUntil is the accepting
// instant), so the accepting node can claim it immediately and recovery picks it up
// if that node never does.
//
// The returned bool reports whether this call recorded a new formation. It is for
// the caller's decision to start running it, never for the caller's caller: a
// resend is not marked as one on the wire.
func (s *Store) AcceptFormation(ctx context.Context, dbPath, entID string, sc ScopeSet, sub FormationSubmission) (*Formation, bool, error) {
	agentID, err := sc.writeTarget()
	if err != nil {
		return nil, false, err
	}
	if len(sub.Key) > MaxFormationKeyLen {
		return nil, false, fmt.Errorf("agentstore: formation key exceeds %d bytes", MaxFormationKeyLen)
	}
	dp, err := s.dp(ctx, dbPath)
	if err != nil {
		return nil, false, fmt.Errorf("data-plane client for %s: %w", dbPath, err)
	}

	// A row written by this transaction carries a pending commit timestamp, and
	// Spanner refuses to read such a row back inside the transaction that wrote it.
	// So a new row's id is carried out, and the row is read once the transaction has
	// committed.
	accept := func() (*Formation, bool, error) {
		var out *Formation
		var written string
		var created bool
		_, err := dp.ReadWriteTransaction(ctx, func(ctx context.Context, txn *spanner.ReadWriteTransaction) error {
			out, written, created = nil, "", false
			id := uuid.NewString()
			ref := FormationRef{ent: entID, agent: agentID, id: id}

			if sub.Key != "" {
				existing, err := readOneFormation(ctx, txn, formationByKeyStmt(entID, agentID, sub.Key))
				switch {
				case err == nil:
					if existing.Fingerprint != sub.Fingerprint {
						return fmt.Errorf("%w: %q", ErrFormationKeyReused, sub.Key)
					}
					if existing.State != FormationFailed {
						out = existing
						return nil
					}
					// A FAILED formation wrote nothing, so the key protects nothing
					// yet, exactly as a failed FormMemory leaves its key unclaimed.
					// Answering a resend with the failure would make the key unusable
					// for good; it is replaced by a new formation instead.
					if _, err := txn.Update(ctx, formationDeleteStmt(existing.Ref)); err != nil {
						return err
					}
				case !errors.Is(err, ErrFormationNotFound):
					return err
				}

				// Not submitted before; perhaps formed synchronously before.
				blob, committedAt, found, err := lookupFormationKeyIn(ctx, txn, entID, agentID, sub.Key, sub.Fingerprint)
				if err != nil {
					return err
				}
				if found {
					if _, err := txn.Update(ctx, formationAdoptStmt(ref, sub, blob, committedAt)); err != nil {
						return err
					}
					written = id
					return nil
				}
			}

			if _, err := txn.Update(ctx, formationAcceptStmt(ref, sub)); err != nil {
				return err
			}
			written, created = id, true
			return nil
		})
		if err != nil || written == "" {
			return out, created, err
		}
		f, err := readOneFormation(ctx, dp.Single(), formationGetStmt(entID, agentID, written))
		return f, created, err
	}

	f, created, err := accept()
	// Two submissions under one key that both missed the read race to insert, and
	// the unique index refuses the second. Its transaction wrote nothing; reading
	// again now finds the winner.
	if spanner.ErrCode(err) == codes.AlreadyExists && sub.Key != "" {
		f, created, err = accept()
	}
	if err != nil {
		return nil, false, err
	}
	return f, created, nil
}

// lookupFormationKeyIn is LookupFormationReceipt inside a transaction: the stored
// receipt and its commit time when the key was formed with this fingerprint,
// found=false when the key was never used, ErrFormationKeyReused otherwise.
func lookupFormationKeyIn(ctx context.Context, txn *spanner.ReadWriteTransaction, entID, agentID, key, fingerprint string) ([]byte, time.Time, bool, error) {
	iter := txn.Query(ctx, formationKeyLookupStmt(entID, agentID, key))
	defer iter.Stop()
	row, err := iter.Next()
	if errors.Is(err, iterator.Done) {
		return nil, time.Time{}, false, nil
	}
	if err != nil {
		return nil, time.Time{}, false, err
	}
	var storedFP string
	var blob []byte
	var ts time.Time
	if err := row.Columns(&storedFP, &blob, &ts); err != nil {
		return nil, time.Time{}, false, err
	}
	if storedFP != fingerprint {
		return nil, time.Time{}, false, fmt.Errorf("%w: %q", ErrFormationKeyReused, key)
	}
	if len(blob) == 0 {
		return nil, time.Time{}, false, fmt.Errorf("agentstore: formation key %q has no recorded receipt", key)
	}
	return blob, ts, true, nil
}

// GetFormation reads one submitted formation in the admitted scope.
// ErrFormationNotFound covers an id from another scope as well as an unknown or
// expired one, so a read never confirms a formation exists elsewhere.
func (s *Store) GetFormation(ctx context.Context, dbPath, entID string, sc ScopeSet, formationID string) (*Formation, error) {
	agentID, err := sc.writeTarget()
	if err != nil {
		return nil, err
	}
	dp, err := s.dp(ctx, dbPath)
	if err != nil {
		return nil, fmt.Errorf("data-plane client for %s: %w", dbPath, err)
	}
	return readOneFormation(ctx, dp.Single(), formationGetStmt(entID, agentID, formationID))
}

// ClaimFormation takes a due formation for one attempt: RUNNING, Attempts plus
// one, leased for lease. Due means ACCEPTED and past its LeaseUntil, or RUNNING
// with a lapsed lease. Anything else is ErrFormationNotClaimable.
//
// The returned record carries the new attempt number, which is the fence every
// later transition of this attempt must present.
//
// The comparison is against the DATABASE'S clock (CURRENT_TIMESTAMP), never a
// node's: every node that might claim compares against the same clock, so skew
// between instances cannot let two of them both see a lease as lapsed.
func (s *Store) ClaimFormation(ctx context.Context, dbPath string, ref FormationRef, lease time.Duration) (*Formation, error) {
	if lease <= 0 {
		return nil, fmt.Errorf("agentstore: claim lease must be positive, got %v", lease)
	}
	dp, err := s.dp(ctx, dbPath)
	if err != nil {
		return nil, fmt.Errorf("data-plane client for %s: %w", dbPath, err)
	}
	var out *Formation
	_, err = dp.ReadWriteTransaction(ctx, func(ctx context.Context, txn *spanner.ReadWriteTransaction) error {
		out = nil
		n, err := txn.Update(ctx, formationClaimStmt(ref, lease))
		if err != nil {
			return err
		}
		if n == 0 {
			return ErrFormationNotClaimable
		}
		f, err := readOneFormation(ctx, txn, formationGetStmt(ref.ent, ref.agent, ref.id))
		if err != nil {
			return err
		}
		out = f
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// FinishFormationWithoutCommit ends an attempt that completed and wrote no
// memory: extraction found nothing, or reconciliation judged everything known or
// rejected. The receipt is stored and CommittedAt stays NULL.
func (s *Store) FinishFormationWithoutCommit(ctx context.Context, dbPath string, ref FormationRef, attempt int64, receipt []byte) error {
	return s.fencedTransition(ctx, dbPath, formationFinishStmt(ref, attempt, receipt))
}

// FailFormation ends an attempt for good: FAILED with a machine-readable reason
// and a message in the platform's own terms.
func (s *Store) FailFormation(ctx context.Context, dbPath string, ref FormationRef, attempt int64, reason, message string) error {
	return s.fencedTransition(ctx, dbPath, formationFailStmt(ref, attempt, reason, message))
}

// FormationFinishWrite finishes a submitted formation inside the memory commit
// that writes its memory (MemoryCommit.FormationFinish).
type FormationFinishWrite struct {
	// Ref is the formation, as the claim returned it. Its enterprise and scope
	// must be the commit's own.
	Ref FormationRef
	// Attempt is the claim's attempt number: the fence.
	Attempt int64
	// Render produces the receipt bytes inside the transaction, once the counts
	// are final, on the terms FormationKeyWrite.Render does: the CommitReceipt it
	// is given has a zero CommitTimestamp, which the row's CommittedAt carries
	// instead.
	Render func(*CommitReceipt) ([]byte, error)
}

// checkFormationFence refuses a commit whose formation is not this commit's slice,
// or is no longer RUNNING under the attempt the commit names.
func checkFormationFence(ctx context.Context, txn *spanner.ReadWriteTransaction, entID, agentID string, fw *FormationFinishWrite) error {
	if fw.Ref.ent != entID || fw.Ref.agent != agentID {
		return fmt.Errorf("agentstore: formation %q belongs to another scope than its commit", fw.Ref.id)
	}
	row, err := txn.ReadRow(ctx, "AgentFormations",
		spanner.Key{fw.Ref.ent, fw.Ref.agent, fw.Ref.id}, []string{"State", "Attempts"})
	if spanner.ErrCode(err) == codes.NotFound {
		return ErrFormationFenced
	}
	if err != nil {
		return err
	}
	var state string
	var attempts int64
	if err := row.Columns(&state, &attempts); err != nil {
		return err
	}
	if FormationState(state) != FormationRunning || attempts != fw.Attempt {
		return ErrFormationFenced
	}
	return nil
}

// finishFormationIn is the commit's last statement for a submitted formation.
// Fenced again, although checkFormationFence ran in this same transaction, so the
// guarantee does not rest on the two staying in one transaction forever.
func finishFormationIn(ctx context.Context, txn *spanner.ReadWriteTransaction, fw *FormationFinishWrite, r *CommitReceipt) error {
	blob, err := fw.Render(r)
	if err != nil {
		return fmt.Errorf("agentstore: render receipt for formation %q: %w", fw.Ref.id, err)
	}
	n, err := txn.Update(ctx, formationCommitFinishStmt(fw.Ref, fw.Attempt, blob))
	if err != nil {
		return err
	}
	if n == 0 {
		return ErrFormationFenced
	}
	return nil
}

// RequeueFormation hands an attempt that failed transiently back to recovery:
// ACCEPTED, due again after delay. The attempt number is kept, so the attempt
// bound counts this attempt.
func (s *Store) RequeueFormation(ctx context.Context, dbPath string, ref FormationRef, attempt int64, delay time.Duration) error {
	if delay < 0 {
		delay = 0
	}
	return s.fencedTransition(ctx, dbPath, formationRequeueStmt(ref, attempt, delay))
}

// ExtendFormationLease sets a running attempt's lease to lease from now. A claim
// is taken before the formation's model, and so its worst case, is known; the
// runner extends the lease to that worst case once it is, so a slow formation is
// not reclaimed by recovery while it is still running.
func (s *Store) ExtendFormationLease(ctx context.Context, dbPath string, ref FormationRef, attempt int64, lease time.Duration) error {
	if lease <= 0 {
		return fmt.Errorf("agentstore: lease must be positive, got %v", lease)
	}
	return s.fencedTransition(ctx, dbPath, formationExtendStmt(ref, attempt, lease))
}

// fencedTransition applies one fenced UPDATE, reporting ErrFormationFenced when
// the fence held it back.
func (s *Store) fencedTransition(ctx context.Context, dbPath string, stmt spanner.Statement) error {
	dp, err := s.dp(ctx, dbPath)
	if err != nil {
		return fmt.Errorf("data-plane client for %s: %w", dbPath, err)
	}
	_, err = dp.ReadWriteTransaction(ctx, func(ctx context.Context, txn *spanner.ReadWriteTransaction) error {
		n, err := txn.Update(ctx, stmt)
		if err != nil {
			return err
		}
		if n == 0 {
			return ErrFormationFenced
		}
		return nil
	})
	return err
}

// ListOwedFormations returns up to limit formations, across every enterprise in
// the database, whose LeaseUntil has passed: work nobody holds. It reads
// identifiers only. Each ref goes to ClaimFormation, whose own statement is
// clamped to the ref's enterprise and scope and decides for itself whether the
// formation is still due.
//
// ENTERPRISE-WIDE BY DESIGN, and the only statement in this file that is.
// Recovery serves the region, not a tenant, and has no request to take an
// enterprise from. See TestFormationStmtsAlwaysClamped for what it is held to
// instead.
func (s *Store) ListOwedFormations(ctx context.Context, dbPath string, limit int) ([]FormationRef, error) {
	if limit <= 0 {
		return nil, nil
	}
	dp, err := s.dp(ctx, dbPath)
	if err != nil {
		return nil, fmt.Errorf("data-plane client for %s: %w", dbPath, err)
	}
	iter := dp.Single().Query(ctx, formationOwedStmt(limit))
	defer iter.Stop()
	var out []FormationRef
	for {
		row, err := iter.Next()
		if errors.Is(err, iterator.Done) {
			return out, nil
		}
		if err != nil {
			return nil, err
		}
		var r FormationRef
		if err := row.Columns(&r.ent, &r.agent, &r.id); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
}

// --- statements ---------------------------------------------------------------
//
// Builders so TestFormationStmtsAlwaysClamped can exercise them directly. The file
// is exempt from the package-wide static scan for two reasons, each covered by
// that test instead: the accept and adopt statements are DML INSERTs that bind the
// tenant keys as VALUES rather than a WHERE clamp (formationkey.go's exemption),
// and the owed listing is enterprise-wide by design.

// formationColumns is the column list every read selects, in scanFormation's
// order.
const formationColumns = `EnterpriseId, AgentInstanceId, FormationId, FormationKey, Fingerprint, State,
	Request, PrincipalKind, PrincipalId, ApiKeyId, Attempts, LeaseUntil, Receipt,
	FailureReason, FailureMessage, AcceptedAt, FinishedAt, CommittedAt`

func formationGetStmt(entID, agentID, formationID string) spanner.Statement {
	return spanner.Statement{
		SQL: `SELECT ` + formationColumns + ` FROM AgentFormations
		      WHERE EnterpriseId = @ent AND AgentInstanceId = @agent AND FormationId = @id`,
		Params: map[string]any{"ent": entID, "agent": agentID, "id": formationID},
	}
}

func formationByKeyStmt(entID, agentID, key string) spanner.Statement {
	return spanner.Statement{
		SQL: `SELECT ` + formationColumns + ` FROM AgentFormations
		      WHERE EnterpriseId = @ent AND AgentInstanceId = @agent AND FormationKey = @key`,
		Params: map[string]any{"ent": entID, "agent": agentID, "key": key},
	}
}

func formationAcceptStmt(ref FormationRef, sub FormationSubmission) spanner.Statement {
	return spanner.Statement{
		SQL: `INSERT INTO AgentFormations (EnterpriseId, AgentInstanceId, FormationId, FormationKey,
		        Fingerprint, State, Request, PrincipalKind, PrincipalId, ApiKeyId, Attempts,
		        LeaseUntil, AcceptedAt)
		      VALUES (@ent, @agent, @id, @key, @fp, 'ACCEPTED', @request, @pkind, @pid, @keyid, 0,
		        CURRENT_TIMESTAMP(), PENDING_COMMIT_TIMESTAMP())`,
		Params: map[string]any{
			"ent": ref.ent, "agent": ref.agent, "id": ref.id,
			"key": nullIfEmpty(sub.Key), "fp": sub.Fingerprint, "request": sub.Request,
			"pkind": sub.Principal.Kind, "pid": sub.Principal.ID, "keyid": nullIfEmpty(sub.Principal.APIKeyID),
		},
	}
}

func formationAdoptStmt(ref FormationRef, sub FormationSubmission, receipt []byte, committedAt time.Time) spanner.Statement {
	return spanner.Statement{
		SQL: `INSERT INTO AgentFormations (EnterpriseId, AgentInstanceId, FormationId, FormationKey,
		        Fingerprint, State, PrincipalKind, PrincipalId, ApiKeyId, Attempts, Receipt,
		        AcceptedAt, FinishedAt, CommittedAt)
		      VALUES (@ent, @agent, @id, @key, @fp, 'FINISHED', @pkind, @pid, @keyid, 0, @receipt,
		        PENDING_COMMIT_TIMESTAMP(), PENDING_COMMIT_TIMESTAMP(), @committed)`,
		Params: map[string]any{
			"ent": ref.ent, "agent": ref.agent, "id": ref.id,
			"key": nullIfEmpty(sub.Key), "fp": sub.Fingerprint,
			"pkind": sub.Principal.Kind, "pid": sub.Principal.ID, "keyid": nullIfEmpty(sub.Principal.APIKeyID),
			"receipt": receipt, "committed": committedAt,
		},
	}
}

func formationClaimStmt(ref FormationRef, lease time.Duration) spanner.Statement {
	return spanner.Statement{
		SQL: `UPDATE AgentFormations
		      SET State = 'RUNNING', Attempts = Attempts + 1,
		          LeaseUntil = TIMESTAMP_ADD(CURRENT_TIMESTAMP(), INTERVAL @lease SECOND)
		      WHERE EnterpriseId = @ent AND AgentInstanceId = @agent AND FormationId = @id
		        AND State IN ('ACCEPTED', 'RUNNING') AND LeaseUntil <= CURRENT_TIMESTAMP()`,
		Params: map[string]any{"ent": ref.ent, "agent": ref.agent, "id": ref.id, "lease": leaseSeconds(lease)},
	}
}

func formationFinishStmt(ref FormationRef, attempt int64, receipt []byte) spanner.Statement {
	return spanner.Statement{
		SQL: `UPDATE AgentFormations
		      SET State = 'FINISHED', Receipt = @receipt, Request = NULL, LeaseUntil = NULL,
		          FinishedAt = PENDING_COMMIT_TIMESTAMP()
		      WHERE EnterpriseId = @ent AND AgentInstanceId = @agent AND FormationId = @id
		        AND State = 'RUNNING' AND Attempts = @attempt`,
		Params: map[string]any{"ent": ref.ent, "agent": ref.agent, "id": ref.id, "attempt": attempt, "receipt": receipt},
	}
}

// formationCommitFinishStmt is formationFinishStmt for a formation that wrote
// memory: CommittedAt is this transaction's timestamp.
func formationCommitFinishStmt(ref FormationRef, attempt int64, receipt []byte) spanner.Statement {
	return spanner.Statement{
		SQL: `UPDATE AgentFormations
		      SET State = 'FINISHED', Receipt = @receipt, Request = NULL, LeaseUntil = NULL,
		          FinishedAt = PENDING_COMMIT_TIMESTAMP(), CommittedAt = PENDING_COMMIT_TIMESTAMP()
		      WHERE EnterpriseId = @ent AND AgentInstanceId = @agent AND FormationId = @id
		        AND State = 'RUNNING' AND Attempts = @attempt`,
		Params: map[string]any{"ent": ref.ent, "agent": ref.agent, "id": ref.id, "attempt": attempt, "receipt": receipt},
	}
}

func formationExtendStmt(ref FormationRef, attempt int64, lease time.Duration) spanner.Statement {
	return spanner.Statement{
		SQL: `UPDATE AgentFormations
		      SET LeaseUntil = TIMESTAMP_ADD(CURRENT_TIMESTAMP(), INTERVAL @lease SECOND)
		      WHERE EnterpriseId = @ent AND AgentInstanceId = @agent AND FormationId = @id
		        AND State = 'RUNNING' AND Attempts = @attempt`,
		Params: map[string]any{"ent": ref.ent, "agent": ref.agent, "id": ref.id, "attempt": attempt, "lease": leaseSeconds(lease)},
	}
}

func formationFailStmt(ref FormationRef, attempt int64, reason, message string) spanner.Statement {
	return spanner.Statement{
		SQL: `UPDATE AgentFormations
		      SET State = 'FAILED', FailureReason = @reason, FailureMessage = @message,
		          Request = NULL, LeaseUntil = NULL, FinishedAt = PENDING_COMMIT_TIMESTAMP()
		      WHERE EnterpriseId = @ent AND AgentInstanceId = @agent AND FormationId = @id
		        AND State = 'RUNNING' AND Attempts = @attempt`,
		Params: map[string]any{"ent": ref.ent, "agent": ref.agent, "id": ref.id, "attempt": attempt, "reason": reason, "message": message},
	}
}

func formationRequeueStmt(ref FormationRef, attempt int64, delay time.Duration) spanner.Statement {
	return spanner.Statement{
		SQL: `UPDATE AgentFormations
		      SET State = 'ACCEPTED', LeaseUntil = TIMESTAMP_ADD(CURRENT_TIMESTAMP(), INTERVAL @delay SECOND)
		      WHERE EnterpriseId = @ent AND AgentInstanceId = @agent AND FormationId = @id
		        AND State = 'RUNNING' AND Attempts = @attempt`,
		Params: map[string]any{"ent": ref.ent, "agent": ref.agent, "id": ref.id, "attempt": attempt, "delay": leaseSeconds(delay)},
	}
}

func formationDeleteStmt(ref FormationRef) spanner.Statement {
	return spanner.Statement{
		SQL: `DELETE FROM AgentFormations
		      WHERE EnterpriseId = @ent AND AgentInstanceId = @agent AND FormationId = @id
		        AND State = 'FAILED'`,
		Params: map[string]any{"ent": ref.ent, "agent": ref.agent, "id": ref.id},
	}
}

// formationOwedStmt is the one enterprise-wide statement (see ListOwedFormations).
// `LeaseUntil IS NOT NULL` is restated although `<=` implies it, because Spanner
// only serves a NULL_FILTERED index to a query that filters the NULLs out itself.
// The emulator cannot prove that and needs its hint; production ignores the hint,
// as it does for the approvals outbox and the dormancy sweep.
func formationOwedStmt(limit int) spanner.Statement {
	return spanner.Statement{
		SQL: `SELECT EnterpriseId, AgentInstanceId, FormationId
		      FROM AgentFormations@{FORCE_INDEX=AgentFormationsOwed,spanner_emulator.disable_query_null_filtered_index_check=true}
		      WHERE LeaseUntil IS NOT NULL AND LeaseUntil <= CURRENT_TIMESTAMP()
		      ORDER BY LeaseUntil
		      LIMIT @limit`,
		Params: map[string]any{"limit": int64(limit)},
	}
}

// leaseSeconds rounds a duration up to whole seconds, the unit TIMESTAMP_ADD
// takes, so a sub-second lease is never rounded down to an instant already past.
func leaseSeconds(d time.Duration) int64 {
	s := int64(d / time.Second)
	if d%time.Second != 0 {
		s++
	}
	return s
}

func nullIfEmpty(s string) spanner.NullString {
	return spanner.NullString{StringVal: s, Valid: s != ""}
}

// formationReader is the read surface readOneFormation needs, satisfied by both a
// single-use read and a read-write transaction.
type formationReader interface {
	Query(ctx context.Context, stmt spanner.Statement) *spanner.RowIterator
}

func readOneFormation(ctx context.Context, r formationReader, stmt spanner.Statement) (*Formation, error) {
	iter := r.Query(ctx, stmt)
	defer iter.Stop()
	row, err := iter.Next()
	if errors.Is(err, iterator.Done) {
		return nil, ErrFormationNotFound
	}
	if err != nil {
		return nil, err
	}
	return scanFormation(row)
}

func scanFormation(row *spanner.Row) (*Formation, error) {
	var (
		f                           Formation
		key, keyID, reason, message spanner.NullString
		state                       string
		lease, finished, committed  spanner.NullTime
	)
	if err := row.Columns(&f.Ref.ent, &f.Ref.agent, &f.Ref.id, &key, &f.Fingerprint, &state,
		&f.Request, &f.Principal.Kind, &f.Principal.ID, &keyID, &f.Attempts, &lease, &f.Receipt,
		&reason, &message, &f.AcceptedAt, &finished, &committed); err != nil {
		return nil, err
	}
	f.Key = key.StringVal
	f.State = FormationState(state)
	f.Principal.APIKeyID = keyID.StringVal
	f.FailureReason = reason.StringVal
	f.FailureMessage = message.StringVal
	if lease.Valid {
		f.LeaseUntil = lease.Time
	}
	if finished.Valid {
		f.FinishedAt = finished.Time
	}
	if committed.Valid {
		f.CommittedAt = committed.Time
	}
	return &f, nil
}
