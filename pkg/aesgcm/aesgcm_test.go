package aesgcm

import (
	"bytes"
	"testing"
)

func TestRoundTrip(t *testing.T) {
	key := bytes.Repeat([]byte{0x42}, 32)
	plaintext := []byte(`{"provider":"github","nonce":"abc"}`)
	aad := []byte("jennah/oauth/web-state/v1")

	sealed, err := Encrypt(key, plaintext, aad)
	if err != nil {
		t.Fatalf("Encrypt: %v", err)
	}
	if bytes.Equal(sealed, plaintext) {
		t.Fatalf("ciphertext matches plaintext")
	}

	got, err := Decrypt(key, sealed, aad)
	if err != nil {
		t.Fatalf("Decrypt: %v", err)
	}
	if !bytes.Equal(got, plaintext) {
		t.Fatalf("Decrypt got %q, want %q", got, plaintext)
	}
}

func TestDecryptRejectsMismatch(t *testing.T) {
	key := bytes.Repeat([]byte{0x11}, 32)
	wrongKey := bytes.Repeat([]byte{0x22}, 32)
	aad := []byte("aad-1")

	sealed, err := Encrypt(key, []byte("secret"), aad)
	if err != nil {
		t.Fatalf("Encrypt: %v", err)
	}

	if _, err := Decrypt(wrongKey, sealed, aad); err == nil {
		t.Fatalf("Decrypt with wrong key succeeded")
	}
	if _, err := Decrypt(key, sealed, []byte("aad-2")); err == nil {
		t.Fatalf("Decrypt with wrong aad succeeded")
	}
	if _, err := Decrypt(key, []byte("short"), aad); err == nil {
		t.Fatalf("Decrypt with short ciphertext succeeded")
	}
}
