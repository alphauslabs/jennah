package authstore

import (
	"context"
	"errors"
	"strings"
	"time"

	"cloud.google.com/go/spanner"
	"github.com/alphauslabs/jennah/pkg/authz"
	"google.golang.org/api/iterator"
	"google.golang.org/grpc/codes"
)

// Role-related errors. These map to gRPC codes in the handler layer.
var (
	// ErrRoleNotFound is returned when a role id (or name) resolves to no Roles row
	// in the enterprise.
	ErrRoleNotFound = errors.New("role not found")
	// ErrRoleNameReserved is returned when a custom role would take a built-in role
	// name (root/admin/member).
	ErrRoleNameReserved = errors.New("role name is reserved for a built-in role")
	// ErrRoleNameBlank is returned when a role's name is empty or only whitespace.
	//
	// Spanner's NOT NULL on Roles.Name does not exclude "", so without this check a
	// blank name is storable from both write paths. It is not merely untidy: a role
	// is recognized by its name wherever it is assigned, and names are unique within
	// an enterprise, so the SECOND blank-named role is refused as a duplicate of a
	// name nobody typed.
	ErrRoleNameBlank = errors.New("role name is empty")
	// ErrRoleNameTaken is returned when another custom role in the enterprise
	// already uses the requested name.
	ErrRoleNameTaken = errors.New("a role with this name already exists")
	// ErrRoleInUse is returned by DeleteRole when the role is still assigned to at
	// least one member; the caller must reassign those members first.
	ErrRoleInUse = errors.New("role is assigned to one or more members")
	// ErrInvalidPermission is returned when a role's grant set contains a value
	// that is not a concrete catalog permission (e.g. a wildcard or a typo).
	ErrInvalidPermission = errors.New("grant contains a permission not in the catalog")
	// ErrInvalidSelector is returned when a role's agent-selector set contains a
	// value outside the selector grammar (a mid-string wildcard, a '/' separator, a
	// regex, an id that is not a valid agent id), or holds more than
	// authz.MaxSelectorsPerGrant entries.
	ErrInvalidSelector = errors.New("grant contains an invalid agent selector")
)

// Role is a custom, enterprise-scoped role: a named subset of the permission
// catalog. Built-in roles are never represented here (see authz).
type Role struct {
	RoleID       string
	EnterpriseID string
	Name         string
	Permissions  []string
	// AgentSelectors is the role's agent reach — the orthogonal half of
	// Permissions. Nil/empty means holders reach NO agent, which is the default for
	// a role created without selectors and is never read as "unrestricted".
	AgentSelectors []string
	// DatasetSelectors is the role's dataset reach, the same mechanism in the
	// second selector namespace. Nil/empty means holders reach NO dataset. It is a
	// separate field, never merged with AgentSelectors, because reach is granted,
	// contained, and matched per namespace.
	DatasetSelectors []string
	// SubjectSelectors is the role's SUBJECT reach (add-memory-scopes), the third
	// namespace, kept separate for the same reason the first two are: reach is
	// granted, contained, and matched per namespace.
	SubjectSelectors []string
	CreatedAt        time.Time
	UpdatedAt        time.Time
}

// roleColumns is the column set read back for a Role.
var roleColumns = []string{"EnterpriseId", "RoleId", "Name", "Permissions", "AgentSelectors", "DatasetSelectors", "SubjectSelectors", "CreatedAt", "UpdatedAt"}

// selectorColumns maps a selector namespace to the Roles/ApiKeys column that
// stores it. A namespace with no column here is not storable, which is the
// fail-closed direction: a new namespace grants nothing until it is added.
var selectorColumns = map[authz.Namespace]string{
	authz.NamespaceAgent:   "AgentSelectors",
	authz.NamespaceDataset: "DatasetSelectors",
	authz.NamespaceSubject: "SubjectSelectors",
}

// validateRoleName rejects a blank name and returns the form to store.
//
// The name is TRIMMED rather than merely checked, so " Support " and "Support"
// cannot coexist as two roles that render identically in every listing and differ
// only in a character nobody can see. Trimming makes the uniqueness index do that
// work, instead of leaving it to whoever reads the table.
func validateRoleName(name string) (string, error) {
	trimmed := strings.TrimSpace(name)
	if trimmed == "" {
		return "", ErrRoleNameBlank
	}
	return trimmed, nil
}

// validatePermissions rejects any grant value that is not a concrete catalog
// permission: this is where wildcards and typos are refused (explicit-only
// storage). It does NOT enforce anti-escalation (subset of the caller); that is
// a handler-layer policy check against the caller's live permissions.
func validatePermissions(perms []string) error {
	for _, p := range perms {
		if !authz.IsKnown(authz.Permission(p)) {
			return ErrInvalidPermission
		}
	}
	return nil
}

// validateSelectors rejects any selector value outside its namespace's grammar,
// any set over the per-grant cap, and any namespace with no storage column. Like
// validatePermissions this is storage-level validation only: it does NOT enforce
// anti-escalation (containment by the caller's own reach) or the
// "* requires <namespace>.access:manage" rule, both of which are handler-layer
// policy against the caller's live grants.
func validateSelectors(selectors map[authz.Namespace][]string) error {
	for ns, ss := range selectors {
		if _, ok := selectorColumns[ns]; !ok {
			return ErrInvalidSelector
		}
		if _, err := authz.ParseSelectorSet(ns, ss); err != nil {
			return ErrInvalidSelector
		}
	}
	return nil
}

// CreateRole defines a new custom role in enterpriseID with the given name,
// explicit permission set, and per-namespace selector sets. It rejects a built-in
// name (ErrRoleNameReserved), a duplicate name in the enterprise
// (ErrRoleNameTaken), a grant containing a non-catalog permission
// (ErrInvalidPermission), and a malformed selector (ErrInvalidSelector).
//
// selectors is keyed by namespace; a namespace absent from the map (or present
// with an empty set) creates a role whose holders reach nothing in it. That is a
// legitimate, useful role — permissions without resource access — and never an
// error. It is also the default: a role created with only agent selectors reaches
// no dataset, and vice versa.
func (s *Store) CreateRole(ctx context.Context, enterpriseID, name string, perms []string, selectors map[authz.Namespace][]string) (*Role, error) {
	name, err := validateRoleName(name)
	if err != nil {
		return nil, err
	}
	if authz.IsBuiltinRole(name) {
		return nil, ErrRoleNameReserved
	}
	if err := validatePermissions(perms); err != nil {
		return nil, err
	}
	if err := validateSelectors(selectors); err != nil {
		return nil, err
	}
	roleID := newID()
	err = s.readWriteTxn(ctx, "CreateRole", func(ctx context.Context, txn *spanner.ReadWriteTransaction) error {
		taken, err := nameTaken(ctx, txn, enterpriseID, name, "")
		if err != nil {
			return err
		}
		if taken {
			return ErrRoleNameTaken
		}
		cols := map[string]any{
			"EnterpriseId": enterpriseID,
			"RoleId":       roleID,
			"Name":         name,
			"Permissions":  perms,
			"CreatedAt":    spanner.CommitTimestamp,
			"UpdatedAt":    spanner.CommitTimestamp,
		}
		for ns, ss := range selectors {
			cols[selectorColumns[ns]] = ss
		}
		return txn.BufferWrite([]*spanner.Mutation{spanner.InsertMap("Roles", cols)})
	})
	if err != nil {
		return nil, err
	}
	return s.GetRole(ctx, enterpriseID, roleID)
}

// RoleUpdate is the set of changes UpdateRole applies. A NIL FIELD IS ONE THE
// CALLER DID NOT SUPPLY, and the mutation leaves that column alone.
//
// Every field is optional on purpose, and pointers rather than plain values are
// what makes that expressible. A plain string cannot distinguish "leave the name"
// from "set the name to empty", and a plain slice cannot distinguish "leave the
// grants" from "revoke every grant". Both distinctions are load-bearing: the
// second one, written the wrong way round, empties the permission set of a role
// its holders are relying on and reports success.
//
// Permissions is a *[]string rather than a []string plus a flag so that it reads
// the same way Selectors does: supplied means write, and a supplied EMPTY value
// means write empty. Clearing a role's grants is therefore a pointer to an empty
// slice, which is a thing a caller has to construct rather than something they
// arrive at by omission.
type RoleUpdate struct {
	// Name, when supplied, is validated and trimmed like CreateRole's. Supplying a
	// blank one is ErrRoleNameBlank rather than a way to clear it.
	Name *string
	// Permissions, when supplied, replaces the grant set wholesale. A pointer to an
	// empty slice revokes every grant.
	Permissions *[]string
	// Selectors is keyed by namespace, and a namespace ABSENT from the map leaves
	// its stored set untouched while one present (including with an empty slice)
	// replaces it wholesale. Absence is per namespace, so updating agent reach never
	// disturbs dataset reach.
	Selectors map[authz.Namespace][]string
}

// UpdateRole applies upd to a role, writing ONLY the columns upd supplies.
// Returns ErrRoleNotFound if the role does not exist in the enterprise.
//
// Writing only what was supplied is the whole point. Proto3 cannot distinguish an
// omitted field from an empty one, so a store that wrote every column every time
// made a rename indistinguishable from a revocation at the layer where it matters,
// and a client that merely renamed a role silently stripped its holders' access.
// The selector map has always worked this way; the name and the permission set now
// do too.
func (s *Store) UpdateRole(ctx context.Context, enterpriseID, roleID string, upd RoleUpdate) (*Role, error) {
	var name string
	if upd.Name != nil {
		trimmed, err := validateRoleName(*upd.Name)
		if err != nil {
			return nil, err
		}
		if authz.IsBuiltinRole(trimmed) {
			return nil, ErrRoleNameReserved
		}
		name = trimmed
	}
	if upd.Permissions != nil {
		if err := validatePermissions(*upd.Permissions); err != nil {
			return nil, err
		}
	}
	if err := validateSelectors(upd.Selectors); err != nil {
		return nil, err
	}
	err := s.readWriteTxn(ctx, "UpdateRole", func(ctx context.Context, txn *spanner.ReadWriteTransaction) error {
		erow, err := txn.ReadRow(ctx, "Roles", spanner.Key{enterpriseID, roleID}, []string{"DeletedAt"})
		if spanner.ErrCode(err) == codes.NotFound {
			return ErrRoleNotFound
		}
		if err != nil {
			return err
		}
		var eDeleted spanner.NullTime
		if cerr := erow.Column(0, &eDeleted); cerr != nil {
			return cerr
		}
		if eDeleted.Valid {
			return ErrRoleNotFound
		}
		cols := map[string]any{
			"EnterpriseId": enterpriseID,
			"RoleId":       roleID,
			"UpdatedAt":    spanner.CommitTimestamp,
		}
		// Omitting a column from the mutation is what leaves it alone: an UpdateMap
		// writes only the keys it carries. That is the single mechanism behind every
		// "unchanged" in this method.
		if upd.Name != nil {
			// Uniqueness is only worth a query when the name is actually being
			// written. Checking an unsupplied name would mean querying for a value
			// this call does not have.
			taken, err := nameTaken(ctx, txn, enterpriseID, name, roleID)
			if err != nil {
				return err
			}
			if taken {
				return ErrRoleNameTaken
			}
			cols["Name"] = name
		}
		if upd.Permissions != nil {
			cols["Permissions"] = *upd.Permissions
		}
		for ns, ss := range upd.Selectors {
			cols[selectorColumns[ns]] = ss
		}
		return txn.BufferWrite([]*spanner.Mutation{spanner.UpdateMap("Roles", cols)})
	})
	if err != nil {
		return nil, err
	}
	return s.GetRole(ctx, enterpriseID, roleID)
}

// DeleteRole removes a custom role. It hard-fails with ErrRoleInUse (deleting
// nothing) when the role is still assigned to any member of the enterprise, so
// a live membership can never dangle; the caller must reassign those members
// first. Returns ErrRoleNotFound when the role does not exist.
func (s *Store) DeleteRole(ctx context.Context, enterpriseID, roleID string) error {
	return s.readWriteTxn(ctx, "DeleteRole", func(ctx context.Context, txn *spanner.ReadWriteTransaction) error {
		row, err := txn.ReadRow(ctx, "Roles", spanner.Key{enterpriseID, roleID}, []string{"DeletedAt"})
		if spanner.ErrCode(err) == codes.NotFound {
			return ErrRoleNotFound
		}
		if err != nil {
			return err
		}
		var deletedAt spanner.NullTime
		if cerr := row.Column(0, &deletedAt); cerr != nil {
			return cerr
		}
		if deletedAt.Valid {
			return ErrRoleNotFound // already deleted
		}
		inUse, err := roleInUse(ctx, txn, enterpriseID, roleID)
		if err != nil {
			return err
		}
		if inUse {
			return ErrRoleInUse
		}
		// Tombstone (soft-delete) rather than hard-delete so the control-plane-cache
		// poller emits a delete delta and followers evict the cached role. Mangle Name
		// to the (unique) RoleId so the RolesByName unique index frees the human name
		// for reuse while the tombstone awaits GC.
		return txn.BufferWrite([]*spanner.Mutation{
			spanner.UpdateMap("Roles", map[string]any{
				"EnterpriseId": enterpriseID,
				"RoleId":       roleID,
				"Name":         roleID,
				"DeletedAt":    time.Now(),              // app-side; DeletedAt has no allow_commit_timestamp
				"UpdatedAt":    spanner.CommitTimestamp, // commit-ts drives the poller
			}),
		})
	})
}

// GetRole reads one live custom role by id, scoped to the enterprise. A
// tombstoned (soft-deleted) role is reported as ErrRoleNotFound.
func (s *Store) GetRole(ctx context.Context, enterpriseID, roleID string) (role *Role, err error) {
	defer logRead("GetRole", readStrong, time.Now(), &err)
	row, err := s.sc.Single().ReadRow(ctx, "Roles", spanner.Key{enterpriseID, roleID}, append(roleColumns, "DeletedAt"))
	if spanner.ErrCode(err) == codes.NotFound {
		return nil, ErrRoleNotFound
	}
	if err != nil {
		return nil, err
	}
	r, deletedAt, err := scanRoleWithTombstone(row)
	if err != nil {
		return nil, err
	}
	if deletedAt.Valid {
		return nil, ErrRoleNotFound
	}
	return r, nil
}

// GetRoleByName resolves a role by its human name within the enterprise, using
// the unique RolesByName index. It is how a caller-supplied role name maps to a
// stable RoleId for assignment.
func (s *Store) GetRoleByName(ctx context.Context, enterpriseID, name string) (role *Role, err error) {
	defer logRead("GetRoleByName", readStrong, time.Now(), &err)
	iter := s.sc.Single().Query(ctx, spanner.Statement{
		SQL:    `SELECT EnterpriseId, RoleId, Name, Permissions, AgentSelectors, DatasetSelectors, SubjectSelectors, CreatedAt, UpdatedAt FROM Roles WHERE EnterpriseId = @e AND Name = @n AND DeletedAt IS NULL`,
		Params: map[string]any{"e": enterpriseID, "n": name},
	})
	defer iter.Stop()
	row, err := iter.Next()
	if err != nil {
		if errors.Is(err, iterator.Done) {
			return nil, ErrRoleNotFound
		}
		return nil, err
	}
	return scanRole(row)
}

// ListRoles returns an enterprise's custom roles, ordered by name.
func (s *Store) ListRoles(ctx context.Context, enterpriseID string) (out []*Role, err error) {
	defer logRead("ListRoles", readStrong, time.Now(), &err)
	iter := s.sc.Single().Query(ctx, spanner.Statement{
		SQL:    `SELECT EnterpriseId, RoleId, Name, Permissions, AgentSelectors, DatasetSelectors, SubjectSelectors, CreatedAt, UpdatedAt FROM Roles WHERE EnterpriseId = @e AND DeletedAt IS NULL ORDER BY Name`,
		Params: map[string]any{"e": enterpriseID},
	})
	defer iter.Stop()
	err = iter.Do(func(r *spanner.Row) error {
		role, serr := scanRole(r)
		if serr != nil {
			return serr
		}
		out = append(out, role)
		return nil
	})
	return out, err
}

// nameTaken reports whether some role OTHER than excludeRoleID already uses name
// in the enterprise. excludeRoleID is "" on create.
func nameTaken(ctx context.Context, txn *spanner.ReadWriteTransaction, enterpriseID, name, excludeRoleID string) (bool, error) {
	iter := txn.Query(ctx, spanner.Statement{
		SQL:    `SELECT RoleId FROM Roles WHERE EnterpriseId = @e AND Name = @n AND DeletedAt IS NULL`,
		Params: map[string]any{"e": enterpriseID, "n": name},
	})
	defer iter.Stop()
	taken := false
	err := iter.Do(func(r *spanner.Row) error {
		var id string
		if cerr := r.Column(0, &id); cerr != nil {
			return cerr
		}
		if id != excludeRoleID {
			taken = true
		}
		return nil
	})
	return taken, err
}

// roleInUse reports whether any membership in the enterprise references roleID.
func roleInUse(ctx context.Context, txn *spanner.ReadWriteTransaction, enterpriseID, roleID string) (bool, error) {
	iter := txn.Query(ctx, spanner.Statement{
		SQL:    `SELECT UserId FROM Memberships WHERE EnterpriseId = @e AND Role = @r AND DeletedAt IS NULL LIMIT 1`,
		Params: map[string]any{"e": enterpriseID, "r": roleID},
	})
	defer iter.Stop()
	_, err := iter.Next()
	if err != nil {
		if errors.Is(err, iterator.Done) {
			return false, nil
		}
		return false, err
	}
	return true, nil
}

// scanRole maps a Roles row (roleColumns) to a Role, collapsing a NULL
// Permissions or selector array to an empty slice and a NULL UpdatedAt to the
// zero time. A NULL selector array is "no access in that namespace", never "all".
func scanRole(row *spanner.Row) (*Role, error) {
	var (
		r         Role
		updatedAt spanner.NullTime
	)
	if err := row.Columns(&r.EnterpriseID, &r.RoleID, &r.Name, &r.Permissions, &r.AgentSelectors, &r.DatasetSelectors, &r.SubjectSelectors, &r.CreatedAt, &updatedAt); err != nil {
		return nil, err
	}
	if updatedAt.Valid {
		r.UpdatedAt = updatedAt.Time
	}
	return &r, nil
}

// scanRoleWithTombstone maps a row of roleColumns + DeletedAt, returning the Role
// and whether it is tombstoned.
func scanRoleWithTombstone(row *spanner.Row) (*Role, spanner.NullTime, error) {
	var (
		r                    Role
		updatedAt, deletedAt spanner.NullTime
	)
	if err := row.Columns(&r.EnterpriseID, &r.RoleID, &r.Name, &r.Permissions, &r.AgentSelectors, &r.DatasetSelectors, &r.SubjectSelectors, &r.CreatedAt, &updatedAt, &deletedAt); err != nil {
		return nil, spanner.NullTime{}, err
	}
	if updatedAt.Valid {
		r.UpdatedAt = updatedAt.Time
	}
	return &r, deletedAt, nil
}
