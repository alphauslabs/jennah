package subcmds

import (
	"context"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"cloud.google.com/go/spanner"
	"github.com/alphauslabs/jennah/jennah/app"
	"github.com/alphauslabs/jennah/jennah/params"
	"github.com/alphauslabs/jennah/pkg/authstore"
	"github.com/alphauslabs/jennah/pkg/authz"
	jstorage "github.com/alphauslabs/jennah/pkg/storage"
	"github.com/alphauslabs/jennah/pkg/token"
	yaml "github.com/goccy/go-yaml"
	"github.com/golang/glog"
	"github.com/spf13/cobra"
)

const bootstrapProvider = "local"

type bootstrapOptions struct {
	Email          string
	DisplayName    string
	EnterpriseName string
	Label          string
	ExpiresIn      time.Duration
	Scopes         []string
	Raw            bool
}

type bootstrapResult struct {
	UserID       string
	EnterpriseID string
	Email        string
	IsNewUser    bool
	KeyID        string
	Last4        string
	APIKey       string
	ExpiresAt    *time.Time
	Scopes       []string
}

// BootstrapCmd creates or reuses a local root account and enterprise in the
// configured control-plane database, then mints a one-time jennah_sk_ API key.
// It enables local Docker Compose testing and headless self-hosted automation
// without requiring an external OAuth or OIDC provider first.
func BootstrapCmd() *cobra.Command {
	var opts bootstrapOptions
	cmd := &cobra.Command{
		Use:   "bootstrap",
		Short: "Seed a local root account, enterprise, and API key for self-hosted setup",
		Long: `Create (or reuse) a local root account and enterprise in the configured
control-plane database and mint a jennah_sk_ API key with blanket data-plane
reach across agents, datasets, and subjects.

Run after 'jennah migrate'. Re-running with the same --email reuses the
existing user and enterprise and mints a fresh API key. The raw key is printed
once; only its SHA-256 hash is stored.

Use --raw to print only the API key on stdout for scripting:
  export JENNAH_API_KEY=$(jennah bootstrap --config /etc/jennah/config.yaml --raw)`,
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx := cmd.Context()
			if ctx == nil {
				ctx = context.Background()
			}
			if params.Config == "" {
				return fmt.Errorf("--config is required")
			}
			b, err := os.ReadFile(params.Config)
			if err != nil {
				return fmt.Errorf("read config %q: %w", params.Config, err)
			}
			var cfg app.Config
			if err := yaml.Unmarshal(b, &cfg); err != nil {
				return fmt.Errorf("parse config: %w", err)
			}
			storageCfg, err := cfg.ResolveStorageConfig()
			if err != nil {
				return fmt.Errorf("invalid storage config: %w", err)
			}

			authBackend, closeFn, err := openBootstrapAuthStore(ctx, storageCfg)
			if err != nil {
				return err
			}
			defer closeFn()

			res, err := bootstrapAccountAndKey(ctx, authBackend, opts)
			if err != nil {
				return err
			}
			return writeBootstrapResult(cmd.OutOrStdout(), res, opts.Raw)
		},
	}
	cmd.Flags().SortFlags = false
	cmd.Flags().StringVar(&opts.Email, "email", "dev@localhost", "Account email address (reuses existing local user when repeated)")
	cmd.Flags().StringVar(&opts.DisplayName, "name", "Local Admin", "Display name for the bootstrapped user")
	cmd.Flags().StringVar(&opts.EnterpriseName, "enterprise", "Local Dev", "Enterprise name used when creating a new local user")
	cmd.Flags().StringVar(&opts.Label, "label", "bootstrap", "Label for the minted API key")
	cmd.Flags().DurationVar(&opts.ExpiresIn, "expires-in", 0, "Optional API key lifetime (e.g. 720h; 0 means no expiration)")
	cmd.Flags().StringSliceVar(&opts.Scopes, "scopes", nil, "Explicit API key permission scopes (default: all non-management data-plane permissions)")
	cmd.Flags().BoolVar(&opts.Raw, "raw", false, "Print only the raw API key to stdout")
	return cmd
}

func openBootstrapAuthStore(ctx context.Context, storageCfg jstorage.Config) (authstore.Backend, func(), error) {
	if storageCfg.Driver == jstorage.DriverPostgres {
		if err := resolveStorageSecrets(ctx, &storageCfg); err != nil {
			return nil, nil, fmt.Errorf("resolve postgres secrets: %w", err)
		}
		bundle, err := jstorage.Open(ctx, storageCfg)
		if err != nil {
			return nil, nil, fmt.Errorf("open postgres storage: %w", err)
		}
		if bundle.Auth == nil {
			_ = bundle.CloseBundle()
			return nil, nil, fmt.Errorf("postgres storage driver provides no auth store")
		}
		return bundle.Auth, func() {
			if cerr := bundle.CloseBundle(); cerr != nil {
				glog.Errorf("bootstrap: close postgres storage: %v", cerr)
			}
		}, nil
	}

	mainDB := storageCfg.Spanner.ControlPlaneDB
	if mainDB == "" {
		return nil, nil, fmt.Errorf("mainDB missing from config")
	}
	sc, err := spanner.NewClient(ctx, mainDB)
	if err != nil {
		return nil, nil, fmt.Errorf("open spanner client: %w", err)
	}
	return authstore.New(sc), sc.Close, nil
}

// defaultBootstrapKeyScopes returns every concrete non-management permission in
// the catalog so a bootstrapped key can exercise agents, memory, datasets,
// schemas, and approvals immediately while respecting the API key security
// boundary (keys never hold management-class permissions).
func defaultBootstrapKeyScopes() []string {
	cat := authz.Catalog()
	out := make([]string, 0, len(cat))
	for _, p := range cat {
		if !authz.IsManagement(p) {
			out = append(out, string(p))
		}
	}
	return out
}

func resolveBootstrapScopes(requested []string) ([]string, error) {
	if len(requested) == 0 {
		return defaultBootstrapKeyScopes(), nil
	}
	seen := make(map[string]bool, len(requested))
	out := make([]string, 0, len(requested))
	for _, raw := range requested {
		s := strings.TrimSpace(raw)
		if s == "" {
			continue
		}
		p := authz.Permission(s)
		if !authz.IsKnown(p) {
			return nil, fmt.Errorf("unknown permission %q", s)
		}
		if authz.IsManagement(p) {
			return nil, fmt.Errorf("management-class permission %q cannot be granted to an API key", s)
		}
		if !seen[s] {
			seen[s] = true
			out = append(out, s)
		}
	}
	if len(out) == 0 {
		return defaultBootstrapKeyScopes(), nil
	}
	return out, nil
}

func bootstrapAccountAndKey(ctx context.Context, st authstore.Backend, opts bootstrapOptions) (*bootstrapResult, error) {
	email := strings.ToLower(strings.TrimSpace(opts.Email))
	if email == "" {
		return nil, fmt.Errorf("--email must not be empty")
	}
	if opts.ExpiresIn < 0 {
		return nil, fmt.Errorf("--expires-in must be non-negative")
	}
	scopes, err := resolveBootstrapScopes(opts.Scopes)
	if err != nil {
		return nil, err
	}

	displayName := strings.TrimSpace(opts.DisplayName)
	if displayName == "" {
		displayName = "Local Admin"
	}
	entName := strings.TrimSpace(opts.EnterpriseName)
	if entName == "" {
		entName = "Local Dev"
	}
	label := strings.TrimSpace(opts.Label)
	if label == "" {
		label = "bootstrap"
	}

	acc, err := st.UpsertAccount(ctx, authstore.UpsertInput{
		Provider:       bootstrapProvider,
		ProviderUID:    email,
		Email:          email,
		EmailVerified:  true,
		DisplayName:    displayName,
		EnterpriseName: entName,
	})
	if err != nil {
		return nil, fmt.Errorf("upsert bootstrap account (did you run 'jennah migrate'?): %w", err)
	}

	raw, hash, last4, err := token.NewAPIKey()
	if err != nil {
		return nil, fmt.Errorf("generate API key: %w", err)
	}
	var expiresAt *time.Time
	if opts.ExpiresIn > 0 {
		t := time.Now().Add(opts.ExpiresIn).UTC()
		expiresAt = &t
	}

	blanket := []string{string(authz.BlanketSelector)}
	key, err := st.CreateAPIKey(ctx, authstore.CreateAPIKeyInput{
		EnterpriseID:     acc.ActiveEnterpriseID,
		CreatedByUserID:  acc.UserID,
		Label:            label,
		Last4:            last4,
		KeyHash:          hash,
		ExpiresAt:        expiresAt,
		Scopes:           scopes,
		AgentSelectors:   blanket,
		DatasetSelectors: blanket,
		SubjectSelectors: blanket,
	})
	if err != nil {
		return nil, fmt.Errorf("create bootstrap API key: %w", err)
	}

	return &bootstrapResult{
		UserID:       acc.UserID,
		EnterpriseID: acc.ActiveEnterpriseID,
		Email:        acc.Email,
		IsNewUser:    acc.IsNewUser,
		KeyID:        key.KeyID,
		Last4:        key.Last4,
		APIKey:       raw,
		ExpiresAt:    expiresAt,
		Scopes:       scopes,
	}, nil
}

func writeBootstrapResult(w io.Writer, res *bootstrapResult, raw bool) error {
	if raw {
		_, err := fmt.Fprintln(w, res.APIKey)
		return err
	}
	status := "reused existing account"
	if res.IsNewUser {
		status = "created new account and enterprise"
	}
	if _, err := fmt.Fprintf(w, "Bootstrap complete (%s).\n", status); err != nil {
		return err
	}
	if _, err := fmt.Fprintf(w, "  Email:         %s\n", res.Email); err != nil {
		return err
	}
	if _, err := fmt.Fprintf(w, "  User ID:       %s\n", res.UserID); err != nil {
		return err
	}
	if _, err := fmt.Fprintf(w, "  Enterprise ID: %s\n", res.EnterpriseID); err != nil {
		return err
	}
	if _, err := fmt.Fprintf(w, "  Key ID:        %s (ending in %s)\n", res.KeyID, res.Last4); err != nil {
		return err
	}
	if res.ExpiresAt != nil {
		if _, err := fmt.Fprintf(w, "  Expires At:    %s\n", res.ExpiresAt.Format(time.RFC3339)); err != nil {
			return err
		}
	}
	if _, err := fmt.Fprintf(w, "  API Key:       %s\n\n", res.APIKey); err != nil {
		return err
	}
	_, err := fmt.Fprintf(w, "Save this API key now; it cannot be displayed again.\n\nNext steps:\n  export JENNAH_ENDPOINT=http://127.0.0.1:8090\n  export JENNAH_API_KEY=%s\n  jnh whoami\n", res.APIKey)
	return err
}
