package postgres

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/alphauslabs/jennah/pkg/authstore"
	"github.com/alphauslabs/jennah/pkg/authz"
	"github.com/jackc/pgx/v5"
)

var pgSelectorColumns = map[authz.Namespace]string{
	authz.NamespaceAgent:   "agent_selectors",
	authz.NamespaceDataset: "dataset_selectors",
	authz.NamespaceSubject: "subject_selectors",
}

// CreateRole defines a new custom role scoped to enterpriseID.
func (s *Store) CreateRole(ctx context.Context, enterpriseID, name string, perms []string, selectors map[authz.Namespace][]string) (*authstore.Role, error) {
	name, err := authstore.ValidateRoleName(name)
	if err != nil {
		return nil, err
	}
	if authz.IsBuiltinRole(name) {
		return nil, authstore.ErrRoleNameReserved
	}
	if err := authstore.ValidatePermissions(perms); err != nil {
		return nil, err
	}
	if err := authstore.ValidateSelectors(selectors); err != nil {
		return nil, err
	}

	roleID := newID()
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	taken, err := roleNameTakenTx(ctx, tx, enterpriseID, name, "")
	if err != nil {
		return nil, err
	}
	if taken {
		return nil, authstore.ErrRoleNameTaken
	}

	var agentSels, datasetSels, subjectSels []string
	if v, ok := selectors[authz.NamespaceAgent]; ok {
		agentSels = v
	}
	if v, ok := selectors[authz.NamespaceDataset]; ok {
		datasetSels = v
	}
	if v, ok := selectors[authz.NamespaceSubject]; ok {
		subjectSels = v
	}

	var r authstore.Role
	var updatedAt sql.NullTime
	err = tx.QueryRow(ctx,
		`INSERT INTO roles (
			enterprise_id, role_id, name, permissions,
			agent_selectors, dataset_selectors, subject_selectors,
			created_at, updated_at
		) VALUES ($1, $2, $3, $4, $5, $6, $7, now(), now())
		RETURNING enterprise_id, role_id, name, permissions,
		          agent_selectors, dataset_selectors, subject_selectors,
		          created_at, updated_at`,
		enterpriseID, roleID, name, perms, agentSels, datasetSels, subjectSels,
	).Scan(
		&r.EnterpriseID, &r.RoleID, &r.Name, &r.Permissions,
		&r.AgentSelectors, &r.DatasetSelectors, &r.SubjectSelectors,
		&r.CreatedAt, &updatedAt,
	)
	if err != nil {
		return nil, err
	}
	r.UpdatedAt = timeVal(updatedAt)

	if err := tx.Commit(ctx); err != nil {
		return nil, err
	}
	return &r, nil
}

// UpdateRole applies only the fields supplied in upd, leaving omitted fields untouched.
func (s *Store) UpdateRole(ctx context.Context, enterpriseID, roleID string, upd authstore.RoleUpdate) (*authstore.Role, error) {
	var name string
	if upd.Name != nil {
		trimmed, err := authstore.ValidateRoleName(*upd.Name)
		if err != nil {
			return nil, err
		}
		if authz.IsBuiltinRole(trimmed) {
			return nil, authstore.ErrRoleNameReserved
		}
		name = trimmed
	}
	if upd.Permissions != nil {
		if err := authstore.ValidatePermissions(*upd.Permissions); err != nil {
			return nil, err
		}
	}
	if err := authstore.ValidateSelectors(upd.Selectors); err != nil {
		return nil, err
	}

	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	var deletedAt sql.NullTime
	err = tx.QueryRow(ctx,
		`SELECT deleted_at FROM roles WHERE enterprise_id = $1 AND role_id = $2 FOR UPDATE`,
		enterpriseID, roleID,
	).Scan(&deletedAt)
	if errors.Is(err, pgx.ErrNoRows) || (err == nil && deletedAt.Valid) {
		return nil, authstore.ErrRoleNotFound
	}
	if err != nil {
		return nil, err
	}

	setParts := []string{"updated_at = now()"}
	args := []any{enterpriseID, roleID}
	nextArg := func(v any) string {
		args = append(args, v)
		return fmt.Sprintf("$%d", len(args))
	}

	if upd.Name != nil {
		taken, err := roleNameTakenTx(ctx, tx, enterpriseID, name, roleID)
		if err != nil {
			return nil, err
		}
		if taken {
			return nil, authstore.ErrRoleNameTaken
		}
		setParts = append(setParts, "name = "+nextArg(name))
	}
	if upd.Permissions != nil {
		setParts = append(setParts, "permissions = "+nextArg(*upd.Permissions))
	}
	for _, ns := range []authz.Namespace{authz.NamespaceAgent, authz.NamespaceDataset, authz.NamespaceSubject} {
		if ss, ok := upd.Selectors[ns]; ok {
			col := pgSelectorColumns[ns]
			setParts = append(setParts, col+" = "+nextArg(ss))
		}
	}

	query := `UPDATE roles SET ` + strings.Join(setParts, ", ") +
		` WHERE enterprise_id = $1 AND role_id = $2
		  RETURNING enterprise_id, role_id, name, permissions,
		            agent_selectors, dataset_selectors, subject_selectors,
		            created_at, updated_at`

	var r authstore.Role
	var updatedAt sql.NullTime
	if err := tx.QueryRow(ctx, query, args...).Scan(
		&r.EnterpriseID, &r.RoleID, &r.Name, &r.Permissions,
		&r.AgentSelectors, &r.DatasetSelectors, &r.SubjectSelectors,
		&r.CreatedAt, &updatedAt,
	); err != nil {
		return nil, err
	}
	r.UpdatedAt = timeVal(updatedAt)

	if err := tx.Commit(ctx); err != nil {
		return nil, err
	}
	return &r, nil
}

// DeleteRole soft-deletes a custom role if no live membership references it,
// mangling its name to roleID to free the human name for reuse.
func (s *Store) DeleteRole(ctx context.Context, enterpriseID, roleID string) error {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	var deletedAt sql.NullTime
	err = tx.QueryRow(ctx,
		`SELECT deleted_at FROM roles WHERE enterprise_id = $1 AND role_id = $2 FOR UPDATE`,
		enterpriseID, roleID,
	).Scan(&deletedAt)
	if errors.Is(err, pgx.ErrNoRows) || (err == nil && deletedAt.Valid) {
		return authstore.ErrRoleNotFound
	}
	if err != nil {
		return err
	}

	var inUse string
	err = tx.QueryRow(ctx,
		`SELECT user_id FROM memberships
		 WHERE enterprise_id = $1 AND role = $2 AND deleted_at IS NULL
		 LIMIT 1`,
		enterpriseID, roleID,
	).Scan(&inUse)
	if err == nil {
		return authstore.ErrRoleInUse
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return err
	}

	if _, err := tx.Exec(ctx,
		`UPDATE roles SET name = $2, deleted_at = $3, updated_at = now()
		 WHERE enterprise_id = $1 AND role_id = $2`,
		enterpriseID, roleID, time.Now().UTC(),
	); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

// GetRole returns one live custom role by id.
func (s *Store) GetRole(ctx context.Context, enterpriseID, roleID string) (*authstore.Role, error) {
	row := s.pool.QueryRow(ctx,
		`SELECT enterprise_id, role_id, name, permissions,
		        agent_selectors, dataset_selectors, subject_selectors,
		        created_at, updated_at
		 FROM roles
		 WHERE enterprise_id = $1 AND role_id = $2 AND deleted_at IS NULL`,
		enterpriseID, roleID,
	)
	r, err := scanRole(row)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, authstore.ErrRoleNotFound
	}
	return r, err
}

// GetRoleByName resolves a live custom role by name within enterpriseID.
func (s *Store) GetRoleByName(ctx context.Context, enterpriseID, name string) (*authstore.Role, error) {
	row := s.pool.QueryRow(ctx,
		`SELECT enterprise_id, role_id, name, permissions,
		        agent_selectors, dataset_selectors, subject_selectors,
		        created_at, updated_at
		 FROM roles
		 WHERE enterprise_id = $1 AND name = $2 AND deleted_at IS NULL`,
		enterpriseID, name,
	)
	r, err := scanRole(row)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, authstore.ErrRoleNotFound
	}
	return r, err
}

// ListRoles returns an enterprise's live custom roles ordered by name.
func (s *Store) ListRoles(ctx context.Context, enterpriseID string) ([]*authstore.Role, error) {
	rows, err := s.pool.Query(ctx,
		`SELECT enterprise_id, role_id, name, permissions,
		        agent_selectors, dataset_selectors, subject_selectors,
		        created_at, updated_at
		 FROM roles
		 WHERE enterprise_id = $1 AND deleted_at IS NULL
		 ORDER BY name`,
		enterpriseID,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []*authstore.Role
	for rows.Next() {
		r, err := scanRole(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// ResolveForUser resolves a user's live membership role and expands it into
// effective permissions and per-namespace selectors.
func (s *Store) ResolveForUser(ctx context.Context, userID, enterpriseID string) (authz.Grant, error) {
	role, err := s.RoleFor(ctx, userID, enterpriseID)
	if err != nil {
		return authz.Grant{}, err
	}
	if set, isBuiltin := authz.Expand(role); isBuiltin {
		sels, _ := authz.ExpandSelectors(role)
		return authz.Grant{Permissions: set, Selectors: sels}, nil
	}
	r, err := s.GetRole(ctx, enterpriseID, role)
	if err != nil {
		return authz.Grant{}, err
	}
	return authz.Grant{
		Permissions: authz.PermissionSetFromStrings(r.Permissions),
		Selectors:   authstore.SelectorGrants(r.AgentSelectors, r.DatasetSelectors, r.SubjectSelectors),
	}, nil
}

func roleNameTakenTx(ctx context.Context, tx pgx.Tx, enterpriseID, name, excludeRoleID string) (bool, error) {
	var existingID string
	err := tx.QueryRow(ctx,
		`SELECT role_id FROM roles
		 WHERE enterprise_id = $1 AND name = $2 AND deleted_at IS NULL`,
		enterpriseID, name,
	).Scan(&existingID)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return existingID != excludeRoleID, nil
}

func scanRole(row pgx.Row) (*authstore.Role, error) {
	var (
		r         authstore.Role
		updatedAt sql.NullTime
	)
	if err := row.Scan(
		&r.EnterpriseID, &r.RoleID, &r.Name, &r.Permissions,
		&r.AgentSelectors, &r.DatasetSelectors, &r.SubjectSelectors,
		&r.CreatedAt, &updatedAt,
	); err != nil {
		return nil, err
	}
	r.UpdatedAt = timeVal(updatedAt)
	return &r, nil
}
