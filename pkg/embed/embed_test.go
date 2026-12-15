package embed

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/aws/aws-sdk-go-v2/service/bedrockruntime"
)

func TestOpenAIClientEmbedAndDimensionCheck(t *testing.T) {
	var calls atomic.Int32
	var gotAuth string
	var gotReq map[string]any

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/embeddings" {
			t.Errorf("path = %q, want /v1/embeddings", r.URL.Path)
		}
		gotAuth = r.Header.Get("Authorization")
		b, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(b, &gotReq)
		if calls.Add(1) == 1 {
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = w.Write([]byte("transient"))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"data":[{"embedding":[0.1,0.2,0.3,0.4]}],"usage":{"prompt_tokens":12,"total_tokens":12}}`))
	}))
	defer srv.Close()

	cl, err := NewOpenAIClient(OpenAIConfig{
		BaseURL:            srv.URL + "/v1",
		Model:              "bge-m3",
		APIKey:             "sk-test",
		ExpectedDimensions: 4,
		SendDimensions:     true,
	})
	if err != nil {
		t.Fatalf("NewOpenAIClient: %v", err)
	}
	res, err := cl.EmbedDocument(context.Background(), "hello world")
	if err != nil {
		t.Fatalf("EmbedDocument: %v", err)
	}
	if calls.Load() != 2 {
		t.Errorf("calls = %d, want 2 (1 retry)", calls.Load())
	}
	if gotAuth != "Bearer sk-test" {
		t.Errorf("Authorization = %q", gotAuth)
	}
	if gotReq["model"] != "bge-m3" || gotReq["input"] != "hello world" || gotReq["dimensions"] != float64(4) {
		t.Errorf("request = %+v", gotReq)
	}
	if len(res.Values) != 4 || res.TokenCount != 12 {
		t.Errorf("res = %+v", res)
	}

	// Dimension mismatch surfaces ErrDimensionMismatch.
	wrong, err := NewOpenAIClient(OpenAIConfig{
		BaseURL:            srv.URL + "/v1",
		Model:              "bge-m3",
		ExpectedDimensions: 3072,
	})
	if err != nil {
		t.Fatalf("NewOpenAIClient(wrong): %v", err)
	}
	if err := Probe(context.Background(), wrong, 0); !errors.Is(err, ErrDimensionMismatch) {
		t.Errorf("Probe mismatch err = %v, want ErrDimensionMismatch", err)
	}
}

type fakeBedrockAPI struct {
	gotBody string
	resp    string
}

func (f *fakeBedrockAPI) InvokeModel(_ context.Context, in *bedrockruntime.InvokeModelInput, _ ...func(*bedrockruntime.Options)) (*bedrockruntime.InvokeModelOutput, error) {
	f.gotBody = string(in.Body)
	return &bedrockruntime.InvokeModelOutput{Body: []byte(f.resp)}, nil
}

func TestBedrockClientTitanAndCohere(t *testing.T) {
	titanAPI := &fakeBedrockAPI{resp: `{"embedding":[0.5,0.5,0.5],"inputTextTokenCount":7}`}
	titan, err := NewBedrockClient(context.Background(), BedrockConfig{
		Model:              "amazon.titan-embed-text-v2:0",
		ExpectedDimensions: 3,
		API:                titanAPI,
	})
	if err != nil {
		t.Fatalf("NewBedrockClient(titan): %v", err)
	}
	res, err := titan.EmbedDocument(context.Background(), "invoice policy")
	if err != nil {
		t.Fatalf("titan EmbedDocument: %v", err)
	}
	if !strings.Contains(titanAPI.gotBody, `"dimensions":3`) || len(res.Values) != 3 || res.TokenCount != 7 {
		t.Errorf("titan body=%s res=%+v", titanAPI.gotBody, res)
	}

	cohereAPI := &fakeBedrockAPI{resp: `{"embeddings":[[0.25,0.75]]}`}
	cohere, err := NewBedrockClient(context.Background(), BedrockConfig{
		Model:              "cohere.embed-english-v3",
		ExpectedDimensions: 2,
		API:                cohereAPI,
	})
	if err != nil {
		t.Fatalf("NewBedrockClient(cohere): %v", err)
	}
	if _, err := cohere.EmbedDocument(context.Background(), "doc"); err != nil {
		t.Fatalf("cohere EmbedDocument: %v", err)
	}
	if !strings.Contains(cohereAPI.gotBody, `"input_type":"search_document"`) {
		t.Errorf("cohere doc body = %s", cohereAPI.gotBody)
	}
	vec, err := cohere.EmbedQuery(context.Background(), "query")
	if err != nil || len(vec) != 2 {
		t.Fatalf("cohere EmbedQuery = %v, %v", vec, err)
	}
	if !strings.Contains(cohereAPI.gotBody, `"input_type":"search_query"`) {
		t.Errorf("cohere query body = %s", cohereAPI.gotBody)
	}
}

func TestRouterAdapters(t *testing.T) {
	api := &fakeBedrockAPI{resp: `{"embedding":[1,2,3],"inputTextTokenCount":3}`}
	cl, _ := NewBedrockClient(context.Background(), BedrockConfig{Model: "amazon.titan-embed-text-v2:0", ExpectedDimensions: 3, API: api})
	r := NewRouter(map[string]Client{"postgres": cl})

	ares, err := (AgentAdapter{Router: r}).EmbedDocument(context.Background(), "postgres", "hi")
	if err != nil || len(ares.Values) != 3 || ares.TokenCount != 3 {
		t.Fatalf("AgentAdapter = %+v, %v", ares, err)
	}
	dvec, err := (DatasetAdapter{Router: r}).EmbedQuery(context.Background(), "postgres", "hi")
	if err != nil || len(dvec) != 3 {
		t.Fatalf("DatasetAdapter = %v, %v", dvec, err)
	}
}
