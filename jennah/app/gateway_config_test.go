package app

import (
	"testing"

	"github.com/alphauslabs/jennah/pkg/gateway"
)

func TestResolveGatewayDefaultsAndValidation(t *testing.T) {
	// Absent or disabled returns Enabled=false.
	if got, err := (&Config{}).ResolveGateway(); err != nil || got.Enabled {
		t.Fatalf("empty config: (%+v, %v)", got, err)
	}

	// Enabled applies safe defaults.
	cfg := &Config{
		Gateway: &GatewayConfig{
			Enabled: true,
			Policies: []GatewayPolicyConfig{
				{
					ID:              "approve-opus",
					Effect:          "allow",
					Models:          []string{"*claude-opus*"},
					RequireApproval: true,
				},
			},
		},
	}
	got, err := cfg.ResolveGateway()
	if err != nil {
		t.Fatalf("ResolveGateway: %v", err)
	}
	if !got.Enabled || got.ExtAuthzAddr != ":8085" || got.Policy.DefaultEffect != gateway.EffectAllow ||
		!got.StripAuthHeaders || len(got.StripAuthExcludePaths) != 1 || got.StripAuthExcludePaths[0] != "/mcp" ||
		len(got.Policy.Rules) != 1 || !got.Policy.Rules[0].RequireApproval {
		t.Fatalf("unexpected resolved gateway config: %+v", got)
	}

	// Invalid defaultEffect or policy effect or negative rate limit fails startup.
	if _, err := (&Config{Gateway: &GatewayConfig{Enabled: true, DefaultEffect: "maybe"}}).ResolveGateway(); err == nil {
		t.Fatal("expected error for invalid defaultEffect")
	}
	if _, err := (&Config{Gateway: &GatewayConfig{Enabled: true, MaxRequestsPerMinute: -1}}).ResolveGateway(); err == nil {
		t.Fatal("expected error for negative maxRequestsPerMinute")
	}
	if _, err := (&Config{Gateway: &GatewayConfig{
		Enabled:  true,
		Policies: []GatewayPolicyConfig{{ID: "bad", Effect: "drop"}},
	}}).ResolveGateway(); err == nil {
		t.Fatal("expected error for invalid policy effect")
	}
}
