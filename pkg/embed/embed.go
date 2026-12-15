// Package embed provides pure-Go server-side text embedding clients for
// storage backends without in-database model inference (such as PostgreSQL
// and YugabyteDB).
//
// Supported providers:
//   - openai_compatible: POST <baseURL>/embeddings (Ollama, Hugging Face TEI,
//     vLLM, SGLang, agentgateway, OpenAI, Voyage, and compatible endpoints).
//   - bedrock: Amazon Bedrock InvokeModel using ambient AWS IAM credentials
//     (Titan Text Embeddings V1/V2 and Cohere Embed v3/v4).
package embed

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/alphauslabs/jennah/pkg/agentstore"
	"github.com/alphauslabs/jennah/pkg/dsstore"
)

// Provider identifies an external text-embedding backend.
type Provider string

const (
	ProviderOpenAICompatible Provider = "openai_compatible"
	ProviderBedrock          Provider = "bedrock"
)

// DefaultTimeout bounds one embedding API call when no explicit timeout is set.
const DefaultTimeout = 30 * time.Second

// ErrDimensionMismatch is returned when an embedding provider returns a vector
// whose length differs from the region or location's configured width.
var ErrDimensionMismatch = errors.New("embed: vector dimension mismatch")

// NormalizeProvider parses a configured embeddingProvider name.
func NormalizeProvider(raw string) (Provider, error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "openai_compatible", "openai-compatible", "openai_compat":
		return ProviderOpenAICompatible, nil
	case string(ProviderBedrock):
		return ProviderBedrock, nil
	}
	return "", fmt.Errorf("embed: embeddingProvider %q is not %q or %q", raw, ProviderOpenAICompatible, ProviderBedrock)
}

// Result is the output of embedding a document string.
type Result struct {
	Values     []float32
	Truncated  bool
	TokenCount int64
}

// Client generates embeddings for documents and search queries.
type Client interface {
	EmbedDocument(ctx context.Context, content string) (Result, error)
	EmbedQuery(ctx context.Context, query string) ([]float32, error)
}

func validateWidth(vec []float32, expected int, model string) error {
	if len(vec) == 0 {
		return fmt.Errorf("embed: model %q returned an empty embedding vector", model)
	}
	if expected > 0 && len(vec) != expected {
		return fmt.Errorf("%w: model %q returned %d dimensions, expected %d",
			ErrDimensionMismatch, model, len(vec), expected)
	}
	return nil
}

// Probe verifies that c can produce an embedding matching expectedDimensions.
// Callers can treat errors.Is(err, ErrDimensionMismatch) as a fatal config
// mismatch while logging transient connectivity errors as warnings.
func Probe(ctx context.Context, c Client, timeout time.Duration) error {
	if timeout <= 0 {
		timeout = 10 * time.Second
	}
	pctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	_, err := c.EmbedQuery(pctx, "dimension check")
	return err
}

// Router dispatches EmbedDocument and EmbedQuery calls by dbPath to the
// configured Client for that database, implementing both agentstore.Embedder
// and dsstore.Embedder.
type Router struct {
	byDB     map[string]Client
	fallback Client
}

// NewRouter creates a Router keyed by dbPath. When only one Client is present,
// it is also used as fallback for callers that omit dbPath.
func NewRouter(byDB map[string]Client) *Router {
	cp := make(map[string]Client, len(byDB))
	var only Client
	for k, v := range byDB {
		if v == nil {
			continue
		}
		cp[k] = v
		only = v
	}
	r := &Router{byDB: cp}
	if len(cp) == 1 {
		r.fallback = only
	}
	return r
}

func (r *Router) clientFor(dbPath string) (Client, error) {
	if r == nil {
		return nil, errors.New("embed: no embedding provider configured")
	}
	if c, ok := r.byDB[dbPath]; ok {
		return c, nil
	}
	if r.fallback != nil {
		return r.fallback, nil
	}
	return nil, fmt.Errorf("embed: no embedding provider configured for database %q", dbPath)
}

// AgentAdapter adapts Router to agentstore.Embedder.
type AgentAdapter struct{ Router *Router }

var _ agentstore.Embedder = AgentAdapter{}

func (a AgentAdapter) EmbedDocument(ctx context.Context, dbPath, content string) (agentstore.EmbedResult, error) {
	c, err := a.Router.clientFor(dbPath)
	if err != nil {
		return agentstore.EmbedResult{}, err
	}
	res, err := c.EmbedDocument(ctx, content)
	if err != nil {
		return agentstore.EmbedResult{}, err
	}
	return agentstore.EmbedResult{
		Values:     res.Values,
		Truncated:  res.Truncated,
		TokenCount: res.TokenCount,
	}, nil
}

func (a AgentAdapter) EmbedQuery(ctx context.Context, dbPath, query string) ([]float32, error) {
	c, err := a.Router.clientFor(dbPath)
	if err != nil {
		return nil, err
	}
	return c.EmbedQuery(ctx, query)
}

// DatasetAdapter adapts Router to dsstore.Embedder.
type DatasetAdapter struct{ Router *Router }

var _ dsstore.Embedder = DatasetAdapter{}

func (d DatasetAdapter) EmbedDocument(ctx context.Context, dbPath, content string) (dsstore.EmbedResult, error) {
	c, err := d.Router.clientFor(dbPath)
	if err != nil {
		return dsstore.EmbedResult{}, err
	}
	res, err := c.EmbedDocument(ctx, content)
	if err != nil {
		return dsstore.EmbedResult{}, err
	}
	return dsstore.EmbedResult{
		Values:     res.Values,
		Truncated:  res.Truncated,
		TokenCount: res.TokenCount,
	}, nil
}

func (d DatasetAdapter) EmbedQuery(ctx context.Context, dbPath, query string) ([]float32, error) {
	c, err := d.Router.clientFor(dbPath)
	if err != nil {
		return nil, err
	}
	return c.EmbedQuery(ctx, query)
}
