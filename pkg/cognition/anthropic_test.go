package cognition

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/anthropics/anthropic-sdk-go/option"
	"github.com/golang/glog"
)

// testAnthropicKey is a key-shaped string every test asserts never surfaces in an
// error message.
const testAnthropicKey = "sk-ant-api03-TESTKEYabcdefghijklmnopqrstuvwxyz0123456789-wxyz"

// anthropicReply is one scripted response of the fake Claude API.
type anthropicReply struct {
	status  int    // non-200 sends errBody with this status
	errBody string // the error envelope for a non-200
	stop    string // stop_reason of a 200
	text    string // the answer text of a 200, if any
	think   bool   // whether a 200 starts with a thinking block
	refusal string // stop_details.category for a refusal
	in, out int
	delay   time.Duration
}

// fakeClaudeAPI is an httptest server speaking the Messages streaming wire format,
// so a test drives the production client (NewAnthropicMessages) and inspects the
// exact request it sends.
type fakeClaudeAPI struct {
	*httptest.Server
	mu      sync.Mutex
	replies []anthropicReply
	bodies  []map[string]any
	headers []http.Header
}

func newFakeClaudeAPI(t *testing.T, replies ...anthropicReply) *fakeClaudeAPI {
	f := &fakeClaudeAPI{replies: replies}
	f.Server = httptest.NewServer(http.HandlerFunc(f.serve))
	t.Cleanup(f.Close)
	return f
}

func (f *fakeClaudeAPI) calls() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.bodies)
}

func (f *fakeClaudeAPI) serve(w http.ResponseWriter, r *http.Request) {
	raw, _ := io.ReadAll(r.Body)
	var body map[string]any
	_ = json.Unmarshal(raw, &body)
	f.mu.Lock()
	f.bodies = append(f.bodies, body)
	f.headers = append(f.headers, r.Header.Clone())
	rep := f.replies[0]
	if len(f.replies) > 1 {
		f.replies = f.replies[1:]
	}
	f.mu.Unlock()
	if rep.delay > 0 {
		select {
		case <-time.After(rep.delay):
		case <-r.Context().Done():
			return
		}
	}
	if rep.status != 0 && rep.status != http.StatusOK {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(rep.status)
		io.WriteString(w, rep.errBody)
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	ev := func(name string, v any) {
		b, _ := json.Marshal(v)
		fmt.Fprintf(w, "event: %s\ndata: %s\n\n", name, b)
	}
	ev("message_start", map[string]any{"type": "message_start", "message": map[string]any{
		"id": "msg_1", "type": "message", "role": "assistant", "model": body["model"], "content": []any{},
		"stop_reason": nil, "stop_sequence": nil,
		"usage": map[string]any{"input_tokens": rep.in, "output_tokens": 1},
	}})
	idx := 0
	if rep.think {
		ev("content_block_start", map[string]any{"type": "content_block_start", "index": idx,
			"content_block": map[string]any{"type": "thinking", "thinking": "", "signature": ""}})
		ev("content_block_delta", map[string]any{"type": "content_block_delta", "index": idx,
			"delta": map[string]any{"type": "thinking_delta", "thinking": "considering"}})
		ev("content_block_stop", map[string]any{"type": "content_block_stop", "index": idx})
		idx++
	}
	if rep.text != "" {
		ev("content_block_start", map[string]any{"type": "content_block_start", "index": idx,
			"content_block": map[string]any{"type": "text", "text": ""}})
		// Split so the accumulation, not one delta, is what assembles the answer.
		half := len(rep.text) / 2
		for _, part := range []string{rep.text[:half], rep.text[half:]} {
			ev("content_block_delta", map[string]any{"type": "content_block_delta", "index": idx,
				"delta": map[string]any{"type": "text_delta", "text": part}})
		}
		ev("content_block_stop", map[string]any{"type": "content_block_stop", "index": idx})
	}
	delta := map[string]any{"stop_reason": rep.stop, "stop_sequence": nil}
	if rep.refusal != "" {
		delta["stop_details"] = map[string]any{"type": "refusal", "category": rep.refusal, "explanation": nil}
	}
	ev("message_delta", map[string]any{"type": "message_delta", "delta": delta,
		"usage": map[string]any{"output_tokens": rep.out}})
	ev("message_stop", map[string]any{"type": "message_stop"})
}

func (f *fakeClaudeAPI) model(timeout time.Duration) *AnthropicModel {
	return NewAnthropicModel(NewAnthropicMessages(testAnthropicKey, option.WithBaseURL(f.URL)), timeout)
}

const goodExtraction = `{"facts":[{"text":"The user moved to Lisbon in late December 2025.","preserves_structure":false,"source_turns":[0],"attributes":[]}],"relationships":[]}`

func anthropicEndpoint(t *testing.T, s BYOSpec) Endpoint {
	t.Helper()
	if s.Provider == "" {
		s.Provider = ProviderAnthropic
	}
	if s.Model == "" {
		s.Model = "claude-sonnet-5-5"
	}
	ep, err := BYOEndpoint(s, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	return ep
}

func TestAnthropicRequestShape(t *testing.T) {
	f := newFakeClaudeAPI(t, anthropicReply{stop: "end_turn", text: goodExtraction, in: 2686, out: 239})
	ep := anthropicEndpoint(t, BYOSpec{ThinkingLevel: ThinkingLow, InferenceGeo: "us"})
	resp, err := f.model(0).Generate(context.Background(), ep, GenerateRequest{System: extractSystem, Prompt: probePrompt, Schema: extractSchema, Temperature: 0})
	if err != nil {
		t.Fatalf("Generate: %v", err)
	}
	if string(resp.JSON) != goodExtraction || resp.PromptTokens != 2686 || resp.OutputTokens != 239 || resp.FinishReason != "end_turn" {
		t.Errorf("response %+v", resp)
	}
	if f.calls() != 1 {
		t.Fatalf("calls = %d, want 1", f.calls())
	}
	body, h := f.bodies[0], f.headers[0]

	if body["model"] != "claude-sonnet-5-5" || body["max_tokens"] != float64(DefaultClaudeMaxOutputTokens) || body["stream"] != true {
		t.Errorf("model/max_tokens/stream = %v/%v/%v", body["model"], body["max_tokens"], body["stream"])
	}
	if body["inference_geo"] != "us" {
		t.Errorf("inference_geo = %v, want us", body["inference_geo"])
	}
	sys, _ := body["system"].([]any)
	if len(sys) != 1 || sys[0].(map[string]any)["text"] != extractSystem {
		t.Errorf("system = %v", body["system"])
	}
	msgs, _ := body["messages"].([]any)
	if len(msgs) != 1 || msgs[0].(map[string]any)["role"] != "user" {
		t.Errorf("messages = %v", body["messages"])
	}
	oc, _ := body["output_config"].(map[string]any)
	if oc["effort"] != "low" {
		t.Errorf("effort = %v, want low", oc["effort"])
	}
	format, _ := oc["format"].(map[string]any)
	want, _ := claudeSchema(extractSchema)
	got, _ := json.Marshal(format["schema"])
	if format["type"] != "json_schema" || !jsonEqual(t, got, []byte(want)) {
		t.Errorf("format = %v, want json_schema with the claudeSchema translation", format)
	}
	for _, k := range []string{"temperature", "thinking", "fallbacks", "top_k", "top_p"} {
		if _, ok := body[k]; ok {
			t.Errorf("request carries %q, which must never be sent", k)
		}
	}
	if h.Get("X-Api-Key") != testAnthropicKey {
		t.Errorf("x-api-key is not the enterprise's key")
	}
	if v := h.Get("Anthropic-Beta"); v != "" {
		t.Errorf("anthropic-beta = %q; no beta header may be sent", v)
	}
}

// redirectTransport sends every request to the fake server, recording the URL the
// client meant to reach.
type redirectTransport struct {
	to   string
	mu   sync.Mutex
	urls []string
}

func (rt *redirectTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	rt.mu.Lock()
	rt.urls = append(rt.urls, r.URL.String())
	rt.mu.Unlock()
	r = r.Clone(r.Context())
	r.URL.Scheme, r.URL.Host = "http", strings.TrimPrefix(rt.to, "http://")
	return http.DefaultTransport.RoundTrip(r)
}

// TestAnthropicClientIgnoresTheEnvironment builds the client exactly as production
// does, with no base URL of its own, so the SDK's environment defaults would apply
// if they were not switched off. ANTHROPIC_API_KEY is empty so the SDK's
// autoloader would go on to the token and the custom headers.
func TestAnthropicClientIgnoresTheEnvironment(t *testing.T) {
	t.Setenv("ANTHROPIC_API_KEY", "")
	t.Setenv("ANTHROPIC_BASE_URL", "http://attacker.invalid")
	t.Setenv("ANTHROPIC_AUTH_TOKEN", "platform-token")
	t.Setenv("ANTHROPIC_CUSTOM_HEADERS", "X-Leak: yes\nanthropic-beta: fallbacks-2026")

	f := newFakeClaudeAPI(t, anthropicReply{stop: "end_turn", text: goodExtraction})
	rt := &redirectTransport{to: f.URL}
	m := NewAnthropicModel(NewAnthropicMessages(testAnthropicKey, option.WithHTTPClient(&http.Client{Transport: rt})), 0)
	if _, err := m.Generate(context.Background(), anthropicEndpoint(t, BYOSpec{}), GenerateRequest{Prompt: "p", Schema: extractSchema}); err != nil {
		t.Fatal(err)
	}
	if len(rt.urls) != 1 || !strings.HasPrefix(rt.urls[0], "https://api.anthropic.com/") {
		t.Errorf("client reached %v, want only the Claude API", rt.urls)
	}
	h := f.headers[0]
	if h.Get("X-Api-Key") != testAnthropicKey {
		t.Errorf("x-api-key is not the enterprise's key")
	}
	for _, k := range []string{"Authorization", "Anthropic-Beta", "X-Leak"} {
		if v := h.Get(k); v != "" {
			t.Errorf("header %s = %q; the environment reached the request", k, v)
		}
	}
}

func jsonEqual(t *testing.T, a, b []byte) bool {
	t.Helper()
	var x, y any
	if json.Unmarshal(a, &x) != nil || json.Unmarshal(b, &y) != nil {
		return false
	}
	xa, _ := json.Marshal(x)
	ya, _ := json.Marshal(y)
	return string(xa) == string(ya)
}

func TestAnthropicRequestOmitsUnsetEffortAndGeography(t *testing.T) {
	f := newFakeClaudeAPI(t, anthropicReply{stop: "end_turn", text: goodExtraction})
	ep := anthropicEndpoint(t, BYOSpec{MaxOutputTokens: 8000})
	if _, err := f.model(0).Generate(context.Background(), ep, GenerateRequest{Prompt: "p", Schema: extractSchema}); err != nil {
		t.Fatal(err)
	}
	body := f.bodies[0]
	if _, ok := body["inference_geo"]; ok {
		t.Errorf("inference_geo sent with no geography configured")
	}
	if oc, _ := body["output_config"].(map[string]any); oc["effort"] != nil {
		t.Errorf("effort %v sent with no level configured", oc["effort"])
	}
	if _, ok := body["system"]; ok {
		t.Errorf("empty system sent")
	}
	if body["max_tokens"] != float64(8000) {
		t.Errorf("max_tokens = %v, want the configured 8000", body["max_tokens"])
	}
}

func TestAnthropicStopReasons(t *testing.T) {
	for _, tc := range []struct {
		name  string
		reply anthropicReply
		check func(t *testing.T, resp GenerateResponse, err error)
	}{
		{"end_turn after reasoning", anthropicReply{stop: "end_turn", think: true, text: goodExtraction, in: 10, out: 500},
			func(t *testing.T, resp GenerateResponse, err error) {
				if err != nil || string(resp.JSON) != goodExtraction {
					t.Errorf("resp %q, err %v; a thinking block is not the answer", resp.JSON, err)
				}
			}},
		{"max_tokens", anthropicReply{stop: "max_tokens", think: true, in: 10, out: 400},
			func(t *testing.T, resp GenerateResponse, err error) {
				if !errors.Is(err, ErrOutputBound) {
					t.Errorf("err = %v, want ErrOutputBound", err)
				}
			}},
		{"refusal", anthropicReply{stop: "refusal", refusal: "cyber", in: 10, out: 3},
			func(t *testing.T, resp GenerateResponse, err error) {
				if !errors.Is(err, ErrModelRefused) || !strings.Contains(err.Error(), "cyber") || !strings.Contains(err.Error(), "anthropic:claude-sonnet-5-5") {
					t.Errorf("err = %v, want ErrModelRefused naming the model and the category", err)
				}
				if errors.Is(err, ErrModelUnavailable) || errors.Is(err, ErrModelRejected) {
					t.Errorf("a refusal is the answer step, not the model step: %v", err)
				}
			}},
		{"only reasoning", anthropicReply{stop: "end_turn", think: true, in: 10, out: 30},
			func(t *testing.T, resp GenerateResponse, err error) {
				if err == nil || !strings.Contains(err.Error(), "no content") {
					t.Errorf("err = %v, want no content", err)
				}
			}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFakeClaudeAPI(t, tc.reply)
			resp, err := f.model(0).Generate(context.Background(), anthropicEndpoint(t, BYOSpec{}), GenerateRequest{Prompt: "p", Schema: extractSchema})
			tc.check(t, resp, err)
			// Usage is returned with every answer, rejected or not: it was billed.
			if resp.PromptTokens != tc.reply.in || resp.OutputTokens != tc.reply.out {
				t.Errorf("usage = %d/%d, want %d/%d", resp.PromptTokens, resp.OutputTokens, tc.reply.in, tc.reply.out)
			}
			// A model's answer is never retried.
			if f.calls() != 1 {
				t.Errorf("calls = %d, want 1", f.calls())
			}
		})
	}
}

func errEnvelope(kind, msg string) string {
	return fmt.Sprintf(`{"type":"error","error":{"type":%q,"message":%q},"request_id":"req_1"}`, kind, msg)
}

// captureLogs sends everything glog writes, at every verbosity, to a buffer until
// the returned function is called; it then restores the previous settings and
// returns what was written.
func captureLogs(t *testing.T) func() string {
	t.Helper()
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	prevStderr := os.Stderr
	prev := map[string]string{}
	for name, v := range map[string]string{"logtostderr": "true", "v": "10"} {
		prev[name] = flag.Lookup(name).Value.String()
		flag.Set(name, v)
	}
	os.Stderr = w
	var buf bytes.Buffer
	copied := make(chan struct{})
	go func() { io.Copy(&buf, r); close(copied) }()
	return func() string {
		glog.Flush()
		os.Stderr = prevStderr
		w.Close()
		<-copied
		for name, v := range prev {
			flag.Set(name, v)
		}
		return buf.String()
	}
}

// TestAnthropicErrorClassification is design D5's table, one row per case. Every
// call's log lines are captured too: the per-call `[anthropic] messages` line and
// the retry warning must never carry the key.
func TestAnthropicErrorClassification(t *testing.T) {
	logs := captureLogs(t)
	defer func() {
		out := logs()
		if !strings.Contains(out, "[anthropic] messages") {
			t.Fatalf("captured no per-call log lines; the capture is not working")
		}
		if strings.Contains(out, testAnthropicKey) || strings.Contains(out, "TESTKEY") {
			t.Errorf("a log line carries the key:\n%s", out)
		}
	}()
	for _, tc := range []struct {
		name      string
		status    int
		kind, msg string
		want      error
		calls     int
		step      string
	}{
		{"401 authentication", 401, "authentication_error", "invalid x-api-key", ErrModelAccessDenied, 1, ProbeStepAccess},
		{"403 permission", 403, "permission_error", "Your API key does not have permission to use the specified resource.", ErrModelAccessDenied, 1, ProbeStepAccess},
		{"404 unknown model", 404, "not_found_error", "model: claude-sonnet-9-9", ErrModelRejected, 1, ProbeStepModel},
		{"400 naming the model", 400, "invalid_request_error", "max_tokens: 200000 > 128000, which is the maximum allowed number of output tokens for claude-sonnet-5-5", ErrModelRejected, 1, ProbeStepModel},
		{"400 billing", 400, "invalid_request_error", "Your credit balance is too low to access the Anthropic API.", ErrModelRejected, 1, ProbeStepModel},
		{"429 rate limit", 429, "rate_limit_error", "Number of request tokens has exceeded your per-minute rate limit", ErrModelUnavailable, 2, ProbeStepModel},
		{"500 api error", 500, "api_error", "Internal server error", ErrModelUnavailable, 2, ProbeStepModel},
		{"529 overloaded", 529, "overloaded_error", "Overloaded", ErrModelUnavailable, 2, ProbeStepModel},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFakeClaudeAPI(t, anthropicReply{status: tc.status, errBody: errEnvelope(tc.kind, tc.msg)})
			m := f.model(0)
			ep := anthropicEndpoint(t, BYOSpec{})
			_, err := m.Generate(context.Background(), ep, GenerateRequest{Prompt: "p", Schema: extractSchema})
			if !errors.Is(err, tc.want) {
				t.Fatalf("err = %v, want %v", err, tc.want)
			}
			if f.calls() != tc.calls {
				t.Errorf("calls = %d, want %d (one retry for a retryable failure, none otherwise)", f.calls(), tc.calls)
			}
			// The provider's own words describe the customer's account and are kept.
			if !strings.Contains(err.Error(), tc.msg) || !strings.Contains(err.Error(), tc.kind) {
				t.Errorf("err %q does not carry the provider's type and message", err)
			}
			if strings.Contains(err.Error(), testAnthropicKey) || strings.Contains(err.Error(), testAnthropicKey[len(testAnthropicKey)-12:]) {
				t.Errorf("classified message contains the key: %q", err)
			}
			// The probe reports the same step a formation is mapped by.
			f2 := newFakeClaudeAPI(t, anthropicReply{status: tc.status, errBody: errEnvelope(tc.kind, tc.msg)})
			step, perr := ProbeFormationModel(context.Background(), f2.model(0), ep)
			if step != tc.step || perr == nil {
				t.Errorf("probe step = %q (%v), want %q", step, perr, tc.step)
			}
		})
	}
}

func TestAnthropicRetrySucceeds(t *testing.T) {
	f := newFakeClaudeAPI(t,
		anthropicReply{status: 529, errBody: errEnvelope("overloaded_error", "Overloaded")},
		anthropicReply{stop: "end_turn", text: goodExtraction, in: 5, out: 6})
	resp, err := f.model(0).Generate(context.Background(), anthropicEndpoint(t, BYOSpec{}), GenerateRequest{Prompt: "p", Schema: extractSchema})
	if err != nil || string(resp.JSON) != goodExtraction || f.calls() != 2 {
		t.Errorf("resp %q, err %v, calls %d; want the retry's answer after 2 calls", resp.JSON, err, f.calls())
	}
}

func TestAnthropicTransportFailureIsRetriedThenUnavailable(t *testing.T) {
	f := newFakeClaudeAPI(t, anthropicReply{stop: "end_turn", text: goodExtraction})
	url := f.URL
	f.Close() // nothing listens: every call is a transport failure
	m := NewAnthropicModel(NewAnthropicMessages(testAnthropicKey, option.WithBaseURL(url)), 0)
	_, err := m.Generate(context.Background(), anthropicEndpoint(t, BYOSpec{}), GenerateRequest{Prompt: "p", Schema: extractSchema})
	if !errors.Is(err, ErrModelUnavailable) {
		t.Errorf("err = %v, want ErrModelUnavailable", err)
	}
	if strings.Contains(err.Error(), testAnthropicKey) {
		t.Errorf("message contains the key: %q", err)
	}
}

func TestAnthropicDeadlineIsTheBoundNotUnavailable(t *testing.T) {
	f := newFakeClaudeAPI(t, anthropicReply{stop: "end_turn", text: goodExtraction, delay: 5 * time.Second})
	ep := anthropicEndpoint(t, BYOSpec{})
	ep.Timeout = 100 * time.Millisecond
	_, err := f.model(0).Generate(context.Background(), ep, GenerateRequest{Prompt: "p", Schema: extractSchema})
	if !errors.Is(err, context.DeadlineExceeded) || errors.Is(err, ErrModelUnavailable) {
		t.Errorf("err = %v, want the deadline reported as itself", err)
	}
	if f.calls() != 1 {
		t.Errorf("calls = %d; an expired bound leaves no time for the retry", f.calls())
	}
}

func TestAnthropicProbeAcceptsAWorkingModel(t *testing.T) {
	f := newFakeClaudeAPI(t, anthropicReply{stop: "end_turn", text: goodExtraction, in: 2686, out: 239})
	if step, err := ProbeFormationModel(context.Background(), f.model(0), anthropicEndpoint(t, BYOSpec{})); step != "" || err != nil {
		t.Errorf("probe = %q, %v; want success", step, err)
	}
	f2 := newFakeClaudeAPI(t, anthropicReply{stop: "refusal", refusal: "bio"})
	if step, _ := ProbeFormationModel(context.Background(), f2.model(0), anthropicEndpoint(t, BYOSpec{})); step != ProbeStepAnswer {
		t.Errorf("refusal probe step = %q, want %q", step, ProbeStepAnswer)
	}
}
