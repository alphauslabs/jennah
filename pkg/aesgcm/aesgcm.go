// Package aesgcm provides symmetric AEAD encryption and decryption built on
// AES-GCM. Ciphertext is encoded with base64 raw-url encoding (no padding) so
// sealed values can be carried safely in URLs, cookies, and database rows.
package aesgcm

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"encoding/base64"
	"fmt"
	"io"
)

// Encrypt encrypts data under key (16, 24, or 32 bytes for AES-128, AES-192,
// or AES-256) with optional additional authenticated data (aad) and returns a
// raw-url base64-encoded blob with the fresh random nonce prepended.
func Encrypt(key, data, aad []byte) ([]byte, error) {
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}

	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}

	nonce := make([]byte, gcm.NonceSize())
	if _, err := io.ReadFull(rand.Reader, nonce); err != nil {
		return nil, err
	}

	sealed := gcm.Seal(nonce, nonce, data, aad)
	ret := base64.RawURLEncoding.EncodeToString(sealed)
	return []byte(ret), nil
}

// Decrypt reverses Encrypt, verifying the GCM authentication tag and aad before
// returning the original plaintext.
func Decrypt(key, data, aad []byte) ([]byte, error) {
	raw, err := base64.RawURLEncoding.DecodeString(string(data))
	if err != nil {
		return nil, err
	}

	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}

	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}

	ns := gcm.NonceSize()
	if len(raw) < ns {
		return nil, fmt.Errorf("ciphertext too short")
	}

	nonce, ciphertext := raw[:ns], raw[ns:]
	return gcm.Open(nil, nonce, ciphertext, aad)
}
