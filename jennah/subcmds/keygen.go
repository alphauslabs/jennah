package subcmds

import (
	"crypto/ed25519"
	"crypto/rand"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"github.com/spf13/cobra"
)

// KeygenCmd generates a PEM-encoded PKCS#8 Ed25519 private key suitable for
// auth.jwtSigningKey. With --out and --if-missing, it is safe to run as an
// idempotent init step in Docker Compose or Kubernetes.
func KeygenCmd() *cobra.Command {
	var (
		outPath   string
		ifMissing bool
	)
	cmd := &cobra.Command{
		Use:   "keygen",
		Short: "Generate a PKCS#8 Ed25519 PEM signing key for auth.jwtSigningKey",
		Long: `Generate a PEM-encoded PKCS#8 Ed25519 private key for auth.jwtSigningKey.

Without --out, writes the PEM key to stdout.
With --out <path>, writes the key with 0600 permissions (creating parent
directories as needed). Pass --if-missing to keep an existing key intact.`,
		RunE: func(cmd *cobra.Command, args []string) error {
			if outPath == "" {
				pemBytes, err := generateEd25519PKCS8PEM()
				if err != nil {
					return err
				}
				_, err = cmd.OutOrStdout().Write(pemBytes)
				return err
			}
			created, err := writeSigningKeyFile(outPath, ifMissing)
			if err != nil {
				return err
			}
			if created {
				_, err = fmt.Fprintf(cmd.OutOrStdout(), "Generated Ed25519 signing key at %s\n", outPath)
			} else {
				_, err = fmt.Fprintf(cmd.OutOrStdout(), "Signing key already exists at %s (kept intact)\n", outPath)
			}
			return err
		},
	}
	cmd.Flags().SortFlags = false
	cmd.Flags().StringVar(&outPath, "out", "", "Write the PEM private key to this file path (mode 0600); defaults to stdout")
	cmd.Flags().BoolVar(&ifMissing, "if-missing", false, "Do not overwrite --out when the file already exists")
	return cmd
}

func generateEd25519PKCS8PEM() ([]byte, error) {
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return nil, fmt.Errorf("generate ed25519 key: %w", err)
	}
	der, err := x509.MarshalPKCS8PrivateKey(priv)
	if err != nil {
		return nil, fmt.Errorf("marshal pkcs8 private key: %w", err)
	}
	return pem.EncodeToMemory(&pem.Block{
		Type:  "PRIVATE KEY",
		Bytes: der,
	}), nil
}

func writeSigningKeyFile(path string, ifMissing bool) (created bool, err error) {
	if ifMissing {
		if info, statErr := os.Stat(path); statErr == nil && info.Size() > 0 {
			return false, nil
		}
	}
	pemBytes, err := generateEd25519PKCS8PEM()
	if err != nil {
		return false, err
	}
	if dir := filepath.Dir(path); dir != "" && dir != "." {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return false, fmt.Errorf("create key directory %q: %w", dir, err)
		}
	}
	if ifMissing {
		f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
		if err != nil {
			if errors.Is(err, os.ErrExist) {
				return false, nil
			}
			return false, fmt.Errorf("create key file %q: %w", path, err)
		}
		if _, werr := f.Write(pemBytes); werr != nil {
			_ = f.Close()
			_ = os.Remove(path)
			return false, fmt.Errorf("write key file %q: %w", path, werr)
		}
		if cerr := f.Close(); cerr != nil {
			return false, fmt.Errorf("close key file %q: %w", path, cerr)
		}
		return true, nil
	}
	if err := os.WriteFile(path, pemBytes, 0o600); err != nil {
		return false, fmt.Errorf("write key file %q: %w", path, err)
	}
	return true, nil
}
