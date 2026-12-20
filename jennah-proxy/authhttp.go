package main

import (
	"encoding/json"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"text/template"

	authpb "github.com/alphauslabs/jennah-sdk-go/jennah/auth/v1"
	"github.com/golang/glog"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
)

// oauthCookie is the __Host- prefixed cookie carrying the sealed OAuth state
// between /login and /callback on HTTPS / non-loopback origins. The __Host-
// prefix forces Secure + Path=/ + no Domain, so the browser only returns it to
// this exact host over HTTPS. On plain-HTTP loopback (local Docker Compose),
// browsers reject __Host- cookies without Secure, so oauthCookieLocal is used.
const (
	oauthCookie      = "__Host-jennah_oauth"
	oauthCookieLocal = "jennah_oauth"
)

// authHandlers serve the hand-written browser OAuth endpoints. They hold no
// state and no secrets: every stateful step is a gRPC call to the backend. The
// proxy only shuttles the cookie and the final redirect.
type authHandlers struct {
	client authpb.AuthServiceClient
	// publicBaseURL is the proxy's public origin, used to build the absolute
	// device-login app_redirect the backend validates. Empty => derive from the
	// request host (assuming https at the TLS-terminating LB).
	publicBaseURL string
}

func (h *authHandlers) googleLogin(w http.ResponseWriter, r *http.Request) {
	h.startLogin(w, r, authpb.Provider_PROVIDER_GOOGLE)
}

func (h *authHandlers) googleCallback(w http.ResponseWriter, r *http.Request) {
	h.callback(w, r, authpb.Provider_PROVIDER_GOOGLE)
}

func (h *authHandlers) githubLogin(w http.ResponseWriter, r *http.Request) {
	h.startLogin(w, r, authpb.Provider_PROVIDER_GITHUB)
}

func (h *authHandlers) githubCallback(w http.ResponseWriter, r *http.Request) {
	h.callback(w, r, authpb.Provider_PROVIDER_GITHUB)
}

func (h *authHandlers) microsoftLogin(w http.ResponseWriter, r *http.Request) {
	h.startLogin(w, r, authpb.Provider_PROVIDER_MICROSOFT)
}

func (h *authHandlers) microsoftCallback(w http.ResponseWriter, r *http.Request) {
	h.callback(w, r, authpb.Provider_PROVIDER_MICROSOFT)
}

func (h *authHandlers) oidcLogin(w http.ResponseWriter, r *http.Request) {
	h.startLogin(w, r, authpb.Provider_PROVIDER_OIDC)
}

func (h *authHandlers) oidcCallback(w http.ResponseWriter, r *http.Request) {
	h.callback(w, r, authpb.Provider_PROVIDER_OIDC)
}

// startLogin asks the backend for an authorize URL + sealed state, stores the
// state in the __Host- cookie, and 302s the browser to the provider.
func (h *authHandlers) startLogin(w http.ResponseWriter, r *http.Request, provider authpb.Provider) {
	resp, err := h.client.StartLogin(r.Context(), &authpb.StartLoginRequest{
		Provider:     provider,
		ClientType:   authpb.ClientType_CLIENT_TYPE_WEB,
		AppRedirect:  r.URL.Query().Get("redirect_uri"),
		ResponseMode: parseResponseMode(r.URL.Query().Get("response_mode")),
	})
	if err != nil {
		writeGRPCError(w, "start login", err)
		return
	}
	if resp.GetState() != "" {
		cookieName, secure := oauthStateCookieParams(r)
		http.SetCookie(w, &http.Cookie{
			Name:     cookieName,
			Value:    resp.GetState(),
			Path:     "/",
			MaxAge:   600, // matches the backend's oauthStateTTL
			Secure:   secure,
			HttpOnly: true,
			SameSite: http.SameSiteLaxMode, // Lax so it survives the top-level redirect back from the provider
		})
	}
	http.Redirect(w, r, resp.GetAuthorizeUrl(), http.StatusFound)
}

// callback reads the code + state from the provider redirect and the sealed
// state from the cookie, calls the backend to complete the exchange, clears the
// cookie, and 302s to the app. Delivery depends on the resolved response mode:
// FRAGMENT puts the tokens in the URL fragment (public client / test harness);
// CODE puts a single-use one-time code in the query (confidential BFF), which the
// client redeems back-channel via /auth/token so no token reaches the browser.
func (h *authHandlers) callback(w http.ResponseWriter, r *http.Request, provider authpb.Provider) {
	q := r.URL.Query()
	if e := q.Get("error"); e != "" {
		http.Error(w, "provider error: "+e+" "+q.Get("error_description"), http.StatusBadRequest)
		return
	}

	cookieName, secure := oauthStateCookieParams(r)
	var cookieState string
	if c, err := r.Cookie(cookieName); err == nil {
		cookieState = c.Value
	}
	// Clear the state cookie regardless of outcome (single use).
	http.SetCookie(w, &http.Cookie{
		Name: cookieName, Value: "", Path: "/", MaxAge: -1,
		Secure: secure, HttpOnly: true, SameSite: http.SameSiteLaxMode,
	})

	resp, err := h.client.CompleteLogin(r.Context(), &authpb.CompleteLoginRequest{
		Provider:      provider,
		Code:          q.Get("code"),
		CallbackState: q.Get("state"),
		CookieState:   cookieState,
	})
	if err != nil {
		writeGRPCError(w, "complete login", err)
		return
	}

	target := resp.GetAppRedirect()
	if target == "" {
		target = "/"
	}

	// Device-login approval: the backend has already bound the tokens to the CLI's
	// device grant and returns no tokens/code. Just land the browser on the
	// device-complete page; the CLI collects tokens via PollDeviceLogin.
	if u, err := url.Parse(target); err == nil && u.Path == "/auth/device/complete" {
		http.Redirect(w, r, target, http.StatusFound)
		return
	}

	// CODE mode: deliver only a single-use ?code — never tokens. Append it as a
	// query param, preserving any existing query on the validated app_redirect.
	if resp.GetResponseMode() == authpb.ResponseMode_RESPONSE_MODE_CODE {
		u, err := url.Parse(target)
		if err != nil {
			http.Error(w, "invalid redirect target", http.StatusInternalServerError)
			return
		}
		qq := u.Query()
		qq.Set("code", resp.GetCode())
		u.RawQuery = qq.Encode()
		http.Redirect(w, r, u.String(), http.StatusFound)
		return
	}

	// FRAGMENT mode: tokens in the URL fragment.
	frag := url.Values{}
	frag.Set("access_token", resp.GetAccessToken())
	frag.Set("refresh_token", resp.GetRefreshToken())
	frag.Set("token_type", "Bearer")
	frag.Set("expires_in", strconv.FormatInt(resp.GetExpiresIn(), 10))
	http.Redirect(w, r, target+"#"+frag.Encode(), http.StatusFound)
}

// devicePage renders the device verification form. Once a user_code + provider
// are present (form submitted, or a verification_uri_complete link followed) it
// bounces into the ordinary /auth/{provider}/login carrying a device-approval
// app_redirect, so the existing web login approves the CLI's device grant.
func (h *authHandlers) devicePage(w http.ResponseWriter, r *http.Request) {
	uc := strings.ToUpper(strings.TrimSpace(r.URL.Query().Get("user_code")))
	provider := r.URL.Query().Get("provider")
	if uc != "" && provider != "" {
		if provider != "google" && provider != "github" && provider != "microsoft" && provider != "oidc" {
			http.Error(w, "unknown provider", http.StatusBadRequest)
			return
		}
		base := h.publicBaseURL
		if base == "" {
			scheme := "https://"
			if !oauthCookieSecure(r) {
				scheme = "http://"
			}
			base = scheme + r.Host
		}
		redirectURI := strings.TrimRight(base, "/") + "/auth/device/complete?device_uc=" + url.QueryEscape(uc)
		loginURL := "/auth/" + provider + "/login?redirect_uri=" + url.QueryEscape(redirectURI)
		http.Redirect(w, r, loginURL, http.StatusFound)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	if err := deviceLoginTmpl.Execute(w, map[string]string{"UserCode": uc}); err != nil {
		glog.Errorf("devicePage: render: %v", err)
	}
}

// deviceComplete is the landing page shown after a device login is approved. The
// tokens have already been delivered to the CLI via PollDeviceLogin, so this
// page only tells the user they can return to their terminal.
func (h *authHandlers) deviceComplete(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	_, _ = w.Write([]byte(deviceCompleteHTML))
}

// deviceLoginTmpl is the verification page. html/template escapes UserCode in the
// value attribute, so a reflected code can't inject markup.
var deviceLoginTmpl = template.Must(template.New("device").Parse(`<!doctype html>
<html lang="en"><head>
<meta charset="utf-8"><meta name="viewport" content="width=device-width, initial-scale=1">
<title>Authorize device — jennah</title>
<style>
 body{font:16px system-ui,sans-serif;max-width:28rem;margin:4rem auto;padding:0 1rem;color:#111}
 h1{font-size:1.4rem} input{font:inherit;letter-spacing:.15em;text-transform:uppercase;padding:.6rem;width:100%;box-sizing:border-box;text-align:center}
 .row{display:flex;flex-wrap:wrap;gap:.5rem;margin-top:1rem} button{font:inherit;flex:1 1 11rem;padding:.6rem;cursor:pointer}
</style></head><body>
<h1>Authorize this device</h1>
<p>Enter the code shown in your terminal, then continue with your provider.</p>
<form method="GET" action="/auth/device">
 <input name="user_code" value="{{.UserCode}}" placeholder="XXXX-XXXX" autofocus required autocomplete="off" spellcheck="false">
 <div class="row">
  <button name="provider" value="google" type="submit">Continue with Google</button>
  <button name="provider" value="github" type="submit">Continue with GitHub</button>
  <button name="provider" value="microsoft" type="submit">Continue with Microsoft</button>
  <button name="provider" value="oidc" type="submit">Continue with SSO (OIDC)</button>
 </div>
</form>
</body></html>`))

// deviceCompleteHTML is the static success landing page.
const deviceCompleteHTML = `<!doctype html>
<html lang="en"><head>
<meta charset="utf-8"><meta name="viewport" content="width=device-width, initial-scale=1">
<title>Device authorized — jennah</title>
<style>body{font:16px system-ui,sans-serif;max-width:28rem;margin:4rem auto;padding:0 1rem;text-align:center}</style>
</head><body>
<p>You're signed in. You can close this tab and return to your terminal.</p>
</body></html>`

// parseResponseMode maps the `response_mode` login query param to the proto
// enum. Only "code" opts into the confidential-client flow; anything else
// (including empty) leaves it unspecified so the backend defaults to FRAGMENT.
func parseResponseMode(s string) authpb.ResponseMode {
	if s == "code" {
		return authpb.ResponseMode_RESPONSE_MODE_CODE
	}
	return authpb.ResponseMode_RESPONSE_MODE_UNSPECIFIED
}

// token redeems a CODE-mode one-time code for the minted tokens. ExchangeCode is
// an allowlisted (unauthenticated) RPC — the code itself is the credential — so
// no bearer is required. Called server-to-server by a confidential client (BFF).
func (h *authHandlers) token(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	var body struct {
		Code string `json:"code"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		http.Error(w, "invalid json body", http.StatusBadRequest)
		return
	}
	resp, err := h.client.ExchangeCode(r.Context(), &authpb.ExchangeCodeRequest{Code: body.Code})
	if err != nil {
		writeGRPCError(w, "token exchange", err)
		return
	}
	writeJSON(w, map[string]any{
		"access_token":  resp.GetAccessToken(),
		"refresh_token": resp.GetRefreshToken(),
		"token_type":    resp.GetTokenType(),
		"expires_in":    resp.GetExpiresIn(),
		"is_new_user":   resp.GetIsNewUser(),
	})
}

// deviceStart begins a CLI device login: it calls StartDeviceLogin and returns
// the codes + verification URI as JSON. StartDeviceLogin is allowlisted
// (unauthenticated) — the caller has no token yet. Called by the `jennah` CLI.
func (h *authHandlers) deviceStart(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	var body struct {
		Provider string `json:"provider"` // optional hint: "google" | "github"
	}
	_ = json.NewDecoder(r.Body).Decode(&body) // body is optional
	resp, err := h.client.StartDeviceLogin(r.Context(), &authpb.StartDeviceLoginRequest{
		Provider: parseProvider(body.Provider),
	})
	if err != nil {
		writeGRPCError(w, "device start", err)
		return
	}
	writeJSON(w, map[string]any{
		"device_code":               resp.GetDeviceCode(),
		"user_code":                 resp.GetUserCode(),
		"verification_uri":          resp.GetVerificationUri(),
		"verification_uri_complete": resp.GetVerificationUriComplete(),
		"interval":                  resp.GetInterval(),
		"expires_in":                resp.GetExpiresIn(),
	})
}

// devicePoll reports the state of a CLI device login. The CLI polls with its
// device_code until the status is "approved" (tokens included) or terminal.
func (h *authHandlers) devicePoll(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	var body struct {
		DeviceCode string `json:"device_code"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		http.Error(w, "invalid json body", http.StatusBadRequest)
		return
	}
	resp, err := h.client.PollDeviceLogin(r.Context(), &authpb.PollDeviceLoginRequest{DeviceCode: body.DeviceCode})
	if err != nil {
		writeGRPCError(w, "device poll", err)
		return
	}
	out := map[string]any{"status": deviceStatusString(resp.GetStatus())}
	if resp.GetStatus() == authpb.PollDeviceLoginResponse_STATUS_APPROVED {
		out["access_token"] = resp.GetAccessToken()
		out["refresh_token"] = resp.GetRefreshToken()
		out["token_type"] = "Bearer"
		out["expires_in"] = resp.GetExpiresIn()
	}
	writeJSON(w, out)
}

// parseProvider maps the CLI's provider hint to the proto enum; unknown/empty
// leaves it unspecified (the user picks on the verification page).
func parseProvider(s string) authpb.Provider {
	switch s {
	case "google":
		return authpb.Provider_PROVIDER_GOOGLE
	case "github":
		return authpb.Provider_PROVIDER_GITHUB
	case "microsoft":
		return authpb.Provider_PROVIDER_MICROSOFT
	case "oidc":
		return authpb.Provider_PROVIDER_OIDC
	default:
		return authpb.Provider_PROVIDER_UNSPECIFIED
	}
}

// deviceStatusString renders the poll status enum as a stable lowercase string
// for the JSON API the CLI consumes.
func deviceStatusString(s authpb.PollDeviceLoginResponse_Status) string {
	switch s {
	case authpb.PollDeviceLoginResponse_STATUS_PENDING:
		return "pending"
	case authpb.PollDeviceLoginResponse_STATUS_APPROVED:
		return "approved"
	case authpb.PollDeviceLoginResponse_STATUS_DENIED:
		return "denied"
	case authpb.PollDeviceLoginResponse_STATUS_EXPIRED:
		return "expired"
	default:
		return "unspecified"
	}
}

// refresh re-mints an access token from the refresh token in the JSON body.
// RefreshToken is an allowlisted (unauthenticated) RPC, so no bearer is needed.
func (h *authHandlers) refresh(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	var body struct {
		RefreshToken string `json:"refresh_token"`
		EnterpriseID string `json:"enterprise_id"` // optional: switch active enterprise on re-mint
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		http.Error(w, "invalid json body", http.StatusBadRequest)
		return
	}
	resp, err := h.client.RefreshToken(r.Context(), &authpb.RefreshTokenRequest{
		RefreshToken: body.RefreshToken,
		EnterpriseId: body.EnterpriseID,
	})
	if err != nil {
		writeGRPCError(w, "refresh", err)
		return
	}
	writeJSON(w, map[string]any{
		"access_token":  resp.GetAccessToken(),
		"refresh_token": resp.GetRefreshToken(),
		"token_type":    "Bearer",
		"expires_in":    resp.GetExpiresIn(),
	})
}

// logout revokes the refresh session. Logout requires auth, so the caller's
// Authorization header is forwarded to the backend as gRPC metadata.
func (h *authHandlers) logout(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	var body struct {
		RefreshToken string `json:"refresh_token"`
	}
	_ = json.NewDecoder(r.Body).Decode(&body) // body is optional

	ctx := r.Context()
	if authz := r.Header.Get("Authorization"); authz != "" {
		ctx = metadata.AppendToOutgoingContext(ctx, "authorization", authz)
	}
	if _, err := h.client.Logout(ctx, &authpb.LogoutRequest{RefreshToken: body.RefreshToken}); err != nil {
		writeGRPCError(w, "logout", err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// writeJSON writes v as a JSON response.
func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	if err := json.NewEncoder(w).Encode(v); err != nil {
		glog.Errorf("writeJSON failed: %v", err)
	}
}

// writeGRPCError maps a backend gRPC status to an HTTP status + plain message.
func writeGRPCError(w http.ResponseWriter, what string, err error) {
	st, _ := status.FromError(err)
	glog.Errorf("auth %s failed: %v", what, err)
	http.Error(w, what+": "+st.Message(), runtimeHTTPStatus(st.Code().String()))
}

// runtimeHTTPStatus maps the common auth gRPC codes to HTTP; anything else is a
// 500. Kept tiny on purpose — the proxy shouldn't grow a full code table.
func runtimeHTTPStatus(code string) int {
	switch code {
	case "Unauthenticated":
		return http.StatusUnauthorized
	case "PermissionDenied":
		return http.StatusForbidden
	case "InvalidArgument":
		return http.StatusBadRequest
	case "Unimplemented":
		return http.StatusNotImplemented
	case "FailedPrecondition":
		return http.StatusPreconditionFailed
	default:
		return http.StatusInternalServerError
	}
}

// oauthStateCookieParams returns the cookie name and Secure flag for the OAuth
// state cookie. All HTTPS and non-loopback requests keep the strict
// __Host-jennah_oauth + Secure=true pair; plain-HTTP loopback requests drop the
// __Host- prefix because browsers reject __Host- cookies without Secure.
func oauthStateCookieParams(r *http.Request) (name string, secure bool) {
	if oauthCookieSecure(r) {
		return oauthCookie, true
	}
	return oauthCookieLocal, false
}

// oauthCookieSecure returns true for all non-loopback hosts and all HTTPS
// requests. Only plain-HTTP loopback requests (localhost, 127.0.0.1, ::1) omit
// the Secure attribute so local Docker Compose OAuth/OIDC callbacks work across
// Safari, Firefox, Chrome, and strict HTTP clients.
func oauthCookieSecure(r *http.Request) bool {
	if r == nil || r.TLS != nil || strings.EqualFold(strings.TrimSpace(r.Header.Get("X-Forwarded-Proto")), "https") {
		return true
	}
	host := strings.TrimSpace(r.Host)
	if h, _, err := net.SplitHostPort(host); err == nil {
		host = h
	}
	host = strings.Trim(strings.ToLower(host), "[]")
	return host != "localhost" && host != "127.0.0.1" && host != "::1"
}
