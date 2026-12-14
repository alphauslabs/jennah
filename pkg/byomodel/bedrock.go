// Package byomodel reaches an enterprise's own (BYO) formation model AS THAT
// ENTERPRISE (add-byo-formation-model): the identity chain into the customer's
// account or project, and the per-enterprise cache of models built over it.
//
// Nothing here stores a customer secret. The only per-enterprise inputs are
// identifiers (a role ARN, an external ID, a service-account email), and every
// credential is short-lived and minted on demand.
package byomodel

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/alphauslabs/jennah/pkg/cognition"
	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials/stscreds"
	"github.com/aws/aws-sdk-go-v2/service/sts"
	"github.com/aws/smithy-go"
	"github.com/hashicorp/golang-lru/simplelru"
)

// customerSessionDuration is how long one set of customer-role credentials lives:
// the shortest session STS issues. A formation spends seconds to minutes on the
// model, so a longer session would only widen the window in which a revoked trust
// still works (design D3).
const customerSessionDuration = 900 * time.Second

// refreshWindow is how early before expiry cached credentials are replaced, so a
// call never starts on credentials that expire mid-flight. Two of the longest
// observed Bedrock formation calls fit inside it.
const refreshWindow = 2 * time.Minute

// brokerSessionName names the platform's own session in the broker role, so the
// customer's CloudTrail shows which hop it was.
const brokerSessionName = "jennah-byo-broker"

// SessionName is the role-session name the platform assumes a customer role
// under. It carries the enterprise id, so the customer's CloudTrail attributes
// every call to the enterprise that configured it, and a customer can condition
// their trust policy on it.
func SessionName(enterpriseID string) string { return "jennah-" + enterpriseID }

// BedrockBroker turns (enterprise, role, external ID) into credentials for that
// enterprise's role, through the platform's broker role.
//
// TWO HOPS, and the second carries the defence (design D3, D4). The first,
// AssumeRoleWithWebIdentity from the serving VM's Google identity token, yields the
// broker role and is identical for every enterprise. The second assumes the
// customer's role WITH THE ENTERPRISE'S EXTERNAL ID, which the platform generated
// and the customer wrote into the role's trust policy: a role created to trust
// enterprise B cannot be assumed on behalf of enterprise A, because A's formations
// present A's external ID.
type BedrockBroker struct {
	// principal is the broker role's ARN: what a customer's role trusts.
	principal string
	// assume is the AssumeRole client signed with the broker's credentials.
	assume stscreds.AssumeRoleAPIClient

	mu    sync.Mutex
	cache *simplelru.LRU // credentialsKey -> *aws.CredentialsCache
}

// DefaultCredentialsCacheSize bounds how many enterprises' credentials are held at
// once. An evicted enterprise costs one AssumeRole on its next formation.
const DefaultCredentialsCacheSize = 1024

// NewBedrockBroker builds the broker over real STS. tokens supplies the serving
// identity's Google token (gcpidtoken.Fetcher in production); stsRegion is the STS
// regional endpoint both hops use.
func NewBedrockBroker(brokerRoleARN, stsRegion string, tokens stscreds.IdentityTokenRetriever) (*BedrockBroker, error) {
	if brokerRoleARN == "" || tokens == nil {
		return nil, fmt.Errorf("byomodel: a broker role and an identity token source are required")
	}
	// The web-identity hop is unsigned: the token IS the credential.
	webCfg := aws.Config{Region: stsRegion, Credentials: aws.AnonymousCredentials{}}
	web := stscreds.NewWebIdentityRoleProvider(sts.NewFromConfig(webCfg), brokerRoleARN, tokens,
		func(o *stscreds.WebIdentityRoleOptions) { o.RoleSessionName = brokerSessionName })
	b, err := newBedrockBroker(web, func(p aws.CredentialsProvider) stscreds.AssumeRoleAPIClient {
		return sts.NewFromConfig(aws.Config{Region: stsRegion, Credentials: p})
	}, DefaultCredentialsCacheSize)
	if err != nil {
		return nil, err
	}
	b.principal = brokerRoleARN
	return b, nil
}

// Principal is the AWS principal a customer's role must trust.
func (b *BedrockBroker) Principal() string { return b.principal }

// newBedrockBroker is the constructor tests drive: broker is the web-identity
// provider, and signedBy builds an AssumeRole client signed with given credentials.
func newBedrockBroker(broker aws.CredentialsProvider, signedBy func(aws.CredentialsProvider) stscreds.AssumeRoleAPIClient, size int) (*BedrockBroker, error) {
	cache, err := simplelru.NewLRU(size, nil)
	if err != nil {
		return nil, fmt.Errorf("byomodel: credentials cache: %w", err)
	}
	return &BedrockBroker{
		assume: signedBy(aws.NewCredentialsCache(broker, func(o *aws.CredentialsCacheOptions) { o.ExpiryWindow = refreshWindow })),
		cache:  cache,
	}, nil
}

type credentialsKey struct{ enterpriseID, roleARN, externalID string }

// Credentials returns the credentials provider for one enterprise's role.
//
// Cached per (enterprise, role, external ID), so a changed role is a new entry
// rather than a stale reuse, and each entry is an aws.CredentialsCache: the role is
// assumed once and its credentials are reused until refreshWindow before expiry.
//
// The cache is returned as itself so a caller that learns the role refused them
// can Invalidate it (see cognition.BedrockModel.OnAccessDenied).
func (b *BedrockBroker) Credentials(enterpriseID, roleARN, externalID string) *aws.CredentialsCache {
	k := credentialsKey{enterpriseID, roleARN, externalID}
	b.mu.Lock()
	defer b.mu.Unlock()
	if v, ok := b.cache.Get(k); ok {
		return v.(*aws.CredentialsCache)
	}
	p := stscreds.NewAssumeRoleProvider(b.assume, roleARN, func(o *stscreds.AssumeRoleOptions) {
		o.ExternalID = aws.String(externalID)
		o.RoleSessionName = SessionName(enterpriseID)
		o.Duration = customerSessionDuration
	})
	c := aws.NewCredentialsCache(accessClassified{p: p, roleARN: roleARN}, func(o *aws.CredentialsCacheOptions) {
		o.ExpiryWindow = refreshWindow
	})
	b.cache.Add(k, c)
	return c
}

// accessClassified marks a refused role assumption as cognition.ErrModelAccessDenied,
// so the model layer reports it as the access step failing (design D8) and does not
// spend its retry on it.
type accessClassified struct {
	p       aws.CredentialsProvider
	roleARN string
}

func (a accessClassified) Retrieve(ctx context.Context) (aws.Credentials, error) {
	c, err := a.p.Retrieve(ctx)
	if err == nil {
		return c, nil
	}
	var ae smithy.APIError
	if errors.As(err, &ae) {
		switch ae.ErrorCode() {
		case "AccessDenied", "AccessDeniedException", "InvalidIdentityToken", "IDPRejectedClaim",
			"ExpiredTokenException", "RegionDisabledException", "MalformedPolicyDocument", "ValidationError":
			return aws.Credentials{}, fmt.Errorf("%w: could not assume role %s: %s: %s",
				cognition.ErrModelAccessDenied, a.roleARN, ae.ErrorCode(), ae.ErrorMessage())
		}
	}
	return aws.Credentials{}, fmt.Errorf("byomodel: assume role %s: %w", a.roleARN, err)
}
