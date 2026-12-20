package gateway

import (
	"context"
	"errors"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/alphauslabs/jennah/pkg/authstore"
	"github.com/alphauslabs/jennah/pkg/entitlements"
	"github.com/alphauslabs/jennah/pkg/extension"
	"github.com/alphauslabs/jennah/pkg/token"
	authv3 "github.com/envoyproxy/go-control-plane/envoy/service/auth/v3"
	typev3 "github.com/envoyproxy/go-control-plane/envoy/type/v3"
)

// fakePlans answers GatewayGraceStart from a map and counts the reads.
type fakePlans struct {
	start map[string]time.Time
	reads atomic.Int64
	err   error
}

func (f *fakePlans) GatewayGraceStart(_ context.Context, entID string) (time.Time, error) {
	f.reads.Add(1)
	if f.err != nil {
		return time.Time{}, f.err
	}
	return f.start[entID], nil
}

const planKey = "jennah_sk_plan_test"

// planEnv is a gateway whose one API key and user token belong to ent-1, on
// tier with trialEndsAt. The plan check reads the real clock, as NewState does.
type planEnv struct {
	t      *testing.T
	srv    *Server
	store  *memGatewayStore
	plans  *fakePlans
	key    *authstore.ResolvedAPIKey
	signer *token.Signer
}

func newPlanEnv(t *testing.T, enforce bool, tier entitlements.Tier, trialEndsAt, graceStart time.Time) *planEnv {
	t.Helper()
	e := &planEnv{
		t:      t,
		store:  newMemGatewayStore(),
		plans:  &fakePlans{start: map[string]time.Time{"ent-1": graceStart}},
		key:    &authstore.ResolvedAPIKey{KeyID: "key-1", EnterpriseID: "ent-1", CreatedByUserID: "user-1", Tier: tier, TrialEndsAt: trialEndsAt},
		signer: testSigner(t),
	}
	keys := &fakeKeys{byHash: map[string]*authstore.ResolvedAPIKey{token.HashAPIKey(planKey): e.key}}
	cfg := Config{
		Policy: PolicySet{DefaultEffect: EffectAllow}, Keys: keys, Roles: keys, Store: e.store,
		Signer: e.signer, EnforcePlan: enforce,
	}
	if enforce {
		cfg.Plans = e.plans
	}
	srv, err := NewServer(cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(srv.Close)
	e.srv = srv
	return e
}

func (e *planEnv) callWith(bearer string) *authv3.CheckResponse {
	e.t.Helper()
	req := makeCheckReq("POST", "/v1/chat/completions", map[string]string{"authorization": "Bearer " + bearer},
		`{"model":"gpt-5.5-mini","messages":[{"role":"user","content":"hi"}]}`)
	resp, err := e.srv.Check(context.Background(), req)
	if err != nil {
		e.t.Fatalf("Check: %v", err)
	}
	return resp
}

// callers returns the enterprise's two kinds of caller: its API key, and a user
// token carrying the same plan.
func (e *planEnv) callers() map[string]string {
	e.t.Helper()
	jwt, err := e.signer.Mint("user-1", "u1@example.com", "oidc", "ent-1", string(e.key.Tier), e.key.TrialEndsAt)
	if err != nil {
		e.t.Fatal(err)
	}
	return map[string]string{"API key": planKey, "user token": jwt}
}

func planRefused(r *authv3.CheckResponse) bool {
	d := r.GetDeniedResponse()
	return d.GetStatus().GetCode() == typev3.StatusCode_Forbidden && strings.Contains(d.GetBody(), `"`+ReasonPlanRequired+`"`)
}

func TestGatewayRefusesTrafficAfterThePlanGrace(t *testing.T) {
	now := time.Now()
	ago := func(days int) time.Time { return now.Add(-time.Duration(days) * 24 * time.Hour) }
	for _, c := range []struct {
		name        string
		tier        entitlements.Tier
		trialEndsAt time.Time
		graceStart  time.Time
		refused     bool
	}{
		{"trial before its end", entitlements.TierTrial, now.Add(5 * 24 * time.Hour), time.Time{}, false},
		{"trial ended 10 days ago", entitlements.TierTrial, ago(10), ago(10), false},
		{"trial ended 15 days ago", entitlements.TierTrial, ago(15), ago(15), true},
		{"free after a trial that ended 15 days ago", entitlements.TierFree, ago(15), ago(15), true},
		{"cancelled 10 days ago", entitlements.TierCancelled, ago(60), ago(10), false},
		{"cancelled 15 days ago", entitlements.TierCancelled, ago(60), ago(15), true},
		{"pro", entitlements.TierPro, ago(60), time.Time{}, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			e := newPlanEnv(t, true, c.tier, c.trialEndsAt, c.graceStart)
			for who, bearer := range e.callers() {
				r := e.callWith(bearer)
				if got := planRefused(r); got != c.refused {
					t.Fatalf("%s: refused = %v, want %v (status %v)", who, got, c.refused, r.GetStatus())
				}
				if !c.refused && !admitted(r) {
					t.Fatalf("%s: not admitted: %v", who, r.GetDeniedResponse().GetBody())
				}
			}
			e.srv.Close()
			var recorded int
			for _, ev := range e.store.events {
				if ev.Reason == ReasonPlanRequired {
					recorded++
					if ev.HTTPStatus != int32(typev3.StatusCode_Forbidden) {
						t.Fatalf("recorded status = %d, want 403", ev.HTTPStatus)
					}
				}
			}
			if want := map[bool]int{true: 2, false: 0}[c.refused]; recorded != want {
				t.Fatalf("plan_required events = %d, want %d", recorded, want)
			}
		})
	}
}

func TestGatewayPlanCheckReadsOnlyForCallersWithoutTheGateway(t *testing.T) {
	e := newPlanEnv(t, true, entitlements.TierPro, time.Time{}, time.Time{})
	for range 3 {
		if r := e.callWith(planKey); !admitted(r) {
			t.Fatalf("pro caller not admitted: %v", r.GetDeniedResponse().GetBody())
		}
	}
	if n := e.plans.reads.Load(); n != 0 {
		t.Fatalf("grace start read %d times for an entitled caller, want 0", n)
	}
	// Without the gateway, ext_authz delegates caching to Plans (authstore/cpcache)
	// and does not maintain a duplicate local graceCache.
	e.key.Tier, e.key.TrialEndsAt = entitlements.TierFree, time.Now().Add(-20*24*time.Hour)
	e.plans.start["ent-1"] = e.key.TrialEndsAt
	for range 3 {
		if r := e.callWith(planKey); !planRefused(r) {
			t.Fatalf("free caller past the grace not refused: %v", r.GetStatus())
		}
	}
	if n := e.plans.reads.Load(); n != 3 {
		t.Fatalf("grace start read %d times for non-entitled caller, want 3", n)
	}
}

func TestGatewayPlanRestored(t *testing.T) {
	e := newPlanEnv(t, true, entitlements.TierCancelled, time.Time{}, time.Now().Add(-20*24*time.Hour))
	if r := e.callWith(planKey); !planRefused(r) {
		t.Fatalf("cancelled caller past the grace not refused: %v", r.GetStatus())
	}
	// Back on Pro: the key resolves to the new tier, and the call goes on with no
	// change to the gateway.
	e.key.Tier = entitlements.TierPro
	if r := e.callWith(planKey); !admitted(r) {
		t.Fatalf("caller back on Pro not admitted: %v", r.GetDeniedResponse().GetBody())
	}
}

func TestGatewayUnmeteredNeverRefusesForAPlan(t *testing.T) {
	e := newPlanEnv(t, false, entitlements.TierFree, time.Time{}, time.Time{})
	for who, bearer := range e.callers() {
		if r := e.callWith(bearer); !admitted(r) {
			t.Fatalf("%s refused on a server that does not enforce plans: %v", who, r.GetDeniedResponse().GetBody())
		}
	}
	if n := e.plans.reads.Load(); n != 0 {
		t.Fatalf("grace start read %d times without enforcement, want 0", n)
	}
}

func TestEnforcePlanNeedsPlans(t *testing.T) {
	if _, err := NewServer(Config{EnforcePlan: true}); err == nil {
		t.Fatal("NewServer with EnforcePlan and no Plans succeeded")
	}
}

func TestGatewayPlanLookupErrorFailureMode(t *testing.T) {
	plans := &fakePlans{err: errors.New("plan store down")}
	signer := testSigner(t)
	keys := &fakeKeys{byHash: map[string]*authstore.ResolvedAPIKey{
		token.HashAPIKey(planKey): {KeyID: "key-1", EnterpriseID: "ent-1", CreatedByUserID: "user-1", Tier: entitlements.TierFree, TrialEndsAt: time.Now().Add(-20 * 24 * time.Hour)},
	}}
	req := makeCheckReq("POST", "/v1/chat/completions", map[string]string{"authorization": "Bearer " + planKey}, `{"model":"gpt-5.5-mini"}`)

	// Default / deny mode returns 503.
	denySrv, err := NewServer(Config{
		Policy: PolicySet{DefaultEffect: EffectAllow}, Keys: keys, Roles: keys,
		Store: newMemGatewayStore(), Signer: signer, EnforcePlan: true, Plans: plans,
		FailureMode: FailureModeDeny,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer denySrv.Close()
	rDeny, err := denySrv.Check(context.Background(), req)
	if err != nil || rDeny.GetDeniedResponse().GetStatus().GetCode() != typev3.StatusCode_ServiceUnavailable {
		t.Fatalf("deny mode plan error: got (%+v, %v), want 503", rDeny, err)
	}

	// Allow mode admits and emits fail_open_store_unavailable.
	audit := &recordingAuditSink{}
	ext := extension.NewRegistry()
	_ = ext.RegisterAuditSink(audit)
	allowSrv, err := NewServer(Config{
		Policy: PolicySet{DefaultEffect: EffectAllow}, Keys: keys, Roles: keys,
		Store: newMemGatewayStore(), Extensions: ext, Signer: signer, EnforcePlan: true, Plans: plans,
		FailureMode: FailureModeAllow,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer allowSrv.Close()
	rAllow, err := allowSrv.Check(context.Background(), req)
	if err != nil || !admitted(rAllow) {
		t.Fatalf("allow mode plan error: got (%+v, %v), want admitted", rAllow, err)
	}
	if last := audit.events[len(audit.events)-1]; last.Outcome != "allow" || last.Metadata["reason"] != ReasonFailOpenStoreUnavailable {
		t.Fatalf("allow mode plan error audit = %+v, want %q", last, ReasonFailOpenStoreUnavailable)
	}
}
