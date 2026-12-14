package agentstore

import (
	"fmt"

	"github.com/alphauslabs/jennah/pkg/schemachk"
)

// DefaultEmbeddingDimensions is the platform-default managed-embedding output
// width used when a data-plane database's RegionConfig does not set one. 3072 is
// the default (full) output width of Vertex AI gemini-embedding-001 — Google's
// recommended text-embedding model (it supersedes the now-legacy text-embedding-004/005
// and text-multilingual-embedding-002 Gecko models). gemini-embedding-001 supports
// Matryoshka truncation to 3072/1536/768; a shared database uses the full 3072
// here (pre-normalized, so COSINE needs no extra normalization — a truncated width
// would). This value pins the AgentVectorContext.Embedding vector_length for a
// shared multi-tenant database; a dedicated database MAY override it (deferred to
// add-dedicated-instances). It MUST equal the width of the model registered by
// DataPlaneBaseDDL in the same database.
const DefaultEmbeddingDimensions = 3072

// EmbeddingModelName is the identifier of the shared Vertex text-embedding model
// (gemini-embedding-001) registered by DataPlaneBaseDDL in the data-plane
// database's default schema. Managed embedding invokes it via ML.PREDICT(MODEL
// EmbeddingModel, ...). It is a Jennah-owned identifier, never derived from caller
// input.
const EmbeddingModelName = "EmbeddingModel"

// ControlPlaneDDL is the routing/index directory in MainDB, applied by
// `jennah migrate` alongside the auth schema. AgentDirectory maps an agent to
// its home region (so a request can be routed by AgentInstanceId) and doubles
// as the read model for Get/List — it denormalizes the workspace's name, status,
// and creation time so those reads never cross into the data plane. The
// authoritative workspace row (and the cascade parent for memory) is the
// data-plane AgentInstances row created by DataPlaneSchemaDDL.
//
// Keyed by (EnterpriseId, AgentInstanceId) so an enterprise's agents form a
// contiguous key range (ListAgents is a prefix scan) and an AgentInstanceId is
// only ever addressable under its owning enterprise.
var ControlPlaneDDL = []string{
	`CREATE TABLE IF NOT EXISTS AgentDirectory (
		EnterpriseId    STRING(64)  NOT NULL,
		AgentInstanceId STRING(128) NOT NULL,
		AgentName       STRING(256),
		Region          STRING(32)  NOT NULL,
		Status          STRING(16)  NOT NULL,
		CreatedAt       TIMESTAMP   NOT NULL OPTIONS (allow_commit_timestamp=true),
	) PRIMARY KEY (EnterpriseId, AgentInstanceId)`,

	// UpdatedAt/DeletedAt feed the control-plane cache poller
	// (add-controlplane-cache): UpdatedAt is a commit-timestamp stamped on every
	// directory write so the leader can poll `WHERE UpdatedAt > watermark`, and
	// DeletedAt is a nullable tombstone so DestroyAgent (which now soft-deletes)
	// is visible to the poller as a delete delta rather than the row vanishing.
	// Added additively (existing rows backfilled once at migrate time).
	`ALTER TABLE AgentDirectory ADD COLUMN IF NOT EXISTS UpdatedAt TIMESTAMP OPTIONS (allow_commit_timestamp=true)`,
	`ALTER TABLE AgentDirectory ADD COLUMN IF NOT EXISTS DeletedAt TIMESTAMP`,

	// ScopeKind (add-memory-scopes) is a PROJECTION of the authoritative data-plane
	// AgentInstances.ScopeKind, written in the same act that records the region pin.
	//
	// The kind cannot live only in the data plane. It selects which selector
	// namespace authorizes a request, aclmw runs before any data-plane statement,
	// and the data-plane database that holds the authoritative row is chosen by the
	// very routing decision the kind participates in, so a kind read from the data
	// plane is a read whose target is not yet known, and for a scope homed in
	// another region it is a cross-region round trip in front of every memory
	// request. Here it rides along in a directory lookup that already happens.
	//
	// Copying it is safe because kind is fixed at creation: the projection can never
	// be contradicted by a later write, needs no invalidation, and cannot be stale in
	// any way that matters. The ONE case immutability does not cover is a RECLAIMED
	// id: a destroyed scope's directory row is tombstoned, not removed, and a
	// re-created id resurrects it, so ScopeKind must be in InsertAgent's resurrect
	// map or the row would keep the previous occupant's kind. See InsertAgent.
	//
	// Nullable, read as 'agent' when absent, for the same reason as the data-plane
	// column.
	`ALTER TABLE AgentDirectory ADD COLUMN IF NOT EXISTS ScopeKind STRING(16)`,

	// Memory-formation usage (add-memory-cognition): one row per formation that
	// wrote something, for the formation ceiling to count.
	//
	// ON THE CONTROL PLANE, unlike everything else formation touches, because the
	// ceiling it feeds is PER ENTERPRISE and an enterprise's scopes may live in
	// several regions. A per-region count would bound each region separately, which
	// is a looser bound than the one the entitlement declares, and it would be loose
	// in the expensive direction. This is the same shape every other enterprise-wide
	// ceiling uses: a control-plane table counted over a key range.
	//
	// A ROW PER FORMATION rather than a monthly counter, because report-only mode
	// exists to produce a usage DISTRIBUTION and a bare counter has none. Rolling it
	// up once the number is chosen is a later, cheaper change than reconstructing a
	// distribution nobody kept.
	//
	// Keyed (EnterpriseId, CreatedAt DESC, FormationId), so "this enterprise's
	// formations since the start of the month" is a key-range scan needing no
	// secondary index. EnterpriseId leads, so a commit timestamp in the key spreads
	// writes across enterprises rather than hotspotting one split.
	//
	// IT CARRIES A RETENTION POLICY, unlike AgentFormationKeys, and the difference is
	// what each row promises. A formation-key row answers "was this formation already
	// carried out", which the spec promises without qualification, so it may not
	// expire. A usage row is metering: nothing is promised about it beyond the
	// current billing window, and 13 months is enough to compare a month against the
	// same month last year.
	`CREATE TABLE IF NOT EXISTS AgentFormationUsage (
		EnterpriseId STRING(64)  NOT NULL,
		CreatedAt    TIMESTAMP   NOT NULL OPTIONS (allow_commit_timestamp=true),
		FormationId  STRING(128) NOT NULL,
		ScopeId      STRING(128) NOT NULL,
		Region       STRING(32),
	) PRIMARY KEY (EnterpriseId, CreatedAt DESC, FormationId),
	  ROW DELETION POLICY (OLDER_THAN(CreatedAt, INTERVAL 400 DAY))`,

	// Formation token usage (add-formation-token-metering): one row per formation
	// that received at least one model response, carrying the model-reported input
	// and output token counts summed across its calls.
	//
	// A SIBLING of AgentFormationUsage rather than columns on it, because the two
	// tables answer different questions. The meter rows only formations that
	// COMMITTED, and the formation ceiling counts its rows, so empty formations are
	// deliberately absent. Those formations, and the ones that failed after a model
	// call, still spent tokens. Putting tokens on the meter would either miss exactly
	// those formations or start charging callers for formations that stored nothing.
	// The meter says what the caller is entitled to; this table says what the
	// platform spent. Nothing reads this table to enforce anything.
	//
	// Same key, plane and retention as the meter, for the same reasons: an
	// enterprise's scopes span regions, so a per-enterprise total is one key-range
	// scan here rather than a fan-out, and destroying a scope does not cascade into
	// its token history.
	//
	// FormationId is a UUID the handler generates before the formation runs, since a
	// failed or empty formation has no commit timestamp to name it by. CommittedAt is
	// that commit timestamp when there was one, and joins to the receipt's
	// commit_timestamp and to AgentFormationUsage.FormationId (its RFC 3339 form).
	// NULL means the formation stored nothing or failed.
	//
	// InputTokens and OutputTokens are never added together: they are priced
	// differently. OutputTokens includes reasoning tokens, which are billed as
	// output. A response the model layer rejected (blocked, no answer, cut off at its
	// output limit) still counts what it reported. Model is the region's configured
	// model at call time, unnormalised, which is what the price list keys on.
	//
	// CallerKind is 'user' or 'api_key', and CallerId is the user id or the API key's
	// OWN id (never the key's creator). A key's label and creator are a join on
	// ApiKeys.KeyId, which revocation does not delete.
	//
	// Query shapes (no secondary index; each scans the enterprise's range):
	//
	//	-- per scope
	//	SELECT ScopeId, SUM(InputTokens), SUM(OutputTokens) FROM AgentFormationTokens
	//	WHERE EnterpriseId = @ent AND CreatedAt >= @since GROUP BY ScopeId
	//
	//	-- per agent (scopes that are agents)
	//	SELECT d.AgentInstanceId, SUM(t.InputTokens), SUM(t.OutputTokens)
	//	FROM AgentFormationTokens t JOIN AgentDirectory d
	//	  ON d.EnterpriseId = t.EnterpriseId AND d.AgentInstanceId = t.ScopeId
	//	WHERE t.EnterpriseId = @ent AND t.CreatedAt >= @since GROUP BY d.AgentInstanceId
	//
	//	-- per caller, per model
	//	SELECT CallerKind, CallerId, Model, SUM(InputTokens), SUM(OutputTokens)
	//	FROM AgentFormationTokens WHERE EnterpriseId = @ent AND CreatedAt >= @since
	//	GROUP BY CallerKind, CallerId, Model
	//
	// Attribution caveats a reader of those totals needs:
	//   - ScopeId is the scope WRITTEN to, not who asked. Formation into a subject
	//     scope lands against that subject scope; the caller columns answer "who".
	//   - A destroyed scope's id can be reclaimed, and the new occupant's rows share
	//     its ScopeId. A per-scope total across a reclaim must split at the scope's
	//     AgentDirectory.CreatedAt.
	//   - Counts are what the model REPORTED. A call abandoned at its bound, or a
	//     transport failure after generation began, may be billed with nothing
	//     reported, so these totals can under-read the GCP billing export, which
	//     stays the ground truth. The gap measures abandoned spend.
	//   - Writes are best-effort, so a control-plane failure drops a row (logged).
	`CREATE TABLE IF NOT EXISTS AgentFormationTokens (
		EnterpriseId STRING(64)  NOT NULL,
		CreatedAt    TIMESTAMP   NOT NULL OPTIONS (allow_commit_timestamp=true),
		FormationId  STRING(64)  NOT NULL,
		ScopeId      STRING(128) NOT NULL,
		Region       STRING(32),
		Model        STRING(128) NOT NULL,
		CallerKind   STRING(16)  NOT NULL,
		CallerId     STRING(64)  NOT NULL,
		InputTokens  INT64       NOT NULL,
		OutputTokens INT64       NOT NULL,
		CommittedAt  TIMESTAMP,
	) PRIMARY KEY (EnterpriseId, CreatedAt DESC, FormationId),
	  ROW DELETION POLICY (OLDER_THAN(CreatedAt, INTERVAL 400 DAY))`,

	// Formation units (add-formation-units): what the formation consumed, as
	// cognition.Units computed it when the row was written. Stored on both rows from
	// the same value, and never recomputed, so a later change to the unit's
	// definition cannot rewrite the usage an enterprise was already measured on.
	// NULL on rows from before this column: the ceiling counts such a meter row as
	// 1 unit (what it counted before) and the usage report computes a token row's
	// units from its own tokens.
	`ALTER TABLE AgentFormationUsage ADD COLUMN IF NOT EXISTS Units INT64`,
	`ALTER TABLE AgentFormationTokens ADD COLUMN IF NOT EXISTS Units INT64`,

	// Byo marks a formation that ran on the enterprise's own model
	// (add-byo-formation-model, design D9). Such a row is written with Units = 0,
	// explicitly, because a NULL unit counts as 1, and every read that sums usage
	// toward the ceiling, the output budget or overage filters it out, so the
	// customer is not charged for inference they paid their provider for. The row is
	// still written, so the number of BYO formations stays visible.
	//
	// NOT NULL with a default, so every row written before the column existed reads
	// false: those formations all ran on the platform's model.
	`ALTER TABLE AgentFormationUsage ADD COLUMN IF NOT EXISTS Byo BOOL NOT NULL DEFAULT (false)`,
	// The same mark on the token row, so the formation output budget, which sums
	// token rows, leaves BYO output out too. The token usage READ keeps BYO rows: a
	// customer reconciles them against their provider bill, under the provider-
	// qualified model name they carry.
	`ALTER TABLE AgentFormationTokens ADD COLUMN IF NOT EXISTS Byo BOOL NOT NULL DEFAULT (false)`,
}

// AgentPlatformCapability is the capability name the agent-platform inventory
// reports under, in logs, operator output, and refusals.
const AgentPlatformCapability = "agent-platform"

// DataPlaneInventory declares every object DataPlaneSchemaDDL creates, as DATA
// rather than as SQL text: the required set a data-plane database must hold before
// this binary can serve agent memory from it.
//
// IT IS THE SINGLE DECLARATION of that set. There is no schema-version counter and
// no migration ledger, because a counter would be a second declaration of the same
// fact and the failure this exists to catch is precisely two things that had to
// agree not agreeing (a counter nobody bumped would report a region current while
// it was missing an object, which is worse than the drift being discoverable from
// INFORMATION_SCHEMA). What keeps THIS declaration honest is
// TestInventoryMatchesDDL, which parses the statements below and fails the BUILD on
// any disagreement in either direction. The drift risk therefore lives in two
// declarations in one file with a test between them, instead of in two databases in
// production.
//
// ADDING A TABLE OR COLUMN TO DataPlaneSchemaDDL MEANS ADDING IT HERE. The test
// will say so; a region behind on it is then reported as BEHIND with the object
// named, is not advertised for agents, and refuses requests routed to it rather
// than answering Internal.
//
// Columns are listed, not just tables, because a column added by a later ALTER is
// exactly as load-bearing as one in the original CREATE: a statement selecting
// AgentVectorContext.AssertedAt fails on a database that has the table without the
// column for the same reason and in the same way.
//
// The property graph and the embedding model are deliberately NOT here. Both are
// real objects a read can need, and neither is a table or a column: the graph is
// checked as its underlying tables (a database with GraphNodes/GraphEdges and no
// AgentKnowledgeGraph is a shape only a hand-edited database can reach), and the
// model is a CONDITIONAL object — it is registered only where an embedding endpoint
// is configured, so its absence is not the same thing as being behind. `jennah
// region-check` reports the model separately for that reason.
var DataPlaneInventory = schemachk.Inventory{
	Capability: AgentPlatformCapability,
	Tables: []schemachk.Table{
		{Name: "AgentInstances", Columns: []string{
			"AgentInstanceId", "AgentName", "CreatedAt", "EnterpriseId", "ScopeKind", "Status",
		}},
		{Name: "AgentExecutionLogs", Columns: []string{
			"AgentInstanceId", "EnterpriseId", "StepId", "ThoughtProcess",
			"Timestamp", "ToolInput", "ToolOutput", "ToolUsed",
		}},
		{Name: "AgentExecutionLogMeta", Columns: []string{
			"AgentInstanceId", "EnterpriseId", "Key", "StepId", "Value",
		}},
		// LexicalEnabled and LexicalTokens are required even though only the opt-in
		// lexical channel reads them, on the same terms as AgentFormationKeys below.
		// The commit path names LexicalEnabled in its mutation for an adopted
		// workspace, so a region missing the column serves non-adopted commits and
		// fails adopted ones with a raw Spanner error, a partial failure that would
		// be reported CURRENT. Being here makes such a region report BEHIND with the
		// column named. The cost is that the region refuses ALL agent memory until it
		// is migrated, which is why the migration lands BEFORE the binary that
		// declares it (migrate-then-roll, fix-region-schema-drift).
		//
		// LexicalTokens is a HIDDEN generated column and is listed all the same:
		// INFORMATION_SCHEMA.COLUMNS carries hidden columns (it has an IS_HIDDEN
		// column, verified against db0001), so the currency check can see it, and a
		// database with the marker but not the tokenized column would fail the index
		// creation rather than the reads, still drift, still worth naming.
		{Name: "AgentVectorContext", Columns: []string{
			"AgentInstanceId", "AssertedAt", "ChunkId", "CreatedAt", "Embedding",
			"EnterpriseId", "ExpiredAt", "InvalidAt", "LexicalEnabled", "LexicalTokens",
			"ModelVersion", "RawContent", "TokenCount", "Truncated", "ValidAt",
		}},
		{Name: "AgentVectorMeta", Columns: []string{
			"AgentInstanceId", "ChunkId", "EnterpriseId", "Key", "Value",
		}},
		{Name: "GraphNodes", Columns: []string{
			"AgentInstanceId", "EnterpriseId", "Label", "NodeId", "NodeType", "Properties", "UpdatedAt",
		}},
		{Name: "GraphNodeMeta", Columns: []string{
			"AgentInstanceId", "EnterpriseId", "Key", "NodeId", "Value",
		}},
		{Name: "GraphEdges", Columns: []string{
			"AgentInstanceId", "CreatedAt", "EdgeId", "EnterpriseId", "ExpiredAt",
			"InvalidAt", "Properties", "RelationshipType", "SourceNodeId",
			"TargetNodeId", "UpdatedAt", "ValidAt",
		}},
		{Name: "GraphEdgeMeta", Columns: []string{
			"AgentInstanceId", "EdgeId", "EnterpriseId", "Key", "Value",
		}},
		// Required even though only `memory:form` reads it, because the alternative is
		// worse: a region missing it would be reported CURRENT and formation would
		// fail there with a raw Spanner error naming a table the caller has never
		// heard of. Being in the inventory makes that region report BEHIND with the
		// object named. The cost is that such a region refuses ALL agent memory, not
		// just formation, which is why the migration must land BEFORE the binary that
		// declares it (migrate-then-roll, fix-region-schema-drift).
		{Name: "AgentFormationKeys", Columns: []string{
			"AgentInstanceId", "CreatedAt", "EnterpriseId", "Fingerprint",
			"FormationKey", "Receipt",
		}},
		// Required on the same terms as AgentFormationKeys: every commit carrying a
		// chunk reads and writes it, so a region without it would report CURRENT and
		// then fail vector commits with a raw Spanner error. Migrate before rolling
		// the binary that declares it (fix-region-schema-drift).
		{Name: "AgentVectorVolume", Columns: []string{
			"AgentInstanceId", "ChunkCount", "EnterpriseId", "UpdatedAt",
		}},
		// Required on the same terms as AgentFormationKeys: only submitted formations
		// read it, but a region missing it would report CURRENT and then fail them
		// with a raw Spanner error. Migrate before rolling the binary that declares it.
		{Name: "AgentFormations", Columns: []string{
			"AcceptedAt", "AgentInstanceId", "ApiKeyId", "Attempts", "CommittedAt", "EnterpriseId",
			"FailureMessage", "FailureReason", "FinishedAt", "Fingerprint",
			"FormationId", "FormationKey", "LeaseUntil", "PrincipalId",
			"PrincipalKind", "Receipt", "Request", "State",
		}},
	},
}

// MaxFormationKeyLen bounds a caller-chosen formation key, matching the
// AgentFormationKeys.FormationKey column width. The key is opaque to the platform,
// so the only thing to enforce is that it fits the column rather than being
// truncated into a collision with another formation's key. Same value, for the same
// reason, as dsstore.MaxIdempotencyKeyLen.
const MaxFormationKeyLen = 256

// DataPlaneBaseDDL returns the database-level base objects shared across all
// enterprises in a data-plane database: the Vertex text-embedding model. This is
// applied once per database (by `jennah migrate`), not per enterprise;
// managed-embedding generation (ML.PREDICT, the vector-memory sections) invokes it
// by EmbeddingModelName.
//
// endpoint is the Vertex AI text-embedding endpoint (co-located with the region
// to preserve locality). CREATE MODEL IF NOT EXISTS makes registration
// idempotent. The model's output width MUST match the AgentVectorIndex width
// (DefaultEmbeddingDimensions or the database's override) — enforced
// operationally by pinning both to the same configured value.
func DataPlaneBaseDDL(endpoint string) []string {
	return []string{
		fmt.Sprintf(`CREATE MODEL IF NOT EXISTS %s
			INPUT (content STRING(MAX), task_type STRING(MAX))
			OUTPUT (embeddings STRUCT<statistics STRUCT<truncated BOOL, token_count FLOAT64>, values ARRAY<FLOAT32>>)
			REMOTE OPTIONS (endpoint = '%s')`, EmbeddingModelName, endpoint),
	}
}

// DataPlaneSchemaDDL returns the DDL that provisions the shared agent-platform
// objects in a data-plane database, ALL IN THE DATABASE'S DEFAULT SCHEMA and shared
// by every enterprise: the AgentInstances root table and its interleaved memory
// children — AgentExecutionLogs, AgentVectorContext, GraphNodes/GraphEdges (+ the
// AgentKnowledgeGraph property graph). All
// children INTERLEAVE IN PARENT AgentInstances ON DELETE CASCADE so an agent's
// memory co-locates on one split and prunes atomically when the workspace is
// destroyed.
//
// Tenancy is ROW-LEVEL, not schema-level: every table leads its primary key with
// EnterpriseId, so an enterprise's rows form a contiguous key range and isolation
// is enforced by a mandatory `WHERE EnterpriseId = @ent` predicate on every access
// (see memory.go / store.go). This replaces the former per-enterprise named schema,
// which Spanner cannot host an ANN vector index or a property graph inside on the
// current instance; the default schema supports both. Consequently no identifier is
// ever interpolated into query text — every caller value binds as a parameter.
//
// This is applied ONCE per data-plane database (by `jennah migrate`), not per
// enterprise, so a tenant's first spawn no longer pays a synchronous schema-change
// cost. vectorLength is the embedding width N for this database
// (DefaultEmbeddingDimensions unless overridden); it MUST be > 0 and equal the
// shared model's output width — it types the AgentVectorContext.Embedding column so
// every stored vector is dimension-checked and matches the model output. The
// statements use IF NOT EXISTS so re-running is idempotent.
//
// Semantic search deliberately uses EXACT COSINE_DISTANCE (KNN), NOT an ANN vector
// index. Every query is clamped to a single agent (WHERE EnterpriseId=@ent AND
// AgentInstanceId=@agent), which — because the PK is (EnterpriseId, AgentInstanceId,
// ChunkId) and the table interleaves under AgentInstances — is a contiguous
// key-range scan over one agent's co-located chunks. At that per-query scale exact
// KNN is fast AND never truncates below the requested limit. An ANN index would not
// help: it would post-filter the tenant clamp as a residual over a GLOBAL candidate
// set (returning fewer than limit for a small agent), and Spanner has no PARTITION
// BY for vector indexes to scope it per tenant. ANN would only pay off for an
// unclamped cross-agent search or a single agent holding 100k+ chunks — neither is
// a supported access pattern here (no cross-agent search planned; agents stay
// small). So no vector index is provisioned; see memory.go/embedding.go.
//
// AgentKnowledgeGraph is a GLOBAL property graph over the shared tables; per-tenant
// scoping is by the (EnterpriseId, AgentInstanceId) key clamp, not a physical
// boundary.
func DataPlaneSchemaDDL(vectorLength int) []string {
	return []string{
		`CREATE TABLE IF NOT EXISTS AgentInstances (
			EnterpriseId    STRING(64)  NOT NULL,
			AgentInstanceId STRING(128) NOT NULL,
			AgentName       STRING(256),
			Status          STRING(16)  NOT NULL,
			CreatedAt       TIMESTAMP   NOT NULL OPTIONS (allow_commit_timestamp=true),
		) PRIMARY KEY (EnterpriseId, AgentInstanceId)`,

		// Scope kind (add-memory-scopes): which KIND of memory scope this root row
		// is: 'agent' (an autonomous-worker workspace, everything that existed
		// before this column) or 'subject' (a durable principal, typically an end
		// user, whose memory outlives any one agent). AgentInstances has always been
		// a generic scope root (the interleave parent, the region-pin holder, the
		// cascade origin, the id the selectors glob over), and had only ever been
		// CALLED an agent. This column makes the kind explicit and admits the second.
		//
		// NON-KEY and NULLABLE, and both halves are forced. Spanner primary keys are
		// immutable, so a kind in the key would be a table rebuild rather than a
		// migration; and a row written before this column has exactly one correct
		// kind, because nothing but an agent could have been created before the kind
		// existed. NULL therefore reads as 'agent' (ScopeKindOf), which is what makes
		// the column addable ahead of the binaries that read it.
		//
		// Kind is ASSIGN-ONCE: it is written by InsertAgent at creation and by
		// nothing else, because kind selects the selector namespace that authorizes
		// access to the scope and a mutable kind would let a scope migrate between
		// authorization regimes. The authoritative record lives HERE; the
		// control-plane AgentDirectory carries a projection of it for routing and
		// authorization (see ControlPlaneDDL).
		`ALTER TABLE AgentInstances ADD COLUMN IF NOT EXISTS ScopeKind STRING(16)`,

		// Execution-log steps (short-term memory), interleaved under the workspace.
		`CREATE TABLE IF NOT EXISTS AgentExecutionLogs (
			EnterpriseId    STRING(64)  NOT NULL,
			AgentInstanceId STRING(128) NOT NULL,
			StepId          STRING(128) NOT NULL,
			ThoughtProcess  STRING(MAX),
			ToolUsed        STRING(MAX),
			ToolInput       STRING(MAX),
			ToolOutput      STRING(MAX),
			Timestamp       TIMESTAMP   NOT NULL OPTIONS (allow_commit_timestamp=true),
		) PRIMARY KEY (EnterpriseId, AgentInstanceId, StepId),
		  INTERLEAVE IN PARENT AgentInstances ON DELETE CASCADE`,

		// Log-step metadata (add-uniform-metadata), the same child shape again.
		//
		// This is the kind the gap was worst on: the log section is the memory type a
		// session filter most naturally applies to, and until this table it was the one
		// with no predicate of ANY kind — the read took `since` and `limit` and nothing
		// else. A step is append-only (a reused StepId is a conflict, not a replace),
		// so unlike a chunk's or a node's, a step's metadata is written once and is not
		// replaceable. That difference follows from the STEP's write semantics and is
		// not a difference in the metadata mechanism.
		`CREATE TABLE IF NOT EXISTS AgentExecutionLogMeta (
			EnterpriseId    STRING(64)  NOT NULL,
			AgentInstanceId STRING(128) NOT NULL,
			StepId          STRING(128) NOT NULL,
			Key             STRING(128) NOT NULL,
			Value           STRING(MAX),
		) PRIMARY KEY (EnterpriseId, AgentInstanceId, StepId, Key),
		  INTERLEAVE IN PARENT AgentExecutionLogs ON DELETE CASCADE`,

		// Semantic memory: one row per embedded chunk. ModelVersion records the
		// embedding generation; Embedding's vector_length pins the stored vector
		// width so every row is dimension-checked against the shared model output.
		// Searched by exact COSINE_DISTANCE clamped to the agent slice (no ANN
		// index — see the function comment).
		fmt.Sprintf(`CREATE TABLE IF NOT EXISTS AgentVectorContext (
			EnterpriseId    STRING(64)  NOT NULL,
			AgentInstanceId STRING(128) NOT NULL,
			ChunkId         STRING(128) NOT NULL,
			RawContent      STRING(MAX),
			Embedding       ARRAY<FLOAT32>(vector_length=>%d) NOT NULL,
			ModelVersion    STRING(128),
			CreatedAt       TIMESTAMP   NOT NULL OPTIONS (allow_commit_timestamp=true),
		) PRIMARY KEY (EnterpriseId, AgentInstanceId, ChunkId),
		  INTERLEAVE IN PARENT AgentInstances ON DELETE CASCADE`, vectorLength),

		// Managed-embedding truncation state (add-vector-chunk-fidelity), added
		// additively so it can land and be verified before any code writes to it.
		//
		// Both are NULLABLE WITH NO DEFAULT, deliberately: a chunk written before
		// this change has a genuinely UNKNOWN truncation state, and `DEFAULT FALSE`
		// would assert that all of that history was embedded in full — the exact
		// false reassurance this change exists to remove. NULL therefore means
		// "never measured", FALSE means "measured, not truncated" (which includes a
		// bring-your-own-vector chunk: the platform embedded nothing, so it
		// truncated nothing), and TRUE means the model truncated its input and the
		// tail of RawContent is NOT represented in the stored Embedding.
		//
		// TokenCount is the token count the model reported for the content it was
		// GIVEN, not for the prefix it embedded — so when Truncated is TRUE it
		// EXCEEDS the model's input limit rather than equalling it. Verified against
		// gemini-embedding-001 on live db0001: a 45,000-char chunk (limit ~2048
		// tokens) reported TokenCount 9001 with Truncated TRUE. That makes the value
		// directly useful for sizing — TokenCount over the limit is roughly how many
		// pieces the content needs splitting into. It is NULL for a caller-supplied
		// embedding (never measured) and is FLOAT64 at the model boundary, cast to
		// INT64 on write.
		`ALTER TABLE AgentVectorContext ADD COLUMN IF NOT EXISTS Truncated BOOL`,
		`ALTER TABLE AgentVectorContext ADD COLUMN IF NOT EXISTS TokenCount INT64`,

		// Bi-temporal validity (add-temporal-vectors): the same two timelines
		// GraphEdges already carries, so one temporal model serves the whole memory
		// surface and `asOfValid` means the same thing in every section.
		//   valid-time (when the passage's content held): ValidAt (inclusive start) ..
		//     InvalidAt (exclusive end; NULL = still true).
		//   transaction-time (when the system asserted it): AssertedAt (first-asserted
		//     start) .. ExpiredAt (NULL = still asserted).
		// A chunk with InvalidAt IS NULL AND ExpiredAt IS NULL is currently-held; that
		// is the default semantic-search predicate.
		//
		// THE COLUMN NAMES DO NOT LINE UP WITH GraphEdges, and the mismatch is
		// deliberate. On edges the transaction-time start is CreatedAt and the
		// last-written value is UpdatedAt. On chunks CreatedAt was ALREADY taken by the
		// last-written value (it is re-stamped by every re-upsert on both write paths,
		// measured on live db0001, see the change's tasks.md group 1), so it is a
		// GraphEdges.UpdatedAt by another name and cannot serve as an assertion start.
		// Repurposing it would have rewritten the timeline asOfTx answers from on every
		// idempotent re-commit. Hence AssertedAt as a distinct column: same role as
		// GraphEdges.CreatedAt, different name because the obvious name was spoken for.
		//
		// AssertedAt is ASSIGN-ONCE, by the mechanism fix-edge-assertion-start
		// established for edges: the commit reads the existing value in its own
		// transaction and carries it through for ids that already exist (see
		// memory.go). It is stamped on EVERY chunk write, unconditionally and from the
		// first migration step, NOT gated behind supersession or any adoption flag. A
		// commit timestamp is knowable only at the instant of the write, so gating it
		// would not defer the cost, it would leave a permanent unbackfillable hole in
		// the transaction-time timeline for every chunk written while it was off.
		//
		// The validity columns are NOT stamped by default, and that asymmetry is the
		// point: they describe a fact the CALLER asserts about the world, so NULL
		// genuinely means "always current" and a caller who starts superseding later
		// loses nothing. Every predicate that reads ValidAt must therefore tolerate
		// NULL as "valid from the beginning of time": every chunk written before this
		// change has one, and none can be backfilled (CreatedAt is last-written, so it
		// is not a faithful source). ValidAt allows commit timestamps so a caller-less
		// write can default it to the creation instant when that lands.
		`ALTER TABLE AgentVectorContext ADD COLUMN IF NOT EXISTS ValidAt TIMESTAMP OPTIONS (allow_commit_timestamp=true)`,
		`ALTER TABLE AgentVectorContext ADD COLUMN IF NOT EXISTS InvalidAt TIMESTAMP`,
		`ALTER TABLE AgentVectorContext ADD COLUMN IF NOT EXISTS AssertedAt TIMESTAMP OPTIONS (allow_commit_timestamp=true)`,
		`ALTER TABLE AgentVectorContext ADD COLUMN IF NOT EXISTS ExpiredAt TIMESTAMP`,

		// Lexical-channel adoption marker (add-hybrid-retrieval). NULLABLE, and the
		// nullability is the mechanism rather than a modelling nicety: the search
		// index below is null-filtered on this column, so a row whose marker is NULL
		// produces no index entry at all, no index write on commit, no index storage.
		// That is what makes the lexical channel's cost follow its adoption instead of
		// taxing every tenant from the moment the index is provisioned.
		//
		// THE NON-ADOPTED VALUE IS NULL, NEVER FALSE. Verified on live db0001
		// (2026-08-14, see the change's tasks.md group 1): both are invisible to the
		// lexical channel, a FALSE row is inside the null filter but tokenizes to
		// nothing, but only NULL keeps the row out of the index. Writing FALSE would
		// buy the same query semantics at the full write and storage cost, which is
		// the entire thing this column exists to avoid. The commit path therefore
		// OMITS the column from the mutation for a non-adopted workspace rather than
		// writing a zero value.
		//
		// It is denormalized control-plane state: adoption is an enterprise
		// entitlement, and neither a generated column nor an index predicate can see
		// anything but its own row. The staleness of the cpcache read that stamps it
		// leaves a few rows unmarked right after an enable; the enable backfill covers
		// exactly those, so the window closes itself. A stale marker costs storage,
		// never a wrong answer, because the read path gates on the entitlement
		// independently.
		`ALTER TABLE AgentVectorContext ADD COLUMN IF NOT EXISTS LexicalEnabled BOOL`,

		// The tokenized form of the chunk, for the lexical channel. HIDDEN so it never
		// appears in a SELECT *, and GENERATED so a caller writes RawContent exactly as
		// it does today and never supplies a pre-processed form, which is also what
		// makes a chunk written before this column existed lexically searchable the
		// moment its workspace adopts the channel, with no re-commit.
		//
		// TOKENIZE_FULLTEXT (whole-word), not TOKENIZE_SUBSTRING (n-gram per word).
		// Recall against a memory corpus is natural-language matching; substring
		// tokenization serves partial-word and autocomplete matching, and costs a
		// substantially larger index on every chunk to do it. If partial matching is
		// ever wanted it is a SECOND tokenized column, not a change to this one:
		// changing the tokenizer here means rebuilding the index.
		//
		// The expression is CONDITIONAL on the marker so a non-adopted row is not
		// tokenized and then discarded: the CPU is skipped too, not just the index
		// entry. Confirmed accepted on live db0001 (2026-08-14). A TOKENLIST column is
		// not materialized in the base table, so this adds no base-table storage.
		`ALTER TABLE AgentVectorContext ADD COLUMN IF NOT EXISTS LexicalTokens TOKENLIST AS (TOKENIZE_FULLTEXT(IF(LexicalEnabled, RawContent, NULL))) HIDDEN`,

		// Caller-supplied chunk metadata, NORMALIZED into a child table rather than a
		// JSON column on the chunk. That is a security choice, not a modelling
		// preference: filtering a JSON column requires a caller-supplied key inside a
		// JSON path (`JSON_VALUE(Metadata, '$.' || @key)`), which both creates an
		// injection surface and cannot be expressed as the plain string literal the
		// tenancy guard requires. Here Key and Value are ordinary bound parameters, so
		// the "no caller value in query text" invariant holds with no exemption.
		//
		// Interleaved in AgentVectorContext (itself interleaved in AgentInstances) so
		// a chunk's metadata is co-located with the chunk, prunes when the chunk is
		// replaced, and cascades away when the workspace is destroyed — which is why
		// the erasure receipt needs no new per-type count: metadata is part of a
		// chunk, not a distinct memory type.
		//
		// THIS IS THE SHAPE THE OTHER THREE KINDS COPY (add-uniform-metadata). It
		// arrived first, with add-vector-chunk-fidelity, and the reasoning above was
		// never vector-specific — it is why graph Properties is unfilterable too. See
		// GraphNodeMeta / GraphEdgeMeta / AgentExecutionLogMeta below, which mirror it
		// exactly: the item's full primary key plus Key, interleaved in the item's own
		// table, cascading. A single shared metadata table keyed by an item-kind
		// discriminator was rejected precisely because it cannot be interleaved under
		// four parents, so it would forfeit both the co-location and the cascade.
		`CREATE TABLE IF NOT EXISTS AgentVectorMeta (
			EnterpriseId    STRING(64)  NOT NULL,
			AgentInstanceId STRING(128) NOT NULL,
			ChunkId         STRING(128) NOT NULL,
			Key             STRING(128) NOT NULL,
			Value           STRING(MAX),
		) PRIMARY KEY (EnterpriseId, AgentInstanceId, ChunkId, Key),
		  INTERLEAVE IN PARENT AgentVectorContext ON DELETE CASCADE`,

		// No ANN vector index: semantic search is exact COSINE_DISTANCE clamped to a
		// single agent slice (a contiguous key-range scan), for which KNN is both
		// fast and non-truncating. See the function comment for the full rationale.

		// The lexical channel's search index is NOT here. It is the one data-plane
		// object with no IF NOT EXISTS form, so it cannot live in an idempotent batch;
		// see LexicalIndexDDL and Store.EnsureDataPlaneSchema.

		// Graph reasoning memory: nodes and edges, both interleaved under the
		// workspace so a destroy cascades through them.
		// UpdatedAt records the last write to the row. Nodes/edges are written with
		// InsertOrUpdate (create-or-replace), so this is stamped on every commit and
		// means last-written, not first-created — it drives newest-touched-first
		// ordering for the inspect/debug listing (see inspectNodesStmt).
		`CREATE TABLE IF NOT EXISTS GraphNodes (
			EnterpriseId    STRING(64)  NOT NULL,
			AgentInstanceId STRING(128) NOT NULL,
			NodeId          STRING(128) NOT NULL,
			Label           STRING(256),
			Properties      JSON,
			UpdatedAt       TIMESTAMP   NOT NULL OPTIONS (allow_commit_timestamp=true),
		) PRIMARY KEY (EnterpriseId, AgentInstanceId, NodeId),
		  INTERLEAVE IN PARENT AgentInstances ON DELETE CASCADE`,

		// Entity class (add-memory-ontology): what the node IS A KIND OF, as opposed
		// to Label, which is what it is CALLED. Nullable, no backfill; every row
		// written before classes existed reads as untyped, which is the correct answer
		// rather than a missing one.
		//
		// ASSIGN-ONCE, unlike every other mutable column on this table (see memory.go):
		// the first write supplying a class fixes it and later writes leave it alone. A
		// class disagreement carries no valid time, so it cannot be recorded as
		// supersession the way an edge's meaning can, and this table holds no validity
		// window in which a prior class would stay queryable.
		//
		// It is an ALTER rather than a column in the CREATE above because the CREATE is
		// IF NOT EXISTS and would be a no-op on every database that already has the
		// table. It must also stay ORDERED BEFORE the property graph below, which
		// captures its element type from the columns present when it runs.
		`ALTER TABLE GraphNodes ADD COLUMN IF NOT EXISTS NodeType STRING(256)`,

		// Node metadata (add-uniform-metadata), mirroring AgentVectorMeta exactly.
		//
		// It sits BESIDE Properties rather than replacing it, and the division is the
		// same one vector memory already draws between RawContent and metadata:
		// Properties is the node's payload (arbitrary nested JSON, stored and returned,
		// never filterable), metadata is its filterable index (flat strings, every key
		// and value a bound parameter). Putting the same value in both is legitimate —
		// a flat filterable copy of a nested payload field is what an index IS.
		//
		// It is NOT registered in the AgentKnowledgeGraph property graph, deliberately.
		// A metadata predicate reaches it as an ordinary correlated SQL subquery inside
		// the element's WHERE (verified on live db0001; GQL's braced EXISTS takes a
		// graph pattern and cannot express it), and modelling tags as graph nodes would
		// make every traversal's cardinality depend on how many tags its nodes carry.
		`CREATE TABLE IF NOT EXISTS GraphNodeMeta (
			EnterpriseId    STRING(64)  NOT NULL,
			AgentInstanceId STRING(128) NOT NULL,
			NodeId          STRING(128) NOT NULL,
			Key             STRING(128) NOT NULL,
			Value           STRING(MAX),
		) PRIMARY KEY (EnterpriseId, AgentInstanceId, NodeId, Key),
		  INTERLEAVE IN PARENT GraphNodes ON DELETE CASCADE`,

		// Bi-temporal validity (add-temporal-graph): every edge carries two
		// independent timelines so facts are invalidated, not deleted, and the graph
		// stays queryable "as of" any point.
		//   valid-time (when the fact held in the world): ValidAt (inclusive start) ..
		//     InvalidAt (exclusive end; NULL = still true).
		//   transaction-time (when the system asserted it): CreatedAt (first-asserted
		//     start) .. ExpiredAt (NULL = still asserted).
		// CreatedAt is ASSIGN-ONCE (fix-edge-assertion-start): stamped when the row is
		// created and NEVER rewritten, so a re-commit of the same EdgeId preserves it.
		// A keyed InsertOrUpdate writes every column it names, so the commit path
		// reads the existing value first and carries it through (see memory.go). Do
		// NOT put CreatedAt back into an unconditional mutation: idempotent re-commit
		// would silently move the assertion start asOfTx answers from, and the loss is
		// not repairable after the fact.
		// An edge with InvalidAt IS NULL AND ExpiredAt IS NULL is currently-held; that
		// is the default GQL filter. UpdatedAt is retained separately as last-written
		// (re-stamped on every InsertOrUpdate) and drives the inspect ordering — it is
		// NOT the transaction-time start, which is why CreatedAt is a distinct column.
		// ValidAt is a commit-timestamp column so it can default to CreatedAt (same
		// commit ts) when the caller supplies no valid-time; a caller-supplied
		// valid-time must therefore not be future-dated (v1 accept-and-document).
		`CREATE TABLE IF NOT EXISTS GraphEdges (
			EnterpriseId     STRING(64)  NOT NULL,
			AgentInstanceId  STRING(128) NOT NULL,
			EdgeId           STRING(128) NOT NULL,
			SourceNodeId     STRING(128) NOT NULL,
			TargetNodeId     STRING(128) NOT NULL,
			RelationshipType STRING(256),
			Properties       JSON,
			ValidAt          TIMESTAMP   OPTIONS (allow_commit_timestamp=true),
			InvalidAt        TIMESTAMP,
			CreatedAt        TIMESTAMP   NOT NULL OPTIONS (allow_commit_timestamp=true),
			ExpiredAt        TIMESTAMP,
			UpdatedAt        TIMESTAMP   NOT NULL OPTIONS (allow_commit_timestamp=true),
		) PRIMARY KEY (EnterpriseId, AgentInstanceId, EdgeId),
		  INTERLEAVE IN PARENT AgentInstances ON DELETE CASCADE`,

		// Edge metadata (add-uniform-metadata), on the same terms as GraphNodeMeta:
		// Properties stays the edge's payload, this is its filterable index, and it is
		// outside the property graph for the same two reasons.
		`CREATE TABLE IF NOT EXISTS GraphEdgeMeta (
			EnterpriseId    STRING(64)  NOT NULL,
			AgentInstanceId STRING(128) NOT NULL,
			EdgeId          STRING(128) NOT NULL,
			Key             STRING(128) NOT NULL,
			Value           STRING(MAX),
		) PRIMARY KEY (EnterpriseId, AgentInstanceId, EdgeId, Key),
		  INTERLEAVE IN PARENT GraphEdges ON DELETE CASCADE`,

		// Native property graph over the two tables, in the default schema (where
		// Spanner supports property graphs; a named schema on the current instance
		// cannot host one). It is a single GLOBAL graph over all tenants' nodes/edges;
		// per-tenant isolation is the key clamp, not a physical boundary. Source/target
		// are keyed on the full (EnterpriseId, AgentInstanceId, NodeId) so an edge only
		// ever resolves to nodes within the same agent slice, and a GQL MATCH must
		// filter by (EnterpriseId, AgentInstanceId) — that tenant-clamped query section
		// is deferred (see memory.go). Element-table and REFERENCES names are
		// unqualified (they resolve in the default schema).
		//
		// CREATE OR REPLACE, NOT "IF NOT EXISTS", and this is load-bearing. A property
		// graph captures its element type from the columns its tables have AT THE
		// MOMENT IT IS CREATED, and there is no ALTER PROPERTY GRAPH. An IF NOT EXISTS
		// form therefore skips on every database that already has the graph, leaving a
		// column that was added later present in INFORMATION_SCHEMA but INVISIBLE to
		// GQL: a query naming it fails with "Property <name> is not exposed by element
		// type". Confirmed on prod db0001 on 2026-09-18, when NodeType was added by
		// ALTER and the graph kept refusing it until this statement was replaced.
		//
		// That failure is worse than it sounds because it is SILENT AND ASYMMETRIC. A
		// fresh database builds the graph after the ALTERs above, so tests, the
		// emulator, and any newly provisioned region all pass while the established
		// regions are broken. The schema-drift check cannot see it either: it compares
		// declared columns against INFORMATION_SCHEMA, and the column genuinely IS
		// there. Do not "simplify" this back to IF NOT EXISTS; TestGraphDDLIsReplaced
		// guards it, and the next column added to either graph table is what pays.
		//
		// CREATE OR REPLACE is idempotent, so a fresh database is unaffected: it does
		// exactly what the old statement did. Replacing the graph rewrites no rows
		// (it is a definition over existing tables) and took ~37s on db0001.
		`CREATE OR REPLACE PROPERTY GRAPH AgentKnowledgeGraph
			NODE TABLES (
				GraphNodes
					KEY (EnterpriseId, AgentInstanceId, NodeId)
			)
			EDGE TABLES (
				GraphEdges
					KEY (EnterpriseId, AgentInstanceId, EdgeId)
					SOURCE KEY (EnterpriseId, AgentInstanceId, SourceNodeId)
						REFERENCES GraphNodes (EnterpriseId, AgentInstanceId, NodeId)
					DESTINATION KEY (EnterpriseId, AgentInstanceId, TargetNodeId)
						REFERENCES GraphNodes (EnterpriseId, AgentInstanceId, NodeId)
			)`,

		// Formation-key records (add-memory-cognition): one row per formation key a
		// `memory:form` call carried, holding what that formation RETURNED, so a
		// resend is answered from the record instead of forming a second set of
		// memory. It is not a memory type (nothing reads it as agent memory), but it
		// is workspace state, and it is the only non-memory table under this parent.
		//
		// IT IS A DATA-PLANE TABLE because the record and the memory it describes must
		// be ONE transaction: the key row exists if and only if the formation it
		// records committed. A control-plane row cannot enlist in a data-plane
		// read-write transaction, and a record written in a second transaction would
		// be exactly the window it exists to close. DatasetCommitKeys is on the data
		// plane for the same reason.
		//
		// INTERLEAVED, unlike DatasetCommitKeys, and the difference is simply that
		// there IS a parent row here. Interleaving under AgentInstances co-locates the
		// record with the memory it covers, clamps it by the same key prefix every
		// other table under this parent uses, and erases it through the existing
		// workspace-destruction cascade rather than a new teardown path.
		//
		// NO ROW DELETION POLICY, also unlike DatasetCommitKeys, and that is a
		// CONTRACT difference rather than an omission. A dataset commit key promises
		// resend safety for a documented window; formation promises that two calls
		// under one key produce the memory of one, unqualified. A TTL would quietly
		// turn that into "for a while", and the failure it would cause is silent:
		// a late resend forms a SECOND, DIFFERENT set of memory (extraction is
		// nondeterministic) and reports success. The row count is bounded by formation
		// volume, which is metered and seconds-latency, and it cascades away with the
		// workspace.
		//
		// Fingerprint is a hash of the request behind the key, copied from
		// DatasetCommitKeys deliberately: without it a client that reuses one key
		// across DIFFERENT conversations is answered with the first one's receipt and
		// silently stops forming memory.
		//
		// Receipt holds the SERIALIZED formation receipt as BYTES, where
		// DatasetCommitKeys uses JSON. A replayed receipt must be identical to the
		// original, and proto wire bytes carry through a field the running binary does
		// not know about (a rollback across a proto bump) where a JSON decode into a
		// message would reject it. Bytes also keep this package free of the API types:
		// the store persists an opaque blob and never interprets it.
		fmt.Sprintf(`CREATE TABLE IF NOT EXISTS AgentFormationKeys (
			EnterpriseId    STRING(64)  NOT NULL,
			AgentInstanceId STRING(128) NOT NULL,
			FormationKey    STRING(%d) NOT NULL,
			Fingerprint     STRING(64)  NOT NULL,
			Receipt         BYTES(MAX),
			CreatedAt       TIMESTAMP   NOT NULL OPTIONS (allow_commit_timestamp=true),
		) PRIMARY KEY (EnterpriseId, AgentInstanceId, FormationKey),
		  INTERLEAVE IN PARENT AgentInstances ON DELETE CASCADE`, MaxFormationKeyLen),

		// A scope's semantic volume (add-scope-volume-bounds): how many chunk ROWS it
		// holds, maintained inside the commit transaction that writes them, so the
		// volume ceiling and the query scan budget can read a count instead of
		// scanning to find one. See volume.go.
		//
		// ONE ROW PER SCOPE, keyed exactly like its parent, and interleaved so it sits
		// on the scope's own split, commits with the chunks it counts, and cascades
		// away with them. A column on AgentInstances would have cascaded too, but every
		// counted commit would then rewrite the scope root, which other readers of the
		// root (the existence gate, placement) do not need to contend with.
		//
		// A MISSING ROW MEANS UNCOUNTED, NEVER ZERO. Every scope written before this
		// table has chunks and no row. The count only ever adds new ids, so a row
		// started at zero on a populated scope would read low for its whole life;
		// instead the first commit to an uncounted scope, or the sweep, establishes it
		// from a real COUNT(*). NOT NULL for the same reason: there is no row that
		// means "unknown", only the absence of one.
		`CREATE TABLE IF NOT EXISTS AgentVectorVolume (
			EnterpriseId    STRING(64)  NOT NULL,
			AgentInstanceId STRING(128) NOT NULL,
			ChunkCount      INT64       NOT NULL,
			UpdatedAt       TIMESTAMP   NOT NULL OPTIONS (allow_commit_timestamp=true),
		) PRIMARY KEY (EnterpriseId, AgentInstanceId),
		  INTERLEAVE IN PARENT AgentInstances ON DELETE CASCADE`,

		// Submitted formations (add-remote-mcp): one row per formation a caller
		// SUBMITTED rather than awaited, written when the platform accepts it and
		// carried to FINISHED or FAILED by whichever attempt runs it. See
		// formations.go.
		//
		// A DATA-PLANE TABLE for the reason AgentFormationKeys is one: the move to
		// FINISHED commits IN THE SAME TRANSACTION as the memory the formation wrote,
		// so "the status says finished" and "the memory exists" are one fact. A
		// control-plane row could only follow the commit in a second transaction, and
		// a reader between the two would see memory with no finished formation.
		//
		// INTERLEAVED and cascading, so scope destruction and enterprise erasure take
		// these rows (and any conversation still held in Request) with the workspace.
		//
		// A ROW DELETION POLICY, unlike AgentFormationKeys, because this row is a
		// STATUS, not an idempotency promise. The receipt a resend needs lives in
		// AgentFormationKeys forever; this row only answers "where does my submission
		// stand", for a documented 7 days after it ends. FinishedAt is NULL until the
		// formation is terminal, and Spanner never collects a row whose policy column
		// is NULL, so live work is never deleted under a formation still running.
		//
		// Request holds the serialized submission until the formation is terminal and
		// is cleared then: the conversation's lasting home is the execution-log step
		// the formation commits, not this row.
		//
		// LeaseUntil is a WORK MARKER, not a deadline, on the terms DeliverAfter is
		// one in the approvals outbox: non-NULL exactly while work is owed, so the
		// NULL_FILTERED AgentFormationsOwed index holds only the rows recovery has to
		// look at. Attempts is the fence: every transition is conditioned on the
		// attempt that claimed the row, so a zombie attempt on a stopped instance
		// cannot overwrite a newer one.
		//
		// CommittedAt is the commit timestamp of the memory the formation wrote, and
		// NULL when it wrote none. It is a column because the stored receipt cannot
		// carry it (it is rendered inside the transaction whose timestamp it would
		// be), and FinishedAt cannot stand in for it: a formation that stored nothing
		// also finishes, and must not be reported as having written at that instant.
		//
		// The principal columns name WHO submitted, never what they could do: the
		// runner re-reads that principal's authority from the control plane when it
		// runs, so a key revoked after submission stops the formation.
		fmt.Sprintf(`CREATE TABLE IF NOT EXISTS AgentFormations (
			EnterpriseId    STRING(64)  NOT NULL,
			AgentInstanceId STRING(128) NOT NULL,
			FormationId     STRING(64)  NOT NULL,
			FormationKey    STRING(%d),
			Fingerprint     STRING(64)  NOT NULL,
			State           STRING(16)  NOT NULL,
			Request         BYTES(MAX),
			PrincipalKind   STRING(16)  NOT NULL,
			PrincipalId     STRING(64)  NOT NULL,
			ApiKeyId        STRING(64),
			Attempts        INT64       NOT NULL,
			LeaseUntil      TIMESTAMP,
			Receipt         BYTES(MAX),
			FailureReason   STRING(64),
			FailureMessage  STRING(MAX),
			AcceptedAt      TIMESTAMP   NOT NULL OPTIONS (allow_commit_timestamp=true),
			FinishedAt      TIMESTAMP   OPTIONS (allow_commit_timestamp=true),
			CommittedAt     TIMESTAMP   OPTIONS (allow_commit_timestamp=true),
		) PRIMARY KEY (EnterpriseId, AgentInstanceId, FormationId),
		  INTERLEAVE IN PARENT AgentInstances ON DELETE CASCADE,
		  ROW DELETION POLICY (OLDER_THAN(FinishedAt, INTERVAL 7 DAY))`, MaxFormationKeyLen),

		// One submitted formation per key per workspace. UNIQUE is what makes two
		// concurrent submissions under one key resolve to one formation rather than
		// two extractions: the second insert fails and is answered from the first
		// row. NULL_FILTERED because a submission without a key is legitimate and
		// must not collide with every other keyless one.
		`CREATE UNIQUE NULL_FILTERED INDEX IF NOT EXISTS AgentFormationsByKey
			ON AgentFormations (EnterpriseId, AgentInstanceId, FormationKey),
			INTERLEAVE IN AgentInstances`,

		// Recovery's read path: owed formations, oldest lease first. NULL_FILTERED so
		// it holds only rows whose LeaseUntil is set, i.e. work not yet terminal.
		`CREATE NULL_FILTERED INDEX IF NOT EXISTS AgentFormationsOwed
			ON AgentFormations (LeaseUntil)`,
	}
}

// LexicalIndexName is the search index backing the lexical retrieval channel
// (add-hybrid-retrieval). It is named as a constant because two callers need it and
// neither can derive it: the provisioning path checks INFORMATION_SCHEMA for it
// before creating it, and the lexical statement names it in FORCE_INDEX.
const LexicalIndexName = "AgentVectorLexicalIndex"

// LexicalIndexDDL returns the statement creating the lexical channel's search
// index. It is separate from DataPlaneSchemaDDL, and the separation is forced:
// CREATE SEARCH INDEX HAS NO `IF NOT EXISTS` FORM. Verified against both the
// emulator and live db0001 (2026-09-01), both reject it as a parse error at `IF`,
// so this is Spanner's grammar rather than an emulator gap. Every other statement in
// the data-plane batch is idempotent, and putting a non-idempotent one among them
// would make the second `jennah migrate` fail after applying the no-op statements
// ahead of it. Store.EnsureDataPlaneSchema therefore applies this one conditionally,
// on a presence check.
//
// This is a SEARCH index, not a vector index, and the distinction is the whole
// reason the lexical channel can exist at all: search indexes support PARTITION BY
// and vector indexes do not. The clamp is therefore STRUCTURAL, a lexical query
// ranks within the caller's own (EnterpriseId, AgentInstanceId) slice, where an ANN
// index could only have applied it as a residual filter over a global candidate set,
// under-returning for a small workspace. Same test, different index type, different
// answer; the no-ANN decision in DataPlaneSchemaDDL is untouched.
//
// A multi-scope query still costs ONE statement. Spanner requires an "equality, IN
// or ARRAY_INCLUDES[_ANY] condition for partition column", so the bound
// `IN UNNEST(@scopes)` array the vector channel already emits satisfies it (verified
// on live db0001, 2026-08-14, with FORCE_INDEX and rows returned from two
// partitions). A query with NO predicate on the partition column fails, so the clamp
// cannot be forgotten into a global search.
//
// STORING (LexicalEnabled) is not there to read the value back. Spanner rejects
// `WHERE LexicalEnabled IS NOT NULL` outright ("Cannot null-filter column ... that is
// not in the index") unless the null-filtered column is IN the index, and
// null-filtering the TOKENLIST column instead is rejected by name. STORING is how the
// marker gets in.
//
// EVERY LEXICAL QUERY MUST RESTATE THE NULL FILTER. Omitting it does not degrade to a
// scan, SEARCH fails with "no appropriate search index to use". The predicate is part
// of what makes the statement legal, so it is emitted by the same code that emits the
// clamp, not by the caller-facing filter path.
//
// The index is EMPTY on creation: no row carries a marker until an enterprise adopts
// the channel. Provisioning it changes no caller's cost and no caller's results.
//
// It is deliberately NOT in DataPlaneInventory, which can only express tables and
// columns. Its absence is safe in a way a missing column's is not: the readiness gate
// serves the lexical channel for a workspace only once the index has built over that
// workspace's chunks, so a region that never got the index reports no workspace ready
// and issues no lexical statement. Hybrid is unavailable there; nothing else is. That
// is the same conditional-object treatment EmbeddingModel gets, and for the same
// reason.
func LexicalIndexDDL() []string {
	return []string{
		fmt.Sprintf(`CREATE SEARCH INDEX %s
			ON AgentVectorContext(LexicalTokens)
			STORING (LexicalEnabled)
			PARTITION BY EnterpriseId, AgentInstanceId
			WHERE LexicalEnabled IS NOT NULL`, LexicalIndexName),
	}
}
