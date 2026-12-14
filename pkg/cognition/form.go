package cognition

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"unicode/utf8"

	agentpb "github.com/alphauslabs/jennah-sdk-go/jennah/agent/v1"
	"github.com/alphauslabs/jennah/pkg/redact"
)

// Formation bounds. Every one of them is a configured constant reported or named
// rather than applied silently, and none is a contract a caller has to plan
// around forever: they exist because a conversation's length is attacker-influenced
// and formation's marginal cost is model tokens, not Spanner.
type Limits struct {
	// MaxTurns bounds one submission's turn count.
	MaxTurns int
	// MaxInputTokens bounds the whole submission's estimated token count. Estimated,
	// not measured: the platform has no tokenizer for the model, so this is a
	// deliberately conservative approximation and is documented as one. It exists to
	// refuse the submission that would blow the model's context, not to be exact.
	MaxInputTokens int
	// MaxCandidates bounds what one formation carries out of extraction. Reported in
	// the receipt when it bites.
	MaxCandidates int
	// RecallPerCandidate is how many existing memories recall surfaces per candidate
	// for reconciliation to judge against.
	RecallPerCandidate int
	// MaxOutputTokens is the most output, reasoning included, this formation's model
	// calls may produce in total: the caller's remaining output budget
	// (add-free-cost-bounds, design D1). Each call is bounded at the LOWER of its
	// endpoint's bound and what remains, so a formation in flight cannot spend past
	// the budget. Zero means no formation-wide bound, only the per-call one.
	MaxOutputTokens int
}

// DefaultLimits are the shipped values. They are starting points chosen for the
// shape of a plausible agent conversation, and the open question the design left
// them as: real conversation-size data is what sets them defensibly. Changing a
// number here is not a contract change, which is exactly why the cap is reported in
// the receipt rather than assumed by the caller.
func DefaultLimits() Limits {
	return Limits{
		MaxTurns:           200,
		MaxInputTokens:     100_000,
		MaxCandidates:      64,
		RecallPerCandidate: 5,
	}
}

// Errors a formation refuses with. Typed so the service layer can map each to the
// right gRPC code and name the bound that was exceeded, rather than returning one
// opaque InvalidArgument a caller has to guess at.
var (
	ErrTooManyTurns  = errors.New("too many turns")
	ErrInputTooLarge = errors.New("submitted turns exceed the input token bound")
	ErrNoTurns       = errors.New("no turns submitted")
	// ErrNoScrubber is a CONSTRUCTION error, never a request one. See New.
	ErrNoScrubber = errors.New("a formation path requires a scrubber")
)

// CommitFn and QueryFn are the memory substrate as formation is allowed to see it:
// the two public operations, reached by calling the very handler functions a
// caller's own request reaches, with the request's own identity in the context.
//
// THEY ARE THE WHOLE OF THIS PACKAGE'S ACCESS TO SPANNER. Formation holds no store
// handle, no database path, and no clamp of its own; it builds the same request
// value a caller sends and inherits that handler's validation, parameter binding,
// tenancy clamp, and atomicity. Widening this pair, with a store handle "just for
// recall" or a direct read "just for the formation key", is the change that would
// give the platform a second isolation boundary, and a static check exists to stop
// it happening by accident.
//
// CommitFn takes ONE argument the wire cannot supply: the idempotency record that
// must land in the commit's own transaction. It is a parameter rather than a field
// on the request precisely so that it cannot be set from the wire, and the handler
// that implements this seam passes it through to the same private commit path.
type (
	CommitFn func(ctx context.Context, in *agentpb.CommitMemoryRequest, rec *IdempotencyRecord) (*agentpb.CommitMemoryResponse, error)
	QueryFn  func(ctx context.Context, in *agentpb.QueryMemoryRequest) (*agentpb.QueryMemoryResponse, error)
)

// Params is everything a Formation needs.
type Params struct {
	Model    Model
	Endpoint Endpoint
	Scrubber redact.Scrubber
	Commit   CommitFn
	Query    QueryFn
	Limits   Limits
	// Vocabulary is what resolved for the scope being written (add-memory-ontology).
	// The zero value means none resolved, which is the ordinary case and the one the
	// no-op guarantee covers: extract then uses the package prompt and schema
	// constants themselves rather than anything built from them.
	//
	// Resolved by the CALLER, once per formation, because resolution is a
	// control-plane read and this package is deliberately a client of the public
	// memory surfaces rather than a reader of platform storage.
	Vocabulary Vocabulary
	// ConsumesNoUnits marks a formation on the enterprise's own model
	// (add-byo-formation-model): its receipt, and the receipt stored for a replay
	// of it, report 0 formation units, because the enterprise pays its provider
	// for that inference and the platform meters it as such.
	ConsumesNoUnits bool
}

// Formation runs the extract -> recall -> reconcile -> commit pipeline for one
// scope's request. It is built per request (the endpoint is the request's region's)
// and holds no cross-request state.
type Formation struct {
	Model      Model
	Endpoint   Endpoint
	Scrubber   redact.Scrubber
	Commit     CommitFn
	Query      QueryFn
	Limits     Limits
	Vocabulary Vocabulary
	// ConsumesNoUnits: see Params.
	ConsumesNoUnits bool

	// usage accumulates the token counts the model reported across this
	// formation's calls. Guarded although the calls are sequential today, so the
	// accessor stays correct if a stage is ever parallelised.
	mu    sync.Mutex
	usage Usage
	// lastOutputBound is the output bound the most recent model call was made
	// under, which is what an output-bound failure must name.
	lastOutputBound int
}

// Usage is the model-reported token usage of one formation, summed across its
// calls. Input and output stay apart because they are priced differently, and
// OutputTokens includes reasoning tokens (see GenerateResponse).
//
// Calls counts the responses that reported usage, so zero means no model call
// returned anything to meter: the formation was refused before the model, or every
// call failed without a response body.
type Usage struct {
	InputTokens  int64
	OutputTokens int64
	// Calls counts responses that reported usage.
	Calls int
	// Attempts counts model calls made, whether or not a response came back. A call
	// abandoned at its time bound returns nothing to count, but it reached the model,
	// so it is an attempt: the formation meter keys on this (add-free-tier), while
	// the token row keys on Calls, since it records what the model reported.
	Attempts int
}

// Usage reports the tokens this formation's model calls have spent so far. It is
// read by the handler after Form returns, on success and on failure alike, which is
// why it is an accessor rather than a receipt field: the receipt is the wire
// contract and does not carry token counts.
func (f *Formation) Usage() Usage {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.usage
}

// The token sizes of one formation unit. A formation consumes as many units as
// its input or its output needs, whichever is more, and at least one.
const (
	UnitInputTokens  = 16384
	UnitOutputTokens = 8192
)

// Units returns the formation units u consumed: max(1, ceil(input / 16,384),
// ceil(output / 8,192)), over the tokens summed across the formation's calls.
// Output includes reasoning. The floor of one is what a formation whose calls
// reported nothing still consumes, since it reached the model; the caller
// computes units only for a formation that made at least one attempt.
//
// It lives beside Usage because both the receipt (built here) and the meter
// (written by the handler) need the same answer, and putting it in entitlements
// would make this package import tier code it stays agnostic of.
func Units(u Usage) int64 {
	n := int64(1)
	if in := ceilDiv(u.InputTokens, UnitInputTokens); in > n {
		n = in
	}
	if out := ceilDiv(u.OutputTokens, UnitOutputTokens); out > n {
		n = out
	}
	return n
}

// units is what this formation's receipt reports: Units of its usage, or 0 for a
// formation that consumes none.
func (f *Formation) units() int64 {
	if f.ConsumesNoUnits {
		return 0
	}
	return Units(f.Usage())
}

func ceilDiv(a, b int64) int64 {
	if a <= 0 {
		return 0
	}
	return (a + b - 1) / b
}

// callEndpoint returns the endpoint for the next model call: the formation's own,
// with its output bound lowered to what remains of Limits.MaxOutputTokens when that
// is lower. When nothing remains it returns ErrOutputBound and no call is made.
func (f *Formation) callEndpoint() (Endpoint, error) {
	ep := f.Endpoint
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.Limits.MaxOutputTokens > 0 {
		remaining := int64(f.Limits.MaxOutputTokens) - f.usage.OutputTokens
		if remaining <= 0 {
			f.lastOutputBound = 0
			return ep, ErrOutputBound
		}
		if ep.MaxOutputTokens == 0 || remaining < int64(ep.MaxOutputTokens) {
			ep.MaxOutputTokens = int(remaining)
		}
	}
	f.lastOutputBound = ep.MaxOutputTokens
	return ep, nil
}

// OutputBound reports the output bound the formation's most recent model call was
// made under: the endpoint's, or less when the formation's output allowance was
// nearly spent. Zero when no call was made.
func (f *Formation) OutputBound() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.lastOutputBound
}

// noteAttempt records that a model call is about to be made. Called immediately
// before Generate, so an attempt is counted even when the call never returns.
func (f *Formation) noteAttempt() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.usage.Attempts++
}

// addUsage records one Generate response's reported counts. It is called BEFORE
// the call's error or JSON is examined, because a response the model layer rejected
// or whose JSON is unusable was still billed. A response with no counts (a failure
// with no body) adds nothing and is not counted as a call.
func (f *Formation) addUsage(out GenerateResponse) {
	if out.PromptTokens == 0 && out.OutputTokens == 0 {
		return
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.usage.InputTokens += int64(out.PromptTokens)
	f.usage.OutputTokens += int64(out.OutputTokens)
	f.usage.Calls++
}

// New builds a Formation, refusing one that could not inspect what it is about to
// send.
//
// THE NIL SCRUBBER IS REFUSED RATHER THAN DEFAULTED, and the reason is worth
// stating because the check looks like ceremony today: the configured scrubber
// masks nothing (`drop-secrets-redaction`), so passing redact.None{} and passing
// nil have identical behavior right now. They do not have identical MEANING. One is
// a deployment writing down that it does not filter; the other is a call site that
// forgot the seam exists. Defaulting would erase the difference, and the day a
// detector is wired here the forgotten call site would be the one path that
// silently kept sending unexamined content.
func New(p Params) (*Formation, error) {
	if p.Scrubber == nil {
		return nil, ErrNoScrubber
	}
	if p.Model == nil {
		return nil, errors.New("cognition: a formation path requires a model")
	}
	if p.Commit == nil || p.Query == nil {
		return nil, errors.New("cognition: a formation path requires the commit and query handlers")
	}
	if p.Limits.MaxTurns <= 0 || p.Limits.MaxInputTokens <= 0 ||
		p.Limits.MaxCandidates <= 0 || p.Limits.RecallPerCandidate <= 0 {
		p.Limits = DefaultLimits()
	}
	return &Formation{
		Model: p.Model, Endpoint: p.Endpoint, Scrubber: p.Scrubber,
		Commit: p.Commit, Query: p.Query, Limits: p.Limits,
		Vocabulary: p.Vocabulary, ConsumesNoUnits: p.ConsumesNoUnits,
	}, nil
}

// scrubbedTurns is the result of putting a submission through the egress seam: the
// prompt text to send, and what was masked on the way.
type scrubbedTurns struct {
	prompt     string
	redactions []*agentpb.RedactionRecord

	// eligible is the structure-bearing turns, computed from the turn text the model
	// is about to be shown. It is the platform's half of the preservation decision
	// and the model contributes nothing to it: see eligibleTurns.
	eligible []eligibleTurn

	// offsets[i] is the BYTE offset in prompt at which turn i's rendered block
	// begins, one per submitted turn, offsets[0] always 0
	// (add-formation-source-reference). Turn i is prompt[offsets[i]:offsets[i+1]],
	// and the last runs to the end; the block includes the turn's tool-trace lines,
	// which are written immediately after it.
	//
	// RECORDED HERE BECAUSE ONLY HERE KNOWS. The rendering is the one place that
	// knows where each turn started, and recovering it afterwards means parsing the
	// prompt for "[%d] " headers, which is unsound: turn content can span lines and
	// can itself contain text shaped like a header, by coincidence or on purpose.
	// A provenance pointer that is right most of the time is not one worth having.
	offsets []int
}

// renderTurns enforces the input bounds and puts every piece of caller content
// through the scrubber on its way into the prompt.
//
// THE SEAM IS BEFORE THE MODEL CALL, not before the Spanner write, and that
// placement is the requirement rather than an implementation detail. Content that
// reaches an external inference service has left the trust boundary whether or not
// it is ever stored, so an inspection point that only guarded the write would be
// guarding the less important of the two exits. Nothing may reach the model except
// through this function.
//
// The bounds are checked BEFORE the model call for the obvious reason (the call is
// what costs) and refuse rather than truncate for a less obvious one: forming
// memory from a prefix would leave the caller believing the tail was considered.
func (f *Formation) renderTurns(turns []*agentpb.ConversationTurn) (scrubbedTurns, error) {
	var out scrubbedTurns
	if len(turns) == 0 {
		return out, ErrNoTurns
	}
	if len(turns) > f.Limits.MaxTurns {
		return out, fmt.Errorf("%w: %d turns submitted, at most %d are accepted", ErrTooManyTurns, len(turns), f.Limits.MaxTurns)
	}

	// TWO PASSES, because eligibility is marked on the turn it describes and cannot
	// be known until that turn has been scrubbed. Scrub and scan first, render
	// second. The alternative, a list of eligible indices appended after the
	// conversation, is one more thing that can fall out of alignment with the turns
	// it refers to for no gain.
	contents := make([]string, len(turns))
	tools := make([]string, len(turns))
	for i, t := range turns {
		masked := 0
		scrub := func(s string) string {
			if s == "" {
				return s
			}
			got, n := f.Scrubber.Scrub(s)
			masked += n
			return got
		}
		contents[i] = scrub(t.GetContent())
		var tb strings.Builder
		for _, tr := range t.GetTools() {
			fmt.Fprintf(&tb, "    tool %s\n      input: %s\n      output: %s\n",
				scrub(tr.GetToolUsed()), scrub(tr.GetToolInput()), scrub(tr.GetToolOutput()))
		}
		tools[i] = tb.String()
		if masked > 0 {
			out.redactions = append(out.redactions, &agentpb.RedactionRecord{
				TurnIndex:   int32(i),
				MaskedCount: int32(masked),
			})
		}
	}

	// Scanned for eligibility AFTER scrubbing, so what the platform judged
	// structure-bearing is exactly the text the model is shown. A structure the
	// scrubber masked into unrecognisability is correctly no longer eligible.
	out.eligible = eligibleTurns(contents)
	marks := make(map[int]string, len(out.eligible))
	for _, e := range out.eligible {
		marks[e.index] = e.describe()
	}

	var b strings.Builder
	out.offsets = make([]int, len(turns))
	for i := range turns {
		// Where this turn's block starts, taken before a byte of it is written.
		out.offsets[i] = b.Len()
		// The eligibility marker rides ON the turn rather than in a separate list.
		// A conversation can of course WRITE this marker into its own content, and
		// that buys nothing: the marker is a hint about where to look, and every
		// preservation claim is checked against the eligible set the platform
		// computed before rendering. Faking the hint cannot add a turn to that set.
		if mark := marks[i]; mark != "" {
			fmt.Fprintf(&b, "[%d] %s (STRUCTURE-BEARING: %s): %s\n", i, roleWord(turns[i].GetRole()), mark, contents[i])
		} else {
			fmt.Fprintf(&b, "[%d] %s: %s\n", i, roleWord(turns[i].GetRole()), contents[i])
		}
		b.WriteString(tools[i])
	}
	out.prompt = b.String()

	// Estimated after rendering, so the bound covers exactly what will be sent
	// (tool traces included) rather than a subset of it.
	if est := approxTokens(out.prompt); est > f.Limits.MaxInputTokens {
		return scrubbedTurns{}, fmt.Errorf("%w: about %d tokens submitted, at most %d are accepted",
			ErrInputTooLarge, est, f.Limits.MaxInputTokens)
	}
	return out, nil
}

// approxTokens estimates a token count at four characters per token.
//
// APPROXIMATE, and named so nobody mistakes it for the model's own count. The
// platform has no tokenizer for the model it calls, and adding one would pin this
// package to a model family. The estimate is used only to refuse a submission that
// would not fit, so being wrong by a fraction costs a caller a slightly tighter or
// looser bound and nothing else; it is never reported as a token count.
func approxTokens(s string) int { return (utf8.RuneCountInString(s) + 3) / 4 }

// roleWord renders a turn's role for the prompt. An unspecified role never reaches
// here: it is refused at the handler, because attributing a statement to the wrong
// speaker changes what is worth remembering about it.
func roleWord(r agentpb.TurnRole) string {
	switch r {
	case agentpb.TurnRole_TURN_ROLE_USER:
		return "user"
	case agentpb.TurnRole_TURN_ROLE_ASSISTANT:
		return "assistant"
	case agentpb.TurnRole_TURN_ROLE_SYSTEM:
		return "system"
	case agentpb.TurnRole_TURN_ROLE_TOOL:
		return "tool"
	}
	return "unknown"
}
