// Package postgres implements approvals.Backend over PostgreSQL 16+.
package postgres

// ControlPlaneDDL defines the approvals control-plane schema in PostgreSQL.
// Every statement is idempotent (IF NOT EXISTS) so migrations can be re-run
// safely ahead of binary rollouts.
var ControlPlaneDDL = []string{
	`CREATE TABLE IF NOT EXISTS approvals (
		enterprise_id                 TEXT        NOT NULL,
		approval_id                   TEXT        NOT NULL,
		agent_id                      TEXT,
		request_key                   TEXT        NOT NULL,
		content_digest                TEXT        NOT NULL,
		title                         TEXT        NOT NULL,
		summary                       TEXT,
		payload_json                  TEXT,
		quorum                        TEXT        NOT NULL,
		required_approvals            BIGINT      NOT NULL,
		approvals_recorded            BIGINT      NOT NULL DEFAULT 0,
		require_distinct_approver     BOOLEAN     NOT NULL DEFAULT FALSE,
		require_authenticated_decider BOOLEAN     NOT NULL DEFAULT FALSE,
		record_to_memory              BOOLEAN     NOT NULL DEFAULT FALSE,
		status                        TEXT        NOT NULL,
		decided_at                    TIMESTAMPTZ,
		created_by_user_id            TEXT,
		created_by_key_id             TEXT,
		created_at                    TIMESTAMPTZ NOT NULL DEFAULT now(),
		expires_at                    TIMESTAMPTZ NOT NULL,
		on_expire                     TEXT        NOT NULL,
		expiry_sweep_at               TIMESTAMPTZ,
		notify_run_id                 TEXT,
		notify_signal_name            TEXT,
		kind                          TEXT,
		question_json                 TEXT,
		PRIMARY KEY (enterprise_id, approval_id)
	)`,

	// NULLS NOT DISTINCT (PostgreSQL 15+) matches Spanner's UNIQUE index behavior
	// so two agent-less approvals (agent_id IS NULL) with the same request_key
	// collide on idempotency rather than creating duplicate approvals.
	`CREATE UNIQUE INDEX IF NOT EXISTS idx_approvals_by_request_key
		ON approvals (enterprise_id, agent_id, request_key) NULLS NOT DISTINCT`,

	`CREATE INDEX IF NOT EXISTS idx_approvals_by_enterprise_status
		ON approvals (enterprise_id, status, created_at DESC)`,

	`CREATE INDEX IF NOT EXISTS idx_approvals_by_enterprise_decided
		ON approvals (enterprise_id, decided_at, approval_id)
		WHERE decided_at IS NOT NULL`,

	`CREATE INDEX IF NOT EXISTS idx_approvals_pending_expiry
		ON approvals (expiry_sweep_at)
		WHERE expiry_sweep_at IS NOT NULL`,

	// Approvals the gateway created for a held call (see the Spanner schema).
	`ALTER TABLE approvals ADD COLUMN IF NOT EXISTS gateway_action_digest TEXT`,
	`ALTER TABLE approvals ADD COLUMN IF NOT EXISTS gateway_used_at TIMESTAMPTZ`,
	`CREATE INDEX IF NOT EXISTS idx_approvals_by_gateway_action
		ON approvals (enterprise_id, gateway_action_digest, created_at DESC)
		WHERE gateway_action_digest IS NOT NULL`,

	`CREATE TABLE IF NOT EXISTS approval_approvers (
		enterprise_id       TEXT        NOT NULL,
		approval_id         TEXT        NOT NULL,
		approver_id         TEXT        NOT NULL,
		email               TEXT        NOT NULL,
		user_id             TEXT,
		is_external         BOOLEAN     NOT NULL DEFAULT FALSE,
		channel             TEXT        NOT NULL,
		token_spent_at      TIMESTAMPTZ,
		delivery_state      TEXT        NOT NULL,
		delivery_attempts   BIGINT      NOT NULL DEFAULT 0,
		last_delivery_error TEXT,
		last_attempt_at     TIMESTAMPTZ,
		deliver_after       TIMESTAMPTZ,
		created_at          TIMESTAMPTZ NOT NULL DEFAULT now(),
		PRIMARY KEY (enterprise_id, approval_id, approver_id),
		FOREIGN KEY (enterprise_id, approval_id)
			REFERENCES approvals (enterprise_id, approval_id)
			ON DELETE CASCADE
	)`,

	`CREATE INDEX IF NOT EXISTS idx_approvers_pending_delivery
		ON approval_approvers (deliver_after)
		WHERE deliver_after IS NOT NULL`,

	`CREATE INDEX IF NOT EXISTS idx_approvers_by_user
		ON approval_approvers (user_id, delivery_state)
		WHERE user_id IS NOT NULL`,

	`CREATE TABLE IF NOT EXISTS approval_decisions (
		enterprise_id TEXT        NOT NULL,
		approval_id   TEXT        NOT NULL,
		decision_id   TEXT        NOT NULL,
		approver_id   TEXT        NOT NULL,
		decision      TEXT        NOT NULL,
		comment       TEXT,
		decided_at    TIMESTAMPTZ NOT NULL DEFAULT now(),
		actor_user_id TEXT,
		via_token     BOOLEAN     NOT NULL DEFAULT FALSE,
		source_ip     TEXT,
		user_agent    TEXT,
		seen_digest   TEXT,
		answer_json   TEXT,
		PRIMARY KEY (enterprise_id, approval_id, decision_id),
		FOREIGN KEY (enterprise_id, approval_id)
			REFERENCES approvals (enterprise_id, approval_id)
			ON DELETE CASCADE
	)`,

	`CREATE INDEX IF NOT EXISTS idx_approval_decisions_order
		ON approval_decisions (enterprise_id, approval_id, decided_at, decision_id)`,

	`CREATE TABLE IF NOT EXISTS approval_tokens (
		token_hash    TEXT        NOT NULL,
		enterprise_id TEXT        NOT NULL,
		approval_id   TEXT        NOT NULL,
		approver_id   TEXT        NOT NULL,
		expires_at    TIMESTAMPTZ NOT NULL,
		created_at    TIMESTAMPTZ NOT NULL DEFAULT now(),
		PRIMARY KEY (token_hash)
	)`,

	`CREATE INDEX IF NOT EXISTS idx_approval_tokens_by_enterprise
		ON approval_tokens (enterprise_id, created_at DESC)`,

	`CREATE TABLE IF NOT EXISTS approver_allowlist (
		enterprise_id    TEXT        NOT NULL,
		entry_id         TEXT        NOT NULL,
		kind             TEXT        NOT NULL,
		value            TEXT        NOT NULL,
		added_by_user_id TEXT        NOT NULL,
		created_at       TIMESTAMPTZ NOT NULL DEFAULT now(),
		PRIMARY KEY (enterprise_id, entry_id)
	)`,

	`CREATE UNIQUE INDEX IF NOT EXISTS idx_approver_allowlist_by_value
		ON approver_allowlist (enterprise_id, kind, value)`,

	`CREATE TABLE IF NOT EXISTS approval_sends (
		enterprise_id TEXT        NOT NULL,
		sent_at       TIMESTAMPTZ NOT NULL DEFAULT now(),
		approval_id   TEXT        NOT NULL,
		approver_id   TEXT        NOT NULL,
		attempt       BIGINT      NOT NULL,
		PRIMARY KEY (enterprise_id, sent_at, approval_id, approver_id, attempt)
	)`,

	`CREATE INDEX IF NOT EXISTS idx_approval_sends_sent_at
		ON approval_sends (sent_at)`,
}
