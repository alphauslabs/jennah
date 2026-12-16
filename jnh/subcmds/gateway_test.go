package subcmds

import (
	"testing"
	"time"

	gatewaypb "github.com/alphauslabs/jennah-sdk-go/jennah/gateway/v1"
)

func TestGatewayFlagParsers(t *testing.T) {
	if eff, err := parseGatewayEffectFlag("deny"); err != nil || eff != gatewaypb.GatewayEffect_GATEWAY_EFFECT_DENY {
		t.Fatalf("parseGatewayEffectFlag(deny) = (%v, %v)", eff, err)
	}
	if _, err := parseGatewayEffectFlag("drop"); err == nil {
		t.Fatal("expected error for invalid effect")
	}

	if sk, err := parseGatewayScopeFlag("api_key"); err != nil || sk != gatewaypb.GatewayBudgetScope_GATEWAY_BUDGET_SCOPE_API_KEY {
		t.Fatalf("parseGatewayScopeFlag(api_key) = (%v, %v)", sk, err)
	}
	if per, err := parseGatewayPeriodFlag("monthly"); err != nil || per != gatewaypb.GatewayBudgetPeriod_GATEWAY_BUDGET_PERIOD_MONTHLY {
		t.Fatalf("parseGatewayPeriodFlag(monthly) = (%v, %v)", per, err)
	}
	if out, err := parseGatewayOutcomeFlag("error"); err != nil || out != gatewaypb.GatewayOutcome_GATEWAY_OUTCOME_ERROR {
		t.Fatalf("parseGatewayOutcomeFlag(error) = (%v, %v)", out, err)
	}

	now := time.Date(2026, 12, 16, 0, 0, 0, 0, time.UTC)
	got7d, err := parseGatewayTimeFlag("--since", "7d", now)
	if err != nil || !got7d.Equal(now.Add(-7*24*time.Hour)) {
		t.Fatalf("parseGatewayTimeFlag(7d) = (%v, %v)", got7d, err)
	}
	got24h, err := parseGatewayTimeFlag("--since", "24h", now)
	if err != nil || !got24h.Equal(now.Add(-24*time.Hour)) {
		t.Fatalf("parseGatewayTimeFlag(24h) = (%v, %v)", got24h, err)
	}
	if _, err := parseGatewayTimeFlag("--since", "not-a-time", now); err == nil {
		t.Fatal("expected error for invalid time flag")
	}

	if got := formatUSDMicros(1_250_000); got != "$1.2500" {
		t.Fatalf("formatUSDMicros = %q, want $1.2500", got)
	}
}
