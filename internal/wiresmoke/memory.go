package wiresmoke

// The memory category: AgentService, MemoryService and ScopeService over the
// wire. Every case here came from the single `jennah wire-smoke` command, moved
// rather than rewritten, so a run's assertions and its output are the ones that
// command produced.
//
// The cases share one agent workspace and one subject scope for the whole run,
// built lazily and torn down after the last case, the same way the command built
// them once at the top. That is why registration order matters within the
// category: a case reads what an earlier one wrote. Across categories nothing is
// shared.

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"

	agentpb "github.com/alphauslabs/jennah-sdk-go/jennah/agent/v1"
	authpb "github.com/alphauslabs/jennah-sdk-go/jennah/auth/v1"
	datastorepb "github.com/alphauslabs/jennah-sdk-go/jennah/datastore/v1"
	platformpb "github.com/alphauslabs/jennah-sdk-go/jennah/platform/v1"
	"github.com/alphauslabs/jennah/pkg/authz"
	"github.com/google/uuid"
	"google.golang.org/protobuf/types/known/structpb"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// The fixture keys the memory cases memoize under.
const (
	fixtureAgent   = "memory.agent"
	fixtureSubject = "memory.subject"
	fixtureRegionB = "memory.region-b"
)

func init() {
	Register(
		// FIRST: everything after it is placed in a region this listing advertises,
		// so a fleet that cannot describe itself is worth knowing about before a
		// single resource is created.
		Case{
			ID:       "platform-locations",
			Category: CategoryMemory,
			Title:    "ListLocations advertises what each location is provisioned for",
			Covers:   []string{platformpb.PlatformService_ListLocations_FullMethodName},
			Run:      caseListLocations,
		},
		Case{
			ID:       "platform-capabilities",
			Category: CategoryMemory,
			Title:    "GetCapabilities reports the active storage backend and capabilities",
			Covers:   []string{platformpb.PlatformService_GetCapabilities_FullMethodName},
			Run:      caseGetCapabilities,
		},
		Case{
			ID:       "memory-agent-spawn",
			Category: CategoryMemory,
			Title:    "CreateAgent (spawn), deleted again after the last case",
			Covers: []string{
				agentpb.AgentService_CreateAgent_FullMethodName,
				agentpb.AgentService_DeleteAgent_FullMethodName,
			},
			Run: caseAgentSpawn,
		},
		Case{
			ID:       "memory-agent-get-and-list",
			Category: CategoryMemory,
			Title:    "GetAgent resolves the workspace and ListAgents lists it",
			Covers: []string{
				agentpb.AgentService_GetAgent_FullMethodName,
				agentpb.AgentService_ListAgents_FullMethodName,
			},
			Run: caseAgentGetAndList,
		},
		Case{
			ID:       "memory-commit-all-sections",
			Category: CategoryMemory,
			Title:    "CommitMemory (log + 2 vectors + 2 nodes + 1 edge), atomically",
			Covers:   []string{agentpb.MemoryService_CommitMemory_FullMethodName},
			Run:      caseCommitAllSections,
		},
		Case{
			ID:       "memory-query-semantic-log",
			Category: CategoryMemory,
			Title:    "QueryMemory (semantic ranking + log recency), one read snapshot",
			Covers:   []string{agentpb.MemoryService_QueryMemory_FullMethodName},
			Run:      caseQuerySemanticLog,
		},
		Case{
			ID:       "memory-query-graph",
			Category: CategoryMemory,
			Title:    "QueryMemory graph traversal (paris -CAPITAL_OF-> ?)",
			Covers:   []string{agentpb.MemoryService_QueryMemory_FullMethodName},
			Run:      caseQueryGraph,
		},
		Case{
			ID:       "memory-commit-idempotent-graph",
			Category: CategoryMemory,
			Title:    "idempotent: re-commit the same nodes/edges -> 200",
			Covers:   []string{agentpb.MemoryService_CommitMemory_FullMethodName},
			Run:      caseCommitIdempotentGraph,
		},
		Case{
			ID:       "memory-log-append-only",
			Category: CategoryMemory,
			Title:    "append-only: re-commit an existing log step_id -> 409 Conflict",
			Covers:   []string{agentpb.MemoryService_CommitMemory_FullMethodName},
			Run:      caseLogAppendOnly,
		},
		Case{
			ID:       "memory-inspect-all-sections",
			Category: CategoryMemory,
			Title:    "InspectMemory (chunks + nodes + edges + log), one read timestamp",
			Covers:   []string{agentpb.MemoryService_InspectMemory_FullMethodName},
			Run:      caseInspectAllSections,
		},
		Case{
			ID:       "memory-inspect-paging",
			Category: CategoryMemory,
			Title:    "InspectMemory keyset paging: walk the chunk listing one row at a time",
			Covers:   []string{agentpb.MemoryService_InspectMemory_FullMethodName},
			Run:      caseInspectPaging,
		},
		Case{
			ID:       "memory-supersede-chunk",
			Category: CategoryMemory,
			Title:    "SupersedeChunk: the replacement is recalled, the passage stays readable",
			Covers: []string{
				agentpb.MemoryService_SupersedeChunk_FullMethodName,
				agentpb.MemoryService_QueryMemory_FullMethodName,
				agentpb.MemoryService_InspectMemory_FullMethodName,
			},
			Run: caseSupersedeChunk,
		},
		Case{
			ID:       "memory-supersede-edge",
			Category: CategoryMemory,
			Title:    "SupersedeEdge: valid-time reconstructs the old belief, transaction-time is independent",
			Covers: []string{
				agentpb.MemoryService_SupersedeEdge_FullMethodName,
				agentpb.MemoryService_QueryMemory_FullMethodName,
			},
			Run: caseSupersedeEdge,
		},
		Case{
			ID:       "memory-supersession-section",
			Category: CategoryMemory,
			Title:    "supersession as a commit section: one transaction retires a fact and records what follows",
			Covers: []string{
				agentpb.MemoryService_CommitMemory_FullMethodName,
				agentpb.MemoryService_InspectMemory_FullMethodName,
			},
			Run: caseSupersessionSection,
		},
		Case{
			ID:       "memory-supersession-section-refusals",
			Category: CategoryMemory,
			Title:    "supersession section refusals: unknown prior 404, reused replacement 409, cross-section id 400",
			Covers:   []string{agentpb.MemoryService_CommitMemory_FullMethodName},
			Run:      caseSupersessionRefusals,
		},
		Case{
			ID:       "memory-isolation-unowned-agent",
			Category: CategoryMemory,
			Title:    "isolation: query an unowned agent id -> 404 NotFound",
			Covers:   []string{agentpb.MemoryService_QueryMemory_FullMethodName},
			Run:      caseIsolationUnownedAgent,
		},
		Case{
			ID:       "memory-fusion-deferred",
			Category: CategoryMemory,
			Title:    "deferred: link=true -> 501 Unimplemented",
			Covers:   []string{agentpb.MemoryService_QueryMemory_FullMethodName},
			Run:      caseFusionDeferred,
		},
		Case{
			ID:       "scope-create-subject",
			Category: CategoryMemory,
			Title:    "scopes: create a subject scope beside the agent",
			Covers: []string{
				agentpb.ScopeService_CreateScope_FullMethodName,
				agentpb.ScopeService_DeleteScope_FullMethodName,
			},
			Run: caseCreateSubjectScope,
		},
		Case{
			ID:       "scope-get-both-kinds",
			Category: CategoryMemory,
			Title:    "GetScope resolves a scope of either kind, and the kind round-trips",
			Covers:   []string{agentpb.ScopeService_GetScope_FullMethodName},
			Run:      caseGetScopeBothKinds,
		},
		Case{
			ID:       "scope-target-commit",
			Category: CategoryMemory,
			Title:    "scopes: commit to the subject via target_scope",
			Covers:   []string{agentpb.MemoryService_CommitMemory_FullMethodName},
			Run:      caseTargetScopeCommit,
		},
		Case{
			ID:       "scope-multi-coresident",
			Category: CategoryMemory,
			Title:    "scopes: a co-resident multi-scope query spans both scopes",
			Covers:   []string{agentpb.MemoryService_QueryMemory_FullMethodName},
			Run:      caseMultiScopeCoResident,
		},
		Case{
			ID:       "scope-cross-region-refused",
			Category: CategoryMemory,
			Title:    "scopes: a cross-region subject is refused, naming the mismatch",
			Covers: []string{
				agentpb.ScopeService_CreateScope_FullMethodName,
				agentpb.MemoryService_QueryMemory_FullMethodName,
			},
			Precondition: preSecondRegion,
			Run:          caseCrossRegionRefused,
		},
		Case{
			ID:       "scope-subject-only-key",
			Category: CategoryMemory,
			Title:    "scopes: a SUBJECT-ONLY key reaches the subject scope and no agent workspace",
			Covers: []string{
				authpb.AuthService_CreateApiKey_FullMethodName,
				authpb.AuthService_RevokeApiKey_FullMethodName,
				agentpb.MemoryService_QueryMemory_FullMethodName,
				agentpb.MemoryService_CommitMemory_FullMethodName,
				agentpb.ScopeService_ListScopes_FullMethodName,
			},
			Precondition: preCanMintKey,
			Run:          caseSubjectOnlyKey,
		},
		Case{
			ID:       "scope-existence-refusal-pair",
			Category: CategoryMemory,
			Title:    "scopes: GetScope answers an unreachable scope and an absent id identically",
			Covers: []string{
				agentpb.ScopeService_GetScope_FullMethodName,
				authpb.AuthService_CreateApiKey_FullMethodName,
				authpb.AuthService_RevokeApiKey_FullMethodName,
			},
			Precondition: preCanMintKey,
			Run:          caseScopeExistenceRefusalPair,
		},
		Case{
			ID:       "dataset-reach-existence",
			Category: CategoryMemory,
			Title:    "datasets: an existing dataset no selector reaches is answered as an absent one",
			Covers: []string{
				datastorepb.DatasetService_ListDatasets_FullMethodName,
				datastorepb.DatasetService_GetDataset_FullMethodName,
			},
			Precondition: preDatasetReach,
			Run:          caseDatasetReach,
		},
	)
}

// -- fixtures ---------------------------------------------------------------

// memAgent is the run's agent workspace, spawned on first use and deleted after
// the last case. Its id is named under the run, so a run against a database still
// holding a previous run's leftovers neither collides with them nor reads them.
func memAgent(ctx context.Context, e *Env) (*agentpb.AgentInstance, error) {
	v, err := e.Once(ctx, fixtureAgent, func(ctx context.Context) (any, error) {
		id := e.Name("agent")
		var resp agentpb.CreateAgentResponse
		if _, err := e.Client.Do(ctx, http.MethodPost, AgentsPath, &agentpb.CreateAgentRequest{
			AgentInstanceId: id,
			AgentName:       "wire-smoke",
			Region:          e.Cfg.Region,
		}, &resp); err != nil {
			return nil, Fail("CreateAgent", err)
		}
		// Registered only after a successful spawn, so a create failure never tries
		// to delete a non-existent agent.
		e.DeferRun("agent "+id, func(ctx context.Context) error {
			var r agentpb.DeleteAgentResponse
			if _, err := e.Client.Do(ctx, http.MethodDelete, AgentPath(id), nil, &r); err != nil {
				return err
			}
			return nil
		})
		return resp.GetAgent(), nil
	})
	if err != nil {
		return nil, err
	}
	return v.(*agentpb.AgentInstance), nil
}

// memAgentID is the run's agent workspace id.
func memAgentID(ctx context.Context, e *Env) (string, error) {
	a, err := memAgent(ctx, e)
	if err != nil {
		return "", err
	}
	return a.GetAgentInstanceId(), nil
}

// memSubject is the run's subject scope, created beside the agent. Kind SUBJECT
// is what makes the co-residency and namespace cases mean anything: it is the
// same table under a different ScopeKind, and the kind is what decides which
// selector namespace governs it.
func memSubject(ctx context.Context, e *Env) (*agentpb.MemoryScope, error) {
	v, err := e.Once(ctx, fixtureSubject, func(ctx context.Context) (any, error) {
		id := e.Name("subject")
		var resp agentpb.CreateScopeResponse
		st, err := e.Client.Do(ctx, http.MethodPost, ScopesPath, &agentpb.CreateScopeRequest{
			ScopeId:   id,
			ScopeName: "wire-smoke subject",
			Kind:      agentpb.ScopeKind_SCOPE_KIND_SUBJECT,
			Region:    e.Cfg.Region,
		}, &resp)
		if st == http.StatusNotFound {
			return nil, fmt.Errorf("FAIL: POST /v1/scopes returned 404, so the fleet is not serving ScopeService yet.\n\n" +
				"    Roll out a binary carrying add-memory-scopes phase 2 first. The\n" +
				"    control-plane migration is a prerequisite of that deploy, not of this test.")
		}
		if st == http.StatusForbidden {
			return nil, fmt.Errorf("FAIL: creating a subject scope was refused (HTTP 403).\n\n" +
				"    Creating one needs SUBJECT reach, which is a separate selector\n" +
				"    namespace from agent reach and is EMPTY by default on every role and\n" +
				"    key. A root or admin JWT has blanket reach in all namespaces; an API\n" +
				"    key needs subject_selectors set explicitly.")
		}
		if err != nil {
			return nil, Fail("CreateScope(subject)", err)
		}
		e.DeferRun("scope "+id, func(ctx context.Context) error {
			var r agentpb.DeleteScopeResponse
			if _, err := e.Client.Do(ctx, http.MethodDelete, ScopePath(id), nil, &r); err != nil {
				return err
			}
			return nil
		})
		return resp.GetScope(), nil
	})
	if err != nil {
		return nil, err
	}
	return v.(*agentpb.MemoryScope), nil
}

// memRegionB resolves the second region for the cross-region case, against the
// region the SUBJECT SCOPE resolved to rather than the --region flag. Those
// differ whenever --region is empty, which is the common invocation: the server's
// default is not knowable until a scope comes back, and picking before then
// reliably chose the default itself and skipped the case.
func memRegionB(ctx context.Context, e *Env) (string, error) {
	v, err := e.Once(ctx, fixtureRegionB, func(ctx context.Context) (any, error) {
		subj, err := memSubject(ctx, e)
		if err != nil {
			return "", err
		}
		picked, err := e.PickSecondRegion(ctx, subj.GetRegion())
		if err != nil {
			return "", err
		}
		// Named, because which region was chosen is what a cross-region failure has
		// to be read against, and the auto-pick follows the fleet rather than a flag.
		if picked != "" && e.Cfg.RegionB == "" {
			Note(fmt.Sprintf("cross-region: using %s (auto-picked from %s)", picked, LocationsPath))
		}
		return picked, nil
	})
	if err != nil {
		return "", err
	}
	return v.(string), nil
}

// -- preconditions ----------------------------------------------------------

// preCanMintKey skips a case that has to mint a narrow credential when the run
// itself is authenticated with an API key: iam.apikeys:create is
// management-class, and no key may hold it.
func preCanMintKey(_ context.Context, e *Env) (bool, string) {
	if e.Client.IsAPIKey() {
		return true, "this run is authenticated with an API key, and a key cannot mint one"
	}
	return false, ""
}

// preSecondRegion skips the cross-region case when the deployment has no second
// region that could host a memory scope. A fixture it cannot build is NOT a skip:
// it returns false so the body fails with the real error.
func preSecondRegion(ctx context.Context, e *Env) (bool, string) {
	subj, err := memSubject(ctx, e)
	if err != nil {
		return false, ""
	}
	regionB, err := memRegionB(ctx, e)
	if err != nil {
		return false, ""
	}
	switch {
	case regionB == "":
		return true, "the fleet advertises no second agent location (pass --region-b)"
	case regionB == subj.GetRegion():
		// Only reachable when --region-b was passed explicitly and names the subject
		// scope's own region; the auto-pick excludes it by construction.
		return true, fmt.Sprintf("--region-b %s is the subject scope's own region", regionB)
	}
	return false, ""
}

// preDatasetReach skips the dataset existence case when the run cannot mint a
// key, or when the enterprise holds no dataset. The second is not a pass: the
// assertion needs a dataset that EXISTS, and saying so is better than reporting a
// green run that checked nothing.
func preDatasetReach(ctx context.Context, e *Env) (bool, string) {
	if skip, reason := preCanMintKey(ctx, e); skip {
		return true, reason
	}
	id, err := anyExistingDataset(ctx, e)
	if err != nil {
		return false, ""
	}
	if id == "" {
		return true, "this enterprise holds no dataset, so there is no existing-but-unreachable one to probe"
	}
	return false, ""
}

// -- cases ------------------------------------------------------------------

func caseAgentSpawn(ctx context.Context, e *Env) error {
	a, err := memAgent(ctx, e)
	if err != nil {
		return err
	}
	OK(fmt.Sprintf("agent created: id=%s status=%s region=%s",
		a.GetAgentInstanceId(), a.GetStatus(), a.GetRegion()))
	return nil
}

// caseCommitAllSections commits one of every section in a single atomic call, and
// asserts the receipt's row counts.
func caseCommitAllSections(ctx context.Context, e *Env) error {
	agentID, err := memAgentID(ctx, e)
	if err != nil {
		return err
	}
	vecs := []*agentpb.VectorChunk{
		{ChunkId: "paris", RawContent: "The capital of France is Paris."},
		{ChunkId: "berlin", RawContent: "The capital of Germany is Berlin."},
	}
	if e.Cfg.Dim > 0 {
		// Bring-your-own-vector: deterministic width-N synthetic embeddings
		// (distinct seeds → distinct directions), so no Vertex endpoint is needed.
		vecs[0].Embedding = syntheticEmbedding(e.Cfg.Dim, 1)
		vecs[1].Embedding = syntheticEmbedding(e.Cfg.Dim, 2)
	}
	var receipt agentpb.CommitMemoryResponse
	if _, err := e.Client.Do(ctx, http.MethodPost, MemoryPath(agentID, "commit"), &agentpb.CommitMemoryRequest{
		AgentInstanceId: agentID,
		Log: &agentpb.ExecutionLogStep{
			StepId:         "step-1",
			ThoughtProcess: "wire-smoke: exercising memory:commit over the proxy",
			ToolUsed:       "wire-smoke",
			ToolInput:      "{}",
			ToolOutput:     "ok",
		},
		Vectors: vecs,
		Graph:   parisGraph(),
	}, &receipt); err != nil {
		return Fail("CommitMemory", err)
	}
	Printf("  commit ts=%s log=%d vec=%d nodes=%d edges=%d\n",
		tsfmt(receipt.GetCommitTimestamp()),
		receipt.GetExecutionLogRows(), receipt.GetVectorRows(), receipt.GetGraphNodeRows(), receipt.GetGraphEdgeRows())
	if receipt.GetExecutionLogRows() != 1 || receipt.GetVectorRows() != 2 || receipt.GetGraphNodeRows() != 2 || receipt.GetGraphEdgeRows() != 1 {
		return fmt.Errorf("FAIL: commit row counts unexpected (want log=1 vec=2 nodes=2 edges=1)")
	}
	OK("commit row counts match")
	return nil
}

func caseQuerySemanticLog(ctx context.Context, e *Env) error {
	agentID, err := memAgentID(ctx, e)
	if err != nil {
		return err
	}
	var resp agentpb.QueryMemoryResponse
	if _, err := e.Client.Do(ctx, http.MethodPost, MemoryPath(agentID, "query"), &agentpb.QueryMemoryRequest{
		AgentInstanceId: agentID,
		Semantic:        semanticQuery(e),
		Log:             &agentpb.LogQuery{Limit: 10},
	}, &resp); err != nil {
		return Fail("QueryMemory", err)
	}
	matches := resp.GetSemantic().GetMatches()
	steps := resp.GetLog().GetSteps()
	Printf("  read ts=%s semantic_hits=%d log_rows=%d\n",
		tsfmt(resp.GetReadTimestamp()), len(matches), len(steps))
	if len(matches) < 2 {
		return fmt.Errorf("FAIL: expected >=2 semantic hits, got %d", len(matches))
	}
	if matches[0].GetChunkId() != "paris" {
		return fmt.Errorf("FAIL: nearest chunk is %q (distance=%v), want paris", matches[0].GetChunkId(), matches[0].GetDistance())
	}
	if len(steps) < 1 || steps[0].GetStepId() != "step-1" {
		return fmt.Errorf("FAIL: log recency did not return step-1 (got %d rows)", len(steps))
	}
	Printf("  nearest=%s distance=%.6f\n", matches[0].GetChunkId(), matches[0].GetDistance())
	OK("semantic ranking + log recency verified")
	return nil
}

// caseQueryGraph drives the structured graph traversal, whose GQL is built
// server-side and tenant-clamped: start at paris, hop CAPITAL_OF outgoing, expect
// to reach france.
func caseQueryGraph(ctx context.Context, e *Env) error {
	agentID, err := memAgentID(ctx, e)
	if err != nil {
		return err
	}
	var resp agentpb.QueryMemoryResponse
	if _, err := e.Client.Do(ctx, http.MethodPost, MemoryPath(agentID, "query"),
		&agentpb.QueryMemoryRequest{AgentInstanceId: agentID, Graph: capitalOfQuery()}, &resp); err != nil {
		return Fail("QueryMemory(graph)", err)
	}
	rows := resp.GetGraph().GetRows()
	Printf("  graph_rows=%d\n", len(rows))
	if len(rows) < 1 {
		return fmt.Errorf("FAIL: expected >=1 graph row, got %d", len(rows))
	}
	if got := rows[0].GetFields()["n1_id"].GetStringValue(); got != "france" {
		return fmt.Errorf("FAIL: traversal reached %q, want france", got)
	}
	OK("graph traversal reached france")
	return nil
}

// caseCommitIdempotentGraph re-sends the SAME node/edge ids, which must succeed
// (create-or-replace) where the old insert-only path would have failed the whole
// commit. Graph-only (no log) so the append-only log does not collide.
func caseCommitIdempotentGraph(ctx context.Context, e *Env) error {
	agentID, err := memAgentID(ctx, e)
	if err != nil {
		return err
	}
	var recommit agentpb.CommitMemoryResponse
	if _, err := e.Client.Do(ctx, http.MethodPost, MemoryPath(agentID, "commit"), &agentpb.CommitMemoryRequest{
		AgentInstanceId: agentID,
		Graph:           parisGraph(),
	}, &recommit); err != nil {
		return Fail("CommitMemory(idempotent graph re-commit)", err)
	}
	if recommit.GetGraphNodeRows() != 2 || recommit.GetGraphEdgeRows() != 1 {
		return fmt.Errorf("FAIL: idempotent re-commit counts unexpected (want nodes=2 edges=1), got nodes=%d edges=%d",
			recommit.GetGraphNodeRows(), recommit.GetGraphEdgeRows())
	}
	OK("graph nodes/edges re-committed idempotently")
	return nil
}

// caseLogAppendOnly asserts the execution log is append-only: re-committing an
// existing step_id is a clean 409 Conflict (AlreadyExists), not a 500 Internal.
func caseLogAppendOnly(ctx context.Context, e *Env) error {
	agentID, err := memAgentID(ctx, e)
	if err != nil {
		return err
	}
	dupStatus, _ := e.Client.Do(ctx, http.MethodPost, MemoryPath(agentID, "commit"),
		&agentpb.CommitMemoryRequest{
			AgentInstanceId: agentID,
			Log:             &agentpb.ExecutionLogStep{StepId: "step-1", ThoughtProcess: "dup"},
		}, nil)
	if dupStatus != http.StatusConflict {
		return fmt.Errorf("FAIL: duplicate log step_id returned HTTP %d, want 409 Conflict", dupStatus)
	}
	OK("duplicate log step_id is 409 Conflict")
	return nil
}

// caseIsolationUnownedAgent asserts wire-level isolation: memory:query for an
// agent id the caller does not own resolves as NotFound (the RPC resolves the
// agent before any data-plane access), so one tenant cannot address another's
// slice. The gateway maps NotFound to HTTP 404.
func caseIsolationUnownedAgent(ctx context.Context, e *Env) error {
	gotStatus, _ := e.Client.Do(ctx, http.MethodPost, MemoryPath(uuid.NewString(), "query"),
		&agentpb.QueryMemoryRequest{Log: &agentpb.LogQuery{Limit: 1}}, nil)
	if gotStatus != http.StatusNotFound {
		return fmt.Errorf("FAIL: unowned agent id returned HTTP %d, want 404 NotFound", gotStatus)
	}
	OK("unowned agent id is 404 NotFound")
	return nil
}

// caseFusionDeferred asserts the cross-section link is a CLEAN Unimplemented over
// the wire, never a silent drop of the link. Fusion is Level B, owned by
// add-memory-linkage. The gateway maps Unimplemented to HTTP 501.
func caseFusionDeferred(ctx context.Context, e *Env) error {
	agentID, err := memAgentID(ctx, e)
	if err != nil {
		return err
	}
	gotStatus, _ := e.Client.Do(ctx, http.MethodPost, MemoryPath(agentID, "query"), &agentpb.QueryMemoryRequest{
		AgentInstanceId: agentID,
		Semantic:        semanticQuery(e),
		Graph:           capitalOfQuery(),
		Link:            true,
	}, nil)
	if gotStatus != http.StatusNotImplemented {
		return fmt.Errorf("FAIL: link=true returned HTTP %d, want 501 Unimplemented", gotStatus)
	}
	OK("fusion cleanly 501 Unimplemented")
	return nil
}

func caseCreateSubjectScope(ctx context.Context, e *Env) error {
	subj, err := memSubject(ctx, e)
	if err != nil {
		return err
	}
	if subj.GetKind() != agentpb.ScopeKind_SCOPE_KIND_SUBJECT {
		return fmt.Errorf("FAIL: created scope reports kind %v, want SUBJECT", subj.GetKind())
	}
	OK(fmt.Sprintf("subject scope created: id=%s region=%s", subj.GetScopeId(), subj.GetRegion()))
	return nil
}

// caseTargetScopeCommit commits to the subject THROUGH THE AGENT'S ROUTE, using
// target_scope. That exercises the body-field redirect, which aclmw never sees
// and the handler must therefore authorize in the target's own namespace.
func caseTargetScopeCommit(ctx context.Context, e *Env) error {
	agentID, err := memAgentID(ctx, e)
	if err != nil {
		return err
	}
	subj, err := memSubject(ctx, e)
	if err != nil {
		return err
	}
	subjectID := subj.GetScopeId()

	var receipt agentpb.CommitMemoryResponse
	if _, err := e.Client.Do(ctx, http.MethodPost, MemoryPath(agentID, "commit"), &agentpb.CommitMemoryRequest{
		AgentInstanceId: agentID,
		TargetScope:     subjectID,
		Log:             &agentpb.ExecutionLogStep{StepId: "subj-step", ThoughtProcess: "recorded about the subject"},
	}, &receipt); err != nil {
		return Fail("CommitMemory(target_scope)", err)
	}
	if got := receipt.GetScopeId(); got != subjectID {
		return fmt.Errorf("FAIL: the receipt names scope %q, want the target %q", got, subjectID)
	}
	OK("commit redirected to the subject, and the receipt names it")
	return nil
}

// caseMultiScopeCoResident is THE POSITIVE CONTROL for the cross-region refusal:
// a same-region subject in additional_scopes must SUCCEED, so the refusal that
// follows is provably about residency rather than about multi-scope being broken.
func caseMultiScopeCoResident(ctx context.Context, e *Env) error {
	agentID, err := memAgentID(ctx, e)
	if err != nil {
		return err
	}
	subj, err := memSubject(ctx, e)
	if err != nil {
		return err
	}
	var resp agentpb.QueryMemoryResponse
	if _, err := e.Client.Do(ctx, http.MethodPost, MemoryPath(agentID, "query"), &agentpb.QueryMemoryRequest{
		AgentInstanceId:  agentID,
		AdditionalScopes: []string{subj.GetScopeId()},
		Log:              &agentpb.LogQuery{Limit: 20},
	}, &resp); err != nil {
		return Fail("QueryMemory(multi-scope, co-resident)", err)
	}
	seen := map[string]bool{}
	for _, stp := range resp.GetLog().GetSteps() {
		if stp.GetScopeId() == "" {
			return fmt.Errorf("FAIL: log step %q came back with no scope_id", stp.GetStepId())
		}
		seen[stp.GetScopeId()] = true
	}
	if !seen[agentID] || !seen[subj.GetScopeId()] {
		return fmt.Errorf("FAIL: the co-resident union spans %v, want both the agent and the subject", keysOfSet(seen))
	}
	OK("co-resident multi-scope query spans both scopes, each item naming its origin")
	return nil
}

// caseCrossRegionRefused is THE CASE ITSELF: a subject homed in ANOTHER region
// cannot be combined, because two databases cannot share a read snapshot.
func caseCrossRegionRefused(ctx context.Context, e *Env) error {
	agentID, err := memAgentID(ctx, e)
	if err != nil {
		return err
	}
	subj, err := memSubject(ctx, e)
	if err != nil {
		return err
	}
	regionB, err := memRegionB(ctx, e)
	if err != nil {
		return err
	}
	subjRegion := subj.GetRegion()

	remoteID := e.Name("remote-subject")
	var remoteResp agentpb.CreateScopeResponse
	if _, err := e.Client.Do(ctx, http.MethodPost, ScopesPath, &agentpb.CreateScopeRequest{
		ScopeId: remoteID,
		Kind:    agentpb.ScopeKind_SCOPE_KIND_SUBJECT,
		Region:  regionB,
	}, &remoteResp); err != nil {
		return Fail("CreateScope(remote subject)", err)
	}
	e.Defer("scope "+remoteID, func(ctx context.Context) error {
		var r agentpb.DeleteScopeResponse
		_, err := e.Client.Do(ctx, http.MethodDelete, ScopePath(remoteID), nil, &r)
		return err
	})
	if got := remoteResp.GetScope().GetRegion(); got != regionB {
		return fmt.Errorf("FAIL: the remote subject reports region %q, want %q", got, regionB)
	}
	if remoteResp.GetScope().GetRegion() == subjRegion {
		return fmt.Errorf("FAIL: --region-b %q resolved to the same region as the subject scope (%q), "+
			"so this run cannot exercise co-residency", regionB, subjRegion)
	}

	// FailedPrecondition maps to HTTP 400 through the gateway.
	code, cerr := e.Client.Do(ctx, http.MethodPost, MemoryPath(agentID, "query"), &agentpb.QueryMemoryRequest{
		AgentInstanceId:  agentID,
		AdditionalScopes: []string{remoteID},
		Log:              &agentpb.LogQuery{Limit: 5},
	}, nil)
	if cerr == nil {
		return fmt.Errorf("FAIL: a query combining %s (%s) with %s (%s) SUCCEEDED; "+
			"two databases cannot share a read snapshot, so it must be refused",
			agentID, subjRegion, remoteID, regionB)
	}
	if code != http.StatusBadRequest {
		return fmt.Errorf("FAIL: cross-region multi-scope query returned HTTP %d, want 400 (FailedPrecondition): %v", code, cerr)
	}
	// The message has to be actionable: which scope, and which regions.
	msg := cerr.Error()
	for _, want := range []string{remoteID, regionB} {
		if !strings.Contains(msg, want) {
			return fmt.Errorf("FAIL: the refusal does not name %q, so a caller cannot tell what to fix: %s", want, msg)
		}
	}
	OK("cross-region combination refused with 400, naming the scope and its region")

	// And the remote subject is still readable ON ITS OWN: co-residency constrains
	// COMBINING scopes, never reaching one.
	var soloResp agentpb.QueryMemoryResponse
	if _, err := e.Client.Do(ctx, http.MethodPost, ScopeMemoryPath(remoteID, "query"), &agentpb.QueryMemoryRequest{
		ScopeId: remoteID,
		Log:     &agentpb.LogQuery{Limit: 5},
	}, &soloResp); err != nil {
		return Fail("QueryMemory(remote subject alone)", err)
	}
	OK("the remote subject is still queryable on its own, before it is deleted")
	return nil
}

// caseSubjectOnlyKey is THE CASE THAT WOULD HAVE CAUGHT
// fix-scope-namespace-admission, and did not exist when that defect shipped.
//
// Every other scope case reaches a subject scope through a path that was already
// correct: creating it, committing via target_scope, and combining it with
// another scope. None of them is the SINGLE-SCOPE path, which resolved the
// governing namespace nowhere and admitted every request against the caller's
// AGENT selectors. And every one of them runs under the run's own credential,
// whose reach is normally blanket, so a blanket caller passes them whether the
// namespace was resolved or assumed.
//
// Both halves are needed to see it: one scope, and a credential whose reach is
// confined to the namespace under test. The case mints that credential itself,
// because the property under test is about a NARROW one and the run's token is
// normally the widest one an enterprise has.
func caseSubjectOnlyKey(ctx context.Context, e *Env) error {
	agentID, err := memAgentID(ctx, e)
	if err != nil {
		return err
	}
	subj, err := memSubject(ctx, e)
	if err != nil {
		return err
	}
	subjectID := subj.GetScopeId()

	minted, err := e.MintKey(ctx, &authpb.CreateApiKeyRequest{
		Label: "subject-only",
		// Reach in ONE namespace, over exactly the scope under test. No agent
		// selectors: an agent-side grant would make a pass meaningless, since the
		// defect this guards against admitted subject requests against agent reach.
		SubjectSelectors: []string{subjectID},
	})
	if err != nil {
		return err
	}
	if sels := minted.Key.GetSubjectSelectors(); len(sels) != 1 || sels[0] != subjectID {
		return fmt.Errorf("FAIL: the minted key reports subject reach %v, want [%s]; the case would prove nothing", sels, subjectID)
	}
	if sels := minted.Key.GetAgentSelectors(); len(sels) != 0 {
		return fmt.Errorf("FAIL: the minted key carries agent reach %v; it must reach NO agent for this case to mean anything", sels)
	}
	scoped := minted.Client

	// THE ASSERTION. One scope named, on the scope-addressed route, with reach only
	// in the namespace its kind selects.
	var readBack agentpb.QueryMemoryResponse
	if _, err := scoped.Do(ctx, http.MethodPost, ScopeMemoryPath(subjectID, "query"), &agentpb.QueryMemoryRequest{
		ScopeId: subjectID,
		Log:     &agentpb.LogQuery{Limit: 5},
	}, &readBack); err != nil {
		return fmt.Errorf("FAIL: a key holding subject reach over %s cannot READ it on the single-scope path: %w\n\n"+
			"    That is the fix-scope-namespace-admission defect: the handler admitted the route\n"+
			"    scope in the AGENT namespace whatever its kind, so subject reach reached nothing.", subjectID, err)
	}
	// The write half, which takes the same admission through the commit path.
	var wrote agentpb.CommitMemoryResponse
	if _, err := scoped.Do(ctx, http.MethodPost, ScopeMemoryPath(subjectID, "commit"), &agentpb.CommitMemoryRequest{
		ScopeId: subjectID,
		Log:     &agentpb.ExecutionLogStep{StepId: "subject-only-key", ThoughtProcess: "written by a credential with subject reach alone"},
	}, &wrote); err != nil {
		return fmt.Errorf("FAIL: a key holding subject reach over %s cannot WRITE it on the single-scope path: %w", subjectID, err)
	}
	if got := wrote.GetScopeId(); got != subjectID {
		return fmt.Errorf("FAIL: the receipt names scope %q, want %q", got, subjectID)
	}
	OK("a subject-only key reads and writes the subject scope, one scope at a time")

	// THE OTHER DIRECTION, which is what keeps the case from passing for the wrong
	// reason: the same key must NOT reach the agent workspace beside it. A fix that
	// admitted everything would satisfy the half above and fail here.
	code, err := scoped.Do(ctx, http.MethodPost, MemoryPath(agentID, "query"), &agentpb.QueryMemoryRequest{
		AgentInstanceId: agentID,
		Log:             &agentpb.LogQuery{Limit: 5},
	}, nil)
	if err == nil {
		return fmt.Errorf("FAIL: a key with subject reach and NO agent reach queried agent %s successfully; "+
			"the namespaces are supposed to be independent", agentID)
	}
	// A reach refusal is answered as the resource's own NOT-FOUND
	// (fix-scope-existence-disclosure), so 404 is the expected status and 403 here
	// would be the regression: it would tell a caller holding no agent reach that an
	// agent workspace by that id exists. What this case guards is unchanged and is
	// asserted by the err != nil above: the key does not reach the workspace.
	if code != http.StatusNotFound {
		return fmt.Errorf("FAIL: the subject-only key on an agent workspace returned HTTP %d, want 404 "+
			"(a reach refusal must be indistinguishable from an unknown id): %v", code, err)
	}
	// And the other half of indistinguishable: an id that does not exist AT ALL must
	// answer the same way. Asserting the status alone would pass while the message
	// enumerated, so both are compared.
	absentID := e.Name("no-such-scope")
	absentCode, absentErr := scoped.Do(ctx, http.MethodPost, MemoryPath(absentID, "query"),
		&agentpb.QueryMemoryRequest{AgentInstanceId: absentID, Log: &agentpb.LogQuery{Limit: 5}}, nil)
	if absentErr == nil {
		return fmt.Errorf("FAIL: querying a scope that does not exist succeeded")
	}
	if absentCode != code {
		return fmt.Errorf("FAIL: an unreachable agent workspace answered HTTP %d while an absent id answered "+
			"HTTP %d; the pair enumerates which ids are real", code, absentCode)
	}
	if got, want := RefusalMessage(absentErr), RefusalMessage(err); got != want {
		return fmt.Errorf("FAIL: an unreachable workspace and an absent id differ by MESSAGE, so the pair "+
			"still enumerates: unreachable=%q absent=%q", want, got)
	}
	// THE DESTROY VERB, because closing the read alone would have looked like a fix:
	// a prober who can ask "does this exist?" with DELETE needs no GET. Nothing is
	// destroyed by either call, which is the point of both being refusals.
	delCode, delErr := scoped.Do(ctx, http.MethodDelete, ScopePath(agentID), nil, nil)
	if delErr == nil {
		return fmt.Errorf("FAIL: a key with no agent reach destroyed agent workspace %s", agentID)
	}
	absentDelCode, absentDelErr := scoped.Do(ctx, http.MethodDelete, ScopePath(absentID), nil, nil)
	if absentDelErr == nil {
		return fmt.Errorf("FAIL: destroying a scope that does not exist succeeded")
	}
	if delCode != absentDelCode || RefusalMessage(delErr) != RefusalMessage(absentDelErr) {
		return fmt.Errorf("FAIL: destroy tells an unreachable scope from an absent one "+
			"(unreachable HTTP %d %q, absent HTTP %d %q), so the oracle survives on another verb",
			delCode, RefusalMessage(delErr), absentDelCode, RefusalMessage(absentDelErr))
	}
	if delCode != http.StatusNotFound {
		return fmt.Errorf("FAIL: destroy of an unreachable scope returned HTTP %d, want 404", delCode)
	}
	OK("the same key reaches no agent workspace, and neither read nor destroy tells it from an unknown id")

	// THE LISTING, which is a different enforcement point from everything above. A
	// named scope is GATED (aclmw resolves the kind and refuses); a listing names no
	// scope and cannot be gated, so it FILTERS inside its own query. The two were
	// wrong in the same way for the same reason, and were fixed separately:
	// fix-scope-namespace-admission closed the gate, fix-scope-listing-namespace
	// closed the filter.
	Step("scopes: the listing filter resolves each row's namespace from its kind")
	subjOnlyIDs, err := listScopeIDs(ctx, scoped, agentpb.ScopeKind_SCOPE_KIND_UNSPECIFIED)
	if err != nil {
		return err
	}
	if !contains(subjOnlyIDs, subjectID) {
		return fmt.Errorf("FAIL: a key holding subject reach over %s does not see it in /v1/scopes (saw %v).\n\n"+
			"    That is the fix-scope-listing-namespace defect: the listing matched every\n"+
			"    row against the caller's AGENT selectors, so a credential holding subject\n"+
			"    reach alone listed nothing at all.", subjectID, subjOnlyIDs)
	}
	if contains(subjOnlyIDs, agentID) {
		return fmt.Errorf("FAIL: the subject-only key listed agent workspace %s; the namespaces are independent", agentID)
	}
	OK("the subject-only key lists the subject scope and no agent workspace")

	// THE COUNTER-CASE, and the reason this cannot pass for the wrong reason. A fix
	// that simply widened the filter to the union of both namespaces would satisfy
	// every assertion above and fail this one.
	//
	// The key holds an AGENT-namespace selector that syntactically COVERS the subject
	// scope's id: the selector grammar is namespace-invariant, so "<subject-id>" is a
	// perfectly legal agent selector, and before the fix it listed the subject scope.
	// It also holds agent reach over the real workspace, so the case can tell "listed
	// nothing" apart from "listed the right thing".
	agentOnly, err := e.MintKey(ctx, &authpb.CreateApiKeyRequest{
		Label: "agent-only",
		// No subject selectors. The first entry is the workspace it legitimately
		// reaches; the second is the subject scope's own id, granted in the WRONG
		// namespace, which must therefore reveal nothing about it.
		AgentSelectors: []string{agentID, subjectID},
	})
	if err != nil {
		return err
	}
	if sels := agentOnly.Key.GetSubjectSelectors(); len(sels) != 0 {
		return fmt.Errorf("FAIL: the agent-only key carries subject reach %v; it must hold NONE for this case to mean anything", sels)
	}

	agentOnlyIDs, err := listScopeIDs(ctx, agentOnly.Client, agentpb.ScopeKind_SCOPE_KIND_UNSPECIFIED)
	if err != nil {
		return err
	}
	if contains(agentOnlyIDs, subjectID) {
		return fmt.Errorf("FAIL: a key holding an AGENT-namespace selector over %s listed that SUBJECT scope (saw %v).\n\n"+
			"    The selector grammar is namespace-invariant, so a grant cannot say which\n"+
			"    namespace it belongs to; only the scope's KIND decides which grant governs\n"+
			"    it. Agent reach must reveal nothing about a subject scope.", subjectID, agentOnlyIDs)
	}
	if !contains(agentOnlyIDs, agentID) {
		return fmt.Errorf("FAIL: the agent-only key does not list agent workspace %s (saw %v); the case would prove "+
			"nothing, since a listing that returns nothing at all also hides the subject scope", agentID, agentOnlyIDs)
	}
	OK("an agent-namespace grant over a subject id reveals no subject scope, and still lists the workspace")

	// And the kind filter is not a namespace switch: asking for subject scopes with
	// agent reach alone returns none, rather than the subject scopes those agent
	// selectors happen to match.
	agentAskingSubjects, err := listScopeIDs(ctx, agentOnly.Client, agentpb.ScopeKind_SCOPE_KIND_SUBJECT)
	if err != nil {
		return err
	}
	if len(agentAskingSubjects) != 0 {
		return fmt.Errorf("FAIL: agent reach asking for kind=SUBJECT listed %v; the kind filter narrows rows, "+
			"it does not change which namespace governs them", agentAskingSubjects)
	}
	OK("the kind filter narrows rows without changing the governing namespace")
	return nil
}

// caseDatasetReach covers the DATASET namespace's half of the existence contract
// (fix-scope-existence-disclosure).
//
// It is here rather than in an emulator test on purpose. The dataset namespace has
// no handler re-admission and, unlike the scope path, its enforcement never
// consults the catalog: the namespace comes from the request's shape, so the
// interceptor refuses knowing nothing about whether the dataset exists. That makes
// it the namespace where a missed conversion looks most like ordinary behavior, and
// the only place the whole chain (permission layer, selector layer, handler)
// answers as a real caller sees it is over the wire.
//
// The case needs no dataset of its own, deliberately: creating one costs schema DDL
// and a teardown, and an EXISTING dataset the key cannot reach proves the same
// thing. The key is minted with a dataset selector that matches nothing, so every
// dataset in the enterprise is an existing-but-unreachable one.
func caseDatasetReach(ctx context.Context, e *Env) error {
	existing, err := anyExistingDataset(ctx, e)
	if err != nil {
		return err
	}

	minted, err := e.MintKey(ctx, &authpb.CreateApiKeyRequest{
		Label: "dataset-unreachable",
		// The permission is granted so the PERMISSION layer passes and the selector
		// layer is what refuses. Without it the case would pass on a permission denial
		// and prove nothing about reach.
		Scopes: []string{string(authz.DatastoreDatasetsRead)},
		// A selector matching no dataset in the enterprise, so every existing dataset
		// is out of reach for this key.
		DatasetSelectors: []string{e.Name("no-such-dataset")},
	})
	if err != nil {
		return err
	}
	scoped := minted.Client

	unreachCode, unreachErr := scoped.Do(ctx, http.MethodGet, DatasetPath(existing), nil, nil)
	if unreachErr == nil {
		return fmt.Errorf("FAIL: a key whose dataset selectors match nothing read dataset %s", existing)
	}
	absentID := e.Name("absent-dataset")
	absentCode, absentErr := scoped.Do(ctx, http.MethodGet, DatasetPath(absentID), nil, nil)
	if absentErr == nil {
		return fmt.Errorf("FAIL: reading a dataset that does not exist succeeded")
	}
	if unreachCode != http.StatusNotFound {
		return fmt.Errorf("FAIL: an unreachable dataset returned HTTP %d, want 404: a 403 here tells a caller "+
			"holding no dataset reach that %s exists: %v", unreachCode, existing, unreachErr)
	}
	if unreachCode != absentCode || RefusalMessage(unreachErr) != RefusalMessage(absentErr) {
		return fmt.Errorf("FAIL: an unreachable dataset (HTTP %d %q) differs from an absent one (HTTP %d %q), "+
			"so dataset ids are enumerable", unreachCode, RefusalMessage(unreachErr), absentCode, RefusalMessage(absentErr))
	}
	OK("an existing dataset out of reach is indistinguishable from one that does not exist")
	return nil
}

// -- shared request shapes and helpers --------------------------------------

// semanticQuery is the run's semantic query: managed embedding by default,
// bring-your-own-vector under --dim, where the vector equals the "paris" chunk's
// so that chunk is its own nearest neighbour.
func semanticQuery(e *Env) *agentpb.SemanticQuery {
	sem := &agentpb.SemanticQuery{Limit: 10}
	if e.Cfg.Dim > 0 {
		sem.Embedding = syntheticEmbedding(e.Cfg.Dim, 1)
		return sem
	}
	sem.QueryText = "What is the capital of France?"
	return sem
}

// parisGraph is the two nodes and one edge the commit cases write. It is rebuilt
// per call rather than shared, because a proto message handed to two requests is
// a value two goroutines could touch and a field one call could mutate.
func parisGraph() *agentpb.GraphWrite {
	return &agentpb.GraphWrite{
		Nodes: []*agentpb.GraphNode{
			{NodeId: "paris", Label: "City"},
			{NodeId: "france", Label: "Country"},
		},
		Edges: []*agentpb.GraphEdge{
			{EdgeId: "cap-1", SourceNodeId: "paris", TargetNodeId: "france", RelationshipType: "CAPITAL_OF"},
		},
	}
}

// capitalOfQuery starts at paris and hops CAPITAL_OF outgoing.
func capitalOfQuery() *agentpb.GraphQuery {
	return &agentpb.GraphQuery{
		Start: &agentpb.GraphNodeMatch{
			Filters: []*agentpb.PropertyFilter{{Key: "NodeId", Value: structpb.NewStringValue("paris")}},
		},
		Steps: []*agentpb.GraphStep{{
			RelationshipType: "CAPITAL_OF",
			Direction:        agentpb.GraphDirection_GRAPH_DIRECTION_OUTGOING,
			Node:             &agentpb.GraphNodeMatch{},
		}},
		Limit: 10,
	}
}

// listScopeIDs walks /v1/scopes to exhaustion and returns the ids it saw,
// optionally narrowed to one kind. Paging to the end matters: a defect that
// dropped a scope from the first page but not the second would otherwise read as
// absence.
func listScopeIDs(ctx context.Context, c *Client, kind agentpb.ScopeKind) ([]string, error) {
	var out []string
	token := ""
	for i := 0; ; i++ {
		q := url.Values{}
		q.Set("page_size", "50")
		if token != "" {
			q.Set("page_token", token)
		}
		if kind != agentpb.ScopeKind_SCOPE_KIND_UNSPECIFIED {
			q.Set("kind", kind.String())
		}
		var page agentpb.ListScopesResponse
		if _, err := c.Do(ctx, http.MethodGet, ScopesPath+"?"+q.Encode(), nil, &page); err != nil {
			return nil, Fail("ListScopes", err)
		}
		for _, s := range page.GetScopes() {
			out = append(out, s.GetScopeId())
		}
		token = page.GetNextPageToken()
		if token == "" {
			return out, nil
		}
		if i > 50 {
			return nil, fmt.Errorf("FAIL: ListScopes pagination did not terminate after %d pages", i)
		}
	}
}

// anyExistingDataset is one dataset id the enterprise already holds, or "" when it
// holds none. Memoized, because the precondition and the case body both ask.
func anyExistingDataset(ctx context.Context, e *Env) (string, error) {
	v, err := e.Once(ctx, "memory.existing-dataset", func(ctx context.Context) (any, error) {
		var listed datastorepb.ListDatasetsResponse
		if _, err := e.Client.Do(ctx, http.MethodGet, DatasetsPath, nil, &listed); err != nil {
			return "", Fail("ListDatasets", err)
		}
		if len(listed.GetDatasets()) == 0 {
			return "", nil
		}
		return listed.GetDatasets()[0].GetDatasetId(), nil
	})
	if err != nil {
		return "", err
	}
	return v.(string), nil
}

// tsfmt renders an optional proto timestamp as RFC3339Nano UTC, tolerating nil.
func tsfmt(t *timestamppb.Timestamp) string {
	if t == nil {
		return "<none>"
	}
	return t.AsTime().UTC().Format(time.RFC3339Nano)
}
