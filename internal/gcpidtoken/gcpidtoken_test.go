package gcpidtoken

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/credentials/stscreds"
)

var _ stscreds.IdentityTokenRetriever = (*Fetcher)(nil)

func TestFetcherAgainstAFakeMetadataServer(t *testing.T) {
	var gotAud, gotFormat, gotFlavor string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAud, gotFormat = r.URL.Query().Get("audience"), r.URL.Query().Get("format")
		gotFlavor = r.Header.Get("Metadata-Flavor")
		if gotFlavor != "Google" {
			http.Error(w, "missing Metadata-Flavor", http.StatusForbidden)
			return
		}
		w.Write([]byte("eyJhbGciOi.payload.sig\n"))
	}))
	defer srv.Close()

	f := &Fetcher{Audience: "https://jennah.example.com/aws", URL: srv.URL}
	tok, err := f.GetIdentityToken()
	if err != nil {
		t.Fatalf("GetIdentityToken: %v", err)
	}
	if string(tok) != "eyJhbGciOi.payload.sig" {
		t.Errorf("token %q", tok)
	}
	if gotAud != f.Audience || gotFormat != "full" || gotFlavor != "Google" {
		t.Errorf("request aud=%q format=%q flavor=%q", gotAud, gotFormat, gotFlavor)
	}
}

func TestFetcherFailures(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "no such service account", http.StatusNotFound)
	}))
	defer srv.Close()
	if _, err := (&Fetcher{Audience: "a", URL: srv.URL}).GetIdentityToken(); err == nil || !strings.Contains(err.Error(), "404") {
		t.Errorf("non-200: err = %v", err)
	}
	if _, err := (&Fetcher{URL: srv.URL}).GetIdentityToken(); err == nil {
		t.Error("an empty audience was accepted")
	}
	empty := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	defer empty.Close()
	if _, err := (&Fetcher{Audience: "a", URL: empty.URL}).GetIdentityToken(); err == nil {
		t.Error("an empty token was accepted")
	}
}
