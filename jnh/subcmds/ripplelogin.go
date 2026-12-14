package subcmds

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"

	"golang.org/x/term"
)

// Ripple sign-in (add-ripple-login): the CLI is a thin relay. It collects the
// username, password, and any second-factor code, and posts them to the
// proxy's /auth/ripple/login, which forwards to the backend. The password is
// read without echo from a terminal (or as one line from piped stdin), and is
// never accepted as a flag, so it cannot land in shell history or `ps`.

// rippleLoginResponse is /auth/ripple/login's 200 body.
type rippleLoginResponse struct {
	Challenge string `json:"challenge"` // "authenticator" | "email" | ""
	tokenResponse
}

// rippleErrorBody is /auth/ripple/*'s error body.
type rippleErrorBody struct {
	Error        string `json:"error"`
	Message      string `json:"message"`
	AttemptsLeft *int   `json:"attempts_left"`
}

// Prompt hooks, replaced in tests. promptLine reads a visible line;
// promptSecret reads one without echo.
var (
	promptLine   = defaultPromptLine
	promptSecret = defaultPromptSecret
)

// stdinReader is shared so successive line prompts on piped stdin do not lose
// buffered input.
var stdinReader = bufio.NewReader(os.Stdin)

func defaultPromptLine(prompt string) (string, error) {
	fmt.Fprint(stdout, prompt)
	line, err := stdinReader.ReadString('\n')
	if err != nil && (line == "" || !errors.Is(err, io.EOF)) {
		return "", fmt.Errorf("read %s: %w", strings.TrimSpace(strings.TrimSuffix(prompt, ":")), err)
	}
	return strings.TrimRight(line, "\r\n"), nil
}

func defaultPromptSecret(prompt string) (string, error) {
	fd := int(os.Stdin.Fd())
	if !term.IsTerminal(fd) {
		// Piped stdin: read one line, print nothing that could echo it.
		return defaultPromptLine(prompt)
	}
	fmt.Fprint(stdout, prompt)
	b, err := term.ReadPassword(fd)
	fmt.Fprintln(stdout)
	if err != nil {
		return "", err
	}
	return string(b), nil
}

// rippleLogin runs the Ripple sign-in, answering at most one second-factor
// challenge. It never retries a rejected password: Ripple locks an account
// after five failures, so a retry is the user's decision.
func rippleLogin(ctx context.Context, cl *apiClient, username string) (*tokenResponse, error) {
	var err error
	if username == "" {
		if username, err = promptLine("Ripple username: "); err != nil {
			return nil, err
		}
	}
	username = strings.TrimSpace(username)
	if username == "" {
		return nil, errors.New("a Ripple username is required")
	}
	password, err := promptSecret("Ripple password: ")
	if err != nil {
		return nil, err
	}
	if password == "" {
		return nil, errors.New("a Ripple password is required")
	}

	req := map[string]string{"username": username, "password": password}
	for round := 0; round < 2; round++ {
		resp, err := cl.rippleLoginPost(ctx, req)
		if err != nil {
			return nil, err
		}
		switch resp.Challenge {
		case "":
			return &resp.tokenResponse, nil
		case "authenticator":
			if round > 0 {
				break
			}
			code, err := promptSecret("Authenticator code: ")
			if err != nil {
				return nil, err
			}
			req["mfa_code"] = strings.TrimSpace(code)
			continue
		case "email":
			if round > 0 {
				break
			}
			if err := cl.postJSON(ctx, "/auth/ripple/email-code", map[string]string{"username": username}, nil); err != nil {
				return nil, fmt.Errorf("request email code: %w", err)
			}
			fmt.Fprintln(stdout, "Ripple sent a sign-in code to your email.")
			code, err := promptSecret("Email code: ")
			if err != nil {
				return nil, err
			}
			req["email_code"] = strings.TrimSpace(code)
			continue
		default:
			return nil, fmt.Errorf("unexpected Ripple challenge %q", resp.Challenge)
		}
		break
	}
	return nil, errors.New("Ripple asked for another sign-in step this CLI cannot answer")
}

// rippleLoginPost posts one attempt to /auth/ripple/login.
func (c *apiClient) rippleLoginPost(ctx context.Context, body map[string]string) (*rippleLoginResponse, error) {
	var buf bytes.Buffer
	if err := json.NewEncoder(&buf).Encode(body); err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.endpoint+"/auth/ripple/login", &buf)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 {
		return nil, rippleAPIError(resp)
	}
	var out rippleLoginResponse
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return nil, err
	}
	return &out, nil
}

// rippleAPIError turns the proxy's Ripple error JSON into an apiError whose
// reason is the backend's ErrorInfo reason, with lock-warning attempts folded
// into the message.
func rippleAPIError(resp *http.Response) error {
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
	var b rippleErrorBody
	if err := json.Unmarshal(raw, &b); err != nil || b.Message == "" {
		msg := strings.TrimSpace(string(raw))
		if msg == "" {
			msg = http.StatusText(resp.StatusCode)
		}
		return &apiError{status: resp.StatusCode, message: msg}
	}
	e := &apiError{status: resp.StatusCode, message: b.Message, reason: b.Error}
	if b.AttemptsLeft != nil {
		e.message = fmt.Sprintf("%s (%d attempt(s) left before Ripple locks the account)", b.Message, *b.AttemptsLeft)
	}
	return e
}
