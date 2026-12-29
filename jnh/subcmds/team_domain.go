package subcmds

import (
	"context"
	"fmt"
	"strings"

	authpb "github.com/alphauslabs/jennah-sdk-go/jennah/auth/v1"
	"github.com/alphauslabs/jennah/jnh/params"
	"github.com/spf13/cobra"
)

func teamDomainCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "domain",
		Short: "Manage verified email domains for team self-join",
		Long: `Register, verify, list, and remove DNS-verified email domains on your active enterprise.

All domain management commands require iam.members:manage and are refused locally
when authenticated with an API key ($JENNAH_API_KEY).`,
	}
	cmd.AddCommand(
		teamDomainAddCmd(),
		teamDomainVerifyCmd(),
		teamDomainListCmd(),
		teamDomainRemoveCmd(),
	)
	return cmd
}

func refuseDomainUserByKey(creds *Credentials, action string) error {
	if creds == nil || !creds.viaAPIKey {
		return nil
	}
	return refuse(ReasonManagementByKey,
		"cannot %s while authenticated with an API key: this operation requires a signed-in human user", action).
		withHint("sign in with `jnh login`, then retry without --api-key/$JENNAH_API_KEY")
}

func resolveDomainID(ctx context.Context, cl *apiClient, creds *Credentials, arg string) (string, string, error) {
	target := strings.TrimSpace(strings.ToLower(arg))
	target = strings.TrimSuffix(target, ".")
	if !strings.Contains(target, ".") {
		return strings.TrimSpace(arg), strings.TrimSpace(arg), nil
	}
	var list authpb.ListEnterpriseDomainsResponse
	if err := withRefresh(ctx, cl, creds, func(tok string) (int, error) {
		return cl.listEnterpriseDomains(ctx, tok, &list)
	}); err != nil {
		return "", "", err
	}
	for _, d := range list.GetDomains() {
		if strings.EqualFold(d.GetDomain(), target) {
			return d.GetDomainId(), d.GetDomain(), nil
		}
	}
	return "", "", fmt.Errorf("domain %q is not registered on this enterprise", target)
}

func teamDomainAddCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "add <domain>",
		Short: "Register a domain and print its DNS TXT verification record",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx := cmd.Context()
			cl, creds, err := session()
			if err != nil {
				return err
			}
			if err := refuseManagementByKey(creds, "add an enterprise domain"); err != nil {
				return err
			}
			in := &authpb.AddEnterpriseDomainRequest{Domain: strings.TrimSpace(args[0])}
			var out authpb.AddEnterpriseDomainResponse
			if err := withRefresh(ctx, cl, creds, func(tok string) (int, error) {
				return cl.addEnterpriseDomain(ctx, tok, in, &out)
			}); err != nil {
				return err
			}
			d := out.GetDomain()
			return printReceipt(&out, func() {
				fmt.Fprintf(stdout, "Registered domain %s (id: %s, status: %s).\n", d.GetDomain(), d.GetDomainId(), d.GetStatus())
				fmt.Fprintf(stdout, "Publish this DNS TXT record, then run `jnh team domain verify %s`:\n", d.GetDomain())
				fmt.Fprintf(stdout, "  Host:  %s\n", d.GetTxtHost())
				fmt.Fprintf(stdout, "  Value: %s\n", d.GetTxtValue())
			})
		},
	}
}

func teamDomainVerifyCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "verify <domain-id-or-domain>",
		Short: "Verify domain ownership via DNS TXT lookup",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx := cmd.Context()
			cl, creds, err := session()
			if err != nil {
				return err
			}
			if err := refuseManagementByKey(creds, "verify an enterprise domain"); err != nil {
				return err
			}
			domID, label, err := resolveDomainID(ctx, cl, creds, args[0])
			if err != nil {
				return err
			}
			var out authpb.VerifyEnterpriseDomainResponse
			if err := withRefresh(ctx, cl, creds, func(tok string) (int, error) {
				return cl.verifyEnterpriseDomain(ctx, tok, domID, &out)
			}); err != nil {
				return fmt.Errorf("%w\nCheck the TXT record at _jennah-verify.%s with `jnh team domain list` and retry after DNS propagates.", err, label)
			}
			d := out.GetDomain()
			return printReceipt(&out, func() {
				fmt.Fprintf(stdout, "Domain %s (id: %s) is %s.\n", d.GetDomain(), d.GetDomainId(), d.GetStatus())
			})
		},
	}
}

var domainListView = view[*authpb.EnterpriseDomain]{
	id: "domainId",
	cols: []column[*authpb.EnterpriseDomain]{
		{name: "domainId", header: "DOMAIN ID", value: func(d *authpb.EnterpriseDomain) string { return d.GetDomainId() }},
		{name: "domain", header: "DOMAIN", value: func(d *authpb.EnterpriseDomain) string { return d.GetDomain() }},
		{name: "status", header: "STATUS", value: func(d *authpb.EnterpriseDomain) string { return d.GetStatus() }},
		{name: "detail", header: "VERIFICATION / VERIFIED AT", value: func(d *authpb.EnterpriseDomain) string {
			if d.GetStatus() == "verified" && d.GetVerifiedAt() != nil {
				return d.GetVerifiedAt().AsTime().UTC().Format("2006-01-02T15:04:05Z")
			}
			if d.GetTxtValue() != "" {
				return d.GetTxtHost() + " = " + d.GetTxtValue()
			}
			return d.GetTxtHost()
		}},
	},
}

func teamDomainListCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "list",
		Short: "List pending and verified email domains",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			ctx := cmd.Context()
			cl, creds, err := session()
			if err != nil {
				return err
			}
			if err := refuseManagementByKey(creds, "list enterprise domains"); err != nil {
				return err
			}
			var out authpb.ListEnterpriseDomainsResponse
			if err := withRefresh(ctx, cl, creds, func(tok string) (int, error) {
				return cl.listEnterpriseDomains(ctx, tok, &out)
			}); err != nil {
				return err
			}
			return printListing(domainListView, out.GetDomains(), nil, listNotes{
				empty: "No enterprise domains configured.",
			})
		},
	}
}

func teamDomainRemoveCmd() *cobra.Command {
	var yes bool
	cmd := &cobra.Command{
		Use:   "remove <domain-id-or-domain>",
		Short: "Remove a domain from the active enterprise",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx := cmd.Context()
			cl, creds, err := session()
			if err != nil {
				return err
			}
			if err := refuseManagementByKey(creds, "remove an enterprise domain"); err != nil {
				return err
			}
			if !yes && !params.DryRun {
				if err := confirmRevoke(fmt.Sprintf("remove enterprise domain %q", args[0])); err != nil {
					if !strings.Contains(err.Error(), "--yes") {
						return fmt.Errorf("%w (pass --yes to authorize deletion non-interactively)", err)
					}
					return err
				}
			}
			domID, label, err := resolveDomainID(ctx, cl, creds, args[0])
			if err != nil {
				return err
			}
			var out authpb.RemoveEnterpriseDomainResponse
			if err := withRefresh(ctx, cl, creds, func(tok string) (int, error) {
				return cl.removeEnterpriseDomain(ctx, tok, domID, &out)
			}); err != nil {
				return err
			}
			return printReceipt(&out, func() {
				fmt.Fprintf(stdout, "Removed domain %s (id: %s). Existing members keep their memberships.\n", label, domID)
			})
		},
	}
	cmd.Flags().BoolVar(&yes, "yes", false, "assert the intent without being asked (required when stdin cannot answer)")
	return cmd
}

var joinableListView = view[*authpb.JoinableEnterprise]{
	id: "enterpriseId",
	cols: []column[*authpb.JoinableEnterprise]{
		{name: "enterpriseId", header: "ENTERPRISE ID", value: func(e *authpb.JoinableEnterprise) string { return e.GetEnterpriseId() }},
		{name: "name", header: "NAME", value: func(e *authpb.JoinableEnterprise) string { return e.GetName() }},
		{name: "domain", header: "DOMAIN", value: func(e *authpb.JoinableEnterprise) string { return e.GetDomain() }},
	},
}

func teamJoinableCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "joinable",
		Short: "List teams you can join using your verified organization domain",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			ctx := cmd.Context()
			cl, creds, err := session()
			if err != nil {
				return err
			}
			if err := refuseDomainUserByKey(creds, "list joinable enterprises"); err != nil {
				return err
			}
			var out authpb.ListJoinableEnterprisesResponse
			if err := withRefresh(ctx, cl, creds, func(tok string) (int, error) {
				return cl.listJoinableEnterprises(ctx, tok, &out)
			}); err != nil {
				return err
			}
			return printListing(joinableListView, out.GetEnterprises(), nil, listNotes{
				empty: "No joinable teams found for your verified domain.",
			})
		},
	}
}

func teamJoinCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "join <enterprise-id>",
		Short: "Join a domain-eligible enterprise as member",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx := cmd.Context()
			cl, creds, err := session()
			if err != nil {
				return err
			}
			if err := refuseDomainUserByKey(creds, "join an enterprise by domain"); err != nil {
				return err
			}
			entID := strings.TrimSpace(args[0])
			var out authpb.JoinEnterpriseByDomainResponse
			if err := withRefresh(ctx, cl, creds, func(tok string) (int, error) {
				return cl.joinEnterpriseByDomain(ctx, tok, entID, &out)
			}); err != nil {
				return err
			}
			return printReceipt(&out, func() {
				fmt.Fprintf(stdout, "Joined %s as %s.\n", out.GetEnterpriseId(), roleLabel(out.GetRole()))
				fmt.Fprintf(stdout, "\nYour active enterprise is unchanged. Run `jnh enterprise switch %s` to work there.\n",
					out.GetEnterpriseId())
			})
		},
	}
}
