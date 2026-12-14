package agentstore

import (
	"context"
	"encoding/base64"
	"errors"
	"testing"
	"time"
)

// fix-listing-page-token-errors: a token that decodes to bytes that are not text
// is refused before a query is built. The store here has no Spanner client, so a
// token that got past the decoder would panic on the query rather than return.
func TestListAgents_UninterpretableTokenIsRefused(t *testing.T) {
	s := &Store{}
	for name, tok := range map[string]string{
		"not base64": "!!!not base64!!!",
		"not utf-8":  base64.RawURLEncoding.EncodeToString([]byte("\xff\xfe")),
	} {
		_, _, err := s.ListAgents(context.Background(), "ent-1", 50, tok, blanketGrants(), ScopeKindAgent)
		if !errors.Is(err, ErrInvalidPageToken) {
			t.Errorf("%s: got %v, want ErrInvalidPageToken", name, err)
		}
	}
}

// A cursor of the right shape whose id is not text is refused, rather than bound
// as a STRING parameter Spanner will reject.
func TestPageCursor_NonUTF8IsRefused(t *testing.T) {
	tok := base64.RawURLEncoding.EncodeToString([]byte("1700000000000000000\x00\xff\xfe"))
	if _, err := decodePageCursor(tok); !errors.Is(err, ErrInvalidPageToken) {
		t.Fatalf("got %v, want ErrInvalidPageToken", err)
	}
	// The same shape with a text id still decodes.
	if _, err := decodePageCursor(encodePageCursor(time.Unix(0, 1).UTC(), "chunk-1")); err != nil {
		t.Fatalf("valid cursor: %v", err)
	}
}
