package subcmds

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	gatewaypb "github.com/alphauslabs/jennah-sdk-go/jennah/gateway/v1"
	"github.com/alphauslabs/jennah/jnh/params"
	"github.com/spf13/cobra"
	"google.golang.org/protobuf/types/known/timestamppb"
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

// gatewayCall runs a `jnh gateway` command against a server that answers with
// answers (keyed by "METHOD /path") and returns its output and the requests it
// made, as "METHOD /path?query body".
func gatewayCall(t *testing.T, apiKey string, format Format, answers map[string]string, args ...string) (stdout, stderr string, calls []string, err error) {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		calls = append(calls, strings.TrimSpace(r.Method+" "+r.URL.RequestURI()+" "+strings.ReplaceAll(string(b), " ", "")))
		body, ok := answers[r.Method+" "+r.URL.Path]
		if !ok {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, body)
	}))
	defer srv.Close()
	stdout, stderr, err = gatewayRun(t, srv.URL, apiKey, format, args...)
	return stdout, stderr, calls, err
}

// gatewayRun runs a `jnh gateway` command against the HTTP API at endpoint.
func gatewayRun(t *testing.T, endpoint, apiKey string, format Format, args ...string) (stdout, stderr string, err error) {
	t.Helper()
	resetPresentation(t) // restores at the end of the test, so set it for each call
	pres = presentation{format: FormatTable}
	if format != "" {
		pres.format = format
	}
	t.Setenv("JENNAH_API_KEY", apiKey)
	defer setEndpoint(t, endpoint)()
	path := isolateCredentials(t)
	writeFixture(t, path, `{"endpoint":"`+endpoint+`","access_token":"at_test","refresh_token":"rt_test","token_type":"Bearer","expires_at":4102444800}`)
	stderr = captureStderr(t, func() {
		stdout = captureStdout(t, func() {
			cmd := GatewayCmd()
			cmd.SetArgs(args)
			cmd.SetOut(io.Discard)
			cmd.SetErr(io.Discard)
			cmd.SilenceUsage, cmd.SilenceErrors = true, true
			err = cmd.Execute()
		})
	})
	return stdout, stderr, err
}

const gatewayTokenList = `{"tokens":[{"tokenId":"tok-aws","name":"aws-prod","last4":"wxyz","createdAt":"2026-12-17T00:00:00Z"},` +
	`{"tokenId":"tok-old","name":"old","last4":"abcd","revokedAt":"2026-12-17T00:00:00Z"}]}`

func TestGatewayTokensCreate(t *testing.T) {
	answers := map[string]string{"POST /v1/gateway/tokens": `{"token":{"tokenId":"tok-aws","name":"aws-prod"},"rawToken":"jennah_gw_secret"}`}

	out, _, calls, err := gatewayCall(t, "", "", answers, "tokens", "create", " aws-prod ")
	if err != nil || len(calls) != 1 || calls[0] != `POST /v1/gateway/tokens {"name":"aws-prod","kind":"GATEWAY_TOKEN_KIND_GATEWAY"}` {
		t.Fatalf("create = %v, %v", calls, err)
	}
	for _, want := range []string{"tok-aws", "gateway", "jennah_gw_secret", "exactly once", "x-jennah-gateway-secret"} {
		if !strings.Contains(out, want) {
			t.Errorf("output %q lacks %q", out, want)
		}
	}
	otlpAnswers := map[string]string{"POST /v1/gateway/tokens": `{"token":{"tokenId":"tok-otlp","name":"anthropic-otlp","kind":"GATEWAY_TOKEN_KIND_OTLP"},"rawToken":"jennah_gw_otlp"}`}
	out, _, calls, err = gatewayCall(t, "", "", otlpAnswers, "tokens", "create", "anthropic-otlp", "--kind", "otlp")
	if err != nil || len(calls) != 1 || calls[0] != `POST /v1/gateway/tokens {"name":"anthropic-otlp","kind":"GATEWAY_TOKEN_KIND_OTLP"}` {
		t.Fatalf("create otlp = %v, %v", calls, err)
	}
	for _, want := range []string{"tok-otlp", "otlp", "ingest-only", "OTEL_EXPORTER_OTLP_HEADERS"} {
		if !strings.Contains(out, want) {
			t.Errorf("otlp output %q lacks %q", out, want)
		}
	}
	if _, _, calls, err = gatewayCall(t, "", "", otlpAnswers, "tokens", "create", "bad", "--kind", "nope"); err == nil || len(calls) != 0 {
		t.Fatalf("invalid --kind = %v, %v, want local error", calls, err)
	}
	out, _, _, err = gatewayCall(t, "", FormatJSON, answers, "tokens", "create", "aws-prod")
	if err != nil || !strings.Contains(out, "jennah_gw_secret") || strings.Contains(out, "exactly once") {
		t.Fatalf("json create = %q, %v", out, err)
	}

	// Each of these is refused before a token is created.
	var refusal *cliError
	if _, _, calls, err = gatewayCall(t, "", FormatName, answers, "tokens", "create", "aws-prod"); !errors.As(err, &refusal) || len(calls) != 0 {
		t.Fatalf("-o name = %v, %v, want a local refusal", calls, err)
	}
	if _, _, calls, err = gatewayCall(t, "jennah_sk_x", "", answers, "tokens", "create", "aws-prod"); !errors.As(err, &refusal) || len(calls) != 0 {
		t.Fatalf("API key = %v, %v, want a local refusal", calls, err)
	}
	if _, _, calls, err = gatewayCall(t, "", "", answers, "tokens", "create", " "); err == nil || len(calls) != 0 {
		t.Fatalf("blank name = %v, %v, want a local error", calls, err)
	}
	params.DryRun = true
	defer func() { params.DryRun = false }()
	if out, _, calls, err = gatewayCall(t, "", "", answers, "tokens", "create", "aws-prod"); !errors.Is(err, ErrDryRun) || len(calls) != 0 || !strings.Contains(out, "/v1/gateway/tokens") {
		t.Fatalf("dry run = %q, %v, %v", out, calls, err)
	}
}

func TestGatewayTokensList(t *testing.T) {
	answers := map[string]string{
		"GET /v1/gateway/tokens": gatewayTokenList,
		"GET /v1/gateway/status": `{"enabled":true,"maxGatewayTokens":2,"activeGatewayTokens":1}`,
	}
	// Reading is data-class, so an API key may do it.
	out, _, calls, err := gatewayCall(t, "jennah_sk_x", "", answers, "tokens", "list", "--all")
	if err != nil || len(calls) != 2 || calls[0] != "GET /v1/gateway/tokens?includeRevoked=true" || calls[1] != "GET /v1/gateway/status" {
		t.Fatalf("list --all = %v, %v", calls, err)
	}
	for _, want := range []string{"aws-prod", "gateway", "wxyz", "active", "revoked", "Active gateway tokens: 1 of 2 that your plan allows."} {
		if !strings.Contains(out, want) {
			t.Errorf("output %q lacks %q", out, want)
		}
	}
	if _, _, calls, err = gatewayCall(t, "", "", answers, "tokens", "list"); err != nil || calls[0] != "GET /v1/gateway/tokens" {
		t.Fatalf("list = %v, %v", calls, err)
	}
}

func TestGatewayTokensRevoke(t *testing.T) {
	answers := map[string]string{
		"GET /v1/gateway/tokens":            gatewayTokenList,
		"DELETE /v1/gateway/tokens/tok-aws": `{"revoked":true}`,
		"DELETE /v1/gateway/tokens/typo":    `{}`,
	}
	out, _, calls, err := gatewayCall(t, "", "", answers, "tokens", "revoke", "tok-aws", "--yes")
	if err != nil || len(calls) != 1 || calls[0] != "DELETE /v1/gateway/tokens/tok-aws" || !strings.Contains(out, "Revoked gateway token tok-aws") {
		t.Fatalf("revoke --yes = %q, %v, %v", out, calls, err)
	}
	// A wrong id must not look like success to a script.
	if _, _, _, err = gatewayCall(t, "", "", answers, "tokens", "revoke", "typo", "--yes"); err == nil || !strings.Contains(err.Error(), "nothing was revoked") {
		t.Fatalf("revoke of an unknown id err = %v", err)
	}

	// Without --yes it shows which token this is, and a test's stdin cannot confirm.
	_, errOut, calls, err := gatewayCall(t, "", "", answers, "tokens", "revoke", "tok-aws")
	var refusal *cliError
	if !errors.As(err, &refusal) || len(calls) != 1 || !strings.HasPrefix(calls[0], "GET ") || !strings.Contains(errOut, "aws-prod") {
		t.Fatalf("unconfirmed revoke = %q, %v, %v", errOut, calls, err)
	}
	if _, _, calls, err = gatewayCall(t, "", "", answers, "tokens", "revoke", "typo"); err == nil || len(calls) != 1 {
		t.Fatalf("unknown id without --yes = %v, %v", calls, err)
	}
	if _, _, calls, err = gatewayCall(t, "jennah_sk_x", "", answers, "tokens", "revoke", "tok-aws", "--yes"); !errors.As(err, &refusal) || len(calls) != 0 {
		t.Fatalf("API key = %v, %v, want a local refusal", calls, err)
	}
}

func TestGatewayEventsByGateway(t *testing.T) {
	answers := map[string]string{"GET /v1/gateway/events": `{"events":[{"eventId":"e1","gatewayTokenId":"tok-aws","inputTokens":"10","outputTokens":"20","cachedTokens":"100","cacheWriteTokens":"50"}]}`}
	out, _, calls, err := gatewayCall(t, "", "", answers, "events", "--gateway", "tok-aws")
	if err != nil || len(calls) != 1 || !strings.Contains(calls[0], "gatewayTokenId=tok-aws") {
		t.Fatalf("events --gateway = %v, %v", calls, err)
	}
	if !strings.Contains(out, "SOURCE") || !strings.Contains(out, "tok-aws") || !strings.Contains(out, "180") {
		t.Fatalf("output %q lacks SOURCE column, tok-aws, or normalized token total 180", out)
	}
}

func TestGatewayEventsByActorID(t *testing.T) {
	answers := map[string]string{"GET /v1/gateway/events": `{"events":[{"eventId":"e1","actorId":"alice@example.com","authType":"otlp_claude_code"}]}`}
	_, _, calls, err := gatewayCall(t, "", "", answers, "events", "--actor-id", " alice@example.com ")
	if err != nil || len(calls) != 1 || !strings.Contains(calls[0], "actorId=alice%40example.com") {
		t.Fatalf("events --actor-id = %v, %v", calls, err)
	}
}

func TestGatewayStatusShowsTheRemoteEndpoint(t *testing.T) {
	out, _, _, err := gatewayCall(t, "", "", map[string]string{"GET /v1/gateway/status": `{"enabled":true,"controlPlaneEndpoint":"https://jennah-gw.example.com","maxGatewayTokens":6,"activeGatewayTokens":3}`}, "status")
	if err != nil || !strings.Contains(out, "https://jennah-gw.example.com") || !strings.Contains(out, "3 of 6") {
		t.Fatalf("status = %q, %v", out, err)
	}
	// Without a limit (a self-hosted server), the count alone.
	out, _, _, err = gatewayCall(t, "", "", map[string]string{"GET /v1/gateway/status": `{"enabled":true,"activeGatewayTokens":3}`}, "status")
	if err != nil || strings.Contains(out, " of ") {
		t.Fatalf("status without a limit = %q, %v", out, err)
	}
}

func TestGatewayPolicyApprovers(t *testing.T) {
	policy := `{"policyId":"refunds","effect":"GATEWAY_EFFECT_ALLOW","enabled":true,"mcpTools":["refund:*"],"requireApproval":true,` +
		`"approvers":["a@x.com","b@x.com"],"approvalQuorum":"GATEWAY_APPROVAL_QUORUM_ALL","approvalTtlSeconds":5400}`
	answers := map[string]string{
		"PUT /v1/gateway/policies/refunds": `{"policy":` + policy + `}`,
		"GET /v1/gateway/policies":         `{"policies":[` + policy + `,{"policyId":"old","requireApproval":true},{"policyId":"plain"}]}`,
	}
	set := func(extra ...string) (string, []string, error) {
		args := append([]string{"policies", "set", "refunds", "--mcp-tools", "refund:*", "--require-approval"}, extra...)
		out, _, calls, err := gatewayCall(t, "", "", answers, args...)
		return out, calls, err
	}

	out, calls, err := set("--approvers", "a@x.com,b@x.com", "--approval-quorum", "all", "--approval-ttl", "90m")
	if err != nil || len(calls) != 1 {
		t.Fatalf("set = %v, %v", calls, err)
	}
	for _, want := range []string{`"approvers":["a@x.com","b@x.com"]`, `"approvalQuorum":"GATEWAY_APPROVAL_QUORUM_ALL"`, `"approvalTtlSeconds":5400`} {
		if !strings.Contains(calls[0], want) {
			t.Errorf("request %s lacks %s", calls[0], want)
		}
	}
	if !strings.Contains(out, "all of a@x.com,b@x.com within 1h30m0s") {
		t.Errorf("output %q does not say who is asked", out)
	}

	// Unset flags are left to the server, which picks the defaults.
	if _, calls, err = set("--approvers", "a@x.com"); err != nil || len(calls) != 1 ||
		strings.Contains(calls[0], "approvalQuorum") || strings.Contains(calls[0], "approvalTtlSeconds") {
		t.Errorf("defaults = %v, %v", calls, err)
	}
	for _, bad := range [][]string{{"--approval-quorum", "most"}, {"--approval-ttl", "-1h"}, {"--approval-ttl", "1500ms"}} {
		if _, calls, err = set(bad...); err == nil || len(calls) != 0 {
			t.Errorf("%v = %v, %v, want a local error", bad, calls, err)
		}
	}

	params.DryRun = true
	out, calls, err = set("--approvers", "a@x.com", "--approval-quorum", "any", "--approval-ttl", "24h")
	params.DryRun = false
	if !errors.Is(err, ErrDryRun) || len(calls) != 0 {
		t.Fatalf("dry run = %v, %v", calls, err)
	}
	for _, want := range []string{"a@x.com", "GATEWAY_APPROVAL_QUORUM_ANY_ONE", "86400"} {
		if !strings.Contains(out, want) {
			t.Errorf("dry run %q lacks %q", out, want)
		}
	}

	out, _, _, err = gatewayCall(t, "", "", answers, "policies", "list")
	if err != nil || !strings.Contains(out, "APPROVAL") || !strings.Contains(out, "required, no approvers") {
		t.Errorf("list = %q, %v", out, err)
	}
}

func TestGatewayUsageAllTime(t *testing.T) {
	var gotQuery string
	var calls int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		gotQuery = r.URL.RawQuery
		fmt.Fprint(w, `{"totalRequests":"7","allowedRequests":"6","deniedRequests":"1","totalTokens":"900","usdMicros":"12345","byActor":[{"actorId":"alice@example.com","authType":"otlp_claude_code","requestCount":"2","totalTokens":"400","usdMicros":"5000"}]}`)
	}))
	defer srv.Close()

	run := func(args ...string) (string, error) {
		resetPresentation(t)
		t.Setenv("JENNAH_API_KEY", "jennah_sk_l_test")
		saved := params.Endpoint
		params.Endpoint = srv.URL
		t.Cleanup(func() { params.Endpoint = saved })
		var err error
		out := captureStdout(t, func() {
			cmd := GatewayCmd()
			cmd.SetArgs(append([]string{"usage"}, args...))
			cmd.SetOut(io.Discard)
			cmd.SetErr(io.Discard)
			cmd.SilenceUsage, cmd.SilenceErrors = true, true
			err = cmd.Execute()
		})
		return out, err
	}

	out, err := run("--all")
	if err != nil {
		t.Fatalf("usage --all: %v", err)
	}
	if gotQuery != "allTime=true" {
		t.Fatalf("query = %q, want allTime=true", gotQuery)
	}
	if !strings.Contains(out, "7") || !strings.Contains(out, "$0.0123") {
		t.Errorf("output = %q", out)
	}

	before := calls
	for _, bad := range [][]string{{"--all", "--since", "7d"}, {"--all", "--until", "2026-12-01T00:00:00Z"}} {
		_, err := run(bad...)
		var ce *cliError
		if !errors.As(err, &ce) || ce.Reason() != ReasonConflictingFlags {
			t.Errorf("%v err = %v, want %s", bad, err, ReasonConflictingFlags)
		}
	}
	if calls != before {
		t.Fatal("conflicting --all request hit the server")
	}

	if _, err := run(); err != nil {
		t.Fatalf("default usage: %v", err)
	}
	if strings.Contains(gotQuery, "allTime") || !strings.Contains(gotQuery, "since=") {
		t.Errorf("default query = %q, want since= without allTime", gotQuery)
	}

	resetPresentation(t)
	pres.format = FormatJSON
	t.Setenv("JENNAH_API_KEY", "jennah_sk_l_test")
	saved := params.Endpoint
	params.Endpoint = srv.URL
	t.Cleanup(func() { params.Endpoint = saved })
	var jsonErr error
	jsonOut := captureStdout(t, func() {
		cmd := GatewayCmd()
		cmd.SetArgs([]string{"usage", "--all"})
		cmd.SetOut(io.Discard)
		cmd.SetErr(io.Discard)
		cmd.SilenceUsage, cmd.SilenceErrors = true, true
		jsonErr = cmd.Execute()
	})
	if jsonErr != nil {
		t.Fatalf("usage --all json: %v", jsonErr)
	}
	if !strings.Contains(jsonOut, `"byActor"`) || !strings.Contains(jsonOut, `"alice@example.com"`) {
		t.Errorf("json output missing byActor: %s", jsonOut)
	}
}

func TestGatewayUsageSeriesCLI(t *testing.T) {
	isolateConfigDir(t)
	var gotPath, gotQuery string
	var calls int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		gotPath = r.URL.Path
		gotQuery = r.URL.RawQuery
		writeProto(w, &gatewaypb.GetGatewayUsageSeriesResponse{
			Granularity: gatewaypb.GatewayUsageGranularity_GATEWAY_USAGE_GRANULARITY_DAILY,
			Buckets: []*gatewaypb.GatewayUsageBucket{
				{
					BucketStart:      timestamppb.New(time.Date(2026, 12, 24, 0, 0, 0, 0, time.UTC)),
					TotalRequests:    3,
					AllowedRequests:  2,
					DeniedRequests:   1,
					ErrorRequests:    0,
					UnpricedRequests: 1,
					InputTokens:      100,
					OutputTokens:     50,
					CachedTokens:     20,
					TotalTokens:      150,
					UsdMicros:        12500,
				},
			},
		})
	}))
	defer srv.Close()
	t.Setenv("JENNAH_API_KEY", "jennah_sk_l_test")
	restore := setEndpoint(t, srv.URL)
	defer restore()

	run := func(outFmt Format, args ...string) (string, error) {
		resetPresentation(t)
		pres.format = outFmt
		var err error
		out := captureStdout(t, func() {
			cmd := gatewayUsageCmd()
			cmd.SetArgs(args)
			err = cmd.Execute()
		})
		return out, err
	}

	out, err := run(FormatTable, "--daily")
	if err != nil {
		t.Fatalf("usage --daily: %v", err)
	}
	if gotPath != "/v1/gateway/usage/series" || !strings.Contains(gotQuery, "granularity=GATEWAY_USAGE_GRANULARITY_DAILY") || strings.Contains(gotQuery, "since=") {
		t.Fatalf("unexpected daily request: path=%q query=%q", gotPath, gotQuery)
	}
	if !strings.Contains(out, "DAY") || !strings.Contains(out, "2026-12-24") || !strings.Contains(out, "$0.0125") || !strings.Contains(out, "INPUT") || !strings.Contains(out, "UNPRICED") {
		t.Errorf("daily table output = %q", out)
	}

	monthOut, err := run(FormatTable, "--monthly", "--model", "gpt-4o", "--key-id", "k-1", "--since", "2026-01-01T00:00:00Z")
	if err != nil {
		t.Fatalf("usage --monthly: %v", err)
	}
	if !strings.Contains(gotQuery, "granularity=GATEWAY_USAGE_GRANULARITY_MONTHLY") ||
		!strings.Contains(gotQuery, "model=gpt-4o") || !strings.Contains(gotQuery, "keyId=k-1") || !strings.Contains(gotQuery, "since=") {
		t.Fatalf("unexpected monthly query = %q", gotQuery)
	}
	if !strings.Contains(monthOut, "MONTH") || !strings.Contains(monthOut, "INPUT") || !strings.Contains(monthOut, "UNPRICED") {
		t.Errorf("monthly output = %q", monthOut)
	}

	jsonOut, err := run(FormatJSON, "--daily")
	if err != nil {
		t.Fatalf("usage --daily json: %v", err)
	}
	if !strings.Contains(jsonOut, `"totalRequests": "3"`) && !strings.Contains(jsonOut, `"totalRequests": 3`) {
		t.Errorf("json output = %q", jsonOut)
	}

	before := calls
	for _, bad := range [][]string{
		{"--daily", "--monthly"},
		{"--daily", "--all"},
		{"--monthly", "--all"},
		{"--model", "gpt-4o"},
		{"--key-id", "k-1"},
	} {
		_, err := run(FormatTable, bad...)
		var ce *cliError
		if !errors.As(err, &ce) || ce.Reason() != ReasonConflictingFlags {
			t.Errorf("%v err = %v, want %s", bad, err, ReasonConflictingFlags)
		}
	}
	if calls != before {
		t.Fatal("conflicting series flags hit the server")
	}
}

func TestGatewayFreshFlag(t *testing.T) {
	var gotPath, gotQuery string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		gotQuery = r.URL.RawQuery
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{}`))
	}))
	defer srv.Close()
	t.Setenv("JENNAH_API_KEY", "jennah_sk_l_test")
	restore := setEndpoint(t, srv.URL)
	defer restore()

	execCmd := func(cmd *cobra.Command, args ...string) {
		t.Helper()
		resetPresentation(t)
		pres.format = FormatJSON
		cmd.SetArgs(args)
		var err error
		_ = captureStdout(t, func() { err = cmd.Execute() })
		if err != nil {
			t.Fatalf("%s %v failed: %v", cmd.Name(), args, err)
		}
	}

	execCmd(gatewayStatusCmd())
	if gotPath != "/v1/gateway/status" || strings.Contains(gotQuery, "bypassCache=") {
		t.Fatalf("status default = path:%q query:%q", gotPath, gotQuery)
	}
	execCmd(gatewayStatusCmd(), "--fresh")
	if gotPath != "/v1/gateway/status" || !strings.Contains(gotQuery, "bypassCache=true") {
		t.Fatalf("status --fresh = path:%q query:%q", gotPath, gotQuery)
	}

	execCmd(gatewayEventsCmd())
	if gotPath != "/v1/gateway/events" || strings.Contains(gotQuery, "bypassCache=") {
		t.Fatalf("events default = path:%q query:%q", gotPath, gotQuery)
	}
	execCmd(gatewayEventsCmd(), "--fresh")
	if gotPath != "/v1/gateway/events" || !strings.Contains(gotQuery, "bypassCache=true") {
		t.Fatalf("events --fresh = path:%q query:%q", gotPath, gotQuery)
	}

	execCmd(gatewayUsageCmd())
	if gotPath != "/v1/gateway/usage" || strings.Contains(gotQuery, "bypassCache=") {
		t.Fatalf("usage default = path:%q query:%q", gotPath, gotQuery)
	}
	execCmd(gatewayUsageCmd(), "--fresh")
	if gotPath != "/v1/gateway/usage" || !strings.Contains(gotQuery, "bypassCache=true") {
		t.Fatalf("usage --fresh = path:%q query:%q", gotPath, gotQuery)
	}

	execCmd(gatewayUsageCmd(), "--daily", "--fresh")
	if gotPath != "/v1/gateway/usage/series" || !strings.Contains(gotQuery, "bypassCache=true") {
		t.Fatalf("usage --daily --fresh = path:%q query:%q", gotPath, gotQuery)
	}
}

func TestGatewayStatusShowsOTLPHTTPEndpoint(t *testing.T) {
	answers := map[string]string{
		"GET /v1/gateway/status": `{"enabled":true,"otlpEnabled":true,"controlPlaneEndpoint":"https://gw.example.com","otlpHttpEndpoint":"https://jennah.example.com"}`,
	}
	out, _, _, err := gatewayCall(t, "", FormatTable, answers, "status")
	if err != nil {
		t.Fatalf("status: %v", err)
	}
	if !strings.Contains(out, "OTLP HTTP ENDPOINT") || !strings.Contains(out, "https://jennah.example.com") {
		t.Fatalf("status table output missing OTLP HTTP endpoint:\n%s", out)
	}
}

func TestGatewayUsageRangePresetsBareDatesAndByUser(t *testing.T) {
	now := time.Date(2026, 12, 29, 10, 0, 0, 0, time.UTC)

	// Bare UTC dates parse to midnight UTC.
	d, err := parseGatewayTimeFlag("--since", "2026-06-01", now)
	if err != nil || !d.Equal(time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)) {
		t.Fatalf("parseGatewayTimeFlag bare date = (%v, %v)", d, err)
	}
	if _, err := parseGatewayTimeFlag("--since", "2026-13-01", now); err == nil {
		t.Fatal("expected error for invalid bare date")
	}

	// Preset resolution matches Console definitions.
	mtdS, mtdU, mtdAll, err := resolveGatewayRangePreset("MTD", now)
	if err != nil || mtdAll || !mtdS.Equal(time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)) || !mtdU.IsZero() {
		t.Fatalf("mtd = (%v, %v, %v, %v)", mtdS, mtdU, mtdAll, err)
	}
	lmS, lmU, lmAll, err := resolveGatewayRangePreset("last-month", now)
	if err != nil || lmAll || !lmS.Equal(time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)) || !lmU.Equal(time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)) {
		t.Fatalf("last-month = (%v, %v, %v, %v)", lmS, lmU, lmAll, err)
	}
	l3S, l3U, l3All, err := resolveGatewayRangePreset("last-3m", now)
	if err != nil || l3All || !l3S.Equal(time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC)) || !l3U.IsZero() {
		t.Fatalf("last-3m = (%v, %v, %v, %v)", l3S, l3U, l3All, err)
	}
	if _, _, aAll, err := resolveGatewayRangePreset("all", now); err != nil || !aAll {
		t.Fatalf("all = (%v, %v)", aAll, err)
	}
	if _, _, _, err := resolveGatewayRangePreset("bogus", now); err == nil {
		t.Fatal("expected error for invalid --range preset")
	}

	// --month and --by-user render table without conflicting with default --since.
	answers := map[string]string{
		"GET /v1/gateway/usage": `{
			"totalRequests": 3,
			"earliestMonth": "2026-06",
			"byUser": [{
				"userKey": "user:u-1",
				"userId": "u-1",
				"displayName": "alice@example.com",
				"kind": "member",
				"requestCount": 3,
				"totalTokens": 1500,
				"usdMicros": 4200,
				"inputTokens": 1000,
				"outputTokens": 500,
				"cachedTokens": 100,
				"cacheWriteTokens": 50,
				"unpricedRequests": 1,
				"sources": [{"kind": "api_key", "keyId": "k-1"}, {"kind": "actor", "actorId": "alice@example.com", "authType": "otlp"}]
			}]
		}`,
		"GET /v1/gateway/usage/series": `{"buckets": []}`,
	}
	out, _, _, err := gatewayCall(t, "", FormatTable, answers, "usage", "--month", "2026-11", "--by-user")
	if err != nil {
		t.Fatalf("usage --month --by-user: %v", err)
	}
	for _, want := range []string{"USER", "KIND", "SOURCES", "CACHE_WRITE", "alice@example.com", "member"} {
		if !strings.Contains(out, want) {
			t.Fatalf("output missing %q:\n%s", want, out)
		}
	}

	// --range mtd --by-user does not conflict with default --since.
	if _, _, _, err := gatewayCall(t, "", FormatTable, answers, "usage", "--range", "mtd", "--by-user"); err != nil {
		t.Fatalf("usage --range mtd --by-user: %v", err)
	}

	// Conflicting flags are rejected locally.
	for _, args := range [][]string{
		{"usage", "--month", "2026-11", "--since", "7d"},
		{"usage", "--month", "2026-11", "--range", "mtd"},
		{"usage", "--range", "mtd", "--since", "7d"},
		{"usage", "--range", "mtd", "--until", "2026-12-20"},
		{"usage", "--range", "mtd", "--all"},
		{"usage", "--range", "mtd", "--daily"},
		{"usage", "--by-user", "--daily"},
		{"usage", "--monthly", "--user", "u-1", "--key-id", "k-1"},
		{"usage", "--monthly", "--user", "u-1", "--model", "gpt-4o"},
		{"usage", "--daily", "--actor-id", "alice@example.com", "--model", "gpt-4o"},
		{"usage", "--actor-id", "alice@example.com"},
	} {
		if _, _, _, err := gatewayCall(t, "", FormatTable, answers, args...); err == nil {
			t.Errorf("expected error for args %v", args)
		}
	}

	// --monthly --user forwards userId to series endpoint.
	if _, _, _, err := gatewayCall(t, "", FormatTable, answers, "usage", "--monthly", "--user", "u-1"); err != nil {
		t.Fatalf("usage --monthly --user: %v", err)
	}
}

func TestGatewayStatusQuotaPauseAndRedaction(t *testing.T) {
	// Metered enterprise at quota with storage paused and body redaction active.
	metered := map[string]string{
		"GET /v1/gateway/status": `{"enabled":true,"monthlyGatewayEventsUsed":"1000","monthlyGatewayEventsLimit":"1000","auditStoragePaused":true,"bodyRedactionActive":true}`,
	}
	out, _, _, err := gatewayCall(t, "", FormatTable, metered, "status")
	if err != nil {
		t.Fatalf("status metered: %v", err)
	}
	for _, want := range []string{"MONTHLY EVENTS", "1000 / 1000", "AUDIT STORAGE PAUSED", "yes", "BODY REDACTION"} {
		if !strings.Contains(out, want) {
			t.Errorf("metered status missing %q:\n%s", want, out)
		}
	}

	// Positive usage without a limit prints the count alone.
	usedOnly := map[string]string{
		"GET /v1/gateway/status": `{"enabled":true,"monthlyGatewayEventsUsed":"42","monthlyGatewayEventsLimit":"0","auditStoragePaused":false,"bodyRedactionActive":false}`,
	}
	out, _, _, err = gatewayCall(t, "", FormatTable, usedOnly, "status")
	if err != nil {
		t.Fatalf("status usedOnly: %v", err)
	}
	if !strings.Contains(out, "MONTHLY EVENTS") || !strings.Contains(out, "42") || strings.Contains(out, "42 /") {
		t.Errorf("usedOnly status unexpected:\n%s", out)
	}
	if strings.Contains(out, "AUDIT STORAGE PAUSED") {
		t.Errorf("unpaused status should omit AUDIT STORAGE PAUSED:\n%s", out)
	}

	// Unmetered (0 / 0) omits quota and pause columns while still showing body redaction.
	unmetered := map[string]string{
		"GET /v1/gateway/status": `{"enabled":true,"monthlyGatewayEventsUsed":"0","monthlyGatewayEventsLimit":"0","auditStoragePaused":false,"bodyRedactionActive":false}`,
	}
	out, _, _, err = gatewayCall(t, "", FormatTable, unmetered, "status")
	if err != nil {
		t.Fatalf("status unmetered: %v", err)
	}
	if strings.Contains(out, "MONTHLY EVENTS") || strings.Contains(out, "AUDIT STORAGE PAUSED") {
		t.Errorf("unmetered status should omit quota and pause rows:\n%s", out)
	}
	if !strings.Contains(out, "BODY REDACTION") || !strings.Contains(out, "no") {
		t.Errorf("unmetered status should still show BODY REDACTION:\n%s", out)
	}

	// Structured JSON preserves the full GetGatewayStatusResponse verbatim.
	jsonOut, _, _, err := gatewayCall(t, "", FormatJSON, metered, "status")
	if err != nil {
		t.Fatalf("status json: %v", err)
	}
	var doc map[string]any
	if err := json.Unmarshal([]byte(jsonOut), &doc); err != nil {
		t.Fatalf("status json unmarshal: %v (%s)", err, jsonOut)
	}
	if doc["auditStoragePaused"] != true || doc["bodyRedactionActive"] != true {
		t.Errorf("status json lost fields: %s", jsonOut)
	}
}

func TestGatewayUsageBreakdownsLabelsTopAndNDJSON(t *testing.T) {
	usageBody := `{
		"totalRequests": "12",
		"allowedRequests": "9",
		"deniedRequests": "2",
		"errorRequests": "1",
		"totalTokens": "3000",
		"inputTokens": "1800",
		"outputTokens": "1200",
		"cachedTokens": "450",
		"usdMicros": "250000",
		"unpricedRequests": "1",
		"byKey": [
			{"keyId": "k-prod", "requestCount": "6", "inputTokens": "900", "outputTokens": "600", "usdMicros": "150000", "hasUnpriced": false},
			{"keyId": "k-old", "requestCount": "4", "inputTokens": "600", "outputTokens": "400", "usdMicros": "75000", "hasUnpriced": true},
			{"keyId": "k-missing", "requestCount": "2", "inputTokens": "300", "outputTokens": "200", "usdMicros": "25000", "hasUnpriced": false}
		],
		"byModel": [
			{"model": "gpt-4o", "requestCount": "8", "inputTokens": "1200", "outputTokens": "800", "usdMicros": "200000", "hasUnpriced": false},
			{"model": "claude-sonnet-4", "requestCount": "4", "inputTokens": "600", "outputTokens": "400", "usdMicros": "50000", "hasUnpriced": true}
		],
		"byGateway": [{"gatewayTokenId": "tok-1", "requestCount": "12"}],
		"byActor": [{"actorId": "alice@example.com", "requestCount": "2"}],
		"byUser": [{"userKey": "user:u-1", "displayName": "alice@example.com", "requestCount": "2"}]
	}`
	keysBody := `{"keys":[
		{"keyId":"k-prod","label":"prod-bot"},
		{"keyId":"k-old","label":"legacy-bot","revokedAt":"2026-12-01T00:00:00Z"}
	]}`
	answers := map[string]string{
		"GET /v1/gateway/usage": usageBody,
		"GET /v1/apikeys":       keysBody,
	}

	// Table output: summary token splits + errors, TOP CALLERS above TOP MODELS, resolved labels + revoked suffix + fallback raw keyId.
	out, _, _, err := gatewayCall(t, "", FormatTable, answers, "usage")
	if err != nil {
		t.Fatalf("usage table: %v", err)
	}
	for _, want := range []string{
		"ERRORS", "INPUT TOKENS", "OUTPUT TOKENS", "CACHED TOKENS", "1800", "1200", "450",
		"TOP CALLERS", "CALLER", "prod-bot", "legacy-bot (revoked)", "k-missing",
		"TOP MODELS", "MODEL", "gpt-4o", "claude-sonnet-4",
		"REQUESTS", "ESTIMATED USD", "UNPRICED",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("usage table missing %q:\n%s", want, out)
		}
	}
	if strings.Index(out, "TOP CALLERS") >= strings.Index(out, "TOP MODELS") {
		t.Errorf("expected TOP CALLERS above TOP MODELS:\n%s", out)
	}

	// --top caps both breakdown tables in table mode; --top 0 shows all.
	capped, _, _, err := gatewayCall(t, "", FormatTable, answers, "usage", "--top", "1")
	if err != nil {
		t.Fatalf("usage --top 1: %v", err)
	}
	if !strings.Contains(capped, "prod-bot") || strings.Contains(capped, "legacy-bot") {
		t.Errorf("--top 1 did not cap TOP CALLERS:\n%s", capped)
	}
	if !strings.Contains(capped, "gpt-4o") || strings.Contains(capped, "claude-sonnet-4") {
		t.Errorf("--top 1 did not cap TOP MODELS:\n%s", capped)
	}
	allRows, _, _, err := gatewayCall(t, "", FormatTable, answers, "usage", "--top", "0")
	if err != nil {
		t.Fatalf("usage --top 0: %v", err)
	}
	if !strings.Contains(allRows, "k-missing") || !strings.Contains(allRows, "claude-sonnet-4") {
		t.Errorf("--top 0 should show all breakdown rows:\n%s", allRows)
	}

	// Negative --top fails locally.
	if _, _, calls, err := gatewayCall(t, "", FormatTable, answers, "usage", "--top", "-1"); err == nil || len(calls) != 0 {
		t.Fatalf("negative --top = calls:%v err:%v, want local error", calls, err)
	}

	// Missing permission on ListAPIKeys (403) falls back silently to raw keyId without failing.
	srv403 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/apikeys" {
			http.Error(w, `{"message":"permission denied"}`, http.StatusForbidden)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, usageBody)
	}))
	defer srv403.Close()
	out403, _, err := gatewayRun(t, srv403.URL, "", FormatTable, "usage")
	if err != nil {
		t.Fatalf("usage with 403 ListAPIKeys failed: %v", err)
	}
	for _, want := range []string{"k-prod", "k-old", "k-missing"} {
		if !strings.Contains(out403, want) {
			t.Errorf("403 fallback missing raw keyId %q:\n%s", want, out403)
		}
	}

	// -o ndjson emits deduplicated "usage", then all "keyUsage", then all "modelUsage" (ignoring --top).
	ndjsonOut, _, calls, err := gatewayCall(t, "", FormatNDJSON, answers, "usage", "--top", "1")
	if err != nil {
		t.Fatalf("usage ndjson: %v", err)
	}
	for _, c := range calls {
		if strings.Contains(c, "/v1/apikeys") {
			t.Errorf("ndjson should not call /v1/apikeys: %v", calls)
		}
	}
	lines := strings.Split(strings.TrimSpace(ndjsonOut), "\n")
	wantSections := []string{"usage", "keyUsage", "keyUsage", "keyUsage", "modelUsage", "modelUsage", "gatewayUsage", "actorUsage", "userUsage"}
	if len(lines) != len(wantSections) {
		t.Fatalf("ndjson got %d lines, want %d:\n%s", len(lines), len(wantSections), ndjsonOut)
	}
	for i, line := range lines {
		var rec struct {
			Section string         `json:"section"`
			Record  map[string]any `json:"record"`
		}
		if err := json.Unmarshal([]byte(line), &rec); err != nil {
			t.Fatalf("ndjson line %d invalid JSON: %v (%s)", i, err, line)
		}
		if rec.Section != wantSections[i] {
			t.Errorf("ndjson line %d section = %q, want %q", i, rec.Section, wantSections[i])
		}
		if i == 0 {
			for _, field := range []string{"byKey", "byModel", "byGateway", "byActor", "byUser"} {
				if _, has := rec.Record[field]; has {
					t.Errorf("ndjson usage record should omit %s: %s", field, line)
				}
			}
		}
	}

	// -o json returns GetGatewayUsageResponse verbatim without calling /v1/api-keys.
	jsonOut, _, calls, err := gatewayCall(t, "", FormatJSON, answers, "usage", "--top", "1")
	if err != nil {
		t.Fatalf("usage json: %v", err)
	}
	for _, c := range calls {
		if strings.Contains(c, "/v1/apikeys") {
			t.Errorf("json should not call /v1/apikeys: %v", calls)
		}
	}
	var full map[string]any
	if err := json.Unmarshal([]byte(jsonOut), &full); err != nil {
		t.Fatalf("json unmarshal: %v", err)
	}
	if byKey, _ := full["byKey"].([]any); len(byKey) != 3 {
		t.Errorf("json byKey len = %d, want 3 (untruncated)", len(byKey))
	}
	if byModel, _ := full["byModel"].([]any); len(byModel) != 2 {
		t.Errorf("json byModel len = %d, want 2 (untruncated)", len(byModel))
	}
}
