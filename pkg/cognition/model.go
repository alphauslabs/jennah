package cognition

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/golang/glog"
	"golang.org/x/oauth2/google"
)

// DefaultModelTimeout bounds ONE generative call, retry included, for a region
// that configures no bound of its own.
//
// SIZED FROM THE MODEL'S MEASURED TAIL, not from a theory about hung
// connections. A unary generateContent call gives no signal until the body
// arrives, so a stalled server and a slow model look identical from here: there
// is nothing to detect a hang WITH, and "hung detection" therefore cannot be
// what sets the number. The only lever is the overall bound, and a bound that
// sits inside the model's own latency distribution drops legitimate
// conversations while looking like it is catching stalls.
//
// The measurement it is set from (gemini-3.7-flash at global, the 2026-09-09 to
// 2026-09-12 ingest): 8,505 completed calls, p50 4.5s, p99 11.6s, p99.9 20.8s,
// max 52.8s, and exactly one call that exceeded the previous 60s bound. 120s
// clears the observed maximum with roughly 2x headroom, which is where a bound
// belongs when its job is to end a stall rather than to police a slow answer.
//
// A region whose model is slower (a thinking model) sets its own through
// RegionConfig.GenerativeTimeout, which rides on the Endpoint; see
// Endpoint.Timeout.
const DefaultModelTimeout = 120 * time.Second

// MaxGenerativeTimeout is the largest bound a region may configure. A value
// above it refuses startup (app.Config.ValidateGenerativeEndpoints).
//
// DERIVED FROM THE REQUEST CEILING, arithmetically: a formation makes
// callsPerFormation generative calls, each bounded independently (there is no
// shared budget; see the memory-cognition spec on why), plus retrieval, the
// commit and transport. Two calls at 890s is 1780s, plus the 20s allowance below
// is 1800s, which is what the load balancer in front of this process allows a
// request (`jennah-bes` and `jennah-grpc-bes` both carry `timeoutSec: 1800`).
//
// RAISED 2026-09-24 from 140s, together with the balancer's timeout from 300s,
// so that a region may configure a bound well clear of any model's answer rather
// than one squeezed against the old ceiling.
//
// WHAT PROMPTED IT IS NOT WHAT IT FIXES, and the distinction is the point. When
// gemini-3.8-flash replaced gemini-3.7-flash as the formation model, a
// 15-question LongMemEval ingest lost one question outright: a call was abandoned
// at exactly 120.000s, and under --form a timed-out call drops the whole
// question. That reads like a tail the old bound could not hold. It was not.
// Re-forming the SAME question at 5m completed 81 calls with a max of 33.8s, p99
// 23.8s and p50 4.9s: nothing within 4x of the bound it had supposedly exceeded.
//
// So that failure was a STALLED CONNECTION, not a slow answer, which is exactly
// the case DefaultModelTimeout's comment says a unary generateContent cannot
// distinguish. A larger bound does not prevent a stall; it only makes one cost
// more wall clock before it surfaces. The protection against a stall is a retry
// under the same formation key, which the platform supports and callers should
// use. Do not read this constant as evidence that any model needs minutes, and
// do not size a future bound from the incident that prompted this one.
//
// A bound above that would let the balancer return 504 for a formation the
// server goes on to complete and commit. The formation key makes that
// recoverable, but a deployment should not be configurable into a state where
// the recovery path is the ordinary one.
//
// It is a constant rather than a reading of the load balancer's config because
// the binary cannot see that config and must not depend on the cloud API to
// start. An operator who raises `timeoutSec` raises requestCeiling here, and
// TestGenerativeCeilingArithmetic holds the sum honest.
const MaxGenerativeTimeout = 890 * time.Second

// DefaultMaxOutputTokens bounds the OUTPUT of one generative call, reasoning
// included, for a region that configures no bound of its own
// (add-formation-output-bound). There is no unbounded setting: without one, a call's
// output is limited only by its time bound.
//
// IT IS A BACKSTOP, NOT A COST CONTROL, and it sits at the ceiling on purpose.
// Measured 2026-09-28 (the change's measurement-output-bound.md): on
// gemini-3.8-flash at "high", legitimate large formations finished with 26,207 to
// 44,143 output tokens PER CALL, and at the model's default level one legitimate
// reconcile call still reached 20,972. The formation that prompted this change spent
// 25,452 across BOTH its calls. So any bound loose enough for the legitimate calls
// would not have stopped it, and the rule the default is held to (at least 2x the
// largest call that finished) puts it above what the model accepts. What controls
// this cost is the region's thinking level (3-8x on the same session), not this
// number.
//
// Lower it only against a new measurement at the region's model and level, and
// quote the measurement here.
const DefaultMaxOutputTokens = MaxGenerativeOutputTokens

// MaxGenerativeOutputTokens is the largest output bound a region may configure. A
// value above it refuses startup, because the model rejects it on every call.
//
// VERIFIED 2026-09-28 against gemini-3.8-flash at global on Vertex AI: 65,536 is
// accepted, and 65,537 is refused with "the supported range is from 1 (inclusive)
// to 65537 (exclusive)". The same probe confirmed the bound COUNTS REASONING: at
// 64 on "high", the call stopped with MAX_TOKENS after 61 thought tokens and
// returned no content parts at all. A region running a model with a lower limit
// configures within it.
const MaxGenerativeOutputTokens = 65536

// The terms of that derivation, kept as named constants so the arithmetic is
// pinned by a test rather than remembered from a comment.
const (
	// requestCeiling is the load-balancer backend timeout the whole formation
	// request has to fit inside. Set by TIMEOUT_SEC in lb-mig.sh, which
	// reconciles it onto both jennah-bes and jennah-grpc-bes on every run.
	requestCeiling = 1800 * time.Second
	// callsPerFormation is what a formation spends on the model: extract, then
	// reconcile.
	callsPerFormation = 2
	// formationOverheadAllowance covers everything that is not a model call: the
	// recall queries per candidate, the single commit, and transport. Observed
	// formation overhead at p50 is 3 to 5s, so this is generous, and a formation
	// spending more than it outside the model has a problem this does not hide.
	formationOverheadAllowance = 20 * time.Second
)

// Scope for the Vertex AI call. Cloud-platform is what aiplatform.googleapis.com
// accepts; there is no narrower published scope for generateContent.
const vertexScope = "https://www.googleapis.com/auth/cloud-platform"

// GenerateRequest is one structured-output generation.
//
// There is no free-text mode, and that is not a convenience choice. Both formation
// stages must return a value the platform can validate field by field; parsing
// free text would reintroduce exactly the parser-evasion surface graph memory
// avoided by generating GQL rather than rewriting it. Schema is where the
// untrusted-input requirement is enforced structurally: whatever it does not
// describe, the model cannot emit.
type GenerateRequest struct {
	// System is the instruction block, kept separate from the caller's content so
	// the two are distinguishable to the model rather than concatenated into one
	// prompt whose halves it has to tell apart by tone.
	System string
	// Prompt is the rendered user content: submitted turns, or candidates with
	// their recalled neighbours.
	Prompt string
	// Schema is the JSON Schema (OpenAPI subset) the response must satisfy.
	Schema json.RawMessage
	// Temperature defaults to 0. Formation wants the most probable reading of a
	// conversation, not a creative one.
	Temperature float64
}

// GenerateResponse is what one generation returned.
type GenerateResponse struct {
	// JSON is the model's structured output, still unvalidated. It has satisfied
	// the schema's SHAPE and nothing more: every value in it is caller-influenced
	// and is validated against the substrate's own rules before becoming a write.
	JSON json.RawMessage
	// Token counts, for metering and for the receipt. Reported by the model rather
	// than estimated.
	//
	// OutputTokens INCLUDES the model's own reasoning tokens, which are billed and
	// are not in the answer. On a thinking model they are usually most of the
	// output, so counting only the answer would report a cost bearing no relation
	// to the one incurred.
	PromptTokens int
	OutputTokens int
	// FinishReason is why the model stopped ("STOP", "MAX_TOKENS", ...), empty when
	// the body carried no candidate. Kept for the per-call record, where a call that
	// stopped at its output bound has to be told apart from one that finished.
	FinishReason string
}

// Model is the generative-inference seam. An interface rather than a concrete
// client so formation is testable without an outbound call, and so the count of
// round-trips per formation is observable to a test (the batching guarantee is a
// property of this call count).
type Model interface {
	// Generate runs one structured-output generation against ep. The endpoint is a
	// per-call argument, not client state: a process serves workspaces in several
	// regions and each formation must reach its OWN region's model.
	//
	// ON ERROR THE RESPONSE MAY STILL CARRY USAGE. A response the model returned
	// and this layer rejected (blocked, no content, only reasoning, a finishReason
	// other than STOP) was billed, so its PromptTokens / OutputTokens are returned
	// alongside the error, with JSON empty. A failure with no response body (a
	// transport error, a non-200) returns zero counts. Callers that meter tokens
	// read the counts BEFORE checking the error.
	Generate(ctx context.Context, ep Endpoint, req GenerateRequest) (GenerateResponse, error)
}

// VertexModel calls Vertex AI's generateContent directly over HTTPS.
//
// DIRECT, and that is the difference from every other model call the platform
// makes. Embeddings reach Vertex through Spanner's ML.PREDICT inline in SQL and the
// process never makes an embedding API call itself, so this is a new class of
// outbound dependency for the data plane, with its own timeout, quota, and failure
// mode, rather than an extension of an existing one.
type VertexModel struct {
	hc      *http.Client
	timeout time.Duration
}

var _ Model = (*VertexModel)(nil)

// NewVertexModel builds a Vertex client using application default credentials.
// timeout <= 0 uses DefaultModelTimeout.
func NewVertexModel(ctx context.Context, timeout time.Duration) (*VertexModel, error) {
	hc, err := google.DefaultClient(ctx, vertexScope)
	if err != nil {
		return nil, fmt.Errorf("cognition: generative credentials: %w", err)
	}
	return NewVertexModelWithClient(hc, timeout), nil
}

// NewVertexModelWithClient builds a Vertex client over an HTTP client that already
// carries its credentials. timeout <= 0 uses DefaultModelTimeout.
//
// It is how an enterprise's own (BYO) Vertex model is reached: hc impersonates that
// enterprise's dedicated service account (design D5), so the calls it makes can
// only ever reach a project that granted that account access, never one that
// granted the platform's serving identity.
func NewVertexModelWithClient(hc *http.Client, timeout time.Duration) *VertexModel {
	if timeout <= 0 {
		timeout = DefaultModelTimeout
	}
	return &VertexModel{hc: hc, timeout: timeout}
}

// boundFor is the bound ONE call to ep is held to: the endpoint's own when it
// has one, and this model's otherwise.
//
// The endpoint wins because the bound is a property of the model it names, and
// the model is a per-region choice. One VertexModel serves every region (there
// is one set of credentials, and building a client per region would duplicate
// an HTTP client for a single integer), so the per-region bound has to arrive
// with the per-region endpoint rather than with the client.
func (m *VertexModel) boundFor(ep Endpoint) time.Duration {
	if ep.Timeout > 0 {
		return ep.Timeout
	}
	return m.timeout
}

// Prober is a Model that can cheaply confirm its endpoint is callable, without
// generating anything.
//
// An optional interface rather than part of Model, because a formation never
// probes: it is a deliberate operator check, and putting it on the interface every
// formation depends on would invite a probe onto the request path, where it would
// be a second round trip confirming what the call itself is about to report.
type Prober interface {
	Probe(ctx context.Context, ep Endpoint) error
}

// Probe reports whether ep names a model this deployment can actually call, by
// fetching the publisher model rather than generating against it.
//
// IT EXISTS BECAUSE THE FAILURE IT CATCHES LIES ABOUT ITSELF. A model id that is
// not served where the endpoint points comes back from generateContent as
// `403 Permission 'aiplatform.endpoints.predict' denied ... (or it may not exist)`,
// which reads as an IAM fault and sends an operator to the IAM console. Observed
// on Vertex AI 2026-08-25: `gemini-3.7-flash` against asia-northeast1 returned
// exactly that, and the model simply is not served there.
//
// It also arrives late. In a formation the generative call is the first expensive
// thing but not the first thing, so that misleading 403 is paid for after a
// workspace has been created and after everything leading up to the call.
//
// The probe answers the same question in one cheap GET, and it distinguishes the
// two cases the 403 conflates: 404 means the model is not there, and anything else
// is reported as itself.
//
// NOT CALLED AT STARTUP OR PER REQUEST. Per request it would double the round
// trips to learn what the call is about to say anyway; at startup it would fail a
// deploy on a transient Vertex blip, which is a worse outcome than a formation
// refusing. It belongs to the checks an operator runs deliberately.
func (m *VertexModel) Probe(ctx context.Context, ep Endpoint) error {
	ctx, cancel := context.WithTimeout(ctx, m.boundFor(ep))
	defer cancel()

	url := fmt.Sprintf("https://%s/v1/publishers/google/models/%s", ep.Host(), ep.Model)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return fmt.Errorf("cognition: build probe request: %w", err)
	}
	resp, err := m.hc.Do(req)
	if err != nil {
		return fmt.Errorf("cognition: probe %q: %w", ep.Model, err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 8<<10))

	switch {
	case resp.StatusCode == http.StatusOK:
		return nil
	case resp.StatusCode == http.StatusNotFound:
		return fmt.Errorf("cognition: model %q is not served at %s; the configured endpoint names a model that does not exist there",
			ep.Model, ep.locationWord())
	default:
		return fmt.Errorf("cognition: probe of %q at %s returned %d: %s",
			ep.Model, ep.locationWord(), resp.StatusCode, truncateForError(body))
	}
}

// Generate performs the call with ONE retry.
//
// One, not a budget. A generative call is the expensive half of a formation and
// the caller is synchronously waiting, so retrying past the first failure spends
// the caller's latency on an outage that a second attempt has already failed to
// disprove. The retry covers the transient case a single attempt would lose to (a
// dropped connection, a 429, a 5xx) and nothing else: a 4xx is a request the
// model will reject identically next time.
func (m *VertexModel) Generate(ctx context.Context, ep Endpoint, req GenerateRequest) (GenerateResponse, error) {
	ctx, cancel := context.WithTimeout(ctx, m.boundFor(ep))
	defer cancel()

	body, err := marshalGenerateBody(ep, req)
	if err != nil {
		return GenerateResponse{}, err
	}

	// The LAST attempt's response is returned with its error, because it is the
	// one whose reported usage matters: the rejected-200 cases that carry usage are
	// never retried, and a retried failure has no body to report.
	var last GenerateResponse
	var lastErr error
	for attempt := 0; attempt < 2; attempt++ {
		resp, retryable, err := m.once(ctx, ep, body)
		if err == nil {
			return resp, nil
		}
		last, lastErr = resp, err
		if !retryable || ctx.Err() != nil {
			break
		}
		glog.Warningf("cognition: generative call to %s failed (%v); retrying once", ep.Host(), err)
	}
	// Throttled or failing on the call and its retry: the provider is unavailable.
	if lastRetryable(lastErr) {
		return last, fmt.Errorf("%w: %v", ErrModelUnavailable, lastErr)
	}
	return last, lastErr
}

// once performs a single attempt, reporting whether the failure is worth retrying.
func (m *VertexModel) once(ctx context.Context, ep Endpoint, body []byte) (GenerateResponse, bool, error) {
	start := time.Now()
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, ep.GenerateURL(), bytes.NewReader(body))
	if err != nil {
		return GenerateResponse{}, false, fmt.Errorf("cognition: build generative request: %w", err)
	}
	httpReq.Header.Set("Content-Type", "application/json")

	httpResp, err := m.hc.Do(httpReq)
	if err != nil {
		// A transport failure is the case the single retry exists for.
		//
		// LOGGED WITH ITS ELAPSED TIME, on the same terms a completed call is
		// logged, and that is the point of this branch rather than an afterthought
		// to it. Recording latency only where a response arrives makes the
		// distribution an operator reads exclude exactly the calls that ran out of
		// time, so a bound sitting inside the model's tail can never be SEEN to be
		// too low from the record that exists to show it. The wrapped error still
		// carries context.DeadlineExceeded for the caller (see Generate).
		abandoned(ep, start, err)
		// Except a credential the transport could not mint (a BYO model's
		// impersonation refused): that is the access step failing, and a second
		// attempt would be refused identically.
		return GenerateResponse{}, !errors.Is(err, ErrModelAccessDenied), fmt.Errorf("cognition: generative call: %w", err)
	}
	defer httpResp.Body.Close()

	raw, err := io.ReadAll(io.LimitReader(httpResp.Body, maxModelResponseBytes))
	if err != nil {
		// A body that stops arriving mid-read is the same kind of event as one that
		// never starts, including when the bound is what stopped it.
		abandoned(ep, start, err)
		return GenerateResponse{}, true, fmt.Errorf("cognition: read generative response: %w", err)
	}
	elapsed := time.Since(start)

	if httpResp.StatusCode != http.StatusOK {
		glog.Infof("[vertex] generateContent %s (%s): latency=%v status=%d", ep.Model, ep.Location, elapsed, httpResp.StatusCode)
		retryable := httpResp.StatusCode == http.StatusTooManyRequests || httpResp.StatusCode >= 500
		err := fmt.Errorf("cognition: generative call returned %d: %s", httpResp.StatusCode, truncateForError(raw))
		// Classified for an enterprise's own model (add-byo-formation-model, design
		// D8), whose failures name the step: 401/403 is the identity being refused,
		// 400/404 the model or its settings. The platform's own formations map these
		// exactly as before, since nothing on that path reads the classes.
		switch {
		case httpResp.StatusCode == http.StatusUnauthorized || httpResp.StatusCode == http.StatusForbidden:
			err = fmt.Errorf("%w: model %s in %s: %v", ErrModelAccessDenied, ep.Model, ep.Location, err)
		case httpResp.StatusCode == http.StatusNotFound || httpResp.StatusCode == http.StatusBadRequest:
			err = fmt.Errorf("%w: model %s in %s: %v", ErrModelRejected, ep.Model, ep.Location, err)
		case retryable:
			err = retryableErr{err}
		}
		return GenerateResponse{}, retryable, err
	}
	out, err := parseGenerateBody(raw)
	// ONE LINE PER CALL, latency and output together (add-formation-output-bound):
	// the output bound's default is sized from this distribution per call, which the
	// per-formation token row cannot give, and `finish=MAX_TOKENS` is how a call
	// that hit the bound is found.
	glog.Infof("[vertex] generateContent %s (%s): latency=%v status=%d out=%d finish=%s",
		ep.Model, ep.Location, elapsed, httpResp.StatusCode, out.OutputTokens, out.FinishReason)
	// A malformed success body is not retried: the model answered, and a second
	// identical prompt has no reason to answer differently.
	return out, false, err
}

// abandoned records a call that produced no response, with the elapsed time at
// which it was given up on.
//
// At WARNING rather than INFO because it is findable that way and because it is
// the line that says a bound may be wrong; the completed-call line stays at INFO
// so the two together are one distribution rather than two.
func abandoned(ep Endpoint, start time.Time, err error) {
	glog.Warningf("[vertex] generateContent %s (%s): abandoned after %v: %v", ep.Model, ep.Location, time.Since(start), err)
}

// maxModelResponseBytes bounds what is read from the model, so a runaway response
// cannot exhaust the process. Generously above any schema-constrained answer.
const maxModelResponseBytes = 8 << 20

// generateContent request/response shapes. Hand-written rather than pulled from a
// generated client: this is one method with a handful of fields, and vendoring a
// full AI SDK to reach it would add a large dependency surface to the data plane
// for no expressiveness the platform uses.
type (
	genContent struct {
		Role  string    `json:"role,omitempty"`
		Parts []genPart `json:"parts"`
	}
	genPart struct {
		Text string `json:"text"`
		// Thought marks a part as the model's REASONING rather than its answer.
		// A thinking model can return one ahead of the answer, and parsing that as
		// the structured result would fail on content that was never meant to be
		// the result.
		Thought bool `json:"thought"`
	}
	genConfig struct {
		Temperature      float64         `json:"temperature"`
		ResponseMIMEType string          `json:"responseMimeType"`
		ResponseSchema   json.RawMessage `json:"responseSchema,omitempty"`
		// Thinking is OMITTED when the region configures no level, which sends the
		// request this platform sent before the field existed and leaves the model
		// on its own default. Measured on gemini-3.8-flash against an
		// extraction-shaped prompt: no config 350 thought tokens, "medium" 407,
		// "high" 660, for the same answer. So the default is near medium and "high"
		// roughly doubles the thinking spend, which is billed and invisible.
		Thinking *thinkingConfig `json:"thinkingConfig,omitempty"`
		// MaxOutputTokens bounds the call's output, REASONING INCLUDED (verified;
		// see MaxGenerativeOutputTokens). Omitted only for an endpoint outside the
		// registry, which bounds every formation endpoint.
		MaxOutputTokens int `json:"maxOutputTokens,omitempty"`
	}
	thinkingConfig struct {
		Level string `json:"thinkingLevel"`
	}
	// No safetySettings field: the model's DEFAULT thresholds apply, and a prompt
	// they block is reported to the caller as blocked rather than as an empty
	// formation. Loosening them is a policy decision about someone else's
	// conversation content, which wants measurement and an explicit choice behind
	// it, not a constant chosen here in passing.
	genRequestBody struct {
		Contents          []genContent `json:"contents"`
		SystemInstruction *genContent  `json:"systemInstruction,omitempty"`
		GenerationConfig  genConfig    `json:"generationConfig"`
	}
	genResponseBody struct {
		Candidates []struct {
			Content      genContent `json:"content"`
			FinishReason string     `json:"finishReason"`
		} `json:"candidates"`
		UsageMetadata struct {
			PromptTokenCount     int `json:"promptTokenCount"`
			CandidatesTokenCount int `json:"candidatesTokenCount"`
			// ThoughtsTokenCount is output the caller PAYS FOR and does not see.
			// On a thinking model it routinely dwarfs the answer: measured against
			// gemini-3.7-flash on 2026-08-25, a five-token answer carried 172
			// thought tokens. Reporting only the answer would understate this
			// operation's cost by more than an order of magnitude, for the one
			// operation whose whole cost story is tokens.
			ThoughtsTokenCount int `json:"thoughtsTokenCount"`
		} `json:"usageMetadata"`
		PromptFeedback struct {
			BlockReason string `json:"blockReason"`
		} `json:"promptFeedback"`
	}
)

func marshalGenerateBody(ep Endpoint, req GenerateRequest) ([]byte, error) {
	body := genRequestBody{
		Contents: []genContent{{Role: "user", Parts: []genPart{{Text: req.Prompt}}}},
		GenerationConfig: genConfig{
			Temperature:      req.Temperature,
			ResponseMIMEType: "application/json",
			ResponseSchema:   req.Schema,
			MaxOutputTokens:  ep.MaxOutputTokens,
		},
	}
	// The level comes from the ENDPOINT rather than the request, because it is a
	// per-region property of the model like the bound, and neither formation stage
	// should be able to pick its own.
	if ep.ThinkingLevel != "" {
		body.GenerationConfig.Thinking = &thinkingConfig{Level: ep.ThinkingLevel}
	}
	if req.System != "" {
		body.SystemInstruction = &genContent{Parts: []genPart{{Text: req.System}}}
	}
	b, err := json.Marshal(body)
	if err != nil {
		return nil, fmt.Errorf("cognition: marshal generative request: %w", err)
	}
	return b, nil
}

// ErrOutputBound reports a call that stopped because it reached its endpoint's
// MaxOutputTokens, with or without answer text. It is its own error rather than one
// more non-STOP reason, because the caller's move differs: a resend can finish
// (reasoning volume varies between identical calls), which is not true of a
// blocked prompt.
var ErrOutputBound = errors.New("generative call stopped at its output bound")

// finishMaxTokens is the finishReason the API reports for a call that reached
// maxOutputTokens.
const finishMaxTokens = "MAX_TOKENS"

// parseGenerateBody extracts the answer from a 200 response.
//
// The token counts are read BEFORE any rejection check and returned with every
// rejection, because a response this function rejects was still billed by the
// model: a MAX_TOKENS cut-off on a thinking model can be its whole output budget.
// Only an undecodable body returns zero counts, since its usage is unreadable.
func parseGenerateBody(raw []byte) (GenerateResponse, error) {
	var body genResponseBody
	if err := json.Unmarshal(raw, &body); err != nil {
		return GenerateResponse{}, fmt.Errorf("cognition: decode generative response: %w", err)
	}
	usage := GenerateResponse{
		PromptTokens: body.UsageMetadata.PromptTokenCount,
		OutputTokens: body.UsageMetadata.CandidatesTokenCount + body.UsageMetadata.ThoughtsTokenCount,
	}
	if len(body.Candidates) > 0 {
		usage.FinishReason = body.Candidates[0].FinishReason
	}
	if body.PromptFeedback.BlockReason != "" {
		// Reported distinctly rather than as "no candidates": content the safety
		// filter blocked is a property of what the CALLER submitted, and a caller
		// debugging a formation that produced nothing needs to know that is why.
		return usage, fmt.Errorf("cognition: generative call blocked (%s)", body.PromptFeedback.BlockReason)
	}
	// A STOP AT THE OUTPUT BOUND is classified BEFORE the empty-answer checks, because
	// on a thinking model the bound is usually reached while still reasoning, and
	// then the response carries no content parts at all (verified 2026-09-28: 61
	// thought tokens under a 64 bound, no parts). Checked in the other order, that
	// reads as "no content", which says nothing about the bound the caller hit.
	if len(body.Candidates) > 0 && body.Candidates[0].FinishReason == finishMaxTokens {
		return usage, fmt.Errorf("%w (finishReason %s)", ErrOutputBound, finishMaxTokens)
	}
	if len(body.Candidates) == 0 || len(body.Candidates[0].Content.Parts) == 0 {
		return usage, fmt.Errorf("cognition: generative call returned no content")
	}
	// The answer is every NON-THOUGHT part, joined. Taking Parts[0] would work
	// until the day a thinking model puts its reasoning first, and would then fail
	// by trying to parse that reasoning as the structured answer.
	var sb strings.Builder
	for _, p := range body.Candidates[0].Content.Parts {
		if p.Thought {
			continue
		}
		sb.WriteString(p.Text)
	}
	text := sb.String()
	if text == "" {
		return usage, fmt.Errorf("cognition: generative call returned only reasoning, no answer")
	}
	if r := body.Candidates[0].FinishReason; r != "" && r != "STOP" {
		// A truncated structured answer parses as invalid JSON downstream at best
		// and as a SHORTER VALID LIST at worst, which would silently drop
		// candidates while reporting success.
		return usage, fmt.Errorf("cognition: generative call finished with %s rather than STOP", r)
	}
	usage.JSON = json.RawMessage(text)
	return usage, nil
}

// truncateForError bounds an upstream error body quoted into an error message, so
// a large failure response does not become a large log line.
func truncateForError(b []byte) string {
	const max = 512
	if len(b) <= max {
		return string(b)
	}
	return string(b[:max]) + "..."
}
