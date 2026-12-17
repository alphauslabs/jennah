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

	// Tier 2 fields: operatorEnforced, otlpAddr, retention, pricing, and auditS3.
	t2Cfg := &Config{
		Gateway: &GatewayConfig{
			Enabled:            true,
			OTLPAddr:           ":4317",
			PolicyCacheTTL:     "10s",
			EventRetentionDays: 30,
			Policies: []GatewayPolicyConfig{
				{
					ID:               "block-admin",
					Effect:           "deny",
					Paths:            []string{"/v1/admin/*"},
					OperatorEnforced: true,
				},
			},
			ModelPricing: []GatewayModelPriceConfig{
				{Pattern: "custom-*", InputMicrosPer1M: 100000, OutputMicrosPer1M: 200000, LongContext: &GatewayLongContextPriceConfig{AboveInputTokens: 200_000, InputMicrosPer1M: 9}},
			},
			AuditS3: &GatewayAuditS3Config{
				Bucket:        "my-audit-bucket",
				Prefix:        "/gateway/logs/",
				Region:        "ap-northeast-1",
				FlushInterval: "15s",
				MaxBatchSize:  250,
			},
		},
	}
	got2, err := t2Cfg.ResolveGateway()
	if err != nil {
		t.Fatalf("ResolveGateway Tier 2: %v", err)
	}
	if got2.OTLPAddr != ":4317" || got2.EventRetentionDays != 30 || !got2.Policy.Rules[0].OperatorEnforced ||
		len(got2.ModelPricing) != 1 || got2.ModelPricing[0].LongContext == nil || got2.ModelPricing[0].LongContext.InputMicrosPer1M != 9 || got2.AuditS3 == nil || got2.AuditS3.Prefix != "gateway/logs" || got2.AuditS3.MaxBatchSize != 250 {
		t.Fatalf("unexpected Tier 2 resolved config: %+v", got2)
	}

	// Validation errors for Tier 2 fields.
	for name, bad := range map[string]*GatewayConfig{
		"negative retention":       {Enabled: true, EventRetentionDays: -1},
		"invalid policyCacheTTL":   {Enabled: true, PolicyCacheTTL: "nope"},
		"captureBodies no dataset": {Enabled: true, Policies: []GatewayPolicyConfig{{ID: "p1", Effect: "allow", CaptureBodies: true}}},
		"empty pricing pattern":    {Enabled: true, ModelPricing: []GatewayModelPriceConfig{{Pattern: ""}}},
		"long prompt threshold":    {Enabled: true, ModelPricing: []GatewayModelPriceConfig{{Pattern: "m", LongContext: &GatewayLongContextPriceConfig{InputMicrosPer1M: 5}}}},
		"negative long rate":       {Enabled: true, ModelPricing: []GatewayModelPriceConfig{{Pattern: "m", LongContext: &GatewayLongContextPriceConfig{AboveInputTokens: 1, OutputMicrosPer1M: -5}}}},
		"negative pricing rate":    {Enabled: true, ModelPricing: []GatewayModelPriceConfig{{Pattern: "gpt-*", InputMicrosPer1M: -5}}},
		"invalid unpricedModels":   {Enabled: true, UnpricedModels: "maybe"},
		"auditS3 missing bucket":   {Enabled: true, AuditS3: &GatewayAuditS3Config{Prefix: "p"}},
		"auditS3 bad flush":        {Enabled: true, AuditS3: &GatewayAuditS3Config{Bucket: "b", FlushInterval: "0s"}},
	} {
		if _, err := (&Config{Gateway: bad}).ResolveGateway(); err == nil {
			t.Errorf("%s: expected validation error, got nil", name)
		}
	}
}

func TestResolveGatewayUnpricedModels(t *testing.T) {
	for raw, want := range map[string]bool{"": false, "deny": false, "allow": true, " Allow ": true} {
		got, err := (&Config{Gateway: &GatewayConfig{Enabled: true, UnpricedModels: raw}}).ResolveGateway()
		if err != nil || got.AllowUnpricedModels != want {
			t.Errorf("unpricedModels %q = (%v, %v), want %v", raw, got.AllowUnpricedModels, err, want)
		}
	}
}

func TestResolveGatewayRemoteAccess(t *testing.T) {
	for name, tc := range map[string]struct {
		cfg     GatewayConfig
		want    string
		wantErr bool
	}{
		"unset":                       {GatewayConfig{}, "", false},
		"with requireAuth":            {GatewayConfig{RequireAuth: true, PublicControlPlaneURL: " https://gw.example.com/ "}, "https://gw.example.com", false},
		"with sharedSecret":           {GatewayConfig{SharedSecret: "env://S", PublicControlPlaneURL: "http://jennah:8085"}, "http://jennah:8085", false},
		"public without any auth":     {GatewayConfig{PublicControlPlaneURL: "https://gw.example.com"}, "", true},
		"public with a blank secret":  {GatewayConfig{SharedSecret: " ", PublicControlPlaneURL: "https://gw.example.com"}, "", true},
		"no scheme":                   {GatewayConfig{RequireAuth: true, PublicControlPlaneURL: "gw.example.com:443"}, "", true},
		"no host":                     {GatewayConfig{RequireAuth: true, PublicControlPlaneURL: "https://:443"}, "", true},
		"with a path":                 {GatewayConfig{RequireAuth: true, PublicControlPlaneURL: "https://gw.example.com/v1"}, "", true},
		"with credentials in the URL": {GatewayConfig{RequireAuth: true, PublicControlPlaneURL: "https://u:p@gw.example.com"}, "", true},
	} {
		tc.cfg.Enabled = true
		got, err := (&Config{Gateway: &tc.cfg}).ResolveGateway()
		if (err != nil) != tc.wantErr || got.PublicControlPlaneURL != tc.want {
			t.Errorf("%s: (%q, %v), want %q, error %v", name, got.PublicControlPlaneURL, err, tc.want, tc.wantErr)
		}
		if err == nil && got.RequireAuth != tc.cfg.RequireAuth {
			t.Errorf("%s: RequireAuth = %v", name, got.RequireAuth)
		}
	}
}
