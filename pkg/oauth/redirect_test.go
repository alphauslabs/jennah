package oauth

import "testing"

func TestValidateAppRedirect(t *testing.T) {
	const base = "https://jennah.example.com"
	allowed := []string{"https://app.jennah.example.com"}
	cases := []struct {
		name     string
		redirect string
		want     string
		wantErr  bool
	}{
		{"empty defaults to base", "", base, false},
		{"same host https ok", "https://jennah.example.com/app", "https://jennah.example.com/app", false},
		{"loopback ip ok", "http://127.0.0.1:5173/", "http://127.0.0.1:5173/", false},
		{"localhost ok", "http://localhost:5173/x", "http://localhost:5173/x", false},
		{"allowed origin (BFF subdomain) ok", "https://app.jennah.example.com/api/auth/callback", "https://app.jennah.example.com/api/auth/callback", false},
		{"allowed origin over http rejected", "http://app.jennah.example.com/api/auth/callback", "", true},
		{"foreign host rejected", "https://evil.example.com/", "", true},
		{"same host http rejected", "http://jennah.example.com/", "", true},
		{"non-absolute rejected", "/relative/path", "", true},
		{"non-http scheme rejected", "javascript:alert(1)", "", true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := ValidateAppRedirect(base, allowed, tc.redirect)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("expected error, got %q", got)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if got != tc.want {
				t.Fatalf("got %q, want %q", got, tc.want)
			}
		})
	}
}
