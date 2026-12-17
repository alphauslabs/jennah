package gateway

import (
	"slices"
	"testing"

	"github.com/alphauslabs/jennah/pkg/gatewaystore"
	authv3 "github.com/envoyproxy/go-control-plane/envoy/service/auth/v3"
)

func TestExtractModelFromPath(t *testing.T) {
	const vertex = "/vertex/v1/projects/p/locations/global/publishers/google/models/"
	for _, tc := range []struct{ path, model, form string }{
		{"/v1beta/models/gemini-2.5-flash:generateContent", "gemini-2.5-flash", PathFormGemini},
		{vertex + "gemini-2.5-flash:streamGenerateContent", "gemini-2.5-flash", PathFormGemini},
		{vertex + "gemini-2.5-flash:countTokens/", "gemini-2.5-flash", PathFormGemini},
		{"/v1/projects/p/locations/l/publishers/anthropic/models/claude-sonnet-4@20250514:rawPredict", "claude-sonnet-4@20250514", PathFormGemini},
		{"/v1/projects/models/locations/l:x/publishers/google/models/gemini-2.5-pro:generateContent", "gemini-2.5-pro", PathFormGemini},
		{"/v1beta/models/gemini%2D2.5-flash:generateContent", "gemini-2.5-flash", PathFormGemini},
		{"/v1beta/models/gemini-2.5-flash%3AgenerateContent", "gemini-2.5-flash", PathFormGemini},
		{"/v1beta/models%2Fgemini-2.5-flash:generateContent", "gemini-2.5-flash", PathFormGemini},
		{"/v1beta/%6dodels/gemini-2.5-flash:generateContent", "gemini-2.5-flash", PathFormGemini},

		{"/models/chat/completions", "", ""},
		{"/models/meta-llama/Llama-3/v1/chat/completions", "", ""},
		{"/v1/models", "", ""},
		{"/v1/models/", "", ""},
		{"/v1/models/gpt-4o", "", ""},
		{"/v1beta/models/:generateContent", "", ""},
		{"/v1beta/tunedModels/mine:generateContent", "", ""},

		{"/bedrock/model/anthropic.claude-sonnet-4/converse", "anthropic.claude-sonnet-4", PathFormBedrock},
		{"/model/anthropic.claude-3-haiku-20240307-v1:0/converse", "anthropic.claude-3-haiku-20240307-v1:0", PathFormBedrock},
		{"/model/arn%3Aaws%3Abedrock%3Aus-east-1%3A1%3Ainference-profile%2Fx/invoke", "arn:aws:bedrock:us-east-1:1:inference-profile/x", PathFormBedrock},
		{"/model//converse", "", ""},
	} {
		if model, form := extractModelFromPath(tc.path); model != tc.model || form != tc.form {
			t.Errorf("%s = (%q, %q), want (%q, %q)", tc.path, model, form, tc.model, tc.form)
		}
	}
}

// Each case runs twice, with the body model forwarded in the body and reported
// as metadata, because both sources share one agreement rule.
func TestExtAuthzGeminiPaths(t *testing.T) {
	st := newMemGatewayStore()
	st.policies["ent-a"] = []gatewaystore.Policy{
		{EnterpriseID: "ent-a", PolicyID: "no-model", Enabled: true, Effect: gatewaystore.EffectDeny, Models: []string{"denied-*"}},
	}
	tokens, raws := newFakeTokens(t, "ent-a/tok-aws")
	cfg, rawA, _ := twoEnterpriseConfig(t, st, NewGatewayAuthenticator(GatewayAuthConfig{Tokens: tokens}))
	srv, err := NewServer(cfg)
	if err != nil {
		t.Fatal(err)
	}
	auth := map[string]string{"authorization": "Bearer " + rawA}
	const gemini, resource = "/v1beta/models/", "projects/p/locations/global/publishers/google/models/"

	for _, tc := range []struct{ name, path, bodyModel, want string }{
		{"allowed, path only", gemini + "ok-model:generateContent", "", ""},
		{"denied, path only", gemini + "denied-x:generateContent", "", "policy_denied"},
		{"denied, vertex path only", "/vertex/v1/" + resource + "denied-x:streamGenerateContent", "", "policy_denied"},
		{"body repeats the id", gemini + "ok-model:generateContent", "ok-model", ""},
		{"body uses models/", gemini + "ok-model:embedContent", "models/ok-model", ""},
		{"body uses the resource name", "/vertex/v1/" + resource + "ok-model:generateContent", resource + "ok-model", ""},
		{"denied is still denied when the body agrees", gemini + "denied-x:generateContent", "models/denied-x", "policy_denied"},
		{"body disagrees", gemini + "ok-model:generateContent", "denied-x", InvalidModelMismatch},
		{"body disagrees by resource name", gemini + "ok-model:generateContent", resource + "denied-x", InvalidModelMismatch},
		{"body only ends like the id", gemini + "ok-model:generateContent", "models/not-ok-model", InvalidModelMismatch},
		{"a tuned model is not the base model", gemini + "ok-model:generateContent", "tunedModels/ok-model", InvalidModelMismatch},
		{"azure reads the body model", "/models/chat/completions", "ok-model", ""},
		{"azure denied by the body model", "/models/chat/completions", "denied-x", "policy_denied"},
		{"bedrock does not accept the models/ spelling", "/model/ok-model/converse", "models/ok-model", InvalidModelMismatch},
	} {
		body := `{"contents":[]}`
		if tc.bodyModel != "" {
			body = `{"contents":[],"model":"` + tc.bodyModel + `"}`
		}
		forwarded := makeCheckReq("POST", tc.path, auth, body)
		reported := withFacts(t, makeCheckReq("POST", tc.path, auth, ""), facts(map[string]any{"model": tc.bodyModel}))
		for source, req := range map[string]*authv3.CheckRequest{"body": forwarded, "metadata": reported} {
			t.Run(tc.name+"/"+source, func(t *testing.T) {
				resp, err := srv.Check(gwCtx(raws[0]), req)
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
				if got := lastDenialReason(t, srv); got != tc.want {
					t.Fatalf("reason = %q, want %q", got, tc.want)
				}
			})
		}
	}
}

func TestExtAuthzGoogAPIKey(t *testing.T) {
	cfg, rawA, _ := twoEnterpriseConfig(t, newMemGatewayStore(), nil)
	cfg.StripAuthHeaders = true
	cfg.StripAuthExcludePaths = []string{"/mcp"}
	srv, err := NewServer(cfg)
	if err != nil {
		t.Fatal(err)
	}
	const path = "/v1beta/models/gemini-2.5-flash:generateContent"
	for _, tc := range []struct {
		name, path string
		headers    map[string]string
		wantOK     bool
		wantStrip  bool // x-goog-api-key is removed before upstream
	}{
		{"only credential", path, map[string]string{"x-goog-api-key": rawA}, true, true},
		{"header name in another case", path, map[string]string{"X-Goog-Api-Key": " " + rawA}, true, true},
		{"next to the caller's Google key", path, map[string]string{"authorization": "Bearer " + rawA, "x-goog-api-key": "AIza-google"}, true, false},
		{"same key in both", path, map[string]string{"authorization": "Bearer " + rawA, "x-goog-api-key": rawA}, true, true},
		{"not sent", path, map[string]string{"authorization": "Bearer " + rawA}, true, false},
		{"path excluded from stripping", "/mcp", map[string]string{"x-goog-api-key": rawA}, true, false},
		{"authorization is not overridden", path, map[string]string{"authorization": "Bearer wrong", "x-goog-api-key": rawA}, false, false},
		{"a Google key alone", path, map[string]string{"x-goog-api-key": "AIza-google"}, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			resp, err := srv.Check(t.Context(), makeCheckReq("POST", tc.path, tc.headers, `{"contents":[]}`))
			if err != nil {
				t.Fatalf("Check: %v", err)
			}
			if !tc.wantOK {
				if code := resp.GetDeniedResponse().GetStatus().GetCode(); code != 401 {
					t.Fatalf("status = %d, want 401", code)
				}
				return
			}
			if d := resp.GetDeniedResponse(); d != nil {
				t.Fatalf("denied: %s", d.GetBody())
			}
			removed := resp.GetOkResponse().GetHeadersToRemove()
			if got := slices.Contains(removed, "x-goog-api-key"); got != tc.wantStrip {
				t.Fatalf("x-goog-api-key removed = %v, want %v (%v)", got, tc.wantStrip, removed)
			}
		})
	}
}
