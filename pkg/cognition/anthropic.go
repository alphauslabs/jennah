package cognition

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/anthropics/anthropic-sdk-go"
	"github.com/anthropics/anthropic-sdk-go/option"
	"github.com/golang/glog"
)

// ErrModelRefused: the model answered by declining the request (a Claude
// `refusal`). It is the answer step, and a formation that meets it fails naming the
// enterprise's model and the refusal, with nothing written and no other model
// called (add-byo-anthropic-formation-model, "A Claude refusal is not re-served by
// another model").
var ErrModelRefused = errors.New("the model declined the request")

// MessagesAPI is the one Claude API operation AnthropicModel uses: a streamed
// Messages call, accumulated into the final message. An interface so tests drive
// every stop reason and error without a key, and so the request a test inspects is
// exactly the one the production client would send.
//
// On error the message may be non-nil and partial: a stream that failed after it
// began has already been billed for what it produced.
type MessagesAPI interface {
	Stream(ctx context.Context, params anthropic.MessageNewParams) (*anthropic.Message, error)
}

// NewAnthropicMessages builds the production MessagesAPI over one API key.
//
// WithoutEnvironmentDefaults is load-bearing. Without it the SDK reads
// ANTHROPIC_BASE_URL, ANTHROPIC_AUTH_TOKEN, ANTHROPIC_CUSTOM_HEADERS and profile
// files from the serving process's environment, so a variable set for some other
// purpose could send a customer's key to another host, or add the platform's own
// credential to a call that must be made as the customer alone. This client is
// configured by its arguments and nothing else.
//
// The SDK's retries are off: Generate's single retry is the only one, as on
// Bedrock.
func NewAnthropicMessages(apiKey string, opts ...option.RequestOption) MessagesAPI {
	base := []option.RequestOption{
		option.WithoutEnvironmentDefaults(),
		option.WithAPIKey(apiKey),
		option.WithMaxRetries(0),
	}
	return anthropicMessages{c: anthropic.NewClient(append(base, opts...)...)}
}

type anthropicMessages struct{ c anthropic.Client }

// Stream sends the request streamed rather than as one response: with a 32,000-
// token bound a non-streamed request risks the SDK's long-request guard and
// idle-connection drops, and the accumulated stream is the same final message.
func (a anthropicMessages) Stream(ctx context.Context, p anthropic.MessageNewParams) (*anthropic.Message, error) {
	st := a.c.Messages.NewStreaming(ctx, p)
	defer st.Close()
	var msg anthropic.Message
	started := false
	for st.Next() {
		started = true
		if err := msg.Accumulate(st.Current()); err != nil {
			return &msg, err
		}
	}
	if err := st.Err(); err != nil {
		if !started {
			return nil, err
		}
		return &msg, err
	}
	return &msg, nil
}

// AnthropicModel calls the Claude API's Messages endpoint with structured output,
// with one enterprise's own API key (add-byo-anthropic-formation-model).
//
// ONE PER ENTERPRISE, like BedrockModel: its client holds that enterprise's key, so
// an AnthropicModel can only ever make calls on the account the enterprise
// configured. The key lives only inside the client; this type never sees it.
type AnthropicModel struct {
	client  MessagesAPI
	timeout time.Duration
}

var _ Model = (*AnthropicModel)(nil)

// NewAnthropicModel wraps a Messages client. timeout <= 0 uses DefaultModelTimeout.
func NewAnthropicModel(client MessagesAPI, timeout time.Duration) *AnthropicModel {
	if timeout <= 0 {
		timeout = DefaultModelTimeout
	}
	return &AnthropicModel{client: client, timeout: timeout}
}

func (m *AnthropicModel) boundFor(ep Endpoint) time.Duration {
	if ep.Timeout > 0 {
		return ep.Timeout
	}
	return m.timeout
}

// Generate performs the call with ONE retry, on the same terms as BedrockModel:
// throttling, an overloaded or failing server, or a transport failure is retried
// once; anything else would be refused identically a second time.
func (m *AnthropicModel) Generate(ctx context.Context, ep Endpoint, req GenerateRequest) (GenerateResponse, error) {
	ctx, cancel := context.WithTimeout(ctx, m.boundFor(ep))
	defer cancel()

	params, err := messagesParams(ep, req)
	if err != nil {
		return GenerateResponse{}, err
	}
	var last GenerateResponse
	var lastErr error
	for attempt := 0; attempt < 2; attempt++ {
		resp, retryable, err := m.once(ctx, ep, params)
		if err == nil {
			return resp, nil
		}
		last, lastErr = resp, err
		if !retryable || ctx.Err() != nil {
			break
		}
		glog.Warningf("cognition: anthropic call to %s failed (%v); retrying once", ep.QualifiedModel(), err)
	}
	if lastRetryable(lastErr) {
		return last, fmt.Errorf("%w: %v", ErrModelUnavailable, lastErr)
	}
	return last, lastErr
}

func (m *AnthropicModel) once(ctx context.Context, ep Endpoint, p anthropic.MessageNewParams) (GenerateResponse, bool, error) {
	start := time.Now()
	msg, err := m.client.Stream(ctx, p)
	elapsed := time.Since(start)
	if err != nil {
		// A stream that broke after it began was billed for what it produced.
		var usage GenerateResponse
		if msg != nil {
			usage.PromptTokens, usage.OutputTokens = int(msg.Usage.InputTokens), int(msg.Usage.OutputTokens)
		}
		cerr, retryable := classifyAnthropicError(ep, err)
		var ae *anthropic.Error
		if errors.As(err, &ae) {
			glog.Infof("[anthropic] messages %s: latency=%v status=%d", ep.QualifiedModel(), elapsed, ae.StatusCode)
		} else {
			// Logged with its elapsed time for the reason abandoned() gives.
			glog.Warningf("[anthropic] messages %s: abandoned after %v: %v", ep.QualifiedModel(), elapsed, err)
		}
		if retryable {
			return usage, true, retryableErr{cerr}
		}
		return usage, false, cerr
	}
	resp, perr := parseMessage(ep, msg)
	glog.Infof("[anthropic] messages %s: latency=%v status=ok out=%d finish=%s",
		ep.QualifiedModel(), elapsed, resp.OutputTokens, resp.FinishReason)
	// A response the model returned is not retried, for VertexModel's reason.
	return resp, false, perr
}

// messagesParams builds the request (design D4). Exposed to tests through
// Generate only.
//
// What it does NOT send matters as much as what it does:
//   - no `temperature`: Sonnet 5.5 refuses any value, as on Bedrock;
//   - no `thinking`: current models run adaptive when it is omitted, and effort is
//     the control;
//   - no `fallbacks` and no beta header: a declined request re-served by another
//     model would be a silent model substitution, which the no-fallback rule
//     forbids.
func messagesParams(ep Endpoint, req GenerateRequest) (anthropic.MessageNewParams, error) {
	raw, err := claudeSchema(req.Schema)
	if err != nil {
		return anthropic.MessageNewParams{}, err
	}
	var schema map[string]any
	if err := json.Unmarshal([]byte(raw), &schema); err != nil {
		return anthropic.MessageNewParams{}, fmt.Errorf("cognition: translated schema: %w", err)
	}
	p := anthropic.MessageNewParams{
		Model:     anthropic.Model(ep.Model),
		MaxTokens: int64(ep.MaxOutputTokens),
		Messages:  []anthropic.MessageParam{anthropic.NewUserMessage(anthropic.NewTextBlock(req.Prompt))},
		OutputConfig: anthropic.OutputConfigParam{
			Format: anthropic.JSONOutputFormatParam{Schema: schema},
		},
	}
	if req.System != "" {
		p.System = []anthropic.TextBlockParam{{Text: req.System}}
	}
	// The platform's levels map one to one onto Claude's effort, and an empty level
	// sends none so the model's own default applies (measurement-anthropic.md).
	if ep.ThinkingLevel != "" {
		p.OutputConfig.Effort = anthropic.OutputConfigEffort(ep.ThinkingLevel)
	}
	if ep.InferenceGeo != "" {
		p.InferenceGeo = anthropic.String(ep.InferenceGeo)
	}
	if p.MaxTokens <= 0 {
		// The API requires max_tokens. Every BYO endpoint carries a bound
		// (BYOEndpoint), so this is only an endpoint built some other way.
		p.MaxTokens = DefaultClaudeMaxOutputTokens
	}
	return p, nil
}

// parseMessage extracts the structured answer, returning the usage with every
// rejection because a rejected response was still billed.
func parseMessage(ep Endpoint, msg *anthropic.Message) (GenerateResponse, error) {
	var resp GenerateResponse
	resp.PromptTokens = int(msg.Usage.InputTokens)
	// Includes reasoning (measurement-anthropic.md: an `xhigh` call bounded at 400
	// stopped with output_tokens 400 and only a thinking block), so no separate
	// thinking count is added. output_tokens_details.thinking_tokens is not used:
	// it read 0 on every streamed call, including ones that reasoned.
	resp.OutputTokens = int(msg.Usage.OutputTokens)
	stop := string(msg.StopReason)
	resp.FinishReason = stop
	switch msg.StopReason {
	case anthropic.StopReasonMaxTokens:
		return resp, fmt.Errorf("%w (stop_reason %s)", ErrOutputBound, stop)
	case anthropic.StopReasonRefusal:
		cat := string(msg.StopDetails.Category)
		if cat == "" {
			cat = "unspecified"
		}
		return resp, fmt.Errorf("%w: model %s declined (category %s)", ErrModelRefused, ep.QualifiedModel(), cat)
	}
	var sb strings.Builder
	for _, b := range msg.Content {
		// Text only. A thinking block is reasoning, never the answer.
		if b.Type == "text" {
			sb.WriteString(b.Text)
		}
	}
	text := sb.String()
	if text == "" {
		return resp, fmt.Errorf("cognition: generative call returned no content (stop_reason %s)", stop)
	}
	if msg.StopReason != anthropic.StopReasonEndTurn {
		// A structured answer cut short reads as a shorter valid list at worst.
		return resp, fmt.Errorf("cognition: generative call finished with %s rather than %s", stop, anthropic.StopReasonEndTurn)
	}
	resp.JSON = []byte(text)
	return resp, nil
}

// classifyAnthropicError maps a Messages failure onto the BYO failure classes
// (design D5), reporting whether the single retry should be spent on it.
//
// The provider's message is passed on, truncated, because it describes the
// enterprise's own Anthropic account (a low credit balance, a model its workspace
// may not use). It never carries the key: the API does not echo one, the SDK's
// error string holds only the URL and the response body, and a test asserts it.
func classifyAnthropicError(ep Endpoint, err error) (error, bool) {
	var ae *anthropic.Error
	if !errors.As(err, &ae) {
		// A transport failure or the deadline: the case the retry exists for, and
		// the deadline is then reported as itself by the handler.
		return fmt.Errorf("cognition: anthropic call to %s: %w", ep.QualifiedModel(), err), true
	}
	kind, detail := anthropicErrorBody(ae)
	switch code := ae.StatusCode; {
	case code == http.StatusUnauthorized, code == http.StatusForbidden:
		return fmt.Errorf("%w: model %s: %s: %s", ErrModelAccessDenied, ep.QualifiedModel(), kind, detail), false
	case code == http.StatusTooManyRequests, code >= 500:
		// 529 is `overloaded_error`, the API's own "try again shortly".
		return fmt.Errorf("cognition: anthropic call to %s: %d %s: %s", ep.QualifiedModel(), code, kind, detail), true
	case code >= 400:
		// 404 is a model the API does not serve to this key. Every other 4xx is the
		// model or the account refusing a request whose shape is fixed (an unknown
		// inference geography, a bound above the model's ceiling, a credit balance
		// too low), never a malformed request the caller could fix.
		return fmt.Errorf("%w: model %s: %s: %s", ErrModelRejected, ep.QualifiedModel(), kind, detail), false
	}
	return fmt.Errorf("cognition: anthropic call to %s: %d %s: %s", ep.QualifiedModel(), ae.StatusCode, kind, detail), false
}

// anthropicErrorBody reads the error type and message out of the API's error
// envelope, falling back to the raw body when it is not one.
func anthropicErrorBody(ae *anthropic.Error) (string, string) {
	raw := ae.RawJSON()
	var body struct {
		Error struct {
			Type    string `json:"type"`
			Message string `json:"message"`
		} `json:"error"`
	}
	if json.Unmarshal([]byte(raw), &body) == nil && body.Error.Type != "" {
		return body.Error.Type, truncateForError([]byte(body.Error.Message))
	}
	return http.StatusText(ae.StatusCode), truncateForError([]byte(raw))
}
