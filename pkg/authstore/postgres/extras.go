package postgres

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/alphauslabs/jennah/pkg/authstore"
	"github.com/alphauslabs/jennah/pkg/entitlements"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// --- Tier provenance ---------------------------------------------------------

// SetTier updates an enterprise's tier with provenance and ordering checks,
// stamping access_tokens_invalid_before in the same transaction.
func (s *Store) SetTier(ctx context.Context, enterpriseID string, in authstore.TierChange) (authstore.TierChangeResult, error) {
	if _, known := entitlements.For(in.Tier); !known {
		return authstore.TierChangeResult{}, fmt.Errorf("%w: %q", authstore.ErrTierUnknown, in.Tier)
	}
	now := time.Now().UTC()

	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return authstore.TierChangeResult{}, err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	var (
		curTier, curSource sql.NullString
		curToken           sql.NullInt64
		deletedAt          sql.NullTime
		trialEndsAt        sql.NullTime
	)
	err = tx.QueryRow(ctx,
		`SELECT tier, tier_source, tier_ordering_token, deleted_at, trial_ends_at
		 FROM enterprises WHERE enterprise_id = $1 FOR UPDATE`,
		enterpriseID,
	).Scan(&curTier, &curSource, &curToken, &deletedAt, &trialEndsAt)
	if errors.Is(err, pgx.ErrNoRows) || (err == nil && deletedAt.Valid) {
		return authstore.TierChangeResult{}, authstore.ErrEnterpriseNotFound
	}
	if err != nil {
		return authstore.TierChangeResult{}, err
	}

	out := authstore.TierChangeResult{
		PreviousTier:   authstore.TierOrTrial(strVal(curTier)),
		PreviousSource: strVal(curSource),
		Tier:           in.Tier,
		Source:         in.Source,
	}

	owner := strVal(curSource)
	switch {
	case owner == in.Source:
	case owner == authstore.SourcePlatform:
		out.OwnershipAcquired = true
	case in.TakeOwnership:
		out.OwnershipAcquired = true
	default:
		return authstore.TierChangeResult{}, authstore.ErrTierNotOwned
	}

	if curToken.Valid && in.OrderingToken <= curToken.Int64 {
		return authstore.TierChangeResult{}, authstore.ErrTierStaleToken
	}

	// gateway_plan_ended_at follows authstore.GatewayPlanChangeFor: set on losing
	// the gateway, cleared on holding it, otherwise kept.
	if _, err := tx.Exec(ctx,
		`UPDATE enterprises
		 SET tier = $2, tier_source = $3, tier_ordering_token = $4,
		     access_tokens_invalid_before = $5, updated_at = now(),
		     gateway_plan_ended_at = CASE $6::int
		         WHEN 1 THEN $5
		         WHEN 2 THEN NULL
		         ELSE gateway_plan_ended_at END
		 WHERE enterprise_id = $1`,
		enterpriseID, string(in.Tier), nullStr(in.Source), in.OrderingToken, now,
		int(authstore.GatewayPlanChangeFor(out.PreviousTier, in.Tier, trialEndsAt.Time)),
	); err != nil {
		return authstore.TierChangeResult{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return authstore.TierChangeResult{}, err
	}
	s.invalidBefore.Store(enterpriseID, now)
	out.AccessTokensInvalidBefore = now
	return out, nil
}

// TransitionTimeBounded atomically moves an unowned lapsed trial from `from` to `to`.
func (s *Store) TransitionTimeBounded(ctx context.Context, enterpriseID string, from, to entitlements.Tier) (bool, error) {
	if _, known := entitlements.For(to); !known {
		return false, fmt.Errorf("%w: %q", authstore.ErrTierUnknown, to)
	}
	now := time.Now().UTC()

	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return false, err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	var (
		tier, source        sql.NullString
		tok                 sql.NullInt64
		deadline, deletedAt sql.NullTime
	)
	err = tx.QueryRow(ctx,
		`SELECT tier, tier_source, tier_ordering_token, trial_ends_at, deleted_at
		 FROM enterprises WHERE enterprise_id = $1 FOR UPDATE`,
		enterpriseID,
	).Scan(&tier, &source, &tok, &deadline, &deletedAt)
	if errors.Is(err, pgx.ErrNoRows) || (err == nil && deletedAt.Valid) {
		return false, authstore.ErrEnterpriseNotFound
	}
	if err != nil {
		return false, err
	}
	if authstore.TierOrTrial(strVal(tier)) != from || strVal(source) != authstore.SourcePlatform ||
		!deadline.Valid || now.Before(deadline.Time) {
		return false, nil
	}
	next := deadline.Time.UnixNano()
	if tok.Valid && next <= tok.Int64 {
		return false, nil
	}
	if _, err := tx.Exec(ctx,
		`UPDATE enterprises
		 SET tier = $2, tier_source = NULL, tier_ordering_token = $3,
		     access_tokens_invalid_before = $4, updated_at = now()
		 WHERE enterprise_id = $1`,
		enterpriseID, string(to), next, now,
	); err != nil {
		return false, err
	}
	if err := tx.Commit(ctx); err != nil {
		return false, err
	}
	s.invalidBefore.Store(enterpriseID, now)
	return true, nil
}

// LapsedUnownedTrials lists unowned trial enterprises whose trial deadline has passed.
func (s *Store) LapsedUnownedTrials(ctx context.Context, now time.Time, limit int) ([]string, error) {
	rows, err := s.pool.Query(ctx,
		`SELECT enterprise_id FROM enterprises
		 WHERE tier = $1 AND tier_source IS NULL AND trial_ends_at <= $2 AND deleted_at IS NULL
		 LIMIT $3`,
		string(entitlements.TierTrial), now.UTC(), int64(limit),
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}

// TierOwnershipFor returns the enterprise's tier provenance record.
func (s *Store) TierOwnershipFor(ctx context.Context, enterpriseID string) (authstore.TierOwnership, error) {
	var (
		tier, source sql.NullString
		tok          sql.NullInt64
		deletedAt    sql.NullTime
	)
	err := s.pool.QueryRow(ctx,
		`SELECT tier, tier_source, tier_ordering_token, deleted_at
		 FROM enterprises WHERE enterprise_id = $1`,
		enterpriseID,
	).Scan(&tier, &source, &tok, &deletedAt)
	if errors.Is(err, pgx.ErrNoRows) || (err == nil && deletedAt.Valid) {
		return authstore.TierOwnership{}, authstore.ErrEnterpriseNotFound
	}
	if err != nil {
		return authstore.TierOwnership{}, err
	}
	return authstore.TierOwnership{
		Tier:          authstore.TierOrTrial(strVal(tier)),
		Source:        strVal(source),
		OrderingToken: tok.Int64,
	}, nil
}

// CancelSubscription moves the enterprise to TierCancelled through SetTier.
func (s *Store) CancelSubscription(ctx context.Context, enterpriseID, source string, orderingToken int64) (authstore.TierChangeResult, error) {
	return s.SetTier(ctx, enterpriseID, authstore.TierChange{
		Tier:          entitlements.TierCancelled,
		Source:        source,
		OrderingToken: orderingToken,
	})
}

// AccessTokenSuperseded reports whether an access token issued at issuedAt was
// superseded by a local tier change. Fails open (false) when unknown.
func (s *Store) AccessTokenSuperseded(enterpriseID string, issuedAt time.Time) bool {
	if issuedAt.IsZero() {
		return false
	}
	v, ok := s.invalidBefore.Load(enterpriseID)
	if !ok {
		return false
	}
	return issuedAt.Before(v.(time.Time))
}

// --- Lexical flags -----------------------------------------------------------

// SetLexicalEnabled enables or disables lexical indexing on enterpriseID.
func (s *Store) SetLexicalEnabled(ctx context.Context, enterpriseID string, enabled bool) (time.Time, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return time.Time{}, err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	var existing, deletedAt sql.NullTime
	err = tx.QueryRow(ctx,
		`SELECT lexical_enabled_at, deleted_at FROM enterprises WHERE enterprise_id = $1 FOR UPDATE`,
		enterpriseID,
	).Scan(&existing, &deletedAt)
	if errors.Is(err, pgx.ErrNoRows) || (err == nil && deletedAt.Valid) {
		return time.Time{}, authstore.ErrEnterpriseNotFound
	}
	if err != nil {
		return time.Time{}, err
	}

	var stored time.Time
	if enabled {
		if existing.Valid {
			stored = existing.Time
		} else {
			stored = time.Now().UTC().Truncate(time.Microsecond)
		}
		if _, err := tx.Exec(ctx,
			`UPDATE enterprises SET lexical_enabled_at = $2, updated_at = now() WHERE enterprise_id = $1`,
			enterpriseID, stored,
		); err != nil {
			return time.Time{}, err
		}
	} else {
		if _, err := tx.Exec(ctx,
			`UPDATE enterprises SET lexical_enabled_at = NULL, lexical_ready_at = NULL, updated_at = now() WHERE enterprise_id = $1`,
			enterpriseID,
		); err != nil {
			return time.Time{}, err
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return time.Time{}, err
	}
	return stored, nil
}

// SetLexicalReady marks or clears lexical read readiness on enterpriseID.
func (s *Store) SetLexicalReady(ctx context.Context, enterpriseID string, ready bool) (time.Time, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return time.Time{}, err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	var enabledAt, existing, deletedAt sql.NullTime
	err = tx.QueryRow(ctx,
		`SELECT lexical_enabled_at, lexical_ready_at, deleted_at FROM enterprises WHERE enterprise_id = $1 FOR UPDATE`,
		enterpriseID,
	).Scan(&enabledAt, &existing, &deletedAt)
	if errors.Is(err, pgx.ErrNoRows) || (err == nil && deletedAt.Valid) {
		return time.Time{}, authstore.ErrEnterpriseNotFound
	}
	if err != nil {
		return time.Time{}, err
	}
	if ready && !enabledAt.Valid {
		return time.Time{}, authstore.ErrLexicalNotEnabled
	}

	var stored time.Time
	var param any
	if ready {
		if existing.Valid {
			stored = existing.Time
		} else {
			stored = time.Now().UTC().Truncate(time.Microsecond)
		}
		param = stored
	}
	if _, err := tx.Exec(ctx,
		`UPDATE enterprises SET lexical_ready_at = $2, updated_at = now() WHERE enterprise_id = $1`,
		enterpriseID, param,
	); err != nil {
		return time.Time{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return time.Time{}, err
	}
	return stored, nil
}

// LexicalEnabledAt reads the lexical enabled and ready instants for enterpriseID.
func (s *Store) LexicalEnabledAt(ctx context.Context, enterpriseID string) (time.Time, time.Time, error) {
	var enabledAt, readyAt, deletedAt sql.NullTime
	err := s.pool.QueryRow(ctx,
		`SELECT lexical_enabled_at, lexical_ready_at, deleted_at FROM enterprises WHERE enterprise_id = $1`,
		enterpriseID,
	).Scan(&enabledAt, &readyAt, &deletedAt)
	if errors.Is(err, pgx.ErrNoRows) || (err == nil && deletedAt.Valid) {
		return time.Time{}, time.Time{}, authstore.ErrEnterpriseNotFound
	}
	if err != nil {
		return time.Time{}, time.Time{}, err
	}
	return timeVal(enabledAt), timeVal(readyAt), nil
}

// --- Memory vocabularies -----------------------------------------------------

// DeclareVocabulary validates and replaces the vocabulary document at (entID, scopeID).
func (s *Store) DeclareVocabulary(ctx context.Context, entID, scopeID string, v authstore.Vocabulary) error {
	if err := authstore.ValidateVocabulary(v); err != nil {
		return err
	}
	if v.EntityClasses == nil {
		v.EntityClasses = []authstore.EntityClass{}
	}
	if v.RelationTypes == nil {
		v.RelationTypes = []authstore.RelationType{}
	}
	blob, err := json.Marshal(v)
	if err != nil {
		return err
	}
	_, err = s.pool.Exec(ctx,
		`INSERT INTO memory_vocabularies (enterprise_id, scope_id, vocabulary, created_at, updated_at)
		 VALUES ($1, $2, $3::jsonb, now(), now())
		 ON CONFLICT (enterprise_id, scope_id)
		 DO UPDATE SET vocabulary = EXCLUDED.vocabulary, updated_at = now()`,
		entID, scopeID, string(blob),
	)
	return err
}

// RemoveVocabulary deletes any declared vocabulary at (entID, scopeID) idempotently.
func (s *Store) RemoveVocabulary(ctx context.Context, entID, scopeID string) error {
	_, err := s.pool.Exec(ctx,
		`DELETE FROM memory_vocabularies WHERE enterprise_id = $1 AND scope_id = $2`,
		entID, scopeID,
	)
	return err
}

// GetVocabulary reads the declared vocabulary at (entID, scopeID) without fallback.
func (s *Store) GetVocabulary(ctx context.Context, entID, scopeID string) (authstore.Vocabulary, error) {
	var raw []byte
	err := s.pool.QueryRow(ctx,
		`SELECT vocabulary FROM memory_vocabularies WHERE enterprise_id = $1 AND scope_id = $2`,
		entID, scopeID,
	).Scan(&raw)
	if errors.Is(err, pgx.ErrNoRows) {
		return authstore.Vocabulary{}, authstore.ErrVocabularyNotFound
	}
	if err != nil {
		return authstore.Vocabulary{}, err
	}
	if len(raw) == 0 {
		return authstore.Vocabulary{}, nil
	}
	var v authstore.Vocabulary
	if err := json.Unmarshal(raw, &v); err != nil {
		return authstore.Vocabulary{}, fmt.Errorf("authstore/postgres: decode vocabulary: %w", err)
	}
	return v, nil
}

// ResolveVocabulary resolves the effective vocabulary for scopeID with enterprise fallback.
func (s *Store) ResolveVocabulary(ctx context.Context, entID, scopeID string) (authstore.Vocabulary, bool, error) {
	if scopeID != authstore.EnterpriseScopeID {
		v, err := s.GetVocabulary(ctx, entID, scopeID)
		switch {
		case err == nil:
			if v.IsEmpty() {
				return authstore.Vocabulary{}, false, nil
			}
			return v, true, nil
		case errors.Is(err, authstore.ErrVocabularyNotFound):
		default:
			return authstore.Vocabulary{}, false, err
		}
	}
	v, err := s.GetVocabulary(ctx, entID, authstore.EnterpriseScopeID)
	switch {
	case err == nil:
		if v.IsEmpty() {
			return authstore.Vocabulary{}, false, nil
		}
		return v, true, nil
	case errors.Is(err, authstore.ErrVocabularyNotFound):
		return authstore.Vocabulary{}, false, nil
	default:
		return authstore.Vocabulary{}, false, err
	}
}

// --- BYO formation models ----------------------------------------------------

// PrepareFormationModel idempotently issues setup credentials for (entID, provider).
func (s *Store) PrepareFormationModel(ctx context.Context, entID, provider string, serviceAccount func(context.Context) (string, error)) (authstore.FormationModelSetup, error) {
	if got, ok, err := s.FormationModelSetup(ctx, entID, provider); err != nil || ok {
		return got, err
	}
	var email, extID string
	switch provider {
	case authstore.FormationProviderBedrock:
		var err error
		if extID, err = authstore.NewExternalID(); err != nil {
			return authstore.FormationModelSetup{}, err
		}
	case authstore.FormationProviderVertex:
		var err error
		if email, err = serviceAccount(ctx); err != nil {
			return authstore.FormationModelSetup{}, err
		}
	default:
		return authstore.FormationModelSetup{}, fmt.Errorf("authstore: unknown formation provider %q", provider)
	}

	var (
		out      authstore.FormationModelSetup
		ext, eml sql.NullString
	)
	err := s.pool.QueryRow(ctx,
		`INSERT INTO formation_model_setup (enterprise_id, provider, external_id, service_account_email, created_at)
		 VALUES ($1, $2, $3, $4, now())
		 ON CONFLICT (enterprise_id, provider) DO NOTHING
		 RETURNING enterprise_id, provider, external_id, service_account_email, created_at`,
		entID, provider, nullStr(extID), nullStr(email),
	).Scan(&out.EnterpriseID, &out.Provider, &ext, &eml, &out.CreatedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		got, _, rerr := s.FormationModelSetup(ctx, entID, provider)
		return got, rerr
	}
	if err != nil {
		return authstore.FormationModelSetup{}, err
	}
	out.ExternalID, out.ServiceAccountEmail = strVal(ext), strVal(eml)
	return out, nil
}

// FormationModelSetup reads the setup values issued for (entID, provider).
func (s *Store) FormationModelSetup(ctx context.Context, entID, provider string) (authstore.FormationModelSetup, bool, error) {
	var (
		out      authstore.FormationModelSetup
		ext, eml sql.NullString
	)
	err := s.pool.QueryRow(ctx,
		`SELECT enterprise_id, provider, external_id, service_account_email, created_at
		 FROM formation_model_setup
		 WHERE enterprise_id = $1 AND provider = $2`,
		entID, provider,
	).Scan(&out.EnterpriseID, &out.Provider, &ext, &eml, &out.CreatedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return authstore.FormationModelSetup{}, false, nil
	}
	if err != nil {
		return authstore.FormationModelSetup{}, false, err
	}
	out.ExternalID, out.ServiceAccountEmail = strVal(ext), strVal(eml)
	return out, true, nil
}

// FormationModel reads an enterprise's active BYO formation model.
func (s *Store) FormationModel(ctx context.Context, entID string) (authstore.FormationModel, bool, error) {
	m, err := scanFormationModel(s.pool.QueryRow(ctx,
		`SELECT enterprise_id, provider, external_id, service_account_email, role_arn, aws_region,
		        vertex_project, vertex_location, model, thinking_level, max_output_tokens,
		        version, updated_at, updated_by, anthropic_secret_version, anthropic_key_hint, inference_geo,
		        openai_base_url, openai_key_ciphertext, openai_key_hint
		 FROM formation_models WHERE enterprise_id = $1`,
		entID,
	))
	if errors.Is(err, pgx.ErrNoRows) {
		return authstore.FormationModel{}, false, nil
	}
	if err != nil {
		return authstore.FormationModel{}, false, err
	}
	return m, true, nil
}

// SetFormationModel replaces an enterprise's BYO model and writes an audit row atomically.
func (s *Store) SetFormationModel(ctx context.Context, m authstore.FormationModel, actorUserID string) (authstore.FormationModel, error) {
	if m.Provider == authstore.FormationProviderAnthropic && m.AnthropicSecretVersion == "" {
		return authstore.FormationModel{}, fmt.Errorf("set formation model ent=%s: an anthropic model needs its key's secret version", m.EnterpriseID)
	}
	if m.Provider == authstore.FormationProviderOpenAICompatible && m.OpenAIBaseURL == "" {
		return authstore.FormationModel{}, fmt.Errorf("set formation model ent=%s: an openai_compat model needs its base URL", m.EnterpriseID)
	}
	if m.Provider != authstore.FormationProviderAnthropic {
		m.AnthropicSecretVersion, m.AnthropicKeyHint, m.InferenceGeo = "", "", ""
	}
	if m.Provider != authstore.FormationProviderOpenAICompatible {
		m.OpenAIBaseURL, m.OpenAIKeyCiphertext, m.OpenAIKeyHint = "", nil, ""
	}

	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return authstore.FormationModel{}, err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	m.ExternalID, m.ServiceAccountEmail = "", ""
	if authstore.NeedsFormationModelSetup(m) {
		var ext, eml sql.NullString
		err := tx.QueryRow(ctx,
			`SELECT external_id, service_account_email FROM formation_model_setup
			 WHERE enterprise_id = $1 AND provider = $2`,
			m.EnterpriseID, m.Provider,
		).Scan(&ext, &eml)
		if errors.Is(err, pgx.ErrNoRows) {
			return authstore.FormationModel{}, fmt.Errorf("set formation model ent=%s: %w", m.EnterpriseID, authstore.ErrFormationModelNotPrepared)
		}
		if err != nil {
			return authstore.FormationModel{}, err
		}
		m.ExternalID, m.ServiceAccountEmail = strVal(ext), strVal(eml)
	}

	var lastVer int64
	err = tx.QueryRow(ctx,
		`SELECT COALESCE(MAX(version), 0) FROM formation_model_changes WHERE enterprise_id = $1`,
		m.EnterpriseID,
	).Scan(&lastVer)
	if err != nil {
		return authstore.FormationModel{}, err
	}
	m.Version = lastVer + 1
	m.UpdatedBy = actorUserID

	if err := tx.QueryRow(ctx,
		`INSERT INTO formation_models (
			enterprise_id, provider, external_id, service_account_email, role_arn, aws_region,
			vertex_project, vertex_location, model, thinking_level, max_output_tokens,
			version, updated_at, updated_by, anthropic_secret_version, anthropic_key_hint, inference_geo,
			openai_base_url, openai_key_ciphertext, openai_key_hint
		) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, now(), $13, $14, $15, $16, $17, $18, $19)
		ON CONFLICT (enterprise_id) DO UPDATE SET
			provider = EXCLUDED.provider,
			external_id = EXCLUDED.external_id,
			service_account_email = EXCLUDED.service_account_email,
			role_arn = EXCLUDED.role_arn,
			aws_region = EXCLUDED.aws_region,
			vertex_project = EXCLUDED.vertex_project,
			vertex_location = EXCLUDED.vertex_location,
			model = EXCLUDED.model,
			thinking_level = EXCLUDED.thinking_level,
			max_output_tokens = EXCLUDED.max_output_tokens,
			version = EXCLUDED.version,
			updated_at = now(),
			updated_by = EXCLUDED.updated_by,
			anthropic_secret_version = EXCLUDED.anthropic_secret_version,
			anthropic_key_hint = EXCLUDED.anthropic_key_hint,
			inference_geo = EXCLUDED.inference_geo,
			openai_base_url = EXCLUDED.openai_base_url,
			openai_key_ciphertext = EXCLUDED.openai_key_ciphertext,
			openai_key_hint = EXCLUDED.openai_key_hint
		RETURNING updated_at`,
		m.EnterpriseID, m.Provider, nullStr(m.ExternalID), nullStr(m.ServiceAccountEmail),
		nullStr(m.RoleARN), nullStr(m.AWSRegion), nullStr(m.VertexProject), nullStr(m.VertexLocation),
		m.Model, nullStr(m.ThinkingLevel), nullInt(m.MaxOutputTokens), m.Version, actorUserID,
		nullStr(m.AnthropicSecretVersion), nullStr(m.AnthropicKeyHint), nullStr(m.InferenceGeo),
		nullStr(m.OpenAIBaseURL), nullBytes(m.OpenAIKeyCiphertext), nullStr(m.OpenAIKeyHint),
	).Scan(&m.UpdatedAt); err != nil {
		return authstore.FormationModel{}, err
	}

	if _, err := tx.Exec(ctx,
		`INSERT INTO formation_model_changes (
			enterprise_id, changed_at, user_id, action, version, provider, role_arn, aws_region,
			vertex_project, vertex_location, model, thinking_level, max_output_tokens,
			anthropic_key_hint, inference_geo, openai_base_url, openai_key_hint
		) VALUES ($1, clock_timestamp(), $2, 'set', $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15)`,
		m.EnterpriseID, actorUserID, m.Version, nullStr(m.Provider), nullStr(m.RoleARN),
		nullStr(m.AWSRegion), nullStr(m.VertexProject), nullStr(m.VertexLocation),
		nullStr(m.Model), nullStr(m.ThinkingLevel), nullInt(m.MaxOutputTokens),
		nullStr(m.AnthropicKeyHint), nullStr(m.InferenceGeo), nullStr(m.OpenAIBaseURL), nullStr(m.OpenAIKeyHint),
	); err != nil {
		return authstore.FormationModel{}, err
	}

	if err := tx.Commit(ctx); err != nil {
		return authstore.FormationModel{}, err
	}
	return m, nil
}

// RemoveFormationModel deletes an enterprise's active BYO model and logs the removal.
func (s *Store) RemoveFormationModel(ctx context.Context, entID, actorUserID string) (bool, error) {
	_, removed, err := s.RemoveFormationModelReturning(ctx, entID, actorUserID)
	return removed, err
}

// RemoveFormationModelReturning deletes an enterprise's BYO model, returning the removed row.
func (s *Store) RemoveFormationModelReturning(ctx context.Context, entID, actorUserID string) (authstore.FormationModel, bool, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return authstore.FormationModel{}, false, err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	m, err := scanFormationModel(tx.QueryRow(ctx,
		`SELECT enterprise_id, provider, external_id, service_account_email, role_arn, aws_region,
		        vertex_project, vertex_location, model, thinking_level, max_output_tokens,
		        version, updated_at, updated_by, anthropic_secret_version, anthropic_key_hint, inference_geo,
		        openai_base_url, openai_key_ciphertext, openai_key_hint
		 FROM formation_models WHERE enterprise_id = $1 FOR UPDATE`,
		entID,
	))
	if errors.Is(err, pgx.ErrNoRows) {
		return authstore.FormationModel{}, false, nil
	}
	if err != nil {
		return authstore.FormationModel{}, false, err
	}

	if _, err := tx.Exec(ctx, `DELETE FROM formation_models WHERE enterprise_id = $1`, entID); err != nil {
		return authstore.FormationModel{}, false, err
	}
	if _, err := tx.Exec(ctx,
		`INSERT INTO formation_model_changes (
			enterprise_id, changed_at, user_id, action, version, provider, model,
			anthropic_key_hint, inference_geo, openai_base_url, openai_key_hint
		) VALUES ($1, clock_timestamp(), $2, 'remove', $3, $4, $5, $6, $7, $8, $9)`,
		entID, actorUserID, m.Version, nullStr(m.Provider), nullStr(m.Model),
		nullStr(m.AnthropicKeyHint), nullStr(m.InferenceGeo), nullStr(m.OpenAIBaseURL), nullStr(m.OpenAIKeyHint),
	); err != nil {
		return authstore.FormationModel{}, false, err
	}
	if err := tx.Commit(ctx); err != nil {
		return authstore.FormationModel{}, false, err
	}
	return m, true, nil
}

// AnthropicFormationKeys returns active Anthropic secret versions for non-deleted enterprises.
func (s *Store) AnthropicFormationKeys(ctx context.Context) (map[string]string, error) {
	rows, err := s.pool.Query(ctx,
		`SELECT f.enterprise_id, f.anthropic_secret_version
		 FROM formation_models f
		 JOIN enterprises e ON e.enterprise_id = f.enterprise_id
		 WHERE f.provider = $1 AND e.deleted_at IS NULL`,
		authstore.FormationProviderAnthropic,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := map[string]string{}
	for rows.Next() {
		var ent string
		var ver sql.NullString
		if err := rows.Scan(&ent, &ver); err != nil {
			return nil, err
		}
		out[ent] = strVal(ver)
	}
	return out, rows.Err()
}

// FormationModelChanges returns an enterprise's formation-model audit history, newest first.
func (s *Store) FormationModelChanges(ctx context.Context, entID string, limit int) ([]authstore.FormationModelChange, error) {
	rows, err := s.pool.Query(ctx,
		`SELECT changed_at, user_id, action, version, provider, role_arn, aws_region,
		        vertex_project, vertex_location, model, thinking_level, max_output_tokens,
		        anthropic_key_hint, inference_geo, openai_base_url, openai_key_hint
		 FROM formation_model_changes
		 WHERE enterprise_id = $1
		 ORDER BY changed_at DESC, version DESC
		 LIMIT $2`,
		entID, int64(limit),
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []authstore.FormationModelChange
	for rows.Next() {
		var (
			c                                                                                             authstore.FormationModelChange
			provider, role, region, project, location, model, level, hint, geo, openaiBaseURL, openaiHint sql.NullString
			maxOut                                                                                        sql.NullInt64
		)
		if err := rows.Scan(
			&c.ChangedAt, &c.UserID, &c.Action, &c.Version,
			&provider, &role, &region, &project, &location, &model, &level, &maxOut, &hint, &geo,
			&openaiBaseURL, &openaiHint,
		); err != nil {
			return nil, err
		}
		c.Model = authstore.FormationModel{
			EnterpriseID:     entID,
			Provider:         strVal(provider),
			RoleARN:          strVal(role),
			AWSRegion:        strVal(region),
			VertexProject:    strVal(project),
			VertexLocation:   strVal(location),
			Model:            strVal(model),
			ThinkingLevel:    strVal(level),
			MaxOutputTokens:  maxOut.Int64,
			Version:          c.Version,
			AnthropicKeyHint: strVal(hint),
			InferenceGeo:     strVal(geo),
			OpenAIBaseURL:    strVal(openaiBaseURL),
			OpenAIKeyHint:    strVal(openaiHint),
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

func scanFormationModel(row pgx.Row) (authstore.FormationModel, error) {
	var (
		m                                                                                                       authstore.FormationModel
		ext, email, role, region, project, location, level, secretVersion, hint, geo, openaiBaseURL, openaiHint sql.NullString
		maxOut                                                                                                  sql.NullInt64
		openaiCiphertext                                                                                        []byte
	)
	if err := row.Scan(
		&m.EnterpriseID, &m.Provider, &ext, &email, &role, &region, &project, &location,
		&m.Model, &level, &maxOut, &m.Version, &m.UpdatedAt, &m.UpdatedBy,
		&secretVersion, &hint, &geo, &openaiBaseURL, &openaiCiphertext, &openaiHint,
	); err != nil {
		return authstore.FormationModel{}, err
	}
	m.ExternalID, m.ServiceAccountEmail = strVal(ext), strVal(email)
	m.RoleARN, m.AWSRegion = strVal(role), strVal(region)
	m.VertexProject, m.VertexLocation = strVal(project), strVal(location)
	m.ThinkingLevel, m.MaxOutputTokens = strVal(level), maxOut.Int64
	m.AnthropicSecretVersion, m.AnthropicKeyHint, m.InferenceGeo = strVal(secretVersion), strVal(hint), strVal(geo)
	m.OpenAIBaseURL, m.OpenAIKeyCiphertext, m.OpenAIKeyHint = strVal(openaiBaseURL), openaiCiphertext, strVal(openaiHint)
	return m, nil
}

func nullBytes(b []byte) any {
	if len(b) == 0 {
		return nil
	}
	return b
}

// --- Bundle grants -----------------------------------------------------------

// SetBundleGrant appends a new contract bundle grant for an existing enterprise.
func (s *Store) SetBundleGrant(ctx context.Context, in authstore.BundleGrantInput) (authstore.BundleGrant, error) {
	if err := authstore.ValidateBundleGrantInput(in); err != nil {
		return authstore.BundleGrant{}, err
	}
	id, err := uuid.NewV7()
	if err != nil {
		return authstore.BundleGrant{}, err
	}
	g := authstore.BundleGrant{
		EnterpriseID: in.EnterpriseID,
		GrantID:      id.String(),
		Grant:        in.Grant,
		Source:       in.Source,
		ContractRef:  strings.TrimSpace(in.ContractRef),
		StartsAt:     in.StartsAt.UTC(),
		EndsAt:       in.EndsAt.UTC(),
		TierSet:      in.TierSet,
		GrantedBy:    strings.TrimSpace(in.GrantedBy),
		Reason:       strings.TrimSpace(in.Reason),
		AlertedSteps: []string{},
	}

	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return authstore.BundleGrant{}, err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	var entID string
	err = tx.QueryRow(ctx, `SELECT enterprise_id FROM enterprises WHERE enterprise_id = $1`, in.EnterpriseID).Scan(&entID)
	if errors.Is(err, pgx.ErrNoRows) {
		return authstore.BundleGrant{}, authstore.ErrEnterpriseNotFound
	}
	if err != nil {
		return authstore.BundleGrant{}, err
	}

	if err := tx.QueryRow(ctx,
		`INSERT INTO bundle_grants (
			enterprise_id, grant_id, grant_name, source, contract_ref,
			starts_at, ends_at, tier_set, granted_by, reason, alerted_steps, created_at
		) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, now())
		RETURNING created_at`,
		g.EnterpriseID, g.GrantID, g.Grant, g.Source, g.ContractRef,
		g.StartsAt, g.EndsAt, nullStr(g.TierSet), g.GrantedBy, g.Reason, g.AlertedSteps,
	).Scan(&g.CreatedAt); err != nil {
		return authstore.BundleGrant{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return authstore.BundleGrant{}, err
	}
	return g, nil
}

// RevokeBundleGrant revokes a bundle grant while retaining its audit history.
func (s *Store) RevokeBundleGrant(ctx context.Context, enterpriseID, grantID, by, reason string) error {
	if strings.TrimSpace(by) == "" || strings.TrimSpace(reason) == "" {
		return errors.New("the operator and a reason are required")
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	var revokedAt sql.NullTime
	err = tx.QueryRow(ctx,
		`SELECT revoked_at FROM bundle_grants WHERE enterprise_id = $1 AND grant_id = $2 FOR UPDATE`,
		enterpriseID, grantID,
	).Scan(&revokedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return authstore.ErrGrantNotFound
	}
	if err != nil {
		return err
	}
	if revokedAt.Valid {
		return authstore.ErrGrantAlreadyRevoked
	}
	if _, err := tx.Exec(ctx,
		`UPDATE bundle_grants SET revoked_at = now(), revoked_by = $3, revoke_reason = $4
		 WHERE enterprise_id = $1 AND grant_id = $2`,
		enterpriseID, grantID, strings.TrimSpace(by), strings.TrimSpace(reason),
	); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

const bundleGrantSelect = `SELECT enterprise_id, grant_id, grant_name, source, contract_ref,
	starts_at, ends_at, tier_set, granted_by, reason, revoked_at, revoked_by, revoke_reason,
	alerted_steps, created_at FROM bundle_grants`

// ListBundleGrants returns bundle grants for enterpriseID (or all enterprises when empty).
func (s *Store) ListBundleGrants(ctx context.Context, enterpriseID string) ([]authstore.BundleGrant, error) {
	if enterpriseID != "" {
		return s.queryBundleGrants(ctx,
			bundleGrantSelect+` WHERE enterprise_id = $1 ORDER BY enterprise_id, grant_id`,
			enterpriseID,
		)
	}
	return s.queryBundleGrants(ctx, bundleGrantSelect+` ORDER BY enterprise_id, grant_id`)
}

// BundleGrantsInEffect returns active grants for enterpriseID at t.
func (s *Store) BundleGrantsInEffect(ctx context.Context, enterpriseID string, t time.Time) ([]authstore.BundleGrant, error) {
	return s.queryBundleGrants(ctx,
		bundleGrantSelect+` WHERE enterprise_id = $1 AND revoked_at IS NULL AND ends_at > $2 AND starts_at <= $2 ORDER BY grant_id`,
		enterpriseID, t.UTC(),
	)
}

// BundleGrantsEndingBy returns unrevoked grants ending on or before horizon.
func (s *Store) BundleGrantsEndingBy(ctx context.Context, horizon time.Time) ([]authstore.BundleGrant, error) {
	return s.queryBundleGrants(ctx,
		bundleGrantSelect+` WHERE revoked_at IS NULL AND ends_at <= $1 ORDER BY ends_at`,
		horizon.UTC(),
	)
}

// MarkBundleGrantAlerted idempotently appends step to alerted_steps.
func (s *Store) MarkBundleGrantAlerted(ctx context.Context, enterpriseID, grantID, step string) error {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	var steps []string
	err = tx.QueryRow(ctx,
		`SELECT alerted_steps FROM bundle_grants WHERE enterprise_id = $1 AND grant_id = $2 FOR UPDATE`,
		enterpriseID, grantID,
	).Scan(&steps)
	if errors.Is(err, pgx.ErrNoRows) {
		return authstore.ErrGrantNotFound
	}
	if err != nil {
		return err
	}
	if slices.Contains(steps, step) {
		return nil
	}
	if _, err := tx.Exec(ctx,
		`UPDATE bundle_grants SET alerted_steps = $3 WHERE enterprise_id = $1 AND grant_id = $2`,
		enterpriseID, grantID, append(steps, step),
	); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

func (s *Store) queryBundleGrants(ctx context.Context, sqlStr string, args ...any) ([]authstore.BundleGrant, error) {
	rows, err := s.pool.Query(ctx, sqlStr, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []authstore.BundleGrant
	for rows.Next() {
		var (
			g                             authstore.BundleGrant
			tier, revokedBy, revokeReason sql.NullString
			revokedAt                     sql.NullTime
		)
		if err := rows.Scan(
			&g.EnterpriseID, &g.GrantID, &g.Grant, &g.Source, &g.ContractRef,
			&g.StartsAt, &g.EndsAt, &tier, &g.GrantedBy, &g.Reason,
			&revokedAt, &revokedBy, &revokeReason, &g.AlertedSteps, &g.CreatedAt,
		); err != nil {
			return nil, err
		}
		g.TierSet = strVal(tier)
		g.RevokedBy = strVal(revokedBy)
		g.RevokeReason = strVal(revokeReason)
		g.RevokedAt = timeVal(revokedAt)
		out = append(out, g)
	}
	return out, rows.Err()
}

// GatewayGraceStart returns when enterpriseID's plan stopped including the
// gateway (see authstore.GatewayGraceStart).
func (s *Store) GatewayGraceStart(ctx context.Context, enterpriseID string) (time.Time, error) {
	var ended, trial sql.NullTime
	err := s.pool.QueryRow(ctx,
		`SELECT gateway_plan_ended_at, trial_ends_at FROM enterprises
		 WHERE enterprise_id = $1 AND deleted_at IS NULL`,
		enterpriseID,
	).Scan(&ended, &trial)
	if errors.Is(err, pgx.ErrNoRows) {
		return time.Time{}, nil
	}
	if err != nil {
		return time.Time{}, err
	}
	return authstore.GatewayGraceStart(ended.Time, trial.Time), nil
}
