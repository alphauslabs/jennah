// Package authctx carries the authenticated caller's identity through a
// request context using an unexported key type, so only this package can set
// or read it. The gRPC auth interceptor injects an Identity after verifying the
// bearer token; handlers read it back with From.
package authctx

import (
	"context"
	"time"
)

// Identity is the authenticated caller derived from a verified access token.
type Identity struct {
	UserID       string // jennah's internal user id (JWT "sub")
	Email        string
	Provider     string // provider that established the session (e.g. "google")
	EnterpriseID string // enterprise the token is scoped to (JWT "enterprise_id")

	// Tier and TrialEndsAt are the caller's entitlement state, copied verbatim
	// from the verified token claims so the downstream entitlements interceptor
	// can evaluate trial expiry without re-parsing the token or hitting the DB.
	// TrialEndsAt is zero when the token carried no deadline.
	Tier        string
	TrialEndsAt time.Time

	// IssuedAt is the access token's "iat", used only to honor the enterprise-scoped
	// access-token invalidation watermark a tier change stamps (see
	// authstore.SetTier): a token issued before it is superseded and must be
	// refreshed. Zero on the API-key path — a key has no issue time and reads the
	// tier from the enterprise row on every request, so it is never stale.
	IssuedAt time.Time

	// ViaAPIKey is true when the caller authenticated with an API key rather than
	// a user access token. Tenancy/entitlement enforcement is identical either
	// way; this flag also selects the authorization path (Scopes below) instead
	// of a membership role.
	ViaAPIKey bool

	// ViaOAuth is true when the caller authenticated with an opaque jennah_oat_
	// OAuth 2.1 access token. Effective permissions and selectors are the
	// intersection of the grant bounds below and the user's live enterprise
	// membership, with all management-class permissions stripped.
	ViaOAuth bool

	// OAuthGrantID is the authenticating OAuth grant's id, set only on the
	// OAuth access-token path.
	OAuthGrantID string

	// APIKeyID is the authenticating API key's own id, set only on the API-key
	// path and empty for a user token. On that path UserID is the key's CREATOR,
	// so this is the only field that names the key itself, for recording who
	// asked (formation token usage) rather than who minted the credential. It
	// feeds no authorization decision.
	APIKeyID string

	// Scopes is the API-key principal's stored permission scope set (concrete
	// "group.resource:action" strings), populated only on the API-key auth path
	// and used by the authorization interceptor as the caller's effective
	// permissions. Empty (including for every JWT caller) means "no scopes on the
	// identity"; for an API key that resolves to the member-equivalent default.
	Scopes []string

	// AgentSelectors is the API-key principal's stored agent-selector set (the
	// agents the key may reach), populated only on the API-key auth path. Unlike
	// Scopes, empty does NOT resolve to a default: it means the key reaches no
	// agent. A key never inherits the selectors of the user who created it, so this
	// is the key's own reach and nothing else. Always empty for a JWT caller, whose
	// selectors come from their live membership role instead.
	AgentSelectors []string

	// DatasetSelectors is the API-key principal's stored dataset-selector set (the
	// datasets the key may reach), populated only on the API-key auth path. It is
	// the DATASET namespace's exact analog of AgentSelectors, including the
	// no-default rule: empty means the key reaches no dataset, whatever its scopes
	// say. The two are separate fields rather than one merged list because reach is
	// contained per namespace — a key's agent reach must never be readable as
	// dataset reach.
	//
	// A "per-project key" is simply a key whose DatasetSelectors names one dataset.
	DatasetSelectors []string

	// SubjectSelectors is the API-key principal's stored SUBJECT reach
	// (add-memory-scopes), the third namespace. Empty means the key reaches no
	// subject scope, which is what every key minted before this namespace existed
	// carries: the column is deliberately not backfilled, so no live credential
	// gains reach over a person's memory at deploy.
	SubjectSelectors []string
}

// IsDelegated reports whether the identity authenticated with a delegated
// credential (an API key or an OAuth access token) rather than directly as a
// signed-in human user.
func (id *Identity) IsDelegated() bool {
	return id != nil && (id.ViaAPIKey || id.ViaOAuth)
}

// ctxKey is unexported so no other package can collide with or forge the value.
type ctxKey struct{}

// With returns a copy of ctx carrying id.
func With(ctx context.Context, id *Identity) context.Context {
	return context.WithValue(ctx, ctxKey{}, id)
}

// From returns the identity previously stored with With. ok is false when the
// context carries no identity (e.g. an unauthenticated/allowlisted call).
func From(ctx context.Context) (id *Identity, ok bool) {
	id, ok = ctx.Value(ctxKey{}).(*Identity)
	return id, ok && id != nil
}
