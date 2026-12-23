package subcmds

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"os/signal"
	"sort"
	"strconv"
	"strings"
	"time"

	agentpb "github.com/alphauslabs/jennah-sdk-go/jennah/agent/v1"
	"github.com/spf13/cobra"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/structpb"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// memoryFamily is one spelling of the memory command tree: which route family
// its commands address, what its positional identifier is called, how it names
// itself in help that points at a sibling command, and which identifiers its
// completion offers.
//
// TWO SPELLINGS, ONE IMPLEMENTATION. Memory is held by a scope, and an agent
// workspace is a scope of kind `agent`, so `jnh scopes memory` is the general
// form and `jnh agents memory` is the agent-shaped one that shipped first and
// keeps working. Both bindings reach one handler, and which selector namespace
// authorizes a call follows the scope's KIND as the platform resolves it, never
// the route it arrived on. The families therefore differ in spelling only, which
// is why they are one constructor called twice rather than two command trees: two
// would drift, and cobra cannot reparent a single command.
type memoryFamily struct {
	path     routePath                              // the route family the calls address
	arg      string                                 // the positional's name in a Use string
	cmdline  string                                 // how this tree is spelled, for help naming a sibling
	complete func(*cobra.Command) ([]string, error) // identifiers offered for the positional
	short    string                                 // the tree's one-line help
	long     string                                 // the tree's full help
	// formable is true for the family the platform publishes formation on. Only
	// the agent route has it (there is no /v1/scopes/{id}/memory:form), so only
	// the agent family gets the form command (add-formation-cli).
	formable bool
}

// agentMemoryFamily is the agent-shaped spelling, unchanged from before scopes
// had a kind apart from the one line that names the general form.
func agentMemoryFamily() memoryFamily {
	return memoryFamily{
		path:     agentPath,
		arg:      "agent-instance-id",
		cmdline:  "jnh agents memory",
		complete: completeAgentIDs,
		formable: true,
		short:    "Read and write an agent's memory",
		long: `Query, inspect, write and correct the memory stored for a single agent
workspace.

Reading, with query and inspect, is a debugging aid: agents retrieve memory
programmatically through the SDK.

Writing comes in two shapes, and the difference is what survives. commit and
add-step write rows, and committing an id that already exists REPLACES that row
with no history. supersede-chunk and supersede-edge record that a fact CHANGED:
the prior row is closed at an instant you name and stays readable as history.
The platform never infers either one from the other.

This is the agent-shaped spelling of ` + "`jnh scopes memory`" + `, which addresses a
memory scope of either kind. Both reach the same operations; use that one for a
subject scope.`,
	}
}

// scopeMemoryFamily is the general spelling, which addresses a scope of either
// kind.
func scopeMemoryFamily() memoryFamily {
	return memoryFamily{
		path:     scopePath,
		arg:      "scope-id",
		cmdline:  "jnh scopes memory",
		complete: completeScopeIDs,
		short:    "Read and write a memory scope's memory",
		long: `Query, inspect, write and correct the memory stored for a single memory
scope, of either kind: an agent workspace or a subject scope.

Reading, with query and inspect, is a debugging aid: agents retrieve memory
programmatically through the SDK.

Writing comes in two shapes, and the difference is what survives. commit and
add-step write rows, and committing an id that already exists REPLACES that row
with no history. supersede-chunk and supersede-edge record that a fact CHANGED:
the prior row is closed at an instant you name and stays readable as history.
The platform never infers either one from the other.

Which selector namespace authorizes a call follows the scope's KIND, which the
platform resolves: agent reach funds no access to a subject scope, and neither
does the route you typed.`,
	}
}

// memoryCmd is the parent for data-plane memory commands scoped to a single
// memory scope, mapping to the MemoryService REST surface under
// /v1/{scopes|agents}/{id}/memory.
//
// It holds the read side, `query` (anchored retrieval) and `inspect` (unanchored
// listing), and the write side: `commit` (file-driven, all three sections),
// `add-step`, and the two supersessions. The read commands are debugging aids;
// the write commands exist because a person, not an agent, is who decides that a
// recorded fact was wrong (see memorywrite.go for why only some writes have a
// flag form).
func memoryCmd(fam memoryFamily) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "memory",
		Short: fam.short,
		Long:  fam.long,
	}
	cmd.AddCommand(
		memoryQueryCmd(fam),
		memoryInspectCmd(fam),
		memoryCommitCmd(fam),
		memoryAddStepCmd(fam),
		memorySupersedeChunkCmd(fam),
		memorySupersedeEdgeCmd(fam),
	)
	if fam.formable {
		cmd.AddCommand(memoryFormCmd(fam), memoryFormationCmd(fam))
	}
	return cmd
}

// memoryQueryCmd runs a read-only QueryMemory against one scope, optionally
// alongside others. It is a debugging aid (a quick way to eyeball what an agent
// remembers), not the primary retrieval path (agents query memory
// programmatically via the SDK).
//
// It exposes the three sections a human can drive from the shell without an
// embedding: a semantic section (--text, embedded server-side), an execution-log
// recency section (--log-limit), and a graph traversal (--graph-json), which is
// taken as a DOCUMENT because a traversal has no readable flag form. At least one
// must be requested. Precomputed embeddings are intentionally omitted.
//
// --scope names further scopes to recall from, which the platform evaluates in
// ONE read snapshot: what comes back is the platform's own consistent answer
// across them, not a client-side merge of several queries. Nothing about the
// bound on how many, or about which of them the caller may reach, is checked
// here; see the flag's help for why.
func memoryQueryCmd(fam memoryFamily) *cobra.Command {
	var fromFile, text, graphJSON, asOfValid, asOfTx, since, retrievalMode string
	var limit, logLimit int
	var rerank bool
	var extra, filter []string
	cmd := &cobra.Command{
		Use:               "query <" + fam.arg + ">",
		Short:             "Query a scope's memory (semantic, log recency, and/or a graph traversal)",
		Long:              memoryQueryLongHelp,
		Args:              cobra.ExactArgs(1),
		ValidArgsFunction: completeFrom(fam.complete),
		RunE: func(cmd *cobra.Command, args []string) error {
			var in *agentpb.QueryMemoryRequest
			var tb timeBounds
			var err error
			if fromFile != "" {
				for _, flag := range []string{"text", "limit", "log-limit", "graph-json", "scope", "filter", "as-of-valid", "as-of-tx", "since", "retrieval-mode", "rerank"} {
					if cmd.Flags().Changed(flag) {
						return refuse(ReasonConflictingFlags,
							"--from-file cannot be combined with --%s: supply the whole QueryMemoryRequest in the file, or use flags without --from-file", flag)
					}
				}
				in, err = readQueryMemoryRequest(fromFile, cmd.InOrStdin(), args[0])
				if err != nil {
					return err
				}
				// Checked before credentials so a refusal happens without a login or round trip.
				if pres.projecting() && in.GetLink() {
					return refuseFusedProjection()
				}
				if pres.projecting() && in.GetGraph() != nil {
					return refuseGraphProjection()
				}
			} else {
				// The document is read and refused, like every other local refusal, before
				// any credential work: a caller learns a traversal is malformed without a
				// login and without a round trip.
				// The instants are parsed before the document is read so that a typo in
				// one is reported as itself, whatever else is wrong with the command.
				tb, err = resolveTimeBounds(asOfValid, asOfTx, since, time.Now())
				if err != nil {
					return err
				}
				var graph *agentpb.GraphQuery
				if graphJSON != "" {
					g, err := readGraphDocument(graphJSON, cmd.InOrStdin())
					if err != nil {
						return err
					}
					graph = g
					// Checked here rather than at print time so that a refusal is made before
					// the request is, not after the platform has answered it.
					if pres.projecting() {
						return refuseGraphProjection()
					}
				}
				in, err = buildQueryMemoryRequestWithRetrieval(text, limit, logLimit, graph, extra, filter, tb, retrievalMode, rerank)
				if err != nil {
					return err
				}
			}
			ctx := cmd.Context()
			cl, creds, err := session()
			if err != nil {
				return err
			}
			var out agentpb.QueryMemoryResponse
			if err := withRefresh(ctx, cl, creds, func(tok string) (int, error) {
				return cl.queryMemory(ctx, tok, fam.path, args[0], in, &out)
			}); err != nil {
				return err
			}
			ret := retrievalOptions{
				mode:   in.GetSemantic().GetRetrievalMode(),
				rerank: in.GetSemantic().GetRerank(),
			}
			// One scope means one possible origin, so the provenance column is
			// dropped: a column carrying the same value on every row is noise, and
			// adding one would change every existing single-scope rendering.
			return printMemoryQueryWithRetrieval(&out, len(in.GetAdditionalScopes()) > 0, tb, ret)
		},
	}
	cmd.Flags().StringVar(&fromFile, "from-file", "", "path to a QueryMemoryRequest as JSON or YAML, or - for standard input")
	cmd.Flags().StringVar(&text, "text", "", "semantic query text (embedded server-side)")
	cmd.Flags().StringVar(&retrievalMode, "retrieval-mode", "", "semantic retrieval channels: vector or hybrid (requires --text; default: server default)")
	cmd.Flags().BoolVar(&rerank, "rerank", false, "reorder semantic candidates with the platform reranker (requires --text)")
	cmd.Flags().IntVar(&limit, "limit", 10, "max semantic matches to return")
	cmd.Flags().IntVar(&logLimit, "log-limit", 0, "if >0, also return this many recent execution-log steps")
	cmd.Flags().StringVar(&graphJSON, "graph-json", "", "also run this graph traversal: a file holding one GraphQuery as JSON, or - for standard input")
	cmd.Flags().StringArrayVar(&extra, "scope", nil, "also recall from this scope, repeatable (see the help for what the platform refuses)")
	cmd.Flags().StringArrayVar(&filter, "filter", nil, "narrow by metadata as key<op>value (ops: =, <, <=, >, >=), repeatable; applies to every requested section")
	cmd.Flags().StringVar(&asOfValid, "as-of-valid", "", "read what was valid at this instant, including items retired since; applies to the semantic and graph sections, not the log (a bare date means the END of that day)")
	cmd.Flags().StringVar(&asOfTx, "as-of-tx", "", "also read only what had been recorded by this instant; needs --as-of-valid (a bare date means the END of that day)")
	cmd.Flags().StringVar(&since, "since", "", "return only log steps at or after this instant; needs --log-limit (a bare date means the START of that day)")
	return cmd
}

// timeBounds are a query's resolved temporal flags. A nil field was not given.
type timeBounds struct {
	asOfValid *timestamppb.Timestamp // valid-time bound, semantic and graph sections
	asOfTx    *timestamppb.Timestamp // transaction-time bound, beside asOfValid
	since     *timestamppb.Timestamp // inclusive lower bound on log step timestamps
}

// asOf reports whether either as-of bound was given.
func (tb timeBounds) asOf() bool { return tb.asOfValid != nil || tb.asOfTx != nil }

// resolveTimeBounds parses the temporal flags with the CLI's one date vocabulary
// (parseInstant). A bare date names a day, and which instant of it the flag means
// is decided per flag: the END of the day for the as-of pair, since "as of the
// 1st" is read at its close and should include that day's changes, and the START
// for --since, since "since the 1st" must include the 1st. The two readings are a
// day apart, which is why the resolved as-of instant is echoed with the results.
func resolveTimeBounds(asOfValid, asOfTx, since string, now time.Time) (timeBounds, error) {
	var tb timeBounds
	var err error
	if tb.asOfValid, err = parseQueryInstant("--as-of-valid", asOfValid, now, endOfDay); err != nil {
		return timeBounds{}, err
	}
	if tb.asOfTx, err = parseQueryInstant("--as-of-tx", asOfTx, now, endOfDay); err != nil {
		return timeBounds{}, err
	}
	if tb.since, err = parseQueryInstant("--since", since, now, startOfDay); err != nil {
		return timeBounds{}, err
	}
	return tb, nil
}

// parseQueryInstant resolves one temporal query flag, or nil when it was not
// given. The refusal names the flag and every accepted spelling, and says which
// instant of a bare date this flag means.
func parseQueryInstant(flag, s string, now time.Time, bare dayResolution) (*timestamppb.Timestamp, error) {
	if s == "" {
		return nil, nil
	}
	t, ok := parseInstant(s, now, bare)
	if !ok {
		day := "START"
		if bare == endOfDay {
			day = "END"
		}
		return nil, fmt.Errorf("%s %q is not a date or instant: use 2026-08-01, \"2026-08-01 09:00\", "+
			"2026-08-01T09:00:00, or RFC3339 (2026-08-01T09:00:00Z). A bare date means the %s of that day", flag, s, day)
	}
	return timestamppb.New(t), nil
}

// retrievalOptions carries the requested semantic retrieval mode and rerank flag.
type retrievalOptions struct {
	mode   agentpb.RetrievalMode
	rerank bool
}

// parseRetrievalOptions validates --retrieval-mode and --rerank locally against
// whether a semantic query text was provided.
func parseRetrievalOptions(modeStr string, rerank bool, hasText bool) (retrievalOptions, error) {
	var mode agentpb.RetrievalMode
	switch strings.ToLower(strings.TrimSpace(modeStr)) {
	case "":
		mode = agentpb.RetrievalMode_RETRIEVAL_MODE_UNSPECIFIED
	case "vector":
		mode = agentpb.RetrievalMode_RETRIEVAL_MODE_VECTOR_ONLY
	case "hybrid":
		mode = agentpb.RetrievalMode_RETRIEVAL_MODE_HYBRID
	default:
		return retrievalOptions{}, refuse(ReasonConflictingFlags,
			"--retrieval-mode %q is not recognized: use vector or hybrid", modeStr)
	}
	if (mode != agentpb.RetrievalMode_RETRIEVAL_MODE_UNSPECIFIED || rerank) && !hasText {
		return retrievalOptions{}, refuse(ReasonConflictingFlags,
			"--retrieval-mode and --rerank apply only to a semantic query: pass --text")
	}
	return retrievalOptions{mode: mode, rerank: rerank}, nil
}

// buildQueryMemoryRequest resolves the query flags into a request, or refuses.
// Every refusal here is local and precedes any credential work, so a caller
// learns the shape is wrong without a login and without a round trip.
//
// The route scope is a path parameter and is never read from the body, so the
// request carries only the requested sections and any further scopes to recall
// from.
func buildQueryMemoryRequest(text string, limit, logLimit int, graph *agentpb.GraphQuery, extra, filter []string, tb timeBounds) (*agentpb.QueryMemoryRequest, error) {
	return buildQueryMemoryRequestWithRetrieval(text, limit, logLimit, graph, extra, filter, tb, "", false)
}

func buildQueryMemoryRequestWithRetrieval(text string, limit, logLimit int, graph *agentpb.GraphQuery, extra, filter []string, tb timeBounds, retrievalMode string, rerank bool) (*agentpb.QueryMemoryRequest, error) {
	ret, err := parseRetrievalOptions(retrievalMode, rerank, text != "")
	if err != nil {
		return nil, err
	}
	if text == "" && logLimit <= 0 && graph == nil {
		// A filter is a predicate ON a section, so a filter with no section is not
		// an empty query but an unanswerable one. It gets its own message:
		// "nothing to query" would leave a caller who passed --filter believing
		// the filter was itself the request.
		if len(filter) > 0 {
			return nil, refuse(ReasonConflictingFlags,
				"--filter narrows a section and no section was requested: pass --text and/or --log-limit")
		}
		// The same reasoning for a time bound: it bounds a section, it is not one.
		if tb.asOf() || tb.since != nil {
			return nil, refuse(ReasonConflictingFlags,
				"a time bound applies to a section and no section was requested: pass --text, --log-limit and/or --graph-json")
		}
		return nil, errors.New("nothing to query: pass --text, --log-limit and/or --graph-json")
	}
	// Each of these is refused rather than dropped, because a dropped bound does not
	// fail: the platform answers the wider question, successfully.
	//
	// --as-of-tx alone: the platform accepts it and then ignores it (transaction
	// time is only applied beside valid time), so the read would silently not be
	// the one asked for.
	if tb.asOfTx != nil && tb.asOfValid == nil {
		return nil, refuse(ReasonConflictingFlags,
			"--as-of-tx bounds transaction time only beside --as-of-valid, and the platform ignores it alone: pass --as-of-valid as well")
	}
	// The as-of pair applies to the semantic and graph sections. The log has no
	// valid time, so a query whose only section is the log has nowhere to put it,
	// and accepting it would read as if the log had been time-travelled.
	if tb.asOf() && text == "" && graph == nil {
		return nil, refuse(ReasonConflictingFlags,
			"--as-of-valid and --as-of-tx apply to the semantic and graph sections, and neither was requested: pass --text and/or --graph-json")
	}
	if tb.since != nil && logLimit <= 0 {
		return nil, refuse(ReasonConflictingFlags,
			"--since bounds the log section and no log section was requested: pass --log-limit")
	}
	// A document that carries its own bound conflicts with the flags whether or not
	// the values agree, on the terms --filter beside --graph-json is refused: the
	// flags promise to apply to every section they can, and preferring either value
	// silently would hide a disagreement. Refusing even when equal keeps the rule
	// independent of a comparison the caller cannot see.
	if graph != nil && tb.asOf() && (graph.GetAsOfValid() != nil || graph.GetAsOfTx() != nil) {
		return nil, refuse(ReasonConflictingFlags,
			"--as-of-valid and --as-of-tx cannot be combined with a --graph-json document that sets its own asOfValid or asOfTx").
			withHint("set the time bound in one place: remove it from the document, or drop the flags and set it in the document only")
	}
	// The graph section carries its own narrowing, on the element it narrows, and
	// --filter's promise is that it applies to EVERY requested section. There is no
	// one element of a traversal it could attach to (the anchor? every hop?), so
	// rather than choose one, or quietly apply it to only the other sections, the
	// combination is refused and the caller is told where graph tags go.
	if graph != nil && len(filter) > 0 {
		return nil, refuse(ReasonConflictingFlags,
			"--filter cannot be combined with --graph-json: it applies to every requested section, and a traversal has no single element to attach it to").
			withHint("narrow the traversal inside the document: start.metadata, steps[].metadata (the edge) or steps[].node.metadata")
	}
	filters, err := parseMetadataFilters(filter)
	if err != nil {
		return nil, err
	}
	// The SAME filters go to every section requested, which is the point of one
	// tag mechanism over several memory types: a caller asks once. The cost,
	// accepted: narrowing one section and not another takes two commands.
	//
	// The graph section is the exception, above: it is supplied as a document, so
	// its narrowing is in the document, and --filter beside it is refused.
	in := &agentpb.QueryMemoryRequest{AdditionalScopes: extra, Graph: graph}
	if text != "" {
		in.Semantic = &agentpb.SemanticQuery{
			QueryText:     text,
			Limit:         int32(limit),
			Filters:       filters,
			AsOfValid:     tb.asOfValid,
			AsOfTx:        tb.asOfTx,
			RetrievalMode: ret.mode,
			Rerank:        ret.rerank,
		}
	}
	// The same instant on both sections reconstructs one past belief: the passages
	// and the relationships held at that instant, consistent with one another. A
	// document with its own bound was refused above, so this never overwrites one.
	if graph != nil && tb.asOf() {
		graph.AsOfValid, graph.AsOfTx = tb.asOfValid, tb.asOfTx
	}
	if logLimit > 0 {
		in.Log = &agentpb.LogQuery{Limit: int32(logLimit), Metadata: filters, Since: tb.since}
	}
	return in, nil
}

// The operator spellings a --filter value may carry, longest spelling first so
// that `>=` is recognized at a position before `>` is. The scan is over the KEY
// side: a metadata key's charset is [A-Za-z0-9_.-], which contains none of these
// characters, so the first occurrence of one is necessarily the operator and a
// value carrying `=`, `>` or `:` needs no escaping.
var metadataFilterOperators = []string{"<=", ">=", "=", "<", ">"}

// parseMetadataFilters turns repeated `key<op>value` flags into the conjunctive
// predicate list a query section carries. Empty in, nil out: a section that was
// not filtered must carry no filter list rather than an empty one.
func parseMetadataFilters(pairs []string) ([]*agentpb.MetadataFilter, error) {
	if len(pairs) == 0 {
		return nil, nil
	}
	out := make([]*agentpb.MetadataFilter, 0, len(pairs))
	for _, raw := range pairs {
		f, err := parseMetadataFilter(raw)
		if err != nil {
			return nil, err
		}
		out = append(out, f)
	}
	return out, nil
}

// parseMetadataFilter parses one `key<op>value` predicate.
//
// The value is taken VERBATIM, not trimmed, because it is compared byte-for-byte
// against what a write stored and `parseMetadata` does not trim what it stores
// either. The key is trimmed, on the same terms `parseMetadata` trims it.
func parseMetadataFilter(raw string) (*agentpb.MetadataFilter, error) {
	if err := rejectUnspellableComparison(raw); err != nil {
		return nil, err
	}
	idx, token := -1, ""
	for i := 0; i < len(raw) && idx < 0; i++ {
		for _, cand := range metadataFilterOperators {
			if strings.HasPrefix(raw[i:], cand) {
				idx, token = i, cand
				break
			}
		}
	}
	if idx < 0 {
		return nil, fmt.Errorf("--filter %q has no operator; write it as key=value (ops: =, <, <=, >, >=)", raw)
	}
	key := strings.TrimSpace(raw[:idx])
	if key == "" {
		return nil, fmt.Errorf("--filter %q has an empty key", raw)
	}
	op, err := metadataFilterOperator(token)
	if err != nil {
		return nil, err
	}
	return &agentpb.MetadataFilter{Key: key, Value: raw[idx+len(token):], Operator: op}, nil
}

// metadataFilterOperator maps one operator spelling to the enum value it means.
//
// Written as an exhaustive switch rather than carried alongside the spelling in
// the scan table, for the reason the service layer's own mapping is written that
// way: a transposition between two operators is silent. Nothing fails, nothing
// warns, and the caller reads a plausible result set that answers a question they
// did not ask.
func metadataFilterOperator(token string) (agentpb.MetadataFilter_Operator, error) {
	switch token {
	case "=":
		return agentpb.MetadataFilter_OPERATOR_EQUALS, nil
	case "<":
		return agentpb.MetadataFilter_OPERATOR_LESS_THAN, nil
	case "<=":
		return agentpb.MetadataFilter_OPERATOR_LESS_THAN_OR_EQUAL, nil
	case ">":
		return agentpb.MetadataFilter_OPERATOR_GREATER_THAN, nil
	case ">=":
		return agentpb.MetadataFilter_OPERATOR_GREATER_THAN_OR_EQUAL, nil
	}
	// Unreachable while this switch covers metadataFilterOperators, which a test
	// pins. It is an error rather than a panic so that adding a spelling to the
	// scan table and forgetting it here refuses the filter instead of sending it
	// as OPERATOR_UNSPECIFIED, which the platform reads as equality.
	return agentpb.MetadataFilter_OPERATOR_UNSPECIFIED, fmt.Errorf("--filter operator %q has no mapping", token)
}

// rejectUnspellableComparison refuses the two comparisons whose spelling would
// otherwise be SILENTLY MIS-READ rather than rejected: `key!=value` splits at
// the `=` into the key `key!`, and `key<>value` splits at the `<` into the value
// `>value`. Both would then be sent as something the caller did not write.
//
// This is not the local pre-emption the change's design rules out. That rule is
// about not keeping a local copy of the platform's operator ALLOWLIST, which
// could refuse a comparison the platform accepts. These two are the opposite
// case: the platform has no inequality operator, so no reading of them can
// succeed, and the only question is whether the caller learns that or receives a
// result set for a different predicate.
func rejectUnspellableComparison(raw string) error {
	if strings.Contains(raw, "!=") || strings.Contains(raw, "<>") {
		return refuse(ReasonUnsupportedOperator,
			"--filter %q uses inequality, which the platform's metadata grammar does not have (ops: =, <, <=, >, >=)", raw).
			withHint("filters combine conjunctively; there is no negation and no disjunction")
	}
	return nil
}

// graphDocumentUnmarshal parses a --graph-json document STRICTLY: an unknown field
// is an error. It is deliberately NOT the shared protojsonUnmarshal, whose
// DiscardUnknown is right for a response and for a request file whose extra field
// is data the CLI cannot send. In a traversal every field is a constraint, and a
// dropped constraint does not fail: a misspelled "lable", or a hop bound newer
// than this build, would widen the traversal and the platform would answer the
// wider question successfully, with nothing in the output to say so.
var graphDocumentUnmarshal = protojson.UnmarshalOptions{}

// readGraphDocument reads the graph section of a query from a file, or from stdin
// when path is "-". The document is one GraphQuery, the message that goes under
// the request's `graph`, not a whole request: a request body would carry sections
// and scopes the command's flags already set, with no good answer to which wins.
//
// Parsing is the only check made here. Which node filter keys are allowed, the
// limit's ceiling and the bi-temporal bound rules are the platform's, and a local
// copy of them would be a second rule that refuses requests the platform permits
// the moment the two differ.
func readGraphDocument(path string, stdin io.Reader) (*agentpb.GraphQuery, error) {
	var raw []byte
	var err error
	source := path
	if path == "-" {
		source = "standard input"
		raw, err = io.ReadAll(stdin)
	} else {
		raw, err = os.ReadFile(path)
	}
	if err != nil {
		return nil, fmt.Errorf("--graph-json: %w", err)
	}
	var g agentpb.GraphQuery
	if err := graphDocumentUnmarshal.Unmarshal(raw, &g); err != nil {
		r := refuse(ReasonError, "--graph-json %s is not a GraphQuery: %v", source, err)
		// The likeliest mistake is pasting a whole QueryMemoryRequest, which the
		// strict parse reports as an unknown field "graph" and nothing more.
		var top map[string]json.RawMessage
		if json.Unmarshal(raw, &top) == nil {
			if _, wrapped := top["graph"]; wrapped {
				return nil, r.withHint(`pass the GraphQuery itself, the object under "graph", not a whole request`)
			}
		}
		if strings.Contains(err.Error(), "unknown field") {
			return nil, r.withHint("check the spelling; if it is a platform field newer than this build, update jnh")
		}
		return nil, r
	}
	return &g, nil
}

// readQueryMemoryRequest reads a QueryMemoryRequest from a file, or from stdin
// when path is "-", as JSON or YAML. It validates and strips any route scope id
// so the destination always comes from the command line, normalizes enum
// shorthands, and decodes strictly.
func readQueryMemoryRequest(path string, stdin io.Reader, targetScope string) (*agentpb.QueryMemoryRequest, error) {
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
		return nil, err
	}
	body, err := decodeJSONOrYAML(raw, name)
	if err != nil {
		return nil, err
	}
	for _, k := range []string{"scope_id", "scopeId", "agent_instance_id", "agentInstanceId"} {
		v, present := body[k]
		if !present {
			continue
		}
		if s, ok := v.(string); ok {
			if s != "" && s != targetScope {
				return nil, refuse(ReasonConflictingFlags,
					"the request file names scope %q but the command names %q: the target scope comes from the command line", s, targetScope).
					withHint("drop %s from the file, or run the command for %s", k, s)
			}
			delete(body, k)
		}
	}
	var in agentpb.QueryMemoryRequest
	if err := normalizeRequest(body, in.ProtoReflect().Descriptor(), name); err != nil {
		return nil, err
	}
	normalized, err := json.Marshal(body)
	if err != nil {
		return nil, err
	}
	if err := requestUnmarshal.Unmarshal(normalized, &in); err != nil {
		return nil, fmt.Errorf("%s is not a valid memory query request: %w", name, err)
	}
	return &in, nil
}

// refuseGraphProjection explains why --fields and -o name cannot select from a
// graph result: its columns are the traversal's bindings, defined by the caller's
// document rather than by a view this CLI publishes, so there is no field list to
// check a selection against.
func refuseGraphProjection() error {
	return refuse(ReasonConflictingFlags,
		"%s cannot select from a graph traversal: its fields are the traversal's bindings, set by the document rather than published by this command",
		projectionFlag()).withHint("read the result with -o json or -o ndjson and select from that")
}

// refuseFusedProjection explains why --fields and -o name cannot select from
// fused results: their fields are dynamic rather than a fixed view published by
// this command.
func refuseFusedProjection() error {
	return refuse(ReasonConflictingFlags,
		"%s cannot select from fused results: their fields are dynamic, set by the query rather than published by this command",
		projectionFlag()).withHint("read the result with -o json or -o ndjson and select from that")
}

const memoryQueryLongHelp = `Query one scope's memory, and optionally other scopes alongside it.

A query with no --scope reads the scope you named, and is exactly what it was
before scopes had a kind.

ADVANCED REQUESTS FROM A FILE

--from-file <file|-> reads a whole QueryMemoryRequest as JSON or YAML (or - for
standard input), parsed strictly with enum normalization. Use it for shapes
that have no flag form: link, fusion_direction, physical as_of, and precomputed
embeddings. It cannot be combined with flag-based query options, and any scope
id in the file must match the scope named on the command line.

NARROWING BY METADATA

--filter narrows a section to the rows carrying a tag, written as key<op>value:

  --filter session=s-991
  --filter day>=2026-07-01 --filter day<=2026-07-31

The operators are =, <, <=, > and >=; there is no inequality and no disjunction,
and repeated --filter flags combine conjunctively (ALL must match). The split is
on the KEY side, because a metadata key cannot contain an operator character, so
a value holding = or : needs no quoting beyond your shell's.

Ordered comparison is LEXICOGRAPHIC over the stored string, not numeric: a
metadata value carries no type. That is why a date belongs in a filterable tag as
ISO-8601, where byte order and time order agree.

A filter applies to EVERY section the command requested: one tag, asked once. To
narrow one section and not another, run two commands.

Narrowing happens in the platform, BEFORE ranking and before --log-limit
selects, so --log-limit 20 with a filter returns the 20 most recent MATCHING
steps rather than the 20 most recent steps reduced to those that match. A
filtered section returning fewer rows than you asked for means fewer matched; it
is not a truncated read. A row that does not carry the filtered key matches no
operator at all, including equality: absence excludes.

--filter does not reach a graph traversal, and is refused beside --graph-json;
see below for where a traversal's tags go.

GRAPH TRAVERSAL

--graph-json runs a structured traversal, alone or beside the other sections. A
traversal has no readable flag form, so it is a DOCUMENT: a file holding one
GraphQuery as JSON, or - to read it from standard input.

  jnh agents memory query my-agent --graph-json - <<'EOF'
  {
    "start": {"label": "Person", "filters": [{"key": "NodeId", "value": "alice"}]},
    "steps": [{"relationship_type": "WORKS_AT", "node": {"label": "Company"}}],
    "limit": 20
  }
  EOF

The document is the GraphQuery itself, the object a request carries under
"graph", not a whole request. start is the anchor node set; each step is one hop,
with an optional relationship_type, a direction (GRAPH_DIRECTION_OUTGOING, the
default, _INCOMING or _ANY), and the node it reaches. With no steps, the anchor
set itself is returned. as_of_valid (and as_of_tx beside it) reads the edges
valid at an instant rather than the current ones.

It is read STRICTLY: a field the document names and GraphQuery does not have is
refused, naming it, rather than dropped. A dropped traversal constraint does not
fail, it widens the traversal, and the wider question is answered successfully.

A traversal narrows by tag inside the document, on the element it narrows:
start.metadata and steps[].node.metadata for nodes, steps[].metadata for the edge
a hop takes, each a list of {"key", "value", "operator"} filters. That is why
--filter is refused beside it: --filter applies to every requested section, and a
traversal has no one element to attach it to.

--limit bounds the semantic section only; the traversal's limit is the
document's "limit", which the platform defaults and clamps.

Everything past parsing is the platform's to check (which node filter keys are
allowed, the limit's ceiling, as_of_tx needing as_of_valid), and a refusal of it
is the platform's.

Each row is one matched path, one column per binding, in path order: the anchor
N0, then each hop's edge E0 and the node N1 it reaches, and so on. A binding's
fields are the traversal's, not a fixed set, so --fields and -o name are refused
on a graph result; select from -o json or -o ndjson instead.

READING THE PAST

--as-of-valid reads what was valid at an instant, including passages and edges
retired since, on the semantic and graph sections together, so both describe one
past moment. --as-of-tx adds "as recorded by" that instant. --since bounds the
log section from an instant on, inclusive:

  --text "where is the office" --as-of-valid 2026-03-01
  --log-limit 50 --since "2026-10-01 09:00"

A bare date means the END of that day for --as-of-valid and --as-of-tx, so the
day's own changes are included, and the START of that day for --since. The table
names the exact instant it read at, and shows each match's VALID FROM and VALID
TO; a match with a VALID TO has been retired since that instant.

These are refused rather than dropped, because a dropped bound widens the read and
the platform answers the wider question successfully: --as-of-tx without
--as-of-valid (the platform would ignore it), the as-of flags without --text or
--graph-json (the log has no valid time), --since without --log-limit, and the
as-of flags beside a --graph-json document that sets its own asOfValid or asOfTx,
even to the same value; set the bound in one place.

RECALLING ACROSS SCOPES

--scope names another scope to recall from, repeatably, which is how an agent
reads what a subject scope holds about the person it is serving. Every section is
evaluated across all of them at ONE read timestamp, so no scope's result reflects
a write another scope's result cannot see, and semantic matches are ranked
globally across the union rather than per scope. Each returned row names the scope
it came from.

The platform refuses a multi-scope query on four grounds, and this command does
not second-guess any of them:

  too many scopes    there is a per-tenant ceiling; the request is refused
                     naming the limit, never truncated to fit
  unknown scope      reported as not found, naming it
  out of reach       your selectors do not reach it, in the namespace its kind
                     selects; the whole query is refused rather than answered
                     from the scopes you can reach
  different regions  a scope is pinned to one region and two databases cannot
                     share a read snapshot, so the query is refused naming the
                     scope and both regions

The ceiling is not checked locally on purpose: it varies by tenant, so a constant
here would refuse requests the platform permits as soon as the two differ.

Two shapes are refused above one scope, and work with a single one:

  metadata filtering (--filter), on ANY section, semantic or log
  embedding the query text server-side (--text), which needs a precomputed
  vector instead, available through the SDK rather than this command

So --text and --scope together are refused by the platform today, and so are
--filter and --scope. --log-limit spans scopes now.

Those refusals are the platform's, and this command does not pre-empt them: a
local copy of a rule it does not own is a second rule, refusing requests the
platform permits the moment the two differ.`

// memoryInspectCmd lists a scope's stored memory rows WITHOUT a query
// anchor (InspectMemory), the "dump what's in there" counterpart to `query`.
// It never returns embedding vectors (they are large and not human-readable).
//
// With no section flag it inspects all three sections; --chunks/--graph/--log
// narrow it. --tail follows the store: it polls on --interval and prints only
// rows it has not seen, until interrupted (Ctrl-C). The execution log is
// followed exactly (each poll advances an incremental `since` lower bound);
// vector chunks and graph nodes/edges are read newest-touched first and
// de-duplicated by (id, updated-at), so a re-commit that reuses an existing
// chunk_id/node_id/edge_id re-surfaces with its new timestamp.
func memoryInspectCmd(fam memoryFamily) *cobra.Command {
	var chunks, graph, logSec, tail, all bool
	var limit int
	var interval time.Duration
	var filter []string
	cmd := &cobra.Command{
		Use:               "inspect <" + fam.arg + ">",
		Short:             "List a scope's stored memory rows (debug); --all lists everything, --tail follows live",
		Long:              memoryInspectLongHelp,
		Args:              cobra.ExactArgs(1),
		ValidArgsFunction: completeFrom(fam.complete),
		RunE: func(cmd *cobra.Command, args []string) error {
			if len(filter) > 0 {
				return refuse(ReasonConflictingFlags,
					"inspect enumerates what a scope holds and takes no predicate: the platform accepts no filter here").
					withHint("narrow with `%s query --filter %s`, which does; inspect prints an item's tags either way", fam.cmdline, filter[0])
			}
			if all && tail {
				return refuse(ReasonConflictingFlags, "--all and --tail are mutually exclusive: one walks the store to its end, the other follows it forward")
			}
			// No explicit section: inspect everything (the natural "dump it all").
			if !chunks && !graph && !logSec {
				chunks, graph, logSec = true, true, true
			}
			ctx := cmd.Context()
			cl, creds, err := session()
			if err != nil {
				return err
			}
			if tail {
				// A follow has no end, and a json document does. Refusing beats
				// emitting an array that is never closed, or quietly serving a
				// different format than the one asked for.
				if pres.format == FormatJSON {
					return refuse(ReasonConflictingFlags,
						"--tail produces a stream, not a document, so -o json cannot be honoured").
						withHint("use -o ndjson, which is one record per line")
				}
				return tailInspect(ctx, cl, creds, fam.path, args[0], chunks, graph, logSec, limit, interval)
			}
			if all {
				// A walk pays one round trip per page, so without an explicit
				// --limit it asks for the largest page the wire allows and lets the
				// platform bound each section to its own maximum. No section's
				// maximum is copied here: a local copy would undersize the sections
				// whose maximum is higher, and go stale when the platform changes.
				walkLimit := limit
				if !cmd.Flags().Changed("limit") {
					walkLimit = math.MaxInt32
				}
				out, err := walkInspect(ctx, cl, creds, fam.path, args[0], chunks, graph, logSec, walkLimit)
				if err != nil {
					return err
				}
				return printInspect(out)
			}
			var out agentpb.InspectMemoryResponse
			in := inspectRequest(inspectSpec{chunks: chunks, graph: graph, logSec: logSec, limit: limit})
			if err := withRefresh(ctx, cl, creds, func(tok string) (int, error) {
				return cl.inspectMemory(ctx, tok, fam.path, args[0], in, &out)
			}); err != nil {
				return err
			}
			return printInspect(&out)
		},
	}
	cmd.Flags().BoolVar(&chunks, "chunks", false, "include stored vector chunks (content only; no embeddings)")
	cmd.Flags().BoolVar(&graph, "graph", false, "include stored graph nodes and edges")
	cmd.Flags().BoolVar(&logSec, "log", false, "include recent execution-log steps")
	cmd.Flags().IntVar(&limit, "limit", 50, "max rows per section (per poll with --tail; per page with --all, where unset means the largest page the platform allows)")
	cmd.Flags().BoolVar(&all, "all", false, "page every requested section to its end and print one complete listing")
	cmd.Flags().BoolVar(&tail, "tail", false, "follow: poll continuously, printing new rows until interrupted (Ctrl-C)")
	cmd.Flags().DurationVar(&interval, "interval", 2*time.Second, "poll interval when --tail is set")
	// --filter exists here ONLY to be refused, and is hidden so the help does not
	// advertise a flag that never works. InspectMemory takes no predicate of any
	// kind: it enumerates. A caller who has just learned --filter on `query` will
	// reach for it here anyway, and "unknown flag" would leave them guessing
	// whether the CLI or the platform lacks it. The refusal says which, and where
	// the predicate does belong.
	cmd.Flags().StringArrayVar(&filter, "filter", nil, "not available on inspect; narrow with `query --filter`")
	_ = cmd.Flags().MarkHidden("filter")
	return cmd
}

const memoryInspectLongHelp = `List a scope's stored memory rows without a query anchor, for debugging.

Embedding vectors are never returned (they are large and not human-readable);
the vector section shows chunk ids and their raw content only.

With no section flag, all three sections are listed. Narrow with --chunks,
--graph and/or --log.

An item's metadata tags are printed with it, in a TAGS column that appears only
when something in that listing carries one. Graph node and edge tags are visible
here and nowhere else: a graph filter needs a traversal, and this CLI has no way
to express one.

Inspect ENUMERATES, and takes no predicate: there is no --filter here, and the
platform accepts none on this call. To narrow by tag, use query --filter, which
does.

Without --all a single page is returned: the newest --limit rows per section,
plus a continuation token per listing (nextChunkToken, nextNodeToken,
nextEdgeToken, nextLogToken). A token that comes back empty means that listing
is exhausted, so an absent token is proof you are seeing everything stored and
not a silently truncated view.

--all walks each requested listing to its end and prints one merged listing with
no tokens. Every page after the first is pinned to the first page's read
timestamp, so a concurrent write cannot shift rows between pages; a walk that
outlives the backend's version-retention window (about an hour) fails rather
than returning a mixed-snapshot listing. Without --limit, each page is the
largest the platform allows for its section, so the walk makes as few requests
as it can; pass --limit for smaller pages. This is the flag to use for a
complete read-out of one workspace, e.g. answering "show me everything held
about this subject".

--tail follows the store: it re-reads on --interval and prints only rows it has
not printed before, until you interrupt it (Ctrl-C). The execution log is
followed exactly: each poll after the first pages the log to exhaustion, so a
burst of more than --limit steps between polls is still printed in full. Vector
chunks and graph nodes/edges are read newest-touched first and de-duplicated by
(id, updated-at), so a re-write of a row you have already seen re-surfaces with
its new timestamp; for those two, only rows touched beyond the newest --limit
per poll are missed.`

// inspectSpec describes one InspectMemory request: which sections to list, the
// per-section row limit, the log's optional `since` bound, each listing's
// continuation token, and an optional pinned read timestamp.
//
// nodeLimit/edgeLimit override limit for the graph's two listings. They exist
// because nodes and edges are separately pageable but share one section: when a
// walk still owes edges and has already exhausted nodes, the node listing cannot
// be skipped, so it is asked for a single row and that row is discarded. Sending
// no node token instead would silently restart nodes at their first page.
type inspectSpec struct {
	chunks, graph, logSec bool
	limit                 int
	nodeLimit, edgeLimit  int                    // 0 means "use limit"
	since                 *timestamppb.Timestamp // log-only recency bound
	chunkToken            string
	nodeToken             string
	edgeToken             string
	logToken              string
	asOf                  *timestamppb.Timestamp // pin every section to this read timestamp
}

// inspectRequest builds the InspectMemory request from a spec. Section presence
// (not a query anchor) is what selects a section. A token is sent only when
// non-empty: an absent token starts a listing at its first page, and the backend
// rejects a token it cannot interpret rather than quietly restarting.
func inspectRequest(s inspectSpec) *agentpb.InspectMemoryRequest {
	in := &agentpb.InspectMemoryRequest{}
	if s.chunks {
		in.Vectors = &agentpb.InspectVectors{Limit: int32(s.limit), PageToken: s.chunkToken}
	}
	if s.graph {
		nodeLimit, edgeLimit := s.nodeLimit, s.edgeLimit
		if nodeLimit == 0 {
			nodeLimit = s.limit
		}
		if edgeLimit == 0 {
			edgeLimit = s.limit
		}
		in.Graph = &agentpb.InspectGraph{
			NodeLimit:     int32(nodeLimit),
			EdgeLimit:     int32(edgeLimit),
			NodePageToken: s.nodeToken,
			EdgePageToken: s.edgeToken,
		}
	}
	if s.logSec {
		in.Log = &agentpb.InspectLog{Limit: int32(s.limit), Since: s.since, PageToken: s.logToken}
	}
	in.AsOf = s.asOf
	return in
}

// walkInspect lists every requested section to EXHAUSTION and returns one merged
// response, so the caller sees everything stored rather than the newest page.
//
// Each listing is walked with its own continuation token and stops when that
// token comes back empty; the walk ends when all of them have. Every page after
// the first is pinned to the first page's read timestamp, because these listings
// are written while an operator reads them and an unpinned walk would let a
// concurrent commit shift rows across page boundaries. The merged result carries
// no continuation tokens: there is nothing left to continue.
func walkInspect(ctx context.Context, cl *apiClient, creds *Credentials, rp routePath, id string, chunks, graph, logSec bool, limit int) (*agentpb.InspectMemoryResponse, error) {
	// Which listings are still walking. The graph's nodes and edges advance
	// independently (a workspace usually holds far more edges than nodes), so they
	// are tracked apart from the section that carries them.
	walkChunks, walkNodes, walkEdges, walkSteps := chunks, graph, graph, logSec
	spec := inspectSpec{chunks: chunks, graph: graph, logSec: logSec, limit: limit}

	var acc *agentpb.InspectMemoryResponse
	for {
		var page agentpb.InspectMemoryResponse
		in := inspectRequest(spec)
		if err := withRefresh(ctx, cl, creds, func(tok string) (int, error) {
			return cl.inspectMemory(ctx, tok, rp, id, in, &page)
		}); err != nil {
			return nil, err
		}
		if acc == nil {
			// The first page establishes the shape of the result (and its
			// readTimestamp, which the merged listing is entirely read at); later
			// pages only contribute rows.
			acc = &page
			spec.asOf = page.GetReadTimestamp()
		} else {
			if walkChunks && page.GetVectors() != nil {
				if acc.Vectors == nil {
					acc.Vectors = &agentpb.VectorInspectResult{}
				}
				acc.Vectors.Chunks = append(acc.Vectors.Chunks, page.GetVectors().GetChunks()...)
			}
			if page.GetGraph() != nil {
				if acc.Graph == nil {
					acc.Graph = &agentpb.GraphInspectResult{}
				}
				if walkNodes {
					acc.Graph.Nodes = append(acc.Graph.Nodes, page.GetGraph().GetNodes()...)
				}
				if walkEdges {
					acc.Graph.Edges = append(acc.Graph.Edges, page.GetGraph().GetEdges()...)
				}
			}
			if walkSteps && page.GetLog() != nil {
				if acc.Log == nil {
					acc.Log = &agentpb.LogResult{}
				}
				acc.Log.Steps = append(acc.Log.Steps, page.GetLog().GetSteps()...)
			}
		}

		spec.chunkToken = page.GetNextChunkToken()
		spec.nodeToken = page.GetNextNodeToken()
		spec.edgeToken = page.GetNextEdgeToken()
		spec.logToken = page.GetNextLogToken()
		walkChunks = walkChunks && spec.chunkToken != ""
		walkNodes = walkNodes && spec.nodeToken != ""
		walkEdges = walkEdges && spec.edgeToken != ""
		walkSteps = walkSteps && spec.logToken != ""
		if !walkChunks && !walkNodes && !walkEdges && !walkSteps {
			break
		}

		// Ask only for what is still owed. A finished listing inside a still-walking
		// graph section is held to one discarded row (see inspectSpec).
		spec.chunks, spec.logSec = walkChunks, walkSteps
		spec.graph = walkNodes || walkEdges
		spec.nodeLimit, spec.edgeLimit = limit, limit
		if !walkNodes {
			spec.nodeLimit = 1
		}
		if !walkEdges {
			spec.edgeLimit = 1
		}
	}

	acc.NextChunkToken, acc.NextNodeToken, acc.NextEdgeToken, acc.NextLogToken = "", "", "", ""
	return acc, nil
}

// tailInspect polls InspectMemory and prints rows as they first appear, until
// the context is cancelled (Ctrl-C). It needs no streaming RPC: each poll is a
// fresh snapshot read. The log is followed incrementally via `since = <prior
// read timestamp>`; the other sections are followed by id de-duplication (see
// the command help for the upsert caveat).
func tailInspect(ctx context.Context, cl *apiClient, creds *Credentials, rp routePath, id string, chunks, graph, logSec bool, limit int, interval time.Duration) error {
	ctx, stop := signal.NotifyContext(ctx, os.Interrupt)
	defer stop()

	seen := map[string]bool{}
	var since *timestamppb.Timestamp // advances to each poll's read timestamp for the log section

	for {
		var resp agentpb.InspectMemoryResponse
		in := inspectRequest(inspectSpec{chunks: chunks, graph: graph, logSec: logSec, limit: limit, since: since})
		if err := withRefresh(ctx, cl, creds, func(tok string) (int, error) {
			return cl.inspectMemory(ctx, tok, rp, id, in, &resp)
		}); err != nil {
			// Ctrl-C cancels the in-flight request; treat that as a clean exit
			// rather than surfacing the cancellation as a failure.
			if ctx.Err() != nil {
				return nil
			}
			return err
		}

		if logSec && resp.GetLog() != nil {
			pages := [][]*agentpb.ExecutionLogStep{resp.GetLog().GetSteps()}
			// A burst of more than --limit steps between polls overflows one page.
			// Drain the rest of it now, or those steps would never be printed: the
			// next poll's `since` advances past them. Only from the second poll on:
			// the first has no `since`, so its listing is the whole log, and
			// following a store starts at its newest rows rather than replaying it.
			if since != nil && resp.GetNextLogToken() != "" {
				more, err := drainLogPages(ctx, cl, creds, rp, id, resp.GetNextLogToken(), since, resp.GetReadTimestamp(), limit)
				if err != nil {
					if ctx.Err() != nil {
						return nil
					}
					return err
				}
				pages = append(pages, more...)
			}
			// Steps arrive newest-first, and each drained page is older than the one
			// before it; walk both backwards so the tail reads top-to-bottom in time
			// order.
			for p := len(pages) - 1; p >= 0; p-- {
				for i := len(pages[p]) - 1; i >= 0; i-- {
					step := pages[p][i]
					// The append-only log has no updated-at, so its rows dedupe on id.
					printNewRow("log", step.GetStepId(), nil, step, seen)
				}
			}
		}
		if chunks && resp.GetVectors() != nil {
			cks := resp.GetVectors().GetChunks()
			for i := len(cks) - 1; i >= 0; i-- {
				printNewRow("chunk", cks[i].GetChunkId(), cks[i].GetUpdatedAt(), cks[i], seen)
			}
		}
		if graph && resp.GetGraph() != nil {
			for _, n := range resp.GetGraph().GetNodes() {
				printNewRow("node", n.GetNodeId(), n.GetUpdatedAt(), n, seen)
			}
			for _, e := range resp.GetGraph().GetEdges() {
				printNewRow("edge", e.GetEdgeId(), e.GetUpdatedAt(), e, seen)
			}
		}
		if resp.GetReadTimestamp() != nil {
			since = resp.GetReadTimestamp()
		}

		select {
		case <-ctx.Done():
			return nil
		case <-time.After(interval):
		}
	}
}

// drainLogPages fetches the remainder of one poll's log listing, page by page,
// starting from token and stopping when a page returns no further token. Pages
// are pinned to asOf (that poll's read timestamp) so the continuation observes
// the same snapshot the first page did, and keep the same `since` bound, so the
// walk stays inside the window of steps this poll is responsible for printing.
func drainLogPages(ctx context.Context, cl *apiClient, creds *Credentials, rp routePath, id, token string, since, asOf *timestamppb.Timestamp, limit int) ([][]*agentpb.ExecutionLogStep, error) {
	var pages [][]*agentpb.ExecutionLogStep
	for token != "" {
		var resp agentpb.InspectMemoryResponse
		in := inspectRequest(inspectSpec{logSec: true, limit: limit, since: since, logToken: token, asOf: asOf})
		if err := withRefresh(ctx, cl, creds, func(tok string) (int, error) {
			return cl.inspectMemory(ctx, tok, rp, id, in, &resp)
		}); err != nil {
			return nil, err
		}
		if steps := resp.GetLog().GetSteps(); len(steps) > 0 {
			pages = append(pages, steps)
		}
		token = resp.GetNextLogToken()
	}
	return pages, nil
}

// printNewRow prints row (as compact one-line protojson, tagged with section) the
// first time it is seen, recording it in seen. Rows without an id are skipped.
//
// The dedup key is (id, updatedAt): a re-write of an already-seen id carries a
// new updatedAt and so re-surfaces. Pass a nil updatedAt for a listing that has
// none — the append-only execution log — and its rows dedupe on id alone. The
// section is part of the key so two listings cannot collide on a shared id.
func printNewRow(section, id string, updatedAt *timestamppb.Timestamp, row proto.Message, seen map[string]bool) {
	if id == "" {
		return
	}
	key := section + "\x00" + id
	if updatedAt != nil {
		key += "\x00" + updatedAt.AsTime().Format(time.RFC3339Nano)
	}
	if seen[key] {
		return
	}
	seen[key] = true

	if pres.format == FormatName {
		fmt.Fprintln(stdout, id)
		return
	}
	if pres.format == FormatNDJSON {
		// The section becomes a FIELD of the record. The human rendering below
		// puts it in front of the line, which is readable in a scrolling terminal
		// and unparseable as JSON; a stream cannot afford the second half of that
		// trade, since its whole promise is that a line stands alone.
		_ = streamTagged(section, []proto.Message{row})
		return
	}
	b, err := protojson.Marshal(row)
	if err != nil {
		return
	}
	fmt.Fprintf(stdout, "%-5s %s\n", section, string(b))
}

// Views over the memory record types. Content columns are truncated for the
// table and carried whole everywhere else: a chunk is a paragraph, and a
// paragraph is not a cell.
//
// Every kind carries a `metadata` column, declared last so that dropping it
// leaves the rest of the table exactly as it was. Each declaration is the FULL
// vocabulary of its message; the renderings that leave tags out are derived from
// it below, and which one a run prints is decided by the data (see taggedIf).
var (
	chunkView = view[*agentpb.VectorChunkInfo]{
		id: "chunkId",
		cols: []column[*agentpb.VectorChunkInfo]{
			{name: "chunkId", header: "CHUNK", value: func(c *agentpb.VectorChunkInfo) string { return c.GetChunkId() }},
			{name: "content", header: "CONTENT", value: func(c *agentpb.VectorChunkInfo) string { return truncateCell(c.GetRawContent(), memoryCellWidth) }},
			{name: "tokenCount", header: "TOKENS", value: func(c *agentpb.VectorChunkInfo) string { return strconv.FormatInt(c.GetTokenCount(), 10) }},
			{name: "truncated", header: "TRUNCATED", value: func(c *agentpb.VectorChunkInfo) string { return yesNo(c.GetTruncated()) }},
			{name: "updatedAt", header: "UPDATED", value: func(c *agentpb.VectorChunkInfo) string { return formatTimestamp(c.GetUpdatedAt()) }},
			{name: "validAt", header: "VALID FROM", value: func(c *agentpb.VectorChunkInfo) string {
				return dashIfEmpty(formatTimestamp(c.GetValidAt()))
			}},
			{name: "invalidAt", header: "VALID TO", value: func(c *agentpb.VectorChunkInfo) string {
				return dashIfEmpty(formatTimestamp(c.GetInvalidAt()))
			}},
			{name: "metadata", header: "TAGS", value: func(c *agentpb.VectorChunkInfo) string {
				return truncateCell(renderMetadata(c.GetMetadata()), memoryCellWidth)
			}},
		},
	}

	// matchScopeView carries the scope a match came from, for a recall that spanned
	// several: chunk ids are unique within a scope and not across them, so a
	// multi-scope result that did not name each row's origin could not be attributed
	// at all. matchView below is the single-scope narrowing of it.
	matchScopeView = view[*agentpb.SemanticMatch]{
		id: "chunkId",
		cols: []column[*agentpb.SemanticMatch]{
			{name: "distance", header: "DISTANCE", value: func(m *agentpb.SemanticMatch) string {
				return strconv.FormatFloat(m.GetDistance(), 'f', 4, 64)
			}},
			{name: "scopeId", header: "SCOPE", value: func(m *agentpb.SemanticMatch) string { return dashIfEmpty(m.GetScopeId()) }},
			{name: "chunkId", header: "CHUNK", value: func(m *agentpb.SemanticMatch) string { return m.GetChunkId() }},
			{name: "content", header: "CONTENT", value: func(m *agentpb.SemanticMatch) string { return truncateCell(m.GetRawContent(), memoryCellWidth) }},
			{name: "metadata", header: "TAGS", value: func(m *agentpb.SemanticMatch) string {
				return truncateCell(renderMetadata(m.GetMetadata()), memoryCellWidth)
			}},
		},
	}

	// A graph node's and a graph edge's tags sit BESIDE their properties rather
	// than merged into them, and the two listings show tags only: properties are
	// the typed payload a caller reads back whole (from -o json, where their types
	// survive), tags are the flat filterable index. Flattening a typed property bag
	// into the same cell as a string tag set would erase the distinction the
	// platform draws between them.
	nodeView = view[*agentpb.GraphNode]{
		id: "nodeId",
		cols: []column[*agentpb.GraphNode]{
			{name: "nodeId", header: "NODE", value: func(n *agentpb.GraphNode) string { return n.GetNodeId() }},
			{name: "label", header: "LABEL", value: func(n *agentpb.GraphNode) string { return dashIfEmpty(n.GetLabel()) }},
			// The node's entity CLASS, which is a different thing from its label:
			// the label is the entity's NAME ("Admon"), the class is what kind of
			// thing it is ("Person"). Declaring a memory vocabulary is what makes
			// formation fill this, and this column is where a caller sees whether it
			// did. See `jnh vocabulary`.
			{name: "nodeType", header: "CLASS", value: func(n *agentpb.GraphNode) string { return dashIfEmpty(n.GetNodeType()) }},
			{name: "updatedAt", header: "UPDATED", value: func(n *agentpb.GraphNode) string { return formatTimestamp(n.GetUpdatedAt()) }},
			{name: "metadata", header: "TAGS", value: func(n *agentpb.GraphNode) string {
				return truncateCell(renderMetadata(n.GetMetadata()), memoryCellWidth)
			}},
		},
	}

	edgeView = view[*agentpb.GraphEdge]{
		id: "edgeId",
		cols: []column[*agentpb.GraphEdge]{
			{name: "edgeId", header: "EDGE", value: func(e *agentpb.GraphEdge) string { return e.GetEdgeId() }},
			{name: "sourceNodeId", header: "SOURCE", value: func(e *agentpb.GraphEdge) string { return e.GetSourceNodeId() }},
			{name: "relationshipType", header: "RELATIONSHIP", value: func(e *agentpb.GraphEdge) string { return e.GetRelationshipType() }},
			{name: "targetNodeId", header: "TARGET", value: func(e *agentpb.GraphEdge) string { return e.GetTargetNodeId() }},
			{name: "updatedAt", header: "UPDATED", value: func(e *agentpb.GraphEdge) string { return formatTimestamp(e.GetUpdatedAt()) }},
			{name: "validAt", header: "VALID FROM", value: func(e *agentpb.GraphEdge) string {
				return dashIfEmpty(formatTimestamp(e.GetValidAt()))
			}},
			{name: "invalidAt", header: "VALID TO", value: func(e *agentpb.GraphEdge) string {
				return dashIfEmpty(formatTimestamp(e.GetInvalidAt()))
			}},
			{name: "metadata", header: "TAGS", value: func(e *agentpb.GraphEdge) string {
				return truncateCell(renderMetadata(e.GetMetadata()), memoryCellWidth)
			}},
		},
	}

	// stepScopeView is stepView plus provenance, on the same terms as
	// matchScopeView: step ids are unique within a scope, not across scopes.
	stepScopeView = view[*agentpb.ExecutionLogStep]{
		id: "stepId",
		cols: []column[*agentpb.ExecutionLogStep]{
			{name: "scopeId", header: "SCOPE", value: func(s *agentpb.ExecutionLogStep) string { return dashIfEmpty(s.GetScopeId()) }},
			{name: "stepId", header: "STEP", value: func(s *agentpb.ExecutionLogStep) string { return s.GetStepId() }},
			{name: "timestamp", header: "AT", value: func(s *agentpb.ExecutionLogStep) string { return formatTimestamp(s.GetTimestamp()) }},
			{name: "toolUsed", header: "TOOL", value: func(s *agentpb.ExecutionLogStep) string { return dashIfEmpty(s.GetToolUsed()) }},
			{name: "thoughtProcess", header: "THOUGHT", value: func(s *agentpb.ExecutionLogStep) string { return truncateCell(s.GetThoughtProcess(), memoryCellWidth) }},
			{name: "toolInput", header: "INPUT", value: func(s *agentpb.ExecutionLogStep) string { return truncateCell(s.GetToolInput(), memoryCellWidth) }},
			{name: "toolOutput", header: "OUTPUT", value: func(s *agentpb.ExecutionLogStep) string { return truncateCell(s.GetToolOutput(), memoryCellWidth) }},
			{name: "metadata", header: "TAGS", value: func(s *agentpb.ExecutionLogStep) string {
				return truncateCell(renderMetadata(s.GetMetadata()), memoryCellWidth)
			}},
		},
	}
)

// The single-scope renderings: the same declarations with provenance dropped.
//
// A single-scope result has exactly one possible origin, so a SCOPE column would
// repeat one value on every row, and publishing a scopeId field would change the
// table and the --fields vocabulary of every query that existed before scopes had
// a kind. The narrowing is what keeps those unchanged while leaving one
// declaration per response type, so the table and a projection cannot disagree
// about what a field is called.
//
// The verbatim formats are untouched either way, and were before this change: the
// platform stamps a single-scope result's rows with the one scope they came from,
// and `-o json` and `-o ndjson` print what it sent.
var (
	matchView = matchScopeView.selecting("distance", "chunkId", "content", "metadata")
	stepView  = stepScopeView.selecting("stepId", "timestamp", "toolUsed", "thoughtProcess", "toolInput", "toolOutput", "metadata")
)

// The untagged renderings: the same declarations with the tag column dropped.
//
// A tag column appears only when a row in the listing carries a tag, so a
// workspace that tags nothing sees byte-identical output to what it saw before
// tags could be displayed. That is a decision about the DATA, not about the
// request, and it is the one place this rule differs from the SCOPE column above:
// whether a query spanned several scopes is knowable from the request, so that
// column must not flicker with the data, while whether an item carries tags is
// knowable only from the answer.
//
// It also settles what the tags would otherwise have cost: four kinds each
// gaining a column would widen every table at once, and behind a flag the tags
// would be invisible exactly when a caller has just filtered by one. Neither
// happens if the column follows the rows.
var (
	matchPlainView      = matchView.without("metadata")
	matchScopePlainView = matchScopeView.without("metadata")
	stepPlainView       = stepView.without("metadata")
	stepScopePlainView  = stepScopeView.without("metadata")
	chunkPlainView      = chunkView.without("metadata")
	nodePlainView       = nodeView.without("metadata")
	edgePlainView       = edgeView.without("metadata")
)

// taggedIf picks between a listing's tag-carrying rendering and its plain one.
//
// A projection always gets the tag-carrying view, whatever the rows hold:
// `metadata` is a published field name, and refusing `--fields metadata` because
// this particular result happens to be untagged would make the vocabulary depend
// on the data. The column list a projection prints comes from the flag anyway, so
// the choice is invisible there.
func taggedIf[T proto.Message](rows []T, tags func(T) map[string]string, tagged, plain view[T]) view[T] {
	if pres.projecting() {
		return tagged
	}
	for _, r := range rows {
		if len(tags(r)) > 0 {
			return tagged
		}
	}
	return plain
}

// classedIf drops the node class column from a listing whose nodes are all
// untyped.
//
// It is a second, independent reduction applied after taggedIf rather than
// another pair of declared views, because two optional columns would otherwise
// need four spellings of one declaration. The tag column's derivation stays the
// simple one (plain = full minus metadata), which is what
// TestUntaggedViewsDropOnlyTheTagColumn pins.
//
// A class is unset far more often than not: a node written before any vocabulary
// existed reads as untyped, and so does every node in a scope that resolves no
// vocabulary. Those listings must look exactly as they did before classes
// existed, rather than growing a column of dashes.
//
// A projection keeps the column for taggedIf's reason: `nodeType` is a published
// field name, and refusing `--fields nodeType` because this result happens to be
// untyped would make the vocabulary depend on the data.
func classedIf(rows []*agentpb.GraphNode, v view[*agentpb.GraphNode]) view[*agentpb.GraphNode] {
	if pres.projecting() {
		return v
	}
	for _, n := range rows {
		if n.GetNodeType() != "" {
			return v
		}
	}
	return v.without("nodeType")
}

// validIf drops the bi-temporal validity columns from a listing whose rows carry
// neither valid_at nor invalid_at, so untemporal workspaces keep their existing
// output. A projection keeps both columns for taggedIf's reason.
func validIf[T proto.Message](rows []T, validAt, invalidAt func(T) *timestamppb.Timestamp, v view[T]) view[T] {
	if pres.projecting() {
		return v
	}
	for _, r := range rows {
		if validAt(r) != nil || invalidAt(r) != nil {
			return v
		}
	}
	return v.without("validAt", "invalidAt")
}

// memoryCellWidth is how much of a free-text field a table cell shows. Fixed,
// not fitted: see truncateCell.
const memoryCellWidth = 60

func yesNo(b bool) string {
	if b {
		return "yes"
	}
	return "no"
}

// renderMetadata flattens a tag set into one cell: `k=v` pairs, keys SORTED,
// joined by ", ". Empty for an empty or absent set, which is what keeps an
// untagged row's cell empty rather than `{}`.
//
// Sorting is not cosmetic. A Go map iterates in a random order, so an unsorted
// rendering would differ between two runs over identical data, which is exactly
// the diff stability the fixed cell widths exist to protect.
//
// The result is a RENDERING and is truncated like any other unbounded cell. The
// map itself stays reachable whole: `-o json` and `-o ndjson` print what the
// platform sent.
func renderMetadata(tags map[string]string) string {
	if len(tags) == 0 {
		return ""
	}
	keys := make([]string, 0, len(tags))
	for k := range tags {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	pairs := make([]string, 0, len(keys))
	for _, k := range keys {
		pairs = append(pairs, k+"="+tags[k])
	}
	return strings.Join(pairs, ", ")
}

// printMemoryQuery renders a memory query result: a semantic section, a log
// section, or both.
//
// Both sections at once is the case that shapes this. json prints the response
// verbatim, because the response IS the document. ndjson tags each record with
// its section, because a stream has nowhere to put two lists. A projection is
// refused when both are present: the two sections publish different field names,
// so one set of names cannot mean anything for both.
//
// multi says the request named more than one scope, which is what selects the
// provenance-carrying views. It is taken from the REQUEST rather than inferred
// from whether the response carries a scope on its rows: a multi-scope query that
// matched rows in only one of its scopes is still a multi-scope query, and a
// caller who asked across three scopes should not have the column appear and
// disappear with the data. The structured formats need no such decision, since
// they carry whatever the platform sent.
//
// A graph section is a third section, printed after the other two. It refuses a
// projection even alone: its fields are the traversal's bindings, which the
// caller's document defines, so there is no published name to select by. The
// command refuses that before sending; the check here keeps the renderer honest
// on its own.
//
// tb is the request's resolved time bounds. A valid-time bound selects the
// views that show each match's validity window and adds a footer naming the
// instants read at; like multi, that is decided by the request, so a query
// without one renders exactly as it did before time bounds existed.
func printMemoryQuery(out *agentpb.QueryMemoryResponse, multi bool, tb timeBounds) error {
	return printMemoryQueryWithRetrieval(out, multi, tb, retrievalOptions{})
}

func printMemoryQueryWithRetrieval(out *agentpb.QueryMemoryResponse, multi bool, tb timeBounds, ret retrievalOptions) error {
	matches := out.GetSemantic().GetMatches()
	steps := out.GetLog().GetSteps()
	paths := out.GetGraph().GetRows()
	fused := out.GetFused().GetItems()
	sections := 0
	if out.GetSemantic() != nil {
		sections++
	}
	if out.GetLog() != nil {
		sections++
	}
	if out.GetGraph() != nil {
		if pres.projecting() {
			return refuseGraphProjection()
		}
		sections++
	}
	if out.GetFused() != nil {
		if pres.projecting() {
			return refuseFusedProjection()
		}
		sections++
	}

	if pres.format == FormatJSON && (!pres.projecting() || sections > 1) {
		if pres.projecting() {
			return refuseMultiSectionProjection()
		}
		return printProto(out)
	}
	if pres.format == FormatNDJSON {
		if pres.projecting() && sections > 1 {
			return refuseMultiSectionProjection()
		}
		if err := streamTagged("semantic", matches); err != nil {
			return err
		}
		if err := streamTagged("log", steps); err != nil {
			return err
		}
		if err := streamTagged("graph", paths); err != nil {
			return err
		}
		return streamTagged("fused", fused)
	}
	if pres.projecting() && sections > 1 {
		return refuseMultiSectionProjection()
	}

	// Provenance follows the request (see above); tags follow the rows.
	tagged, plain := matchView, matchPlainView
	if multi {
		tagged, plain = matchScopeView, matchScopePlainView
	}
	hybrid := ret.mode == agentpb.RetrievalMode_RETRIEVAL_MODE_HYBRID
	if hybrid || ret.rerank {
		tagged = withRetrieval(tagged, hybrid, ret.rerank, matches)
		plain = withRetrieval(plain, hybrid, ret.rerank, matches)
	}
	// The validity window follows the request too: shown for a time-travel read,
	// where a match may have been retired since the instant read at, and never
	// otherwise, so an ordinary query's table is unchanged.
	if tb.asOfValid != nil {
		tagged, plain = withValidity(tagged), withValidity(plain)
	}
	semantic := taggedIf(matches, (*agentpb.SemanticMatch).GetMetadata, tagged, plain)
	log := taggedIf(steps, (*agentpb.ExecutionLogStep).GetMetadata, stepView, stepPlainView)
	if multi {
		log = taggedIf(steps, (*agentpb.ExecutionLogStep).GetMetadata, stepScopeView, stepScopePlainView)
	}
	// The instants read at, on the first time-bounded listing: the semantic one, or
	// the graph one when there is no semantic section. A bare date resolves to an
	// instant the caller did not type, so the table says which one was sent.
	readAt := tb.readAtNote()
	if out.GetSemantic() != nil {
		notes := listNotes{empty: "No semantic matches.", footer: readAt}
		if readAt != "" {
			notes.empty = "No semantic matches " + readAt + "."
		}
		if err := printListing(semantic, matches, out, notes); err != nil {
			return err
		}
		readAt = ""
	}
	if out.GetLog() != nil {
		if out.GetSemantic() != nil {
			sectionBreak()
		}
		if err := printListing(log, steps, out, listNotes{empty: "No execution-log steps."}); err != nil {
			return err
		}
	}
	if out.GetGraph() != nil {
		if out.GetSemantic() != nil || out.GetLog() != nil {
			sectionBreak()
		}
		notes := listNotes{empty: "No graph paths.", footer: readAt}
		if readAt != "" {
			notes.empty = "No graph paths " + readAt + "."
		}
		if err := printListing(graphPathView(paths), paths, out, notes); err != nil {
			return err
		}
	}
	if out.GetFused() != nil {
		if out.GetSemantic() != nil || out.GetLog() != nil || out.GetGraph() != nil {
			sectionBreak()
		}
		notes := listNotes{empty: "No fused items.", footer: readAt}
		if readAt != "" {
			notes.empty = "No fused items " + readAt + "."
		}
		if err := printListing(graphPathView(fused), fused, out, notes); err != nil {
			return err
		}
	}
	return nil
}

// readAtNote is the table footer naming the instants a time-travel read was
// evaluated at, or "" when the read was not time-bounded. Instants print in UTC,
// as every other timestamp in the CLI's tables does.
func (tb timeBounds) readAtNote() string {
	if tb.asOfValid == nil {
		return ""
	}
	s := "as of valid " + formatTimestamp(tb.asOfValid)
	if tb.asOfTx != nil {
		s += ", as known at " + formatTimestamp(tb.asOfTx)
	}
	return s
}

// withValidity is a match view with the validity-window columns added before the
// tags (or last, in an untagged view). An absent bound renders as a dash: an
// absent start means valid since the beginning of time, an absent end means the
// passage is still current, and a set end on a time-travel read is how a match
// retired since the instant read at is told apart from a current one.
func withValidity(v view[*agentpb.SemanticMatch]) view[*agentpb.SemanticMatch] {
	window := []column[*agentpb.SemanticMatch]{
		{name: "validAt", header: "VALID FROM", value: func(m *agentpb.SemanticMatch) string {
			return dashIfEmpty(formatTimestamp(m.GetValidAt()))
		}},
		{name: "invalidAt", header: "VALID TO", value: func(m *agentpb.SemanticMatch) string {
			return dashIfEmpty(formatTimestamp(m.GetInvalidAt()))
		}},
	}
	out := view[*agentpb.SemanticMatch]{id: v.id}
	added := false
	for _, c := range v.cols {
		if c.name == "metadata" {
			out.cols = append(out.cols, window...)
			added = true
		}
		out.cols = append(out.cols, c)
	}
	if !added {
		out.cols = append(out.cols, window...)
	}
	return out
}

// formatRetrievalChannels joins RetrievalChannel enum names lowercased with
// the RETRIEVAL_CHANNEL_ prefix stripped.
func formatRetrievalChannels(channels []agentpb.RetrievalChannel) string {
	if len(channels) == 0 {
		return "-"
	}
	parts := make([]string, 0, len(channels))
	for _, ch := range channels {
		name := strings.ToLower(strings.TrimPrefix(ch.String(), "RETRIEVAL_CHANNEL_"))
		if name != "" {
			parts = append(parts, name)
		}
	}
	return dashIfEmpty(strings.Join(parts, ","))
}

// withRetrieval adds conditional hybrid retrieval and reranking columns right
// after distance so default vector-only unreranked output remains unchanged.
// RERANK TRUNCATED is included only when at least one match is truncated (or
// when projecting fields), because column.omitEmpty applies only to printRecord.
func withRetrieval(v view[*agentpb.SemanticMatch], hybrid, rerank bool, matches []*agentpb.SemanticMatch) view[*agentpb.SemanticMatch] {
	var extra []column[*agentpb.SemanticMatch]
	if hybrid {
		extra = append(extra,
			column[*agentpb.SemanticMatch]{name: "channels", header: "CHANNELS", value: func(m *agentpb.SemanticMatch) string {
				return formatRetrievalChannels(m.GetChannels())
			}},
			column[*agentpb.SemanticMatch]{name: "rrfScore", header: "RRF", value: func(m *agentpb.SemanticMatch) string {
				return strconv.FormatFloat(m.GetRrfScore(), 'f', 4, 64)
			}},
		)
	}
	if rerank {
		extra = append(extra,
			column[*agentpb.SemanticMatch]{name: "rerankScore", header: "RERANK", value: func(m *agentpb.SemanticMatch) string {
				return strconv.FormatFloat(m.GetRerankScore(), 'f', 4, 64)
			}},
		)
		anyTruncated := false
		for _, m := range matches {
			if m.GetRerankTruncated() {
				anyTruncated = true
				break
			}
		}
		if anyTruncated || pres.projecting() {
			extra = append(extra,
				column[*agentpb.SemanticMatch]{name: "rerankTruncated", header: "RERANK TRUNCATED", omitEmpty: true, value: func(m *agentpb.SemanticMatch) string {
					return yesNo(m.GetRerankTruncated())
				}},
			)
		}
	}
	out := view[*agentpb.SemanticMatch]{id: v.id}
	added := false
	for _, c := range v.cols {
		out.cols = append(out.cols, c)
		if c.name == "distance" {
			out.cols = append(out.cols, extra...)
			added = true
		}
	}
	if !added {
		out.cols = append(extra, out.cols...)
	}
	return out
}

// graphSuffixRank is the order a traversal element's bindings print in, within
// that element. The names are the platform builder's (internal/agentstore
// graphquery.go): an id first, then what the element is (a node's label, an
// edge's type, a node's class), then when an edge became valid, then which scope
// the element lies in, which is only projected across scopes.
var graphSuffixRank = map[string]int{"id": 0, "label": 1, "type": 2, "node_type": 3, "valid_at": 4, "scope": 5}

// graphBinding splits a row key into the path element it belongs to and the
// field of that element: "n1_node_type" is node 1's "node_type". pos is the
// element's position along the path, the anchor n0 first and each hop's edge
// before the node it reaches (n0, e0, n1, e1, ...). ok is false for a key that
// does not name an element, which a newer platform could project.
func graphBinding(key string) (pos int, suffix string, ok bool) {
	alias, suffix, found := strings.Cut(key, "_")
	if !found || len(alias) < 2 || suffix == "" {
		return 0, "", false
	}
	i, err := strconv.Atoi(alias[1:])
	if err != nil || i < 0 || alias[1:] != strconv.Itoa(i) {
		return 0, "", false
	}
	switch alias[0] {
	case 'n':
		return 2 * i, suffix, true
	case 'e':
		return 2*i + 1, suffix, true
	}
	return 0, "", false
}

// graphColumns orders the keys of a traversal's rows for display.
//
// A row is a google.protobuf.Struct, whose keys carry no order, so the order is
// COMPUTED from the binding names rather than taken from the response: along the
// path, then by field within an element, then any field this build does not know
// alphabetically, then any key that names no element alphabetically last. The
// result depends only on the set of keys, so two runs over unchanged memory render
// identically, and a key the renderer does not recognise is shown rather than
// dropped.
//
// The keys are the union across rows, because the platform omits a NULL binding
// from its row (an unclassified node has no node_type): one row's absence must
// not remove a column another row fills.
func graphColumns(rows []*structpb.Struct) []string {
	seen := map[string]bool{}
	var keys []string
	for _, r := range rows {
		for k := range r.GetFields() {
			if !seen[k] {
				seen[k] = true
				keys = append(keys, k)
			}
		}
	}
	rank := func(suffix string) int {
		if r, ok := graphSuffixRank[suffix]; ok {
			return r
		}
		return len(graphSuffixRank)
	}
	sort.Slice(keys, func(a, b int) bool {
		pa, sa, oka := graphBinding(keys[a])
		pb, sb, okb := graphBinding(keys[b])
		switch {
		case oka != okb:
			return oka
		case !oka:
			return keys[a] < keys[b]
		case pa != pb:
			return pa < pb
		case rank(sa) != rank(sb):
			return rank(sa) < rank(sb)
		}
		return sa < sb
	})
	return keys
}

// graphPathView presents a traversal's rows, one path per row and one column per
// binding, in graphColumns' order. It is built from the rows rather than declared,
// because the columns are the caller's traversal: a two-hop query binds more than
// a one-hop one. It has no id, and --fields is refused before it is reached (see
// refuseGraphProjection).
func graphPathView(rows []*structpb.Struct) view[*structpb.Struct] {
	var cols []column[*structpb.Struct]
	for _, k := range graphColumns(rows) {
		cols = append(cols, column[*structpb.Struct]{
			name:   k,
			header: strings.ToUpper(k),
			value:  func(r *structpb.Struct) string { return graphCell(r.GetFields()[k]) },
		})
	}
	return view[*structpb.Struct]{cols: cols}
}

// graphCell renders one binding's value. A string is printed as sent, which for a
// valid-time start is the platform's own timestamp spelling; an absent or NULL
// value is a dash, as an empty cell is everywhere else; anything structured is
// its compact JSON.
func graphCell(v *structpb.Value) string {
	switch k := v.GetKind().(type) {
	case nil, *structpb.Value_NullValue:
		return "-"
	case *structpb.Value_StringValue:
		return dashIfEmpty(k.StringValue)
	case *structpb.Value_NumberValue:
		return strconv.FormatFloat(k.NumberValue, 'f', -1, 64)
	case *structpb.Value_BoolValue:
		return strconv.FormatBool(k.BoolValue)
	}
	b, err := protojson.Marshal(v)
	if err != nil {
		return "-"
	}
	var compact bytes.Buffer
	if json.Compact(&compact, b) != nil {
		return string(b)
	}
	return compact.String()
}

// printInspect renders an inspection: up to four sections of stored rows.
//
// Same rule as printMemoryQuery, for the same reason, with four vocabularies
// instead of two.
func printInspect(out *agentpb.InspectMemoryResponse) error {
	chunks := out.GetVectors().GetChunks()
	nodes := out.GetGraph().GetNodes()
	edges := out.GetGraph().GetEdges()
	steps := out.GetLog().GetSteps()
	sections := 0
	for _, present := range []bool{out.GetVectors() != nil, out.GetGraph() != nil, out.GetLog() != nil} {
		if present {
			sections++
		}
	}

	if pres.format == FormatNDJSON {
		if pres.projecting() {
			return refuseMultiSectionProjection()
		}
		if err := streamTagged("chunk", chunks); err != nil {
			return err
		}
		if err := streamTagged("node", nodes); err != nil {
			return err
		}
		if err := streamTagged("edge", edges); err != nil {
			return err
		}
		return streamTagged("step", steps)
	}
	if pres.projecting() && (sections > 1 || out.GetGraph() != nil) {
		// The graph section counts twice on its own: nodes and edges are
		// different records under one section flag.
		return refuseMultiSectionProjection()
	}
	if pres.format == FormatJSON && !pres.projecting() {
		return printProto(out)
	}

	first := true
	section := func(render func() error) error {
		if !first {
			sectionBreak()
		}
		first = false
		return render()
	}
	// Each listing decides on its own rows whether it shows a tag column: a
	// workspace that tags its chunks and not its graph gets the column where the
	// tags are and the table it always had everywhere else.
	if out.GetVectors() != nil {
		if err := section(func() error {
			v := validIf(chunks, (*agentpb.VectorChunkInfo).GetValidAt, (*agentpb.VectorChunkInfo).GetInvalidAt,
				taggedIf(chunks, (*agentpb.VectorChunkInfo).GetMetadata, chunkView, chunkPlainView))
			return printListing(v, chunks, out, listNotes{empty: "No stored chunks."})
		}); err != nil {
			return err
		}
	}
	if out.GetGraph() != nil {
		if err := section(func() error {
			v := classedIf(nodes, taggedIf(nodes, (*agentpb.GraphNode).GetMetadata, nodeView, nodePlainView))
			return printListing(v, nodes, out, listNotes{empty: "No graph nodes."})
		}); err != nil {
			return err
		}
		if err := section(func() error {
			v := validIf(edges, (*agentpb.GraphEdge).GetValidAt, (*agentpb.GraphEdge).GetInvalidAt,
				taggedIf(edges, (*agentpb.GraphEdge).GetMetadata, edgeView, edgePlainView))
			return printListing(v, edges, out, listNotes{empty: "No graph edges."})
		}); err != nil {
			return err
		}
	}
	if out.GetLog() != nil {
		if err := section(func() error {
			v := taggedIf(steps, (*agentpb.ExecutionLogStep).GetMetadata, stepView, stepPlainView)
			return printListing(v, steps, out, listNotes{empty: "No execution-log steps."})
		}); err != nil {
			return err
		}
	}
	return nil
}

// refuseMultiSectionProjection explains why a projection cannot span sections
// that publish different field names.
func refuseMultiSectionProjection() error {
	return refuse(ReasonConflictingFlags,
		"%s cannot span sections: each publishes its own field names, so one selection cannot mean the same thing in all of them",
		projectionFlag()).withHint("request a single section, or read the whole result with -o json")
}
