package byomodel

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"

	"github.com/alphauslabs/jennah/pkg/cognition"
	"golang.org/x/oauth2"
	"google.golang.org/api/googleapi"
	iam "google.golang.org/api/iam/v1"
	"google.golang.org/api/impersonate"
)

// vertexScope is what generateContent accepts; there is no narrower scope.
const vertexScope = "https://www.googleapis.com/auth/cloud-platform"

// ServiceAccountID derives the account id of an enterprise's dedicated service
// account: `jbyo-` and the first 24 hex digits of SHA-256 of the enterprise id.
//
// Derived rather than random so creation is idempotent without a lookup table (a
// second prepare computes the same id and finds it exists), and hashed rather than
// the raw id because an account id is at most 30 characters, a UUID is 36, and the
// id is visible to whoever the customer shares IAM bindings with. 24 hex digits are
// 96 bits, far past any collision the platform's enterprise count could produce.
// The result matches GCP's account-id rule: 6-30 characters, lowercase letters,
// digits and hyphens, starting with a letter and ending with a letter or digit.
func ServiceAccountID(enterpriseID string) string {
	sum := sha256.Sum256([]byte(enterpriseID))
	return "jbyo-" + hex.EncodeToString(sum[:])[:24]
}

// ServiceAccountEmail is the email the account with that id has in project.
func ServiceAccountEmail(project, accountID string) string {
	return accountID + "@" + project + ".iam.gserviceaccount.com"
}

// serviceAccounts is the one IAM operation provisioning needs. An interface so a
// test covers create and already-exists without a GCP project.
type serviceAccounts interface {
	create(ctx context.Context, project, accountID, displayName string) (email string, err error)
}

// errAlreadyExists is what serviceAccounts.create reports for an account that
// exists, which provisioning treats as success.
var errAlreadyExists = errors.New("byomodel: service account already exists")

type iamServiceAccounts struct{ svc *iam.Service }

func (s iamServiceAccounts) create(ctx context.Context, project, accountID, displayName string) (string, error) {
	sa, err := s.svc.Projects.ServiceAccounts.Create("projects/"+project, &iam.CreateServiceAccountRequest{
		AccountId:      accountID,
		ServiceAccount: &iam.ServiceAccount{DisplayName: displayName},
	}).Context(ctx).Do()
	var gerr *googleapi.Error
	if errors.As(err, &gerr) && gerr.Code == http.StatusConflict {
		return "", errAlreadyExists
	}
	if err != nil {
		return "", err
	}
	return sa.Email, nil
}

// VertexIdentities provisions and impersonates the per-enterprise service accounts
// a BYO Vertex model is called as (design D5).
//
// A DEDICATED ACCOUNT PER ENTERPRISE, in a project that exists only for them, and
// that is the whole defence. A customer grants Vertex access to THEIR enterprise's
// account, so a formation for enterprise A, impersonating A's account, can reach
// only projects that granted A. Calling as the platform's serving identity instead
// would make every customer who granted that identity reachable by every
// enterprise that named their project.
type VertexIdentities struct {
	project string
	sas     serviceAccounts
	// tokenSource builds an impersonating token source; replaced in tests.
	tokenSource func(ctx context.Context, email string) (oauth2.TokenSource, error)
}

// NewVertexIdentities builds the provisioner over the IAM API with the serving
// identity's credentials, which hold serviceAccountCreator and
// serviceAccountTokenCreator on project only.
func NewVertexIdentities(ctx context.Context, project string) (*VertexIdentities, error) {
	if project == "" {
		return nil, fmt.Errorf("byomodel: a service-account project is required")
	}
	svc, err := iam.NewService(ctx)
	if err != nil {
		return nil, fmt.Errorf("byomodel: IAM client: %w", err)
	}
	return &VertexIdentities{project: project, sas: iamServiceAccounts{svc}, tokenSource: impersonated}, nil
}

func impersonated(ctx context.Context, email string) (oauth2.TokenSource, error) {
	return impersonate.CredentialsTokenSource(ctx, impersonate.CredentialsConfig{
		TargetPrincipal: email,
		Scopes:          []string{vertexScope},
	})
}

// Ensure creates the enterprise's service account if it does not exist, and
// returns its email either way. Idempotent: the id is derived from the enterprise,
// so a repeated call names the same account and finds it.
func (v *VertexIdentities) Ensure(ctx context.Context, enterpriseID string) (string, error) {
	id := ServiceAccountID(enterpriseID)
	email, err := v.sas.create(ctx, v.project, id, "Jennah formation, enterprise "+enterpriseID)
	switch {
	case errors.Is(err, errAlreadyExists):
		return ServiceAccountEmail(v.project, id), nil
	case err != nil:
		return "", fmt.Errorf("byomodel: create service account %s: %w", id, err)
	}
	return email, nil
}

// HTTPClient returns an HTTP client that calls as the enterprise's service account.
//
// A token the platform cannot mint (the account was deleted, or the serving
// identity lost tokenCreator on it) is reported as cognition.ErrModelAccessDenied,
// so a formation names the access step rather than failing as a transport error.
func (v *VertexIdentities) HTTPClient(ctx context.Context, email string) (*http.Client, error) {
	ts, err := v.tokenSource(context.WithoutCancel(ctx), email)
	if err != nil {
		return nil, fmt.Errorf("%w: impersonate %s: %v", cognition.ErrModelAccessDenied, email, err)
	}
	return oauth2.NewClient(context.WithoutCancel(ctx), accessClassifiedTokens{ts: oauth2.ReuseTokenSource(nil, ts), email: email}), nil
}

type accessClassifiedTokens struct {
	ts    oauth2.TokenSource
	email string
}

func (a accessClassifiedTokens) Token() (*oauth2.Token, error) {
	t, err := a.ts.Token()
	if err != nil {
		return nil, fmt.Errorf("%w: impersonate %s: %v", cognition.ErrModelAccessDenied, a.email, err)
	}
	return t, nil
}
