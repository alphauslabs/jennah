package authstore

import (
	"errors"
	"strings"
	"testing"

	"cloud.google.com/go/spanner"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// TestMapSingleRootViolation covers the error surface: a MembershipsSingleRoot
// violation becomes ErrSingleRootViolation, and nothing else is swallowed. The
// discrimination has to be on the index name rather than the code, because Spanner
// reports every unique-index violation as AlreadyExists and that is also the honest
// code for "already a member" on these same paths.
func TestMapSingleRootViolation(t *testing.T) {
	// Real shape of the message, as observed against Spanner:
	// UNIQUE violation on index MembershipsSingleRoot,  duplicate key: {String("e1"), Bool(true)} in this transaction.
	violation := spanner.ToSpannerError(status.Error(codes.AlreadyExists,
		`UNIQUE violation on index MembershipsSingleRoot,  duplicate key: {String("e1"), Bool(true)} in this transaction.`))

	otherIndex := spanner.ToSpannerError(status.Error(codes.AlreadyExists,
		`UNIQUE violation on index RolesByName,  duplicate key: {String("e1"), String("dev")} in this transaction.`))

	notFound := spanner.ToSpannerError(status.Error(codes.NotFound, "row not found"))

	cases := []struct {
		name string
		in   error
		want error // nil means "returned unchanged"
	}{
		{"nil stays nil", nil, nil},
		{"single-root violation maps", violation, ErrSingleRootViolation},
		{"a different unique index is not ours", otherIndex, nil},
		{"a non-AlreadyExists error is untouched", notFound, nil},
		{"a plain error is untouched", errors.New("boom"), nil},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := mapSingleRootViolation("TestOp", c.in)
			switch {
			case c.want != nil:
				if !errors.Is(got, c.want) {
					t.Fatalf("got %v, want %v", got, c.want)
				}
			default:
				if got != c.in {
					t.Fatalf("error was rewritten: got %v, want it unchanged (%v)", got, c.in)
				}
			}
		})
	}
}

// TestSingleRootIndexNameMatchesDDL keeps the string the error mapping matches on in
// step with the index the DDL actually creates. They live in different files and a
// rename would otherwise silently disable the mapping.
func TestSingleRootIndexNameMatchesDDL(t *testing.T) {
	found := false
	for _, stmt := range DDL {
		if strings.Contains(stmt, "UNIQUE NULL_FILTERED INDEX") && strings.Contains(stmt, singleRootIndex) {
			found = true
			break
		}
	}
	if !found {
		t.Fatalf("no UNIQUE NULL_FILTERED index named %q in DDL — the error mapping in "+
			"mapSingleRootViolation would silently stop matching", singleRootIndex)
	}
}
