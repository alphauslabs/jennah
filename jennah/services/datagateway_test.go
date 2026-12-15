package services

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	datastorepb "github.com/alphauslabs/jennah-sdk-go/jennah/datastore/v1"
	"github.com/alphauslabs/jennah/pkg/dsstore"
	"github.com/grpc-ecosystem/grpc-gateway/v2/runtime"
	"google.golang.org/genproto/googleapis/rpc/errdetails"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"
)

// add-commit-preconditions §4 — HOW THE FAILURE REACHES A CALLER.
//
// The status CODE cannot identify the cause on this method: reject-on-truncation
// already answers FailedPrecondition here, for the same good reason (a well-formed
// request whose own policy refused the outcome). So a compare-and-set loop that
// retries on the code alone would spin forever on a truncated embedding.
//
// These assert the structured detail that resolves it, and assert it THROUGH THE
// REST GATEWAY rather than only at the gRPC handler — a status detail that a gRPC
// client can read but a REST client cannot would leave every non-gRPC caller back
// on the ambiguous code.

// stubDataService serves one canned error, so the gateway is exercised against
// exactly the status dataErr produces.
type stubDataService struct {
	datastorepb.UnimplementedDataServiceServer
	err error
}

func (s *stubDataService) CommitData(context.Context, *datastorepb.CommitDataRequest) (*datastorepb.CommitDataResponse, error) {
	return nil, s.err
}

// serveGateway stands up a real gRPC server and the generated grpc-gateway in
// front of it, and returns an HTTP test server speaking the public REST route.
func serveGateway(t *testing.T, err error) *httptest.Server {
	t.Helper()
	lis, lerr := net.Listen("tcp", "127.0.0.1:0")
	if lerr != nil {
		t.Fatalf("listen: %v", lerr)
	}
	gs := grpc.NewServer()
	datastorepb.RegisterDataServiceServer(gs, &stubDataService{err: err})
	go func() { _ = gs.Serve(lis) }()
	t.Cleanup(gs.Stop)

	conn, cerr := grpc.NewClient(lis.Addr().String(), grpc.WithTransportCredentials(insecure.NewCredentials()))
	if cerr != nil {
		t.Fatalf("dial: %v", cerr)
	}
	t.Cleanup(func() { conn.Close() })

	// The SAME registration jennah-proxy performs, so the marshaling and error
	// handling under test are the deployed ones rather than a test-local
	// approximation.
	gwMux := runtime.NewServeMux()
	if rerr := datastorepb.RegisterDataServiceHandler(context.Background(), gwMux, conn); rerr != nil {
		t.Fatalf("register gateway handler: %v", rerr)
	}
	srv := httptest.NewServer(gwMux)
	t.Cleanup(srv.Close)
	return srv
}

// gatewayError is the shape grpc-gateway renders a status into.
type gatewayError struct {
	Code    int              `json:"code"`
	Message string           `json:"message"`
	Details []map[string]any `json:"details"`
}

func commitOverREST(t *testing.T, srv *httptest.Server) (int, gatewayError) {
	t.Helper()
	resp, err := http.Post(srv.URL+"/v1/datasets/acme.prod/data:commit",
		"application/json", strings.NewReader(`{"operations":[]}`))
	if err != nil {
		t.Fatalf("POST: %v", err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	var ge gatewayError
	if err := json.Unmarshal(body, &ge); err != nil {
		t.Fatalf("response body is not a gateway error: %v\n%s", err, body)
	}
	return resp.StatusCode, ge
}

// samplePreconditionErr is the error a lost compare-and-set produces, built the
// way the handler builds it.
func samplePreconditionErr() error {
	return dataErr("CommitData", "e1", &dsstore.PreconditionError{
		OpIndex: 2, Table: "accounts", Kind: dsstore.ExpectExactly, Expected: 1, Observed: 0,
	})
}

// §4.1 / §4.3 — the code is FailedPrecondition, never Aborted, and the detail
// carries the operation, the table, and both counts.
func TestPreconditionFailureCarriesAMachineReadableDetail(t *testing.T) {
	err := samplePreconditionErr()
	st, ok := status.FromError(err)
	if !ok {
		t.Fatalf("err = %v, which is not a gRPC status", err)
	}
	// ABORTED means "the transaction conflicted; replay it", and the Spanner client
	// library acts on it. A precondition failure replayed blindly either fails
	// identically or succeeds against a state the caller never evaluated.
	if st.Code() == codes.Aborted {
		t.Fatal("a precondition failure reported codes.Aborted; every layer treats that as replay-me, which turns a refused write into a lost update")
	}
	if st.Code() != codes.FailedPrecondition {
		t.Fatalf("code = %v, want FailedPrecondition", st.Code())
	}

	var found *errdetails.PreconditionFailure_Violation
	for _, d := range st.Details() {
		pf, ok := d.(*errdetails.PreconditionFailure)
		if !ok || len(pf.GetViolations()) == 0 {
			continue
		}
		found = pf.GetViolations()[0]
		break
	}
	if found == nil {
		t.Fatalf("the status carries no PreconditionFailure detail: %v", st.Details())
	}
	if found.GetType() != preconditionViolationType {
		t.Errorf("violation type = %q, want %q", found.GetType(), preconditionViolationType)
	}
	for _, want := range []string{"2", "accounts"} {
		if !strings.Contains(found.GetSubject(), want) {
			t.Errorf("violation subject %q does not name %q", found.GetSubject(), want)
		}
	}
	for _, want := range []string{"exactly_1", "observed=0"} {
		if !strings.Contains(found.GetDescription(), want) {
			t.Errorf("violation description %q does not carry %q", found.GetDescription(), want)
		}
	}
}

// §4.4 — the failure discloses no physical identifier and nothing about a table
// outside the caller's dataset. Both the index and the logical name come from what
// the caller sent, so there is nothing else in it to leak.
func TestPreconditionFailureDisclosesNoPhysicalIdentifier(t *testing.T) {
	st, _ := status.FromError(samplePreconditionErr())
	rendered := st.Message()
	for _, d := range st.Details() {
		rendered += fmt.Sprintf(" %v", d)
	}
	// A minted physical name is what a leak would look like.
	physical := dsstore.MintTableName("e1", "acme.prod", "accounts")
	if strings.Contains(rendered, physical) {
		t.Errorf("the failure discloses the physical table name %q: %s", physical, rendered)
	}
	for _, leak := range []string{"EnterpriseId", "DatasetId", "e1"} {
		if strings.Contains(rendered, leak) {
			t.Errorf("the failure discloses %q: %s", leak, rendered)
		}
	}
	if !strings.Contains(rendered, "accounts") {
		t.Error("the failure does not name the logical table, which the caller needs to act on it")
	}
}

// §4.2 — THE DETAIL SURVIVES THE REST GATEWAY, and a non-gRPC caller can tell an
// unmet expectation from a rejected truncation, which reports the same code.
func TestPreconditionFailureSurvivesTheRESTGateway(t *testing.T) {
	code, ge := commitOverREST(t, serveGateway(t, samplePreconditionErr()))
	if code != http.StatusBadRequest {
		t.Fatalf("HTTP status = %d, want 400 (FailedPrecondition)", code)
	}
	if ge.Code != int(codes.FailedPrecondition) {
		t.Errorf("body code = %d, want %d", ge.Code, codes.FailedPrecondition)
	}
	if len(ge.Details) == 0 {
		t.Fatalf("the REST body carries no details; a non-gRPC caller cannot tell this from a truncation: %+v", ge)
	}
	raw, _ := json.Marshal(ge.Details)
	for _, want := range []string{"PreconditionFailure", preconditionViolationType, "accounts", "observed=0"} {
		if !strings.Contains(string(raw), want) {
			t.Errorf("the REST detail does not carry %q: %s", want, raw)
		}
	}

	// THE DISCRIMINATION, stated as one assertion. A truncation refusal reports the
	// same code and the same HTTP status, and must NOT carry this violation type —
	// otherwise a compare-and-set loop retrying on "precondition failed" would spin
	// forever on content it needs to split instead.
	truncCode, truncBody := commitOverREST(t, serveGateway(t,
		dataErr("CommitData", "e1", fmt.Errorf("%w: docs.embedding", dsstore.ErrTruncated))))
	if truncCode != code {
		t.Fatalf("truncation returned HTTP %d and a precondition failure %d; the test's premise is that they are indistinguishable by status", truncCode, code)
	}
	truncRaw, _ := json.Marshal(truncBody.Details)
	if strings.Contains(string(truncRaw), preconditionViolationType) {
		t.Errorf("a truncation refusal carries the row-expectation violation type; the two conditions are not distinguishable: %s", truncRaw)
	}
}

// A commit refused by a precondition returns an ERROR, never a receipt reporting
// zero rows. A receipt carries a commit timestamp and per-table counts and exists
// to evidence what was persisted; one issued for a commit that wrote nothing would
// attest to something that did not happen.
func TestPreconditionFailureIsNeverAZeroCountReceipt(t *testing.T) {
	_, ge := commitOverREST(t, serveGateway(t, samplePreconditionErr()))
	if ge.Code == 0 {
		t.Fatal("the gateway returned a success body for a refused commit")
	}
	if strings.Contains(strings.ToLower(ge.Message), "commit_timestamp") {
		t.Error("the failure carries a commit timestamp, which would evidence a write that did not happen")
	}
}

// The oneof is read as a BRANCH, not through GetExactly — which is the whole
// reason D1 made the expectation a message. `exactly: 0` is assert-absence, and a
// bare int64 (or an accessor that answers 0 for an absent message) would make it
// indistinguishable from no precondition at all and silently drop it.
func TestToExpectationPreservesPresence(t *testing.T) {
	for _, tc := range []struct {
		name string
		in   *datastorepb.RowExpectation
		want *dsstore.RowExpectation
	}{
		{"absent is no precondition", nil, nil},
		{"exactly zero is a real precondition",
			&datastorepb.RowExpectation{Kind: &datastorepb.RowExpectation_Exactly{Exactly: 0}},
			&dsstore.RowExpectation{Kind: dsstore.ExpectExactly, Count: 0}},
		{"exactly one",
			&datastorepb.RowExpectation{Kind: &datastorepb.RowExpectation_Exactly{Exactly: 1}},
			&dsstore.RowExpectation{Kind: dsstore.ExpectExactly, Count: 1}},
		{"at least one",
			&datastorepb.RowExpectation{Kind: &datastorepb.RowExpectation_AtLeastOne{AtLeastOne: true}},
			&dsstore.RowExpectation{Kind: dsstore.ExpectAtLeastOne}},
		{"at_least_one false states no condition",
			&datastorepb.RowExpectation{Kind: &datastorepb.RowExpectation_AtLeastOne{AtLeastOne: false}},
			nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := toExpectation(tc.in)
			if err != nil {
				t.Fatalf("toExpectation: %v", err)
			}
			switch {
			case tc.want == nil && got != nil:
				t.Fatalf("got %+v, want no precondition", got)
			case tc.want != nil && got == nil:
				t.Fatalf("got no precondition, want %+v", tc.want)
			case tc.want != nil && (*got != *tc.want):
				t.Fatalf("got %+v, want %+v", *got, *tc.want)
			}
		})
	}

	// A field that was SET but says nothing is refused rather than read as absent:
	// "no condition" and "a condition I failed to state" are different, and a caller
	// cannot tell them apart from a silent acceptance.
	if _, err := toExpectation(&datastorepb.RowExpectation{}); err == nil {
		t.Fatal("an empty RowExpectation was accepted as no precondition")
	}
}

// add-commit-idempotency §6.3 — the three commit outcomes must stay distinguishable AT
// THE WIRE, not only inside the store. dataErr is where that is decided, and the codes
// it picks are the whole signal a caller branches on.
func TestIdempotencyErrorsMapToDistinctCodes(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
		want codes.Code
	}{
		{
			// A key spent on a different request. InvalidArgument, because the request
			// is wrong relative to the caller's own history and must be CHANGED (mint a
			// new key) rather than resolved by looking up what already exists.
			name: "reused key",
			err:  fmt.Errorf("%w: %q", dsstore.ErrIdempotencyKeyReused, "key-1"),
			want: codes.InvalidArgument,
		},
		{
			// A key too long for the column: malformed input, same class.
			name: "oversized key",
			err:  fmt.Errorf("%w: too long", dsstore.ErrInvalidIdempotencyKey),
			want: codes.InvalidArgument,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := dataErr("CommitData", "e1", tc.err)
			if status.Code(got) != tc.want {
				t.Fatalf("code = %v, want %v (err: %v)", status.Code(got), tc.want, got)
			}
			// Never Internal: these are conditions of the caller's request, and reporting
			// them as server faults both misattributes the failure and hides the fix.
			if status.Code(got) == codes.Internal {
				t.Error("reported as an internal error")
			}
		})
	}

	// A reused key must NOT collapse into the code a duplicate primary key uses. That
	// code is already spoken for on this method by the caller's own row conflicts (which
	// reach dataErr's default branch today), so sharing it would leave a caller unable
	// to tell a spent key from a colliding row.
	reused := dataErr("CommitData", "e1", fmt.Errorf("%w: k", dsstore.ErrIdempotencyKeyReused))
	if status.Code(reused) == codes.AlreadyExists {
		t.Error("a reused key carries AlreadyExists; a caller cannot separate it from a duplicate row")
	}
	// The message has to carry the instruction, since the status code cannot.
	if !strings.Contains(status.Convert(reused).Message(), "new idempotency key") {
		t.Errorf("the refusal does not say what to do about it: %q", status.Convert(reused).Message())
	}
}

// A JSON value the backend refuses must reach the caller as InvalidArgument, not
// dataErr's default Internal. The refusal is deterministic, and a sender that reads
// Internal as transient retries the same document until its queue gives up on it.
func TestInvalidJSONMapsToInvalidArgument(t *testing.T) {
	err := dataErr("CommitData", "e1",
		fmt.Errorf("%w: the number 1e400 cannot be stored as a double without losing precision", dsstore.ErrInvalidJSON))

	if got := status.Code(err); got != codes.InvalidArgument {
		t.Fatalf("code = %v, want InvalidArgument (err: %v)", got, err)
	}
	msg := status.Convert(err).Message()
	if !strings.Contains(msg, "1e400") {
		t.Errorf("message does not name the refused number: %q", msg)
	}
	if !strings.Contains(msg, "nothing was written") {
		t.Errorf("message does not state that the commit wrote nothing: %q", msg)
	}
}

// add-column-expressions §4.3 - an overflow must reach the caller as OutOfRange with
// its cause intact, NOT as dataErr's default Internal.
//
// The distinction is the whole point of classifying it: "The request could not be
// completed." tells a caller nothing about a counter that hit its type's ceiling, and
// it misattributes a condition of their data as a server fault. The spec requires a
// typed, non-generic error, and the default branch is neither.
func TestArithmeticOverflowMapsToOutOfRange(t *testing.T) {
	err := dataErr("CommitData", "e1",
		fmt.Errorf(`%w: table "totals", column(s) total: int64 overflow`, dsstore.ErrArithmeticOverflow))

	if got := status.Code(err); got != codes.OutOfRange {
		t.Fatalf("code = %v, want OutOfRange (err: %v)", got, err)
	}
	msg := status.Convert(err).Message()
	// The column is what makes it actionable - Spanner's own message does not name it.
	if !strings.Contains(msg, "total") {
		t.Errorf("message does not name the column responsible: %q", msg)
	}
	// A caller must know there is no partial state to reconcile before retrying.
	if !strings.Contains(msg, "nothing was written") {
		t.Errorf("message does not state that the commit wrote nothing: %q", msg)
	}
}

// The rule that gates the feature: an expression commit with no key is refused as a
// malformed request, not as a server fault or a conflict.
func TestUnkeyedExpressionCommitIsInvalidArgument(t *testing.T) {
	err := dataErr("CommitData", "e1",
		fmt.Errorf(`%w: table "totals" carries a column expression`, dsstore.ErrInvalidQuery))
	if got := status.Code(err); got != codes.InvalidArgument {
		t.Fatalf("code = %v, want InvalidArgument (err: %v)", got, err)
	}
}
