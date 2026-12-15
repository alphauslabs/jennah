package subcmds

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/alphauslabs/jennah/jennah/app"
	"github.com/alphauslabs/jennah/pkg/authstore"
	"github.com/alphauslabs/jennah/pkg/cognition"
	"github.com/alphauslabs/jennah/pkg/entitlements"
	"github.com/alphauslabs/jennah/pkg/secrets"
	awsconfig "github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/service/bedrockruntime"
)

type platformModelBuilders struct {
	resolveSecret func(ctx context.Context, ref string) ([]byte, error)
	newVertex     func(ctx context.Context) (cognition.Model, error)
	newOpenAI     func(baseURL, apiKey string) cognition.Model
	newBedrock    func(ctx context.Context, region string) (cognition.Model, error)
	newAnthropic  func(apiKey string) cognition.Model
}

func defaultPlatformModelBuilders() platformModelBuilders {
	return platformModelBuilders{
		resolveSecret: secrets.Resolve,
		newVertex: func(ctx context.Context) (cognition.Model, error) {
			return cognition.NewVertexModel(ctx, 0)
		},
		newOpenAI: func(baseURL, apiKey string) cognition.Model {
			return cognition.NewOpenAIModel(cognition.NewOpenAIChatCompletions(baseURL, apiKey, nil), 0)
		},
		newBedrock: func(ctx context.Context, region string) (cognition.Model, error) {
			cfg, err := awsconfig.LoadDefaultConfig(ctx, awsconfig.WithRegion(region))
			if err != nil {
				return nil, fmt.Errorf("load ambient AWS credentials for region %q: %w", region, err)
			}
			return cognition.NewBedrockModel(bedrockruntime.NewFromConfig(cfg), 0), nil
		},
		newAnthropic: func(apiKey string) cognition.Model {
			return cognition.NewAnthropicModel(cognition.NewAnthropicMessages(apiKey), 0)
		},
	}
}

// platformFormationModel dispatches Generate calls to the per-endpoint
// cognition.Model constructed for each configured data-plane region.
type platformFormationModel struct {
	byEndpoint map[string]cognition.Model
}

func (m *platformFormationModel) Generate(ctx context.Context, ep cognition.Endpoint, req cognition.GenerateRequest) (cognition.GenerateResponse, error) {
	target, ok := m.byEndpoint[ep.QualifiedModel()]
	if !ok {
		return cognition.GenerateResponse{}, fmt.Errorf("memory formation: no platform model wired for %s", ep.QualifiedModel())
	}
	return target.Generate(ctx, ep, req)
}

// buildPlatformFormationModel constructs the platform-default cognition.Model
// covering every region registered in reg. Vertex-only deployments build a
// single VertexModel; deployments configuring openai_compatible, bedrock, or
// anthropic regions build the corresponding provider clients (resolving any
// generativeAPIKey secret references) and route by endpoint.
func buildPlatformFormationModel(ctx context.Context, cfg app.Config, reg *cognition.Registry) (cognition.Model, error) {
	return buildPlatformFormationModelWith(ctx, cfg, reg, defaultPlatformModelBuilders())
}

func buildPlatformFormationModelWith(ctx context.Context, cfg app.Config, reg *cognition.Registry, b platformModelBuilders) (cognition.Model, error) {
	regions := reg.Regions()
	if len(regions) == 0 {
		return nil, nil
	}

	var vertexModel cognition.Model
	byEndpoint := make(map[string]cognition.Model, len(regions))
	allVertex := true

	for _, id := range regions {
		ep, err := reg.For(id)
		if err != nil {
			return nil, fmt.Errorf("region %s: %w", id, err)
		}
		var rc *app.RegionConfig
		if cfg.DataPlane != nil {
			rc = cfg.DataPlane.Regions[id]
		}
		var m cognition.Model
		switch ep.Provider {
		case "", cognition.ProviderVertex:
			if vertexModel == nil {
				vertexModel, err = b.newVertex(ctx)
				if err != nil {
					return nil, err
				}
			}
			m = vertexModel
		case cognition.ProviderOpenAICompatible:
			allVertex = false
			var apiKey string
			if rc != nil && strings.TrimSpace(rc.GenerativeAPIKey) != "" {
				raw, err := b.resolveSecret(ctx, strings.TrimSpace(rc.GenerativeAPIKey))
				if err != nil {
					return nil, fmt.Errorf("region %s: resolve generativeAPIKey: %w", id, err)
				}
				apiKey = strings.TrimSpace(string(raw))
			}
			m = b.newOpenAI(ep.BaseURL, apiKey)
		case cognition.ProviderBedrock:
			allVertex = false
			m, err = b.newBedrock(ctx, ep.AWSRegion)
			if err != nil {
				return nil, fmt.Errorf("region %s: %w", id, err)
			}
		case cognition.ProviderAnthropic:
			allVertex = false
			if rc == nil || strings.TrimSpace(rc.GenerativeAPIKey) == "" {
				return nil, fmt.Errorf("region %s: generativeAPIKey is required for anthropic", id)
			}
			raw, err := b.resolveSecret(ctx, strings.TrimSpace(rc.GenerativeAPIKey))
			if err != nil {
				return nil, fmt.Errorf("region %s: resolve generativeAPIKey: %w", id, err)
			}
			apiKey := strings.TrimSpace(string(raw))
			if apiKey == "" {
				return nil, fmt.Errorf("region %s: resolved generativeAPIKey is empty", id)
			}
			m = b.newAnthropic(apiKey)
		default:
			return nil, fmt.Errorf("region %s: unsupported generative provider %q", id, ep.Provider)
		}
		byEndpoint[ep.QualifiedModel()] = m
	}

	if allVertex && vertexModel != nil {
		return vertexModel, nil
	}
	return &platformFormationModel{byEndpoint: byEndpoint}, nil
}

// unmeteredAuthResolver wraps an authstore.Backend on self-hosted OSS
// deployments so API keys and deferred re-authorization always resolve with
// full enterprise-tier entitlements and no trial expiry.
type unmeteredAuthResolver struct {
	authstore.Backend
}

func (u unmeteredAuthResolver) ResolveAPIKey(ctx context.Context, keyHash string, now time.Time) (*authstore.ResolvedAPIKey, error) {
	rk, err := u.Backend.ResolveAPIKey(ctx, keyHash, now)
	if err != nil || rk == nil {
		return rk, err
	}
	cp := *rk
	cp.Tier = entitlements.TierEnterprise
	cp.TrialEndsAt = time.Time{}
	return &cp, nil
}

func (u unmeteredAuthResolver) ResolveAPIKeyByID(ctx context.Context, keyID string, now time.Time) (*authstore.ResolvedAPIKey, error) {
	rk, err := u.Backend.ResolveAPIKeyByID(ctx, keyID, now)
	if err != nil || rk == nil {
		return rk, err
	}
	cp := *rk
	cp.Tier = entitlements.TierEnterprise
	cp.TrialEndsAt = time.Time{}
	return &cp, nil
}

func (u unmeteredAuthResolver) EntitlementFor(_ context.Context, _ string) (authstore.EnterpriseEntitlement, error) {
	return authstore.EnterpriseEntitlement{Tier: entitlements.TierEnterprise}, nil
}
