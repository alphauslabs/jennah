package mcpsurface

// The three memory tools, and the shapes they return.
//
// Three, not two, and one of them is a follow-up rather than an action: a
// formation runs several generative passes and MCP hosts cancel tool calls long
// before it finishes, so the write cannot block. It submits the formation to the
// platform and returns a handle, and the third tool asks the platform what the
// formation decided. Because the platform holds the formation, a handle is
// answerable from any server instance and after any restart.

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"strings"
	"time"

	agentpb "github.com/alphauslabs/jennah-sdk-go/jennah/agent/v1"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// defaultRecallLimit bounds a recall that named no limit. It is the same default
// `jnh scopes memory query` uses, so the two surfaces answer the same question
// the same way.
const defaultRecallLimit = 10

// graphInspectLimit bounds how much of the graph one recall reads.
//
// The graph half of a recall has no query anchor to narrow it (see recall's
// comment on why it reaches memory:inspect), so this is the only thing bounding
// it, and it is deliberately modest: the value of the graph half is the few
// assertions that sit near what was retrieved, not a dump of the workspace.
const graphInspectLimit = 50

// --- recall -----------------------------------------------------------------

type RecallInput struct {
	Query string `json:"query" jsonschema:"what to recall, as a question or topic in the user's own words"`
	Limit int    `json:"limit,omitempty" jsonschema:"maximum passages to return; defaults to 10"`
	Scope string `json:"scope,omitempty" jsonschema:"the memory scope to read; leave out for this connection's own memory"`
}

type RecallOutput struct {
	// Empty says, in the result itself, that nothing has been remembered yet. It
	// is a field rather than an error because an agent with no memory is the
	// ordinary first case, and a host that renders it as a failure teaches the
	// model to stop calling the tool.
	Empty      bool        `json:"empty" jsonschema:"true when nothing has been remembered yet; this is not a failure"`
	Passages   []Passage   `json:"passages" jsonschema:"remembered passages, most relevant first"`
	Assertions []Assertion `json:"assertions" jsonschema:"facts and relationships related to what was retrieved"`
	Note       string      `json:"note,omitempty" jsonschema:"how to read this result, when something about it needs saying"`
	ReadAt     string      `json:"readAt,omitempty" jsonschema:"the instant this answer was read, as the platform reported it"`
}

type Passage struct {
	ID       string            `json:"id" jsonschema:"the passage's stable identifier"`
	Content  string            `json:"content" jsonschema:"the remembered text"`
	Distance float64           `json:"distance" jsonschema:"semantic distance from the query; smaller is closer"`
	ValidAt  string            `json:"validAt,omitempty" jsonschema:"when this became true, when the platform qualified it"`
	Metadata map[string]string `json:"metadata,omitempty" jsonschema:"provenance and other metadata the platform attached"`
}

// Assertion is one remembered fact or relationship, carrying whether the platform
// said anything about its validity.
//
// Qualified is the field that matters and the reason this is not just the
// platform's row passed through. A graph read that projects no validity interval
// has not said the assertion is current, and rendering that silence as currency
// is how a superseded fact gets reported as a live one.
type Assertion struct {
	Statement string `json:"statement" jsonschema:"the assertion in readable form"`
	Qualified bool   `json:"qualified" jsonschema:"true when the platform stated this assertion's validity; when false, the platform did not say whether it is still current and it must not be read as current"`
	ValidAt   string `json:"validAt,omitempty" jsonschema:"when this became true, when the platform said so"`
	InvalidAt string `json:"invalidAt,omitempty" jsonschema:"when this stopped being true, when the platform said so"`
}

// unqualifiedNote is added to a recall that carried any unqualified assertion. It
// is prose in the result rather than only a per-item flag because the flag alone
// is easy for a model to skim past, and the failure it prevents, reporting a
// superseded fact as current, is the expensive one.
const unqualifiedNote = "Some assertions are marked qualified:false. " +
	"The platform did not state whether those are still current, so do not present them as current facts; " +
	"prefer the passages, or say that what is remembered may be out of date."

// recall reads memory. One tool, and the caller chooses no retrieval strategy.
//
// It reaches two endpoints because the platform has no single one that answers
// both halves yet: memory:query carries the semantic half, and the graph half
// comes from memory:inspect because a graph query needs an anchor node that a
// free-text recall does not have. That seam is a fact about the platform's current
// shape, which is exactly why this is one tool rather than two: a model asked to
// choose across it would be guessing about something that is going to move.
func (s *surface) recall(ctx context.Context, _ *mcp.CallToolRequest, in RecallInput) (*mcp.CallToolResult, RecallOutput, error) {
	query := strings.TrimSpace(in.Query)
	if query == "" {
		return nil, RecallOutput{}, fmt.Errorf("query is required: say what to recall")
	}
	limit := in.Limit
	if limit <= 0 {
		limit = defaultRecallLimit
	}
	scope, err := s.scopeOf(in.Scope)
	if err != nil {
		return nil, RecallOutput{}, err
	}

	sem, err := s.b.QueryMemory(ctx, &agentpb.QueryMemoryRequest{
		ScopeId:  scope,
		Semantic: &agentpb.SemanticQuery{QueryText: query, Limit: int32(limit)},
	})
	if err != nil {
		return nil, RecallOutput{}, toolError("recall", err)
	}
	insp, err := s.b.InspectMemory(ctx, &agentpb.InspectMemoryRequest{
		ScopeId: scope,
		Graph:   &agentpb.InspectGraph{NodeLimit: graphInspectLimit, EdgeLimit: graphInspectLimit},
	})
	if err != nil {
		return nil, RecallOutput{}, toolError("recall", err)
	}

	out := RecallOutput{
		Passages:   passagesOf(sem),
		Assertions: assertionsOf(insp),
		ReadAt:     formatTimestamp(sem.GetReadTimestamp()),
	}
	out.Empty = len(out.Passages) == 0 && len(out.Assertions) == 0
	if out.Empty {
		out.Note = "Nothing has been remembered in this scope yet."
	} else if anyUnqualified(out.Assertions) {
		out.Note = unqualifiedNote
	}
	return nil, out, nil
}

func passagesOf(r *agentpb.QueryMemoryResponse) []Passage {
	matches := r.GetSemantic().GetMatches()
	out := make([]Passage, 0, len(matches))
	for _, m := range matches {
		out = append(out, Passage{
			ID:       m.GetChunkId(),
			Content:  m.GetRawContent(),
			Distance: m.GetDistance(),
			ValidAt:  formatTimestamp(m.GetValidAt()),
			Metadata: m.GetMetadata(),
		})
	}
	return out
}

// assertionsOf renders the graph half, marking each assertion with whether the
// platform qualified it. An edge whose validity interval is entirely absent is
// UNQUALIFIED: the platform has said nothing about whether it is still in force,
// so the silence is carried forward as silence.
func assertionsOf(r *agentpb.InspectMemoryResponse) []Assertion {
	edges := r.GetGraph().GetEdges()
	labels := map[string]string{}
	for _, n := range r.GetGraph().GetNodes() {
		if l := n.GetLabel(); l != "" {
			labels[n.GetNodeId()] = l
		}
	}
	name := func(id string) string {
		if l, ok := labels[id]; ok {
			return l
		}
		return id
	}
	out := make([]Assertion, 0, len(edges))
	for _, e := range edges {
		a := Assertion{
			Statement: fmt.Sprintf("%s %s %s", name(e.GetSourceNodeId()), e.GetRelationshipType(), name(e.GetTargetNodeId())),
			ValidAt:   formatTimestamp(e.GetValidAt()),
			InvalidAt: formatTimestamp(e.GetInvalidAt()),
		}
		a.Qualified = a.ValidAt != "" || a.InvalidAt != ""
		out = append(out, a)
	}
	return out
}

func anyUnqualified(as []Assertion) bool {
	for _, a := range as {
		if !a.Qualified {
			return true
		}
	}
	return false
}

// --- remember ---------------------------------------------------------------

type Turn struct {
	Role    string `json:"role" jsonschema:"who spoke: user, assistant, system or tool"`
	Content string `json:"content" jsonschema:"what was said"`
}

type RememberInput struct {
	Turns []Turn `json:"turns" jsonschema:"the conversation to remember, in the order it happened"`
}

type RememberOutput struct {
	Handle string `json:"handle" jsonschema:"pass this to formation_outcome to learn what was decided"`
	Status string `json:"status" jsonschema:"accepted, running, finished or failed: where the formation stands now; running or finished right away means this conversation was submitted before"`
	Note   string `json:"note" jsonschema:"how to read this result"`
}

// formationKeyPrefix identifies keys minted by this surface. The platform treats a
// key as opaque; the prefix exists so a key seen in a log can be attributed.
const formationKeyPrefix = "mcp-"

// FormationKey derives the formation key from the content and nothing else.
//
// What it must NOT include is the important half: no timestamp, no counter, no
// session or connection identifier. Any of those would make the key unique per
// call, and the platform's one-formation-per-key rule would silently stop
// applying. The observable result would be a duplicated memory that the platform
// had a mechanism to prevent.
//
// The workspace is mixed in because the same conversation submitted against two
// workspaces is two formations. The request carries NO observed_at for the same
// reason: the platform's fingerprint covers that field, so a "now" timestamp would
// make every resend look like a key reused on a different conversation.
func FormationKey(workspace string, turns []*agentpb.ConversationTurn) string {
	h := sha256.New()
	write := func(s string) { fmt.Fprintf(h, "%d:%s", len(s), s) }
	write(workspace)
	for _, t := range turns {
		fmt.Fprintf(h, "r%d:", int32(t.GetRole()))
		write(t.GetContent())
	}
	return formationKeyPrefix + hex.EncodeToString(h.Sum(nil))
}

var turnRoles = map[string]agentpb.TurnRole{
	"user":      agentpb.TurnRole_TURN_ROLE_USER,
	"assistant": agentpb.TurnRole_TURN_ROLE_ASSISTANT,
	"system":    agentpb.TurnRole_TURN_ROLE_SYSTEM,
	"tool":      agentpb.TurnRole_TURN_ROLE_TOOL,
}

// remember submits a conversation and returns as soon as the platform has it.
// The platform runs the formation to completion whether or not this call, this
// session, or this server instance outlives it.
func (s *surface) remember(ctx context.Context, _ *mcp.CallToolRequest, in RememberInput) (*mcp.CallToolResult, RememberOutput, error) {
	turns := make([]*agentpb.ConversationTurn, 0, len(in.Turns))
	for i, t := range in.Turns {
		if strings.TrimSpace(t.Content) == "" {
			continue
		}
		role, ok := turnRoles[strings.ToLower(strings.TrimSpace(t.Role))]
		if !ok {
			return nil, RememberOutput{}, fmt.Errorf("turn %d has role %q: use user, assistant, system or tool", i+1, t.Role)
		}
		turns = append(turns, &agentpb.ConversationTurn{Role: role, Content: t.Content})
	}
	if len(turns) == 0 {
		return nil, RememberOutput{}, fmt.Errorf("turns is required: there is no conversation to remember")
	}

	f, err := s.b.SubmitFormation(ctx, &agentpb.SubmitFormationRequest{
		ScopeId:      s.cfg.Memory,
		Turns:        turns,
		FormationKey: FormationKey(s.cfg.Memory, turns),
	})
	if err != nil {
		return nil, RememberOutput{}, toolError("remember", err)
	}
	out := RememberOutput{Handle: f.GetFormationId(), Status: stateLabel(f.GetState())}
	switch f.GetState() {
	case agentpb.FormationState_FORMATION_STATE_ACCEPTED:
		out.Note = "Submitted. The work continues whether or not you wait for it; use " + ToolOutcome +
			" with this handle only if the result changes what you will do."
	case agentpb.FormationState_FORMATION_STATE_FAILED:
		out.Note = "This conversation was submitted before and that formation failed: " + f.GetFailureMessage()
	default:
		out.Note = "This conversation was submitted before; it forms once. Use " + ToolOutcome + " with this handle."
	}
	return nil, out, nil
}

// --- outcome ----------------------------------------------------------------

type OutcomeInput struct {
	Handle string `json:"handle" jsonschema:"the handle remember_conversation returned"`
}

type OutcomeOutput struct {
	Status    string      `json:"status" jsonschema:"running, finished, nothing_written, failed, or unknown_handle"`
	Decisions []Decision  `json:"decisions" jsonschema:"what formation decided about each thing it extracted"`
	Written   WriteCounts `json:"written" jsonschema:"what was actually stored"`
	Reason    string      `json:"reason,omitempty" jsonschema:"why the formation failed, when it did"`
	Note      string      `json:"note,omitempty" jsonschema:"how to read this result"`
}

type Decision struct {
	Statement string `json:"statement" jsonschema:"what was extracted"`
	Decision  string `json:"decision" jsonschema:"new, revised, already_known, or rejected"`
	Reason    string `json:"reason,omitempty" jsonschema:"why it was rejected, when it was"`
}

type WriteCounts struct {
	Passages      int64  `json:"passages" jsonschema:"passages stored"`
	Facts         int64  `json:"facts" jsonschema:"graph nodes stored"`
	Relationships int64  `json:"relationships" jsonschema:"graph edges stored"`
	Superseded    int64  `json:"superseded" jsonschema:"earlier assertions this formation displaced"`
	CommittedAt   string `json:"committedAt,omitempty" jsonschema:"when the write committed"`
}

// outcome reads a formation from the platform. It never waits for one.
func (s *surface) outcome(ctx context.Context, _ *mcp.CallToolRequest, in OutcomeInput) (*mcp.CallToolResult, OutcomeOutput, error) {
	handle := strings.TrimSpace(in.Handle)
	if handle == "" {
		return nil, OutcomeOutput{}, fmt.Errorf("handle is required: pass the handle %s returned", ToolWrite)
	}
	f, err := s.b.GetFormation(ctx, s.cfg.Memory, handle)
	if status.Code(err) == codes.NotFound {
		// Not a failure, and not reported as one: the handle expired, or was never
		// this workspace's. What any formation wrote is still in memory.
		return nil, OutcomeOutput{
			Status: "unknown_handle",
			Note: "This handle is unknown here: its record has expired (7 days after the work ended) or it is not this workspace's. " +
				"Nothing has been lost: what the formation wrote is in memory. Use " + ToolRecall + " to see what is remembered.",
		}, nil
	}
	if err != nil {
		return nil, OutcomeOutput{}, toolError("formation outcome", err)
	}
	switch f.GetState() {
	case agentpb.FormationState_FORMATION_STATE_FINISHED:
		return nil, receiptOutcome(f.GetReceipt()), nil
	case agentpb.FormationState_FORMATION_STATE_FAILED:
		return nil, OutcomeOutput{
			Status: "failed",
			Reason: f.GetFailureMessage(),
			Note:   "This formation could not complete and wrote nothing. Submitting the same conversation again starts it over.",
		}, nil
	default:
		return nil, OutcomeOutput{
			Status: "running",
			Note:   "Still running. It will finish without you; ask again only if the answer changes what you will do.",
		}, nil
	}
}

func receiptOutcome(r *agentpb.FormMemoryResponse) OutcomeOutput {
	cands := r.GetCandidates()
	out := OutcomeOutput{
		Status:    "finished",
		Decisions: make([]Decision, 0, len(cands)),
		Written: WriteCounts{
			Passages:      r.GetVectorRows(),
			Facts:         r.GetGraphNodeRows(),
			Relationships: r.GetGraphEdgeRows(),
			Superseded:    r.GetEdgeSupersessions() + r.GetChunkSupersessions(),
			CommittedAt:   formatTimestamp(r.GetCommitTimestamp()),
		},
	}
	for _, c := range cands {
		out.Decisions = append(out.Decisions, Decision{
			Statement: candidateStatement(c),
			Decision:  decisionLabel(c.GetDecision()),
			Reason:    c.GetRejectionReason(),
		})
	}
	// A formation that extracted nothing, or whose every candidate was already
	// known, commits nothing. Saying so is better than reporting an empty
	// "finished", which reads as a formation that was lost.
	if out.Written.CommittedAt == "" {
		out.Status = "nothing_written"
		out.Note = "This conversation established nothing new to remember."
	}
	return out
}

func candidateStatement(c *agentpb.FormedCandidate) string {
	if c.GetKind() == agentpb.CandidateKind_CANDIDATE_KIND_RELATIONSHIP {
		return fmt.Sprintf("%s %s %s", c.GetSourceEntity(), c.GetRelationshipType(), c.GetTargetEntity())
	}
	return c.GetText()
}

func decisionLabel(d agentpb.MemoryDecision) string {
	switch d {
	case agentpb.MemoryDecision_MEMORY_DECISION_NEW:
		return "new"
	case agentpb.MemoryDecision_MEMORY_DECISION_REVISED:
		return "revised"
	case agentpb.MemoryDecision_MEMORY_DECISION_KNOWN:
		return "already_known"
	case agentpb.MemoryDecision_MEMORY_DECISION_REJECTED:
		return "rejected"
	}
	return "unspecified"
}

func stateLabel(st agentpb.FormationState) string {
	switch st {
	case agentpb.FormationState_FORMATION_STATE_ACCEPTED:
		return "accepted"
	case agentpb.FormationState_FORMATION_STATE_RUNNING:
		return "running"
	case agentpb.FormationState_FORMATION_STATE_FINISHED:
		return "finished"
	case agentpb.FormationState_FORMATION_STATE_FAILED:
		return "failed"
	}
	return "unknown"
}

func formatTimestamp(ts *timestamppb.Timestamp) string {
	if ts == nil {
		return ""
	}
	return ts.AsTime().Format(time.RFC3339Nano)
}

// --- inspect ----------------------------------------------------------------

// inspectLimit bounds how much of the graph one inspect returns.
const inspectLimit = 100

type InspectInput struct {
	Scope string `json:"scope,omitempty" jsonschema:"the memory scope to read; leave out for this connection's own memory"`
	AsOf  string `json:"asOf,omitempty" jsonschema:"read the graph as it stood at this time, RFC 3339 (2026-11-01T00:00:00Z); leave out for now"`
}

type InspectOutput struct {
	Scope      string      `json:"scope" jsonschema:"the scope read"`
	AsOf       string      `json:"asOf,omitempty" jsonschema:"the time the graph was read as of, when one was asked for"`
	Assertions []Assertion `json:"assertions" jsonschema:"the facts and relationships held, up to 100"`
	Truncated  bool        `json:"truncated" jsonschema:"true when the scope holds more than this result shows"`
	Note       string      `json:"note,omitempty" jsonschema:"how to read this result, when something about it needs saying"`
}

// inspect reads a scope's graph as it stands, or as it stood at asOf. It is the
// tool for "what is known" and "what was believed then"; recall stays the tool
// for a topic.
func (s *surface) inspect(ctx context.Context, _ *mcp.CallToolRequest, in InspectInput) (*mcp.CallToolResult, InspectOutput, error) {
	scope, err := s.scopeOf(in.Scope)
	if err != nil {
		return nil, InspectOutput{}, err
	}
	req := &agentpb.InspectMemoryRequest{
		ScopeId: scope,
		Graph:   &agentpb.InspectGraph{NodeLimit: inspectLimit, EdgeLimit: inspectLimit},
	}
	if v := strings.TrimSpace(in.AsOf); v != "" {
		t, err := time.Parse(time.RFC3339, v)
		if err != nil {
			return nil, InspectOutput{}, fmt.Errorf("asOf %q is not RFC 3339, such as 2026-11-01T00:00:00Z", v)
		}
		req.AsOf = timestamppb.New(t)
	}
	r, err := s.b.InspectMemory(ctx, req)
	if err != nil {
		return nil, InspectOutput{}, toolError("inspect memory", err)
	}
	out := InspectOutput{Scope: scope, AsOf: strings.TrimSpace(in.AsOf), Assertions: assertionsOf(r)}
	g := r.GetGraph()
	// A full page is the only sign the scope holds more.
	out.Truncated = len(g.GetNodes()) >= inspectLimit || len(g.GetEdges()) >= inspectLimit
	switch {
	case len(out.Assertions) == 0:
		out.Note = "This scope holds no facts or relationships" + map[bool]string{true: " as of that time.", false: " yet."}[out.AsOf != ""]
	case anyUnqualified(out.Assertions):
		out.Note = unqualifiedNote
	}
	return nil, out, nil
}
