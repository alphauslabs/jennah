package authstore

import (
	"context"
	"errors"
	"time"

	"cloud.google.com/go/spanner"
	"github.com/alphauslabs/jennah/pkg/entitlements"
	"github.com/golang/glog"
	"google.golang.org/api/iterator"
	"google.golang.org/grpc/codes"
)

// OAuth token kind constants stored in OAuthTokens.Kind.
const (
	OAuthTokenKindAccess  = "access"
	OAuthTokenKindRefresh = "refresh"
)

// Sentinel errors for OAuth 2.1 authorization server persistence.
var (
	ErrOAuthClientNotFound  = errors.New("oauth client not found")
	ErrOAuthRequestNotFound = errors.New("oauth authorization request not found")
	ErrOAuthRequestExpired  = errors.New("oauth authorization request expired")
	ErrOAuthRequestConsumed = errors.New("oauth authorization request already consumed")
	ErrOAuthCodeInvalid     = errors.New("oauth authorization code invalid")
	ErrOAuthTokenInvalid    = errors.New("oauth token invalid")
	ErrOAuthTokenReused     = errors.New("oauth refresh token reused")
	ErrOAuthGrantNotFound   = errors.New("oauth grant not found")
)

// OAuthClient stores an RFC 7591 dynamically registered client or a cached
// Client ID Metadata Document (CIMD) client.
type OAuthClient struct {
	ClientID         string
	ClientSecretHash string
	ClientName       string
	ClientURI        string
	RedirectURIs     []string
	TokenAuthMethod  string
	IsCIMD           bool
	CreatedAt        time.Time
	LastUsedAt       time.Time
}

// OAuthAuthRequest stores a pending authorization request and its issued
// single-use authorization code hash.
type OAuthAuthRequest struct {
	RequestID           string
	ClientID            string
	RedirectURI         string
	CodeChallenge       string
	CodeChallengeMethod string
	State               string
	Resource            string
	Scope               string
	CodeHash            string
	GrantID             string
	ExpiresAt           time.Time
	ConsumedAt          time.Time
	CreatedAt           time.Time
}

// OAuthGrant stores a user-consented delegated grant binding an external MCP
// client to an enterprise, permission bounds, selector reach, and pinned write
// targets.
type OAuthGrant struct {
	GrantID            string
	UserID             string
	EnterpriseID       string
	ClientID           string
	ClientName         string
	Scopes             []string
	AgentSelectors     []string
	DatasetSelectors   []string
	SubjectSelectors   []string
	MemoryScope        string
	Approvers          []string
	Quorum             string
	ApprovalTTLSeconds int64
	Resource           string
	CreatedAt          time.Time
	LastUsedAt         time.Time
	RevokedAt          time.Time
}

// OAuthToken stores a hashed access or refresh token linked to an OAuthGrant.
type OAuthToken struct {
	TokenHash string
	GrantID   string
	Kind      string
	FamilyID  string
	ExpiresAt time.Time
	RotatedAt time.Time
	RevokedAt time.Time
	CreatedAt time.Time
}

// ResolvedOAuthAccessToken is the validated grant and live enterprise
// entitlement state returned on bearer authentication of a jennah_oat_ token.
type ResolvedOAuthAccessToken struct {
	Grant       *OAuthGrant
	Tier        entitlements.Tier
	TrialEndsAt time.Time
}

var oauthClientColumns = []string{
	"ClientId", "ClientSecretHash", "ClientName", "ClientUri",
	"RedirectUris", "TokenAuthMethod", "IsCIMD", "CreatedAt", "LastUsedAt",
}

var oauthAuthRequestColumns = []string{
	"RequestId", "ClientId", "RedirectUri", "CodeChallenge", "CodeChallengeMethod",
	"State", "Resource", "Scope", "CodeHash", "GrantId", "ExpiresAt", "ConsumedAt", "CreatedAt",
}

var oauthGrantColumns = []string{
	"GrantId", "UserId", "EnterpriseId", "ClientId", "ClientName",
	"Scopes", "AgentSelectors", "DatasetSelectors", "SubjectSelectors",
	"MemoryScope", "Approvers", "Quorum", "ApprovalTTLSeconds",
	"Resource", "CreatedAt", "LastUsedAt", "RevokedAt",
}

func scanOAuthClient(row *spanner.Row) (*OAuthClient, error) {
	var (
		c          OAuthClient
		secretHash spanner.NullString
		name       spanner.NullString
		uri        spanner.NullString
		redirects  []string
		lastUsed   spanner.NullTime
	)
	if err := row.Columns(
		&c.ClientID, &secretHash, &name, &uri,
		&redirects, &c.TokenAuthMethod, &c.IsCIMD, &c.CreatedAt, &lastUsed,
	); err != nil {
		return nil, err
	}
	c.ClientSecretHash = secretHash.StringVal
	c.ClientName = name.StringVal
	c.ClientURI = uri.StringVal
	c.RedirectURIs = redirects
	if lastUsed.Valid {
		c.LastUsedAt = lastUsed.Time
	}
	return &c, nil
}

func scanOAuthAuthRequest(row *spanner.Row) (*OAuthAuthRequest, error) {
	var (
		r          OAuthAuthRequest
		state      spanner.NullString
		resource   spanner.NullString
		scope      spanner.NullString
		codeHash   spanner.NullString
		grantID    spanner.NullString
		consumedAt spanner.NullTime
	)
	if err := row.Columns(
		&r.RequestID, &r.ClientID, &r.RedirectURI, &r.CodeChallenge, &r.CodeChallengeMethod,
		&state, &resource, &scope, &codeHash, &grantID, &r.ExpiresAt, &consumedAt, &r.CreatedAt,
	); err != nil {
		return nil, err
	}
	r.State = state.StringVal
	r.Resource = resource.StringVal
	r.Scope = scope.StringVal
	r.CodeHash = codeHash.StringVal
	r.GrantID = grantID.StringVal
	if consumedAt.Valid {
		r.ConsumedAt = consumedAt.Time
	}
	return &r, nil
}

func scanOAuthGrant(row *spanner.Row) (*OAuthGrant, error) {
	var (
		g          OAuthGrant
		clientName spanner.NullString
		scopes     []string
		agents     []string
		datasets   []string
		subjects   []string
		memScope   spanner.NullString
		approvers  []string
		quorum     spanner.NullString
		ttlSec     spanner.NullInt64
		resource   spanner.NullString
		lastUsed   spanner.NullTime
		revokedAt  spanner.NullTime
	)
	if err := row.Columns(
		&g.GrantID, &g.UserID, &g.EnterpriseID, &g.ClientID, &clientName,
		&scopes, &agents, &datasets, &subjects,
		&memScope, &approvers, &quorum, &ttlSec,
		&resource, &g.CreatedAt, &lastUsed, &revokedAt,
	); err != nil {
		return nil, err
	}
	g.ClientName = clientName.StringVal
	g.Scopes = scopes
	g.AgentSelectors = agents
	g.DatasetSelectors = datasets
	g.SubjectSelectors = subjects
	g.MemoryScope = memScope.StringVal
	g.Approvers = approvers
	g.Quorum = quorum.StringVal
	if ttlSec.Valid {
		g.ApprovalTTLSeconds = ttlSec.Int64
	}
	g.Resource = resource.StringVal
	if lastUsed.Valid {
		g.LastUsedAt = lastUsed.Time
	}
	if revokedAt.Valid {
		g.RevokedAt = revokedAt.Time
	}
	return &g, nil
}

func nullString(s string) spanner.NullString {
	if s == "" {
		return spanner.NullString{}
	}
	return spanner.NullString{StringVal: s, Valid: true}
}

func nullStringSlice(ss []string) []string {
	if len(ss) == 0 {
		return nil
	}
	out := make([]string, len(ss))
	copy(out, ss)
	return out
}

func nullInt64(v int64) spanner.NullInt64 {
	if v == 0 {
		return spanner.NullInt64{}
	}
	return spanner.NullInt64{Int64: v, Valid: true}
}

// UpsertOAuthClient inserts or updates an OAuth client record.
func (s *Store) UpsertOAuthClient(ctx context.Context, c *OAuthClient) error {
	now := c.CreatedAt
	if now.IsZero() {
		now = time.Now().UTC()
	}
	lastUsed := c.LastUsedAt
	if lastUsed.IsZero() {
		lastUsed = now
	}
	_, err := s.sc.ReadWriteTransaction(ctx, func(ctx context.Context, tx *spanner.ReadWriteTransaction) error {
		return tx.BufferWrite([]*spanner.Mutation{
			spanner.InsertOrUpdateMap("OAuthClients", map[string]any{
				"ClientId":         c.ClientID,
				"ClientSecretHash": nullString(c.ClientSecretHash),
				"ClientName":       nullString(c.ClientName),
				"ClientUri":        nullString(c.ClientURI),
				"RedirectUris":     nullStringSlice(c.RedirectURIs),
				"TokenAuthMethod":  c.TokenAuthMethod,
				"IsCIMD":           c.IsCIMD,
				"CreatedAt":        spanner.CommitTimestamp,
				"LastUsedAt":       lastUsed.UTC(),
			}),
		})
	})
	return err
}

// GetOAuthClient loads an OAuth client by ID.
func (s *Store) GetOAuthClient(ctx context.Context, clientID string) (*OAuthClient, error) {
	row, err := s.sc.Single().ReadRow(ctx, "OAuthClients", spanner.Key{clientID}, oauthClientColumns)
	if spanner.ErrCode(err) == codes.NotFound {
		return nil, ErrOAuthClientNotFound
	}
	if err != nil {
		return nil, err
	}
	return scanOAuthClient(row)
}

// PruneUnusedOAuthClients deletes DCR clients older than olderThan that have no
// associated grants.
func (s *Store) PruneUnusedOAuthClients(ctx context.Context, olderThan time.Time, limit int) (int64, error) {
	if limit <= 0 {
		limit = 100
	}
	var deleted int64
	_, err := s.sc.ReadWriteTransaction(ctx, func(ctx context.Context, tx *spanner.ReadWriteTransaction) error {
		stmt := spanner.Statement{
			SQL: `SELECT c.ClientId
				FROM OAuthClients c
				WHERE c.IsCIMD = FALSE
				  AND ((c.LastUsedAt IS NOT NULL AND c.LastUsedAt < @cutoff)
				       OR (c.LastUsedAt IS NULL AND c.CreatedAt < @cutoff))
				  AND NOT EXISTS (
				      SELECT 1 FROM OAuthGrants g WHERE g.ClientId = c.ClientId
				  )
				LIMIT @lim`,
			Params: map[string]any{"cutoff": olderThan.UTC(), "lim": int64(limit)},
		}
		iter := tx.Query(ctx, stmt)
		defer iter.Stop()
		var muts []*spanner.Mutation
		for {
			row, err := iter.Next()
			if err == iterator.Done {
				break
			}
			if err != nil {
				return err
			}
			var id string
			if err := row.Columns(&id); err != nil {
				return err
			}
			muts = append(muts, spanner.Delete("OAuthClients", spanner.Key{id}))
		}
		deleted = int64(len(muts))
		if len(muts) == 0 {
			return nil
		}
		return tx.BufferWrite(muts)
	})
	if err != nil {
		return 0, err
	}
	return deleted, nil
}

// CreateOAuthAuthRequest persists a pending OAuth authorization request.
func (s *Store) CreateOAuthAuthRequest(ctx context.Context, r *OAuthAuthRequest) error {
	return s.apply(ctx, "CreateOAuthAuthRequest", []*spanner.Mutation{
		spanner.InsertMap("OAuthAuthRequests", map[string]any{
			"RequestId":           r.RequestID,
			"ClientId":            r.ClientID,
			"RedirectUri":         r.RedirectURI,
			"CodeChallenge":       r.CodeChallenge,
			"CodeChallengeMethod": r.CodeChallengeMethod,
			"State":               nullString(r.State),
			"Resource":            nullString(r.Resource),
			"Scope":               nullString(r.Scope),
			"ExpiresAt":           r.ExpiresAt.UTC(),
			"CreatedAt":           spanner.CommitTimestamp,
		}),
	})
}

// GetOAuthAuthRequest loads an OAuth authorization request by ID.
func (s *Store) GetOAuthAuthRequest(ctx context.Context, requestID string) (*OAuthAuthRequest, error) {
	row, err := s.sc.Single().ReadRow(ctx, "OAuthAuthRequests", spanner.Key{requestID}, oauthAuthRequestColumns)
	if spanner.ErrCode(err) == codes.NotFound {
		return nil, ErrOAuthRequestNotFound
	}
	if err != nil {
		return nil, err
	}
	return scanOAuthAuthRequest(row)
}

// ApproveOAuthAuthRequest atomically creates the grant and attaches a single-use
// authorization code hash to the pending request.
func (s *Store) ApproveOAuthAuthRequest(ctx context.Context, requestID string, g *OAuthGrant, codeHash string, codeExpiresAt, now time.Time) error {
	_, err := s.sc.ReadWriteTransaction(ctx, func(ctx context.Context, tx *spanner.ReadWriteTransaction) error {
		row, err := tx.ReadRow(ctx, "OAuthAuthRequests", spanner.Key{requestID}, oauthAuthRequestColumns)
		if spanner.ErrCode(err) == codes.NotFound {
			return ErrOAuthRequestNotFound
		}
		if err != nil {
			return err
		}
		req, err := scanOAuthAuthRequest(row)
		if err != nil {
			return err
		}
		if !req.ConsumedAt.IsZero() || req.CodeHash != "" {
			return ErrOAuthRequestConsumed
		}
		if !now.Before(req.ExpiresAt) {
			return ErrOAuthRequestExpired
		}
		return tx.BufferWrite([]*spanner.Mutation{
			spanner.InsertMap("OAuthGrants", map[string]any{
				"GrantId":            g.GrantID,
				"UserId":             g.UserID,
				"EnterpriseId":       g.EnterpriseID,
				"ClientId":           g.ClientID,
				"ClientName":         nullString(g.ClientName),
				"Scopes":             nullStringSlice(g.Scopes),
				"AgentSelectors":     nullStringSlice(g.AgentSelectors),
				"DatasetSelectors":   nullStringSlice(g.DatasetSelectors),
				"SubjectSelectors":   nullStringSlice(g.SubjectSelectors),
				"MemoryScope":        nullString(g.MemoryScope),
				"Approvers":          nullStringSlice(g.Approvers),
				"Quorum":             nullString(g.Quorum),
				"ApprovalTTLSeconds": nullInt64(g.ApprovalTTLSeconds),
				"Resource":           nullString(g.Resource),
				"CreatedAt":          spanner.CommitTimestamp,
			}),
			spanner.UpdateMap("OAuthAuthRequests", map[string]any{
				"RequestId": requestID,
				"CodeHash":  codeHash,
				"GrantId":   g.GrantID,
				"ExpiresAt": codeExpiresAt.UTC(),
			}),
			spanner.UpdateMap("OAuthClients", map[string]any{
				"ClientId":   req.ClientID,
				"LastUsedAt": now.UTC(),
			}),
		})
	})
	return err
}

// DenyOAuthAuthRequest marks a pending authorization request consumed with no grant.
func (s *Store) DenyOAuthAuthRequest(ctx context.Context, requestID string, now time.Time) (*OAuthAuthRequest, error) {
	var out *OAuthAuthRequest
	_, err := s.sc.ReadWriteTransaction(ctx, func(ctx context.Context, tx *spanner.ReadWriteTransaction) error {
		row, err := tx.ReadRow(ctx, "OAuthAuthRequests", spanner.Key{requestID}, oauthAuthRequestColumns)
		if spanner.ErrCode(err) == codes.NotFound {
			return ErrOAuthRequestNotFound
		}
		if err != nil {
			return err
		}
		req, err := scanOAuthAuthRequest(row)
		if err != nil {
			return err
		}
		if !req.ConsumedAt.IsZero() || req.CodeHash != "" {
			return ErrOAuthRequestConsumed
		}
		if !now.Before(req.ExpiresAt) {
			return ErrOAuthRequestExpired
		}
		out = req
		return tx.BufferWrite([]*spanner.Mutation{
			spanner.UpdateMap("OAuthAuthRequests", map[string]any{
				"RequestId":  requestID,
				"ConsumedAt": now.UTC(),
			}),
		})
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// revokeGrantAndTokensTx revokes a grant and all of its unrevoked tokens inside tx.
func revokeGrantAndTokensTx(ctx context.Context, tx *spanner.ReadWriteTransaction, grantID string, now time.Time) error {
	nowUTC := now.UTC()
	muts := []*spanner.Mutation{
		spanner.UpdateMap("OAuthGrants", map[string]any{
			"GrantId":   grantID,
			"RevokedAt": nowUTC,
		}),
	}
	stmt := spanner.Statement{
		SQL: `SELECT TokenHash FROM OAuthTokens
			WHERE GrantId = @grantId AND RevokedAt IS NULL`,
		Params: map[string]any{"grantId": grantID},
	}
	iter := tx.Query(ctx, stmt)
	defer iter.Stop()
	for {
		row, err := iter.Next()
		if err == iterator.Done {
			break
		}
		if err != nil {
			return err
		}
		var hash string
		if err := row.Columns(&hash); err != nil {
			return err
		}
		muts = append(muts, spanner.UpdateMap("OAuthTokens", map[string]any{
			"TokenHash": hash,
			"RevokedAt": nowUTC,
		}))
	}
	return tx.BufferWrite(muts)
}

// ConsumeOAuthCode atomically consumes a single-use authorization code and
// returns its request and grant. Replaying an already-consumed code revokes the
// grant and all of its tokens, commits that revocation, and returns
// ErrOAuthCodeInvalid.
func (s *Store) ConsumeOAuthCode(ctx context.Context, codeHash, clientID, redirectURI string, now time.Time) (*OAuthAuthRequest, *OAuthGrant, error) {
	var (
		outReq  *OAuthAuthRequest
		outGr   *OAuthGrant
		invalid bool
	)
	_, err := s.sc.ReadWriteTransaction(ctx, func(ctx context.Context, tx *spanner.ReadWriteTransaction) error {
		outReq, outGr, invalid = nil, nil, false
		stmt := spanner.Statement{
			SQL: `SELECT ` + joinCols(oauthAuthRequestColumns) + `
				FROM OAuthAuthRequests@{FORCE_INDEX=OAuthAuthRequestsByCodeHash,spanner_emulator.disable_query_null_filtered_index_check=true}
				WHERE CodeHash = @codeHash`,
			Params: map[string]any{"codeHash": codeHash},
		}
		iter := tx.Query(ctx, stmt)
		row, err := iter.Next()
		iter.Stop()
		if err == iterator.Done {
			invalid = true
			return nil
		}
		if err != nil {
			return err
		}
		req, err := scanOAuthAuthRequest(row)
		if err != nil {
			return err
		}
		if req.GrantID == "" {
			invalid = true
			return nil
		}
		if !req.ConsumedAt.IsZero() {
			// Authorization code replay: revoke the grant and commit the revocation.
			invalid = true
			return revokeGrantAndTokensTx(ctx, tx, req.GrantID, now)
		}
		if !now.Before(req.ExpiresAt) || req.ClientID != clientID || req.RedirectURI != redirectURI {
			invalid = true
			if err := tx.BufferWrite([]*spanner.Mutation{
				spanner.UpdateMap("OAuthAuthRequests", map[string]any{
					"RequestId":  req.RequestID,
					"ConsumedAt": now.UTC(),
				}),
			}); err != nil {
				return err
			}
			if req.ClientID != clientID || req.RedirectURI != redirectURI {
				return revokeGrantAndTokensTx(ctx, tx, req.GrantID, now)
			}
			return nil
		}
		gRow, err := tx.ReadRow(ctx, "OAuthGrants", spanner.Key{req.GrantID}, oauthGrantColumns)
		if spanner.ErrCode(err) == codes.NotFound {
			invalid = true
			return nil
		}
		if err != nil {
			return err
		}
		g, err := scanOAuthGrant(gRow)
		if err != nil {
			return err
		}
		if !g.RevokedAt.IsZero() {
			invalid = true
			return nil
		}
		if err := tx.BufferWrite([]*spanner.Mutation{
			spanner.UpdateMap("OAuthAuthRequests", map[string]any{
				"RequestId":  req.RequestID,
				"ConsumedAt": now.UTC(),
			}),
		}); err != nil {
			return err
		}
		outReq = req
		outGr = g
		return nil
	})
	if err != nil {
		return nil, nil, err
	}
	if invalid {
		return nil, nil, ErrOAuthCodeInvalid
	}
	return outReq, outGr, nil
}

// IssueOAuthTokens inserts an access token and optional refresh token atomically.
func (s *Store) IssueOAuthTokens(ctx context.Context, access, refresh *OAuthToken) error {
	var muts []*spanner.Mutation
	if access != nil {
		muts = append(muts, spanner.InsertMap("OAuthTokens", map[string]any{
			"TokenHash": access.TokenHash,
			"GrantId":   access.GrantID,
			"Kind":      access.Kind,
			"FamilyId":  access.FamilyID,
			"ExpiresAt": access.ExpiresAt.UTC(),
			"CreatedAt": spanner.CommitTimestamp,
		}))
	}
	if refresh != nil {
		muts = append(muts, spanner.InsertMap("OAuthTokens", map[string]any{
			"TokenHash": refresh.TokenHash,
			"GrantId":   refresh.GrantID,
			"Kind":      refresh.Kind,
			"FamilyId":  refresh.FamilyID,
			"ExpiresAt": refresh.ExpiresAt.UTC(),
			"CreatedAt": spanner.CommitTimestamp,
		}))
	}
	if len(muts) == 0 {
		return nil
	}
	return s.apply(ctx, "IssueOAuthTokens", muts)
}

// ResolveOAuthAccessToken validates a jennah_oat_ token hash and returns its
// grant together with the enterprise's live tier and trial deadline.
func (s *Store) ResolveOAuthAccessToken(ctx context.Context, tokenHash string, now time.Time) (*ResolvedOAuthAccessToken, error) {
	ro := s.sc.ReadOnlyTransaction()
	defer ro.Close()

	tRow, err := ro.ReadRow(ctx, "OAuthTokens", spanner.Key{tokenHash}, []string{"GrantId", "Kind", "ExpiresAt", "RevokedAt"})
	if spanner.ErrCode(err) == codes.NotFound {
		return nil, ErrOAuthTokenInvalid
	}
	if err != nil {
		return nil, err
	}
	var (
		grantID   string
		kind      string
		expiresAt time.Time
		revokedAt spanner.NullTime
	)
	if err := tRow.Columns(&grantID, &kind, &expiresAt, &revokedAt); err != nil {
		return nil, err
	}
	if kind != OAuthTokenKindAccess || revokedAt.Valid || !now.Before(expiresAt) {
		return nil, ErrOAuthTokenInvalid
	}

	gRow, err := ro.ReadRow(ctx, "OAuthGrants", spanner.Key{grantID}, oauthGrantColumns)
	if spanner.ErrCode(err) == codes.NotFound {
		return nil, ErrOAuthTokenInvalid
	}
	if err != nil {
		return nil, err
	}
	g, err := scanOAuthGrant(gRow)
	if err != nil {
		return nil, err
	}
	if !g.RevokedAt.IsZero() {
		return nil, ErrOAuthTokenInvalid
	}

	eRow, err := ro.ReadRow(ctx, "Enterprises", spanner.Key{g.EnterpriseID}, []string{"TrialEndsAt", "Tier"})
	if spanner.ErrCode(err) == codes.NotFound {
		return nil, ErrOAuthTokenInvalid
	}
	if err != nil {
		return nil, err
	}
	var (
		trialEndsAt spanner.NullTime
		tier        spanner.NullString
	)
	if err := eRow.Columns(&trialEndsAt, &tier); err != nil {
		return nil, err
	}
	out := &ResolvedOAuthAccessToken{
		Grant: g,
		Tier:  tierOrTrial(tier.StringVal),
	}
	if trialEndsAt.Valid {
		out.TrialEndsAt = trialEndsAt.Time
	}
	return out, nil
}

// TouchOAuthGrant records last use of an OAuth grant, coalesced per process.
func (s *Store) TouchOAuthGrant(ctx context.Context, grantID string) {
	now := time.Now()
	key := "oauth:" + grantID
	if v, ok := s.touchSeen.Load(key); ok && now.Sub(v.(time.Time)) < s.touchCoalesceWindow {
		return
	}
	s.touchSeen.Store(key, now)
	err := s.apply(ctx, "TouchOAuthGrant (async)", []*spanner.Mutation{
		spanner.UpdateMap("OAuthGrants", map[string]any{"GrantId": grantID, "LastUsedAt": now.UTC()}),
	})
	if err != nil && spanner.ErrCode(err) != codes.NotFound {
		glog.Warningf("TouchOAuthGrant (async) grant=%s: %v", grantID, err)
	}
}

// RotateOAuthRefreshToken rotates a refresh token and mints a new token pair.
// If oldHash was already rotated, it revokes the entire grant and all active
// tokens, commits the revocation, and returns ErrOAuthTokenReused.
func (s *Store) RotateOAuthRefreshToken(ctx context.Context, oldHash, clientID string, newAccess, newRefresh *OAuthToken, now time.Time) (*OAuthGrant, error) {
	var (
		outGr   *OAuthGrant
		reused  bool
		invalid bool
	)
	_, err := s.sc.ReadWriteTransaction(ctx, func(ctx context.Context, tx *spanner.ReadWriteTransaction) error {
		outGr, reused, invalid = nil, false, false
		tRow, err := tx.ReadRow(ctx, "OAuthTokens", spanner.Key{oldHash}, []string{"GrantId", "Kind", "FamilyId", "ExpiresAt", "RotatedAt", "RevokedAt"})
		if spanner.ErrCode(err) == codes.NotFound {
			invalid = true
			return nil
		}
		if err != nil {
			return err
		}
		var (
			grantID   string
			kind      string
			familyID  string
			expiresAt time.Time
			rotatedAt spanner.NullTime
			revokedAt spanner.NullTime
		)
		if err := tRow.Columns(&grantID, &kind, &familyID, &expiresAt, &rotatedAt, &revokedAt); err != nil {
			return err
		}
		if kind != OAuthTokenKindRefresh {
			invalid = true
			return nil
		}
		gRow, err := tx.ReadRow(ctx, "OAuthGrants", spanner.Key{grantID}, oauthGrantColumns)
		if spanner.ErrCode(err) == codes.NotFound {
			invalid = true
			return nil
		}
		if err != nil {
			return err
		}
		g, err := scanOAuthGrant(gRow)
		if err != nil {
			return err
		}
		if g.ClientID != clientID {
			invalid = true
			return nil
		}
		if rotatedAt.Valid {
			reused = true
			return revokeGrantAndTokensTx(ctx, tx, grantID, now)
		}
		if revokedAt.Valid || !g.RevokedAt.IsZero() || !now.Before(expiresAt) {
			invalid = true
			return nil
		}
		muts := []*spanner.Mutation{
			spanner.UpdateMap("OAuthTokens", map[string]any{
				"TokenHash": oldHash,
				"RotatedAt": now.UTC(),
			}),
			spanner.UpdateMap("OAuthGrants", map[string]any{
				"GrantId":    grantID,
				"LastUsedAt": now.UTC(),
			}),
		}
		if newAccess != nil {
			newAccess.GrantID = grantID
			newAccess.FamilyID = familyID
			muts = append(muts, spanner.InsertMap("OAuthTokens", map[string]any{
				"TokenHash": newAccess.TokenHash,
				"GrantId":   newAccess.GrantID,
				"Kind":      newAccess.Kind,
				"FamilyId":  newAccess.FamilyID,
				"ExpiresAt": newAccess.ExpiresAt.UTC(),
				"CreatedAt": spanner.CommitTimestamp,
			}))
		}
		if newRefresh != nil {
			newRefresh.GrantID = grantID
			newRefresh.FamilyID = familyID
			muts = append(muts, spanner.InsertMap("OAuthTokens", map[string]any{
				"TokenHash": newRefresh.TokenHash,
				"GrantId":   newRefresh.GrantID,
				"Kind":      newRefresh.Kind,
				"FamilyId":  newRefresh.FamilyID,
				"ExpiresAt": newRefresh.ExpiresAt.UTC(),
				"CreatedAt": spanner.CommitTimestamp,
			}))
		}
		if err := tx.BufferWrite(muts); err != nil {
			return err
		}
		outGr = g
		return nil
	})
	if err != nil {
		return nil, err
	}
	if reused {
		return nil, ErrOAuthTokenReused
	}
	if invalid {
		return nil, ErrOAuthTokenInvalid
	}
	return outGr, nil
}

// RevokeOAuthToken idempotently revokes the grant and token family associated
// with tokenHash. Unknown tokens return nil.
func (s *Store) RevokeOAuthToken(ctx context.Context, tokenHash string, now time.Time) error {
	_, err := s.sc.ReadWriteTransaction(ctx, func(ctx context.Context, tx *spanner.ReadWriteTransaction) error {
		tRow, err := tx.ReadRow(ctx, "OAuthTokens", spanner.Key{tokenHash}, []string{"GrantId"})
		if spanner.ErrCode(err) == codes.NotFound {
			return nil
		}
		if err != nil {
			return err
		}
		var grantID string
		if err := tRow.Columns(&grantID); err != nil {
			return err
		}
		return revokeGrantAndTokensTx(ctx, tx, grantID, now)
	})
	return err
}

// GetOAuthGrant loads a grant by ID.
func (s *Store) GetOAuthGrant(ctx context.Context, grantID string) (*OAuthGrant, error) {
	row, err := s.sc.Single().ReadRow(ctx, "OAuthGrants", spanner.Key{grantID}, oauthGrantColumns)
	if spanner.ErrCode(err) == codes.NotFound {
		return nil, ErrOAuthGrantNotFound
	}
	if err != nil {
		return nil, err
	}
	return scanOAuthGrant(row)
}

// ListOAuthGrants returns OAuth grants for userID within enterpriseID, or all
// grants in enterpriseID when includeEnterprise is true.
func (s *Store) ListOAuthGrants(ctx context.Context, userID, enterpriseID string, includeEnterprise bool) ([]*OAuthGrant, error) {
	var stmt spanner.Statement
	if includeEnterprise {
		stmt = spanner.Statement{
			SQL: `SELECT ` + joinCols(oauthGrantColumns) + `
				FROM OAuthGrants
				WHERE EnterpriseId = @entId
				ORDER BY CreatedAt DESC`,
			Params: map[string]any{"entId": enterpriseID},
		}
	} else {
		stmt = spanner.Statement{
			SQL: `SELECT ` + joinCols(oauthGrantColumns) + `
				FROM OAuthGrants
				WHERE UserId = @userId AND EnterpriseId = @entId
				ORDER BY CreatedAt DESC`,
			Params: map[string]any{"userId": userID, "entId": enterpriseID},
		}
	}
	iter := s.sc.Single().Query(ctx, stmt)
	defer iter.Stop()
	var out []*OAuthGrant
	for {
		row, err := iter.Next()
		if err == iterator.Done {
			break
		}
		if err != nil {
			return nil, err
		}
		g, err := scanOAuthGrant(row)
		if err != nil {
			return nil, err
		}
		out = append(out, g)
	}
	return out, nil
}

// RevokeOAuthGrant revokes a grant owned by enterpriseID and all of its tokens.
func (s *Store) RevokeOAuthGrant(ctx context.Context, enterpriseID, grantID string, now time.Time) (time.Time, error) {
	var revokedAt time.Time
	_, err := s.sc.ReadWriteTransaction(ctx, func(ctx context.Context, tx *spanner.ReadWriteTransaction) error {
		row, err := tx.ReadRow(ctx, "OAuthGrants", spanner.Key{grantID}, []string{"EnterpriseId", "RevokedAt"})
		if spanner.ErrCode(err) == codes.NotFound {
			return ErrOAuthGrantNotFound
		}
		if err != nil {
			return err
		}
		var (
			entID string
			rev   spanner.NullTime
		)
		if err := row.Columns(&entID, &rev); err != nil {
			return err
		}
		if entID != enterpriseID {
			return ErrOAuthGrantNotFound
		}
		if rev.Valid {
			revokedAt = rev.Time
			return nil
		}
		revokedAt = now.UTC()
		return revokeGrantAndTokensTx(ctx, tx, grantID, revokedAt)
	})
	if err != nil {
		return time.Time{}, err
	}
	return revokedAt, nil
}

func joinCols(cols []string) string {
	out := cols[0]
	for _, c := range cols[1:] {
		out += ", " + c
	}
	return out
}
