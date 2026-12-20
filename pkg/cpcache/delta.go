package cpcache

import (
	"time"

	"cloud.google.com/go/spanner"
)

// Op is a delta's mutation kind.
type Op string

const (
	// OpUpsert creates or replaces the cached row for the delta's key.
	OpUpsert Op = "upsert"
	// OpDelete removes (tombstones) the cached row for the delta's key. It is
	// produced for a source row whose DeletedAt tombstone is set.
	OpDelete Op = "delete"
)

// scanDatasetDir maps a DatasetDirectory row to its cached placement payload.
func scanDatasetDir(r *spanner.Row) (string, Row, time.Time, bool, error) {
	var (
		entID, dsID          string
		cfg, database, st    string
		createdAt            time.Time
		deletedAt, updatedAt spanner.NullTime
	)
	if err := r.Columns(&entID, &dsID, &cfg, &database, &st, &createdAt, &deletedAt, &updatedAt); err != nil {
		return "", Row{}, time.Time{}, false, err
	}
	row := Row{
		EnterpriseID: entID,
		DatasetID:    dsID,
		Location:     cfg,
		Database:     database,
		Status:       st,
		CreatedAt:    createdAt,
	}
	return DatasetKey(entID, dsID), row, nullTime(updatedAt), deletedAt.Valid, nil
}

// Row is the cached column payload — both the value stored in the cache and the
// payload carried on a Delta. It is a union across the three cached tables; only
// the subset of fields relevant to a delta's table is populated. A zero-value
// time means the corresponding column is NULL.
//
//   - Enterprises      → EnterpriseID, TrialEndsAt, Tier, LexicalEnabledAt, LexicalReadyAt
//   - ApiKeys          → KeyID, EnterpriseID, CreatedByUserID, ExpiresAt, RevokedAt, Scopes, AgentSelectors, DatasetSelectors, SubjectSelectors
//   - AgentDirectory   → EnterpriseID, AgentInstanceID, AgentName, Region, Status, CreatedAt
//   - DatasetDirectory → EnterpriseID, DatasetID, Location, Database, Status, CreatedAt
type Row struct {
	EnterpriseID string    `json:"enterpriseId,omitempty"`
	TrialEndsAt  time.Time `json:"trialEndsAt"`
	// Tier is the enterprise's pricing/entitlement tier (see internal/entitlements).
	// Empty means the column is NULL — a row not yet backfilled — which readers
	// treat as the trial tier, matching what predated the column. It is cached so
	// counted-ceiling checks resolve a caller's limits with no Spanner read.
	Tier string `json:"tier,omitempty"`
	// AccessTokensInvalidBefore is the enterprise's access-token invalidation
	// watermark: an access token for this enterprise issued before it has been
	// superseded (by a tier change) and must be refreshed. Zero means nothing has
	// been invalidated. It is cached so the auth path can honor an invalidation with
	// no Spanner read — a cache miss simply skips the check, so a token can outlive
	// its invalidation by at most the cache's convergence, never longer than its own
	// TTL (the pre-existing behavior).
	AccessTokensInvalidBefore time.Time `json:"accessTokensInvalidBefore"`
	// LexicalEnabledAt is when the enterprise adopted the lexical retrieval channel
	// (add-hybrid-retrieval); zero means it has not. It is cached because the chunk
	// commit path consults it on EVERY write to decide whether to stamp the per-row
	// adoption marker, and an uncached read would put a control-plane round trip in
	// front of every memory write.
	//
	// Staleness is bounded and self-healing in the direction that matters. A stale
	// ZERO right after an enable leaves a few chunks unmarked, and the enable's
	// backfill covers exactly those rows. A stale NON-zero right after a withdrawal
	// marks a few chunks that did not need marking, which costs index storage and
	// nothing else. Neither can produce a wrong answer, because the READ path gates
	// the lexical channel on this column rather than on what any chunk row carries,
	// so a marked chunk in a withdrawn enterprise is simply never searched.
	LexicalEnabledAt time.Time `json:"lexicalEnabledAt"`
	// LexicalReadyAt is when the enterprise's chunks were verified fully indexed, so
	// the lexical channel may be SERVED for it; zero means not ready. It is a separate
	// fact from LexicalEnabledAt because marking has to START before serving can, and
	// serving from the gap between them would rank over a partial index.
	//
	// This is the one the READ path gates on. The commit path gates on
	// LexicalEnabledAt.
	LexicalReadyAt time.Time `json:"lexicalReadyAt"`
	// GatewayPlanEndedAt is when a tier change last took the agent gateway away
	// from the enterprise (gateway-in-trial). Zero means the column is NULL, in
	// which case callers fall back to TrialEndsAt. It is cached so ext_authz and
	// WhoAmI resolve gateway grace state from memory with no Spanner read.
	GatewayPlanEndedAt time.Time `json:"gatewayPlanEndedAt"`
	KeyID              string    `json:"keyId,omitempty"`
	CreatedByUserID    string    `json:"createdByUserId,omitempty"`
	ExpiresAt          time.Time `json:"expiresAt"`
	RevokedAt          time.Time `json:"revokedAt"`
	// Scopes is the API-key row's RBAC permission scope set; nil/empty means the
	// key carries no explicit scope (resolves to the member-equivalent default).
	Scopes          []string  `json:"scopes,omitempty"`
	AgentInstanceID string    `json:"agentInstanceId,omitempty"`
	AgentName       string    `json:"agentName,omitempty"`
	Region          string    `json:"region,omitempty"`
	Status          string    `json:"status,omitempty"`
	CreatedAt       time.Time `json:"createdAt"`
	// ScopeKind is the scope's kind ('agent' or 'subject'), cached for the same
	// reason the region is: it is consulted on EVERY memory request, because it
	// selects the selector namespace that authorizes the request, and the
	// authoritative record of it lives in the data-plane database that the
	// resolution itself is choosing. An uncached kind would put a control-plane read
	// (and for a scope homed elsewhere a cross-region one) in front of every memory
	// read and write.
	//
	// It needs NO invalidation: kind is fixed at creation, so a cached kind cannot be
	// contradicted by a later write and a stale entry cannot report a namespace other
	// than the one that has always governed the scope. Empty means the column was
	// NULL (an entry written before the kind existed) and resolves as 'agent'; see
	// agentstore.ScopeKindOf, which owns that default.
	ScopeKind string `json:"scopeKind,omitempty"`
	// Memberships → the caller's role in the enterprise (built-in name or a custom
	// RoleId). Roles → the custom role's explicit permission set.
	MembershipRole string   `json:"membershipRole,omitempty"`
	Permissions    []string `json:"permissions,omitempty"`
	// AgentSelectors is the agent reach of the row's grant — a custom role's or an
	// API key's. It rides in the same cached row as Permissions so the selector
	// layer resolves on the hot path with no extra Spanner read, and so a selector
	// narrowing propagates on the existing delta (both bump the same UpdatedAt).
	// Nil/empty means the grant reaches no agent; it is never "unrestricted".
	AgentSelectors []string `json:"agentSelectors,omitempty"`
	// DatasetSelectors is the DATASET reach of the row's grant (add-app-datastore),
	// the second selector namespace. It rides in the same cached row as
	// AgentSelectors for the same reasons, and is kept as a SEPARATE field rather
	// than merged into one list because reach is contained and matched per
	// namespace — a merged list would make agent reach indistinguishable from
	// dataset reach at the point of the match. Nil/empty means the grant reaches no
	// dataset.
	DatasetSelectors []string `json:"datasetSelectors,omitempty"`
	// SubjectSelectors is the SUBJECT reach of the row's grant (add-memory-scopes),
	// the third namespace, kept separate from the other two for the same reason they
	// are separate from each other: reach is contained and matched per namespace, and
	// a merged list would make agent reach indistinguishable from reach over a
	// person's memory at the point of the match. Nil/empty means the grant reaches no
	// subject, which is what every existing role and key carries, because this column
	// is deliberately not backfilled.
	SubjectSelectors []string `json:"subjectSelectors,omitempty"`
	// DatasetDirectory → the dataset's PLACEMENT: which location it
	// was created on and which physical data-plane database holds it, plus its
	// lifecycle status so a request against a PROVISIONING or DELETING dataset is
	// refused without a Spanner read, and its CreatedAt as the dataset's GENERATION
	// (see datasetDirCols). The schema catalog is deliberately absent — see
	// TableDatasetDirectory.
	DatasetID string `json:"datasetId,omitempty"`
	Location  string `json:"location,omitempty"`
	Database  string `json:"database,omitempty"`
}

// Delta is one row change fanned out from the leader to followers over hedge. It
// is applied idempotently and last-writer-wins by CommitTs (see Cache.Apply).
type Delta struct {
	Table    string    `json:"table"`    // one of the Table* constants
	Key      string    `json:"key"`      // cache key within Table (see CacheKey)
	Op       Op        `json:"op"`       // upsert or delete
	Row      Row       `json:"row"`      // payload (zero-ish for a delete)
	CommitTs time.Time `json:"commitTs"` // source row UpdatedAt; the LWW ordering key
}

// dirKey composes the AgentDirectory cache key from its (EnterpriseId,
// AgentInstanceId) primary key. The NUL separator can never appear in either id.
func dirKey(enterpriseID, agentInstanceID string) string {
	return enterpriseID + "\x00" + agentInstanceID
}

// AgentDirKey is the exported form of dirKey, for producers building an
// AgentDirectory delta (the enterprise/api-key tables key directly on their id /
// hash and need no helper).
func AgentDirKey(enterpriseID, agentInstanceID string) string {
	return dirKey(enterpriseID, agentInstanceID)
}

// MembershipKey composes the Memberships cache key from its (UserId,
// EnterpriseId) primary key. The NUL separator can never appear in either id.
func MembershipKey(userID, enterpriseID string) string {
	return userID + "\x00" + enterpriseID
}

// RoleKey composes the Roles cache key from its (EnterpriseId, RoleId) primary
// key.
func RoleKey(enterpriseID, roleID string) string {
	return enterpriseID + "\x00" + roleID
}

// DatasetKey composes the DatasetDirectory cache key from its
// (EnterpriseId, DatasetId) primary key.
func DatasetKey(enterpriseID, datasetID string) string {
	return enterpriseID + "\x00" + datasetID
}

// Per-table column lists read by both the puller and the full-reload bootstrap.
var (
	enterpriseCols = []string{"EnterpriseId", "TrialEndsAt", "Tier", "AccessTokensInvalidBefore", "LexicalEnabledAt", "LexicalReadyAt", "GatewayPlanEndedAt", "DeletedAt", "UpdatedAt"}
	apiKeyCols     = []string{"KeyId", "KeyHash", "EnterpriseId", "CreatedByUserId", "ExpiresAt", "RevokedAt", "Scopes", "AgentSelectors", "DatasetSelectors", "SubjectSelectors", "DeletedAt", "UpdatedAt"}
	agentDirCols   = []string{"EnterpriseId", "AgentInstanceId", "AgentName", "Region", "Status", "CreatedAt", "DeletedAt", "UpdatedAt", "ScopeKind"}
	membershipCols = []string{"UserId", "EnterpriseId", "Role", "DeletedAt", "UpdatedAt"}
	roleCols       = []string{"EnterpriseId", "RoleId", "Permissions", "AgentSelectors", "DatasetSelectors", "SubjectSelectors", "DeletedAt", "UpdatedAt"}
	// Placement only — DisplayName and the rest of the directory row are read
	// live, because nothing on the hot path needs them.
	//
	// CreatedAt is the exception to "placement only", and it is here for identity
	// rather than for placement: a dataset id is RECLAIMABLE after teardown (see
	// dsstore.InsertDataset), so the id alone does not say WHICH dataset a cached
	// answer describes. The creation instant distinguishes one occupant of an id from
	// the next, and the schema-catalog cache keys its views on it so a cached schema
	// cannot outlive the dataset it was read for.
	datasetDirCols = []string{"EnterpriseId", "DatasetId", "Location", "Database", "Status", "CreatedAt", "DeletedAt", "UpdatedAt"}
	colsByTable    = map[string][]string{
		TableEnterprises:      enterpriseCols,
		TableApiKeys:          apiKeyCols,
		TableAgentDirectory:   agentDirCols,
		TableMemberships:      membershipCols,
		TableRoles:            roleCols,
		TableDatasetDirectory: datasetDirCols,
	}
	scannerByTable = map[string]func(*spanner.Row) (key string, row Row, commitTs time.Time, deleted bool, err error){
		TableEnterprises:      scanEnterprise,
		TableApiKeys:          scanAPIKey,
		TableAgentDirectory:   scanAgentDir,
		TableMemberships:      scanMembership,
		TableRoles:            scanRole,
		TableDatasetDirectory: scanDatasetDir,
	}
)

// nullTime returns the time value or the zero time when the column is NULL.
func nullTime(nt spanner.NullTime) time.Time {
	if nt.Valid {
		return nt.Time
	}
	return time.Time{}
}

func scanEnterprise(r *spanner.Row) (string, Row, time.Time, bool, error) {
	var (
		entID                string
		trialEndsAt          spanner.NullTime
		tier                 spanner.NullString
		invalidBefore        spanner.NullTime
		lexicalEnabledAt     spanner.NullTime
		lexicalReadyAt       spanner.NullTime
		gatewayPlanEndedAt   spanner.NullTime
		deletedAt, updatedAt spanner.NullTime
	)
	if err := r.Columns(&entID, &trialEndsAt, &tier, &invalidBefore, &lexicalEnabledAt, &lexicalReadyAt, &gatewayPlanEndedAt, &deletedAt, &updatedAt); err != nil {
		return "", Row{}, time.Time{}, false, err
	}
	row := Row{
		EnterpriseID:              entID,
		TrialEndsAt:               nullTime(trialEndsAt),
		Tier:                      tier.StringVal,
		AccessTokensInvalidBefore: nullTime(invalidBefore),
		LexicalEnabledAt:          nullTime(lexicalEnabledAt),
		LexicalReadyAt:            nullTime(lexicalReadyAt),
		GatewayPlanEndedAt:        nullTime(gatewayPlanEndedAt),
	}
	return entID, row, nullTime(updatedAt), deletedAt.Valid, nil
}

func scanAPIKey(r *spanner.Row) (string, Row, time.Time, bool, error) {
	var (
		keyID, keyHash, entID, createdBy string
		expiresAt, revokedAt             spanner.NullTime
		scopes, agentSels, datasetSels   []string
		subjectSels                      []string
		deletedAt, updatedAt             spanner.NullTime
	)
	if err := r.Columns(&keyID, &keyHash, &entID, &createdBy, &expiresAt, &revokedAt, &scopes, &agentSels, &datasetSels, &subjectSels, &deletedAt, &updatedAt); err != nil {
		return "", Row{}, time.Time{}, false, err
	}
	row := Row{
		KeyID:            keyID,
		EnterpriseID:     entID,
		CreatedByUserID:  createdBy,
		ExpiresAt:        nullTime(expiresAt),
		RevokedAt:        nullTime(revokedAt),
		Scopes:           scopes,
		AgentSelectors:   agentSels,
		DatasetSelectors: datasetSels,
		SubjectSelectors: subjectSels,
	}
	return keyHash, row, nullTime(updatedAt), deletedAt.Valid, nil
}

func scanMembership(r *spanner.Row) (string, Row, time.Time, bool, error) {
	var (
		userID, entID, role  string
		deletedAt, updatedAt spanner.NullTime
	)
	if err := r.Columns(&userID, &entID, &role, &deletedAt, &updatedAt); err != nil {
		return "", Row{}, time.Time{}, false, err
	}
	row := Row{EnterpriseID: entID, MembershipRole: role}
	return MembershipKey(userID, entID), row, nullTime(updatedAt), deletedAt.Valid, nil
}

func scanRole(r *spanner.Row) (string, Row, time.Time, bool, error) {
	var (
		entID, roleID                       string
		permissions, agentSels, datasetSels []string
		subjectSels                         []string
		deletedAt, updatedAt                spanner.NullTime
	)
	if err := r.Columns(&entID, &roleID, &permissions, &agentSels, &datasetSels, &subjectSels, &deletedAt, &updatedAt); err != nil {
		return "", Row{}, time.Time{}, false, err
	}
	row := Row{
		EnterpriseID: entID, Permissions: permissions,
		AgentSelectors: agentSels, DatasetSelectors: datasetSels, SubjectSelectors: subjectSels,
	}
	return RoleKey(entID, roleID), row, nullTime(updatedAt), deletedAt.Valid, nil
}

func scanAgentDir(r *spanner.Row) (string, Row, time.Time, bool, error) {
	var (
		entID, agentID       string
		agentName, scopeKind spanner.NullString
		region, statusStr    string
		createdAt            time.Time
		deletedAt, updatedAt spanner.NullTime
	)
	if err := r.Columns(&entID, &agentID, &agentName, &region, &statusStr, &createdAt, &deletedAt, &updatedAt, &scopeKind); err != nil {
		return "", Row{}, time.Time{}, false, err
	}
	// ScopeKind is carried through as stored, NULL included: the empty-means-agent
	// default belongs to the reader (agentstore.ScopeKindOf) so it has one
	// definition, and a cache that substituted a value here would make a row that
	// predates the column indistinguishable from one written as an agent.
	row := Row{
		EnterpriseID:    entID,
		AgentInstanceID: agentID,
		AgentName:       agentName.StringVal,
		Region:          region,
		Status:          statusStr,
		CreatedAt:       createdAt,
		ScopeKind:       scopeKind.StringVal,
	}
	return dirKey(entID, agentID), row, nullTime(updatedAt), deletedAt.Valid, nil
}
