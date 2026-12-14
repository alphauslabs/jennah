// Package cpcache is the in-process, cross-node control-plane cache
// (add-controlplane-cache). It holds a full replica of three small, low-churn
// MainDB resolutions — API-key resolution, enterprise trial state, and
// the agent directory (routing) — so the hot data-plane paths resolve them from
// memory instead of reading Spanner on every request.
//
// The package is transport-agnostic and app-agnostic: it owns the cache data
// structure (Cache), the change-source abstraction (Puller) with a
// commit-timestamp polling implementation, and the wire delta type. The hedge
// broadcast wiring and leader lifecycle live in jennah/fleet, which composes
// this package with *app.Data; the read-path resolvers in authstore/agentstore
// consult a Cache passed in by the app.
package cpcache

// Cached MainDB tables. These identify a Delta's origin table and key the
// per-table watermarks; they match the Spanner table names verbatim.
const (
	TableEnterprises    = "Enterprises"
	TableApiKeys        = "ApiKeys"
	TableAgentDirectory = "AgentDirectory"
	// TableMemberships caches (UserId, EnterpriseId) → Role so the RBAC
	// authorization hot path resolves a caller's membership role from memory.
	TableMemberships = "Memberships"
	// TableRoles caches (EnterpriseId, RoleId) → permission set so custom-role
	// expansion on the hot path needs no Spanner read.
	TableRoles = "Roles"
	// TableDatasetDirectory caches (EnterpriseId, DatasetId) → PLACEMENT (which
	// data-plane database holds the dataset) so every application request resolves
	// its target database from memory (add-app-datastore).
	//
	// Placement ONLY. The schema catalog is deliberately not cached: it is large,
	// it changes on every declaration, and a stale catalog would resolve a logical
	// identifier to a physical one that no longer exists — turning the cache into a
	// correctness problem rather than a latency optimization. Placement is small,
	// changes once per dataset lifetime, and a stale entry is caught by the
	// dataset's own tenancy clamp.
	TableDatasetDirectory = "DatasetDirectory"
)

// Tables is the fixed set of cached tables, in a stable order for deterministic
// polling and reload.
var Tables = []string{TableEnterprises, TableApiKeys, TableAgentDirectory, TableMemberships, TableRoles, TableDatasetDirectory}

// WatermarkDDL provisions the puller checkpoint table in MainDB, applied by
// `jennah migrate`. Watermark is a plain app-written timestamp (the poller
// writes the source rows' commit timestamps into it), so it needs no
// allow_commit_timestamp option.
//
// One row per (hedge group, cached table) holds the highest commit timestamp
// that group's leader has polled and broadcast. A new leader resumes from its
// OWN group's rows after failover (design D6). Keyed by group because a
// broadcast reaches only the broadcaster's group: with one group per deployment
// region, a checkpoint shared across groups would let one region's progress
// move another region's resume point past changes its followers never received
// (fix-cache-watermark-per-group). A group with no rows starts from the
// beginning.
var WatermarkDDL = []string{
	`CREATE TABLE IF NOT EXISTS CacheWatermarks (
		GroupName STRING(128) NOT NULL,
		TableName STRING(64) NOT NULL,
		Watermark TIMESTAMP,
	) PRIMARY KEY (GroupName, TableName)`,
}
