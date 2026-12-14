package agentstore

import (
	"context"
	"errors"
	"fmt"
	"time"

	"cloud.google.com/go/spanner"
	"github.com/alphauslabs/jennah/pkg/entitlements"
	"google.golang.org/grpc/codes"
)

// A scope's semantic volume (add-scope-volume-bounds): the count of chunk ROWS it
// holds, kept in AgentVectorVolume so the volume ceiling and the query scan budget
// can read a number instead of scanning for one. See the table's DDL for why it is
// a separate interleaved row and why its absence means uncounted.
//
// Three writers, and they agree by construction:
//
//   - CommitMemory adds the ids its own transaction did not find (a re-commit adds
//     nothing), and supersession replacements, which are always new.
//   - The first commit to an UNCOUNTED scope establishes the row from a real
//     COUNT(*) read in that same transaction.
//   - EstablishScopeVolume does the same for a scope that receives no commit.
//
// Each establishes from a count read in a READ-WRITE transaction, and that is what
// makes them safe against each other. The count takes shared locks over the scope's
// chunk range, so a concurrent commit that would add a row either lands before the
// count (and is counted) or waits and aborts, then retries against the established
// row. No commit can slip between a count and the insert of the row it produced.

// volumeTable is the counter table. Named once because the commit path, the sweep
// and the verification pass all address it.
const volumeTable = "AgentVectorVolume"

// readScopeVolume reads a scope's stored count inside a read-write transaction.
// counted is false when the scope has no row, which means UNCOUNTED rather than
// empty; the caller must establish the count before it may add to it.
func readScopeVolume(ctx context.Context, txn *spanner.ReadWriteTransaction, entID, agentID string) (count int64, counted bool, err error) {
	row, err := txn.ReadRow(ctx, volumeTable, spanner.Key{entID, agentID}, []string{"ChunkCount"})
	if spanner.ErrCode(err) == codes.NotFound {
		return 0, false, nil
	}
	if err != nil {
		return 0, false, err
	}
	if err := row.Columns(&count); err != nil {
		return 0, false, err
	}
	return count, true, nil
}

// querier is what countScopeChunks needs from a transaction: both the read-write
// transaction (establishing a count) and the read-only one (verifying it) supply it.
type querier interface {
	Query(ctx context.Context, stmt spanner.Statement) *spanner.RowIterator
}

// countScopeChunks counts a scope's chunk rows. On the establishing paths it runs in
// a read-write transaction, once per scope lifetime (the first counted commit, or
// the sweep); the verification pass also runs it, read-only, to compare against the
// stored figure.
func countScopeChunks(ctx context.Context, txn querier, entID, agentID string) (int64, error) {
	iter := txn.Query(ctx, spanner.Statement{
		SQL: `SELECT COUNT(*) FROM AgentVectorContext
			WHERE EnterpriseId = @entId AND AgentInstanceId = @agentId`,
		Params: map[string]any{"entId": entID, "agentId": agentID},
	})
	defer iter.Stop()
	row, err := iter.Next()
	if err != nil {
		return 0, err
	}
	var n int64
	if err := row.Columns(&n); err != nil {
		return 0, err
	}
	return n, nil
}

// volumeMutation writes a scope's count. InsertOrUpdate covers both the first
// establishment and every later increment, since the caller has already read which
// one this is.
func volumeMutation(entID, agentID string, count int64) *spanner.Mutation {
	return spanner.InsertOrUpdate(volumeTable,
		[]string{"EnterpriseId", "AgentInstanceId", "ChunkCount", "UpdatedAt"},
		[]any{entID, agentID, count, spanner.CommitTimestamp})
}

// newChunkCount is how many chunk rows a commit ADDS to its scope: the ids in its
// write section that the scope did not already hold, counted once however many times
// the commit names them, plus every supersession replacement (new by construction,
// already checked absent by the commit).
//
// existing must be the set of ids that are PRESENT, not the set with an assertion
// start. The two differ for every chunk written before add-temporal-vectors, whose
// AssertedAt is NULL: reading "no assertion start" as "new" would count a re-commit
// of such a chunk as growth, which is exactly the inflation this counter exists to
// avoid.
func newChunkCount(c *MemoryCommit, existing map[string]struct{}) int64 {
	seen := make(map[string]struct{}, len(c.Vectors))
	var n int64
	for _, v := range c.Vectors {
		if _, dup := seen[v.ChunkID]; dup {
			continue
		}
		seen[v.ChunkID] = struct{}{}
		if _, ok := existing[v.ChunkID]; !ok {
			n++
		}
	}
	return n + int64(len(c.ChunkSupersessions))
}

// EstablishScopeVolume gives an uncounted scope its count, from a real COUNT(*) in
// a read-write transaction (see the file comment for why that is race-free against
// concurrent commits). A scope that is already counted is left alone and reported
// as not established, so the sweep can run any number of times.
//
// ErrAgentNotFound when the scope does not exist, since an interleaved row cannot
// outlive, or precede, its parent.
func (s *Store) EstablishScopeVolume(ctx context.Context, dbPath, entID, agentID string) (established bool, count int64, err error) {
	dp, err := s.dp(ctx, dbPath)
	if err != nil {
		return false, 0, fmt.Errorf("data-plane client for %s: %w", dbPath, err)
	}
	_, err = dp.ReadWriteTransaction(ctx, func(ctx context.Context, txn *spanner.ReadWriteTransaction) error {
		established, count = false, 0
		if _, err := txn.ReadRow(ctx, "AgentInstances", spanner.Key{entID, agentID}, []string{"AgentInstanceId"}); err != nil {
			if spanner.ErrCode(err) == codes.NotFound {
				return ErrAgentNotFound
			}
			return err
		}
		have, counted, err := readScopeVolume(ctx, txn, entID, agentID)
		if err != nil {
			return err
		}
		if counted {
			count = have
			return nil
		}
		n, err := countScopeChunks(ctx, txn, entID, agentID)
		if err != nil {
			return err
		}
		established, count = true, n
		return txn.BufferWrite([]*spanner.Mutation{volumeMutation(entID, agentID, n)})
	})
	if err != nil {
		return false, 0, err
	}
	return established, count, nil
}

// ScopeVolume is one scope's stored count. Counted is false when the scope has no
// volume row, which means UNCOUNTED; Count is then meaningless.
type ScopeVolume struct {
	AgentInstanceID string
	Counted         bool
	Count           int64
}

// ScopeVolumes reports every scope the enterprise holds in this database with its
// stored count, at one strong snapshot. No chunk row is scanned. The sweep uses it
// to find uncounted scopes.
func (s *Store) ScopeVolumes(ctx context.Context, dbPath, entID string) ([]ScopeVolume, error) {
	dp, err := s.dp(ctx, dbPath)
	if err != nil {
		return nil, fmt.Errorf("data-plane client for %s: %w", dbPath, err)
	}
	txn := dp.ReadOnlyTransaction()
	defer txn.Close()
	return scopeVolumesIn(ctx, txn, entID)
}

// scopeVolumesIn reads the enterprise's scopes and their stored counts on the given
// transaction. Both tables are read BY KEY PREFIX, so the enterprise clamp is
// structural (the same key addressing the write path's mutations use) rather than a
// WHERE clause.
func scopeVolumesIn(ctx context.Context, txn *spanner.ReadOnlyTransaction, entID string) ([]ScopeVolume, error) {
	prefix := spanner.Key{entID}.AsPrefix()
	var out []ScopeVolume
	idx := map[string]int{}
	err := txn.Read(ctx, "AgentInstances", prefix, []string{"AgentInstanceId"}).Do(func(r *spanner.Row) error {
		var id string
		if err := r.Columns(&id); err != nil {
			return err
		}
		idx[id] = len(out)
		out = append(out, ScopeVolume{AgentInstanceID: id})
		return nil
	})
	if err != nil {
		return nil, err
	}
	err = txn.Read(ctx, volumeTable, prefix, []string{"AgentInstanceId", "ChunkCount"}).Do(func(r *spanner.Row) error {
		var (
			id string
			n  int64
		)
		if err := r.Columns(&id, &n); err != nil {
			return err
		}
		// Interleaving guarantees the parent exists, so the lookup cannot miss.
		if i, ok := idx[id]; ok {
			out[i].Counted, out[i].Count = true, n
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// VolumeCheck is one scope's stored count against its real row count, read at one
// snapshot so the two are comparable.
type VolumeCheck struct {
	ScopeVolume
	Actual int64
}

// Drift reports whether the stored count disagrees with the real one. An uncounted
// scope is not drift; it is reported separately, because the remedy differs
// (establish it, versus find the writer that forgot the counter).
func (v VolumeCheck) Drift() bool { return v.Counted && v.Count != v.Actual }

// VerifyScopeVolumes compares every scope the enterprise holds in this database
// against a real COUNT(*) of its chunk rows and returns every scope checked. The
// listing and every count run on ONE read-only transaction, so they all observe the
// same instant and a commit landing mid-pass cannot show up as drift. It scans every
// chunk row the enterprise owns in this database, so it is an operator pass and
// never on a request path.
func (s *Store) VerifyScopeVolumes(ctx context.Context, dbPath, entID string) ([]VolumeCheck, error) {
	dp, err := s.dp(ctx, dbPath)
	if err != nil {
		return nil, fmt.Errorf("data-plane client for %s: %w", dbPath, err)
	}
	txn := dp.ReadOnlyTransaction()
	defer txn.Close()
	vols, err := scopeVolumesIn(ctx, txn, entID)
	if err != nil {
		return nil, err
	}
	out := make([]VolumeCheck, 0, len(vols))
	for _, v := range vols {
		n, err := countScopeChunks(ctx, txn, entID, v.AgentInstanceID)
		if err != nil {
			return nil, err
		}
		out = append(out, VolumeCheck{ScopeVolume: v, Actual: n})
	}
	return out, nil
}

// --- The two bounds (add-scope-volume-bounds, Phase 2) ---

// scanBudgetEnforced reports whether the scan budget enforces for the caller on
// ctx: per its effective tier when the context carries entitlement state (a tier
// enforced from introduction always enforces), else per the global switch.
func scanBudgetEnforced(ctx context.Context) bool {
	if st, ok := entitlements.From(ctx); ok {
		return entitlements.EnforcedFor(entitlements.LimitScanRowsPerQuery, st.Tier)
	}
	return entitlements.Enforced(entitlements.LimitScanRowsPerQuery)
}

// boundDecision is the decision both bounds go through: whether requested is over
// max, and whether that refuses (only once the limit is enforcing; report-only
// records the would-refuse through entitlements.ParamExceeded and admits). A
// package variable so a test can drive both halves in either mode without an
// exported setter production code could also call, the seam jennah/services uses
// for its ceilings.
var boundDecision = func(limit entitlements.Limit, tier entitlements.Tier, requested, max int64) (over, refuse bool) {
	over = max != entitlements.Unlimited && max > 0 && requested > max
	return over, over && entitlements.ParamExceeded(limit, tier, requested, max)
}

// ErrScopeVolumeExceeded is matched by errors.Is on a *ScopeVolumeError.
var ErrScopeVolumeExceeded = errors.New("commit would carry the scope past its volume ceiling")

// ScopeVolumeError refuses a commit that would carry a scope past MaxChunksPerScope.
// The commit wrote nothing, in any section. It names everything a caller needs to
// act: which scope, what it holds, what this commit would have added, and the limit.
type ScopeVolumeError struct {
	ScopeID string
	Count   int64 // chunk rows the scope holds
	Adding  int64 // new chunk rows this commit would have added
	Max     int64
}

func (e *ScopeVolumeError) Error() string {
	return fmt.Sprintf("scope %q holds %d chunks and this commit would add %d, past its ceiling of %d",
		e.ScopeID, e.Count, e.Adding, e.Max)
}

func (e *ScopeVolumeError) Is(target error) bool { return target == ErrScopeVolumeExceeded }

// checkVolumeCeiling decides whether a commit adding `adding` rows to a scope that
// holds `count` may proceed, under the caller's tier. Only a commit that ADDS is
// checked: re-committing held chunks into a scope already past the ceiling is not
// growth, and refusing it would stop a caller correcting content they already hold.
// No entitlement state on the context means no tier to measure against, which is
// every internal caller that is not acting for a tenant.
func checkVolumeCeiling(ctx context.Context, scopeID string, count, adding int64) error {
	if adding <= 0 {
		return nil
	}
	st, ok := entitlements.From(ctx)
	if !ok {
		return nil
	}
	max := st.Ent().MaxChunksPerScope
	if _, refuse := boundDecision(entitlements.LimitChunksPerScope, st.Tier, count+adding, max); refuse {
		return &ScopeVolumeError{ScopeID: scopeID, Count: count, Adding: adding, Max: max}
	}
	return nil
}

// Verdict is what the scan budget decided.
type Verdict string

const (
	// VerdictAdmitted: within the budget, or no budget applies.
	VerdictAdmitted Verdict = "admitted"
	// VerdictWouldRefuse: over the budget while the limit is report-only, so the
	// query ran and the refusal was only recorded.
	VerdictWouldRefuse Verdict = "would-refuse"
	// VerdictRefused: over the budget and enforcing. No statement ran.
	VerdictRefused Verdict = "refused"
)

// ScopeEstimate is one named scope's contribution to a scan estimate.
type ScopeEstimate struct {
	ScopeID string
	// Counted is false for a scope with no stored count; it contributed nothing to
	// the total, which is why no bound may enforce while one exists.
	Counted bool
	Rows    int64
}

// Admission is the scan budget's decision for one query, returned to the caller
// in every mode, so anything recording scanned rows later (add-usage-metering)
// records exactly the figure the decision was made on rather than re-reading
// counts that may have moved.
type Admission struct {
	// Total is the estimated rows the semantic section scans: the sum of every
	// named scope's counted volume. It ignores filters and validity bounds, by
	// design; see MaxScanRowsPerQuery.
	Total    int64
	PerScope []ScopeEstimate
	// Budget is the tier's MaxScanRowsPerQuery; Unlimited when none applies.
	Budget  int64
	Verdict Verdict
}

// Dominant is the scope contributing the most rows: the one a refusal names, since
// it is the one a caller most needs to narrow or query alone.
func (a Admission) Dominant() ScopeEstimate {
	var d ScopeEstimate
	for _, s := range a.PerScope {
		if s.Rows > d.Rows || d.ScopeID == "" {
			d = s
		}
	}
	return d
}

// ErrScanBudgetExceeded is matched by errors.Is on a *ScanBudgetError.
var ErrScanBudgetExceeded = errors.New("query would scan past its budget")

// ScanBudgetError refuses a query whose estimated scan exceeds the tier's budget.
// Nothing was executed and nothing was served short; it carries the whole decision
// so the refusal can name the dominant scope and the remedy.
type ScanBudgetError struct{ Admission Admission }

func (e *ScanBudgetError) Error() string {
	d := e.Admission.Dominant()
	return fmt.Sprintf("query would scan about %d chunk rows across %d scope(s), past its budget of %d; scope %q alone holds %d",
		e.Admission.Total, len(e.Admission.PerScope), e.Admission.Budget, d.ScopeID, d.Rows)
}

func (e *ScanBudgetError) Is(target error) bool { return target == ErrScanBudgetExceeded }

// volumeReadStaleness bounds how old the counts admission reads may be. The
// estimate is crude by design, so a count a few seconds old changes no decision
// that matters, and a bounded-stale read is served by the nearest replica with no
// leader round trip. The spec states the consequence: a query within this window
// after a large commit may be decided on the pre-commit count.
const volumeReadStaleness = 15 * time.Second

// readScopeVolumesStale reads the stored counts of the named scopes in ONE
// multi-key read, as an independent single-use read at bounded staleness. It is
// deliberately NOT on the query's read-only transaction: that transaction's reads
// serialize, so a counter read there would add a full round trip to every query.
// Keyed reads, so the enterprise clamp is the key itself.
func (s *Store) readScopeVolumesStale(ctx context.Context, dp *spanner.Client, entID string, scopeIDs []string) (map[string]int64, error) {
	return s.readScopeVolumesAt(ctx, dp, entID, scopeIDs, spanner.MaxStaleness(volumeReadStaleness))
}

// readScopeVolumesAt is the one keyed read behind both the stale admission read and
// the strong read the scope read surfaces take.
func (s *Store) readScopeVolumesAt(ctx context.Context, dp *spanner.Client, entID string, scopeIDs []string, tb spanner.TimestampBound) (map[string]int64, error) {
	keys := make([]spanner.KeySet, 0, len(scopeIDs))
	for _, id := range scopeIDs {
		keys = append(keys, spanner.Key{entID, id})
	}
	if s.onVolumeRead != nil {
		s.onVolumeRead(len(scopeIDs))
	}
	out := make(map[string]int64, len(scopeIDs))
	err := dp.Single().WithTimestampBound(tb).
		Read(ctx, volumeTable, spanner.KeySets(keys...), []string{"AgentInstanceId", "ChunkCount"}).
		Do(func(r *spanner.Row) error {
			var (
				id string
				n  int64
			)
			if err := r.Columns(&id, &n); err != nil {
				return err
			}
			out[id] = n
			return nil
		})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// decideAdmission turns the named scopes' counts into the budget's decision under
// the caller's tier. With no entitlement state on the context there is no tier to
// measure against, so the query is admitted with an unlimited budget, but the
// estimate is still reported.
//
// A query naming ONE scope is always admitted. The budget bounds how many scopes'
// worth of rows a query adds up; a single scope's size is the ceiling's to bound,
// at write time. Refusing a lone scope would make memory a caller already holds
// unsearchable, and the remedy the refusal offers (query the dominant scope on its
// own) would be the query just refused. That happens whenever a scope is larger
// than the budget: after a downgrade to a tier with a smaller budget, or while the
// ceiling is report-only. The estimate is still returned, over budget or not, so a
// meter records what the scan cost.
func decideAdmission(ctx context.Context, scopeIDs []string, counts map[string]int64) Admission {
	a := Admission{Budget: entitlements.Unlimited, Verdict: VerdictAdmitted}
	for _, id := range scopeIDs {
		n, counted := counts[id]
		a.PerScope = append(a.PerScope, ScopeEstimate{ScopeID: id, Counted: counted, Rows: n})
		a.Total += n
	}
	st, ok := entitlements.From(ctx)
	if !ok {
		return a
	}
	a.Budget = st.Ent().MaxScanRowsPerQuery
	if len(scopeIDs) < 2 {
		return a
	}
	switch over, refuse := boundDecision(entitlements.LimitScanRowsPerQuery, st.Tier, a.Total, a.Budget); {
	case refuse:
		a.Verdict = VerdictRefused
	case over:
		a.Verdict = VerdictWouldRefuse
	}
	return a
}

// VerifyScopeVolume is VerifyScopeVolumes for ONE scope: its stored count and a real
// COUNT(*) of its rows, read on one read-only transaction so both describe the same
// instant. It scans only that scope, which is what lets a smoke check run against an
// enterprise that also holds large corpora it must not pay to scan.
func (s *Store) VerifyScopeVolume(ctx context.Context, dbPath, entID, scopeID string) (VolumeCheck, error) {
	dp, err := s.dp(ctx, dbPath)
	if err != nil {
		return VolumeCheck{}, fmt.Errorf("data-plane client for %s: %w", dbPath, err)
	}
	txn := dp.ReadOnlyTransaction()
	defer txn.Close()
	vc := VolumeCheck{ScopeVolume: ScopeVolume{AgentInstanceID: scopeID}}
	row, err := txn.ReadRow(ctx, volumeTable, spanner.Key{entID, scopeID}, []string{"ChunkCount"})
	switch {
	case spanner.ErrCode(err) == codes.NotFound:
	case err != nil:
		return VolumeCheck{}, err
	default:
		if err := row.Columns(&vc.Count); err != nil {
			return VolumeCheck{}, err
		}
		vc.Counted = true
	}
	if vc.Actual, err = countScopeChunks(ctx, txn, entID, scopeID); err != nil {
		return VolumeCheck{}, err
	}
	return vc, nil
}

// ReadScopeVolumes reports the named scopes' stored volumes for the scope read
// surfaces (GetScope, ListScopes, GetAgent, ListAgents): one multi-key read, so a
// listing page costs one read per database it touches however many scopes it holds.
// A scope with no volume row is returned with Counted false, never as an absent or
// zero entry.
//
// STRONG, unlike the scan budget's read. A stale read here can miss the zero row
// InsertAgent writes at creation, and then a scope created a moment ago would report
// itself as uncounted, the state that means "predates the counter". Admission can
// afford staleness because its estimate is crude by design; a surface that tells a
// caller what state their scope is in cannot. These are not the query hot path.
func (s *Store) ReadScopeVolumes(ctx context.Context, dbPath, entID string, scopeIDs []string) (map[string]ScopeVolume, error) {
	if len(scopeIDs) == 0 {
		return map[string]ScopeVolume{}, nil
	}
	dp, err := s.dp(ctx, dbPath)
	if err != nil {
		return nil, fmt.Errorf("data-plane client for %s: %w", dbPath, err)
	}
	counts, err := s.readScopeVolumesAt(ctx, dp, entID, scopeIDs, spanner.StrongRead())
	if err != nil {
		return nil, err
	}
	out := make(map[string]ScopeVolume, len(scopeIDs))
	for _, id := range scopeIDs {
		n, counted := counts[id]
		out[id] = ScopeVolume{AgentInstanceID: id, Counted: counted, Count: n}
	}
	return out, nil
}
