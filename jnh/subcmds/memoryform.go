package subcmds

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"text/tabwriter"
	"time"

	agentpb "github.com/alphauslabs/jennah-sdk-go/jennah/agent/v1"
	"github.com/spf13/cobra"
	"google.golang.org/protobuf/proto"
)

// The formation command (add-formation-cli). Formation submits conversation turns
// and the platform decides what is worth remembering, so, like a commit, it is
// file-driven: a conversation is an ordered list of turns with no readable flag
// form, and cobra loses the relative order of two repeated flags.
//
// It exists for the AGENT family only. The platform publishes formation on
// /v1/agents/{id}/memory:form and nowhere else, so a `jnh scopes memory form`
// could only ever 404.

// cliFormationKeyPrefix marks a key this command derived, so a key read back off a
// receipt or a log says which surface chose it.
const cliFormationKeyPrefix = "jnh-"

// cliFormationKey derives a formation key from the request's content and nothing
// else: the workspace, the turns, and the anchor.
//
// OVER THE WHOLE REQUEST, unlike jnh mcp's formationKey, because of how the
// platform treats a known key. It fingerprints the full request and refuses a key
// it has seen with a DIFFERENT fingerprint as reused, rather than replaying. The
// MCP key leaves out observed_at and tool traces, which its tool never sends; a
// file here can carry both, so two files differing only in their anchor would
// derive one key and the second would be refused instead of formed. Hashing what
// the fingerprint covers means an identical request replays and a different one
// forms. The price is that the same text sent through jnh mcp and through this
// command derives two keys, which nothing requires to match.
//
// No time, caller or CLI state goes in, or a rerun would stop matching the
// formation it is a rerun of.
func cliFormationKey(workspace string, in *agentpb.FormMemoryRequest) (string, error) {
	body, err := proto.MarshalOptions{Deterministic: true}.Marshal(&agentpb.FormMemoryRequest{
		Turns:      in.GetTurns(),
		ObservedAt: in.GetObservedAt(),
	})
	if err != nil {
		return "", err
	}
	h := sha256.New()
	fmt.Fprintf(h, "%d:%s", len(workspace), workspace)
	h.Write(body)
	return cliFormationKeyPrefix + hex.EncodeToString(h.Sum(nil)), nil
}

// readFormRequest reads a FormMemoryRequest from a file, or from standard input
// when path is "-", as JSON or YAML. The route's scope_id is returned separately
// so the caller can refuse a file that names a different agent, rather than
// silently ignoring it.
func readFormRequest(path string, stdin io.Reader) (*agentpb.FormMemoryRequest, string, error) {
	var raw []byte
	var err error
	name := path
	if path == "-" {
		name = "standard input"
		raw, err = io.ReadAll(stdin)
	} else {
		raw, err = os.ReadFile(path)
	}
	if err != nil {
		return nil, "", err
	}
	body, err := decodeJSONOrYAML(raw, name)
	if err != nil {
		return nil, "", err
	}
	named := ""
	for _, k := range []string{"scope_id", "scopeId"} {
		if v, ok := body[k].(string); ok && v != "" {
			named = v
		}
		delete(body, k)
	}
	var in agentpb.FormMemoryRequest
	// `role: user` resolves to TURN_ROLE_USER here; unresolved, the decoder would
	// drop it and the platform would report the turn as having no role at all.
	if err := normalizeRequest(body, in.ProtoReflect().Descriptor(), name); err != nil {
		return nil, "", err
	}
	normalized, err := json.Marshal(body)
	if err != nil {
		return nil, "", err
	}
	if err := requestUnmarshal.Unmarshal(normalized, &in); err != nil {
		return nil, "", fmt.Errorf("%s is not a valid formation request: %w", name, err)
	}
	return &in, named, nil
}

// formResendHint is the advice on a failure a rerun can recover from. The key is
// what makes it safe: a rerun replays a formation that committed, and forms one
// that did not.
func formResendHint(key string) string {
	if key == "" {
		return "running the same command again is safe to retry, but this request carried no formation key (--no-formation-key), so a formation that did commit would form again"
	}
	return fmt.Sprintf("running the same command again, with the same formation key (%s), is safe: it replays a formation that committed and forms one that did not", key)
}

func memoryFormCmd(fam memoryFamily) *cobra.Command {
	var fromFile, formationKey, observedAt string
	var noFormationKey, async bool
	var timeout time.Duration
	cmd := &cobra.Command{
		Use:               "form <" + fam.arg + "> --from-file <file|->",
		Short:             "Submit conversation turns for memory formation, from a file or standard input",
		Long:              memoryFormLongHelp(fam.cmdline),
		Args:              cobra.ExactArgs(1),
		ValidArgsFunction: completeFrom(fam.complete),
		RunE: func(cmd *cobra.Command, args []string) error {
			if async && cmd.Flags().Changed("timeout") {
				return refuse(ReasonConflictingFlags, "--timeout cannot be combined with --async: async submission returns immediately without waiting for completion").
					withHint("drop --timeout, or poll with `%s formation <agent-id> <formation-id> --wait --wait-timeout ...`", fam.cmdline)
			}
			if fromFile == "" {
				return errors.New("--from-file is required (a path, or - for standard input): a conversation is an ordered list of turns and has no flag form")
			}
			if noFormationKey && formationKey != "" {
				return refuse(ReasonConflictingFlags, "--formation-key and --no-formation-key cannot both be given").
					withHint("pass a key to send it, or --no-formation-key to send none")
			}
			agent := args[0]
			in, named, err := readFormRequest(fromFile, cmd.InOrStdin())
			if err != nil {
				return err
			}
			// The command line names the destination. A file naming another agent
			// is refused rather than ignored: it almost certainly means the file was
			// written for a different workspace.
			if named != "" && named != agent {
				return refuse(ReasonConflictingFlags,
					"the request file names scope %q but the command names agent %q: a formation's destination comes from the command line", named, agent).
					withHint("drop scopeId from the file, or run the command for %s", named)
			}
			if observedAt != "" {
				ts, err := parseBoundary("--observed-at", observedAt, time.Now())
				if err != nil {
					return err
				}
				in.ObservedAt = ts
			}
			switch {
			case noFormationKey:
				in.FormationKey = ""
			case formationKey != "":
				in.FormationKey = formationKey
			case in.GetFormationKey() == "":
				if in.FormationKey, err = cliFormationKey(agent, in); err != nil {
					return err
				}
			}
			if async {
				ctx := cmd.Context()
				cl, creds, err := session()
				if err != nil {
					return err
				}
				subIn := &agentpb.SubmitFormationRequest{
					Turns:        in.GetTurns(),
					FormationKey: in.GetFormationKey(),
					ObservedAt:   in.GetObservedAt(),
				}
				var subOut agentpb.SubmitFormationResponse
				err = withRefresh(ctx, cl, creds, func(tok string) (int, error) {
					return cl.submitFormation(ctx, tok, fam.path, agent, subIn, &subOut)
				})
				if err != nil {
					return formFailure(err, in.GetFormationKey())
				}
				if err := printRecord(formationView, subOut.GetFormation(), &subOut); err != nil {
					return err
				}
				note(fmt.Sprintf("\nPoll status with: %s formation %s %s", fam.cmdline, agent, subOut.GetFormation().GetFormationId()))
				return nil
			}
			if timeout <= 0 {
				return errors.New("--timeout must be positive")
			}
			ctx := cmd.Context()
			cl, creds, err := session()
			if err != nil {
				return err
			}
			// --timeout sizes the formation client itself, in either direction: a
			// context deadline alone could shorten the wait but never lengthen it past
			// the client's own bound.
			cl.formation = &http.Client{Timeout: timeout}
			var out agentpb.FormMemoryResponse
			err = withRefresh(ctx, cl, creds, func(tok string) (int, error) {
				return cl.formMemory(ctx, tok, fam.path, agent, in, &out)
			})
			if err != nil {
				return formFailure(err, in.GetFormationKey())
			}
			return printReceipt(&out, func() { printFormReceipt(&out, in.GetFormationKey()) })
		},
	}
	cmd.Flags().StringVar(&fromFile, "from-file", "", "path to a FormMemoryRequest as JSON or YAML, or - for standard input (required)")
	cmd.Flags().StringVar(&formationKey, "formation-key", "", "formation key to send (default: derived from the request's content, so a rerun replays)")
	cmd.Flags().BoolVar(&noFormationKey, "no-formation-key", false, "send no formation key, to form the same conversation again on purpose")
	cmd.Flags().StringVar(&observedAt, "observed-at", "", "instant the conversation took place (overrides the file's observedAt)")
	cmd.Flags().BoolVar(&async, "async", false, "submit asynchronously and return immediately without waiting for model calls")
	cmd.Flags().DurationVar(&timeout, "timeout", formationTimeout, "how long to wait for the formation before giving up")
	return cmd
}

// formationStateLabel renders a FormationState enum without its prefix.
func formationStateLabel(s agentpb.FormationState) string {
	name := strings.TrimPrefix(s.String(), "FORMATION_STATE_")
	if name == "" || name == "UNSPECIFIED" {
		return "-"
	}
	return strings.ToLower(name)
}

func formationTerminal(f *agentpb.Formation) bool {
	if f == nil {
		return false
	}
	switch f.GetState() {
	case agentpb.FormationState_FORMATION_STATE_FINISHED, agentpb.FormationState_FORMATION_STATE_FAILED:
		return true
	default:
		return false
	}
}

var formationView = view[*agentpb.Formation]{
	id: "formationId",
	cols: []column[*agentpb.Formation]{
		{name: "formationId", header: "FORMATION", value: func(f *agentpb.Formation) string { return f.GetFormationId() }},
		{name: "scopeId", header: "SCOPE", value: func(f *agentpb.Formation) string { return dashIfEmpty(f.GetScopeId()) }},
		{name: "state", header: "STATE", value: func(f *agentpb.Formation) string { return formationStateLabel(f.GetState()) }},
		{name: "acceptedAt", header: "ACCEPTED", value: func(f *agentpb.Formation) string { return formatTimestamp(f.GetAcceptedAt()) }},
		{name: "finishedAt", header: "FINISHED", omitEmpty: true, value: func(f *agentpb.Formation) string { return formatTimestamp(f.GetFinishedAt()) }},
		{name: "failureReason", header: "FAILURE REASON", omitEmpty: true, value: func(f *agentpb.Formation) string { return f.GetFailureReason() }},
		{name: "failureMessage", header: "FAILURE MESSAGE", omitEmpty: true, value: func(f *agentpb.Formation) string { return f.GetFailureMessage() }},
	},
}

func printFormation(out *agentpb.GetFormationResponse) error {
	f := out.GetFormation()
	if err := printRecord(formationView, f, out); err != nil {
		return err
	}
	if pres.format == FormatTable && !pres.projecting() && f != nil &&
		f.GetState() == agentpb.FormationState_FORMATION_STATE_FINISHED && f.GetReceipt() != nil {
		sectionBreak()
		printFormReceipt(f.GetReceipt(), "")
	}
	return nil
}

func memoryFormationCmd(fam memoryFamily) *cobra.Command {
	var wait bool
	var waitTimeout, interval time.Duration
	cmd := &cobra.Command{
		Use:   "formation <" + fam.arg + "> <formation-id>",
		Short: "Read the status of an asynchronous memory formation",
		Long: `Read a formation submitted with ` + "`" + fam.cmdline + " form --async`" + `.

Without --wait, reading a formation exits 0 for any valid state, including
failed. With --wait, the command polls until the formation finishes, fails, or
--wait-timeout elapses, and exits non-zero on failure or timeout.`,
		Args: cobra.ExactArgs(2),
		ValidArgsFunction: func(cmd *cobra.Command, args []string, toComplete string) ([]string, cobra.ShellCompDirective) {
			if len(args) == 0 {
				return completeFrom(fam.complete)(cmd, args, toComplete)
			}
			return nil, cobra.ShellCompDirectiveNoFileComp
		},
		RunE: func(cmd *cobra.Command, args []string) error {
			if wait {
				if waitTimeout <= 0 {
					return errors.New("--wait-timeout must be positive")
				}
				if interval <= 0 {
					return errors.New("--interval must be positive")
				}
			}
			agent, formationID := args[0], args[1]
			ctx := cmd.Context()
			cl, creds, err := session()
			if err != nil {
				return err
			}
			var out agentpb.GetFormationResponse
			if err := withRefresh(ctx, cl, creds, func(tok string) (int, error) {
				return cl.getFormation(ctx, tok, fam.path, agent, formationID, &out)
			}); err != nil {
				return err
			}
			if wait && !formationTerminal(out.GetFormation()) {
				waitCtx, cancel := context.WithTimeout(ctx, waitTimeout)
				defer cancel()
				ticker := time.NewTicker(interval)
				defer ticker.Stop()
				for {
					select {
					case <-waitCtx.Done():
						if errors.Is(waitCtx.Err(), context.DeadlineExceeded) {
							return refuse(ReasonTimedOut, "timed out after %s waiting for formation %q to finish", waitTimeout, formationID)
						}
						return waitCtx.Err()
					case <-ticker.C:
					}
					if err := withRefresh(waitCtx, cl, creds, func(tok string) (int, error) {
						return cl.getFormation(waitCtx, tok, fam.path, agent, formationID, &out)
					}); err != nil {
						if errors.Is(waitCtx.Err(), context.DeadlineExceeded) {
							return refuse(ReasonTimedOut, "timed out after %s waiting for formation %q to finish", waitTimeout, formationID)
						}
						return err
					}
					if formationTerminal(out.GetFormation()) {
						break
					}
				}
			}
			if err := printFormation(&out); err != nil {
				return err
			}
			if wait && out.GetFormation().GetState() == agentpb.FormationState_FORMATION_STATE_FAILED {
				f := out.GetFormation()
				reason := f.GetFailureReason()
				if reason == "" {
					reason = "unknown"
				}
				msg := f.GetFailureMessage()
				if msg == "" {
					msg = "no failure message provided"
				}
				return fmt.Errorf("formation %q failed (%s): %s", formationID, reason, msg)
			}
			return nil
		},
	}
	cmd.Flags().BoolVar(&wait, "wait", false, "poll until the formation reaches finished or failed")
	cmd.Flags().DurationVar(&waitTimeout, "wait-timeout", 10*time.Minute, "how long --wait keeps waiting")
	cmd.Flags().DurationVar(&interval, "interval", 2*time.Second, "poll interval when --wait is set")
	return cmd
}

// formFailure adds the formation-specific advice to a failure a rerun can recover
// from, leaving the platform's own words, reason and status untouched.
func formFailure(err error, key string) error {
	var ae *apiError
	if errors.As(err, &ae) {
		switch ae.status {
		case http.StatusGatewayTimeout, http.StatusConflict:
			// DEADLINE_EXCEEDED (a model call's time bound) and ABORTED (its output
			// bound, or another formation under the same key committed first).
			return ae.withHint("%s", formResendHint(key))
		}
		// RESOURCE_EXHAUSTED and INVALID_ARGUMENT already carry the platform's words
		// (the allowance and its reset, the plan's submission cap).
		return err
	}
	if errors.Is(err, context.DeadlineExceeded) || isClientTimeout(err) {
		return refuse(ReasonTimedOut,
			"gave up waiting for the formation: stopping the request cancels a formation still in progress, and one that already reached the model still counts toward your formation allowance").
			withHint("%s; raise --timeout if the formation legitimately takes longer", formResendHint(key))
	}
	return err
}

// isClientTimeout reports whether err is the HTTP client's own timeout.
func isClientTimeout(err error) bool {
	var te interface{ Timeout() bool }
	return errors.As(err, &te) && te.Timeout()
}

// printFormReceipt renders a formation receipt: whether it stored anything, what
// it wrote, what it decided about each candidate, and the key a rerun will match.
func printFormReceipt(resp *agentpb.FormMemoryResponse, key string) {
	if ts := resp.GetCommitTimestamp(); ts != nil {
		fmt.Fprintf(stdout, "Formed and committed at %s\n", formatTimestamp(ts))
	} else {
		fmt.Fprintln(stdout, "Stored nothing (this formation still counted toward your formation allowance)")
	}
	if scope := resp.GetScopeId(); scope != "" {
		fmt.Fprintf(stdout, "Scope %s\n", scope)
	}
	if units := resp.GetFormationUnits(); units > 0 {
		fmt.Fprintf(stdout, "Formation units: %d\n", units)
	}
	w := tabwriter.NewWriter(stdout, 0, 2, 2, ' ', 0)
	fmt.Fprintln(w, "SECTION\tROWS")
	fmt.Fprintf(w, "log\t%d\n", resp.GetExecutionLogRows())
	fmt.Fprintf(w, "vectors\t%d\n", resp.GetVectorRows())
	fmt.Fprintf(w, "graph nodes\t%d\n", resp.GetGraphNodeRows())
	fmt.Fprintf(w, "graph edges\t%d\n", resp.GetGraphEdgeRows())
	if n := resp.GetChunkSupersessions() + resp.GetEdgeSupersessions(); n > 0 {
		fmt.Fprintf(w, "supersessions\t%d\n", n)
	}
	w.Flush()

	if cands := resp.GetCandidates(); len(cands) > 0 {
		fmt.Fprintln(stdout)
		w = tabwriter.NewWriter(stdout, 0, 2, 2, ' ', 0)
		fmt.Fprintln(w, "DECISION\tKIND\tCANDIDATE")
		for _, c := range cands {
			fmt.Fprintf(w, "%s\t%s\t%s\n", decisionWord(c.GetDecision()), kindWord(c.GetKind()), cell(candidateText(c)))
		}
		w.Flush()
	}
	if d := resp.GetCandidatesDropped(); d > 0 {
		fmt.Fprintf(stdout, "\n%d candidate(s) were DROPPED past the cap of %d per formation; split the conversation to keep them.\n", d, resp.GetCandidateCap())
	}
	if summarized := resp.GetSummarizedStructures(); len(summarized) > 0 {
		fmt.Fprintln(stdout, "\nWARNING: structured content was summarized away and is not retrievable verbatim:")
		for _, s := range summarized {
			if desc := cell(s.GetDescription()); desc != "" {
				fmt.Fprintf(stdout, "  turn %d: %d structure(s) summarized (%s)\n", s.GetTurnIndex(), s.GetSummarizedCount(), desc)
			} else {
				fmt.Fprintf(stdout, "  turn %d: %d structure(s) summarized\n", s.GetTurnIndex(), s.GetSummarizedCount())
			}
		}
		fmt.Fprintln(stdout, "Use `memory commit` for verbatim retention.")
	}
	if redactions := resp.GetRedactions(); len(redactions) > 0 {
		fmt.Fprintln(stdout, "\nNotice: egress redaction masked content before it reached the model:")
		for _, r := range redactions {
			fmt.Fprintf(stdout, "  turn %d: %d masked replacement(s)\n", r.GetTurnIndex(), r.GetMaskedCount())
		}
	}
	if key != "" {
		fmt.Fprintf(stdout, "\nFormation key %s\n", key)
	} else {
		fmt.Fprintln(stdout, "\nNo formation key was sent")
	}
}

func decisionWord(d agentpb.MemoryDecision) string {
	return strings.ToLower(strings.TrimPrefix(d.String(), "MEMORY_DECISION_"))
}

func kindWord(k agentpb.CandidateKind) string {
	return strings.ToLower(strings.TrimPrefix(k.String(), "CANDIDATE_KIND_"))
}

func candidateText(c *agentpb.FormedCandidate) string {
	if c.GetText() != "" {
		return c.GetText()
	}
	return fmt.Sprintf("%s -[%s]-> %s", c.GetSourceEntity(), c.GetRelationshipType(), c.GetTargetEntity())
}

func memoryFormLongHelp(cmdline string) string {
	return fmt.Sprintf(`Submit conversation turns for memory formation on one agent workspace. The
platform extracts what is worth remembering, reconciles it against what the
workspace already holds, and writes the result as one commit.

The request is a FormMemoryRequest as JSON or YAML, read from --from-file, or
from standard input with --from-file -. Its turns are required; observedAt and
formationKey are optional. A scopeId in the file must match the agent you name.

FORMATION ONLY EXISTS FOR AGENTS. There is no subject-scope form of this command,
because the platform publishes formation on the agent route alone.

RERUNS ARE SAFE BY DEFAULT

Without --formation-key, the command derives a key from the request's content,
so running the same request again replays the first formation's receipt instead
of forming (and being counted) again. --formation-key sends a key of your own.
--no-formation-key sends none, which is how to form the same conversation again
on purpose (after declaring a vocabulary, say). The receipt shows the key sent.

WAITING

A formation makes model calls and can take minutes. The command waits up to
--timeout (by default, the platform's own limit). Interrupting it, or a timeout
elapsing, stops the request, and the platform cancels a formation still in
progress. A cancelled formation stores nothing, but if it reached the model it
still counts toward your allowance. Running the same command again with the same
key is safe: it replays a formation that committed and forms one that did not.

Every formation that reaches the model counts toward your plan's formation
allowance, including one that stores nothing. For a direct write that skips
extraction, see %[1]s commit.`, cmdline)
}
