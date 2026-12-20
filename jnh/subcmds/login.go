package subcmds

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"time"

	"github.com/alphauslabs/jennah-sdk-go/credentials"
	"github.com/alphauslabs/jennah/jnh/params"
	"github.com/spf13/cobra"
)

// errNoBrowser signals that the loopback flow couldn't launch a browser, so the
// caller should fall back to the device-code flow.
var errNoBrowser = errors.New("no browser available")

// loopbackTimeout bounds how long the loopback flow waits for the browser
// callback before giving up.
const loopbackTimeout = 5 * time.Minute

func LoginCmd() *cobra.Command {
	var provider, username string
	var device bool
	cmd := &cobra.Command{
		Use:   "login",
		Short: "Sign in with Google, GitHub, Microsoft, OIDC, or Ripple",
		Long: `Sign in to jennah and save the session.

Google, GitHub, Microsoft, and OIDC sign in through the browser (or the
device-code flow with --device). Ripple (--provider ripple) asks for your Ripple
username and password in the terminal, then for an authenticator or email code
if your Ripple account requires one. The password is never accepted as a flag.
Ripple sessions last at most 24 hours; use an API key for automation.`,
		Annotations: noStructuredOutput(),
		RunE: func(cmd *cobra.Command, args []string) error {
			switch provider {
			case "google", "github", "microsoft", "oidc":
			case "ripple":
				if device {
					return errors.New("--device does not apply to --provider ripple")
				}
			default:
				return fmt.Errorf("unknown provider %q (want google, github, microsoft, oidc, or ripple)", provider)
			}
			cl := newClient(params.Endpoint)
			ctx := cmd.Context()

			var tok *tokenResponse
			var err error
			if provider == "ripple" {
				tok, err = rippleLogin(ctx, cl, username)
			} else if device {
				tok, err = deviceLogin(ctx, cl, provider)
			} else {
				tok, err = loopbackLogin(ctx, cl, provider)
				if errors.Is(err, errNoBrowser) {
					fmt.Fprintln(stdout, "Could not open a browser; falling back to device-code login.")
					tok, err = deviceLogin(ctx, cl, provider)
				}
			}
			if err != nil {
				return err
			}
			if err := saveCredentials(&Credentials{
				Session: credentials.Session{
					Endpoint:     params.Endpoint,
					AccessToken:  tok.AccessToken,
					RefreshToken: tok.RefreshToken,
					TokenType:    orBearer(tok.TokenType),
					ExpiresAt:    time.Now().Add(time.Duration(tok.ExpiresIn) * time.Second).Unix(),
				},
			}); err != nil {
				return fmt.Errorf("save credentials: %w", err)
			}
			fmt.Fprintln(stdout, "Login successful. Credentials saved.")
			return nil
		},
	}
	cmd.Flags().StringVar(&provider, "provider", "google", "identity provider: google, github, microsoft, oidc, or ripple")
	cmd.Flags().StringVar(&username, "username", "", "Ripple username (prompted when omitted; --provider ripple only)")
	cmd.Flags().BoolVar(&device, "device", false, "use the device-code flow (for headless/SSH sessions)")
	return cmd
}

// orBearer defaults an empty token type to "Bearer".
func orBearer(s string) string {
	if s == "" {
		return "Bearer"
	}
	return s
}

// loopbackLogin runs the browser loopback flow: bind a localhost listener, open
// the provider login with response_mode=code and a loopback redirect_uri,
// capture the one-time code from the callback, and exchange it for tokens.
func loopbackLogin(ctx context.Context, cl *apiClient, provider string) (*tokenResponse, error) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, err
	}
	defer ln.Close()
	redirectURI := "http://" + ln.Addr().String() + "/callback"

	loginURL := cl.endpoint + "/auth/" + provider + "/login?" + url.Values{
		"redirect_uri":  {redirectURI},
		"response_mode": {"code"},
	}.Encode()

	codeCh := make(chan string, 1)
	errCh := make(chan error, 1)
	mux := http.NewServeMux()
	mux.HandleFunc("/callback", func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		if e := q.Get("error"); e != "" {
			fmt.Fprintf(w, loopbackHTML, "Login failed. Return to your terminal for details.")
			errCh <- fmt.Errorf("provider error: %s %s", e, q.Get("error_description"))
			return
		}
		code := q.Get("code")
		if code == "" {
			fmt.Fprintf(w, loopbackHTML, "Login failed: no code returned. Return to your terminal.")
			errCh <- errors.New("no code in callback")
			return
		}
		fmt.Fprintf(w, loopbackHTML, "Login complete. You can close this tab and return to your terminal.")
		codeCh <- code
	})
	srv := &http.Server{Handler: mux}
	go srv.Serve(ln)
	defer srv.Close()

	fmt.Fprintln(stdout, "Opening your browser to sign in...")
	fmt.Fprintln(stdout, "If it doesn't open, visit:\n  "+loginURL)
	if err := openBrowser(loginURL); err != nil {
		return nil, errNoBrowser
	}

	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case err := <-errCh:
		return nil, err
	case code := <-codeCh:
		return cl.exchangeCode(ctx, code)
	case <-time.After(loopbackTimeout):
		return nil, errors.New("timed out waiting for browser login")
	}
}

// deviceLogin runs the device-code flow: start a grant, show the user_code +
// verification URI, and poll until the login is approved or terminal.
func deviceLogin(ctx context.Context, cl *apiClient, provider string) (*tokenResponse, error) {
	start, err := cl.deviceStart(ctx, provider)
	if err != nil {
		return nil, err
	}
	fmt.Fprintf(stdout, "\nTo sign in, open:\n  %s\nand enter the code:\n  %s\n\n", start.VerificationURI, start.UserCode)
	if start.VerificationURIComplete != "" {
		_ = openBrowser(start.VerificationURIComplete) // best effort; user can type it too
	}

	interval := time.Duration(start.Interval) * time.Second
	if interval < time.Second {
		interval = 5 * time.Second
	}
	deadline := time.Now().Add(time.Duration(start.ExpiresIn) * time.Second)
	fmt.Fprintln(stdout, "Waiting for approval...")
	for {
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(interval):
		}
		if time.Now().After(deadline) {
			return nil, errors.New("device login expired; run login again")
		}
		poll, err := cl.devicePoll(ctx, start.DeviceCode)
		if err != nil {
			return nil, err
		}
		switch poll.Status {
		case "approved":
			return &tokenResponse{
				AccessToken:  poll.AccessToken,
				RefreshToken: poll.RefreshToken,
				TokenType:    orBearer(poll.TokenType),
				ExpiresIn:    poll.ExpiresIn,
			}, nil
		case "pending":
			// keep polling
		case "denied":
			return nil, errors.New("login was denied")
		case "expired":
			return nil, errors.New("device login expired; run login again")
		default:
			return nil, fmt.Errorf("unexpected status %q", poll.Status)
		}
	}
}

// loopbackHTML is the page shown in the user's browser after the loopback
// redirect. It carries no dynamic user input (only fixed status strings).
const loopbackHTML = `<!doctype html><html lang="en"><head><meta charset="utf-8">
<meta name="viewport" content="width=device-width, initial-scale=1"><title>jennah</title>
<style>body{font:16px system-ui,sans-serif;max-width:28rem;margin:4rem auto;padding:0 1rem;text-align:center}</style>
</head><body><p>%s</p></body></html>`
