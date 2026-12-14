// Package lifecycle is the durable record of a lifecycle transition that spans two
// databases, plus the vocabulary a reconciliation sweep uses to finish one that
// stopped part-way.
//
// WHY THIS EXISTS. Creating or destroying a tenant resource touches a control-plane
// directory row in MainDB and objects on a data-plane database. Spanner DDL is not
// transactional and cannot join a read-write transaction, so those two sides can
// never be one atomic write. Careful ordering makes the intermediate state
// DISCOVERABLE — that is what dataset teardown's ACTIVE -> DELETING -> drop ->
// tombstone ordering buys — but discoverable is not the same as finished, and
// nothing in the platform used to finish one. A dataset whose teardown failed sat
// in DELETING permanently: every retry re-failed the same way, and the operator
// repair tool scanned `WHERE DeletedAt IS NOT NULL`, which is precisely the state a
// failed teardown does not reach. This package is the missing half — the durable
// record that says a transition started and has not reached its terminal state, so
// a sweep can find it and drive it there.
//
// WHY IT IS ITS OWN PACKAGE. It could have lived in dsstore, whose dataset
// directory it sits beside in MainDB. Two things say otherwise. First, dsstore
// documents itself as agentstore's SIBLING, not a layer beneath it, and the agent
// plane adopts this journal next (add-cross-plane-reconciliation) — hosting it in
// dsstore would make agentstore import dsstore, which is the layering that doc
// rules out. Second, dsstore's TestEveryStatementClampsTenancy is package-wide, and
// this package has one statement that cannot satisfy it: the sweep's enumeration is
// deliberately CROSS-ENTERPRISE — an operator scanning a region or a database for
// unfinished work cannot name the tenants in advance — so it clamps a data-plane
// locus instead of an enterprise. Hosting that in dsstore would mean carving an
// exemption into a guard whose whole value is having none. (Every OTHER statement
// here does clamp EnterpriseId, which is why the column leads the primary key; the
// exemption is one statement wide, not package wide.)
//
// TENANCY. That this package is not under dsstore's guard does not make it
// unclamped, and TestEveryStatementIsClamped in this package is what keeps the
// distinction honest. A statement that ADDRESSES A SUBJECT clamps EnterpriseId AND
// the (SubjectKind, SubjectKey) pair, all with bound parameters — one tenant's
// intent is never readable by naming another's key. A statement that SCANS FOR WORK
// clamps Scope, which is a data-plane locus (a region, a database), not a tenant.
// Only the second kind crosses enterprises, only an operator path issues it, and
// every statement in either category is a literal rather than assembled text.
package lifecycle

// ControlPlaneDDL is the lifecycle-intent journal in MainDB, applied by
// `jennah migrate` alongside the auth schema, the agent directory and the dataset
// directory. Additive and idempotent: a database that already has the table is
// unchanged, and rows written before this table existed need no backfill, because
// the sweep detects unfinished work from the SUBJECT's persisted state and treats an
// intent as an additional, more precise signal rather than a precondition.
//
// Keyed (EnterpriseId, SubjectKind, SubjectKey) so a handler about to touch a
// resource can read or claim that resource's intent directly.
//
// ENTERPRISEID LEADS THE KEY, AND IT IS A COLUMN RATHER THAN A COMPONENT OF
// SubjectKey. The first cut buried the enterprise inside the composite key, which
// worked but made `EnterpriseId = @param` unwritable — so this package's statements
// could not carry the clamp every other store's do, and its guard had to settle for
// a weaker rule. Promoting it to a real leading column restores the platform's
// ordinary discipline, and matches how DatasetDirectory and AgentDirectory are keyed:
// (EnterpriseId, <resource id>).
//
// A ROOT TABLE, NOT INTERLEAVED UNDER Enterprises, and that is deliberate. Nothing
// in MainDB interleaves under Enterprises, for a reason that is worth not
// rediscovering: the control-plane cache poller detects change by a row's OWN
// UpdatedAt commit timestamp and surfaces deletion from its DeletedAt tombstone, so a
// row that physically vanishes is invisible to it. ON DELETE CASCADE is a hard delete
// Spanner performs, which is exactly that invisible vanishing — hence the platform's
// universal soft-delete, and cpcache.GCTombstones reclaiming space only after
// followers have converged.
//
// That reason is a cache reason and this journal is not cached, so it does not bind
// here directly. Two others do. Interleaving optimizes reading a parent row together
// with its children, and NOTHING here does that — the journal is read by point key or
// by Scope across enterprises, and the sweep in particular wants rows grouped by
// data-plane locus, which is the opposite of grouping by tenant. And cascade would
// couple the journal's lifetime to tombstone GC: GCTombstones hard-deletes tombstoned
// Enterprises rows on a leader-run schedule, so cascade would silently delete the
// pending intents of a deleted enterprise — losing the record of unfinished teardown
// for precisely the tenant whose data-plane tables still need reclaiming.
//
// SubjectKey may still be a composite (a schema intent names a dataset and a table),
// separated by '/', which is safe because no component can contain one:
// authz.IsValidResourceID governs agent ids and dataset ids and excludes '/'
// deliberately (the id binds as a single REST path segment), and
// dsstore.ValidateLogicalName admits only ^[a-z][a-z0-9_]*$.
//
// TERMINAL INTENTS ARE DELETED, NOT MARKED. The row's only job is to make unfinished
// work discoverable; once the transition is finished, the directory row and the
// observability signals carry the outcome. Deleting keeps the journal and its index
// proportional to work IN FLIGHT rather than to work ever done. It is also why State
// enumerates phases of unfinished work only — there is no RESOLVED state, because a
// resolved intent is not a row.
var ControlPlaneDDL = []string{
	`CREATE TABLE IF NOT EXISTS LifecycleIntents (
		EnterpriseId STRING(64)  NOT NULL,
		SubjectKind  STRING(16)  NOT NULL,
		SubjectKey   STRING(512) NOT NULL,
		Operation    STRING(16)  NOT NULL,
		Scope        STRING(512) NOT NULL,
		State        STRING(16)  NOT NULL,
		Deadline     TIMESTAMP   NOT NULL,
		Attempts     INT64       NOT NULL,
		LastError    STRING(MAX),
		CreatedAt    TIMESTAMP   NOT NULL OPTIONS (allow_commit_timestamp=true),
		UpdatedAt    TIMESTAMP   OPTIONS (allow_commit_timestamp=true),
	) PRIMARY KEY (EnterpriseId, SubjectKind, SubjectKey)`,

	// LifecycleIntentsByDeadline is the sweep's read path: "what work in THIS scope
	// is overdue?"
	//
	// SCOPE LEADS THE INDEX, AND THAT IS NOT ARBITRARY. The first design indexed
	// Deadline alone and accepted a residual hotspot on it — a monotonically
	// increasing timestamp as a leading key is the textbook Spanner hotspot, argued
	// down on the grounds that lifecycle transitions are orders of magnitude rarer
	// than data-plane commits. Checking the shape against what the callers actually
	// ask for removed the need for that argument: no caller wants a global overdue
	// list. The agent sweep reconciles ONE REGION at a time
	// (add-cross-plane-reconciliation's ReconcileRegion / --region), and the dataset
	// sweep iterates configured data-plane databases. Enumeration is always scoped,
	// so leading with Scope serves every caller with a range read AND keeps the
	// timestamp out of the index prefix. A fleet-wide sweep is "iterate the
	// configured scopes", which both operator paths already do to reach their
	// databases.
	//
	// Do not "simplify" this back to an index on Deadline: it would reintroduce the
	// hotspot and serve no caller better.
	//
	// GLOBAL, not interleaved and not enterprise-led. A sweep asks "what is stuck in
	// this database", which spans tenants by nature — an EnterpriseId-led index could
	// not answer it without a scan per enterprise, and there is no request path that
	// wants a per-enterprise overdue list.
	`CREATE INDEX IF NOT EXISTS LifecycleIntentsByDeadline
		ON LifecycleIntents (Scope, Deadline)`,
}

// Subject kinds, stored in LifecycleIntents.SubjectKind. Like the dataset and schema
// status vocabularies, these strings are the PERSISTED form and must not be renamed
// without a migration.
//
// SubjectKey layout per kind — the mapping was settled against the agent plane's
// needs before this table was written, so a second consumer widens the table rather
// than adding its own. The enterprise is NOT part of the key: it is its own leading
// column, so a subject key names only the resource within its enterprise.
//
//	SubjectAgent    <AgentInstanceId>
//	SubjectDataset  <DatasetId>
//	SubjectSchema   <DatasetId>/<logicalTable>
const (
	// SubjectDataset: a dataset's own create/delete transition. Scope is the
	// data-plane database path the dataset is placed on.
	SubjectDataset = "dataset"
	// SubjectSchema: one logical table's asynchronous declaration. Scope is the
	// data-plane database path the declaration applies to. Separate from
	// SubjectDataset because a dataset holds many tables and each declaration
	// completes independently.
	SubjectSchema = "schema"
	// SubjectAgent: an agent workspace's spawn/destroy transition, for
	// add-cross-plane-reconciliation. Scope is the region id, because that change
	// reconciles one region at a time. Declared here rather than there so the two
	// planes cannot pick colliding kind strings.
	SubjectAgent = "agent"
	// SubjectEnterprise: a whole enterprise's erasure, for add-free-tier's dormancy
	// sweeper. Key is the enterprise id itself; Scope is "enterprise", because the
	// erasure spans every region the enterprise used. Only OpDelete, forward only.
	SubjectEnterprise = "enterprise"
)

// Operations, stored in LifecycleIntents.Operation.
//
// The intent records the OPERATION rather than a target-terminal-state column,
// because the terminal state is a function of (SubjectKind, Operation) — a delete
// ends deleted, a create ends either active or fully removed. Storing both would let
// the two disagree, and the disagreement would be silent.
const (
	// OpCreate: bring the subject into existence across both planes.
	OpCreate = "create"
	// OpDelete: remove the subject from both planes. Its terminal state is REMOVED;
	// a delete is never resolved by returning the subject to service, because a
	// partially torn-down resource must not be presented as healthy.
	OpDelete = "delete"
	// OpDeclare: apply one asynchronous schema declaration.
	OpDeclare = "declare"
	// OpSpawn / OpDestroy: the agent plane's names for create and delete. Distinct
	// strings rather than reusing OpCreate/OpDelete because the transitions are not
	// the same shape — a spawn has a publish step with no dataset analogue — and a
	// reader of a stored intent should be able to tell which lifecycle it belongs to.
	OpSpawn   = "spawn"
	OpDestroy = "destroy"
)

// Intent states, stored in LifecycleIntents.State. Every value describes work that
// is NOT finished — a finished intent is a deleted row, not a state.
const (
	// StatePending: recorded, not yet claimed by anyone. The ordinary state of an
	// in-flight transition being driven by the request that started it.
	StatePending = "PENDING"
	// StateCompleting: a sweep has claimed this intent and is driving it FORWARD to
	// its terminal state. Doubles as a claim, so a second concurrent sweep can see
	// the intent is already being worked rather than racing it.
	StateCompleting = "COMPLETING"
	// StateRollingBack: a sweep has claimed this intent and is UNDOING it. Only
	// reachable for operations that have a rollback direction — a delete has none
	// (see OpDelete).
	StateRollingBack = "ROLLING_BACK"
)
