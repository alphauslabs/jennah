package lifecycle

import (
	"context"
	"errors"
	"fmt"
	"time"

	"cloud.google.com/go/spanner"
	"google.golang.org/api/iterator"
	"google.golang.org/grpc/codes"
)

// ErrNoIntent is returned when a subject has no recorded intent. It is not by
// itself evidence that the subject has nothing unfinished: an intent is an
// additional, more precise signal, and a subject stranded by a binary that predates
// this journal has no intent at all. Detection is on the subject's own persisted
// state; see the sweep.
var ErrNoIntent = errors.New("lifecycle: no intent for subject")

// Backend is the backend-neutral interface for the lifecycle-intent journal.
// Both the Cloud Spanner Store and the PostgreSQL store implement Backend and
// are verified against internal/lifecycle/conformance.
type Backend interface {
	Record(ctx context.Context, rec IntentRecord) error
	Resolve(ctx context.Context, res IntentResolve) error
	Get(ctx context.Context, enterpriseID, kind, key string) (*Intent, error)
	OverdueInScope(ctx context.Context, scope string, now time.Time, limit int64) ([]*Intent, error)
	Claim(ctx context.Context, enterpriseID, kind, key, driving string) (bool, error)
	Release(ctx context.Context, enterpriseID, kind, key, detail string) error
}

// Store is the lifecycle-intent journal over the control-plane Spanner client.
//
// READS ARE STRONG, ALWAYS. Elsewhere the control plane trades freshness for
// latency on reads that happen per request, and pays for it with an asymmetry — a
// stale read may confirm presence but never absence. That trade has nothing to
// offer here, for two reasons. This journal is read on a lifecycle transition or a
// sweep, never on the request hot path, so there is no latency to buy. And every
// negative it can return is load-bearing in the direction staleness gets wrong: "no
// intent is in flight for this subject" gates whether a second driver starts, and
// "nothing in this scope is overdue" is the sweep reporting itself clean. A stale
// negative would turn either into a wrong answer, so there is no read here worth
// making stale.
type Store struct {
	sc *spanner.Client
}

// New returns a Store over the control-plane Spanner client. The journal lives in
// MainDB beside the directories whose transitions it records — that co-location is
// what lets a caller commit an intent and its directory write in ONE transaction.
func New(sc *spanner.Client) *Store { return &Store{sc: sc} }

var _ Backend = (*Store)(nil)

// Record writes or resets an intent in its own transaction. Callers that need
// the intent to commit atomically with a directory mutation in Spanner use
// RecordMutation instead.
func (s *Store) Record(ctx context.Context, rec IntentRecord) error {
	_, err := s.sc.Apply(ctx, []*spanner.Mutation{
		RecordMutation(rec.EnterpriseID, rec.Kind, rec.Key, rec.Operation, rec.Scope, rec.Deadline),
	})
	return err
}

// Resolve deletes an intent in its own transaction. Resolving an already absent
// intent is a no-op.
func (s *Store) Resolve(ctx context.Context, res IntentResolve) error {
	_, err := s.sc.Apply(ctx, []*spanner.Mutation{
		ResolveMutation(res.EnterpriseID, res.Kind, res.Key),
	})
	return err
}

// DefaultBudget is how long a two-plane transition may run before a sweep treats it
// as unfinished and drives it to a terminal state.
//
// FIXED AND CONSERVATIVE, on purpose. The number bounds how long a stuck resource
// stays stuck, and being generous costs only that; being tight is what does damage,
// because the sweep would start finishing work that was still legitimately in
// progress. Spanner schema changes are queued and can take minutes, and a teardown
// issues a DROP per table, so a value in the low minutes would be too tight on a
// dataset with many tables.
//
// It is a constant rather than configuration because nothing about the contract
// depends on the value — a caller may pass its own deadline, and the sweep reads
// whatever was recorded. If spawn or declaration latency ever varies enough by region
// to matter, the right move is a per-call budget at the call site, not a knob that
// changes the meaning of every intent already in the table.
const DefaultBudget = 15 * time.Minute

// Deadline returns the default deadline for a transition beginning at now.
func Deadline(now time.Time) time.Time { return now.Add(DefaultBudget) }

// Intent is one unfinished lifecycle transition.
type Intent struct {
	Enterprise string
	Kind       string
	Key        string
	Operation  string
	Scope      string
	State      string
	Deadline   time.Time
	Attempts   int64
	LastError  string
	CreatedAt  time.Time
	UpdatedAt  time.Time
}

// Overdue reports whether the intent's deadline has passed as of now. It is the
// whole of the sweep's "does this need finishing" test — there is deliberately no
// liveness check, no lease, and no crash detection. A transition that failed
// CLEANLY, returning an error to its caller and leaving its subject in an
// intermediate state on purpose, is indistinguishable at rest from one whose process
// died, and the clean failure is the more common of the two. Anything keyed on how
// the transition stopped would miss it.
func (in *Intent) Overdue(now time.Time) bool { return !now.Before(in.Deadline) }

// SubjectKey composes a subject key from its parts, WITHIN one enterprise. The
// enterprise is not a part: it is the journal's leading key column, so a subject key
// names only the resource.
//
// Most kinds need no composition — a dataset intent's key is the dataset id, an agent
// intent's is the instance id. Only a schema intent is composite (dataset + logical
// table), which is why this exists and why the separator has to be safe.
//
// '/' is the separator and no part may contain one, which is guaranteed upstream
// rather than hoped for: authz.IsValidResourceID excludes '/' from agent and dataset
// ids because the id binds as a single REST path segment, and logical table names are
// ^[a-z][a-z0-9_]*$. The check here is belt to that brace — a caller assembling a key
// from something new gets an error rather than a key that silently collides with
// another subject's.
func SubjectKey(parts ...string) (string, error) {
	if len(parts) == 0 {
		return "", errors.New("lifecycle: a subject key needs at least one part")
	}
	out := ""
	for i, p := range parts {
		if p == "" {
			return "", fmt.Errorf("lifecycle: subject key part %d is empty", i)
		}
		for j := 0; j < len(p); j++ {
			if p[j] == '/' {
				return "", fmt.Errorf("lifecycle: subject key part %q contains the '/' separator", p)
			}
		}
		if i > 0 {
			out += "/"
		}
		out += p
	}
	return out, nil
}

// IntentRecord describes a lifecycle intent to record atomically alongside a
// control-plane write, independent of the storage driver.
type IntentRecord struct {
	EnterpriseID string
	Kind         string
	Key          string
	Operation    string
	Scope        string
	Deadline     time.Time
}

// IntentResolve identifies a lifecycle intent to resolve atomically alongside a
// control-plane write, independent of the storage driver.
type IntentResolve struct {
	EnterpriseID string
	Kind         string
	Key          string
}

// RecordMutation returns the mutation that records an intent.
//
// It returns a MUTATION rather than applying one, and that is the point of the API.
// The intent has to commit in the same transaction as the authoritative write that
// begins the transition — the directory row moving to its intermediate state —
// because an intent written in a separate commit leaves a window where the
// transition has started and nothing records it. Callers pass this alongside their
// own mutations to one Apply or buffer it into their own read-write transaction.
//
// InsertOrUpdate rather than Insert: re-driving a transition that is already
// recorded must not fail on the intent. Attempts is reset here and bumped by Fail,
// so it counts attempts at THIS transition rather than over the subject's history.
func RecordMutation(enterpriseID, kind, key, operation, scope string, deadline time.Time) *spanner.Mutation {
	return spanner.InsertOrUpdateMap("LifecycleIntents", map[string]any{
		"EnterpriseId": enterpriseID,
		"SubjectKind":  kind,
		"SubjectKey":   key,
		"Operation":    operation,
		"Scope":        scope,
		"State":        StatePending,
		"Deadline":     deadline,
		"Attempts":     int64(0),
		"CreatedAt":    spanner.CommitTimestamp,
		"UpdatedAt":    spanner.CommitTimestamp,
	})
}

// ResolveMutation returns the mutation that resolves an intent, for the same reason
// RecordMutation returns one: resolution must commit with the write that makes the
// transition observably finished, or a crash between the two would leave a resolved
// intent over an unfinished subject — the one drift no sweep could then detect.
//
// Resolution is a DELETE. A finished intent is not a row: the journal is meant to
// stay proportional to work in flight, and the outcome is carried by the subject's
// own directory row plus the observability signals emitted at resolution. Deleting a
// row that is already gone is a no-op, so resolving twice is safe.
func ResolveMutation(enterpriseID, kind, key string) *spanner.Mutation {
	return spanner.Delete("LifecycleIntents", spanner.Key{enterpriseID, kind, key})
}

// Get reads one subject's intent. Absent is ErrNoIntent.
func (s *Store) Get(ctx context.Context, enterpriseID, kind, key string) (*Intent, error) {
	stmt := spanner.Statement{
		SQL: `SELECT EnterpriseId, SubjectKind, SubjectKey, Operation, Scope, State,
		             Deadline, Attempts, LastError, CreatedAt, UpdatedAt
		      FROM LifecycleIntents
		      WHERE EnterpriseId = @ent AND SubjectKind = @kind AND SubjectKey = @key`,
		Params: map[string]any{"ent": enterpriseID, "kind": kind, "key": key},
	}
	txn := s.sc.ReadOnlyTransaction()
	defer txn.Close()
	it := txn.Query(ctx, stmt)
	defer it.Stop()
	row, err := it.Next()
	if errors.Is(err, iterator.Done) {
		return nil, ErrNoIntent
	}
	if err != nil {
		return nil, err
	}
	return scanIntent(row)
}

// OverdueInScope lists the intents in one scope whose deadline has passed, oldest
// deadline first, bounded by limit.
//
// SCOPED, NOT GLOBAL, and that shape is deliberate: every caller reconciles one
// data-plane locus at a time — the agent sweep one region, the dataset sweep one
// database — so this is an index range read on (Scope, Deadline) rather than a scan
// of every overdue intent in the fleet filtered afterwards. A fleet-wide sweep is
// the caller iterating its configured scopes, which it already does to reach them.
//
// The statement clamps Scope but no enterprise, which is correct and is the one
// cross-tenant read in this package: unfinished work in a database belongs to
// whichever tenants own it, and an operator asking "what is stuck here" cannot know
// the tenants in advance. Nothing about it is reachable from a tenant request path.
func (s *Store) OverdueInScope(ctx context.Context, scope string, now time.Time, limit int64) ([]*Intent, error) {
	stmt := spanner.Statement{
		SQL: `SELECT EnterpriseId, SubjectKind, SubjectKey, Operation, Scope, State,
		             Deadline, Attempts, LastError, CreatedAt, UpdatedAt
		      FROM LifecycleIntents
		      WHERE Scope = @scope AND Deadline <= @now
		      ORDER BY Deadline
		      LIMIT @limit`,
		Params: map[string]any{"scope": scope, "now": now, "limit": limit},
	}
	txn := s.sc.ReadOnlyTransaction()
	defer txn.Close()
	it := txn.Query(ctx, stmt)
	defer it.Stop()
	var out []*Intent
	for {
		row, err := it.Next()
		if errors.Is(err, iterator.Done) {
			return out, nil
		}
		if err != nil {
			return nil, err
		}
		in, err := scanIntent(row)
		if err != nil {
			return nil, err
		}
		out = append(out, in)
	}
}

// Claim moves an intent from PENDING to a driving state (StateCompleting or
// StateRollingBack) and bumps Attempts, reporting whether the claim was taken.
//
// This is what keeps two sweeps from driving one intent at once. It is a
// read-modify-write in a single transaction because a blind write cannot express
// "only if nobody else has it": an already-claimed intent must leave the second
// caller with false, not with a silently overwritten claim. A claim is not a lease —
// it does not expire — because the deadline already bounds how long an intent may sit
// unfinished, and a claim that expired on its own would let two sweeps overlap in
// exactly the window the claim exists to prevent. A sweep that dies mid-claim leaves
// the intent claimed, which the next run reports as needing an operator rather than
// racing.
func (s *Store) Claim(ctx context.Context, enterpriseID, kind, key, driving string) (bool, error) {
	if driving != StateCompleting && driving != StateRollingBack {
		return false, fmt.Errorf("lifecycle: %q is not a driving state", driving)
	}
	claimed := false
	_, err := s.sc.ReadWriteTransaction(ctx, func(ctx context.Context, txn *spanner.ReadWriteTransaction) error {
		claimed = false
		row, err := txn.ReadRow(ctx, "LifecycleIntents", spanner.Key{enterpriseID, kind, key}, []string{"State", "Attempts"})
		if spanner.ErrCode(err) == codes.NotFound {
			return nil
		}
		if err != nil {
			return err
		}
		var (
			state    string
			attempts int64
		)
		if err := row.Columns(&state, &attempts); err != nil {
			return err
		}
		if state != StatePending {
			return nil
		}
		claimed = true
		return txn.BufferWrite([]*spanner.Mutation{
			spanner.UpdateMap("LifecycleIntents", map[string]any{
				"EnterpriseId": enterpriseID,
				"SubjectKind":  kind,
				"SubjectKey":   key,
				"State":        driving,
				"Attempts":     attempts + 1,
				"UpdatedAt":    spanner.CommitTimestamp,
			}),
		})
	})
	if err != nil {
		return false, err
	}
	return claimed, nil
}

// Release returns a claimed intent to PENDING and records why the attempt did not
// finish, so the next sweep picks it up rather than finding it wedged in a driving
// state forever.
//
// It does NOT extend the deadline. The deadline records when this transition was
// expected to be done, and pushing it out on every failed attempt would let a
// subject that can never be finished stay quietly under the threshold and out of
// every report. Attempts and LastError are how a repeatedly-failing intent becomes
// visible; the deadline stays where it was set.
func (s *Store) Release(ctx context.Context, enterpriseID, kind, key, detail string) error {
	_, err := s.sc.Apply(ctx, []*spanner.Mutation{
		spanner.UpdateMap("LifecycleIntents", map[string]any{
			"EnterpriseId": enterpriseID,
			"SubjectKind":  kind,
			"SubjectKey":   key,
			"State":        StatePending,
			"LastError":    detail,
			"UpdatedAt":    spanner.CommitTimestamp,
		}),
	})
	if spanner.ErrCode(err) == codes.NotFound {
		// Resolved underneath us — the transition finished. Nothing to release.
		return nil
	}
	return err
}

// scanIntent maps a row in intentColumns order, collapsing a NULL LastError and
// UpdatedAt to zero values.
func scanIntent(row *spanner.Row) (*Intent, error) {
	var (
		in        Intent
		lastErr   spanner.NullString
		updatedAt spanner.NullTime
	)
	if err := row.Columns(
		&in.Enterprise, &in.Kind, &in.Key, &in.Operation, &in.Scope, &in.State,
		&in.Deadline, &in.Attempts, &lastErr, &in.CreatedAt, &updatedAt,
	); err != nil {
		return nil, err
	}
	in.LastError = lastErr.StringVal
	in.UpdatedAt = updatedAt.Time
	return &in, nil
}
