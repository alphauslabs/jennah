package agentstore

import (
	"context"
	"time"

	"github.com/alphauslabs/jennah/pkg/authz"
)

// Backend is the storage contract for the agent memory store across Spanner
// and PostgreSQL implementations. Every method enforces enterprise and scope
// isolation using bound parameters.
type Backend interface {
	// Directory and scope lifecycle.
	InsertAgent(ctx context.Context, dbPath string, a *Agent) error
	GetAgent(ctx context.Context, enterpriseID, agentInstanceID string) (*Agent, error)
	ScopeNamespace(ctx context.Context, enterpriseID, scopeID string) (authz.Namespace, error)
	ListAgents(ctx context.Context, enterpriseID string, pageSize int32, pageToken string, grants authz.SelectorGrants, kind string) ([]*Agent, string, error)
	CountAgents(ctx context.Context, enterpriseID string) (int64, error)
	CountScopes(ctx context.Context, enterpriseID, kind string) (int64, error)
	ListEnterpriseScopes(ctx context.Context, enterpriseID string) ([]EnterpriseScope, error)
	DestroyAgent(ctx context.Context, dbPath, enterpriseID, agentInstanceID string) (*Receipt, error)
	SetReranker(r Reranker)

	// Unified memory transport.
	CommitMemory(ctx context.Context, dbPath, entID string, sc ScopeSet, c *MemoryCommit) (*CommitReceipt, error)
	SupersedeEdge(ctx context.Context, dbPath, entID string, sc ScopeSet, priorEdgeID string, newEdge GraphEdgeWrite) (time.Time, error)
	SupersedeChunk(ctx context.Context, dbPath, entID string, sc ScopeSet, priorChunkID string, newChunk VectorUpsert) (time.Time, bool, error)
	LogStepsByID(ctx context.Context, dbPath, entID string, sc ScopeSet, stepIDs []string) (map[string]LogStep, error)
	EdgeAssertions(ctx context.Context, dbPath, entID string, sc ScopeSet, edgeIDs []string) (map[string]EdgeAssertion, error)
	QueryMemory(ctx context.Context, dbPath, entID string, sc ScopeSet, q *MemoryQuery) (*MemoryResult, error)
	InspectMemory(ctx context.Context, dbPath, entID string, sc ScopeSet, in *MemoryInspect) (*InspectResult, error)

	// Formation idempotency and submitted formation queue.
	LookupFormationReceipt(ctx context.Context, dbPath, entID string, sc ScopeSet, key, fingerprint string) ([]byte, time.Time, error)
	AcceptFormation(ctx context.Context, dbPath, entID string, sc ScopeSet, sub FormationSubmission) (*Formation, bool, error)
	GetFormation(ctx context.Context, dbPath, entID string, sc ScopeSet, formationID string) (*Formation, error)
	ClaimFormation(ctx context.Context, dbPath string, ref FormationRef, lease time.Duration) (*Formation, error)
	FinishFormationWithoutCommit(ctx context.Context, dbPath string, ref FormationRef, attempt int64, receipt []byte) error
	FailFormation(ctx context.Context, dbPath string, ref FormationRef, attempt int64, reason, message string) error
	RequeueFormation(ctx context.Context, dbPath string, ref FormationRef, attempt int64, delay time.Duration) error
	ExtendFormationLease(ctx context.Context, dbPath string, ref FormationRef, attempt int64, lease time.Duration) error
	ListOwedFormations(ctx context.Context, dbPath string, limit int) ([]FormationRef, error)

	// Formation usage metering.
	RecordFormation(ctx context.Context, entID, scopeID, region, formationID string, units int64) error
	RecordBYOFormation(ctx context.Context, entID, scopeID, region, formationID string) error
	RecordFormationTokens(ctx context.Context, t FormationTokens) error
	FormationTokenUsage(ctx context.Context, entID string, q TokenUsageQuery) ([]TokenUsageRow, error)
	FormationWindowUsage(ctx context.Context, entID string, since time.Time, withOutput bool, consumptionProducts []string) (FormationWindow, error)
	BYOFormationsSince(ctx context.Context, entID string, since time.Time) (int64, error)
	FormationUnitsBetween(ctx context.Context, entID string, from, to time.Time) (int64, error)

	// Scope volume counters.
	EstablishScopeVolume(ctx context.Context, dbPath, entID, agentID string) (established bool, count int64, err error)
	ScopeVolumes(ctx context.Context, dbPath, entID string) ([]ScopeVolume, error)
	VerifyScopeVolumes(ctx context.Context, dbPath, entID string) ([]VolumeCheck, error)
	VerifyScopeVolume(ctx context.Context, dbPath, entID, scopeID string) (VolumeCheck, error)
	ReadScopeVolumes(ctx context.Context, dbPath, entID string, scopeIDs []string) (map[string]ScopeVolume, error)

	// Lexical channel adoption maintenance.
	PurgeLexicalMarker(ctx context.Context, dbPath, entID string) (int64, error)
	BackfillLexicalMarker(ctx context.Context, dbPath, entID string) (int64, error)
	LexicalUnmarkedChunks(ctx context.Context, dbPath, entID string) (int64, error)
}

var _ Backend = (*Store)(nil)

// EmbedResult is the output of generating a document embedding outside SQL
// (used by non-Spanner backends that do not have Spanner ML.PREDICT).
type EmbedResult struct {
	Values     []float32
	Truncated  bool
	TokenCount int64
}

// Embedder generates embeddings for managed-embedding commits and text queries
// on backends without in-database model inference (such as PostgreSQL).
type Embedder interface {
	EmbedDocument(ctx context.Context, dbPath, content string) (EmbedResult, error)
	EmbedQuery(ctx context.Context, dbPath, query string) ([]float32, error)
}

// Shared query-limit and row-key constants exported for alternate backend
// implementations so Spanner and PostgreSQL share one set of defaults and bounds.
const (
	SemanticDefaultLimit = semanticDefaultLimit
	LogDefaultLimit      = logDefaultLimit
	GraphDefaultLimit    = graphDefaultLimit
	GraphMaxLimit        = graphMaxLimit
	QueryHardMaxLimit    = queryHardMaxLimit
	GraphValidAtSuffix   = graphValidAtSuffix
	GraphNodeTypeSuffix  = graphNodeTypeSuffix
)

// PageCursor is a keyset pagination position shared across storage backends.
type PageCursor struct {
	TS time.Time
	ID string
}

// EncodePageCursor encodes a (timestamp, id) pair into an opaque page token.
func EncodePageCursor(ts time.Time, id string) string {
	return encodePageCursor(ts, id)
}

// OptionalPageCursor decodes a possibly-empty page token.
func OptionalPageCursor(token string) (*PageCursor, error) {
	c, err := optionalPageCursor(token)
	if err != nil || c == nil {
		return nil, err
	}
	return &PageCursor{TS: c.TS, ID: c.ID}, nil
}

// ScopeWriteTarget returns the single target scope for a write, or ErrNoScope /
// ErrMultiScopeWrite.
func ScopeWriteTarget(sc ScopeSet) (string, error) {
	return sc.writeTarget()
}

// ScopeRequireSingle verifies that sc names exactly one scope.
func ScopeRequireSingle(sc ScopeSet) error {
	return sc.requireSingle()
}

// NewFormationRef constructs a FormationRef from backend-resolved identifiers.
func NewFormationRef(entID, scopeID, formationID string) FormationRef {
	return FormationRef{ent: entID, agent: scopeID, id: formationID}
}

// FuseRRF combines vector and lexical rankings via Reciprocal Rank Fusion.
func FuseRRF(vector, lexical []SemanticMatch, limit int) []SemanticMatch {
	return fuseRRF(vector, lexical, limit)
}

// RerankDepth returns the candidate retrieval depth when reranking is enabled.
func RerankDepth(effectiveLimit int64) int64 {
	return rerankDepth(effectiveLimit)
}

// RerankMatches scores and reorders candidate matches via r.
func RerankMatches(ctx context.Context, r Reranker, dbPath, query string, matches []SemanticMatch, limit int64, multi bool) ([]SemanticMatch, error) {
	return rerankMatches(ctx, r, dbPath, query, matches, limit, multi)
}

// ValidateSupersessions validates a commit's supersession section before any DB I/O.
func ValidateSupersessions(c *MemoryCommit) error {
	return validateSupersessions(c)
}

// ValidateSemanticSection validates a semantic query's internal invariants.
func ValidateSemanticSection(q *SemanticQuery) error {
	return validateSemanticSection(q)
}

// NewChunkCount returns the number of new chunk rows a commit adds to its scope.
func NewChunkCount(c *MemoryCommit, existing map[string]struct{}) int64 {
	return newChunkCount(c, existing)
}

// CheckVolumeCeiling evaluates the tier's per-scope chunk ceiling.
func CheckVolumeCeiling(ctx context.Context, scopeID string, count, adding int64) error {
	return checkVolumeCeiling(ctx, scopeID, count, adding)
}

// ScanBudgetEnforced reports whether the scan budget enforces for ctx.
func ScanBudgetEnforced(ctx context.Context) bool {
	return scanBudgetEnforced(ctx)
}

// DecideAdmission evaluates the scan budget over per-scope chunk counts.
func DecideAdmission(ctx context.Context, scopeIDs []string, counts map[string]int64) Admission {
	return decideAdmission(ctx, scopeIDs, counts)
}

// ResolveQueryLimit resolves a query section's limit against defaults and tier bounds.
func ResolveQueryLimit(ctx context.Context, requested int32, def int64) int64 {
	return resolveQueryClamp(ctx).limit(requested, def)
}

// ClampLimit bounds limit to [1, max], substituting def for <= 0.
func ClampLimit(limit, def, max int64) int64 {
	return clampLimit(limit, def, max)
}

// MetadataOpToken returns the canonical operator token ("EQ", "LT", etc.).
func MetadataOpToken(op MetadataOp) string {
	return op.token()
}

// IsAllowedNodeFilterKey reports whether key is in the node filter allowlist.
func IsAllowedNodeFilterKey(key string) bool {
	return safeIdentRe.MatchString(key) && nodeFilterKeys[key]
}

// AllowedNodeFilterKeys returns the sorted comma-separated allowlist for errors.
func AllowedNodeFilterKeys() string {
	return allowedNodeFilterKeys()
}

// GraphHasMetadataFilters reports whether q contains any node or edge metadata filters.
func GraphHasMetadataFilters(q *GraphQuery) bool {
	return graphHasMetadataFilters(q)
}

// UnionSelectorBound returns the coarse [lo, hi) scan hint covering a and b.
func UnionSelectorBound(a, b authz.SelectorSet) (lo, hi string) {
	return unionBound(a, b)
}

// KeyRangeArrays returns parallel lower and upper bound slices for s.
func KeyRangeArrays(s authz.SelectorSet) (los, his []string) {
	return keyRangeArrays(s)
}

// LeaseSeconds rounds a positive duration up to whole seconds.
func LeaseSeconds(d time.Duration) int64 {
	return leaseSeconds(d)
}

// RowMetadata widens a string metadata map for GraphRow / structpb consumption.
func RowMetadata(m map[string]string) map[string]any {
	return rowMetadata(m)
}
