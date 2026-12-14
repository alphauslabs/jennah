package authstore

import (
	"context"
	"crypto/rand"
	"encoding/base32"
	"errors"
	"fmt"
	"time"

	"cloud.google.com/go/spanner"
	"google.golang.org/grpc/codes"
)

// BYO formation-model providers, as stored. The same spelling as
// cognition.Provider; this package does not import cognition.
const (
	FormationProviderBedrock          = "bedrock"
	FormationProviderVertex           = "vertex"
	FormationProviderAnthropic        = "anthropic"
	FormationProviderOpenAICompatible = "openai_compat"
)

// ErrFormationModelNotPrepared refuses a set for a provider whose setup values
// were never issued: the customer cannot have granted access to an external ID or
// service account that does not exist yet.
var ErrFormationModelNotPrepared = errors.New("formation model setup has not been prepared for this provider")

// FormationModelSetup is what the platform issued an enterprise for one provider.
type FormationModelSetup struct {
	EnterpriseID string
	Provider     string
	// ExternalID is set for bedrock: the value the customer's role trust policy
	// must require (sts:ExternalId).
	ExternalID string
	// ServiceAccountEmail is set for vertex: the account the customer grants
	// Vertex access to.
	ServiceAccountEmail string
	CreatedAt           time.Time
}

// FormationModel is an enterprise's BYO formation model.
type FormationModel struct {
	EnterpriseID string
	Provider     string
	// ExternalID (bedrock) and ServiceAccountEmail (vertex) are the enterprise's
	// setup values, copied onto the model when it is set; ignored on input.
	ExternalID          string
	ServiceAccountEmail string
	RoleARN             string
	AWSRegion           string
	VertexProject       string
	VertexLocation      string
	Model               string
	ThinkingLevel       string
	MaxOutputTokens     int64
	// Anthropic: the numbered Secret Manager version holding the key, the key's
	// last four characters, and the inference geography. The key itself is never
	// in this struct.
	AnthropicSecretVersion string
	AnthropicKeyHint       string
	InferenceGeo           string
	// OpenAI-compatible: base URL, optional AES-256-GCM encrypted API key
	// ciphertext (never rendered to callers), and the key's last four characters.
	OpenAIBaseURL       string
	OpenAIKeyCiphertext []byte
	OpenAIKeyHint       string
	Version             int64
	UpdatedAt           time.Time
	UpdatedBy           string
}

// FormationModelChange is one audit record.
type FormationModelChange struct {
	ChangedAt time.Time
	UserID    string
	// Action is "set" or "remove".
	Action  string
	Version int64
	Model   FormationModel
}

const (
	formationChangeSet    = "set"
	formationChangeRemove = "remove"
)

// newExternalID is 32 random bytes, base32 without padding (design D4): 52
// characters from the alphabet sts:ExternalId accepts. Not a secret, since the
// customer writes it into a policy, but not guessable, which is what stops one
// enterprise from presenting another's.
func newExternalID() (string, error) {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return "", fmt.Errorf("authstore: generate external id: %w", err)
	}
	return base32.StdEncoding.WithPadding(base32.NoPadding).EncodeToString(b), nil
}

var setupColumns = []string{"EnterpriseId", "Provider", "ExternalId", "ServiceAccountEmail", "CreatedAt"}

func setupFromRow(r *spanner.Row) (FormationModelSetup, error) {
	var out FormationModelSetup
	var ext, email spanner.NullString
	if err := r.Columns(&out.EnterpriseID, &out.Provider, &ext, &email, &out.CreatedAt); err != nil {
		return FormationModelSetup{}, err
	}
	out.ExternalID, out.ServiceAccountEmail = ext.StringVal, email.StringVal
	return out, nil
}

// PrepareFormationModel issues an enterprise's setup values for provider, or
// returns the ones already issued. Idempotent, and the values never change once
// issued.
//
// serviceAccount is called for vertex only, BEFORE the transaction: it creates (or
// finds) the enterprise's dedicated account, which is idempotent by construction
// (the account id is derived from the enterprise) and must not run inside a
// transaction that Spanner may retry.
func (s *Store) PrepareFormationModel(ctx context.Context, entID, provider string, serviceAccount func(context.Context) (string, error)) (FormationModelSetup, error) {
	if got, ok, err := s.FormationModelSetup(ctx, entID, provider); err != nil || ok {
		return got, err
	}
	var email string
	switch provider {
	case FormationProviderBedrock:
	case FormationProviderVertex:
		var err error
		if email, err = serviceAccount(ctx); err != nil {
			return FormationModelSetup{}, err
		}
	default:
		return FormationModelSetup{}, fmt.Errorf("authstore: unknown formation provider %q", provider)
	}
	var out FormationModelSetup
	err := s.readWriteTxn(ctx, "authstore.PrepareFormationModel", func(ctx context.Context, txn *spanner.ReadWriteTransaction) error {
		row, err := txn.ReadRow(ctx, "FormationModelSetup", spanner.Key{entID, provider}, setupColumns)
		if err == nil {
			// A concurrent prepare won; its values are the enterprise's.
			out, err = setupFromRow(row)
			return err
		}
		if spanner.ErrCode(err) != codes.NotFound {
			return err
		}
		out = FormationModelSetup{EnterpriseID: entID, Provider: provider, ServiceAccountEmail: email}
		if provider == FormationProviderBedrock {
			if out.ExternalID, err = newExternalID(); err != nil {
				return err
			}
		}
		return txn.BufferWrite([]*spanner.Mutation{spanner.Insert("FormationModelSetup", setupColumns,
			[]any{entID, provider, nullable(out.ExternalID), nullable(out.ServiceAccountEmail), spanner.CommitTimestamp})})
	})
	if err != nil {
		return FormationModelSetup{}, fmt.Errorf("prepare formation model ent=%s provider=%s: %w", entID, provider, err)
	}
	if out.CreatedAt.IsZero() {
		// Freshly inserted; the commit timestamp is not read back, and nothing
		// keys on it.
		out.CreatedAt = time.Now().UTC()
	}
	return out, nil
}

// FormationModelSetup reads the setup values issued for (enterprise, provider).
func (s *Store) FormationModelSetup(ctx context.Context, entID, provider string) (FormationModelSetup, bool, error) {
	row, err := s.sc.Single().ReadRow(ctx, "FormationModelSetup", spanner.Key{entID, provider}, setupColumns)
	if spanner.ErrCode(err) == codes.NotFound {
		return FormationModelSetup{}, false, nil
	}
	if err != nil {
		return FormationModelSetup{}, false, fmt.Errorf("read formation model setup ent=%s provider=%s: %w", entID, provider, err)
	}
	out, err := setupFromRow(row)
	return out, err == nil, err
}

var modelColumns = []string{"EnterpriseId", "Provider", "ExternalId", "ServiceAccountEmail", "RoleArn", "AwsRegion", "VertexProject", "VertexLocation",
	"Model", "ThinkingLevel", "MaxOutputTokens", "Version", "UpdatedAt", "UpdatedBy",
	"AnthropicSecretVersion", "AnthropicKeyHint", "InferenceGeo",
	"OpenAIBaseUrl", "OpenAISealedKey", "OpenAIKeyHint"}

// FormationModel reads the enterprise's BYO model.
//
// A SINGLE-USE STRONG READ BY PRIMARY KEY, on every formation (design D6). Strong,
// because a formation that read a stale "none" after a set returned would run on
// the platform's model, the silent fallback this feature exists to forbid; and
// single-use rather than a read-only transaction, because that is one round trip
// where a transaction's explicit begin would be two.
func (s *Store) FormationModel(ctx context.Context, entID string) (FormationModel, bool, error) {
	row, err := s.sc.Single().ReadRow(ctx, "FormationModels", spanner.Key{entID}, modelColumns)
	if spanner.ErrCode(err) == codes.NotFound {
		return FormationModel{}, false, nil
	}
	if err != nil {
		return FormationModel{}, false, fmt.Errorf("read formation model ent=%s: %w", entID, err)
	}
	m, err := modelFromRow(row)
	if err != nil {
		return FormationModel{}, false, fmt.Errorf("decode formation model ent=%s: %w", entID, err)
	}
	return m, true, nil
}

func modelFromRow(row *spanner.Row) (FormationModel, error) {
	var m FormationModel
	var ext, email, role, region, project, location, level, secretVersion, hint, geo, openaiBaseURL, openaiSealed, openaiKeyHint spanner.NullString
	var maxOut spanner.NullInt64
	if err := row.Columns(&m.EnterpriseID, &m.Provider, &ext, &email, &role, &region, &project, &location,
		&m.Model, &level, &maxOut, &m.Version, &m.UpdatedAt, &m.UpdatedBy, &secretVersion, &hint, &geo,
		&openaiBaseURL, &openaiSealed, &openaiKeyHint); err != nil {
		return FormationModel{}, err
	}
	m.ExternalID, m.ServiceAccountEmail = ext.StringVal, email.StringVal
	m.RoleARN, m.AWSRegion, m.VertexProject, m.VertexLocation = role.StringVal, region.StringVal, project.StringVal, location.StringVal
	m.ThinkingLevel, m.MaxOutputTokens = level.StringVal, maxOut.Int64
	m.AnthropicSecretVersion, m.AnthropicKeyHint, m.InferenceGeo = secretVersion.StringVal, hint.StringVal, geo.StringVal
	m.OpenAIBaseURL, m.OpenAIKeyHint = openaiBaseURL.StringVal, openaiKeyHint.StringVal
	if openaiSealed.Valid && openaiSealed.StringVal != "" {
		m.OpenAIKeyCiphertext = []byte(openaiSealed.StringVal)
	}
	return m, nil
}

// SetFormationModel stores m as the enterprise's BYO model, replacing any other,
// and records the change in the same transaction. The caller has already checked
// the actor's live role and run the probe: this only writes.
//
// The provider must have been prepared, re-checked here rather than trusted from
// the caller, so a set can never store a bedrock model for an enterprise that has
// no external ID to assume it with. An anthropic model has nothing to prepare, and
// must name the secret version holding its key.
func (s *Store) SetFormationModel(ctx context.Context, m FormationModel, actorUserID string) (FormationModel, error) {
	if m.Provider == FormationProviderAnthropic && m.AnthropicSecretVersion == "" {
		return FormationModel{}, fmt.Errorf("set formation model ent=%s: an anthropic model needs its key's secret version", m.EnterpriseID)
	}
	if m.Provider == FormationProviderOpenAICompatible && m.OpenAIBaseURL == "" {
		return FormationModel{}, fmt.Errorf("set formation model ent=%s: an openai_compat model needs its base URL", m.EnterpriseID)
	}
	if m.Provider != FormationProviderAnthropic {
		// Anthropic columns only ever describe an anthropic model.
		m.AnthropicSecretVersion, m.AnthropicKeyHint, m.InferenceGeo = "", "", ""
	}
	if m.Provider != FormationProviderOpenAICompatible {
		// OpenAI-compatible columns only ever describe an openai_compat model.
		m.OpenAIBaseURL, m.OpenAIKeyCiphertext, m.OpenAIKeyHint = "", nil, ""
	}
	needsSetup := NeedsFormationModelSetup(m)
	err := s.readWriteTxn(ctx, "authstore.SetFormationModel", func(ctx context.Context, txn *spanner.ReadWriteTransaction) error {
		m.ExternalID, m.ServiceAccountEmail = "", ""
		if needsSetup {
			row, err := txn.ReadRow(ctx, "FormationModelSetup", spanner.Key{m.EnterpriseID, m.Provider}, setupColumns)
			if spanner.ErrCode(err) == codes.NotFound {
				return ErrFormationModelNotPrepared
			}
			if err != nil {
				return err
			}
			setup, err := setupFromRow(row)
			if err != nil {
				return err
			}
			m.ExternalID, m.ServiceAccountEmail = setup.ExternalID, setup.ServiceAccountEmail
		}
		v, err := lastFormationModelVersion(ctx, txn, m.EnterpriseID)
		if err != nil {
			return err
		}
		m.Version = v + 1
		m.UpdatedBy = actorUserID
		return txn.BufferWrite([]*spanner.Mutation{
			spanner.InsertOrUpdate("FormationModels", modelColumns, []any{
				m.EnterpriseID, m.Provider, nullable(m.ExternalID), nullable(m.ServiceAccountEmail), nullable(m.RoleARN), nullable(m.AWSRegion), nullable(m.VertexProject),
				nullable(m.VertexLocation), m.Model, nullable(m.ThinkingLevel), nullableInt(m.MaxOutputTokens),
				m.Version, spanner.CommitTimestamp, actorUserID,
				nullable(m.AnthropicSecretVersion), nullable(m.AnthropicKeyHint), nullable(m.InferenceGeo),
				nullable(m.OpenAIBaseURL), nullable(string(m.OpenAIKeyCiphertext)), nullable(m.OpenAIKeyHint),
			}),
			changeMutation(m, actorUserID, formationChangeSet),
		})
	})
	if err != nil {
		return FormationModel{}, fmt.Errorf("set formation model ent=%s: %w", m.EnterpriseID, err)
	}
	return m, nil
}

// NeedsFormationModelSetup reports whether storing m requires a prepared
// FormationModelSetup row (Vertex service account or cross-account Bedrock
// external ID). Anthropic, OpenAI-compatible, and ambient-role Bedrock models
// (empty RoleARN) do not require a setup row.
func NeedsFormationModelSetup(m FormationModel) bool {
	if m.Provider == FormationProviderVertex {
		return true
	}
	if m.Provider == FormationProviderBedrock && m.RoleARN != "" {
		return true
	}
	return false
}

// RemoveFormationModel deletes the enterprise's BYO model and records the
// removal. It reports whether there was one; removing nothing writes nothing,
// because there is no change to attribute.
func (s *Store) RemoveFormationModel(ctx context.Context, entID, actorUserID string) (bool, error) {
	_, removed, err := s.RemoveFormationModelReturning(ctx, entID, actorUserID)
	return removed, err
}

// RemoveFormationModelReturning is RemoveFormationModel, also returning the model
// it removed, so the caller can release what that model held (an anthropic
// model's key) once the removal has committed.
func (s *Store) RemoveFormationModelReturning(ctx context.Context, entID, actorUserID string) (FormationModel, bool, error) {
	var removed FormationModel
	ok := false
	err := s.readWriteTxn(ctx, "authstore.RemoveFormationModel", func(ctx context.Context, txn *spanner.ReadWriteTransaction) error {
		ok = false
		row, err := txn.ReadRow(ctx, "FormationModels", spanner.Key{entID}, modelColumns)
		if spanner.ErrCode(err) == codes.NotFound {
			return nil
		}
		if err != nil {
			return err
		}
		m, err := modelFromRow(row)
		if err != nil {
			return err
		}
		removed, ok = m, true
		// The audit of a remove records what was removed, the key hint included,
		// and never the secret version or ciphertext: that is storage, not attribution.
		audit := FormationModel{EnterpriseID: entID, Provider: m.Provider, Model: m.Model, Version: m.Version,
			AnthropicKeyHint: m.AnthropicKeyHint, InferenceGeo: m.InferenceGeo,
			OpenAIBaseURL: m.OpenAIBaseURL, OpenAIKeyHint: m.OpenAIKeyHint}
		return txn.BufferWrite([]*spanner.Mutation{
			spanner.Delete("FormationModels", spanner.Key{entID}),
			changeMutation(audit, actorUserID, formationChangeRemove),
		})
	})
	if err != nil {
		return FormationModel{}, false, fmt.Errorf("remove formation model ent=%s: %w", entID, err)
	}
	return removed, ok, nil
}

// AnthropicFormationKeys lists the secret version every anthropic model of a live
// enterprise names, by enterprise. The sweep reads it to tell a key some row still
// uses from one left behind.
//
// A deleted enterprise's model does not count. Enterprise deletion does not remove
// the FormationModels row, so without the join a deleted enterprise's key would
// look in use forever.
func (s *Store) AnthropicFormationKeys(ctx context.Context) (map[string]string, error) {
	out := map[string]string{}
	err := s.sc.Single().Query(ctx, spanner.Statement{
		SQL: `SELECT f.EnterpriseId, f.AnthropicSecretVersion
		      FROM FormationModels f JOIN Enterprises e ON e.EnterpriseId = f.EnterpriseId
		      WHERE f.Provider = @p AND e.DeletedAt IS NULL`,
		Params: map[string]any{"p": FormationProviderAnthropic},
	}).Do(func(r *spanner.Row) error {
		var ent string
		var v spanner.NullString
		if err := r.Columns(&ent, &v); err != nil {
			return err
		}
		out[ent] = v.StringVal
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("list anthropic formation keys: %w", err)
	}
	return out, nil
}

// FormationModelChanges lists the enterprise's audit records, newest first.
func (s *Store) FormationModelChanges(ctx context.Context, entID string, limit int) ([]FormationModelChange, error) {
	stmt := spanner.Statement{
		SQL: `SELECT ChangedAt, UserId, Action, Version, Provider, RoleArn, AwsRegion, VertexProject, VertexLocation,
		             Model, ThinkingLevel, MaxOutputTokens, AnthropicKeyHint, InferenceGeo, OpenAIBaseUrl, OpenAIKeyHint
		      FROM FormationModelChanges WHERE EnterpriseId = @ent ORDER BY ChangedAt DESC LIMIT @limit`,
		Params: map[string]any{"ent": entID, "limit": int64(limit)},
	}
	var out []FormationModelChange
	err := s.sc.Single().Query(ctx, stmt).Do(func(r *spanner.Row) error {
		var c FormationModelChange
		var provider, role, region, project, location, model, level, hint, geo, openaiBaseURL, openaiKeyHint spanner.NullString
		var maxOut spanner.NullInt64
		if err := r.Columns(&c.ChangedAt, &c.UserID, &c.Action, &c.Version, &provider, &role, &region, &project,
			&location, &model, &level, &maxOut, &hint, &geo, &openaiBaseURL, &openaiKeyHint); err != nil {
			return err
		}
		c.Model = FormationModel{EnterpriseID: entID, Provider: provider.StringVal, RoleARN: role.StringVal,
			AWSRegion: region.StringVal, VertexProject: project.StringVal, VertexLocation: location.StringVal,
			Model: model.StringVal, ThinkingLevel: level.StringVal, MaxOutputTokens: maxOut.Int64, Version: c.Version,
			AnthropicKeyHint: hint.StringVal, InferenceGeo: geo.StringVal,
			OpenAIBaseURL: openaiBaseURL.StringVal, OpenAIKeyHint: openaiKeyHint.StringVal}
		out = append(out, c)
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("list formation model changes ent=%s: %w", entID, err)
	}
	return out, nil
}

// lastFormationModelVersion is the version of the enterprise's newest change, 0
// when there is none. Read from the audit rather than from FormationModels so a
// version is never reused after a remove deletes the model row.
func lastFormationModelVersion(ctx context.Context, txn *spanner.ReadWriteTransaction, entID string) (int64, error) {
	var v int64
	err := txn.Query(ctx, spanner.Statement{
		SQL:    `SELECT Version FROM FormationModelChanges WHERE EnterpriseId = @ent ORDER BY ChangedAt DESC LIMIT 1`,
		Params: map[string]any{"ent": entID},
	}).Do(func(r *spanner.Row) error { return r.Columns(&v) })
	return v, err
}

func changeMutation(m FormationModel, actorUserID, action string) *spanner.Mutation {
	return spanner.InsertMap("FormationModelChanges", map[string]any{
		"EnterpriseId":    m.EnterpriseID,
		"ChangedAt":       spanner.CommitTimestamp,
		"UserId":          actorUserID,
		"Action":          action,
		"Version":         m.Version,
		"Provider":        nullable(m.Provider),
		"RoleArn":         nullable(m.RoleARN),
		"AwsRegion":       nullable(m.AWSRegion),
		"VertexProject":   nullable(m.VertexProject),
		"VertexLocation":  nullable(m.VertexLocation),
		"Model":           nullable(m.Model),
		"ThinkingLevel":   nullable(m.ThinkingLevel),
		"MaxOutputTokens": nullableInt(m.MaxOutputTokens),
		// The hint and never the secret version or the key: the audit attributes a
		// change, it does not locate a credential.
		"AnthropicKeyHint": nullable(m.AnthropicKeyHint),
		"InferenceGeo":     nullable(m.InferenceGeo),
		"OpenAIBaseUrl":    nullable(m.OpenAIBaseURL),
		"OpenAIKeyHint":    nullable(m.OpenAIKeyHint),
	})
}

func nullable(s string) spanner.NullString { return spanner.NullString{StringVal: s, Valid: s != ""} }

func nullableInt(n int64) spanner.NullInt64 { return spanner.NullInt64{Int64: n, Valid: n != 0} }
