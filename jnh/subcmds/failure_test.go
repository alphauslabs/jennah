package subcmds

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"testing"
)

func TestClassifyLocalRefusal(t *testing.T) {
	err := refuse(ReasonUnknownField, "no field %q in this output", "nope").withHint("try: datasetId")
	got := classify(err)

	if got.Origin != originClient {
		t.Fatalf("origin = %q, want %q: nothing was sent, so re-sending can never help", got.Origin, originClient)
	}
	if got.Reason != ReasonUnknownField {
		t.Fatalf("reason = %q, want %q", got.Reason, ReasonUnknownField)
	}
	if got.Code != 0 {
		t.Fatalf("code = %d, want it absent: a failure with no code never reached the platform", got.Code)
	}
	if got.Hint != "try: datasetId" {
		t.Fatalf("hint = %q, want the attached remediation", got.Hint)
	}
}

func TestClassifyKeepsThePlatformsOwnReason(t *testing.T) {
	// The gateway's ErrorInfo reason is already a published contract, so it is
	// reported exactly as the platform spelled it.
	err := newAPIError(resp(http.StatusBadRequest, `{"code":9,"message":"trial period has ended",`+
		`"details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"TRIAL_EXPIRED"}]}`))
	got := classify(err)

	if got.Origin != originServer {
		t.Fatalf("origin = %q, want %q", got.Origin, originServer)
	}
	if got.Reason != "TRIAL_EXPIRED" {
		t.Fatalf("reason = %q, want the platform's own spelling", got.Reason)
	}
	if got.Code != http.StatusBadRequest {
		t.Fatalf("code = %d, want the transport status", got.Code)
	}
}

func TestClassifyFallsBackToTheStatusName(t *testing.T) {
	// No ErrorInfo: the reason falls back to the canonical name of the status
	// the platform did send, which is the same vocabulary the platform spells
	// that condition in. It is derived, never invented.
	err := newAPIError(resp(http.StatusNotFound, `{"code":5,"message":"dataset not found"}`))
	got := classify(err)

	if got.Reason != "NOT_FOUND" {
		t.Fatalf("reason = %q, want NOT_FOUND derived from the status", got.Reason)
	}
	if got.Origin != originServer {
		t.Fatalf("origin = %q, want %q: the rejection was still the server's", got.Origin, originServer)
	}
}

func TestClassifyHintsAtSigningIn(t *testing.T) {
	err := newAPIError(resp(http.StatusUnauthorized, `{"code":16,"message":"unauthenticated"}`))
	if hint := classify(err).Hint; !strings.Contains(hint, "jnh login") {
		t.Fatalf("hint = %q, want the one remediation the CLI knows is true here", hint)
	}
	// And nothing is guessed where the CLI knows nothing specific.
	err = newAPIError(resp(http.StatusInternalServerError, `{"code":13,"message":"internal"}`))
	if hint := classify(err).Hint; hint != "" {
		t.Fatalf("hint = %q, want none: a hint that guesses is worse than no hint", hint)
	}
}

func TestClassifySeparatesTransportFromRejection(t *testing.T) {
	// A request that never got an answer is neither a local refusal nor a
	// server rejection, and it is the one class where retrying the identical
	// request is the right move.
	err := &url.Error{Op: "Post", URL: "https://jennah.alphaus.cloud/v1/datasets", Err: errors.New("connection refused")}
	got := classify(err)
	if got.Origin != originTransport {
		t.Fatalf("origin = %q, want %q", got.Origin, originTransport)
	}
	if got.Reason != ReasonTransport {
		t.Fatalf("reason = %q, want %q", got.Reason, ReasonTransport)
	}

	// An interrupted command reads as cancelled rather than as a transport
	// failure, even though the HTTP client wraps it the same way.
	got = classify(&url.Error{Op: "Get", URL: "https://x", Err: context.Canceled})
	if got.Reason != ReasonCanceled {
		t.Fatalf("reason = %q, want %q for an interrupted command", got.Reason, ReasonCanceled)
	}
}

func TestClassificationNeedsNoProse(t *testing.T) {
	// The contract is reason + origin + exit code. Every failure class must be
	// separable using only those three, with no message or hint consulted.
	type sample struct {
		name string
		err  error
	}
	seen := map[string]bool{}
	for _, s := range []sample{
		{"local refusal", refuse(ReasonUnknownField, "x")},
		{"server rejection", newAPIError(resp(http.StatusForbidden, `{"code":7,"message":"denied"}`))},
		{"transport failure", &url.Error{Op: "Get", URL: "https://x", Err: errors.New("no route")}},
		{"cancellation", context.Canceled},
	} {
		body := classify(s.err)
		if body.Reason == "" || body.Origin == "" {
			t.Fatalf("%s: reason/origin = %q/%q, want both populated", s.name, body.Reason, body.Origin)
		}
		key := fmt.Sprintf("%s|%s|%d", body.Origin, body.Reason, ExitCode(s.err))
		if seen[key] {
			t.Fatalf("%s: classification %q collides with an earlier class", s.name, key)
		}
		seen[key] = true
	}
}

func TestPrintFailureShapeFollowsTheRequestedFormat(t *testing.T) {
	resetPresentation(t)
	err := refuse(ReasonConfirmationRequired, "refusing to delete without confirmation").withHint("pass --yes")

	// A caller who did not ask for JSON is not handed an object when something
	// goes wrong.
	var buf bytes.Buffer
	PrintFailure(&buf, err)
	if !strings.HasPrefix(buf.String(), "error: ") {
		t.Fatalf("plain failure = %q, want the line the CLI has always written", buf.String())
	}

	// Under a structured format it is the envelope, and it parses.
	pres.format = FormatJSON
	buf.Reset()
	PrintFailure(&buf, err)
	var env failureEnvelope
	if uerr := json.Unmarshal(buf.Bytes(), &env); uerr != nil {
		t.Fatalf("envelope did not parse: %v (%q)", uerr, buf.String())
	}
	if env.Error.Reason != ReasonConfirmationRequired || env.Error.Origin != originClient {
		t.Fatalf("envelope = %+v, want the refusal classified", env.Error)
	}
	if env.Error.Message == "" {
		t.Fatal("envelope carried no message")
	}

	// ndjson is structured too: a stream consumer reading stderr gets the same
	// object rather than prose.
	pres.format = FormatNDJSON
	buf.Reset()
	PrintFailure(&buf, err)
	if !json.Valid(buf.Bytes()) {
		t.Fatalf("ndjson failure = %q, want the envelope", buf.String())
	}
}

// A rendering choice is not consent. -o name asks for less printing, which says
// nothing about having checked what is about to be destroyed, and a caller
// tidying a script's output must not disarm the guard without deciding to.
//
// This is also why the CLI does not bind -q at all: in gcloud, -q MEANS "no
// prompts", so a jnh -q with any other meaning would be a familiar spelling
// doing an unfamiliar thing. An unknown flag is the loud failure instead.
func TestRenderingChoiceDoesNotImplyYes(t *testing.T) {
	resetPresentation(t)
	pres = presentation{format: FormatName}

	err := confirmRevoke("revoke key \"k1\"")
	if err == nil {
		t.Fatal("a format authorised an irreversible command; only --yes may")
	}
	var ce *cliError
	if !errors.As(err, &ce) || ce.Reason() != ReasonConfirmationRequired {
		t.Fatalf("err = %v, want a %s refusal", err, ReasonConfirmationRequired)
	}
}

// An environment set by a build runner is not the caller's consent. CI is
// exported for every process in a job, by nobody in particular, and honouring it
// would disable the guard precisely where nobody is watching the terminal.
func TestBuildEnvironmentDoesNotConsent(t *testing.T) {
	t.Setenv("CI", "true")
	t.Setenv("JENNAH_NON_INTERACTIVE", "true")

	// Stdin is the test binary's, which is not a terminal, so this is the
	// scripted case the guard exists for.
	if err := confirmRevoke("revoke key \"k1\""); err == nil {
		t.Fatal("an irreversible command proceeded with CI set and no --yes")
	} else {
		var ce *cliError
		if !errors.As(err, &ce) || ce.Reason() != ReasonConfirmationRequired {
			t.Fatalf("err = %v, want a %s refusal", err, ReasonConfirmationRequired)
		}
	}
}
