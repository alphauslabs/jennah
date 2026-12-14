package oauth

import "testing"

func TestPrimaryEmail(t *testing.T) {
	cases := []struct {
		name      string
		emails    []githubEmail
		wantEmail string
		wantVer   bool
	}{
		{
			name:      "verified primary",
			emails:    []githubEmail{{Email: "a@x.com", Primary: false, Verified: true}, {Email: "p@x.com", Primary: true, Verified: true}},
			wantEmail: "p@x.com",
			wantVer:   true,
		},
		{
			name:      "unverified primary rejected even if another is verified",
			emails:    []githubEmail{{Email: "v@x.com", Primary: false, Verified: true}, {Email: "p@x.com", Primary: true, Verified: false}},
			wantEmail: "p@x.com",
			wantVer:   false,
		},
		{
			name:      "no primary falls back to first verified",
			emails:    []githubEmail{{Email: "u@x.com", Verified: false}, {Email: "v@x.com", Verified: true}},
			wantEmail: "v@x.com",
			wantVer:   true,
		},
		{
			name:      "empty",
			emails:    nil,
			wantEmail: "",
			wantVer:   false,
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			email, ver := primaryEmail(c.emails)
			if email != c.wantEmail || ver != c.wantVer {
				t.Fatalf("primaryEmail = (%q, %v), want (%q, %v)", email, ver, c.wantEmail, c.wantVer)
			}
		})
	}
}
