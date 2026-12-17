package gateway

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/alphauslabs/jennah/pkg/gatewaystore"
	corev3 "github.com/envoyproxy/go-control-plane/envoy/config/core/v3"
	authv3 "github.com/envoyproxy/go-control-plane/envoy/service/auth/v3"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/structpb"
)

// dropField, as an override passed to facts, removes the field.
type dropField struct{}

// facts builds complete metadata for an object body.
func facts(overrides map[string]any) map[string]any {
	m := map[string]any{"body": "object", "model": "", "jsonrpc": "", "method": "", "tool": ""}
	for k, v := range overrides {
		if _, drop := v.(dropField); drop {
			delete(m, k)
			continue
		}
		m[k] = v
	}
	return m
}

// withFacts declares the metadata source on req. Nil facts stand for an
// expression that failed, which sends the declaration alone.
func withFacts(t *testing.T, req *authv3.CheckRequest, f map[string]any) *authv3.CheckRequest {
	t.Helper()
	req.Attributes.ContextExtensions = map[string]string{requestSourceKey: requestSourceMetadata}
	if f != nil {
		st, err := structpb.NewStruct(f)
		if err != nil {
			t.Fatal(err)
		}
		req.Attributes.MetadataContext = &corev3.Metadata{FilterMetadata: map[string]*structpb.Struct{requestFactsKey: st}}
	}
	return req
}

func TestExtAuthzRequestFacts(t *testing.T) {
	st := newMemGatewayStore()
	st.policies["ent-a"] = []gatewaystore.Policy{
		{EnterpriseID: "ent-a", PolicyID: "no-model", Enabled: true, Effect: gatewaystore.EffectDeny, Models: []string{"denied-*"}},
		{EnterpriseID: "ent-a", PolicyID: "no-shell", Enabled: true, Effect: gatewaystore.EffectDeny, MCPTools: []string{"shell:*"}},
	}
	tokens, raws := newFakeTokens(t, "ent-a/tok-aws")
	cfg, rawA, _ := twoEnterpriseConfig(t, st, NewGatewayAuthenticator(GatewayAuthConfig{SharedSecret: "op", Tokens: tokens}))
	srv, err := NewServer(cfg)
	if err != nil {
		t.Fatal(err)
	}
	auth := map[string]string{"authorization": "Bearer " + rawA}
	const chat, bedrock = "/v1/chat/completions", "/model/allowed-model/converse"
	plain := func(method, path, body string) *authv3.CheckRequest { return makeCheckReq(method, path, auth, body) }
	meta := func(method, path string, f map[string]any) *authv3.CheckRequest {
		return withFacts(t, plain(method, path, ""), f)
	}
	noDeclaration := meta("POST", chat, facts(map[string]any{"model": "allowed"}))
	noDeclaration.Attributes.ContextExtensions = nil

	for _, tc := range []struct {
		name   string
		secret string // empty means the remote gateway token
		req    *authv3.CheckRequest
		want   string // "" is allowed, otherwise text in the denial body or its recorded reason
	}{
		{"allowed model", "", meta("POST", chat, facts(map[string]any{"model": "allowed"})), ""},
		{"denied model", "", meta("POST", chat, facts(map[string]any{"model": "denied-x"})), "policy_denied"},
		{"denied model is trimmed", "", meta("POST", chat, facts(map[string]any{"model": " denied-x "})), "policy_denied"},
		{"denied tool", "", meta("POST", "/mcp", facts(map[string]any{"jsonrpc": "2.0", "method": "tools/call", "tool": "shell:exec"})), "policy_denied"},
		{"denied tool off the mcp path", "", meta("POST", "/tools", facts(map[string]any{"jsonrpc": "2.0", "method": "tools/call", "tool": "shell:exec"})), "policy_denied"},
		{"allowed tool", "", meta("POST", "/mcp", facts(map[string]any{"jsonrpc": "2.0", "method": "tools/call", "tool": "memory:query"})), ""},
		{"object without a model", "", meta("POST", chat, facts(nil)), ""},
		{"empty body, GET", "", meta("GET", "/mcp", map[string]any{"body": "empty"}), ""},
		{"empty body, POST", "", meta("POST", "/mcp", map[string]any{"body": "empty"}), ""},

		{"unreadable body", "", meta("POST", chat, nil), InvalidBody},
		{"unreadable body, GET", "", meta("GET", chat, nil), InvalidBody},
		{"unreadable body, shared secret", "op", meta("POST", chat, nil), InvalidBody},
		{"batch or scalar", "", meta("POST", "/mcp", map[string]any{"body": "other"}), InvalidBody},
		{"unknown body kind", "", meta("POST", chat, facts(map[string]any{"body": "maybe"})), InvalidBody},
		{"no body kind", "", meta("POST", chat, facts(map[string]any{"body": dropField{}})), InvalidBody},
		{"null model", "", meta("POST", chat, facts(map[string]any{"model": nil})), InvalidBody},
		{"numeric model", "", meta("POST", chat, facts(map[string]any{"model": 123})), InvalidBody},
		{"numeric method", "", meta("POST", "/mcp", facts(map[string]any{"method": 1})), InvalidBody},
		{"model field dropped", "", meta("POST", chat, facts(map[string]any{"model": dropField{}})), InvalidBody},
		{"tool field dropped", "", meta("POST", chat, facts(map[string]any{"tool": dropField{}})), InvalidBody},
		{"tool call without a tool", "", meta("POST", "/mcp", facts(map[string]any{"jsonrpc": "2.0", "method": "tools/call"})), InvalidBody},

		{"path and facts agree", "", meta("POST", bedrock, facts(map[string]any{"model": "allowed-model"})), ""},
		{"path and facts disagree", "", meta("POST", bedrock, facts(map[string]any{"model": "denied-x"})), InvalidModelMismatch},
		{"path model only", "", meta("POST", "/model/denied-x/converse", facts(nil)), "policy_denied"},

		{"body wins over facts", "", withFacts(t, plain("POST", chat, `{"model":"denied-x"}`), facts(map[string]any{"model": "allowed"})), "policy_denied"},
		{"unreadable body wins over facts", "", withFacts(t, plain("POST", chat, `{"model":"den`), facts(map[string]any{"model": "allowed"})), InvalidBody},
		{"forwarded body without facts", "", plain("POST", chat, `{"model":"denied-x"}`), "policy_denied"},

		{"remote gateway with neither source", "", plain("POST", chat, ""), InvalidSourceMissing},
		{"remote gateway with facts but no declaration", "", noDeclaration, InvalidSourceMissing},
		{"remote gateway, bodiless method", "", plain("GET", "/mcp", ""), ""},
		{"self-hosted with neither source is unchanged", "op", plain("POST", chat, ""), ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			secret := tc.secret
			if secret == "" {
				secret = raws[0]
			}
			resp, err := srv.Check(gwCtx(secret), tc.req)
			if err != nil {
				t.Fatalf("Check: %v", err)
			}
			d := resp.GetDeniedResponse()
			if tc.want == "" {
				if d != nil {
					t.Fatalf("denied: %s", d.GetBody())
				}
				return
			}
			if d == nil {
				t.Fatalf("allowed, want %s", tc.want)
			}
			got := lastDenialReason(t, srv)
			if got != tc.want {
				t.Fatalf("reason = %q (%s), want %q", got, d.GetBody(), tc.want)
			}
			if tc.want != "policy_denied" && (d.GetStatus().GetCode() != 400 || !strings.Contains(d.GetBody(), "invalid_request_error")) {
				t.Fatalf("got %d %s, want 400 invalid_request_error", d.GetStatus().GetCode(), d.GetBody())
			}
			if tc.want == InvalidSourceMissing && (!strings.Contains(d.GetBody(), requestSourceKey) || !strings.Contains(d.GetBody(), "includeRequestBody")) {
				t.Fatalf("message does not name both settings: %s", d.GetBody())
			}
		})
	}

	// The caller is authenticated before its facts are looked at.
	resp, err := srv.Check(gwCtx(raws[0]), withFacts(t, makeCheckReq("POST", chat, nil, ""), nil))
	if err != nil || resp.GetDeniedResponse().GetStatus().GetCode() != 401 {
		t.Fatalf("no caller credential = (%v, %v), want 401", resp, err)
	}
	if _, err := srv.Check(context.Background(), meta("POST", chat, nil)); status.Code(err) != codes.Unauthenticated {
		t.Fatalf("no gateway credential err = %v, want Unauthenticated", err)
	}
}

// lastDenialReason waits for the asynchronous denial worker and returns the
// newest recorded reason.
func lastDenialReason(t *testing.T, srv *Server) string {
	t.Helper()
	st := srv.cfg.Store.(*memGatewayStore)
	for range 2000 {
		st.mu.Lock()
		if n := len(st.events); n > 0 {
			reason := st.events[n-1].Reason
			st.events = nil
			st.mu.Unlock()
			return reason
		}
		st.mu.Unlock()
		time.Sleep(time.Millisecond)
	}
	t.Fatal("no denial was recorded")
	return ""
}
