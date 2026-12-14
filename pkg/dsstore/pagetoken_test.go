package dsstore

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
func TestListDatasets_UninterpretableTokenIsRefused(t *testing.T) {
	s := &Store{}
	for name, tok := range map[string]string{
		"not base64": "!!!not base64!!!",
		"not utf-8":  base64.RawURLEncoding.EncodeToString([]byte("\xff\xfe")),
	} {
		_, _, err := s.ListDatasets(context.Background(), "e1", 3, tok, sel(t, "*"))
		if status.Code(err) != codes.InvalidArgument || status.Convert(err).Message() != pagetoken.Message {
			t.Errorf("%s: got %v, want InvalidArgument with pagetoken.Message", name, err)
		}
	}
}
