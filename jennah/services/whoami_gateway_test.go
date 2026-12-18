package services

import (
	"context"
	"testing"
	"time"

	authpb "github.com/alphauslabs/jennah-sdk-go/jennah/auth/v1"
	"github.com/alphauslabs/jennah/internal/pgtest"
	"github.com/alphauslabs/jennah/jennah/app"
	"github.com/alphauslabs/jennah/pkg/authctx"
	authpg "github.com/alphauslabs/jennah/pkg/authstore/postgres"
	"github.com/alphauslabs/jennah/pkg/entitlements"
	"github.com/alphauslabs/jennah/pkg/gatewaystore"
	"github.com/google/uuid"
)

// WhoAmI tells the console when the gateway stops for an enterprise whose plan no
// longer includes it, and only for one that has gateway tokens
// (gateway-in-trial, design D6).
func TestWhoAmIGatewayStopsAt(t *testing.T) {
	pool := pgtest.Open(t, authpg.ControlPlaneDDL...)
	ctx := context.Background()
	entID, userID := uuid.NewString(), "u-"+uuid.NewString()
	trialEnded := time.Now().UTC().Add(-10 * 24 * time.Hour).Truncate(time.Second)
	for _, q := range []struct {
		sql  string
		args []any
	}{
		{`INSERT INTO users (user_id, primary_email) VALUES ($1, $2)`, []any{userID, uniqEmail("whoami")}},
		{`INSERT INTO enterprises (enterprise_id, root_user_id, tier, trial_ends_at) VALUES ($1, $2, 'free', $3)`, []any{entID, userID, trialEnded}},
	} {
		if _, err := pool.Exec(ctx, q.sql, q.args...); err != nil {
			t.Fatal(err)
		}
	}
	gw := newFakeGatewayStore()
	data := &app.Data{AuthStore: authpg.New(pool), GatewayStore: gw, GatewayEnforcePlan: true}
	s := &service{appdata: data}
	stopsAt := func(tier entitlements.Tier) *time.Time {
		t.Helper()
		resp, err := s.WhoAmI(authctx.With(ctx, &authctx.Identity{UserID: userID, EnterpriseID: entID, Tier: string(tier), TrialEndsAt: trialEnded}), &authpb.WhoAmIRequest{})
		if err != nil {
			t.Fatalf("WhoAmI: %v", err)
		}
		if ts := resp.GetEntitlement().GetGatewayStopsAt(); ts != nil {
			v := ts.AsTime()
			return &v
		}
		return nil
	}

	if got := stopsAt(entitlements.TierFree); got != nil {
		t.Fatalf("gateway_stops_at without gateway tokens = %v, want unset", got)
	}
	if _, err := gw.CreateToken(ctx, gatewaystore.GatewayToken{EnterpriseID: entID, TokenID: "gw-1", Name: "gw", TokenHash: "h"}); err != nil {
		t.Fatal(err)
	}
	if got := stopsAt(entitlements.TierFree); got == nil || !got.Equal(trialEnded.Add(entitlements.GatewayGrace)) {
		t.Fatalf("gateway_stops_at = %v, want the trial's end plus 14 days (%v)", got, trialEnded.Add(entitlements.GatewayGrace))
	}
	if got := stopsAt(entitlements.TierPro); got != nil {
		t.Fatalf("gateway_stops_at on Pro = %v, want unset", got)
	}
	data.GatewayEnforcePlan = false
	if got := stopsAt(entitlements.TierFree); got != nil {
		t.Fatalf("gateway_stops_at on a server that does not enforce plans = %v, want unset", got)
	}
}
