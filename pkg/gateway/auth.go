package gateway

import (
	"context"
	"crypto/subtle"
	"errors"
	"strings"
	"sync"
	"time"

	"github.com/alphauslabs/jennah/pkg/gatewaystore"
	"github.com/alphauslabs/jennah/pkg/token"
	"github.com/golang/glog"
	"github.com/hashicorp/golang-lru/simplelru"
	"golang.org/x/sync/singleflight"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
)

const (
	defaultGatewayTokenCacheSize = 4096
	defaultGatewayTokenCacheTTL  = 15 * time.Second
	gatewayTokenTouchInterval    = 5 * time.Minute
	gatewayTokenTouchTimeout     = 5 * time.Second
)

// GatewayTokenStore resolves and touches per-enterprise gateway tokens.
// gatewaystore.Backend satisfies this interface.
type GatewayTokenStore interface {
	GetTokenByHash(ctx context.Context, tokenHash string) (gatewaystore.GatewayToken, error)
	TouchToken(ctx context.Context, enterpriseID, tokenID string, usedAt time.Time) error
}

// GatewayAuthConfig configures a GatewayAuthenticator.
type GatewayAuthConfig struct {
	// SharedSecret is the operator credential. It admits traffic for any
	// enterprise. Empty disables it.
	SharedSecret string
	// RequireAuth refuses calls without a valid credential even when
	// SharedSecret is empty.
	RequireAuth bool
	// Tokens resolves jennah_gw_ tokens. Nil refuses all of them.
	Tokens GatewayTokenStore
	// TokenCacheTTL bounds how long a resolved token is trusted, and so how long
	// a token revoked on another node still works here (default 15s).
	TokenCacheTTL time.Duration
	Now           func() time.Time
}

// GatewayAuthResult identifies the gateway behind a call. All fields are empty
// for the shared secret and for unauthenticated local development, which are not
// bound to an enterprise.
type GatewayAuthResult struct {
	EnterpriseID string
	TokenID      string
	Kind         string
}

// GatewayAuthenticator authenticates agentgateway itself, as opposed to the
// caller behind it. ext_authz and the OTLP receiver must share one instance, so
// that a revocation clears the cache for both.
type GatewayAuthenticator struct {
	cfg GatewayAuthConfig

	mu sync.Mutex
	// active and refused are separate so that a flood of unknown tokens cannot
	// evict the valid ones. Both are keyed by token hash.
	active  *simplelru.LRU // hash -> cachedGatewayToken
	refused *simplelru.LRU // hash -> time.Time of the lookup
	touched *simplelru.LRU // GatewayAuthResult -> time.Time of the last write
	// generation changes on every invalidation, so that a lookup that started
	// before a revocation cannot cache the token after it.
	generation uint64
	sf         singleflight.Group
}

type cachedGatewayToken struct {
	result   GatewayAuthResult
	loadedAt time.Time
}

// NewGatewayAuthenticator constructs a GatewayAuthenticator from cfg.
func NewGatewayAuthenticator(cfg GatewayAuthConfig) *GatewayAuthenticator {
	if cfg.TokenCacheTTL <= 0 {
		cfg.TokenCacheTTL = defaultGatewayTokenCacheTTL
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	return &GatewayAuthenticator{
		cfg:     cfg,
		active:  newGatewayTokenLRU(),
		refused: newGatewayTokenLRU(),
		touched: newGatewayTokenLRU(),
	}
}

func newGatewayTokenLRU() *simplelru.LRU {
	// NewLRU fails only for a non-positive size.
	lru, _ := simplelru.NewLRU(defaultGatewayTokenCacheSize, nil)
	return lru
}

// Authenticate checks the x-jennah-gateway-secret gRPC metadata (or, when it
// is absent or empty, Authorization: Bearer <token>) of an incoming call. The
// error is a gRPC status: Unauthenticated for a missing or refused credential,
// and Unavailable when the token store cannot answer.
func (a *GatewayAuthenticator) Authenticate(ctx context.Context) (GatewayAuthResult, error) {
	var presented string
	if md, ok := metadata.FromIncomingContext(ctx); ok {
		if vals := md.Get(HeaderGatewaySecret); len(vals) > 0 {
			presented = vals[0]
		}
		if presented == "" {
			if vals := md.Get("authorization"); len(vals) > 0 {
				if tok, ok := parseBearerToken(vals[0]); ok {
					presented = tok
				}
			}
		}
	}
	if a.cfg.SharedSecret != "" && subtle.ConstantTimeCompare([]byte(presented), []byte(a.cfg.SharedSecret)) == 1 {
		return GatewayAuthResult{}, nil
	}
	if strings.HasPrefix(presented, token.GatewayTokenPrefix) {
		return a.authenticateToken(ctx, presented)
	}
	if a.cfg.RequireAuth || a.cfg.SharedSecret != "" {
		if presented == "" {
			return GatewayAuthResult{}, status.Error(codes.Unauthenticated, "missing gateway credential")
		}
		return GatewayAuthResult{}, errInvalidGatewayCredential()
	}
	return GatewayAuthResult{}, nil
}

func parseBearerToken(header string) (string, bool) {
	s := strings.TrimSpace(header)
	if len(s) < 7 || !strings.EqualFold(s[:7], "bearer ") {
		return "", false
	}
	tok := strings.TrimSpace(s[7:])
	if tok == "" {
		return "", false
	}
	return tok, true
}

func errInvalidGatewayCredential() error {
	return status.Error(codes.Unauthenticated, "invalid gateway credential")
}

func (a *GatewayAuthenticator) authenticateToken(ctx context.Context, raw string) (GatewayAuthResult, error) {
	if a.cfg.Tokens == nil {
		return GatewayAuthResult{}, errInvalidGatewayCredential()
	}
	hash := token.HashGatewayToken(raw)
	now := a.cfg.Now()

	a.mu.Lock()
	if v, ok := a.active.Get(hash); ok {
		if c := v.(cachedGatewayToken); now.Sub(c.loadedAt) < a.cfg.TokenCacheTTL {
			a.mu.Unlock()
			a.touch(c.result, time.Time{}, now)
			return c.result, nil
		}
	}
	if v, ok := a.refused.Get(hash); ok && now.Sub(v.(time.Time)) < a.cfg.TokenCacheTTL {
		a.mu.Unlock()
		return GatewayAuthResult{}, errInvalidGatewayCredential()
	}
	generation := a.generation
	a.mu.Unlock()

	if err := ctx.Err(); err != nil {
		return GatewayAuthResult{}, err
	}

	type authLoadResult struct {
		result     GatewayAuthResult
		lastUsedAt time.Time
	}
	ch := a.sf.DoChan(hash, func() (any, error) {
		loadCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), singleflightLoadTimeout)
		defer cancel()
		tok, err := a.cfg.Tokens.GetTokenByHash(loadCtx, hash)
		if err != nil && !errors.Is(err, gatewaystore.ErrTokenNotFound) {
			// Not cached: the next call should ask again.
			glog.Errorf("gateway auth: token lookup failed: %v", err)
			return nil, status.Error(codes.Unavailable, "gateway credential store is temporarily unavailable")
		}
		loadNow := a.cfg.Now()
		// A token without an enterprise would authenticate as unbound, so refuse it.
		if err != nil || !tok.RevokedAt.IsZero() || tok.EnterpriseID == "" {
			a.mu.Lock()
			a.active.Remove(hash)
			a.refused.Add(hash, loadNow)
			a.mu.Unlock()
			return nil, errInvalidGatewayCredential()
		}

		res := GatewayAuthResult{
			EnterpriseID: tok.EnterpriseID,
			TokenID:      tok.TokenID,
			Kind:         gatewaystore.NormalizeTokenKind(tok.Kind),
		}
		a.mu.Lock()
		if a.generation == generation {
			a.active.Add(hash, cachedGatewayToken{result: res, loadedAt: loadNow})
		}
		a.mu.Unlock()
		return authLoadResult{result: res, lastUsedAt: tok.LastUsedAt}, nil
	})
	select {
	case <-ctx.Done():
		return GatewayAuthResult{}, ctx.Err()
	case res := <-ch:
		if res.Err != nil {
			return GatewayAuthResult{}, res.Err
		}
		out := res.Val.(authLoadResult)
		a.touch(out.result, out.lastUsedAt, now)
		return out.result, nil
	}
}

// InvalidateToken drops a token from this node's cache so that its revocation
// applies to the next call.
func (a *GatewayAuthenticator) InvalidateToken(enterpriseID, tokenID string) {
	if a == nil {
		return
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	a.generation++
	for _, k := range a.active.Keys() {
		if v, ok := a.active.Peek(k); ok {
			r := v.(cachedGatewayToken).result
			if r.EnterpriseID == enterpriseID && r.TokenID == tokenID {
				a.active.Remove(k)
				if hash, ok := k.(string); ok {
					a.sf.Forget(hash)
				}
			}
		}
	}
}

// touch records the token's last use in the background, at most once per
// gatewayTokenTouchInterval. stored is the last use the store already holds.
func (a *GatewayAuthenticator) touch(res GatewayAuthResult, stored, now time.Time) {
	a.mu.Lock()
	last := stored
	if v, ok := a.touched.Get(res); ok && v.(time.Time).After(last) {
		last = v.(time.Time)
	}
	if now.Sub(last) < gatewayTokenTouchInterval {
		a.touched.Add(res, last)
		a.mu.Unlock()
		return
	}
	a.touched.Add(res, now)
	a.mu.Unlock()

	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), gatewayTokenTouchTimeout)
		defer cancel()
		if err := a.cfg.Tokens.TouchToken(ctx, res.EnterpriseID, res.TokenID, now); err != nil {
			glog.Warningf("gateway auth: record last use of token %s failed: %v", res.TokenID, err)
		}
	}()
}
