package pagetoken

import (
	"encoding/base64"
	"errors"
	"testing"
)

func TestRoundTrip(t *testing.T) {
	for _, p := range []string{
		"agent-1",
		"1700000000123456789\x00chunk-1",
		"2026-09-29T01:02:03.000000004Z|appr-1",
		"id with spaces/and+slashes=",
		"",
	} {
		got, err := Decode(Encode([]byte(p)))
		if err != nil {
			t.Fatalf("round-trip %q: %v", p, err)
		}
		if string(got) != p {
			t.Fatalf("round-trip changed the payload: got %q want %q", got, p)
		}
	}
}

// A token that is not the platform's encoding, or that decodes to bytes that
// are not text, is refused rather than handed to a query.
func TestUninterpretableIsRefused(t *testing.T) {
	for name, tok := range map[string]string{
		"not base64":    "!!!not base64!!!",
		"padded base64": base64.URLEncoding.EncodeToString([]byte("agent-1")),
		"std alphabet":  base64.RawStdEncoding.EncodeToString([]byte{0xfb, 0xff}),
		"not utf-8":     Encode([]byte("\xff\xfe")),
		"utf-8 prefix":  Encode([]byte("agent-\xff\xfe")),
	} {
		if _, err := Decode(tok); !errors.Is(err, ErrInvalid) {
			t.Errorf("%s (%q): got %v, want ErrInvalid", name, tok, err)
		}
	}
}

// Decode does not treat "" as "no token": that is each caller's decision, made
// before it calls Decode. The empty string decodes to the empty payload.
func TestEmptyIsNotSpecial(t *testing.T) {
	got, err := Decode("")
	if err != nil || len(got) != 0 {
		t.Fatalf(`Decode(""): got (%q, %v), want empty payload and no error`, got, err)
	}
}
