package cognition

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/golang/glog"
)

const openAIMaxResponseBytes = 8 << 20

// ChatCompletionsAPI is the single OpenAI-compatible endpoint operation
// OpenAIModel uses: POST <base_url>/chat/completions. An interface so tests
// drive every status code, finish reason, and error without a live endpoint.
type ChatCompletionsAPI interface {
	Create(ctx context.Context, body []byte) (statusCode int, respBody []byte, err error)
}

// NewOpenAIChatCompletions builds a production ChatCompletionsAPI client for
// baseURL with an optional bearer apiKey. Environment variables such as
// OPENAI_API_KEY and OPENAI_BASE_URL are never consulted, matching
// NewAnthropicMessages's credential-isolation guarantee.
func NewOpenAIChatCompletions(baseURL, apiKey string, client *http.Client) ChatCompletionsAPI {
	if client == nil {
		client = &http.Client{}
	}
	return &httpChatCompletions{
		endpoint: strings.TrimRight(baseURL, "/") + "/chat/completions",
		apiKey:   apiKey,
		client:   client,
	}
}

type httpChatCompletions struct {
	endpoint string
	apiKey   string
	client   *http.Client
}

func (c *httpChatCompletions) Create(ctx context.Context, body []byte) (int, []byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.endpoint, bytes.NewReader(body))
	if err != nil {
		return 0, nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	if c.apiKey != "" {
		req.Header.Set("Authorization", "Bearer "+c.apiKey)
	}
	resp, err := c.client.Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, openAIMaxResponseBytes))
	if err != nil {
		return resp.StatusCode, nil, err
	}
	return resp.StatusCode, raw, nil
}

// OpenAIModel calls an OpenAI-compatible /chat/completions endpoint with
// structured JSON Schema output (for example, agentgateway, vLLM, SGLang,
// Ollama, or OpenAI).
type OpenAIModel struct {
	client  ChatCompletionsAPI
	timeout time.Duration
}

var _ Model = (*OpenAIModel)(nil)

// NewOpenAIModel wraps a ChatCompletionsAPI client. timeout <= 0 uses
// DefaultModelTimeout.
func NewOpenAIModel(client ChatCompletionsAPI, timeout time.Duration) *OpenAIModel {
	if timeout <= 0 {
		timeout = DefaultModelTimeout
	}
	return &OpenAIModel{client: client, timeout: timeout}
}

func (m *OpenAIModel) boundFor(ep Endpoint) time.Duration {
	if ep.Timeout > 0 {
		return ep.Timeout
	}
	return m.timeout
}

// Generate sends one chat completion request with a single retry on 429, 5xx,
// or transport errors, matching BedrockModel and AnthropicModel.
func (m *OpenAIModel) Generate(ctx context.Context, ep Endpoint, req GenerateRequest) (GenerateResponse, error) {
	ctx, cancel := context.WithTimeout(ctx, m.boundFor(ep))
	defer cancel()

	body, err := chatCompletionsBody(ep, req)
	if err != nil {
		return GenerateResponse{}, err
	}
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
		glog.Warningf("cognition: openai-compatible call to %s failed (%v); retrying once", ep.QualifiedModel(), err)
	}
	if lastRetryable(lastErr) {
		return last, fmt.Errorf("%w: %v", ErrModelUnavailable, lastErr)
	}
	return last, lastErr
}

func (m *OpenAIModel) once(ctx context.Context, ep Endpoint, body []byte) (GenerateResponse, bool, error) {
	start := time.Now()
	statusCode, raw, err := m.client.Create(ctx, body)
	elapsed := time.Since(start)
	if err != nil {
		glog.Warningf("[openai] chat/completions %s: abandoned after %v: %v", ep.QualifiedModel(), elapsed, err)
		return GenerateResponse{}, true, retryableErr{fmt.Errorf("cognition: openai-compatible call to %s: %w", ep.QualifiedModel(), err)}
	}
	if statusCode < 200 || statusCode >= 300 {
		cerr, retryable := classifyOpenAIError(ep, statusCode, raw)
		glog.Infof("[openai] chat/completions %s: latency=%v status=%d", ep.QualifiedModel(), elapsed, statusCode)
		if retryable {
			return GenerateResponse{}, true, retryableErr{cerr}
		}
		return GenerateResponse{}, false, cerr
	}
	resp, perr := parseChatCompletion(ep, raw)
	glog.Infof("[openai] chat/completions %s: latency=%v status=ok out=%d finish=%s",
		ep.QualifiedModel(), elapsed, resp.OutputTokens, resp.FinishReason)
	return resp, false, perr
}

type openAIChatRequest struct {
	Model               string                `json:"model"`
	Messages            []openAIChatMessage   `json:"messages"`
	MaxCompletionTokens int                   `json:"max_completion_tokens,omitempty"`
	ReasoningEffort     string                `json:"reasoning_effort,omitempty"`
	ResponseFormat      *openAIResponseFormat `json:"response_format,omitempty"`
}

type openAIChatMessage struct {
	Role    string `json:"role"`
	Content string `json:"content"`
}

type openAIResponseFormat struct {
	Type       string            `json:"type"`
	JSONSchema *openAIJSONSchema `json:"json_schema,omitempty"`
}

type openAIJSONSchema struct {
	Name   string          `json:"name"`
	Strict bool            `json:"strict"`
	Schema json.RawMessage `json:"schema"`
}

func chatCompletionsBody(ep Endpoint, req GenerateRequest) ([]byte, error) {
	translated, err := claudeSchema(req.Schema)
	if err != nil {
		return nil, err
	}
	msgs := make([]openAIChatMessage, 0, 2)
	if req.System != "" {
		msgs = append(msgs, openAIChatMessage{Role: "system", Content: req.System})
	}
	msgs = append(msgs, openAIChatMessage{Role: "user", Content: req.Prompt})
	maxOut := ep.MaxOutputTokens
	if maxOut <= 0 {
		maxOut = DefaultMaxOutputTokens
	}
	payload := openAIChatRequest{
		Model:               ep.Model,
		Messages:            msgs,
		MaxCompletionTokens: maxOut,
		ReasoningEffort:     ep.ThinkingLevel,
		ResponseFormat: &openAIResponseFormat{
			Type: "json_schema",
			JSONSchema: &openAIJSONSchema{
				Name:   "jennah_formation",
				Strict: true,
				Schema: json.RawMessage(translated),
			},
		},
	}
	return json.Marshal(payload)
}

type openAIChatResponse struct {
	Choices []struct {
		FinishReason string `json:"finish_reason"`
		Message      struct {
			Content string `json:"content"`
			Refusal string `json:"refusal"`
		} `json:"message"`
	} `json:"choices"`
	Usage struct {
		PromptTokens     int `json:"prompt_tokens"`
		CompletionTokens int `json:"completion_tokens"`
	} `json:"usage"`
}

func parseChatCompletion(ep Endpoint, raw []byte) (GenerateResponse, error) {
	var parsed openAIChatResponse
	if err := json.Unmarshal(raw, &parsed); err != nil {
		return GenerateResponse{}, fmt.Errorf("cognition: decode openai-compatible response: %w", err)
	}
	resp := GenerateResponse{
		PromptTokens: parsed.Usage.PromptTokens,
		OutputTokens: parsed.Usage.CompletionTokens,
	}
	if len(parsed.Choices) == 0 {
		return resp, fmt.Errorf("cognition: openai-compatible call to %s returned no choices", ep.QualifiedModel())
	}
	choice := parsed.Choices[0]
	resp.FinishReason = choice.FinishReason
	if choice.Message.Refusal != "" {
		return resp, fmt.Errorf("%w: model %s declined: %s", ErrModelRefused, ep.QualifiedModel(), truncateForError([]byte(choice.Message.Refusal)))
	}
	switch choice.FinishReason {
	case "length":
		return resp, fmt.Errorf("%w (finish_reason %s)", ErrOutputBound, choice.FinishReason)
	case "content_filter":
		return resp, fmt.Errorf("%w: model %s declined (finish_reason content_filter)", ErrModelRefused, ep.QualifiedModel())
	}
	content := strings.TrimSpace(choice.Message.Content)
	if content == "" {
		return resp, fmt.Errorf("cognition: generative call returned no content (finish_reason %s)", choice.FinishReason)
	}
	if choice.FinishReason != "" && choice.FinishReason != "stop" {
		return resp, fmt.Errorf("cognition: generative call finished with %s rather than stop", choice.FinishReason)
	}
	resp.JSON = []byte(content)
	return resp, nil
}

func classifyOpenAIError(ep Endpoint, statusCode int, raw []byte) (error, bool) {
	kind, detail := openAIErrorBody(statusCode, raw)
	switch {
	case statusCode == http.StatusUnauthorized, statusCode == http.StatusForbidden:
		return fmt.Errorf("%w: model %s: %s: %s", ErrModelAccessDenied, ep.QualifiedModel(), kind, detail), false
	case statusCode == http.StatusTooManyRequests, statusCode >= 500:
		return fmt.Errorf("cognition: openai-compatible call to %s: %d %s: %s", ep.QualifiedModel(), statusCode, kind, detail), true
	case statusCode >= 400:
		return fmt.Errorf("%w: model %s: %s: %s", ErrModelRejected, ep.QualifiedModel(), kind, detail), false
	default:
		return fmt.Errorf("cognition: openai-compatible call to %s: %d %s: %s", ep.QualifiedModel(), statusCode, kind, detail), false
	}
}

func openAIErrorBody(statusCode int, raw []byte) (string, string) {
	var body struct {
		Error struct {
			Type    string `json:"type"`
			Code    any    `json:"code"`
			Message string `json:"message"`
		} `json:"error"`
	}
	if json.Unmarshal(raw, &body) == nil && (body.Error.Type != "" || body.Error.Message != "") {
		kind := body.Error.Type
		if kind == "" {
			kind = http.StatusText(statusCode)
		}
		return kind, truncateForError([]byte(body.Error.Message))
	}
	return http.StatusText(statusCode), truncateForError(raw)
}
