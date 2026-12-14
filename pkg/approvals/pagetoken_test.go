package approvals

import (
	"context"
	"encoding/base64"
	"testing"

	"github.com/alphauslabs/jennah/pkg/pagetoken"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// fix-listing-page-token-errors: both uninterpretable token shapes are
// INVALID_ARGUMENT, refused before a query is built. The store here has no
// Spanner client, so a token that got past the decoder would panic on the query.
func TestListings_UninterpretableTokenIsRefused(t *testing.T) {
	enc := base64.RawURLEncoding.EncodeToString
	s := &Store{}
	ctx := context.Background()
	check := func(t *testing.T, name string, err error) {
		t.Helper()
		if status.Code(err) != codes.InvalidArgument || status.Convert(err).Message() != pagetoken.Message {
			t.Errorf("%s: got %v, want InvalidArgument with pagetoken.Message", name, err)
		}
	}

	t.Run("ListApprovals", func(t *testing.T) {
		for name, tok := range map[string]string{
			"not base64": "!!!not base64!!!",
			"not utf-8":  enc([]byte("2026-09-29T00:00:00Z|\xff\xfe")),
		} {
			_, _, err := unpage(s.List(ctx, "e1", ListFilter{}, 10, tok))
			check(t, name, err)
		}
	})

	t.Run("ListApprovers", func(t *testing.T) {
		for name, tok := range map[string]string{
			"not base64": "!!!not base64!!!",
			"not utf-8":  enc([]byte("\xff\xfe")),
		} {
			_, _, err := s.ListAllowlist(ctx, "e1", 10, tok)
			check(t, name, err)
		}
	})
}
