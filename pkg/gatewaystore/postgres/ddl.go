// Package postgres implements gatewaystore.Backend over PostgreSQL 16+.
package postgres

// ControlPlaneDDL defines the gateway governance control-plane schema in
// PostgreSQL. Every statement is idempotent (IF NOT EXISTS) so migrations can
// be re-run safely ahead of binary rollouts.
var ControlPlaneDDL = []string{
	`CREATE TABLE IF NOT EXISTS gateway_policies (
		enterprise_id    TEXT        NOT NULL,
		policy_id        TEXT        NOT NULL,
		priority         INTEGER     NOT NULL DEFAULT 100,
		enabled          BOOLEAN     NOT NULL DEFAULT TRUE,
		effect           TEXT        NOT NULL,
		description      TEXT        NOT NULL DEFAULT '',
		roles            TEXT[]      NOT NULL DEFAULT '{}',
		key_ids          TEXT[]      NOT NULL DEFAULT '{}',
		models           TEXT[]      NOT NULL DEFAULT '{}',
		mcp_tools        TEXT[]      NOT NULL DEFAULT '{}',
		paths            TEXT[]      NOT NULL DEFAULT '{}',
		require_approval BOOLEAN     NOT NULL DEFAULT FALSE,
		capture_dataset  TEXT        NOT NULL DEFAULT '',
		capture_bodies   BOOLEAN     NOT NULL DEFAULT FALSE,
		created_by       TEXT        NOT NULL DEFAULT '',
		created_at       TIMESTAMPTZ NOT NULL DEFAULT now(),
		updated_at       TIMESTAMPTZ NOT NULL DEFAULT now(),
		PRIMARY KEY (enterprise_id, policy_id)
	)`,

	// Who a policy asks for approval.
	`ALTER TABLE gateway_policies ADD COLUMN IF NOT EXISTS approvers TEXT[] NOT NULL DEFAULT '{}'`,
	`ALTER TABLE gateway_policies ADD COLUMN IF NOT EXISTS approval_quorum TEXT NOT NULL DEFAULT ''`,
	`ALTER TABLE gateway_policies ADD COLUMN IF NOT EXISTS approval_ttl_seconds BIGINT NOT NULL DEFAULT 0`,

	`CREATE INDEX IF NOT EXISTS idx_gateway_policies_order
		ON gateway_policies (enterprise_id, priority ASC, policy_id ASC)`,

	`CREATE TABLE IF NOT EXISTS gateway_budgets (
		enterprise_id  TEXT        NOT NULL,
		budget_id      TEXT        NOT NULL,
		scope_kind     TEXT        NOT NULL,
		scope_id       TEXT        NOT NULL DEFAULT '',
		period         TEXT        NOT NULL,
		max_tokens     BIGINT,
		max_usd_micros BIGINT,
		enabled        BOOLEAN     NOT NULL DEFAULT TRUE,
		created_at     TIMESTAMPTZ NOT NULL DEFAULT now(),
		updated_at     TIMESTAMPTZ NOT NULL DEFAULT now(),
		PRIMARY KEY (enterprise_id, budget_id)
	)`,

	`CREATE UNIQUE INDEX IF NOT EXISTS idx_gateway_budgets_target
		ON gateway_budgets (enterprise_id, scope_kind, scope_id, period)`,

	`CREATE TABLE IF NOT EXISTS gateway_budget_usage (
		enterprise_id TEXT        NOT NULL,
		scope_kind    TEXT        NOT NULL,
		scope_id      TEXT        NOT NULL,
		period        TEXT        NOT NULL,
		window_start  TIMESTAMPTZ NOT NULL,
		input_tokens  BIGINT      NOT NULL DEFAULT 0,
		output_tokens BIGINT      NOT NULL DEFAULT 0,
		cached_tokens BIGINT      NOT NULL DEFAULT 0,
		cache_write_tokens BIGINT NOT NULL DEFAULT 0,
		total_tokens  BIGINT      NOT NULL DEFAULT 0,
		usd_micros    BIGINT      NOT NULL DEFAULT 0,
		request_count BIGINT      NOT NULL DEFAULT 0,
		updated_at    TIMESTAMPTZ NOT NULL DEFAULT now(),
		PRIMARY KEY (enterprise_id, scope_kind, scope_id, period, window_start)
	)`,

	`ALTER TABLE gateway_budget_usage ADD COLUMN IF NOT EXISTS cache_write_tokens BIGINT NOT NULL DEFAULT 0`,

	`CREATE TABLE IF NOT EXISTS gateway_events (
		enterprise_id   TEXT        NOT NULL,
		event_id        TEXT        NOT NULL,
		occurred_at     TIMESTAMPTZ NOT NULL,
		trace_id        TEXT        NOT NULL DEFAULT '',
		span_id         TEXT        NOT NULL DEFAULT '',
		actor_id        TEXT        NOT NULL DEFAULT '',
		auth_type       TEXT        NOT NULL DEFAULT '',
		key_id          TEXT        NOT NULL DEFAULT '',
		role            TEXT        NOT NULL DEFAULT '',
		method          TEXT        NOT NULL DEFAULT '',
		path            TEXT        NOT NULL DEFAULT '',
		model           TEXT        NOT NULL DEFAULT '',
		mcp_method      TEXT        NOT NULL DEFAULT '',
		mcp_tool        TEXT        NOT NULL DEFAULT '',
		policy_id       TEXT        NOT NULL DEFAULT '',
		outcome         TEXT        NOT NULL,
		reason          TEXT        NOT NULL DEFAULT '',
		http_status     INTEGER     NOT NULL DEFAULT 0,
		latency_ms      INTEGER     NOT NULL DEFAULT 0,
		input_tokens    BIGINT      NOT NULL DEFAULT 0,
		output_tokens   BIGINT      NOT NULL DEFAULT 0,
		cached_tokens   BIGINT      NOT NULL DEFAULT 0,
		cache_write_tokens BIGINT   NOT NULL DEFAULT 0,
		usd_micros      BIGINT      NOT NULL DEFAULT 0,
		pricing_status   TEXT        NOT NULL DEFAULT 'na',
		capture_dataset  TEXT        NOT NULL DEFAULT '',
		gateway_token_id TEXT        NOT NULL DEFAULT '',
		expires_at       TIMESTAMPTZ NOT NULL,
		PRIMARY KEY (enterprise_id, event_id)
	)`,

	`ALTER TABLE gateway_events ADD COLUMN IF NOT EXISTS gateway_token_id TEXT NOT NULL DEFAULT ''`,
	`ALTER TABLE gateway_events ADD COLUMN IF NOT EXISTS cache_write_tokens BIGINT NOT NULL DEFAULT 0`,

	`CREATE INDEX IF NOT EXISTS idx_gateway_events_order
		ON gateway_events (enterprise_id, occurred_at DESC, event_id DESC)`,

	`CREATE UNIQUE INDEX IF NOT EXISTS idx_gateway_events_trace_span
		ON gateway_events (enterprise_id, trace_id, span_id)
		WHERE trace_id <> '' AND span_id <> ''`,

	`CREATE INDEX IF NOT EXISTS idx_gateway_events_expires_at
		ON gateway_events (expires_at)`,

	`CREATE TABLE IF NOT EXISTS gateway_prices (
		enterprise_id            TEXT        NOT NULL,
		pattern                  TEXT        NOT NULL,
		input_micros             BIGINT      NOT NULL,
		output_micros            BIGINT      NOT NULL,
		cached_input_micros      BIGINT      NOT NULL DEFAULT 0,
		cache_write_input_micros BIGINT      NOT NULL DEFAULT 0,
		long_above_input_tokens  BIGINT      NOT NULL DEFAULT 0,
		long_input_micros        BIGINT      NOT NULL DEFAULT 0,
		long_output_micros       BIGINT      NOT NULL DEFAULT 0,
		long_cached_input_micros BIGINT      NOT NULL DEFAULT 0,
		long_cache_write_input_micros BIGINT NOT NULL DEFAULT 0,
		updated_by               TEXT        NOT NULL DEFAULT '',
		created_at               TIMESTAMPTZ NOT NULL DEFAULT now(),
		updated_at               TIMESTAMPTZ NOT NULL DEFAULT now(),
		PRIMARY KEY (enterprise_id, pattern)
	)`,

	`ALTER TABLE gateway_prices ADD COLUMN IF NOT EXISTS cache_write_input_micros BIGINT NOT NULL DEFAULT 0`,
	`ALTER TABLE gateway_prices ADD COLUMN IF NOT EXISTS long_cache_write_input_micros BIGINT NOT NULL DEFAULT 0`,

	`CREATE TABLE IF NOT EXISTS gateway_price_changes (
		enterprise_id TEXT        NOT NULL,
		changed_at    TIMESTAMPTZ NOT NULL,
		change_id     TEXT        NOT NULL,
		pattern       TEXT        NOT NULL,
		before_terms  TEXT,
		after_terms   TEXT,
		changed_by    TEXT        NOT NULL DEFAULT '',
		PRIMARY KEY (enterprise_id, changed_at, change_id)
	)`,

	`CREATE TABLE IF NOT EXISTS gateway_tokens (
		enterprise_id     TEXT        NOT NULL,
		token_id          TEXT        NOT NULL,
		name              TEXT        NOT NULL,
		token_hash        TEXT        NOT NULL,
		last4             TEXT        NOT NULL DEFAULT '',
		created_by        TEXT        NOT NULL DEFAULT '',
		created_at        TIMESTAMPTZ NOT NULL DEFAULT now(),
		last_used_at      TIMESTAMPTZ,
		revoked_at        TIMESTAMPTZ,
		last_seen_version TEXT        NOT NULL DEFAULT '',
		kind              TEXT        NOT NULL DEFAULT 'gateway',
		PRIMARY KEY (enterprise_id, token_id)
	)`,

	`ALTER TABLE gateway_tokens ADD COLUMN IF NOT EXISTS last_seen_version TEXT NOT NULL DEFAULT ''`,
	`ALTER TABLE gateway_tokens ADD COLUMN IF NOT EXISTS kind TEXT NOT NULL DEFAULT 'gateway'`,

	`CREATE UNIQUE INDEX IF NOT EXISTS idx_gateway_tokens_hash
		ON gateway_tokens (token_hash)`,

	// Persistent daily-bucketed usage rollup with no TTL sweep, providing
	// lifetime totals past gateway_events retention.
	`CREATE TABLE IF NOT EXISTS gateway_usage_daily (
		enterprise_id     TEXT        NOT NULL,
		day               DATE        NOT NULL,
		model             TEXT        NOT NULL DEFAULT '',
		key_id            TEXT        NOT NULL DEFAULT '',
		total_requests    BIGINT      NOT NULL DEFAULT 0,
		allowed_requests  BIGINT      NOT NULL DEFAULT 0,
		denied_requests   BIGINT      NOT NULL DEFAULT 0,
		error_requests    BIGINT      NOT NULL DEFAULT 0,
		unpriced_requests BIGINT      NOT NULL DEFAULT 0,
		input_tokens      BIGINT      NOT NULL DEFAULT 0,
		output_tokens     BIGINT      NOT NULL DEFAULT 0,
		cached_tokens     BIGINT      NOT NULL DEFAULT 0,
		cache_write_tokens BIGINT     NOT NULL DEFAULT 0,
		total_tokens      BIGINT      NOT NULL DEFAULT 0,
		usd_micros        BIGINT      NOT NULL DEFAULT 0,
		updated_at        TIMESTAMPTZ NOT NULL DEFAULT now(),
		PRIMARY KEY (enterprise_id, day, model, key_id)
	)`,

	`ALTER TABLE gateway_usage_daily ADD COLUMN IF NOT EXISTS cache_write_tokens BIGINT NOT NULL DEFAULT 0`,

	// Persistent daily-bucketed rollup for non-API-key callers (empty key_id,
	// non-empty actor_id), with no TTL sweep.
	`CREATE TABLE IF NOT EXISTS gateway_actor_usage_daily (
		enterprise_id      TEXT        NOT NULL,
		day                DATE        NOT NULL,
		actor_id           TEXT        NOT NULL DEFAULT '',
		auth_type          TEXT        NOT NULL DEFAULT '',
		total_requests     BIGINT      NOT NULL DEFAULT 0,
		allowed_requests   BIGINT      NOT NULL DEFAULT 0,
		denied_requests    BIGINT      NOT NULL DEFAULT 0,
		error_requests     BIGINT      NOT NULL DEFAULT 0,
		unpriced_requests  BIGINT      NOT NULL DEFAULT 0,
		input_tokens       BIGINT      NOT NULL DEFAULT 0,
		output_tokens      BIGINT      NOT NULL DEFAULT 0,
		cached_tokens      BIGINT      NOT NULL DEFAULT 0,
		cache_write_tokens BIGINT      NOT NULL DEFAULT 0,
		total_tokens       BIGINT      NOT NULL DEFAULT 0,
		usd_micros         BIGINT      NOT NULL DEFAULT 0,
		updated_at         TIMESTAMPTZ NOT NULL DEFAULT now(),
		PRIMARY KEY (enterprise_id, day, actor_id, auth_type)
	)`,
}
