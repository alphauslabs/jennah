package agentstore

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"cloud.google.com/go/spanner"
	"github.com/alphauslabs/jennah/pkg/entitlements"
	"github.com/alphauslabs/jennah/pkg/pagetoken"
	"github.com/golang/glog"
	"google.golang.org/api/iterator"
	"google.golang.org/grpc/codes"
)

// This file is the data layer for the unified memory transport (memory:commit /
// memory:query). Like the rest of agentstore it has no proto dependency — the
// service maps proto sections to these plain-Go types. Tables live in the data-plane
// database's default schema (shared across tenants); every access is clamped to
// (EnterpriseId, AgentInstanceId) with BOUND parameters — that key clamp is the sole
// tenant-isolation boundary, so it is security-critical and no value is ever
// interpolated into SQL text (see tenancy.go).
//
// Scope note: managed embedding (ML.PREDICT) IS implemented — a vector section
// with no caller-supplied embedding is generated server-side from its raw content
// (commit) or query text (search) via the shared model, inline in one statement
// (see embedding.go; VectorUpsert.Generate / SemanticQuery.QueryText select it).
// Bring-your-own-vector remains the escape hatch. Vector search uses exact
// COSINE_DISTANCE (KNN) by design: every query is clamped to one agent's slice, so
// the scan is small, fast, and never truncates below the limit — an ANN index would
// post-filter that clamp over a global candidate set and under-return, with no
// PARTITION BY to scope it per tenant (see ddl.go). The graph query
// section IS implemented as a structured, tenant-clamped traversal — the GQL is
// built server-side (see graphquery.go), never supplied by the caller.

// --- Input types (service maps proto -> these) ---

// LogStep is one execution-log step. Timestamp is output-only (server commit
// timestamp), populated on read.
type LogStep struct {
	// ScopeID is the memory scope the step came from, populated on READ and ignored
	// on write (a commit's scope is the one the resolved set names). Always set,
	// single-scope reads included.
	ScopeID        string
	StepID         string
	ThoughtProcess string
	ToolUsed       string
	ToolInput      string
	ToolOutput     string
	Timestamp      time.Time
	// Metadata is the step's caller-supplied tag set (add-uniform-metadata),
	// governed by the same rules as every other item kind's.
	//
	// It is the ONE kind whose set is not replaceable, and that follows from the
	// step rather than from the metadata rule: a log is append-only, so a reused
	// StepID is a conflict that rejects the whole commit and there is no second
	// write to replace anything. The write path therefore needs no read-and-diff
	// for steps, unlike chunks, nodes, and edges.
	Metadata map[string]string
}

// VectorUpsert is one semantic chunk to write-or-replace. Either Embedding is
// supplied (bring-your-own-vector; its width is validated by the caller against
// the database's configured width) OR Generate is set, in which case Embedding is
// empty and the store generates it server-side from RawContent via ML.PREDICT
// (managed embedding, see embedding.go). ModelVersion stamps the generation that
// produced the stored vector.
type VectorUpsert struct {
	ChunkID      string
	RawContent   string
	Embedding    []float32
	ModelVersion string
	Generate     bool // when true, embed RawContent server-side (Embedding is empty)
	// Metadata is optional caller-supplied attribution stored alongside the chunk
	// (add-vector-chunk-fidelity). It is NOT embedded — only RawContent is — so
	// provenance never dilutes the chunk's vector. Keys must satisfy
	// ValidMetadataKey. An upsert REPLACES the chunk's metadata set rather than
	// merging into it, so a chunk's metadata is always exactly what its most recent
	// upsert supplied (otherwise a key could never be removed, and the stored set
	// would depend on write history rather than the last write).
	Metadata map[string]string

	// Optional caller-supplied valid-time window (add-temporal-vectors): when the
	// passage's content held in the world. Both invalid means the chunk is an
	// always-current passage, which is what every chunk written before this
	// capability existed is.
	//
	// Unlike Metadata these are NOT replace-on-upsert. An upsert that supplies
	// neither leaves an existing chunk's window exactly as it was, because a
	// re-upsert is how a caller CORRECTS a chunk and correcting a typo must not
	// silently retire the passage. Supplying either one rewrites the window, which
	// is how a caller corrects the validity itself.
	ValidAt   *time.Time
	InvalidAt *time.Time
}

// MetadataOp selects how a filter's value is compared against the chunk's stored
// value for that key (add-metadata-filter-operators). The zero value is equality,
// so a filter built without naming an operator behaves exactly as it did when
// equality was the only option.
//
// Ordered comparison is LEXICOGRAPHIC over the stored STRING — there is no type
// tag on a metadata value, and the platform deliberately does not infer one. That
// is exact for values encoded so byte order matches their natural order (ISO-8601
// timestamps, zero-padded numbers) and wrong for values that are not ("9" sorts
// after "10"). Callers encode for order; the store never coerces.
//
// Every operator here is POSITIVE: it asserts something about a value that must
// exist, so a chunk that does not carry the key satisfies none of them. Negation
// is deliberately absent — it is the one operator whose absent-key semantics
// differ (a chunk never tagged is arguably "not tagged X"), and it is deferred to
// be designed with disjunction, which is the other half of the same question.
type MetadataOp uint8

const (
	MetaOpEqual MetadataOp = iota // zero value — equality, the pre-existing behavior
	MetaOpLess
	MetaOpLessOrEqual
	MetaOpGreater
	MetaOpGreaterOrEqual
)

// Bound-parameter tokens for each operator. These strings are matched by the
// CASE in the semantic statements' filter predicate, so the two must agree
// exactly; TestMetadataOpTokensAreHandled pins that. They are short because they
// travel once per filter in every semantic query.
const (
	metaOpTokenEqual          = "EQ"
	metaOpTokenLess           = "LT"
	metaOpTokenLessOrEqual    = "LTE"
	metaOpTokenGreater        = "GT"
	metaOpTokenGreaterOrEqual = "GTE"
)

// token maps an operator to the value bound into the filter array. An unknown
// operator returns the empty string, which matches no CASE arm and therefore
// yields NULL — excluding every chunk rather than silently degrading to equality.
// See metadataOpTokens for why that direction was chosen.
func (o MetadataOp) token() string {
	switch o {
	case MetaOpEqual:
		return metaOpTokenEqual
	case MetaOpLess:
		return metaOpTokenLess
	case MetaOpLessOrEqual:
		return metaOpTokenLessOrEqual
	case MetaOpGreater:
		return metaOpTokenGreater
	case MetaOpGreaterOrEqual:
		return metaOpTokenGreaterOrEqual
	}
	return ""
}

// metadataOpTokens is every operator the store implements, in declaration order.
// It exists so a test can assert that each one maps to a token the statements'
// CASE actually handles: the predicate has NO `ELSE` arm, so an operator added
// here without a matching arm makes its filter match nothing instead of quietly
// behaving as equality. Failing closed is the deliberate choice — an empty result
// is visibly wrong, whereas a filter silently downgraded to equality returns a
// plausible-looking result set that is not what the caller asked for.
var metadataOpTokens = []MetadataOp{
	MetaOpEqual, MetaOpLess, MetaOpLessOrEqual, MetaOpGreater, MetaOpGreaterOrEqual,
}

// MetadataFilter is one predicate over a chunk's metadata: a key, a value, and the
// operator comparing them. Filters combine conjunctively; there is no disjunction
// between them. The service rejects any proto operator the store does not
// implement rather than mapping it to something close.
type MetadataFilter struct {
	Key   string
	Value string
	Op    MetadataOp
}

// metaFilterParam is the row shape of the bound filter ARRAY<STRUCT<...>>. It
// exists so the filter list travels as ONE query parameter and the semantic
// statement can stay a fixed string literal for any number of filters AND any mix
// of operators — see semanticQueryStmt.
type metaFilterParam struct {
	Key   string `spanner:"Key"`
	Value string `spanner:"Value"`
	Op    string `spanner:"Op"`
}

// toFilterParams normalizes a filter list into bound-parameter rows. It returns a
// NON-NIL empty slice for no filters, because ARRAY_LENGTH(NULL) is NULL (which
// would make the predicate NULL and drop every row), whereas ARRAY_LENGTH of an
// empty array is 0 and the predicate reduces to 0 = 0.
func toFilterParams(filters []MetadataFilter) []metaFilterParam {
	out := make([]metaFilterParam, 0, len(filters))
	for _, f := range filters {
		out = append(out, metaFilterParam{Key: f.Key, Value: f.Value, Op: f.Op.token()})
	}
	return out
}

// GraphNodeWrite / GraphEdgeWrite are graph mutations. Properties is optional
// JSON. Edges may only reference nodes within the same slice (enforced by the
// property graph's keys).
type GraphNodeWrite struct {
	NodeID string
	Label  string
	// NodeType is the node's entity CLASS: what it is a KIND OF, as distinct from
	// Label, which is what it is CALLED (add-memory-ontology).
	//
	// ASSIGN-ONCE, the one exception to nodes being create-or-replace. An empty
	// string means the commit supplies no class, in which case the column is
	// OMITTED from the mutation entirely and InsertOrUpdate preserves whatever is
	// there. A non-empty value is written only where the stored class is NULL; see
	// nodeClassStmt and the write loop.
	NodeType   string
	Properties map[string]any
	// Metadata is the node's caller-supplied tag set (add-uniform-metadata). It is
	// NOT Properties: Properties is the node's payload (arbitrary JSON, returned,
	// never filterable, because a caller-supplied key inside a JSON path is an
	// injection surface), and this is its filterable index (flat strings in an
	// interleaved child, every key and value a bound parameter). The division is
	// the one vector memory already draws between RawContent and metadata.
	//
	// Nodes are written create-or-replace, so a write REPLACES the node's set on
	// the same terms as a chunk's. A nil map means the caller sent none and leaves
	// the set alone; an explicitly empty map clears it.
	Metadata map[string]string
}

type GraphEdgeWrite struct {
	EdgeID           string
	SourceNodeID     string
	TargetNodeID     string
	RelationshipType string
	Properties       map[string]any
	// Metadata is the edge's tag set, on exactly the terms GraphNodeWrite.Metadata
	// describes.
	Metadata map[string]string
	// Bi-temporal valid-time (add-temporal-graph), both optional. ValidAt is when
	// the fact became true; if unset it defaults to the edge's CreatedAt (same
	// commit timestamp). InvalidAt is when it ceased to be true; unset (nil) =
	// still true. Transaction-time (CreatedAt/ExpiredAt) is server-assigned, not
	// caller-supplied.
	ValidAt   *time.Time
	InvalidAt *time.Time
}

// MemoryCommit is the set of sections applied atomically by CommitMemory. Any
// subset may be present.
// EdgeSupersession retires one currently-held edge and names what replaces it.
//
// The prior edge's valid-time window is closed at NewEdge.ValidAt and the
// replacement is INSERTED, never an upsert of PriorEdgeID, which would replace
// the very content the operation exists to preserve (temporal-graph).
type EdgeSupersession struct {
	PriorEdgeID string
	NewEdge     GraphEdgeWrite
}

// ChunkSupersession is the vector counterpart of EdgeSupersession, on the same
// terms: close the prior passage's window at NewChunk.ValidAt, insert the
// replacement, leave the prior content intact and readable as history.
type ChunkSupersession struct {
	PriorChunkID string
	NewChunk     VectorUpsert
}

type MemoryCommit struct {
	Log     *LogStep
	Vectors []VectorUpsert
	Nodes   []GraphNodeWrite
	Edges   []GraphEdgeWrite
	// Supersessions retire facts while preserving them, in the SAME transaction as
	// every other section (fix-supersession-transport-drift). This is the one place
	// supersession is implemented; Store.SupersedeEdge and Store.SupersedeChunk are
	// single-item wrappers that build a commit carrying only these.
	//
	// Their write discipline differs from Vectors/Nodes/Edges above and the
	// difference is the point: those UPSERT (re-writing an id replaces that row,
	// which is how a caller CORRECTS an item), while a supersession INSERTS its
	// replacement and leaves the prior row intact (which is how a caller records
	// that the fact an item asserted has CHANGED). Because it inserts, a
	// replacement id that already exists fails the whole commit rather than
	// silently clobbering the row that holds it.
	EdgeSupersessions  []EdgeSupersession
	ChunkSupersessions []ChunkSupersession
	// RejectOnTruncation makes embedding truncation fatal to the whole commit
	// instead of merely reported (add-vector-chunk-fidelity). Truncation policy
	// belongs to the CALLER: an audit-trail writer may prefer a degraded embedding
	// over a lost commit, while a retrieval-critical writer prefers to fail and
	// split. It defaults to false so today's silently-successful commits keep
	// succeeding — flipping the default would turn a fidelity fix into a behavior
	// break. Rejection fires on the model's OWN reported flag inside the
	// transaction (never on an estimated token count), so it aborts before any row
	// is durable and inherits the all-or-nothing guarantee.
	RejectOnTruncation bool
	// FormationKey, when set, records this commit under a formation key IN THIS
	// TRANSACTION, so the record exists if and only if the commit did. Populated
	// only by the in-process memory-formation path (add-memory-cognition); there is
	// no proto field for it, so no caller can set one. Nil for every other commit,
	// which then behaves exactly as it did before this field existed.
	FormationKey *FormationKeyWrite
	// FormationFinish, when set, marks a submitted formation FINISHED IN THIS
	// TRANSACTION (add-remote-mcp), so "the formation is finished" and "its memory
	// exists" are one fact, the same pairing FormationKey makes for the key record.
	// The commit is refused with ErrFormationFenced, writing nothing, when the
	// formation is no longer held by the attempt named here. Populated only by the
	// in-process formation runner; there is no proto field for it.
	FormationFinish *FormationFinishWrite
	// LogIfAbsent writes Log only when the slice holds no step with its StepId yet,
	// instead of failing the commit on the reused id (fix-reform-step-conflict). The
	// formation path derives its step id from the conversation, so forming the same
	// conversation again names a step an earlier formation already recorded; with
	// this set, the commit keeps that step (its text, offsets and timestamp
	// untouched) and writes the rest. Decided by a read inside this transaction, so
	// two formations racing on one conversation converge rather than conflict.
	// Like FormationKey, populated only by the in-process formation path; there is
	// no proto field for it, so a caller re-committing a step_id is still refused.
	LogIfAbsent bool
}

// CommitReceipt is the atomic-commit result: the single commit timestamp and the
// number of rows written per memory type.
type CommitReceipt struct {
	CommitTimestamp  time.Time
	ExecutionLogRows int64
	VectorRows       int64
	GraphNodeRows    int64
	GraphEdgeRows    int64
	// TruncatedChunkIDs names the chunks whose SERVER-GENERATED embedding the model
	// truncated: the commit succeeded, but the tail of each listed chunk's
	// RawContent is not represented in its stored vector and is therefore
	// unretrievable by semantic search. Empty means every generated chunk in this
	// commit was embedded in full.
	//
	// Ids, not a count or a bool: a caller needs to know WHICH chunk to split and
	// re-commit, which a count cannot tell it in a multi-chunk commit
	// (add-vector-chunk-fidelity, design decision 2). Never populated for a
	// caller-supplied embedding — the platform did not embed that content, so it
	// has nothing to report about it.
	TruncatedChunkIDs []string

	// Supersessions applied, counted as OPERATIONS rather than rows.
	//
	// Operations, because a supersession touches two rows asymmetrically (it
	// inserts the replacement and closes the prior one's window), so a row count
	// would have to pick a number meaning something different from what every other
	// counter here means. Kept out of GraphEdgeRows and VectorRows for the same
	// reason: those count what the write sections wrote, and a caller reading them
	// from before this section existed must not see them start including work it
	// never asked about.
	EdgeSupersessions  int64
	ChunkSupersessions int64
}

// SemanticQuery is the vector-search section: either a precomputed query
// Embedding (bring-your-own-vector) OR a QueryText that the store embeds
// server-side via ML.PREDICT (managed embedding, see embedding.go), plus a result
// cap. Exactly one of Embedding / QueryText is set (enforced by the service).
type SemanticQuery struct {
	Embedding []float32
	QueryText string
	Limit     int32
	// Filters narrow the candidate set by chunk metadata BEFORE ranking. All
	// filters must match (conjunctive). Because they are applied in the WHERE
	// rather than to an already-limited result set, the ranking is over the
	// survivors and `Limit` is satisfied from them — a filtered section returning
	// fewer than Limit means fewer chunks matched, never that a post-filter
	// discarded already-ranked candidates.
	Filters []MetadataFilter

	// Bi-temporal time travel (add-temporal-vectors), named and behaving exactly as
	// the graph section's equivalents. Zero AsOfValid means the default filter:
	// currently-held chunks only. A non-zero AsOfValid switches to valid-time
	// interval containment, so a superseded passage is ranked again for an instant
	// its window covered. A non-zero AsOfTx additionally constrains
	// transaction-time, and like the graph section it is IGNORED unless AsOfValid
	// is also set, since "as known at T" has no meaning without an instant to know
	// something at.
	//
	// Both are DISTINCT from the query-level read timestamp: they are predicates
	// over stored columns evaluated at the current snapshot, so they reach past the
	// database's version-retention window.
	AsOfValid time.Time
	AsOfTx    time.Time

	// Superseded selects the HISTORY arm: rank only chunks whose valid-time window
	// has been CLOSED and whose assertion is still open, which is exactly the set
	// SupersedeChunk creates and nothing else. A retraction (ExpiredAt set) is not
	// history and is never ranked here: it says the passage was never held, while a
	// supersession says it was held and then replaced.
	//
	// It exists because supersession leaves NO LINK between the retired passage and
	// its replacement, by design (see SupersedeChunk): the only thing marking a chunk
	// retired is its closed window, so "what did this workspace used to hold" is not
	// answerable from a default-arm result at any limit. Ranking is the ordinary
	// ranking over that population, so a caller asking for history gets the retired
	// passages most relevant to their query rather than an enumeration, which is what
	// separates this from the inspect listing.
	//
	// REFUSED together with AsOfValid (ErrSupersededWithAsOf). "What was held at T"
	// and "what has since been replaced" are different questions, and a result
	// satisfying either would be read as the other.
	//
	// Not reachable from the memory query RPC in this change: it has no proto
	// counterpart, and whether it becomes a caller-facing option is gated on the
	// measurement it was built for (add-superseded-memory-context, design D6).
	Superseded bool

	// Mode selects the retrieval channels (add-hybrid-retrieval). The zero value is
	// RetrievalVectorOnly, so every caller that predates hybrid retrieval, and every
	// request that leaves the field unset, gets exactly the behavior it got before.
	//
	// RetrievalHybrid requires QueryText, because the lexical channel matches WORDS
	// and a precomputed embedding does not carry any. A hybrid request without it is
	// refused (ErrHybridNeedsQueryText) rather than quietly served as vector-only,
	// which would return a plain result to a caller who asked for a better one.
	Mode RetrievalMode

	// Rerank runs the reranking stage over this section's candidate set
	// (add-retrieval-reranking). It composes with EITHER mode: the stage reorders
	// whatever the channels produced, and tying it to hybrid would tie its fate to
	// the lexical channel's measured contribution of nil.
	//
	// It changes what is RETRIEVED, not only what is returned: a reranked request
	// pulls rerankCandidateDepth candidates and returns the reranked top Limit, so a
	// chunk the plain ranking would have cut can be promoted into the result. That
	// is the entire point of the stage, and reranking only the caller's own Limit
	// would reorder the same chunks without changing which ones they see.
	//
	// Like Mode, it requires QueryText: a reranker scores content against a query,
	// and a precomputed embedding carries no words to score against
	// (ErrRerankNeedsQueryText). Where the stage cannot be served it is REFUSED
	// (ErrRerankUnavailable), never quietly skipped.
	Rerank bool
}

// LogQuerySpec is the execution-log recency section. Since is optional (zero =
// unbounded).
type LogQuerySpec struct {
	Limit int32
	Since time.Time
	// PageToken resumes a keyset walk of the INSPECT log listing. The query
	// section shares this type but never paginates — a memory query returns a
	// bounded slice of recent steps, not an enumerable listing — so it leaves this
	// empty (add-inspect-pagination).
	PageToken string
	// Filters narrow the steps by metadata BEFORE the recency bound selects
	// (add-uniform-metadata). All filters must match (conjunctive), with exactly the
	// grammar and operator semantics the semantic section uses.
	//
	// "Before" is the load-bearing word and it is what the statement enforces: the
	// predicate is in the WHERE, so Limit is satisfied from the matching steps. Ask
	// for the last 20 steps of one session and you get that session's last 20,
	// however many steps other sessions wrote on top of them. A post-filter would
	// return nothing at all in exactly that case, which is why this is spelled out
	// rather than left to the implementation.
	//
	// Set only on the QUERY section. The inspect listing is an enumeration for
	// debugging and takes no predicate, the same way it takes no query anchor.
	Filters []MetadataFilter
}

// MemoryQuery is the set of read sections evaluated at one snapshot. AsOf is
// optional (zero = latest strong read).
type MemoryQuery struct {
	Semantic *SemanticQuery
	Graph    *GraphQuery
	Log      *LogQuerySpec
	AsOf     time.Time
}

// SemanticMatch is one vector-search hit.
type SemanticMatch struct {
	// ScopeID is the memory scope the hit came from. Always populated, including
	// for a single-scope query, so attributing a recalled memory to its origin
	// never depends on how the query was shaped. Chunk ids are unique within a
	// scope and not across scopes, so this is what makes a fused ranking
	// attributable.
	ScopeID    string
	ChunkID    string
	RawContent string
	Distance   float64
	// Metadata is the chunk's stored metadata set, read in the same snapshot as the
	// hit. Nil when the chunk has none.
	Metadata map[string]string

	// Channels names which retrieval channel or channels found this chunk
	// (add-hybrid-retrieval), so a caller can tell whether it was recalled for what
	// it means, for the words it contains, or both. Always ChannelVector alone in the
	// default vector-only mode.
	Channels RetrievalChannel
	// LexicalScore is Spanner's whole-word relevance score, meaningful only when
	// Channels includes ChannelLexical and zero otherwise. It is reported for
	// interpretability and is NOT what fusion ranks on, fusion combines ranks, so
	// this score's absolute value is never compared against Distance.
	LexicalScore float64
	// FusedScore is the Reciprocal Rank Fusion score that produced this result's
	// position. Zero in vector-only mode, where the ranking is the cosine ordering
	// itself and there is nothing fused to report.
	FusedScore float64

	// RerankScore is the reranking model's relevance score for this chunk against
	// the query, set only when the request asked for reranking and zero otherwise.
	// Higher is more relevant, OPPOSITE to Distance, and on the reranker's own scale:
	// comparable neither to Distance nor to FusedScore.
	RerankScore float64
	// RerankTruncated reports that the reranker scored only a PREFIX of RawContent,
	// because the chunk exceeded the model's per-record token limit. It bounds what
	// the reranker saw and says nothing about what is stored or returned: the whole
	// chunk was indexed and the whole chunk is in RawContent.
	RerankTruncated bool

	// ValidAt is the chunk's valid-time start: when its content began to hold
	// (fix-date-blind-reconcile). INVALID means the chunk has none recorded, which
	// is a real state and not a defaulted one: every chunk written before
	// add-temporal-vectors has NULL here and none can be backfilled, so an invalid
	// value means "valid since the beginning of time" exactly as every temporal
	// predicate in this file already reads it.
	//
	// Selected by BOTH channels rather than only the vector one. A chunk found
	// lexically is the same chunk with the same validity, and reporting its start
	// only when the vector channel happened to find it would make the field's
	// meaning depend on the retrieval mode.
	ValidAt *time.Time

	// InvalidAt is the chunk's valid-time END: when its content stopped holding.
	// nil means the window is still open, which is every match the default arm
	// can return, so a caller reading it there correctly sees nothing.
	//
	// Reported in EVERY arm and by BOTH channels rather than only under Superseded,
	// for the reason ValidAt is: a field whose presence depended on the request shape
	// would make callers infer the query from the result. What it is FOR is the
	// superseded arm, where a match without it would say only that the passage is no
	// longer current and not when it stopped being so, and a question about an
	// earlier state turns on exactly that instant.
	InvalidAt *time.Time
}

// MemoryResult carries each requested section's result plus the single read
// timestamp all sections were evaluated at.
type MemoryResult struct {
	ReadTimestamp time.Time
	Semantic      []SemanticMatch
	Graph         []GraphRow
	Log           []LogStep
	// Admission is the scan budget's decision for the semantic section
	// (add-scope-volume-bounds), nil when the query carried no semantic section or
	// the counts could not be read while the budget was report-only. It is the
	// figure the decision was made on, for anything that records scanned rows.
	Admission *Admission
}

// --- Pure statement builders (unit-tested: clamped, fully bound) ---

// semanticQueryStmt builds the vector-search statement. Both the tenant and agent
// clamps and the query vector are bound parameters — the (EnterpriseId,
// AgentInstanceId) predicate is the only tenant boundary over the shared table.
// Exact COSINE_DISTANCE (KNN) is used by design: the agent clamp makes each query a
// small contiguous key-range scan, so it is fast and never truncates the ranked set
// — unlike an ANN index, which would post-filter the clamp over a global candidate
// set and under-return (see ddl.go). lim is the already-resolved result count
// (see queryClamp.limit) — the caller's request bounded by their tier's maximum.
// Metadata filters (add-vector-chunk-fidelity) are applied HERE, in the WHERE,
// before ORDER BY/LIMIT — that is what the spec requires and what preserves the
// guarantee above: the ranking runs over the survivors of the filter, so a short
// result means few matches, never a post-filter discarding ranked candidates.
//
// The whole filter list rides as ONE bound ARRAY<STRUCT<Key,Value,Op>> parameter,
// so this statement stays a FIXED string literal for any number of filters and any
// mix of operators. That is deliberate and is a deviation from the change's
// original design (decisions 6/7, which called for one EXISTS predicate per filter
// plus a tenancy-guard exemption like graphquery.go's): assembling N predicates
// would have forced the SQL to be built with fmt/concatenation, taking this
// statement out of the STATIC guard. Keeping it a literal means no new exemption,
// no duplicated copy of the semantic SQL for the filtered case, and no cap needed
// for correctness.
//
// The predicate reads: the number of supplied filters that have a matching
// metadata row equals the number supplied — i.e. ALL match. With no filters,
// UNNEST yields nothing, COUNT is 0, ARRAY_LENGTH is 0, so it reduces to 0 = 0 and
// AgentVectorMeta is never touched.
//
// The comparison itself is chosen per row by the bound Op token
// (add-metadata-filter-operators), so operators cost the statement nothing
// structurally: there is still ONE EXISTS subquery of ONE shape, and only the
// comparator inside it varies. Because `Key` is in AgentVectorMeta's primary key,
// that subquery is a point lookup for every operator — a range filter costs
// exactly what an equality filter costs, and no index is involved.
//
// THIS SECTION AND THE LOG SECTION SHARE THIS PREDICATE TEXT; THE GRAPH SECTION USES A
// FLAT JOIN INSTEAD, and that asymmetry is history rather than design — the graph's
// form is what the group-1 spike validated on live Spanner Graph, where GQL constrains
// what an element `WHERE` accepts. The two are equivalent (`Key` is in the metadata
// table's primary key, so an (item, key) pair has at most one row and a join cannot
// count a filter twice).
//
// Converting THIS form to the graph's was measured on live db0001 for the log section
// and made things worse, so do not try it here either without reading
// add-uniform-metadata's group 10 notes: it changes the inner plan to a hash join
// without removing the outer correlated apply, and pays a Bloom-filter build per row
// for the privilege.
//
// The OPERATOR CASE is character-identical across all three sections regardless of the
// shape around it. That is the part where drift would actually hurt.
//
// The CASE has NO `ELSE` arm on purpose. An operator whose token no arm matches
// yields NULL, so its filter matches nothing and the chunk is excluded. That fails
// CLOSED; an `ELSE m.Value = f.Value` would fail OPEN, silently answering a
// comparison the caller asked for with an equality they did not — the exact
// silent-downgrade the service layer refuses to do. TestMetadataOpTokensAreHandled
// keeps the arms and the Go tokens in step.
//
// The validity predicate (add-temporal-vectors) is emitted HERE, in the builder,
// immediately beside the tenant and agent clamp, never assembled from caller input,
// exactly as the graph traversal does it. That placement is the guarantee: "search
// including superseded chunks" is then impossible to express as an OMISSION, and
// the default stops being a caller's to forget. It is also what makes supersession
// REMOVE stale content from recall rather than merely annotate it: a superseded
// passage that stayed rankable would go on occupying the limited slots a caller
// injects into a prompt.
//
// Time travel switches that predicate by BOUND DATA rather than by assembling a
// second statement, the same way the pagination cursor does and for the same
// reason: the SQL stays one fixed literal, so it stays inside the static tenancy
// guard and there is no second copy of the semantic statement to keep in step.
// A NULL @asOfValid selects the default arm (currently held, both ends open); a
// value selects valid-time interval containment. @asOfTx is nested INSIDE that arm,
// so it is inert unless @asOfValid is set, matching the graph section exactly.
//
// @superseded selects a THIRD arm on the same principle (add-superseded-memory-context):
// window CLOSED, assertion still open, which is the set SupersedeChunk creates. It is
// last in the OR rather than first for a test's sake, and the test is load-bearing:
// TestLexicalCarriesEveryVectorPredicate lifts this predicate out of the vector
// statement by its opening text and requires it verbatim in the lexical one, so
// keeping "((@asOfValid IS NULL" as the opening keeps the two channels compared by
// the whole predicate rather than by a fragment of it. The other two arms carry an
// explicit NOT @superseded, so the three are mutually exclusive by construction and
// not merely by the caller-side refusal in QueryMemory.
//
// ExpiredAt IS NULL is repeated in the superseded arm deliberately. A RETRACTED chunk
// also has a closed window, and returning it here would answer "what did this
// workspace used to hold" with a passage the platform says was never held.
//
// Every ValidAt and AssertedAt test tolerates NULL as "since the beginning of
// time". That is not defensive coding: every chunk written before this change has
// NULL in both and none can be backfilled (see ddl.go), so an as-of search that
// required a value would hide the entire pre-change history from precisely the
// queries that exist to reach it. The two ENDS need no such tolerance, because NULL
// there already means "still open" in both arms.
func semanticQueryStmt(entID string, sc ScopeSet, embedding []float32, lim int64, filters []MetadataFilter, asOfValid, asOfTx time.Time, superseded bool) spanner.Statement {
	return spanner.Statement{
		SQL: `SELECT c.ChunkId, c.RawContent,
			COSINE_DISTANCE(c.Embedding, @q) AS distance, c.ValidAt, c.InvalidAt
			FROM AgentVectorContext AS c
			WHERE c.EnterpriseId = @entId AND c.AgentInstanceId = @agentId AND c.Embedding IS NOT NULL
			  AND ((@asOfValid IS NULL AND NOT @superseded AND c.InvalidAt IS NULL AND c.ExpiredAt IS NULL)
			       OR (@asOfValid IS NOT NULL AND NOT @superseded
			           AND (c.ValidAt IS NULL OR c.ValidAt <= @asOfValid)
			           AND (c.InvalidAt IS NULL OR c.InvalidAt > @asOfValid)
			           AND (@asOfTx IS NULL
			                OR ((c.AssertedAt IS NULL OR c.AssertedAt <= @asOfTx)
			                    AND (c.ExpiredAt IS NULL OR c.ExpiredAt > @asOfTx))))
			       OR (@superseded AND c.InvalidAt IS NOT NULL AND c.ExpiredAt IS NULL))
			  AND (SELECT COUNT(1) FROM UNNEST(@filters) AS f
			       WHERE EXISTS (SELECT 1 FROM AgentVectorMeta AS m
			                     WHERE m.EnterpriseId = @entId AND m.AgentInstanceId = @agentId
			                       AND m.ChunkId = c.ChunkId AND m.Key = f.Key
			                       AND CASE f.Op
			                             WHEN 'EQ'  THEN m.Value =  f.Value
			                             WHEN 'LT'  THEN m.Value <  f.Value
			                             WHEN 'LTE' THEN m.Value <= f.Value
			                             WHEN 'GT'  THEN m.Value >  f.Value
			                             WHEN 'GTE' THEN m.Value >= f.Value
			                           END)
			      ) = ARRAY_LENGTH(@filters)
			ORDER BY distance
			LIMIT @lim`,
		Params: map[string]any{
			"q": embedding, "entId": entID, "agentId": sc.clamp(), "lim": lim,
			"filters":    toFilterParams(filters),
			"asOfValid":  nullTime(asOfValid),
			"asOfTx":     asOfTxParam(asOfValid, asOfTx),
			"superseded": superseded,
		},
	}
}

// semanticQueryMultiStmt is the SET-VALUED form of semanticQueryStmt: the same
// search over several scopes at once, ranked GLOBALLY across their union rather
// than per scope, and selecting each hit's scope so the result can name where it
// came from.
//
// It is a SECOND FIXED LITERAL rather than a widening of the first, and that is
// forced by the tenancy guard: query text is never assembled, so a statement can
// carry only one clamp form, and the guard checks every mention of the scope column
// against exactly two permitted shapes. Keeping the single-scope literal untouched
// is also what keeps every existing request byte-identical, plan included.
//
// IT CARRIES NO METADATA FILTER, deliberately, and multi-scope callers supplying
// one are refused rather than served a wrong answer. The filter is an EXISTS over
// the interleaved metadata child, which has to correlate to the chunk's OWN scope:
// chunk ids are unique within a scope, not across them, so clamping the child to
// the same SET would let one scope's metadata row satisfy a filter for another
// scope's identically-named chunk. Correlating instead (`m.AgentInstanceId =
// c.AgentInstanceId`) is safe, because `c` is already clamped, but it is a THIRD
// clamp form, and the guard exists to make a third form impossible. Lifting this
// needs the spec's two-form rule revisited, which is a boundary decision rather
// than a query one.
func semanticQueryMultiStmt(entID string, sc ScopeSet, embedding []float32, lim int64, asOfValid, asOfTx time.Time, superseded bool) spanner.Statement {
	return spanner.Statement{
		SQL: `SELECT c.AgentInstanceId, c.ChunkId, c.RawContent,
			COSINE_DISTANCE(c.Embedding, @q) AS distance, c.ValidAt, c.InvalidAt
			FROM AgentVectorContext AS c
			WHERE c.EnterpriseId = @entId AND c.AgentInstanceId IN UNNEST(@agentId) AND c.Embedding IS NOT NULL
			  AND ((@asOfValid IS NULL AND NOT @superseded AND c.InvalidAt IS NULL AND c.ExpiredAt IS NULL)
			       OR (@asOfValid IS NOT NULL AND NOT @superseded
			           AND (c.ValidAt IS NULL OR c.ValidAt <= @asOfValid)
			           AND (c.InvalidAt IS NULL OR c.InvalidAt > @asOfValid)
			           AND (@asOfTx IS NULL
			                OR ((c.AssertedAt IS NULL OR c.AssertedAt <= @asOfTx)
			                    AND (c.ExpiredAt IS NULL OR c.ExpiredAt > @asOfTx))))
			       OR (@superseded AND c.InvalidAt IS NOT NULL AND c.ExpiredAt IS NULL))
			ORDER BY distance
			LIMIT @lim`,
		Params: map[string]any{
			"q": embedding, "entId": entID, "agentId": sc.clamp(), "lim": lim,
			"asOfValid":  nullTime(asOfValid),
			"asOfTx":     asOfTxParam(asOfValid, asOfTx),
			"superseded": superseded,
		},
	}
}

// lexicalQueryStmt builds the LEXICAL channel's statement (add-hybrid-retrieval):
// the same slice, the same predicates, ranked by whole-word relevance instead of
// vector distance.
//
// IT LIVES HERE, BESIDE semanticQueryStmt, AND NOT IN lexical.go. That file is
// exempt from the static tenancy guard because its adoption statements are
// enterprise-wide by design; this statement is per-scope caller-facing retrieval and
// must be inside the guard, which is what task 3.5 asks for. Reading the two
// channels' statements next to each other is also the only practical way to keep the
// predicate text character-identical between them, which is the requirement the whole
// capability turns on.
//
// EVERY PREDICATE THE VECTOR CHANNEL CARRIES IS CARRIED HERE, and the reason is
// adversarial rather than tidy. A superseded passage or a metadata-excluded chunk is
// frequently the BEST LITERAL MATCH, because it contains the exact term the caller
// typed. A lexical channel missing the validity predicate would therefore not merely
// leak retired content, it would preferentially surface it, the failure selects the
// worst possible rows. The clamp, the validity arm and the metadata predicate below
// are copied character-for-character from semanticQueryStmt; see its comment for why
// each is shaped the way it is, and treat any divergence as a defect in this one.
//
// Two things are here that the vector statement has no analogue for:
//
//   - `LexicalEnabled IS NOT NULL` is the search index's NULL FILTER, and it is
//     emitted BESIDE THE CLAMP rather than with the caller-facing filters because it
//     is part of what makes the statement legal. Omitting it does not degrade to a
//     scan: SEARCH fails outright with "no appropriate search index to use"
//     (confirmed on live db0001). It is not optional decoration, and it is not the
//     caller's to influence.
//   - SEARCH() selects the matching rows and SCORE() ranks them. Both name the same
//     hidden TOKENLIST column and the same bound query string, and SCORE requires
//     SEARCH in the same statement.
//
// THE SCORE VERSION IS LEFT UNSPECIFIED, per Google's guidance: the algorithm is
// versioned and improved over time. That drift is absorbed by rank fusion, which
// consumes the ORDER this score produces and never the score itself, which is also
// why pinning a version here would buy nothing and freeze us to an older scorer.
//
// `Embedding IS NOT NULL` is deliberately NOT carried across. It is a mechanical
// precondition of COSINE_DISTANCE rather than a constraint on which rows a caller
// may reach, and the column is NOT NULL in the schema anyway. A chunk reachable
// lexically but not by vector is a legitimate single-channel hit, which fusion is
// built to include.
func lexicalQueryStmt(entID string, sc ScopeSet, query string, lim int64, filters []MetadataFilter, asOfValid, asOfTx time.Time, superseded bool) spanner.Statement {
	return spanner.Statement{
		SQL: `SELECT c.ChunkId, c.RawContent,
			SCORE(c.LexicalTokens, @q) AS score, c.ValidAt, c.InvalidAt
			FROM AgentVectorContext AS c
			WHERE c.EnterpriseId = @entId AND c.AgentInstanceId = @agentId
			  AND c.LexicalEnabled IS NOT NULL
			  AND SEARCH(c.LexicalTokens, @q)
			  AND ((@asOfValid IS NULL AND NOT @superseded AND c.InvalidAt IS NULL AND c.ExpiredAt IS NULL)
			       OR (@asOfValid IS NOT NULL AND NOT @superseded
			           AND (c.ValidAt IS NULL OR c.ValidAt <= @asOfValid)
			           AND (c.InvalidAt IS NULL OR c.InvalidAt > @asOfValid)
			           AND (@asOfTx IS NULL
			                OR ((c.AssertedAt IS NULL OR c.AssertedAt <= @asOfTx)
			                    AND (c.ExpiredAt IS NULL OR c.ExpiredAt > @asOfTx))))
			       OR (@superseded AND c.InvalidAt IS NOT NULL AND c.ExpiredAt IS NULL))
			  AND (SELECT COUNT(1) FROM UNNEST(@filters) AS f
			       WHERE EXISTS (SELECT 1 FROM AgentVectorMeta AS m
			                     WHERE m.EnterpriseId = @entId AND m.AgentInstanceId = @agentId
			                       AND m.ChunkId = c.ChunkId AND m.Key = f.Key
			                       AND CASE f.Op
			                             WHEN 'EQ'  THEN m.Value =  f.Value
			                             WHEN 'LT'  THEN m.Value <  f.Value
			                             WHEN 'LTE' THEN m.Value <= f.Value
			                             WHEN 'GT'  THEN m.Value >  f.Value
			                             WHEN 'GTE' THEN m.Value >= f.Value
			                           END)
			      ) = ARRAY_LENGTH(@filters)
			ORDER BY score DESC
			LIMIT @lim`,
		Params: map[string]any{
			"q": query, "entId": entID, "agentId": sc.clamp(), "lim": lim,
			"filters":    toFilterParams(filters),
			"asOfValid":  nullTime(asOfValid),
			"asOfTx":     asOfTxParam(asOfValid, asOfTx),
			"superseded": superseded,
		},
	}
}

// lexicalQueryMultiStmt is the SET-VALUED form of lexicalQueryStmt, standing to it
// exactly as semanticQueryMultiStmt stands to semanticQueryStmt: a second fixed
// literal, because query text is never assembled and a statement can therefore carry
// only one clamp form.
//
// ONE STATEMENT COVERS SEVERAL SCOPES, which the design originally assumed was
// impossible. A partitioned search index does not require an EQUALITY on the
// partition column; Spanner's own diagnostic states the rule as an "equality, IN or
// ARRAY_INCLUDES[_ANY] condition for partition column", so the bound array the vector
// channel already emits satisfies it (verified on live db0001, 2026-08-14, returning
// rows from two partitions). The lexical channel therefore takes the same clamp
// shape as the vector one, and fusion is across CHANNELS only, never across a set of
// per-scope statement results.
//
// IT CARRIES NO METADATA FILTER, for the reason semanticQueryMultiStmt gives at
// length: the filter is an EXISTS over the interleaved metadata child, chunk ids are
// unique within a scope rather than across them, and correlating the child to the
// chunk's own scope would be a THIRD clamp form. Multi-scope callers supplying a
// filter are refused rather than served a wrong answer, identically on both channels.
func lexicalQueryMultiStmt(entID string, sc ScopeSet, query string, lim int64, asOfValid, asOfTx time.Time, superseded bool) spanner.Statement {
	return spanner.Statement{
		SQL: `SELECT c.AgentInstanceId, c.ChunkId, c.RawContent,
			SCORE(c.LexicalTokens, @q) AS score, c.ValidAt, c.InvalidAt
			FROM AgentVectorContext AS c
			WHERE c.EnterpriseId = @entId AND c.AgentInstanceId IN UNNEST(@agentId)
			  AND c.LexicalEnabled IS NOT NULL
			  AND SEARCH(c.LexicalTokens, @q)
			  AND ((@asOfValid IS NULL AND NOT @superseded AND c.InvalidAt IS NULL AND c.ExpiredAt IS NULL)
			       OR (@asOfValid IS NOT NULL AND NOT @superseded
			           AND (c.ValidAt IS NULL OR c.ValidAt <= @asOfValid)
			           AND (c.InvalidAt IS NULL OR c.InvalidAt > @asOfValid)
			           AND (@asOfTx IS NULL
			                OR ((c.AssertedAt IS NULL OR c.AssertedAt <= @asOfTx)
			                    AND (c.ExpiredAt IS NULL OR c.ExpiredAt > @asOfTx))))
			       OR (@superseded AND c.InvalidAt IS NOT NULL AND c.ExpiredAt IS NULL))
			ORDER BY score DESC
			LIMIT @lim`,
		Params: map[string]any{
			"q": query, "entId": entID, "agentId": sc.clamp(), "lim": lim,
			"asOfValid":  nullTime(asOfValid),
			"asOfTx":     asOfTxParam(asOfValid, asOfTx),
			"superseded": superseded,
		},
	}
}

// logQueryMultiStmt is the set-valued form of logQueryStmt, selecting each step's
// scope alongside it. The recency ordering is global across the union, matching the
// semantic section: a caller asking for the last N steps across an agent and a
// subject means the last N, not N from each.
func logQueryMultiStmt(entID string, sc ScopeSet, lim int64, since time.Time, cur *pageCursor) spanner.Statement {
	hasCur, afterTs, afterID := cursorArgs(cur)
	var nt spanner.NullTime
	if !since.IsZero() {
		nt = spanner.NullTime{Time: since, Valid: true}
	}
	return spanner.Statement{
		SQL: `SELECT AgentInstanceId, StepId, ThoughtProcess, ToolUsed, ToolInput, ToolOutput, Timestamp
			FROM AgentExecutionLogs
			WHERE EnterpriseId = @entId AND AgentInstanceId IN UNNEST(@agentId)
			  AND (@since IS NULL OR Timestamp >= @since)
			  AND (NOT @hasCursor
			       OR Timestamp < @afterTs
			       OR (Timestamp = @afterTs AND StepId > @afterId))
			ORDER BY Timestamp DESC, StepId
			LIMIT @lim`,
		Params: map[string]any{
			"entId": entID, "agentId": sc.clamp(), "since": nt, "lim": lim,
			"hasCursor": hasCur, "afterTs": afterTs, "afterId": afterID,
		},
	}
}

// nullTime binds an optional instant: a zero time is NULL, which is what selects
// the default arm of the validity predicate.
func nullTime(t time.Time) spanner.NullTime {
	if t.IsZero() {
		return spanner.NullTime{}
	}
	return spanner.NullTime{Time: t, Valid: true}
}

func nullTimePtr(t *time.Time) spanner.NullTime {
	if t == nil {
		return spanner.NullTime{}
	}
	return spanner.NullTime{Time: *t, Valid: true}
}

func timePtrFromNull(nt spanner.NullTime) *time.Time {
	if !nt.Valid {
		return nil
	}
	t := nt.Time
	return &t
}

func nullJSONMap(m map[string]any) spanner.NullJSON {
	if m == nil {
		return spanner.NullJSON{}
	}
	return spanner.NullJSON{Value: m, Valid: true}
}

func mapFromNullJSON(nj spanner.NullJSON) map[string]any {
	if !nj.Valid || nj.Value == nil {
		return nil
	}
	m, ok := nj.Value.(map[string]any)
	if !ok {
		return nil
	}
	return m
}

func boolPtrFromNull(nb spanner.NullBool) *bool {
	if !nb.Valid {
		return nil
	}
	b := nb.Bool
	return &b
}

func int64PtrFromNull(ni spanner.NullInt64) *int64 {
	if !ni.Valid {
		return nil
	}
	n := ni.Int64
	return &n
}

// asOfTxParam enforces "transaction-time is only meaningful alongside valid-time"
// at the BINDING rather than in the SQL, so the statement cannot be handed an
// asOfTx that its own predicate would ignore. The graph section resolves the same
// rule the same way (useAsOfTx := useAsOf && ...). Without this, an asOfTx supplied
// alone would silently do nothing, and the two sections would differ in whether
// that was expressible.
func asOfTxParam(asOfValid, asOfTx time.Time) spanner.NullTime {
	if asOfValid.IsZero() {
		return spanner.NullTime{}
	}
	return nullTime(asOfTx)
}

// chunkMetadataStmt reads the metadata of a specific set of chunks, clamped to the
// slice. Batched over the chunk ids that a read actually returned, so metadata
// costs one extra statement per section rather than one per chunk, and it runs in
// the SAME transaction/snapshot as the section that produced those ids.
func chunkMetadataStmt(entID string, sc ScopeSet, chunkIDs []string) spanner.Statement {
	return spanner.Statement{
		SQL: `SELECT ChunkId, Key, Value
			FROM AgentVectorMeta
			WHERE EnterpriseId = @entId AND AgentInstanceId = @agentId
			  AND ChunkId IN UNNEST(@chunkIds)`,
		Params: map[string]any{"entId": entID, "agentId": sc.clamp(), "chunkIds": chunkIDs},
	}
}

// nodeMetadataStmt / edgeMetadataStmt / stepMetadataStmt are chunkMetadataStmt for
// the other three item kinds (add-uniform-metadata), batched and clamped the same
// way and serving both jobs the chunk one serves: the in-transaction read of a
// item's EXISTING keys (so a replacing write can delete exactly what the caller
// dropped) and the read-side attach of metadata to items a section returned.
//
// FOUR FIXED LITERALS RATHER THAN ONE BUILDER. The table and id column differ per
// kind, and a builder would have to assemble them into the SQL — which takes the
// statement out of the static tenancy guard's literal scan and buys nothing, since
// the four texts are known at compile time. The same reasoning kept
// semanticQueryStmt and semanticQueryMultiStmt as two literals.
func nodeMetadataStmt(entID string, sc ScopeSet, nodeIDs []string) spanner.Statement {
	return spanner.Statement{
		SQL: `SELECT NodeId, Key, Value
			FROM GraphNodeMeta
			WHERE EnterpriseId = @entId AND AgentInstanceId = @agentId
			  AND NodeId IN UNNEST(@itemIds)`,
		Params: map[string]any{"entId": entID, "agentId": sc.clamp(), "itemIds": nodeIDs},
	}
}

func edgeMetadataStmt(entID string, sc ScopeSet, edgeIDs []string) spanner.Statement {
	return spanner.Statement{
		SQL: `SELECT EdgeId, Key, Value
			FROM GraphEdgeMeta
			WHERE EnterpriseId = @entId AND AgentInstanceId = @agentId
			  AND EdgeId IN UNNEST(@itemIds)`,
		Params: map[string]any{"entId": entID, "agentId": sc.clamp(), "itemIds": edgeIDs},
	}
}

func stepMetadataStmt(entID string, sc ScopeSet, stepIDs []string) spanner.Statement {
	return spanner.Statement{
		SQL: `SELECT StepId, Key, Value
			FROM AgentExecutionLogMeta
			WHERE EnterpriseId = @entId AND AgentInstanceId = @agentId
			  AND StepId IN UNNEST(@itemIds)`,
		Params: map[string]any{"entId": entID, "agentId": sc.clamp(), "itemIds": stepIDs},
	}
}

// nodeMetadataMultiStmt / edgeMetadataMultiStmt / stepMetadataMultiStmt are the
// set-valued forms, each selecting the row's owning scope for the same reason
// chunkMetadataMultiStmt does: item ids are unique within a scope and not across
// them, so a multi-scope read could not otherwise say whose metadata it read.
//
// These serve READ-BACK only. A multi-scope metadata FILTER is refused (see
// ErrMultiScopeFilters), and the difference is that a filter has to correlate the
// child to its item's own scope inside one predicate, whereas a read-back pairs them
// in Go on the (scope, id) key these statements return.
func nodeMetadataMultiStmt(entID string, sc ScopeSet, nodeIDs []string) spanner.Statement {
	return spanner.Statement{
		SQL: `SELECT AgentInstanceId, NodeId, Key, Value
			FROM GraphNodeMeta
			WHERE EnterpriseId = @entId AND AgentInstanceId IN UNNEST(@agentId)
			  AND NodeId IN UNNEST(@itemIds)`,
		Params: map[string]any{"entId": entID, "agentId": sc.clamp(), "itemIds": nodeIDs},
	}
}

func edgeMetadataMultiStmt(entID string, sc ScopeSet, edgeIDs []string) spanner.Statement {
	return spanner.Statement{
		SQL: `SELECT AgentInstanceId, EdgeId, Key, Value
			FROM GraphEdgeMeta
			WHERE EnterpriseId = @entId AND AgentInstanceId IN UNNEST(@agentId)
			  AND EdgeId IN UNNEST(@itemIds)`,
		Params: map[string]any{"entId": entID, "agentId": sc.clamp(), "itemIds": edgeIDs},
	}
}

func stepMetadataMultiStmt(entID string, sc ScopeSet, stepIDs []string) spanner.Statement {
	return spanner.Statement{
		SQL: `SELECT AgentInstanceId, StepId, Key, Value
			FROM AgentExecutionLogMeta
			WHERE EnterpriseId = @entId AND AgentInstanceId IN UNNEST(@agentId)
			  AND StepId IN UNNEST(@itemIds)`,
		Params: map[string]any{"entId": entID, "agentId": sc.clamp(), "itemIds": stepIDs},
	}
}

// metadataMutations emits the mutations that make ONE item's stored metadata set
// exactly `want`, given the keys it already carries.
//
// This is the replace-not-merge semantic, and it is expressed as a DIFF rather than
// as a range delete followed by re-inserts: Spanner does not define the outcome of
// a range delete and an insert into that same range within one commit, so the diff
// is the unambiguous form. It came from the chunk path and is shared verbatim by
// every kind, which is what keeps "metadata is replaced with its item" one rule
// rather than four implementations of one sentence.
//
// existing is nil for an append-only kind (a log step), where there is nothing to
// diff against because there is no second write.
func metadataMutations(table, idCol, entID, scopeID, itemID string, existing []string, want map[string]string) []*spanner.Mutation {
	var muts []*spanner.Mutation
	for _, oldKey := range existing {
		if _, keep := want[oldKey]; !keep {
			muts = append(muts, spanner.Delete(table, spanner.Key{entID, scopeID, itemID, oldKey}))
		}
	}
	cols := []string{"EnterpriseId", "AgentInstanceId", idCol, "Key", "Value"}
	for k, val := range want {
		muts = append(muts, spanner.InsertOrUpdate(table, cols, []any{entID, scopeID, itemID, k, val}))
	}
	return muts
}

// edgeAssertionStartStmt reads the EXISTING transaction-time start of a commit's
// edges, so an edge that is already there keeps the assertion start it was given
// when it was first created (fix-edge-assertion-start). Batched over the commit's
// edge ids, so a commit pays one statement no matter how many edges it carries,
// and none at all when it carries no edges.
//
// It runs inside the COMMIT's read-write transaction, which is also what makes a
// concurrent first commit of the same id safe: the read locks the keys it read,
// so a racing transaction aborts, retries, sees the winner's row on its second
// attempt, and preserves that row's value instead of assigning a second one.
func edgeAssertionStartStmt(entID string, sc ScopeSet, edgeIDs []string) spanner.Statement {
	return spanner.Statement{
		SQL: `SELECT EdgeId, CreatedAt
			FROM GraphEdges
			WHERE EnterpriseId = @entId AND AgentInstanceId = @agentId
			  AND EdgeId IN UNNEST(@edgeIds)`,
		Params: map[string]any{"entId": entID, "agentId": sc.clamp(), "edgeIds": edgeIDs},
	}
}

// nodeClassStmt reads the EXISTING entity class of the nodes a commit is about to
// classify, so a node that already carries one keeps it (add-memory-ontology).
// The node half of edgeAssertionStartStmt, and the same shape for the same
// reasons: batched over the ids, one statement no matter how many nodes, and
// issued inside the COMMIT's own read-write transaction so a racing first commit
// of the same id aborts on the lock this read took, retries, and preserves the
// winner's class rather than replacing it.
//
// It is batched over ONLY the nodes whose commit actually supplies a class, not
// over every node in the commit. That is what makes the no-vocabulary path pay
// nothing: a commit carrying no class issues this statement zero times, exactly as
// it did before classes existed (design D6, D7).
func nodeClassStmt(entID string, sc ScopeSet, nodeIDs []string) spanner.Statement {
	return spanner.Statement{
		SQL: `SELECT NodeId, NodeType
			FROM GraphNodes
			WHERE EnterpriseId = @entId AND AgentInstanceId = @agentId
			  AND NodeId IN UNNEST(@nodeIds)`,
		Params: map[string]any{"entId": entID, "agentId": sc.clamp(), "nodeIds": nodeIDs},
	}
}

// chunkAssertionStartStmt reads the EXISTING transaction-time start of a commit's
// chunks, so a chunk that is already there keeps the assertion start it was given
// when it was first created (add-temporal-vectors). The chunk half of
// edgeAssertionStartStmt above, and it is the same shape for the same reasons:
// batched over the commit's chunk ids so a commit pays one statement no matter how
// many chunks it carries, none at all when it carries none, and issued inside the
// COMMIT's own read-write transaction so a concurrent first commit of the same id
// aborts and retries rather than assigning a second start.
//
// It covers BOTH write paths. The bring-your-own-vector mutation consumes the
// result directly; the managed-embedding path cannot (its write is DML that seeds a
// timestamp inside a SELECT) and instead uses the absence of an id here to decide
// which rows assertedAtStampStmt may stamp.
func chunkAssertionStartStmt(entID string, sc ScopeSet, chunkIDs []string) spanner.Statement {
	return spanner.Statement{
		SQL: `SELECT ChunkId, AssertedAt
			FROM AgentVectorContext
			WHERE EnterpriseId = @entId AND AgentInstanceId = @agentId
			  AND ChunkId IN UNNEST(@chunkIds)`,
		Params: map[string]any{"entId": entID, "agentId": sc.clamp(), "chunkIds": chunkIDs},
	}
}

// assertedAtStampStmt sets AssertedAt to the real commit timestamp for the chunks
// the managed-embedding upsert CREATED in this transaction (add-temporal-vectors).
//
// It is the AssertedAt counterpart of createdAtStampStmt below and exists for the
// same reason (PENDING_COMMIT_TIMESTAMP() may not appear inside the SELECT that
// upsert is built from), but with one critical difference: it is passed only the
// ids that did NOT already exist, per chunkAssertionStartStmt. createdAtStampStmt
// may re-stamp freely because CreatedAt is a last-written value; this one may not,
// because AssertedAt is assign-once and re-stamping it on an idempotent re-commit
// is precisely the defect this change exists to avoid. An existing row is left
// untouched rather than written back with its own value, so there is no window in
// which the timeline could move.
func assertedAtStampStmt(entID string, sc ScopeSet, chunkIDs []string) spanner.Statement {
	return spanner.Statement{
		SQL: `UPDATE AgentVectorContext
			SET AssertedAt = PENDING_COMMIT_TIMESTAMP()
			WHERE EnterpriseId = @entId AND AgentInstanceId = @agentId
			  AND ChunkId IN UNNEST(@chunkIds)`,
		Params: map[string]any{"entId": entID, "agentId": sc.clamp(), "chunkIds": chunkIDs},
	}
}

// chunkValidityStmt sets one chunk's caller-supplied valid-time window
// (add-temporal-vectors). It exists for the managed-embedding path, whose write is
// a DML upsert that cannot name these columns conditionally the way a keyed
// mutation can.
//
// Both bounds bind as parameters and both are always written, so a caller that
// supplies only one end explicitly clears the other. That is the correct reading of
// a supplied window: it is the window, not a patch to the window.
func chunkValidityStmt(entID string, sc ScopeSet, chunkID string, validAt, invalidAt spanner.NullTime) spanner.Statement {
	return spanner.Statement{
		SQL: `UPDATE AgentVectorContext
			SET ValidAt = @validAt, InvalidAt = @invalidAt
			WHERE EnterpriseId = @entId AND AgentInstanceId = @agentId
			  AND ChunkId = @chunkId`,
		Params: map[string]any{
			"entId": entID, "agentId": sc.clamp(), "chunkId": chunkID,
			"validAt": validAt, "invalidAt": invalidAt,
		},
	}
}

// edgeTimestampsStmt reads an edge's two transaction-side timestamps plus the one
// mutable field a verifier can compare, for EdgeAssertions below. Kept separate
// from edgeAssertionStartStmt so the commit hot path reads one column and not
// three.
func edgeTimestampsStmt(entID string, sc ScopeSet, edgeIDs []string) spanner.Statement {
	return spanner.Statement{
		SQL: `SELECT EdgeId, CreatedAt, UpdatedAt, RelationshipType
			FROM GraphEdges
			WHERE EnterpriseId = @entId AND AgentInstanceId = @agentId
			  AND EdgeId IN UNNEST(@edgeIds)`,
		Params: map[string]any{"entId": entID, "agentId": sc.clamp(), "edgeIds": edgeIDs},
	}
}

// logStepsByIDStmt reads a set of execution-log steps by identifier, clamped to one
// scope (add-formation-source-reference).
//
// IT IS A LOOKUP, NOT A LISTING, and that is why it is here rather than being a
// shape of logQueryStmt. The log section is a RECENCY query: it orders by timestamp,
// takes a limit, and pages with a keyset cursor, all of which are the wrong
// apparatus for "give me these three steps". Ordering and limiting a lookup by id
// would be arithmetic nobody asked for, and the limit could silently drop a step the
// caller named.
//
// Its column list matches the single-scope arm of logQueryStmt so readLog decodes
// both, which is what keeps one decode for one row shape.
func logStepsByIDStmt(entID string, sc ScopeSet, stepIDs []string) spanner.Statement {
	return spanner.Statement{
		SQL: `SELECT StepId, ThoughtProcess, ToolUsed, ToolInput, ToolOutput, Timestamp
			FROM AgentExecutionLogs
			WHERE EnterpriseId = @entId AND AgentInstanceId = @agentId
			  AND StepId IN UNNEST(@stepIds)`,
		Params: map[string]any{"entId": entID, "agentId": sc.clamp(), "stepIds": stepIDs},
	}
}

// createdAtStampStmt re-stamps CreatedAt to the real commit timestamp for the
// chunks written by the managed-embedding upsert in this transaction
// (add-vector-chunk-fidelity). It exists because that upsert had to become an
// INSERT..SELECT to read the model's statistics from a single ML.PREDICT
// invocation, and PENDING_COMMIT_TIMESTAMP() may not appear inside a SELECT (see
// embedding.go) — so the insert seeds CURRENT_TIMESTAMP() and this makes it exact.
//
// It is BATCHED over every generated chunk in the commit (ChunkId IN UNNEST) rather
// than issued per chunk, so a commit pays two extra statements in total, not two
// per chunk. Unlike the upsert it is a plain string literal with both clamps in the
// WHERE, so it is covered by the STATIC tenancy guard rather than embedding.go's
// exemption — which is why it lives here and not there.
func createdAtStampStmt(entID string, sc ScopeSet, chunkIDs []string) spanner.Statement {
	return spanner.Statement{
		SQL: `UPDATE AgentVectorContext
			SET CreatedAt = PENDING_COMMIT_TIMESTAMP()
			WHERE EnterpriseId = @entId AND AgentInstanceId = @agentId
			  AND ChunkId IN UNNEST(@chunkIds)`,
		Params: map[string]any{"entId": entID, "agentId": sc.clamp(), "chunkIds": chunkIDs},
	}
}

// truncatedChunksStmt reads back WHICH of this commit's generated chunks the
// embedding model truncated (add-vector-chunk-fidelity). DML writes are visible to
// later statements in the same read-write transaction, so this observes the rows
// the upsert just wrote — before the commit is durable, which is what lets
// RejectOnTruncation abort it.
//
// Selecting only the truncated ids (Truncated = TRUE) keeps the result proportional
// to the problem: the common case returns zero rows. Batched over the commit's
// chunk ids for the same reason as createdAtStampStmt, and likewise a plain literal
// with both clamps bound so the static guard covers it.
func truncatedChunksStmt(entID string, sc ScopeSet, chunkIDs []string) spanner.Statement {
	return spanner.Statement{
		SQL: `SELECT ChunkId
			FROM AgentVectorContext
			WHERE EnterpriseId = @entId AND AgentInstanceId = @agentId
			  AND ChunkId IN UNNEST(@chunkIds) AND Truncated = TRUE
			ORDER BY ChunkId`,
		Params: map[string]any{"entId": entID, "agentId": sc.clamp(), "chunkIds": chunkIDs},
	}
}

// logQueryStmt builds the execution-log recency statement, clamped to the slice
// and ordered newest-first. since is bound as a nullable bound; lim is the
// already-resolved result count (see queryClamp.limit). cur is the keyset position
// for a paginated inspect walk, and is nil on the query section, which returns a
// single bounded page of recent steps rather than an enumerable listing.
//
// `StepId` was ADDED to the ORDER BY by add-inspect-pagination. Ordering by
// `Timestamp DESC` alone left steps sharing a timestamp in an arbitrary relative
// order, which a keyset walk cannot survive — it could skip a tied row or return
// one twice. StepId is the last component of the table's primary key, so the pair
// is unique within the slice and the order is total. This tightens the query
// section too: its ties were previously arbitrary and are now stable.
//
// METADATA FILTERS (add-uniform-metadata) are the first predicate this path has
// ever carried, and they sit in the WHERE — BEFORE the ORDER BY and the LIMIT.
// That placement is the whole requirement, not an implementation detail. The
// natural wrong implementation is "take the most recent N, then filter", which
// returns nothing at all whenever another session has been busier than the one
// asked about: the last N steps belong to that other session, and every one of them
// is discarded. Here the recency bound is satisfied FROM the matching steps, so
// asking for the last 20 steps of session s-991 returns 20 steps of s-991 whenever
// that many exist, however much noise sits on top of them.
//
// The predicate is character-for-character the one semanticQueryStmt uses, over the
// same bound ARRAY<STRUCT<Key,Value,Op>> and against this kind's own interleaved
// child. That is deliberate: identical text is the cheapest possible proof that the
// two sections cannot drift into different operator semantics, and it keeps this
// statement a FIXED literal for any number of filters and any mix of operators, so
// it stays inside the static tenancy guard with no exemption.
//
// With no filters, UNNEST yields nothing, COUNT is 0, ARRAY_LENGTH is 0, and it
// reduces to 0 = 0 — AgentExecutionLogMeta is never touched and the plan is the one
// this statement has always had.
//
// THE FLAT-JOIN FORM WAS TRIED HERE AND REVERTED — measured on live db0001, do not
// retry it without reading add-uniform-metadata's group 10 notes first.
//
// The reasoning was sound and the outcome was not. Spanner plans this nested-EXISTS
// form's inner side as a batched semi-apply and plans the graph section's flat join
// as a hash join, so rewriting this one to match looked like it would decorrelate the
// per-step evaluation. It did change the inner plan to a hash join, exactly as
// predicted — and changed nothing that mattered: the OUTER `Cross Apply` driving from
// AgentExecutionLogs survived, because `m.StepId = AgentExecutionLogs.StepId` is still
// a correlation and no rewriting of the inner side removes it. The subquery still runs
// once per step; it merely got a more expensive per-invocation shape, building a Bloom
// filter per parent row. Measured cost went the wrong way, including on the UNFILTERED
// read (20ms to 52ms), which is the path every existing caller takes.
//
// What that leaves: the O(slice) evaluation is a property of the CORRELATION, not of
// the subquery's shape. Removing it means an uncorrelated semi-join the optimizer can
// drive from the child, which is a different statement and a design decision, not a
// tuning knob.
//
// The outer statement is deliberately left UNALIASED and every line of it is
// unchanged: the correlation qualifies the outer table by name
// (`AgentExecutionLogs.StepId`) rather than introducing an alias that would have
// rewritten the clamp, the recency bound, the cursor predicate, and the ORDER BY
// for no behavioral gain. The only new text is the predicate itself.
func logQueryStmt(entID string, sc ScopeSet, lim int64, since time.Time, filters []MetadataFilter, cur *pageCursor) spanner.Statement {
	hasCur, afterTs, afterID := cursorArgs(cur)
	var nt spanner.NullTime
	if !since.IsZero() {
		nt = spanner.NullTime{Time: since, Valid: true}
	}
	return spanner.Statement{
		SQL: `SELECT StepId, ThoughtProcess, ToolUsed, ToolInput, ToolOutput, Timestamp
			FROM AgentExecutionLogs
			WHERE EnterpriseId = @entId AND AgentInstanceId = @agentId
			  AND (@since IS NULL OR Timestamp >= @since)
			  AND (NOT @hasCursor
			       OR Timestamp < @afterTs
			       OR (Timestamp = @afterTs AND StepId > @afterId))
			  AND (SELECT COUNT(1) FROM UNNEST(@filters) AS f
			       WHERE EXISTS (SELECT 1 FROM AgentExecutionLogMeta AS m
			                     WHERE m.EnterpriseId = @entId AND m.AgentInstanceId = @agentId
			                       AND m.StepId = AgentExecutionLogs.StepId AND m.Key = f.Key
			                       AND CASE f.Op
			                             WHEN 'EQ'  THEN m.Value =  f.Value
			                             WHEN 'LT'  THEN m.Value <  f.Value
			                             WHEN 'LTE' THEN m.Value <= f.Value
			                             WHEN 'GT'  THEN m.Value >  f.Value
			                             WHEN 'GTE' THEN m.Value >= f.Value
			                           END)
			      ) = ARRAY_LENGTH(@filters)
			ORDER BY Timestamp DESC, StepId
			LIMIT @lim`,
		Params: map[string]any{
			"entId": entID, "agentId": sc.clamp(), "since": nt, "lim": lim,
			"filters":   toFilterParams(filters),
			"hasCursor": hasCur, "afterTs": afterTs, "afterId": afterID,
		},
	}
}

// validateSupersessions checks everything about a commit's supersession section
// that can be known WITHOUT touching Spanner, so a malformed request fails before
// a transaction is opened rather than inside one.
//
// It is the single place these rules live: the standalone Supersede* wrappers
// reach it by building a commit, so they cannot drift from it.
func validateSupersessions(c *MemoryCommit) error {
	for _, es := range c.EdgeSupersessions {
		if es.NewEdge.ValidAt == nil {
			return fmt.Errorf("%w: new_edge.valid_at (the supersession boundary) is required", ErrInvalidSupersede)
		}
		if es.PriorEdgeID == "" {
			return fmt.Errorf("%w: prior_edge_id is required", ErrInvalidSupersede)
		}
		if es.NewEdge.EdgeID == "" || es.NewEdge.EdgeID == es.PriorEdgeID {
			return fmt.Errorf("%w: new_edge.edge_id must be set and differ from prior_edge_id", ErrInvalidSupersede)
		}
	}
	for _, cs := range c.ChunkSupersessions {
		if cs.NewChunk.ValidAt == nil {
			return fmt.Errorf("%w: new_chunk.valid_at (the supersession boundary) is required", ErrInvalidSupersede)
		}
		if cs.PriorChunkID == "" {
			return fmt.Errorf("%w: prior_chunk_id is required", ErrInvalidSupersede)
		}
		if cs.NewChunk.ChunkID == "" || cs.NewChunk.ChunkID == cs.PriorChunkID {
			return fmt.Errorf("%w: new_chunk.chunk_id must be set and differ from prior_chunk_id", ErrInvalidSupersede)
		}
	}
	// Cross-section conflicts. An id touched by a write section AND by the
	// supersession section (as either end of it) is ambiguous, so it is refused.
	// Both ends count: naming the prior id in `vectors` would upsert the very row
	// the supersession is closing, and naming the replacement id there would
	// pre-create the row the supersession must insert.
	edges := make(map[string]struct{}, len(c.Edges))
	for _, e := range c.Edges {
		edges[e.EdgeID] = struct{}{}
	}
	for _, es := range c.EdgeSupersessions {
		if _, dup := edges[es.PriorEdgeID]; dup {
			return fmt.Errorf("%w: edge %q", ErrSupersedeIDConflict, es.PriorEdgeID)
		}
		if _, dup := edges[es.NewEdge.EdgeID]; dup {
			return fmt.Errorf("%w: edge %q", ErrSupersedeIDConflict, es.NewEdge.EdgeID)
		}
	}
	chunks := make(map[string]struct{}, len(c.Vectors))
	for _, v := range c.Vectors {
		chunks[v.ChunkID] = struct{}{}
	}
	for _, cs := range c.ChunkSupersessions {
		if _, dup := chunks[cs.PriorChunkID]; dup {
			return fmt.Errorf("%w: chunk %q", ErrSupersedeIDConflict, cs.PriorChunkID)
		}
		if _, dup := chunks[cs.NewChunk.ChunkID]; dup {
			return fmt.Errorf("%w: chunk %q", ErrSupersedeIDConflict, cs.NewChunk.ChunkID)
		}
	}
	// Two supersessions in one commit must not collide with each other either: the
	// same prior id twice would close one window twice, and the same replacement id
	// twice is two inserts of one row.
	seenPriorEdge := make(map[string]struct{}, len(c.EdgeSupersessions))
	seenNewEdge := make(map[string]struct{}, len(c.EdgeSupersessions))
	for _, es := range c.EdgeSupersessions {
		if _, dup := seenPriorEdge[es.PriorEdgeID]; dup {
			return fmt.Errorf("%w: edge %q superseded twice", ErrSupersedeDuplicate, es.PriorEdgeID)
		}
		if _, dup := seenNewEdge[es.NewEdge.EdgeID]; dup {
			return fmt.Errorf("%w: edge %q inserted twice", ErrSupersedeDuplicate, es.NewEdge.EdgeID)
		}
		seenPriorEdge[es.PriorEdgeID] = struct{}{}
		seenNewEdge[es.NewEdge.EdgeID] = struct{}{}
	}
	seenPriorChunk := make(map[string]struct{}, len(c.ChunkSupersessions))
	seenNewChunk := make(map[string]struct{}, len(c.ChunkSupersessions))
	for _, cs := range c.ChunkSupersessions {
		if _, dup := seenPriorChunk[cs.PriorChunkID]; dup {
			return fmt.Errorf("%w: chunk %q superseded twice", ErrSupersedeDuplicate, cs.PriorChunkID)
		}
		if _, dup := seenNewChunk[cs.NewChunk.ChunkID]; dup {
			return fmt.Errorf("%w: chunk %q inserted twice", ErrSupersedeDuplicate, cs.NewChunk.ChunkID)
		}
		seenPriorChunk[cs.PriorChunkID] = struct{}{}
		seenNewChunk[cs.NewChunk.ChunkID] = struct{}{}
	}
	return nil
}

// --- Transport operations ---

// CommitMemory applies all supplied sections in ONE read-write transaction under
// entID and the ONE scope the resolved set names. It is all-or-nothing and is rejected (writing nothing) if the
// agent workspace does not exist under the tenant. On success the receipt carries
// the commit timestamp and per-type row counts.
func (s *Store) CommitMemory(ctx context.Context, dbPath, entID string, sc ScopeSet, c *MemoryCommit) (*CommitReceipt, error) {
	// A commit writes exactly one scope, so the resolved set is narrowed to its
	// write target before anything else: an empty set is refused (ErrNoScope) and a
	// set naming several is refused (ErrMultiScopeWrite), both before any statement.
	agentID, err := sc.writeTarget()
	if err != nil {
		return nil, err
	}
	// Everything about the supersession section knowable without Spanner, checked
	// before a transaction is opened.
	if err := validateSupersessions(c); err != nil {
		return nil, err
	}
	dp, err := s.dp(ctx, dbPath)
	if err != nil {
		return nil, fmt.Errorf("data-plane client for %s: %w", dbPath, err)
	}
	// The enterprise's lexical-channel adoption, read ONCE per commit and OUTSIDE the
	// transaction (add-hybrid-retrieval). Outside because it is a control-plane fact
	// and the transaction below is data-plane, a control-plane row cannot enlist in
	// it, and once because every chunk in a commit belongs to the same enterprise, so
	// re-reading per chunk would multiply a round trip by the commit's chunk count for
	// an answer that cannot differ within it.
	//
	// It is read on every commit, not only on ones carrying chunks. A commit with no
	// vector section pays a cache lookup, which is what this costs when the cache is
	// warm; gating the read on the section would trade that for a branch and would put
	// the marker's correctness behind a second condition.
	adoption, err := s.lexicalAdoption(ctx, entID)
	if err != nil {
		return nil, err
	}
	lexMark := lexicalMarker(adoption)
	r := &CommitReceipt{}
	start := time.Now()
	ts, err := dp.ReadWriteTransaction(ctx, func(ctx context.Context, txn *spanner.ReadWriteTransaction) error {
		// Reset counts so a transaction retry does not accumulate.
		*r = CommitReceipt{}
		// Agent-existence gate inside the transaction: a commit for a workspace
		// that does not exist under this tenant writes nothing.
		if _, err := txn.ReadRow(ctx, "AgentInstances",
			spanner.Key{entID, agentID}, []string{"AgentInstanceId"}); err != nil {
			if spanner.ErrCode(err) == codes.NotFound {
				return ErrAgentNotFound
			}
			return err
		}

		// Formation idempotency (add-memory-cognition): claim the key BEFORE any
		// section does its work, so a concurrent duplicate aborts having paid for
		// nothing. Nil for every commit that is not a formation, which is all of them
		// on the public surface.
		if c.FormationKey != nil {
			if err := claimFormationKey(ctx, txn, entID, agentID, c.FormationKey); err != nil {
				return err
			}
		}
		// Submitted-formation fence (add-remote-mcp), checked as early as the key
		// claim and for the same reason: an attempt that no longer owns its formation
		// aborts before paying for any section, rather than at the final statement.
		if c.FormationFinish != nil {
			if err := checkFormationFence(ctx, txn, entID, agentID, c.FormationFinish); err != nil {
				return err
			}
		}

		// The reads this commit needs from its own transaction, issued TOGETHER
		// rather than one after the other: each section below needs what the slice
		// already holds before it can decide what to write.
		//
		//   - edges: the assertion start an existing edge already carries, so a
		//     re-commit preserves it (fix-edge-assertion-start).
		//   - chunks: the same, for AgentVectorContext.AssertedAt
		//     (add-temporal-vectors). Covers both write paths at once; see
		//     chunkAssertionStartStmt.
		//   - chunk / node / edge metadata: the keys the item already carries, so a
		//     replacing write can delete exactly the ones the caller dropped (see the
		//     replace-semantics note at the metadata section below). Three kinds, not
		//     one, since add-uniform-metadata; a LOG STEP needs no such read, because
		//     it is append-only and a reused StepId is a conflict rather than a
		//     replace, so there is never an existing set to diff against.
		//
		// They overlap because the agent-existence gate above already began the
		// transaction: all three statements find it in txActive and carry its id, so
		// none waits on another's begin: the chunk assertion-start read joins the
		// group rather than adding a third round trip. Each is skipped entirely when
		// its section is empty, so a graph-only commit pays for one read and a
		// log-only commit pays for none.
		//
		// A plain WaitGroup rather than an errgroup, deliberately: an errgroup
		// cancels the shared context on the first failure, which would turn the
		// other reads' real errors into context cancellations. All errors are kept
		// and returned in a fixed order instead, so the failure a caller sees does
		// not depend on which goroutine lost the race.
		//   - supersession priors: whether each named prior edge/chunk is actually
		//     present in the slice. A miss aborts the whole commit (ErrEdgeNotFound /
		//     ErrChunkNotFound), so it has to be known before any mutation is
		//     buffered. Batched over all priors rather than one ReadRow apiece.
		edgeIDs := commitEdgeIDs(c.Edges)
		chunkIDs := commitChunkIDs(c.Vectors)
		metaChunks := chunksWithMetadata(c.Vectors)
		metaNodes := nodesWithMetadata(c.Nodes)
		classNodes := nodesWithClass(c.Nodes)
		metaEdges := edgesWithMetadata(c.Edges)
		priorEdgeIDs := priorEdgeIDs(c.EdgeSupersessions)
		priorChunkIDs := priorChunkIDs(c.ChunkSupersessions)
		// The replacement ids ride the SAME reads as the priors: both are questions
		// about which of a set of ids exist in the slice, and the answer decides the
		// same thing (whether this commit can proceed). Asking together costs one
		// round trip for a supersession-heavy commit rather than two.
		newEdgeIDs := replacementEdgeIDs(c.EdgeSupersessions)
		newChunkIDs := replacementChunkIDs(c.ChunkSupersessions)
		touchesVolume := len(chunkIDs) > 0 || len(c.ChunkSupersessions) > 0
		var (
			edgeStarts    map[string]time.Time
			chunkStarts   map[string]time.Time
			chunkPresent  map[string]struct{}
			volCount      int64
			volCounted    bool
			volErr        error
			nodeClasses   map[string]string
			nodeClassErr  error
			existingMeta  map[string][]string
			nodeMeta      map[string][]string
			edgeMeta      map[string][]string
			havePriorEdge map[string]struct{}
			havePriorChnk map[string]struct{}
			haveNewEdge   map[string]struct{}
			haveNewChunk  map[string]struct{}
			haveLogStep   map[string]struct{}
			logStepErr    error
			newEdgeErr    error
			newChunkErr   error
			edgeErr       error
			chunkErr      error
			metaErr       error
			nodeMetaErr   error
			edgeMetaErr   error
			priorEdgeErr  error
			priorChunkErr error
			wg            sync.WaitGroup
		)
		if len(priorEdgeIDs) > 0 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				havePriorEdge, priorEdgeErr = readExistingIDs(ctx, txn, "GraphEdges", "EdgeId", entID, agentID, priorEdgeIDs)
			}()
		}
		if len(priorChunkIDs) > 0 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				havePriorChnk, priorChunkErr = readExistingIDs(ctx, txn, "AgentVectorContext", "ChunkId", entID, agentID, priorChunkIDs)
			}()
		}
		if len(newEdgeIDs) > 0 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				haveNewEdge, newEdgeErr = readExistingIDs(ctx, txn, "GraphEdges", "EdgeId", entID, agentID, newEdgeIDs)
			}()
		}
		if len(newChunkIDs) > 0 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				haveNewChunk, newChunkErr = readExistingIDs(ctx, txn, "AgentVectorContext", "ChunkId", entID, agentID, newChunkIDs)
			}()
		}
		// Whether the formation's step is already recorded (LogIfAbsent). Only for a
		// commit that asked, so every caller's commit issues exactly the reads it did
		// before; for a formation it joins this group rather than adding a round trip.
		if c.Log != nil && c.LogIfAbsent {
			wg.Add(1)
			go func() {
				defer wg.Done()
				haveLogStep, logStepErr = readExistingIDs(ctx, txn, "AgentExecutionLogs", "StepId", entID, agentID, []string{c.Log.StepID})
			}()
		}
		if len(edgeIDs) > 0 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				edgeStarts, _, edgeErr = readAssertionStarts(ctx, txn, edgeAssertionStartStmt(entID, sc, edgeIDs))
			}()
		}
		if len(chunkIDs) > 0 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				chunkStarts, chunkPresent, chunkErr = readAssertionStarts(ctx, txn, chunkAssertionStartStmt(entID, sc, chunkIDs))
			}()
		}
		// The scope's stored volume (add-scope-volume-bounds), read only when this
		// commit can change it: a write section or a supersession section carrying
		// chunks. It joins the group like every other read here, so it adds no round
		// trip. Whether the scope is COUNTED decides what happens after the group:
		// add to the stored figure, or establish it from a real count first.
		if touchesVolume {
			wg.Add(1)
			go func() {
				defer wg.Done()
				volCount, volCounted, volErr = readScopeVolume(ctx, txn, entID, agentID)
			}()
		}
		// Only when some node in this commit actually supplies a class. A commit
		// that supplies none skips this entirely and therefore issues exactly the
		// statements it issued before classes existed (design D6).
		if len(classNodes) > 0 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				nodeClasses, nodeClassErr = readNodeClasses(ctx, txn, nodeClassStmt(entID, sc, classNodes))
			}()
		}
		if len(metaChunks) > 0 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				existingMeta, metaErr = readItemMetadataKeys(ctx, txn, chunkMetadataStmt(entID, sc, metaChunks))
			}()
		}
		if len(metaNodes) > 0 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				nodeMeta, nodeMetaErr = readItemMetadataKeys(ctx, txn, nodeMetadataStmt(entID, sc, metaNodes))
			}()
		}
		if len(metaEdges) > 0 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				edgeMeta, edgeMetaErr = readItemMetadataKeys(ctx, txn, edgeMetadataStmt(entID, sc, metaEdges))
			}()
		}
		wg.Wait()
		if edgeErr != nil {
			return edgeErr
		}
		if chunkErr != nil {
			return chunkErr
		}
		if nodeClassErr != nil {
			return nodeClassErr
		}
		if metaErr != nil {
			return metaErr
		}
		if nodeMetaErr != nil {
			return nodeMetaErr
		}
		if edgeMetaErr != nil {
			return edgeMetaErr
		}
		if priorEdgeErr != nil {
			return priorEdgeErr
		}
		if priorChunkErr != nil {
			return priorChunkErr
		}
		if newEdgeErr != nil {
			return newEdgeErr
		}
		if newChunkErr != nil {
			return newChunkErr
		}
		if logStepErr != nil {
			return logStepErr
		}
		if volErr != nil {
			return volErr
		}
		// An UNCOUNTED scope (no volume row: it predates the counter) is established
		// here, from a real count of its rows, before this commit writes anything, so
		// the count excludes this commit's own chunks and the addition below is exact.
		// This is the only scan the counter ever costs a commit, once per scope
		// lifetime, and a new scope's count is a scan of nothing. It runs in this
		// read-write transaction, so the range it counts stays locked until commit.
		if touchesVolume && !volCounted {
			n, err := countScopeChunks(ctx, txn, entID, agentID)
			if err != nil {
				return err
			}
			volCount = n
		}
		// What this commit adds, and whether the volume ceiling admits it. Decided
		// HERE, before any section writes and before any managed-embedding statement
		// runs, so a refused commit pays for no embedding and writes nothing in any
		// section: returning aborts the transaction.
		var volAdded int64
		if touchesVolume {
			volAdded = newChunkCount(c, chunkPresent)
			if err := checkVolumeCeiling(ctx, agentID, volCount, volAdded); err != nil {
				return err
			}
		}
		// A named prior that is not in the slice fails the commit here, before any
		// mutation is buffered.
		for _, id := range priorEdgeIDs {
			if _, ok := havePriorEdge[id]; !ok {
				return ErrEdgeNotFound
			}
		}
		for _, id := range priorChunkIDs {
			if _, ok := havePriorChnk[id]; !ok {
				return ErrChunkNotFound
			}
		}
		// A replacement id that is ALREADY in the slice fails here too, so the caller
		// is told which section is at fault. Without this the Insert below raises a
		// bare AlreadyExists, which is also how the append-only log reports a reused
		// step_id, and the caller would go looking at the wrong section. The Insert
		// remains the backstop for a concurrent writer this read cannot see.
		for _, id := range newEdgeIDs {
			if _, dup := haveNewEdge[id]; dup {
				return fmt.Errorf("%w: edge %q", ErrSupersedeReplacementExists, id)
			}
		}
		for _, id := range newChunkIDs {
			if _, dup := haveNewChunk[id]; dup {
				return fmt.Errorf("%w: chunk %q", ErrSupersedeReplacementExists, id)
			}
		}

		var muts []*spanner.Mutation
		// Chunk ids written by the managed-embedding path in THIS attempt, and the
		// subset of them this commit is CREATING rather than replacing. Declared
		// inside the transaction body so a retry starts clean, like the receipt reset
		// above, which matters more for the second: a retry re-reads the existing
		// assertion starts, so an id that a previous attempt created must be
		// re-classified against what the slice holds now, not carried over.
		var genChunkIDs, newGenChunkIDs []string
		// The step and its metadata are written together or not at all: a step this
		// commit found already recorded keeps the offsets that slice its own text.
		writeLog := c.Log != nil
		if writeLog {
			_, recorded := haveLogStep[c.Log.StepID]
			writeLog = !recorded
		}
		if writeLog {
			muts = append(muts, spanner.Insert("AgentExecutionLogs",
				[]string{"EnterpriseId", "AgentInstanceId", "StepId", "ThoughtProcess", "ToolUsed", "ToolInput", "ToolOutput", "Timestamp"},
				[]any{entID, agentID, c.Log.StepID, c.Log.ThoughtProcess, c.Log.ToolUsed, c.Log.ToolInput, c.Log.ToolOutput, spanner.CommitTimestamp}))
			r.ExecutionLogRows++
		}
		for _, v := range c.Vectors {
			if v.Generate {
				// Managed embedding: generate from RawContent and write in ONE DML
				// statement (ML.PREDICT inline, see embedding.go). DML executes
				// immediately within this transaction and commits atomically with the
				// buffered mutations below.
				n, err := txn.Update(ctx, embeddingUpsertStmt(entID, agentID, v, lexMark))
				if err != nil {
					return err
				}
				r.VectorRows += n
				genChunkIDs = append(genChunkIDs, v.ChunkID)
				// An id the assertion-start read did not find is one this commit is
				// creating, and only those may be stamped; see assertedAtStampStmt.
				if _, existed := chunkStarts[v.ChunkID]; !existed {
					newGenChunkIDs = append(newGenChunkIDs, v.ChunkID)
				}
				// Caller-supplied valid-time, as a follow-up statement rather than as
				// columns on the upsert. The upsert is one fixed template and must stay
				// that way; more importantly, naming the validity columns there would
				// reset the window of every generated chunk that did NOT supply one,
				// exactly the failure the mutation path avoids by omitting them. One
				// statement per such chunk, which is the cost profile this path already
				// has (its upsert is per-chunk too), and none at all for the ordinary
				// case that supplies no valid-time.
				if v.ValidAt != nil || v.InvalidAt != nil {
					if _, err := txn.Update(ctx, chunkValidityStmt(entID, sc, v.ChunkID, nullTimePtr(v.ValidAt), nullTimePtr(v.InvalidAt))); err != nil {
						return err
					}
				}
				continue
			}
			// Bring-your-own-vector: write-or-replace via a keyed mutation
			// (spec: upsert semantics for a chunk).
			//
			// Truncated is recorded as FALSE, not left NULL: the platform did not
			// embed this content, so it truncated nothing, and a caller-supplied
			// vector's fidelity is the caller's own concern. That keeps NULL meaning
			// exactly one thing — "written before truncation state was tracked" — so an
			// audit can separate never-measured history from known-good rows.
			// TokenCount stays NULL because no token count was ever measured here.
			//
			// AssertedAt is the transaction-time start and is ASSIGN-ONCE
			// (add-temporal-vectors): stamped when the row is created and never
			// rewritten, so re-committing an unchanged chunk does not move the
			// timeline asOfTx answers from. A keyed InsertOrUpdate writes every column
			// it names and cannot say "only on insert", so the read above supplies the
			// existing value for ids that already exist, the same mechanism edges use
			// two loops down. CreatedAt keeps re-stamping on every commit; it is the
			// last-written signal, and the two columns mean different things.
			//
			// The validity columns are named ONLY when the caller supplied one.
			// Omitting them leaves an existing chunk's window exactly as it was, which
			// is what makes re-upsert a CORRECTION rather than an implicit
			// supersession: a caller fixing a typo must not thereby close the
			// passage's valid-time window. A new chunk gets NULLs, which read as
			// always-current. Naming them unconditionally would reset every window on
			// every ordinary re-commit, which is the same silent-history-loss this
			// change exists to remove, arriving from the other direction.
			//
			// LexicalEnabled is named UNCONDITIONALLY, unlike the validity columns two
			// paragraphs up, and the asymmetry follows from who owns each value. The
			// validity window is a fact the CALLER asserts, so silence must preserve what
			// is there. The marker is PLATFORM state derived from the enterprise's current
			// adoption, so a re-commit should converge on it: re-committing under an
			// adopted enterprise marks the chunk, and under a withdrawn one unmarks it.
			cols := []string{"EnterpriseId", "AgentInstanceId", "ChunkId", "RawContent", "Embedding", "Truncated", "TokenCount", "ModelVersion", "CreatedAt", "AssertedAt", "LexicalEnabled"}
			vals := []any{entID, agentID, v.ChunkID, v.RawContent, v.Embedding, false, spanner.NullInt64{}, v.ModelVersion, spanner.CommitTimestamp, assertionStart(chunkStarts, v.ChunkID), lexMark}
			if v.ValidAt != nil || v.InvalidAt != nil {
				cols = append(cols, "ValidAt", "InvalidAt")
				vals = append(vals, nullTimePtr(v.ValidAt), nullTimePtr(v.InvalidAt))
			}
			muts = append(muts, spanner.InsertOrUpdate("AgentVectorContext", cols, vals))
			r.VectorRows++
		}
		for _, n := range c.Nodes {
			// Idempotent (create-or-replace) keyed on (ent, agent, NodeId): a graph
			// node is an entity, so re-committing an existing id converges instead of
			// erroring — callers need not track which nodes they've written. (Log
			// steps below stay Insert: an execution log is append-only.)
			cols, vals := graphNodeColumns(entID, agentID, n, nodeClasses[n.NodeID])
			muts = append(muts, spanner.InsertOrUpdate("GraphNodes", cols, vals))
			r.GraphNodeRows++
		}
		for _, e := range c.Edges {
			// Idempotent (create-or-replace) keyed on (ent, agent, EdgeId): re-asserting
			// the same fact converges. Evolving a fact's meaning over time is caller-
			// driven supersession (add-temporal-graph), not EdgeId reuse.
			//
			// Bi-temporal write (add-temporal-graph): CreatedAt = the transaction-time
			// start; ExpiredAt NULL (still asserted). ValidAt defaults to the commit ts
			// when the caller supplies none, so a first write has ValidAt == CreatedAt;
			// InvalidAt NULL unless the caller closes the window.
			//
			// CreatedAt is ASSIGN-ONCE (fix-edge-assertion-start): it is stamped when
			// the row is created and never rewritten, because re-committing an
			// unchanged fact is exactly what idempotent commit invites, and an
			// assertion start that moved on re-commit would let ordinary writes rewrite
			// the timeline asOfTx answers from. A keyed InsertOrUpdate writes every
			// column it names and cannot say "only on insert", so the read above is
			// what supplies the existing value for ids that already exist. UpdatedAt
			// keeps re-stamping on every commit — that is the last-written signal, and
			// the two columns now mean different things.
			var validAt any = spanner.CommitTimestamp
			if e.ValidAt != nil {
				validAt = *e.ValidAt
			}
			muts = append(muts, spanner.InsertOrUpdate("GraphEdges",
				[]string{"EnterpriseId", "AgentInstanceId", "EdgeId", "SourceNodeId", "TargetNodeId", "RelationshipType", "Properties", "ValidAt", "InvalidAt", "CreatedAt", "ExpiredAt", "UpdatedAt"},
				[]any{entID, agentID, e.EdgeID, e.SourceNodeID, e.TargetNodeID, e.RelationshipType, nullJSONMap(e.Properties), validAt, nullTimePtr(e.InvalidAt), assertionStart(edgeStarts, e.EdgeID), spanner.NullTime{}, spanner.CommitTimestamp}))
			r.GraphEdgeRows++
		}
		// Supersession section (fix-supersession-transport-drift). This is the ONE
		// implementation of close-prior-and-insert-replacement on the platform; the
		// standalone Supersede* store methods build a commit carrying only this.
		//
		// Its shape mirrors the two standalone operations it replaced, and the column
		// lists are load-bearing in the same way theirs were: the close names ONLY the
		// window column and the row's last-written signal, so the prior item's own
		// content, validity start, and assign-once assertion start all survive
		// untouched. That is what keeps the superseded assertion readable as history.
		for _, es := range c.EdgeSupersessions {
			boundary := *es.NewEdge.ValidAt
			// (1) Close the prior edge. InvalidAt + UpdatedAt only: CreatedAt and
			// ValidAt are omitted so the row is INVALIDATED rather than rewritten and
			// its transaction-time start is preserved (fix-edge-assertion-start).
			muts = append(muts, spanner.Update("GraphEdges",
				[]string{"EnterpriseId", "AgentInstanceId", "EdgeId", "InvalidAt", "UpdatedAt"},
				[]any{entID, agentID, es.PriorEdgeID, boundary, spanner.CommitTimestamp}))
			// (2) Insert the replacement. Insert, never InsertOrUpdate: a reused id
			// must fail the commit rather than clobber the row holding it.
			muts = append(muts, spanner.Insert("GraphEdges",
				[]string{"EnterpriseId", "AgentInstanceId", "EdgeId", "SourceNodeId", "TargetNodeId", "RelationshipType", "Properties", "ValidAt", "InvalidAt", "CreatedAt", "ExpiredAt", "UpdatedAt"},
				[]any{entID, agentID, es.NewEdge.EdgeID, es.NewEdge.SourceNodeID, es.NewEdge.TargetNodeID, es.NewEdge.RelationshipType, nullJSONMap(es.NewEdge.Properties), boundary, nullTimePtr(es.NewEdge.InvalidAt), spanner.CommitTimestamp, spanner.NullTime{}, spanner.CommitTimestamp}))
			// The replacement's metadata. No read-and-diff: the id is new, so there is
			// nothing to remove, which is the one way this differs from the write
			// sections' replace semantics.
			if len(es.NewEdge.Metadata) > 0 {
				muts = append(muts, metadataMutations("GraphEdgeMeta", "EdgeId",
					entID, agentID, es.NewEdge.EdgeID, nil, es.NewEdge.Metadata)...)
			}
			r.EdgeSupersessions++
		}
		for _, cs := range c.ChunkSupersessions {
			boundary := *cs.NewChunk.ValidAt
			// (1) Close the prior chunk. CreatedAt IS re-stamped here, because it is
			// this table's last-written signal and a close is a write to the row, while
			// AssertedAt and ValidAt are omitted and therefore preserved, which is what
			// keeps the superseded passage's own history intact. The asymmetry with
			// GraphEdges above is deliberate and predates this change.
			muts = append(muts, spanner.Update("AgentVectorContext",
				[]string{"EnterpriseId", "AgentInstanceId", "ChunkId", "InvalidAt", "CreatedAt"},
				[]any{entID, agentID, cs.PriorChunkID, boundary, spanner.CommitTimestamp}))
			// (2) Write the replacement, valid from the boundary.
			if cs.NewChunk.Generate {
				// Managed embedding: an INSERT (not the write section's INSERT OR
				// UPDATE), so a reused id fails here exactly as it does on the mutation
				// path below. Joining genChunkIDs is what gives the replacement the
				// commit's ordinary follow-ups for free: the CreatedAt stamp, the
				// truncation read, and RejectOnTruncation. It is always in
				// newGenChunkIDs because it is new by construction.
				if _, err := txn.Update(ctx, embeddingInsertStmt(entID, agentID, cs.NewChunk, boundary, lexMark)); err != nil {
					return err
				}
				genChunkIDs = append(genChunkIDs, cs.NewChunk.ChunkID)
				newGenChunkIDs = append(newGenChunkIDs, cs.NewChunk.ChunkID)
			} else {
				// Bring-your-own-vector: Insert (not InsertOrUpdate) for the same reason.
				// ExpiredAt stays open; InvalidAt is open unless the caller supplied one,
				// which opens the replacement already closed.
				muts = append(muts, spanner.Insert("AgentVectorContext",
					[]string{"EnterpriseId", "AgentInstanceId", "ChunkId", "RawContent", "Embedding", "Truncated", "TokenCount", "ModelVersion", "CreatedAt", "AssertedAt", "ValidAt", "InvalidAt", "ExpiredAt", "LexicalEnabled"},
					[]any{entID, agentID, cs.NewChunk.ChunkID, cs.NewChunk.RawContent, cs.NewChunk.Embedding, false, spanner.NullInt64{}, cs.NewChunk.ModelVersion, spanner.CommitTimestamp, spanner.CommitTimestamp, boundary, nullTimePtr(cs.NewChunk.InvalidAt), spanner.NullTime{}, lexMark}))
			}
			if len(cs.NewChunk.Metadata) > 0 {
				muts = append(muts, metadataMutations("AgentVectorMeta", "ChunkId",
					entID, agentID, cs.NewChunk.ChunkID, nil, cs.NewChunk.Metadata)...)
			}
			r.ChunkSupersessions++
		}
		// Item metadata, written in the SAME transaction as the item it describes so
		// the two are never separately visible — and so a section that fails rolls
		// back items and their tags together.
		//
		// A replacing write REPLACES the item's set, expressed as a diff against the
		// keys read at the top of this transaction. See metadataMutations for why a
		// diff rather than a range delete plus re-insert.
		//
		// FOUR KINDS, ONE LOOP SHAPE (add-uniform-metadata). The only difference is
		// the log step, which passes NO existing set: it is append-only, so a reused
		// StepId already failed the whole commit above and there is nothing to
		// replace. That difference comes from the step's write semantics, not from a
		// second metadata rule.
		if len(metaChunks) > 0 {
			for _, v := range c.Vectors {
				if v.Metadata == nil {
					continue
				}
				muts = append(muts, metadataMutations("AgentVectorMeta", "ChunkId",
					entID, agentID, v.ChunkID, existingMeta[v.ChunkID], v.Metadata)...)
			}
		}
		if len(metaNodes) > 0 {
			for _, n := range c.Nodes {
				if n.Metadata == nil {
					continue
				}
				muts = append(muts, metadataMutations("GraphNodeMeta", "NodeId",
					entID, agentID, n.NodeID, nodeMeta[n.NodeID], n.Metadata)...)
			}
		}
		if len(metaEdges) > 0 {
			for _, e := range c.Edges {
				if e.Metadata == nil {
					continue
				}
				muts = append(muts, metadataMutations("GraphEdgeMeta", "EdgeId",
					entID, agentID, e.EdgeID, edgeMeta[e.EdgeID], e.Metadata)...)
			}
		}
		if writeLog && c.Log.Metadata != nil {
			muts = append(muts, metadataMutations("AgentExecutionLogMeta", "StepId",
				entID, agentID, c.Log.StepID, nil, c.Log.Metadata)...)
		}
		// Managed-embedding follow-ups, batched over every generated chunk: make
		// CreatedAt the real commit timestamp, then read back which chunks the model
		// truncated. Both observe the upsert's DML writes, which are visible within
		// this transaction. Skipped entirely when nothing was generated, so a
		// bring-your-own-vector or graph-only commit pays nothing for this.
		if len(genChunkIDs) > 0 {
			if _, err := txn.Update(ctx, createdAtStampStmt(entID, sc, genChunkIDs)); err != nil {
				return err
			}
			// AssertedAt for the chunks this commit CREATED. Narrowed to the new ids
			// rather than every generated one, because unlike CreatedAt it is
			// assign-once: a re-commit of an existing chunk must leave the value it
			// already carries alone (add-temporal-vectors). The DML upsert never names
			// AssertedAt, so an existing row's value survives untouched and a new row
			// arrives NULL and is stamped here, before the commit is durable.
			if len(newGenChunkIDs) > 0 {
				if _, err := txn.Update(ctx, assertedAtStampStmt(entID, sc, newGenChunkIDs)); err != nil {
					return err
				}
			}
			truncated, err := readTruncatedChunkIDs(ctx, txn, truncatedChunksStmt(entID, sc, genChunkIDs))
			if err != nil {
				return err
			}
			// Caller opted into failing rather than storing a degraded embedding:
			// returning here aborts the transaction, so NO section's rows persist.
			if len(truncated) > 0 && c.RejectOnTruncation {
				return fmt.Errorf("%w: %v", ErrEmbeddingTruncated, truncated)
			}
			r.TruncatedChunkIDs = truncated
		}
		// The scope's volume after this commit. Only NEW ids add to it (a re-commit of
		// held chunks adds nothing), and a supersession replacement is always new. The
		// row is written whenever the scope was uncounted, even for a commit that adds
		// nothing, because establishing the count is itself the point; a counted scope
		// that gains nothing keeps its row untouched.
		if touchesVolume && (volAdded > 0 || !volCounted) {
			muts = append(muts, volumeMutation(entID, agentID, volCount+volAdded))
		}
		// The formation receipt, LAST: the counts it renders do not exist until every
		// section above has run, and rendering from this attempt's values means the
		// stored receipt describes the attempt that COMMITTED rather than one Spanner
		// discarded and retried.
		if c.FormationKey != nil {
			if err := recordFormationReceipt(ctx, txn, entID, agentID, c.FormationKey, r); err != nil {
				return err
			}
		}
		// The submitted formation's finish, LAST for the same reason as the key
		// receipt: it renders this attempt's final counts.
		if c.FormationFinish != nil {
			if err := finishFormationIn(ctx, txn, c.FormationFinish, r); err != nil {
				return err
			}
		}
		return txn.BufferWrite(muts)
	})
	glog.Infof("[spanner] CommitMemory %s (ent=%s agent=%s): latency=%v err=%v", dbPath, entID, agentID, time.Since(start), err)
	if err != nil {
		// A collision on this commit's OWN formation key propagates as
		// ErrFormationKeyClaimed, wrapped where it was raised. It is NOT a failure:
		// the formation it names already happened and this transaction wrote nothing,
		// so the caller answers the resend from the stored receipt.
		if spanner.ErrCode(err) == codes.AlreadyExists &&
			!errors.Is(err, ErrFormationKeyClaimed) &&
			!errors.Is(err, ErrSupersedeReplacementExists) {
			return nil, fmt.Errorf("%w: %w", ErrAlreadyExists, err)
		}
		return nil, err
	}
	r.CommitTimestamp = ts
	return r, nil
}

// SupersedeEdge replaces a currently-held fact without destroying it
// (add-temporal-graph): it closes the prior edge's valid-time window at the
// replacement's ValidAt and inserts the replacement in the same
// (EnterpriseId, AgentInstanceId) slice, leaving the prior edge stored and
// queryable as history with its own assign-once transaction-time start intact.
//
// It is the SINGLE-ITEM FORM of CommitMemory's supersession section and holds no
// write path of its own (fix-supersession-transport-drift): it builds a commit
// carrying one EdgeSupersession and nothing else. That is what keeps this
// operation and the section from drifting apart: there is one implementation,
// and a caller reaching it by either route gets the same writes and the same
// errors. Before this it was a second implementation, which is how the platform
// came to contradict `unified-memory`'s own requirement for a month.
//
// Supersession is caller-driven: the platform NEVER infers which facts conflict
// (no LLM contradiction detection). newEdge.ValidAt (the boundary T) is REQUIRED —
// it is both the prior edge's InvalidAt and the new edge's ValidAt, so it must be
// a concrete timestamp (InvalidAt is not a commit-timestamp column). newEdge.EdgeID
// must be set and differ from the prior edge; reusing an existing id returns
// AlreadyExists (the new fact is Inserted, not upserted).
func (s *Store) SupersedeEdge(ctx context.Context, dbPath, entID string, sc ScopeSet, priorEdgeID string, newEdge GraphEdgeWrite) (time.Time, error) {
	r, err := s.CommitMemory(ctx, dbPath, entID, sc, &MemoryCommit{
		EdgeSupersessions: []EdgeSupersession{{PriorEdgeID: priorEdgeID, NewEdge: newEdge}},
	})
	if err != nil {
		return time.Time{}, err
	}
	return r.CommitTimestamp, nil
}

// SupersedeChunk replaces a currently-held semantic passage without destroying it
// (add-temporal-vectors). The vector counterpart of SupersedeEdge above, and
// deliberately the same shape: it closes the prior chunk's valid-time window at
// the replacement's ValidAt and inserts the replacement in the same slice. The
// prior chunk's content, embedding, ValidAt, and assign-once AssertedAt are all
// left exactly as they were.
//
// The prior chunk stays stored and readable. That is the whole point: an ordinary
// re-upsert of a chunk id REPLACES RawContent, which is the correct operation for
// correcting a passage and the wrong one for retiring a fact, and this is the
// operation that keeps both states.
//
// Like SupersedeEdge it is the single-item form of CommitMemory's supersession
// section and holds no write path of its own.
//
// Supersession is caller-driven. The platform never infers which passages conflict
// and runs no model-driven detection, exactly as it declines to infer contradicting
// edges. newChunk.ValidAt (the boundary T) is REQUIRED: it is both the prior
// chunk's InvalidAt and the replacement's ValidAt. newChunk.ChunkID must be set and
// differ from the prior id; the replacement is INSERTED, not upserted, so reusing
// an existing id returns AlreadyExists rather than silently clobbering it.
//
// Returns the commit timestamp and whether the replacement's server-generated
// embedding was truncated. Truncation is REPORTED, not fatal: this form builds a
// commit with RejectOnTruncation UNSET, because refusing would leave the caller
// with a fact they have decided is stale and no way to retire it. The section can
// be told to refuse, since a caller setting that flag on a commit has asked for it;
// this form has no field to ask with, so it never does.
func (s *Store) SupersedeChunk(ctx context.Context, dbPath, entID string, sc ScopeSet, priorChunkID string, newChunk VectorUpsert) (time.Time, bool, error) {
	r, err := s.CommitMemory(ctx, dbPath, entID, sc, &MemoryCommit{
		ChunkSupersessions: []ChunkSupersession{{PriorChunkID: priorChunkID, NewChunk: newChunk}},
	})
	if err != nil {
		return time.Time{}, false, err
	}
	return r.CommitTimestamp, len(r.TruncatedChunkIDs) > 0, nil
}

// EdgeAssertion is an edge's transaction-side timestamps plus its relationship
// type, which is the mutable field a verifier compares to prove a re-commit
// actually rewrote the row while leaving the assertion start alone.
type EdgeAssertion struct {
	CreatedAt        time.Time // transaction-time start; assign-once
	UpdatedAt        time.Time // last-written; re-stamped every commit
	RelationshipType string
}

// LogStepsByID reads a set of execution-log steps by identifier in ONE snapshot,
// clamped to the slice, with each step's metadata attached
// (add-formation-source-reference).
//
// It exists so a consumer holding a REFERENCE to a step can follow it: a formed fact
// records the step its conversation was stored as, and without this the only ways to
// reach that step are the recency listing and the inspect enumeration, neither of
// which is addressed by id. The first consumer is the LongMemEval harness's source
// context mode.
//
// AN ABSENT ID IS OMITTED, NOT AN ERROR. The caller is following references that may
// name a step in another scope, a step from a destroyed workspace, or a step that was
// never written; each of those is "not here", and they are indistinguishable by
// design, exactly as the existence-disclosure rule requires elsewhere. A caller that
// needs to know how many resolved compares the map's size with what it asked for.
//
// Single-scope, like EdgeAssertions and for the same reason: step ids are unique
// within a scope and not across them, so a set-valued form would need a second clamp
// shape to correlate the metadata child, which the tenancy guard exists to prevent.
//
// NO API SURFACE. This is a store primitive; whether an expansion built on it becomes
// a caller-facing query option is gated on the measurement it was built for.
func (s *Store) LogStepsByID(ctx context.Context, dbPath, entID string, sc ScopeSet, stepIDs []string) (map[string]LogStep, error) {
	if err := sc.requireSingle(); err != nil {
		return nil, err
	}
	if len(stepIDs) == 0 {
		return map[string]LogStep{}, nil
	}
	dp, err := s.dp(ctx, dbPath)
	if err != nil {
		return nil, fmt.Errorf("data-plane client for %s: %w", dbPath, err)
	}
	// A MULTI-USE transaction, not Single(): this makes two reads (the steps, then
	// their metadata) and a single-use transaction is closed by the first, which the
	// emulator reports as "cannot use a closed transaction". It is also what makes
	// the pair observe ONE snapshot, so a step and its tags cannot disagree, exactly
	// as the query section does it.
	txn := dp.ReadOnlyTransaction()
	defer txn.Close()

	steps, err := readLog(ctx, txn, logStepsByIDStmt(entID, sc, stepIDs), false)
	if err != nil {
		return nil, err
	}
	// The same batched metadata read the log section uses, in the same snapshot, so a
	// step and its tags cannot disagree.
	if err := attachLogMetadata(ctx, txn, entID, sc, steps); err != nil {
		return nil, err
	}
	only := sc.IDs()[0]
	out := make(map[string]LogStep, len(steps))
	for _, st := range steps {
		// Stamped for the same reason the query section stamps it: a caller reading
		// ScopeID should never have to know which read shape produced the step.
		st.ScopeID = only
		out[st.StepID] = st
	}
	return out, nil
}

// EdgeAssertions reads the transaction-time columns of a set of edges in ONE
// snapshot, clamped to the slice. It exists for verification — `jennah dp-smoke`
// proving the assign-once guarantee on real Spanner — because no query or inspect
// section exposes CreatedAt, and this change deliberately adds no API surface to
// make it visible. Ids with no row are absent from the result.
func (s *Store) EdgeAssertions(ctx context.Context, dbPath, entID string, sc ScopeSet, edgeIDs []string) (map[string]EdgeAssertion, error) {
	if err := sc.requireSingle(); err != nil {
		return nil, err
	}
	if len(edgeIDs) == 0 {
		return map[string]EdgeAssertion{}, nil
	}
	dp, err := s.dp(ctx, dbPath)
	if err != nil {
		return nil, fmt.Errorf("data-plane client for %s: %w", dbPath, err)
	}
	iter := dp.Single().Query(ctx, edgeTimestampsStmt(entID, sc, edgeIDs))
	defer iter.Stop()
	out := map[string]EdgeAssertion{}
	for {
		row, err := iter.Next()
		if errors.Is(err, iterator.Done) {
			break
		}
		if err != nil {
			return nil, err
		}
		var edgeID string
		var createdAt, updatedAt spanner.NullTime
		var relType spanner.NullString
		if err := row.Columns(&edgeID, &createdAt, &updatedAt, &relType); err != nil {
			return nil, err
		}
		out[edgeID] = EdgeAssertion{
			CreatedAt:        createdAt.Time,
			UpdatedAt:        updatedAt.Time,
			RelationshipType: relType.StringVal,
		}
	}
	return out, nil
}

// QueryMemory evaluates all supplied sections against ONE read snapshot so the
// result is internally consistent across memory types. When AsOf is set it is
// applied uniformly as the read timestamp. Every section is clamped to the slice.
// semanticStmtFor / logStmtFor / graphStmtFor choose the statement each query
// section will execute. They are extracted from QueryMemory for ONE reason: so
// ExplainQuery analyzes the statement the product actually runs rather than a
// re-derived lookalike. A plan for a statement nobody executes is worse than no plan,
// because it reads exactly as authoritative.
//
// They take no transaction and touch no I/O, so the choice can be made without
// running anything.
// TWO statements, not three (fix-query-embedding-per-row). The managed-embedding
// search used to be its own fixed literal, because the query vector was produced by
// an ML.PREDICT inside the search itself. It no longer is: queryVector resolves the
// vector first and it arrives here already bound, so a query-text search IS the
// ordinary search and there is nothing left to distinguish them.
//
// That deletion is worth more than the latency it recovered. Every predicate the
// platform adds to the semantic section has to land in each literal, character for
// character: add-temporal-vectors added the validity arm, add-uniform-metadata the
// metadata predicate, add-hybrid-retrieval reproduced both in two more. One fewer
// copy is one fewer place for them to drift.
//
// queryVec is the resolved query vector, the caller's own or the platform's. It is
// non-empty by the time this is called; see resolveSemanticQueryVector.
func semanticStmtFor(entID string, sc ScopeSet, q *SemanticQuery, qc queryClamp, multi bool, queryVec []float32) (spanner.Statement, error) {
	if len(queryVec) == 0 {
		return spanner.Statement{}, ErrNoQueryVector
	}
	lim := qc.limit(q.Limit, semanticDefaultLimit)
	if multi {
		// Ranked GLOBALLY over the union: ORDER BY distance across every requested
		// scope's chunks, then LIMIT. A per-scope top-k concatenated would return a
		// fixed share from each scope regardless of relevance, and would push out a
		// highly relevant chunk for being fourth-best in its own scope.
		if len(q.Filters) > 0 {
			return spanner.Statement{}, ErrMultiScopeFilters
		}
		return semanticQueryMultiStmt(entID, sc, queryVec, lim, q.AsOfValid, q.AsOfTx, q.Superseded), nil
	}
	return semanticQueryStmt(entID, sc, queryVec, lim, q.Filters, q.AsOfValid, q.AsOfTx, q.Superseded), nil
}

// validateSemanticSection refuses a semantic section whose own fields contradict each
// other, BEFORE anything is resolved or built: no embedding call, no statement, no
// read. It is called by every entry point that turns a section into a statement
// (QueryMemory and ExplainQuery), which is what makes the refusal a property of the
// section rather than of the path that happened to carry it.
//
// It runs ahead of resolveSemanticQueryVector deliberately, for the reason that
// function gives for checking its own multi-scope refusal first: a request that
// cannot be served should not spend an embedding call learning that.
func validateSemanticSection(q *SemanticQuery) error {
	if q.Superseded && !q.AsOfValid.IsZero() {
		return ErrSupersededWithAsOf
	}
	return nil
}

// resolveSemanticQueryVector returns the vector the search will rank against: the
// caller's own if supplied, otherwise the platform's embedding of their query text.
//
// It runs BEFORE the search statement is built, which is the whole shape of
// fix-query-embedding-per-row. The multi-scope refusal is checked FIRST so a request
// that cannot be served does not spend an embedding call learning that.
func resolveSemanticQueryVector(ctx context.Context, txn *spanner.ReadOnlyTransaction,
	q *SemanticQuery, multi bool,
) ([]float32, error) {
	if len(q.Embedding) > 0 {
		return q.Embedding, nil
	}
	if q.QueryText == "" {
		return nil, ErrNoQueryVector
	}
	// Deliberately kept, though the mechanism no longer requires it: see
	// ErrMultiScopeGenerate. Lifting it widens a caller-facing capability.
	if multi {
		return nil, ErrMultiScopeGenerate
	}
	return queryVector(ctx, txn, q.QueryText)
}

// lexicalStmtFor chooses the LEXICAL channel's statement, on exactly the terms
// semanticStmtFor chooses the vector channel's: one fixed literal per clamp
// cardinality, the same resolved limit, and the same refusal for multi-scope filters.
//
// It is only called in hybrid mode, so a vector-only request never reaches it and
// therefore never pays for the mode selection.
func lexicalStmtFor(entID string, sc ScopeSet, q *SemanticQuery, qc queryClamp, multi bool) (spanner.Statement, error) {
	// The lexical channel matches WORDS. A caller who supplied only a precomputed
	// embedding has given the platform nothing to match, and there is no way to
	// recover the text from the vector. Refusing is the honest answer; serving
	// vector-only would hand a plain result to a caller who asked for a better one and
	// give them no way to tell.
	if q.QueryText == "" {
		return spanner.Statement{}, ErrHybridNeedsQueryText
	}
	lim := qc.limit(q.Limit, semanticDefaultLimit)
	if multi {
		// Refused for the reason lexicalQueryMultiStmt gives, which is the vector
		// channel's reason unchanged: the metadata child cannot be clamped to a scope
		// SET without letting one scope's tag satisfy another scope's chunk.
		if len(q.Filters) > 0 {
			return spanner.Statement{}, ErrMultiScopeFilters
		}
		return lexicalQueryMultiStmt(entID, sc, q.QueryText, lim, q.AsOfValid, q.AsOfTx, q.Superseded), nil
	}
	return lexicalQueryStmt(entID, sc, q.QueryText, lim, q.Filters, q.AsOfValid, q.AsOfTx, q.Superseded), nil
}

func logStmtFor(entID string, sc ScopeSet, q *LogQuerySpec, qc queryClamp, multi bool) (spanner.Statement, error) {
	lim := qc.limit(q.Limit, logDefaultLimit)
	if multi {
		// Refused for the same reason the semantic section refuses it, and the
		// reason is the metadata child rather than the section: step ids are unique
		// within a scope and not across them, so clamping the child to the same SET
		// would let one scope's tag satisfy a filter for another scope's
		// identically-named step. The correlated form that would be right is a THIRD
		// clamp form, which the tenancy guard exists to make impossible.
		if len(q.Filters) > 0 {
			return spanner.Statement{}, ErrMultiScopeFilters
		}
		return logQueryMultiStmt(entID, sc, lim, q.Since, nil), nil
	}
	return logQueryStmt(entID, sc, lim, q.Since, q.Filters, nil), nil
}

func graphStmtFor(entID string, sc ScopeSet, q *GraphQuery, qc queryClamp) (spanner.Statement, error) {
	// Copy the section so applying the plan bound does not mutate the caller's spec.
	g := *q
	g.Limit = int32(qc.limit(g.Limit, graphDefaultLimit))
	stmt, err := buildGraphQuery(entID, sc, &g)
	if err != nil {
		// ErrMultiScopeFilters is the builder's own refusal and already means
		// something precise to the service layer, so it passes through rather than
		// being flattened into "the graph query is invalid".
		if errors.Is(err, ErrMultiScopeFilters) {
			return spanner.Statement{}, err
		}
		return spanner.Statement{}, &GraphQueryError{Reason: err}
	}
	return stmt, nil
}

func (s *Store) QueryMemory(ctx context.Context, dbPath, entID string, sc ScopeSet, q *MemoryQuery) (*MemoryResult, error) {
	// An empty set is refused before anything runs, so no statement is ever executed
	// against no scope: an empty result would report an authorization outcome as an
	// absence of data.
	if sc.Empty() {
		return nil, ErrNoScope
	}
	// Each section below picks between TWO fixed literals by cardinality. One scope
	// takes the equality form the platform has always emitted, byte for byte, so a
	// single-scope request pays nothing for a feature it does not use; several take
	// the array form, which additionally selects each row's scope.
	multi := sc.Len() > 1
	dp, err := s.dp(ctx, dbPath)
	if err != nil {
		return nil, fmt.Errorf("data-plane client for %s: %w", dbPath, err)
	}
	// The begin rides on the transaction's FIRST statement rather than costing its own
	// BeginTransaction round trip (fix-query-begin-round-trip). That is a saving only
	// because this transaction's statements are sequential by design: a statement
	// issued concurrently with the first would wait for the first to return the
	// transaction id, which forfeits the saving. The timestamp bound, including AsOf,
	// travels with the inlined begin, and the read timestamp comes back in the first
	// statement's metadata.
	//
	// A first statement that fails before returning the transaction id leaves the
	// transaction with no id, and the client does NOT close it when the failure
	// arrives on the stream (the usual case): a later statement on it then blocks
	// until ctx is done, waiting for an id that never comes. Nothing below continues
	// after a failed statement, and nothing may start to (see
	// TestEmulatorInlinedBeginFirstStatementFailure).
	txn := dp.ReadOnlyTransaction().WithBeginTransactionOption(spanner.InlinedBeginTransaction)
	if !q.AsOf.IsZero() {
		txn = txn.WithTimestampBound(spanner.ReadTimestamp(q.AsOf))
	}
	defer txn.Close()

	// One plan bound resolved per request, applied to every section: how many
	// results a memory query may return is a tier parameter, and the whole query
	// evaluates against the same grant.
	qc := resolveQueryClamp(ctx)

	res := &MemoryResult{}
	if q.Semantic != nil {
		// The section's own fields are checked before any of it is resolved or built.
		if err := validateSemanticSection(q.Semantic); err != nil {
			return nil, err
		}
		// The scan budget's counts (add-scope-volume-bounds), read CONCURRENTLY with
		// the query-vector resolution below and joined before the semantic statement
		// is built. It is an independent bounded-stale read, not a read on txn, because
		// txn serializes its reads; see readScopeVolumesStale. For a text query it
		// overlaps the embedding statement, which carries the inlined begin. A query that
		// supplied its own vector has no statement before the semantic one, so for it
		// this read is one stale point read the query waits on.
		type volRead struct {
			counts map[string]int64
			err    error
		}
		volCh := make(chan volRead, 1)
		go func() {
			counts, err := s.readScopeVolumesStale(ctx, dp, entID, sc.IDs())
			volCh <- volRead{counts, err}
		}()
		// The query vector is resolved FIRST, in its own statement when the caller
		// supplied text rather than a vector (fix-query-embedding-per-row). It runs on
		// this same transaction, so a query that embeds its text still holds one
		// transaction and every section still observes one read timestamp.
		queryVec, err := resolveSemanticQueryVector(ctx, txn, q.Semantic, multi)
		if err != nil {
			return nil, err
		}
		// Admission decides BEFORE the semantic statement exists. A refused query
		// executes nothing and is never served short: the budget refuses, it does not
		// shrink the limit, scan a prefix, or fall back to an approximate path.
		//
		// A failed counter read fails the query only while the budget is enforcing. In
		// report-only mode it is logged and the query runs, since a guardrail that only
		// records must not add a new way for every query to fail.
		vr := <-volCh
		switch {
		case vr.err != nil && scanBudgetEnforced(ctx):
			return nil, fmt.Errorf("read scope volumes for the scan budget: %w", vr.err)
		case vr.err != nil:
			glog.Warningf("scan budget: read scope volumes ent=%s scopes=%s: %v (report-only, admitting)", entID, sc, vr.err)
		default:
			adm := decideAdmission(ctx, sc.IDs(), vr.counts)
			res.Admission = &adm
			if adm.Verdict == VerdictRefused {
				return nil, &ScanBudgetError{Admission: adm}
			}
		}
		// The caller's effective limit, resolved once: it bounds what comes BACK,
		// and under reranking it is no longer what is retrieved.
		semLimit := qc.limit(q.Semantic.Limit, semanticDefaultLimit)

		// Reranking is checked BEFORE any statement runs, so a request that cannot be
		// served costs no read. Both refusals are about the request rather than about
		// server state, which is the order this surface uses everywhere: tell a caller
		// what is wrong with what they sent before telling them what is wrong here.
		semQuery := *q.Semantic
		if semQuery.Rerank {
			if strings.TrimSpace(semQuery.QueryText) == "" {
				return nil, ErrRerankNeedsQueryText
			}
			if s.reranker == nil {
				return nil, ErrRerankUnavailable
			}
			// Retrieve WIDER than the caller asked for, which is the whole mechanism:
			// the stage promotes chunks the plain ranking would have cut, and it can
			// only promote what was retrieved. The caller still receives semLimit; the
			// widening is invisible except in which chunks come back.
			//
			// Written onto a COPY of the section spec so the statement builder stays a
			// pure function of its arguments and the caller's own request object is not
			// mutated by having been executed.
			//
			// The widened value still goes through the tier clamp, and that is
			// deliberate rather than an oversight: MaxQueryResults bounds what a tier
			// may RECEIVE, the caller still receives semLimit, and the depth is an
			// internal read. Letting the entitlement apply anyway means the platform
			// never reads wider than a tier permits, and it costs nothing today because
			// the smallest tier maximum is 200 against a depth of 50. If a future tier
			// ever caps below the depth, reranking there degrades to reordering a
			// shallower pool, which is honest, rather than quietly bypassing a limit.
			semQuery.Limit = int32(rerankDepth(semLimit))
		}
		stmt, err := semanticStmtFor(entID, sc, &semQuery, qc, multi, queryVec)
		if err != nil {
			return nil, err
		}
		if s.onSemanticRead != nil {
			s.onSemanticRead()
		}
		matches, err := readSemantic(ctx, txn, stmt, multi)
		if err != nil {
			return nil, err
		}
		// Hybrid retrieval (add-hybrid-retrieval): the lexical channel runs over THIS
		// SAME transaction, so both channels observe one read timestamp, as does every
		// other section below. That is not incidental: fusing two channels read at
		// different instants could rank a chunk one of them cannot see, and the
		// consistency the whole query promises is per-snapshot rather than per-section.
		//
		// The lexical statement runs second and sequentially rather than concurrently.
		// A ReadOnlyTransaction is safe for concurrent use, but the FIRST query on one
		// is what establishes its read timestamp, so issuing both at once would race to
		// define the snapshot they are supposed to share.
		if q.Semantic.Mode == RetrievalHybrid {
			// The request is validated BEFORE the enterprise's state is consulted, so a
			// caller whose request is malformed AND whose enterprise is not ready is told
			// about their own request first. The other order would have them fix server
			// state only to hit a second error they could have been told about up front.
			lexStmt, err := lexicalStmtFor(entID, sc, q.Semantic, qc, multi)
			if err != nil {
				return nil, err
			}
			// The READ gate. Serving the lexical channel before the enterprise's chunks
			// are fully indexed would rank over a subset of the slice and silently
			// return fewer results than the slice holds, which the spec forbids: it is
			// the non-truncation failure the index's partitioning exists to prevent,
			// reached by a different route. ADOPTION ALONE IS NOT ENOUGH, because the
			// enable path deliberately sets adoption before the backfill runs so that
			// chunks committed during the sweep are marked.
			//
			// It reads the cached enterprise row, so this costs no round trip on a warm
			// cache. Counting unmarked chunks per query would be a scan of the
			// enterprise's whole corpus, which is why readiness is recorded once by the
			// enable path rather than derived on every query.
			adoption, err := s.lexicalAdoption(ctx, entID)
			if err != nil {
				return nil, err
			}
			if !adoption.Ready {
				return nil, ErrLexicalNotReady
			}
			lexical, err := readLexical(ctx, txn, lexStmt, multi)
			if err != nil {
				return nil, err
			}
			// Scope provenance is stamped BEFORE fusion for the single-scope case,
			// because fusion identifies a chunk by (scope, chunk) and chunk ids are
			// unique only within a scope. Fusing on a half-populated key would still be
			// self-consistent here (both channels would carry an empty scope) but it
			// would break the moment anything else populated one side, and the tail
			// stamping below would then be papering over a merge that had already gone
			// wrong.
			if !multi {
				only := sc.IDs()[0]
				stampSemanticScope(matches, only)
				stampSemanticScope(lexical, only)
			}
			// Fused to the SAME depth the vector channel was read at, so reranking sees
			// the whole candidate set rather than a set fusion already cut to the
			// caller's limit. Without reranking this is semLimit and nothing changes.
			matches = fuseRRF(matches, lexical, int(semQuery.Limit))
		}
		// Reranking (add-retrieval-reranking), AFTER fusion and over whatever the
		// channels produced, vector-only or fused. It is the stage that cuts the
		// widened candidate set back to the caller's limit, so nothing downstream
		// sees more rows than were asked for.
		//
		// Scope provenance is stamped first in the single-scope case for the same
		// reason fusion needs it: a reranked record is identified by (scope, chunk),
		// and chunk ids are unique only within a scope.
		if semQuery.Rerank {
			if !multi {
				stampSemanticScope(matches, sc.IDs()[0])
			}
			matches, err = rerankMatches(ctx, s.reranker, dbPath, semQuery.QueryText, matches, semLimit, multi)
			if err != nil {
				return nil, err
			}
		}
		// Attach each hit's metadata, read in this SAME snapshot so a hit and its
		// metadata cannot disagree. One batched statement for the whole hit set.
		//
		// AFTER fusion and reranking, deliberately: both drop candidates past the
		// limit, and attaching metadata first would read tags for rows nobody is
		// going to see. Under reranking that is the difference between reading
		// metadata for 50 rows and for 10.
		if err := attachSemanticMetadata(ctx, txn, entID, sc, matches); err != nil {
			return nil, err
		}
		res.Semantic = matches
	}
	if q.Graph != nil {
		stmt, err := graphStmtFor(entID, sc, q.Graph, qc)
		if err != nil {
			return nil, err
		}
		rows, err := readGraph(ctx, txn, stmt)
		if err != nil {
			return nil, err
		}
		// Each returned element's tags, in this SAME snapshot, so a traversal never
		// needs a second request to learn how the nodes and edges it found are
		// tagged.
		if err := attachGraphRowMetadata(ctx, txn, entID, sc, rows); err != nil {
			return nil, err
		}
		res.Graph = rows
	}
	if q.Log != nil {
		stmt, err := logStmtFor(entID, sc, q.Log, qc, multi)
		if err != nil {
			return nil, err
		}
		steps, err := readLog(ctx, txn, stmt, multi)
		if err != nil {
			return nil, err
		}
		// Each returned step's tags, read in this SAME snapshot so a step and its
		// tags cannot disagree. One batched statement for the whole page.
		if err := attachLogMetadata(ctx, txn, entID, sc, steps); err != nil {
			return nil, err
		}
		res.Log = steps
	}
	// Provenance for the single-scope case, where the statement does not select the
	// column because the answer is already known: every row came from the one scope
	// the statement clamped to. Stamping it here rather than widening that statement
	// is what lets a caller read `scope_id` uniformly while the byte-identical
	// guarantee holds.
	if !multi {
		only := sc.IDs()[0]
		stampSemanticScope(res.Semantic, only)
		for i := range res.Log {
			res.Log[i].ScopeID = only
		}
	}
	// The single timestamp every section was read at (valid after the reads above,
	// or immediately for a bounded read). ONE timestamp for every section of every
	// scope, which is what makes a cross-scope answer a consistent one.
	if ts, err := txn.Timestamp(); err == nil {
		res.ReadTimestamp = ts
	}
	return res, nil
}

// readSemantic decodes the vector-search rows. multi selects the SET-VALUED
// statement's shape, which carries the hit's scope as a leading column; the
// single-scope shape does not, and its provenance is stamped by the caller from the
// one scope it clamped to. That asymmetry is what keeps the single-scope statement
// byte-identical to the one that predates multi-scope queries.
func readSemantic(ctx context.Context, txn *spanner.ReadOnlyTransaction, stmt spanner.Statement, multi bool) ([]SemanticMatch, error) {
	// Trace by the tenant/agent clamp only. The SQL text is intentionally not
	// logged — the AST tenancy guard verifies the clamp statically, so there is
	// nothing to eyeball in logs — and neither is @q (the embedding is hundreds
	// of floats).
	glog.Infof("[spanner] readSemantic entId=%v agentId=%v lim=%v",
		stmt.Params["entId"], stmt.Params["agentId"], stmt.Params["lim"])
	iter := txn.Query(ctx, stmt)
	defer iter.Stop()
	var out []SemanticMatch
	for {
		row, err := iter.Next()
		if errors.Is(err, iterator.Done) {
			break
		}
		if err != nil {
			return nil, err
		}
		m, err2 := scanSemanticRow(row, multi)
		if err2 != nil {
			return nil, err2
		}
		out = append(out, m)
	}
	return out, nil
}

// scanSemanticRow and scanLexicalRow decode ONE retrieval row into a match. They are
// extracted from their read loops for one reason: a positional decode has to agree
// with a projection list in another function, and a test can only hold that pair to
// each other if the decode is reachable without a Spanner transaction
// (TestRetrievalRowDecode builds rows with spanner.NewRow and calls these).
//
// The two carry the SAME trailing columns in the same order (ValidAt, InvalidAt) and
// differ only in the score column their statement ranks by, which is the asymmetry
// the two channels genuinely have. A field added to one and not the other is the
// failure this pairing makes visible.
//
// Channels is stamped here rather than left zero, so a vector-only result carries
// provenance too. A caller reading `channels` must never have to distinguish "found
// by the vector channel" from "this build predates provenance"
// (add-hybrid-retrieval).
func scanSemanticRow(row *spanner.Row, multi bool) (SemanticMatch, error) {
	m := SemanticMatch{Channels: ChannelVector}
	var content spanner.NullString
	var validAt, invalidAt spanner.NullTime
	var err error
	if multi {
		err = row.Columns(&m.ScopeID, &m.ChunkID, &content, &m.Distance, &validAt, &invalidAt)
	} else {
		err = row.Columns(&m.ChunkID, &content, &m.Distance, &validAt, &invalidAt)
	}
	if err != nil {
		return SemanticMatch{}, err
	}
	m.RawContent = content.StringVal
	m.ValidAt = timePtrFromNull(validAt)
	m.InvalidAt = timePtrFromNull(invalidAt)
	return m, nil
}

// scanLexicalRow mirrors scanSemanticRow including the multi/single column asymmetry,
// stamping Channels = ChannelLexical so a hit's provenance is set by the code that
// KNOWS which channel produced it rather than inferred later from which score field
// happens to be non-zero. A zero lexical score is a legitimate value.
func scanLexicalRow(row *spanner.Row, multi bool) (SemanticMatch, error) {
	m := SemanticMatch{Channels: ChannelLexical}
	var content spanner.NullString
	var validAt, invalidAt spanner.NullTime
	var err error
	if multi {
		err = row.Columns(&m.ScopeID, &m.ChunkID, &content, &m.LexicalScore, &validAt, &invalidAt)
	} else {
		err = row.Columns(&m.ChunkID, &content, &m.LexicalScore, &validAt, &invalidAt)
	}
	if err != nil {
		return SemanticMatch{}, err
	}
	m.RawContent = content.StringVal
	m.ValidAt = timePtrFromNull(validAt)
	m.InvalidAt = timePtrFromNull(invalidAt)
	return m, nil
}

// stampSemanticScope sets every match's scope to the one the statement clamped to.
// Idempotent, so the hybrid path can stamp before fusing and the tail of QueryMemory
// can stamp again without the two disagreeing.
func stampSemanticScope(matches []SemanticMatch, scopeID string) {
	for i := range matches {
		matches[i].ScopeID = scopeID
	}
}

// readLexical decodes the LEXICAL channel's rows, mirroring readSemantic including
// the multi/single column asymmetry. The per-row decode and the channel stamp both
// live in scanLexicalRow.
func readLexical(ctx context.Context, txn *spanner.ReadOnlyTransaction, stmt spanner.Statement, multi bool) ([]SemanticMatch, error) {
	// Traced by the clamp only, like readSemantic. @q is the caller's query STRING
	// here rather than an embedding, and it is deliberately not logged: it is user
	// content, and a memory search string can carry anything the user typed.
	glog.Infof("[spanner] readLexical entId=%v agentId=%v lim=%v",
		stmt.Params["entId"], stmt.Params["agentId"], stmt.Params["lim"])
	iter := txn.Query(ctx, stmt)
	defer iter.Stop()
	var out []SemanticMatch
	for {
		row, err := iter.Next()
		if errors.Is(err, iterator.Done) {
			break
		}
		if err != nil {
			return nil, err
		}
		m, err2 := scanLexicalRow(row, multi)
		if err2 != nil {
			return nil, err2
		}
		out = append(out, m)
	}
	return out, nil
}

// readGraph runs the clamped graph statement and returns one GraphRow per result
// row, keyed by the builder-assigned binding names. Nearly every returned column is
// a string projection (NodeId/Label/RelationshipType), decoded as a nullable
// string. The tenant/agent clamp lives inside stmt (see buildGraphQuery).
//
// THE ONE EXCEPTION is an edge's valid-time start (fix-date-blind-reconcile), which
// is a TIMESTAMP and would fail a string decode. It is decoded as a timestamp and
// rendered RFC 3339 in UTC here, in the store, because a GraphRow reaches the caller
// through `structpb.NewStruct`, which carries no time type. Rendering in Go rather
// than in the query text keeps the generated GQL a bare column reference, exactly
// like the id and type beside it, and keeps the format under this package's control.
//
// A NULL start OMITS the key rather than carrying a null, which is how an element
// with no metadata is already reported (see the attach loop in readItemMetadata's
// caller). Absent therefore means "no valid-time start recorded", which every
// temporal predicate in this file reads as valid since the beginning of time.
func readGraph(ctx context.Context, txn *spanner.ReadOnlyTransaction, stmt spanner.Statement) ([]GraphRow, error) {
	glog.Infof("[spanner] readGraph entId=%v agentId=%v lim=%v",
		stmt.Params["entId"], stmt.Params["agentId"], stmt.Params["lim"])
	iter := txn.Query(ctx, stmt)
	defer iter.Stop()
	var out []GraphRow
	for {
		row, err := iter.Next()
		if errors.Is(err, iterator.Done) {
			break
		}
		if err != nil {
			return nil, err
		}
		m, err := decodeGraphRow(row)
		if err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	return out, nil
}

// decodeGraphRow turns one traversal result row into a GraphRow.
//
// Split out of readGraph so the one column that is not a string can be tested
// without a property graph: the emulator has none, so an end-to-end traversal test
// is not available here (see emulator_test.go's schema filter).
func decodeGraphRow(row *spanner.Row) (GraphRow, error) {
	m := make(GraphRow, row.Size())
	for i := 0; i < row.Size(); i++ {
		name := row.ColumnName(i)
		if strings.HasSuffix(name, graphValidAtSuffix) {
			var t spanner.NullTime
			if err := row.Column(i, &t); err != nil {
				return nil, err
			}
			if t.Valid {
				m[name] = t.Time.UTC().Format(time.RFC3339Nano)
			}
			continue
		}
		// A node's entity class is OMITTED when absent rather than carried as a null,
		// which is what makes an unclassified node's row identical to the row it
		// produced before classes existed (add-memory-ontology). The generic branch
		// below writes an explicit nil for a NULL string, and these rows become a
		// structpb, so a null would surface as a `"n0_node_type": null` member on
		// every row of every traversal in every scope that never declared a
		// vocabulary. Omission is the difference between "this node has no class" and
		// "this platform now has classes", and only the first is true for them.
		if strings.HasSuffix(name, graphNodeTypeSuffix) {
			var c spanner.NullString
			if err := row.Column(i, &c); err != nil {
				return nil, err
			}
			if c.Valid && c.StringVal != "" {
				m[name] = c.StringVal
			}
			continue
		}
		var v spanner.NullString
		if err := row.Column(i, &v); err != nil {
			return nil, err
		}
		if v.Valid {
			m[name] = v.StringVal
		} else {
			m[name] = nil
		}
	}
	return m, nil
}

// readLog decodes execution-log rows. multi selects the set-valued shape, whose
// leading column is the step's scope; see readSemantic for why the two shapes are
// decoded rather than unified.
func readLog(ctx context.Context, txn *spanner.ReadOnlyTransaction, stmt spanner.Statement, multi bool) ([]LogStep, error) {
	glog.Infof("[spanner] readLog entId=%v agentId=%v lim=%v",
		stmt.Params["entId"], stmt.Params["agentId"], stmt.Params["lim"])
	iter := txn.Query(ctx, stmt)
	defer iter.Stop()
	var out []LogStep
	for {
		row, err := iter.Next()
		if errors.Is(err, iterator.Done) {
			break
		}
		if err != nil {
			return nil, err
		}
		var st LogStep
		var tp, tu, ti, to spanner.NullString
		var err2 error
		if multi {
			err2 = row.Columns(&st.ScopeID, &st.StepID, &tp, &tu, &ti, &to, &st.Timestamp)
		} else {
			err2 = row.Columns(&st.StepID, &tp, &tu, &ti, &to, &st.Timestamp)
		}
		if err2 != nil {
			return nil, err2
		}
		st.ThoughtProcess, st.ToolUsed, st.ToolInput, st.ToolOutput = tp.StringVal, tu.StringVal, ti.StringVal, to.StringVal
		out = append(out, st)
	}
	return out, nil
}

// --- Inspect (unanchored listing for debugging) ---
//
// InspectMemory is the read-by-listing counterpart to QueryMemory: it enumerates
// the stored rows of each requested section WITHOUT a query anchor (no query
// vector, no graph start pattern), for debugging what an agent has accumulated.
// It reuses the same slice clamp and single-snapshot discipline as QueryMemory;
// the only structural difference is that the graph section is a raw node/edge
// dump rather than a traversal, and the vector section returns content only —
// the embedding column is never selected (it is large and not human-readable).

// InspectVectorsSpec lists stored vector chunks (content only). PageToken resumes
// a keyset walk; empty starts one (add-inspect-pagination).
type InspectVectorsSpec struct {
	Limit     int32
	PageToken string
}

// InspectGraphSpec lists stored graph nodes and edges, each bounded AND paginated
// independently — a workspace typically holds far more edges than nodes, so one
// shared cursor would stall the longer listing or re-deliver the shorter one.
type InspectGraphSpec struct {
	NodeLimit     int32
	EdgeLimit     int32
	NodePageToken string
	EdgePageToken string
}

// MemoryInspect is the set of listing sections evaluated at one snapshot. Any
// subset may be present. AsOf is optional (zero = latest strong read).
type MemoryInspect struct {
	Vectors *InspectVectorsSpec
	Graph   *InspectGraphSpec
	Log     *LogQuerySpec
	AsOf    time.Time
}

// ChunkInfo is one stored vector chunk without its embedding. UpdatedAt is the
// chunk's last-write commit timestamp (the CreatedAt column, re-stamped on
// upsert).
type ChunkInfo struct {
	ChunkID    string
	RawContent string
	UpdatedAt  time.Time
	// Truncated / TokenCount expose the stored embedding's truncation state so
	// already-written history can be AUDITED, not just newly-written chunks
	// (add-vector-chunk-fidelity). Both are deliberately nullable and the invalid
	// (NULL) case is meaningful: it means the chunk predates truncation tracking, so
	// its state was never measured. A reader MUST NOT treat invalid as "not
	// truncated" — that conflates unknown with known-good, which is the failure this
	// change exists to remove.
	Truncated  *bool
	TokenCount *int64
	// Metadata is the chunk's stored metadata set (nil when it has none), read in
	// the same snapshot as the listing.
	Metadata map[string]string

	// Bi-temporal validity (add-temporal-vectors), all four nullable and all four
	// meaningful when nil, in two different ways. A nil InvalidAt or ExpiredAt
	// means that end of the window is still OPEN. A nil ValidAt or AssertedAt
	// means the platform has no value to report: for ValidAt the chunk is valid for
	// all time, for AssertedAt the chunk predates the column and when it was first
	// asserted is simply not knowable.
	//
	// Inspect reports these rather than hiding superseded chunks because inspect
	// lists what a workspace HOLDS, while semantic search shows what is CURRENT. A
	// caller wanting only live passages should search rather than filter this
	// listing.
	//
	// AssertedAt is the only field here that answers "when was this chunk first
	// written": it is assign-once, whereas UpdatedAt above moves on every upsert.
	ValidAt    *time.Time
	InvalidAt  *time.Time
	AssertedAt *time.Time
	ExpiredAt  *time.Time
}

// GraphNodeRow / GraphEdgeRow are stored graph rows as written by CommitMemory
// (the raw dump, not a traversal result). Properties is the free-form JSON as
// stored (nil when the row had none). UpdatedAt is the row's
// last-write commit timestamp (re-stamped on every create-or-replace).
type GraphNodeRow struct {
	NodeID string
	Label  string
	// NodeType is the node's entity class, empty when it carries none
	// (add-memory-ontology). A listing reports it wherever it reports the node, so a
	// caller inspecting a workspace sees what each entity is a KIND of without a
	// second query, and an unclassified node reports empty rather than a placeholder.
	NodeType   string
	Properties map[string]any
	UpdatedAt  time.Time
	// Metadata is the node's stored tag set (nil when it has none), read in the same
	// snapshot as the node so a listed node and its tags cannot disagree.
	Metadata map[string]string
}

type GraphEdgeRow struct {
	EdgeID           string
	SourceNodeID     string
	TargetNodeID     string
	RelationshipType string
	Properties       map[string]any
	UpdatedAt        time.Time
	// Metadata is the edge's stored tag set (nil when it has none), on the same
	// terms as GraphNodeRow.Metadata.
	Metadata map[string]string

	// Valid-time window (add-temporal-graph), on the same terms as ChunkInfo's.
	// A nil InvalidAt means the window is still OPEN; a nil ValidAt means
	// the row has no recorded start. Inspect reports both rather than hiding
	// superseded edges, because it lists what a workspace HOLDS, and a closed
	// InvalidAt is how a reader tells a retired relationship from a live one
	// (fix-inspect-edge-validity).
	ValidAt   *time.Time
	InvalidAt *time.Time
}

// InspectResult carries each requested section's listing plus the single read
// timestamp all sections were evaluated at.
//
// Each Next*Token is the continuation for its own section. An EMPTY token means
// that section is EXHAUSTED — not merely that this page ended — which is the
// distinction a caller needs to tell "this is everything held" from "this is the
// first page of an unknown amount". Sections exhaust independently.
type InspectResult struct {
	ReadTimestamp  time.Time
	Chunks         []ChunkInfo
	NextChunkToken string
	Nodes          []GraphNodeRow
	NextNodeToken  string
	Edges          []GraphEdgeRow
	NextEdgeToken  string
	Log            []LogStep
	NextLogToken   string
}

// --- Keyset pagination for the inspect listings (add-inspect-pagination) ---

// ErrInvalidPageToken is returned for a page token the store cannot decode. It is
// deliberately an ERROR rather than a silent restart from the first page: a caller
// walking a listing to exhaustion would otherwise be handed a partial enumeration
// that looks complete, which is the exact failure pagination exists to remove.
var ErrInvalidPageToken = errors.New("invalid page token")

// pageCursor is a position in an inspect listing. All three listings order by a
// commit timestamp DESC with the row's id (the last component of its primary key,
// hence unique within the slice) as tiebreaker, so the pair is a total order and a
// keyset walk can neither stall on ties nor revisit a row.
type pageCursor struct {
	TS time.Time
	ID string
}

// encodePageCursor renders a cursor as an opaque URL-safe token, matching the
// shape Store.ListAgents already uses so there is one token format in the store
// rather than two. The timestamp travels as Unix nanoseconds rather than a
// formatted time because the cursor is compared for EQUALITY against a stored
// TIMESTAMP — a text format that drops trailing zeros would round-trip to a
// different instant and silently skip the tied rows it was meant to resume from.
func encodePageCursor(ts time.Time, id string) string {
	return pagetoken.Encode([]byte(strconv.FormatInt(ts.UnixNano(), 10) + "\x00" + id))
}

// decodePageCursor parses a token produced by encodePageCursor. Every malformed
// shape returns ErrInvalidPageToken; none falls back to the first page.
//
// A token is caller-supplied input, but it can only ever NARROW within the slice
// the tenant/agent clamp already defines — the statements below AND it onto those
// clamps rather than substituting for them, so a token lifted from another agent's
// listing yields an empty or irrelevant page, never another tenant's rows.
func decodePageCursor(token string) (pageCursor, error) {
	raw, err := pagetoken.Decode(token)
	if err != nil {
		return pageCursor{}, ErrInvalidPageToken
	}
	sep := bytes.IndexByte(raw, 0)
	if sep < 0 {
		return pageCursor{}, ErrInvalidPageToken
	}
	nanos, err := strconv.ParseInt(string(raw[:sep]), 10, 64)
	if err != nil {
		return pageCursor{}, ErrInvalidPageToken
	}
	return pageCursor{TS: time.Unix(0, nanos).UTC(), ID: string(raw[sep+1:])}, nil
}

// optionalPageCursor decodes a possibly-empty token. An empty token means "first
// page" and yields a nil cursor; anything non-empty must decode or the request
// fails, so a caller never receives a silent restart dressed up as a full listing.
func optionalPageCursor(token string) (*pageCursor, error) {
	if token == "" {
		return nil, nil
	}
	c, err := decodePageCursor(token)
	if err != nil {
		return nil, err
	}
	return &c, nil
}

// cursorArgs expands a cursor (or its absence) into the three values every
// paginated listing binds. When there is no cursor the guard is false and the
// statement's predicate short-circuits to TRUE, so a first page is byte-identical
// to the pre-pagination behavior.
//
// It returns VALUES rather than a params map on purpose. The STATIC tenancy guard
// parses each `spanner.Statement` literal and checks that every clamp named in the
// SQL is bound in the Params map it can SEE — a map assembled by a helper is
// opaque to it, so building params that way would silently forfeit the guard on
// exactly the statements that just grew a caller-influenced predicate.
func cursorArgs(c *pageCursor) (bool, time.Time, string) {
	if c == nil {
		return false, time.Unix(0, 0).UTC(), ""
	}
	return true, c.TS, c.ID
}

// inspectVectorsStmt lists stored chunks (content only — Embedding is never
// selected), newest-first, clamped to the slice. lim is bound verbatim; callers
// that paginate pass pageSize+1 and truncate, which is how "more rows remain" is
// detected without a second count query (the Store.ListAgents pattern).
//
// The keyset predicate is the OR form rather than a row-value comparison because
// the sort mixes directions (CreatedAt DESC, ChunkId ASC) and no tuple comparison
// expresses that. It is AND-ed onto the tenant/agent clamp, never in place of it.
func inspectVectorsStmt(entID string, sc ScopeSet, lim int64, cur *pageCursor) spanner.Statement {
	hasCur, afterTs, afterID := cursorArgs(cur)
	return spanner.Statement{
		SQL: `SELECT ChunkId, RawContent, CreatedAt, Truncated, TokenCount,
			ValidAt, InvalidAt, AssertedAt, ExpiredAt
			FROM AgentVectorContext
			WHERE EnterpriseId = @entId AND AgentInstanceId = @agentId
			  AND (NOT @hasCursor
			       OR CreatedAt < @afterTs
			       OR (CreatedAt = @afterTs AND ChunkId > @afterId))
			ORDER BY CreatedAt DESC, ChunkId
			LIMIT @lim`,
		Params: map[string]any{
			"entId": entID, "agentId": sc.clamp(), "lim": lim,
			"hasCursor": hasCur, "afterTs": afterTs, "afterId": afterID,
		},
	}
}

// inspectNodesStmt lists stored graph nodes, clamped to the slice and ordered
// newest-touched-first (UpdatedAt DESC, NodeId as a stable tiebreaker) so a
// bounded listing surfaces the most recently written rows. limit is clamped to
// [1, 500] (default 100).
func inspectNodesStmt(entID string, sc ScopeSet, lim int64, cur *pageCursor) spanner.Statement {
	hasCur, afterTs, afterID := cursorArgs(cur)
	return spanner.Statement{
		SQL: `SELECT NodeId, Label, NodeType, Properties, UpdatedAt
			FROM GraphNodes
			WHERE EnterpriseId = @entId AND AgentInstanceId = @agentId
			  AND (NOT @hasCursor
			       OR UpdatedAt < @afterTs
			       OR (UpdatedAt = @afterTs AND NodeId > @afterId))
			ORDER BY UpdatedAt DESC, NodeId
			LIMIT @lim`,
		Params: map[string]any{
			"entId": entID, "agentId": sc.clamp(), "lim": lim,
			"hasCursor": hasCur, "afterTs": afterTs, "afterId": afterID,
		},
	}
}

// inspectEdgesStmt lists stored graph edges, clamped to the slice and ordered
// newest-touched-first (UpdatedAt DESC, EdgeId as a stable tiebreaker). limit is
// clamped to [1, 500] (default 100).
func inspectEdgesStmt(entID string, sc ScopeSet, lim int64, cur *pageCursor) spanner.Statement {
	hasCur, afterTs, afterID := cursorArgs(cur)
	return spanner.Statement{
		SQL: `SELECT EdgeId, SourceNodeId, TargetNodeId, RelationshipType, Properties, UpdatedAt,
			  ValidAt, InvalidAt
			FROM GraphEdges
			WHERE EnterpriseId = @entId AND AgentInstanceId = @agentId
			  AND (NOT @hasCursor
			       OR UpdatedAt < @afterTs
			       OR (UpdatedAt = @afterTs AND EdgeId > @afterId))
			ORDER BY UpdatedAt DESC, EdgeId
			LIMIT @lim`,
		Params: map[string]any{
			"entId": entID, "agentId": sc.clamp(), "lim": lim,
			"hasCursor": hasCur, "afterTs": afterTs, "afterId": afterID,
		},
	}
}

// Query-section result defaults, and the absolute backstop every query LIMIT is
// bounded by. The operative ceiling on a memory query's result count is the
// caller's tier maximum (Entitlements.MaxQueryResults), applied by queryClamp
// below — these are not it. queryHardMaxLimit exists only so that a tier
// declaring an Unlimited or misconfigured maximum can never reach a LIMIT clause
// unbounded; it is set at the largest value any tier declares, so it binds no
// legitimate caller.
const (
	semanticDefaultLimit int64 = 10
	logDefaultLimit      int64 = 50
	queryHardMaxLimit    int64 = 2000
)

// queryClamp carries the caller's tier and that tier's query-result maximum, so
// QueryMemory resolves the plan bound once per request and the statement builders
// stay pure functions of their arguments.
type queryClamp struct {
	tier entitlements.Tier
	max  int64
}

// resolveQueryClamp reads the caller's resolved entitlements off ctx. A context
// carrying no entitlement state (an internal caller, or auth disabled in dev)
// yields the backstop as the maximum, which is the pre-existing behavior of
// bounding by a fixed ceiling rather than an accidental "unlimited".
func resolveQueryClamp(ctx context.Context) queryClamp {
	st, ok := entitlements.From(ctx)
	if !ok {
		return queryClamp{max: queryHardMaxLimit}
	}
	return queryClamp{tier: st.Tier, max: st.Ent().MaxQueryResults}
}

// limit resolves one query section's caller-supplied limit: substitute def when
// unset and bound by the absolute backstop, then bound by the tier's maximum
// through the report-only switch so the clamp can be rolled out per limit. The
// tier clamp only ever lowers the value, so the result stays within the backstop.
func (qc queryClamp) limit(requested int32, def int64) int64 {
	lim := clampLimit(int64(requested), def, queryHardMaxLimit)
	return entitlements.ClampParam(entitlements.LimitQueryResults, qc.tier, lim, qc.max)
}

// clampLimit resolves a caller limit to [1, max], substituting def for <= 0.
func clampLimit(limit, def, max int64) int64 {
	lim := limit
	switch {
	case lim <= 0:
		lim = def
	case lim > max:
		lim = max
	}
	return lim
}

// InspectMemory lists each supplied section against ONE read snapshot so the
// result is internally consistent. When AsOf is set it is applied uniformly as
// the read timestamp. Every section is clamped to the (entID, scope) slice.
func (s *Store) InspectMemory(ctx context.Context, dbPath, entID string, sc ScopeSet, in *MemoryInspect) (*InspectResult, error) {
	if err := sc.requireSingle(); err != nil {
		return nil, err
	}
	dp, err := s.dp(ctx, dbPath)
	if err != nil {
		return nil, fmt.Errorf("data-plane client for %s: %w", dbPath, err)
	}
	txn := dp.ReadOnlyTransaction()
	if !in.AsOf.IsZero() {
		txn = txn.WithTimestampBound(spanner.ReadTimestamp(in.AsOf))
	}
	defer txn.Close()

	res := &InspectResult{}
	if in.Vectors != nil {
		cur, err := optionalPageCursor(in.Vectors.PageToken)
		if err != nil {
			return nil, err
		}
		lim := clampLimit(int64(in.Vectors.Limit), 50, 200)
		chunks, err := readChunks(ctx, txn, inspectVectorsStmt(entID, sc, lim+1, cur))
		if err != nil {
			return nil, err
		}
		if int64(len(chunks)) > lim {
			chunks = chunks[:lim]
			last := chunks[len(chunks)-1]
			res.NextChunkToken = encodePageCursor(last.UpdatedAt, last.ChunkID)
		}
		// Metadata for the listed chunks, batched and read in this same snapshot —
		// once per PAGE, not once per chunk. Runs after truncation so the over-fetched
		// probe row never costs a metadata read.
		if len(chunks) > 0 {
			ids := make([]string, 0, len(chunks))
			for _, c := range chunks {
				ids = append(ids, c.ChunkID)
			}
			meta, err := readItemMetadata(ctx, txn, chunkMetadataStmt(entID, sc, ids))
			if err != nil {
				return nil, err
			}
			for i := range chunks {
				if m, ok := meta[chunks[i].ChunkID]; ok {
					chunks[i].Metadata = m
				}
			}
		}
		res.Chunks = chunks
	}
	if in.Graph != nil {
		nodeCur, err := optionalPageCursor(in.Graph.NodePageToken)
		if err != nil {
			return nil, err
		}
		nodeLim := clampLimit(int64(in.Graph.NodeLimit), 100, 500)
		nodes, err := readNodes(ctx, txn, inspectNodesStmt(entID, sc, nodeLim+1, nodeCur))
		if err != nil {
			return nil, err
		}
		if int64(len(nodes)) > nodeLim {
			nodes = nodes[:nodeLim]
			last := nodes[len(nodes)-1]
			res.NextNodeToken = encodePageCursor(last.UpdatedAt, last.NodeID)
		}
		// Tags for the listed nodes, batched into this same snapshot and read AFTER
		// truncation, exactly as the chunk listing does it. Metadata rides with its
		// item: it is read by a separate statement keyed on the ids this page already
		// selected, so it cannot influence the keyset ordering or the exhaustion
		// indicator, and the over-fetched probe row costs no metadata read.
		if len(nodes) > 0 {
			ids := make([]string, 0, len(nodes))
			for _, n := range nodes {
				ids = append(ids, n.NodeID)
			}
			meta, err := readItemMetadata(ctx, txn, nodeMetadataStmt(entID, sc, ids))
			if err != nil {
				return nil, err
			}
			for i := range nodes {
				if m, ok := meta[nodes[i].NodeID]; ok {
					nodes[i].Metadata = m
				}
			}
		}
		res.Nodes = nodes

		edgeCur, err := optionalPageCursor(in.Graph.EdgePageToken)
		if err != nil {
			return nil, err
		}
		edgeLim := clampLimit(int64(in.Graph.EdgeLimit), 100, 500)
		edges, err := readEdges(ctx, txn, inspectEdgesStmt(entID, sc, edgeLim+1, edgeCur))
		if err != nil {
			return nil, err
		}
		if int64(len(edges)) > edgeLim {
			edges = edges[:edgeLim]
			last := edges[len(edges)-1]
			res.NextEdgeToken = encodePageCursor(last.UpdatedAt, last.EdgeID)
		}
		if len(edges) > 0 {
			ids := make([]string, 0, len(edges))
			for _, e := range edges {
				ids = append(ids, e.EdgeID)
			}
			meta, err := readItemMetadata(ctx, txn, edgeMetadataStmt(entID, sc, ids))
			if err != nil {
				return nil, err
			}
			for i := range edges {
				if m, ok := meta[edges[i].EdgeID]; ok {
					edges[i].Metadata = m
				}
			}
		}
		res.Edges = edges
	}
	if in.Log != nil {
		cur, err := optionalPageCursor(in.Log.PageToken)
		if err != nil {
			return nil, err
		}
		// Inspect is a bounded listing, not a memory query, so it keeps its own fixed
		// [1, 200] ceiling (default 50) rather than the caller's plan bound — exactly
		// the behavior it had before query results became a tier parameter.
		lim := clampLimit(int64(in.Log.Limit), 50, 200)
		// No metadata filters here, and not by omission: inspect ENUMERATES what a
		// workspace holds and takes no predicate of any kind, the same way it takes no
		// query anchor. Narrowing by tag is what the query section is for.
		steps, err := readLog(ctx, txn, logQueryStmt(entID, sc, lim+1, in.Log.Since, nil, cur), false)
		if err != nil {
			return nil, err
		}
		if int64(len(steps)) > lim {
			steps = steps[:lim]
			last := steps[len(steps)-1]
			res.NextLogToken = encodePageCursor(last.Timestamp, last.StepID)
		}
		// Tags for the listed steps, batched into this same snapshot and read AFTER
		// truncation, exactly as the chunk listing does it — so the over-fetched probe
		// row costs no metadata read, and so metadata rides with its item rather than
		// participating in the keyset order or the exhaustion indicator.
		if err := attachLogMetadata(ctx, txn, entID, sc, steps); err != nil {
			return nil, err
		}
		res.Log = steps
	}
	if ts, err := txn.Timestamp(); err == nil {
		res.ReadTimestamp = ts
	}
	return res, nil
}

func readChunks(ctx context.Context, txn *spanner.ReadOnlyTransaction, stmt spanner.Statement) ([]ChunkInfo, error) {
	glog.Infof("[spanner] readChunks entId=%v agentId=%v lim=%v",
		stmt.Params["entId"], stmt.Params["agentId"], stmt.Params["lim"])
	iter := txn.Query(ctx, stmt)
	defer iter.Stop()
	var out []ChunkInfo
	for {
		row, err := iter.Next()
		if errors.Is(err, iterator.Done) {
			break
		}
		if err != nil {
			return nil, err
		}
		var c ChunkInfo
		var content spanner.NullString
		var truncated spanner.NullBool
		var tokenCount spanner.NullInt64
		var validAt, invalidAt, assertedAt, expiredAt spanner.NullTime
		if err := row.Columns(&c.ChunkID, &content, &c.UpdatedAt, &truncated, &tokenCount,
			&validAt, &invalidAt, &assertedAt, &expiredAt); err != nil {
			return nil, err
		}
		c.RawContent = content.StringVal
		c.Truncated = boolPtrFromNull(truncated)
		c.TokenCount = int64PtrFromNull(tokenCount)
		c.ValidAt = timePtrFromNull(validAt)
		c.InvalidAt = timePtrFromNull(invalidAt)
		c.AssertedAt = timePtrFromNull(assertedAt)
		c.ExpiredAt = timePtrFromNull(expiredAt)
		out = append(out, c)
	}
	return out, nil
}

// attachSemanticMetadata fills in each match's Metadata from one batched read over
// exactly the returned chunk ids, in the caller's transaction (hence snapshot). It
// is a no-op when nothing matched, so an empty result costs no extra statement.
func attachSemanticMetadata(ctx context.Context, txn *spanner.ReadOnlyTransaction, entID string, sc ScopeSet, matches []SemanticMatch) error {
	if len(matches) == 0 {
		return nil
	}
	ids := make([]string, 0, len(matches))
	for _, m := range matches {
		ids = append(ids, m.ChunkID)
	}
	if sc.Len() > 1 {
		meta, err := readItemMetadataMulti(ctx, txn, chunkMetadataMultiStmt(entID, sc, ids))
		if err != nil {
			return err
		}
		for i := range matches {
			if m, ok := meta[[2]string{matches[i].ScopeID, matches[i].ChunkID}]; ok {
				matches[i].Metadata = m
			}
		}
		return nil
	}
	meta, err := readItemMetadata(ctx, txn, chunkMetadataStmt(entID, sc, ids))
	if err != nil {
		return err
	}
	if len(meta) == 0 {
		return nil
	}
	for i := range matches {
		if m, ok := meta[matches[i].ChunkID]; ok {
			matches[i].Metadata = m
		}
	}
	return nil
}

// attachGraphRowMetadata adds each traversal element's tags to the row it appears
// in, under the binding name the element already uses plus `_metadata` — so a node
// bound to n0 gets `n0_metadata` beside its `n0_id`, and an edge bound to e0 gets
// `e0_metadata` beside its `e0_id`.
//
// TWO batched statements for the whole page, not one per row or per element: the ids
// are collected across every row first, deduplicated, and read once per kind. A
// traversal returning 50 rows of a 3-hop pattern therefore pays two statements, not
// three hundred.
//
// The row map has no fixed schema (the response carries it as a structured value
// keyed by gateway-assigned binding names), so adding a key is additive for callers
// by construction. An element with no tags gets no key rather than an empty map,
// which keeps an untagged traversal's rows exactly what they were.
//
// Multi-scope traversals are handled by the scope the row itself names: every
// element already projects `_scope` when the query spans several scopes, and node
// and edge ids are unique within a scope but not across them, so the pairing key is
// (scope, id) there and the bare id in the single-scope case.
func attachGraphRowMetadata(ctx context.Context, txn *spanner.ReadOnlyTransaction, entID string, sc ScopeSet, rows []GraphRow) error {
	if len(rows) == 0 {
		return nil
	}
	multi := sc.Len() > 1
	// One binding is one element's appearance in one row: which row it is in, the
	// alias it is bound to, its id, and (multi-scope only) the scope the row named
	// for it.
	type binding struct {
		row   GraphRow
		alias string
		id    string
		scope string
	}
	// Element kinds are told apart by the keys the builder emits: a node alias
	// carries `<alias>_id` and `<alias>_label`, an edge alias carries `<alias>_id`
	// and `<alias>_type`. Both are gateway-assigned, so neither can collide with
	// caller data.
	var nodes, edges []binding
	nodeIDs, edgeIDs := map[string]bool{}, map[string]bool{}
	for _, r := range rows {
		for k, v := range r {
			alias, ok := strings.CutSuffix(k, "_id")
			if !ok {
				continue
			}
			id, _ := v.(string)
			if id == "" {
				continue
			}
			b := binding{row: r, alias: alias, id: id}
			if multi {
				b.scope, _ = r[alias+"_scope"].(string)
			}
			if _, isEdge := r[alias+"_type"]; isEdge {
				edges, edgeIDs[id] = append(edges, b), true
			} else {
				nodes, nodeIDs[id] = append(nodes, b), true
			}
		}
	}

	attach := func(binds []binding, ids map[string]bool, single, set spanner.Statement) error {
		if len(ids) == 0 {
			return nil
		}
		var meta map[string]map[string]string
		var multiMeta map[[2]string]map[string]string
		var err error
		if multi {
			multiMeta, err = readItemMetadataMulti(ctx, txn, set)
		} else {
			meta, err = readItemMetadata(ctx, txn, single)
		}
		if err != nil {
			return err
		}
		for _, b := range binds {
			m, ok := meta[b.id]
			if multi {
				m, ok = multiMeta[[2]string{b.scope, b.id}]
			}
			if ok {
				b.row[b.alias+"_metadata"] = rowMetadata(m)
			}
		}
		return nil
	}

	nodeList, edgeList := keysOf(nodeIDs), keysOf(edgeIDs)
	if err := attach(nodes, nodeIDs,
		nodeMetadataStmt(entID, sc, nodeList),
		nodeMetadataMultiStmt(entID, sc, nodeList)); err != nil {
		return err
	}
	return attach(edges, edgeIDs,
		edgeMetadataStmt(entID, sc, edgeList),
		edgeMetadataMultiStmt(entID, sc, edgeList))
}

// rowMetadata widens a tag set into the row's own value type.
//
// It is `map[string]any` and not `map[string]string` because a graph row is carried
// to the caller through `structpb.NewStruct`, which recurses into
// `map[string]interface{}` and REFUSES `map[string]string` outright. Returning the
// typed map here would compile, pass every store test, and fail at the gateway the
// first time a traversal matched a tagged element.
func rowMetadata(m map[string]string) map[string]any {
	out := make(map[string]any, len(m))
	for k, v := range m {
		out[k] = v
	}
	return out
}

// keysOf returns a set's members in sorted order, so the bound id array is
// deterministic and two identical traversals produce identical parameters.
func keysOf(set map[string]bool) []string {
	out := make([]string, 0, len(set))
	for k := range set {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// attachLogMetadata fills in each step's Metadata from one batched read over
// exactly the returned step ids, in the caller's transaction (hence snapshot). It
// mirrors attachSemanticMetadata, including the multi-scope split: step ids are
// unique within a scope and not across them, so a multi-scope read pairs on the
// (scope, step) key the set-valued statement carries rather than on the id alone.
//
// A no-op when nothing was returned, so an empty log costs no extra statement.
func attachLogMetadata(ctx context.Context, txn *spanner.ReadOnlyTransaction, entID string, sc ScopeSet, steps []LogStep) error {
	if len(steps) == 0 {
		return nil
	}
	ids := make([]string, 0, len(steps))
	for _, s := range steps {
		ids = append(ids, s.StepID)
	}
	if sc.Len() > 1 {
		meta, err := readItemMetadataMulti(ctx, txn, stepMetadataMultiStmt(entID, sc, ids))
		if err != nil {
			return err
		}
		for i := range steps {
			if m, ok := meta[[2]string{steps[i].ScopeID, steps[i].StepID}]; ok {
				steps[i].Metadata = m
			}
		}
		return nil
	}
	meta, err := readItemMetadata(ctx, txn, stepMetadataStmt(entID, sc, ids))
	if err != nil {
		return err
	}
	for i := range steps {
		if m, ok := meta[steps[i].StepID]; ok {
			steps[i].Metadata = m
		}
	}
	return nil
}

// chunkMetadataMultiStmt is the set-valued form of chunkMetadataStmt, selecting
// each metadata row's OWNING SCOPE alongside it.
//
// The scope has to come back because chunk ids are unique within a scope and not
// across them: two scopes in one query can each hold a chunk called "c1", and a
// statement that returned only (ChunkId, Key, Value) could not say whose metadata
// it read. Correlating in SQL is not available (see ErrMultiScopeFilters), so the
// pairing is done in Go, on the (scope, chunk) key the rows now carry.
func chunkMetadataMultiStmt(entID string, sc ScopeSet, chunkIDs []string) spanner.Statement {
	return spanner.Statement{
		SQL: `SELECT AgentInstanceId, ChunkId, Key, Value
			FROM AgentVectorMeta
			WHERE EnterpriseId = @entId AND AgentInstanceId IN UNNEST(@agentId)
			  AND ChunkId IN UNNEST(@chunkIds)`,
		Params: map[string]any{"entId": entID, "agentId": sc.clamp(), "chunkIds": chunkIDs},
	}
}

// readItemMetadataMulti reads the set-valued metadata rows into a map keyed by
// scope AND item id, so an item is only ever paired with metadata from its own
// scope. Kind-agnostic like its single-scope counterpart: it reads the statement's
// first two columns as (scope, item), which every kind's multi statement selects in
// that order.
func readItemMetadataMulti(ctx context.Context, txn *spanner.ReadOnlyTransaction, stmt spanner.Statement) (map[[2]string]map[string]string, error) {
	glog.Infof("[spanner] readItemMetadataMulti entId=%v agentId=%v",
		stmt.Params["entId"], stmt.Params["agentId"])
	iter := txn.Query(ctx, stmt)
	defer iter.Stop()
	out := map[[2]string]map[string]string{}
	for {
		row, err := iter.Next()
		if errors.Is(err, iterator.Done) {
			break
		}
		if err != nil {
			return nil, err
		}
		var scopeID, itemID, key string
		var val spanner.NullString
		if err := row.Columns(&scopeID, &itemID, &key, &val); err != nil {
			return nil, err
		}
		k := [2]string{scopeID, itemID}
		if out[k] == nil {
			out[k] = map[string]string{}
		}
		out[k][key] = val.StringVal
	}
	return out, nil
}

// chunksWithMetadata returns the ids of the chunks in a commit that carry a
// metadata set (nil map = "leave metadata alone" is not a case: the service sends
// nil only when the caller sent no map at all, and an explicitly empty map clears
// the set).
func chunksWithMetadata(vs []VectorUpsert) []string {
	var out []string
	for _, v := range vs {
		if v.Metadata != nil {
			out = append(out, v.ChunkID)
		}
	}
	return out
}

// nodesWithMetadata / edgesWithMetadata are chunksWithMetadata for the graph kinds,
// on the same nil-versus-empty rule: a nil map is "the caller sent none, leave the
// set alone" and an explicitly empty map clears it. Both return nil for a commit
// that tags nothing, which is what keeps the existing-keys read off an untagged
// commit entirely.
//
// There is no stepsWithMetadata: a commit carries at most one log step, and a step
// is append-only, so its metadata needs no existing-keys read at all.
func nodesWithMetadata(ns []GraphNodeWrite) []string {
	var out []string
	for _, n := range ns {
		if n.Metadata != nil {
			out = append(out, n.NodeID)
		}
	}
	return out
}

// graphNodeColumns builds the column list and values for one node's
// InsertOrUpdate. storedClass is the class the node ALREADY carries, empty when
// it carries none or does not exist yet.
//
// NodeType is ASSIGN-ONCE, so it is named only when this commit supplies a class
// AND the node does not already hold one (add-memory-ontology). Both halves of
// that condition are doing work, and OMITTING THE COLUMN is the mechanism for
// both: a commit supplying no class must leave an existing class alone, and a
// commit supplying one for an already-classified node must not replace it.
// InsertOrUpdate preserves any column absent from this list, so in both cases the
// answer is to say nothing rather than to write back what is already there.
// Writing the stored value back would be equivalent today and would quietly
// become last-write-wins the moment someone misread the map.
//
// A later write supplying a DIFFERENT class is not an error: the commit succeeds,
// every other mutable field is replaced as usual, and the node keeps the class
// from its first classified write. A class disagreement is model or caller
// disagreement rather than a change in the world, so it carries no valid time and
// there is no window in which the prior class could stay queryable.
//
// It is a separate function so TestGraphNodeColumnsUnclassifiedIsUnchanged can
// assert the no-class column list EXACTLY, which is the provable half of design
// D7. Asserting it through a commit would prove the rows came out right without
// proving the statement was the same one.
func graphNodeColumns(entID, agentID string, n GraphNodeWrite, storedClass string) ([]string, []any) {
	cols := []string{"EnterpriseId", "AgentInstanceId", "NodeId", "Label", "Properties", "UpdatedAt"}
	vals := []any{entID, agentID, n.NodeID, n.Label, nullJSONMap(n.Properties), spanner.CommitTimestamp}
	if n.NodeType != "" && storedClass == "" {
		cols = append(cols, "NodeType")
		vals = append(vals, n.NodeType)
	}
	return cols, vals
}

// nodesWithClass names the nodes whose commit supplies an entity class, which are
// the only ones the assign-once pre-read needs to ask about. A commit carrying no
// class anywhere returns nil here, and the pre-read is then never issued: that is
// what keeps the no-vocabulary path byte-identical to what it was.
func nodesWithClass(ns []GraphNodeWrite) []string {
	var out []string
	for _, n := range ns {
		if n.NodeType != "" {
			out = append(out, n.NodeID)
		}
	}
	return out
}

// readNodeClasses reports which of the named nodes ALREADY carry a class, and
// what it is. A node present with a NULL class is deliberately absent from the
// result, because assign-once blocks value-to-different-value and permits
// NULL-to-value: an unclassified node is still classifiable, so it must read the
// same as a node that does not exist yet.
func readNodeClasses(ctx context.Context, txn *spanner.ReadWriteTransaction, stmt spanner.Statement) (map[string]string, error) {
	iter := txn.Query(ctx, stmt)
	defer iter.Stop()
	out := map[string]string{}
	for {
		row, err := iter.Next()
		if errors.Is(err, iterator.Done) {
			break
		}
		if err != nil {
			return nil, err
		}
		var id string
		var class spanner.NullString
		if err := row.Columns(&id, &class); err != nil {
			return nil, err
		}
		if !class.Valid || class.StringVal == "" {
			continue
		}
		out[id] = class.StringVal
	}
	return out, nil
}

func edgesWithMetadata(es []GraphEdgeWrite) []string {
	var out []string
	for _, e := range es {
		if e.Metadata != nil {
			out = append(out, e.EdgeID)
		}
	}
	return out
}

// commitChunkIDs returns the ids of the chunks a commit carries, in commit order,
// across BOTH write paths. The assertion start is stamped on every chunk write
// regardless of who produced the vector (add-temporal-vectors), so this deliberately
// does not distinguish generated from caller-supplied: a bring-your-own-vector chunk
// with no assertion start would be a hole in the transaction-time timeline exactly
// like a generated one.
func commitChunkIDs(vs []VectorUpsert) []string {
	if len(vs) == 0 {
		return nil
	}
	out := make([]string, 0, len(vs))
	for _, v := range vs {
		out = append(out, v.ChunkID)
	}
	return out
}

// commitEdgeIDs returns the ids of the edges a commit carries, in commit order.
// Empty (nil) when the commit carries no edges, which is what lets the assertion
// -start read be skipped entirely for a chunk-only or log-only commit.
func commitEdgeIDs(es []GraphEdgeWrite) []string {
	if len(es) == 0 {
		return nil
	}
	out := make([]string, 0, len(es))
	for _, e := range es {
		out = append(out, e.EdgeID)
	}
	return out
}

// priorEdgeIDs / priorChunkIDs name the assertions a commit's supersession section
// retires, so their presence can be confirmed in one batched read.
func priorEdgeIDs(ss []EdgeSupersession) []string {
	if len(ss) == 0 {
		return nil
	}
	out := make([]string, 0, len(ss))
	for _, s := range ss {
		out = append(out, s.PriorEdgeID)
	}
	return out
}

func priorChunkIDs(ss []ChunkSupersession) []string {
	if len(ss) == 0 {
		return nil
	}
	out := make([]string, 0, len(ss))
	for _, s := range ss {
		out = append(out, s.PriorChunkID)
	}
	return out
}

// replacementEdgeIDs / replacementChunkIDs name the rows a supersession section
// INSERTS, so their absence can be confirmed in the same batched read that
// confirms the priors are present.
func replacementEdgeIDs(ss []EdgeSupersession) []string {
	if len(ss) == 0 {
		return nil
	}
	out := make([]string, 0, len(ss))
	for _, s := range ss {
		out = append(out, s.NewEdge.EdgeID)
	}
	return out
}

func replacementChunkIDs(ss []ChunkSupersession) []string {
	if len(ss) == 0 {
		return nil
	}
	out := make([]string, 0, len(ss))
	for _, s := range ss {
		out = append(out, s.NewChunk.ChunkID)
	}
	return out
}

// readExistingIDs reports which of the named ids exist in the caller's slice.
//
// Keyed reads, not a statement: every key carries the (entID, agentID) prefix, so
// the clamp is structural here rather than a predicate that could be omitted, and
// a miss can never be a cross-slice touch. One read for all ids, because a
// supersession-heavy commit should not pay a round trip per prior.
func readExistingIDs(ctx context.Context, txn *spanner.ReadWriteTransaction, table, idCol, entID, agentID string, ids []string) (map[string]struct{}, error) {
	keys := make([]spanner.KeySet, 0, len(ids))
	for _, id := range ids {
		keys = append(keys, spanner.Key{entID, agentID, id})
	}
	found := make(map[string]struct{}, len(ids))
	it := txn.Read(ctx, table, spanner.KeySets(keys...), []string{idCol})
	defer it.Stop()
	for {
		row, err := it.Next()
		if err == iterator.Done {
			return found, nil
		}
		if err != nil {
			return nil, err
		}
		var id string
		if err := row.Columns(&id); err != nil {
			return nil, err
		}
		found[id] = struct{}{}
	}
}

// assertionStart decides the transaction-time start a mutation carries: the value
// the row already has if the in-transaction read found one (assign-once: this is
// a re-commit of an existing assertion), and the commit timestamp otherwise (this
// commit is the one creating the row).
//
// This is the whole partition rule, kept in one place and free of Spanner so it is
// unit-testable: existing ids preserve, unknown ids stamp. A nil map (no ids read,
// or none found) therefore stamps everything, which is the correct answer for a
// commit whose rows are all new.
//
// Shared by edges (GraphEdges.CreatedAt, fix-edge-assertion-start) and chunks
// (AgentVectorContext.AssertedAt, add-temporal-vectors) rather than written twice:
// the rule is the same rule, and two copies of it could drift into two answers to
// "when was this asserted".
func assertionStart(existing map[string]time.Time, id string) any {
	if prior, ok := existing[id]; ok {
		return prior
	}
	return spanner.CommitTimestamp
}

// readAssertionStarts reads the existing transaction-time start of each id in the
// commit, inside the COMMIT's read-write transaction (like readChunkMetadataKeys
// and unlike the read-only readers below). Ids with no row are simply absent from
// the result, and that absence is what marks them new.
//
// The statement supplies which table and column; this decodes the (id, timestamp)
// pairs. A NULL start is skipped rather than trusted, so a row that somehow lacks
// one is treated as new and stamped, never written back as a zero time. For chunks
// that case is reachable rather than theoretical: AgentVectorContext.AssertedAt is
// nullable and every chunk written before add-temporal-vectors has no value in it.
//
// present is every id the read FOUND, with or without a start, and answers a
// different question: whether the row exists at all. The scope volume counter needs
// that one (add-scope-volume-bounds), because a pre-temporal chunk with a NULL start
// is absent from starts yet already occupies a row, and counting it as new would
// inflate the count on every re-commit.
func readAssertionStarts(ctx context.Context, txn *spanner.ReadWriteTransaction, stmt spanner.Statement) (starts map[string]time.Time, present map[string]struct{}, err error) {
	iter := txn.Query(ctx, stmt)
	defer iter.Stop()
	starts, present = map[string]time.Time{}, map[string]struct{}{}
	for {
		row, err := iter.Next()
		if errors.Is(err, iterator.Done) {
			break
		}
		if err != nil {
			return nil, nil, err
		}
		var id string
		var asserted spanner.NullTime
		if err := row.Columns(&id, &asserted); err != nil {
			return nil, nil, err
		}
		present[id] = struct{}{}
		if !asserted.Valid {
			continue
		}
		starts[id] = asserted.Time
	}
	return starts, present, nil
}

// readItemMetadataKeys reads the EXISTING metadata keys per item inside the
// commit's read-write transaction, so the write path can delete exactly the keys
// the caller dropped (see the replace-semantics note in CommitMemory).
//
// Kind-agnostic: it reads whatever statement it is given, keying on that
// statement's first selected column. That is what lets one reader serve chunks,
// nodes, and edges — the shapes are identical because the tables are.
func readItemMetadataKeys(ctx context.Context, txn *spanner.ReadWriteTransaction, stmt spanner.Statement) (map[string][]string, error) {
	iter := txn.Query(ctx, stmt)
	defer iter.Stop()
	out := map[string][]string{}
	for {
		row, err := iter.Next()
		if errors.Is(err, iterator.Done) {
			break
		}
		if err != nil {
			return nil, err
		}
		var itemID, key string
		var val spanner.NullString
		if err := row.Columns(&itemID, &key, &val); err != nil {
			return nil, err
		}
		out[itemID] = append(out[itemID], key)
	}
	return out, nil
}

// readItemMetadata reads metadata for a set of items as itemID -> key -> value, for
// attaching to query results and inspect listings. Kind-agnostic on the same terms
// as readItemMetadataKeys: it keys on the statement's first selected column, so one
// reader serves chunks, nodes, edges, and log steps.
func readItemMetadata(ctx context.Context, txn *spanner.ReadOnlyTransaction, stmt spanner.Statement) (map[string]map[string]string, error) {
	iter := txn.Query(ctx, stmt)
	defer iter.Stop()
	out := map[string]map[string]string{}
	for {
		row, err := iter.Next()
		if errors.Is(err, iterator.Done) {
			break
		}
		if err != nil {
			return nil, err
		}
		var itemID, key string
		var val spanner.NullString
		if err := row.Columns(&itemID, &key, &val); err != nil {
			return nil, err
		}
		if out[itemID] == nil {
			out[itemID] = map[string]string{}
		}
		out[itemID][key] = val.StringVal
	}
	return out, nil
}

// readTruncatedChunkIDs runs truncatedChunksStmt inside the COMMIT's read-write
// transaction (not a read-only one like the readers above), because it has to see
// the managed-embedding upsert's own uncommitted DML writes — that is what allows
// truncation to be reported, or to abort the commit, before anything is durable.
func readTruncatedChunkIDs(ctx context.Context, txn *spanner.ReadWriteTransaction, stmt spanner.Statement) ([]string, error) {
	iter := txn.Query(ctx, stmt)
	defer iter.Stop()
	var out []string
	for {
		row, err := iter.Next()
		if errors.Is(err, iterator.Done) {
			break
		}
		if err != nil {
			return nil, err
		}
		var id string
		if err := row.Columns(&id); err != nil {
			return nil, err
		}
		out = append(out, id)
	}
	return out, nil
}

func readNodes(ctx context.Context, txn *spanner.ReadOnlyTransaction, stmt spanner.Statement) ([]GraphNodeRow, error) {
	glog.Infof("[spanner] readNodes entId=%v agentId=%v lim=%v",
		stmt.Params["entId"], stmt.Params["agentId"], stmt.Params["lim"])
	iter := txn.Query(ctx, stmt)
	defer iter.Stop()
	var out []GraphNodeRow
	for {
		row, err := iter.Next()
		if errors.Is(err, iterator.Done) {
			break
		}
		if err != nil {
			return nil, err
		}
		var n GraphNodeRow
		var label, class spanner.NullString
		var props spanner.NullJSON
		if err := row.Columns(&n.NodeID, &label, &class, &props, &n.UpdatedAt); err != nil {
			return nil, err
		}
		n.Label = label.StringVal
		n.NodeType = class.StringVal
		n.Properties = mapFromNullJSON(props)
		out = append(out, n)
	}
	return out, nil
}

func readEdges(ctx context.Context, txn *spanner.ReadOnlyTransaction, stmt spanner.Statement) ([]GraphEdgeRow, error) {
	glog.Infof("[spanner] readEdges entId=%v agentId=%v lim=%v",
		stmt.Params["entId"], stmt.Params["agentId"], stmt.Params["lim"])
	iter := txn.Query(ctx, stmt)
	defer iter.Stop()
	var out []GraphEdgeRow
	for {
		row, err := iter.Next()
		if errors.Is(err, iterator.Done) {
			break
		}
		if err != nil {
			return nil, err
		}
		var e GraphEdgeRow
		var rt spanner.NullString
		var props spanner.NullJSON
		var validAt, invalidAt spanner.NullTime
		if err := row.Columns(&e.EdgeID, &e.SourceNodeID, &e.TargetNodeID, &rt, &props, &e.UpdatedAt, &validAt, &invalidAt); err != nil {
			return nil, err
		}
		e.RelationshipType = rt.StringVal
		e.Properties = mapFromNullJSON(props)
		e.ValidAt = timePtrFromNull(validAt)
		e.InvalidAt = timePtrFromNull(invalidAt)
		out = append(out, e)
	}
	return out, nil
}
