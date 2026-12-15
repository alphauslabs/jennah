package subcmds

import (
	"context"
	"strings"
	"testing"

	"github.com/alphauslabs/jennah/jennah/app"
	"github.com/alphauslabs/jennah/pkg/cognition"
)

type stubFormationModel struct {
	tag string
}

func (s stubFormationModel) Generate(_ context.Context, ep cognition.Endpoint, _ cognition.GenerateRequest) (cognition.GenerateResponse, error) {
	return cognition.GenerateResponse{JSON: []byte(s.tag + ":" + ep.QualifiedModel())}, nil
}

func TestBuildPlatformFormationModelMixedProviders(t *testing.T) {
	cfg := app.Config{
		DataPlane: &app.DataPlaneConfig{
			DefaultRegion: "us-east-1",
			Regions: map[string]*app.RegionConfig{
				"us-east-1": {
					GenerativeProvider: "openai_compatible",
					GenerativeBaseURL:  "http://ollama:11434/v1",
					GenerativeModel:    "qwen2.5:14b",
				},
				"us-west-2": {
					GenerativeProvider: "openai_compatible",
					GenerativeBaseURL:  "https://api.openai.com/v1",
					GenerativeModel:    "gpt-4o-mini",
					GenerativeAPIKey:   "env://OPENAI_KEY",
				},
				"ap-northeast-1": {
					GenerativeProvider: "bedrock",
					GenerativeLocation: "ap-northeast-1",
					GenerativeModel:    "global.anthropic.claude-sonnet-5-5",
				},
				"eu-west-1": {
					GenerativeProvider: "anthropic",
					GenerativeLocation: "us",
					GenerativeModel:    "claude-sonnet-5-5",
					GenerativeAPIKey:   "env://ANTHROPIC_KEY",
				},
			},
		},
	}
	reg, err := cognition.NewRegistry(cfg.GenerativeSpecs())
	if err != nil {
		t.Fatalf("NewRegistry: %v", err)
	}

	var gotOpenAIKeys []string
	var gotBedrockRegions []string
	var gotAnthropicKey string
	vertexCalled := false

	model, err := buildPlatformFormationModelWith(context.Background(), cfg, reg, platformModelBuilders{
		resolveSecret: func(_ context.Context, ref string) ([]byte, error) {
			return []byte("secret-for-" + ref + "\n"), nil
		},
		newVertex: func(context.Context) (cognition.Model, error) {
			vertexCalled = true
			return stubFormationModel{tag: "vertex"}, nil
		},
		newOpenAI: func(baseURL, apiKey string) cognition.Model {
			gotOpenAIKeys = append(gotOpenAIKeys, baseURL+"="+apiKey)
			return stubFormationModel{tag: "openai(" + apiKey + ")"}
		},
		newBedrock: func(_ context.Context, region string) (cognition.Model, error) {
			gotBedrockRegions = append(gotBedrockRegions, region)
			return stubFormationModel{tag: "bedrock(" + region + ")"}, nil
		},
		newAnthropic: func(apiKey string) cognition.Model {
			gotAnthropicKey = apiKey
			return stubFormationModel{tag: "anthropic(" + apiKey + ")"}
		},
	})
	if err != nil {
		t.Fatalf("buildPlatformFormationModelWith: %v", err)
	}
	if vertexCalled {
		t.Error("newVertex was called when no region uses vertex")
	}
	if gotAnthropicKey != "secret-for-env://ANTHROPIC_KEY" {
		t.Errorf("anthropic key = %q", gotAnthropicKey)
	}
	if len(gotBedrockRegions) != 1 || gotBedrockRegions[0] != "ap-northeast-1" {
		t.Errorf("bedrock regions = %v", gotBedrockRegions)
	}
	if len(gotOpenAIKeys) != 2 {
		t.Fatalf("openai keys = %v", gotOpenAIKeys)
	}

	for region, wantPrefix := range map[string]string{
		"us-east-1":      "openai():openai_compat:ollama:11434/qwen2.5:14b",
		"us-west-2":      "openai(secret-for-env://OPENAI_KEY):openai_compat:api.openai.com/gpt-4o-mini",
		"ap-northeast-1": "bedrock(ap-northeast-1):bedrock:ap-northeast-1/global.anthropic.claude-sonnet-5-5",
		"eu-west-1":      "anthropic(secret-for-env://ANTHROPIC_KEY):anthropic:us/claude-sonnet-5-5",
	} {
		ep, err := reg.For(region)
		if err != nil {
			t.Fatalf("reg.For(%s): %v", region, err)
		}
		resp, err := model.Generate(context.Background(), ep, cognition.GenerateRequest{})
		if err != nil {
			t.Fatalf("Generate(%s): %v", region, err)
		}
		if string(resp.JSON) != wantPrefix {
			t.Errorf("Generate(%s) = %q, want %q", region, string(resp.JSON), wantPrefix)
		}
	}
}

func TestBuildPlatformFormationModelVertexOnlyReturnsDirectModel(t *testing.T) {
	cfg := app.Config{
		DataPlane: &app.DataPlaneConfig{
			DefaultRegion: "ap-northeast-1",
			Regions: map[string]*app.RegionConfig{
				"ap-northeast-1": {
					GenerativeLocation: "asia-northeast1",
					GenerativeEndpoint: "//aiplatform.googleapis.com/projects/p/locations/asia-northeast1/publishers/google/models/gemini-2.5-flash",
				},
			},
		},
	}
	reg, err := cognition.NewRegistry(cfg.GenerativeSpecs())
	if err != nil {
		t.Fatalf("NewRegistry: %v", err)
	}
	direct := stubFormationModel{tag: "vertex-direct"}
	got, err := buildPlatformFormationModelWith(context.Background(), cfg, reg, platformModelBuilders{
		newVertex: func(context.Context) (cognition.Model, error) { return direct, nil },
	})
	if err != nil {
		t.Fatalf("buildPlatformFormationModelWith: %v", err)
	}
	if got != direct {
		t.Fatalf("got %T, want direct vertex model", got)
	}
	ep, _ := reg.For("ap-northeast-1")
	resp, err := got.Generate(context.Background(), ep, cognition.GenerateRequest{})
	if err != nil || !strings.HasPrefix(string(resp.JSON), "vertex-direct:") {
		t.Errorf("Generate = %q, %v", string(resp.JSON), err)
	}
}
