package subcmds

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/alphauslabs/jennah/jnh/params"
)

func setupDomainTestSession(t *testing.T, url string) {
	t.Helper()
	origKey := params.APIKey
	origEP := params.Endpoint
	params.APIKey = ""
	params.Endpoint = url
	t.Cleanup(func() {
		params.APIKey = origKey
		params.Endpoint = origEP
	})
	t.Setenv("JENNAH_API_KEY", "")
	tmp := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", tmp)
	t.Setenv("HOME", tmp)
	if err := saveCredentials(testSession(url)); err != nil {
		t.Fatalf("saveCredentials: %v", err)
	}
}

func TestTeamDomainCommandsRefuseAPIKeyLocally(t *testing.T) {
	var hits int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits++
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer srv.Close()

	origKey := params.APIKey
	origEP := params.Endpoint
	defer func() {
		params.APIKey = origKey
		params.Endpoint = origEP
	}()
	params.APIKey = "jennah_sk_test"
	params.Endpoint = srv.URL

	commands := [][]string{
		{"domain", "add", "acme.com"},
		{"domain", "verify", "acme.com"},
		{"domain", "list"},
		{"domain", "remove", "acme.com", "--yes"},
		{"joinable"},
		{"join", "ent-1"},
	}
	for _, argv := range commands {
		cmd := TeamCmd()
		cmd.SetArgs(argv)
		err := cmd.Execute()
		if err == nil {
			t.Fatalf("jnh team %v succeeded under API key, want local refusal", argv)
		}
		if hits != 0 {
			t.Fatalf("jnh team %v sent %d HTTP requests under API key, want 0", argv, hits)
		}
	}
}

func TestTeamDomainRemoveRequiresYesWhenNonInteractive(t *testing.T) {
	var called bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		called = true
		w.WriteHeader(http.StatusOK)
		fmt.Fprint(w, `{}`)
	}))
	defer srv.Close()
	setupDomainTestSession(t, srv.URL)

	var err error
	_ = captureStdout(t, func() {
		cmd := TeamCmd()
		cmd.SetArgs([]string{"domain", "remove", "dom-1"})
		err = cmd.Execute()
	})
	if err == nil || !strings.Contains(err.Error(), "--yes") {
		t.Fatalf("expected non-interactive refusal naming --yes, got %v", err)
	}
	if called {
		t.Fatal("request must not be sent without confirmation or --yes")
	}
}

func TestTeamDomainAddVerifyJoinableAndJoinOutput(t *testing.T) {
	var verifyFail bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/auth/v1/enterprise/domains":
			fmt.Fprint(w, `{"domain":{"domainId":"dom-1","enterpriseId":"ent-1","domain":"acme.com","status":"pending","txtHost":"_jennah-verify.acme.com","txtValue":"jennah-site-verification=tok123"}}`)
		case r.Method == http.MethodGet && r.URL.Path == "/auth/v1/enterprise/domains":
			fmt.Fprint(w, `{"domains":[{"domainId":"dom-1","enterpriseId":"ent-1","domain":"acme.com","status":"pending","txtHost":"_jennah-verify.acme.com","txtValue":"jennah-site-verification=tok123"}]}`)
		case r.Method == http.MethodPost && r.URL.Path == "/auth/v1/enterprise/domains/dom-1:verify":
			if verifyFail {
				w.WriteHeader(http.StatusPreconditionFailed)
				fmt.Fprint(w, `{"message":"No DNS TXT record was found at _jennah-verify.acme.com."}`)
				return
			}
			fmt.Fprint(w, `{"domain":{"domainId":"dom-1","enterpriseId":"ent-1","domain":"acme.com","status":"verified","txtHost":"_jennah-verify.acme.com"}}`)
		case r.Method == http.MethodGet && r.URL.Path == "/auth/v1/joinable-enterprises":
			fmt.Fprint(w, `{"enterprises":[]}`)
		case r.Method == http.MethodPost && r.URL.Path == "/auth/v1/joinable-enterprises/ent-2:join":
			fmt.Fprint(w, `{"enterpriseId":"ent-2","role":"ROLE_MEMBER"}`)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()
	setupDomainTestSession(t, srv.URL)

	var err error
	addOut := captureStdout(t, func() {
		cmd := TeamCmd()
		cmd.SetArgs([]string{"domain", "add", "acme.com"})
		err = cmd.Execute()
	})
	if err != nil {
		t.Fatalf("domain add: %v", err)
	}
	if !strings.Contains(addOut, "_jennah-verify.acme.com") || !strings.Contains(addOut, "jennah-site-verification=tok123") {
		t.Fatalf("domain add output missing TXT instructions: %q", addOut)
	}

	verifyFail = true
	_ = captureStdout(t, func() {
		cmd := TeamCmd()
		cmd.SetArgs([]string{"domain", "verify", "acme.com"})
		err = cmd.Execute()
	})
	if err == nil || !strings.Contains(err.Error(), "_jennah-verify.acme.com") {
		t.Fatalf("expected DNS guidance on verify failure, got %v", err)
	}

	verifyFail = false
	verOut := captureStdout(t, func() {
		cmd := TeamCmd()
		cmd.SetArgs([]string{"domain", "verify", "acme.com"})
		err = cmd.Execute()
	})
	if err != nil || !strings.Contains(verOut, "verified") {
		t.Fatalf("domain verify: out=%q err=%v", verOut, err)
	}

	emptyOut := captureStdout(t, func() {
		cmd := TeamCmd()
		cmd.SetArgs([]string{"joinable"})
		err = cmd.Execute()
	})
	if err != nil || !strings.Contains(emptyOut, "No joinable teams") {
		t.Fatalf("joinable empty: out=%q err=%v", emptyOut, err)
	}

	joinOut := captureStdout(t, func() {
		cmd := TeamCmd()
		cmd.SetArgs([]string{"join", "ent-2"})
		err = cmd.Execute()
	})
	if err != nil || !strings.Contains(joinOut, "member") || !strings.Contains(joinOut, "jnh enterprise switch ent-2") {
		t.Fatalf("join: out=%q err=%v", joinOut, err)
	}
}
