package subcmds

import (
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"github.com/alphauslabs/jennah/jnh/params"
)

// fmServer is a fake platform for the formation-model routes, answering each
// method with a canned body and recording what it received.
type fmServer struct {
	*httptest.Server
	hits   []string
	bodies []string
}

func newFMServer(t *testing.T, answers map[string]struct {
	status int
	body   string
}) *fmServer {
	t.Helper()
	s := &fmServer{}
	s.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		key := r.Method + " " + r.URL.Path
		s.hits = append(s.hits, key)
		s.bodies = append(s.bodies, string(b))
		w.Header().Set("Content-Type", "application/json")
		a := answers[key]
		if a.status != 0 {
			w.WriteHeader(a.status)
		}
		_, _ = io.WriteString(w, a.body)
	}))
	t.Cleanup(s.Close)
	return s
}

// runFormationModel runs `jnh formation-model <args>` as a signed-in user.
func runFormationModel(t *testing.T, endpoint string, args ...string) (string, string, error) {
	t.Helper()
	return runFormationModelAs(t, endpoint, "", args...)
}

// runFormationModelAs is runFormationModel with an output format ("" for the
// default), set after the presentation reset as --output would be.
func runFormationModelAs(t *testing.T, endpoint string, format Format, args ...string) (string, string, error) {
	t.Helper()
	resetPresentation(t)
	if format != "" {
		pres.format = format
	}
	t.Setenv("JENNAH_API_KEY", "")
	path := isolateCredentials(t)
	writeFixture(t, path, `{"endpoint":"`+endpoint+`","access_token":"at_test","refresh_token":"rt_test","token_type":"Bearer","expires_at":4102444800}`)
	var err error
	var stdout string
	stderr := captureStderr(t, func() {
		stdout = captureStdout(t, func() {
			cmd := FormationModelCmd()
			cmd.SetArgs(args)
			cmd.SetOut(io.Discard)
			cmd.SetErr(io.Discard)
			cmd.SilenceUsage, cmd.SilenceErrors = true, true
			err = cmd.Execute()
		})
	})
	return stdout, stderr, err
}

type answer = struct {
	status int
	body   string
}

// prepare prints the external ID the trust policy needs, and sends the provider.
func TestFormationModelPreparePrintsTheTrustValues(t *testing.T) {
	srv := newFMServer(t, map[string]answer{
		"POST /v1/formation-model:prepare": {body: `{"provider":"FORMATION_MODEL_PROVIDER_BEDROCK","bedrock":{"principalArn":"arn:aws:iam::999999999999:role/jennah-byo-broker","externalId":"EXTIDABC","sessionName":"jennah-ent-1","launchStackUrl":"https://console.aws.amazon.com/cloudformation/home#/stacks/quickcreate?param_ExternalId=EXTIDABC"}}`},
	})
	out, _, err := runFormationModel(t, srv.URL, "prepare", "--provider", "bedrock")
	if err != nil {
		t.Fatalf("prepare: %v", err)
	}
	for _, want := range []string{"EXTIDABC", "arn:aws:iam::999999999999:role/jennah-byo-broker", "jennah-ent-1", "Launch stack:", "quickcreate"} {
		if !strings.Contains(out, want) {
			t.Errorf("output %q lacks %q", out, want)
		}
	}
	if len(srv.bodies) != 1 || !strings.Contains(srv.bodies[0], "FORMATION_MODEL_PROVIDER_BEDROCK") {
		t.Errorf("sent %v", srv.bodies)
	}
}

// set sends exactly the flags given, and passes the probe's step failure through
// as the server's refusal.
func TestFormationModelSet(t *testing.T) {
	srv := newFMServer(t, map[string]answer{
		"PUT /v1/formation-model": {body: `{"model":{"provider":"FORMATION_MODEL_PROVIDER_BEDROCK","bedrock":{"roleArn":"arn:aws:iam::123456789012:role/r","region":"ap-northeast-1","model":"global.anthropic.claude-sonnet-5-5"}}}`},
	})
	out, _, err := runFormationModel(t, srv.URL, "set", "--provider", "bedrock",
		"--role-arn", "arn:aws:iam::123456789012:role/r", "--region", "ap-northeast-1",
		"--model", "global.anthropic.claude-sonnet-5-5", "--thinking", "high")
	if err != nil {
		t.Fatalf("set: %v", err)
	}
	if !strings.Contains(out, "bedrock:ap-northeast-1/global.anthropic.claude-sonnet-5-5") {
		t.Errorf("output %q does not name the model", out)
	}
	if !strings.Contains(srv.bodies[0], `"thinkingLevel":"high"`) || strings.Contains(srv.bodies[0], "vertex") {
		t.Errorf("sent %s", srv.bodies[0])
	}

	failing := newFMServer(t, map[string]answer{
		"PUT /v1/formation-model": {status: http.StatusBadRequest, body: `{"code":9,"message":"The formation model bedrock:ap-northeast-1/m was not saved: the check call failed at the access step: the platform could not obtain access as your organization","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"FORMATION_MODEL_PROBE_FAILED","domain":"jennah.alphaus.cloud","metadata":{"step":"access"}}]}`},
	})
	_, _, err = runFormationModel(t, failing.URL, "set", "--provider", "bedrock",
		"--role-arn", "arn:aws:iam::123456789012:role/r", "--region", "ap-northeast-1", "--model", "m")
	body := classify(err)
	if body.Origin != originServer || body.Reason != "FORMATION_MODEL_PROBE_FAILED" || !strings.Contains(body.Message, "access step") {
		t.Errorf("probe failure = %+v", body)
	}
}

// Bad flag combinations and bounds send nothing.
func TestFormationModelSetRefusesBadFlagsLocally(t *testing.T) {
	for _, args := range [][]string{
		{"set", "--provider", "openai", "--model", "m"},
		{"set", "--provider", "bedrock", "--model", "m"},
		{"set", "--provider", "bedrock", "--role-arn", "a", "--region", "r", "--model", "m", "--project", "p"},
		{"set", "--provider", "vertex", "--project", "p", "--model", "m"},
		{"set", "--provider", "bedrock", "--role-arn", "a", "--region", "r", "--model", "m", "--max-output-tokens", "70000"},
		{"set", "--role-arn", "a", "--region", "r", "--model", "m"},
	} {
		srv := newFMServer(t, nil)
		if _, _, err := runFormationModel(t, srv.URL, args...); err == nil {
			t.Errorf("%v: want an error", args)
		}
		if len(srv.hits) != 0 {
			t.Errorf("%v: sent %v", args, srv.hits)
		}
	}
}

// get prints identifiers only; there is no credential field to print.
func TestFormationModelGet(t *testing.T) {
	srv := newFMServer(t, map[string]answer{
		"GET /v1/formation-model": {body: `{"model":{"provider":"FORMATION_MODEL_PROVIDER_BEDROCK","bedrock":{"roleArn":"arn:aws:iam::123456789012:role/r","region":"ap-northeast-1","model":"m"},"updatedBy":"u-admin"},"bedrockSetup":{"principalArn":"arn:aws:iam::999999999999:role/b","externalId":"EXTIDABC"}}`},
	})
	out, _, err := runFormationModel(t, srv.URL, "get")
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	for _, want := range []string{"bedrock:ap-northeast-1/m", "EXTIDABC", "u-admin", "provider default"} {
		if !strings.Contains(out, want) {
			t.Errorf("output lacks %q:\n%s", want, out)
		}
	}
	for _, never := range []string{"secret", "SECRET", "AKIA", "private_key"} {
		if strings.Contains(out, never) {
			t.Errorf("output contains %q:\n%s", never, out)
		}
	}

	none := newFMServer(t, map[string]answer{"GET /v1/formation-model": {body: `{}`}})
	out, _, _ = runFormationModel(t, none.URL, "get")
	if !strings.Contains(out, "platform's model") {
		t.Errorf("no model: %q", out)
	}
}

// remove with --yes removes; with nothing set, it says so.
func TestFormationModelRemove(t *testing.T) {
	srv := newFMServer(t, map[string]answer{"DELETE /v1/formation-model": {body: `{"removed":true}`}})
	out, _, err := runFormationModel(t, srv.URL, "remove", "--yes")
	if err != nil || !strings.Contains(out, "Removed") {
		t.Fatalf("remove: %q, %v", out, err)
	}
	empty := newFMServer(t, map[string]answer{"GET /v1/formation-model": {body: `{}`}})
	out, _, err = runFormationModel(t, empty.URL, "remove")
	if err != nil || !strings.Contains(out, "Nothing to remove") {
		t.Fatalf("remove with nothing set: %q, %v", out, err)
	}
	for _, h := range empty.hits {
		if strings.HasPrefix(h, "DELETE") {
			t.Error("removed when nothing was set")
		}
	}
}

// Every subcommand refuses an API key before any request.
func TestFormationModelRefusesAnAPIKeyLocally(t *testing.T) {
	for _, args := range [][]string{
		{"prepare", "--provider", "bedrock"},
		{"set", "--provider", "bedrock", "--role-arn", "a", "--region", "r", "--model", "m"},
		{"get"},
		{"remove", "--yes"},
		{"check"},
	} {
		resetPresentation(t)
		srv := newFMServer(t, nil)
		params.APIKey, params.Endpoint = "jennah_sk_test", srv.URL
		t.Cleanup(func() { params.APIKey, params.Endpoint = "", "" })
		cmd := FormationModelCmd()
		cmd.SetArgs(args)
		cmd.SetOut(io.Discard)
		cmd.SetErr(io.Discard)
		cmd.SilenceUsage, cmd.SilenceErrors = true, true
		err := cmd.Execute()
		var refusal *cliError
		if !errors.As(err, &refusal) || refusal.Reason() != ReasonManagementByKey {
			t.Errorf("%v: err = %v, want a %s refusal", args, err, ReasonManagementByKey)
		}
		if len(srv.hits) != 0 {
			t.Errorf("%v: sent %v", args, srv.hits)
		}
	}
}

// check prints that the model works, or the failed step with a non-zero exit.
func TestFormationModelCheck(t *testing.T) {
	ok := newFMServer(t, map[string]answer{
		"POST /v1/formation-model:check": {body: `{"ok":true,"model":{"provider":"FORMATION_MODEL_PROVIDER_BEDROCK","bedrock":{"region":"ap-northeast-1","model":"m"}}}`},
	})
	out, _, err := runFormationModel(t, ok.URL, "check")
	if err != nil || !strings.Contains(out, "bedrock:ap-northeast-1/m works.") {
		t.Fatalf("working: %q, %v", out, err)
	}
	bad := newFMServer(t, map[string]answer{
		"POST /v1/formation-model:check": {body: `{"ok":false,"step":"access","message":"could not assume role: AccessDenied","model":{"provider":"FORMATION_MODEL_PROVIDER_BEDROCK","bedrock":{"region":"ap-northeast-1","model":"m"}}}`},
	})
	out, _, err = runFormationModel(t, bad.URL, "check")
	if err == nil || !strings.Contains(out, "failed the check at the access step") || !strings.Contains(out, "AccessDenied") {
		t.Fatalf("failing: %q, %v (want output naming the step and a non-zero exit)", out, err)
	}
}

const cliTestKey = "sk-ant-api03-CLITESTKEYabcdefghijklmnopqrstuvwxyz0123456789-wxyz"

// withStdin makes os.Stdin a pipe carrying content for the rest of the test.
func withStdin(t *testing.T, content string) {
	t.Helper()
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	go func() { io.WriteString(w, content); w.Close() }()
	prev := os.Stdin
	os.Stdin = r
	t.Cleanup(func() { os.Stdin = prev; r.Close() })
}

// set --provider anthropic reads the key from piped stdin, sends it in the body
// and nowhere else, and never prints it.
func TestFormationModelSetAnthropicReadsTheKeyFromStdin(t *testing.T) {
	srv := newFMServer(t, map[string]answer{
		"PUT /v1/formation-model": {body: `{"model":{"provider":"FORMATION_MODEL_PROVIDER_ANTHROPIC","anthropic":{"model":"claude-sonnet-5-5","inferenceGeo":"us","apiKeyHint":"wxyz"}}}`},
	})
	withStdin(t, cliTestKey+"\n")
	out, errOut, err := runFormationModel(t, srv.URL, "set", "--provider", "anthropic", "--model", "claude-sonnet-5-5", "--inference-geo", "us")
	if err != nil {
		t.Fatalf("set: %v", err)
	}
	if !strings.Contains(out, "anthropic:us/claude-sonnet-5-5") {
		t.Errorf("output %q does not name the model", out)
	}
	sent := srv.bodies[0]
	for _, want := range []string{`"apiKey":"` + cliTestKey + `"`, `"inferenceGeo":"us"`, "FORMATION_MODEL_PROVIDER_ANTHROPIC"} {
		if !strings.Contains(sent, want) {
			t.Errorf("sent %s, lacking %s", strings.ReplaceAll(sent, cliTestKey, "<key>"), strings.ReplaceAll(want, cliTestKey, "<key>"))
		}
	}
	if strings.Contains(out+errOut, "CLITESTKEY") {
		t.Error("the key was printed")
	}
	// Piped input does not prompt.
	if strings.Contains(errOut, "input hidden") {
		t.Errorf("prompted although stdin is piped: %q", errOut)
	}
}

// Empty stdin sends no key, which keeps a stored one; on a first set the server's
// refusal is passed through.
func TestFormationModelSetAnthropicWithoutAKey(t *testing.T) {
	keep := newFMServer(t, map[string]answer{
		"PUT /v1/formation-model": {body: `{"model":{"provider":"FORMATION_MODEL_PROVIDER_ANTHROPIC","anthropic":{"model":"claude-sonnet-5-5","apiKeyHint":"wxyz"},"thinkingLevel":"low"}}`},
	})
	withStdin(t, "")
	if _, _, err := runFormationModel(t, keep.URL, "set", "--provider", "anthropic", "--model", "claude-sonnet-5-5", "--thinking", "low"); err != nil {
		t.Fatalf("settings-only set: %v", err)
	}
	if strings.Contains(keep.bodies[0], "apiKey") {
		t.Errorf("an empty key was sent: %s", keep.bodies[0])
	}

	first := newFMServer(t, map[string]answer{
		"PUT /v1/formation-model": {status: http.StatusBadRequest, body: `{"code":3,"message":"An API key is required: your organization's formation model is not an ANTHROPIC model, so there is no stored key to keep. Send ` + "`anthropic.api_key`" + `.","details":[]}`},
	})
	withStdin(t, "\n")
	_, _, err := runFormationModel(t, first.URL, "set", "--provider", "anthropic", "--model", "claude-sonnet-5-5")
	if body := classify(err); body.Origin != originServer || !strings.Contains(body.Message, "API key is required") {
		t.Errorf("first set without a key = %+v", body)
	}
}

// Anthropic flag combinations are checked before any key is read or request sent.
func TestFormationModelSetAnthropicRefusesBadFlagsLocally(t *testing.T) {
	for _, args := range [][]string{
		{"set", "--provider", "anthropic"},
		{"set", "--provider", "anthropic", "--model", "m", "--region", "us-east-1"},
		{"set", "--provider", "anthropic", "--model", "m", "--role-arn", "arn"},
		{"set", "--provider", "bedrock", "--role-arn", "a", "--region", "r", "--model", "m", "--inference-geo", "us"},
	} {
		srv := newFMServer(t, nil)
		withStdin(t, cliTestKey+"\n")
		if _, _, err := runFormationModel(t, srv.URL, args...); err == nil {
			t.Errorf("%v: want an error", args)
		}
		if len(srv.hits) != 0 {
			t.Errorf("%v: sent %v", args, srv.hits)
		}
	}
}

// get shows a Claude API model with its key hint and nothing more.
func TestFormationModelGetAnthropic(t *testing.T) {
	srv := newFMServer(t, map[string]answer{
		"GET /v1/formation-model": {body: `{"model":{"provider":"FORMATION_MODEL_PROVIDER_ANTHROPIC","anthropic":{"model":"claude-sonnet-5-5","inferenceGeo":"us","apiKeyHint":"wxyz"},"updatedBy":"u-admin"}}`},
	})
	out, _, err := runFormationModel(t, srv.URL, "get")
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	for _, want := range []string{"anthropic:us/claude-sonnet-5-5", "key ...wxyz", "u-admin"} {
		if !strings.Contains(out, want) {
			t.Errorf("output lacks %q:\n%s", want, out)
		}
	}
	// A hint-free Bedrock model has no API KEY column at all.
	br := newFMServer(t, map[string]answer{
		"GET /v1/formation-model": {body: `{"model":{"provider":"FORMATION_MODEL_PROVIDER_BEDROCK","bedrock":{"roleArn":"arn:aws:iam::123456789012:role/r","region":"ap-northeast-1","model":"m"}}}`},
	})
	if out, _, _ := runFormationModel(t, br.URL, "get"); strings.Contains(out, "API KEY") {
		t.Errorf("bedrock get shows an API KEY column:\n%s", out)
	}
}

// prepare --provider anthropic says there is nothing to grant.
func TestFormationModelPrepareAnthropic(t *testing.T) {
	srv := newFMServer(t, map[string]answer{
		"POST /v1/formation-model:prepare": {body: `{"provider":"FORMATION_MODEL_PROVIDER_ANTHROPIC"}`},
	})
	out, _, err := runFormationModel(t, srv.URL, "prepare", "--provider", "anthropic")
	if err != nil || !strings.Contains(out, "Nothing to prepare") {
		t.Fatalf("prepare anthropic: %q, %v", out, err)
	}
}

func TestFormationModelOpenAICompatibleAndAmbientBedrock(t *testing.T) {
	// prepare --provider openai-compatible says there is nothing to prepare.
	prepOAI := newFMServer(t, map[string]answer{
		"POST /v1/formation-model:prepare": {body: `{"provider":"FORMATION_MODEL_PROVIDER_OPENAI_COMPATIBLE"}`},
	})
	out, _, err := runFormationModel(t, prepOAI.URL, "prepare", "--provider", "openai-compatible")
	if err != nil || !strings.Contains(out, "Nothing to prepare") {
		t.Fatalf("prepare openai-compatible: %q, %v", out, err)
	}

	// prepare --provider bedrock on an ambient-only deployment prints the ambient note.
	prepAmb := newFMServer(t, map[string]answer{
		"POST /v1/formation-model:prepare": {body: `{"provider":"FORMATION_MODEL_PROVIDER_BEDROCK"}`},
	})
	out, _, err = runFormationModel(t, prepAmb.URL, "prepare", "--provider", "bedrock")
	if err != nil || !strings.Contains(out, "ambient AWS IAM") {
		t.Fatalf("prepare ambient bedrock: %q, %v", out, err)
	}

	// set --provider bedrock without --role-arn (ambient IAM).
	ambSet := newFMServer(t, map[string]answer{
		"PUT /v1/formation-model": {body: `{"model":{"provider":"FORMATION_MODEL_PROVIDER_BEDROCK","bedrock":{"region":"us-east-1","model":"global.anthropic.claude-sonnet-5-5"}}}`},
	})
	out, _, err = runFormationModel(t, ambSet.URL, "set", "--provider", "bedrock",
		"--region", "us-east-1", "--model", "global.anthropic.claude-sonnet-5-5")
	if err != nil || !strings.Contains(out, "bedrock:us-east-1/global.anthropic.claude-sonnet-5-5") {
		t.Fatalf("ambient bedrock set: %q, %v", out, err)
	}
	if strings.Contains(ambSet.bodies[0], "roleArn") {
		t.Errorf("ambient bedrock sent roleArn: %s", ambSet.bodies[0])
	}

	// set --provider openai-compatible with --no-api-key sends no apiKey.
	oaiNoKey := newFMServer(t, map[string]answer{
		"PUT /v1/formation-model": {body: `{"model":{"provider":"FORMATION_MODEL_PROVIDER_OPENAI_COMPATIBLE","openaiCompatible":{"baseUrl":"http://localhost:11434/v1","model":"qwen2.5:14b"}}}`},
	})
	out, _, err = runFormationModel(t, oaiNoKey.URL, "set", "--provider", "openai-compatible",
		"--base-url", "http://localhost:11434/v1", "--model", "qwen2.5:14b", "--no-api-key")
	if err != nil || !strings.Contains(out, "openai_compat:localhost:11434/qwen2.5:14b") {
		t.Fatalf("openai-compatible keyless set: %q, %v", out, err)
	}
	if strings.Contains(oaiNoKey.bodies[0], "apiKey") {
		t.Errorf("keyless openai-compatible sent apiKey: %s", oaiNoKey.bodies[0])
	}

	// set --provider openai-compatible with piped key sends key and never prints it.
	oaiKey := newFMServer(t, map[string]answer{
		"PUT /v1/formation-model": {body: `{"model":{"provider":"FORMATION_MODEL_PROVIDER_OPENAI_COMPATIBLE","openaiCompatible":{"baseUrl":"https://api.openai.com/v1","model":"gpt-4o-mini","apiKeyHint":"wxyz"}}}`},
	})
	withStdin(t, cliTestKey+"\n")
	out, errOut, err := runFormationModel(t, oaiKey.URL, "set", "--provider", "openai-compatible",
		"--base-url", "https://api.openai.com/v1", "--model", "gpt-4o-mini")
	if err != nil || !strings.Contains(out, "openai_compat:api.openai.com/gpt-4o-mini") {
		t.Fatalf("openai-compatible keyed set: %q, %v", out, err)
	}
	if !strings.Contains(oaiKey.bodies[0], `"apiKey":"`+cliTestKey+`"`) {
		t.Errorf("keyed openai-compatible did not send key")
	}
	if strings.Contains(out+errOut, "CLITESTKEY") {
		t.Error("key was printed")
	}

	// get shows BASE URL and API KEY hint for openai-compatible.
	oaiGet := newFMServer(t, map[string]answer{
		"GET /v1/formation-model": {body: `{"model":{"provider":"FORMATION_MODEL_PROVIDER_OPENAI_COMPATIBLE","openaiCompatible":{"baseUrl":"https://api.openai.com/v1","model":"gpt-4o-mini","apiKeyHint":"wxyz"},"updatedBy":"u-admin"}}`},
	})
	out, _, err = runFormationModel(t, oaiGet.URL, "get")
	if err != nil {
		t.Fatalf("get openai-compatible: %v", err)
	}
	for _, want := range []string{"openai_compat:api.openai.com/gpt-4o-mini", "https://api.openai.com/v1", "key ...wxyz"} {
		if !strings.Contains(out, want) {
			t.Errorf("get output lacks %q:\n%s", want, out)
		}
	}

	// Bad openai-compatible flag combinations send nothing.
	for _, args := range [][]string{
		{"set", "--provider", "openai-compatible", "--model", "m"},
		{"set", "--provider", "openai-compatible", "--base-url", "http://localhost:11434/v1"},
		{"set", "--provider", "openai-compatible", "--base-url", "http://localhost:11434/v1", "--model", "m", "--region", "us-east-1"},
		{"set", "--provider", "bedrock", "--region", "us-east-1", "--model", "m", "--base-url", "http://localhost:11434/v1"},
		{"set", "--provider", "anthropic", "--model", "m", "--no-api-key"},
	} {
		srv := newFMServer(t, nil)
		if _, _, err := runFormationModel(t, srv.URL, args...); err == nil {
			t.Errorf("%v: want an error", args)
		}
		if len(srv.hits) != 0 {
			t.Errorf("%v: sent %v", args, srv.hits)
		}
	}
}
