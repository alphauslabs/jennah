package subcmds

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/anthropics/anthropic-sdk-go"
)

// judger runs LongMemEval's stage B — answer generation from retrieved context,
// then LLM-as-judge grading against the gold answer. It deliberately holds the
// LLM constant (same model, adaptive thinking) so the benchmark measures the
// MEMORY retrieval, not model choice: given the same retrieved context, does the
// model produce a correct answer? The gap between retrieval coverage (stage A)
// and answer accuracy (here) is the signal.
//
// WHICH LLM is now a run's choice (add-stage-b-provider), and holding it constant
// remains the rule: the choice is made once per run, applies to both calls, and is
// recorded in the results file. What the change buys is that a measurement no
// longer stops because one vendor's quota did, and that a judge-dependent finding
// can be checked against a second judge.
type judger struct {
	provider stageB
	debug    bool // print question/gold/answer/verdict for each judged item
}

// stageB is the inference seam: the two calls a judged question makes.
//
// An interface rather than a provider flag threaded through the call sites,
// because the two providers differ in request shape, response shape and error
// taxonomy. Branching inside `answer` and `judge` would put the fork next to the
// shared prompt constants, which is where a prompt acquires a per-provider
// difference nobody meant to introduce and the comparison stops meaning anything.
type stageB interface {
	// answer generates an answer from a prompt built by genPrompt.
	answer(ctx context.Context, prompt string) (string, error)
	// judge grades answer against gold, returning the verdict and a one-line
	// reason.
	judge(ctx context.Context, question, gold, answer string) (bool, string, error)
}

// newJudger builds a judger over an already-constructed provider.
func newJudger(provider stageB, debug bool) *judger {
	return &judger{provider: provider, debug: debug}
}

// anthropicStageB is the original stage B, moved rather than rewritten: every
// recorded number in benchmarks/longmemeval-results.md was produced by this code,
// so it stays byte-for-byte what it was and remains the default.
type anthropicStageB struct {
	client      anthropic.Client
	genModel    string
	judgeModel  string
	genThinking bool // adaptive thinking on the generation call (judge always thinks)
}

var _ stageB = (*anthropicStageB)(nil)

// newAnthropicStageB builds the Anthropic provider from ANTHROPIC_API_KEY (read
// by the SDK's default client constructor).
func newAnthropicStageB(genModel, judgeModel string, genThinking bool) *anthropicStageB {
	return &anthropicStageB{
		client:      anthropic.NewClient(), // reads ANTHROPIC_API_KEY
		genModel:    genModel,
		judgeModel:  judgeModel,
		genThinking: genThinking,
	}
}

// genSystem is the generator's whole instruction set, and it is WRITTEN FROM THE
// QUESTION, NEVER FROM THE DATASET'S LABELS.
//
// Branching on question_type or on the "_abs" abstention suffix would score
// higher and would be worthless: a deployed caller asking a real question has no
// type and no abstention flag, so a prompt conditioned on them measures the
// harness's knowledge of the answer key rather than the platform's memory. That
// failure mode (a harness win reported as a capability gain) is the one this
// benchmark exists to avoid, so the guidance below is phrased as things to do
// when the QUESTION looks a certain way, and the prompt path takes no branch at
// all (see genPrompt, and the test that two items with identical text and
// opposite labels produce identical bytes).
const genSystem = `You are answering a user's question using the information in the provided context —
conversation snippets retrieved from the user's own past sessions.

The context arrives in one of two layouts, and both carry the session timestamps you need:
- Grouped by session: a header line "Session N (YYYY/MM/DD (Day) HH:MM):" followed by that
  session's turns in the order they were said, with the sessions themselves oldest first.
- A ranked list: numbered snippets, most-relevant first, each prefixed with the timestamp of
  the session it came from, in the form [YYYY/MM/DD (Day) HH:MM].
Use those timestamps and the given current date for any temporal reasoning (durations, ordering, "how long ago", "which came first").

Two kinds of questions:
- Factual recall ("what/when/where did I ..."): answer only from the context. If the specific fact
  is not present, say you don't have that information — do not guess or use outside knowledge.
- Advice / recommendations / suggestions ("what should I ...", "suggest ...", "give me tips ..."):
  ground your answer in the user's known preferences, habits, and past context from the snippets and
  apply them to the new request. Do NOT refuse just because the exact topic isn't in memory — use the
  relevant preferences you do have.

When the question asks how many, how often, or which of several things: first enumerate every
snippet that matches, each with its session date, and then count or select from that enumeration.
Do not answer from an impression of the context, and do not count the same event twice because it
was mentioned in two sessions.

When the question asks which came first, what changed, or how much time passed: name the session
dates you are comparing before you give the answer, and derive the answer from those dates rather
than from the order the snippets appear in.

If the specific fact the question asks for is not in the context, say you do not have that
information. Do not infer it from a related fact, do not substitute a similar fact, and do not fill
the gap from general knowledge. A stated inability to answer is the correct answer when the
context does not contain one.

Be concise: give the answer directly, no preamble.`

const judgeSystem = `You are grading whether a model's ANSWER to a QUESTION is correct, given the REFERENCE answer.
Judge only the factual correctness of the key information the question asks for. Ignore differences in phrasing, extra detail, ordering, or formatting.
If the reference answer indicates the information is unavailable/unknown, then an answer that appropriately declines or says it doesn't know is CORRECT; a fabricated answer is INCORRECT.
Respond with EXACTLY one word on the first line: CORRECT or INCORRECT.
On the second line, give a one-sentence reason.`

// genPrompt builds the generator's user message from a question and an already
// assembled context body (see assembleContext).
//
// It takes the whole item deliberately, labels included (stageBQuestion carries
// them), even though it reads only two fields. This function is the entire prompt
// path, so it is the place where a branch on a question type, a category or an
// abstention marking would be written if anyone were going to write one, and having
// the labels in scope and provably unused is what makes the "same text, opposite
// labels, identical prompt" test a guard rather than a tautology over a narrower
// signature.
func genPrompt(q stageBQuestion, contextBody string) string {
	var b strings.Builder
	if date := q.promptDate(); date != "" {
		fmt.Fprintf(&b, "Current date: %s\n\n", date)
	}
	b.WriteString("Context:\n")
	b.WriteString(contextBody)
	fmt.Fprintf(&b, "\nQuestion: %s", q.promptText())
	return b.String()
}

// answer generates an answer from a prompt built by genPrompt.
func (a *anthropicStageB) answer(ctx context.Context, prompt string) (string, error) {
	thinking := anthropic.ThinkingConfigParamUnion{OfAdaptive: &anthropic.ThinkingConfigAdaptiveParam{}}
	if !a.genThinking {
		thinking = anthropic.ThinkingConfigParamUnion{OfDisabled: &anthropic.ThinkingConfigDisabledParam{}}
	}
	resp, err := callWithRetry(ctx, func() (*anthropic.Message, error) {
		return a.client.Messages.New(ctx, anthropic.MessageNewParams{
			Model:     anthropic.Model(a.genModel),
			MaxTokens: 4096, // room for adaptive thinking + a short answer
			System:    []anthropic.TextBlockParam{{Text: genSystem}},
			Thinking:  thinking,
			Messages:  []anthropic.MessageParam{anthropic.NewUserMessage(anthropic.NewTextBlock(prompt))},
		})
	})
	if err != nil {
		return "", fmt.Errorf("generate: %w", err)
	}
	return firstText(resp), nil
}

// judge grades answer against gold, returning whether it was judged correct plus
// the judge's one-line reason.
func (a *anthropicStageB) judge(ctx context.Context, question, gold, answer string) (bool, string, error) {
	user := fmt.Sprintf("Question: %s\n\nReference answer: %s\n\nModel answer: %s", question, gold, answer)
	resp, err := callWithRetry(ctx, func() (*anthropic.Message, error) {
		return a.client.Messages.New(ctx, anthropic.MessageNewParams{
			Model:     anthropic.Model(a.judgeModel),
			MaxTokens: 2048,
			System:    []anthropic.TextBlockParam{{Text: judgeSystem}},
			Thinking:  anthropic.ThinkingConfigParamUnion{OfAdaptive: &anthropic.ThinkingConfigAdaptiveParam{}},
			Messages:  []anthropic.MessageParam{anthropic.NewUserMessage(anthropic.NewTextBlock(user))},
		})
	})
	if err != nil {
		return false, "", fmt.Errorf("judge: %w", err)
	}
	text := strings.TrimSpace(firstText(resp))
	verdict, reason, _ := strings.Cut(text, "\n")
	correct := strings.HasPrefix(strings.ToUpper(strings.TrimSpace(verdict)), "CORRECT")
	return correct, strings.TrimSpace(reason), nil
}

// debugContext prints the assembled context ONCE per question, in the exact
// shape the generator was given it, followed by the question and the gold answer.
//
// THE CONTEXT IS THE HALF THAT MAKES A WRONG ANSWER DIAGNOSABLE rather than
// merely observed. A wrong answer has two very different causes and the verdict
// cannot tell them apart: the context did not contain what the question needed,
// or it did and the generator failed to use it. Only the first is a
// memory-platform defect, and it is the one that matters when comparing ingest
// modes, because what a --form run changes is precisely WHAT ENDS UP IN THE
// CONTEXT.
//
// Printed once and not per draw: the draws share one context by construction,
// and repeating it would bury the thing the repeats are there to show.
func (j *judger) debugContext(body, note, question, gold string) {
	if !j.debug {
		return
	}
	fmt.Printf("    CONTEXT (as sent to the generator):\n")
	if note != "" {
		fmt.Printf("      ! %s\n", note)
	}
	for _, line := range strings.Split(strings.TrimRight(body, "\n"), "\n") {
		// clip rather than truncate: the leading indent is part of the layout the
		// generator saw, so trimming it would print a shape that was never sent.
		fmt.Printf("      %s\n", clip(line, 300))
	}
	fmt.Printf("    Q:      %s\n    GOLD:   %s\n", truncate(question, 300), truncate(gold, 300))
}

// evaluate runs ONE generate-and-judge pair for a question and returns whether
// the answer was judged correct. prompt comes from genPrompt; question and gold
// are what the judge grades against.
//
// One pair per call is what makes --judge-repeats independent draws rather than
// one answer graded repeatedly: the measured variance on this benchmark sits in
// generation as much as in judging, and re-grading a fixed answer would sample
// only half of it.
func (j *judger) evaluate(ctx context.Context, prompt, question, gold string) (bool, error) {
	correct, _, err := j.evaluateAnswer(ctx, prompt, question, gold)
	return correct, err
}

// evaluateAnswer is evaluate that also returns the generated answer, for a caller
// that scores the answer text a second way (the LoCoMo harness's official
// abstention check) beside the judge's verdict.
func (j *judger) evaluateAnswer(ctx context.Context, prompt, question, gold string) (bool, string, error) {
	ans, err := j.provider.answer(ctx, prompt)
	if err != nil {
		return false, "", err
	}
	correct, reason, err := j.provider.judge(ctx, question, gold, ans)
	if err != nil {
		return false, "", err
	}
	if j.debug {
		fmt.Printf("    ANSWER: %s\n    VERDICT: %s (%s)\n",
			truncate(ans, 500), map[bool]string{true: "CORRECT", false: "WRONG"}[correct], reason)
	}
	return correct, ans, nil
}

// truncate shortens s to n runes for readable debug output.
func truncate(s string, n int) string {
	return clip(strings.TrimSpace(s), n)
}

// clip shortens s to n runes WITHOUT trimming it, for output whose leading
// whitespace is meaningful.
func clip(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n]) + "…"
}

// callWithRetry retries fn on transient Anthropic errors (429 rate-limit, 5xx
// including 529 overloaded) with exponential backoff. This sits ON TOP of the
// SDK's own default retries — it exists for SUSTAINED overload, where the SDK's
// two quick retries are exhausted and a longer backoff is needed. Non-transient
// errors (4xx other than 429) and a cancelled context return immediately.
func callWithRetry(ctx context.Context, fn func() (*anthropic.Message, error)) (*anthropic.Message, error) {
	const maxAttempts = 5
	var lastErr error
	for attempt := 1; attempt <= maxAttempts; attempt++ {
		resp, err := fn()
		if err == nil {
			return resp, nil
		}
		lastErr = err
		if attempt == maxAttempts || !transient(err) {
			return nil, err
		}
		backoff := time.Duration(1<<attempt) * time.Second // 2s, 4s, 8s, 16s
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(backoff):
		}
	}
	return nil, lastErr
}

// transient reports whether an Anthropic API error is worth retrying: 429
// (rate limit) or any 5xx (500/529 overloaded). Connection-level errors are
// already retried by the SDK, so we only extend the HTTP-status cases here.
func transient(err error) bool {
	var apierr *anthropic.Error
	if errors.As(err, &apierr) {
		return apierr.StatusCode == 429 || apierr.StatusCode >= 500
	}
	return false
}

// firstText concatenates the text blocks of a message response (skipping thinking
// blocks), trimmed.
func firstText(resp *anthropic.Message) string {
	var b strings.Builder
	for _, block := range resp.Content {
		if t, ok := block.AsAny().(anthropic.TextBlock); ok {
			b.WriteString(t.Text)
		}
	}
	return strings.TrimSpace(b.String())
}
