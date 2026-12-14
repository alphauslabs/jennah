package cognition

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/bedrockruntime"
	"github.com/aws/aws-sdk-go-v2/service/bedrockruntime/types"
	"github.com/aws/smithy-go"
)

// fakeConverse replays a scripted sequence of responses, recording each request.
type fakeConverse struct {
	steps []func(context.Context) (*bedrockruntime.ConverseOutput, error)
	calls []*bedrockruntime.ConverseInput
	opts  []bedrockruntime.Options
}

func (f *fakeConverse) Converse(ctx context.Context, in *bedrockruntime.ConverseInput, opts ...func(*bedrockruntime.Options)) (*bedrockruntime.ConverseOutput, error) {
	var o bedrockruntime.Options
	o.RetryMaxAttempts = 3
	for _, fn := range opts {
		fn(&o)
	}
	f.opts = append(f.opts, o)
	f.calls = append(f.calls, in)
	step := f.steps[0]
	if len(f.steps) > 1 {
		f.steps = f.steps[1:]
	}
	return step(ctx)
}

func answer(text, stop string, in, out int32) func(context.Context) (*bedrockruntime.ConverseOutput, error) {
	return func(context.Context) (*bedrockruntime.ConverseOutput, error) {
		o := &bedrockruntime.ConverseOutput{
			StopReason: types.StopReason(stop),
			Usage:      &types.TokenUsage{InputTokens: aws.Int32(in), OutputTokens: aws.Int32(out)},
		}
		msg := types.Message{Role: types.ConversationRoleAssistant}
		if text != "" {
			msg.Content = []types.ContentBlock{
				&types.ContentBlockMemberReasoningContent{},
				&types.ContentBlockMemberText{Value: text},
			}
		}
		o.Output = &types.ConverseOutputMemberMessage{Value: msg}
		return o, nil
	}
}

func apiErr(code string, fault smithy.ErrorFault) func(context.Context) (*bedrockruntime.ConverseOutput, error) {
	return func(context.Context) (*bedrockruntime.ConverseOutput, error) {
		return nil, &smithy.GenericAPIError{Code: code, Message: code + " from the customer's account", Fault: fault}
	}
}

var byoEndpoint = Endpoint{
	Provider:        ProviderBedrock,
	AWSRegion:       "ap-southeast-5",
	Model:           "global.anthropic.claude-sonnet-5-5",
	MaxOutputTokens: DefaultClaudeMaxOutputTokens,
}

func formationRequest() GenerateRequest {
	return GenerateRequest{System: "extract", Prompt: "[0] user: hi", Schema: extractSchema, Temperature: 0}
}

func TestBedrockRequestShape(t *testing.T) {
	f := &fakeConverse{steps: []func(context.Context) (*bedrockruntime.ConverseOutput, error){answer(`{"facts":[],"relationships":[]}`, "end_turn", 10, 5)}}
	m := NewBedrockModel(f, time.Minute)
	ep := byoEndpoint
	ep.ThinkingLevel = ThinkingMedium
	if _, err := m.Generate(context.Background(), ep, formationRequest()); err != nil {
		t.Fatalf("generate: %v", err)
	}
	in := f.calls[0]
	if aws.ToString(in.ModelId) != ep.Model {
		t.Errorf("model %q", aws.ToString(in.ModelId))
	}
	// Sonnet 5.5 refuses any temperature, 0 included.
	if in.InferenceConfig.Temperature != nil {
		t.Errorf("temperature sent: %v", *in.InferenceConfig.Temperature)
	}
	if got := aws.ToInt32(in.InferenceConfig.MaxTokens); got != DefaultClaudeMaxOutputTokens {
		t.Errorf("maxTokens %d", got)
	}
	if got := aws.ToString(in.OutputConfig.Effort); got != ThinkingMedium {
		t.Errorf("effort %q, want %q", got, ThinkingMedium)
	}
	js := in.OutputConfig.TextFormat.Structure.(*types.OutputFormatStructureMemberJsonSchema).Value
	if !strings.Contains(aws.ToString(js.Schema), `"additionalProperties":false`) {
		t.Errorf("schema not translated: %s", aws.ToString(js.Schema))
	}
	if len(in.System) != 1 {
		t.Errorf("system prompt not sent separately: %+v", in.System)
	}
	// The SDK's retryer is off, so the single retry is the only one.
	if f.opts[0].RetryMaxAttempts != 1 {
		t.Errorf("SDK retries left on: %d", f.opts[0].RetryMaxAttempts)
	}

	// An empty level sends no effort, so the model's own default applies.
	f2 := &fakeConverse{steps: f.steps}
	if _, err := NewBedrockModel(f2, time.Minute).Generate(context.Background(), byoEndpoint, formationRequest()); err != nil {
		t.Fatalf("generate: %v", err)
	}
	if f2.calls[0].OutputConfig.Effort != nil {
		t.Errorf("effort sent for an empty level: %q", *f2.calls[0].OutputConfig.Effort)
	}
}

func TestBedrockResponseMapping(t *testing.T) {
	for _, tc := range []struct {
		name     string
		step     func(context.Context) (*bedrockruntime.ConverseOutput, error)
		wantErr  error
		wantText string // substring of the error, when wantErr is nil and an error is expected
		wantOK   bool
		calls    int
		usage    bool
	}{
		{name: "answer", step: answer(`{"facts":[]}`, "end_turn", 100, 40), wantOK: true, calls: 1, usage: true},
		{name: "output bound", step: answer("", "max_tokens", 100, 400), wantErr: ErrOutputBound, calls: 1, usage: true},
		{name: "guardrail", step: answer("", "guardrail_intervened", 100, 3), wantText: "blocked", calls: 1, usage: true},
		{name: "content filtered", step: answer("", "content_filtered", 100, 3), wantText: "blocked", calls: 1, usage: true},
		{name: "refusal", step: answer("", "refusal", 100, 3), wantText: "blocked", calls: 1, usage: true},
		{name: "no content", step: answer("", "end_turn", 100, 3), wantText: "no content", calls: 1, usage: true},
		{name: "access denied", step: apiErr("AccessDeniedException", smithy.FaultClient), wantErr: ErrModelAccessDenied, calls: 1},
		{name: "model id invalid", step: apiErr("ValidationException", smithy.FaultClient), wantErr: ErrModelRejected, calls: 1},
		{name: "model retired", step: apiErr("ResourceNotFoundException", smithy.FaultClient), wantErr: ErrModelRejected, calls: 1},
		{name: "throttled twice", step: apiErr("ThrottlingException", smithy.FaultClient), wantErr: ErrModelUnavailable, calls: 2},
		{name: "server fault twice", step: apiErr("SomethingNew", smithy.FaultServer), wantErr: ErrModelUnavailable, calls: 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := &fakeConverse{steps: []func(context.Context) (*bedrockruntime.ConverseOutput, error){tc.step}}
			resp, err := NewBedrockModel(f, time.Minute).Generate(context.Background(), byoEndpoint, formationRequest())
			if len(f.calls) != tc.calls {
				t.Errorf("calls = %d, want %d", len(f.calls), tc.calls)
			}
			switch {
			case tc.wantOK:
				if err != nil {
					t.Fatalf("err = %v", err)
				}
				if string(resp.JSON) != `{"facts":[]}` {
					t.Errorf("JSON %s", resp.JSON)
				}
			case tc.wantErr != nil:
				if !errors.Is(err, tc.wantErr) {
					t.Fatalf("err = %v, want %v", err, tc.wantErr)
				}
			default:
				if err == nil || !strings.Contains(err.Error(), tc.wantText) {
					t.Fatalf("err = %v, want one mentioning %q", err, tc.wantText)
				}
			}
			// A response the model returned was billed, so its usage comes back
			// with every rejection of it.
			if tc.usage && (resp.PromptTokens != 100 || resp.OutputTokens == 0) {
				t.Errorf("usage not returned: %+v", resp)
			}
			if err != nil && tc.wantErr != nil && tc.wantErr != ErrOutputBound && !strings.Contains(err.Error(), byoEndpoint.Model) {
				t.Errorf("error does not name the model: %v", err)
			}
		})
	}
}

func TestBedrockRetriesOnceThenSucceeds(t *testing.T) {
	f := &fakeConverse{steps: []func(context.Context) (*bedrockruntime.ConverseOutput, error){
		apiErr("ThrottlingException", smithy.FaultClient),
		answer(`{"facts":[]}`, "end_turn", 1, 1),
	}}
	if _, err := NewBedrockModel(f, time.Minute).Generate(context.Background(), byoEndpoint, formationRequest()); err != nil {
		t.Fatalf("err = %v", err)
	}
	if len(f.calls) != 2 {
		t.Errorf("calls = %d, want 2", len(f.calls))
	}
}

// TestBedrockDeadlineIsTheBound pins that running out of time is reported as the
// deadline, which the handler names with the region's bound, and not as the
// provider being unavailable.
func TestBedrockDeadlineIsTheBound(t *testing.T) {
	f := &fakeConverse{steps: []func(context.Context) (*bedrockruntime.ConverseOutput, error){
		func(ctx context.Context) (*bedrockruntime.ConverseOutput, error) {
			<-ctx.Done()
			return nil, ctx.Err()
		},
	}}
	ep := byoEndpoint
	ep.Timeout = 20 * time.Millisecond
	_, err := NewBedrockModel(f, time.Minute).Generate(context.Background(), ep, formationRequest())
	if !errors.Is(err, context.DeadlineExceeded) || errors.Is(err, ErrModelUnavailable) {
		t.Fatalf("err = %v, want the deadline and not unavailable", err)
	}
}

// TestBedrockCredentialFailureIsNotRetried covers the role chain failing before
// any call reaches Bedrock: the credentials provider raises ErrModelAccessDenied,
// which a retry would only repeat.
func TestBedrockCredentialFailureIsNotRetried(t *testing.T) {
	f := &fakeConverse{steps: []func(context.Context) (*bedrockruntime.ConverseOutput, error){
		func(context.Context) (*bedrockruntime.ConverseOutput, error) {
			return nil, errors.Join(errors.New("assume role"), ErrModelAccessDenied)
		},
	}}
	_, err := NewBedrockModel(f, time.Minute).Generate(context.Background(), byoEndpoint, formationRequest())
	if !errors.Is(err, ErrModelAccessDenied) || len(f.calls) != 1 {
		t.Fatalf("err = %v after %d calls", err, len(f.calls))
	}
}

func TestProbeFormationModelSteps(t *testing.T) {
	for _, c := range []struct {
		name string
		step func(context.Context) (*bedrockruntime.ConverseOutput, error)
		want string
	}{
		{"usable", answer(`{"facts":[{"text":"The user moved to Lisbon."}],"relationships":[]}`, "end_turn", 10, 10), ""},
		{"access", apiErr("AccessDeniedException", smithy.FaultClient), ProbeStepAccess},
		{"model", apiErr("ValidationException", smithy.FaultClient), ProbeStepModel},
		{"throttled", apiErr("ThrottlingException", smithy.FaultClient), ProbeStepModel},
		{"cut off", answer("", "max_tokens", 10, 64), ProbeStepAnswer},
		{"not the schema", answer(`not json`, "end_turn", 10, 3), ProbeStepAnswer},
		{"empty items", answer(`{"facts":[{"text":""}],"relationships":[]}`, "end_turn", 10, 3), ProbeStepAnswer},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := &fakeConverse{steps: []func(context.Context) (*bedrockruntime.ConverseOutput, error){c.step}}
			step, err := ProbeFormationModel(context.Background(), NewBedrockModel(f, time.Minute), byoEndpoint)
			if step != c.want || (c.want == "") != (err == nil) {
				t.Fatalf("step %q err %v, want step %q", step, err, c.want)
			}
		})
	}
}

// TestBedrockAccessDeniedHook: a refusal for access tells the credentials' owner,
// and nothing else does.
func TestBedrockAccessDeniedHook(t *testing.T) {
	for _, c := range []struct {
		code  string
		fault smithy.ErrorFault
		want  int
	}{
		{"AccessDeniedException", smithy.FaultClient, 1},
		{"UnrecognizedClientException", smithy.FaultClient, 1},
		{"ThrottlingException", smithy.FaultClient, 0},
		{"ValidationException", smithy.FaultClient, 0},
	} {
		denied := 0
		f := &fakeConverse{steps: []func(context.Context) (*bedrockruntime.ConverseOutput, error){apiErr(c.code, c.fault)}}
		m := NewBedrockModel(f, time.Minute).OnAccessDenied(func() { denied++ })
		_, _ = m.Generate(context.Background(), byoEndpoint, formationRequest())
		if denied != c.want {
			t.Errorf("%s: hook called %d time(s), want %d", c.code, denied, c.want)
		}
	}
}
