package main

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	authpb "github.com/alphauslabs/jennah-sdk-go/jennah/auth/v1"
	"google.golang.org/genproto/googleapis/rpc/errdetails"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// fakeRippleAuth implements the two Ripple RPCs; any other method panics on
// the nil embedded interface, which no test reaches.
type fakeRippleAuth struct {
	authpb.AuthServiceClient
	resp     *authpb.RipplePasswordLoginResponse
	err      error
	gotLogin *authpb.RipplePasswordLoginRequest
	gotCode  *authpb.RequestRippleEmailCodeRequest
}

func (f *fakeRippleAuth) RipplePasswordLogin(_ context.Context, in *authpb.RipplePasswordLoginRequest, _ ...grpc.CallOption) (*authpb.RipplePasswordLoginResponse, error) {
	f.gotLogin = in
	return f.resp, f.err
}

func (f *fakeRippleAuth) RequestRippleEmailCode(_ context.Context, in *authpb.RequestRippleEmailCodeRequest, _ ...grpc.CallOption) (*authpb.RequestRippleEmailCodeResponse, error) {
	f.gotCode = in
	return &authpb.RequestRippleEmailCodeResponse{}, f.err
}

func postRipple(t *testing.T, h http.HandlerFunc, path, body string) (*httptest.ResponseRecorder, map[string]any) {
	t.Helper()
	r := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
	r.Header.Set("X-Forwarded-For", "203.0.113.7, 10.0.0.1")
	w := httptest.NewRecorder()
	h(w, r)
	out := map[string]any{}
	if w.Body.Len() > 0 {
		_ = json.Unmarshal(w.Body.Bytes(), &out)
	}
	return w, out
}

func reasonErr(code codes.Code, reason string, md map[string]string) error {
	st, _ := status.New(code, "msg").WithDetails(&errdetails.ErrorInfo{Reason: reason, Metadata: md})
	return st.Err()
}

func TestRippleLoginForwardsAndRendersOutcomes(t *testing.T) {
	cases := []struct {
		name   string
		resp   *authpb.RipplePasswordLoginResponse
		status int
		check  func(t *testing.T, out map[string]any)
	}{
		{"tokens", &authpb.RipplePasswordLoginResponse{AccessToken: "at", RefreshToken: "rt", ExpiresIn: 3600}, 200,
			func(t *testing.T, out map[string]any) {
				if out["access_token"] != "at" || out["refresh_token"] != "rt" || out["token_type"] != "Bearer" {
					t.Fatalf("out = %v", out)
				}
			}},
		{"code", &authpb.RipplePasswordLoginResponse{Code: "c1", ResponseMode: authpb.ResponseMode_RESPONSE_MODE_CODE}, 200,
			func(t *testing.T, out map[string]any) {
				if out["code"] != "c1" || out["access_token"] != nil {
					t.Fatalf("out = %v", out)
				}
			}},
		{"authenticator", &authpb.RipplePasswordLoginResponse{Challenge: authpb.RipplePasswordLoginResponse_CHALLENGE_AUTHENTICATOR}, 200,
			func(t *testing.T, out map[string]any) {
				if out["challenge"] != "authenticator" || len(out) != 1 {
					t.Fatalf("out = %v", out)
				}
			}},
		{"email", &authpb.RipplePasswordLoginResponse{Challenge: authpb.RipplePasswordLoginResponse_CHALLENGE_EMAIL}, 200,
			func(t *testing.T, out map[string]any) {
				if out["challenge"] != "email" {
					t.Fatalf("out = %v", out)
				}
			}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := &fakeRippleAuth{resp: tc.resp}
			h := &authHandlers{client: f}
			w, out := postRipple(t, h.rippleLogin, "/auth/ripple/login",
				`{"username":"alice","password":"pw","mfa_code":"1","email_code":"2","response_mode":"code"}`)
			if w.Code != tc.status {
				t.Fatalf("status = %d, body %s", w.Code, w.Body)
			}
			tc.check(t, out)
			in := f.gotLogin
			if in.GetUsername() != "alice" || in.GetPassword() != "pw" || in.GetMfaCode() != "1" || in.GetEmailCode() != "2" ||
				in.GetResponseMode() != authpb.ResponseMode_RESPONSE_MODE_CODE || in.GetClientIp() != "203.0.113.7" {
				t.Fatalf("forwarded = %+v", in)
			}
		})
	}
}

func TestRippleLoginErrors(t *testing.T) {
	cases := []struct {
		name   string
		err    error
		status int
		reason string
		left   float64
	}{
		{"lock warning", reasonErr(codes.Unauthenticated, "RIPPLE_LOCK_WARNING", map[string]string{"attempts_left": "2"}), 401, "RIPPLE_LOCK_WARNING", 2},
		{"bad creds", status.Error(codes.Unauthenticated, "no"), 401, "Unauthenticated", 0},
		{"locked", reasonErr(codes.PermissionDenied, "RIPPLE_ACCOUNT_LOCKED", nil), 403, "RIPPLE_ACCOUNT_LOCKED", 0},
		{"org", reasonErr(codes.PermissionDenied, "RIPPLE_ORG_NOT_ACTIVATED", nil), 403, "RIPPLE_ORG_NOT_ACTIVATED", 0},
		{"throttled", status.Error(codes.ResourceExhausted, "wait"), 429, "ResourceExhausted", 0},
		{"down", status.Error(codes.Unavailable, "down"), 503, "Unavailable", 0},
		{"disabled", status.Error(codes.Unimplemented, "off"), 501, "Unimplemented", 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h := &authHandlers{client: &fakeRippleAuth{err: tc.err}}
			w, out := postRipple(t, h.rippleLogin, "/auth/ripple/login", `{"username":"u","password":"Secret-PW-123"}`)
			if w.Code != tc.status || out["error"] != tc.reason {
				t.Fatalf("status %d out %v, want %d %s", w.Code, out, tc.status, tc.reason)
			}
			if tc.left > 0 && out["attempts_left"] != tc.left {
				t.Fatalf("attempts_left = %v", out["attempts_left"])
			}
			if bytes.Contains(w.Body.Bytes(), []byte("Secret-PW-123")) {
				t.Fatal("response echoes the password")
			}
		})
	}
}

func TestRippleLoginRejectsBadInput(t *testing.T) {
	h := &authHandlers{client: &fakeRippleAuth{}}
	w, _ := postRipple(t, h.rippleLogin, "/auth/ripple/login", `not json`)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("bad json: %d", w.Code)
	}
	r := httptest.NewRequest(http.MethodGet, "/auth/ripple/login", nil)
	rec := httptest.NewRecorder()
	h.rippleLogin(rec, r)
	if rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("GET: %d", rec.Code)
	}
}

func TestRippleEmailCode(t *testing.T) {
	f := &fakeRippleAuth{}
	h := &authHandlers{client: f}
	w, _ := postRipple(t, h.rippleEmailCode, "/auth/ripple/email-code", `{"username":"alice"}`)
	if w.Code != http.StatusNoContent || f.gotCode.GetUsername() != "alice" || f.gotCode.GetClientIp() != "203.0.113.7" {
		t.Fatalf("status %d, forwarded %+v", w.Code, f.gotCode)
	}
}
