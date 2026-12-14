// Package pagetoken is the one encoding for keyset page tokens: unpadded
// URL-safe base64 of a text payload. Every paginated listing decodes through
// Decode so the refusal of an uninterpretable token lives in one place
// (fix-listing-page-token-errors).
//
// Each caller keeps its own payload format (a bare id, "nanos\x00id",
// "RFC3339|id"). This package only guarantees the payload is the platform's
// encoding AND valid UTF-8, because every payload is bound, in whole or in part,
// as a Spanner STRING parameter and Spanner refuses non-UTF-8 bytes there. Left
// to the query, that refusal surfaces as a server error for what is a bad
// request.
package pagetoken

import (
	"encoding/base64"
	"errors"
	"unicode/utf8"
)

// ErrInvalid is returned for a token Decode cannot interpret.
var ErrInvalid = errors.New("pagetoken: invalid page token")

// Message is the caller-facing text for a refused token, for listings that
// carry a single page_token.
const Message = "A page_token is not valid. Pass back a next_page_token exactly as returned by a prior response; tokens are opaque and must not be constructed or edited."

// Encode renders a payload as a page token.
func Encode(b []byte) string { return base64.RawURLEncoding.EncodeToString(b) }

// Decode returns the payload of a token produced by Encode, or ErrInvalid when
// the token is not unpadded URL-safe base64 or its payload is not UTF-8.
//
// An empty token means "first page" to every caller and is handled there; it
// is not special here.
func Decode(tok string) ([]byte, error) {
	raw, err := base64.RawURLEncoding.DecodeString(tok)
	if err != nil || !utf8.Valid(raw) {
		return nil, ErrInvalid
	}
	return raw, nil
}
