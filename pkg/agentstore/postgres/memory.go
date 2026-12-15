package postgres

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/alphauslabs/jennah/pkg/agentstore"
	"github.com/golang/glog"
	"github.com/jackc/pgx/v5"
)

func marshalJSONMap(m map[string]any) ([]byte, error) {
	if m == nil {
		return nil, nil
	}
	return json.Marshal(m)
}

func unmarshalJSONMap(raw []byte) (map[string]any, error) {
	if len(raw) == 0 {
		return nil, nil
	}
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		return nil, err
	}
	return m, nil
}

func nullTimeArg(t time.Time) *time.Time {
	if t.IsZero() {
		return nil
	}
	return &t
}

func asOfTxArg(asOfValid, asOfTx time.Time) *time.Time {
	if asOfValid.IsZero() {
		return nil
	}
	return nullTimeArg(asOfTx)
}

type generatedEmbedding struct {
	values     []float32
	truncated  bool
	tokenCount int64
}

// CommitMemory applies all supplied sections atomically in one PostgreSQL
// transaction clamped to (entID, scope).
func (s *Store) CommitMemory(ctx context.Context, dbPath, entID string, sc agentstore.ScopeSet, c *agentstore.MemoryCommit) (*agentstore.CommitReceipt, error) {
	agentID, err := agentstore.ScopeWriteTarget(sc)
	if err != nil {
		return nil, err
	}
	if err := agentstore.ValidateSupersessions(c); err != nil {
		return nil, err
	}
	dp, err := s.dataPool(ctx, dbPath)
	if err != nil {
		return nil, err
	}

	// Pre-generate any managed embeddings outside the DB transaction so we
	// never hold PostgreSQL row locks while calling an external model.
	genVecs := make(map[string]generatedEmbedding)
	var truncatedIDs []string
	generateOne := func(chunkID, rawContent string) error {
		if s.embedder == nil {
			return fmt.Errorf("managed embedding requested for chunk %q, but no embedder is configured", chunkID)
		}
		res, err := s.embedder.EmbedDocument(ctx, dbPath, rawContent)
		if err != nil {
			return fmt.Errorf("embed chunk %q: %w", chunkID, err)
		}
		if len(res.Values) == 0 {
			return fmt.Errorf("embed chunk %q: %w", chunkID, agentstore.ErrNoQueryVector)
		}
		genVecs[chunkID] = generatedEmbedding{
			values:     res.Values,
			truncated:  res.Truncated,
			tokenCount: res.TokenCount,
		}
		if res.Truncated {
			truncatedIDs = append(truncatedIDs, chunkID)
		}
		return nil
	}
	for _, v := range c.Vectors {
		if v.Generate {
			if err := generateOne(v.ChunkID, v.RawContent); err != nil {
				return nil, err
			}
		}
	}
	for _, cs := range c.ChunkSupersessions {
		if cs.NewChunk.Generate {
			if err := generateOne(cs.NewChunk.ChunkID, cs.NewChunk.RawContent); err != nil {
				return nil, err
			}
		}
	}
	sort.Strings(truncatedIDs)
	if len(truncatedIDs) > 0 && c.RejectOnTruncation {
		return nil, fmt.Errorf("%w: %v", agentstore.ErrEmbeddingTruncated, truncatedIDs)
	}

	adoption, err := s.lexicalAdoption(ctx, entID)
	if err != nil {
		return nil, err
	}
	var lexMark *bool
	if adoption.Adopted {
		t := true
		lexMark = &t
	}

	tx, err := dp.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	// Existence gate and transaction commit timestamp.
	var existsID string
	var commitTS time.Time
	err = tx.QueryRow(ctx,
		`SELECT agent_instance_id, now() FROM agent_instances
		 WHERE enterprise_id = $1 AND agent_instance_id = $2`,
		entID, agentID,
	).Scan(&existsID, &commitTS)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, agentstore.ErrAgentNotFound
	}
	if err != nil {
		return nil, err
	}

	// Formation key claim early so duplicate formations abort before section work.
	if c.FormationKey != nil {
		if _, err := tx.Exec(ctx,
			`INSERT INTO agent_formation_keys (enterprise_id, agent_instance_id, formation_key, fingerprint, created_at)
			 VALUES ($1, $2, $3, $4, $5)`,
			entID, agentID, c.FormationKey.Key, c.FormationKey.Fingerprint, commitTS,
		); err != nil {
			if isUniqueViolation(err) {
				return nil, fmt.Errorf("%w: %q", agentstore.ErrFormationKeyClaimed, c.FormationKey.Key)
			}
			return nil, err
		}
	}

	// Submitted-formation fence early.
	if c.FormationFinish != nil {
		if c.FormationFinish.Ref.EnterpriseID() != entID || c.FormationFinish.Ref.ScopeID() != agentID {
			return nil, fmt.Errorf("formation %q belongs to another scope than its commit", c.FormationFinish.Ref.FormationID())
		}
		var state string
		var attempts int64
		err := tx.QueryRow(ctx,
			`SELECT state, attempts FROM agent_formations
			 WHERE enterprise_id = $1 AND agent_instance_id = $2 AND formation_id = $3
			 FOR UPDATE`,
			entID, agentID, c.FormationFinish.Ref.FormationID(),
		).Scan(&state, &attempts)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, agentstore.ErrFormationFenced
		}
		if err != nil {
			return nil, err
		}
		if agentstore.FormationState(state) != agentstore.FormationRunning || attempts != c.FormationFinish.Attempt {
			return nil, agentstore.ErrFormationFenced
		}
	}

	// Validate supersession priors exist and replacement IDs do not exist.
	if len(c.EdgeSupersessions) > 0 {
		priors := make([]string, 0, len(c.EdgeSupersessions))
		repls := make([]string, 0, len(c.EdgeSupersessions))
		for _, es := range c.EdgeSupersessions {
			priors = append(priors, es.PriorEdgeID)
			repls = append(repls, es.NewEdge.EdgeID)
		}
		havePriors, err := readExistingEdgeIDs(ctx, tx, entID, agentID, priors)
		if err != nil {
			return nil, err
		}
		for _, id := range priors {
			if _, ok := havePriors[id]; !ok {
				return nil, agentstore.ErrEdgeNotFound
			}
		}
		haveRepls, err := readExistingEdgeIDs(ctx, tx, entID, agentID, repls)
		if err != nil {
			return nil, err
		}
		for _, id := range repls {
			if _, dup := haveRepls[id]; dup {
				return nil, fmt.Errorf("%w: edge %q", agentstore.ErrSupersedeReplacementExists, id)
			}
		}
	}
	if len(c.ChunkSupersessions) > 0 {
		priors := make([]string, 0, len(c.ChunkSupersessions))
		repls := make([]string, 0, len(c.ChunkSupersessions))
		for _, cs := range c.ChunkSupersessions {
			priors = append(priors, cs.PriorChunkID)
			repls = append(repls, cs.NewChunk.ChunkID)
		}
		havePriors, err := readExistingChunkIDs(ctx, tx, entID, agentID, priors)
		if err != nil {
			return nil, err
		}
		for _, id := range priors {
			if _, ok := havePriors[id]; !ok {
				return nil, agentstore.ErrChunkNotFound
			}
		}
		haveRepls, err := readExistingChunkIDs(ctx, tx, entID, agentID, repls)
		if err != nil {
			return nil, err
		}
		for _, id := range repls {
			if _, dup := haveRepls[id]; dup {
				return nil, fmt.Errorf("%w: chunk %q", agentstore.ErrSupersedeReplacementExists, id)
			}
		}
	}

	// Scope volume accounting and ceiling check.
	touchesVolume := len(c.Vectors) > 0 || len(c.ChunkSupersessions) > 0
	var volCount, volAdded int64
	var volCounted bool
	if touchesVolume {
		var existingChunks map[string]struct{}
		if len(c.Vectors) > 0 {
			ids := make([]string, 0, len(c.Vectors))
			for _, v := range c.Vectors {
				ids = append(ids, v.ChunkID)
			}
			existingChunks, err = readExistingChunkIDs(ctx, tx, entID, agentID, ids)
			if err != nil {
				return nil, err
			}
		}
		err = tx.QueryRow(ctx,
			`SELECT chunk_count FROM agent_vector_volume
			 WHERE enterprise_id = $1 AND agent_instance_id = $2
			 FOR UPDATE`,
			entID, agentID,
		).Scan(&volCount)
		switch {
		case errors.Is(err, pgx.ErrNoRows):
			// Lock the scope parent row to serialize first-time establishment.
			if _, err := tx.Exec(ctx,
				`SELECT 1 FROM agent_instances
				 WHERE enterprise_id = $1 AND agent_instance_id = $2
				 FOR UPDATE`,
				entID, agentID,
			); err != nil {
				return nil, err
			}
			err = tx.QueryRow(ctx,
				`SELECT chunk_count FROM agent_vector_volume
				 WHERE enterprise_id = $1 AND agent_instance_id = $2
				 FOR UPDATE`,
				entID, agentID,
			).Scan(&volCount)
			if errors.Is(err, pgx.ErrNoRows) {
				if err := tx.QueryRow(ctx,
					`SELECT COUNT(*) FROM agent_vector_context
					 WHERE enterprise_id = $1 AND agent_instance_id = $2`,
					entID, agentID,
				).Scan(&volCount); err != nil {
					return nil, err
				}
			} else if err != nil {
				return nil, err
			} else {
				volCounted = true
			}
		case err != nil:
			return nil, err
		default:
			volCounted = true
		}

		volAdded = agentstore.NewChunkCount(c, existingChunks)
		if err := agentstore.CheckVolumeCeiling(ctx, agentID, volCount, volAdded); err != nil {
			return nil, err
		}
	}

	r := &agentstore.CommitReceipt{
		TruncatedChunkIDs: truncatedIDs,
	}

	// 1. Execution log step (append-only, or skip-if-exists under LogIfAbsent).
	if c.Log != nil {
		var inserted bool
		if c.LogIfAbsent {
			tag, err := tx.Exec(ctx,
				`INSERT INTO agent_execution_logs
				 (enterprise_id, agent_instance_id, step_id, thought_process, tool_used, tool_input, tool_output, timestamp)
				 VALUES ($1, $2, $3, $4, $5, $6, $7, $8)
				 ON CONFLICT (enterprise_id, agent_instance_id, step_id) DO NOTHING`,
				entID, agentID, c.Log.StepID, c.Log.ThoughtProcess, c.Log.ToolUsed, c.Log.ToolInput, c.Log.ToolOutput, commitTS,
			)
			if err != nil {
				return nil, err
			}
			inserted = tag.RowsAffected() > 0
		} else {
			if _, err := tx.Exec(ctx,
				`INSERT INTO agent_execution_logs
				 (enterprise_id, agent_instance_id, step_id, thought_process, tool_used, tool_input, tool_output, timestamp)
				 VALUES ($1, $2, $3, $4, $5, $6, $7, $8)`,
				entID, agentID, c.Log.StepID, c.Log.ThoughtProcess, c.Log.ToolUsed, c.Log.ToolInput, c.Log.ToolOutput, commitTS,
			); err != nil {
				if isUniqueViolation(err) {
					return nil, fmt.Errorf("%w: %w", agentstore.ErrAlreadyExists, err)
				}
				return nil, err
			}
			inserted = true
		}
		if inserted {
			r.ExecutionLogRows++
			if len(c.Log.Metadata) > 0 {
				for k, v := range c.Log.Metadata {
					if _, err := tx.Exec(ctx,
						`INSERT INTO agent_execution_log_meta (enterprise_id, agent_instance_id, step_id, key, value)
						 VALUES ($1, $2, $3, $4, $5)`,
						entID, agentID, c.Log.StepID, k, v,
					); err != nil {
						return nil, err
					}
				}
			}
		}
	}

	// 2. Vector chunks (upsert with assign-once asserted_at and conditional validity update).
	for _, v := range c.Vectors {
		vec := v.Embedding
		modelVer := v.ModelVersion
		truncated := false
		var tokenCount *int64
		if v.Generate {
			g := genVecs[v.ChunkID]
			vec = g.values
			modelVer = agentstore.EmbeddingModelName
			truncated = g.truncated
			tc := g.tokenCount
			tokenCount = &tc
		}
		vecStr := formatVector(vec)
		if v.ValidAt != nil || v.InvalidAt != nil {
			if _, err := tx.Exec(ctx,
				`INSERT INTO agent_vector_context
				 (enterprise_id, agent_instance_id, chunk_id, raw_content, embedding, truncated, token_count,
				  model_version, created_at, asserted_at, valid_at, invalid_at, lexical_enabled)
				 VALUES ($1, $2, $3, $4, $5::vector, $6, $7, $8, $9, $9, $10, $11, $12)
				 ON CONFLICT (enterprise_id, agent_instance_id, chunk_id) DO UPDATE
				 SET raw_content     = EXCLUDED.raw_content,
				     embedding       = EXCLUDED.embedding,
				     truncated       = EXCLUDED.truncated,
				     token_count     = EXCLUDED.token_count,
				     model_version   = EXCLUDED.model_version,
				     created_at      = EXCLUDED.created_at,
				     asserted_at     = COALESCE(agent_vector_context.asserted_at, EXCLUDED.asserted_at),
				     valid_at        = EXCLUDED.valid_at,
				     invalid_at      = EXCLUDED.invalid_at,
				     lexical_enabled = EXCLUDED.lexical_enabled`,
				entID, agentID, v.ChunkID, v.RawContent, vecStr, truncated, tokenCount,
				modelVer, commitTS, v.ValidAt, v.InvalidAt, lexMark,
			); err != nil {
				return nil, err
			}
		} else {
			if _, err := tx.Exec(ctx,
				`INSERT INTO agent_vector_context
				 (enterprise_id, agent_instance_id, chunk_id, raw_content, embedding, truncated, token_count,
				  model_version, created_at, asserted_at, lexical_enabled)
				 VALUES ($1, $2, $3, $4, $5::vector, $6, $7, $8, $9, $9, $10)
				 ON CONFLICT (enterprise_id, agent_instance_id, chunk_id) DO UPDATE
				 SET raw_content     = EXCLUDED.raw_content,
				     embedding       = EXCLUDED.embedding,
				     truncated       = EXCLUDED.truncated,
				     token_count     = EXCLUDED.token_count,
				     model_version   = EXCLUDED.model_version,
				     created_at      = EXCLUDED.created_at,
				     asserted_at     = COALESCE(agent_vector_context.asserted_at, EXCLUDED.asserted_at),
				     lexical_enabled = EXCLUDED.lexical_enabled`,
				entID, agentID, v.ChunkID, v.RawContent, vecStr, truncated, tokenCount,
				modelVer, commitTS, lexMark,
			); err != nil {
				return nil, err
			}
		}
		r.VectorRows++
		if v.Metadata != nil {
			if err := replaceChunkMetadata(ctx, tx, entID, agentID, v.ChunkID, v.Metadata); err != nil {
				return nil, err
			}
		}
	}

	// 3. Graph nodes (upsert with assign-once node_type).
	for _, n := range c.Nodes {
		props, err := marshalJSONMap(n.Properties)
		if err != nil {
			return nil, fmt.Errorf("marshal node %q properties: %w", n.NodeID, err)
		}
		if _, err := tx.Exec(ctx,
			`INSERT INTO graph_nodes (enterprise_id, agent_instance_id, node_id, label, node_type, properties, updated_at)
			 VALUES ($1, $2, $3, $4, $5, $6, $7)
			 ON CONFLICT (enterprise_id, agent_instance_id, node_id) DO UPDATE
			 SET label      = EXCLUDED.label,
			     node_type  = CASE WHEN COALESCE(graph_nodes.node_type, '') <> '' THEN graph_nodes.node_type ELSE EXCLUDED.node_type END,
			     properties = EXCLUDED.properties,
			     updated_at = EXCLUDED.updated_at`,
			entID, agentID, n.NodeID, n.Label, nullString(n.NodeType), props, commitTS,
		); err != nil {
			return nil, err
		}
		r.GraphNodeRows++
		if n.Metadata != nil {
			if err := replaceNodeMetadata(ctx, tx, entID, agentID, n.NodeID, n.Metadata); err != nil {
				return nil, err
			}
		}
	}

	// 4. Graph edges (upsert with assign-once created_at).
	for _, e := range c.Edges {
		props, err := marshalJSONMap(e.Properties)
		if err != nil {
			return nil, fmt.Errorf("marshal edge %q properties: %w", e.EdgeID, err)
		}
		validAt := commitTS
		if e.ValidAt != nil {
			validAt = *e.ValidAt
		}
		if _, err := tx.Exec(ctx,
			`INSERT INTO graph_edges
			 (enterprise_id, agent_instance_id, edge_id, source_node_id, target_node_id,
			  relationship_type, properties, valid_at, invalid_at, created_at, expired_at, updated_at)
			 VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, NULL, $10)
			 ON CONFLICT (enterprise_id, agent_instance_id, edge_id) DO UPDATE
			 SET source_node_id    = EXCLUDED.source_node_id,
			     target_node_id    = EXCLUDED.target_node_id,
			     relationship_type = EXCLUDED.relationship_type,
			     properties        = EXCLUDED.properties,
			     valid_at          = EXCLUDED.valid_at,
			     invalid_at        = EXCLUDED.invalid_at,
			     expired_at        = NULL,
			     updated_at        = EXCLUDED.updated_at`,
			entID, agentID, e.EdgeID, e.SourceNodeID, e.TargetNodeID,
			e.RelationshipType, props, validAt, e.InvalidAt, commitTS,
		); err != nil {
			return nil, err
		}
		r.GraphEdgeRows++
		if e.Metadata != nil {
			if err := replaceEdgeMetadata(ctx, tx, entID, agentID, e.EdgeID, e.Metadata); err != nil {
				return nil, err
			}
		}
	}

	// 5. Edge supersessions (close prior, insert replacement).
	for _, es := range c.EdgeSupersessions {
		boundary := *es.NewEdge.ValidAt
		if _, err := tx.Exec(ctx,
			`UPDATE graph_edges SET invalid_at = $4, updated_at = $5
			 WHERE enterprise_id = $1 AND agent_instance_id = $2 AND edge_id = $3`,
			entID, agentID, es.PriorEdgeID, boundary, commitTS,
		); err != nil {
			return nil, err
		}
		props, err := marshalJSONMap(es.NewEdge.Properties)
		if err != nil {
			return nil, fmt.Errorf("marshal replacement edge %q properties: %w", es.NewEdge.EdgeID, err)
		}
		if _, err := tx.Exec(ctx,
			`INSERT INTO graph_edges
			 (enterprise_id, agent_instance_id, edge_id, source_node_id, target_node_id,
			  relationship_type, properties, valid_at, invalid_at, created_at, expired_at, updated_at)
			 VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, NULL, $10)`,
			entID, agentID, es.NewEdge.EdgeID, es.NewEdge.SourceNodeID, es.NewEdge.TargetNodeID,
			es.NewEdge.RelationshipType, props, boundary, es.NewEdge.InvalidAt, commitTS,
		); err != nil {
			if isUniqueViolation(err) {
				return nil, fmt.Errorf("%w: edge %q", agentstore.ErrSupersedeReplacementExists, es.NewEdge.EdgeID)
			}
			return nil, err
		}
		if len(es.NewEdge.Metadata) > 0 {
			for k, v := range es.NewEdge.Metadata {
				if _, err := tx.Exec(ctx,
					`INSERT INTO graph_edge_meta (enterprise_id, agent_instance_id, edge_id, key, value)
					 VALUES ($1, $2, $3, $4, $5)`,
					entID, agentID, es.NewEdge.EdgeID, k, v,
				); err != nil {
					return nil, err
				}
			}
		}
		r.EdgeSupersessions++
	}

	// 6. Chunk supersessions (close prior, insert replacement).
	for _, cs := range c.ChunkSupersessions {
		boundary := *cs.NewChunk.ValidAt
		if _, err := tx.Exec(ctx,
			`UPDATE agent_vector_context SET invalid_at = $4, created_at = $5
			 WHERE enterprise_id = $1 AND agent_instance_id = $2 AND chunk_id = $3`,
			entID, agentID, cs.PriorChunkID, boundary, commitTS,
		); err != nil {
			return nil, err
		}
		vec := cs.NewChunk.Embedding
		modelVer := cs.NewChunk.ModelVersion
		truncated := false
		var tokenCount *int64
		if cs.NewChunk.Generate {
			g := genVecs[cs.NewChunk.ChunkID]
			vec = g.values
			modelVer = agentstore.EmbeddingModelName
			truncated = g.truncated
			tc := g.tokenCount
			tokenCount = &tc
		}
		if _, err := tx.Exec(ctx,
			`INSERT INTO agent_vector_context
			 (enterprise_id, agent_instance_id, chunk_id, raw_content, embedding, truncated, token_count,
			  model_version, created_at, asserted_at, valid_at, invalid_at, expired_at, lexical_enabled)
			 VALUES ($1, $2, $3, $4, $5::vector, $6, $7, $8, $9, $9, $10, $11, NULL, $12)`,
			entID, agentID, cs.NewChunk.ChunkID, cs.NewChunk.RawContent, formatVector(vec), truncated, tokenCount,
			modelVer, commitTS, boundary, cs.NewChunk.InvalidAt, lexMark,
		); err != nil {
			if isUniqueViolation(err) {
				return nil, fmt.Errorf("%w: chunk %q", agentstore.ErrSupersedeReplacementExists, cs.NewChunk.ChunkID)
			}
			return nil, err
		}
		if len(cs.NewChunk.Metadata) > 0 {
			for k, v := range cs.NewChunk.Metadata {
				if _, err := tx.Exec(ctx,
					`INSERT INTO agent_vector_meta (enterprise_id, agent_instance_id, chunk_id, key, value)
					 VALUES ($1, $2, $3, $4, $5)`,
					entID, agentID, cs.NewChunk.ChunkID, k, v,
				); err != nil {
					return nil, err
				}
			}
		}
		r.ChunkSupersessions++
	}

	// 7. Update scope volume counter.
	if touchesVolume && (volAdded > 0 || !volCounted) {
		if _, err := tx.Exec(ctx,
			`INSERT INTO agent_vector_volume (enterprise_id, agent_instance_id, chunk_count, updated_at)
			 VALUES ($1, $2, $3, $4)
			 ON CONFLICT (enterprise_id, agent_instance_id) DO UPDATE
			 SET chunk_count = EXCLUDED.chunk_count, updated_at = EXCLUDED.updated_at`,
			entID, agentID, volCount+volAdded, commitTS,
		); err != nil {
			return nil, err
		}
	}

	// 8. Record formation key receipt (final counts, zero CommitTimestamp).
	if c.FormationKey != nil {
		blob, err := c.FormationKey.Render(r)
		if err != nil {
			return nil, fmt.Errorf("render formation receipt for key %q: %w", c.FormationKey.Key, err)
		}
		if _, err := tx.Exec(ctx,
			`UPDATE agent_formation_keys SET receipt = $4
			 WHERE enterprise_id = $1 AND agent_instance_id = $2 AND formation_key = $3`,
			entID, agentID, c.FormationKey.Key, blob,
		); err != nil {
			return nil, err
		}
	}

	// 9. Finish submitted formation atomically in the same transaction.
	if c.FormationFinish != nil {
		blob, err := c.FormationFinish.Render(r)
		if err != nil {
			return nil, fmt.Errorf("render receipt for formation %q: %w", c.FormationFinish.Ref.FormationID(), err)
		}
		tag, err := tx.Exec(ctx,
			`UPDATE agent_formations
			 SET state = 'FINISHED', receipt = $4, request = NULL, lease_until = NULL,
			     finished_at = $5, committed_at = $5
			 WHERE enterprise_id = $1 AND agent_instance_id = $2 AND formation_id = $3
			   AND state = 'RUNNING' AND attempts = $6`,
			entID, agentID, c.FormationFinish.Ref.FormationID(), blob, commitTS, c.FormationFinish.Attempt,
		)
		if err != nil {
			return nil, err
		}
		if tag.RowsAffected() == 0 {
			return nil, agentstore.ErrFormationFenced
		}
	}

	if err := tx.Commit(ctx); err != nil {
		return nil, err
	}
	r.CommitTimestamp = commitTS
	return r, nil
}

func readExistingEdgeIDs(ctx context.Context, tx pgx.Tx, entID, agentID string, ids []string) (map[string]struct{}, error) {
	rows, err := tx.Query(ctx,
		`SELECT edge_id FROM graph_edges
		 WHERE enterprise_id = $1 AND agent_instance_id = $2 AND edge_id = ANY($3::text[])`,
		entID, agentID, ids,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make(map[string]struct{}, len(ids))
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		out[id] = struct{}{}
	}
	return out, rows.Err()
}

func readExistingChunkIDs(ctx context.Context, tx pgx.Tx, entID, agentID string, ids []string) (map[string]struct{}, error) {
	rows, err := tx.Query(ctx,
		`SELECT chunk_id FROM agent_vector_context
		 WHERE enterprise_id = $1 AND agent_instance_id = $2 AND chunk_id = ANY($3::text[])`,
		entID, agentID, ids,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make(map[string]struct{}, len(ids))
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		out[id] = struct{}{}
	}
	return out, rows.Err()
}

func replaceChunkMetadata(ctx context.Context, tx pgx.Tx, entID, agentID, chunkID string, meta map[string]string) error {
	if _, err := tx.Exec(ctx,
		`DELETE FROM agent_vector_meta
		 WHERE enterprise_id = $1 AND agent_instance_id = $2 AND chunk_id = $3`,
		entID, agentID, chunkID,
	); err != nil {
		return err
	}
	for k, v := range meta {
		if _, err := tx.Exec(ctx,
			`INSERT INTO agent_vector_meta (enterprise_id, agent_instance_id, chunk_id, key, value)
			 VALUES ($1, $2, $3, $4, $5)`,
			entID, agentID, chunkID, k, v,
		); err != nil {
			return err
		}
	}
	return nil
}

func replaceNodeMetadata(ctx context.Context, tx pgx.Tx, entID, agentID, nodeID string, meta map[string]string) error {
	if _, err := tx.Exec(ctx,
		`DELETE FROM graph_node_meta
		 WHERE enterprise_id = $1 AND agent_instance_id = $2 AND node_id = $3`,
		entID, agentID, nodeID,
	); err != nil {
		return err
	}
	for k, v := range meta {
		if _, err := tx.Exec(ctx,
			`INSERT INTO graph_node_meta (enterprise_id, agent_instance_id, node_id, key, value)
			 VALUES ($1, $2, $3, $4, $5)`,
			entID, agentID, nodeID, k, v,
		); err != nil {
			return err
		}
	}
	return nil
}

func replaceEdgeMetadata(ctx context.Context, tx pgx.Tx, entID, agentID, edgeID string, meta map[string]string) error {
	if _, err := tx.Exec(ctx,
		`DELETE FROM graph_edge_meta
		 WHERE enterprise_id = $1 AND agent_instance_id = $2 AND edge_id = $3`,
		entID, agentID, edgeID,
	); err != nil {
		return err
	}
	for k, v := range meta {
		if _, err := tx.Exec(ctx,
			`INSERT INTO graph_edge_meta (enterprise_id, agent_instance_id, edge_id, key, value)
			 VALUES ($1, $2, $3, $4, $5)`,
			entID, agentID, edgeID, k, v,
		); err != nil {
			return err
		}
	}
	return nil
}

// SupersedeEdge closes priorEdgeID at newEdge.ValidAt and inserts newEdge atomically.
func (s *Store) SupersedeEdge(ctx context.Context, dbPath, entID string, sc agentstore.ScopeSet, priorEdgeID string, newEdge agentstore.GraphEdgeWrite) (time.Time, error) {
	r, err := s.CommitMemory(ctx, dbPath, entID, sc, &agentstore.MemoryCommit{
		EdgeSupersessions: []agentstore.EdgeSupersession{{PriorEdgeID: priorEdgeID, NewEdge: newEdge}},
	})
	if err != nil {
		return time.Time{}, err
	}
	return r.CommitTimestamp, nil
}

// SupersedeChunk closes priorChunkID at newChunk.ValidAt and inserts newChunk atomically.
func (s *Store) SupersedeChunk(ctx context.Context, dbPath, entID string, sc agentstore.ScopeSet, priorChunkID string, newChunk agentstore.VectorUpsert) (time.Time, bool, error) {
	r, err := s.CommitMemory(ctx, dbPath, entID, sc, &agentstore.MemoryCommit{
		ChunkSupersessions: []agentstore.ChunkSupersession{{PriorChunkID: priorChunkID, NewChunk: newChunk}},
	})
	if err != nil {
		return time.Time{}, false, err
	}
	return r.CommitTimestamp, len(r.TruncatedChunkIDs) > 0, nil
}

// LogStepsByID reads execution-log steps and their metadata in one snapshot.
func (s *Store) LogStepsByID(ctx context.Context, dbPath, entID string, sc agentstore.ScopeSet, stepIDs []string) (map[string]agentstore.LogStep, error) {
	if err := agentstore.ScopeRequireSingle(sc); err != nil {
		return nil, err
	}
	if len(stepIDs) == 0 {
		return map[string]agentstore.LogStep{}, nil
	}
	dp, err := s.dataPool(ctx, dbPath)
	if err != nil {
		return nil, err
	}
	tx, err := dp.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	only := sc.IDs()[0]
	rows, err := tx.Query(ctx,
		`SELECT step_id, thought_process, tool_used, tool_input, tool_output, timestamp
		 FROM agent_execution_logs
		 WHERE enterprise_id = $1 AND agent_instance_id = $2 AND step_id = ANY($3::text[])`,
		entID, only, stepIDs,
	)
	if err != nil {
		return nil, err
	}
	var steps []agentstore.LogStep
	for rows.Next() {
		var st agentstore.LogStep
		var tp, tu, ti, to *string
		if err := rows.Scan(&st.StepID, &tp, &tu, &ti, &to, &st.Timestamp); err != nil {
			rows.Close()
			return nil, err
		}
		st.ScopeID = only
		st.ThoughtProcess, st.ToolUsed, st.ToolInput, st.ToolOutput = stringVal(tp), stringVal(tu), stringVal(ti), stringVal(to)
		steps = append(steps, st)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if err := attachLogMetadata(ctx, tx, entID, sc, steps); err != nil {
		return nil, err
	}
	out := make(map[string]agentstore.LogStep, len(steps))
	for _, st := range steps {
		out[st.StepID] = st
	}
	return out, nil
}

// EdgeAssertions reads transaction-time timestamps and relationship types for edges.
func (s *Store) EdgeAssertions(ctx context.Context, dbPath, entID string, sc agentstore.ScopeSet, edgeIDs []string) (map[string]agentstore.EdgeAssertion, error) {
	if err := agentstore.ScopeRequireSingle(sc); err != nil {
		return nil, err
	}
	if len(edgeIDs) == 0 {
		return map[string]agentstore.EdgeAssertion{}, nil
	}
	dp, err := s.dataPool(ctx, dbPath)
	if err != nil {
		return nil, err
	}
	only := sc.IDs()[0]
	rows, err := dp.Query(ctx,
		`SELECT edge_id, created_at, updated_at, relationship_type
		 FROM graph_edges
		 WHERE enterprise_id = $1 AND agent_instance_id = $2 AND edge_id = ANY($3::text[])`,
		entID, only, edgeIDs,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]agentstore.EdgeAssertion{}
	for rows.Next() {
		var id string
		var createdAt, updatedAt time.Time
		var rt *string
		if err := rows.Scan(&id, &createdAt, &updatedAt, &rt); err != nil {
			return nil, err
		}
		out[id] = agentstore.EdgeAssertion{
			CreatedAt:        createdAt,
			UpdatedAt:        updatedAt,
			RelationshipType: stringVal(rt),
		}
	}
	return out, rows.Err()
}

// QueryMemory evaluates all requested sections against one REPEATABLE READ
// PostgreSQL snapshot so semantic, lexical, graph, log, and metadata reads
// observe one consistent instant.
func (s *Store) QueryMemory(ctx context.Context, dbPath, entID string, sc agentstore.ScopeSet, q *agentstore.MemoryQuery) (*agentstore.MemoryResult, error) {
	if sc.Empty() {
		return nil, agentstore.ErrNoScope
	}
	multi := sc.Len() > 1
	dp, err := s.dataPool(ctx, dbPath)
	if err != nil {
		return nil, err
	}

	// Validate semantic section and resolve external query vector before
	// starting the REPEATABLE READ snapshot.
	var queryVec []float32
	if q.Semantic != nil {
		if err := agentstore.ValidateSemanticSection(q.Semantic); err != nil {
			return nil, err
		}
		switch {
		case q.Semantic.Mode == agentstore.RetrievalLexicalOnly:
			if strings.TrimSpace(q.Semantic.QueryText) == "" {
				return nil, agentstore.ErrNoQueryVector
			}
		case len(q.Semantic.Embedding) > 0:
			queryVec = q.Semantic.Embedding
		default:
			if q.Semantic.QueryText == "" {
				return nil, agentstore.ErrNoQueryVector
			}
			if multi {
				return nil, agentstore.ErrMultiScopeGenerate
			}
			if s.embedder == nil {
				return nil, fmt.Errorf("%w: no embedding provider configured", agentstore.ErrNoQueryVector)
			}
			vec, err := s.embedder.EmbedQuery(ctx, dbPath, q.Semantic.QueryText)
			if err != nil {
				return nil, fmt.Errorf("embed query text: %w", err)
			}
			if len(vec) == 0 {
				return nil, fmt.Errorf("%w: the embedding model returned an empty vector", agentstore.ErrNoQueryVector)
			}
			queryVec = vec
		}
	}

	tx, err := dp.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	var readTS time.Time
	if err := tx.QueryRow(ctx, `SELECT now()`).Scan(&readTS); err != nil {
		return nil, err
	}

	res := &agentstore.MemoryResult{ReadTimestamp: readTS}

	if q.Semantic != nil {
		// Scan budget admission check.
		counts, volErr := readScopeVolumesInTx(ctx, tx, entID, sc.IDs())
		switch {
		case volErr != nil && agentstore.ScanBudgetEnforced(ctx):
			return nil, fmt.Errorf("read scope volumes for the scan budget: %w", volErr)
		case volErr != nil:
			glog.Warningf("scan budget: read scope volumes ent=%s scopes=%s: %v (report-only, admitting)", entID, sc, volErr)
		default:
			adm := agentstore.DecideAdmission(ctx, sc.IDs(), counts)
			res.Admission = &adm
			if adm.Verdict == agentstore.VerdictRefused {
				return nil, &agentstore.ScanBudgetError{Admission: adm}
			}
		}

		semLimit := agentstore.ResolveQueryLimit(ctx, q.Semantic.Limit, agentstore.SemanticDefaultLimit)
		semQuery := *q.Semantic
		if semQuery.Rerank {
			if strings.TrimSpace(semQuery.QueryText) == "" {
				return nil, agentstore.ErrRerankNeedsQueryText
			}
			if s.reranker == nil {
				return nil, agentstore.ErrRerankUnavailable
			}
			semQuery.Limit = int32(agentstore.RerankDepth(semLimit))
		}
		effLim := agentstore.ResolveQueryLimit(ctx, semQuery.Limit, agentstore.SemanticDefaultLimit)

		if multi && len(semQuery.Filters) > 0 {
			return nil, agentstore.ErrMultiScopeFilters
		}
		var matches []agentstore.SemanticMatch
		if q.Semantic.Mode == agentstore.RetrievalLexicalOnly {
			adoption, err := s.lexicalAdoption(ctx, entID)
			if err != nil {
				return nil, err
			}
			if adoption.Ready {
				matches, err = runLexicalQuery(ctx, tx, entID, sc, q.Semantic.QueryText, effLim, semQuery.Filters, semQuery.AsOfValid, semQuery.AsOfTx, semQuery.Superseded)
			} else {
				matches, err = runLexicalScanQuery(ctx, tx, entID, sc, q.Semantic.QueryText, effLim, semQuery.Filters, semQuery.AsOfValid, semQuery.AsOfTx, semQuery.Superseded)
			}
			if err != nil {
				return nil, err
			}
		} else {
			matches, err = runSemanticQuery(ctx, tx, entID, sc, queryVec, effLim, semQuery.Filters, semQuery.AsOfValid, semQuery.AsOfTx, semQuery.Superseded)
			if err != nil {
				return nil, err
			}
		}

		if q.Semantic.Mode == agentstore.RetrievalHybrid {
			if q.Semantic.QueryText == "" {
				return nil, agentstore.ErrHybridNeedsQueryText
			}
			if multi && len(q.Semantic.Filters) > 0 {
				return nil, agentstore.ErrMultiScopeFilters
			}
			adoption, err := s.lexicalAdoption(ctx, entID)
			if err != nil {
				return nil, err
			}
			if !adoption.Ready {
				return nil, agentstore.ErrLexicalNotReady
			}
			lexLim := agentstore.ResolveQueryLimit(ctx, semQuery.Limit, agentstore.SemanticDefaultLimit)
			lexical, err := runLexicalQuery(ctx, tx, entID, sc, q.Semantic.QueryText, lexLim, q.Semantic.Filters, q.Semantic.AsOfValid, q.Semantic.AsOfTx, q.Semantic.Superseded)
			if err != nil {
				return nil, err
			}
			if !multi {
				only := sc.IDs()[0]
				stampSemanticScope(matches, only)
				stampSemanticScope(lexical, only)
			}
			matches = agentstore.FuseRRF(matches, lexical, int(effLim))
		}

		if semQuery.Rerank {
			if !multi {
				stampSemanticScope(matches, sc.IDs()[0])
			}
			matches, err = agentstore.RerankMatches(ctx, s.reranker, dbPath, semQuery.QueryText, matches, semLimit, multi)
			if err != nil {
				return nil, err
			}
		}

		if err := attachSemanticMetadata(ctx, tx, entID, sc, matches); err != nil {
			return nil, err
		}
		res.Semantic = matches
	}

	if q.Graph != nil {
		g := *q.Graph
		g.Limit = int32(agentstore.ResolveQueryLimit(ctx, g.Limit, agentstore.GraphDefaultLimit))
		stmt, err := buildGraphQuery(entID, sc, &g)
		if err != nil {
			if errors.Is(err, agentstore.ErrMultiScopeFilters) || errors.Is(err, agentstore.ErrNoScope) {
				return nil, err
			}
			return nil, &agentstore.GraphQueryError{Reason: err}
		}
		rows, err := runGraphQuery(ctx, tx, stmt)
		if err != nil {
			return nil, err
		}
		if err := attachGraphRowMetadata(ctx, tx, entID, sc, rows); err != nil {
			return nil, err
		}
		res.Graph = rows
	}

	if q.Log != nil {
		if multi && len(q.Log.Filters) > 0 {
			return nil, agentstore.ErrMultiScopeFilters
		}
		lim := agentstore.ResolveQueryLimit(ctx, q.Log.Limit, agentstore.LogDefaultLimit)
		steps, err := runLogQuery(ctx, tx, entID, sc, lim, q.Log.Since, q.Log.Filters, nil)
		if err != nil {
			return nil, err
		}
		if err := attachLogMetadata(ctx, tx, entID, sc, steps); err != nil {
			return nil, err
		}
		res.Log = steps
	}

	if !multi {
		only := sc.IDs()[0]
		stampSemanticScope(res.Semantic, only)
		for i := range res.Log {
			res.Log[i].ScopeID = only
		}
	}

	return res, nil
}

func stampSemanticScope(matches []agentstore.SemanticMatch, scopeID string) {
	for i := range matches {
		matches[i].ScopeID = scopeID
	}
}

func runSemanticQuery(ctx context.Context, tx pgx.Tx, entID string, sc agentstore.ScopeSet, embedding []float32, lim int64, filters []agentstore.MetadataFilter, asOfValid, asOfTx time.Time, superseded bool) ([]agentstore.SemanticMatch, error) {
	vecStr := formatVector(embedding)
	asOfValidP := nullTimeArg(asOfValid)
	asOfTxP := asOfTxArg(asOfValid, asOfTx)

	var rows pgx.Rows
	var err error
	multi := sc.Len() > 1
	if multi {
		rows, err = tx.Query(ctx,
			`SELECT c.agent_instance_id, c.chunk_id, c.raw_content,
			        (c.embedding <=> $3::vector)::double precision AS distance,
			        c.valid_at, c.invalid_at
			 FROM agent_vector_context AS c
			 WHERE c.enterprise_id = $1 AND c.agent_instance_id = ANY($2::text[]) AND c.embedding IS NOT NULL
			   AND (($4::timestamptz IS NULL AND NOT $6::boolean AND c.invalid_at IS NULL AND c.expired_at IS NULL)
			        OR ($4::timestamptz IS NOT NULL AND NOT $6::boolean
			            AND (c.valid_at IS NULL OR c.valid_at <= $4::timestamptz)
			            AND (c.invalid_at IS NULL OR c.invalid_at > $4::timestamptz)
			            AND ($5::timestamptz IS NULL
			                 OR ((c.asserted_at IS NULL OR c.asserted_at <= $5::timestamptz)
			                     AND (c.expired_at IS NULL OR c.expired_at > $5::timestamptz))))
			        OR ($6::boolean AND c.invalid_at IS NOT NULL AND c.expired_at IS NULL))
			 ORDER BY distance ASC, c.agent_instance_id COLLATE "C" ASC, c.chunk_id COLLATE "C" ASC
			 LIMIT $7`,
			entID, sc.IDs(), vecStr, asOfValidP, asOfTxP, superseded, lim,
		)
	} else {
		keys, vals, ops := splitMetadataFilters(filters)
		rows, err = tx.Query(ctx,
			`SELECT c.chunk_id, c.raw_content,
			        (c.embedding <=> $3::vector)::double precision AS distance,
			        c.valid_at, c.invalid_at
			 FROM agent_vector_context AS c
			 WHERE c.enterprise_id = $1 AND c.agent_instance_id = $2 AND c.embedding IS NOT NULL
			   AND (($4::timestamptz IS NULL AND NOT $6::boolean AND c.invalid_at IS NULL AND c.expired_at IS NULL)
			        OR ($4::timestamptz IS NOT NULL AND NOT $6::boolean
			            AND (c.valid_at IS NULL OR c.valid_at <= $4::timestamptz)
			            AND (c.invalid_at IS NULL OR c.invalid_at > $4::timestamptz)
			            AND ($5::timestamptz IS NULL
			                 OR ((c.asserted_at IS NULL OR c.asserted_at <= $5::timestamptz)
			                     AND (c.expired_at IS NULL OR c.expired_at > $5::timestamptz))))
			        OR ($6::boolean AND c.invalid_at IS NOT NULL AND c.expired_at IS NULL))
			   AND (SELECT COUNT(1) FROM unnest($7::text[], $8::text[], $9::text[]) AS f(k, v, op)
			        WHERE EXISTS (SELECT 1 FROM agent_vector_meta AS m
			                      WHERE m.enterprise_id = $1 AND m.agent_instance_id = $2
			                        AND m.chunk_id = c.chunk_id AND m.key = f.k
			                        AND CASE f.op
			                              WHEN 'EQ'  THEN m.value = f.v
			                              WHEN 'LT'  THEN m.value COLLATE "C" <  f.v COLLATE "C"
			                              WHEN 'LTE' THEN m.value COLLATE "C" <= f.v COLLATE "C"
			                              WHEN 'GT'  THEN m.value COLLATE "C" >  f.v COLLATE "C"
			                              WHEN 'GTE' THEN m.value COLLATE "C" >= f.v COLLATE "C"
			                            END)
			       ) = cardinality($7::text[])
			 ORDER BY distance ASC, c.chunk_id COLLATE "C" ASC
			 LIMIT $10`,
			entID, sc.IDs()[0], vecStr, asOfValidP, asOfTxP, superseded, keys, vals, ops, lim,
		)
	}
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []agentstore.SemanticMatch
	for rows.Next() {
		m := agentstore.SemanticMatch{Channels: agentstore.ChannelVector}
		var content *string
		var validAt, invalidAt *time.Time
		if multi {
			if err := rows.Scan(&m.ScopeID, &m.ChunkID, &content, &m.Distance, &validAt, &invalidAt); err != nil {
				return nil, err
			}
		} else {
			if err := rows.Scan(&m.ChunkID, &content, &m.Distance, &validAt, &invalidAt); err != nil {
				return nil, err
			}
		}
		m.RawContent = stringVal(content)
		m.ValidAt = validAt
		m.InvalidAt = invalidAt
		out = append(out, m)
	}
	return out, rows.Err()
}

func runLexicalQuery(ctx context.Context, tx pgx.Tx, entID string, sc agentstore.ScopeSet, query string, lim int64, filters []agentstore.MetadataFilter, asOfValid, asOfTx time.Time, superseded bool) ([]agentstore.SemanticMatch, error) {
	asOfValidP := nullTimeArg(asOfValid)
	asOfTxP := asOfTxArg(asOfValid, asOfTx)

	var rows pgx.Rows
	var err error
	multi := sc.Len() > 1
	if multi {
		rows, err = tx.Query(ctx,
			`SELECT c.agent_instance_id, c.chunk_id, c.raw_content,
			        ts_rank_cd(c.lexical_tokens, plainto_tsquery('english', $3))::double precision AS score,
			        c.valid_at, c.invalid_at
			 FROM agent_vector_context AS c
			 WHERE c.enterprise_id = $1 AND c.agent_instance_id = ANY($2::text[])
			   AND c.lexical_enabled IS NOT NULL
			   AND c.lexical_tokens @@ plainto_tsquery('english', $3)
			   AND (($4::timestamptz IS NULL AND NOT $6::boolean AND c.invalid_at IS NULL AND c.expired_at IS NULL)
			        OR ($4::timestamptz IS NOT NULL AND NOT $6::boolean
			            AND (c.valid_at IS NULL OR c.valid_at <= $4::timestamptz)
			            AND (c.invalid_at IS NULL OR c.invalid_at > $4::timestamptz)
			            AND ($5::timestamptz IS NULL
			                 OR ((c.asserted_at IS NULL OR c.asserted_at <= $5::timestamptz)
			                     AND (c.expired_at IS NULL OR c.expired_at > $5::timestamptz))))
			        OR ($6::boolean AND c.invalid_at IS NOT NULL AND c.expired_at IS NULL))
			 ORDER BY score DESC, c.agent_instance_id COLLATE "C" ASC, c.chunk_id COLLATE "C" ASC
			 LIMIT $7`,
			entID, sc.IDs(), query, asOfValidP, asOfTxP, superseded, lim,
		)
	} else {
		keys, vals, ops := splitMetadataFilters(filters)
		rows, err = tx.Query(ctx,
			`SELECT c.chunk_id, c.raw_content,
			        ts_rank_cd(c.lexical_tokens, plainto_tsquery('english', $3))::double precision AS score,
			        c.valid_at, c.invalid_at
			 FROM agent_vector_context AS c
			 WHERE c.enterprise_id = $1 AND c.agent_instance_id = $2
			   AND c.lexical_enabled IS NOT NULL
			   AND c.lexical_tokens @@ plainto_tsquery('english', $3)
			   AND (($4::timestamptz IS NULL AND NOT $6::boolean AND c.invalid_at IS NULL AND c.expired_at IS NULL)
			        OR ($4::timestamptz IS NOT NULL AND NOT $6::boolean
			            AND (c.valid_at IS NULL OR c.valid_at <= $4::timestamptz)
			            AND (c.invalid_at IS NULL OR c.invalid_at > $4::timestamptz)
			            AND ($5::timestamptz IS NULL
			                 OR ((c.asserted_at IS NULL OR c.asserted_at <= $5::timestamptz)
			                     AND (c.expired_at IS NULL OR c.expired_at > $5::timestamptz))))
			        OR ($6::boolean AND c.invalid_at IS NOT NULL AND c.expired_at IS NULL))
			   AND (SELECT COUNT(1) FROM unnest($7::text[], $8::text[], $9::text[]) AS f(k, v, op)
			        WHERE EXISTS (SELECT 1 FROM agent_vector_meta AS m
			                      WHERE m.enterprise_id = $1 AND m.agent_instance_id = $2
			                        AND m.chunk_id = c.chunk_id AND m.key = f.k
			                        AND CASE f.op
			                              WHEN 'EQ'  THEN m.value = f.v
			                              WHEN 'LT'  THEN m.value COLLATE "C" <  f.v COLLATE "C"
			                              WHEN 'LTE' THEN m.value COLLATE "C" <= f.v COLLATE "C"
			                              WHEN 'GT'  THEN m.value COLLATE "C" >  f.v COLLATE "C"
			                              WHEN 'GTE' THEN m.value COLLATE "C" >= f.v COLLATE "C"
			                            END)
			       ) = cardinality($7::text[])
			 ORDER BY score DESC, c.chunk_id COLLATE "C" ASC
			 LIMIT $10`,
			entID, sc.IDs()[0], query, asOfValidP, asOfTxP, superseded, keys, vals, ops, lim,
		)
	}
	if err != nil {
		return nil, err
	}
	return scanLexicalRows(rows, multi)
}

// runLexicalScanQuery evaluates English tsvector matching directly over scoped
// raw_content when an enterprise has not opted into the GIN lexical index yet.
func runLexicalScanQuery(ctx context.Context, tx pgx.Tx, entID string, sc agentstore.ScopeSet, query string, lim int64, filters []agentstore.MetadataFilter, asOfValid, asOfTx time.Time, superseded bool) ([]agentstore.SemanticMatch, error) {
	asOfValidP := nullTimeArg(asOfValid)
	asOfTxP := asOfTxArg(asOfValid, asOfTx)

	var rows pgx.Rows
	var err error
	multi := sc.Len() > 1
	if multi {
		rows, err = tx.Query(ctx,
			`SELECT c.agent_instance_id, c.chunk_id, c.raw_content,
			        ts_rank_cd(to_tsvector('english', coalesce(c.raw_content, '')), plainto_tsquery('english', $3))::double precision AS score,
			        c.valid_at, c.invalid_at
			 FROM agent_vector_context AS c
			 WHERE c.enterprise_id = $1 AND c.agent_instance_id = ANY($2::text[])
			   AND to_tsvector('english', coalesce(c.raw_content, '')) @@ plainto_tsquery('english', $3)
			   AND (($4::timestamptz IS NULL AND NOT $6::boolean AND c.invalid_at IS NULL AND c.expired_at IS NULL)
			        OR ($4::timestamptz IS NOT NULL AND NOT $6::boolean
			            AND (c.valid_at IS NULL OR c.valid_at <= $4::timestamptz)
			            AND (c.invalid_at IS NULL OR c.invalid_at > $4::timestamptz)
			            AND ($5::timestamptz IS NULL
			                 OR ((c.asserted_at IS NULL OR c.asserted_at <= $5::timestamptz)
			                     AND (c.expired_at IS NULL OR c.expired_at > $5::timestamptz))))
			        OR ($6::boolean AND c.invalid_at IS NOT NULL AND c.expired_at IS NULL))
			 ORDER BY score DESC, c.agent_instance_id COLLATE "C" ASC, c.chunk_id COLLATE "C" ASC
			 LIMIT $7`,
			entID, sc.IDs(), query, asOfValidP, asOfTxP, superseded, lim,
		)
	} else {
		keys, vals, ops := splitMetadataFilters(filters)
		rows, err = tx.Query(ctx,
			`SELECT c.chunk_id, c.raw_content,
			        ts_rank_cd(to_tsvector('english', coalesce(c.raw_content, '')), plainto_tsquery('english', $3))::double precision AS score,
			        c.valid_at, c.invalid_at
			 FROM agent_vector_context AS c
			 WHERE c.enterprise_id = $1 AND c.agent_instance_id = $2
			   AND to_tsvector('english', coalesce(c.raw_content, '')) @@ plainto_tsquery('english', $3)
			   AND (($4::timestamptz IS NULL AND NOT $6::boolean AND c.invalid_at IS NULL AND c.expired_at IS NULL)
			        OR ($4::timestamptz IS NOT NULL AND NOT $6::boolean
			            AND (c.valid_at IS NULL OR c.valid_at <= $4::timestamptz)
			            AND (c.invalid_at IS NULL OR c.invalid_at > $4::timestamptz)
			            AND ($5::timestamptz IS NULL
			                 OR ((c.asserted_at IS NULL OR c.asserted_at <= $5::timestamptz)
			                     AND (c.expired_at IS NULL OR c.expired_at > $5::timestamptz))))
			        OR ($6::boolean AND c.invalid_at IS NOT NULL AND c.expired_at IS NULL))
			   AND (SELECT COUNT(1) FROM unnest($7::text[], $8::text[], $9::text[]) AS f(k, v, op)
			        WHERE EXISTS (SELECT 1 FROM agent_vector_meta AS m
			                      WHERE m.enterprise_id = $1 AND m.agent_instance_id = $2
			                        AND m.chunk_id = c.chunk_id AND m.key = f.k
			                        AND CASE f.op
			                              WHEN 'EQ'  THEN m.value = f.v
			                              WHEN 'LT'  THEN m.value COLLATE "C" <  f.v COLLATE "C"
			                              WHEN 'LTE' THEN m.value COLLATE "C" <= f.v COLLATE "C"
			                              WHEN 'GT'  THEN m.value COLLATE "C" >  f.v COLLATE "C"
			                              WHEN 'GTE' THEN m.value COLLATE "C" >= f.v COLLATE "C"
			                            END)
			       ) = cardinality($7::text[])
			 ORDER BY score DESC, c.chunk_id COLLATE "C" ASC
			 LIMIT $10`,
			entID, sc.IDs()[0], query, asOfValidP, asOfTxP, superseded, keys, vals, ops, lim,
		)
	}
	if err != nil {
		return nil, err
	}
	return scanLexicalRows(rows, multi)
}

func scanLexicalRows(rows pgx.Rows, multi bool) ([]agentstore.SemanticMatch, error) {
	defer rows.Close()

	var out []agentstore.SemanticMatch
	for rows.Next() {
		m := agentstore.SemanticMatch{Channels: agentstore.ChannelLexical}
		var content *string
		var validAt, invalidAt *time.Time
		if multi {
			if err := rows.Scan(&m.ScopeID, &m.ChunkID, &content, &m.LexicalScore, &validAt, &invalidAt); err != nil {
				return nil, err
			}
		} else {
			if err := rows.Scan(&m.ChunkID, &content, &m.LexicalScore, &validAt, &invalidAt); err != nil {
				return nil, err
			}
		}
		m.RawContent = stringVal(content)
		m.ValidAt = validAt
		m.InvalidAt = invalidAt
		out = append(out, m)
	}
	return out, rows.Err()
}

func runGraphQuery(ctx context.Context, tx pgx.Tx, stmt sqlStatement) ([]agentstore.GraphRow, error) {
	rows, err := tx.Query(ctx, stmt.SQL, stmt.Args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	fds := rows.FieldDescriptions()
	names := make([]string, len(fds))
	for i, fd := range fds {
		names[i] = string(fd.Name)
	}

	var out []agentstore.GraphRow
	for rows.Next() {
		vals, err := rows.Values()
		if err != nil {
			return nil, err
		}
		m := make(agentstore.GraphRow, len(names))
		for i, name := range names {
			v := vals[i]
			if strings.HasSuffix(name, agentstore.GraphValidAtSuffix) {
				if ts, ok := v.(time.Time); ok {
					m[name] = ts.UTC().Format(time.RFC3339Nano)
				}
				continue
			}
			if strings.HasSuffix(name, agentstore.GraphNodeTypeSuffix) {
				if s, ok := v.(string); ok && s != "" {
					m[name] = s
				}
				continue
			}
			if v == nil {
				m[name] = nil
			} else if s, ok := v.(string); ok {
				m[name] = s
			} else {
				m[name] = fmt.Sprint(v)
			}
		}
		out = append(out, m)
	}
	return out, rows.Err()
}

func runLogQuery(ctx context.Context, tx pgx.Tx, entID string, sc agentstore.ScopeSet, lim int64, since time.Time, filters []agentstore.MetadataFilter, cur *agentstore.PageCursor) ([]agentstore.LogStep, error) {
	sinceP := nullTimeArg(since)
	hasCur := cur != nil
	afterTs := time.Unix(0, 0).UTC()
	afterID := ""
	if cur != nil {
		afterTs = cur.TS
		afterID = cur.ID
	}

	var rows pgx.Rows
	var err error
	multi := sc.Len() > 1
	if multi {
		rows, err = tx.Query(ctx,
			`SELECT agent_instance_id, step_id, thought_process, tool_used, tool_input, tool_output, timestamp
			 FROM agent_execution_logs
			 WHERE enterprise_id = $1 AND agent_instance_id = ANY($2::text[])
			   AND ($3::timestamptz IS NULL OR timestamp >= $3::timestamptz)
			   AND (NOT $4::boolean
			        OR timestamp < $5::timestamptz
			        OR (timestamp = $5::timestamptz AND step_id COLLATE "C" > $6 COLLATE "C"))
			 ORDER BY timestamp DESC, step_id COLLATE "C" ASC
			 LIMIT $7`,
			entID, sc.IDs(), sinceP, hasCur, afterTs, afterID, lim,
		)
	} else {
		keys, vals, ops := splitMetadataFilters(filters)
		rows, err = tx.Query(ctx,
			`SELECT step_id, thought_process, tool_used, tool_input, tool_output, timestamp
			 FROM agent_execution_logs
			 WHERE enterprise_id = $1 AND agent_instance_id = $2
			   AND ($3::timestamptz IS NULL OR timestamp >= $3::timestamptz)
			   AND (NOT $4::boolean
			        OR timestamp < $5::timestamptz
			        OR (timestamp = $5::timestamptz AND step_id COLLATE "C" > $6 COLLATE "C"))
			   AND (SELECT COUNT(1) FROM unnest($7::text[], $8::text[], $9::text[]) AS f(k, v, op)
			        WHERE EXISTS (SELECT 1 FROM agent_execution_log_meta AS m
			                      WHERE m.enterprise_id = $1 AND m.agent_instance_id = $2
			                        AND m.step_id = agent_execution_logs.step_id AND m.key = f.k
			                        AND CASE f.op
			                              WHEN 'EQ'  THEN m.value = f.v
			                              WHEN 'LT'  THEN m.value COLLATE "C" <  f.v COLLATE "C"
			                              WHEN 'LTE' THEN m.value COLLATE "C" <= f.v COLLATE "C"
			                              WHEN 'GT'  THEN m.value COLLATE "C" >  f.v COLLATE "C"
			                              WHEN 'GTE' THEN m.value COLLATE "C" >= f.v COLLATE "C"
			                            END)
			       ) = cardinality($7::text[])
			 ORDER BY timestamp DESC, step_id COLLATE "C" ASC
			 LIMIT $10`,
			entID, sc.IDs()[0], sinceP, hasCur, afterTs, afterID, keys, vals, ops, lim,
		)
	}
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []agentstore.LogStep
	for rows.Next() {
		var st agentstore.LogStep
		var tp, tu, ti, to *string
		if multi {
			if err := rows.Scan(&st.ScopeID, &st.StepID, &tp, &tu, &ti, &to, &st.Timestamp); err != nil {
				return nil, err
			}
		} else {
			if err := rows.Scan(&st.StepID, &tp, &tu, &ti, &to, &st.Timestamp); err != nil {
				return nil, err
			}
		}
		st.ThoughtProcess, st.ToolUsed, st.ToolInput, st.ToolOutput = stringVal(tp), stringVal(tu), stringVal(ti), stringVal(to)
		out = append(out, st)
	}
	return out, rows.Err()
}

func attachSemanticMetadata(ctx context.Context, tx pgx.Tx, entID string, sc agentstore.ScopeSet, matches []agentstore.SemanticMatch) error {
	if len(matches) == 0 {
		return nil
	}
	ids := make([]string, 0, len(matches))
	for _, m := range matches {
		ids = append(ids, m.ChunkID)
	}
	if sc.Len() > 1 {
		meta, err := readChunkMetadataMulti(ctx, tx, entID, sc.IDs(), ids)
		if err != nil {
			return err
		}
		for i := range matches {
			if m, ok := meta[[2]string{matches[i].ScopeID, matches[i].ChunkID}]; ok {
				matches[i].Metadata = m
			}
		}
		return nil
	}
	meta, err := readChunkMetadataSingle(ctx, tx, entID, sc.IDs()[0], ids)
	if err != nil {
		return err
	}
	for i := range matches {
		if m, ok := meta[matches[i].ChunkID]; ok {
			matches[i].Metadata = m
		}
	}
	return nil
}

func attachLogMetadata(ctx context.Context, tx pgx.Tx, entID string, sc agentstore.ScopeSet, steps []agentstore.LogStep) error {
	if len(steps) == 0 {
		return nil
	}
	ids := make([]string, 0, len(steps))
	for _, st := range steps {
		ids = append(ids, st.StepID)
	}
	if sc.Len() > 1 {
		meta, err := readStepMetadataMulti(ctx, tx, entID, sc.IDs(), ids)
		if err != nil {
			return err
		}
		for i := range steps {
			if m, ok := meta[[2]string{steps[i].ScopeID, steps[i].StepID}]; ok {
				steps[i].Metadata = m
			}
		}
		return nil
	}
	meta, err := readStepMetadataSingle(ctx, tx, entID, sc.IDs()[0], ids)
	if err != nil {
		return err
	}
	for i := range steps {
		if m, ok := meta[steps[i].StepID]; ok {
			steps[i].Metadata = m
		}
	}
	return nil
}

func attachGraphRowMetadata(ctx context.Context, tx pgx.Tx, entID string, sc agentstore.ScopeSet, rows []agentstore.GraphRow) error {
	if len(rows) == 0 {
		return nil
	}
	multi := sc.Len() > 1
	type binding struct {
		row   agentstore.GraphRow
		alias string
		id    string
		scope string
	}
	var nodes, edges []binding
	nodeIDs, edgeIDs := map[string]bool{}, map[string]bool{}
	for _, r := range rows {
		rowScope, _ := r["n0_scope"].(string)
		for k, v := range r {
			alias, ok := strings.CutSuffix(k, "_id")
			if !ok {
				continue
			}
			id, _ := v.(string)
			if id == "" {
				continue
			}
			b := binding{row: r, alias: alias, id: id}
			if multi {
				if s, ok := r[alias+"_scope"].(string); ok && s != "" {
					b.scope = s
				} else {
					b.scope = rowScope
				}
			}
			if _, isEdge := r[alias+"_type"]; isEdge {
				edges, edgeIDs[id] = append(edges, b), true
			} else {
				nodes, nodeIDs[id] = append(nodes, b), true
			}
		}
	}

	if len(nodeIDs) > 0 {
		list := sortedKeys(nodeIDs)
		if multi {
			meta, err := readNodeMetadataMulti(ctx, tx, entID, sc.IDs(), list)
			if err != nil {
				return err
			}
			for _, b := range nodes {
				if m, ok := meta[[2]string{b.scope, b.id}]; ok {
					b.row[b.alias+"_metadata"] = agentstore.RowMetadata(m)
				}
			}
		} else {
			meta, err := readNodeMetadataSingle(ctx, tx, entID, sc.IDs()[0], list)
			if err != nil {
				return err
			}
			for _, b := range nodes {
				if m, ok := meta[b.id]; ok {
					b.row[b.alias+"_metadata"] = agentstore.RowMetadata(m)
				}
			}
		}
	}

	if len(edgeIDs) > 0 {
		list := sortedKeys(edgeIDs)
		if multi {
			meta, err := readEdgeMetadataMulti(ctx, tx, entID, sc.IDs(), list)
			if err != nil {
				return err
			}
			for _, b := range edges {
				if m, ok := meta[[2]string{b.scope, b.id}]; ok {
					b.row[b.alias+"_metadata"] = agentstore.RowMetadata(m)
				}
			}
		} else {
			meta, err := readEdgeMetadataSingle(ctx, tx, entID, sc.IDs()[0], list)
			if err != nil {
				return err
			}
			for _, b := range edges {
				if m, ok := meta[b.id]; ok {
					b.row[b.alias+"_metadata"] = agentstore.RowMetadata(m)
				}
			}
		}
	}

	return nil
}

func sortedKeys(set map[string]bool) []string {
	out := make([]string, 0, len(set))
	for k := range set {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

func scanSingleMeta(rows pgx.Rows) (map[string]map[string]string, error) {
	defer rows.Close()
	out := map[string]map[string]string{}
	for rows.Next() {
		var itemID, key string
		var val *string
		if err := rows.Scan(&itemID, &key, &val); err != nil {
			return nil, err
		}
		if out[itemID] == nil {
			out[itemID] = map[string]string{}
		}
		out[itemID][key] = stringVal(val)
	}
	return out, rows.Err()
}

func scanMultiMeta(rows pgx.Rows) (map[[2]string]map[string]string, error) {
	defer rows.Close()
	out := map[[2]string]map[string]string{}
	for rows.Next() {
		var scopeID, itemID, key string
		var val *string
		if err := rows.Scan(&scopeID, &itemID, &key, &val); err != nil {
			return nil, err
		}
		k := [2]string{scopeID, itemID}
		if out[k] == nil {
			out[k] = map[string]string{}
		}
		out[k][key] = stringVal(val)
	}
	return out, rows.Err()
}

func readChunkMetadataSingle(ctx context.Context, tx pgx.Tx, entID, scopeID string, ids []string) (map[string]map[string]string, error) {
	rows, err := tx.Query(ctx,
		`SELECT chunk_id, key, value FROM agent_vector_meta
		 WHERE enterprise_id = $1 AND agent_instance_id = $2 AND chunk_id = ANY($3::text[])`,
		entID, scopeID, ids,
	)
	if err != nil {
		return nil, err
	}
	return scanSingleMeta(rows)
}

func readChunkMetadataMulti(ctx context.Context, tx pgx.Tx, entID string, scopeIDs, ids []string) (map[[2]string]map[string]string, error) {
	rows, err := tx.Query(ctx,
		`SELECT agent_instance_id, chunk_id, key, value FROM agent_vector_meta
		 WHERE enterprise_id = $1 AND agent_instance_id = ANY($2::text[]) AND chunk_id = ANY($3::text[])`,
		entID, scopeIDs, ids,
	)
	if err != nil {
		return nil, err
	}
	return scanMultiMeta(rows)
}

func readNodeMetadataSingle(ctx context.Context, tx pgx.Tx, entID, scopeID string, ids []string) (map[string]map[string]string, error) {
	rows, err := tx.Query(ctx,
		`SELECT node_id, key, value FROM graph_node_meta
		 WHERE enterprise_id = $1 AND agent_instance_id = $2 AND node_id = ANY($3::text[])`,
		entID, scopeID, ids,
	)
	if err != nil {
		return nil, err
	}
	return scanSingleMeta(rows)
}

func readNodeMetadataMulti(ctx context.Context, tx pgx.Tx, entID string, scopeIDs, ids []string) (map[[2]string]map[string]string, error) {
	rows, err := tx.Query(ctx,
		`SELECT agent_instance_id, node_id, key, value FROM graph_node_meta
		 WHERE enterprise_id = $1 AND agent_instance_id = ANY($2::text[]) AND node_id = ANY($3::text[])`,
		entID, scopeIDs, ids,
	)
	if err != nil {
		return nil, err
	}
	return scanMultiMeta(rows)
}

func readEdgeMetadataSingle(ctx context.Context, tx pgx.Tx, entID, scopeID string, ids []string) (map[string]map[string]string, error) {
	rows, err := tx.Query(ctx,
		`SELECT edge_id, key, value FROM graph_edge_meta
		 WHERE enterprise_id = $1 AND agent_instance_id = $2 AND edge_id = ANY($3::text[])`,
		entID, scopeID, ids,
	)
	if err != nil {
		return nil, err
	}
	return scanSingleMeta(rows)
}

func readEdgeMetadataMulti(ctx context.Context, tx pgx.Tx, entID string, scopeIDs, ids []string) (map[[2]string]map[string]string, error) {
	rows, err := tx.Query(ctx,
		`SELECT agent_instance_id, edge_id, key, value FROM graph_edge_meta
		 WHERE enterprise_id = $1 AND agent_instance_id = ANY($2::text[]) AND edge_id = ANY($3::text[])`,
		entID, scopeIDs, ids,
	)
	if err != nil {
		return nil, err
	}
	return scanMultiMeta(rows)
}

func readStepMetadataSingle(ctx context.Context, tx pgx.Tx, entID, scopeID string, ids []string) (map[string]map[string]string, error) {
	rows, err := tx.Query(ctx,
		`SELECT step_id, key, value FROM agent_execution_log_meta
		 WHERE enterprise_id = $1 AND agent_instance_id = $2 AND step_id = ANY($3::text[])`,
		entID, scopeID, ids,
	)
	if err != nil {
		return nil, err
	}
	return scanSingleMeta(rows)
}

func readStepMetadataMulti(ctx context.Context, tx pgx.Tx, entID string, scopeIDs, ids []string) (map[[2]string]map[string]string, error) {
	rows, err := tx.Query(ctx,
		`SELECT agent_instance_id, step_id, key, value FROM agent_execution_log_meta
		 WHERE enterprise_id = $1 AND agent_instance_id = ANY($2::text[]) AND step_id = ANY($3::text[])`,
		entID, scopeIDs, ids,
	)
	if err != nil {
		return nil, err
	}
	return scanMultiMeta(rows)
}
