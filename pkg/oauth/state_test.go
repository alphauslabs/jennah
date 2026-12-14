package oauth

import (
	"crypto/sha256"
	"testing"
)

func testKey(seed string) []byte {
	k := sha256.Sum256([]byte(seed))
	return k[:]
}

func TestSealOpenRoundTrip(t *testing.T) {
	key := testKey("k1")
	want := &State{
		Provider:    "google",
		ClientType:  "web",
		CSRF:        "csrf-abc",
		Verifier:    "verifier-xyz",
		Nonce:       "nonce-123",
		AppRedirect: "https://jennah.example.com/",
		IssuedAt:    1_700_000_000,
	}
	blob, err := SealState(key, want)
	if err != nil {
		t.Fatalf("SealState: %v", err)
	}
	got, err := OpenState(key, blob)
	if err != nil {
		t.Fatalf("OpenState: %v", err)
	}
	if *got != *want {
		t.Fatalf("round trip mismatch:\n got=%+v\nwant=%+v", got, want)
	}
}

func TestOpenWrongKeyFails(t *testing.T) {
	blob, err := SealState(testKey("k1"), &State{CSRF: "x"})
	if err != nil {
		t.Fatalf("SealState: %v", err)
	}
	if _, err := OpenState(testKey("k2"), blob); err == nil {
		t.Fatal("OpenState with wrong key should fail")
	}
}

func TestOpenTamperedFails(t *testing.T) {
	key := testKey("k1")
	blob, err := SealState(key, &State{CSRF: "x"})
	if err != nil {
		t.Fatalf("SealState: %v", err)
	}
	// Flip a character in the middle of the blob.
	b := []byte(blob)
	b[len(b)/2] ^= 0x01
	if _, err := OpenState(key, string(b)); err == nil {
		t.Fatal("OpenState on tampered blob should fail")
	}
}

func TestRandStringUnique(t *testing.T) {
	a, err := RandString(24)
	if err != nil {
		t.Fatalf("RandString: %v", err)
	}
	b, err := RandString(24)
	if err != nil {
		t.Fatalf("RandString: %v", err)
	}
	if a == "" || a == b {
		t.Fatalf("RandString not random: a=%q b=%q", a, b)
	}
}
