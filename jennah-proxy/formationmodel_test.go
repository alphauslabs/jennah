package main

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// A set or prepare carrying a field the request does not define (an access key, a
// service-account key) is refused with 400 before the gateway, and a well-formed
// one reaches the gateway with its body intact. Reads and removes pass untouched.
func TestStrictFormationModelRoutes(t *testing.T) {
	var reached []string
	gw := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		reached = append(reached, r.Method+" "+r.URL.Path+" "+string(b))
	})
	mux := newMux(&authHandlers{}, newBillingHandlers(nil), http.NotFoundHandler(), gw)

	for _, c := range []struct {
		method, path, body string
		want               int
	}{
		{http.MethodPut, "/v1/formation-model", `{"model":{"provider":"FORMATION_MODEL_PROVIDER_BEDROCK","bedrock":{"roleArn":"arn:aws:iam::123456789012:role/r","region":"us-east-1","model":"m"},"secretAccessKey":"x"}}`, http.StatusBadRequest},
		{http.MethodPut, "/v1/formation-model", `{"model":{"provider":"FORMATION_MODEL_PROVIDER_VERTEX","vertex":{"project":"p","location":"l","model":"m","serviceAccountKey":"{}"}}}`, http.StatusBadRequest},
		{http.MethodPost, "/v1/formation-model:prepare", `{"provider":"FORMATION_MODEL_PROVIDER_BEDROCK","accessKeyId":"AKIA"}`, http.StatusBadRequest},
		{http.MethodPut, "/v1/formation-model", `{"model":{"provider":"FORMATION_MODEL_PROVIDER_BEDROCK","bedrock":{"roleArn":"arn","region":"r","model":"m"}}}`, http.StatusOK},
		{http.MethodPut, "/v1/formation-model", `{"model":{"provider":"FORMATION_MODEL_PROVIDER_BEDROCK","bedrock":{"region":"us-east-1","model":"m"}}}`, http.StatusOK},
		{http.MethodPut, "/v1/formation-model", `{"model":{"provider":"FORMATION_MODEL_PROVIDER_OPENAI_COMPATIBLE","openaiCompatible":{"baseUrl":"http://agentgateway:3000/v1","model":"gpt-4.1-mini"}}}`, http.StatusOK},
		{http.MethodPut, "/v1/formation-model", `{"model":{"provider":"FORMATION_MODEL_PROVIDER_OPENAI_COMPATIBLE","openaiCompatible":{"baseUrl":"http://agentgateway:3000/v1","model":"gpt-4.1-mini","extra":"x"}}}`, http.StatusBadRequest},
		{http.MethodPost, "/v1/formation-model:prepare", `{"provider":"FORMATION_MODEL_PROVIDER_VERTEX"}`, http.StatusOK},
		{http.MethodGet, "/v1/formation-model", ``, http.StatusOK},
		{http.MethodDelete, "/v1/formation-model", ``, http.StatusOK},
	} {
		reached = nil
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, httptest.NewRequest(c.method, c.path, strings.NewReader(c.body)))
		if rec.Code != c.want {
			t.Errorf("%s %s %s: status %d, want %d (%s)", c.method, c.path, c.body, rec.Code, c.want, rec.Body)
		}
		if c.want == http.StatusBadRequest {
			if len(reached) != 0 {
				t.Errorf("%s %s: a refused request reached the gateway", c.method, c.path)
			}
			if !strings.Contains(rec.Body.String(), `"code":3`) {
				t.Errorf("refusal is not in the gateway's error shape: %s", rec.Body)
			}
		} else if len(reached) != 1 || !strings.HasSuffix(reached[0], c.body) {
			t.Errorf("%s %s: gateway saw %v, want the body intact", c.method, c.path, reached)
		}
	}
}

const proxyTestKey = "sk-ant-api03-PROXYTESTKEYabcdefghijklmnopqrstuvwxyz0123456789-wxyz"

// An Anthropic set, which carries a key, reaches the gateway intact; a malformed
// one is refused without any part of the body in the refusal, and an unknown field
// is named (by name only).
func TestStrictFormationModelNeverQuotesTheKey(t *testing.T) {
	var reached []string
	gw := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		reached = append(reached, string(b))
	})
	mux := newMux(&authHandlers{}, newBillingHandlers(nil), http.NotFoundHandler(), gw)
	put := func(body string) *httptest.ResponseRecorder {
		reached = nil
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, httptest.NewRequest(http.MethodPut, "/v1/formation-model", strings.NewReader(body)))
		return rec
	}

	ok := `{"model":{"provider":"FORMATION_MODEL_PROVIDER_ANTHROPIC","anthropic":{"model":"claude-sonnet-5-5","apiKey":"` + proxyTestKey + `"}}}`
	if rec := put(ok); rec.Code != http.StatusOK || len(reached) != 1 || reached[0] != ok {
		t.Fatalf("anthropic set: status %d, gateway saw %d bodies", rec.Code, len(reached))
	}

	for name, body := range map[string]string{
		"key in a numeric field": `{"model":{"provider":"FORMATION_MODEL_PROVIDER_ANTHROPIC","maxOutputTokens":"` + proxyTestKey + `"}}`,
		"key as an enum":         `{"model":{"provider":"` + proxyTestKey + `"}}`,
		"truncated JSON":         `{"model":{"anthropic":{"apiKey":"` + proxyTestKey,
		"key under a wrong name": `{"model":{"anthropic":{"key":"` + proxyTestKey + `"}}}`,
	} {
		rec := put(body)
		if rec.Code != http.StatusBadRequest || len(reached) != 0 {
			t.Errorf("%s: status %d, reached gateway %v", name, rec.Code, len(reached) != 0)
		}
		if b := rec.Body.String(); strings.Contains(b, "sk-ant") || strings.Contains(b, "PROXYTESTKEY") || strings.Contains(b, "wxyz") {
			t.Errorf("%s: the refusal quotes the key: %s", name, b)
		}
	}
	if b := put(`{"model":{"anthropic":{"key":"` + proxyTestKey + `"}}}`).Body.String(); !strings.Contains(b, `\"key\"`) {
		t.Errorf("unknown-field refusal does not name the field: %s", b)
	}
}
