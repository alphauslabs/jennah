package main

import (
	"encoding/json"
	"io"
	"net/http"
	"strconv"

	authpb "github.com/alphauslabs/jennah-sdk-go/jennah/auth/v1"
	"github.com/golang/glog"
	"google.golang.org/genproto/googleapis/rpc/errdetails"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// maxRippleBody caps a Ripple sign-in request body. The fields are a username,
// a password, and short codes.
const maxRippleBody = 8 << 10

// rippleLogin relays a Ripple username/password sign-in (add-ripple-login) to
// the backend's RipplePasswordLogin and returns JSON. The body carries the
// password, so this handler never logs it or echoes it: errors are rendered
// from the backend status alone.
//
// Response, 200: one of
//
//	{"challenge":"authenticator"|"email"}
//	{"code":"...", "is_new_user":bool}                       (response_mode "code")
//	{"access_token","refresh_token","token_type","expires_in","is_new_user"}
//
// Errors: {"error":<reason or code>, "message":..., "attempts_left":n?} with
// 400/401/403/429/501/503/500.
func (h *authHandlers) rippleLogin(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	var body struct {
		Username     string `json:"username"`
		Password     string `json:"password"`
		MFACode      string `json:"mfa_code"`
		EmailCode    string `json:"email_code"`
		ResponseMode string `json:"response_mode"` // "code" for a confidential client
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, maxRippleBody)).Decode(&body); err != nil {
		writeRippleError(w, status.Error(codes.InvalidArgument, "Invalid JSON body."))
		return
	}
	resp, err := h.client.RipplePasswordLogin(r.Context(), &authpb.RipplePasswordLoginRequest{
		Username:     body.Username,
		Password:     body.Password,
		MfaCode:      body.MFACode,
		EmailCode:    body.EmailCode,
		ResponseMode: parseResponseMode(body.ResponseMode),
		ClientIp:     sourceAddr(r),
	})
	if err != nil {
		writeRippleError(w, err)
		return
	}
	switch {
	case resp.GetChallenge() == authpb.RipplePasswordLoginResponse_CHALLENGE_AUTHENTICATOR:
		writeJSON(w, map[string]any{"challenge": "authenticator"})
	case resp.GetChallenge() == authpb.RipplePasswordLoginResponse_CHALLENGE_EMAIL:
		writeJSON(w, map[string]any{"challenge": "email"})
	case resp.GetCode() != "":
		writeJSON(w, map[string]any{"code": resp.GetCode(), "is_new_user": resp.GetIsNewUser()})
	default:
		writeJSON(w, map[string]any{
			"access_token":  resp.GetAccessToken(),
			"refresh_token": resp.GetRefreshToken(),
			"token_type":    "Bearer",
			"expires_in":    resp.GetExpiresIn(),
			"is_new_user":   resp.GetIsNewUser(),
		})
	}
}

// rippleEmailCode asks the backend to have Ripple email a one-time code.
// Always 204 on success, whether or not the username exists.
func (h *authHandlers) rippleEmailCode(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	var body struct {
		Username string `json:"username"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, maxRippleBody)).Decode(&body); err != nil {
		writeRippleError(w, status.Error(codes.InvalidArgument, "Invalid JSON body."))
		return
	}
	if _, err := h.client.RequestRippleEmailCode(r.Context(), &authpb.RequestRippleEmailCodeRequest{
		Username: body.Username,
		ClientIp: sourceAddr(r),
	}); err != nil {
		writeRippleError(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// writeRippleError renders a backend status as JSON. "error" is the ErrorInfo
// reason when the backend attached one (RIPPLE_ACCOUNT_LOCKED, ...), else the
// gRPC code name, so clients can branch without parsing the message. Only the
// code is logged: the backend's messages never contain request fields, but
// there is no reason to log them either.
func writeRippleError(w http.ResponseWriter, err error) {
	st := status.Convert(err)
	out := map[string]any{"error": st.Code().String(), "message": st.Message()}
	for _, d := range st.Details() {
		if ei, ok := d.(*errdetails.ErrorInfo); ok && ei.GetReason() != "" {
			out["error"] = ei.GetReason()
			if v, ok := ei.GetMetadata()["attempts_left"]; ok {
				if n, err := strconv.Atoi(v); err == nil {
					out["attempts_left"] = n
				}
			}
		}
	}
	code := rippleHTTPStatus(st.Code())
	if code >= 500 {
		glog.Errorf("auth ripple failed: code=%v", st.Code())
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(out)
}

func rippleHTTPStatus(c codes.Code) int {
	switch c {
	case codes.InvalidArgument:
		return http.StatusBadRequest
	case codes.Unauthenticated:
		return http.StatusUnauthorized
	case codes.PermissionDenied:
		return http.StatusForbidden
	case codes.ResourceExhausted:
		return http.StatusTooManyRequests
	case codes.Unimplemented:
		return http.StatusNotImplemented
	case codes.Unavailable:
		return http.StatusServiceUnavailable
	default:
		return http.StatusInternalServerError
	}
}
