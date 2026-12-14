package cognition

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/bedrockruntime"
	"github.com/aws/aws-sdk-go-v2/service/bedrockruntime/types"
	"github.com/aws/smithy-go"
	"github.com/golang/glog"
)

// The failure classes of a call to an enterprise's own (BYO) model, which the
// formation handler maps onto statuses that name the BYO model (design D8). They
// are classes rather than provider errors because the handler serves Bedrock and
// Vertex alike and must not learn either provider's error vocabulary.
var (
	// ErrModelAccessDenied: the platform could not act as the enterprise toward its
	// model. The role could not be assumed, impersonation was refused, or the
	// identity reached the provider and was refused there.
	ErrModelAccessDenied = errors.New("access to the model was denied")
	// ErrModelRejected: the identity reached the provider and the provider refused
	// the request for this model: not enabled, retired, not a model at all, or a
	// setting (such as the output bound) the model does not accept. The provider's
	// own words go with it and say which.
	ErrModelRejected = errors.New("the provider refused the request for this model")
	// ErrModelUnavailable: the provider throttled or failed, on the call and on its
	// single retry.
	ErrModelUnavailable = errors.New("the model provider is unavailable")
)

// ConverseAPI is the one Bedrock runtime operation BedrockModel uses. An interface
// so tests drive every response and error mapping without an AWS account, and so a
// per-enterprise client (built over that enterprise's assumed-role credentials)
// satisfies it as-is.
type ConverseAPI interface {
	Converse(ctx context.Context, in *bedrockruntime.ConverseInput, opts ...func(*bedrockruntime.Options)) (*bedrockruntime.ConverseOutput, error)
}

// BedrockModel calls Amazon Bedrock's Converse operation with structured output.
//
// ONE PER ENTERPRISE, unlike VertexModel's one per process: its client holds that
// enterprise's assumed-role credentials (design D1, D3), so a BedrockModel can only
// ever reach the account the enterprise configured.
type BedrockModel struct {
	client  ConverseAPI
	timeout time.Duration
	// onDenied is called when a call is refused for access (see OnAccessDenied).
	onDenied func()
}

var _ Model = (*BedrockModel)(nil)

// NewBedrockModel wraps a Converse client. timeout <= 0 uses DefaultModelTimeout.
func NewBedrockModel(client ConverseAPI, timeout time.Duration) *BedrockModel {
	if timeout <= 0 {
		timeout = DefaultModelTimeout
	}
	return &BedrockModel{client: client, timeout: timeout}
}

// DefaultClaudeMaxOutputTokens is the output bound a BYO Claude model's calls are
// held to when the enterprise configured none, on Bedrock and on the Claude API
// alike (add-byo-formation-model design D2b).
//
// Measured 2026-10-12 on Sonnet 5.5 through the global inference profile, on the
// 96-fact probe session (measurement-bedrock.md): the largest finished call was
// 3,553 output tokens at `high` (the model's default) and 7,529 at `xhigh`. 32,000
// is 9x and 4x those, and it stays clear of the empty answer the model gave once
// under a tight 1,500 bound. It is not sized for Claude's `max` effort, which the
// platform does not offer. It is half the 65,536 static ceiling, so an enterprise
// that wants more sets more, and the probe at set time confirms the model accepts
// it.
//
// The Claude API measurement (measurement-anthropic.md) found the same shape: the
// largest finished call was 3,487 at `high` and 5,567 at `xhigh`, so the bound
// carries over unchanged, and the API's own 128,000 ceiling on Sonnet 5.5 is above
// every bound an enterprise can set.
const DefaultClaudeMaxOutputTokens = 32000

// OnAccessDenied registers f to be called whenever a call through this model is
// refused for access, and returns the model.
//
// It exists for the credentials behind the client. A customer can delete or
// replace the role this model reaches them through (deleting the CloudFormation
// stack does both), and credentials cached for the old role are then refused on
// every call until they expire, up to the whole session, even after a role with
// the same ARN is created again. Telling the cache to drop them makes the next
// call assume the role afresh: a deleted role then fails as the access step, and a
// recreated one works on the very next formation.
func (m *BedrockModel) OnAccessDenied(f func()) *BedrockModel {
	m.onDenied = f
	return m
}

func (m *BedrockModel) boundFor(ep Endpoint) time.Duration {
	if ep.Timeout > 0 {
		return ep.Timeout
	}
	return m.timeout
}

// Generate performs the call with ONE retry, on the same terms as VertexModel:
// throttling, a server fault, or a transport failure is retried once; anything else
// would be rejected identically a second time.
//
// The SDK's own retryer is switched off per call, so "one retry" means one rather
// than one of ours multiplied by three of the SDK's, each spending the caller's
// latency on an outage.
func (m *BedrockModel) Generate(ctx context.Context, ep Endpoint, req GenerateRequest) (GenerateResponse, error) {
	ctx, cancel := context.WithTimeout(ctx, m.boundFor(ep))
	defer cancel()

	in, err := converseInput(ep, req)
	if err != nil {
		return GenerateResponse{}, err
	}
	var last GenerateResponse
	var lastErr error
	for attempt := 0; attempt < 2; attempt++ {
		resp, retryable, err := m.once(ctx, ep, in)
		if err == nil {
			return resp, nil
		}
		last, lastErr = resp, err
		if !retryable || ctx.Err() != nil {
			break
		}
		glog.Warningf("cognition: bedrock call to %s failed (%v); retrying once", ep.QualifiedModel(), err)
	}
	if lastRetryable(lastErr) {
		return last, fmt.Errorf("%w: %v", ErrModelUnavailable, lastErr)
	}
	return last, lastErr
}

// retryableErr marks a failure the single retry exists for, so Generate can tell
// after the retry that the provider, not the request, is what failed.
type retryableErr struct{ err error }

func (e retryableErr) Error() string { return e.err.Error() }
func (e retryableErr) Unwrap() error { return e.err }

func lastRetryable(err error) bool {
	var r retryableErr
	// A deadline is not "the provider is unavailable": it is the time bound, which
	// the handler reports as itself.
	return errors.As(err, &r) && !errors.Is(err, context.DeadlineExceeded)
}

func noRetry(o *bedrockruntime.Options) { o.RetryMaxAttempts = 1 }

func (m *BedrockModel) once(ctx context.Context, ep Endpoint, in *bedrockruntime.ConverseInput) (GenerateResponse, bool, error) {
	start := time.Now()
	out, err := m.client.Converse(ctx, in, noRetry)
	elapsed := time.Since(start)
	if err != nil {
		cerr, retryable := classifyConverseError(ep, err)
		if m.onDenied != nil && errors.Is(cerr, ErrModelAccessDenied) {
			m.onDenied()
		}
		var ae smithy.APIError
		if errors.As(err, &ae) {
			glog.Infof("[bedrock] converse %s (%s): latency=%v status=%s", ep.Model, ep.AWSRegion, elapsed, ae.ErrorCode())
		} else {
			// No response at all, logged with its elapsed time on the same terms a
			// completed call is, for the reason abandoned() gives: a latency record
			// that leaves out the calls that ran out of time cannot show a bound is
			// too low.
			glog.Warningf("[bedrock] converse %s (%s): abandoned after %v: %v", ep.Model, ep.AWSRegion, elapsed, err)
		}
		if retryable {
			return GenerateResponse{}, true, retryableErr{cerr}
		}
		return GenerateResponse{}, false, cerr
	}
	resp, perr := parseConverseOutput(out)
	glog.Infof("[bedrock] converse %s (%s): latency=%v status=ok out=%d finish=%s",
		ep.Model, ep.AWSRegion, elapsed, resp.OutputTokens, resp.FinishReason)
	// A response the model returned is not retried, for VertexModel's reason: a
	// second identical prompt has no reason to answer differently.
	return resp, false, perr
}

// converseInput builds the request. Exposed to tests through Generate only.
func converseInput(ep Endpoint, req GenerateRequest) (*bedrockruntime.ConverseInput, error) {
	schema, err := claudeSchema(req.Schema)
	if err != nil {
		return nil, err
	}
	in := &bedrockruntime.ConverseInput{
		ModelId: aws.String(ep.Model),
		Messages: []types.Message{{
			Role:    types.ConversationRoleUser,
			Content: []types.ContentBlock{&types.ContentBlockMemberText{Value: req.Prompt}},
		}},
		// NO TEMPERATURE, whatever the request says. Sonnet 5.5 refuses any
		// temperature, 0 included, with or without thinking (measurement-bedrock.md),
		// so sending the request's 0 would fail every call.
		InferenceConfig: &types.InferenceConfiguration{},
		OutputConfig: &types.OutputConfig{
			TextFormat: &types.OutputFormat{
				Type: types.OutputFormatTypeJsonSchema,
				Structure: &types.OutputFormatStructureMemberJsonSchema{Value: types.JsonSchemaDefinition{
					Name:   aws.String("formation"),
					Schema: aws.String(schema),
				}},
			},
		},
	}
	if req.System != "" {
		in.System = []types.SystemContentBlock{&types.SystemContentBlockMemberText{Value: req.System}}
	}
	if ep.MaxOutputTokens > 0 {
		in.InferenceConfig.MaxTokens = aws.Int32(int32(ep.MaxOutputTokens))
	}
	// The platform's levels map one to one onto Claude's effort, and an empty level
	// sends none so the model's own default applies (design D2). Effort rather than
	// a thinking budget: Sonnet 5.5 refuses budget_tokens.
	if ep.ThinkingLevel != "" {
		in.OutputConfig.Effort = aws.String(ep.ThinkingLevel)
	}
	return in, nil
}

// Stop reasons the formation path distinguishes. "refusal" is not in this SDK's
// enum but is what Claude reports when it declines.
const (
	stopEndTurn = "end_turn"
	stopRefusal = "refusal"
)

// parseConverseOutput extracts the structured answer, returning the usage with
// every rejection because a rejected response was still billed.
func parseConverseOutput(out *bedrockruntime.ConverseOutput) (GenerateResponse, error) {
	var resp GenerateResponse
	if out.Usage != nil {
		resp.PromptTokens = int(aws.ToInt32(out.Usage.InputTokens))
		// Includes reasoning (verified: a 400 bound at xhigh stopped with
		// outputTokens 400 and no answer text), so no separate thinking count is
		// added, unlike Gemini's usageMetadata.
		resp.OutputTokens = int(aws.ToInt32(out.Usage.OutputTokens))
	}
	stop := string(out.StopReason)
	resp.FinishReason = stop
	switch stop {
	case string(types.StopReasonMaxTokens):
		return resp, fmt.Errorf("%w (stopReason %s)", ErrOutputBound, stop)
	case string(types.StopReasonGuardrailIntervened), string(types.StopReasonContentFiltered), stopRefusal:
		// The same rejection a Gemini block is reported as: content the provider
		// declined is a property of what the caller submitted.
		return resp, fmt.Errorf("cognition: generative call blocked (%s)", stop)
	}
	var sb strings.Builder
	if msg, ok := out.Output.(*types.ConverseOutputMemberMessage); ok {
		for _, b := range msg.Value.Content {
			// Text only. Reasoning arrives as its own block type when the model shows
			// it, and is never the answer.
			if t, ok := b.(*types.ContentBlockMemberText); ok {
				sb.WriteString(t.Value)
			}
		}
	}
	text := sb.String()
	if text == "" {
		return resp, fmt.Errorf("cognition: generative call returned no content (stopReason %s)", stop)
	}
	if stop != stopEndTurn {
		// A structured answer cut short reads as a shorter valid list at worst.
		return resp, fmt.Errorf("cognition: generative call finished with %s rather than %s", stop, stopEndTurn)
	}
	resp.JSON = []byte(text)
	return resp, nil
}

// classifyConverseError maps a Converse failure onto the BYO failure classes,
// reporting whether the single retry should be spent on it.
//
// Every message names the model and region, because the caller reading it is an
// enterprise administrator looking at THEIR OWN account, and the provider's own
// words are about that account, so they are passed on (truncated).
func classifyConverseError(ep Endpoint, err error) (error, bool) {
	if errors.Is(err, ErrModelAccessDenied) {
		// Raised by the credentials provider: the role could not be assumed. No
		// call reached Bedrock.
		return err, false
	}
	var ae smithy.APIError
	if !errors.As(err, &ae) {
		// A transport failure or the deadline: the case the retry exists for, and
		// the deadline is then reported as itself by the handler.
		return fmt.Errorf("cognition: bedrock call to %s: %w", ep.QualifiedModel(), err), true
	}
	detail := truncateForError([]byte(ae.ErrorMessage()))
	switch ae.ErrorCode() {
	case "AccessDeniedException", "UnrecognizedClientException", "ExpiredTokenException":
		return fmt.Errorf("%w: model %s in %s: %s", ErrModelAccessDenied, ep.Model, ep.AWSRegion, detail), false
	case "ResourceNotFoundException", "ValidationException":
		// A model id that does not exist, or one that cannot be invoked on demand,
		// is a 400 ValidationException as often as a 404 (measurement-bedrock.md).
		// Every request shape this sends is fixed, so a validation failure is the
		// model or the account refusing it, never a malformed request the caller
		// could fix.
		return fmt.Errorf("%w: model %s in %s: %s", ErrModelRejected, ep.Model, ep.AWSRegion, detail), false
	case "ThrottlingException", "ServiceUnavailableException", "InternalServerException",
		"ModelNotReadyException", "ServiceQuotaExceededException", "ModelTimeoutException":
		return fmt.Errorf("cognition: bedrock call to %s: %s: %s", ep.QualifiedModel(), ae.ErrorCode(), detail), true
	}
	if ae.ErrorFault() == smithy.FaultServer {
		return fmt.Errorf("cognition: bedrock call to %s: %s: %s", ep.QualifiedModel(), ae.ErrorCode(), detail), true
	}
	return fmt.Errorf("cognition: bedrock call to %s: %s: %s", ep.QualifiedModel(), ae.ErrorCode(), detail), false
}
