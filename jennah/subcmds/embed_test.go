package subcmds

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/alphauslabs/jennah/pkg/embed"
)

type stubEmbedClient struct {
	vec []float32
}

func (s stubEmbedClient) EmbedDocument(_ context.Context, _ string) (embed.Result, error) {
	return embed.Result{Values: s.vec, TokenCount: 5}, nil
}

func (s stubEmbedClient) EmbedQuery(_ context.Context, _ string) ([]float32, error) {
	return s.vec, nil
}

func TestBuildEmbedRouterAndProbes(t *testing.T) {
	var gotKey string
	var gotDims int
	r, err := buildEmbedRouter(context.Background(), []embedSpec{{
		scope:          "dataPlane.regions[us-east-1]",
		dbPath:         "postgres",
		provider:       "openai_compatible",
		baseURL:        "http://ollama:11434/v1",
		model:          "bge-m3",
		apiKeyRef:      "env://EMBED_KEY",
		dims:           1024,
		sendDimensions: true,
	}}, embedderBuilders{
		resolveSecret: func(_ context.Context, ref string) ([]byte, error) {
			return []byte("secret-" + ref + "\n"), nil
		},
		newOpenAI: func(cfg embed.OpenAIConfig) (embed.Client, error) {
			gotKey = cfg.APIKey
			gotDims = cfg.ExpectedDimensions
			return stubEmbedClient{vec: []float32{0.1, 0.2}}, nil
		},
		probe: func(context.Context, embed.Client) error { return nil },
	})
	if err != nil {
		t.Fatalf("buildEmbedRouter: %v", err)
	}
	if gotKey != "secret-env://EMBED_KEY" || gotDims != 1024 {
		t.Fatalf("key=%q dims=%d", gotKey, gotDims)
	}
	res, err := (embed.AgentAdapter{Router: r}).EmbedDocument(context.Background(), "postgres", "hello")
	if err != nil || len(res.Values) != 2 {
		t.Fatalf("AgentAdapter = %+v, %v", res, err)
	}

	// Dimension mismatch on startup probe must fail fatally.
	_, err = buildEmbedRouter(context.Background(), []embedSpec{{
		scope:    "dataPlane.regions[us-east-1]",
		dbPath:   "postgres",
		provider: "bedrock",
		location: "us-east-1",
		model:    "amazon.titan-embed-text-v2:0",
		dims:     3072,
	}}, embedderBuilders{
		newBedrock: func(context.Context, embed.BedrockConfig) (embed.Client, error) {
			return stubEmbedClient{}, nil
		},
		probe: func(context.Context, embed.Client) error {
			return fmt.Errorf("%w: got 1024, want 3072", embed.ErrDimensionMismatch)
		},
	})
	if !errors.Is(err, embed.ErrDimensionMismatch) {
		t.Fatalf("dimension mismatch err = %v, want ErrDimensionMismatch", err)
	}

	// Transient probe failure warns but still wires the embedder.
	r2, err := buildEmbedRouter(context.Background(), []embedSpec{{
		scope:    "dataPlane.regions[us-east-1]",
		dbPath:   "postgres",
		provider: "bedrock",
		location: "us-east-1",
		model:    "amazon.titan-embed-text-v2:0",
		dims:     1024,
	}}, embedderBuilders{
		newBedrock: func(context.Context, embed.BedrockConfig) (embed.Client, error) {
			return stubEmbedClient{vec: []float32{1}}, nil
		},
		probe: func(context.Context, embed.Client) error {
			return errors.New("connection refused")
		},
	})
	if err != nil || r2 == nil {
		t.Fatalf("transient probe failed startup: r=%v err=%v", r2, err)
	}
}
