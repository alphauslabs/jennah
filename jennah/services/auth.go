// Package services holds the gRPC service implementations (AuthService,
// AgentService) that the daemon registers in subcmds.run. They live here rather
// than in subcmds because they are request handlers, not cobra subcommands.
package services

import (
	"context"
	"encoding/json"
	"errors"
	"net/url"
	"strings"
	"time"

	authpb "github.com/alphauslabs/jennah-sdk-go/jennah/auth/v1"
	"github.com/alphauslabs/jennah/jennah/app"
	"github.com/alphauslabs/jennah/pkg/authctx"
	"github.com/alphauslabs/jennah/pkg/authstore"
	"github.com/alphauslabs/jennah/pkg/authz"
	"github.com/alphauslabs/jennah/pkg/entitlements"
	"github.com/alphauslabs/jennah/pkg/extension"
	"github.com/alphauslabs/jennah/pkg/oauth"
	"github.com/alphauslabs/jennah/pkg/token"
	"github.com/golang/glog"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// oauthStateTTL bounds how long a login may sit between StartLogin and
// CompleteLogin (protects against replay of a stale state blob).
const oauthStateTTL = 10 * time.Minute

// oneTimeCodeTTL bounds how long a CODE-mode one-time code is redeemable via
// ExchangeCode. Short: the confidential client redeems it immediately on its
// callback, server-to-server.
const oneTimeCodeTTL = 2 * time.Minute

// deviceCodeTTL bounds how long a CLI device-login grant is valid between
// StartDeviceLogin and browser approval; devicePollInterval is the minimum
// seconds the CLI should wait between PollDeviceLogin calls.
const (
	deviceCodeTTL      = 10 * time.Minute
	devicePollInterval = 5
)

// deviceApproval is the token bundle (plus an identity snapshot) sealed into a
// DeviceGrants row on browser approval and returned to the CLI by
// PollDeviceLogin. Identity is flattened to plain fields so it round-trips
// through JSON without proto internals; memberships are re-read fresh on poll.
type deviceApproval struct {
	AccessToken   string `json:"at"`
	RefreshToken  string `json:"rt"`
	ExpiresIn     int64  `json:"ei"`
	UserID        string `json:"uid"`
	Email         string `json:"em"`
	EmailVerified bool   `json:"ev"`
	Provider      string `json:"pv"`
	EnterpriseID  string `json:"ent"`
}

// Response-mode string values carried in the sealed oauth.State (see
// responseModeString), decoupling the store's persisted form from the proto enum.
const (
	responseModeFragment = "fragment"
	responseModeCode     = "code"
)

// codeGrant is the token bundle stashed behind a CODE-mode one-time code (sealed
// in the OAuthState row) and returned by ExchangeCode.
type codeGrant struct {
	AccessToken  string `json:"at"`
	RefreshToken string `json:"rt"`
	ExpiresIn    int64  `json:"ei"`
	IsNewUser    bool   `json:"nu"`
}

// responseModeString maps the proto ResponseMode to the string persisted in the
// sealed state. UNSPECIFIED defaults to fragment (the public-client behavior).
func responseModeString(m authpb.ResponseMode) string {
	if m == authpb.ResponseMode_RESPONSE_MODE_CODE {
		return responseModeCode
	}
	return responseModeFragment
}

// service implements the jennah/auth/v1 AuthService gRPC service.
type service struct {
	ctx       context.Context
	appdata   *app.Data
	txtLookup TXTLookup

	authpb.UnimplementedAuthServiceServer
}

// NewAuth returns the AuthService implementation, for registration on the gRPC
// server.
func NewAuth(ctx context.Context, appdata *app.Data) authpb.AuthServiceServer {
	return &service{ctx: ctx, appdata: appdata}
}

// StartLogin begins a social-login flow: it generates CSRF + PKCE + nonce,
// builds the provider authorize URL, and returns it plus (for WEB) a sealed
// state blob the proxy stores in the __Host- cookie and returns on callback.
// Google WEB only for now; other providers/client types are not yet wired.
func (s *service) StartLogin(ctx context.Context, in *authpb.StartLoginRequest) (*authpb.StartLoginResponse, error) {
	if in.GetClientType() == authpb.ClientType_CLIENT_TYPE_CLI {
		return nil, status.Error(codes.Unimplemented, "CLI login is not implemented yet.")
	}
	prov, provName, err := s.providerFor(in.GetProvider())
	if err != nil {
		return nil, err
	}

	appRedirect, err := oauth.ValidateAppRedirect(s.appdata.Config.Auth.PublicBaseURL, s.appdata.Config.Auth.AllowedAppOrigins, in.GetAppRedirect())
	if err != nil {
		return nil, status.Errorf(codes.InvalidArgument, "The app_redirect value is invalid: %v.", err)
	}

	csrf, err := oauth.RandString(24)
	if err != nil {
		return nil, status.Error(codes.Internal, "Failed to generate the login state.")
	}
	nonce, err := oauth.RandString(24)
	if err != nil {
		return nil, status.Error(codes.Internal, "Failed to generate the login nonce.")
	}
	// oauth2.GenerateVerifier is unavailable here without importing oauth2; the
	// oauth package owns provider crypto, so we mint the verifier there too.
	verifier, err := oauth.RandString(48)
	if err != nil {
		return nil, status.Error(codes.Internal, "Failed to generate the PKCE verifier.")
	}

	st := &oauth.State{
		Provider:     provName,
		ClientType:   "web",
		CSRF:         csrf,
		Verifier:     verifier,
		Nonce:        nonce,
		AppRedirect:  appRedirect,
		IssuedAt:     time.Now().Unix(),
		ResponseMode: responseModeString(in.GetResponseMode()),
	}
	sealed, err := oauth.SealState(s.appdata.AuthStateKey, st)
	if err != nil {
		return nil, status.Error(codes.Internal, "Failed to seal the login state.")
	}

	return &authpb.StartLoginResponse{
		AuthorizeUrl: prov.AuthCodeURL(csrf, verifier, nonce),
		State:        sealed,
	}, nil
}

// CompleteLogin finishes a web social-login flow: it opens the sealed cookie
// state, enforces the CSRF match and TTL, exchanges the code and verifies the
// provider id_token, upserts the account (first login creates the enterprise +
// root membership), and mints the jennah access + refresh tokens.
func (s *service) CompleteLogin(ctx context.Context, in *authpb.CompleteLoginRequest) (*authpb.CompleteLoginResponse, error) {
	prov, provName, err := s.providerFor(in.GetProvider())
	if err != nil {
		return nil, err
	}
	if in.GetCookieState() == "" {
		return nil, status.Error(codes.InvalidArgument, "The state cookie is missing.")
	}
	st, err := oauth.OpenState(s.appdata.AuthStateKey, in.GetCookieState())
	if err != nil {
		return nil, status.Error(codes.Unauthenticated, "The state cookie is invalid.")
	}
	// CSRF: the provider-echoed state must match the sealed cookie's CSRF.
	if st.CSRF == "" || st.CSRF != in.GetCallbackState() {
		return nil, status.Error(codes.Unauthenticated, "The login state does not match.")
	}
	if time.Since(time.Unix(st.IssuedAt, 0)) > oauthStateTTL {
		return nil, status.Error(codes.Unauthenticated, "The login has expired. Please try again.")
	}

	ext, err := prov.VerifyCode(ctx, in.GetCode(), st.Verifier, st.Nonce)
	if err != nil {
		glog.Errorf("CompleteLogin: verify code: %v", err)
		return nil, status.Error(codes.Unauthenticated, "Provider verification failed.")
	}
	if !ext.EmailVerified {
		return nil, status.Error(codes.PermissionDenied, "The provider email is not verified.")
	}

	acc, err := s.appdata.AuthStore.UpsertAccount(ctx, authstore.UpsertInput{
		Provider:       provName,
		ProviderUID:    ext.ProviderUID,
		Email:          ext.Email,
		EmailVerified:  ext.EmailVerified,
		DisplayName:    ext.Name,
		EnterpriseName: defaultEnterpriseName(ext.Name, ext.Email),
		HostedDomain:   ext.HostedDomain,
	})
	if err != nil {
		glog.Errorf("CompleteLogin: upsert account: %v", err)
		return nil, status.Error(codes.Internal, "Account setup failed.")
	}

	ent := s.entitlementForToken(ctx, acc.ActiveEnterpriseID)
	accessToken, err := s.appdata.TokenSigner.Mint(acc.UserID, acc.Email, provName, acc.ActiveEnterpriseID,
		string(ent.Tier), ent.TrialEndsAt)
	if err != nil {
		return nil, status.Error(codes.Internal, "Failed to mint the access token.")
	}
	rawRefresh, refreshHash, err := token.NewRefreshToken()
	if err != nil {
		return nil, status.Error(codes.Internal, "Failed to mint the refresh token.")
	}
	if err := s.appdata.AuthStore.CreateSession(ctx, refreshHash, acc.UserID, acc.ActiveEnterpriseID,
		time.Now().Add(s.appdata.RefreshTTL)); err != nil {
		glog.Errorf("CompleteLogin: create session: %v", err)
		return nil, status.Error(codes.Internal, "Session setup failed.")
	}

	glog.Infof("CompleteLogin: user=%s enterprise=%s new=%v mode=%s", acc.UserID, acc.ActiveEnterpriseID, acc.IsNewUser, st.ResponseMode)
	// A new user's signup also creates their own (root) enterprise, so IsNewUser
	// marks a freshly onboarded enterprise. Notify out-of-band so a slow/failing
	// webhook never affects the login response.
	if acc.IsNewUser {
		go NotifyEnterpriseOnboarded(s.appdata, acc.ActiveEnterpriseID, acc.Email, provName)
	}
	expiresIn := int64(s.appdata.AccessTTL.Seconds())
	identity := &authpb.Identity{
		UserId:             acc.UserID,
		Email:              acc.Email,
		EmailVerified:      acc.EmailVerified,
		Name:               ext.Name,
		Picture:            ext.Picture,
		Provider:           providerEnum(provName),
		ActiveEnterpriseId: acc.ActiveEnterpriseID,
		Memberships:        s.membershipList(ctx, acc.UserID),
	}

	// Device-login approval: a device_uc carried in the (already validated,
	// same-origin) app_redirect means this browser login is approving a CLI
	// device grant. Bind the freshly-minted tokens to that grant and withhold
	// them from the browser entirely — the CLI collects them via PollDeviceLogin.
	// This reuses the whole web login; the only device-specific step is the bind.
	if uc := deviceUserCode(st.AppRedirect); uc != "" {
		payload, err := json.Marshal(deviceApproval{
			AccessToken:   accessToken,
			RefreshToken:  rawRefresh,
			ExpiresIn:     expiresIn,
			UserID:        acc.UserID,
			Email:         acc.Email,
			EmailVerified: acc.EmailVerified,
			Provider:      provName,
			EnterpriseID:  acc.ActiveEnterpriseID,
		})
		if err != nil {
			return nil, status.Error(codes.Internal, "Failed to marshal the device approval.")
		}
		if err := s.appdata.AuthStore.ApproveDeviceGrant(ctx, s.appdata.AuthStateKey, uc, payload, time.Now()); err != nil {
			glog.Errorf("CompleteLogin: approve device grant: %v", err)
			return nil, status.Error(codes.Unauthenticated, "Device approval failed because the code is unknown or has expired.")
		}
		// No tokens or code reach the browser; the proxy lands it on the
		// device-complete page. ResponseMode stays UNSPECIFIED on purpose.
		return &authpb.CompleteLoginResponse{AppRedirect: st.AppRedirect, Identity: identity}, nil
	}

	// CODE mode (confidential client / BFF): withhold the tokens from the
	// browser-facing response and hand back a single-use one-time code instead.
	// The client redeems it back-channel via ExchangeCode, so no token ever
	// touches the browser. The code is stored with the same single-use,
	// TTL-bound OAuthState mechanism CLI flows use.
	if st.ResponseMode == responseModeCode {
		grant, err := json.Marshal(codeGrant{
			AccessToken:  accessToken,
			RefreshToken: rawRefresh,
			ExpiresIn:    expiresIn,
			IsNewUser:    acc.IsNewUser,
		})
		if err != nil {
			return nil, status.Error(codes.Internal, "Failed to marshal the code grant.")
		}
		code, err := s.appdata.AuthStore.CreateOAuthState(ctx, s.appdata.AuthStateKey, grant, oneTimeCodeTTL, time.Now())
		if err != nil {
			glog.Errorf("CompleteLogin: create one-time code: %v", err)
			return nil, status.Error(codes.Internal, "Code issuance failed.")
		}
		return &authpb.CompleteLoginResponse{
			AppRedirect:  st.AppRedirect,
			Code:         code,
			ResponseMode: authpb.ResponseMode_RESPONSE_MODE_CODE,
			Identity:     identity,
		}, nil
	}

	// FRAGMENT mode (public client / test harness): tokens travel in the response
	// and the proxy places them in the redirect fragment.
	return &authpb.CompleteLoginResponse{
		AccessToken:  accessToken,
		RefreshToken: rawRefresh,
		ExpiresIn:    expiresIn,
		AppRedirect:  st.AppRedirect,
		ResponseMode: authpb.ResponseMode_RESPONSE_MODE_FRAGMENT,
		Identity:     identity,
	}, nil
}

// NotifyEnterpriseOnboarded dispatches a best-effort onboarding notification to
// every extension.OnboardNotifier registered on appdata.Extensions. Intended to
// run in its own goroutine so slow or failing webhooks never affect sign-in.
func NotifyEnterpriseOnboarded(appdata *app.Data, enterpriseID, email, provider string) {
	if appdata == nil || appdata.Extensions == nil {
		return
	}
	region := appdata.Region
	if region == "" {
		region = "unknown"
	}
	if err := appdata.Extensions.NotifyOnboarded(context.Background(), extension.OnboardEvent{
		EnterpriseID: enterpriseID,
		Email:        email,
		Provider:     provider,
		Region:       region,
	}); err != nil {
		glog.Errorf("notifyEnterpriseOnboarded: enterprise=%s: %v", enterpriseID, err)
	}
}

// MintAuthCodeGrant seals a short-lived single-use CODE-mode token bundle into
// AuthStore so confidential clients (BFFs) can redeem it via ExchangeCode.
func MintAuthCodeGrant(ctx context.Context, appdata *app.Data, accessToken, refreshToken string, expiresIn int64, isNewUser bool, now time.Time) (string, error) {
	grant, err := json.Marshal(codeGrant{
		AccessToken:  accessToken,
		RefreshToken: refreshToken,
		ExpiresIn:    expiresIn,
		IsNewUser:    isNewUser,
	})
	if err != nil {
		return "", status.Error(codes.Internal, "Failed to marshal the code grant.")
	}
	code, err := appdata.AuthStore.CreateOAuthState(ctx, appdata.AuthStateKey, grant, oneTimeCodeTTL, now)
	if err != nil {
		glog.Errorf("MintAuthCodeGrant: create one-time code: %v", err)
		return "", status.Error(codes.Internal, "Code issuance failed.")
	}
	return code, nil
}

// RipplePasswordLogin delegates to an optional enterprise RippleAuthHandler
// registered on appdata.Extensions, returning Unimplemented in OSS mode.
func (s *service) RipplePasswordLogin(ctx context.Context, in *authpb.RipplePasswordLoginRequest) (*authpb.RipplePasswordLoginResponse, error) {
	if s.appdata == nil || s.appdata.Extensions == nil {
		return nil, status.Error(codes.Unimplemented, "Ripple sign-in is not enabled.")
	}
	h := s.appdata.Extensions.RippleAuthHandler()
	if h == nil {
		return nil, status.Error(codes.Unimplemented, "Ripple sign-in is not enabled.")
	}
	return h.RipplePasswordLogin(ctx, in)
}

// RequestRippleEmailCode delegates to an optional enterprise RippleAuthHandler
// registered on appdata.Extensions, returning Unimplemented in OSS mode.
func (s *service) RequestRippleEmailCode(ctx context.Context, in *authpb.RequestRippleEmailCodeRequest) (*authpb.RequestRippleEmailCodeResponse, error) {
	if s.appdata == nil || s.appdata.Extensions == nil {
		return nil, status.Error(codes.Unimplemented, "Ripple sign-in is not enabled.")
	}
	h := s.appdata.Extensions.RippleAuthHandler()
	if h == nil {
		return nil, status.Error(codes.Unimplemented, "Ripple sign-in is not enabled.")
	}
	return h.RequestRippleEmailCode(ctx, in)
}

// ExchangeCode redeems the single-use one-time code issued by a CODE-mode
// CompleteLogin for the minted jennah tokens. The code is consumed atomically
// (single-use) and rejected if missing or expired, so a confidential client
// retrieves the tokens exactly once, server-to-server, without them ever
// reaching the browser.
func (s *service) ExchangeCode(ctx context.Context, in *authpb.ExchangeCodeRequest) (*authpb.ExchangeCodeResponse, error) {
	if in.GetCode() == "" {
		return nil, status.Error(codes.InvalidArgument, "The code field is missing.")
	}
	raw, err := s.appdata.AuthStore.ConsumeOAuthState(ctx, s.appdata.AuthStateKey, in.GetCode(), time.Now())
	if err != nil {
		// Missing, expired, or already-redeemed all surface as an invalid code.
		return nil, status.Error(codes.Unauthenticated, "The code is invalid or has expired.")
	}
	var grant codeGrant
	if err := json.Unmarshal(raw, &grant); err != nil {
		glog.Errorf("ExchangeCode: unmarshal grant: %v", err)
		return nil, status.Error(codes.Internal, "The code grant is corrupt.")
	}
	return &authpb.ExchangeCodeResponse{
		AccessToken:  grant.AccessToken,
		RefreshToken: grant.RefreshToken,
		TokenType:    "Bearer",
		ExpiresIn:    grant.ExpiresIn,
		IsNewUser:    grant.IsNewUser,
	}, nil
}

// StartDeviceLogin begins the jennah-hosted CLI device flow: it mints a
// device_code (the CLI's poll secret) and a short user_code, stores a pending
// grant, and returns them plus the verification URI the user opens in a browser.
// Approval runs through the ordinary web login (the verification page kicks off
// StartLogin with a device-approval app_redirect), so no provider-native device
// grant — and thus no extra OAuth client config — is required.
func (s *service) StartDeviceLogin(ctx context.Context, in *authpb.StartDeviceLoginRequest) (*authpb.StartDeviceLoginResponse, error) {
	// The user picks the provider on the verification page, so an unspecified
	// provider is fine; if one is named, validate it is actually configured.
	provName := ""
	if in.GetProvider() != authpb.Provider_PROVIDER_UNSPECIFIED {
		_, name, err := s.providerFor(in.GetProvider())
		if err != nil {
			return nil, err
		}
		provName = name
	}
	deviceCode, userCode, err := s.appdata.AuthStore.CreateDeviceGrant(ctx, provName, deviceCodeTTL, time.Now())
	if err != nil {
		glog.Errorf("StartDeviceLogin: create grant: %v", err)
		return nil, status.Error(codes.Internal, "Failed to start device login.")
	}
	verifyURI := strings.TrimRight(s.appdata.Config.Auth.PublicBaseURL, "/") + "/auth/device"
	return &authpb.StartDeviceLoginResponse{
		DeviceCode:              deviceCode,
		UserCode:                userCode,
		VerificationUri:         verifyURI,
		VerificationUriComplete: verifyURI + "?user_code=" + url.QueryEscape(userCode),
		Interval:                devicePollInterval,
		ExpiresIn:               int64(deviceCodeTTL.Seconds()),
	}, nil
}

// PollDeviceLogin reports the state of a device-login grant. The CLI polls with
// its device_code: PENDING until the user approves in the browser, then APPROVED
// with the minted tokens (delivered exactly once), DENIED, or EXPIRED once the
// grant lapses or has already been collected.
func (s *service) PollDeviceLogin(ctx context.Context, in *authpb.PollDeviceLoginRequest) (*authpb.PollDeviceLoginResponse, error) {
	if in.GetDeviceCode() == "" {
		return nil, status.Error(codes.InvalidArgument, "The device_code field is missing.")
	}
	st, payload, err := s.appdata.AuthStore.PollDeviceGrant(ctx, s.appdata.AuthStateKey, in.GetDeviceCode(), time.Now())
	if errors.Is(err, authstore.ErrDeviceGrantNotFound) {
		return &authpb.PollDeviceLoginResponse{Status: authpb.PollDeviceLoginResponse_STATUS_EXPIRED}, nil
	}
	if err != nil {
		glog.Errorf("PollDeviceLogin: %v", err)
		return nil, status.Error(codes.Internal, "Device poll failed.")
	}
	switch st {
	case authstore.DeviceStatusApproved:
		var da deviceApproval
		if err := json.Unmarshal(payload, &da); err != nil {
			glog.Errorf("PollDeviceLogin: unmarshal approval: %v", err)
			return nil, status.Error(codes.Internal, "The device grant is corrupt.")
		}
		return &authpb.PollDeviceLoginResponse{
			Status:       authpb.PollDeviceLoginResponse_STATUS_APPROVED,
			AccessToken:  da.AccessToken,
			RefreshToken: da.RefreshToken,
			ExpiresIn:    da.ExpiresIn,
			Identity: &authpb.Identity{
				UserId:             da.UserID,
				Email:              da.Email,
				EmailVerified:      da.EmailVerified,
				Provider:           providerEnum(da.Provider),
				ActiveEnterpriseId: da.EnterpriseID,
				Memberships:        s.membershipList(ctx, da.UserID),
			},
		}, nil
	case authstore.DeviceStatusDenied:
		return &authpb.PollDeviceLoginResponse{Status: authpb.PollDeviceLoginResponse_STATUS_DENIED}, nil
	case authstore.DeviceStatusExpired:
		return &authpb.PollDeviceLoginResponse{Status: authpb.PollDeviceLoginResponse_STATUS_EXPIRED}, nil
	default: // pending
		return &authpb.PollDeviceLoginResponse{Status: authpb.PollDeviceLoginResponse_STATUS_PENDING}, nil
	}
}

// deviceUserCode extracts the device-login user code carried in a device
// approval's app_redirect (…/auth/device/complete?device_uc=XXXX-XXXX), or ""
// when the redirect is not a device-approval target.
func deviceUserCode(appRedirect string) string {
	u, err := url.Parse(appRedirect)
	if err != nil {
		return ""
	}
	return u.Query().Get("device_uc")
}

// RefreshToken re-mints an access token from an opaque refresh token and
// rotates the refresh token itself: each call issues a new refresh token,
// keeping the replaced token valid for authstore.RotationGrace (30 seconds) so
// parallel refreshes started with the same token all succeed, while still
// honoring hard expiry, revocation, and member removal. It normally keeps the
// session's enterprise scope, but if the request names a different
// enterprise_id the caller belongs to, the rotated session is re-scoped to it
// (so a later silent refresh stays there). Either way it re-checks membership,
// so a revoked membership is enforced at the ~1h refresh boundary.
//
// Only session, membership, and account domain errors map to Unauthenticated
// (or PermissionDenied on an unauthorized enterprise switch); unexpected store
// errors return Internal so clients do not discard valid sessions on transient
// database failures.
func (s *service) RefreshToken(ctx context.Context, in *authpb.RefreshTokenRequest) (*authpb.RefreshTokenResponse, error) {
	if in.GetRefreshToken() == "" {
		return nil, status.Error(codes.InvalidArgument, "The refresh_token field is missing.")
	}
	now := time.Now()
	oldHash := token.HashRefreshToken(in.GetRefreshToken())
	sess, err := s.appdata.AuthStore.VerifySession(ctx, oldHash, now)
	if errors.Is(err, authstore.ErrSessionInvalid) {
		return nil, status.Error(codes.Unauthenticated, "The refresh token is invalid or has expired.")
	}
	if err != nil {
		glog.Errorf("RefreshToken: verify session: %v", err)
		return nil, status.Error(codes.Internal, "Session verification failed.")
	}

	// Optional enterprise switch: re-scope to a different enterprise the caller
	// belongs to. Empty (or the session's current id) keeps the existing scope.
	targetEnt := sess.EnterpriseID
	switching := false
	if req := in.GetEnterpriseId(); req != "" && req != sess.EnterpriseID {
		targetEnt = req
		switching = true
	}

	// Membership can be revoked between logins; refresh is where we re-check it
	// (and, on a switch, where we authorize the requested enterprise).
	if _, err := s.appdata.AuthStore.RoleFor(ctx, sess.UserID, targetEnt); err != nil {
		if errors.Is(err, authstore.ErrNotMember) {
			if switching {
				return nil, status.Error(codes.PermissionDenied, "You are not a member of the requested enterprise.")
			}
			return nil, status.Error(codes.Unauthenticated, "You are no longer a member of the enterprise.")
		}
		glog.Errorf("RefreshToken: role for: %v", err)
		return nil, status.Error(codes.Internal, "Membership check failed.")
	}

	// Rotate: mint a new opaque refresh token and atomically insert it
	// (re-scoped to targetEnt, which also persists any enterprise switch). The
	// replaced token remains valid for authstore.RotationGrace when the
	// RotatedAt column exists. The re-read inside RotateSession is
	// authoritative, so a concurrent logout or expired grace is caught here.
	rawRefresh, newHash, err := token.NewRefreshToken()
	if err != nil {
		return nil, status.Error(codes.Internal, "Failed to mint the refresh token.")
	}
	if err := s.appdata.AuthStore.RotateSession(ctx, oldHash, newHash, targetEnt, now); err != nil {
		if errors.Is(err, authstore.ErrSessionInvalid) {
			glog.Errorf("RefreshToken: rotate session: %v", err)
			return nil, status.Error(codes.Unauthenticated, "The refresh token is invalid or has expired.")
		}
		glog.Errorf("RefreshToken: rotate session store error: %v", err)
		return nil, status.Error(codes.Internal, "Session rotation failed.")
	}

	info, err := s.appdata.AuthStore.UserInfo(ctx, sess.UserID)
	if err != nil {
		if errors.Is(err, authstore.ErrUserNotFound) {
			glog.Errorf("RefreshToken: user info: %v", err)
			return nil, status.Error(codes.Unauthenticated, "The account was not found.")
		}
		glog.Errorf("RefreshToken: user info store error: %v", err)
		return nil, status.Error(codes.Internal, "Account lookup failed.")
	}
	ent := s.entitlementForToken(ctx, targetEnt)
	accessToken, err := s.appdata.TokenSigner.Mint(sess.UserID, info.Email, info.Provider, targetEnt,
		string(ent.Tier), ent.TrialEndsAt)
	if err != nil {
		return nil, status.Error(codes.Internal, "Failed to mint the access token.")
	}
	return &authpb.RefreshTokenResponse{
		AccessToken:  accessToken,
		RefreshToken: rawRefresh, // rotated: old token remains usable for authstore.RotationGrace
		ExpiresIn:    int64(s.appdata.AccessTTL.Seconds()),
	}, nil
}

// EntitlementForToken reads the enterprise's persisted tier and trial deadline
// to stamp into a minted access token. A read error is non-fatal: it logs and
// returns the trial tier with a zero deadline.
func EntitlementForToken(ctx context.Context, appdata *app.Data, enterpriseID string) authstore.EnterpriseEntitlement {
	if appdata != nil && appdata.Unmetered {
		return authstore.EnterpriseEntitlement{Tier: entitlements.TierEnterprise}
	}
	ent, err := appdata.AuthStore.EntitlementFor(ctx, enterpriseID)
	if err != nil {
		glog.Warningf("entitlementFor enterprise=%s: %v", enterpriseID, err)
		return authstore.EnterpriseEntitlement{Tier: entitlements.TierTrial}
	}
	return ent
}

func (s *service) entitlementForToken(ctx context.Context, enterpriseID string) authstore.EnterpriseEntitlement {
	return EntitlementForToken(ctx, s.appdata, enterpriseID)
}

// Logout revokes the given refresh session so it can no longer mint access
// tokens. It requires an authenticated caller (not allowlisted); outstanding
// access tokens remain valid until they expire (~1h).
func (s *service) Logout(ctx context.Context, in *authpb.LogoutRequest) (*authpb.LogoutResponse, error) {
	if _, ok := authctx.From(ctx); !ok {
		return nil, status.Error(codes.Unauthenticated, "No caller identity was found.")
	}
	if in.GetRefreshToken() != "" {
		if err := s.appdata.AuthStore.RevokeSession(ctx, token.HashRefreshToken(in.GetRefreshToken()), time.Now()); err != nil {
			glog.Errorf("Logout: revoke session: %v", err)
			return nil, status.Error(codes.Internal, "Logout failed.")
		}
	}
	return &authpb.LogoutResponse{}, nil
}

// CreateApiKey mints an API key for the caller's active enterprise and returns
// the plaintext secret exactly once (only its hash is stored). Gated to
// iam.apikeys:create by the interceptor. An expires_at in the past is rejected.
// Optional scopes narrow the key's permissions: each must be a concrete catalog
// permission the caller holds (anti-escalation), and no management-class
// permission is allowed (a key can never manage keys/members/roles/enterprise).
// An empty scope defaults to the member-equivalent data plane.
func (s *service) CreateApiKey(ctx context.Context, in *authpb.CreateApiKeyRequest) (*authpb.CreateApiKeyResponse, error) {
	id, err := s.caller(ctx)
	if err != nil {
		return nil, err
	}
	if id.IsDelegated() {
		return nil, status.Error(codes.PermissionDenied, "Delegated credentials cannot create API keys.")
	}
	var expiresAt *time.Time
	if in.GetExpiresAt() != nil {
		t := in.GetExpiresAt().AsTime()
		expiresAt = &t
	}
	// Every guarantee a key carries — scope validation, per-namespace
	// anti-escalation, the blanket gate, the counted ceiling, one-time secret — is
	// enforced by mintAPIKey, which DatasetService also calls. See apikeymint.go for
	// why there is exactly one such path.
	raw, key, err := mintAPIKey(ctx, s.appdata, id, keyRequest{
		Label:            in.GetLabel(),
		ExpiresAt:        expiresAt,
		Scopes:           in.GetScopes(),
		AgentSelectors:   in.GetAgentSelectors(),
		DatasetSelectors: in.GetDatasetSelectors(),
		SubjectSelectors: in.GetSubjectSelectors(),
	})
	if err != nil {
		return nil, err
	}
	return &authpb.CreateApiKeyResponse{Secret: raw, Key: apiKeyProto(key, selectorVisibility(ctx))}, nil
}

// ListApiKeys returns the caller's active-enterprise API keys as non-secret
// metadata (never the secret or its hash). Available to any authenticated
// member. Pagination is accepted but not yet applied: every key is returned and
// next_page_token is always empty (enterprises hold few keys today).
func (s *service) ListApiKeys(ctx context.Context, in *authpb.ListApiKeysRequest) (*authpb.ListApiKeysResponse, error) {
	id, ok := authctx.From(ctx)
	if !ok {
		return nil, status.Error(codes.Unauthenticated, "No caller identity was found.")
	}
	keys, err := s.appdata.AuthStore.ListAPIKeys(ctx, id.EnterpriseID)
	if err != nil {
		glog.Errorf("ListApiKeys: enterprise=%s: %v", id.EnterpriseID, err)
		return nil, status.Error(codes.Internal, "Failed to list API keys.")
	}
	showSelectors := selectorVisibility(ctx)
	out := make([]*authpb.ApiKey, 0, len(keys))
	for _, k := range keys {
		out = append(out, apiKeyProto(k, showSelectors))
	}
	return &authpb.ListApiKeysResponse{Keys: out}, nil
}

// RevokeApiKey revokes an API key the caller's enterprise owns; it takes effect
// on the next request. Gated to an enterprise admin; a key-authenticated caller
// is refused. A key_id not owned by the caller's active enterprise is treated
// as not found.
func (s *service) RevokeApiKey(ctx context.Context, in *authpb.RevokeApiKeyRequest) (*authpb.RevokeApiKeyResponse, error) {
	id, err := s.caller(ctx)
	if err != nil {
		return nil, err
	}
	if id.IsDelegated() {
		return nil, status.Error(codes.PermissionDenied, "Delegated credentials cannot revoke API keys.")
	}
	if in.GetKeyId() == "" {
		return nil, status.Error(codes.InvalidArgument, "The key_id field is missing.")
	}
	revokedAt, err := s.appdata.AuthStore.RevokeAPIKey(ctx, id.EnterpriseID, in.GetKeyId(), time.Now())
	if errors.Is(err, authstore.ErrAPIKeyNotFound) {
		return nil, status.Error(codes.NotFound, "The API key was not found.")
	}
	if err != nil {
		glog.Errorf("RevokeApiKey: enterprise=%s key=%s: %v", id.EnterpriseID, in.GetKeyId(), err)
		return nil, status.Error(codes.Internal, "Failed to revoke the API key.")
	}
	glog.Infof("RevokeApiKey: enterprise=%s key=%s by=%s", id.EnterpriseID, in.GetKeyId(), id.UserID)
	return &authpb.RevokeApiKeyResponse{RevokedAt: timestamppb.New(revokedAt)}, nil
}

// caller resolves the authenticated caller's identity. Per-method authorization
// (the permission a management or data-plane RPC requires) is enforced ahead of
// the handler by the RBAC authorization interceptor (authorizemw) against the
// caller's live effective permissions, so handlers no longer perform their own
// role check — they only need the identity for tenancy and attribution. It
// defensively rejects a missing identity, which should not occur for a gated
// method that reached the handler.
func (s *service) caller(ctx context.Context) (*authctx.Identity, error) {
	id, ok := authctx.From(ctx)
	if !ok {
		return nil, status.Error(codes.Unauthenticated, "No caller identity was found.")
	}
	return id, nil
}

// apiKeyProto maps stored key metadata to the proto message. Zero-value times
// (unset LastUsedAt/ExpiresAt/RevokedAt) map to nil timestamps. showSelectors gates
// the agent-selector field (see canReadSelectors); when false it is omitted rather
// than empty, so "you may not see this" never reads as "this key reaches no agent".
func apiKeyProto(k *authstore.APIKey, show map[authz.Namespace]bool) *authpb.ApiKey {
	p := &authpb.ApiKey{
		KeyId:           k.KeyID,
		EnterpriseId:    k.EnterpriseID,
		Label:           k.Label,
		Last4:           k.Last4,
		CreatedByUserId: k.CreatedByUserID,
		Scopes:          k.Scopes,
	}
	if show[authz.NamespaceAgent] {
		p.AgentSelectors = k.AgentSelectors
	}
	if show[authz.NamespaceDataset] {
		p.DatasetSelectors = k.DatasetSelectors
	}
	if show[authz.NamespaceSubject] {
		p.SubjectSelectors = k.SubjectSelectors
	}
	if !k.CreatedAt.IsZero() {
		p.CreatedAt = timestamppb.New(k.CreatedAt)
	}
	if !k.LastUsedAt.IsZero() {
		p.LastUsedAt = timestamppb.New(k.LastUsedAt)
	}
	if !k.ExpiresAt.IsZero() {
		p.ExpiresAt = timestamppb.New(k.ExpiresAt)
	}
	if !k.RevokedAt.IsZero() {
		p.RevokedAt = timestamppb.New(k.RevokedAt)
	}
	return p
}

// --- Enterprise invitations & membership management -------------------------

// inviteTTL is how long a pending invitation stays acceptable. Mirrors
// authstore.InviteTTL; the handler stamps the absolute deadline.
const inviteTTL = authstore.InviteTTL

// InviteMember creates a pending invitation into the caller's active enterprise
// and returns the one-time invite token exactly once (only its hash is stored).
// Gated to iam.members:invite. An unspecified role defaults to ROLE_MEMBER; an
// explicit role must be ROLE_ADMIN or ROLE_MEMBER (ROLE_ROOT is rejected), and
// the caller may invite at a role only if they hold every permission it grants.
// An email already a member, or already holding a pending invite, is rejected.
func (s *service) InviteMember(ctx context.Context, in *authpb.InviteMemberRequest) (*authpb.InviteMemberResponse, error) {
	id, err := s.caller(ctx)
	if err != nil {
		return nil, err
	}
	if in.GetEmail() == "" {
		return nil, status.Error(codes.InvalidArgument, "The email field is missing.")
	}
	// An unspecified role defaults to member — the least-privileged built-in — so
	// callers can invite a teammate without having to name a role. An explicit
	// ROLE_ADMIN/ROLE_MEMBER is honored; ROLE_ROOT is still rejected by roleString.
	reqRole := in.GetRole()
	if reqRole == authpb.Role_ROLE_UNSPECIFIED {
		reqRole = authpb.Role_ROLE_MEMBER
	}
	role, err := roleString(reqRole)
	if err != nil {
		return nil, err
	}
	// Anti-escalation: only a caller holding every permission the invited role
	// confers may invite at that role (so inviting an `admin` requires being
	// admin-equivalent), mirroring ChangeMemberRole.
	if err := checkAssignableBuiltin(ctx, role); err != nil {
		return nil, err
	}
	// Counted ceiling: how many seats the caller's plan allows. Occupied seats are
	// live memberships PLUS outstanding pending invitations — an unaccepted invite is
	// a claim on a seat, so ignoring it would let an enterprise one seat under its
	// ceiling issue any number of invites. The authoritative bound is enforced
	// transactionally at AcceptInvitation (the moment a seat is actually taken); this
	// check exists so the admin who over-invites hears about it here, rather than the
	// invitee discovering it when their acceptance is refused.
	if err := checkCeiling(ctx, entitlements.LimitSeats,
		func(e entitlements.Entitlements) int64 { return e.MaxSeats },
		func(ctx context.Context) (int64, error) {
			members, err := s.appdata.AuthStore.CountMembers(ctx, id.EnterpriseID)
			if err != nil {
				return 0, err
			}
			pending, err := s.appdata.AuthStore.CountPendingInvitations(ctx, id.EnterpriseID, time.Now())
			if err != nil {
				return 0, err
			}
			return members + pending, nil
		}, "members and pending invitations"); err != nil {
		return nil, err
	}
	raw, hash, err := token.NewInviteToken()
	if err != nil {
		return nil, status.Error(codes.Internal, "Failed to generate the invitation token.")
	}
	inv, err := s.appdata.AuthStore.InviteMember(ctx, authstore.InviteInput{
		EnterpriseID:    id.EnterpriseID,
		Email:           in.GetEmail(),
		Role:            role,
		InvitedByUserID: id.UserID,
		TokenHash:       hash,
		ExpiresAt:       time.Now().Add(inviteTTL),
	})
	switch {
	case errors.Is(err, authstore.ErrInvalidRole):
		return nil, status.Error(codes.InvalidArgument, "The role must be admin or member.")
	case errors.Is(err, authstore.ErrAlreadyMember):
		return nil, status.Error(codes.AlreadyExists, "That email already belongs to a member of the enterprise.")
	case errors.Is(err, authstore.ErrInvitePending):
		return nil, status.Error(codes.AlreadyExists, "A pending invitation for that email already exists.")
	case err != nil:
		glog.Errorf("InviteMember: enterprise=%s: %v", id.EnterpriseID, err)
		return nil, status.Error(codes.Internal, "Failed to create the invitation.")
	}
	glog.Infof("InviteMember: enterprise=%s invitation=%s by=%s", id.EnterpriseID, inv.InvitationID, id.UserID)
	return &authpb.InviteMemberResponse{Token: raw, Invitation: invitationProto(inv)}, nil
}

// ListInvitations returns the caller enterprise's pending invitations as
// non-secret metadata (never any token value). Gated to an enterprise admin.
// Pagination is accepted but not yet applied (enterprises hold few invites).
func (s *service) ListInvitations(ctx context.Context, in *authpb.ListInvitationsRequest) (*authpb.ListInvitationsResponse, error) {
	id, err := s.caller(ctx)
	if err != nil {
		return nil, err
	}
	invs, err := s.appdata.AuthStore.ListInvitations(ctx, id.EnterpriseID)
	if err != nil {
		glog.Errorf("ListInvitations: enterprise=%s: %v", id.EnterpriseID, err)
		return nil, status.Error(codes.Internal, "Failed to list invitations.")
	}
	out := make([]*authpb.Invitation, 0, len(invs))
	for _, inv := range invs {
		out = append(out, invitationProto(inv))
	}
	return &authpb.ListInvitationsResponse{Invitations: out}, nil
}

// RevokeInvitation revokes a pending invitation the caller's enterprise owns, so
// its token can never be accepted. Gated to an enterprise admin. An
// invitation_id not in the caller's active enterprise is treated as not found.
func (s *service) RevokeInvitation(ctx context.Context, in *authpb.RevokeInvitationRequest) (*authpb.RevokeInvitationResponse, error) {
	id, err := s.caller(ctx)
	if err != nil {
		return nil, err
	}
	if in.GetInvitationId() == "" {
		return nil, status.Error(codes.InvalidArgument, "The invitation_id field is missing.")
	}
	err = s.appdata.AuthStore.RevokeInvitation(ctx, id.EnterpriseID, in.GetInvitationId())
	switch {
	case errors.Is(err, authstore.ErrInvitationNotFound):
		return nil, status.Error(codes.NotFound, "The invitation was not found.")
	case errors.Is(err, authstore.ErrInvitationInvalid):
		return nil, status.Error(codes.FailedPrecondition, "The invitation has already been accepted.")
	case err != nil:
		glog.Errorf("RevokeInvitation: enterprise=%s invitation=%s: %v", id.EnterpriseID, in.GetInvitationId(), err)
		return nil, status.Error(codes.Internal, "Failed to revoke the invitation.")
	}
	glog.Infof("RevokeInvitation: enterprise=%s invitation=%s by=%s", id.EnterpriseID, in.GetInvitationId(), id.UserID)
	return &authpb.RevokeInvitationResponse{}, nil
}

// AcceptInvitation grants the authenticated caller membership in the invited
// enterprise. Any authenticated caller may accept (the target enterprise comes
// from the invitation, not the caller's token); a key-authenticated caller is
// refused (a service principal cannot accept an invite for a person). The
// caller's email need not match the invite's — the token is the capability.
// After accepting, the caller switches into the new enterprise via RefreshToken
// with enterprise_id set.
func (s *service) AcceptInvitation(ctx context.Context, in *authpb.AcceptInvitationRequest) (*authpb.AcceptInvitationResponse, error) {
	id, ok := authctx.From(ctx)
	if !ok {
		return nil, status.Error(codes.Unauthenticated, "No caller identity was found.")
	}
	if id.IsDelegated() {
		return nil, status.Error(codes.PermissionDenied, "Delegated credentials cannot accept invitations.")
	}
	if in.GetToken() == "" {
		return nil, status.Error(codes.InvalidArgument, "The token field is missing.")
	}
	inv, alreadyMember, err := s.appdata.AuthStore.AcceptInvitation(ctx, token.HashInviteToken(in.GetToken()), id.UserID, time.Now())
	if errors.Is(err, authstore.ErrInvitationInvalid) {
		return nil, status.Error(codes.NotFound, "The invitation is invalid, expired, revoked, or already used.")
	}
	// The enterprise filled its last seat before this invitee got here. The invite
	// itself is still valid, so this is deliberately not "invalid invitation" — an
	// admin freeing a seat or upgrading the plan makes the same token work.
	if errors.Is(err, authstore.ErrSeatCeilingReached) {
		return nil, status.Error(codes.ResourceExhausted,
			"That enterprise has no seats left on its current plan. Ask an administrator to free a seat or upgrade.")
	}
	if err != nil {
		glog.Errorf("AcceptInvitation: user=%s: %v", id.UserID, err)
		return nil, status.Error(codes.Internal, "Failed to accept the invitation.")
	}
	glog.Infof("AcceptInvitation: enterprise=%s user=%s role=%s already_member=%t", inv.EnterpriseID, id.UserID, inv.Role, alreadyMember)
	return &authpb.AcceptInvitationResponse{
		EnterpriseId:  inv.EnterpriseID,
		Role:          roleEnum(inv.Role),
		AlreadyMember: alreadyMember,
	}, nil
}

// ListMembers returns the members of the caller's active enterprise. Available
// to any authenticated member (a roster is not sensitive within the team).
// Pagination is accepted but not yet applied.
func (s *service) ListMembers(ctx context.Context, in *authpb.ListMembersRequest) (*authpb.ListMembersResponse, error) {
	id, ok := authctx.From(ctx)
	if !ok {
		return nil, status.Error(codes.Unauthenticated, "No caller identity was found.")
	}
	members, err := s.appdata.AuthStore.ListMembers(ctx, id.EnterpriseID)
	if err != nil {
		glog.Errorf("ListMembers: enterprise=%s: %v", id.EnterpriseID, err)
		return nil, status.Error(codes.Internal, "Failed to list members.")
	}
	out := make([]*authpb.Member, 0, len(members))
	for _, m := range members {
		out = append(out, memberProto(m))
	}
	return &authpb.ListMembersResponse{Members: out}, nil
}

// ChangeMemberRole assigns a member a built-in role (ROLE_ADMIN/ROLE_MEMBER) or,
// when custom_role_id is set, a custom RBAC role of the caller's active
// enterprise. Gated to iam.members:manage by the interceptor. The enterprise's
// ROLE_ROOT cannot be changed and is never grantable. Assigning a custom role is
// subject to anti-escalation on BOTH halves of the grant: the caller may assign it
// only if they hold every permission it grants AND their own agent selectors contain
// the role's. Checking only permissions would let a delegate hand out agent reach
// they do not have, by assigning a role someone else defined.
func (s *service) ChangeMemberRole(ctx context.Context, in *authpb.ChangeMemberRoleRequest) (*authpb.ChangeMemberRoleResponse, error) {
	id, err := s.caller(ctx)
	if err != nil {
		return nil, err
	}
	if in.GetUserId() == "" {
		return nil, status.Error(codes.InvalidArgument, "The user_id field is missing.")
	}

	// custom_role_id takes precedence over the built-in role enum.
	role := in.GetCustomRoleId()
	if role != "" {
		// Assignment anti-escalation: load the target role and require the caller to
		// hold every permission it grants, so no one can widen access beyond their own.
		target, gerr := s.appdata.AuthStore.GetRole(ctx, id.EnterpriseID, role)
		if gerr != nil {
			return nil, roleErr("ChangeMemberRole", id.EnterpriseID, gerr)
		}
		callerPerms, _ := authz.FromContext(ctx)
		grant := authz.PermissionSetFromStrings(target.Permissions)
		if !grant.IsSubsetOf(callerPerms) {
			return nil, status.Errorf(codes.PermissionDenied, "You cannot assign a role granting permissions you do not hold: %v.", grant.Except(callerPerms))
		}
		// The selector half. Reuses the same containment rule as role definition, so a
		// caller cannot route around checkGrantableSelectors by assigning a role that
		// already carries wider reach than their own.
		//
		// EVERY namespace is checked. Checking only the agent namespace would leave
		// assignment as an escalation route the moment a second namespace existed: a
		// caller with blanket agent reach and no dataset reach could hand someone a role
		// carrying "*" over datasets, granting reach they could not have granted
		// directly.
		for ns, sels := range map[authz.Namespace][]string{
			authz.NamespaceAgent:   target.AgentSelectors,
			authz.NamespaceDataset: target.DatasetSelectors,
		} {
			if _, serr := checkGrantableSelectors(ctx, ns, sels); serr != nil {
				return nil, serr
			}
		}
	} else {
		if role, err = roleString(in.GetRole()); err != nil {
			return nil, err
		}
		// Anti-escalation for built-in roles too: only a caller holding every
		// permission the role confers may assign it (so assigning `admin` requires
		// already being admin-equivalent).
		if err := checkAssignableBuiltin(ctx, role); err != nil {
			return nil, err
		}
	}

	err = s.appdata.AuthStore.ChangeMemberRole(ctx, id.EnterpriseID, in.GetUserId(), role)
	switch {
	case errors.Is(err, authstore.ErrInvalidRole):
		return nil, status.Error(codes.InvalidArgument, "The role must be admin or member.")
	case errors.Is(err, authstore.ErrRoleNotFound):
		return nil, status.Error(codes.NotFound, "The role was not found.")
	case errors.Is(err, authstore.ErrNotMember):
		return nil, status.Error(codes.NotFound, "That user is not a member of the enterprise.")
	case errors.Is(err, authstore.ErrRootImmutable):
		return nil, status.Error(codes.FailedPrecondition, "The enterprise owner's role cannot be changed.")
	case err != nil:
		glog.Errorf("ChangeMemberRole: enterprise=%s user=%s: %v", id.EnterpriseID, in.GetUserId(), err)
		return nil, status.Error(codes.Internal, "Failed to change the member role.")
	}
	glog.Infof("ChangeMemberRole: enterprise=%s user=%s role=%s by=%s", id.EnterpriseID, in.GetUserId(), role, id.UserID)

	// Echo the assignment: a built-in role in `role`, a custom role in
	// `custom_role_id` (with the enum left ROLE_UNSPECIFIED).
	m := &authpb.Member{UserId: in.GetUserId()}
	if in.GetCustomRoleId() != "" {
		m.CustomRoleId = in.GetCustomRoleId()
	} else {
		m.Role = in.GetRole()
	}
	return &authpb.ChangeMemberRoleResponse{Member: m}, nil
}

// RemoveMember removes a member from the caller's active enterprise and revokes
// their refresh sessions scoped to it. Gated to an enterprise admin (a member
// may remove themselves — leave). The enterprise's ROLE_ROOT cannot be removed.
// A user_id not in the caller's active enterprise is treated as not found.
func (s *service) RemoveMember(ctx context.Context, in *authpb.RemoveMemberRequest) (*authpb.RemoveMemberResponse, error) {
	id, ok := authctx.From(ctx)
	if !ok {
		return nil, status.Error(codes.Unauthenticated, "No caller identity was found.")
	}
	if in.GetUserId() == "" {
		return nil, status.Error(codes.InvalidArgument, "The user_id field is missing.")
	}
	// RemoveMember has dynamic authorization the static registry can't express, so
	// it is on authorizemw's no-permission allowlist and decides here: a caller may
	// remove themselves (leave), but removing anyone else requires iam.members:manage
	// (read from the effective permissions the interceptor resolved and attached).
	// An API key's scope never carries iam.members:manage, so a key removing another
	// member is denied by that check; a key "leaving" is refused explicitly.
	if in.GetUserId() != id.UserID {
		perms, _ := authz.FromContext(ctx)
		if !perms.Has(authz.IAMMembersManage) {
			return nil, status.Error(codes.PermissionDenied, "Only an enterprise admin can manage enterprise members.")
		}
	} else if id.IsDelegated() {
		return nil, status.Error(codes.PermissionDenied, "Delegated credentials cannot leave an enterprise.")
	}
	err := s.appdata.AuthStore.RemoveMember(ctx, id.EnterpriseID, in.GetUserId(), time.Now())
	switch {
	case errors.Is(err, authstore.ErrNotMember):
		return nil, status.Error(codes.NotFound, "That user is not a member of the enterprise.")
	case errors.Is(err, authstore.ErrRootImmutable):
		return nil, status.Error(codes.FailedPrecondition, "The enterprise owner cannot be removed.")
	case err != nil:
		glog.Errorf("RemoveMember: enterprise=%s user=%s: %v", id.EnterpriseID, in.GetUserId(), err)
		return nil, status.Error(codes.Internal, "Failed to remove the member.")
	}
	glog.Infof("RemoveMember: enterprise=%s user=%s by=%s", id.EnterpriseID, in.GetUserId(), id.UserID)
	return &authpb.RemoveMemberResponse{}, nil
}

// TransferRoot hands ownership of the caller's active enterprise to another
// member: the target becomes ROLE_ROOT and the caller becomes ROLE_ADMIN.
//
// Authorization is by IDENTITY, not by permission: only the enterprise's live
// root may call it. It is on authorizemw's no-permission allowlist for exactly
// that reason — root and admin hold the same catalog permissions (authz.Expand),
// so there is no permission that distinguishes them, and a permission-shaped gate
// would let any admin hand over the enterprise.
//
// Do NOT reintroduce a check against authz.FromContext(ctx) here. The interceptor
// does attach the caller's resolved permission set, and for an admin that set
// contains every permission — so a permission check would pass for precisely the
// caller this method exists to refuse. The authority check lives inside the store
// transaction, where it is serializable and reads live (never cached) state.
func (s *service) TransferRoot(ctx context.Context, in *authpb.TransferRootRequest) (*authpb.TransferRootResponse, error) {
	id, ok := authctx.From(ctx)
	if !ok {
		return nil, status.Error(codes.Unauthenticated, "No caller identity was found.")
	}
	if in.GetNewRootUserId() == "" {
		return nil, status.Error(codes.InvalidArgument, "The new_root_user_id field is missing.")
	}
	// An API key is not a membership — it has scopes, not a role — so "is the caller
	// root" is not a well-formed question for it. Refuse before touching the store:
	// a key's UserId is its creator's, so a key made by the root would otherwise
	// pass the membership lookup and let a long-lived credential give away the
	// enterprise. Mirrors RemoveMember's refusal of a key "leaving".
	if id.IsDelegated() {
		return nil, status.Error(codes.PermissionDenied, "Delegated credentials cannot transfer enterprise ownership.")
	}

	err := s.appdata.AuthStore.TransferRoot(ctx, id.EnterpriseID, id.UserID, in.GetNewRootUserId())
	switch {
	case errors.Is(err, authstore.ErrNotRoot):
		return nil, status.Error(codes.PermissionDenied, "Only the enterprise owner can transfer ownership.")
	case errors.Is(err, authstore.ErrSameUser):
		return nil, status.Error(codes.InvalidArgument, "You are already the enterprise owner.")
	case errors.Is(err, authstore.ErrNotMember):
		return nil, status.Error(codes.NotFound, "That user is not a member of the enterprise.")
	case errors.Is(err, authstore.ErrEnterpriseNotFound):
		return nil, status.Error(codes.NotFound, "The enterprise was not found.")
	case err != nil:
		glog.Errorf("TransferRoot: enterprise=%s from=%s to=%s: %v", id.EnterpriseID, id.UserID, in.GetNewRootUserId(), err)
		return nil, status.Error(codes.Internal, "Failed to transfer enterprise ownership.")
	}
	glog.Infof("TransferRoot: enterprise=%s from=%s to=%s", id.EnterpriseID, id.UserID, in.GetNewRootUserId())

	// Echo both sides of the swap so the console can move the owner badge without a
	// refetch. No token is revoked: roles are resolved live server-side, so the
	// caller's next request already resolves as admin.
	return &authpb.TransferRootResponse{
		NewRoot:      &authpb.Member{UserId: in.GetNewRootUserId(), Role: authpb.Role_ROLE_ROOT},
		PreviousRoot: &authpb.Member{UserId: id.UserID, Role: authpb.Role_ROLE_ADMIN},
	}, nil
}

// maxEnterpriseNameLen bounds the enterprise display name, matching the
// Enterprises.Name column (STRING(256)) so a write can't be truncated silently.
const maxEnterpriseNameLen = 256

// defaultEnterpriseName derives the initial display name for the enterprise
// auto-created on a user's first login, so it isn't born blank. It prefers the
// provider display name ("Ada Lovelace's enterprise"), falling back to the
// email local-part, then a generic label. The result is bounded to the column
// length. A root/admin can rename it later via UpdateEnterprise.
func defaultEnterpriseName(name, email string) string {
	base := strings.TrimSpace(name)
	if base == "" {
		if at := strings.IndexByte(email, '@'); at > 0 {
			base = email[:at]
		}
	}
	base = strings.TrimSpace(base)
	if base == "" {
		return "My enterprise"
	}
	out := base + "'s enterprise"
	if len(out) > maxEnterpriseNameLen {
		out = out[:maxEnterpriseNameLen]
	}
	return out
}

// UpdateEnterprise sets the display name of the caller's active enterprise.
// Gated to an enterprise admin (root/admin); a key-authenticated caller is
// refused. The name is trimmed and must be non-blank and within the column
// bound. Returns the updated enterprise.
func (s *service) UpdateEnterprise(ctx context.Context, in *authpb.UpdateEnterpriseRequest) (*authpb.UpdateEnterpriseResponse, error) {
	id, err := s.caller(ctx)
	if err != nil {
		return nil, err
	}
	name := strings.TrimSpace(in.GetName())
	if name == "" {
		return nil, status.Error(codes.InvalidArgument, "The enterprise name is required.")
	}
	if len(name) > maxEnterpriseNameLen {
		return nil, status.Errorf(codes.InvalidArgument, "The enterprise name must be at most %d characters.", maxEnterpriseNameLen)
	}
	err = s.appdata.AuthStore.UpdateEnterpriseName(ctx, id.EnterpriseID, name)
	switch {
	case errors.Is(err, authstore.ErrEnterpriseNotFound):
		return nil, status.Error(codes.NotFound, "The enterprise was not found.")
	case err != nil:
		glog.Errorf("UpdateEnterprise: enterprise=%s: %v", id.EnterpriseID, err)
		return nil, status.Error(codes.Internal, "Failed to update the enterprise.")
	}
	glog.Infof("UpdateEnterprise: enterprise=%s name=%q by=%s", id.EnterpriseID, name, id.UserID)
	return &authpb.UpdateEnterpriseResponse{
		Enterprise: &authpb.Enterprise{EnterpriseId: id.EnterpriseID, Name: name},
	}, nil
}

// roleString maps a grantable proto Role to its stored string, rejecting
// ROLE_ROOT and ROLE_UNSPECIFIED (only admin/member may be granted).
func roleString(r authpb.Role) (string, error) {
	switch r {
	case authpb.Role_ROLE_ADMIN:
		return authstore.RoleAdmin, nil
	case authpb.Role_ROLE_MEMBER:
		return authstore.RoleMember, nil
	default:
		return "", status.Error(codes.InvalidArgument, "The role must be admin or member.")
	}
}

// invitationStatusEnum maps a stored invitation status string to the proto enum.
func invitationStatusEnum(s string) authpb.InvitationStatus {
	switch s {
	case authstore.InviteStatusPending:
		return authpb.InvitationStatus_INVITATION_STATUS_PENDING
	case authstore.InviteStatusAccepted:
		return authpb.InvitationStatus_INVITATION_STATUS_ACCEPTED
	case authstore.InviteStatusRevoked:
		return authpb.InvitationStatus_INVITATION_STATUS_REVOKED
	default:
		return authpb.InvitationStatus_INVITATION_STATUS_UNSPECIFIED
	}
}

// invitationProto maps stored invitation metadata to the proto message (never a
// token value). Zero-value times map to nil timestamps.
func invitationProto(inv *authstore.Invitation) *authpb.Invitation {
	p := &authpb.Invitation{
		InvitationId:    inv.InvitationID,
		EnterpriseId:    inv.EnterpriseID,
		Email:           inv.Email,
		Role:            roleEnum(inv.Role),
		InvitedByUserId: inv.InvitedByUserID,
		Status:          invitationStatusEnum(inv.Status),
	}
	if !inv.CreatedAt.IsZero() {
		p.CreatedAt = timestamppb.New(inv.CreatedAt)
	}
	if !inv.ExpiresAt.IsZero() {
		p.ExpiresAt = timestamppb.New(inv.ExpiresAt)
	}
	return p
}

// memberProto maps a stored enterprise member to the proto message. The stored
// role is either a built-in name (root/admin/member) or a custom role's id; the
// two are surfaced on different fields so a client can tell them apart — a
// built-in on `role`, a custom role's id on `custom_role_id` (with `role` left
// ROLE_UNSPECIFIED).
func memberProto(m *authstore.Member) *authpb.Member {
	p := &authpb.Member{
		UserId: m.UserID,
		Email:  m.Email,
	}
	if authz.IsBuiltinRole(m.Role) {
		p.Role = roleEnum(m.Role)
	} else {
		p.CustomRoleId = m.Role
	}
	if !m.JoinedAt.IsZero() {
		p.JoinedAt = timestamppb.New(m.JoinedAt)
	}
	return p
}

// providerFor returns the configured provider and its canonical name string, or
// a gRPC error when the request names an unsupported provider or that provider
// isn't configured.
func (s *service) providerFor(p authpb.Provider) (oauth.Provider, string, error) {
	switch p {
	case authpb.Provider_PROVIDER_GOOGLE:
		if s.appdata.OAuth == nil || s.appdata.OAuth.Google() == nil {
			return nil, "", status.Error(codes.FailedPrecondition, "Google login is not configured.")
		}
		return s.appdata.OAuth.Google(), "google", nil
	case authpb.Provider_PROVIDER_GITHUB:
		if s.appdata.OAuth == nil || s.appdata.OAuth.GitHub() == nil {
			return nil, "", status.Error(codes.FailedPrecondition, "GitHub login is not configured.")
		}
		return s.appdata.OAuth.GitHub(), "github", nil
	case authpb.Provider_PROVIDER_MICROSOFT:
		if s.appdata.OAuth == nil || s.appdata.OAuth.Microsoft() == nil {
			return nil, "", status.Error(codes.FailedPrecondition, "Microsoft login is not configured.")
		}
		return s.appdata.OAuth.Microsoft(), "microsoft", nil
	case authpb.Provider_PROVIDER_OIDC:
		if s.appdata.OAuth == nil || s.appdata.OAuth.OIDC() == nil {
			return nil, "", status.Error(codes.FailedPrecondition, "OIDC login is not configured.")
		}
		return s.appdata.OAuth.OIDC(), "oidc", nil
	default:
		return nil, "", status.Errorf(codes.Unimplemented, "Provider %s is not implemented yet.", p)
	}
}

// WhoAmI returns the authenticated caller's identity, taken from the context
// the auth interceptor populated after verifying the bearer token.
func (s *service) WhoAmI(ctx context.Context, in *authpb.WhoAmIRequest) (*authpb.WhoAmIResponse, error) {
	id, ok := authctx.From(ctx)
	if !ok {
		return nil, status.Error(codes.Unauthenticated, "No caller identity was found.")
	}
	glog.Infof("WhoAmI: user=%s provider=%s enterprise=%s", id.UserID, id.Provider, id.EnterpriseID)
	// The JWT claims carry no EmailVerified flag, so read it from the store
	// (source of truth). The store is also authoritative for email and provider,
	// which matters for API-key sessions: an API key resolves to the minting
	// user but carries no provider/email (unlike a JWT), so without this those
	// fields would be empty and provider would report PROVIDER_UNSPECIFIED.
	// Best-effort: on a store error we log and fall back to the token-derived
	// fields rather than failing the identity call.
	email, provider, emailVerified := id.Email, id.Provider, false
	if s.appdata.AuthStore != nil {
		if info, err := s.appdata.AuthStore.UserInfo(ctx, id.UserID); err != nil {
			glog.Errorf("WhoAmI: user info: user=%s: %v", id.UserID, err)
		} else {
			email, provider, emailVerified = info.Email, info.Provider, info.EmailVerified
		}
	}
	// Entitlement mirrors the caller's tier/trial state (carried on the verified
	// token via authctx) so the console can render account status without
	// decoding the JWT. WhoAmI is exempt from the trial gate, so it is reachable
	// even when trial_active is false — that is the point.
	//
	// Tier is the EFFECTIVE tier (add-free-tier): a trial past its deadline reports
	// "free", which is the plan it is on, even before the enterprise record has been
	// updated. trial_active stays "usable", so it is true for a lapsed trial too.
	now := time.Now()
	st := entitlements.State{Tier: entitlements.Tier(id.Tier), TrialEndsAt: id.TrialEndsAt}
	ent := &authpb.Entitlement{
		Tier:        string(st.EffectiveTier(now)),
		TrialActive: st.Active(now),
	}
	if !id.TrialEndsAt.IsZero() {
		ent.TrialEndsAt = timestamppb.New(id.TrialEndsAt)
	}
	if stop, ok := s.gatewayStopsAt(ctx, id); ok {
		ent.GatewayStopsAt = timestamppb.New(stop)
	}
	return &authpb.WhoAmIResponse{
		Identity: &authpb.Identity{
			UserId:             id.UserID,
			Email:              email,
			EmailVerified:      emailVerified,
			Provider:           providerEnum(provider),
			ActiveEnterpriseId: id.EnterpriseID,
			Memberships:        s.membershipList(ctx, id.UserID),
		},
		Entitlement: ent,
		Permissions: callerPermissions(ctx),
		ApiKey:      s.callingAPIKey(ctx, id),
		OauthGrant:  s.callingOAuthGrant(ctx, id),
	}, nil
}

// gatewayStopsAt reports when the caller's enterprise's agent gateway stops (or
// stopped) because its plan no longer includes it (gateway-in-trial), for the
// console's warning. ok is false while the plan includes the gateway, on a server
// that does not enforce plans, and for an enterprise with no active gateway
// tokens, which has no gateway to lose. Reads happen only for an enterprise whose
// plan lacks the gateway; a failed read leaves the date out.
func (s *service) gatewayStopsAt(ctx context.Context, id *authctx.Identity) (time.Time, bool) {
	if s.appdata == nil || !s.appdata.GatewayEnforcePlan || s.appdata.AuthStore == nil || s.appdata.GatewayStore == nil {
		return time.Time{}, false
	}
	st, _ := entitlements.NewState(entitlements.Tier(id.Tier), id.TrialEndsAt)
	if st.Ent().GatewayGovernance {
		return time.Time{}, false
	}
	tokens, err := s.appdata.GatewayStore.ListTokens(ctx, id.EnterpriseID, false)
	if err != nil || len(tokens) == 0 {
		if err != nil {
			glog.Warningf("WhoAmI: enterprise=%s: gateway tokens: %v", id.EnterpriseID, err)
		}
		return time.Time{}, false
	}
	start, err := s.appdata.AuthStore.GatewayGraceStart(ctx, id.EnterpriseID)
	if err != nil {
		glog.Warningf("WhoAmI: enterprise=%s: gateway grace: %v", id.EnterpriseID, err)
		return time.Time{}, false
	}
	return entitlements.GatewayStopsAt(st, start)
}

// callingAPIKey describes the API key the caller authenticated with, so a key
// can read its own expiry without the permission to list every key. It shows all
// of the key's own selectors: they are the caller's own reach. Nil for a user
// token, and nil (logged) when the key's row can't be read, so WhoAmI never fails
// on it; a client reads a missing key as "unknown".
func (s *service) callingAPIKey(ctx context.Context, id *authctx.Identity) *authpb.ApiKey {
	if !id.ViaAPIKey || id.APIKeyID == "" || s.appdata.AuthStore == nil {
		return nil
	}
	k, err := s.appdata.AuthStore.GetAPIKey(ctx, id.APIKeyID)
	if err != nil {
		glog.Errorf("WhoAmI: read calling api key %s: %v", id.APIKeyID, err)
		return nil
	}
	return apiKeyProto(k, map[authz.Namespace]bool{
		authz.NamespaceAgent:   true,
		authz.NamespaceDataset: true,
		authz.NamespaceSubject: true,
	})
}

// callingOAuthGrant describes the OAuth grant the caller authenticated with so
// jennah-proxy can apply grant-pinned write targets on bare /mcp requests.
func (s *service) callingOAuthGrant(ctx context.Context, id *authctx.Identity) *authpb.OAuthGrant {
	if !id.ViaOAuth || id.OAuthGrantID == "" || s.appdata.AuthStore == nil {
		return nil
	}
	g, err := s.appdata.AuthStore.GetOAuthGrant(ctx, id.OAuthGrantID)
	if err != nil {
		glog.Errorf("WhoAmI: read calling oauth grant %s: %v", id.OAuthGrantID, err)
		return nil
	}
	return oauthGrantProto(g)
}

// callerPermissions returns the caller's effective permissions in the active
// enterprise as sorted catalog strings, read from the set the authorization
// interceptor resolved (server-side, from the membership role) and attached to
// the context. Empty when none were attached — e.g. auth/RBAC not configured, so
// the interceptor ran in pass-through mode; the console then falls back to the
// built-in role.
func callerPermissions(ctx context.Context) []string {
	perms, ok := authz.FromContext(ctx)
	if !ok {
		return nil
	}
	set := perms.Slice()
	out := make([]string, len(set))
	for i, p := range set {
		out[i] = string(p)
	}
	return out
}

// providerEnum maps the provider string carried in the token to the proto enum.
func providerEnum(p string) authpb.Provider {
	switch p {
	case "google":
		return authpb.Provider_PROVIDER_GOOGLE
	case "github":
		return authpb.Provider_PROVIDER_GITHUB
	case "microsoft":
		return authpb.Provider_PROVIDER_MICROSOFT
	case "oidc":
		return authpb.Provider_PROVIDER_OIDC
	case authstore.ProviderRipple:
		return authpb.Provider_PROVIDER_RIPPLE
	default:
		return authpb.Provider_PROVIDER_UNSPECIFIED
	}
}

// roleEnum maps a stored membership role string to the proto Role enum.
func roleEnum(r string) authpb.Role {
	switch r {
	case authstore.RoleRoot:
		return authpb.Role_ROLE_ROOT
	case authstore.RoleAdmin:
		return authpb.Role_ROLE_ADMIN
	case authstore.RoleMember:
		return authpb.Role_ROLE_MEMBER
	default:
		return authpb.Role_ROLE_UNSPECIFIED
	}
}

// MembershipList resolves every enterprise the user belongs to as proto
// Memberships. Identity enrichment is best-effort: on a store error it logs and
// returns nil so the caller still gets its core identity rather than an error.
func MembershipList(ctx context.Context, appdata *app.Data, userID string) []*authpb.Membership {
	if appdata == nil || appdata.AuthStore == nil {
		return nil
	}
	ms, err := appdata.AuthStore.MembershipsFor(ctx, userID)
	if err != nil {
		glog.Errorf("membershipList: user=%s: %v", userID, err)
		return nil
	}
	out := make([]*authpb.Membership, 0, len(ms))
	for _, m := range ms {
		mp := &authpb.Membership{
			EnterpriseId:   m.EnterpriseID,
			EnterpriseName: m.EnterpriseName,
		}
		// A built-in role is surfaced on `role`; a custom role's id on
		// `custom_role_id` (with `role` left ROLE_UNSPECIFIED), matching memberProto.
		if authz.IsBuiltinRole(m.Role) {
			mp.Role = roleEnum(m.Role)
		} else {
			mp.CustomRoleId = m.Role
		}
		out = append(out, mp)
	}
	return out
}

func (s *service) membershipList(ctx context.Context, userID string) []*authpb.Membership {
	return MembershipList(ctx, s.appdata, userID)
}
