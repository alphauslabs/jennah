package subcmds

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/alphauslabs/jennah/jnh/params"
)

func TestDoctorHealthyUnauthenticatedJSON(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/healthz":
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("ok\n"))
		case "/v1/capabilities":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"storageDriver":"postgres","lexicalSearch":true,"vectorSearch":true}`))
		case "/v1/locations":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"locations":[{"id":"us-east-1","description":"US East"}]}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	gw := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
	}))
	defer gw.Close()

	t.Setenv("JENNAH_API_KEY", "")
	t.Setenv("HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	prevKey := params.APIKey
	params.APIKey = ""
	defer func() { params.APIKey = prevKey }()

	report := runDoctor(context.Background(), srv.URL, gw.URL, false)
	if !report.OK {
		t.Fatalf("expected report.OK=true, got %+v", report)
	}
	if report.Capabilities == nil || report.Capabilities.StorageDriver != "postgres" || !report.Capabilities.VectorSearch {
		t.Fatalf("unexpected capabilities: %+v", report.Capabilities)
	}
	if len(report.Checks) != 5 {
		t.Fatalf("expected 5 checks, got %d: %+v", len(report.Checks), report.Checks)
	}
	if report.Checks[3].Name != "auth" || report.Checks[3].Status != "skip" {
		t.Errorf("expected auth check skipped, got %+v", report.Checks[3])
	}
	if report.Checks[4].Name != "gateway" || report.Checks[4].Status != "ok" {
		t.Errorf("expected gateway check ok, got %+v", report.Checks[4])
	}

	resetPresentation(t)
	pres = presentation{format: FormatJSON}
	out := captureStdout(t, func() {
		if err := printDoctorReport(report); err != nil {
			t.Fatalf("printDoctorReport: %v", err)
		}
	})
	var decoded doctorReport
	if err := json.Unmarshal([]byte(out), &decoded); err != nil {
		t.Fatalf("unmarshal json output: %v\n%s", err, out)
	}
	if !decoded.OK || decoded.Capabilities.StorageDriver != "postgres" {
		t.Fatalf("decoded report mismatch: %+v", decoded)
	}
}

func TestDoctorAuthenticatedAPIKey(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/healthz":
			w.WriteHeader(http.StatusOK)
		case "/v1/capabilities":
			_, _ = w.Write([]byte(`{"storageDriver":"postgres","vectorSearch":true}`))
		case "/v1/locations":
			_, _ = w.Write([]byte(`{"locations":[{"id":"us-east-1"}]}`))
		case "/v1/whoami":
			if r.Header.Get("Authorization") != "Bearer jennah_sk_test" {
				http.Error(w, "unauthorized", http.StatusUnauthorized)
				return
			}
			_, _ = w.Write([]byte(`{"identity":{"activeEnterpriseId":"ent-1","userId":"u-1","email":"dev@example.com"}}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	prevKey := params.APIKey
	params.APIKey = "jennah_sk_test"
	defer func() { params.APIKey = prevKey }()

	report := runDoctor(context.Background(), srv.URL, "", true)
	if !report.OK {
		t.Fatalf("expected authenticated doctor OK, got %+v", report)
	}
	if report.Checks[3].Name != "auth" || report.Checks[3].Status != "ok" || !strings.Contains(report.Checks[3].Detail, "ent-1") {
		t.Errorf("unexpected auth check: %+v", report.Checks[3])
	}
}

func TestDoctorRequireAuthFailsWithoutCredentials(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/healthz":
			w.WriteHeader(http.StatusOK)
		case "/v1/capabilities":
			_, _ = w.Write([]byte(`{"storageDriver":"postgres"}`))
		case "/v1/locations":
			_, _ = w.Write([]byte(`{"locations":[{"id":"us-east-1"}]}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	t.Setenv("JENNAH_API_KEY", "")
	t.Setenv("HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	prevKey := params.APIKey
	params.APIKey = ""
	defer func() { params.APIKey = prevKey }()

	report := runDoctor(context.Background(), srv.URL, "", true)
	if report.OK {
		t.Fatalf("expected report.OK=false when requireAuth=true without creds")
	}
	if report.Checks[3].Name != "auth" || report.Checks[3].Status != "fail" {
		t.Errorf("expected auth fail, got %+v", report.Checks[3])
	}
}

func TestResolveDoctorEndpointPrecedence(t *testing.T) {
	cfgDir := t.TempDir()
	t.Setenv("HOME", cfgDir)
	t.Setenv("XDG_CONFIG_HOME", cfgDir)
	prevEndpoint := params.Endpoint
	prevKey := params.APIKey
	t.Cleanup(func() {
		params.Endpoint = prevEndpoint
		params.APIKey = prevKey
	})

	if err := saveCredentials(&Credentials{}); err != nil {
		t.Fatalf("saveCredentials(empty): %v", err)
	}
	stored := &Credentials{}
	stored.Endpoint = "https://stored.example.com"
	stored.AccessToken = "stored-tok"
	if err := saveCredentials(stored); err != nil {
		t.Fatalf("saveCredentials: %v", err)
	}

	cmd := DoctorCmd()
	cmd.Flags().StringVar(&params.Endpoint, "endpoint", "", "")

	// Without --endpoint, $JENNAH_ENDPOINT, or API key: falls back to stored login endpoint.
	params.Endpoint = "https://default.example.com"
	params.APIKey = ""
	t.Setenv("JENNAH_ENDPOINT", "")
	t.Setenv("JENNAH_API_KEY", "")
	if got := resolveDoctorEndpoint(cmd); got != "https://stored.example.com" {
		t.Fatalf("fallback to stored login = %q, want https://stored.example.com", got)
	}

	// With $JENNAH_ENDPOINT set: stored login must not overwrite params.Endpoint.
	params.Endpoint = "http://127.0.0.1:8090"
	t.Setenv("JENNAH_ENDPOINT", "http://127.0.0.1:8090")
	if got := resolveDoctorEndpoint(cmd); got != "http://127.0.0.1:8090" {
		t.Fatalf("with JENNAH_ENDPOINT = %q, want http://127.0.0.1:8090", got)
	}

	// With $JENNAH_API_KEY set: stored login must not overwrite params.Endpoint.
	params.Endpoint = "https://default.example.com"
	t.Setenv("JENNAH_ENDPOINT", "")
	t.Setenv("JENNAH_API_KEY", "jennah_sk_test")
	if got := resolveDoctorEndpoint(cmd); got != "https://default.example.com" {
		t.Fatalf("with JENNAH_API_KEY = %q, want https://default.example.com", got)
	}
}
