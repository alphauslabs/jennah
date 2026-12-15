package subcmds

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/alphauslabs/jennah/jennah/app"
	"github.com/alphauslabs/jennah/pkg/agentstore"
	agentpg "github.com/alphauslabs/jennah/pkg/agentstore/postgres"
	dspg "github.com/alphauslabs/jennah/pkg/dsstore/postgres"
	"github.com/alphauslabs/jennah/pkg/embed"
	"github.com/alphauslabs/jennah/pkg/secrets"
	jstorage "github.com/alphauslabs/jennah/pkg/storage"
	"github.com/golang/glog"
)

type embedSpec struct {
	scope          string
	dbPath         string
	provider       string
	baseURL        string
	location       string
	model          string
	apiKeyRef      string
	dims           int
	sendDimensions bool
}

type embedderBuilders struct {
	resolveSecret func(ctx context.Context, ref string) ([]byte, error)
	newOpenAI     func(cfg embed.OpenAIConfig) (embed.Client, error)
	newBedrock    func(ctx context.Context, cfg embed.BedrockConfig) (embed.Client, error)
	probe         func(ctx context.Context, c embed.Client) error
}

func defaultEmbedderBuilders() embedderBuilders {
	return embedderBuilders{
		resolveSecret: secrets.Resolve,
		newOpenAI: func(cfg embed.OpenAIConfig) (embed.Client, error) {
			return embed.NewOpenAIClient(cfg)
		},
		newBedrock: func(ctx context.Context, cfg embed.BedrockConfig) (embed.Client, error) {
			return embed.NewBedrockClient(ctx, cfg)
		},
		probe: func(ctx context.Context, c embed.Client) error {
			return embed.Probe(ctx, c, 0)
		},
	}
}

func buildEmbedRouter(ctx context.Context, specs []embedSpec, b embedderBuilders) (*embed.Router, error) {
	byDB := make(map[string]embed.Client)
	for _, s := range specs {
		if strings.TrimSpace(s.provider) == "" {
			continue
		}
		prov, err := embed.NormalizeProvider(s.provider)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", s.scope, err)
		}
		dims := s.dims
		if dims <= 0 {
			dims = agentstore.DefaultEmbeddingDimensions
		}
		var cl embed.Client
		switch prov {
		case embed.ProviderOpenAICompatible:
			var apiKey string
			if ref := strings.TrimSpace(s.apiKeyRef); ref != "" {
				raw, err := b.resolveSecret(ctx, ref)
				if err != nil {
					return nil, fmt.Errorf("%s: resolve embeddingAPIKey: %w", s.scope, err)
				}
				apiKey = strings.TrimSpace(string(raw))
			}
			cl, err = b.newOpenAI(embed.OpenAIConfig{
				BaseURL:            s.baseURL,
				Model:              s.model,
				APIKey:             apiKey,
				ExpectedDimensions: dims,
				SendDimensions:     s.sendDimensions,
			})
			if err != nil {
				return nil, fmt.Errorf("%s: %w", s.scope, err)
			}
		case embed.ProviderBedrock:
			cl, err = b.newBedrock(ctx, embed.BedrockConfig{
				Region:             s.location,
				Model:              s.model,
				ExpectedDimensions: dims,
			})
			if err != nil {
				return nil, fmt.Errorf("%s: %w", s.scope, err)
			}
		}
		if b.probe != nil {
			if err := b.probe(ctx, cl); err != nil {
				if errors.Is(err, embed.ErrDimensionMismatch) {
					return nil, fmt.Errorf("%s: startup dimension probe failed: %w", s.scope, err)
				}
				glog.Warningf("embeddings: %s probe failed (%v); embedder wired anyway and will retry per request", s.scope, err)
			}
		}
		db := strings.TrimSpace(s.dbPath)
		if db == "" {
			db = "postgres"
		}
		byDB[db] = cl
	}
	if len(byDB) == 0 {
		return nil, nil
	}
	return embed.NewRouter(byDB), nil
}

// wirePostgresEmbedders constructs and installs configured server-side
// embedders onto the PostgreSQL AgentStore and DatasetStore.
func wirePostgresEmbedders(ctx context.Context, appdata *app.Data, bundle *jstorage.Bundle) {
	b := defaultEmbedderBuilders()

	if appdata.Config.DataPlane != nil {
		var specs []embedSpec
		for _, id := range appdata.Config.DataPlane.RegionIDs() {
			rc := appdata.Config.DataPlane.Regions[id]
			if rc == nil || strings.TrimSpace(rc.EmbeddingProvider) == "" {
				continue
			}
			specs = append(specs, embedSpec{
				scope:          fmt.Sprintf("dataPlane.regions[%s]", id),
				dbPath:         rc.Database,
				provider:       rc.EmbeddingProvider,
				baseURL:        rc.EmbeddingBaseURL,
				location:       rc.EmbeddingLocation,
				model:          rc.EmbeddingModel,
				apiKeyRef:      rc.EmbeddingAPIKey,
				dims:           rc.EmbeddingDimensions,
				sendDimensions: rc.EmbeddingSendDimensions,
			})
		}
		router, err := buildEmbedRouter(ctx, specs, b)
		if err != nil {
			glog.Fatalf("embeddings (agent memory): %v", err)
		}
		if router != nil {
			if pgAgent, ok := bundle.Agent.(*agentpg.Store); ok {
				pgAgent.SetEmbedder(embed.AgentAdapter{Router: router})
				appdata.AgentEmbedderReady = true
				glog.Infof("embeddings: PostgreSQL agent memory embedder ready (%d region(s))", len(specs))
			}
		}
	}

	if appdata.Config.Datastore != nil {
		var specs []embedSpec
		for _, id := range appdata.Config.Datastore.LocationIDs() {
			le := appdata.Config.Datastore.Locations[id]
			if le == nil || strings.TrimSpace(le.EmbeddingProvider) == "" {
				continue
			}
			db := "postgres"
			if len(le.Databases) > 0 && strings.TrimSpace(le.Databases[0]) != "" {
				db = le.Databases[0]
			}
			specs = append(specs, embedSpec{
				scope:          fmt.Sprintf("datastore.locations[%s]", id),
				dbPath:         db,
				provider:       le.EmbeddingProvider,
				baseURL:        le.EmbeddingBaseURL,
				location:       le.EmbeddingLocation,
				model:          le.EmbeddingModel,
				apiKeyRef:      le.EmbeddingAPIKey,
				dims:           le.EmbeddingDimensions,
				sendDimensions: le.EmbeddingSendDimensions,
			})
		}
		router, err := buildEmbedRouter(ctx, specs, b)
		if err != nil {
			glog.Fatalf("embeddings (datastore): %v", err)
		}
		if router != nil {
			if pgDS, ok := bundle.Datasets.(*dspg.Store); ok {
				pgDS.SetEmbedder(embed.DatasetAdapter{Router: router})
				appdata.DatasetEmbedderReady = true
				glog.Infof("embeddings: PostgreSQL datastore embedder ready (%d location(s))", len(specs))
			}
		}
	}
}
