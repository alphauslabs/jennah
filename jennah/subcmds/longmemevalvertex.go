package subcmds

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/alphauslabs/jennah/pkg/cognition"
)

// The Vertex half of stage B (add-stage-b-provider): the same two calls, the same
// prompts, a different transport.
//
// WHY A SECOND PROVIDER EXISTS AT ALL. On 2026-09-19 the Anthropic account hit its
// configured usage limit halfway through a measurement; 107 of 180 question
// scorings returned 400 and every invocation still exited 0, because the harness
// records a per-question error and carries on. A benchmark that can only be scored
// by one vendor stops when that vendor's budget does. The second reason is
// sharper: this benchmark's numbers rest on an LLM judge, and no result in
// benchmarks/longmemeval-results.md has ever been checked against a different one.
//
// WHAT IT DOES NOT CHANGE. The prompts are the shared constants, verbatim
// (genSystem, judgeSystem, genPrompt). A Vertex-scored number is still a different
// configuration from an opus-scored one, not a new reading of it, and the results
// file records which produced it. That distinction got MORE important, not less,
// when this became the default: see the providers' own comment below.

// The stage-B providers.
//
// VERTEX IS THE DEFAULT, and the reason is budget rather than quality: this
// deployment has far more Vertex quota than Anthropic quota, a Gemini-scored arm
// costs cents against roughly $15 for the same arm on opus, and an exhausted
// Anthropic limit has already killed one measurement halfway through. A default is
// what a forgotten flag selects, so it should be the resource there is more of.
//
// The cost of that choice is real and is paid elsewhere: every number in
// benchmarks/longmemeval-results.md was scored by opus, so the default no longer
// matches the record. What replaces "the default matches the record" as a
// protection is explicitness: the results file records what scored it, the
// start-up line prints it, and a resume whose file was scored by the OTHER
// provider says so before it spends anything.
const (
	providerAnthropic = "anthropic"
	providerVertex    = "vertex"
)

// defaultModelFor is the model a provider uses when the run names none.
//
// Per provider rather than one fixed default, because the two namespaces are
// disjoint and checkProvider refuses a mismatch: a single default would make
// either `--judge` or `--provider anthropic --judge` refuse itself depending on
// which vendor's name was hard-coded.
func defaultModelFor(provider string) string {
	if provider == providerAnthropic {
		return "claude-opus-4-8"
	}
	return "gemini-3.8-flash"
}

// checkProvider refuses a stage-B configuration that cannot mean what it says,
// BEFORE the first question is scored.
//
// The timing is the point. This harness is built to survive a per-question
// failure: it records the error, carries on, and exits 0. That is right for one
// bad conversation and catastrophic for a misconfiguration, because a mistake that
// fails EVERY question produces a complete-looking run with an empty results file
// and a clean exit code. That is exactly how a spent API budget hid itself through
// 107 scorings on 2026-09-19. So anything knowable up front is refused up front.
func checkProvider(provider, genModel, judgeModel string, thinkingSet bool) error {
	switch provider {
	case providerAnthropic:
		for _, m := range []string{genModel, judgeModel} {
			if strings.HasPrefix(m, "gemini-") {
				return fmt.Errorf("--provider %s cannot serve model %q; pass a Claude model or --provider %s",
					providerAnthropic, m, providerVertex)
			}
		}
	case providerVertex:
		for _, m := range []string{genModel, judgeModel} {
			if strings.HasPrefix(m, "claude-") {
				return fmt.Errorf("--provider %s cannot serve model %q; pass a Gemini model or --provider %s",
					providerVertex, m, providerAnthropic)
			}
		}
		// Refused rather than ignored. It sets an Anthropic request parameter, and
		// Gemini 3.8 Flash thinks by default with no equivalent switch, so accepting
		// it would let a run report having disabled something it did not disable.
		if thinkingSet {
			return fmt.Errorf("--no-gen-thinking is specific to --provider %s (it sets an Anthropic thinking parameter); --provider %s has no equivalent",
				providerAnthropic, providerVertex)
		}
	default:
		return fmt.Errorf("--provider must be %q or %q; got %q", providerAnthropic, providerVertex, provider)
	}
	return nil
}

// vertexStageB generates and grades through Vertex, reusing the platform's own
// generative client rather than a second HTTP path.
type vertexStageB struct {
	model cognition.Model
	// genEP and judgeEP differ only in Model: the project, location and per-call
	// bound come from the region's configuration, so a run cannot quietly score
	// against another region's endpoint while naming this one.
	genEP   cognition.Endpoint
	judgeEP cognition.Endpoint
}

var _ stageB = (*vertexStageB)(nil)

// Temperatures, set per CALL rather than per provider.
//
// The generator runs HOT because --judge-repeats exists to sample generation
// variance: cognition.GenerateRequest defaults Temperature to 0, and a
// zero-temperature generator would make three draws nearly one draw and report a
// noise floor far below the truth. The grader runs COLD for the opposite reason: a
// grade that moves between identical inputs is measurement error in the one place
// the benchmark cannot absorb it.
const (
	vertexGenTemperature   = 1.0
	vertexJudgeTemperature = 0.0
)

// The response schemas. Vertex generation is structured-output only
// (marshalGenerateBody always sets responseSchema), so these are required rather
// than chosen; the grade schema is also strictly better than what the Anthropic
// path does, which is to cut the first line off the response and prefix-match
// "CORRECT". A grader that opens with "CORRECTNESS: the answer is wrong" scores as
// correct under that rule and cannot under this one.
const (
	vertexAnswerSchema = `{
	  "type": "object",
	  "properties": {"answer": {"type": "string"}},
	  "required": ["answer"]
	}`
	vertexGradeSchema = `{
	  "type": "object",
	  "properties": {
	    "verdict": {"type": "string", "enum": ["CORRECT", "INCORRECT"]},
	    "reason": {"type": "string"}
	  },
	  "required": ["verdict", "reason"]
	}`
)

// newVertexStageB builds the provider for one run: the region's configured
// endpoint with the run's models substituted.
//
// PROJECT AND LOCATION FROM CONFIG, MODEL FROM THE FLAG. Residency and project are
// deployment properties and config.yaml is the single place the platform writes
// them down (the `locations/` segment of generativeEndpoint is where residency
// lives). Which model scores a benchmark run is the run's own choice. Taking a
// whole endpoint from a flag instead would create a second place a location can be
// wrong, and a wrong location sends this corpus to another region.
//
// The region's generativeTimeout rides along, so a stage-B call is bounded exactly
// as a formation call in that region is (fix-formation-model-timeout).
func newVertexStageB(ctx context.Context, specs map[string]cognition.GenerativeSpec, region, genModel, judgeModel string) (*vertexStageB, error) {
	genEP, judgeEP, err := stageBEndpoints(specs, region, genModel, judgeModel)
	if err != nil {
		return nil, err
	}
	model, err := cognition.NewVertexModel(ctx, specs[region].Timeout)
	if err != nil {
		return nil, err
	}
	return &vertexStageB{model: model, genEP: genEP, judgeEP: judgeEP}, nil
}

// stageBEndpoints builds the answer and judge endpoints from the region's config.
//
// Built from ParseEndpoint, NOT from the registry, and that is what keeps them
// OUTPUT-UNBOUNDED: the region's generativeMaxOutputTokens bounds formation
// (add-formation-output-bound), and these are benchmark generation, whose answers
// a bound would silently truncate into a changed measurement. Only the time bound
// rides along.
func stageBEndpoints(specs map[string]cognition.GenerativeSpec, region, genModel, judgeModel string) (cognition.Endpoint, cognition.Endpoint, error) {
	spec, ok := specs[region]
	if !ok || strings.TrimSpace(spec.Endpoint) == "" {
		return cognition.Endpoint{}, cognition.Endpoint{}, fmt.Errorf("region %q has no generativeEndpoint configured, so it cannot score with --provider %s",
			region, providerVertex)
	}
	ep, err := cognition.ParseEndpoint(spec.Endpoint)
	if err != nil {
		return cognition.Endpoint{}, cognition.Endpoint{}, fmt.Errorf("region %q generativeEndpoint: %w", region, err)
	}
	ep.Timeout = spec.Timeout
	genEP, judgeEP := ep, ep
	genEP.Model = genModel
	judgeEP.Model = judgeModel
	return genEP, judgeEP, nil
}

// describe is the start-up line's account of where this run's answers come from.
func (v *vertexStageB) describe() string {
	return fmt.Sprintf("projects/%s/locations/%s", v.genEP.Project, v.genEP.Location)
}

// generateWithBackoff adds SUSTAINED-overload tolerance on top of the platform
// client's own single retry.
//
// The platform retries once, which is sized for a formation serving a caller who
// is waiting. A benchmark arm is 540 unattended calls, and the failure it actually
// meets is a run of 429s while a quota window drains, so it needs the same
// treatment the Anthropic path already has: a few attempts with a widening
// backoff. Without it the two providers would tolerate overload differently and a
// run's completeness would depend on which one it selected.
//
// Only 429 and 5xx are retried here, matching what the client itself classifies as
// retryable; a 400 (a bad model name, a quota that is exhausted rather than
// throttled) returns at once, because retrying it just spends the wall clock.
func (v *vertexStageB) generateWithBackoff(ctx context.Context, ep cognition.Endpoint, req cognition.GenerateRequest) (cognition.GenerateResponse, error) {
	const maxAttempts = 4
	var lastErr error
	for attempt := 1; attempt <= maxAttempts; attempt++ {
		resp, err := v.model.Generate(ctx, ep, req)
		if err == nil {
			return resp, nil
		}
		lastErr = err
		if attempt == maxAttempts || !vertexTransient(err) {
			return cognition.GenerateResponse{}, err
		}
		backoff := time.Duration(1<<attempt) * time.Second // 2s, 4s, 8s
		select {
		case <-ctx.Done():
			return cognition.GenerateResponse{}, ctx.Err()
		case <-time.After(backoff):
		}
	}
	return cognition.GenerateResponse{}, lastErr
}

// vertexTransient reports whether an error from the generative client is worth
// waiting on. It reads the status out of the error text because that is what the
// client reports; the alternative is a typed error in the platform package, which
// is a change to the data plane for the benefit of a benchmark.
func vertexTransient(err error) bool {
	if errors.Is(err, context.DeadlineExceeded) {
		return false
	}
	s := err.Error()
	if strings.Contains(s, "returned 429") {
		return true
	}
	for _, code := range []string{"500", "502", "503", "504", "529"} {
		if strings.Contains(s, "returned "+code) {
			return true
		}
	}
	// A transport failure never reached a status and the client already retried it
	// once; a second wait is worth it for the same reason the first was.
	return strings.Contains(s, "generative call:")
}

func (v *vertexStageB) answer(ctx context.Context, prompt string) (string, error) {
	resp, err := v.generateWithBackoff(ctx, v.genEP, cognition.GenerateRequest{
		System:      genSystem,
		Prompt:      prompt,
		Schema:      json.RawMessage(vertexAnswerSchema),
		Temperature: vertexGenTemperature,
	})
	if err != nil {
		return "", fmt.Errorf("generate: %w", err)
	}
	var out struct {
		Answer string `json:"answer"`
	}
	if err := json.Unmarshal(resp.JSON, &out); err != nil {
		return "", fmt.Errorf("generate: parse answer: %w", err)
	}
	return out.Answer, nil
}

func (v *vertexStageB) judge(ctx context.Context, question, gold, answer string) (bool, string, error) {
	// The same user message the Anthropic grader is given, built here rather than
	// shared only because it is three lines; the SYSTEM prompt, which is where the
	// grading rules live, is the shared constant.
	user := fmt.Sprintf("Question: %s\n\nReference answer: %s\n\nModel answer: %s", question, gold, answer)
	resp, err := v.generateWithBackoff(ctx, v.judgeEP, cognition.GenerateRequest{
		System:      judgeSystem,
		Prompt:      user,
		Schema:      json.RawMessage(vertexGradeSchema),
		Temperature: vertexJudgeTemperature,
	})
	if err != nil {
		return false, "", fmt.Errorf("judge: %w", err)
	}
	var out struct {
		Verdict string `json:"verdict"`
		Reason  string `json:"reason"`
	}
	if err := json.Unmarshal(resp.JSON, &out); err != nil {
		return false, "", fmt.Errorf("judge: parse verdict: %w", err)
	}
	// A verdict outside the closed set is an ERROR, not a wrong answer. The schema
	// should make it impossible, and if it happens anyway the grader did not grade;
	// scoring that as INCORRECT would silently convert a broken judge into a run of
	// bad answers, which is the most expensive way to be wrong here.
	switch strings.ToUpper(strings.TrimSpace(out.Verdict)) {
	case "CORRECT":
		return true, strings.TrimSpace(out.Reason), nil
	case "INCORRECT":
		return false, strings.TrimSpace(out.Reason), nil
	}
	return false, "", fmt.Errorf("judge: verdict %q is not CORRECT or INCORRECT", out.Verdict)
}
