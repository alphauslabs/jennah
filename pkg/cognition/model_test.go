package cognition

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/golang/glog"
)

// vertexAgainst points a VertexModel at a test server, and returns the endpoint to
// call it with. It rewrites the transport rather than the URL so the code under
// test builds the URL exactly as it does in production, including the regional
// host, which is the part residency depends on.
func vertexAgainst(t *testing.T, h http.Handler) (*VertexModel, Endpoint, *[]string) {
	t.Helper()
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)

	var hosts []string
	m := &VertexModel{timeout: 5 * time.Second, hc: &http.Client{
		Transport: rewriteHost{to: strings.TrimPrefix(srv.URL, "http://"), seen: &hosts},
	}}
	ep, err := ParseEndpoint(tokyoEndpoint)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	return m, ep, &hosts
}

// rewriteHost sends the request to the test server while recording the host the
// caller actually addressed.
type rewriteHost struct {
	to   string
	seen *[]string
}

func (r rewriteHost) RoundTrip(req *http.Request) (*http.Response, error) {
	*r.seen = append(*r.seen, req.URL.Host)
	req.URL.Scheme = "http"
	req.URL.Host = r.to
	return http.DefaultTransport.RoundTrip(req)
}

const okBody = `{
  "candidates":[{"content":{"role":"model","parts":[{"text":"{\"facts\":[]}"}]},"finishReason":"STOP"}],
  "usageMetadata":{"promptTokenCount":11,"candidatesTokenCount":3}
}`

func TestVertexModelGenerate(t *testing.T) {
	var gotBody atomic.Value
	m, ep, hosts := vertexAgainst(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var b map[string]any
		_ = json.NewDecoder(r.Body).Decode(&b)
		gotBody.Store(b)
		w.Write([]byte(okBody))
	}))

	out, err := m.Generate(context.Background(), ep, GenerateRequest{
		System: "you are an extractor",
		Prompt: "user: I live in Tokyo",
		Schema: json.RawMessage(`{"type":"object"}`),
	})
	if err != nil {
		t.Fatalf("Generate: %v", err)
	}
	if string(out.JSON) != `{"facts":[]}` {
		t.Errorf("JSON = %s", out.JSON)
	}
	if out.PromptTokens != 11 || out.OutputTokens != 3 {
		t.Errorf("tokens = %d/%d, want 11/3", out.PromptTokens, out.OutputTokens)
	}

	// The call went to the endpoint's OWN regional host.
	if len(*hosts) != 1 || (*hosts)[0] != "asia-northeast1-aiplatform.googleapis.com" {
		t.Errorf("addressed hosts = %v, want the asia-northeast1 regional host once", *hosts)
	}

	// Structured output is requested, not hoped for.
	body, _ := gotBody.Load().(map[string]any)
	cfg, _ := body["generationConfig"].(map[string]any)
	if cfg["responseMimeType"] != "application/json" || cfg["responseSchema"] == nil {
		t.Errorf("generationConfig = %v, want a JSON response mime type and a schema", cfg)
	}
	if body["systemInstruction"] == nil {
		t.Error("system instruction not sent separately from the prompt")
	}
}

// A transient failure is retried EXACTLY once, and the retry's success is the
// caller's success.
func TestVertexModelRetriesOnceOnTransient(t *testing.T) {
	var calls atomic.Int32
	m, ep, _ := vertexAgainst(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if calls.Add(1) == 1 {
			w.WriteHeader(http.StatusServiceUnavailable)
			w.Write([]byte("upstream busy"))
			return
		}
		w.Write([]byte(okBody))
	}))

	if _, err := m.Generate(context.Background(), ep, GenerateRequest{Prompt: "x"}); err != nil {
		t.Fatalf("Generate: %v", err)
	}
	if got := calls.Load(); got != 2 {
		t.Errorf("attempts = %d, want 2 (one retry)", got)
	}
}

// Sustained failure stops after the one retry rather than spending the caller's
// latency on an outage a second attempt already failed to disprove.
func TestVertexModelStopsAfterOneRetry(t *testing.T) {
	var calls atomic.Int32
	m, ep, _ := vertexAgainst(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.WriteHeader(http.StatusInternalServerError)
	}))

	if _, err := m.Generate(context.Background(), ep, GenerateRequest{Prompt: "x"}); err == nil {
		t.Fatal("sustained 500 reported success")
	}
	if got := calls.Load(); got != 2 {
		t.Errorf("attempts = %d, want 2", got)
	}
}

// A 4xx is the model rejecting the request, which a second identical request
// cannot fix.
func TestVertexModelDoesNotRetryClientError(t *testing.T) {
	var calls atomic.Int32
	m, ep, _ := vertexAgainst(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.WriteHeader(http.StatusBadRequest)
		w.Write([]byte(`{"error":"bad schema"}`))
	}))

	_, err := m.Generate(context.Background(), ep, GenerateRequest{Prompt: "x"})
	if err == nil {
		t.Fatal("400 reported success")
	}
	if !strings.Contains(err.Error(), "bad schema") {
		t.Errorf("error does not carry the upstream body: %v", err)
	}
	if got := calls.Load(); got != 1 {
		t.Errorf("attempts = %d, want 1 (no retry on 4xx)", got)
	}
}

// A truncated answer is an ERROR, not a short result. A structured list cut off
// mid-generation can parse as a shorter valid list, which would silently drop
// candidates while reporting success.
func TestVertexModelRefusesTruncatedAnswer(t *testing.T) {
	m, ep, _ := vertexAgainst(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(`{"candidates":[{"content":{"parts":[{"text":"{\"facts\":[]"}]},"finishReason":"MAX_TOKENS"}]}`))
	}))
	if _, err := m.Generate(context.Background(), ep, GenerateRequest{Prompt: "x"}); err == nil ||
		!strings.Contains(err.Error(), "MAX_TOKENS") {
		t.Fatalf("truncated answer = %v, want an error naming MAX_TOKENS", err)
	}
}

// A blocked prompt is distinguishable from a formation that found nothing.
func TestVertexModelReportsBlockedPrompt(t *testing.T) {
	m, ep, _ := vertexAgainst(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(`{"promptFeedback":{"blockReason":"SAFETY"}}`))
	}))
	if _, err := m.Generate(context.Background(), ep, GenerateRequest{Prompt: "x"}); err == nil ||
		!strings.Contains(err.Error(), "SAFETY") {
		t.Fatalf("blocked prompt = %v, want an error naming the block reason", err)
	}
}

// A response this layer rejects was still billed, so every rejection returns the
// counts the body reported alongside its error, with no JSON. Only a body that does
// not decode returns zero counts: its usage is unreadable.
func TestParseGenerateBodyKeepsUsageOnRejection(t *testing.T) {
	const usage = `"usageMetadata":{"promptTokenCount":100,"candidatesTokenCount":7,"thoughtsTokenCount":30}`
	cases := []struct {
		name, body, errWord string
		in, out             int
	}{
		{"blocked", `{"promptFeedback":{"blockReason":"SAFETY"},` + usage + `}`, "SAFETY", 100, 37},
		{"no content", `{"candidates":[],` + usage + `}`, "no content", 100, 37},
		{"reasoning only", `{"candidates":[{"content":{"parts":[{"text":"hmm","thought":true}]},"finishReason":"STOP"}],` + usage + `}`, "only reasoning", 100, 37},
		{"max tokens", `{"candidates":[{"content":{"parts":[{"text":"{\"facts\":["}]},"finishReason":"MAX_TOKENS"}],` + usage + `}`, "MAX_TOKENS", 100, 37},
		{"undecodable", `{not json`, "decode", 0, 0},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got, err := parseGenerateBody([]byte(c.body))
			if err == nil || !strings.Contains(err.Error(), c.errWord) {
				t.Fatalf("err = %v, want one naming %q", err, c.errWord)
			}
			if got.PromptTokens != c.in || got.OutputTokens != c.out {
				t.Errorf("usage = in %d out %d, want in %d out %d", got.PromptTokens, got.OutputTokens, c.in, c.out)
			}
			if len(got.JSON) != 0 {
				t.Errorf("a rejected response carried JSON %q", got.JSON)
			}
		})
	}
}

// Generate passes the rejected response's usage through its return rather than
// dropping it to a zero value, so a formation that fails on its first call still
// has something to meter.
func TestVertexModelGenerateReturnsUsageWithRejection(t *testing.T) {
	m, ep, _ := vertexAgainst(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(`{"candidates":[{"content":{"parts":[{"text":"{"}]},"finishReason":"MAX_TOKENS"}],"usageMetadata":{"promptTokenCount":50,"candidatesTokenCount":4,"thoughtsTokenCount":900}}`))
	}))
	got, err := m.Generate(context.Background(), ep, GenerateRequest{Prompt: "x"})
	if err == nil {
		t.Fatal("a MAX_TOKENS response must still be an error")
	}
	if got.PromptTokens != 50 || got.OutputTokens != 904 {
		t.Fatalf("usage = in %d out %d, want in 50 out 904", got.PromptTokens, got.OutputTokens)
	}
}

// The bound is on the WHOLE call, retry included: a hung model must not hold a
// request slot open indefinitely.
func TestVertexModelTimeoutCoversTheRetry(t *testing.T) {
	hang := make(chan struct{})
	m, ep, _ := vertexAgainst(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-hang:
		case <-r.Context().Done():
		}
	}))
	// Released before the server's own cleanup (cleanups run last-registered
	// first), so a handler the client abandoned cannot hold Close open.
	t.Cleanup(func() { close(hang) })
	m.timeout = 150 * time.Millisecond

	start := time.Now()
	if _, err := m.Generate(context.Background(), ep, GenerateRequest{Prompt: "x"}); err == nil {
		t.Fatal("hung model reported success")
	}
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Errorf("took %v; the timeout should bound the call including its retry", elapsed)
	}
}

// hangingModel points a VertexModel at a server that never answers, for the
// bound tests below. The handler is released before the server's own cleanup
// (cleanups run last-registered first), so a handler the client abandoned cannot
// hold Close open.
func hangingModel(t *testing.T) (*VertexModel, Endpoint) {
	t.Helper()
	hang := make(chan struct{})
	m, ep, _ := vertexAgainst(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-hang:
		case <-r.Context().Done():
		}
	}))
	t.Cleanup(func() { close(hang) })
	return m, ep
}

// The ENDPOINT's bound wins over the client's, which is what makes the bound a
// per-region setting on one shared client. Both directions, because a helper
// that read the wrong one would still pass a test that only set one of them.
func TestEndpointBoundOverridesTheModels(t *testing.T) {
	m, ep := hangingModel(t)
	m.timeout = 5 * time.Second
	ep.Timeout = 150 * time.Millisecond

	start := time.Now()
	if _, err := m.Generate(context.Background(), ep, GenerateRequest{Prompt: "x"}); err == nil {
		t.Fatal("hung model reported success")
	}
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Errorf("took %v; the endpoint's 150ms bound should have ended the call, not the model's 5s", elapsed)
	}

	// And with no bound on the endpoint, the model's own applies.
	m2, ep2 := hangingModel(t)
	m2.timeout = 150 * time.Millisecond
	ep2.Timeout = 0
	start = time.Now()
	if _, err := m2.Generate(context.Background(), ep2, GenerateRequest{Prompt: "x"}); err == nil {
		t.Fatal("hung model reported success")
	}
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Errorf("took %v; an endpoint with no bound should fall back to the model's", elapsed)
	}
}

// A call abandoned at its bound reports a DEADLINE, typed, so the service layer
// maps it by asking rather than by matching the text of an error message.
func TestGenerateReportsADeadlineAsOne(t *testing.T) {
	m, ep := hangingModel(t)
	ep.Timeout = 150 * time.Millisecond

	_, err := m.Generate(context.Background(), ep, GenerateRequest{Prompt: "x"})
	if err == nil {
		t.Fatal("hung model reported success")
	}
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Generate on a hung endpoint = %v, which does not wrap context.DeadlineExceeded; "+
			"the service layer would have to string-match to report it as a timeout", err)
	}
}

// TestAbandonedCallIsLogged is the survivorship-bias guard, and the reason it
// asserts on the LOG rather than on the error.
//
// The 60s bound this change replaces sat inside the model's tail for two months
// without the latency record showing it, because the record was written after
// the response arrived and a call that never returned wrote nothing. An operator
// reading that record saw a comfortable distribution of exactly the calls that
// fit. So the requirement is that an abandoned call appears there, with the
// elapsed time, and only the emitted line can show that.
func TestAbandonedCallIsLogged(t *testing.T) {
	lines := captureStderr(t)

	m, ep := hangingModel(t)
	ep.Timeout = 150 * time.Millisecond
	if _, err := m.Generate(context.Background(), ep, GenerateRequest{Prompt: "x"}); err == nil {
		t.Fatal("hung model reported success")
	}
	glog.Flush()

	got := lines()
	if !strings.Contains(got, "abandoned after") {
		t.Fatalf("no abandoned-call line in the log; a call that exceeded its bound left the latency record showing nothing:\n%s", got)
	}
	// Named the way the completed-call line is, so the two read as one record.
	for _, want := range []string{"[vertex] generateContent", ep.Model, ep.Location} {
		if !strings.Contains(got, want) {
			t.Errorf("the abandoned-call line does not carry %q:\n%s", want, got)
		}
	}
	// And it carries the elapsed time, which is the whole point: "it timed out"
	// is already knowable from the bound, "it ran for this long" is not.
	if !strings.Contains(got, "abandoned after 1") { // 1xx ms
		t.Errorf("the abandoned-call line does not carry a plausible elapsed time:\n%s", got)
	}
}

// captureStderr points glog at a pipe for the duration of one test and returns
// what it wrote. glog resolves os.Stderr per write, so replacing it is enough;
// the flag is what stops the output going to a file in the temp directory
// instead.
func captureStderr(t *testing.T) func() string {
	t.Helper()
	if err := flag.Set("logtostderr", "true"); err != nil {
		t.Skipf("cannot redirect glog: %v", err)
	}
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatalf("pipe: %v", err)
	}
	orig := os.Stderr
	os.Stderr = w

	done := make(chan string, 1)
	go func() {
		var buf bytes.Buffer
		_, _ = io.Copy(&buf, r)
		done <- buf.String()
	}()

	var out string
	var once sync.Once
	read := func() string {
		once.Do(func() {
			os.Stderr = orig
			w.Close()
			out = <-done
			r.Close()
		})
		return out
	}
	t.Cleanup(func() { read() })
	return read
}

// The probe is bounded by the endpoint too, so an operator check against a
// region with its own bound behaves like a formation in that region.
func TestProbeUsesTheEndpointsBound(t *testing.T) {
	m, ep := hangingModel(t)
	m.timeout = 5 * time.Second
	ep.Timeout = 150 * time.Millisecond

	start := time.Now()
	if err := m.Probe(context.Background(), ep); err == nil {
		t.Fatal("hung probe reported success")
	}
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Errorf("probe took %v; the endpoint's 150ms bound should have ended it", elapsed)
	}
}

// A thinking model's reasoning is neither parsed as the answer nor left out of the
// cost. Both halves were real defects found against gemini-3.7-flash on the global
// endpoint: it returns thought tokens that dwarf the answer, and it may return a
// thought part alongside it.
func TestVertexModelHandlesThinkingOutput(t *testing.T) {
	m, ep, _ := vertexAgainst(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(`{
		  "candidates":[{"content":{"role":"model","parts":[
		    {"text":"the user is asking about...","thought":true},
		    {"text":"{\"facts\":[]}"}
		  ]},"finishReason":"STOP"}],
		  "usageMetadata":{"promptTokenCount":52,"candidatesTokenCount":5,"thoughtsTokenCount":172}
		}`))
	}))

	out, err := m.Generate(context.Background(), ep, GenerateRequest{Prompt: "x"})
	if err != nil {
		t.Fatalf("Generate: %v", err)
	}
	// The reasoning part is skipped, not parsed as the structured answer.
	if string(out.JSON) != `{"facts":[]}` {
		t.Errorf("JSON = %s, want the answer part only", out.JSON)
	}
	// And it is charged for: 5 answer tokens plus 172 of reasoning. Reporting 5
	// would understate this call by 35x.
	if out.OutputTokens != 177 {
		t.Errorf("OutputTokens = %d, want 177 (answer + reasoning)", out.OutputTokens)
	}
	if out.PromptTokens != 52 {
		t.Errorf("PromptTokens = %d, want 52", out.PromptTokens)
	}
}

// A response that is ALL reasoning and no answer is an error, not empty output:
// parsing "" as the structured result would report a formation that extracted
// nothing when the model in fact never answered.
func TestVertexModelRefusesReasoningOnlyAnswer(t *testing.T) {
	m, ep, _ := vertexAgainst(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(`{"candidates":[{"content":{"parts":[{"text":"thinking...","thought":true}]},"finishReason":"STOP"}]}`))
	}))
	if _, err := m.Generate(context.Background(), ep, GenerateRequest{Prompt: "x"}); err == nil ||
		!strings.Contains(err.Error(), "only reasoning") {
		t.Fatalf("reasoning-only response = %v, want an error naming it", err)
	}
}

// The preflight distinguishes the two cases generateContent's 403 conflates: a
// model that is not there, and everything else.
func TestVertexModelProbe(t *testing.T) {
	var gotPath string
	code := http.StatusOK
	m, ep, hosts := vertexAgainst(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		if code != http.StatusOK {
			w.WriteHeader(code)
			w.Write([]byte(`{"error":{"message":"Publisher Model is not found."}}`))
			return
		}
		w.Write([]byte(`{"name":"publishers/google/models/gemini-2.5-flash"}`))
	}))

	if err := m.Probe(context.Background(), ep); err != nil {
		t.Fatalf("Probe on a served model: %v", err)
	}
	// It fetches the publisher model rather than generating, so it costs no tokens.
	if want := "/v1/publishers/google/models/gemini-2.5-flash"; gotPath != want {
		t.Errorf("probed %q, want %q", gotPath, want)
	}
	if strings.Contains(gotPath, "generateContent") {
		t.Error("the probe generated content")
	}
	// And it goes to the endpoint's own host, like every other call.
	if len(*hosts) != 1 || (*hosts)[0] != "asia-northeast1-aiplatform.googleapis.com" {
		t.Errorf("probed hosts = %v, want the endpoint's own", *hosts)
	}

	// A 404 says the model is not there, naming it and where it was looked for.
	code = http.StatusNotFound
	err := m.Probe(context.Background(), ep)
	if err == nil || !strings.Contains(err.Error(), "not served") {
		t.Fatalf("Probe on a missing model = %v, want an error saying it is not served", err)
	}
	if !strings.Contains(err.Error(), "region asia-northeast1") {
		t.Errorf("the error does not say where it looked: %v", err)
	}

	// Anything else is reported as itself rather than as a missing model, so a
	// genuine permission problem is not mislabelled the way the 403 mislabels this.
	code = http.StatusForbidden
	err = m.Probe(context.Background(), ep)
	if err == nil || strings.Contains(err.Error(), "not served") {
		t.Fatalf("Probe on a 403 = %v, want it reported as a 403 rather than a missing model", err)
	}
}

// A global endpoint is described as such in a probe failure, since "not served at
// global" and "not served in region X" send an operator to different places.
func TestVertexModelProbeNamesTheGlobalEndpoint(t *testing.T) {
	m, _, _ := vertexAgainst(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNotFound)
	}))
	ep, err := ParseEndpoint("//aiplatform.googleapis.com/projects/p/locations/global/publishers/google/models/gemini-3.7-flash")
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if err := m.Probe(context.Background(), ep); err == nil || !strings.Contains(err.Error(), "the global endpoint") {
		t.Fatalf("Probe = %v, want an error naming the global endpoint", err)
	}
}

// TestParseGenerateBodyClassifiesTheOutputBound pins add-formation-output-bound's
// ordering: a MAX_TOKENS stop is ErrOutputBound whether the answer was partial or
// never started, and the second case (the thinking-model one, where the response
// carries no parts at all) must not surface as "no content".
func TestParseGenerateBodyClassifiesTheOutputBound(t *testing.T) {
	const usage = `"usageMetadata":{"promptTokenCount":25,"candidatesTokenCount":3,"thoughtsTokenCount":61}`
	for name, body := range map[string]string{
		"partial answer":  `{"candidates":[{"content":{"parts":[{"text":"{\"facts\":["}]},"finishReason":"MAX_TOKENS"}],` + usage + `}`,
		"reasoning only":  `{"candidates":[{"content":{"parts":[{"text":"hmm","thought":true}]},"finishReason":"MAX_TOKENS"}],` + usage + `}`,
		"no parts at all": `{"candidates":[{"content":{"role":"model"},"finishReason":"MAX_TOKENS"}],` + usage + `}`,
	} {
		t.Run(name, func(t *testing.T) {
			got, err := parseGenerateBody([]byte(body))
			if !errors.Is(err, ErrOutputBound) {
				t.Fatalf("err = %v, want ErrOutputBound", err)
			}
			if !strings.Contains(err.Error(), "MAX_TOKENS") {
				t.Errorf("err %q does not name MAX_TOKENS", err)
			}
			if got.PromptTokens != 25 || got.OutputTokens != 64 {
				t.Errorf("usage = in %d out %d, want in 25 out 64", got.PromptTokens, got.OutputTokens)
			}
		})
	}
	// Another non-STOP reason keeps its own classification.
	_, err := parseGenerateBody([]byte(`{"candidates":[{"content":{"parts":[{"text":"{}"}]},"finishReason":"RECITATION"}]}`))
	if err == nil || errors.Is(err, ErrOutputBound) {
		t.Errorf("RECITATION = %v, want a non-output-bound error", err)
	}
}

// TestVertexModelDoesNotRetryTheOutputBound: the same prompt at the same bound has
// no reason to finish the second time, and the caller's resend under the formation
// key is the layer that decides whether to try again.
func TestVertexModelDoesNotRetryTheOutputBound(t *testing.T) {
	var calls atomic.Int32
	m, ep, _ := vertexAgainst(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.Write([]byte(`{"candidates":[{"content":{"role":"model"},"finishReason":"MAX_TOKENS"}],"usageMetadata":{"promptTokenCount":9,"thoughtsTokenCount":64}}`))
	}))
	ep.MaxOutputTokens = 64
	got, err := m.Generate(context.Background(), ep, GenerateRequest{Prompt: "x"})
	if !errors.Is(err, ErrOutputBound) {
		t.Fatalf("err = %v, want ErrOutputBound", err)
	}
	if got.OutputTokens != 64 {
		t.Errorf("OutputTokens = %d, want the 64 the stopped call reported", got.OutputTokens)
	}
	if n := calls.Load(); n != 1 {
		t.Errorf("attempts = %d, want 1 (a call stopped at its output bound is not retried)", n)
	}
}

// TestCompletedCallLogsItsOutput pins the per-call record: every completed call's
// line carries its output tokens and finish reason beside its latency, so the
// output bound's distribution is readable per call and a call stopped at the bound
// is findable as finish=MAX_TOKENS.
func TestCompletedCallLogsItsOutput(t *testing.T) {
	lines := captureStderr(t)

	for _, body := range []string{
		`{"candidates":[{"content":{"parts":[{"text":"{}"}]},"finishReason":"STOP"}],"usageMetadata":{"candidatesTokenCount":3,"thoughtsTokenCount":40}}`,
		`{"candidates":[{"content":{"role":"model"},"finishReason":"MAX_TOKENS"}],"usageMetadata":{"thoughtsTokenCount":64}}`,
	} {
		m, ep, _ := vertexAgainst(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Write([]byte(body))
		}))
		_, _ = m.Generate(context.Background(), ep, GenerateRequest{Prompt: "x"})
	}
	glog.Flush()

	got := lines()
	for _, want := range []string{"out=43 finish=STOP", "out=64 finish=MAX_TOKENS"} {
		if !strings.Contains(got, want) {
			t.Errorf("the per-call record does not carry %q:\n%s", want, got)
		}
	}
}

// headerTransport stamps a header on every request, standing in for the
// impersonating transport a BYO Vertex model is built over.
type headerTransport struct {
	next http.RoundTripper
}

func (h headerTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	req = req.Clone(req.Context())
	req.Header.Set("Authorization", "Bearer enterprise-sa-token")
	return h.next.RoundTrip(req)
}

// TestVertexModelOverAnInjectedClient pins that a VertexModel built over a caller's
// HTTP client sends every call through that client, so the credentials on the wire
// are the enterprise service account's and not the serving identity's.
func TestVertexModelOverAnInjectedClient(t *testing.T) {
	var auth atomic.Value
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		auth.Store(r.Header.Get("Authorization"))
		w.Write([]byte(okBody))
	}))
	t.Cleanup(srv.Close)
	var hosts []string
	hc := &http.Client{Transport: headerTransport{next: rewriteHost{to: strings.TrimPrefix(srv.URL, "http://"), seen: &hosts}}}
	m := NewVertexModelWithClient(hc, 0)
	if m.timeout != DefaultModelTimeout {
		t.Errorf("timeout %v, want the default", m.timeout)
	}
	ep := Endpoint{Provider: ProviderVertex, Project: "acme-ml", Location: "us-central1", Model: "gemini-3.8-flash"}
	if _, err := m.Generate(context.Background(), ep, GenerateRequest{Prompt: "p", Schema: json.RawMessage(`{"type":"object"}`)}); err != nil {
		t.Fatalf("generate: %v", err)
	}
	if got := auth.Load(); got != "Bearer enterprise-sa-token" {
		t.Errorf("Authorization = %v, want the injected client's", got)
	}
	if len(hosts) != 1 || hosts[0] != "us-central1-aiplatform.googleapis.com" {
		t.Errorf("hosts %v", hosts)
	}
}

// TestVertexModelClassifiesFailures: the failure classes a BYO Vertex model's
// formation is reported by (design D8). 403 is the identity refused and not
// retried, 404 the model, and 429 twice the provider unavailable.
func TestVertexModelClassifiesFailures(t *testing.T) {
	for _, c := range []struct {
		code  int
		want  error
		calls int32
	}{
		{http.StatusForbidden, ErrModelAccessDenied, 1},
		{http.StatusNotFound, ErrModelRejected, 1},
		{http.StatusTooManyRequests, ErrModelUnavailable, 2},
		{http.StatusServiceUnavailable, ErrModelUnavailable, 2},
	} {
		var calls atomic.Int32
		m, ep, _ := vertexAgainst(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			calls.Add(1)
			http.Error(w, `{"error":{"message":"from the customer's project"}}`, c.code)
		}))
		_, err := m.Generate(context.Background(), ep, GenerateRequest{Prompt: "p", Schema: json.RawMessage(`{"type":"object"}`)})
		if !errors.Is(err, c.want) {
			t.Errorf("%d: err = %v, want %v", c.code, err, c.want)
		}
		if calls.Load() != c.calls {
			t.Errorf("%d: calls = %d, want %d", c.code, calls.Load(), c.calls)
		}
	}
}
