package subcmds

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// fakeRippleProxy answers /auth/ripple/login with a scripted sequence and
// records what each attempt carried.
type fakeRippleProxy struct {
	replies    []func(w http.ResponseWriter)
	got        []map[string]string
	emailCodes int
}

func (f *fakeRippleProxy) server(t *testing.T) *httptest.Server {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc("/auth/ripple/login", func(w http.ResponseWriter, r *http.Request) {
		var body map[string]string
		_ = json.NewDecoder(r.Body).Decode(&body)
		f.got = append(f.got, body)
		i := len(f.got) - 1
		if i >= len(f.replies) {
			t.Errorf("unexpected attempt %d", i+1)
			w.WriteHeader(500)
			return
		}
		f.replies[i](w)
	})
	mux.HandleFunc("/auth/ripple/email-code", func(w http.ResponseWriter, r *http.Request) {
		f.emailCodes++
		w.WriteHeader(http.StatusNoContent)
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv
}

func replyJSON(status int, v any) func(w http.ResponseWriter) {
	return func(w http.ResponseWriter) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_ = json.NewEncoder(w).Encode(v)
	}
}

var tokensReply = replyJSON(200, map[string]any{"access_token": "at", "refresh_token": "rt", "token_type": "Bearer", "expires_in": 3600})

// withPrompts scripts the prompt answers, keyed by prompt text.
func withPrompts(t *testing.T, answers map[string]string) *[]string {
	t.Helper()
	var asked []string
	answer := func(p string) (string, error) {
		asked = append(asked, p)
		a, ok := answers[p]
		if !ok {
			return "", errors.New("unexpected prompt " + p)
		}
		return a, nil
	}
	oldLine, oldSecret := promptLine, promptSecret
	promptLine, promptSecret = answer, answer
	t.Cleanup(func() { promptLine, promptSecret = oldLine, oldSecret })
	return &asked
}

func TestRippleLoginSuccess(t *testing.T) {
	f := &fakeRippleProxy{replies: []func(http.ResponseWriter){tokensReply}}
	srv := f.server(t)
	withPrompts(t, map[string]string{"Ripple username: ": "alice", "Ripple password: ": "pw"})
	tok, err := rippleLogin(context.Background(), newClient(srv.URL), "")
	if err != nil || tok.AccessToken != "at" || tok.RefreshToken != "rt" {
		t.Fatalf("tok = %+v, err = %v", tok, err)
	}
	if f.got[0]["username"] != "alice" || f.got[0]["password"] != "pw" {
		t.Fatalf("sent = %v", f.got[0])
	}
}

func TestRippleLoginAuthenticatorChallenge(t *testing.T) {
	f := &fakeRippleProxy{replies: []func(http.ResponseWriter){
		replyJSON(200, map[string]string{"challenge": "authenticator"}),
		tokensReply,
	}}
	srv := f.server(t)
	asked := withPrompts(t, map[string]string{"Ripple password: ": "pw", "Authenticator code: ": " 123456 "})
	tok, err := rippleLogin(context.Background(), newClient(srv.URL), "alice")
	if err != nil || tok.AccessToken != "at" {
		t.Fatalf("tok = %+v, err = %v", tok, err)
	}
	if len(f.got) != 2 || f.got[1]["mfa_code"] != "123456" || f.got[1]["password"] != "pw" {
		t.Fatalf("attempts = %v", f.got)
	}
	// The password was asked once: the resubmission reuses it.
	if strings.Count(strings.Join(*asked, "|"), "Ripple password") != 1 {
		t.Fatalf("prompts = %v", *asked)
	}
}

func TestRippleLoginEmailChallenge(t *testing.T) {
	f := &fakeRippleProxy{replies: []func(http.ResponseWriter){
		replyJSON(200, map[string]string{"challenge": "email"}),
		tokensReply,
	}}
	srv := f.server(t)
	withPrompts(t, map[string]string{"Ripple password: ": "pw", "Email code: ": "777000"})
	out := captureStdout(t, func() {
		if _, err := rippleLogin(context.Background(), newClient(srv.URL), "alice"); err != nil {
			t.Fatal(err)
		}
	})
	if f.emailCodes != 1 || f.got[1]["email_code"] != "777000" {
		t.Fatalf("email codes requested = %d, attempts = %v", f.emailCodes, f.got)
	}
	if !strings.Contains(out, "sent a sign-in code") {
		t.Fatalf("stdout = %q", out)
	}
}

func TestRippleLoginErrorsAreNotRetried(t *testing.T) {
	cases := []struct {
		name, reason, want string
		status             int
		left               *int
	}{
		{"locked", "RIPPLE_ACCOUNT_LOCKED", "Contact Ripple support", 403, nil},
		{"org", "RIPPLE_ORG_NOT_ACTIVATED", "root user must sign in", 403, nil},
		{"warning", "RIPPLE_LOCK_WARNING", "2 attempt(s) left", 401, intp(2)},
		{"throttled", "ResourceExhausted", "Wait 30 minutes", 429, nil},
	}
	msgs := map[string]string{
		"locked":    "The Ripple account is locked. Contact Ripple support to unlock it.",
		"org":       "Your Ripple organization is not on Jennah yet. Its Ripple root user must sign in to Jennah first.",
		"warning":   "The Ripple username or password is incorrect.",
		"throttled": "Too many failed Ripple sign-in attempts. Wait 30 minutes and try again.",
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			body := map[string]any{"error": tc.reason, "message": msgs[tc.name]}
			if tc.left != nil {
				body["attempts_left"] = *tc.left
			}
			f := &fakeRippleProxy{replies: []func(http.ResponseWriter){replyJSON(tc.status, body)}}
			srv := f.server(t)
			withPrompts(t, map[string]string{"Ripple password: ": "pw"})
			_, err := rippleLogin(context.Background(), newClient(srv.URL), "alice")
			var ae *apiError
			if !errors.As(err, &ae) || ae.reason != tc.reason || !strings.Contains(ae.message, tc.want) {
				t.Fatalf("err = %#v", err)
			}
			if len(f.got) != 1 {
				t.Fatalf("attempts = %d, want exactly 1 (no retry)", len(f.got))
			}
		})
	}
}

func intp(n int) *int { return &n }

func TestLoginHasNoPasswordFlag(t *testing.T) {
	cmd := LoginCmd()
	for _, name := range []string{"password", "pass", "pw", "secret"} {
		if cmd.Flags().Lookup(name) != nil {
			t.Fatalf("login must not accept a --%s flag", name)
		}
	}
	if cmd.Flags().Lookup("username") == nil {
		t.Fatal("login lacks --username")
	}
}

func TestLoginRejectsDeviceWithRipple(t *testing.T) {
	cmd := LoginCmd()
	cmd.SetArgs([]string{"--provider", "ripple", "--device"})
	cmd.SetContext(context.Background())
	if err := cmd.Execute(); err == nil || !strings.Contains(err.Error(), "--device") {
		t.Fatalf("err = %v", err)
	}
}
