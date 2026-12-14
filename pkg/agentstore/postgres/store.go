package postgres

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/alphauslabs/jennah/pkg/agentstore"
	"github.com/alphauslabs/jennah/pkg/authz"
	"github.com/alphauslabs/jennah/pkg/pagetoken"
	"github.com/golang/glog"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

// DataPlanePoolFn resolves a data-plane database path or DSN key to a
// PostgreSQL pool. When nil in New, the control-plane pool is reused for
// single-database deployments.
type DataPlanePoolFn func(ctx context.Context, dbPath string) (*pgxpool.Pool, error)

// Store implements agentstore.Backend over PostgreSQL 16+ with pgvector and tsvector.
type Store struct {
	cp       *pgxpool.Pool
	dp       DataPlanePoolFn
	reranker agentstore.Reranker
	embedder agentstore.Embedder
}

var _ agentstore.Backend = (*Store)(nil)

// New creates a PostgreSQL agentstore backed by cp for the control plane and dp
// for data-plane databases. If dp is nil, cp is used for both planes.
func New(cp *pgxpool.Pool, dp DataPlanePoolFn) *Store {
	if dp == nil {
		dp = func(context.Context, string) (*pgxpool.Pool, error) {
			return cp, nil
		}
	}
	return &Store{cp: cp, dp: dp}
}

// SetReranker installs the optional reranking stage for semantic retrieval.
func (s *Store) SetReranker(r agentstore.Reranker) { s.reranker = r }

// SetEmbedder installs the optional embedding provider used for managed
// embedding commits (Generate=true) and text-only semantic queries.
func (s *Store) SetEmbedder(e agentstore.Embedder) { s.embedder = e }

func (s *Store) dataPool(ctx context.Context, dbPath string) (*pgxpool.Pool, error) {
	p, err := s.dp(ctx, dbPath)
	if err != nil {
		return nil, fmt.Errorf("data-plane pool for %s: %w", dbPath, err)
	}
	return p, nil
}

func isUniqueViolation(err error) bool {
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && pgErr.Code == "23505"
}

func isUndefinedTable(err error) bool {
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && pgErr.Code == "42P01"
}

func nullString(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}

func stringVal(p *string) string {
	if p == nil {
		return ""
	}
	return *p
}

// formatVector encodes a float32 slice into pgvector's text input format
// ("[v0,v1,...]").
func formatVector(v []float32) string {
	var b strings.Builder
	b.Grow(len(v)*10 + 2)
	b.WriteByte('[')
	for i, f := range v {
		if i > 0 {
			b.WriteByte(',')
		}
		b.WriteString(strconv.FormatFloat(float64(f), 'g', -1, 32))
	}
	b.WriteByte(']')
	return b.String()
}

// InsertAgent writes the data-plane agent_instances row (plus its initial zero
// volume row) and the control-plane agent_directory row. On directory failure
// the data-plane row is rolled back best-effort.
func (s *Store) InsertAgent(ctx context.Context, dbPath string, a *agentstore.Agent) error {
	dp, err := s.dataPool(ctx, dbPath)
	if err != nil {
		return err
	}
	kind := agentstore.ScopeKindOf(a.Kind)
	a.Kind = kind

	tx, err := dp.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	var createdAt time.Time
	err = tx.QueryRow(ctx,
		`INSERT INTO agent_instances (enterprise_id, agent_instance_id, agent_name, status, scope_kind, created_at)
		 VALUES ($1, $2, $3, $4, $5, now())
		 RETURNING created_at`,
		a.EnterpriseID, a.AgentInstanceID, a.AgentName, a.Status, kind,
	).Scan(&createdAt)
	if err != nil {
		if isUniqueViolation(err) {
			return agentstore.ErrAgentExists
		}
		return err
	}
	if _, err := tx.Exec(ctx,
		`INSERT INTO agent_vector_volume (enterprise_id, agent_instance_id, chunk_count, updated_at)
		 VALUES ($1, $2, 0, $3)
		 ON CONFLICT (enterprise_id, agent_instance_id) DO UPDATE
		 SET chunk_count = EXCLUDED.chunk_count, updated_at = EXCLUDED.updated_at`,
		a.EnterpriseID, a.AgentInstanceID, createdAt,
	); err != nil {
		return err
	}
	if err := tx.Commit(ctx); err != nil {
		return err
	}

	_, err = s.cp.Exec(ctx,
		`INSERT INTO agent_directory (enterprise_id, agent_instance_id, agent_name, region, status, scope_kind, created_at, updated_at, deleted_at)
		 VALUES ($1, $2, $3, $4, $5, $6, $7, now(), NULL)
		 ON CONFLICT (enterprise_id, agent_instance_id) DO UPDATE
		 SET agent_name = EXCLUDED.agent_name,
		     region     = EXCLUDED.region,
		     status     = EXCLUDED.status,
		     scope_kind = EXCLUDED.scope_kind,
		     created_at = EXCLUDED.created_at,
		     updated_at = now(),
		     deleted_at = NULL`,
		a.EnterpriseID, a.AgentInstanceID, a.AgentName, a.Region, a.Status, kind, createdAt,
	)
	if err != nil {
		if _, delErr := dp.Exec(ctx,
			`DELETE FROM agent_instances WHERE enterprise_id = $1 AND agent_instance_id = $2`,
			a.EnterpriseID, a.AgentInstanceID,
		); delErr != nil {
			glog.Errorf("InsertAgent: rollback of data-plane row failed: ent=%s agent=%s: %v", a.EnterpriseID, a.AgentInstanceID, delErr)
		}
		return err
	}
	a.CreatedAt = createdAt
	return nil
}

// GetAgent reads a single live scope from agent_directory clamped to enterpriseID.
func (s *Store) GetAgent(ctx context.Context, enterpriseID, agentInstanceID string) (*agentstore.Agent, error) {
	var a agentstore.Agent
	var name, kind *string
	err := s.cp.QueryRow(ctx,
		`SELECT enterprise_id, agent_instance_id, agent_name, region, status, created_at, scope_kind
		 FROM agent_directory
		 WHERE enterprise_id = $1 AND agent_instance_id = $2 AND deleted_at IS NULL`,
		enterpriseID, agentInstanceID,
	).Scan(&a.EnterpriseID, &a.AgentInstanceID, &name, &a.Region, &a.Status, &a.CreatedAt, &kind)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, agentstore.ErrAgentNotFound
	}
	if err != nil {
		return nil, err
	}
	a.AgentName = stringVal(name)
	a.Kind = agentstore.ScopeKindOf(stringVal(kind))
	return &a, nil
}

// ScopeNamespace resolves which authorization namespace governs scopeID.
func (s *Store) ScopeNamespace(ctx context.Context, enterpriseID, scopeID string) (authz.Namespace, error) {
	a, err := s.GetAgent(ctx, enterpriseID, scopeID)
	if err != nil {
		return "", err
	}
	if agentstore.ScopeKindOf(a.Kind) == agentstore.ScopeKindSubject {
		return authz.NamespaceSubject, nil
	}
	return authz.NamespaceAgent, nil
}

// ListAgents lists live scopes in enterpriseID visible under grants and matching kind.
func (s *Store) ListAgents(ctx context.Context, enterpriseID string, pageSize int32, pageToken string, grants authz.SelectorGrants, kind string) ([]*agentstore.Agent, string, error) {
	limit := int64(pageSize)
	switch {
	case limit <= 0:
		limit = 50
	case limit > 200:
		limit = 200
	}
	after := ""
	if pageToken != "" {
		raw, err := pagetoken.Decode(pageToken)
		if err != nil {
			return nil, "", agentstore.ErrInvalidPageToken
		}
		after = string(raw)
	}
	agentReach := grants.For(authz.NamespaceAgent)
	subjectReach := grants.For(authz.NamespaceSubject)
	if agentReach.IsEmpty() && subjectReach.IsEmpty() {
		return []*agentstore.Agent{}, "", nil
	}

	lo, hi := agentstore.UnionSelectorBound(agentReach, subjectReach)
	agentRangeLos, agentRangeHis := agentstore.KeyRangeArrays(agentReach)
	subjectRangeLos, subjectRangeHis := agentstore.KeyRangeArrays(subjectReach)
	agentExacts := agentReach.Exacts()
	if agentExacts == nil {
		agentExacts = []string{}
	}
	subjectExacts := subjectReach.Exacts()
	if subjectExacts == nil {
		subjectExacts = []string{}
	}

	rows, err := s.cp.Query(ctx,
		`SELECT enterprise_id, agent_instance_id, agent_name, region, status, created_at, scope_kind
		 FROM agent_directory
		 WHERE enterprise_id = $1
		   AND agent_instance_id COLLATE "C" > $2 COLLATE "C"
		   AND deleted_at IS NULL
		   AND agent_instance_id COLLATE "C" >= $3 COLLATE "C"
		   AND agent_instance_id COLLATE "C" < $4 COLLATE "C"
		   AND ($5 OR COALESCE(scope_kind, $6) = $7)
		   AND ((COALESCE(scope_kind, $6) = $8
		         AND ($9
		              OR agent_instance_id = ANY($10::text[])
		              OR EXISTS (SELECT 1 FROM unnest($11::text[], $12::text[]) AS r(rlo, rhi)
		                         WHERE agent_instance_id COLLATE "C" >= r.rlo COLLATE "C"
		                           AND agent_instance_id COLLATE "C" < r.rhi COLLATE "C")))
		        OR (COALESCE(scope_kind, $6) = $13
		            AND ($14
		                 OR agent_instance_id = ANY($15::text[])
		                 OR EXISTS (SELECT 1 FROM unnest($16::text[], $17::text[]) AS r(rlo, rhi)
		                            WHERE agent_instance_id COLLATE "C" >= r.rlo COLLATE "C"
		                              AND agent_instance_id COLLATE "C" < r.rhi COLLATE "C"))))
		 ORDER BY agent_instance_id COLLATE "C" ASC
		 LIMIT $18`,
		enterpriseID,
		after,
		lo,
		hi,
		kind == "",
		agentstore.ScopeKindAgent,
		kind,
		agentstore.ScopeKindAgent,
		agentReach.IsBlanket(),
		agentExacts,
		agentRangeLos,
		agentRangeHis,
		agentstore.ScopeKindSubject,
		subjectReach.IsBlanket(),
		subjectExacts,
		subjectRangeLos,
		subjectRangeHis,
		limit+1,
	)
	if err != nil {
		return nil, "", err
	}
	defer rows.Close()

	out := make([]*agentstore.Agent, 0, limit)
	for rows.Next() {
		var a agentstore.Agent
		var name, k *string
		if err := rows.Scan(&a.EnterpriseID, &a.AgentInstanceID, &name, &a.Region, &a.Status, &a.CreatedAt, &k); err != nil {
			return nil, "", err
		}
		a.AgentName = stringVal(name)
		a.Kind = agentstore.ScopeKindOf(stringVal(k))
		out = append(out, &a)
	}
	if err := rows.Err(); err != nil {
		return nil, "", err
	}

	next := ""
	if int64(len(out)) > limit {
		out = out[:limit]
		next = pagetoken.Encode([]byte(out[len(out)-1].AgentInstanceID))
	}
	return out, next, nil
}

// CountAgents returns the number of live scopes in enterpriseID.
func (s *Store) CountAgents(ctx context.Context, enterpriseID string) (int64, error) {
	var n int64
	err := s.cp.QueryRow(ctx,
		`SELECT COUNT(*) FROM agent_directory
		 WHERE enterprise_id = $1 AND deleted_at IS NULL`,
		enterpriseID,
	).Scan(&n)
	return n, err
}

// CountScopes returns the number of live scopes of kind in enterpriseID.
func (s *Store) CountScopes(ctx context.Context, enterpriseID, kind string) (int64, error) {
	kind = agentstore.ScopeKindOf(kind)
	var n int64
	err := s.cp.QueryRow(ctx,
		`SELECT COUNT(*) FROM agent_directory
		 WHERE enterprise_id = $1 AND deleted_at IS NULL
		   AND COALESCE(scope_kind, $2) = $3`,
		enterpriseID, agentstore.ScopeKindAgent, kind,
	).Scan(&n)
	return n, err
}

// ListEnterpriseScopes returns every live scope held by enterpriseID.
func (s *Store) ListEnterpriseScopes(ctx context.Context, enterpriseID string) ([]agentstore.EnterpriseScope, error) {
	rows, err := s.cp.Query(ctx,
		`SELECT agent_instance_id, region FROM agent_directory
		 WHERE enterprise_id = $1 AND deleted_at IS NULL`,
		enterpriseID,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []agentstore.EnterpriseScope
	for rows.Next() {
		var sc agentstore.EnterpriseScope
		var region *string
		if err := rows.Scan(&sc.ID, &region); err != nil {
			return nil, err
		}
		sc.Region = stringVal(region)
		out = append(out, sc)
	}
	return out, rows.Err()
}

// DestroyAgent atomically deletes the data-plane workspace (cascading all
// child memory tables) and tombstones the control-plane directory row.
func (s *Store) DestroyAgent(ctx context.Context, dbPath, enterpriseID, agentInstanceID string) (*agentstore.Receipt, error) {
	var deletedAt *time.Time
	err := s.cp.QueryRow(ctx,
		`SELECT deleted_at FROM agent_directory
		 WHERE enterprise_id = $1 AND agent_instance_id = $2`,
		enterpriseID, agentInstanceID,
	).Scan(&deletedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, agentstore.ErrAgentNotFound
	}
	if err != nil {
		return nil, err
	}
	if deletedAt != nil {
		return nil, agentstore.ErrAgentNotFound
	}

	dp, err := s.dataPool(ctx, dbPath)
	if err != nil {
		return nil, err
	}
	tx, err := dp.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	var ts time.Time
	if err := tx.QueryRow(ctx, `SELECT now()`).Scan(&ts); err != nil {
		return nil, err
	}
	if _, err := tx.Exec(ctx,
		`DELETE FROM agent_instances WHERE enterprise_id = $1 AND agent_instance_id = $2`,
		enterpriseID, agentInstanceID,
	); err != nil {
		return nil, err
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, err
	}

	tag, err := s.cp.Exec(ctx,
		`UPDATE agent_directory
		 SET deleted_at = now(), updated_at = now()
		 WHERE enterprise_id = $1 AND agent_instance_id = $2 AND deleted_at IS NULL`,
		enterpriseID, agentInstanceID,
	)
	if err != nil {
		return nil, err
	}
	if tag.RowsAffected() == 0 {
		return nil, agentstore.ErrAgentNotFound
	}
	return &agentstore.Receipt{DeletedAt: ts}, nil
}
