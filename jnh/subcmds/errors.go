package subcmds

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
)

// apiError is a non-2xx response from the jennah proxy. The proxy is a
// grpc-gateway, so a backend gRPC failure comes back as a JSON status envelope
// ({"code","message","details"}); Error returns just the human-readable message
// from it. When present, reason carries the machine-readable ErrorInfo.reason
// (e.g. TRIAL_EXPIRED) so callers can branch on the
// failure class without matching message text. The HTTP status is retained so
// the top-level handler can map it to a process exit code (see ExitCode).
type apiError struct {
	status  int    // HTTP status code from the proxy
	message string // human-readable message (gateway status "message", or raw body)
	reason  string // machine-readable ErrorInfo.reason, when the gateway supplied one
	// Advisory remediation a COMMAND attached, for a rejection whose meaning is
	// specific to the surface that got it. Empty for almost every failure: the
	// status-keyed defaults in serverHint cover what is true everywhere, and a
	// hint that generalises a surface's meaning to every caller of that status
	// would be a guess (see withHint).
	hint string
}

func (e *apiError) Error() string { return e.message }

// withHint attaches command-specific remediation to a server rejection, leaving
// the reason, the message and the origin untouched: the rejection is still the
// server's, and only the advice is the CLI's.
//
// This exists because some statuses mean something narrower to one command than
// they do in general. UNIMPLEMENTED from the billing surface means the deployment
// has no billing integration configured, which is a deliberate operator choice; it
// does not mean that everywhere, so the sentence cannot live in serverHint.
func (e *apiError) withHint(format string, a ...any) *apiError {
	e.hint = fmt.Sprintf(format, a...)
	return e
}

// Reason returns the machine-readable ErrorInfo.reason attached to the failure,
// or "" when the response carried none.
func (e *apiError) Reason() string { return e.reason }

// gatewayStatus is the JSON error envelope grpc-gateway writes: the google.rpc.Status
// code/message plus its details, each rendered as an object with an "@type" key
// and the detail message's fields inlined (ErrorInfo contributes reason/domain,
// PreconditionFailure contributes violations).
type gatewayStatus struct {
	Message string `json:"message"`
	Details []struct {
		Type       string `json:"@type"`
		Reason     string `json:"reason"`
		Violations []struct {
			Type string `json:"type"`
		} `json:"violations"`
	} `json:"details"`
}

// newAPIError reads a non-2xx response body into an apiError. It first tries to
// parse the grpc-gateway JSON status envelope and use its message (and any
// ErrorInfo reason); if the body is not that JSON shape (e.g. a load-balancer's
// plain-text/HTML error), it falls back to the trimmed raw body, and finally to
// the standard HTTP status text so the user always sees something.
func newAPIError(resp *http.Response) *apiError {
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
	e := &apiError{status: resp.StatusCode}

	var gw gatewayStatus
	if err := json.Unmarshal(body, &gw); err == nil && strings.TrimSpace(gw.Message) != "" {
		e.message = strings.TrimSpace(gw.Message)
		for _, d := range gw.Details {
			if strings.HasSuffix(d.Type, "google.rpc.ErrorInfo") && d.Reason != "" {
				e.reason = d.Reason
				break
			}
			// A PreconditionFailure's violation type is a failure class in exactly the
			// same sense as ErrorInfo.reason, and on data:commit it is the ONLY thing
			// that separates two conditions sharing a status code: an unmet row
			// expectation, which a caller re-reads and re-decides, from a rejected
			// truncation, which no retry can satisfy. ErrorInfo still wins where both
			// are present.
			if strings.HasSuffix(d.Type, "google.rpc.PreconditionFailure") && e.reason == "" {
				for _, v := range d.Violations {
					if v.Type != "" {
						e.reason = v.Type
						break
					}
				}
			}
		}
		return e
	}

	// Not a gateway status envelope — fall back to the raw body, then status text.
	e.message = strings.TrimSpace(string(body))
	if e.message == "" {
		e.message = http.StatusText(resp.StatusCode)
	}
	return e
}

// ExitCode maps a command error to a process exit status. Well-known API
// failure classes get stable codes so scripts can branch on them; a Ctrl-C
// cancellation uses the conventional 128+SIGINT; everything else is 1.
func ExitCode(err error) int {
	if err == nil {
		return 0
	}
	if errors.Is(err, context.Canceled) {
		return 130 // 128 + SIGINT, conventional for interrupted commands
	}
	var ae *apiError
	if errors.As(err, &ae) {
		switch ae.status {
		case http.StatusBadRequest: // 400 — InvalidArgument
			return 2
		case http.StatusForbidden: // 403 — PermissionDenied
			return 3
		case http.StatusUnauthorized: // 401 — Unauthenticated
			return 4
		case http.StatusNotFound: // 404 — NotFound
			return 5
		case http.StatusNotImplemented: // 501 — Unimplemented
			return 6
		case http.StatusConflict: // 409 — AlreadyExists
			// Its own code because "it already exists" is the one failure a script
			// creating a resource routinely wants to treat as benign, and falling
			// through to 1 made it indistinguishable from a genuine failure.
			return 7
		}
	}
	return 1
}
