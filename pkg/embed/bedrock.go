package embed

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	awsconfig "github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/service/bedrockruntime"
)

// InvokeModelAPI is the single Bedrock Runtime method used by BedrockClient.
type InvokeModelAPI interface {
	InvokeModel(ctx context.Context, params *bedrockruntime.InvokeModelInput, optFns ...func(*bedrockruntime.Options)) (*bedrockruntime.InvokeModelOutput, error)
}

// BedrockConfig configures an Amazon Bedrock text-embedding client.
type BedrockConfig struct {
	Region             string
	Model              string
	ExpectedDimensions int
	Timeout            time.Duration
	API                InvokeModelAPI // optional override for tests
}

// BedrockClient invokes Amazon Titan Text Embeddings (v1/v2) or Cohere Embed
// (v3/v4) models via bedrockruntime.InvokeModel.
type BedrockClient struct {
	api                InvokeModelAPI
	model              string
	expectedDimensions int
	timeout            time.Duration
}

var _ Client = (*BedrockClient)(nil)

// NewBedrockClient builds a Bedrock embedding client using ambient AWS IAM
// credentials when cfg.API is nil.
func NewBedrockClient(ctx context.Context, cfg BedrockConfig) (*BedrockClient, error) {
	model := strings.TrimSpace(cfg.Model)
	if model == "" {
		return nil, fmt.Errorf("embed: bedrock requires model")
	}
	api := cfg.API
	if api == nil {
		region := strings.TrimSpace(cfg.Region)
		if region == "" {
			return nil, fmt.Errorf("embed: bedrock requires AWS region")
		}
		awsCfg, err := awsconfig.LoadDefaultConfig(ctx, awsconfig.WithRegion(region))
		if err != nil {
			return nil, fmt.Errorf("embed: load ambient AWS credentials for region %q: %w", region, err)
		}
		api = bedrockruntime.NewFromConfig(awsCfg)
	}
	timeout := cfg.Timeout
	if timeout <= 0 {
		timeout = DefaultTimeout
	}
	return &BedrockClient{
		api:                api,
		model:              model,
		expectedDimensions: cfg.ExpectedDimensions,
		timeout:            timeout,
	}, nil
}

func (c *BedrockClient) EmbedDocument(ctx context.Context, content string) (Result, error) {
	return c.invoke(ctx, content, "search_document")
}

func (c *BedrockClient) EmbedQuery(ctx context.Context, query string) ([]float32, error) {
	res, err := c.invoke(ctx, query, "search_query")
	if err != nil {
		return nil, err
	}
	return res.Values, nil
}

func (c *BedrockClient) invoke(ctx context.Context, text, cohereInputType string) (Result, error) {
	ctx, cancel := context.WithTimeout(ctx, c.timeout)
	defer cancel()

	var reqBody []byte
	var err error
	isCohere := strings.HasPrefix(c.model, "cohere.")
	switch {
	case isCohere:
		reqBody, err = json.Marshal(map[string]any{
			"texts":      []string{text},
			"input_type": cohereInputType,
			"truncate":   "END",
		})
	case strings.Contains(c.model, "titan-embed-text-v2"):
		m := map[string]any{
			"inputText": text,
			"normalize": true,
		}
		if c.expectedDimensions > 0 {
			m["dimensions"] = c.expectedDimensions
		}
		reqBody, err = json.Marshal(m)
	default:
		reqBody, err = json.Marshal(map[string]any{
			"inputText": text,
		})
	}
	if err != nil {
		return Result{}, fmt.Errorf("embed: marshal bedrock payload: %w", err)
	}

	out, err := c.api.InvokeModel(ctx, &bedrockruntime.InvokeModelInput{
		ModelId:     aws.String(c.model),
		ContentType: aws.String("application/json"),
		Accept:      aws.String("application/json"),
		Body:        reqBody,
	})
	if err != nil {
		return Result{}, fmt.Errorf("embed: bedrock InvokeModel %q: %w", c.model, err)
	}

	if isCohere {
		return c.parseCohereResponse(out.Body)
	}
	return c.parseTitanResponse(out.Body)
}

func (c *BedrockClient) parseTitanResponse(raw []byte) (Result, error) {
	var parsed struct {
		Embedding           []float32 `json:"embedding"`
		InputTextTokenCount int64     `json:"inputTextTokenCount"`
	}
	if err := json.Unmarshal(raw, &parsed); err != nil {
		return Result{}, fmt.Errorf("embed: decode bedrock Titan response: %w", err)
	}
	if err := validateWidth(parsed.Embedding, c.expectedDimensions, c.model); err != nil {
		return Result{}, err
	}
	return Result{Values: parsed.Embedding, TokenCount: parsed.InputTextTokenCount}, nil
}

func (c *BedrockClient) parseCohereResponse(raw []byte) (Result, error) {
	var parsed struct {
		Embeddings json.RawMessage `json:"embeddings"`
	}
	if err := json.Unmarshal(raw, &parsed); err != nil {
		return Result{}, fmt.Errorf("embed: decode bedrock Cohere response: %w", err)
	}
	// Cohere v3 returns `embeddings: [[...]]`; v4 returns `embeddings: {"float": [[...]]}`.
	var vecs [][]float32
	if err := json.Unmarshal(parsed.Embeddings, &vecs); err != nil {
		var typed struct {
			Float [][]float32 `json:"float"`
		}
		if err2 := json.Unmarshal(parsed.Embeddings, &typed); err2 != nil {
			return Result{}, fmt.Errorf("embed: decode bedrock Cohere embeddings: %w", err)
		}
		vecs = typed.Float
	}
	if len(vecs) == 0 {
		return Result{}, fmt.Errorf("embed: bedrock Cohere returned no embeddings")
	}
	if err := validateWidth(vecs[0], c.expectedDimensions, c.model); err != nil {
		return Result{}, err
	}
	return Result{Values: vecs[0]}, nil
}
