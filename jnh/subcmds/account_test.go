package subcmds

import (
	"strings"
	"testing"
	"time"

	authpb "github.com/alphauslabs/jennah-sdk-go/jennah/auth/v1"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// TestTrialLabel verifies the TRIAL column shows only a running trial.
// trial_active means "usable", so a paid tier or a lapsed trial (effective tier
// free) reports true while carrying a stale deadline, and must show nothing.
func TestTrialLabel(t *testing.T) {
	now := time.Date(2026, 10, 12, 0, 0, 0, 0, time.UTC)
	past := timestamppb.New(now.Add(-24 * time.Hour))
	future := timestamppb.New(now.Add(24 * time.Hour))
	for _, tc := range []struct {
		name string
		ent  *authpb.Entitlement
		want string
	}{
		{"running trial", &authpb.Entitlement{Tier: "trial", TrialActive: true, TrialEndsAt: future}, "ends "},
		{"trial without deadline", &authpb.Entitlement{Tier: "trial", TrialActive: true}, "no deadline"},
		{"trial past deadline", &authpb.Entitlement{Tier: "trial", TrialActive: true, TrialEndsAt: past}, ""},
		{"inactive trial", &authpb.Entitlement{Tier: "trial", TrialEndsAt: future}, ""},
		{"upgraded to pro", &authpb.Entitlement{Tier: "pro", TrialActive: true, TrialEndsAt: past}, ""},
		{"lapsed to free", &authpb.Entitlement{Tier: "free", TrialActive: true, TrialEndsAt: past}, ""},
		{"no entitlement", nil, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := trialLabel(tc.ent, now)
			if tc.want == "" && got != "" || !strings.HasPrefix(got, tc.want) {
				t.Errorf("trialLabel = %q, want prefix %q", got, tc.want)
			}
		})
	}
}

func TestWhoamiShowsTheCallingKey(t *testing.T) {
	cell := func(r *authpb.WhoAmIResponse, name string) string {
		for _, c := range whoamiView(nil).cols {
			if c.name == name {
				return c.value(r)
			}
		}
		t.Fatalf("no column %q", name)
		return ""
	}
	exp := time.Date(2027, 11, 11, 0, 0, 0, 0, time.UTC)
	withExpiry := &authpb.WhoAmIResponse{ApiKey: &authpb.ApiKey{KeyId: "k-1", Label: "guardrail-reader", ExpiresAt: timestamppb.New(exp)}}
	if got := cell(withExpiry, "apiKey"); got != "guardrail-reader" {
		t.Errorf("key = %q", got)
	}
	if got := cell(withExpiry, "apiKeyExpiresAt"); got != formatTimestamp(timestamppb.New(exp)) || got == "" {
		t.Errorf("expiry = %q", got)
	}

	never := &authpb.WhoAmIResponse{ApiKey: &authpb.ApiKey{KeyId: "k-2"}}
	if got := cell(never, "apiKey"); got != "k-2" {
		t.Errorf("an unlabelled key shows its id, got %q", got)
	}
	if got := cell(never, "apiKeyExpiresAt"); got != "never" {
		t.Errorf("expiry = %q, want never", got)
	}

	user := &authpb.WhoAmIResponse{}
	if cell(user, "apiKey") != "" || cell(user, "apiKeyExpiresAt") != "" {
		t.Error("a user login shows no key")
	}
}

func TestProviderLabel(t *testing.T) {
	for _, tc := range []struct {
		provider authpb.Provider
		want     string
	}{
		{authpb.Provider_PROVIDER_GOOGLE, "google"},
		{authpb.Provider_PROVIDER_GITHUB, "github"},
		{authpb.Provider_PROVIDER_MICROSOFT, "microsoft"},
		{authpb.Provider_PROVIDER_OIDC, "oidc"},
		{authpb.Provider_PROVIDER_RIPPLE, "ripple"},
		{authpb.Provider(99), "99"},
	} {
		if got := providerLabel(tc.provider); got != tc.want {
			t.Errorf("providerLabel(%v) = %q, want %q", tc.provider, got, tc.want)
		}
	}
}

func TestWhoamiGatewayStopsAt(t *testing.T) {
	stop := time.Date(2027, 1, 15, 12, 0, 0, 0, time.UTC)
	resetPresentation(t)
	pres = presentation{format: FormatTable}

	withStop := &authpb.WhoAmIResponse{
		Identity:    &authpb.Identity{UserId: "u-1", Provider: authpb.Provider_PROVIDER_RIPPLE},
		Entitlement: &authpb.Entitlement{Tier: "free", GatewayStopsAt: timestamppb.New(stop)},
	}
	out := captureStdout(t, func() {
		if err := printRecord(whoamiView(nil), withStop, withStop); err != nil {
			t.Fatalf("printRecord: %v", err)
		}
	})
	if !strings.Contains(out, "GATEWAY STOPS") || !strings.Contains(out, formatTimestamp(timestamppb.New(stop))) {
		t.Errorf("output missing GATEWAY STOPS deadline:\n%s", out)
	}
	if !strings.Contains(out, "ripple") {
		t.Errorf("output missing ripple provider label:\n%s", out)
	}

	for _, tc := range []struct {
		name string
		resp *authpb.WhoAmIResponse
	}{
		{"unset deadline", &authpb.WhoAmIResponse{Entitlement: &authpb.Entitlement{Tier: "pro"}}},
		{"nil entitlement", &authpb.WhoAmIResponse{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			out := captureStdout(t, func() {
				if err := printRecord(whoamiView(nil), tc.resp, tc.resp); err != nil {
					t.Fatalf("printRecord: %v", err)
				}
			})
			if strings.Contains(out, "GATEWAY STOPS") {
				t.Errorf("output unexpectedly showed GATEWAY STOPS:\n%s", out)
			}
		})
	}
}
