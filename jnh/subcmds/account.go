package subcmds

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"time"

	authpb "github.com/alphauslabs/jennah-sdk-go/jennah/auth/v1"
	"github.com/spf13/cobra"
)

func WhoamiCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "whoami",
		Short: "Show the signed-in identity",
		RunE: func(cmd *cobra.Command, args []string) error {
			creds, err := resolveCredentials()
			if err != nil {
				return errors.New("not logged in (run: jnh login)")
			}
			cl := newClient(creds.Endpoint)
			id, err := whoAmIWithRefresh(cmd.Context(), cl, creds)
			if err != nil {
				return err
			}
			active, memberships := activeAndMemberships(id)
			names, resolveErr := resolveActiveRoleName(cmd.Context(), cl, creds, active, memberships)
			if err := printRecord(whoamiView(names), id, id); err != nil {
				return err
			}
			if resolveErr != nil {
				note(unresolvedRoleNote)
			}
			// The two things the summary counts rather than lists, and where to
			// read them in full. A count is the right cell width; a nineteen-line
			// permission list is not.
			note("\nrun `jnh enterprise list` for your memberships, or `-o json` for the whole identity.")
			return nil
		},
	}
}

// whoamiView summarises the identity. It counts the memberships and permissions
// rather than listing them: the member data-plane bundle alone runs to nineteen
// permissions, which destroys any table it is inlined into, and both lists are
// carried in full by the response itself. names resolves a custom role held in
// the active enterprise; nil leaves it as its marked id.
func whoamiView(names map[string]string) view[*authpb.WhoAmIResponse] {
	return view[*authpb.WhoAmIResponse]{
		id: "userId",
		cols: []column[*authpb.WhoAmIResponse]{
			{name: "userId", header: "USER", value: func(r *authpb.WhoAmIResponse) string { return r.GetIdentity().GetUserId() }},
			{name: "email", header: "EMAIL", value: func(r *authpb.WhoAmIResponse) string { return r.GetIdentity().GetEmail() }},
			{name: "provider", header: "PROVIDER", value: func(r *authpb.WhoAmIResponse) string { return providerLabel(r.GetIdentity().GetProvider()) }},
			{name: "enterpriseId", header: "ENTERPRISE", value: func(r *authpb.WhoAmIResponse) string { return activeEnterpriseLabel(r) }},
			{name: "role", header: "ROLE", value: func(r *authpb.WhoAmIResponse) string { return activeRoleLabel(r, names) }},
			{name: "tier", header: "TIER", value: func(r *authpb.WhoAmIResponse) string { return dashIfEmpty(r.GetEntitlement().GetTier()) }},
			{name: "trial", header: "TRIAL", omitEmpty: true, value: func(r *authpb.WhoAmIResponse) string {
				return trialLabel(r.GetEntitlement(), time.Now())
			}},
			{name: "gatewayStopsAt", header: "GATEWAY STOPS", omitEmpty: true, value: func(r *authpb.WhoAmIResponse) string {
				return formatTimestamp(r.GetEntitlement().GetGatewayStopsAt())
			}},
			// The API key the caller used, if any: run with a key, whoami is how
			// the key's holder learns when it expires.
			{name: "apiKey", header: "KEY", omitEmpty: true, value: func(r *authpb.WhoAmIResponse) string {
				return apiKeyLabel(r.GetApiKey())
			}},
			{name: "apiKeyExpiresAt", header: "KEY EXPIRES", omitEmpty: true, value: func(r *authpb.WhoAmIResponse) string {
				return apiKeyExpiryLabel(r.GetApiKey())
			}},
			{name: "memberships", header: "MEMBERSHIPS", value: func(r *authpb.WhoAmIResponse) string {
				return strconv.Itoa(len(r.GetIdentity().GetMemberships()))
			}},
			{name: "permissions", header: "PERMISSIONS", value: func(r *authpb.WhoAmIResponse) string {
				return strconv.Itoa(len(r.GetPermissions()))
			}},
		},
	}
}

// apiKeyLabel names the calling key by its label, falling back to its id, or ""
// for a user login.
func apiKeyLabel(k *authpb.ApiKey) string {
	if k == nil {
		return ""
	}
	if l := k.GetLabel(); l != "" {
		return l
	}
	return k.GetKeyId()
}

// apiKeyExpiryLabel reports when the calling key expires, "never" for a key
// without an expiry, or "" for a user login.
func apiKeyExpiryLabel(k *authpb.ApiKey) string {
	if k == nil {
		return ""
	}
	if k.GetExpiresAt() == nil {
		return "never"
	}
	return formatTimestamp(k.GetExpiresAt())
}

// trialLabel reports a running trial's deadline, or "" when there is none.
// trial_active means "usable", not "on a trial": it is true for paid tiers and
// for a lapsed trial (whose effective tier is free), and trial_ends_at survives
// an upgrade. Only the trial tier with a future deadline is a running trial.
func trialLabel(e *authpb.Entitlement, now time.Time) string {
	if e.GetTier() != "trial" || !e.GetTrialActive() {
		return ""
	}
	if e.GetTrialEndsAt() == nil {
		return "no deadline"
	}
	if !now.Before(e.GetTrialEndsAt().AsTime()) {
		return ""
	}
	return "ends " + formatTimestamp(e.GetTrialEndsAt())
}

// activeEnterpriseLabel names the active enterprise, preferring the name the
// caller would recognize and falling back to the id it is actually keyed by.
func activeEnterpriseLabel(r *authpb.WhoAmIResponse) string {
	active, memberships := activeAndMemberships(r)
	for _, m := range memberships {
		if m.GetEnterpriseId() == active && m.GetEnterpriseName() != "" {
			return fmt.Sprintf("%s (%s)", m.GetEnterpriseName(), active)
		}
	}
	return active
}

// activeRoleLabel is the caller's role in the enterprise this session is scoped
// to, which is the only one any command acts in.
func activeRoleLabel(r *authpb.WhoAmIResponse, names map[string]string) string {
	active, memberships := activeAndMemberships(r)
	for _, m := range memberships {
		if m.GetEnterpriseId() == active {
			return assignedRoleLabel(m.GetRole(), m.GetCustomRoleId(), names)
		}
	}
	return ""
}

// providerLabel renders the sign-in provider, passing an unrecognized value
// through as its enum name so a newly added provider is still shown.
func providerLabel(p authpb.Provider) string {
	switch p {
	case authpb.Provider_PROVIDER_GOOGLE:
		return "google"
	case authpb.Provider_PROVIDER_GITHUB:
		return "github"
	case authpb.Provider_PROVIDER_MICROSOFT:
		return "microsoft"
	case authpb.Provider_PROVIDER_OIDC:
		return "oidc"
	case authpb.Provider_PROVIDER_RIPPLE:
		return "ripple"
	default:
		return p.String()
	}
}

// whoAmIWithRefresh calls WhoAmI and, on a 401, transparently refreshes the
// access token (persisting the new one) and retries exactly once.
func whoAmIWithRefresh(ctx context.Context, cl *apiClient, creds *Credentials) (*authpb.WhoAmIResponse, error) {
	id, status, err := cl.whoami(ctx, creds.AccessToken)
	if err != nil {
		return nil, err
	}
	if status != http.StatusUnauthorized {
		return id, nil
	}
	// An API key has no refresh token: a 401 means the key was rejected.
	if creds.viaAPIKey {
		return nil, errors.New("API key rejected (check --api-key or $JENNAH_API_KEY)")
	}
	// Access token expired/invalid: refresh once and retry.
	if creds.RefreshToken == "" {
		return nil, errors.New("session expired (run: jnh login)")
	}
	tok, err := cl.refresh(ctx, creds.RefreshToken)
	if err != nil {
		return nil, errors.New("session expired (run: jnh login)")
	}
	creds.AccessToken = tok.AccessToken
	if tok.RefreshToken != "" {
		creds.RefreshToken = tok.RefreshToken
	}
	creds.ExpiresAt = time.Now().Add(time.Duration(tok.ExpiresIn) * time.Second).Unix()
	if err := saveCredentials(creds); err != nil {
		return nil, fmt.Errorf("save refreshed credentials: %w", err)
	}
	id, status, err = cl.whoami(ctx, creds.AccessToken)
	if err != nil {
		return nil, err
	}
	if status == http.StatusUnauthorized {
		return nil, errors.New("session expired (run: jnh login)")
	}
	return id, nil
}

// withRefresh runs an authenticated call and, on a 401, refreshes the access
// token once (persisting the new one) and retries — the generic form of
// whoAmIWithRefresh used by the resource commands. do receives the current
// access token and must return the HTTP status so a 401 can be detected.
func withRefresh(ctx context.Context, cl *apiClient, creds *Credentials, do func(accessToken string) (int, error)) error {
	status, err := do(creds.AccessToken)
	if err != nil {
		return err
	}
	if status != http.StatusUnauthorized {
		return nil
	}
	// An API key has no refresh token: a 401 means the key was rejected.
	if creds.viaAPIKey {
		return errors.New("API key rejected (check --api-key or $JENNAH_API_KEY)")
	}
	// Access token expired/invalid: refresh once and retry.
	if creds.RefreshToken == "" {
		return errors.New("session expired (run: jnh login)")
	}
	tok, err := cl.refresh(ctx, creds.RefreshToken)
	if err != nil {
		return errors.New("session expired (run: jnh login)")
	}
	creds.AccessToken = tok.AccessToken
	if tok.RefreshToken != "" {
		creds.RefreshToken = tok.RefreshToken
	}
	creds.ExpiresAt = time.Now().Add(time.Duration(tok.ExpiresIn) * time.Second).Unix()
	if err := saveCredentials(creds); err != nil {
		return fmt.Errorf("save refreshed credentials: %w", err)
	}
	if status, err = do(creds.AccessToken); err != nil {
		return err
	}
	if status == http.StatusUnauthorized {
		return errors.New("session expired (run: jnh login)")
	}
	return nil
}

func LogoutCmd() *cobra.Command {
	return &cobra.Command{
		Use:         "logout",
		Short:       "Sign out and revoke the local session",
		Annotations: noStructuredOutput(),
		RunE: func(cmd *cobra.Command, args []string) error {
			creds, err := loadCredentials()
			if err != nil {
				fmt.Fprintln(stdout, "Already logged out.")
				return nil
			}
			cl := newClient(creds.Endpoint)
			// Best effort: revoke server-side, but always clear local creds.
			if err := cl.logout(cmd.Context(), creds.AccessToken, creds.RefreshToken); err != nil {
				fmt.Fprintln(stderr, "warning: server logout failed:", err)
			}
			if err := deleteCredentials(); err != nil {
				return err
			}
			fmt.Fprintln(stdout, "Logged out.")
			return nil
		},
	}
}
