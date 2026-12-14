package postgres

import (
	"context"
	"time"

	"github.com/alphauslabs/jennah/pkg/agentstore"
	"github.com/jackc/pgx/v5"
)

// InspectMemory enumerates stored chunks, nodes, edges, and execution-log
// steps in one REPEATABLE READ PostgreSQL snapshot with keyset pagination and
// batched metadata attachment.
func (s *Store) InspectMemory(ctx context.Context, dbPath, entID string, sc agentstore.ScopeSet, in *agentstore.MemoryInspect) (*agentstore.InspectResult, error) {
	if err := agentstore.ScopeRequireSingle(sc); err != nil {
		return nil, err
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

	var readTS time.Time
	if err := tx.QueryRow(ctx, `SELECT now()`).Scan(&readTS); err != nil {
		return nil, err
	}

	only := sc.IDs()[0]
	res := &agentstore.InspectResult{ReadTimestamp: readTS}

	if in.Vectors != nil {
		cur, err := agentstore.OptionalPageCursor(in.Vectors.PageToken)
		if err != nil {
			return nil, err
		}
		lim := agentstore.ClampLimit(int64(in.Vectors.Limit), 50, 200)
		chunks, err := inspectChunks(ctx, tx, entID, only, lim+1, cur)
		if err != nil {
			return nil, err
		}
		if int64(len(chunks)) > lim {
			chunks = chunks[:lim]
			last := chunks[len(chunks)-1]
			res.NextChunkToken = agentstore.EncodePageCursor(last.UpdatedAt, last.ChunkID)
		}
		if len(chunks) > 0 {
			ids := make([]string, 0, len(chunks))
			for _, c := range chunks {
				ids = append(ids, c.ChunkID)
			}
			meta, err := readChunkMetadataSingle(ctx, tx, entID, only, ids)
			if err != nil {
				return nil, err
			}
			for i := range chunks {
				if m, ok := meta[chunks[i].ChunkID]; ok {
					chunks[i].Metadata = m
				}
			}
		}
		res.Chunks = chunks
	}

	if in.Graph != nil {
		nodeCur, err := agentstore.OptionalPageCursor(in.Graph.NodePageToken)
		if err != nil {
			return nil, err
		}
		nodeLim := agentstore.ClampLimit(int64(in.Graph.NodeLimit), 100, 500)
		nodes, err := inspectNodes(ctx, tx, entID, only, nodeLim+1, nodeCur)
		if err != nil {
			return nil, err
		}
		if int64(len(nodes)) > nodeLim {
			nodes = nodes[:nodeLim]
			last := nodes[len(nodes)-1]
			res.NextNodeToken = agentstore.EncodePageCursor(last.UpdatedAt, last.NodeID)
		}
		if len(nodes) > 0 {
			ids := make([]string, 0, len(nodes))
			for _, n := range nodes {
				ids = append(ids, n.NodeID)
			}
			meta, err := readNodeMetadataSingle(ctx, tx, entID, only, ids)
			if err != nil {
				return nil, err
			}
			for i := range nodes {
				if m, ok := meta[nodes[i].NodeID]; ok {
					nodes[i].Metadata = m
				}
			}
		}
		res.Nodes = nodes

		edgeCur, err := agentstore.OptionalPageCursor(in.Graph.EdgePageToken)
		if err != nil {
			return nil, err
		}
		edgeLim := agentstore.ClampLimit(int64(in.Graph.EdgeLimit), 100, 500)
		edges, err := inspectEdges(ctx, tx, entID, only, edgeLim+1, edgeCur)
		if err != nil {
			return nil, err
		}
		if int64(len(edges)) > edgeLim {
			edges = edges[:edgeLim]
			last := edges[len(edges)-1]
			res.NextEdgeToken = agentstore.EncodePageCursor(last.UpdatedAt, last.EdgeID)
		}
		if len(edges) > 0 {
			ids := make([]string, 0, len(edges))
			for _, e := range edges {
				ids = append(ids, e.EdgeID)
			}
			meta, err := readEdgeMetadataSingle(ctx, tx, entID, only, ids)
			if err != nil {
				return nil, err
			}
			for i := range edges {
				if m, ok := meta[edges[i].EdgeID]; ok {
					edges[i].Metadata = m
				}
			}
		}
		res.Edges = edges
	}

	if in.Log != nil {
		cur, err := agentstore.OptionalPageCursor(in.Log.PageToken)
		if err != nil {
			return nil, err
		}
		lim := agentstore.ClampLimit(int64(in.Log.Limit), 50, 200)
		steps, err := runLogQuery(ctx, tx, entID, sc, lim+1, in.Log.Since, nil, cur)
		if err != nil {
			return nil, err
		}
		if int64(len(steps)) > lim {
			steps = steps[:lim]
			last := steps[len(steps)-1]
			res.NextLogToken = agentstore.EncodePageCursor(last.Timestamp, last.StepID)
		}
		if err := attachLogMetadata(ctx, tx, entID, sc, steps); err != nil {
			return nil, err
		}
		res.Log = steps
	}

	return res, nil
}

func cursorVals(cur *agentstore.PageCursor) (bool, time.Time, string) {
	if cur == nil {
		return false, time.Unix(0, 0).UTC(), ""
	}
	return true, cur.TS, cur.ID
}

func inspectChunks(ctx context.Context, tx pgx.Tx, entID, scopeID string, lim int64, cur *agentstore.PageCursor) ([]agentstore.ChunkInfo, error) {
	hasCur, afterTs, afterID := cursorVals(cur)
	rows, err := tx.Query(ctx,
		`SELECT chunk_id, raw_content, created_at, truncated, token_count,
		        valid_at, invalid_at, asserted_at, expired_at
		 FROM agent_vector_context
		 WHERE enterprise_id = $1 AND agent_instance_id = $2
		   AND (NOT $3::boolean
		        OR created_at < $4::timestamptz
		        OR (created_at = $4::timestamptz AND chunk_id COLLATE "C" > $5 COLLATE "C"))
		 ORDER BY created_at DESC, chunk_id COLLATE "C" ASC
		 LIMIT $6`,
		entID, scopeID, hasCur, afterTs, afterID, lim,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []agentstore.ChunkInfo
	for rows.Next() {
		var c agentstore.ChunkInfo
		var content *string
		if err := rows.Scan(&c.ChunkID, &content, &c.UpdatedAt, &c.Truncated, &c.TokenCount,
			&c.ValidAt, &c.InvalidAt, &c.AssertedAt, &c.ExpiredAt); err != nil {
			return nil, err
		}
		c.RawContent = stringVal(content)
		out = append(out, c)
	}
	return out, rows.Err()
}

func inspectNodes(ctx context.Context, tx pgx.Tx, entID, scopeID string, lim int64, cur *agentstore.PageCursor) ([]agentstore.GraphNodeRow, error) {
	hasCur, afterTs, afterID := cursorVals(cur)
	rows, err := tx.Query(ctx,
		`SELECT node_id, label, node_type, properties, updated_at
		 FROM graph_nodes
		 WHERE enterprise_id = $1 AND agent_instance_id = $2
		   AND (NOT $3::boolean
		        OR updated_at < $4::timestamptz
		        OR (updated_at = $4::timestamptz AND node_id COLLATE "C" > $5 COLLATE "C"))
		 ORDER BY updated_at DESC, node_id COLLATE "C" ASC
		 LIMIT $6`,
		entID, scopeID, hasCur, afterTs, afterID, lim,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []agentstore.GraphNodeRow
	for rows.Next() {
		var n agentstore.GraphNodeRow
		var label, nodeType *string
		var rawProps []byte
		if err := rows.Scan(&n.NodeID, &label, &nodeType, &rawProps, &n.UpdatedAt); err != nil {
			return nil, err
		}
		n.Label = stringVal(label)
		n.NodeType = stringVal(nodeType)
		props, err := unmarshalJSONMap(rawProps)
		if err != nil {
			return nil, err
		}
		n.Properties = props
		out = append(out, n)
	}
	return out, rows.Err()
}

func inspectEdges(ctx context.Context, tx pgx.Tx, entID, scopeID string, lim int64, cur *agentstore.PageCursor) ([]agentstore.GraphEdgeRow, error) {
	hasCur, afterTs, afterID := cursorVals(cur)
	rows, err := tx.Query(ctx,
		`SELECT edge_id, source_node_id, target_node_id, relationship_type, properties, updated_at,
		        valid_at, invalid_at
		 FROM graph_edges
		 WHERE enterprise_id = $1 AND agent_instance_id = $2
		   AND (NOT $3::boolean
		        OR updated_at < $4::timestamptz
		        OR (updated_at = $4::timestamptz AND edge_id COLLATE "C" > $5 COLLATE "C"))
		 ORDER BY updated_at DESC, edge_id COLLATE "C" ASC
		 LIMIT $6`,
		entID, scopeID, hasCur, afterTs, afterID, lim,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []agentstore.GraphEdgeRow
	for rows.Next() {
		var e agentstore.GraphEdgeRow
		var rt *string
		var rawProps []byte
		if err := rows.Scan(&e.EdgeID, &e.SourceNodeID, &e.TargetNodeID, &rt, &rawProps, &e.UpdatedAt, &e.ValidAt, &e.InvalidAt); err != nil {
			return nil, err
		}
		e.RelationshipType = stringVal(rt)
		props, err := unmarshalJSONMap(rawProps)
		if err != nil {
			return nil, err
		}
		e.Properties = props
		out = append(out, e)
	}
	return out, rows.Err()
}
