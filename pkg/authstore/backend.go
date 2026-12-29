package authstore

import (
	"context"
	"time"

	"github.com/alphauslabs/jennah/pkg/authz"
	"github.com/alphauslabs/jennah/pkg/entitlements"
)

// Backend is the backend-neutral interface for Jennah's core control-plane
// identity, RBAC, credential, vocabulary, formation-model, and tier store.
// Both the Cloud Spanner Store and internal/authstore/postgres.Store implement
// Backend and are verified against internal/authstore/conformance.
type Backend interface {
	SetTouchCoalesceWindow(d time.Duration)

	// Accounts, enterprises, and memberships.
	UpsertAccount(ctx context.Context, in UpsertInput) (*Account, error)
	RoleFor(ctx context.Context, userID, enterpriseID string) (string, error)
	RoleForCached(ctx context.Context, userID, enterpriseID string) (string, error)
	TrialEndsAtFor(ctx context.Context, enterpriseID string) (time.Time, error)
	EntitlementFor(ctx context.Context, enterpriseID string) (EnterpriseEntitlement, error)
	SetTrialEndsAt(ctx context.Context, enterpriseID string, deadline time.Time) (time.Time, error)
	DeleteEnterprise(ctx context.Context, enterpriseID string) (EnterpriseDeletion, error)
	UserInfo(ctx context.Context, userID string) (*UserInfo, error)
	MembershipsFor(ctx context.Context, userID string) ([]Membership, error)
	UpdateEnterpriseName(ctx context.Context, enterpriseID, name string) error
	EnterpriseName(ctx context.Context, enterpriseID string) string
	RootUserID(ctx context.Context, enterpriseID string) (string, error)
	UserByEmail(ctx context.Context, email string) (string, error)
	TouchEnterprise(ctx context.Context, enterpriseID string)
	LastActiveFor(ctx context.Context, enterpriseID string) (time.Time, error)

	// Invitations, member roster, and root ownership transfer.
	InviteMember(ctx context.Context, in InviteInput) (*Invitation, error)
	ListInvitations(ctx context.Context, enterpriseID string) ([]*Invitation, error)
	RevokeInvitation(ctx context.Context, enterpriseID, invitationID string) error
	AcceptInvitation(ctx context.Context, tokenHash, callerUserID string, now time.Time) (inv *Invitation, alreadyMember bool, err error)
	CountPendingInvitations(ctx context.Context, enterpriseID string, now time.Time) (int64, error)
	ListMembers(ctx context.Context, enterpriseID string) ([]*Member, error)
	CountMembers(ctx context.Context, enterpriseID string) (int64, error)
	ChangeMemberRole(ctx context.Context, enterpriseID, targetUserID, role string) error
	RemoveMember(ctx context.Context, enterpriseID, targetUserID string, now time.Time) error
	TransferRoot(ctx context.Context, enterpriseID, callerUserID, newRootUserID string) error
	ForceTransferRoot(ctx context.Context, enterpriseID, newRootUserID string, allowNonMember bool) error

	// Verified email domains and explicit domain team join.
	AddEnterpriseDomain(ctx context.Context, enterpriseID, domain, createdByUserID string) (*EnterpriseDomain, error)
	GetEnterpriseDomain(ctx context.Context, enterpriseID, domainID string) (*EnterpriseDomain, error)
	MarkEnterpriseDomainVerified(ctx context.Context, enterpriseID, domainID string) (*EnterpriseDomain, error)
	ListEnterpriseDomains(ctx context.Context, enterpriseID string) ([]*EnterpriseDomain, error)
	RemoveEnterpriseDomain(ctx context.Context, enterpriseID, domainID string) error
	ListJoinableEnterprises(ctx context.Context, userID string, now time.Time) ([]*JoinableEnterprise, error)
	JoinEnterpriseByDomain(ctx context.Context, userID, enterpriseID string, now time.Time) (role string, err error)

	// Custom RBAC roles and live grant resolution.
	CreateRole(ctx context.Context, enterpriseID, name string, perms []string, selectors map[authz.Namespace][]string) (*Role, error)
	UpdateRole(ctx context.Context, enterpriseID, roleID string, upd RoleUpdate) (*Role, error)
	DeleteRole(ctx context.Context, enterpriseID, roleID string) error
	GetRole(ctx context.Context, enterpriseID, roleID string) (*Role, error)
	GetRoleByName(ctx context.Context, enterpriseID, name string) (*Role, error)
	ListRoles(ctx context.Context, enterpriseID string) ([]*Role, error)
	ResolveForUser(ctx context.Context, userID, enterpriseID string) (authz.Grant, error)

	// Sessions, OAuth flow state, and CLI device grants.
	CreateSession(ctx context.Context, tokenHash, userID, enterpriseID string, expiresAt time.Time) error
	VerifySession(ctx context.Context, tokenHash string, now time.Time) (*Session, error)
	RevokeSession(ctx context.Context, tokenHash string, now time.Time) error
	RotateSession(ctx context.Context, oldHash, newHash, enterpriseID string, now time.Time) error
	CreateOAuthState(ctx context.Context, key, payload []byte, ttl time.Duration, now time.Time) (string, error)
	ConsumeOAuthState(ctx context.Context, key []byte, stateID string, now time.Time) ([]byte, error)
	CreateDeviceGrant(ctx context.Context, provider string, ttl time.Duration, now time.Time) (deviceCode, userCode string, err error)
	ApproveDeviceGrant(ctx context.Context, key []byte, userCode string, payload []byte, now time.Time) error
	PollDeviceGrant(ctx context.Context, key []byte, deviceCode string, now time.Time) (grantStatus string, payload []byte, err error)

	// API keys.
	CreateAPIKey(ctx context.Context, in CreateAPIKeyInput) (*APIKey, error)
	GetAPIKey(ctx context.Context, keyID string) (*APIKey, error)
	ListAPIKeys(ctx context.Context, enterpriseID string) ([]*APIKey, error)
	RevokeAPIKey(ctx context.Context, enterpriseID, keyID string, now time.Time) (time.Time, error)
	ResolveAPIKey(ctx context.Context, keyHash string, now time.Time) (*ResolvedAPIKey, error)
	ResolveAPIKeyByID(ctx context.Context, keyID string, now time.Time) (*ResolvedAPIKey, error)
	CountActiveAPIKeys(ctx context.Context, enterpriseID string, now time.Time) (int64, error)
	TouchAPIKey(ctx context.Context, keyID string)

	// Tier provenance and lexical flags.
	SetTier(ctx context.Context, enterpriseID string, in TierChange) (TierChangeResult, error)
	// GatewayGraceStart returns when the enterprise's plan stopped including the
	// agent gateway (gateway-in-trial), or the zero time when that is unknown.
	GatewayGraceStart(ctx context.Context, enterpriseID string) (time.Time, error)
	TransitionTimeBounded(ctx context.Context, enterpriseID string, from, to entitlements.Tier) (bool, error)
	LapsedUnownedTrials(ctx context.Context, now time.Time, limit int) ([]string, error)
	TierOwnershipFor(ctx context.Context, enterpriseID string) (TierOwnership, error)
	CancelSubscription(ctx context.Context, enterpriseID, source string, orderingToken int64) (TierChangeResult, error)
	AccessTokenSuperseded(enterpriseID string, issuedAt time.Time) bool
	SetLexicalEnabled(ctx context.Context, enterpriseID string, enabled bool) (time.Time, error)
	SetLexicalReady(ctx context.Context, enterpriseID string, ready bool) (time.Time, error)
	LexicalEnabledAt(ctx context.Context, enterpriseID string) (enabledAt, readyAt time.Time, err error)

	// Memory vocabularies.
	DeclareVocabulary(ctx context.Context, entID, scopeID string, v Vocabulary) error
	RemoveVocabulary(ctx context.Context, entID, scopeID string) error
	GetVocabulary(ctx context.Context, entID, scopeID string) (Vocabulary, error)
	ResolveVocabulary(ctx context.Context, entID, scopeID string) (Vocabulary, bool, error)

	// BYO formation models.
	PrepareFormationModel(ctx context.Context, entID, provider string, serviceAccount func(context.Context) (string, error)) (FormationModelSetup, error)
	FormationModelSetup(ctx context.Context, entID, provider string) (FormationModelSetup, bool, error)
	FormationModel(ctx context.Context, entID string) (FormationModel, bool, error)
	SetFormationModel(ctx context.Context, m FormationModel, actorUserID string) (FormationModel, error)
	RemoveFormationModel(ctx context.Context, entID, actorUserID string) (bool, error)
	RemoveFormationModelReturning(ctx context.Context, entID, actorUserID string) (FormationModel, bool, error)
	AnthropicFormationKeys(ctx context.Context) (map[string]string, error)
	FormationModelChanges(ctx context.Context, entID string, limit int) ([]FormationModelChange, error)

	// Bundle grants.
	SetBundleGrant(ctx context.Context, in BundleGrantInput) (BundleGrant, error)
	RevokeBundleGrant(ctx context.Context, enterpriseID, grantID, by, reason string) error
	ListBundleGrants(ctx context.Context, enterpriseID string) ([]BundleGrant, error)
	BundleGrantsInEffect(ctx context.Context, enterpriseID string, t time.Time) ([]BundleGrant, error)
	BundleGrantsEndingBy(ctx context.Context, horizon time.Time) ([]BundleGrant, error)
	MarkBundleGrantAlerted(ctx context.Context, enterpriseID, grantID, step string) error

	// MCP OAuth 2.1 authorization server storage.
	UpsertOAuthClient(ctx context.Context, c *OAuthClient) error
	GetOAuthClient(ctx context.Context, clientID string) (*OAuthClient, error)
	PruneUnusedOAuthClients(ctx context.Context, olderThan time.Time, limit int) (int64, error)
	CreateOAuthAuthRequest(ctx context.Context, r *OAuthAuthRequest) error
	GetOAuthAuthRequest(ctx context.Context, requestID string) (*OAuthAuthRequest, error)
	ApproveOAuthAuthRequest(ctx context.Context, requestID string, g *OAuthGrant, codeHash string, codeExpiresAt, now time.Time) error
	DenyOAuthAuthRequest(ctx context.Context, requestID string, now time.Time) (*OAuthAuthRequest, error)
	ConsumeOAuthCode(ctx context.Context, codeHash, clientID, redirectURI string, now time.Time) (*OAuthAuthRequest, *OAuthGrant, error)
	IssueOAuthTokens(ctx context.Context, access, refresh *OAuthToken) error
	ResolveOAuthAccessToken(ctx context.Context, tokenHash string, now time.Time) (*ResolvedOAuthAccessToken, error)
	TouchOAuthGrant(ctx context.Context, grantID string)
	RotateOAuthRefreshToken(ctx context.Context, oldHash, clientID string, newAccess, newRefresh *OAuthToken, now time.Time) (*OAuthGrant, error)
	RevokeOAuthToken(ctx context.Context, tokenHash string, now time.Time) error
	GetOAuthGrant(ctx context.Context, grantID string) (*OAuthGrant, error)
	ListOAuthGrants(ctx context.Context, userID, enterpriseID string, includeEnterprise bool) ([]*OAuthGrant, error)
	RevokeOAuthGrant(ctx context.Context, enterpriseID, grantID string, now time.Time) (time.Time, error)
}

var _ Backend = (*Store)(nil)

// Shared pure-Go helpers exported for alternative storage drivers (such as
// internal/authstore/postgres) so validation, grant expansion, and token codes
// stay identical across backends.

// IsGrantableRole reports whether role may be granted via invite or role change.
func IsGrantableRole(r string) bool { return isGrantableRole(r) }

// TierOrTrial maps an empty stored tier string to entitlements.TierTrial.
func TierOrTrial(stored string) entitlements.Tier { return tierOrTrial(stored) }

// ValidateRoleName trims and validates a custom role name.
func ValidateRoleName(name string) (string, error) { return validateRoleName(name) }

// ValidatePermissions checks that every permission is in the catalog.
func ValidatePermissions(perms []string) error { return validatePermissions(perms) }

// ValidateSelectors validates per-namespace selector sets.
func ValidateSelectors(selectors map[authz.Namespace][]string) error {
	return validateSelectors(selectors)
}

// SelectorGrants builds an authz.SelectorGrants from per-namespace slices.
func SelectorGrants(agentSels, datasetSels, subjectSels []string) authz.SelectorGrants {
	return selectorGrants(agentSels, datasetSels, subjectSels)
}

// NewExternalID generates a random 52-char base32 AWS sts:ExternalId value.
func NewExternalID() (string, error) { return newExternalID() }

// NewUserCode generates a human-typeable device-grant user code (XXXX-XXXX).
func NewUserCode() (string, error) { return newUserCode() }

// ValidateBundleGrantInput validates a BundleGrantInput before persistence.
func ValidateBundleGrantInput(in BundleGrantInput) error { return in.validate() }
