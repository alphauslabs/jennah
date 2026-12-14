package subcmds

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
)

// Reasons the CLI supplies for refusals it made itself, without contacting the
// platform. They are deliberately prefixed so that no CLI-authored reason can be
// mistaken for one the platform sent: a caller matching on `TRIAL_EXPIRED` must
// never match something this binary invented.
//
// Keep this list the only place a CLI reason is spelled. A reason is a contract
// the moment a caller branches on it, so a second spelling of the same condition
// is a second contract.
const (
	ReasonError                = "CLI_ERROR"                 // unclassified local failure
	ReasonCanceled             = "CLI_CANCELED"              // interrupted before completion
	ReasonTransport            = "CLI_TRANSPORT_FAILURE"     // the request never reached the platform
	ReasonUnknownFormat        = "CLI_UNKNOWN_FORMAT"        // --output named a format that does not exist
	ReasonNoStructuredOutput   = "CLI_NO_STRUCTURED_OUTPUT"  // this command has no structured result to encode
	ReasonUnknownField         = "CLI_UNKNOWN_FIELD"         // --fields named a field this command does not publish
	ReasonNoIdentifier         = "CLI_NO_IDENTIFIER"         // -o name has nothing to reduce this output to
	ReasonConflictingFlags     = "CLI_CONFLICTING_FLAGS"     // two flags that cannot both be honoured
	ReasonNotAuthenticated     = "CLI_NOT_AUTHENTICATED"     // no stored session and no API key
	ReasonConfirmationRequired = "CLI_CONFIRMATION_REQUIRED" // an irreversible command was not authorised
	ReasonProtocolOutput       = "CLI_PROTOCOL_OUTPUT"       // this command's standard output IS a machine protocol
	// ReasonTimedOut is the CLI giving up waiting on a request that DID reach the
	// platform, which may still have acted on it. It is its own reason because it
	// is neither a transport failure (the request arrived) nor a server rejection,
	// and the repair differs: a formation rerun with the same key is safe, and a
	// longer --timeout may be the fix (add-formation-cli).
	ReasonTimedOut = "CLI_TIMED_OUT"

	// Refusals that are worth their own reason because a caller can act on them
	// differently. The first two are the ones a repair loop most needs to tell
	// apart: an unknown column is a typo, fixable by naming a real one, while an
	// unsupported operator is excluded from the platform's grammar, so no
	// spelling of it will ever be accepted.
	ReasonUnknownColumn       = "CLI_UNKNOWN_COLUMN"       // the dataset's catalog holds no such column
	ReasonUnsupportedOperator = "CLI_UNSUPPORTED_OPERATOR" // the platform's filter grammar excludes it
	ReasonDestructiveSchema   = "CLI_DESTRUCTIVE_SCHEMA"   // the declaration would drop or retype a column
	ReasonManagementByKey     = "CLI_MANAGEMENT_BY_KEY"    // an operation no API key can ever perform, attempted with one
	// ReasonEmptyInput is a declaration that named nothing, on a surface where
	// declaring nothing is a meaningful act that must be asked for by name. It is
	// its own reason because the repair is not "fix your arguments" but a choice
	// between two of them: supply the terms you forgot, or say you meant none.
	ReasonEmptyInput = "CLI_EMPTY_INPUT"
	// ReasonUnknownEnumValue is a request file naming an enum value that is neither
	// a full nor a short name of that enum. Refused locally because the decoder
	// would otherwise drop it and send the field unset, which the platform reports
	// as a MISSING value rather than a wrong one (fix-cli-request-enums).
	ReasonUnknownEnumValue = "CLI_UNKNOWN_ENUM_VALUE"
	// ReasonUnknownRequestField is a request file naming a key that is not a field
	// of the request at that point. Its own reason rather than CLI_UNKNOWN_FIELD,
	// which is a --fields projection mistake repaired on the command line; this one
	// is repaired in the file. Refused because the decoder would drop the key and
	// send a different request: a delete whose `where` is misspelled deletes every
	// row of its table (fix-cli-request-unknown-fields).
	ReasonUnknownRequestField = "CLI_UNKNOWN_REQUEST_FIELD"
)

// Where a failure was decided. This is the field that tells a repair loop
// whether re-sending can ever help: a `client` refusal is one the platform will
// never see, let alone accept, so different arguments are the only way forward,
// while a `server` rejection may become valid with different arguments,
// different permissions, or a retry.
const (
	originClient    = "client"
	originServer    = "server"
	originTransport = "transport"
)

// cliError is a refusal the CLI made locally. It carries a CLI-owned reason so
// the failure can be classified without matching message text, and an optional
// hint, which is advisory: nothing about classifying the failure may depend on
// it (see the "failure is reported in a form a program can branch on"
// requirement in cli-surface).
type cliError struct {
	reason string
	msg    string
	hint   string
}

func (e *cliError) Error() string { return e.msg }

// Reason returns the CLI-owned reason for this refusal.
func (e *cliError) Reason() string { return e.reason }

// refuse builds a local refusal. The message is what a human reads; the reason
// is what a program branches on.
func refuse(reason, format string, a ...any) *cliError {
	return &cliError{reason: reason, msg: fmt.Sprintf(format, a...)}
}

// withHint attaches advisory remediation text. It is chained onto refuse so the
// hint sits next to the refusal it explains.
func (e *cliError) withHint(format string, a ...any) *cliError {
	e.hint = fmt.Sprintf(format, a...)
	return e
}

// failureEnvelope is the structured form of a command failure, written to
// standard error so that standard output holds only well-formed output of the
// requested format (or nothing at all).
type failureEnvelope struct {
	Error failureBody `json:"error"`
}

type failureBody struct {
	// Code is the transport status. It is absent when nothing was sent, which is
	// itself information: a failure with no code never reached the platform.
	Code    int    `json:"code,omitempty"`
	Reason  string `json:"reason"`
	Message string `json:"message"`
	Hint    string `json:"hint,omitempty"`
	Origin  string `json:"origin"`
}

// classify renders a command error as the envelope body.
//
// The reason a rejection carries is the platform's own spelling wherever the
// platform supplied one, because it is already a published contract. When the
// gateway sent no ErrorInfo and no PreconditionFailure, the reason falls back to
// the canonical status name for the code it did send (NOT_FOUND,
// PERMISSION_DENIED, and so on), which is the same vocabulary the platform
// spells those conditions in. That fallback is derived from the status rather
// than received, but it is never a name this binary invented, and the origin
// still says the rejection was the server's.
func classify(err error) failureBody {
	if err == nil {
		return failureBody{}
	}

	var ce *cliError
	if errors.As(err, &ce) {
		reason := ce.reason
		if reason == "" {
			reason = ReasonError
		}
		return failureBody{Reason: reason, Message: ce.Error(), Hint: ce.hint, Origin: originClient}
	}

	var ae *apiError
	if errors.As(err, &ae) {
		body := failureBody{
			Code:    ae.status,
			Reason:  ae.Reason(),
			Message: ae.Error(),
			Origin:  originServer,
		}
		if body.Reason == "" {
			body.Reason = statusReason(ae.status)
		}
		body.Hint = serverHint(ae)
		return body
	}

	// context.Canceled is checked before the transport case: an interrupted
	// request surfaces as a *url.Error wrapping it, and "you pressed Ctrl-C" is
	// the more useful of the two answers.
	if errors.Is(err, context.Canceled) {
		return failureBody{Reason: ReasonCanceled, Message: err.Error(), Origin: originClient}
	}

	// The HTTP client wraps every transport failure in *url.Error, so this is a
	// reliable test for "the request never got an answer". It is neither a local
	// refusal nor a server rejection, and it is the one class where retrying the
	// identical request is the right move.
	var ue *url.Error
	if errors.As(err, &ue) {
		return failureBody{Reason: ReasonTransport, Message: err.Error(), Origin: originTransport}
	}

	return failureBody{Reason: ReasonError, Message: err.Error(), Origin: originClient}
}

// statusReason names an HTTP status in the canonical status vocabulary. Only the
// statuses the platform actually returns are named; anything else falls back to
// the code itself, which is still stable and still not invented.
func statusReason(status int) string {
	switch status {
	case http.StatusBadRequest:
		return "INVALID_ARGUMENT"
	case http.StatusUnauthorized:
		return "UNAUTHENTICATED"
	case http.StatusForbidden:
		return "PERMISSION_DENIED"
	case http.StatusNotFound:
		return "NOT_FOUND"
	case http.StatusConflict:
		return "ALREADY_EXISTS"
	case http.StatusTooManyRequests:
		return "RESOURCE_EXHAUSTED"
	case http.StatusNotImplemented:
		return "UNIMPLEMENTED"
	case http.StatusServiceUnavailable:
		return "UNAVAILABLE"
	}
	return fmt.Sprintf("HTTP_%d", status)
}

// serverHint supplies advisory remediation for the failures where the CLI knows
// something true and specific. It stays deliberately thin: a hint that guesses
// is worse than no hint, because a repair loop will act on it.
func serverHint(ae *apiError) string {
	// A hint the command attached wins: it knows what the status means on its own
	// surface, which is narrower than what the status means in general.
	if ae.hint != "" {
		return ae.hint
	}
	if ae.status == http.StatusUnauthorized {
		return "not signed in, or the session expired: run `jnh login`, or set --api-key / $JENNAH_API_KEY"
	}
	return ""
}

// PrintFailure reports a command failure. Under a structured output format it
// writes the envelope; otherwise it writes the plain line the CLI has always
// written, because a caller who did not ask for JSON should not be handed an
// object when something goes wrong.
//
// Both forms render the SAME failure value in one place rather than at each call
// site, which is what keeps them from drifting apart.
func PrintFailure(w io.Writer, err error) {
	if err == nil {
		return
	}
	if !pres.format.structured() {
		fmt.Fprintln(w, "error:", err)
		// The hint is a field of the envelope, so the human rendering has to
		// print it too, or moving remediation out of the message text would have
		// taken it away from the reader it was written for.
		if hint := classify(err).Hint; hint != "" {
			fmt.Fprintf(w, "hint: %s\n", hint)
		}
		return
	}
	b, merr := json.MarshalIndent(failureEnvelope{Error: classify(err)}, "", "  ")
	if merr != nil {
		// Not reachable for a body of plain strings and an int, but a caller
		// waiting on stderr deserves something rather than silence.
		fmt.Fprintln(w, "error:", err)
		return
	}
	fmt.Fprintln(w, string(b))
}
