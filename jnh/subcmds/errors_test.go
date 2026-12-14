package subcmds

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
)

func resp(status int, body string) *http.Response {
	return &http.Response{
		StatusCode: status,
		Body:       io.NopCloser(strings.NewReader(body)),
	}
}

func TestNewAPIError(t *testing.T) {
	// The proxy is a grpc-gateway: a backend failure is a JSON status envelope.
	// We surface its "message" (not the raw JSON) and capture no reason when the
	// status carries no ErrorInfo detail.
	e := newAPIError(resp(http.StatusBadRequest,
		`{"code":3,"message":"The requested region is invalid.","details":[]}`))
	if e.status != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400", e.status)
	}
	if e.Error() != "The requested region is invalid." {
		t.Fatalf("message = %q, want the envelope message", e.Error())
	}
	if e.Reason() != "" {
		t.Fatalf("reason = %q, want empty (no ErrorInfo detail)", e.Reason())
	}

	// The trial gate: a FailedPrecondition envelope with an ErrorInfo detail. We
	// show the human message and expose the machine-readable reason.
	e = newAPIError(resp(http.StatusBadRequest, `{"code":9,`+
		`"message":"trial period has ended",`+
		`"details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"TRIAL_EXPIRED","domain":"jennah.alphaus.cloud"}]}`))
	if !strings.Contains(e.Error(), "trial period has ended") {
		t.Fatalf("message = %q, want the trial-gate sentence", e.Error())
	}
	if e.Reason() != "TRIAL_EXPIRED" {
		t.Fatalf("reason = %q, want TRIAL_EXPIRED", e.Reason())
	}

	// A non-envelope body (e.g. a load balancer's plain-text error) falls back to
	// the trimmed raw body.
	e = newAPIError(resp(http.StatusBadGateway, "upstream connect error\n"))
	if e.Error() != "upstream connect error" {
		t.Fatalf("fallback message = %q, want trimmed raw body", e.Error())
	}

	// Empty body falls back to the standard HTTP status text.
	e = newAPIError(resp(http.StatusInternalServerError, "   "))
	if e.Error() != http.StatusText(http.StatusInternalServerError) {
		t.Fatalf("empty-body message = %q, want status text", e.Error())
	}
}

func TestExitCode(t *testing.T) {
	cases := []struct {
		name string
		err  error
		want int
	}{
		{"nil", nil, 0},
		{"canceled", context.Canceled, 130},
		{"wrapped canceled", fmt.Errorf("run: %w", context.Canceled), 130},
		{"bad request", &apiError{status: http.StatusBadRequest}, 2},
		{"forbidden", &apiError{status: http.StatusForbidden}, 3},
		{"unauthorized", &apiError{status: http.StatusUnauthorized}, 4},
		{"not found", &apiError{status: http.StatusNotFound}, 5},
		{"unimplemented", &apiError{status: http.StatusNotImplemented}, 6},
		{"already exists", &apiError{status: http.StatusConflict}, 7},
		{"other api status", &apiError{status: http.StatusBadGateway}, 1},
		{"wrapped api error", fmt.Errorf("whoami: %w", &apiError{status: http.StatusForbidden}), 3},
		{"generic error", fmt.Errorf("not logged in"), 1},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := ExitCode(tc.err); got != tc.want {
				t.Fatalf("ExitCode(%v) = %d, want %d", tc.err, got, tc.want)
			}
		})
	}
}

// add-commit-preconditions §6.2 — a PreconditionFailure's violation type is
// surfaced as the machine-readable reason.
//
// Without it, `delete-row --if-exists` failing because the row was absent is
// indistinguishable from a malformed request: both are 400, both exit 2. The
// violation type is what a script branches on.
func TestNewAPIErrorReadsPreconditionViolationType(t *testing.T) {
	body := `{"code":9,"message":"operation 0 on table \"orders\" required at least 1 affected rows and affected 0",
	  "details":[{"@type":"type.googleapis.com/google.rpc.PreconditionFailure",
	    "violations":[{"type":"ROW_EXPECTATION_NOT_MET","subject":"operations/0/table/orders",
	                   "description":"required=at_least_1 observed=0"}]}]}`
	e := newAPIError(&http.Response{
		StatusCode: http.StatusBadRequest,
		Body:       io.NopCloser(strings.NewReader(body)),
	})
	if e.Reason() != "ROW_EXPECTATION_NOT_MET" {
		t.Errorf("reason = %q, want ROW_EXPECTATION_NOT_MET", e.Reason())
	}
	if !strings.Contains(e.Error(), "affected 0") {
		t.Errorf("message = %q, want the human-readable status message", e.Error())
	}
	if got := ExitCode(e); got != 2 {
		t.Errorf("exit code = %d, want 2 (400)", got)
	}

	// ErrorInfo still wins where both are present: it is the established field and
	// existing scripts branch on its values.
	both := `{"code":9,"message":"m","details":[
	   {"@type":"type.googleapis.com/google.rpc.PreconditionFailure","violations":[{"type":"ROW_EXPECTATION_NOT_MET"}]},
	   {"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"TRIAL_EXPIRED"}]}`
	e = newAPIError(&http.Response{
		StatusCode: http.StatusBadRequest,
		Body:       io.NopCloser(strings.NewReader(both)),
	})
	if e.Reason() != "TRIAL_EXPIRED" {
		t.Errorf("reason = %q, want TRIAL_EXPIRED to take precedence", e.Reason())
	}
}
