package agentstore

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"time"
	"unicode/utf8"

	"cloud.google.com/go/spanner"
	database "cloud.google.com/go/spanner/admin/database/apiv1"
	"cloud.google.com/go/spanner/admin/database/apiv1/databasepb"
	"github.com/alphauslabs/jennah/pkg/authz"
	"github.com/alphauslabs/jennah/pkg/cpcache"
	"github.com/alphauslabs/jennah/pkg/pagetoken"
	"github.com/golang/glog"
	"google.golang.org/api/iterator"
	"google.golang.org/grpc/codes"
)

// Agent lifecycle statuses, persisted in the Status column. Only "active" is
// produced today (spawn); the others exist for forward compatibility with the
// AgentStatus enum in the proto.
const (
	StatusActive       = "active"
	StatusPaused       = "paused"
	StatusCompleted    = "completed"
	StatusProvisioning = "provisioning"
	StatusFailed       = "failed"
)

// Scope kinds, persisted in the ScopeKind column of both AgentInstances (the
// authoritative row) and AgentDirectory (the routing/authorization projection).
//
// A memory scope is the platform's addressable unit of memory; an agent workspace
// is one KIND of scope and a subject (a durable principal, typically an end user)
// is the other. Both live in one identifier space within an enterprise, so an id
// names at most one scope of at most one kind.
//
// Kind is fixed at creation. It selects the selector namespace that authorizes
// access to the scope, so a mutable kind would let a scope migrate between
// authorization regimes; nothing outside InsertAgent writes the column.
const (
	// ScopeKindAgent is an autonomous-worker workspace: everything that existed
	// before the kind did, and the value an absent column resolves to.
	ScopeKindAgent = "agent"
	// ScopeKindSubject is a durable principal whose memory outlives any one agent
	// and is readable by every agent authorized to reach it.
	ScopeKindSubject = "subject"
)

// ScopeKindOf normalizes a stored scope kind, resolving the empty value (a NULL
// column, i.e. a row written before the kind existed) to ScopeKindAgent.
//
// The default is safe rather than merely convenient: an absent kind has exactly
// ONE correct value, because no scope of any other kind could have been created
// before the kind existed. That is what lets the columns land ahead of the binaries
// that read them, and it is why this differs from the dataset creation instant,
// which is not defaultable and is reported as unknown instead.
//
// Every read of the column goes through here so the default has one definition
// rather than one per call site.
func ScopeKindOf(v string) string {
	if v == "" {
		return ScopeKindAgent
	}
	return v
}

// ValidScopeKind reports whether v is a kind the platform defines. Exported so the
// service layer can refuse an unknown kind with InvalidArgument before it reaches a
// transaction.
func ValidScopeKind(v string) bool {
	return v == ScopeKindAgent || v == ScopeKindSubject
}

var (
	// ErrAgentNotFound is returned when an (enterprise, agent) resolves to no row.
	ErrAgentNotFound = errors.New("agent not found")
	// ErrAgentExists is returned when spawning an agent id already used by the enterprise.
	ErrAgentExists = errors.New("agent already exists")
	// ErrAlreadyExists is returned when an append-only write (such as an execution-log
	// step_id) collides with an existing row.
	ErrAlreadyExists = errors.New("already exists")
	// ErrEdgeNotFound is returned when a supersession's prior edge does not exist
	// within the caller's (EnterpriseId, AgentInstanceId) slice. It aborts the WHOLE
	// commit rather than skipping that supersession: a supersession names a specific
	// assertion to retire, so a missing prior means the caller's premise is wrong,
	// and landing the replacement anyway would record a correction to something that
	// was never closed.
	ErrEdgeNotFound = errors.New("graph edge not found")
	// ErrChunkNotFound is the chunk counterpart of ErrEdgeNotFound, on the same terms.
	ErrChunkNotFound = errors.New("vector chunk not found")
	// ErrInvalidSupersede is returned when a supersession request is malformed
	// (missing valid-time boundary, or a new edge/chunk id that is unset or reuses
	// the prior).
	ErrInvalidSupersede = errors.New("invalid supersede request")
	// ErrSupersedeIDConflict is returned when one commit names the same chunk or edge
	// id in both a write section and the supersession section. Such a request has
	// asked to both REPLACE an item's content and RETIRE that item, and has not said
	// which it means, so it is refused rather than resolved by a precedence rule,
	// the same treatment a request naming two different scopes gets.
	ErrSupersedeIDConflict = errors.New("id named in both a write section and the supersession section")
	// ErrSupersedeDuplicate is returned when one commit's supersession section names
	// the same prior id twice (one window cannot be closed twice) or the same
	// replacement id twice (one row cannot be inserted twice). It is distinct from
	// ErrSupersedeIDConflict because the remedy differs: there is nothing to split
	// into separate commits, the section itself repeats an id.
	ErrSupersedeDuplicate = errors.New("id named twice in the supersession section")
	// ErrSupersedeReplacementExists is returned when a supersession's replacement id
	// already exists in the slice. The replacement is INSERTED, never upserted, so
	// reusing an id would otherwise clobber the row holding it, which is the
	// overwrite supersession exists to be distinct from.
	//
	// It is a typed error rather than the raw AlreadyExists the Insert would raise,
	// because that code is already how the append-only execution log reports a reused
	// step_id. Without this a caller who reused a replacement id would be told their
	// step_id was taken, and would go debugging the wrong section. The Insert stays
	// as the backstop for the racing case this read cannot see.
	ErrSupersedeReplacementExists = errors.New("supersession replacement id already exists")
	// ErrEmbeddingTruncated is returned by CommitMemory when the embedding model
	// truncated a chunk's content AND the caller set MemoryCommit.RejectOnTruncation.
	// The transaction is aborted, so nothing from that commit is written. Without
	// that option truncation is reported in the receipt instead of returned here.
	ErrEmbeddingTruncated = errors.New("embedding truncated")
)

// Metadata bounds. These are guardrails, not pricing levers: metadata is meant for
// provenance and coarse scoping (source, date, kind), and the ceilings exist so a
// caller cannot turn semantic search into a filtered table scan or a key-value
// store. The app-datastore capability is the answer to that need, not more room
// here.
//
// They are PER ITEM KIND, not per chunk (add-uniform-metadata). Metadata began on
// vector chunks (add-vector-chunk-fidelity) and now applies identically to graph
// nodes, graph edges, and execution-log steps, so the bounds are defined once and
// every kind is measured against the same numbers. A kind-specific ceiling would
// be the first crack in the uniformity this capability exists to provide.
const (
	// MaxMetadataKeysPerItem bounds ONE item's metadata set, whatever kind of item
	// it is.
	MaxMetadataKeysPerItem = 32
	// MaxMetadataFilters bounds the filters on one query section. Chosen for the
	// shape real callers have (source + date + kind + a scope or two) with headroom;
	// correctness does not depend on it, because the filter list travels as a single
	// bound array rather than as generated SQL.
	MaxMetadataFilters = 8
	// MaxMetadataKeyLen matches the Key column width, which is STRING(128) on every
	// metadata child table.
	MaxMetadataKeyLen = 128
	// MaxNodeTypeLen matches the GraphNodes.NodeType column, STRING(256), the same
	// width as Label. The two are peers, one naming what a node IS CALLED and the
	// other what it is A KIND OF (add-memory-ontology).
	//
	// It turns a value Spanner would reject mid-transaction into a clean
	// InvalidArgument at the service boundary. It is NOT the vocabulary's name
	// bound, which is much tighter and lives in internal/authstore: that one
	// constrains what a tenant may DECLARE, because a declared name is rendered
	// into an extraction prompt. This one constrains what may be STORED, and a
	// directly-committed class is not validated against any vocabulary at all.
	MaxNodeTypeLen = 256
	// MaxMetadataValueLen matches the Value column, which is STRING(MAX) on every
	// metadata child table — Spanner's own ceiling for that type, in characters.
	//
	// It is deliberately NOT a product guardrail. The published contract for a
	// metadata value is "any string; no constraint", so this exists to turn a value
	// Spanner would reject mid-transaction into a clean InvalidArgument at the
	// service boundary, and to give the shared rule a stated value bound rather than
	// an unstated one. Lowering it to something opinionated would narrow a shipped
	// contract, which is a separate decision from making the mechanism uniform.
	MaxMetadataValueLen = 2621440
)

// metadataKeyRe constrains metadata keys. With metadata normalized into a child
// table the key is already a bound parameter, so this is defense in depth rather
// than the primary control — but it also keeps keys usable as a stable filter
// vocabulary and stops a caller encoding structure inside a key.
var metadataKeyRe = regexp.MustCompile(`^[A-Za-z0-9_.-]{1,128}$`)

// ValidMetadataKey reports whether a metadata key is acceptable, for EVERY item
// kind — a chunk, a graph node, a graph edge, and a log step are all held to this
// one definition. Exported so the service layer can reject a bad key with
// InvalidArgument before it reaches a transaction, and so the rule has exactly one
// definition to change.
func ValidMetadataKey(k string) bool { return metadataKeyRe.MatchString(k) }

// ValidMetadataValue reports whether a metadata value is within the shared length
// bound. Counted in characters (runes), because the STRING(MAX) ceiling it mirrors
// is a character count and a byte count would refuse multi-byte values Spanner
// would accept.
func ValidMetadataValue(v string) bool { return utf8.RuneCountInString(v) <= MaxMetadataValueLen }

// Agent is a workspace record as the store reads and writes it (no proto
// dependency). Region is the agent's Jennah home region.
type Agent struct {
	EnterpriseID    string
	AgentInstanceID string
	AgentName       string
	Region          string
	Status          string
	CreatedAt       time.Time
	// Kind is the scope kind (ScopeKindAgent / ScopeKindSubject). It is always
	// normalized through ScopeKindOf on read, so it is never empty on a value the
	// store returns; an empty value on a value the store is GIVEN (InsertAgent)
	// defaults to ScopeKindAgent, which keeps every pre-existing caller writing the
	// kind it has always written.
	Kind string
}

// Receipt is the deletion receipt returned by DestroyAgent: the instant the
// cascade delete committed.
//
// It deliberately reports NO per-memory-type row counts, and that omission is a
// decision rather than an oversight (drop-erasure-counts). Spanner's interleaved
// cascade is one row delete that reports nothing about what it pruned, so honest
// counts would mean a COUNT(*) per child table inside the destroy transaction —
// and that set grows with the schema, so every change adding an interleaved table
// would have to widen a public response message. What the receipt attests to is
// the property an erasure obligation actually rests on: the workspace and
// everything interleaved beneath it went away in one transaction, at one instant.
//
// Not to be confused with CommitReceipt (memory.go), which DOES carry per-type
// counts. Those are counted as they are written, so they cost nothing to report.
type Receipt struct {
	DeletedAt time.Time
}

// DataPlaneClientFn resolves a data-plane Spanner database path to a client.
// Supplied by the app so the store does not own client lifecycle.
type DataPlaneClientFn func(ctx context.Context, dbPath string) (*spanner.Client, error)

// Store is the agent-workspace data layer. cp is the control-plane client
// (MainDB) holding AgentDirectory; dp resolves a data-plane client per region
// database; admin applies the shared data-plane schema DDL to a data-plane
// database (once, via `jennah migrate`).
type Store struct {
	cp    *spanner.Client
	admin *database.DatabaseAdminClient
	dp    DataPlaneClientFn
	cache *cpcache.Cache // nil when the control-plane cache is disabled

	// readMaxStaleness is the read mode for the cache-fronted directory resolver
	// (GetAgent -> getAgentLive, see controlPlaneRead). When > 0 it reads at bounded
	// staleness of this duration (a caller-local replica, no hop to the nam leader);
	// when <= 0 it reads strong. Weak is the default for a leader-remote MIG (asia);
	// a leader-local MIG may prefer strong. Defaulted by New, set from config via
	// SetReadMaxStaleness.
	readMaxStaleness time.Duration

	// onDirectoryRead, when set, is called with the mode of every control-plane
	// directory read this Store issues. A TEST SEAM: the emulator serves every read
	// from one process and cannot manufacture a lagging replica, so the property
	// under test is the read PATTERN — one weak read when the row is found, a weak
	// read followed by one strong confirmation when it is not — which is otherwise
	// unobservable. Nil in production.
	onDirectoryRead func(readMode)

	// onVolumeRead and onSemanticRead, when set, are called as the scan budget reads
	// the named scopes' counts (with how many scopes one read covered) and as the
	// semantic statement is about to run. TEST SEAMS for add-scope-volume-bounds:
	// the properties under test are that a query issues ONE counter read however many
	// scopes it names, and that the semantic statement never starts before admission
	// has decided, neither of which is visible in a result. Nil in production.
	onVolumeRead   func(scopes int)
	onSemanticRead func()

	// reranker runs the optional reranking stage over the semantic section's
	// candidate set (add-retrieval-reranking). Nil means no reranker is configured,
	// and a request that opts into reranking is then REFUSED rather than served
	// unreranked. Set by SetReranker at startup.
	reranker Reranker
}

// defaultReadMaxStaleness is the fallback directory read mode: a bounded-staleness
// (weak) read, safe for a leader-remote MIG. Kept in sync with the config default
// (app.defaultCacheReadMaxStaleness).
const defaultReadMaxStaleness = 15 * time.Second

// New returns a Store. cp is the MainDB client; admin applies data-plane schema
// DDL; dp resolves a data-plane client by database path.
func New(cp *spanner.Client, admin *database.DatabaseAdminClient, dp DataPlaneClientFn) *Store {
	return &Store{cp: cp, admin: admin, dp: dp, readMaxStaleness: defaultReadMaxStaleness}
}

// SetReadMaxStaleness sets the directory read mode (see the readMaxStaleness
// field). Called once at startup from the resolved config; a positive d selects
// bounded staleness, d <= 0 selects strong reads.
func (s *Store) SetReadMaxStaleness(d time.Duration) { s.readMaxStaleness = d }

// readMode selects the freshness of one control-plane directory read.
//
// It is an argument rather than a property of a conveniently-named helper on
// purpose. When the mode was baked into a single accessor, every directory read
// silently inherited bounded staleness — including the ones whose answer a caller
// can contradict from their own completed write. Naming the mode per read means a
// directory read added later has to say which it wants.
type readMode int

const (
	// readWeak reads at the configured bounded staleness: a caller-local replica,
	// no hop to the nam leader. Sound for an answer that FINDS its row — an agent's
	// home region is fixed at spawn, so a row found at an earlier instant names the
	// same region now.
	readWeak readMode = iota

	// readStrong reads at the latest committed state, reflecting every completed
	// write. Required wherever a negative or a set-valued answer would otherwise
	// contradict the caller's own write.
	readStrong
)

// controlPlaneRead returns a single-use read-only transaction against the
// control-plane directory in the requested mode. readWeak collapses to a strong
// read when readMaxStaleness is <= 0 (a leader-local MIG), which is why
// strongByDefault exists: there is nothing to confirm when the first read was
// already authoritative.
func (s *Store) controlPlaneRead(m readMode) *spanner.ReadOnlyTransaction {
	if s.onDirectoryRead != nil {
		s.onDirectoryRead(m)
	}
	txn := s.cp.Single()
	if m == readWeak && s.readMaxStaleness > 0 {
		txn = txn.WithTimestampBound(spanner.MaxStaleness(s.readMaxStaleness))
	}
	return txn
}

// strongByDefault reports whether readWeak is already a strong read, i.e. this
// deployment is configured with no staleness bound.
func (s *Store) strongByDefault() bool { return s.readMaxStaleness <= 0 }

// String renders a read mode for logs and test failures.
func (m readMode) String() string {
	if m == readWeak {
		return "weak"
	}
	return "strong"
}

// logDirRead reports one directory read's mode and latency, following the same
// `latency=` convention as apply and authstore's logRead.
//
// The mode is in the line on purpose: it makes the cost of a strong read
// comparable against a weak one from the SAME run against the SAME instance, which
// is how the cross-region hop this change accepts on ListAgents gets checked
// against a number rather than an assumption. On a leader-remote MIG, a weak read
// is served by a caller-local replica and a strong one hops to the nam leader — so
// the two lines in one `jennah dp-smoke` run are the measurement.
// detail carries the outcome (found=/rows=) so a normal absence is not logged as a
// failure. An absent row is an ANSWER, not an error — the same distinction the
// confirmation logic rests on — and surfacing it as err= would have an operator
// grepping for failures find the platform's most ordinary outcome.
func logDirRead(op string, m readMode, start time.Time, detail string, err error) {
	glog.Infof("[spanner] Read %s: mode=%v %s latency=%v err=%v", op, m, detail, time.Since(start), err)
}

// UseCache enables cache-first agent-directory resolution (routing) on this
// store, backed by c. Called once at startup when the control-plane cache is
// enabled. The directory is not security-sensitive, so — unlike the auth
// resolvers — it needs no re-validation TTL: a cache hit is served directly, and
// a miss falls through to Spanner and populates the cache.
func (s *Store) UseCache(c *cpcache.Cache) { s.cache = c }

// apply runs Apply on the given client and logs the write latency and commit
// timestamp under op. Returns the commit timestamp.
func apply(ctx context.Context, sc *spanner.Client, op string, muts []*spanner.Mutation) (time.Time, error) {
	start := time.Now()
	ts, err := sc.Apply(ctx, muts)
	glog.Infof("[spanner] Apply %s: latency=%v err=%v", op, time.Since(start), err)
	return ts, err
}

// applyDDL runs a schema-change DDL batch against dbPath and blocks on the
// resulting long-running operation, logging latency under op. label identifies
// the batch in logs.
func (s *Store) applyDDL(ctx context.Context, dbPath, label string, statements []string) error {
	start := time.Now()
	lro, err := s.admin.UpdateDatabaseDdl(ctx, &databasepb.UpdateDatabaseDdlRequest{
		Database:   dbPath,
		Statements: statements,
	})
	if err != nil {
		glog.Infof("[spanner] UpdateDatabaseDdl %s (%s): latency=%v err=%v", dbPath, label, time.Since(start), err)
		return fmt.Errorf("apply %s: %w", label, err)
	}
	if err := lro.Wait(ctx); err != nil {
		glog.Infof("[spanner] UpdateDatabaseDdl %s (%s): latency=%v err=%v", dbPath, label, time.Since(start), err)
		return fmt.Errorf("waiting for %s: %w", label, err)
	}
	glog.Infof("[spanner] UpdateDatabaseDdl %s (%s): latency=%v err=<nil>", dbPath, label, time.Since(start))
	return nil
}

// EnsureDataPlaneBase registers (idempotently) the shared Vertex embedding model
// in the data-plane database's default schema — the once-per-database base object
// that managed embedding invokes via ML.PREDICT. endpoint is the Vertex
// text-embedding endpoint. This is a no-op DDL-wise when the model already exists
// (CREATE MODEL IF NOT EXISTS). Callers skip it when no endpoint is configured
// (managed generation unavailable; bring-your-own-vector still works).
func (s *Store) EnsureDataPlaneBase(ctx context.Context, dbPath, endpoint string) error {
	return s.applyDDL(ctx, dbPath, "DataPlaneBase", DataPlaneBaseDDL(endpoint))
}

// EnsureDataPlaneSchema provisions (idempotently) the shared agent-platform
// objects in a data-plane database's default schema: AgentInstances plus the
// interleaved memory tables, the ANN vector index, and the property graph. This is
// applied ONCE per database (by `jennah migrate`), not per enterprise — tenancy is
// row-level (EnterpriseId leads every key), so a tenant's first spawn no longer
// pays a schema-change cost. vectorLength is the database's embedding width (> 0).
// It blocks on the schema-change DDL operation.
func (s *Store) EnsureDataPlaneSchema(ctx context.Context, dbPath string, vectorLength int) error {
	if vectorLength <= 0 {
		return fmt.Errorf("provision data-plane schema in %s: vector length must be > 0, got %d", dbPath, vectorLength)
	}
	if err := s.applyDDL(ctx, dbPath, "DataPlaneSchema", DataPlaneSchemaDDL(vectorLength)); err != nil {
		return err
	}
	return s.ensureLexicalIndex(ctx, dbPath)
}

// ensureLexicalIndex creates the lexical channel's search index if the database
// does not already hold it. It is separate from the main batch because CREATE
// SEARCH INDEX has no IF NOT EXISTS form (see LexicalIndexDDL), so idempotency has
// to be supplied here instead of by the statement.
//
// The presence check is a READ rather than a swallowed error, deliberately. The
// alternative (apply and ignore FAILED_PRECONDITION "Duplicate name in schema")
// distinguishes "already provisioned" from a real failure by matching a message
// string, and would silently pass a migration that failed for an unrelated reason.
//
// IT ASKS THE ADMIN API, NOT INFORMATION_SCHEMA, and that is not a stylistic choice.
// Provisioning runs with the admin client alone, `jennah migrate` constructs the
// store as New(sc, admin, nil) because nothing about applying DDL needs a data-plane
// session, so a check that queried INFORMATION_SCHEMA would need a data client this
// path does not have and should not open against a database it is mid-way through
// provisioning. That nil dp is exactly what an earlier version of this function
// dereferenced, panicking a live migration between two regions.
//
// It must run AFTER the main batch: the index reads two columns that batch adds.
func (s *Store) ensureLexicalIndex(ctx context.Context, dbPath string) error {
	has, err := s.hasLexicalIndex(ctx, dbPath)
	if err != nil {
		return err
	}
	if has {
		glog.Infof("[spanner] %s already present in %s; skipping create", LexicalIndexName, dbPath)
		return nil
	}
	return s.applyDDL(ctx, dbPath, "DataPlaneLexicalIndex", LexicalIndexDDL())
}

// hasLexicalIndex reports whether the database already declares the lexical search
// index, by reading its schema from the admin API.
//
// Matching the index NAME against the returned DDL is safe in a way that parsing DDL
// to derive a required set would not be (see the schemachk package comment, which
// forbids the latter). This asks a closed question, is there a statement creating
// this one object, of Spanner's own canonical rendering of the schema, where the
// object's name is the one token guaranteed to appear verbatim. It is not deriving
// what SHOULD exist from text; the required set is still declared in
// DataPlaneInventory, and this object is deliberately outside it.
func (s *Store) hasLexicalIndex(ctx context.Context, dbPath string) (bool, error) {
	resp, err := s.admin.GetDatabaseDdl(ctx, &databasepb.GetDatabaseDdlRequest{Database: dbPath})
	if err != nil {
		return false, fmt.Errorf("read schema of %s: %w", dbPath, err)
	}
	for _, stmt := range resp.GetStatements() {
		if lexicalIndexRe.MatchString(stmt) {
			return true, nil
		}
	}
	return false, nil
}

// lexicalIndexRe matches the CREATE SEARCH INDEX statement for the lexical index in
// a schema dump. Anchored on the name with a word boundary so an index whose name
// merely starts with the same characters does not read as a match.
var lexicalIndexRe = regexp.MustCompile(`CREATE\s+SEARCH\s+INDEX\s+` + regexp.QuoteMeta(LexicalIndexName) + `\b`)

// InsertAgent writes the data-plane AgentInstances row (source of truth + cascade
// parent) and the control-plane AgentDirectory row (routing index + read model)
// for a new agent. The two planes are distinct databases in production so the
// writes are not one transaction; on a directory-write failure the data-plane
// row is rolled back best-effort. On success a.CreatedAt is set to the data-plane
// commit timestamp. Returns ErrAgentExists if the id is already in use.
//
// a.Kind selects the scope kind and defaults to ScopeKindAgent when empty, so
// every pre-existing caller writes the kind it has always written. It is written to
// BOTH rows, and a failure between them is fail-closed for kind specifically: the
// data-plane row is rolled back, and if even that fails the scope is stranded with
// no directory entry, so its kind does not resolve and every later request naming
// it is refused rather than defaulted to 'agent'. The stranded id is a pre-existing
// hazard of this two-plane write, not one the kind introduces.
func (s *Store) InsertAgent(ctx context.Context, dbPath string, a *Agent) error {
	dp, err := s.dp(ctx, dbPath)
	if err != nil {
		return fmt.Errorf("data-plane client for %s: %w", dbPath, err)
	}
	// The data-plane row is written FIRST because it is authoritative and carries
	// the uniqueness check: the (EnterpriseId, AgentInstanceId) primary key is one
	// identifier space across both kinds, so an Insert of a subject scope over a
	// live agent workspace's id fails with AlreadyExists and vice versa. One id
	// therefore names at most one scope of at most one kind, enforced by the key
	// rather than by a lookup that could race.
	kind := ScopeKindOf(a.Kind)
	a.Kind = kind
	const table = "AgentInstances"
	cols := []string{"EnterpriseId", "AgentInstanceId", "AgentName", "Status", "CreatedAt", "ScopeKind"}
	vals := []any{a.EnterpriseID, a.AgentInstanceID, a.AgentName, a.Status, spanner.CommitTimestamp, kind}
	// The scope is born COUNTED, at zero, in the same apply as its root row
	// (add-scope-volume-bounds). Zero is exact for a scope that holds nothing yet,
	// and leaving it absent would report a new scope's volume as unknown and, worse,
	// keep minting uncounted scopes after the sweep has run, so "no scope is
	// uncounted" (what both volume bounds wait on before enforcing) could never stay
	// true. The rollback below removes it by cascade with the root row.
	ts, err := apply(ctx, dp, "InsertAgentInstance", []*spanner.Mutation{
		spanner.Insert(table, cols, vals),
		volumeMutation(a.EnterpriseID, a.AgentInstanceID, 0),
	})
	if err != nil {
		if spanner.ErrCode(err) == codes.AlreadyExists {
			return ErrAgentExists
		}
		return err
	}

	// Directory row carries the same CreatedAt (explicit, == the data-plane
	// commit) so Get/List and the data plane agree on the timestamp. UpdatedAt is
	// a commit timestamp for the control-plane-cache poller. DeletedAt is written
	// NULL to resurrect any tombstone left by a prior DestroyAgent of the same id:
	// the authoritative uniqueness check is the data-plane AgentInstances Insert
	// above (it returned ErrAgentExists for a live agent before we got here and is
	// hard-deleted on destroy), so a surviving directory tombstone is stale and
	// safe to overwrite — hence InsertOrUpdate rather than Insert.
	//
	// ScopeKind MUST be in this map, and the reason is the resurrect case rather
	// than the ordinary one. InsertOrUpdateMap writes only the columns it names, and
	// DestroyAgent tombstones by UpdateMap of DeletedAt/UpdatedAt alone, so every
	// other column of a destroyed scope's row SURVIVES. An id destroyed as an agent
	// and re-created as a subject would keep 'agent' in the directory while the
	// data-plane row said 'subject', and authorization would then evaluate the
	// caller's AGENT selectors against a subject scope. Kind's immutability is a
	// property of a SCOPE, not of an identifier: the retained row describes the
	// previous occupant, and an id is reclaimable, so the id alone does not say which
	// occupant an answer describes. Same class as the dataset generation problem.
	dirRow := map[string]any{
		"EnterpriseId":    a.EnterpriseID,
		"AgentInstanceId": a.AgentInstanceID,
		"AgentName":       a.AgentName,
		"Region":          a.Region,
		"Status":          a.Status,
		"CreatedAt":       ts,
		"UpdatedAt":       spanner.CommitTimestamp,
		"DeletedAt":       nil,
		"ScopeKind":       kind,
	}
	if _, err := apply(ctx, s.cp, "InsertAgentDirectory", []*spanner.Mutation{spanner.InsertOrUpdateMap("AgentDirectory", dirRow)}); err != nil {
		// Roll back the data-plane row so a failed spawn leaves nothing behind.
		if _, delErr := apply(ctx, dp, "RollbackAgentInstance", []*spanner.Mutation{spanner.Delete(table, spanner.Key{a.EnterpriseID, a.AgentInstanceID})}); delErr != nil {
			glog.Errorf("InsertAgent: rollback of data-plane row failed: ent=%s agent=%s: %v", a.EnterpriseID, a.AgentInstanceID, delErr)
		}
		return err
	}
	a.CreatedAt = ts
	return nil
}

// GetAgent reads a single agent from the control-plane directory, scoped to the
// enterprise. Returns ErrAgentNotFound when the (enterprise, agent) has no row —
// including when the id belongs to a different enterprise (it is simply absent
// under this enterprise's key prefix).
func (s *Store) GetAgent(ctx context.Context, enterpriseID, agentInstanceID string) (*Agent, error) {
	if s.cache != nil {
		if row, ok := s.cache.LookupAgent(enterpriseID, agentInstanceID); ok {
			glog.Infof("cpcache: hit for GetAgent(ent=%s, agent=%s)", enterpriseID, agentInstanceID)
			return &Agent{
				EnterpriseID:    row.EnterpriseID,
				AgentInstanceID: row.AgentInstanceID,
				AgentName:       row.AgentName,
				Region:          row.Region,
				Status:          row.Status,
				CreatedAt:       row.CreatedAt,
				// Both paths report the same kind for the same scope: the cache stores
				// the column as-is and the default is applied here, exactly as the
				// Spanner fall-through applies it in readDirectoryRow.
				Kind: ScopeKindOf(row.ScopeKind),
			}, nil
		}
		// Miss (or tombstoned): fall through to Spanner and populate.
		glog.Infof("cpcache: miss for GetAgent(ent=%s, agent=%s)", enterpriseID, agentInstanceID)
	}
	return s.getAgentLive(ctx, enterpriseID, agentInstanceID)
}

// getAgentLive reads the directory row directly from Spanner and, when the cache
// is enabled, populates the cached routing entry (with the row's real commit
// timestamp). A tombstoned row reads as ErrAgentNotFound and is applied to the
// cache as a delete.
// A NEGATIVE ANSWER IS CONFIRMED BEFORE IT IS BELIEVED. The first read is weak:
// bounded staleness on a leader-remote MIG (caller-local replica, no hop to the nam
// leader; control plane is nam-eur-asia1), or already strong on a leader-local one.
// A weak read that FINDS the row is honored as-is — the region it names is fixed at
// spawn, so the routing decision cannot be stale, and the fast path pays nothing.
//
// A weak read that finds NOTHING proves nothing. An absence at T-readMaxStaleness
// carries no information about now, and the sequence that exposes it is the one the
// platform promises works: spawn an agent, then use it. `agent-workspace` requires a
// freshly created agent to be usable on the caller's very next request, and before
// this confirmation the answer was NOT_FOUND — which invites a caller to conclude
// their spawn failed and retry it into a collision.
//
// Both negative shapes are confirmed, not just the absent row. A tombstone can also
// be stale: destroy id X and re-spawn it, and InsertAgent resurrects the row by
// writing DeletedAt=NULL (see its InsertOrUpdate rationale), so a weak read can
// return a tombstone for an agent that is live again.
//
// Confirmation is bounded at exactly one extra read, on the answer that would
// otherwise be wrong. Unlike the auth resolvers the bound is NOT the steady-state
// lag: the directory cache carries no re-validation TTL, so weak mode only bounds
// the freshness of the value populated on THIS cold miss. Once cached, directory
// staleness is driven by the cpcache leader poll (pollInterval) plus fan-out.
func (s *Store) getAgentLive(ctx context.Context, enterpriseID, agentInstanceID string) (*Agent, error) {
	a, deletedAt, updatedAt, found, err := s.readDirectoryRow(ctx, readWeak, enterpriseID, agentInstanceID)
	if err != nil {
		return nil, err
	}
	// strongByDefault: on a deployment with no bound the first read was already
	// authoritative, so confirming it would be a second identical read.
	if (!found || deletedAt.Valid) && !s.strongByDefault() {
		a, deletedAt, updatedAt, found, err = s.readDirectoryRow(ctx, readStrong, enterpriseID, agentInstanceID)
		if err != nil {
			return nil, err
		}
	}
	if !found {
		return nil, ErrAgentNotFound
	}
	s.cacheAgent(a, deletedAt, updatedAt)
	// A tombstoned (soft-deleted) row is logically absent — see DestroyAgent. This is
	// now an authoritative tombstone: confirmation cannot resurrect a destroyed agent,
	// it only refuses to invent an absence.
	if deletedAt.Valid {
		return nil, ErrAgentNotFound
	}
	return &a, nil
}

// readDirectoryRow reads one directory row in the given mode. found is false when
// the row is absent, which is reported separately from err so a caller can decide
// whether an absence is trustworthy rather than having it collapsed into an error.
func (s *Store) readDirectoryRow(ctx context.Context, m readMode, enterpriseID, agentInstanceID string) (
	a Agent, deletedAt, updatedAt spanner.NullTime, found bool, err error) {
	start := time.Now()
	row, rerr := s.controlPlaneRead(m).ReadRow(ctx, "AgentDirectory",
		spanner.Key{enterpriseID, agentInstanceID},
		[]string{"EnterpriseId", "AgentInstanceId", "AgentName", "Region", "Status", "CreatedAt", "DeletedAt", "UpdatedAt", "ScopeKind"})
	if rerr != nil {
		if spanner.ErrCode(rerr) == codes.NotFound {
			logDirRead("AgentDirectory.get", m, start, "found=false", nil)
			return a, deletedAt, updatedAt, false, nil
		}
		logDirRead("AgentDirectory.get", m, start, "found=false", rerr)
		return a, deletedAt, updatedAt, false, rerr
	}
	logDirRead("AgentDirectory.get", m, start, "found=true", nil)
	var name, kind spanner.NullString
	if cerr := row.Columns(&a.EnterpriseID, &a.AgentInstanceID, &name, &a.Region, &a.Status, &a.CreatedAt, &deletedAt, &updatedAt, &kind); cerr != nil {
		return a, deletedAt, updatedAt, false, cerr
	}
	a.AgentName = name.StringVal
	// An entry written before the kind existed carries NULL and resolves as an
	// agent, so a scope predating the column behaves exactly as it did before it.
	a.Kind = ScopeKindOf(kind.StringVal)
	return a, deletedAt, updatedAt, true, nil
}

// cacheAgent populates (or tombstones) the cached routing entry from a live read
// using the row's real commit timestamp for last-writer-wins ordering. No-op
// when the cache is disabled.
func (s *Store) cacheAgent(a Agent, deletedAt, updatedAt spanner.NullTime) {
	if s.cache == nil {
		return
	}
	op := cpcache.OpUpsert
	if deletedAt.Valid {
		op = cpcache.OpDelete
	}
	commitTs := time.Time{}
	if updatedAt.Valid {
		commitTs = updatedAt.Time
	}
	s.cache.Apply(cpcache.Delta{
		Table: cpcache.TableAgentDirectory,
		Key:   cpcache.AgentDirKey(a.EnterpriseID, a.AgentInstanceID),
		Op:    op,
		Row: cpcache.Row{
			EnterpriseID:    a.EnterpriseID,
			AgentInstanceID: a.AgentInstanceID,
			AgentName:       a.AgentName,
			Region:          a.Region,
			Status:          a.Status,
			CreatedAt:       a.CreatedAt,
			ScopeKind:       a.Kind,
		},
		CommitTs: commitTs,
	})
}

// ScopeNamespace reports which selector namespace governs a scope, resolved from
// the scope's KIND (add-memory-scopes phase 3). It returns ErrAgentNotFound when
// the scope does not resolve under the enterprise.
//
// It is the ONE definition of the kind-to-namespace mapping, so the interceptor
// that enforces reach and any test that reasons about it cannot disagree.
//
// IT READS THE CONTROL PLANE ONLY, and that is a requirement rather than an
// implementation detail. The namespace decision runs BEFORE routing has chosen a
// data-plane database, and the database that holds the authoritative row is
// selected by the very routing decision the kind participates in. A data-plane read
// here would therefore be a read whose target is not yet known, and for a scope
// homed in another region it would put a cross-region round trip in front of every
// memory request. GetAgent resolves from the cached directory (or falls through to
// the control-plane row), so this costs nothing on the hot path.
func (s *Store) ScopeNamespace(ctx context.Context, enterpriseID, scopeID string) (authz.Namespace, error) {
	a, err := s.GetAgent(ctx, enterpriseID, scopeID)
	if err != nil {
		return "", err
	}
	if ScopeKindOf(a.Kind) == ScopeKindSubject {
		return authz.NamespaceSubject, nil
	}
	return authz.NamespaceAgent, nil
}

// keyRangeArrays splits a set's half-open subtree ranges into the two parallel
// arrays the listing statement binds. Empty for a blanket or empty set, both of
// which are decided by their own bound parameter instead.
func keyRangeArrays(s authz.SelectorSet) (los, his []string) {
	ranges := s.KeyRanges()
	los = make([]string, 0, len(ranges))
	his = make([]string, 0, len(ranges))
	for _, r := range ranges {
		los = append(los, r.Lo)
		his = append(his, r.Hi)
	}
	return los, his
}

// unionBound is the coarse [lo, hi) scan hint covering what EITHER namespace can
// match. The hint's contract is that it may be wider than the true reach but never
// narrower, which is what makes one shared bound safe for two independent sets: the
// exact and range terms, per namespace, remain the only thing access rests on.
//
// An empty set contributes nothing rather than the full range, so a caller reaching
// one namespace only keeps that namespace's narrow bound (a single subtree in the
// common case) instead of being widened to the whole directory by the empty half.
// A blanket set is the full range, which is correct and unavoidable.
func unionBound(a, b authz.SelectorSet) (lo, hi string) {
	aLo, aHi := a.Bound()
	bLo, bHi := b.Bound()
	switch {
	case a.IsEmpty():
		return bLo, bHi
	case b.IsEmpty():
		return aLo, aHi
	}
	lo, hi = aLo, aHi
	if bLo < lo {
		lo = bLo
	}
	if bHi > hi {
		hi = bHi
	}
	return lo, hi
}

// ListAgents returns the enterprise's agents ordered by AgentInstanceId, using
// keyset pagination: pageToken is an opaque, URL-safe base64 encoding of the
// last AgentInstanceId of the prior page (empty for the first). It returns the
// page and the next token ("" when the page is the last). pageSize is clamped
// to [1, 200] with a default of 50.
//
// grants is the caller's reach ACROSS namespaces, and each row is matched against
// the namespace ITS OWN KIND selects: an agent-kind row against the agent namespace,
// a subject-kind row against the subject namespace. A row the governing namespace
// does not match is indistinguishable from one that does not exist. Reach in NEITHER
// namespace returns an empty page without querying at all, which is the default for a
// member with no granted selectors and is a normal answer, not an error.
//
// Per-row resolution is the whole point of taking grants rather than one set. Passing
// one set meant a subject scope's visibility was decided by agent selectors: blanket
// agent reach enumerated every subject scope in the enterprise, and a credential
// holding subject reach alone listed nothing (fix-scope-listing-namespace). Kind
// selects the namespace everywhere else in the platform, and a listing is not an
// exception just because it names no scope.
//
// kind filters by scope kind; "" returns both kinds. The AGENT surface passes
// ScopeKindAgent so a subject scope can never appear in an agent listing: an
// existing caller's results must not change because subject scopes came into
// existence. That filter is also why the agent surface's behavior is unchanged by
// per-row resolution rather than merely intended to be: with only agent-kind rows in
// play, the subject branch of the predicate is unreachable for it. The general scope
// surface passes the caller's requested filter.
//
// NOTE (MVP): this reads only the control-plane directory, so it lists all of an
// enterprise's agents regardless of region without a data-plane fan-out.
func (s *Store) ListAgents(ctx context.Context, enterpriseID string, pageSize int32, pageToken string, grants authz.SelectorGrants, kind string) ([]*Agent, string, error) {
	limit := int64(pageSize)
	switch {
	case limit <= 0:
		limit = 50
	case limit > 200:
		limit = 200
	}
	after := ""
	if pageToken != "" {
		raw, err := pagetoken.Decode(pageToken)
		if err != nil {
			return nil, "", ErrInvalidPageToken
		}
		after = string(raw)
	}
	// The two sets that decide visibility, one per scope kind. They are read through
	// grants.For, which never returns another namespace's set, so the two can only be
	// confused here by binding one where the other belongs.
	agentReach := grants.For(authz.NamespaceAgent)
	subjectReach := grants.For(authz.NamespaceSubject)
	// A caller who can reach nothing in EITHER namespace gets an empty, exhausted
	// page. Short-circuiting here (rather than binding two empty filters) keeps the
	// query off the wire and makes the default-deny case free.
	//
	// It is deliberately "both empty" and not "the agent set is empty": a credential
	// holding subject reach alone is exactly the shape the subject namespace exists to
	// support, and short-circuiting it would report an authorization outcome as an
	// absence of scopes.
	if agentReach.IsEmpty() && subjectReach.IsEmpty() {
		glog.Infof("[spanner] ListAgents ent=%v: caller has no selectors in either namespace, empty page", enterpriseID)
		return []*Agent{}, "", nil
	}
	// The filter is expressed ONCE, as a plain string literal with every value
	// bound — no fmt.Sprintf, no concatenation — because the package's tenancy guard
	// (TestEveryStatementClampsEnterprise) rejects assembled query text, which is
	// what keeps the EnterpriseId clamp statically verifiable.
	//
	// Three bound shapes carry each namespace's selector set, and there are two of
	// everything because a row's KIND selects which set governs it:
	//   - @unrestricted* short-circuits that namespace's filter for a blanket set (or
	//     a caller exempt via the namespace's access:manage), reproducing the
	//     pre-selector plan.
	//   - @exact* holds the ids matched outright, including the bare prefix of every
	//     subtree selector (since "p.*" also matches "p").
	//   - @rangeLos*/@rangeHis* are parallel arrays of half-open subtree ranges.
	// @lo/@hi are the coarse bound across BOTH namespaces: a scan-narrowing hint that
	// still collapses to one subtree's key range in the common single-namespace,
	// single-prefix case. The hint may be wider than the true reach but never
	// narrower, so correctness rests on the exact/range terms alone — which is what
	// lets the two namespaces share one bound without either widening the other's
	// reach.
	lo, hi := unionBound(agentReach, subjectReach)
	agentRangeLos, agentRangeHis := keyRangeArrays(agentReach)
	subjectRangeLos, subjectRangeHis := keyRangeArrays(subjectReach)
	// The kind filter is ONE statement for both answers rather than two, and every
	// value in it is bound, including the default kind, so no scope kind appears in
	// the statement text even as a literal. @allKinds short-circuits it for a
	// caller that wants both kinds (the scope surface); the agent surface passes
	// ScopeKindAgent, and IFNULL is what makes a row written before the column
	// answer that filter, since NULL means agent.
	//
	// The selector predicate reads the same IFNULL expression from the same bound
	// @defaultKind, so a row predating the column resolves as AGENT kind in both
	// places. If the two could disagree, a legacy row would fall through both branches
	// and become invisible to every caller, which is the failure mode this sharing
	// rules out.
	stmt := spanner.Statement{
		SQL: `SELECT EnterpriseId, AgentInstanceId, AgentName, Region, Status, CreatedAt, ScopeKind
		      FROM AgentDirectory
		      WHERE EnterpriseId = @ent AND AgentInstanceId > @after AND DeletedAt IS NULL
		        AND AgentInstanceId >= @lo AND AgentInstanceId < @hi
		        AND (@allKinds OR IFNULL(ScopeKind, @defaultKind) = @kind)
		        AND ((IFNULL(ScopeKind, @defaultKind) = @agentKind
		              AND (@unrestrictedAgent
		                   OR AgentInstanceId IN UNNEST(@exactAgent)
		                   OR EXISTS (SELECT 1 FROM UNNEST(@rangeLosAgent) AS rlo WITH OFFSET roff
		                              WHERE AgentInstanceId >= rlo AND AgentInstanceId < @rangeHisAgent[OFFSET(roff)])))
		             OR (IFNULL(ScopeKind, @defaultKind) = @subjectKind
		                 AND (@unrestrictedSubject
		                      OR AgentInstanceId IN UNNEST(@exactSubject)
		                      OR EXISTS (SELECT 1 FROM UNNEST(@rangeLosSubject) AS rlo WITH OFFSET roff
		                                 WHERE AgentInstanceId >= rlo AND AgentInstanceId < @rangeHisSubject[OFFSET(roff)]))))
		      ORDER BY AgentInstanceId
		      LIMIT @lim`,
		Params: map[string]any{
			"ent":                 enterpriseID,
			"after":               after,
			"lim":                 limit + 1,
			"lo":                  lo,
			"hi":                  hi,
			"allKinds":            kind == "",
			"kind":                kind,
			"defaultKind":         ScopeKindAgent,
			"agentKind":           ScopeKindAgent,
			"subjectKind":         ScopeKindSubject,
			"unrestrictedAgent":   agentReach.IsBlanket(),
			"exactAgent":          agentReach.Exacts(),
			"rangeLosAgent":       agentRangeLos,
			"rangeHisAgent":       agentRangeHis,
			"unrestrictedSubject": subjectReach.IsBlanket(),
			"exactSubject":        subjectReach.Exacts(),
			"rangeLosSubject":     subjectRangeLos,
			"rangeHisSubject":     subjectRangeHis,
		},
	}
	glog.Infof("[spanner] ListAgents ent=%v lim=%v agentSelectors=%v subjectSelectors=%v",
		enterpriseID, limit, agentReach.Strings(), subjectReach.Strings())
	// STRONG, so a listing reflects the caller's own completed writes: an agent they
	// just spawned appears, and one they just destroyed is gone.
	//
	// GetAgent's cheaper trick — read weak, confirm only a negative — does not
	// transfer here. A listing returns a SET, and a set short by one row is
	// indistinguishable from a correct one: there is no specific absence to re-check,
	// and the caller never named the missing key. So there is nothing to confirm, only
	// a whole answer to trust or not.
	//
	// Unlike GetAgent this listing is also not cache-backed, so a weak read put every
	// call up to readMaxStaleness behind. That is affordable to fix precisely because
	// this is not the hot path: a listing serves a console page, a CLI, or an API list
	// call — human- or API-paced, once per page — not one lookup per memory operation.
	// It is also where a caller most directly observes their own write, which is why
	// "I created it and it isn't in the list" was the most reachable inconsistency in
	// the product.
	start := time.Now()
	iter := s.controlPlaneRead(readStrong).Query(ctx, stmt)
	defer iter.Stop()

	out := make([]*Agent, 0, limit)
	for {
		row, err := iter.Next()
		if errors.Is(err, iterator.Done) {
			break
		}
		if err != nil {
			logDirRead("AgentDirectory.list", readStrong, start, fmt.Sprintf("rows=%d", len(out)), err)
			return nil, "", err
		}
		a, err := scanAgent(row)
		if err != nil {
			return nil, "", err
		}
		out = append(out, a)
	}
	// Logged after the iteration, not after Query: the latency materializes as rows
	// stream, so timing only the Query call would report almost nothing.
	logDirRead("AgentDirectory.list", readStrong, start, fmt.Sprintf("rows=%d", len(out)), nil)

	next := ""
	if int64(len(out)) > limit {
		out = out[:limit]
		next = pagetoken.Encode([]byte(out[len(out)-1].AgentInstanceID))
	}
	return out, next, nil
}

// CountAgents returns how many live agent workspaces the enterprise has, for the
// counted-ceiling entitlement check on the spawn path. It is cache-first: the
// control-plane cache holds a full replica of the directory, so a populated cache
// answers with no Spanner read. With the cache disabled it counts live in one
// aggregate query (no row payload crosses the wire).
//
// The count may lag a concurrent create or destroy by the cache's propagation
// delay, so the ceiling is not a hard transactional invariant — a race can admit
// one agent over the limit. That is an accepted trade for keeping the spawn path
// free of a strong cross-region read; drift is reconciled out of band.
//
// DELIBERATELY STILL readWeak, unlike GetAgent and ListAgents. The distinction is
// the worst case, not the read: a ceiling that admits one agent over its limit is a
// bounded approximation reconciled later, whereas an agent that cannot be reached is
// a broken promise. Making this strong would put the cross-region read back on the
// spawn path — the exact cost the bound exists to avoid — to tighten an
// approximation that is already documented as one. Do not "fix" this to match.
func (s *Store) CountAgents(ctx context.Context, enterpriseID string) (int64, error) {
	if s.cache != nil {
		return int64(s.cache.CountAgents(enterpriseID)), nil
	}
	iter := s.controlPlaneRead(readWeak).Query(ctx, spanner.Statement{
		SQL:    `SELECT COUNT(*) FROM AgentDirectory WHERE EnterpriseId = @ent AND DeletedAt IS NULL`,
		Params: map[string]any{"ent": enterpriseID},
	})
	defer iter.Stop()
	row, err := iter.Next()
	if err != nil {
		return 0, err
	}
	var n int64
	if err := row.Column(0, &n); err != nil {
		return 0, err
	}
	return n, nil
}

// CountScopes returns how many live scopes of one KIND the enterprise has, for the
// counted-ceiling check on the create path (add-memory-scopes). It is CountAgents
// split by kind, and carries that function's trade-offs unchanged: cache-first, so a
// populated cache answers with no Spanner read, and weak when it does read, because
// a ceiling that admits one scope over its limit is a bounded approximation
// reconciled later while a spawn that pays a cross-region read is a permanent cost.
//
// Subject scopes get their own dimension so they do not silently consume the agent
// ceiling: the two count different things, and an agent ceiling firing because a
// customer's user base grew would be a limit nobody could act on.
func (s *Store) CountScopes(ctx context.Context, enterpriseID, kind string) (int64, error) {
	kind = ScopeKindOf(kind)
	if s.cache != nil {
		return int64(s.cache.CountScopesOfKind(enterpriseID, kind)), nil
	}
	// IFNULL, because a row written before the kind existed is an agent. The literal
	// is fixed and every value binds, as the tenancy guard requires.
	iter := s.controlPlaneRead(readWeak).Query(ctx, spanner.Statement{
		SQL: `SELECT COUNT(*) FROM AgentDirectory
		      WHERE EnterpriseId = @ent AND DeletedAt IS NULL
		        AND IFNULL(ScopeKind, @defaultKind) = @kind`,
		Params: map[string]any{"ent": enterpriseID, "kind": kind, "defaultKind": ScopeKindAgent},
	})
	defer iter.Stop()
	row, err := iter.Next()
	if err != nil {
		return 0, err
	}
	var n int64
	if err := row.Column(0, &n); err != nil {
		return 0, err
	}
	return n, nil
}

// EnterpriseScope is one live scope in an enterprise's directory, with its region.
type EnterpriseScope struct {
	ID     string
	Region string
}

// ListEnterpriseScopes lists every live scope the enterprise holds, of every kind
// and in every region, for the dormancy erasure (add-free-tier). A strong read: the
// erasure must not miss a scope created moments before it began.
func (s *Store) ListEnterpriseScopes(ctx context.Context, enterpriseID string) ([]EnterpriseScope, error) {
	iter := s.cp.Single().Query(ctx, spanner.Statement{
		SQL: `SELECT AgentInstanceId, Region FROM AgentDirectory
		      WHERE EnterpriseId = @ent AND DeletedAt IS NULL`,
		Params: map[string]any{"ent": enterpriseID},
	})
	var out []EnterpriseScope
	err := iter.Do(func(r *spanner.Row) error {
		var sc EnterpriseScope
		var region spanner.NullString
		if err := r.Columns(&sc.ID, &region); err != nil {
			return err
		}
		sc.Region = region.StringVal
		out = append(out, sc)
		return nil
	})
	return out, err
}

// DestroyAgent deletes the data-plane AgentInstances row (cascading to all of the
// agent's interleaved memory) and the control-plane directory row, returning a
// deletion receipt. dbPath locates the agent's data plane (resolved by the caller
// from the directory's region); the row is addressed by the (EnterpriseId,
// AgentInstanceId) key.
//
// A RECEIPT IS RETURNED ONLY FOR AN ERASURE THIS CALL PERFORMED. The receipt is
// the platform's attestation that the erasure committed at one instant, and for a
// subject scope it is the only evidence of subject erasure. So existence is
// decided here, authoritatively, and never by the caller's lookup: GetAgent may
// answer from a cache entry another instance's destroy has not reached yet, and
// both writes below succeed against rows that are already gone, so trusting it
// would mint a second, later receipt for an erasure that did not happen.
//
// The order is: a strong directory read (absent or tombstoned is ErrAgentNotFound
// with nothing written anywhere, and a tombstone is applied to this instance's
// cache so the stale positive that let the call through is evicted now rather
// than at the next poll); the data-plane delete, whose commit timestamp is the
// receipt; then the tombstone, in a control-plane transaction that writes it only
// if the row is still live. That transaction is what makes two racing destroys
// yield one receipt: both pass the read and both delete (the second delete is a
// no-op), but only one commits the tombstone and the other is ErrAgentNotFound,
// which is true by then. Data before directory is deliberate, see
// add-cross-plane-reconciliation, whose rework of this function must keep the
// liveness precondition on the tombstone transaction.
func (s *Store) DestroyAgent(ctx context.Context, dbPath, enterpriseID, agentInstanceID string) (*Receipt, error) {
	a, deletedAt, updatedAt, found, err := s.readDirectoryRow(ctx, readStrong, enterpriseID, agentInstanceID)
	if err != nil {
		return nil, err
	}
	if !found {
		return nil, ErrAgentNotFound
	}
	if deletedAt.Valid {
		s.cacheAgent(a, deletedAt, updatedAt)
		return nil, ErrAgentNotFound
	}

	dp, err := s.dp(ctx, dbPath)
	if err != nil {
		return nil, fmt.Errorf("data-plane client for %s: %w", dbPath, err)
	}
	const table = "AgentInstances"
	ts, err := apply(ctx, dp, "DestroyAgentInstance",
		[]*spanner.Mutation{spanner.Delete(table, spanner.Key{enterpriseID, agentInstanceID})})
	if err != nil {
		return nil, err
	}
	// Tombstone (soft-delete) the directory row rather than hard-deleting it, so
	// the control-plane-cache poller sees the removal as an update and broadcasts a
	// delete delta; a background GC reaps the row later, and a re-spawn of the same
	// id resurrects it (see InsertAgent). The data-plane row above is hard-deleted
	// (it is not cached and its cascade must fire). GetAgent/ListAgents filter
	// DeletedAt IS NOT NULL so a tombstoned agent reads as not-found.
	start := time.Now()
	lost := false
	_, err = s.cp.ReadWriteTransaction(ctx, func(ctx context.Context, txn *spanner.ReadWriteTransaction) error {
		lost = false
		row, err := txn.ReadRow(ctx, "AgentDirectory",
			spanner.Key{enterpriseID, agentInstanceID}, []string{"DeletedAt"})
		if err != nil {
			if spanner.ErrCode(err) == codes.NotFound {
				lost = true
				return nil
			}
			return err
		}
		var cur spanner.NullTime
		if err := row.Columns(&cur); err != nil {
			return err
		}
		if cur.Valid {
			lost = true
			return nil
		}
		return txn.BufferWrite([]*spanner.Mutation{spanner.UpdateMap("AgentDirectory", map[string]any{
			"EnterpriseId":    enterpriseID,
			"AgentInstanceId": agentInstanceID,
			"DeletedAt":       time.Now(),              // app-side; DeletedAt has no allow_commit_timestamp
			"UpdatedAt":       spanner.CommitTimestamp, // commit-ts drives the poller
		})})
	})
	glog.Infof("[spanner] ReadWriteTransaction DestroyAgentDirectory: latency=%v lost=%v err=%v", time.Since(start), lost, err)
	if err != nil {
		return nil, err
	}
	if lost {
		// A concurrent destroy committed the tombstone first; its receipt is the one
		// attestation of this erasure.
		return nil, ErrAgentNotFound
	}
	return &Receipt{DeletedAt: ts}, nil
}

// scanAgent maps an AgentDirectory row to an Agent.
func scanAgent(row *spanner.Row) (*Agent, error) {
	var a Agent
	var name, kind spanner.NullString
	if err := row.Columns(&a.EnterpriseID, &a.AgentInstanceID, &name, &a.Region, &a.Status, &a.CreatedAt, &kind); err != nil {
		return nil, err
	}
	a.AgentName = name.StringVal
	a.Kind = ScopeKindOf(kind.StringVal)
	return &a, nil
}
