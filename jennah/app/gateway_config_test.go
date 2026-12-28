package app

import (
	"math"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/alphauslabs/jennah/pkg/approvals"
	"github.com/alphauslabs/jennah/pkg/gateway"
	"github.com/alphauslabs/jennah/pkg/gatewaystore"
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
		"invalid failureMode":      {Enabled: true, FailureMode: "maybe"},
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

func TestResolveGatewayFailureMode(t *testing.T) {
	for raw, want := range map[string]gateway.FailureMode{
		"":        gateway.FailureModeDeny,
		"deny":    gateway.FailureModeDeny,
		"allow":   gateway.FailureModeAllow,
		" Allow ": gateway.FailureModeAllow,
	} {
		got, err := (&Config{Gateway: &GatewayConfig{Enabled: true, FailureMode: raw}}).ResolveGateway()
		if err != nil || got.FailureMode != want {
			t.Errorf("failureMode %q = (%q, %v), want %q", raw, got.FailureMode, err, want)
		}
	}
	if _, err := (&Config{Gateway: &GatewayConfig{Enabled: true, FailureMode: "maybe"}}).ResolveGateway(); err == nil || !strings.Contains(err.Error(), "gateway.failureMode") {
		t.Errorf("invalid failureMode error = %v, want error naming gateway.failureMode", err)
	}
}

func TestResolveGatewayEnforcePlan(t *testing.T) {
	no, yes := false, true
	for name, c := range map[string]struct {
		in   *bool
		want bool
	}{"unset": {nil, true}, "true": {&yes, true}, "false": {&no, false}} {
		got, err := (&Config{Gateway: &GatewayConfig{Enabled: true, EnforcePlan: c.in}}).ResolveGateway()
		if err != nil || got.EnforcePlan != c.want {
			t.Errorf("enforcePlan %s = (%v, %v), want %v", name, got.EnforcePlan, err, c.want)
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

func TestResolveGatewayApprovalTerms(t *testing.T) {
	refunds := func(edit func(*GatewayPolicyConfig)) *Config {
		p := GatewayPolicyConfig{ID: "refunds", MCPTools: []string{"refund:*"}, RequireApproval: true, Approvers: []string{" Dana@acme.example"}}
		if edit != nil {
			edit(&p)
		}
		return &Config{Gateway: &GatewayConfig{Enabled: true, Policies: []GatewayPolicyConfig{p}}}
	}

	got, err := refunds(nil).ResolveGateway()
	if err != nil {
		t.Fatalf("defaults: %v", err)
	}
	want := gatewaystore.ApprovalTerms{Approvers: []string{"dana@acme.example"}, Quorum: approvals.QuorumAnyOne, TTL: 72 * time.Hour}
	if !reflect.DeepEqual(got.Policy.Rules[0].Approval, want) || got.MaxApprovalRequestsPerHour != 60 {
		t.Fatalf("defaults: terms %+v, limit %d", got.Policy.Rules[0].Approval, got.MaxApprovalRequestsPerHour)
	}

	zero, negative := 0, -1
	cfg := refunds(func(p *GatewayPolicyConfig) { p.ApprovalQuorum, p.ApprovalTTL = "All", "720h" })
	cfg.Gateway.MaxApprovalRequestsPerHour = &zero
	got, err = cfg.ResolveGateway()
	if err != nil {
		t.Fatalf("every field: %v", err)
	}
	if terms := got.Policy.Rules[0].Approval; terms.Quorum != approvals.QuorumAll || terms.TTL != 720*time.Hour || got.MaxApprovalRequestsPerHour != 0 {
		t.Fatalf("every field: terms %+v, limit %d", terms, got.MaxApprovalRequestsPerHour)
	}

	// A model rule may still leave the approvers out.
	if _, err := refunds(func(p *GatewayPolicyConfig) { p.MCPTools, p.Models, p.Approvers = nil, []string{"*opus*"}, nil }).ResolveGateway(); err != nil {
		t.Errorf("model rule without approvers: %v", err)
	}

	cfg = refunds(nil)
	cfg.Gateway.MaxApprovalRequestsPerHour = &negative
	if _, err := cfg.ResolveGateway(); err == nil {
		t.Error("negative limit: expected an error")
	}
	for name, edit := range map[string]func(*GatewayPolicyConfig){
		"tools without approvers":    func(p *GatewayPolicyConfig) { p.Approvers = nil },
		"approvers without approval": func(p *GatewayPolicyConfig) { p.RequireApproval = false },
		"approvers without id":       func(p *GatewayPolicyConfig) { p.ID = " " },
		"not an address":             func(p *GatewayPolicyConfig) { p.Approvers = []string{"dana"} },
		"unknown quorum":             func(p *GatewayPolicyConfig) { p.ApprovalQuorum = "two" },
		"not a duration":             func(p *GatewayPolicyConfig) { p.ApprovalTTL = "3 days" },
		"zero lifetime":              func(p *GatewayPolicyConfig) { p.ApprovalTTL = "0s" },
		"lifetime over 30 days":      func(p *GatewayPolicyConfig) { p.ApprovalTTL = "721h" },
	} {
		if _, err := refunds(edit).ResolveGateway(); err == nil || !strings.Contains(err.Error(), "gateway.policies[0]") {
			t.Errorf("%s: err = %v, want one naming the policy", name, err)
		}
	}
}

func TestResolveGatewayCacheTTLs(t *testing.T) {
	got, err := (&Config{Gateway: &GatewayConfig{Enabled: true}}).ResolveGateway()
	if err != nil {
		t.Fatalf("ResolveGateway defaults: %v", err)
	}
	if got.PolicyCacheTTL != 5*time.Second ||
		got.ConfigCacheTTL != 60*time.Second ||
		got.PriceCacheTTL != 60*time.Second ||
		got.TokenCacheTTL != 30*time.Second ||
		got.DashboardUsageCacheTTL != 60*time.Second ||
		got.DashboardEventsCacheTTL != 15*time.Second {
		t.Fatalf("default TTLs = policy:%v config:%v price:%v token:%v dashUsage:%v dashEvents:%v, want 5s/60s/60s/30s/60s/15s",
			got.PolicyCacheTTL, got.ConfigCacheTTL, got.PriceCacheTTL, got.TokenCacheTTL, got.DashboardUsageCacheTTL, got.DashboardEventsCacheTTL)
	}

	custom, err := (&Config{Gateway: &GatewayConfig{
		Enabled:                 true,
		PolicyCacheTTL:          "10s",
		ConfigCacheTTL:          "2m",
		PriceCacheTTL:           "90s",
		TokenCacheTTL:           "45s",
		DashboardUsageCacheTTL:  "2m",
		DashboardEventsCacheTTL: "30s",
	}}).ResolveGateway()
	if err != nil {
		t.Fatalf("ResolveGateway custom: %v", err)
	}
	if custom.PolicyCacheTTL != 10*time.Second ||
		custom.ConfigCacheTTL != 2*time.Minute ||
		custom.PriceCacheTTL != 90*time.Second ||
		custom.TokenCacheTTL != 45*time.Second ||
		custom.DashboardUsageCacheTTL != 2*time.Minute ||
		custom.DashboardEventsCacheTTL != 30*time.Second {
		t.Fatalf("custom TTLs mismatch: %+v", custom)
	}

	disabled, err := (&Config{Gateway: &GatewayConfig{
		Enabled:                 true,
		DashboardUsageCacheTTL:  "0s",
		DashboardEventsCacheTTL: "0s",
	}}).ResolveGateway()
	if err != nil {
		t.Fatalf("ResolveGateway disabled dashboard caches: %v", err)
	}
	if disabled.DashboardUsageCacheTTL != 0 || disabled.DashboardEventsCacheTTL != 0 {
		t.Fatalf("expected 0s dashboard TTLs, got usage=%v events=%v",
			disabled.DashboardUsageCacheTTL, disabled.DashboardEventsCacheTTL)
	}

	for name, gc := range map[string]*GatewayConfig{
		"bad configCacheTTL":          {Enabled: true, ConfigCacheTTL: "0s"},
		"bad priceCacheTTL":           {Enabled: true, PriceCacheTTL: "nope"},
		"bad tokenCacheTTL":           {Enabled: true, TokenCacheTTL: "-5s"},
		"neg dashboardUsageCacheTTL":  {Enabled: true, DashboardUsageCacheTTL: "-1s"},
		"bad dashboardUsageCacheTTL":  {Enabled: true, DashboardUsageCacheTTL: "nope"},
		"neg dashboardEventsCacheTTL": {Enabled: true, DashboardEventsCacheTTL: "-1s"},
		"bad dashboardEventsCacheTTL": {Enabled: true, DashboardEventsCacheTTL: "nope"},
	} {
		if _, err := (&Config{Gateway: gc}).ResolveGateway(); err == nil {
			t.Errorf("%s: expected validation error", name)
		} else if strings.Contains(name, "dashboardUsageCacheTTL") && !strings.Contains(err.Error(), "gateway.dashboardUsageCacheTTL") {
			t.Errorf("%s: err = %v, want key name", name, err)
		} else if strings.Contains(name, "dashboardEventsCacheTTL") && !strings.Contains(err.Error(), "gateway.dashboardEventsCacheTTL") {
			t.Errorf("%s: err = %v, want key name", name, err)
		}
	}
}

func TestResolveGatewayBudgetHardeningAndTelemetryGap(t *testing.T) {
	def, err := (&Config{Gateway: &GatewayConfig{Enabled: true}}).ResolveGateway()
	if err != nil {
		t.Fatalf("ResolveGateway default: %v", err)
	}
	if def.BudgetHighWaterRatio != 0.8 ||
		def.BudgetInvalidationDebounce != 300*time.Millisecond ||
		def.TelemetryGapWindow != 5*time.Minute ||
		def.TelemetryGapMinCalls != 20 ||
		def.TelemetryGapAction != gateway.TelemetryGapActionWarn {
		t.Fatalf("unexpected defaults: %+v", def)
	}

	ratio := 0.9
	minCalls := 5
	custom, err := (&Config{Gateway: &GatewayConfig{
		Enabled:                    true,
		BudgetHighWaterRatio:       &ratio,
		BudgetInvalidationDebounce: "500ms",
		TelemetryGapWindow:         "2m",
		TelemetryGapMinCalls:       &minCalls,
		TelemetryGapAction:         " DENY ",
	}}).ResolveGateway()
	if err != nil {
		t.Fatalf("ResolveGateway custom: %v", err)
	}
	if custom.BudgetHighWaterRatio != 0.9 ||
		custom.BudgetInvalidationDebounce != 500*time.Millisecond ||
		custom.TelemetryGapWindow != 2*time.Minute ||
		custom.TelemetryGapMinCalls != 5 ||
		custom.TelemetryGapAction != gateway.TelemetryGapActionDeny {
		t.Fatalf("unexpected custom values: %+v", custom)
	}

	floatPtr := func(v float64) *float64 { return &v }
	intPtr := func(v int) *int { return &v }
	for name, tc := range map[string]struct {
		cfg     *GatewayConfig
		wantSub string
	}{
		"ratio zero":         {&GatewayConfig{Enabled: true, BudgetHighWaterRatio: floatPtr(0)}, "budgetHighWaterRatio"},
		"ratio negative":     {&GatewayConfig{Enabled: true, BudgetHighWaterRatio: floatPtr(-0.1)}, "budgetHighWaterRatio"},
		"ratio over 1":       {&GatewayConfig{Enabled: true, BudgetHighWaterRatio: floatPtr(1.01)}, "budgetHighWaterRatio"},
		"ratio NaN":          {&GatewayConfig{Enabled: true, BudgetHighWaterRatio: floatPtr(math.NaN())}, "budgetHighWaterRatio"},
		"ratio Inf":          {&GatewayConfig{Enabled: true, BudgetHighWaterRatio: floatPtr(math.Inf(1))}, "budgetHighWaterRatio"},
		"debounce zero":      {&GatewayConfig{Enabled: true, BudgetInvalidationDebounce: "0s"}, "budgetInvalidationDebounce"},
		"debounce negative":  {&GatewayConfig{Enabled: true, BudgetInvalidationDebounce: "-1s"}, "budgetInvalidationDebounce"},
		"debounce bad":       {&GatewayConfig{Enabled: true, BudgetInvalidationDebounce: "nope"}, "budgetInvalidationDebounce"},
		"gap window zero":    {&GatewayConfig{Enabled: true, TelemetryGapWindow: "0s"}, "telemetryGapWindow"},
		"gap window bad":     {&GatewayConfig{Enabled: true, TelemetryGapWindow: "bad"}, "telemetryGapWindow"},
		"gap minCalls zero":  {&GatewayConfig{Enabled: true, TelemetryGapMinCalls: intPtr(0)}, "telemetryGapMinCalls"},
		"gap minCalls neg":   {&GatewayConfig{Enabled: true, TelemetryGapMinCalls: intPtr(-3)}, "telemetryGapMinCalls"},
		"gap action invalid": {&GatewayConfig{Enabled: true, TelemetryGapAction: "block"}, "telemetryGapAction"},
	} {
		_, err := (&Config{Gateway: tc.cfg}).ResolveGateway()
		if err == nil {
			t.Errorf("%s: expected validation error", name)
			continue
		}
		if !strings.Contains(err.Error(), tc.wantSub) {
			t.Errorf("%s: error %q does not contain %q", name, err.Error(), tc.wantSub)
		}
	}
}

func TestResolveGatewayOTLPSinkAndHTTP(t *testing.T) {
	def, err := (&Config{Gateway: &GatewayConfig{Enabled: true}}).ResolveGateway()
	if err != nil {
		t.Fatalf("ResolveGateway defaults: %v", err)
	}
	if def.OTLPHTTPAddr != "" || def.PublicOTLPHTTPURL != "" ||
		def.OTLPSink.MaxRequestBytes != gateway.DefaultOTLPMaxRequestBytes ||
		def.OTLPSink.MetricsTable != gateway.DefaultMetricsTableName ||
		def.OTLPSink.CountTowardBudgets || def.OTLPSink.CaptureBodies {
		t.Fatalf("unexpected OTLP sink defaults: %+v", def)
	}

	custom, err := (&Config{Gateway: &GatewayConfig{
		Enabled:           true,
		RequireAuth:       true,
		OTLPHTTPAddr:      " :4318 ",
		PublicOTLPHTTPURL: " https://jennah.example.com/ ",
		OTLPSink: &GatewayOTLPSinkConfig{
			DefaultEnterpriseID: " ent-local ",
			CountTowardBudgets:  true,
			MaxRequestBytes:     4 << 20,
			CaptureDataset:      " claude-otel ",
			CaptureBodies:       true,
			MetricsTable:        " custom_metrics ",
		},
	}}).ResolveGateway()
	if err != nil {
		t.Fatalf("ResolveGateway custom: %v", err)
	}
	if custom.OTLPHTTPAddr != ":4318" || custom.PublicOTLPHTTPURL != "https://jennah.example.com" ||
		custom.OTLPSink.DefaultEnterpriseID != "ent-local" ||
		!custom.OTLPSink.CountTowardBudgets ||
		custom.OTLPSink.MaxRequestBytes != 4<<20 ||
		custom.OTLPSink.CaptureDataset != "claude-otel" ||
		!custom.OTLPSink.CaptureBodies ||
		custom.OTLPSink.MetricsTable != "custom_metrics" {
		t.Fatalf("unexpected custom OTLP sink config: %+v", custom)
	}

	for name, tc := range map[string]struct {
		cfg     GatewayConfig
		wantSub string
	}{
		"publicOTLPHTTPURL without auth": {
			GatewayConfig{Enabled: true, PublicOTLPHTTPURL: "https://jennah.example.com"},
			"gateway.publicOTLPHTTPURL",
		},
		"publicOTLPHTTPURL with path": {
			GatewayConfig{Enabled: true, RequireAuth: true, PublicOTLPHTTPURL: "https://jennah.example.com/v1"},
			"gateway.publicOTLPHTTPURL",
		},
		"captureBodies without dataset": {
			GatewayConfig{Enabled: true, OTLPSink: &GatewayOTLPSinkConfig{CaptureBodies: true}},
			"gateway.otlpSink.captureBodies",
		},
		"negative maxRequestBytes": {
			GatewayConfig{Enabled: true, OTLPSink: &GatewayOTLPSinkConfig{MaxRequestBytes: -1}},
			"gateway.otlpSink.maxRequestBytes",
		},
	} {
		if _, err := (&Config{Gateway: &tc.cfg}).ResolveGateway(); err == nil || !strings.Contains(err.Error(), tc.wantSub) {
			t.Errorf("%s: err = %v, want substring %q", name, err, tc.wantSub)
		}
	}
}
