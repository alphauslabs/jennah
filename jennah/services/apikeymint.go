package services

import (
	"context"
	"time"

	"github.com/alphauslabs/jennah/jennah/app"
	"github.com/alphauslabs/jennah/pkg/authctx"
	"github.com/alphauslabs/jennah/pkg/authstore"
	"github.com/alphauslabs/jennah/pkg/authz"
	"github.com/alphauslabs/jennah/pkg/entitlements"
	"github.com/alphauslabs/jennah/pkg/token"
	"github.com/golang/glog"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// The single path by which an API key comes into existence.
//
// It exists because there are now TWO surfaces that mint one — AuthService's
// CreateApiKey and DatasetService's CreateDataset with create_api_key — and a
// second implementation is how a credential eventually escapes a check the first
// one applies. Every guarantee a key carries is enforced here, once:
//
//   - the caller holds iam.apikeys:create. This one is enforced HERE rather than
//     only by the method→permission registry, and that distinction was a real bug:
//     the registry gates CreateApiKey on it, but CreateDataset is gated on
//     datastore.datasets:create, which the built-in member role HOLDS. So a plain
//     member could obtain a key by creating a dataset with create_api_key set,
//     bypassing the management-class permission that exists precisely to restrict
//     who may mint a credential. Centralising the minting was not enough; the
//     AUTHORITY to mint has to live in the same place;
//   - scopes are concrete catalog permissions, never management-class, and never
//     wider than the caller's own (anti-escalation);
//   - selectors are contained by the caller's reach PER NAMESPACE, so agent reach
//     can never fund dataset reach or the reverse;
//   - the blanket selector requires that namespace's access:manage;
//   - the live-key count is checked against the tier's ceiling;
//   - the secret is generated here and returned exactly once — the store only ever
//     sees its hash.
//
// A caller wanting a differently-shaped key changes the REQUEST, never the path.

// keyRequest is what a caller asks for when minting a key. Every field is
// caller-supplied and every one is validated before anything is written.
type keyRequest struct {
	Label     string
	ExpiresAt *time.Time
	// Scopes empty means the member-equivalent default is applied at resolution
	// time (see authz.DefaultAPIKeyScopes) — the key row stores NULL rather than an
	// expanded copy, so a default-scoped key tracks the bundle rather than freezing
	// it.
	Scopes           []string
	AgentSelectors   []string
	DatasetSelectors []string
	SubjectSelectors []string
}

// mintAPIKey validates the request against the caller's own authority, creates the
// key, and returns the one-time plaintext secret alongside the stored metadata.
//
// The secret is returned rather than stored: the store receives only a sha256 hash,
// so this is the sole moment it exists in a readable form and no later call can
// recover it.
func mintAPIKey(ctx context.Context, appdata *app.Data, id *authctx.Identity, req keyRequest) (string, *authstore.APIKey, error) {
	// Minting a credential requires the management-class permission for it,
	// whichever RPC the caller arrived through. See the note above: gating only the
	// dedicated RPC left CreateDataset as a way around it.
	if perms, ok := authz.FromContext(ctx); ok && !perms.Has(authz.IAMApiKeysCreate) {
		return "", nil, status.Errorf(codes.PermissionDenied, "caller lacks the %q permission", authz.IAMApiKeysCreate)
	}
	if req.ExpiresAt != nil && !req.ExpiresAt.After(time.Now()) {
		return "", nil, status.Error(codes.InvalidArgument, "The expires_at value must be in the future.")
	}
	scopes, err := validateKeyScopes(ctx, req.Scopes)
	if err != nil {
		return "", nil, err
	}
	// Selectors are the key's OWN reach, subject to the same anti-escalation as a
	// role's. An omitted namespace means NOTHING in it — deliberately not a blanket
	// default, because a key never borrows the reach of the user who minted it.
	//
	// Containment is per namespace, so the caller's agent reach — however broad —
	// can never fund the dataset selectors on a key, and vice versa. A key with
	// neither reaches nothing, which is why the default scope set carrying the
	// datastore data-plane permissions grants an unscoped key no dataset access.
	agentSels, err := checkGrantableSelectors(ctx, authz.NamespaceAgent, req.AgentSelectors)
	if err != nil {
		return "", nil, err
	}
	datasetSels, err := checkGrantableSelectors(ctx, authz.NamespaceDataset, req.DatasetSelectors)
	if err != nil {
		return "", nil, err
	}
	// The subject namespace is checked on identical terms. It is the one whose
	// containment matters most: a key that reaches a subject scope reaches a
	// person's memory, so no breadth of agent or dataset reach may fund it.
	subjectSels, err := checkGrantableSelectors(ctx, authz.NamespaceSubject, req.SubjectSelectors)
	if err != nil {
		return "", nil, err
	}
	// Counted ceiling: how many live keys the caller's plan allows. A revoked or
	// expired key is not counted, so revoking one frees a slot immediately.
	if err := checkCeiling(ctx, entitlements.LimitAPIKeys,
		func(e entitlements.Entitlements) int64 { return e.MaxAPIKeys },
		func(ctx context.Context) (int64, error) {
			return appdata.AuthStore.CountActiveAPIKeys(ctx, id.EnterpriseID, time.Now())
		}, "API keys"); err != nil {
		return "", nil, err
	}
	raw, hash, last4, err := token.NewAPIKey()
	if err != nil {
		return "", nil, status.Error(codes.Internal, "Failed to generate the API key.")
	}
	key, err := appdata.AuthStore.CreateAPIKey(ctx, authstore.CreateAPIKeyInput{
		EnterpriseID:     id.EnterpriseID,
		CreatedByUserID:  id.UserID,
		Label:            req.Label,
		Last4:            last4,
		KeyHash:          hash,
		ExpiresAt:        req.ExpiresAt,
		Scopes:           scopes,
		AgentSelectors:   agentSels,
		DatasetSelectors: datasetSels,
		SubjectSelectors: subjectSels,
	})
	if err != nil {
		glog.Errorf("mintAPIKey: enterprise=%s: %v", id.EnterpriseID, err)
		return "", nil, status.Error(codes.Internal, "Failed to create the API key.")
	}
	glog.Infof("mintAPIKey: enterprise=%s key=%s by=%s agentSelectors=%v datasetSelectors=%v subjectSelectors=%v",
		id.EnterpriseID, key.KeyID, id.UserID, agentSels, datasetSels, subjectSels)
	return raw, key, nil
}
