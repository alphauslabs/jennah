package main

import (
	"crypto/tls"
	"net/http"
	"net/http/httptest"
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
