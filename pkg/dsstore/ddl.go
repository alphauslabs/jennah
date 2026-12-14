// Package dsstore is the application-datastore store layer (add-app-datastore):
// the control-plane dataset directory and, in later work, the schema catalog and
// the structured row transport over a dataset's user-defined tables.
//
// It is a sibling of agentstore, not a layer under it. The two data surfaces are
// peers: agentstore owns the system-defined agent-memory tables clamped to
// (EnterpriseId, AgentInstanceId); this package owns tenant-defined application
// tables clamped to (EnterpriseId, DatasetId). They share a control-plane database
// and the same tenancy discipline, and nothing else.
//
// TENANCY. Every statement in this package clamps EnterpriseId with a bound
// parameter, and every statement over an application table additionally clamps
// DatasetId. That is enforced statically by TestEveryStatementClampsTenancy in
// this package — the counterpart to agentstore's TestEveryStatementClampsEnterprise,
// with DatasetId in place of AgentInstanceId as the resource clamp. The guarantee
// is package-wide, so a new query builder that forgets a clamp fails the build
// rather than needing to be remembered.
package dsstore

import (
	"fmt"

	"github.com/alphauslabs/jennah/pkg/schemachk"
)

// DatastoreCapability is the capability name the datastore data-plane inventory
// reports under, in logs, operator output, and refusals.
const DatastoreCapability = "datastore"

// DataPlaneInventory declares every SYSTEM-DEFINED object DataPlaneDDL creates on
// a database a dataset can be placed on: the commit-key table, and nothing else.
//
// It is the datastore's half of the currency check, and it is evaluated SEPARATELY
// from the agent platform's (agentstore.DataPlaneInventory) because the two blocks
// are provisioned independently: a database serving datasets and not agents, or the
// reverse, is a real deployment shape, so a database behind for one must not be
// reported as behind for the other.
//
// A tenant's own dataset tables are deliberately absent, and that is a difference in
// kind rather than an omission: those tables are DECLARED BY CALLERS at runtime,
// their presence is tracked per dataset in the schema catalog (DatasetTables.Status),
// and a missing one is a fact about one dataset rather than about this binary's
// requirements. This inventory holds only what `jennah migrate` provisions.
//
// Held in agreement with DataPlaneDDL by TestInventoryMatchesDDL, exactly as the
// agent-platform inventory is.
var DataPlaneInventory = schemachk.Inventory{
	Capability: DatastoreCapability,
	Tables: []schemachk.Table{
		{Name: CommitKeysTable, Columns: []string{
			"CommitTimestamp", "DatasetId", "EnterpriseId", "Fingerprint", "IdempotencyKey", "Receipt",
		}},
	},
}

// ControlPlaneDDL is the dataset directory in MainDB, applied by `jennah migrate`
// alongside the auth schema and the agent directory.
//
// DatasetDirectory maps a dataset to its location and the physical
// data-plane database it was placed on, so an application request can be routed by
// DatasetId. It doubles as the read model for Get/List: it denormalizes the
// dataset's display name, status, and creation time so those reads never cross
// into the data plane.
//
// Keyed by (EnterpriseId, DatasetId) — the same shape as AgentDirectory and for
// the same two reasons: an enterprise's datasets form a contiguous key range (so
// ListDatasets is a prefix scan that a keyset cursor walks in key order), and a
// DatasetId is only ever addressable under its owning enterprise.
var ControlPlaneDDL = []string{
	`CREATE TABLE IF NOT EXISTS DatasetDirectory (
		EnterpriseId   STRING(64)  NOT NULL,
		DatasetId      STRING(128) NOT NULL,
		DisplayName    STRING(256),
		Location  STRING(64)  NOT NULL,
		Database       STRING(512) NOT NULL,
		Status         STRING(16)  NOT NULL,
		StatusDetail   STRING(MAX),
		CreatedAt      TIMESTAMP   NOT NULL OPTIONS (allow_commit_timestamp=true),
		UpdatedAt      TIMESTAMP   OPTIONS (allow_commit_timestamp=true),
		DeletedAt      TIMESTAMP,
	) PRIMARY KEY (EnterpriseId, DatasetId)`,
}

// Dataset lifecycle status values, stored in DatasetDirectory.Status. They mirror
// the proto enum; the strings are the persisted form and must not be renamed
// without a migration.
const (
	// StatusActive: the data-plane database exists and the directory row is
	// registered. Tables may be declared and data committed.
	StatusActive = "ACTIVE"
	// StatusProvisioning: the data-plane database for the chosen Spanner
	// configuration is being created. No table may be declared yet.
	StatusProvisioning = "PROVISIONING"
	// StatusFailed: provisioning failed; StatusDetail carries the reason.
	StatusFailed = "FAILED"
	// StatusDeleting: teardown is in flight; the dataset accepts no reads or
	// writes. A row in this state is not yet tombstoned, so a crashed teardown is
	// still discoverable rather than being indistinguishable from a live dataset.
	StatusDeleting = "DELETING"
)

// MaxDatasetIDLen bounds a caller-chosen dataset id, matching the
// DatasetDirectory.DatasetId column width and authz.MaxAgentIDLen. The two are
// equal deliberately: a dataset id must satisfy the same selector-writability
// constraints an agent id does (see authz.IsValidResourceID), so a divergence in
// width would make some ids unselectable.
const MaxDatasetIDLen = 128

// CatalogDDL is the schema catalog in MainDB, applied by `jennah migrate`
// alongside the dataset directory.
//
// The catalog is the LOGICAL->PHYSICAL registry, and it is what keeps the
// platform's no-raw-caller-identifier guarantee intact now that schemas are
// tenant-defined. Callers name logical objects; the catalog holds the physical
// identifier the control plane minted for each; only the physical one reaches
// query text. A logical name absent from the catalog resolves to not-found, never
// to a fallthrough that interpolates the caller's string — which is what makes
// identifier injection structurally impossible rather than merely filtered.
//
// It lives in the CONTROL plane, not beside the tables it describes, for the same
// reason the dataset directory does: resolution happens on every application
// request, and a data-plane round trip to learn where to route would defeat the
// point. It is deliberately NOT cached (see cpcache.TableDatasetDirectory): a
// stale catalog would resolve a logical name to a physical one that no longer
// exists, turning a latency optimization into a correctness bug.
var CatalogDDL = []string{
	// DatasetTables is one row per declared logical table.
	//
	// PhysicalName is the minted identifier — never the caller's string, and
	// unique across the whole data-plane database rather than per dataset, because
	// datasets are PACKED onto a shared database and two tenants may both declare
	// "orders". Uniqueness is enforced by the mint (a dataset discriminator is part
	// of the name), not by an index that would have to span databases.
	`CREATE TABLE IF NOT EXISTS DatasetTables (
		EnterpriseId  STRING(64)  NOT NULL,
		DatasetId     STRING(128) NOT NULL,
		LogicalName   STRING(128) NOT NULL,
		PhysicalName  STRING(128) NOT NULL,
		PrimaryKey    ARRAY<STRING(128)>,
		Status        STRING(16)  NOT NULL,
		StatusDetail  STRING(MAX),
		CreatedAt     TIMESTAMP   NOT NULL OPTIONS (allow_commit_timestamp=true),
		UpdatedAt     TIMESTAMP   OPTIONS (allow_commit_timestamp=true),
		DeletedAt     TIMESTAMP,
	) PRIMARY KEY (EnterpriseId, DatasetId, LogicalName)`,

	// DatasetColumns is one row per declared column, INTERLEAVED in its table so a
	// table's columns are physically adjacent and read in one scan, and so
	// dropping a table's catalog row removes its columns with it.
	//
	// Managed is true for a column the PLATFORM added rather than the tenant (the
	// truncation columns that accompany a managed vector column). A managed column
	// counts against the tenant's column ceiling — the cost belongs to the table
	// that opted into managed embedding — but cannot be declared or written by a
	// caller.
	`CREATE TABLE IF NOT EXISTS DatasetColumns (
		EnterpriseId  STRING(64)  NOT NULL,
		DatasetId     STRING(128) NOT NULL,
		LogicalName   STRING(128) NOT NULL,
		ColumnName    STRING(128) NOT NULL,
		PhysicalName  STRING(128) NOT NULL,
		ColumnType    STRING(32)  NOT NULL,
		Nullable      BOOL        NOT NULL,
		Managed       BOOL        NOT NULL,
		VectorDims    INT64,
		SourceColumn  STRING(128),
		EmbeddingGen  STRING(64),
		CreatedAt     TIMESTAMP   NOT NULL OPTIONS (allow_commit_timestamp=true),
		DeletedAt     TIMESTAMP,
	) PRIMARY KEY (EnterpriseId, DatasetId, LogicalName, ColumnName),
	  INTERLEAVE IN PARENT DatasetTables ON DELETE CASCADE`,

	// DatasetIndexes is one row per declared secondary index, interleaved for the
	// same reasons.
	`CREATE TABLE IF NOT EXISTS DatasetIndexes (
		EnterpriseId  STRING(64)  NOT NULL,
		DatasetId     STRING(128) NOT NULL,
		LogicalName   STRING(128) NOT NULL,
		IndexName     STRING(128) NOT NULL,
		PhysicalName  STRING(128) NOT NULL,
		Columns       ARRAY<STRING(128)>,
		Unique        BOOL        NOT NULL,
		Status        STRING(16)  NOT NULL,
		CreatedAt     TIMESTAMP   NOT NULL OPTIONS (allow_commit_timestamp=true),
		DeletedAt     TIMESTAMP,
	) PRIMARY KEY (EnterpriseId, DatasetId, LogicalName, IndexName),
	  INTERLEAVE IN PARENT DatasetTables ON DELETE CASCADE`,
}

// CommitKeysTable is the platform-owned idempotency-key record
// (add-commit-idempotency). It lives on the DATA plane, not beside the catalog,
// because the record and the operations it covers must be one transaction: a key
// row exists if and only if the commit it describes committed, and a control-plane
// row cannot enlist in a data-plane read-write transaction.
//
// The name is dataset-specific deliberately. A generic table shared with a future
// memory:commit key would have to hold a different resource clamp
// (AgentInstanceId, not DatasetId), so one table could not carry both without a
// nullable clamp column — which is exactly the shape a tenancy guard cannot
// enforce. Reuse, if it ever arrives, means a sibling table with the same design,
// not this one widened.
const CommitKeysTable = "DatasetCommitKeys"

// Commit-key retention bounds. The window is part of the API contract rather than
// an implementation detail, and Spanner's row deletion policy accepts WHOLE DAYS
// ONLY — `INTERVAL 6 HOUR` is a DDL parse error — so the configured value is a
// count of days and one day is the floor.
//
// Retention is also a LOWER bound in a second sense: an expired row stays readable
// until the background deleter collects it (Spanner documents "typically within 72
// hours"), so a key may keep answering a resend well after the window. The contract
// promises AT LEAST this long, never exactly this long.
const (
	DefaultCommitKeyRetentionDays = 1
	MinCommitKeyRetentionDays     = 1
)

// MaxIdempotencyKeyLen bounds a caller-chosen key, matching the
// DatasetCommitKeys.IdempotencyKey column width. A key is opaque to the platform,
// so the only thing to enforce is that it fits the column rather than being
// truncated into a collision with someone else's key.
const MaxIdempotencyKeyLen = 256

// DataPlaneDDL is the platform-owned schema provisioned on every data-plane
// database that can hold a dataset, applied by `jennah migrate` alongside
// agentstore's agent-platform schema. Like that schema it is applied ONCE per
// database, not per dataset: tenancy is row-level.
//
// DatasetCommitKeys holds one row per idempotency key a commit carried. The row
// records what the commit RETURNED, so a resend can be answered from it without
// re-applying anything: the original commit timestamp (which is also the TTL
// column), the per-table counts, and the truncation reports. Storing the rendered
// receipt rather than enough to rebuild one is deliberate — a replayed receipt must
// be identical to the original, and rebuilding invites drift as receipt-building
// changes.
//
// Fingerprint is a hash of the request behind the key, so a key presented with a
// DIFFERENT body is refused rather than answered with another operation's outcome.
//
// Keyed (EnterpriseId, DatasetId, IdempotencyKey) like every other data-plane row,
// so keys cannot collide across tenants and one tenant cannot probe another's. NOT
// interleaved: a root table is what carries its own row deletion policy, and there
// is no parent row on this database to interleave under.
func DataPlaneDDL(retentionDays int) []string {
	return []string{
		fmt.Sprintf(`CREATE TABLE IF NOT EXISTS %s (
			EnterpriseId    STRING(64)  NOT NULL,
			DatasetId       STRING(128) NOT NULL,
			IdempotencyKey  STRING(%d)  NOT NULL,
			Fingerprint     STRING(64)  NOT NULL,
			CommitTimestamp TIMESTAMP   NOT NULL OPTIONS (allow_commit_timestamp=true),
			Receipt         JSON,
		) PRIMARY KEY (EnterpriseId, DatasetId, IdempotencyKey),
		  ROW DELETION POLICY (OLDER_THAN(CommitTimestamp, INTERVAL %d DAY))`,
			CommitKeysTable, MaxIdempotencyKeyLen, retentionDays),
	}
}

// ReplaceCommitKeyRetentionDDL retunes the retention window on a table that
// already exists.
//
// It is issued UNCONDITIONALLY after DataPlaneDDL, and that is not belt-and-braces:
// `CREATE TABLE IF NOT EXISTS` silently keeps an existing table's policy, so a
// changed config value would apply to fresh databases and be ignored on every
// database already provisioned — the configuration and the contract would disagree,
// invisibly, for exactly the deployments that have data in them.
func ReplaceCommitKeyRetentionDDL(retentionDays int) string {
	return fmt.Sprintf(`ALTER TABLE %s REPLACE ROW DELETION POLICY (OLDER_THAN(CommitTimestamp, INTERVAL %d DAY))`,
		CommitKeysTable, retentionDays)
}

// Schema apply-status values, stored in DatasetTables.Status and
// DatasetIndexes.Status. They mirror the proto enum; the strings are the
// persisted form.
const (
	// SchemaReady: the physical object exists and matches the declaration.
	SchemaReady = "READY"
	// SchemaPending: DDL has been accepted and is applying. Spanner schema changes
	// are queued and can take time, so this is the normal state immediately after
	// a declaration, not an error.
	SchemaPending = "PENDING"
	// SchemaFailed: the DDL failed to apply; StatusDetail carries the reason.
	SchemaFailed = "FAILED"
)
