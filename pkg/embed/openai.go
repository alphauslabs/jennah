package embed

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

const maxEmbeddingResponseBytes = 16 << 20

// OpenAIConfig configures an OpenAI-compatible /embeddings client.
type OpenAIConfig struct {
	BaseURL            string
	Model              string
	APIKey             string
	ExpectedDimensions int
	// SendDimensions includes `"dimensions": ExpectedDimensions` in the request
	// JSON (for Matryoshka models such as OpenAI text-embedding-3-*). Leave false
	// for runtimes like Ollama or TEI that reject unknown request fields.
	SendDimensions bool
	Timeout        time.Duration
	HTTPClient     *http.Client
}

// OpenAIClient calls POST <BaseURL>/embeddings.
type OpenAIClient struct {
	endpoint           string
	model              string
	apiKey             string
	expectedDimensions int
	sendDimensions     bool
	timeout            time.Duration
	httpClient         *http.Client
}

var _ Client = (*OpenAIClient)(nil)

// NewOpenAIClient constructs an OpenAI-compatible embeddings client.
func NewOpenAIClient(cfg OpenAIConfig) (*OpenAIClient, error) {
	base := strings.TrimRight(strings.TrimSpace(cfg.BaseURL), "/")
	if base == "" {
		return nil, fmt.Errorf("embed: openai_compatible requires baseURL")
	}
	model := strings.TrimSpace(cfg.Model)
	if model == "" {
		return nil, fmt.Errorf("embed: openai_compatible requires model")
	}
	timeout := cfg.Timeout
	if timeout <= 0 {
		timeout = DefaultTimeout
	}
	hc := cfg.HTTPClient
	if hc == nil {
		hc = &http.Client{}
	}
	return &OpenAIClient{
		endpoint:           base + "/embeddings",
		model:              model,
		apiKey:             cfg.APIKey,
		expectedDimensions: cfg.ExpectedDimensions,
		sendDimensions:     cfg.SendDimensions,
		timeout:            timeout,
		httpClient:         hc,
	}, nil
}

type openAIEmbedRequest struct {
	Model      string `json:"model"`
	Input      string `json:"input"`
	Dimensions int    `json:"dimensions,omitempty"`
}

type openAIEmbedResponse struct {
	Data []struct {
		Embedding []float32 `json:"embedding"`
	} `json:"data"`
	Usage struct {
		PromptTokens int64 `json:"prompt_tokens"`
		TotalTokens  int64 `json:"total_tokens"`
	} `json:"usage"`
	Error *struct {
		Message string `json:"message"`
	} `json:"error"`
}

func (c *OpenAIClient) EmbedDocument(ctx context.Context, content string) (Result, error) {
	return c.embed(ctx, content)
}

func (c *OpenAIClient) EmbedQuery(ctx context.Context, query string) ([]float32, error) {
	res, err := c.embed(ctx, query)
	if err != nil {
		return nil, err
	}
	return res.Values, nil
}

func (c *OpenAIClient) embed(ctx context.Context, text string) (Result, error) {
	ctx, cancel := context.WithTimeout(ctx, c.timeout)
	defer cancel()

	payload := openAIEmbedRequest{
		Model: c.model,
		Input: text,
	}
	if c.sendDimensions && c.expectedDimensions > 0 {
		payload.Dimensions = c.expectedDimensions
	}
	body, err := json.Marshal(payload)
	if err != nil {
		return Result{}, fmt.Errorf("embed: marshal request: %w", err)
	}

	var lastErr error
	for attempt := 0; attempt < 2; attempt++ {
		res, retryable, err := c.once(ctx, body)
		if err == nil {
			return res, nil
		}
		lastErr = err
		if !retryable || ctx.Err() != nil {
			break
		}
	}
	return Result{}, lastErr
}

func (c *OpenAIClient) once(ctx context.Context, body []byte) (Result, bool, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.endpoint, bytes.NewReader(body))
	if err != nil {
		return Result{}, false, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	if c.apiKey != "" {
		req.Header.Set("Authorization", "Bearer "+c.apiKey)
	}
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return Result{}, true, fmt.Errorf("embed: request to %s failed: %w", c.endpoint, err)
	}
	defer resp.Body.Close()

	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxEmbeddingResponseBytes))
	if err != nil {
		return Result{}, true, fmt.Errorf("embed: read response from %s: %w", c.endpoint, err)
	}
	if resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode >= 500 {
		return Result{}, true, fmt.Errorf("embed: %s returned HTTP %d: %s", c.endpoint, resp.StatusCode, strings.TrimSpace(string(raw)))
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return Result{}, false, fmt.Errorf("embed: %s returned HTTP %d: %s", c.endpoint, resp.StatusCode, strings.TrimSpace(string(raw)))
	}

	var parsed openAIEmbedResponse
	if err := json.Unmarshal(raw, &parsed); err != nil {
		return Result{}, false, fmt.Errorf("embed: decode response from %s: %w", c.endpoint, err)
	}
	if parsed.Error != nil && parsed.Error.Message != "" {
		return Result{}, false, fmt.Errorf("embed: %s error: %s", c.endpoint, parsed.Error.Message)
	}
	if len(parsed.Data) == 0 {
		return Result{}, false, fmt.Errorf("embed: %s returned no embedding data", c.endpoint)
	}
	vec := parsed.Data[0].Embedding
	if err := validateWidth(vec, c.expectedDimensions, c.model); err != nil {
		return Result{}, false, err
	}
	tokens := parsed.Usage.PromptTokens
	if tokens == 0 {
		tokens = parsed.Usage.TotalTokens
	}
	return Result{Values: vec, TokenCount: tokens}, false, nil
}
