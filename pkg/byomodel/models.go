package byomodel

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"sync"
	"time"

	"github.com/alphauslabs/jennah/pkg/aesgcm"
	"github.com/alphauslabs/jennah/pkg/cognition"
	"github.com/aws/aws-sdk-go-v2/aws"
	awsconfig "github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/service/bedrockruntime"
	"github.com/hashicorp/golang-lru/simplelru"
)

// ErrProviderNotConfigured reports a provider this deployment has no identity
// configuration for (design D12). Callers map it to FailedPrecondition "not
// available on this deployment", and a formation of an enterprise whose model names
// that provider fails with it: it is never re-routed to the platform's model.
var ErrProviderNotConfigured = errors.New("byomodel: this provider is not available on this deployment")

// Target is what reaching one enterprise's model needs: who the enterprise is,
// which identity to call as, and which version of its configuration this is.
type Target struct {
	EnterpriseID string
	Provider     cognition.Provider
	// Bedrock: the customer role and the enterprise's external ID.
	RoleARN    string
	ExternalID string
	AWSRegion  string
	// Vertex: the enterprise's dedicated service account.
	ServiceAccountEmail string
	// Anthropic: the numbered secret version the row pins, which a formation's
	// model is built from. APIKey is set instead only by a probe at set time, which
	// checks a key before anything is stored, and Build then never reads Secret
	// Manager.
	AnthropicSecretVersion string
	APIKey                 string
	// OpenAI-compatible: base URL and optional encrypted API key ciphertext.
	// At probe time, APIKey may be set directly instead of OpenAIKeyCiphertext.
	OpenAIBaseURL       string
	OpenAIKeyCiphertext []byte
	// Version changes on every set of the enterprise's model, so a cached model
	// built for an earlier configuration is never used for a later one.
	Version int64
}

// DefaultModelCacheSize bounds how many enterprises' models are held at once. An
// evicted enterprise costs one client build (and one role assumption or token
// mint) on its next formation.
const DefaultModelCacheSize = 512

// Models builds and caches the cognition.Model each enterprise's formations call.
type Models struct {
	bedrock          *BedrockBroker
	ambientBedrock   bool
	vertex           *VertexIdentities
	anthropic        *AnthropicKeys
	openAICompatible bool
	openAISealKey    []byte

	// Constructors, replaced in tests.
	newBedrock        func(region string, creds aws.CredentialsProvider) cognition.ConverseAPI
	newAmbientBedrock func(ctx context.Context, region string) (cognition.ConverseAPI, error)
	newVertex         func(ctx context.Context, email string) (*http.Client, error)
	newAnthropic      func(apiKey string) cognition.MessagesAPI
	newOpenAI         func(baseURL, apiKey string) cognition.ChatCompletionsAPI

	mu    sync.Mutex
	cache *simplelru.LRU // modelKey -> cognition.Model
}

type modelKey struct {
	enterpriseID string
	version      int64
}

// NewModels builds the cache. Any provider may be nil, which is how a deployment
// without that provider's configuration says so.
func NewModels(bedrock *BedrockBroker, vertex *VertexIdentities, anthropic *AnthropicKeys, size int) (*Models, error) {
	cache, err := simplelru.NewLRU(size, nil)
	if err != nil {
		return nil, fmt.Errorf("byomodel: model cache: %w", err)
	}
	m := &Models{bedrock: bedrock, vertex: vertex, anthropic: anthropic, cache: cache}
	m.newAnthropic = func(apiKey string) cognition.MessagesAPI { return cognition.NewAnthropicMessages(apiKey) }
	m.newBedrock = func(region string, creds aws.CredentialsProvider) cognition.ConverseAPI {
		return bedrockruntime.NewFromConfig(aws.Config{Region: region, Credentials: creds})
	}
	m.newAmbientBedrock = func(ctx context.Context, region string) (cognition.ConverseAPI, error) {
		cfg, err := awsconfig.LoadDefaultConfig(ctx, awsconfig.WithRegion(region))
		if err != nil {
			return nil, fmt.Errorf("%w: load ambient AWS credentials: %v", cognition.ErrModelAccessDenied, err)
		}
		return bedrockruntime.NewFromConfig(cfg), nil
	}
	m.newOpenAI = func(baseURL, apiKey string) cognition.ChatCompletionsAPI {
		return cognition.NewOpenAIChatCompletions(baseURL, apiKey, nil)
	}
	if vertex != nil {
		m.newVertex = vertex.HTTPClient
	}
	return m, nil
}

// SetBedrockAmbient enables or disables ambient AWS IAM credentials (IRSA, EKS
// Pod Identity, ECS task role, or EC2 instance profile) for Bedrock models
// configured with an empty role_arn.
func (m *Models) SetBedrockAmbient(enabled bool) {
	if m == nil {
		return
	}
	m.ambientBedrock = enabled
}

// BedrockAmbientEnabled reports whether Bedrock formation models may omit
// role_arn and authenticate with the serving process's ambient AWS IAM role.
func (m *Models) BedrockAmbientEnabled() bool {
	return m != nil && m.ambientBedrock
}

// SetOpenAICompatible enables or disables OpenAI-compatible formation model
// endpoints. sealKey is an optional 32-byte AES-256 key used to encrypt and
// decrypt per-enterprise bearer API keys at rest; when empty, only keyless
// endpoints (such as in-VPC agentgateway or Ollama) can be saved.
func (m *Models) SetOpenAICompatible(enabled bool, sealKey []byte) {
	if m == nil {
		return
	}
	m.openAICompatible = enabled
	if len(sealKey) > 0 {
		m.openAISealKey = append([]byte(nil), sealKey...)
	} else {
		m.openAISealKey = nil
	}
}

func openAIKeyAAD(enterpriseID string) []byte {
	return []byte("jennah/byo-openai-key/v1:" + enterpriseID)
}

// SealOpenAIKey encrypts apiKey under the deployment's seal key, bound to
// enterpriseID via AEAD associated data so ciphertexts cannot be moved across
// enterprises.
func (m *Models) SealOpenAIKey(enterpriseID, apiKey string) ([]byte, error) {
	if m == nil || !m.openAICompatible {
		return nil, fmt.Errorf("%w: %s", ErrProviderNotConfigured, cognition.ProviderOpenAICompatible)
	}
	if len(m.openAISealKey) == 0 {
		return nil, errors.New("byomodel: openai api key encryption key is not configured on this deployment")
	}
	return aesgcm.Encrypt(m.openAISealKey, []byte(apiKey), openAIKeyAAD(enterpriseID))
}

func (m *Models) openOpenAIKey(enterpriseID string, ciphertext []byte) (string, error) {
	if len(ciphertext) == 0 {
		return "", nil
	}
	if len(m.openAISealKey) == 0 {
		return "", fmt.Errorf("%w: openai api key decryption key is not configured", cognition.ErrModelAccessDenied)
	}
	plain, err := aesgcm.Decrypt(m.openAISealKey, ciphertext, openAIKeyAAD(enterpriseID))
	if err != nil {
		return "", fmt.Errorf("%w: decrypt stored openai api key: %v", cognition.ErrModelAccessDenied, err)
	}
	return string(plain), nil
}

// Configured reports whether this deployment can reach models of provider p.
func (m *Models) Configured(p cognition.Provider) bool {
	if m == nil {
		return false
	}
	switch p {
	case cognition.ProviderBedrock:
		return m.bedrock != nil || m.ambientBedrock
	case cognition.ProviderVertex:
		return m.vertex != nil
	case cognition.ProviderAnthropic:
		return m.anthropic != nil
	case cognition.ProviderOpenAICompatible:
		return m.openAICompatible
	}
	return false
}

// AnthropicKeys is the custody of enterprises' Claude API keys, nil when the
// Anthropic provider is not configured.
func (m *Models) AnthropicKeys() *AnthropicKeys {
	if m == nil {
		return nil
	}
	return m.anthropic
}

// BedrockPrincipal is the AWS principal a customer's role must trust, empty when
// Bedrock is not configured.
func (m *Models) BedrockPrincipal() string {
	if m == nil || m.bedrock == nil {
		return ""
	}
	return m.bedrock.Principal()
}

// EnsureServiceAccount creates (or finds) the enterprise's dedicated Vertex
// service account and returns its email.
func (m *Models) EnsureServiceAccount(ctx context.Context, enterpriseID string) (string, error) {
	if m == nil || m.vertex == nil {
		return "", fmt.Errorf("%w: %s", ErrProviderNotConfigured, cognition.ProviderVertex)
	}
	return m.vertex.Ensure(ctx, enterpriseID)
}

// AddAnthropicKey stores key as a new version of the enterprise's key secret and
// returns the version's name.
func (m *Models) AddAnthropicKey(ctx context.Context, enterpriseID, key string) (string, error) {
	if m == nil || m.anthropic == nil {
		return "", fmt.Errorf("%w: %s", ErrProviderNotConfigured, cognition.ProviderAnthropic)
	}
	return m.anthropic.Add(ctx, enterpriseID, key)
}

// ReleaseAnthropicKeys destroys every version of the enterprise's key secret other
// than keep, or deletes the secret when keep is empty. A deployment without the
// provider holds no keys, so there is nothing to release.
func (m *Models) ReleaseAnthropicKeys(ctx context.Context, enterpriseID, keep string) error {
	if m == nil || m.anthropic == nil {
		return nil
	}
	if keep == "" {
		return m.anthropic.Delete(ctx, enterpriseID)
	}
	return m.anthropic.DestroyExcept(ctx, enterpriseID, keep)
}

// SweepAnthropicKeys runs the key sweep (AnthropicKeys.Sweep). A deployment
// without the provider has nothing to sweep.
func (m *Models) SweepAnthropicKeys(ctx context.Context, named map[string]string, now time.Time) (KeySweep, error) {
	if m == nil || m.anthropic == nil {
		return KeySweep{}, nil
	}
	return m.anthropic.Sweep(ctx, named, now)
}

// For returns the model to call for t, building it on first use for that
// enterprise and configuration version.
//
// Uncached builds are what the probe at set time uses (see Build): a model that
// has not been saved has no version yet, and caching it would let a configuration
// that failed its probe be reached by the next formation.
func (m *Models) For(ctx context.Context, t Target) (cognition.Model, error) {
	k := modelKey{t.EnterpriseID, t.Version}
	m.mu.Lock()
	if v, ok := m.cache.Get(k); ok {
		m.mu.Unlock()
		return v.(cognition.Model), nil
	}
	m.mu.Unlock()

	model, err := m.Build(ctx, t)
	if err != nil {
		return nil, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	// Another formation may have built it meanwhile; either copy is equivalent, and
	// keeping the first keeps one credentials cache per enterprise.
	if v, ok := m.cache.Get(k); ok {
		return v.(cognition.Model), nil
	}
	m.cache.Add(k, model)
	return model, nil
}

// Build constructs t's model without caching it.
func (m *Models) Build(ctx context.Context, t Target) (cognition.Model, error) {
	if !m.Configured(t.Provider) {
		return nil, fmt.Errorf("%w: %s", ErrProviderNotConfigured, t.Provider)
	}
	switch t.Provider {
	case cognition.ProviderBedrock:
		if t.RoleARN == "" {
			if !m.ambientBedrock {
				return nil, fmt.Errorf("%w: bedrock role_arn is required on this deployment", cognition.ErrModelAccessDenied)
			}
			cl, err := m.newAmbientBedrock(ctx, t.AWSRegion)
			if err != nil {
				return nil, err
			}
			return cognition.NewBedrockModel(cl, 0), nil
		}
		if m.bedrock == nil {
			return nil, fmt.Errorf("%w: cross-account bedrock role_arn is not enabled on this deployment", cognition.ErrModelAccessDenied)
		}
		creds := m.bedrock.Credentials(t.EnterpriseID, t.RoleARN, t.ExternalID)
		// A refusal drops the cached credentials, so a deleted role fails as itself
		// and a recreated one works on the next call rather than after the cached
		// session expires.
		return cognition.NewBedrockModel(m.newBedrock(t.AWSRegion, creds), 0).OnAccessDenied(creds.Invalidate), nil
	case cognition.ProviderAnthropic:
		key := t.APIKey
		if key == "" {
			// The ONE read of the key per configuration version per node: For caches
			// the model under (enterprise, Version), and a set bumps Version.
			//
			// A read that fails is the access step (design, risks): the platform could
			// not obtain the enterprise's credential. It is never re-routed.
			k, err := m.anthropic.Access(ctx, t.EnterpriseID, t.AnthropicSecretVersion)
			if err != nil {
				return nil, fmt.Errorf("%w: read the stored API key: %v", cognition.ErrModelAccessDenied, err)
			}
			key = k
		}
		return cognition.NewAnthropicModel(m.newAnthropic(key), 0), nil
	case cognition.ProviderOpenAICompatible:
		key := t.APIKey
		if key == "" && len(t.OpenAIKeyCiphertext) > 0 {
			k, err := m.openOpenAIKey(t.EnterpriseID, t.OpenAIKeyCiphertext)
			if err != nil {
				return nil, err
			}
			key = k
		}
		return cognition.NewOpenAIModel(m.newOpenAI(t.OpenAIBaseURL, key), 0), nil
	default:
		hc, err := m.newVertex(ctx, t.ServiceAccountEmail)
		if err != nil {
			return nil, err
		}
		return cognition.NewVertexModelWithClient(hc, 0), nil
	}
}
