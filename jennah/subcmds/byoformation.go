package subcmds

import (
	"context"
	"crypto/sha256"

	"github.com/alphauslabs/jennah/internal/gcpidtoken"
	"github.com/alphauslabs/jennah/jennah/app"
	"github.com/alphauslabs/jennah/pkg/byomodel"
	"github.com/golang/glog"
)

// newBYOFormationModels builds the per-enterprise formation-model source from the
// `byoFormation` block (add-byo-formation-model, design D12). It always returns a
// source, possibly with neither provider, so the handler has one way to ask "is this
// provider available here".
func newBYOFormationModels(ctx context.Context, cfg app.Config, authStateKey []byte) *byomodel.Models {
	b, err := cfg.ByoFormationSettings()
	if err != nil {
		glog.Fatalf("byo formation: %v", err)
	}
	var broker *byomodel.BedrockBroker
	if b.BedrockBrokerEnabled() {
		broker, err = byomodel.NewBedrockBroker(b.AWSBrokerRoleARN, b.AWSSTSRegion, gcpidtoken.New(b.IDTokenAudience))
		if err != nil {
			glog.Errorf("byo formation: bedrock DISABLED: %v", err)
			broker = nil
		}
	}
	var vertex *byomodel.VertexIdentities
	if b.VertexEnabled() {
		vertex, err = byomodel.NewVertexIdentities(ctx, b.VertexServiceAccountProject)
		if err != nil {
			glog.Errorf("byo formation: vertex DISABLED: %v", err)
			vertex = nil
		}
	}
	var anthropic *byomodel.AnthropicKeys
	if b.AnthropicEnabled() {
		anthropic, err = byomodel.NewAnthropicKeys(ctx, b.AnthropicSecretProject)
		if err != nil {
			glog.Errorf("byo formation: anthropic DISABLED: %v", err)
			anthropic = nil
		}
	}
	models, err := byomodel.NewModels(broker, vertex, anthropic, byomodel.DefaultModelCacheSize)
	if err != nil {
		glog.Fatalf("byo formation: %v", err)
	}
	if b.BedrockAllowAmbientCredentials {
		models.SetBedrockAmbient(true)
	}
	if b.OpenAICompatibleEnabled() {
		var sealKey []byte
		if len(authStateKey) > 0 {
			sum := sha256.Sum256(append([]byte("jennah/byo-openai-key/v1\x00"), authStateKey...))
			sealKey = sum[:]
		}
		models.SetOpenAICompatible(true, sealKey)
	}
	glog.Infof("byo formation: bedrock=%v (ambient=%v) vertex=%v anthropic=%v openai_compat=%v",
		broker != nil || b.BedrockAllowAmbientCredentials, b.BedrockAllowAmbientCredentials,
		vertex != nil, anthropic != nil, b.OpenAICompatibleEnabled())
	return models
}
