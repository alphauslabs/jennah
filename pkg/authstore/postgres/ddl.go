// Package postgres implements authstore.Backend over PostgreSQL 16+.
package postgres

// ControlPlaneDDL defines the core control-plane identity, RBAC, credential,
// vocabulary, formation-model, and bundle-grant tables in PostgreSQL.
// Every statement is idempotent (IF NOT EXISTS).
var ControlPlaneDDL = []string{
	`CREATE TABLE IF NOT EXISTS users (
		user_id        TEXT        NOT NULL,
		primary_email  TEXT,
		email_verified BOOLEAN     NOT NULL DEFAULT FALSE,
		display_name   TEXT,
		created_at     TIMESTAMPTZ NOT NULL DEFAULT now(),
		PRIMARY KEY (user_id)
	)`,

	`CREATE INDEX IF NOT EXISTS idx_users_lower_email
		ON users (LOWER(primary_email))
		WHERE primary_email IS NOT NULL`,

	`CREATE TABLE IF NOT EXISTS user_identities (
		provider       TEXT        NOT NULL,
		provider_uid   TEXT        NOT NULL,
		user_id        TEXT        NOT NULL,
		email          TEXT,
		email_verified BOOLEAN     NOT NULL DEFAULT FALSE,
		created_at     TIMESTAMPTZ NOT NULL DEFAULT now(),
		PRIMARY KEY (provider, provider_uid)
	)`,

	`CREATE INDEX IF NOT EXISTS idx_user_identities_by_user
		ON user_identities (user_id)`,

	`CREATE TABLE IF NOT EXISTS enterprises (
		enterprise_id                TEXT        NOT NULL,
		name                         TEXT,
		root_user_id                 TEXT        NOT NULL,
		created_at                   TIMESTAMPTZ NOT NULL DEFAULT now(),
		trial_ends_at                TIMESTAMPTZ,
		tier                         TEXT,
		tier_source                  TEXT,
		tier_ordering_token          BIGINT,
		access_tokens_invalid_before TIMESTAMPTZ,
		lexical_enabled_at           TIMESTAMPTZ,
		lexical_ready_at             TIMESTAMPTZ,
		updated_at                   TIMESTAMPTZ NOT NULL DEFAULT now(),
		deleted_at                   TIMESTAMPTZ,
		last_active_at               TIMESTAMPTZ,
		PRIMARY KEY (enterprise_id)
	)`,

	`CREATE TABLE IF NOT EXISTS memberships (
		user_id       TEXT        NOT NULL,
		enterprise_id TEXT        NOT NULL,
		role          TEXT        NOT NULL,
		created_at    TIMESTAMPTZ NOT NULL DEFAULT now(),
		updated_at    TIMESTAMPTZ NOT NULL DEFAULT now(),
		deleted_at    TIMESTAMPTZ,
		PRIMARY KEY (user_id, enterprise_id)
	)`,

	`CREATE INDEX IF NOT EXISTS idx_memberships_by_enterprise
		ON memberships (enterprise_id)`,

	// Single-root schema backstop matching Spanner's MembershipsSingleRoot index.
	`CREATE UNIQUE INDEX IF NOT EXISTS idx_memberships_single_root
		ON memberships (enterprise_id)
		WHERE role = 'root' AND deleted_at IS NULL`,

	`CREATE TABLE IF NOT EXISTS roles (
		enterprise_id     TEXT        NOT NULL,
		role_id           TEXT        NOT NULL,
		name              TEXT        NOT NULL,
		permissions       TEXT[],
		agent_selectors   TEXT[],
		dataset_selectors TEXT[],
		subject_selectors TEXT[],
		created_at        TIMESTAMPTZ NOT NULL DEFAULT now(),
		updated_at        TIMESTAMPTZ NOT NULL DEFAULT now(),
		deleted_at        TIMESTAMPTZ,
		PRIMARY KEY (enterprise_id, role_id)
	)`,

	`CREATE UNIQUE INDEX IF NOT EXISTS idx_roles_by_name
		ON roles (enterprise_id, name)`,

	`CREATE TABLE IF NOT EXISTS invitations (
		invitation_id       TEXT        NOT NULL,
		enterprise_id       TEXT        NOT NULL,
		email               TEXT        NOT NULL,
		role                TEXT        NOT NULL,
		token_hash          TEXT        NOT NULL,
		invited_by_user_id  TEXT        NOT NULL,
		status              TEXT        NOT NULL,
		created_at          TIMESTAMPTZ NOT NULL DEFAULT now(),
		expires_at          TIMESTAMPTZ NOT NULL,
		accepted_by_user_id TEXT,
		accepted_at         TIMESTAMPTZ,
		PRIMARY KEY (invitation_id)
	)`,

	`CREATE UNIQUE INDEX IF NOT EXISTS idx_invitations_by_token_hash
		ON invitations (token_hash)`,

	`CREATE INDEX IF NOT EXISTS idx_invitations_by_enterprise
		ON invitations (enterprise_id)`,

	`CREATE TABLE IF NOT EXISTS sessions (
		token_hash    TEXT        NOT NULL,
		user_id       TEXT        NOT NULL,
		enterprise_id TEXT        NOT NULL,
		created_at    TIMESTAMPTZ NOT NULL DEFAULT now(),
		expires_at    TIMESTAMPTZ NOT NULL,
		revoked_at    TIMESTAMPTZ,
		rotated_at    TIMESTAMPTZ,
		PRIMARY KEY (token_hash)
	)`,

	`ALTER TABLE sessions ADD COLUMN IF NOT EXISTS rotated_at TIMESTAMPTZ`,

	`CREATE INDEX IF NOT EXISTS idx_sessions_by_user
		ON sessions (user_id)`,

	`CREATE TABLE IF NOT EXISTS oauth_state (
		state_id   TEXT        NOT NULL,
		payload    BYTEA       NOT NULL,
		created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
		expires_at TIMESTAMPTZ NOT NULL,
		PRIMARY KEY (state_id)
	)`,

	`CREATE TABLE IF NOT EXISTS device_grants (
		device_code TEXT        NOT NULL,
		user_code   TEXT        NOT NULL,
		provider    TEXT,
		status      TEXT        NOT NULL,
		tokens      BYTEA,
		created_at  TIMESTAMPTZ NOT NULL DEFAULT now(),
		expires_at  TIMESTAMPTZ NOT NULL,
		PRIMARY KEY (device_code)
	)`,

	`CREATE INDEX IF NOT EXISTS idx_device_grants_by_user_code
		ON device_grants (user_code)`,

	`CREATE TABLE IF NOT EXISTS api_keys (
		key_id             TEXT        NOT NULL,
		key_hash           TEXT        NOT NULL,
		enterprise_id      TEXT        NOT NULL,
		created_by_user_id TEXT        NOT NULL,
		label              TEXT,
		last4              TEXT,
		scopes             TEXT[],
		agent_selectors    TEXT[],
		dataset_selectors  TEXT[],
		subject_selectors  TEXT[],
		created_at         TIMESTAMPTZ NOT NULL DEFAULT now(),
		last_used_at       TIMESTAMPTZ,
		expires_at         TIMESTAMPTZ,
		revoked_at         TIMESTAMPTZ,
		updated_at         TIMESTAMPTZ NOT NULL DEFAULT now(),
		deleted_at         TIMESTAMPTZ,
		PRIMARY KEY (key_id)
	)`,

	`CREATE UNIQUE INDEX IF NOT EXISTS idx_api_keys_by_hash
		ON api_keys (key_hash)`,

	`CREATE INDEX IF NOT EXISTS idx_api_keys_by_enterprise
		ON api_keys (enterprise_id)`,

	`CREATE TABLE IF NOT EXISTS memory_vocabularies (
		enterprise_id TEXT        NOT NULL,
		scope_id      TEXT        NOT NULL,
		vocabulary    JSONB       NOT NULL,
		created_at    TIMESTAMPTZ NOT NULL DEFAULT now(),
		updated_at    TIMESTAMPTZ NOT NULL DEFAULT now(),
		PRIMARY KEY (enterprise_id, scope_id)
	)`,

	`CREATE TABLE IF NOT EXISTS formation_model_setup (
		enterprise_id         TEXT        NOT NULL,
		provider              TEXT        NOT NULL,
		external_id           TEXT,
		service_account_email TEXT,
		created_at            TIMESTAMPTZ NOT NULL DEFAULT now(),
		PRIMARY KEY (enterprise_id, provider)
	)`,

	`CREATE TABLE IF NOT EXISTS formation_models (
		enterprise_id            TEXT        NOT NULL,
		provider                 TEXT        NOT NULL,
		external_id              TEXT,
		service_account_email    TEXT,
		role_arn                 TEXT,
		aws_region               TEXT,
		vertex_project           TEXT,
		vertex_location          TEXT,
		model                    TEXT        NOT NULL,
		thinking_level           TEXT,
		max_output_tokens        BIGINT,
		version                  BIGINT      NOT NULL,
		updated_at               TIMESTAMPTZ NOT NULL DEFAULT now(),
		updated_by               TEXT        NOT NULL,
		anthropic_secret_version TEXT,
		anthropic_key_hint       TEXT,
		inference_geo            TEXT,
		openai_base_url          TEXT,
		openai_key_ciphertext    BYTEA,
		openai_key_hint          TEXT,
		PRIMARY KEY (enterprise_id)
	)`,

	// gateway_plan_ended_at: see GatewayPlanEndedAt in the Spanner DDL.
	`ALTER TABLE enterprises ADD COLUMN IF NOT EXISTS gateway_plan_ended_at TIMESTAMPTZ`,

	`ALTER TABLE formation_models ADD COLUMN IF NOT EXISTS openai_base_url TEXT`,
	`ALTER TABLE formation_models ADD COLUMN IF NOT EXISTS openai_key_ciphertext BYTEA`,
	`ALTER TABLE formation_models ADD COLUMN IF NOT EXISTS openai_key_hint TEXT`,

	`CREATE TABLE IF NOT EXISTS formation_model_changes (
		enterprise_id      TEXT        NOT NULL,
		changed_at         TIMESTAMPTZ NOT NULL DEFAULT now(),
		user_id            TEXT        NOT NULL,
		action             TEXT        NOT NULL,
		version            BIGINT      NOT NULL,
		provider           TEXT,
		role_arn           TEXT,
		aws_region         TEXT,
		vertex_project     TEXT,
		vertex_location    TEXT,
		model              TEXT,
		thinking_level     TEXT,
		max_output_tokens  BIGINT,
		anthropic_key_hint TEXT,
		inference_geo      TEXT,
		openai_base_url    TEXT,
		openai_key_hint    TEXT,
		PRIMARY KEY (enterprise_id, changed_at, version)
	)`,

	`ALTER TABLE formation_model_changes ADD COLUMN IF NOT EXISTS openai_base_url TEXT`,
	`ALTER TABLE formation_model_changes ADD COLUMN IF NOT EXISTS openai_key_hint TEXT`,

	`CREATE TABLE IF NOT EXISTS bundle_grants (
		enterprise_id TEXT        NOT NULL,
		grant_id      TEXT        NOT NULL,
		grant_name    TEXT        NOT NULL,
		source        TEXT        NOT NULL,
		contract_ref  TEXT        NOT NULL,
		starts_at     TIMESTAMPTZ NOT NULL,
		ends_at       TIMESTAMPTZ NOT NULL,
		tier_set      TEXT,
		granted_by    TEXT        NOT NULL,
		reason        TEXT        NOT NULL,
		revoked_at    TIMESTAMPTZ,
		revoked_by    TEXT,
		revoke_reason TEXT,
		alerted_steps TEXT[]      NOT NULL DEFAULT '{}',
		created_at    TIMESTAMPTZ NOT NULL DEFAULT now(),
		PRIMARY KEY (enterprise_id, grant_id)
	)`,
}
