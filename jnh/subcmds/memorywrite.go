package subcmds

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"
	"text/tabwriter"
	"time"

	agentpb "github.com/alphauslabs/jennah-sdk-go/jennah/agent/v1"
	"github.com/spf13/cobra"
	"google.golang.org/protobuf/types/known/structpb"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// The memory write surface: one file-driven commit plus three flag forms whose
// blast radius is a single row.
//
// The line between them is not a matter of taste. A commit's vector and graph
// writes are UPSERTS, so a mistyped id does not fail: it writes a new row that
// then competes with the one the caller meant to correct. That is why there is
// no `--chunk-id --content` convenience command here, and why a chunk write
// lives in a file where the id the caller is aiming at is written down. The
// three flag forms below are the writes where that cannot happen: an
// execution-log step is append-only and rejects a reused id, and a supersession
// resolves the row it closes and fails when it is not there.

// memoryCommitCmd writes one transactional batch across a scope's memory
// sections from a file.
//
// File-driven for the same reason `jnh datasets commit` is: the request is an
// operation tree spanning three sections, a partially-specified one is worse
// than none, and there is no flag form a caller could review before running it.
//
// --target-scope redirects the write to another scope, which is how a caller
// commits to a subject scope through an agent's route. It is a FLAG rather than a
// field of the file for the reason the route identifier is: the destination of a
// write is something the command line says, so that reading the command tells you
// where it lands. A file that carries one is refused rather than honoured.
func memoryCommitCmd(fam memoryFamily) *cobra.Command {
	var fromFile, targetScope string
	var rejectOnTruncation bool
	cmd := &cobra.Command{
		Use:               "commit <" + fam.arg + "> --from-file <file>",
		Short:             "Write memory rows across sections in one transaction, from a file",
		Long:              memoryCommitLongHelp(fam.cmdline),
		Args:              cobra.ExactArgs(1),
		ValidArgsFunction: completeFrom(fam.complete),
		RunE: func(cmd *cobra.Command, args []string) error {
			if fromFile == "" {
				return errors.New("--from-file is required: a commit spans three memory sections and has no readable flag form")
			}
			ctx := cmd.Context()
			var in agentpb.CommitMemoryRequest
			// No body rewrite: a `type` key inside a memory request is the
			// tenant's own data (a relationship type, a graph property), not a
			// column declaration the datastore surface expands.
			if err := readRequestProto(fromFile, "agent_instance_id", nil, &in); err != nil {
				return err
			}
			// The file may not name the destination. `readRequestProto` already
			// strips the route identifier, and target_scope is the body field that
			// could redirect the write past it; a request naming a destination in two
			// places has not said which one it means.
			if in.GetTargetScope() != "" {
				return refuse(ReasonConflictingFlags,
					"the request file sets target_scope: a write's destination comes from the command line, not from the file").
					withHint("drop it from the file and pass --target-scope %s", in.GetTargetScope())
			}
			in.TargetScope = targetScope
			if rejectOnTruncation {
				in.RejectOnTruncation = true
			}
			cl, creds, err := session()
			if err != nil {
				return err
			}
			var out agentpb.CommitMemoryResponse
			if err := withRefresh(ctx, cl, creds, func(tok string) (int, error) {
				return cl.commitMemory(ctx, tok, fam.path, args[0], &in, &out)
			}); err != nil {
				return err
			}
			return printReceipt(&out, func() { printMemoryCommitReceipt(&out) })
		},
	}
	cmd.Flags().StringVar(&fromFile, "from-file", "", "path to a CommitMemoryRequest as JSON or YAML")
	cmd.Flags().StringVar(&targetScope, "target-scope", "", "write to this scope instead of the one named as the route (one scope, never several)")
	cmd.Flags().BoolVar(&rejectOnTruncation, "reject-on-truncation", false, "discard the WHOLE commit if the model truncates any server-generated embedding (not just the offending chunk)")
	return cmd
}

// memoryCommitLongHelp is the commit command's help, in the spelling of the tree
// it was reached through: a command that points at a sibling must name the
// sibling a caller can actually run from where they are.
func memoryCommitLongHelp(cmdline string) string {
	return fmt.Sprintf(`Write memory rows for one memory scope, from a file carrying the
CommitMemoryRequest as JSON or YAML.

A commit spans three sections in one transaction: one execution-log step, any
number of vector chunks, and graph nodes and edges. It is all-or-nothing across
them, and it is file-driven on purpose: there is no readable flag form for an
operation tree, and a partially-specified commit is worse than none.

WHERE A COMMIT LANDS

In the scope you name as the route, or in the scope --target-scope names, and
never in more than one: a commit writes exactly one scope, whether or not two
scopes happen to share a database. The destination comes from the command line, so
a request file carrying target_scope is refused rather than followed. The receipt
names the scope that was written.

WHAT A COMMIT OVERWRITES

Vector chunks and graph nodes and edges are UPSERTS. Writing an id the workspace
already holds REPLACES that row: the previous content is gone and no history of
it survives. A chunk's metadata is replaced WHOLESALE, so a key you leave out of
the write is a key you remove.

If what you mean is that a fact CHANGED, that is a supersession, not a
re-commit: see %[1]s supersede-chunk and %[1]s supersede-edge, which close the
prior row's validity window and keep it readable as history. The platform never
infers one from the other, and neither does this command.

Execution-log steps are the exception: the log is append-only, so a reused step
id is REJECTED rather than overwritten.

The CLI cannot tell you which of your ids already exist. The memory read surface
has no lookup by id, so answering that would mean listing the whole workspace on
every commit, and a partial listing could only ever report "this one exists",
never "this one is free". --dry-run therefore prints the request it would send
and checks nothing at all with the platform.

--reject-on-truncation makes a truncated SERVER-GENERATED embedding fatal to the
WHOLE commit: no row from any section is written. It never fires for a chunk you
supplied a vector for, since the platform embedded nothing there. Without it,
the receipt reports the same fact and the rows are written, and a truncated
embedding means the stored content is complete while the stored embedding is
not, so the tail of that chunk is unreachable by semantic search.`, cmdline)
}

// memoryAddStepCmd appends one execution-log step from flags.
//
// It earns a flag form where a chunk write does not: the log is append-only, so
// a mistyped step id is rejected by the platform rather than quietly replacing
// something or creating a rival row.
func memoryAddStepCmd(fam memoryFamily) *cobra.Command {
	var stepID, thought, tool, toolInput, toolOutput string
	var targetScope string
	var metadata []string
	cmd := &cobra.Command{
		Use:   "add-step <" + fam.arg + "> --step-id <id>",
		Short: "Append one execution-log step",
		Long: fmt.Sprintf(`Append a single step to a scope's execution log.

The log is APPEND-ONLY. A step id the scope already holds is rejected by the
platform, so this command cannot replace a step you have already recorded; pick
a new id instead.

The step's timestamp is assigned by the platform at commit, not by the caller.

--metadata tags the step as it is written, and is the whole of what the step will
ever carry: the log is append-only, so there is no later write that could revise
the set. The same tags are readable back by %[1]s query --filter and printed by
%[1]s inspect.

--target-scope appends to another scope instead of the one named as the route, on
the same terms as a commit: one scope, named on the command line.

Anything beyond one step, or any vector or graph write, is a commit; see
%[1]s commit.`, fam.cmdline),
		Args:              cobra.ExactArgs(1),
		ValidArgsFunction: completeFrom(fam.complete),
		RunE: func(cmd *cobra.Command, args []string) error {
			in, err := buildAddStepRequest(stepID, thought, tool, toolInput, toolOutput, metadata)
			if err != nil {
				return err
			}
			in.TargetScope = targetScope
			ctx := cmd.Context()
			cl, creds, err := session()
			if err != nil {
				return err
			}
			var out agentpb.CommitMemoryResponse
			if err := withRefresh(ctx, cl, creds, func(tok string) (int, error) {
				return cl.commitMemory(ctx, tok, fam.path, args[0], in, &out)
			}); err != nil {
				return err
			}
			return printReceipt(&out, func() { printMemoryCommitReceipt(&out) })
		},
	}
	cmd.Flags().StringVar(&stepID, "step-id", "", "caller-chosen step id, unique within the scope")
	cmd.Flags().StringVar(&targetScope, "target-scope", "", "append to this scope instead of the one named as the route")
	cmd.Flags().StringVar(&thought, "thought", "", "the reasoning the step recorded")
	cmd.Flags().StringVar(&tool, "tool", "", "the tool the step used")
	// --tool-input and --tool-output carry the step's OWN fields, and they are
	// spelled for those fields rather than as bare `--input`/`--output`.
	//
	// `--output` was the previous spelling and could not stay: it shadowed the
	// shared `--output`/`-o`, which selects a format for every other command. The
	// shadow was not a naming quibble — `--output json` wrote the string "json"
	// into this step's tool_output and left the format alone, and `-o` did not
	// exist here at all, because a local long name displaces the shared
	// shorthand with it. Per cli-surface the old spelling is REMOVED rather than
	// aliased: `--output` now reaches the shared flag, so an old invocation fails
	// as an unknown format instead of writing a wrong row.
	//
	// `--input` is renamed alongside it although it collided with nothing. These
	// two are a pair and are the proto's own field names; renaming half of a pair
	// would leave one inconsistency behind while removing the other.
	cmd.Flags().StringVar(&toolInput, "tool-input", "", "the input the tool was given")
	cmd.Flags().StringVar(&toolOutput, "tool-output", "", "the output the tool returned")
	// Worded for an APPEND, not a replace. `supersede-chunk --metadata` says the
	// set is "the replacement's whole metadata" because a later write can replace
	// it wholesale; a step is written once and never rewritten, so there is no
	// replacement to describe and copying that wording would describe a write this
	// command cannot make.
	cmd.Flags().StringArrayVar(&metadata, "metadata", nil, "tag the step as key=value, repeatable; the log is append-only, so this is the set it keeps")
	return cmd
}

// agentMemorySupersedeChunkCmd closes one chunk's validity window and inserts
// its replacement.
func memorySupersedeChunkCmd(fam memoryFamily) *cobra.Command {
	var prior, newID, content, contentFile, validAt, invalidAt string
	var metadata []string
	cmd := &cobra.Command{
		Use:   "supersede-chunk <" + fam.arg + "> --prior <chunk-id> --new-id <chunk-id> --valid-at <instant>",
		Short: "Replace a chunk with a new one, keeping the old one readable as history",
		Long: fmt.Sprintf(`Record that a stored passage stopped holding and another took its place.

The prior chunk is NOT deleted and its content is NOT touched: only its validity
window is closed, so it stays readable as history and a time-travel read still
returns it for an instant before the boundary. The replacement is INSERTED, so
its id must differ from the prior one.

--valid-at is the boundary itself: the instant the prior passage stopped holding
and the replacement started. It is required and is never defaulted to now,
because a correction made today is rarely a correction effective today. A bare
date means the START of that day. The instant the CLI resolved is printed back.

Use this when a fact CHANGED. To fix a passage that was simply recorded wrong,
re-commit it under the same chunk id with %s commit, which replaces it outright
and keeps no history.

A precomputed embedding has no flag form here; the replacement's vector is
generated server-side from its content.`, fam.cmdline),
		Args:              cobra.ExactArgs(1),
		ValidArgsFunction: completeFrom(fam.complete),
		RunE: func(cmd *cobra.Command, args []string) error {
			in, err := buildSupersedeChunkRequest(prior, newID, content, contentFile, validAt, invalidAt, metadata, time.Now(), fam.cmdline)
			if err != nil {
				return err
			}
			ctx := cmd.Context()
			cl, creds, err := session()
			if err != nil {
				return err
			}
			var out agentpb.SupersedeChunkResponse
			if err := withRefresh(ctx, cl, creds, func(tok string) (int, error) {
				return cl.supersedeChunk(ctx, tok, fam.path, args[0], in, &out)
			}); err != nil {
				return err
			}
			chunk := in.GetNewChunk()
			return printReceipt(&out, func() {
				printSupersedeReceipt(out.GetCommitTimestamp(), prior, newID, chunk.GetValidAt(), chunk.GetInvalidAt())
				if out.GetTruncated() {
					fmt.Fprintln(stdout)
					fmt.Fprintln(stdout, "The replacement's embedding was TRUNCATED. The chunk was written and its content is")
					fmt.Fprintln(stdout, "complete, but the tail of it is unreachable by semantic search. Split the content")
					fmt.Fprintln(stdout, "and supersede again, or re-commit the replacement in smaller chunks.")
				}
			})
		},
	}
	cmd.Flags().StringVar(&prior, "prior", "", "id of the chunk being superseded")
	cmd.Flags().StringVar(&newID, "new-id", "", "id of the replacement chunk, which must not already exist")
	cmd.Flags().StringVar(&content, "content", "", "the replacement passage")
	cmd.Flags().StringVar(&contentFile, "content-file", "", "read the replacement passage from a file instead of --content")
	cmd.Flags().StringVar(&validAt, "valid-at", "", "instant the replacement started to hold, and the prior chunk stopped (required)")
	cmd.Flags().StringVar(&invalidAt, "invalid-at", "", "instant the replacement itself stopped holding, if it is already closed")
	cmd.Flags().StringArrayVar(&metadata, "metadata", nil, "attribution as key=value, repeatable; this set is the replacement's whole metadata")
	return cmd
}

// agentMemorySupersedeEdgeCmd closes one graph edge's validity window and
// inserts its replacement.
func memorySupersedeEdgeCmd(fam memoryFamily) *cobra.Command {
	var prior, newID, source, target, relationship, validAt, invalidAt, properties string
	var metadata []string
	cmd := &cobra.Command{
		Use:   "supersede-edge <" + fam.arg + "> --prior <edge-id> --new-id <edge-id> --valid-at <instant>",
		Short: "Replace a graph edge with a new one, keeping the old one readable as history",
		Long: fmt.Sprintf(`Record that a relationship stopped holding and another took its place.

The prior edge is NOT deleted: only its validity window is closed, so it stays
readable as history and a time-travel read still returns it for an instant
before the boundary. The replacement is INSERTED, so its id must differ from the
prior one, and its endpoints must be nodes the workspace already holds.

--valid-at is the boundary itself: the instant the prior relationship stopped
holding and the replacement started. It is required and is never defaulted to
now. A bare date means the START of that day. The instant the CLI resolved is
printed back.

--properties takes a JSON object, not key=value pairs, because a graph property
is typed: {"weight":0.8,"confirmed":true} stores a number and a boolean, where a
key=value form would have to guess. --metadata is the key=value one, and the two
are not interchangeable: properties are the relationship's own typed attributes,
metadata is attribution about the record and is what tag filters read.

Use this when a relationship CHANGED. To fix an edge that was simply recorded
wrong, re-commit it under the same edge id with %s commit, which replaces it
outright and keeps no history.`, fam.cmdline),
		Args:              cobra.ExactArgs(1),
		ValidArgsFunction: completeFrom(fam.complete),
		RunE: func(cmd *cobra.Command, args []string) error {
			in, err := buildSupersedeEdgeRequest(prior, newID, source, target, relationship, validAt, invalidAt, properties, metadata, time.Now(), fam.cmdline)
			if err != nil {
				return err
			}
			ctx := cmd.Context()
			cl, creds, err := session()
			if err != nil {
				return err
			}
			var out agentpb.SupersedeEdgeResponse
			if err := withRefresh(ctx, cl, creds, func(tok string) (int, error) {
				return cl.supersedeEdge(ctx, tok, fam.path, args[0], in, &out)
			}); err != nil {
				return err
			}
			edge := in.GetNewEdge()
			return printReceipt(&out, func() {
				printSupersedeReceipt(out.GetCommitTimestamp(), prior, newID, edge.GetValidAt(), edge.GetInvalidAt())
			})
		},
	}
	cmd.Flags().StringVar(&prior, "prior", "", "id of the edge being superseded")
	cmd.Flags().StringVar(&newID, "new-id", "", "id of the replacement edge, which must not already exist")
	cmd.Flags().StringVar(&source, "source", "", "source node id")
	cmd.Flags().StringVar(&target, "target", "", "target node id")
	cmd.Flags().StringVar(&relationship, "type", "", "relationship type the replacement asserts")
	cmd.Flags().StringVar(&validAt, "valid-at", "", "instant the replacement started to hold, and the prior edge stopped (required)")
	cmd.Flags().StringVar(&invalidAt, "invalid-at", "", "instant the replacement itself stopped holding, if it is already closed")
	cmd.Flags().StringVar(&properties, "properties", "", "the replacement's properties as a JSON object")
	// Word-for-word the chunk supersession's help, with the item renamed. The two
	// commands are one operation applied to two kinds, and a flag that behaved the
	// same while describing itself differently would leave a caller inferring a
	// difference that is not there.
	cmd.Flags().StringArrayVar(&metadata, "metadata", nil, "attribution as key=value, repeatable; this set is the replacement's whole metadata")
	return cmd
}

// buildAddStepRequest builds the one-step commit `add-step` sends. The other
// three sections are left absent: a commit writes only the sections it carries.
//
// The tag set comes through `parseMetadata` unchanged, which is the point: the
// two flag-form writes that can carry tags parse them the same way, so a caller
// who has learned one has learned the other. With no --metadata the field stays
// ABSENT rather than arriving as an empty map — the platform reads an empty map
// as "carry no tags", and for an append-only row the CLI has no business
// inventing the difference between "none supplied" and "explicitly none".
func buildAddStepRequest(stepID, thought, tool, toolInput, toolOutput string, metadata []string) (*agentpb.CommitMemoryRequest, error) {
	if stepID == "" {
		return nil, errors.New("--step-id is required: the id is the caller's, and the log rejects a reused one")
	}
	tags, err := parseMetadata(metadata)
	if err != nil {
		return nil, err
	}
	return &agentpb.CommitMemoryRequest{
		Log: &agentpb.ExecutionLogStep{
			StepId:         stepID,
			ThoughtProcess: thought,
			ToolUsed:       tool,
			ToolInput:      toolInput,
			ToolOutput:     toolOutput,
			Metadata:       tags,
		},
	}, nil
}

// buildSupersedeChunkRequest resolves the flags into a supersession request, or
// refuses. Every refusal here is local and precedes any credential work, so a
// caller learns the shape is wrong without a login and without a round trip.
func buildSupersedeChunkRequest(prior, newID, content, contentFile, validAt, invalidAt string, metadata []string, now time.Time, cmdline string) (*agentpb.SupersedeChunkRequest, error) {
	if err := checkSupersession("chunk", prior, newID, validAt, cmdline); err != nil {
		return nil, err
	}
	if content != "" && contentFile != "" {
		return nil, refuse(ReasonConflictingFlags, "--content and --content-file both carry the replacement's text; pass one")
	}
	if contentFile != "" {
		raw, err := os.ReadFile(contentFile)
		if err != nil {
			return nil, err
		}
		content = string(raw)
	}
	if content == "" {
		return nil, errors.New("--content (or --content-file) is required: the replacement is a passage, and an empty one would be embedded as one")
	}

	chunk := &agentpb.VectorChunk{ChunkId: newID, RawContent: content}
	var err error
	if chunk.ValidAt, err = parseBoundary("--valid-at", validAt, now); err != nil {
		return nil, err
	}
	if invalidAt != "" {
		if chunk.InvalidAt, err = parseBoundary("--invalid-at", invalidAt, now); err != nil {
			return nil, err
		}
	}
	if chunk.Metadata, err = parseMetadata(metadata); err != nil {
		return nil, err
	}
	return &agentpb.SupersedeChunkRequest{PriorChunkId: prior, NewChunk: chunk}, nil
}

// buildSupersedeEdgeRequest is buildSupersedeChunkRequest's counterpart for a
// relationship: the same boundary and identifier rules, over an edge's own
// fields.
//
// The tag set arrives as a parameter and is parsed here rather than in the
// command body, for the reason the chunk form does it: both builders are pure
// functions over their flags, so a bad key is refused where the tests reach it
// and before any credential or network work. It goes through the same
// `parseMetadata` the other two flag forms use, so a malformed pair refuses
// identically on all three rather than each growing its own spelling.
func buildSupersedeEdgeRequest(prior, newID, source, target, relationship, validAt, invalidAt, properties string, metadata []string, now time.Time, cmdline string) (*agentpb.SupersedeEdgeRequest, error) {
	if err := checkSupersession("edge", prior, newID, validAt, cmdline); err != nil {
		return nil, err
	}
	if source == "" || target == "" || relationship == "" {
		return nil, errors.New("--source, --target and --type are required: an edge is the relationship between two nodes")
	}
	edge := &agentpb.GraphEdge{
		EdgeId:           newID,
		SourceNodeId:     source,
		TargetNodeId:     target,
		RelationshipType: relationship,
	}
	var err error
	if edge.ValidAt, err = parseBoundary("--valid-at", validAt, now); err != nil {
		return nil, err
	}
	if invalidAt != "" {
		if edge.InvalidAt, err = parseBoundary("--invalid-at", invalidAt, now); err != nil {
			return nil, err
		}
	}
	if properties != "" {
		if edge.Properties, err = parseProperties(properties); err != nil {
			return nil, err
		}
	}
	// Absent with no --metadata, not an empty map. The distinction carries weight
	// on a write that REPLACES a tag set: an empty set clears, absence leaves the
	// replacement untagged. `parseMetadata` returns nil for no pairs, which is what
	// keeps the field off the wire.
	if edge.Metadata, err = parseMetadata(metadata); err != nil {
		return nil, err
	}
	return &agentpb.SupersedeEdgeRequest{PriorEdgeId: prior, NewEdge: edge}, nil
}

// checkSupersession applies the two refusals both supersessions share, before
// any credential or network work.
//
// The boundary is required rather than defaulted: it is written into two rows
// (the prior one's end and the replacement's start), and a wrong one leaves the
// superseded fact standing for a period it did not hold, which every later
// time-travel read will faithfully reproduce. Defaulting it to now would make
// that the quiet case.
func checkSupersession(kind, prior, newID, validAt, cmdline string) error {
	if prior == "" {
		return fmt.Errorf("--prior is required: name the %s being superseded", kind)
	}
	if newID == "" {
		return fmt.Errorf("--new-id is required: the replacement is a new %s, not an edit of the old one", kind)
	}
	if prior == newID {
		return refuse(ReasonConflictingFlags,
			"--prior and --new-id are both %q: the replacement is INSERTED, not upserted, so it needs an id of its own", prior).
			withHint("to replace a %s in place and keep no history, re-commit it with `%s commit`", kind, cmdline)
	}
	if validAt == "" {
		return errors.New("--valid-at is required: it is the instant the prior row stopped holding and the replacement started, and the CLI will not guess it")
	}
	return nil
}

// parseMetadata turns repeated key=value flags into the chunk's metadata map.
// The map REPLACES the stored set rather than merging into it, which the flag's
// help says, because the replacement is a new row and has no prior set to merge
// with.
func parseMetadata(pairs []string) (map[string]string, error) {
	if len(pairs) == 0 {
		return nil, nil
	}
	out := make(map[string]string, len(pairs))
	for _, kv := range pairs {
		key, value, ok := strings.Cut(kv, "=")
		if !ok {
			return nil, fmt.Errorf("--metadata %q is not key=value", kv)
		}
		key = strings.TrimSpace(key)
		if key == "" {
			return nil, fmt.Errorf("--metadata %q has an empty key", kv)
		}
		out[key] = value
	}
	return out, nil
}

// parseProperties reads a graph property bag from JSON, preserving each value's
// type. Reported locally, before any request: a shell-quoting mistake is a
// parse error the caller can fix, not a round trip.
func parseProperties(s string) (*structpb.Struct, error) {
	var generic map[string]any
	if err := json.Unmarshal([]byte(s), &generic); err != nil {
		return nil, fmt.Errorf("--properties is not a JSON object: %w", err)
	}
	out, err := structpb.NewStruct(generic)
	if err != nil {
		return nil, fmt.Errorf("--properties: %w", err)
	}
	return out, nil
}

// printMemoryCommitReceipt renders a memory commit receipt in full: the commit
// instant, the rows written per section, and every truncation.
//
// Truncations are printed even though the commit succeeded, for the reason the
// datastore receipt prints them: a truncated embedding is a retrieval-quality
// problem that no exit code conveys. The chunk ids are printed rather than a
// count, because the id is what tells a caller which passage to split.
func printMemoryCommitReceipt(resp *agentpb.CommitMemoryResponse) {
	fmt.Fprintf(stdout, "Committed at %s\n", formatTimestamp(resp.GetCommitTimestamp()))
	// The scope the platform actually wrote, reported whether or not the caller
	// named one: a commit that took the route's default should still say where it
	// landed rather than leave a caller to assume it. Absent only against a backend
	// that predates the field, where printing an empty line would claim less than
	// nothing.
	if scope := resp.GetScopeId(); scope != "" {
		fmt.Fprintf(stdout, "Wrote scope %s\n", scope)
	}
	w := tabwriter.NewWriter(stdout, 0, 2, 2, ' ', 0)
	fmt.Fprintln(w, "SECTION\tROWS")
	fmt.Fprintf(w, "log\t%d\n", resp.GetExecutionLogRows())
	fmt.Fprintf(w, "vectors\t%d\n", resp.GetVectorRows())
	fmt.Fprintf(w, "graph nodes\t%d\n", resp.GetGraphNodeRows())
	fmt.Fprintf(w, "graph edges\t%d\n", resp.GetGraphEdgeRows())
	if resp.GetEdgeSupersessions() > 0 || resp.GetChunkSupersessions() > 0 {
		fmt.Fprintf(w, "edge supersessions\t%d\n", resp.GetEdgeSupersessions())
		fmt.Fprintf(w, "chunk supersessions\t%d\n", resp.GetChunkSupersessions())
	}
	w.Flush()

	truncated := resp.GetTruncatedChunkIds()
	if len(truncated) == 0 {
		return
	}
	fmt.Fprintln(stdout)
	fmt.Fprintf(stdout, "%d embedding(s) were TRUNCATED. The chunks were written and their content is complete,\n", len(truncated))
	fmt.Fprintln(stdout, "but the tail of each is unreachable by semantic search. Split the content and re-commit.")
	for _, id := range truncated {
		fmt.Fprintf(stdout, "  %s\n", id)
	}
}

// printSupersedeReceipt renders a supersession: what closed, what replaced it,
// and the boundary AS THE CLI RESOLVED IT. The resolved instant is echoed for
// the reason a resolved expiry is echoed after minting a key: an input spelled
// one way and meant another is otherwise invisible until something downstream
// answers with it.
//
// The boundary is shown in the caller's own clock, carrying its zone, because
// that is the clock they typed it in: a bare `2026-08-01` in Tokyo is
// `2026-07-31T15:00:00Z`, and echoing only the UTC form makes a correct
// interpretation look like an off-by-one-day. The commit instant above it stays
// RFC3339, as every other receipt in the CLI renders a server timestamp.
func printSupersedeReceipt(commit *timestamppb.Timestamp, prior, replacement string, validAt, invalidAt *timestamppb.Timestamp) {
	fmt.Fprintf(stdout, "Superseded at %s\n", formatTimestamp(commit))
	w := tabwriter.NewWriter(stdout, 0, 2, 2, ' ', 0)
	fmt.Fprintf(w, "closed\t%s\n", cell(prior))
	fmt.Fprintf(w, "replacement\t%s\n", cell(replacement))
	fmt.Fprintf(w, "valid from\t%s\n", formatBoundary(validAt))
	if invalidAt != nil {
		fmt.Fprintf(w, "valid until\t%s\n", formatBoundary(invalidAt))
	}
	w.Flush()
	fmt.Fprintf(stdout, "\n%s is still readable as history; a read as of an instant before the boundary returns it.\n", prior)
}

// formatBoundary renders a validity boundary in the caller's local zone, in the
// same layout a resolved expiry is echoed in, with the UTC form alongside it so
// the receipt still carries the instant the platform stored.
func formatBoundary(ts *timestamppb.Timestamp) string {
	if ts == nil {
		return ""
	}
	return fmt.Sprintf("%s (%s)", ts.AsTime().Local().Format(expiryDisplayLayout), formatTimestamp(ts))
}
