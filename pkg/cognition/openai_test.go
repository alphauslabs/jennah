package cognition

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

type fakeChatCompletions struct {
	calls     [][]byte
	responses []struct {
		status int
		body   []byte
		err    error
	}
}

func (f *fakeChatCompletions) Create(_ context.Context, body []byte) (int, []byte, error) {
	f.calls = append(f.calls, append([]byte(nil), body...))
	idx := len(f.calls) - 1
	if idx >= len(f.responses) {
		idx = len(f.responses) - 1
	}
	r := f.responses[idx]
	return r.status, r.body, r.err
}

func TestBYOEndpointOpenAICompatible(t *testing.T) {
	ep, err := BYOEndpoint(BYOSpec{
		Provider:      ProviderOpenAICompatible,
		OpenAIBaseURL: " http://agentgateway:3000/v1/ ",
		Model:         " gpt-4.1-mini ",
		ThinkingLevel: ThinkingLow,
	}, time.Minute)
	if err != nil {
		t.Fatalf("BYOEndpoint: %v", err)
	}
	if ep.BaseURL != "http://agentgateway:3000/v1" {
		t.Errorf("BaseURL = %q, want trailing slash trimmed", ep.BaseURL)
	}
	if ep.QualifiedModel() != "openai_compat:agentgateway:3000/gpt-4.1-mini" {
		t.Errorf("QualifiedModel = %q", ep.QualifiedModel())
	}

	for name, rawURL := range map[string]string{
		"empty":       "",
		"non-http":    "ftp://example.com/v1",
		"no host":     "https:///v1",
		"credentials": "https://user:pass@api.openai.com/v1",
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := BYOEndpoint(BYOSpec{
				Provider:      ProviderOpenAICompatible,
				OpenAIBaseURL: rawURL,
				Model:         "gpt-4.1-mini",
			}, time.Minute); !errors.Is(err, ErrInvalidBYOSpec) {
				t.Fatalf("BYOEndpoint(%q) = %v, want ErrInvalidBYOSpec", rawURL, err)
			}
		})
	}
}

func TestOpenAIModelGenerateSuccessAndSchema(t *testing.T) {
	var gotAuth, gotPath string
	var gotBody openAIChatRequest
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		gotPath = r.URL.Path
		raw, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(raw, &gotBody)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{
			"choices": [{"finish_reason": "stop", "message": {"content": "{\"facts\":[{\"text\":\"Lives in Lisbon\"}],\"relationships\":[]}"}}],
			"usage": {"prompt_tokens": 120, "completion_tokens": 45}
		}`))
	}))
	defer srv.Close()

	ep, err := BYOEndpoint(BYOSpec{
		Provider:        ProviderOpenAICompatible,
		OpenAIBaseURL:   srv.URL + "/v1",
		Model:           "gpt-4.1-mini",
		ThinkingLevel:   ThinkingMedium,
		MaxOutputTokens: 2048,
	}, 5*time.Second)
	if err != nil {
		t.Fatal(err)
	}

	model := NewOpenAIModel(NewOpenAIChatCompletions(ep.BaseURL, "sk-test-secret", srv.Client()), 0)
	resp, err := model.Generate(context.Background(), ep, GenerateRequest{
		System: "sys prompt",
		Prompt: "user prompt",
		Schema: extractSchema,
	})
	if err != nil {
		t.Fatalf("Generate: %v", err)
	}
	if gotPath != "/v1/chat/completions" {
		t.Errorf("path = %q, want /v1/chat/completions", gotPath)
	}
	if gotAuth != "Bearer sk-test-secret" {
		t.Errorf("Authorization = %q, want Bearer sk-test-secret", gotAuth)
	}
	if gotBody.Model != "gpt-4.1-mini" || gotBody.MaxCompletionTokens != 2048 || gotBody.ReasoningEffort != "medium" {
		t.Errorf("unexpected request body: %+v", gotBody)
	}
	if gotBody.ResponseFormat == nil || gotBody.ResponseFormat.Type != "json_schema" || gotBody.ResponseFormat.JSONSchema == nil || !gotBody.ResponseFormat.JSONSchema.Strict {
		t.Errorf("missing strict json_schema response_format: %+v", gotBody.ResponseFormat)
	}
	if resp.PromptTokens != 120 || resp.OutputTokens != 45 || resp.FinishReason != "stop" {
		t.Errorf("unexpected resp metadata: %+v", resp)
	}
	if !strings.Contains(string(resp.JSON), "Lives in Lisbon") {
		t.Errorf("unexpected JSON: %s", resp.JSON)
	}

	// Keyless endpoint must not send an Authorization header.
	gotAuth = ""
	keyless := NewOpenAIModel(NewOpenAIChatCompletions(ep.BaseURL, "", srv.Client()), 0)
	if _, err := keyless.Generate(context.Background(), ep, GenerateRequest{Prompt: "hi", Schema: extractSchema}); err != nil {
		t.Fatalf("keyless Generate: %v", err)
	}
	if gotAuth != "" {
		t.Errorf("keyless call sent Authorization = %q, want empty", gotAuth)
	}
}

func TestOpenAIModelErrorClassificationAndRetry(t *testing.T) {
	ep := Endpoint{
		Provider:        ProviderOpenAICompatible,
		BaseURL:         "http://agentgateway:3000/v1",
		Model:           "gpt-4.1-mini",
		MaxOutputTokens: 1024,
	}
	req := GenerateRequest{Prompt: "hi", Schema: extractSchema}

	t.Run("401 access denied without retry", func(t *testing.T) {
		fc := &fakeChatCompletions{responses: []struct {
			status int
			body   []byte
			err    error
		}{{status: 401, body: []byte(`{"error":{"type":"invalid_api_key","message":"bad key"}}`)}}}
		_, err := NewOpenAIModel(fc, time.Second).Generate(context.Background(), ep, req)
		if !errors.Is(err, ErrModelAccessDenied) || len(fc.calls) != 1 {
			t.Fatalf("err=%v calls=%d, want ErrModelAccessDenied and 1 call", err, len(fc.calls))
		}
	})

	t.Run("404 rejected without retry", func(t *testing.T) {
		fc := &fakeChatCompletions{responses: []struct {
			status int
			body   []byte
			err    error
		}{{status: 404, body: []byte(`{"error":{"type":"invalid_request_error","message":"model not found"}}`)}}}
		_, err := NewOpenAIModel(fc, time.Second).Generate(context.Background(), ep, req)
		if !errors.Is(err, ErrModelRejected) || len(fc.calls) != 1 {
			t.Fatalf("err=%v calls=%d, want ErrModelRejected and 1 call", err, len(fc.calls))
		}
	})

	t.Run("429 retries once and succeeds", func(t *testing.T) {
		fc := &fakeChatCompletions{responses: []struct {
			status int
			body   []byte
			err    error
		}{
			{status: 429, body: []byte(`{"error":{"type":"rate_limit_error","message":"slow down"}}`)},
			{status: 200, body: []byte(`{"choices":[{"finish_reason":"stop","message":{"content":"{\"facts\":[],\"relationships\":[]}"}}]}`)},
		}}
		_, err := NewOpenAIModel(fc, time.Second).Generate(context.Background(), ep, req)
		if err != nil || len(fc.calls) != 2 {
			t.Fatalf("err=%v calls=%d, want nil and 2 calls", err, len(fc.calls))
		}
	})

	t.Run("500 twice maps to ErrModelUnavailable", func(t *testing.T) {
		fc := &fakeChatCompletions{responses: []struct {
			status int
			body   []byte
			err    error
		}{{status: 500, body: []byte(`internal error`)}}}
		_, err := NewOpenAIModel(fc, time.Second).Generate(context.Background(), ep, req)
		if !errors.Is(err, ErrModelUnavailable) || len(fc.calls) != 2 {
			t.Fatalf("err=%v calls=%d, want ErrModelUnavailable and 2 calls", err, len(fc.calls))
		}
	})

	t.Run("finish_reason length maps to ErrOutputBound", func(t *testing.T) {
		fc := &fakeChatCompletions{responses: []struct {
			status int
			body   []byte
			err    error
		}{{status: 200, body: []byte(`{"choices":[{"finish_reason":"length","message":{"content":"{\"facts\":"}}]}`)}}}
		_, err := NewOpenAIModel(fc, time.Second).Generate(context.Background(), ep, req)
		if !errors.Is(err, ErrOutputBound) {
			t.Fatalf("err=%v, want ErrOutputBound", err)
		}
	})

	t.Run("refusal maps to ErrModelRefused", func(t *testing.T) {
		fc := &fakeChatCompletions{responses: []struct {
			status int
			body   []byte
			err    error
		}{{status: 200, body: []byte(`{"choices":[{"finish_reason":"stop","message":{"refusal":"policy"}}]}`)}}}
		_, err := NewOpenAIModel(fc, time.Second).Generate(context.Background(), ep, req)
		if !errors.Is(err, ErrModelRefused) {
			t.Fatalf("err=%v, want ErrModelRefused", err)
		}
	})
}
