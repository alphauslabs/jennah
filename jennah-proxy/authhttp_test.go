package main

import (
	"crypto/tls"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	authpb "github.com/alphauslabs/jennah-sdk-go/jennah/auth/v1"
)

func TestParseProvider(t *testing.T) {
	if got := parseProvider("microsoft"); got != authpb.Provider_PROVIDER_MICROSOFT {
		t.Fatalf("parseProvider(microsoft) = %v, want PROVIDER_MICROSOFT", got)
	}
	if got := parseProvider("unknown"); got != authpb.Provider_PROVIDER_UNSPECIFIED {
		t.Fatalf("parseProvider(unknown) = %v, want PROVIDER_UNSPECIFIED", got)
	}
}

func TestOAuthCookieSecure(t *testing.T) {
	tests := []struct {
		name  string
		host  string
		tls   bool
		proto string
		want  bool
	}{
		{"plain localhost", "localhost:8090", false, "", false},
		{"plain 127.0.0.1", "127.0.0.1:8090", false, "", false},
		{"plain ipv6 loopback", "[::1]:8090", false, "", false},
		{"https localhost via proxy", "localhost:8090", false, "https", true},
		{"direct tls localhost", "localhost:8090", true, "", true},
		{"production host without header", "jennah.example.com", false, "", true},
		{"production host with https", "jennah.example.com", false, "https", true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, "http://"+tc.host+"/auth/oidc/login", nil)
			req.Host = tc.host
			if tc.tls {
				req.TLS = &tls.ConnectionState{}
			}
			if tc.proto != "" {
				req.Header.Set("X-Forwarded-Proto", tc.proto)
			}
			if got := oauthCookieSecure(req); got != tc.want {
				t.Fatalf("oauthCookieSecure(%s) = %v, want %v", tc.name, got, tc.want)
			}
			gotName, gotSecure := oauthStateCookieParams(req)
			wantName := oauthCookie
			if !tc.want {
				wantName = oauthCookieLocal
			}
			if gotName != wantName || gotSecure != tc.want {
				t.Fatalf("oauthStateCookieParams(%s) = (%q, %v), want (%q, %v)", tc.name, gotName, gotSecure, wantName, tc.want)
			}
		})
	}
}

func TestDevicePageFormIncludesOIDC(t *testing.T) {
	h := &authHandlers{}
	req := httptest.NewRequest(http.MethodGet, "http://localhost:8090/auth/device?user_code=ab12-cd34", nil)
	rec := httptest.NewRecorder()
	h.devicePage(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want %d", rec.Code, http.StatusOK)
	}
	body := rec.Body.String()
	for _, want := range []string{
		`value="AB12-CD34"`,
		`value="google"`,
		`value="github"`,
		`value="microsoft"`,
		`value="oidc"`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("device page HTML missing %s", want)
		}
	}
}

func TestDevicePageRedirectSchemeAndProvider(t *testing.T) {
	tests := []struct {
		name          string
		publicBaseURL string
		host          string
		proto         string
		provider      string
		wantStatus    int
		wantRedirect  string
	}{
		{
			name:         "plain http loopback falls back to http",
			host:         "localhost:8090",
			provider:     "oidc",
			wantStatus:   http.StatusFound,
			wantRedirect: "http://localhost:8090/auth/device/complete?device_uc=ABCD-1234",
		},
		{
			name:         "https loopback via proxy uses https",
			host:         "localhost:8090",
			proto:        "https",
			provider:     "oidc",
			wantStatus:   http.StatusFound,
			wantRedirect: "https://localhost:8090/auth/device/complete?device_uc=ABCD-1234",
		},
		{
			name:         "production host defaults to https",
			host:         "jennah.example.com",
			provider:     "oidc",
			wantStatus:   http.StatusFound,
			wantRedirect: "https://jennah.example.com/auth/device/complete?device_uc=ABCD-1234",
		},
		{
			name:          "explicit publicBaseURL takes precedence",
			publicBaseURL: "http://custom.local:9000/",
			host:          "jennah.example.com",
			provider:      "oidc",
			wantStatus:    http.StatusFound,
			wantRedirect:  "http://custom.local:9000/auth/device/complete?device_uc=ABCD-1234",
		},
		{
			name:       "unknown provider returns 400",
			host:       "localhost:8090",
			provider:   "bogus",
			wantStatus: http.StatusBadRequest,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			h := &authHandlers{publicBaseURL: tc.publicBaseURL}
			target := "http://" + tc.host + "/auth/device?user_code=abcd-1234&provider=" + url.QueryEscape(tc.provider)
			req := httptest.NewRequest(http.MethodGet, target, nil)
			req.Host = tc.host
			if tc.proto != "" {
				req.Header.Set("X-Forwarded-Proto", tc.proto)
			}
			rec := httptest.NewRecorder()
			h.devicePage(rec, req)

			if rec.Code != tc.wantStatus {
				t.Fatalf("status = %d, want %d (body=%q)", rec.Code, tc.wantStatus, rec.Body.String())
			}
			if tc.wantStatus != http.StatusFound {
				return
			}
			loc, err := url.Parse(rec.Header().Get("Location"))
			if err != nil {
				t.Fatalf("parse Location %q: %v", rec.Header().Get("Location"), err)
			}
			if wantPath := "/auth/" + tc.provider + "/login"; loc.Path != wantPath {
				t.Fatalf("Location path = %q, want %q", loc.Path, wantPath)
			}
			if got := loc.Query().Get("redirect_uri"); got != tc.wantRedirect {
				t.Fatalf("redirect_uri = %q, want %q", got, tc.wantRedirect)
			}
		})
	}
}
