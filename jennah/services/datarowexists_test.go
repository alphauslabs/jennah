package services

import (
	"net/http"
	"strings"
	"testing"

	"github.com/alphauslabs/jennah/pkg/dsstore"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// fix-data-insert-already-exists §2: a caller's own duplicate primary key reaches
// the wire as AlreadyExists, which is what insert-if-absent depends on. Before this
// it fell through dataErr's default and was answered as Internal, the same status
// an outage gets.

// backendRowExists is what Spanner reports for a duplicate key, carrying every
// piece of text that must NOT reach the caller: the minted physical table name and
// a key led by the EnterpriseId and DatasetId clamp values.
const backendRowExists = "Row [e1-secret-ent,acme.prod,a1] in table ds_7f3a9c_accounts_v3 already exists"

func sampleRowExists(opIndex int, table string) error {
	return dsstore.NewRowExistsError(opIndex, table, status.Error(codes.AlreadyExists, backendRowExists))
}

// §2.1: the code, and a message composed from what the store could attribute.
func TestRowConflictIsAlreadyExists(t *testing.T) {
	cases := []struct {
		name    string
		err     error
		wantHas []string
	}{
		{"exact", sampleRowExists(0, "claims"),
			[]string{`operation 0:`, `table "claims"`, "nothing was written"}},
		{"table only", sampleRowExists(-1, "claims"),
			[]string{`table "claims"`, "could not be attributed to one operation", "nothing was written"}},
		{"unattributed", sampleRowExists(-1, ""),
			[]string{"could not be attributed to one operation or table", "nothing was written"}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			st, ok := status.FromError(dataErr("CommitData", "e1", c.err))
			if !ok {
				t.Fatal("dataErr did not return a gRPC status")
			}
			if st.Code() != codes.AlreadyExists {
				t.Fatalf("code = %v, want AlreadyExists (Internal here is the defect being fixed)", st.Code())
			}
			for _, want := range c.wantHas {
				if !strings.Contains(st.Message(), want) {
					t.Errorf("message %q lacks %q", st.Message(), want)
				}
			}
			if c.name == "unattributed" && strings.Contains(st.Message(), "operation 0") {
				t.Error("an unattributed conflict named an operation")
			}
		})
	}
}

// §2.2: nothing from the backend's text leaks, in any attribution case.
func TestRowConflictLeaksNoBackendText(t *testing.T) {
	for _, err := range []error{sampleRowExists(0, "claims"), sampleRowExists(-1, "claims"), sampleRowExists(-1, "")} {
		st, _ := status.FromError(dataErr("CommitData", "e1", err))
		for _, leak := range []string{"ds_7f3a9c_accounts_v3", "e1-secret-ent", "acme.prod", "Row [", backendRowExists} {
			if strings.Contains(st.Message(), leak) {
				t.Errorf("message %q carries backend text %q", st.Message(), leak)
			}
		}
		if len(st.Details()) != 0 {
			t.Errorf("unexpected details %v: the code alone identifies this condition", st.Details())
		}
	}
}

// §2.3: and through the REST gateway it is HTTP 409, which jnh already maps to
// exit code 7 and reason ALREADY_EXISTS (jnh/subcmds/errors_test.go).
func TestRowConflictIsHTTP409OverREST(t *testing.T) {
	srv := serveGateway(t, dataErr("CommitData", "e1", sampleRowExists(0, "claims")))
	code, ge := commitOverREST(t, srv)
	if code != http.StatusConflict {
		t.Fatalf("HTTP status = %d, want 409", code)
	}
	if ge.Code != int(codes.AlreadyExists) {
		t.Errorf("body code = %d, want %d", ge.Code, codes.AlreadyExists)
	}
	if !strings.Contains(ge.Message, `table "claims"`) {
		t.Errorf("REST message %q lost the attribution", ge.Message)
	}
}
