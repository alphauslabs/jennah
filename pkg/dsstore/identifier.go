package dsstore

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"strconv"
	"strings"
)

// Identifier validation and minting — the two halves of the guardrail that
// replaces "no identifier is ever interpolated" now that schemas are
// tenant-defined.
//
// The invariant is re-stated, not abandoned: ONLY CATALOG-MINTED PHYSICAL
// IDENTIFIERS REACH QUERY TEXT; a raw caller string never does. That has two
// requirements, and both live here:
//
//  1. A logical name is validated against a strict grammar before it is ever
//     accepted, so nothing outside a tiny charset is even storable.
//  2. The physical name is MINTED by the platform from that logical name plus a
//     dataset discriminator, so what reaches DDL and DML is a value this package
//     constructed rather than a value a caller supplied.
//
// (2) is what actually carries the guarantee. (1) is defense in depth: even if a
// minting bug echoed its input, a validated logical name contains no character
// that could terminate an identifier or start a new clause. Neither alone is
// relied on.

const (
	// MaxLogicalNameLen bounds a logical table, column, or index name. It is well
	// under the physical column width so a minted name — which is longer than its
	// logical input — always fits.
	MaxLogicalNameLen = 64
	// physicalPrefix marks every minted identifier. It exists so a physical name
	// can never collide with a Spanner reserved word or with a system-defined
	// table in the shared data-plane database, whatever the tenant named the
	// object.
	physicalPrefix = "t_"
	// discriminatorLen is how many hex characters of the dataset discriminator are
	// spliced into a physical name. 12 hex chars is 48 bits: with a fleet bound of
	// thousands of datasets per database, collision probability is negligible, and
	// a collision would in any case be caught by CREATE TABLE failing rather than
	// silently aliasing two tenants' tables.
	discriminatorLen = 12
)

// reservedWords are identifiers a tenant may not use as a logical name.
//
// The list is deliberately NOT an attempt to enumerate every Spanner keyword —
// that list changes with the backend and a stale copy would reject valid names or
// admit newly-reserved ones. The minted physical name is prefixed precisely so
// keyword collision cannot matter physically. What this list protects is the
// LOGICAL namespace: names whose meaning inside the platform's own request shapes
// would be ambiguous, plus the handful of SQL words whose appearance in an error
// message or a client-side query builder would be confusing.
var reservedWords = map[string]bool{
	// Platform-reserved: these appear in request shapes and result rows, so a
	// column with one of these names would be ambiguous to read back.
	"enterpriseid": true, "datasetid": true, "_enterprise": true, "_dataset": true,
	// SQL words common enough that allowing them invites confusion downstream.
	"select": true, "from": true, "where": true, "table": true, "index": true,
	"insert": true, "update": true, "delete": true, "join": true, "order": true,
	"group": true, "having": true, "limit": true, "offset": true, "null": true,
	"true": true, "false": true, "and": true, "or": true, "not": true,
}

// managedColumnPrefix marks a column the platform added rather than the tenant.
// A logical name may not start with it (see ValidateLogicalName), so a caller can
// never declare a column that shadows a managed one.
//
// It does NOT lead with an underscore, which was the first choice and is invalid:
// Spanner refuses a column name starting with '_'. The prefix must therefore be a
// normal identifier that the platform simply reserves, which is why the logical
// namespace check is load-bearing rather than cosmetic — nothing about the
// physical name marks it as reserved to Spanner.
const managedColumnPrefix = "jennah_"

// ValidateLogicalName reports whether s is an acceptable logical table, column,
// or index name: `^[a-z][a-z0-9_]*$`, at most MaxLogicalNameLen characters, not a
// reserved word, and not in the managed namespace.
//
// The charset is narrower than Spanner's own identifier rules on purpose. It
// excludes '-' (so a name is a legal identifier in every client language that
// might map it to a field), uppercase (so name matching needs no case folding and
// two columns cannot differ only in case), and every quoting, escaping, and
// statement-terminating character. kind names the object for the error message.
func ValidateLogicalName(kind, s string) error {
	switch {
	case s == "":
		return fmt.Errorf("a %s name must not be empty", kind)
	case len(s) > MaxLogicalNameLen:
		return fmt.Errorf("a %s name must be at most %d characters, got %d", kind, MaxLogicalNameLen, len(s))
	case strings.HasPrefix(s, managedColumnPrefix):
		return fmt.Errorf("a %s name must not start with %q, which is reserved for platform-managed columns", kind, managedColumnPrefix)
	case reservedWords[s]:
		return fmt.Errorf("%q is a reserved word and cannot be used as a %s name", s, kind)
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case c >= 'a' && c <= 'z':
		case i > 0 && (c >= '0' && c <= '9' || c == '_'):
		default:
			return fmt.Errorf("a %s name must match ^[a-z][a-z0-9_]*$ (lowercase letters, digits and underscores, starting with a letter)", kind)
		}
	}
	return nil
}

// MintTableName returns the physical table identifier for a logical table name in
// a dataset.
//
// The result is a pure function of (enterprise, dataset, logical name), which
// matters more than it looks: a re-declaration must mint the SAME physical name,
// or an idempotent re-declare would create a second table instead of being a
// no-op. Determinism is what makes idempotence possible.
//
// The shape is prefix + discriminator + logical name:
//
//	t_9f2c1a7b4e08_orders
//
// The discriminator is derived from (EnterpriseId, DatasetId), so two tenants
// packed onto one shared database may both declare "orders" without colliding —
// which is a hard requirement, since packing is the whole placement model.
//
// The logical name is appended VERBATIM, and that is safe only because
// ValidateLogicalName ran first: it is already known to be `[a-z][a-z0-9_]*`,
// which contains nothing that could terminate an identifier. This function must
// never be called on an unvalidated string, which is why every caller path
// validates before minting and TestMintRejectsUnvalidated pins it.
func MintTableName(enterpriseID, datasetID, logical string) string {
	return physicalPrefix + discriminator(enterpriseID, datasetID) + "_" + logical
}

// DatasetNamespacePrefix returns the prefix every physical identifier minted for a
// dataset begins with — its whole physical namespace on the shared data-plane
// database.
//
// It exists for the operator repair path, which has to find a deleted dataset's
// leftover schema objects when its catalog rows are gone and their names can no
// longer be looked up. Because the prefix is derived from BOTH tenancy keys, a scan
// over it is confined to exactly one dataset by construction: reaching another
// dataset's objects would require its (EnterpriseId, DatasetId), which is the same
// thing a WHERE clamp asks for.
func DatasetNamespacePrefix(enterpriseID, datasetID string) string {
	return physicalPrefix + discriminator(enterpriseID, datasetID) + "_"
}

// MintIndexName returns the physical identifier for a secondary index. Indexes
// share the table namespace in Spanner, so they take the same discriminator and
// an additional table qualifier to keep two tables' same-named indexes distinct.
func MintIndexName(enterpriseID, datasetID, logicalTable, logicalIndex string) string {
	return physicalPrefix + discriminator(enterpriseID, datasetID) + "_" + logicalTable + "_ix_" + logicalIndex
}

// PhysicalColumnName returns the physical column identifier for a logical column.
//
// Columns are NOT discriminated, unlike tables: a column name is already scoped by
// the table it lives in, and every table is discriminated, so two tenants' "email"
// columns are in different tables and cannot collide. Leaving them undiscriminated
// keeps a physical schema legible to an operator reading it, which is worth
// something when debugging a shared database.
//
// It is still a MINTED value rather than the caller's string passed through: it is
// produced here, from a validated input, so the property "only identifiers this
// package constructed reach query text" holds uniformly for columns and tables
// alike, and no reader of the query compiler has to remember an exception.
func PhysicalColumnName(logical string) string { return logical }

// QuoteColumn renders a physical column identifier for statement TEXT: every
// column written into SQL or DDL goes through it (fix-reserved-column-names).
//
// Columns are not prefixed the way tables and indexes are, so a column may carry a
// name the backend reserves (`end`, `at`, `range`, `by`, ...), which the grammar
// rightly accepts: which words the backend reserves is not the caller's concern,
// and a word reserved later must not break a column declared before it. Bare, such
// a name is a syntax error in a column list, a key list, or an alias; quoted, it is
// an ordinary identifier.
//
// No escaping is done, and none is needed: every name reaching here was validated
// against `^[a-z][a-z0-9_]*$` (or is a platform-minted managed name of the same
// charset), so it cannot contain a backtick.
//
// PhysicalColumnName stays bare because its value is ALSO the column's real name:
// stored in the catalog, used as a mutation column, and compared with the backend's
// own schema. Only the statement text is quoted.
func QuoteColumn(physical string) string { return "`" + physical + "`" }

// KeysetColumn returns the RESULT-COLUMN ALIAS the query compiler projects the
// i-th term of the query's resolved Ordering under, so a keyset walk can be resumed
// from any page whatever the caller projected (fix-query-projection D1). The terms
// are the caller's sort columns, then the root primary key, then the key of every
// fan-out join (fix-keyset-order-agreement); the "pk" in the alias predates that and
// is kept because the alias never leaves the platform.
//
// It is in the managed namespace, which is what makes the alias load-bearing rather
// than cosmetic: ValidateLogicalName refuses a logical column starting with
// managedColumnPrefix, so an aliased key column CANNOT collide with a column the
// caller projected — including the case that motivates it, a join projecting a
// column whose name equals the root's own key. Collision-freedom is therefore a
// property of the namespace rather than a comparison someone has to remember to
// make, exactly as it is for DistanceColumn.
//
// The alias is positional rather than named after the column, because position is
// what the cursor's lexicographic comparison is ordered by: reading pk_0, pk_1, ...
// in order reconstructs the cursor in ordering order with no lookup, and two terms
// whose logical names differ only by table qualification cannot alias onto one name.
func KeysetColumn(i int) string {
	return managedColumnPrefix + "pk_" + strconv.Itoa(i)
}

// ManagedTruncatedColumn / ManagedTokenCountColumn are the physical names of the
// two truncation columns that accompany a managed vector column. They are minted
// per vector column so a table may carry more than one.
func ManagedTruncatedColumn(vectorColumn string) string {
	return managedColumnPrefix + vectorColumn + "_truncated"
}

func ManagedTokenCountColumn(vectorColumn string) string {
	return managedColumnPrefix + vectorColumn + "_token_count"
}

// discriminator derives the per-dataset identifier fragment. sha256 over a
// NUL-separated pair, so an enterprise id ending where a dataset id begins cannot
// produce the same input as a different split of the same characters.
func discriminator(enterpriseID, datasetID string) string {
	sum := sha256.Sum256([]byte(enterpriseID + "\x00" + datasetID))
	return hex.EncodeToString(sum[:])[:discriminatorLen]
}

// embeddingModelName / taskType* mirror the memory plane's constants. They are
// Jennah-owned identifiers spliced into generated statements as CONSTANTS, never
// derived from caller input.
//
// They are duplicated here rather than imported from agentstore because the two
// data surfaces are peers: importing one into the other to share three string
// constants would couple the application datastore to agent memory for no
// structural reason. TestEmbeddingConstantsMatchMemoryPlane pins them equal, so
// the duplication cannot drift silently.
const (
	embeddingModelName = "EmbeddingModel"
	taskTypeDocument   = "RETRIEVAL_DOCUMENT"
	taskTypeQuery      = "RETRIEVAL_QUERY"
)
