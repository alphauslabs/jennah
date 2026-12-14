// Package postgres implements agentstore.Backend over PostgreSQL 16+ with
// pgvector and tsvector.
package postgres

import (
	"fmt"

	"github.com/alphauslabs/jennah/pkg/agentstore"
)

// ControlPlaneDDL defines the agent directory and enterprise-wide formation
// metering tables in PostgreSQL. Every statement is idempotent (IF NOT EXISTS).
var ControlPlaneDDL = []string{
	`CREATE TABLE IF NOT EXISTS agent_directory (
		enterprise_id     TEXT        NOT NULL,
		agent_instance_id TEXT        NOT NULL,
		agent_name        TEXT,
		region            TEXT        NOT NULL,
		status            TEXT        NOT NULL,
		scope_kind        TEXT,
		created_at        TIMESTAMPTZ NOT NULL DEFAULT now(),
		updated_at        TIMESTAMPTZ NOT NULL DEFAULT now(),
		deleted_at        TIMESTAMPTZ,
		PRIMARY KEY (enterprise_id, agent_instance_id)
	)`,

	`CREATE TABLE IF NOT EXISTS agent_formation_usage (
		enterprise_id TEXT        NOT NULL,
		created_at    TIMESTAMPTZ NOT NULL DEFAULT now(),
		formation_id  TEXT        NOT NULL,
		scope_id      TEXT        NOT NULL,
		region        TEXT,
		units         BIGINT,
		byo           BOOLEAN     NOT NULL DEFAULT FALSE,
		PRIMARY KEY (enterprise_id, created_at, formation_id)
	)`,

	`CREATE INDEX IF NOT EXISTS idx_agent_formation_usage_ent_created
		ON agent_formation_usage (enterprise_id, created_at DESC)`,

	`CREATE TABLE IF NOT EXISTS agent_formation_tokens (
		enterprise_id TEXT        NOT NULL,
		created_at    TIMESTAMPTZ NOT NULL DEFAULT now(),
		formation_id  TEXT        NOT NULL,
		scope_id      TEXT        NOT NULL,
		region        TEXT,
		model         TEXT        NOT NULL,
		caller_kind   TEXT        NOT NULL,
		caller_id     TEXT        NOT NULL,
		input_tokens  BIGINT      NOT NULL,
		output_tokens BIGINT      NOT NULL,
		units         BIGINT,
		committed_at  TIMESTAMPTZ,
		byo           BOOLEAN     NOT NULL DEFAULT FALSE,
		PRIMARY KEY (enterprise_id, created_at, formation_id)
	)`,

	`CREATE INDEX IF NOT EXISTS idx_agent_formation_tokens_ent_created
		ON agent_formation_tokens (enterprise_id, created_at DESC)`,
}

// DataPlaneDDL returns the idempotent PostgreSQL 16+ data-plane schema for
// agent workspaces, execution logs, vector chunks (pgvector + tsvector),
// bi-temporal property graph tables, normalized metadata children, volume
// counters, formation idempotency keys, and submitted formations.
//
// vectorLength pins the agent_vector_context.embedding column width. If
// vectorLength <= 0, agentstore.DefaultEmbeddingDimensions is used.
func DataPlaneDDL(vectorLength int) []string {
	if vectorLength <= 0 {
		vectorLength = agentstore.DefaultEmbeddingDimensions
	}
	return []string{
		`CREATE EXTENSION IF NOT EXISTS vector WITH SCHEMA public`,

		`CREATE TABLE IF NOT EXISTS agent_instances (
			enterprise_id     TEXT        NOT NULL,
			agent_instance_id TEXT        NOT NULL,
			agent_name        TEXT,
			status            TEXT        NOT NULL,
			scope_kind        TEXT,
			created_at        TIMESTAMPTZ NOT NULL DEFAULT now(),
			PRIMARY KEY (enterprise_id, agent_instance_id)
		)`,

		`CREATE TABLE IF NOT EXISTS agent_execution_logs (
			enterprise_id     TEXT        NOT NULL,
			agent_instance_id TEXT        NOT NULL,
			step_id           TEXT        NOT NULL,
			thought_process   TEXT,
			tool_used         TEXT,
			tool_input        TEXT,
			tool_output       TEXT,
			timestamp         TIMESTAMPTZ NOT NULL DEFAULT now(),
			PRIMARY KEY (enterprise_id, agent_instance_id, step_id),
			FOREIGN KEY (enterprise_id, agent_instance_id)
				REFERENCES agent_instances (enterprise_id, agent_instance_id)
				ON DELETE CASCADE
		)`,

		`CREATE INDEX IF NOT EXISTS idx_agent_execution_logs_recency
			ON agent_execution_logs (enterprise_id, agent_instance_id, timestamp DESC, step_id COLLATE "C" ASC)`,

		`CREATE TABLE IF NOT EXISTS agent_execution_log_meta (
			enterprise_id     TEXT NOT NULL,
			agent_instance_id TEXT NOT NULL,
			step_id           TEXT NOT NULL,
			key               TEXT NOT NULL,
			value             TEXT,
			PRIMARY KEY (enterprise_id, agent_instance_id, step_id, key),
			FOREIGN KEY (enterprise_id, agent_instance_id, step_id)
				REFERENCES agent_execution_logs (enterprise_id, agent_instance_id, step_id)
				ON DELETE CASCADE
		)`,

		fmt.Sprintf(`CREATE TABLE IF NOT EXISTS agent_vector_context (
			enterprise_id     TEXT        NOT NULL,
			agent_instance_id TEXT        NOT NULL,
			chunk_id          TEXT        NOT NULL,
			raw_content       TEXT,
			embedding         vector(%d)  NOT NULL,
			model_version     TEXT,
			created_at        TIMESTAMPTZ NOT NULL DEFAULT now(),
			truncated         BOOLEAN,
			token_count       BIGINT,
			valid_at          TIMESTAMPTZ,
			invalid_at        TIMESTAMPTZ,
			asserted_at       TIMESTAMPTZ,
			expired_at        TIMESTAMPTZ,
			lexical_enabled   BOOLEAN,
			lexical_tokens    TSVECTOR GENERATED ALWAYS AS (
				CASE WHEN lexical_enabled THEN to_tsvector('english', coalesce(raw_content, '')) ELSE NULL END
			) STORED,
			PRIMARY KEY (enterprise_id, agent_instance_id, chunk_id),
			FOREIGN KEY (enterprise_id, agent_instance_id)
				REFERENCES agent_instances (enterprise_id, agent_instance_id)
				ON DELETE CASCADE
		)`, vectorLength),

		`CREATE INDEX IF NOT EXISTS idx_agent_vector_context_inspect
			ON agent_vector_context (enterprise_id, agent_instance_id, created_at DESC, chunk_id COLLATE "C" ASC)`,

		`CREATE INDEX IF NOT EXISTS idx_agent_vector_context_lexical
			ON agent_vector_context USING GIN (lexical_tokens)
			WHERE lexical_enabled IS NOT NULL`,

		`CREATE TABLE IF NOT EXISTS agent_vector_meta (
			enterprise_id     TEXT NOT NULL,
			agent_instance_id TEXT NOT NULL,
			chunk_id          TEXT NOT NULL,
			key               TEXT NOT NULL,
			value             TEXT,
			PRIMARY KEY (enterprise_id, agent_instance_id, chunk_id, key),
			FOREIGN KEY (enterprise_id, agent_instance_id, chunk_id)
				REFERENCES agent_vector_context (enterprise_id, agent_instance_id, chunk_id)
				ON DELETE CASCADE
		)`,

		`CREATE TABLE IF NOT EXISTS graph_nodes (
			enterprise_id     TEXT        NOT NULL,
			agent_instance_id TEXT        NOT NULL,
			node_id           TEXT        NOT NULL,
			label             TEXT,
			node_type         TEXT,
			properties        JSONB,
			updated_at        TIMESTAMPTZ NOT NULL DEFAULT now(),
			PRIMARY KEY (enterprise_id, agent_instance_id, node_id),
			FOREIGN KEY (enterprise_id, agent_instance_id)
				REFERENCES agent_instances (enterprise_id, agent_instance_id)
				ON DELETE CASCADE
		)`,

		`CREATE INDEX IF NOT EXISTS idx_graph_nodes_inspect
			ON graph_nodes (enterprise_id, agent_instance_id, updated_at DESC, node_id COLLATE "C" ASC)`,

		`CREATE INDEX IF NOT EXISTS idx_graph_nodes_label
			ON graph_nodes (enterprise_id, agent_instance_id, label)`,

		`CREATE INDEX IF NOT EXISTS idx_graph_nodes_type
			ON graph_nodes (enterprise_id, agent_instance_id, node_type)
			WHERE node_type IS NOT NULL`,

		`CREATE TABLE IF NOT EXISTS graph_node_meta (
			enterprise_id     TEXT NOT NULL,
			agent_instance_id TEXT NOT NULL,
			node_id           TEXT NOT NULL,
			key               TEXT NOT NULL,
			value             TEXT,
			PRIMARY KEY (enterprise_id, agent_instance_id, node_id, key),
			FOREIGN KEY (enterprise_id, agent_instance_id, node_id)
				REFERENCES graph_nodes (enterprise_id, agent_instance_id, node_id)
				ON DELETE CASCADE
		)`,

		`CREATE TABLE IF NOT EXISTS graph_edges (
			enterprise_id     TEXT        NOT NULL,
			agent_instance_id TEXT        NOT NULL,
			edge_id           TEXT        NOT NULL,
			source_node_id    TEXT        NOT NULL,
			target_node_id    TEXT        NOT NULL,
			relationship_type TEXT,
			properties        JSONB,
			valid_at          TIMESTAMPTZ,
			invalid_at        TIMESTAMPTZ,
			created_at        TIMESTAMPTZ NOT NULL DEFAULT now(),
			expired_at        TIMESTAMPTZ,
			updated_at        TIMESTAMPTZ NOT NULL DEFAULT now(),
			PRIMARY KEY (enterprise_id, agent_instance_id, edge_id),
			FOREIGN KEY (enterprise_id, agent_instance_id)
				REFERENCES agent_instances (enterprise_id, agent_instance_id)
				ON DELETE CASCADE
		)`,

		`CREATE INDEX IF NOT EXISTS idx_graph_edges_inspect
			ON graph_edges (enterprise_id, agent_instance_id, updated_at DESC, edge_id COLLATE "C" ASC)`,

		`CREATE INDEX IF NOT EXISTS idx_graph_edges_out
			ON graph_edges (enterprise_id, agent_instance_id, source_node_id, relationship_type)`,

		`CREATE INDEX IF NOT EXISTS idx_graph_edges_in
			ON graph_edges (enterprise_id, agent_instance_id, target_node_id, relationship_type)`,

		`CREATE TABLE IF NOT EXISTS graph_edge_meta (
			enterprise_id     TEXT NOT NULL,
			agent_instance_id TEXT NOT NULL,
			edge_id           TEXT NOT NULL,
			key               TEXT NOT NULL,
			value             TEXT,
			PRIMARY KEY (enterprise_id, agent_instance_id, edge_id, key),
			FOREIGN KEY (enterprise_id, agent_instance_id, edge_id)
				REFERENCES graph_edges (enterprise_id, agent_instance_id, edge_id)
				ON DELETE CASCADE
		)`,

		`CREATE TABLE IF NOT EXISTS agent_formation_keys (
			enterprise_id     TEXT        NOT NULL,
			agent_instance_id TEXT        NOT NULL,
			formation_key     TEXT        NOT NULL,
			fingerprint       TEXT        NOT NULL,
			receipt           BYTEA,
			created_at        TIMESTAMPTZ NOT NULL DEFAULT now(),
			PRIMARY KEY (enterprise_id, agent_instance_id, formation_key),
			FOREIGN KEY (enterprise_id, agent_instance_id)
				REFERENCES agent_instances (enterprise_id, agent_instance_id)
				ON DELETE CASCADE
		)`,

		`CREATE TABLE IF NOT EXISTS agent_vector_volume (
			enterprise_id     TEXT        NOT NULL,
			agent_instance_id TEXT        NOT NULL,
			chunk_count       BIGINT      NOT NULL,
			updated_at        TIMESTAMPTZ NOT NULL DEFAULT now(),
			PRIMARY KEY (enterprise_id, agent_instance_id),
			FOREIGN KEY (enterprise_id, agent_instance_id)
				REFERENCES agent_instances (enterprise_id, agent_instance_id)
				ON DELETE CASCADE
		)`,

		`CREATE TABLE IF NOT EXISTS agent_formations (
			enterprise_id     TEXT        NOT NULL,
			agent_instance_id TEXT        NOT NULL,
			formation_id      TEXT        NOT NULL,
			formation_key     TEXT,
			fingerprint       TEXT        NOT NULL,
			state             TEXT        NOT NULL,
			request           BYTEA,
			principal_kind    TEXT        NOT NULL,
			principal_id      TEXT        NOT NULL,
			api_key_id        TEXT,
			attempts          BIGINT      NOT NULL,
			lease_until       TIMESTAMPTZ,
			receipt           BYTEA,
			failure_reason    TEXT,
			failure_message   TEXT,
			accepted_at       TIMESTAMPTZ NOT NULL DEFAULT now(),
			finished_at       TIMESTAMPTZ,
			committed_at      TIMESTAMPTZ,
			PRIMARY KEY (enterprise_id, agent_instance_id, formation_id),
			FOREIGN KEY (enterprise_id, agent_instance_id)
				REFERENCES agent_instances (enterprise_id, agent_instance_id)
				ON DELETE CASCADE
		)`,

		`CREATE UNIQUE INDEX IF NOT EXISTS idx_agent_formations_by_key
			ON agent_formations (enterprise_id, agent_instance_id, formation_key)
			WHERE formation_key IS NOT NULL`,

		`CREATE INDEX IF NOT EXISTS idx_agent_formations_owed
			ON agent_formations (lease_until)
			WHERE lease_until IS NOT NULL`,

		`CREATE INDEX IF NOT EXISTS idx_agent_formations_finished_at
			ON agent_formations (finished_at)
			WHERE finished_at IS NOT NULL`,
	}
}
