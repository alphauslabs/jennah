// Package agentstore is the data layer for agent workspaces: the control-plane
// routing directory (in MainDB) and the shared data-plane objects (per region
// database) holding each agent's AgentInstances row and its interleaved memory.
//
// Tenancy is ROW-LEVEL. Every data-plane table lives in the database's default
// schema and leads its primary key with EnterpriseId, so an enterprise's rows form
// a contiguous key range and isolation is enforced by a mandatory
// `WHERE EnterpriseId = @ent` predicate (plus the AgentInstanceId clamp) on every
// read and write. There is no per-enterprise Spanner named schema: the earlier
// schema-per-enterprise model could not host an ANN vector index or a property
// graph inside a named schema on the target Spanner instance, whereas the default
// schema supports both. A welcome consequence is that NO identifier is ever
// interpolated into query text — every caller value binds as a parameter, so the
// SQL-identifier-injection surface the named-schema derivation had to guard is gone.
//
// The security boundary therefore lives in two places, both server-controlled:
// the verified access token supplies EnterpriseId (authctx, never the request
// body), and this layer binds it into every statement. Callers MUST never issue a
// data-plane query that is not clamped to the caller's EnterpriseId.
//
// NAMING DEBT: AgentInstanceId holds a SCOPE id, not only an agent id. The second
// tenancy level is a memory scope (an isolated context bucket owned by one
// enterprise) of which an agent workspace is one kind; the column carries the
// name of the only kind that existed when the schema was written, and keeps it
// because a Spanner primary key cannot be altered. Read it as "scope id"
// throughout this package. See scope.go, which holds the resolved-scope-set type
// the clamp is bound from, and notes/jennah-arch.md §1.
package agentstore
