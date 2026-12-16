package postgres

import (
	"context"
	"fmt"

	"github.com/alphauslabs/jennah/pkg/gatewaystore"
)

// ListPolicies returns all policies for enterpriseID ordered by priority ASC,
// policy_id ASC.
func (s *Store) ListPolicies(ctx context.Context, enterpriseID string) ([]gatewaystore.Policy, error) {
	rows, err := s.pool.Query(ctx,
		`SELECT policy_id, priority, enabled, effect, description,
		        roles, key_ids, models, mcp_tools, paths,
		        require_approval, capture_dataset, capture_bodies,
		        created_by, created_at, updated_at
		 FROM gateway_policies
		 WHERE enterprise_id = $1
		 ORDER BY priority ASC, policy_id ASC`,
		enterpriseID,
	)
	if err != nil {
		return nil, fmt.Errorf("gatewaystore/postgres: list policies: %w", err)
	}
	defer rows.Close()

	var out []gatewaystore.Policy
	for rows.Next() {
		var (
			p      gatewaystore.Policy
			effect string
		)
		if err := rows.Scan(
			&p.PolicyID, &p.Priority, &p.Enabled, &effect, &p.Description,
			&p.Roles, &p.KeyIDs, &p.Models, &p.MCPTools, &p.Paths,
			&p.RequireApproval, &p.CaptureDataset, &p.CaptureBodies,
			&p.CreatedBy, &p.CreatedAt, &p.UpdatedAt,
		); err != nil {
			return nil, fmt.Errorf("gatewaystore/postgres: scan policy: %w", err)
		}
		p.EnterpriseID = enterpriseID
		p.Effect = gatewaystore.Effect(effect)
		p.Roles = nonNilStrings(p.Roles)
		p.KeyIDs = nonNilStrings(p.KeyIDs)
		p.Models = nonNilStrings(p.Models)
		p.MCPTools = nonNilStrings(p.MCPTools)
		p.Paths = nonNilStrings(p.Paths)
		p.CreatedAt = p.CreatedAt.UTC()
		p.UpdatedAt = p.UpdatedAt.UTC()
		out = append(out, p)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("gatewaystore/postgres: list policies rows: %w", err)
	}
	return out, nil
}

// UpsertPolicy creates or replaces one policy for p.EnterpriseID.
func (s *Store) UpsertPolicy(ctx context.Context, p gatewaystore.Policy) (gatewaystore.Policy, error) {
	if err := gatewaystore.ValidatePolicy(p); err != nil {
		return gatewaystore.Policy{}, err
	}
	p.Roles = gatewaystore.NormalizeStringSlice(p.Roles)
	p.KeyIDs = gatewaystore.NormalizeStringSlice(p.KeyIDs)
	p.Models = gatewaystore.NormalizeStringSlice(p.Models)
	p.MCPTools = gatewaystore.NormalizeStringSlice(p.MCPTools)
	p.Paths = gatewaystore.NormalizeStringSlice(p.Paths)
	now := s.now()

	var saved gatewaystore.Policy
	var effect string
	err := s.pool.QueryRow(ctx,
		`INSERT INTO gateway_policies (
			enterprise_id, policy_id, priority, enabled, effect, description,
			roles, key_ids, models, mcp_tools, paths,
			require_approval, capture_dataset, capture_bodies,
			created_by, created_at, updated_at
		) VALUES (
			$1, $2, $3, $4, $5, $6,
			$7, $8, $9, $10, $11,
			$12, $13, $14,
			$15, $16, $17
		)
		ON CONFLICT (enterprise_id, policy_id) DO UPDATE SET
			priority         = EXCLUDED.priority,
			enabled          = EXCLUDED.enabled,
			effect           = EXCLUDED.effect,
			description      = EXCLUDED.description,
			roles            = EXCLUDED.roles,
			key_ids          = EXCLUDED.key_ids,
			models           = EXCLUDED.models,
			mcp_tools        = EXCLUDED.mcp_tools,
			paths            = EXCLUDED.paths,
			require_approval = EXCLUDED.require_approval,
			capture_dataset  = EXCLUDED.capture_dataset,
			capture_bodies   = EXCLUDED.capture_bodies,
			created_by       = CASE WHEN EXCLUDED.created_by <> '' THEN EXCLUDED.created_by ELSE gateway_policies.created_by END,
			updated_at       = EXCLUDED.updated_at
		RETURNING policy_id, priority, enabled, effect, description,
		          roles, key_ids, models, mcp_tools, paths,
		          require_approval, capture_dataset, capture_bodies,
		          created_by, created_at, updated_at`,
		p.EnterpriseID, p.PolicyID, p.Priority, p.Enabled, string(p.Effect), p.Description,
		p.Roles, p.KeyIDs, p.Models, p.MCPTools, p.Paths,
		p.RequireApproval, p.CaptureDataset, p.CaptureBodies,
		p.CreatedBy, now, now,
	).Scan(
		&saved.PolicyID, &saved.Priority, &saved.Enabled, &effect, &saved.Description,
		&saved.Roles, &saved.KeyIDs, &saved.Models, &saved.MCPTools, &saved.Paths,
		&saved.RequireApproval, &saved.CaptureDataset, &saved.CaptureBodies,
		&saved.CreatedBy, &saved.CreatedAt, &saved.UpdatedAt,
	)
	if err != nil {
		return gatewaystore.Policy{}, fmt.Errorf("gatewaystore/postgres: upsert policy: %w", err)
	}
	saved.EnterpriseID = p.EnterpriseID
	saved.Effect = gatewaystore.Effect(effect)
	saved.Roles = nonNilStrings(saved.Roles)
	saved.KeyIDs = nonNilStrings(saved.KeyIDs)
	saved.Models = nonNilStrings(saved.Models)
	saved.MCPTools = nonNilStrings(saved.MCPTools)
	saved.Paths = nonNilStrings(saved.Paths)
	saved.CreatedAt = saved.CreatedAt.UTC()
	saved.UpdatedAt = saved.UpdatedAt.UTC()
	return saved, nil
}

// DeletePolicy deletes one policy and returns true when a row was removed.
func (s *Store) DeletePolicy(ctx context.Context, enterpriseID, policyID string) (bool, error) {
	tag, err := s.pool.Exec(ctx,
		`DELETE FROM gateway_policies WHERE enterprise_id = $1 AND policy_id = $2`,
		enterpriseID, policyID,
	)
	if err != nil {
		return false, fmt.Errorf("gatewaystore/postgres: delete policy: %w", err)
	}
	return tag.RowsAffected() > 0, nil
}
