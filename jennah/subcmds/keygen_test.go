package subcmds

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/alphauslabs/jennah/pkg/token"
)

func TestKeygenProducesValidTokenSigner(t *testing.T) {
	dir := t.TempDir()
	keyPath := filepath.Join(dir, "keys", "jwt.pem")

	created, err := writeSigningKeyFile(keyPath, true)
	if err != nil {
		t.Fatalf("first writeSigningKeyFile: %v", err)
	}
	if !created {
		t.Fatal("expected first call to create key")
	}
	firstBytes, err := os.ReadFile(keyPath)
	if err != nil {
		t.Fatalf("read key: %v", err)
	}
	if _, err := token.NewSigner(firstBytes, "http://localhost:8090", "jennah", time.Hour); err != nil {
		t.Fatalf("token.NewSigner rejected generated key: %v", err)
	}

	// Second call with ifMissing=true preserves the exact key bytes.
	created, err = writeSigningKeyFile(keyPath, true)
	if err != nil {
		t.Fatalf("second writeSigningKeyFile: %v", err)
	}
	if created {
		t.Fatal("expected second call with ifMissing=true to keep existing key")
	}
	secondBytes, err := os.ReadFile(keyPath)
	if err != nil {
		t.Fatalf("re-read key: %v", err)
	}
	if !bytes.Equal(firstBytes, secondBytes) {
		t.Fatal("expected existing key bytes to remain unchanged")
	}
}
