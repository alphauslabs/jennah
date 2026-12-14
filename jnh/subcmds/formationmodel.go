package subcmds

// The terminal surface over the enterprise's own formation model
// (add-byo-formation-model): prepare, set, get and remove.
//
// Every subcommand refuses an API key before anything is sent. The server
// authorizes these by the signed-in user's live role and refuses every key first,
// so a key could never pass, and the round trip would only make the refusal
// slower.

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strconv"
	"strings"

	agentpb "github.com/alphauslabs/jennah-sdk-go/jennah/agent/v1"
	"github.com/alphauslabs/jennah/jnh/params"
	"github.com/spf13/cobra"
	"golang.org/x/term"
)

// FormationModelCmd is `jnh formation-model`.
func FormationModelCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "formation-model",
		Short: "Run memory formation on your organization's own model",
		Long: `Configure your organization's own formation model: Claude or another model
on Amazon Bedrock in your AWS account, or Claude on the Claude API with an API key
from your Anthropic organization.

With one set, every formation for your organization runs on it, in every
location, and consumes no formation units: you pay your provider for the
inference. Formation never falls back to the platform's model: if yours cannot
be reached, formation fails and names it. Remove it to go back.

Bedrock: no credentials are sent or stored. Prepare issues the values you grant
access with: the principal to trust and an external ID, plus a link that creates
the role with Jennah's CloudFormation template.

Claude API: set reads your API key from stdin, or prompts for it without echoing
it. The key is never shown again: reads show only its last four characters.

Only a root or administrator can use these commands, signed in as themselves.
API keys are refused. Preparing and setting need the Pro, Scale, Team or
Enterprise plan.`,
		Example: `  jnh formation-model prepare --provider bedrock
  jnh formation-model set --provider bedrock \
    --role-arn arn:aws:iam::123456789012:role/jennah-formation \
    --region ap-northeast-1 --model global.anthropic.claude-sonnet-5-5
  jnh formation-model set --provider anthropic \
    --model claude-sonnet-5-5 --inference-geo us < anthropic-key.txt
  jnh formation-model get
  jnh formation-model check
  jnh formation-model remove`,
	}
	cmd.AddCommand(formationModelPrepareCmd(), formationModelSetCmd(), formationModelGetCmd(),
		formationModelCheckCmd(), formationModelRemoveCmd())
	return cmd
}

// refuseFormationModelByKey refuses an API key before anything is sent.
func refuseFormationModelByKey(creds *Credentials, action string) error {
	if creds == nil || !creds.viaAPIKey {
		return nil
	}
	return refuse(ReasonManagementByKey,
		"cannot %s the formation model while authenticated with an API key: "+
			"no API key can, including one created by an administrator", action).
		withHint("sign in with `jnh login`, then retry without --api-key/$JENNAH_API_KEY")
}

// parseProvider maps --provider onto the wire enum.
func parseProvider(s string) (agentpb.FormationModelProvider, error) {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "bedrock":
		return agentpb.FormationModelProvider_FORMATION_MODEL_PROVIDER_BEDROCK, nil
	case "vertex":
		return agentpb.FormationModelProvider_FORMATION_MODEL_PROVIDER_VERTEX, nil
	case "anthropic":
		return agentpb.FormationModelProvider_FORMATION_MODEL_PROVIDER_ANTHROPIC, nil
	}
	return 0, fmt.Errorf("--provider must be bedrock or anthropic, got %q", s)
}

func providerName(p agentpb.FormationModelProvider) string {
	switch p {
	case agentpb.FormationModelProvider_FORMATION_MODEL_PROVIDER_BEDROCK:
		return "bedrock"
	case agentpb.FormationModelProvider_FORMATION_MODEL_PROVIDER_VERTEX:
		return "vertex"
	case agentpb.FormationModelProvider_FORMATION_MODEL_PROVIDER_ANTHROPIC:
		return "anthropic"
	}
	return "-"
}

func formationModelPrepareCmd() *cobra.Command {
	var provider string
	cmd := &cobra.Command{
		Use:   "prepare",
		Short: "Issue the values you grant the platform access with",
		Long: `Issue the values your organization grants the platform access with: the AWS
principal your role must trust, the external ID its trust policy must require,
the session name every call uses, and (where Jennah publishes one) a link that
creates the role with Jennah's CloudFormation template. Running it again prints
the same values; they never change.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			p, err := parseProvider(provider)
			if err != nil {
				return err
			}
			ctx := cmd.Context()
			cl, creds, err := session()
			if err != nil {
				return err
			}
			if err := refuseFormationModelByKey(creds, "prepare"); err != nil {
				return err
			}
			var out agentpb.PrepareFormationModelResponse
			if err := withRefresh(ctx, cl, creds, func(tok string) (int, error) {
				return cl.prepareFormationModel(ctx, tok, &agentpb.PrepareFormationModelRequest{Provider: p}, &out)
			}); err != nil {
				return err
			}
			return printReceipt(&out, func() {
				if b := out.GetBedrock(); b != nil {
					fmt.Fprintf(stdout, "Principal to trust:  %s\nExternal ID:         %s\nSession name:        %s\n",
						b.GetPrincipalArn(), b.GetExternalId(), b.GetSessionName())
					if b.GetLaunchStackUrl() != "" {
						fmt.Fprintf(stdout, "Launch stack:        %s\n", b.GetLaunchStackUrl())
						note("\nopen the launch link to create the role with Jennah's CloudFormation template (your external ID is filled in), then run `jnh formation-model set --provider bedrock --role-arn <the stack's RoleArn output> ...`. To create the role yourself instead, trust the principal with sts:ExternalId set to the external ID and allow it bedrock:InvokeModel on your model.")
					} else {
						note("\ncreate a role that trusts the principal with sts:ExternalId set to the external ID, allow it bedrock:InvokeModel on your model, then run `jnh formation-model set --provider bedrock ...`.")
					}
				}
				if v := out.GetVertex(); v != nil {
					fmt.Fprintf(stdout, "Service account:     %s\n", v.GetServiceAccountEmail())
					note("\ngrant it roles/aiplatform.user in the project that serves your model, then run `jnh formation-model set --provider vertex ...`.")
				}
				if p == agentpb.FormationModelProvider_FORMATION_MODEL_PROVIDER_ANTHROPIC {
					fmt.Fprintln(stdout, "Nothing to prepare for the Claude API: your API key is the grant.")
					note("\nrun `jnh formation-model set --provider anthropic --model <model>`, with the key on stdin or typed at the prompt.")
				}
			})
		},
	}
	cmd.Flags().StringVar(&provider, "provider", "", "bedrock or anthropic (required)")
	_ = cmd.MarkFlagRequired("provider")
	return cmd
}

func formationModelSetCmd() *cobra.Command {
	var provider, roleARN, region, project, location, model, thinking, inferenceGeo string
	var maxOutput int
	cmd := &cobra.Command{
		Use:   "set",
		Short: "Set your organization's formation model, after checking it",
		Long: `Set your organization's formation model, replacing any other.

Before anything is saved, the platform makes one real formation call against the
model, through the same access and settings formations use. If it fails, nothing
changes, any model already set stays set, and the error names the step that
failed: access, model or answer. The check costs your provider one model call.

  --thinking           low, medium or high; empty for the provider's default
  --max-output-tokens  the output bound of one call, reasoning included;
                       0 for the provider default (32,000), at most 65,536

The Claude API key (--provider anthropic) is never a flag, so it never lands in
your shell history. It is read from stdin when stdin is piped or redirected, and
otherwise prompted for without echoing. With a Claude API model already set, send
no key (an empty line at the prompt, or empty stdin) to keep the stored key and
change only the settings; switching from another provider always needs a key.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			p, err := parseProvider(provider)
			if err != nil {
				return err
			}
			if maxOutput < 0 || maxOutput > 65536 {
				return fmt.Errorf("--max-output-tokens must be from 0 to 65536, got %d", maxOutput)
			}
			m := &agentpb.FormationModel{Provider: p, ThinkingLevel: thinking, MaxOutputTokens: int32(maxOutput)}
			switch p {
			case agentpb.FormationModelProvider_FORMATION_MODEL_PROVIDER_BEDROCK:
				if roleARN == "" || region == "" || model == "" || project != "" || location != "" || inferenceGeo != "" {
					return refuse(ReasonConflictingFlags, "a bedrock model takes --role-arn, --region and --model (and not --project, --location or --inference-geo)")
				}
				m.Bedrock = &agentpb.BedrockFormationModel{RoleArn: roleARN, Region: region, Model: model}
			case agentpb.FormationModelProvider_FORMATION_MODEL_PROVIDER_ANTHROPIC:
				if model == "" || roleARN != "" || region != "" || project != "" || location != "" {
					return refuse(ReasonConflictingFlags, "an anthropic model takes --model and optionally --inference-geo (and not --role-arn, --region, --project or --location)")
				}
				m.Anthropic = &agentpb.AnthropicFormationModel{Model: model, InferenceGeo: inferenceGeo}
			default:
				if project == "" || location == "" || model == "" || roleARN != "" || region != "" || inferenceGeo != "" {
					return refuse(ReasonConflictingFlags, "a vertex model takes --project, --location and --model (and not --role-arn, --region or --inference-geo)")
				}
				m.Vertex = &agentpb.VertexFormationModel{Project: project, Location: location, Model: model}
			}
			ctx := cmd.Context()
			cl, creds, err := session()
			if err != nil {
				return err
			}
			if err := refuseFormationModelByKey(creds, "set"); err != nil {
				return err
			}
			if m.Anthropic != nil {
				// Read after the API-key refusal, so a refused command never asks for
				// a key it would not send.
				key, err := readAPIKey(os.Stdin, stderr)
				if err != nil {
					return err
				}
				m.Anthropic.ApiKey = key
			}
			if !params.DryRun {
				fmt.Fprintln(stderr, "Checking the model with one formation call before saving...")
			}
			var out agentpb.SetFormationModelResponse
			if err := withRefresh(ctx, cl, creds, func(tok string) (int, error) {
				return cl.setFormationModel(ctx, tok, &agentpb.SetFormationModelRequest{Model: m}, &out)
			}); err != nil {
				return err
			}
			return printReceipt(&out, func() {
				fmt.Fprintf(stdout, "Formation now runs on %s.\n", formationModelLabel(out.GetModel()))
				note("formations on it consume no formation units; `jnh formation-model remove` goes back to the platform's model.")
			})
		},
	}
	f := cmd.Flags()
	f.StringVar(&provider, "provider", "", "bedrock or anthropic (required)")
	f.StringVar(&roleARN, "role-arn", "", "bedrock: the IAM role that trusts the platform with your external ID")
	f.StringVar(&region, "region", "", "bedrock: the AWS region calls are sent to")
	f.StringVar(&project, "project", "", "vertex: the GCP project that serves the model")
	f.StringVar(&location, "location", "", "vertex: the Vertex location, e.g. us-central1 or global")
	f.StringVar(&model, "model", "", "the model id (required): a Claude model id for anthropic, or a Bedrock model or inference-profile id (listed at https://docs.aws.amazon.com/bedrock/latest/userguide/inference-profiles-support.html)")
	f.StringVar(&inferenceGeo, "inference-geo", "", "anthropic: where the Claude API runs inference, e.g. us (empty: the API's default)")
	f.StringVar(&thinking, "thinking", "", "low, medium or high (empty: the provider's default)")
	f.IntVar(&maxOutput, "max-output-tokens", 0, "output bound of one call, reasoning included (0: the provider default)")
	_ = cmd.MarkFlagRequired("provider")
	// Vertex is built but deferred (add-byo-vertex-formation-model): its flags keep
	// working against a deployment that enables it, and stay out of the help.
	_ = f.MarkHidden("project")
	_ = f.MarkHidden("location")
	return cmd
}

// readAPIKey reads a Claude API key: the first line of stdin when stdin is piped
// or redirected, and otherwise a prompt on the terminal that does not echo what
// is typed. An empty answer is an empty key, which the platform takes as "keep the
// stored key" and refuses when there is none.
//
// The key is never printed, and never part of an error.
func readAPIKey(in *os.File, prompt io.Writer) (string, error) {
	if info, err := in.Stat(); err == nil && info.Mode()&os.ModeCharDevice != 0 && term.IsTerminal(int(in.Fd())) {
		fmt.Fprint(prompt, "Claude API key (input hidden; empty to keep the stored key): ")
		b, err := term.ReadPassword(int(in.Fd()))
		fmt.Fprintln(prompt)
		if err != nil {
			return "", fmt.Errorf("read the API key: %w", err)
		}
		return strings.TrimSpace(string(b)), nil
	}
	line, err := bufio.NewReader(io.LimitReader(in, 4096)).ReadString('\n')
	if err != nil && !errors.Is(err, io.EOF) {
		return "", fmt.Errorf("read the API key from stdin: %w", err)
	}
	return strings.TrimSpace(line), nil
}

// formationModelLabel names a model the way the platform's messages and token
// usage do: provider, where it is called, and the model id.
func formationModelLabel(m *agentpb.FormationModel) string {
	if b := m.GetBedrock(); b != nil {
		return fmt.Sprintf("bedrock:%s/%s", b.GetRegion(), b.GetModel())
	}
	if a := m.GetAnthropic(); a != nil {
		if a.GetInferenceGeo() != "" {
			return fmt.Sprintf("anthropic:%s/%s", a.GetInferenceGeo(), a.GetModel())
		}
		return "anthropic:" + a.GetModel()
	}
	if v := m.GetVertex(); v != nil {
		return fmt.Sprintf("vertex:%s/%s/%s", v.GetProject(), v.GetLocation(), v.GetModel())
	}
	return "-"
}

// formationModelView is `get`: the model and the setup values issued. It holds
// identifiers only, and for a Claude API model the key's last four characters:
// the key itself is never returned.
var formationModelView = view[*agentpb.GetFormationModelResponse]{
	cols: []column[*agentpb.GetFormationModelResponse]{
		{name: "model", header: "MODEL", value: func(r *agentpb.GetFormationModelResponse) string {
			if r.GetModel() == nil {
				return "none (formation runs on the platform's model)"
			}
			return formationModelLabel(r.GetModel())
		}},
		{name: "roleArn", header: "ROLE ARN", omitEmpty: true, value: func(r *agentpb.GetFormationModelResponse) string {
			return r.GetModel().GetBedrock().GetRoleArn()
		}},
		{name: "apiKey", header: "API KEY", omitEmpty: true, value: func(r *agentpb.GetFormationModelResponse) string {
			if h := r.GetModel().GetAnthropic().GetApiKeyHint(); h != "" {
				return "key ..." + h
			}
			return ""
		}},
		{name: "thinkingLevel", header: "THINKING", omitEmpty: true, value: func(r *agentpb.GetFormationModelResponse) string {
			if r.GetModel() == nil {
				return ""
			}
			return dashIfEmpty(r.GetModel().GetThinkingLevel())
		}},
		{name: "maxOutputTokens", header: "MAX OUTPUT TOKENS", omitEmpty: true, value: func(r *agentpb.GetFormationModelResponse) string {
			if r.GetModel() == nil {
				return ""
			}
			if n := r.GetModel().GetMaxOutputTokens(); n > 0 {
				return strconv.Itoa(int(n))
			}
			return "provider default"
		}},
		{name: "updatedBy", header: "SET BY", omitEmpty: true, value: func(r *agentpb.GetFormationModelResponse) string {
			return r.GetModel().GetUpdatedBy()
		}},
		{name: "updateTime", header: "SET AT", omitEmpty: true, value: func(r *agentpb.GetFormationModelResponse) string {
			if t := r.GetModel().GetUpdateTime(); t != nil {
				return t.AsTime().UTC().Format("2006-01-02 15:04:05Z")
			}
			return ""
		}},
		{name: "bedrockPrincipal", header: "BEDROCK PRINCIPAL", omitEmpty: true, value: func(r *agentpb.GetFormationModelResponse) string {
			return r.GetBedrockSetup().GetPrincipalArn()
		}},
		{name: "bedrockExternalId", header: "BEDROCK EXTERNAL ID", omitEmpty: true, value: func(r *agentpb.GetFormationModelResponse) string {
			return r.GetBedrockSetup().GetExternalId()
		}},
		{name: "vertexServiceAccount", header: "VERTEX SERVICE ACCOUNT", omitEmpty: true, value: func(r *agentpb.GetFormationModelResponse) string {
			return r.GetVertexSetup().GetServiceAccountEmail()
		}},
	},
}

func formationModelGetCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "get",
		Short: "Show your organization's formation model and setup values",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx := cmd.Context()
			cl, creds, err := session()
			if err != nil {
				return err
			}
			if err := refuseFormationModelByKey(creds, "read"); err != nil {
				return err
			}
			out, err := fetchFormationModel(ctx, cl, creds)
			if err != nil {
				return err
			}
			return printRecord(formationModelView, out, out)
		},
	}
}

func fetchFormationModel(ctx context.Context, cl *apiClient, creds *Credentials) (*agentpb.GetFormationModelResponse, error) {
	var out agentpb.GetFormationModelResponse
	if err := withRefresh(ctx, cl, creds, func(tok string) (int, error) {
		return cl.getFormationModel(ctx, tok, &out)
	}); err != nil {
		return nil, err
	}
	return &out, nil
}

// formationModelCheckCmd checks the set model without changing it.
func formationModelCheckCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "check",
		Short: "Check that your organization's formation model works, without changing it",
		Long: `Make the same check call ` + "`set`" + ` makes, against the model as it is stored, and
save nothing. Use it to find out why formations are failing (for example, after
the role's CloudFormation stack was deleted), or to confirm access works again
after fixing it.

A failed check names the step that failed (access, model or answer) and exits
non-zero. The check call is billed by your model provider.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx := cmd.Context()
			cl, creds, err := session()
			if err != nil {
				return err
			}
			if err := refuseFormationModelByKey(creds, "check"); err != nil {
				return err
			}
			var out agentpb.CheckFormationModelResponse
			if err := withRefresh(ctx, cl, creds, func(tok string) (int, error) {
				return cl.checkFormationModel(ctx, tok, &out)
			}); err != nil {
				return err
			}
			if err := printReceipt(&out, func() {
				if out.GetOk() {
					fmt.Fprintf(stdout, "%s works.\n", formationModelLabel(out.GetModel()))
					return
				}
				fmt.Fprintf(stdout, "%s failed the check at the %s step.\n%s\n",
					formationModelLabel(out.GetModel()), out.GetStep(), out.GetMessage())
			}); err != nil {
				return err
			}
			if !out.GetOk() {
				// Non-zero exit, so a script can branch on it; the response above already
				// said what failed.
				return refuse(ReasonError, "the formation model failed its check at the %s step", out.GetStep())
			}
			return nil
		},
	}
}

func formationModelRemoveCmd() *cobra.Command {
	var yes bool
	cmd := &cobra.Command{
		Use:   "remove",
		Short: "Go back to the platform's formation model",
		Long: `Remove your organization's formation model. Formation runs on the platform's
model again from the next request, and consumes formation units again.

Removes no memory, and leaves the issued setup values in place, so setting a
model again does not need your trust policy or grant changed. A Claude API key is
destroyed: setting a Claude API model again needs a key.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx := cmd.Context()
			cl, creds, err := session()
			if err != nil {
				return err
			}
			if err := refuseFormationModelByKey(creds, "remove"); err != nil {
				return err
			}
			if !yes && !params.DryRun {
				cur, err := fetchFormationModel(ctx, cl, creds)
				if err == nil && cur.GetModel() == nil {
					return printReceipt(&agentpb.RemoveFormationModelResponse{}, func() {
						fmt.Fprintln(stdout, "Nothing to remove: formation already runs on the platform's model.")
					})
				}
				if err == nil {
					fmt.Fprintf(stderr, "About to remove %s. Formation will run on the platform's model and consume formation units.\n",
						formationModelLabel(cur.GetModel()))
				}
				if err := confirmRevoke("remove the formation model"); err != nil {
					return err
				}
			}
			var out agentpb.RemoveFormationModelResponse
			if err := withRefresh(ctx, cl, creds, func(tok string) (int, error) {
				return cl.removeFormationModel(ctx, tok, &out)
			}); err != nil {
				return err
			}
			return printReceipt(&out, func() {
				if out.GetRemoved() {
					fmt.Fprintln(stdout, "Removed. Formation runs on the platform's model.")
				} else {
					fmt.Fprintln(stdout, "Nothing to remove: formation already runs on the platform's model.")
				}
			})
		},
	}
	cmd.Flags().BoolVar(&yes, "yes", false, "assert the intent without being asked (required when stdin cannot answer)")
	return cmd
}

// The formation-model routes (/v1/formation-model).
func (c *apiClient) prepareFormationModel(ctx context.Context, accessToken string, in *agentpb.PrepareFormationModelRequest, out *agentpb.PrepareFormationModelResponse) (int, error) {
	return c.authedProto(ctx, http.MethodPost, "/v1/formation-model:prepare", accessToken, in, out)
}

func (c *apiClient) setFormationModel(ctx context.Context, accessToken string, in *agentpb.SetFormationModelRequest, out *agentpb.SetFormationModelResponse) (int, error) {
	return c.authedProto(ctx, http.MethodPut, "/v1/formation-model", accessToken, in, out)
}

func (c *apiClient) getFormationModel(ctx context.Context, accessToken string, out *agentpb.GetFormationModelResponse) (int, error) {
	return c.authedProto(ctx, http.MethodGet, "/v1/formation-model", accessToken, nil, out)
}

func (c *apiClient) checkFormationModel(ctx context.Context, accessToken string, out *agentpb.CheckFormationModelResponse) (int, error) {
	return c.authedProto(ctx, http.MethodPost, "/v1/formation-model:check", accessToken, &agentpb.CheckFormationModelRequest{}, out)
}

func (c *apiClient) removeFormationModel(ctx context.Context, accessToken string, out *agentpb.RemoveFormationModelResponse) (int, error) {
	return c.authedProto(ctx, http.MethodDelete, "/v1/formation-model", accessToken, nil, out)
}
