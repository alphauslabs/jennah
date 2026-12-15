package services

import (
	"context"
	"errors"
	"strings"
	"time"

	agentpb "github.com/alphauslabs/jennah-sdk-go/jennah/agent/v1"
	"github.com/alphauslabs/jennah/jennah/app"
	"github.com/alphauslabs/jennah/pkg/agentstore"
	"github.com/alphauslabs/jennah/pkg/authctx"
	"github.com/alphauslabs/jennah/pkg/authz"
	"github.com/alphauslabs/jennah/pkg/storage"
	"github.com/golang/glog"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/structpb"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// memoryService implements the jennah/agent/v1 MemoryService: the unified
// memory-data plane (memory:commit / memory:query) for an agent workspace. Every
// RPC is authenticated — EnterpriseId comes from the verified token (authctx) and
// AgentInstanceId from the route, never from the request body. The agent's home
// region (hence its data-plane database + enterprise schema) is resolved from the
// control-plane directory, so a foreign or unknown AgentInstanceId is NotFound
// before any data-plane access.
//
// Implemented: atomic multi-section commit (execution-log, vector, graph writes)
// in one transaction; a snapshot-consistent query of the execution-log, semantic,
// and graph (structured, tenant-clamped traversal) sections with optional asOf.
// Semantic sections accept either a caller-supplied embedding (bring-your-own-
// vector) or, when the region has an embedding endpoint configured, raw text that
// is embedded server-side via ML.PREDICT inline (managed embedding); a text-only
// section against a region without a configured endpoint returns Unimplemented.
//
// Deferred (returns Unimplemented when requested): vector+graph fusion (the `link`
// flag). See the add-agent-platform memory specs.
type memoryService struct {
	ctx     context.Context
	appdata *app.Data

	// inflight is this node's formations in flight per enterprise
	// (add-free-cost-bounds, design D2). The zero value is ready to use.
	inflight formationInflight

	agentpb.UnimplementedMemoryServiceServer
}

// NewMemory returns the MemoryService implementation, for registration on the
// gRPC server.
func NewMemory(ctx context.Context, appdata *app.Data) agentpb.MemoryServiceServer {
	s := &memoryService{ctx: ctx, appdata: appdata}
	// Recovery resumes submitted formations through this service's own runner.
	appdata.SubmittedFormations = s
	return s
}

// scopeTarget is everything resolving a named scope yields, from ONE directory
// lookup: where its memory lives, what that region's embedding width is, whether
// managed embedding is available there, and which selector namespace governs it.
//
// The namespace rides along with the region because both come out of the same row.
// Reading the row twice, once to route and once to decide which grant authorizes the
// call, would put a second control-plane read on the hottest path the platform has to
// answer a question the first read already answered.
type scopeTarget struct {
	entID      string
	dbPath     string
	width      int
	genEnabled bool
	// region is the scope's Jennah home region. Carried because memory FORMATION
	// resolves its generative model per region and refuses a region that has none:
	// the model call must happen where the scope lives, and re-reading the
	// directory to learn that would be a second lookup for a value this one already
	// produced.
	region string
	// ns is the selector namespace the scope's KIND selects. Never assumed from the
	// route the request arrived on: an agent workspace and a subject scope share one
	// identifier space and arrive in the same field, so the route says a scope was
	// named and says nothing about which grant reaches it.
	ns authz.Namespace
}

// resolveTarget authenticates the caller and resolves the scope's data-plane
// database (its embedding width, and whether server-side managed embedding is
// available for the region) and its governing selector namespace from the directory.
// A foreign or unknown scope id resolves as NotFound. Tenant isolation is the
// EnterpriseId key clamp applied by the store, not a per-enterprise schema.
// genEnabled is true when the region has an embedding endpoint configured — the same
// condition under which `migrate` registered the shared model, so ML.PREDICT can be
// invoked.
func (s *memoryService) resolveTarget(ctx context.Context, scopeID string) (*scopeTarget, error) {
	id, ok := authctx.From(ctx)
	if !ok {
		return nil, status.Error(codes.Unauthenticated, "No caller identity was found.")
	}
	aid := strings.TrimSpace(scopeID)
	if aid == "" {
		return nil, status.Error(codes.InvalidArgument, "The scope_id field is required.")
	}
	if s.appdata.AgentStore == nil || s.appdata.Config.DataPlane == nil {
		return nil, status.Error(codes.FailedPrecondition, "The agent platform is not configured.")
	}
	a, err := s.appdata.AgentStore.GetAgent(ctx, id.EnterpriseID, aid)
	if errors.Is(err, agentstore.ErrAgentNotFound) {
		return nil, status.Error(codes.NotFound, authz.NotFoundMessage(authz.FamilyAgent))
	}
	if err != nil {
		glog.Errorf("memory: agent lookup: ent=%s agent=%s: %v", id.EnterpriseID, aid, err)
		return nil, status.Error(codes.Internal, "Failed to resolve the agent.")
	}
	regionName, rc, err := s.appdata.Config.DataPlane.ResolveRegion(a.Region)
	if err != nil {
		glog.Errorf("memory: region %q no longer configured: ent=%s agent=%s: %v", a.Region, id.EnterpriseID, aid, err)
		return nil, status.Error(codes.Internal, "Failed to resolve the agent.")
	}
	// The region is known and NO STATEMENT HAS BEEN ISSUED yet, which is the only
	// place this check belongs: a region whose data plane is behind this binary cannot
	// compile the statements the store is about to run, so it is refused here rather
	// than surfacing from Spanner as an Internal error naming nothing.
	//
	// This one call site covers every single-scope memory path — the query, the
	// commit, InspectMemory, SupersedeChunk, SupersedeEdge — because all of them route
	// through here. Reads and writes alike: a commit must not partially succeed on the
	// objects that happen to exist.
	if err := refuseIfRegionBehind(s.appdata, "memory", regionName); err != nil {
		return nil, err
	}
	w := rc.EmbeddingDimensions
	if w <= 0 {
		w = agentstore.DefaultEmbeddingDimensions
	}
	return &scopeTarget{
		entID:      id.EnterpriseID,
		dbPath:     rc.Database,
		width:      w,
		genEnabled: s.appdata.RegionEmbeddingReady(rc),
		region:     regionName,
		ns:         scopeNamespaceOf(a),
	}, nil
}

// scopeNamespaceOf maps a resolved scope to the selector namespace that governs it.
//
// It mirrors agentstore.Store.ScopeNamespace, which is the same mapping over an id
// rather than over a row already in hand: this one exists so a handler that has
// already read the row does not read it again to learn its namespace. The two must
// agree, and a test asserts they do.
func scopeNamespaceOf(a *agentstore.Agent) authz.Namespace {
	if agentstore.ScopeKindOf(a.Kind) == agentstore.ScopeKindSubject {
		return authz.NamespaceSubject
	}
	return authz.NamespaceAgent
}

// admitScopes resolves the route's scope id into the resolved scope set the store
// clamps every statement to (add-memory-scopes). The scope set is the tenant
// boundary's second half, so it is deliberately NOT built from the request field
// directly: authz.Admit matches the id against the caller's resolved selectors for
// the namespace ns and returns an admission, which is the only thing
// agentstore.AdmittedScopes accepts. A []string from a request body cannot become a
// scope set, because it does not typecheck.
//
// ns IS A PARAMETER, and that is the fix this function exists in the shape it does
// for (fix-scope-namespace-admission). It named the agent namespace itself, which
// made every single-scope memory request match the caller's AGENT selectors whatever
// the scope's kind: subject reach reached nothing, and the check that was supposed to
// re-affirm the gateway's decision contradicted it instead. A caller passes the
// namespace it resolved from the scope's kind, so a caller that resolved nothing
// cannot compile.
//
// aclmw has already denied an out-of-reach id before the handler runs, so this is
// the same decision made a second time. That is the point: it costs one in-memory
// selector match, and it means the value the store clamps to carries its own
// authorization rather than being trusted to have had some. "The same decision"
// requires the same namespace, which is why ns must be the kind's and not a default.
func (s *memoryService) admitScopes(ctx context.Context, ns authz.Namespace, scopeID string) (agentstore.ScopeSet, error) {
	a, err := authz.Admit(ctx, ns, scopeID)
	if err == nil {
		var sc agentstore.ScopeSet
		if sc, err = agentstore.AdmittedScopes(a); err == nil {
			return sc, nil
		}
	}
	if errors.Is(err, authz.ErrNoAdmittedResource) {
		return agentstore.ScopeSet{}, status.Error(codes.InvalidArgument, "The scope_id field is required.")
	}
	if errors.Is(err, authz.ErrSelectorsUnresolved) {
		// The chain is misconfigured, not the caller's reach. Fail closed the way aclmw
		// does, and do NOT dress it as a not-found: nothing was decided about which
		// scopes exist, and reporting an absence here would hide a broken deployment
		// behind a plausible answer.
		glog.Errorf("memory: no resolved selectors on an authenticated call: ns=%s scope=%s", ns, scopeID)
		return agentstore.ScopeSet{}, status.Error(codes.PermissionDenied, "not permitted")
	}
	// The namespace of the decision is logged, not returned. It was returned once, so a
	// subject-reach holder would not be sent to check an agent selector set that could
	// not have helped them, but on the wire it announced that a scope by this id exists:
	// the refusal has to be indistinguishable from this route's own not-found.
	glog.Infof("memory: scope admission denied: ns=%s scope=%s: %v (answering not-found)", ns, scopeID, err)
	return agentstore.ScopeSet{}, authz.ReachRefusal(authz.FamilyAgent)
}

// scopeIDOf resolves the memory scope a memory request names, from the two fields
// that can carry one: `scope_id`, which both HTTP route forms bind
// (/v1/agents/{scope_id}/... and /v1/scopes/{scope_id}/...), and the deprecated
// `agent_instance_id` that gRPC and SDK callers may still set.
//
// Every memory RPC resolves it HERE, once, before anything else reads an id, so the
// handler can never work from a different field than aclmw matched the caller's
// selectors against. The trimmed value is what the store clamps to.
//
// The conflicting case is InvalidArgument rather than a precedence rule; see
// authz.ScopeIDOf for why. aclmw refuses it first for the same reason, so this is
// the second of two checks, not the only one.
func scopeIDOf(in interface {
	GetScopeId() string
	GetAgentInstanceId() string
}) (string, error) {
	id, err := authz.ScopeIDOf(strings.TrimSpace(in.GetScopeId()), strings.TrimSpace(in.GetAgentInstanceId()))
	if err != nil {
		return "", status.Error(codes.InvalidArgument,
			"The request names two different scopes; set scope_id alone.")
	}
	return id, nil
}

// toStoreEdgeSupersession validates and translates one edge supersession.
//
// It is the ONE place these rules are applied, reached both by the commit's
// supersession section and by the standalone SupersedeEdge route, which builds a
// commit carrying one of these. That is what keeps the alias and the section
// returning the same refusal for the same input.
func toStoreEdgeSupersession(es *agentpb.EdgeSupersession) (agentstore.EdgeSupersession, error) {
	var zero agentstore.EdgeSupersession
	prior := strings.TrimSpace(es.GetPriorEdgeId())
	if prior == "" {
		return zero, status.Error(codes.InvalidArgument, "The prior_edge_id is required.")
	}
	ne := es.GetNewEdge()
	if ne == nil || strings.TrimSpace(ne.GetEdgeId()) == "" {
		return zero, status.Error(codes.InvalidArgument, "The new_edge (including its edge_id) is required.")
	}
	// valid_at is the supersession boundary: it becomes the prior edge's invalid_at
	// and the replacement's valid_at, so it must be a concrete, non-future timestamp.
	if ne.GetValidAt() == nil {
		return zero, status.Error(codes.InvalidArgument, "The new_edge.valid_at (the supersession boundary) is required.")
	}
	validAt := timePtrFromPB(ne.GetValidAt())
	if validAt.After(time.Now()) {
		return zero, status.Error(codes.InvalidArgument, "The new_edge.valid_at must not be in the future.")
	}
	// The replacement's metadata takes the same path a committed edge's does. The
	// standalone route used to drop this silently: its request carries a GraphEdge,
	// whose metadata a caller can populate, and nothing read it
	// (fix-supersession-transport-drift task 9.0).
	md, err := toStoreMetadata(metaKindEdge, ne.GetEdgeId(), ne.GetMetadata())
	if err != nil {
		return zero, err
	}
	return agentstore.EdgeSupersession{
		PriorEdgeID: prior,
		NewEdge: agentstore.GraphEdgeWrite{
			EdgeID:           ne.GetEdgeId(),
			SourceNodeID:     ne.GetSourceNodeId(),
			TargetNodeID:     ne.GetTargetNodeId(),
			RelationshipType: ne.GetRelationshipType(),
			Properties:       structToMap(ne.GetProperties()),
			ValidAt:          validAt,
			InvalidAt:        timePtrFromPB(ne.GetInvalidAt()),
			Metadata:         md,
		},
	}, nil
}

// toStoreChunkSupersession is the vector counterpart, on the same terms. The
// replacement takes the same embedding rules a committed chunk does, so a caller
// does not have to switch how they produce vectors just to retire a fact.
func toStoreChunkSupersession(cs *agentpb.ChunkSupersession, width int, genEnabled bool) (agentstore.ChunkSupersession, error) {
	var zero agentstore.ChunkSupersession
	prior := strings.TrimSpace(cs.GetPriorChunkId())
	if prior == "" {
		return zero, status.Error(codes.InvalidArgument, "The prior_chunk_id is required.")
	}
	nc := cs.GetNewChunk()
	if nc == nil || strings.TrimSpace(nc.GetChunkId()) == "" {
		return zero, status.Error(codes.InvalidArgument, "The new_chunk (including its chunk_id) is required.")
	}
	if nc.GetValidAt() == nil {
		return zero, status.Error(codes.InvalidArgument, "The new_chunk.valid_at (the supersession boundary) is required.")
	}
	validAt := timePtrFromPB(nc.GetValidAt())
	if validAt.After(time.Now()) {
		return zero, status.Error(codes.InvalidArgument, "The new_chunk.valid_at must not be in the future.")
	}
	newChunk := agentstore.VectorUpsert{
		ChunkID:      nc.GetChunkId(),
		RawContent:   nc.GetRawContent(),
		ModelVersion: agentstore.EmbeddingModelName,
		ValidAt:      validAt,
		InvalidAt:    timePtrFromPB(nc.GetInvalidAt()),
	}
	emb := nc.GetEmbedding()
	if len(emb) == 0 {
		if strings.TrimSpace(nc.GetRawContent()) == "" {
			return zero, status.Errorf(codes.InvalidArgument, "The replacement chunk %q needs either an embedding or raw_content to embed.", nc.GetChunkId())
		}
		if !genEnabled {
			return zero, status.Error(codes.Unimplemented, "Server-side embedding generation is not configured for this region; supply a precomputed embedding.")
		}
		newChunk.Generate = true
	} else {
		if len(emb) != width {
			return zero, status.Errorf(codes.InvalidArgument, "The embedding for chunk %q has width %d but this database expects %d.", nc.GetChunkId(), len(emb), width)
		}
		newChunk.Embedding = emb
	}
	md, err := toStoreMetadata(metaKindChunk, nc.GetChunkId(), nc.GetMetadata())
	if err != nil {
		return zero, err
	}
	newChunk.Metadata = md
	return agentstore.ChunkSupersession{PriorChunkID: prior, NewChunk: newChunk}, nil
}

// CommitMemory applies the supplied sections atomically in one Spanner
// transaction under the token tenant and route agent.
//
// It is a thin wrapper over commitMemory, which carries the whole implementation.
// The split exists so the in-process memory-formation path can ask the SAME
// transaction to also record its idempotency key; see commitMemory.
func (s *memoryService) CommitMemory(ctx context.Context, in *agentpb.CommitMemoryRequest) (*agentpb.CommitMemoryResponse, error) {
	// The write gate and item cap (add-free-cost-bounds), here and not in
	// commitMemory, so they bound the public surface (SupersedeChunk and
	// SupersedeEdge come through this wrapper too) and never formation's commit.
	if err := s.admitWrite(ctx, in); err != nil {
		return nil, err
	}
	return s.commitMemory(ctx, in, nil)
}

// formationWrite is what the in-process formation path adds to a commit, and nothing
// else may: neither field has a proto counterpart. See commitMemory for why.
type formationWrite struct {
	// key records the formation key in the commit's transaction.
	key *agentstore.FormationKeyWrite
	// logIfAbsent keeps a step an earlier formation of the same conversation
	// already recorded instead of failing on its reused id
	// (fix-reform-step-conflict). Formation derives the step id from the
	// conversation, so a repeat names the same step; a caller's commit never sets
	// this and stays strictly append-only.
	logIfAbsent bool
	// finish marks a submitted formation finished in the commit's transaction
	// (add-remote-mcp).
	finish *agentstore.FormationFinishWrite
}

// commitMemory is CommitMemory's implementation, plus one argument the public RPC
// can never supply.
//
// WHY THE EXTRA ARGUMENT EXISTS. Memory formation must record its formation key in
// the SAME transaction as the memory it formed: the record has to exist if and only
// if that commit committed, and two transactions cannot promise that. A crash
// between them leaves a formation that happened with no record saying so, and
// because extraction is nondeterministic the retry then forms a SECOND, DIFFERENT
// set of memory. Two divergent accounts of one conversation, both reported as
// successes, is a worse outcome than any duplicate row.
//
// WHY IT IS A PRIVATE PARAMETER RATHER THAN A REQUEST FIELD. There is no proto
// field for a formation key on CommitMemoryRequest and there must not be: a caller
// able to write formation-key rows could claim keys a formation would later need,
// or record a receipt for a formation that never ran. Passing it beside the request
// keeps it unreachable from the wire while formation still goes through this exact
// function, inheriting its validation, its clamp, its parameter binding, and its
// atomicity rather than a second copy of them.
//
// fw is nil for every commit that arrives over the network, and a nil fw makes this
// function behave exactly as it did before formation existed.
func (s *memoryService) commitMemory(ctx context.Context, in *agentpb.CommitMemoryRequest, fw *formationWrite) (*agentpb.CommitMemoryResponse, error) {
	route, err := scopeIDOf(in)
	if err != nil {
		return nil, err
	}
	// The scope this commit writes: target_scope when named, otherwise the route's.
	// Resolved and admitted here because the target arrives in the body, where the
	// interceptor never saw it.
	rs, err := s.admitCommitScope(ctx, route, in.GetTargetScope())
	if err != nil {
		return nil, err
	}
	entID, dbPath, width, genEnabled, scopes := rs.entID, rs.dbPath, rs.width, rs.genEnabled, rs.set
	// The one scope written, named in the receipt so a caller relying on the default
	// can confirm which scope received the write rather than inferring it.
	aid := scopes.IDs()[0]

	c := &agentstore.MemoryCommit{RejectOnTruncation: in.GetRejectOnTruncation()}
	if fw != nil {
		c.FormationKey, c.LogIfAbsent, c.FormationFinish = fw.key, fw.logIfAbsent, fw.finish
	}
	if log := in.GetLog(); log != nil {
		step, err := toStoreLogStep(log)
		if err != nil {
			return nil, err
		}
		c.Log = step
	}
	for _, v := range in.GetVectors() {
		if strings.TrimSpace(v.GetChunkId()) == "" {
			return nil, status.Error(codes.InvalidArgument, "A vector chunk_id is required.")
		}
		up := agentstore.VectorUpsert{
			ChunkID:      v.GetChunkId(),
			RawContent:   v.GetRawContent(),
			ModelVersion: agentstore.EmbeddingModelName,
		}
		emb := v.GetEmbedding()
		if len(emb) == 0 {
			// No precomputed vector: generate it server-side from raw_content.
			if strings.TrimSpace(v.GetRawContent()) == "" {
				return nil, status.Errorf(codes.InvalidArgument, "The vector chunk %q needs either an embedding or raw_content to embed.", v.GetChunkId())
			}
			if !genEnabled {
				return nil, status.Error(codes.Unimplemented, "Server-side embedding generation is not configured for this region; supply a precomputed embedding.")
			}
			up.Generate = true
		} else {
			if len(emb) != width {
				return nil, status.Errorf(codes.InvalidArgument, "The embedding for chunk %q has width %d but this database expects %d.", v.GetChunkId(), len(emb), width)
			}
			up.Embedding = emb
		}
		// Chunk metadata. A non-nil (even empty) map means "this is the chunk's
		// metadata set", because an upsert REPLACES rather than merges — an empty map
		// is how a caller clears it. Keys are validated before the transaction so a
		// bad key is a clean InvalidArgument rather than a failed commit.
		md, err := toStoreMetadata(metaKindChunk, v.GetChunkId(), v.GetMetadata())
		if err != nil {
			return nil, err
		}
		up.Metadata = md
		// Caller-supplied valid-time (add-temporal-vectors). Absent means an
		// always-current passage, and absent on a RE-commit means "leave the window
		// alone", which is what keeps a correction from retiring a passage.
		up.ValidAt = timePtrFromPB(v.GetValidAt())
		up.InvalidAt = timePtrFromPB(v.GetInvalidAt())
		if up.ValidAt != nil && up.ValidAt.After(time.Now()) {
			return nil, status.Errorf(codes.InvalidArgument, "The valid_at for chunk %q must not be in the future.", v.GetChunkId())
		}
		if up.ValidAt != nil && up.InvalidAt != nil && !up.InvalidAt.After(*up.ValidAt) {
			return nil, status.Errorf(codes.InvalidArgument, "The invalid_at for chunk %q must be after its valid_at.", v.GetChunkId())
		}
		c.Vectors = append(c.Vectors, up)
	}
	if g := in.GetGraph(); g != nil {
		for _, n := range g.GetNodes() {
			if strings.TrimSpace(n.GetNodeId()) == "" {
				return nil, status.Error(codes.InvalidArgument, "A graph node_id is required.")
			}
			md, err := toStoreMetadata(metaKindNode, n.GetNodeId(), n.GetMetadata())
			if err != nil {
				return nil, err
			}
			// The entity class, NOT validated against any declared vocabulary
			// (add-memory-ontology). A vocabulary steers memory FORMATION; a caller
			// committing directly may use any class, and a class the current
			// vocabulary no longer declares stays both storable and filterable. It
			// is bounded like the other label-shaped values because it is a column,
			// and trimmed so a whitespace-only value reads as "no class supplied"
			// rather than consuming the one write the column ever accepts.
			nodeType := strings.TrimSpace(n.GetNodeType())
			if len(nodeType) > agentstore.MaxNodeTypeLen {
				return nil, status.Errorf(codes.InvalidArgument,
					"The node_type for node %q must be at most %d characters.", n.GetNodeId(), agentstore.MaxNodeTypeLen)
			}
			c.Nodes = append(c.Nodes, agentstore.GraphNodeWrite{
				NodeID:     n.GetNodeId(),
				Label:      n.GetLabel(),
				NodeType:   nodeType,
				Properties: structToMap(n.GetProperties()),
				Metadata:   md,
			})
		}
		for _, e := range g.GetEdges() {
			if strings.TrimSpace(e.GetEdgeId()) == "" {
				return nil, status.Error(codes.InvalidArgument, "A graph edge_id is required.")
			}
			validAt := timePtrFromPB(e.GetValidAt())
			// valid_at is written into a commit-timestamp column, which Spanner
			// rejects if it is in the future; reject it here with a clean
			// InvalidArgument. A value at-or-before now is always <= the commit
			// timestamp, so this never rejects a legitimate past/current write.
			if validAt != nil && validAt.After(time.Now()) {
				return nil, status.Errorf(codes.InvalidArgument, "The graph edge %q valid_at must not be in the future.", e.GetEdgeId())
			}
			md, err := toStoreMetadata(metaKindEdge, e.GetEdgeId(), e.GetMetadata())
			if err != nil {
				return nil, err
			}
			c.Edges = append(c.Edges, agentstore.GraphEdgeWrite{
				EdgeID:           e.GetEdgeId(),
				SourceNodeID:     e.GetSourceNodeId(),
				TargetNodeID:     e.GetTargetNodeId(),
				RelationshipType: e.GetRelationshipType(),
				Properties:       structToMap(e.GetProperties()),
				ValidAt:          validAt,
				InvalidAt:        timePtrFromPB(e.GetInvalidAt()),
				Metadata:         md,
			})
		}
	}

	// Supersession section (fix-supersession-transport-drift): facts to retire, each
	// with what replaces it, applied in the same transaction as the sections above.
	// The standalone SupersedeEdge/SupersedeChunk routes build a request carrying
	// only this, so every validation here is the one they enforce too and the two
	// surfaces cannot drift.
	if sup := in.GetSupersessions(); sup != nil {
		for _, es := range sup.GetEdges() {
			w, err := toStoreEdgeSupersession(es)
			if err != nil {
				return nil, err
			}
			c.EdgeSupersessions = append(c.EdgeSupersessions, w)
		}
		for _, cs := range sup.GetChunks() {
			w, err := toStoreChunkSupersession(cs, width, genEnabled)
			if err != nil {
				return nil, err
			}
			c.ChunkSupersessions = append(c.ChunkSupersessions, w)
		}
	}

	receipt, err := s.appdata.AgentStore.CommitMemory(ctx, dbPath, entID, scopes, c)
	// The formation path classifies these two itself (formationError), with messages
	// a formation caller can act on, so they reach it unrendered: a status carries no
	// wrapped error to match (fix-reform-step-conflict, design D5). A claimed key
	// would otherwise fall through to Internal below and hand the loser of two
	// same-key formations a 500 instead of "resend for the receipt".
	if fw != nil && (errors.Is(err, agentstore.ErrFormationKeyClaimed) || errors.Is(err, agentstore.ErrSupersedeReplacementExists) ||
		errors.Is(err, agentstore.ErrFormationFenced)) {
		return nil, err
	}
	if errors.Is(err, agentstore.ErrAgentNotFound) {
		return nil, status.Error(codes.NotFound, authz.NotFoundMessage(authz.FamilyAgent))
	}
	if st, ok := scopeVolumeStatus(err); ok {
		glog.Warningf("CommitMemory refused by the volume ceiling: ent=%s agent=%s: %v", entID, aid, err)
		return nil, st
	}
	// Supersession refusals. Each aborts the whole commit, so the message says which
	// section is at fault rather than leaving a caller to infer it from a bare code.
	if errors.Is(err, agentstore.ErrInvalidSupersede) {
		return nil, status.Errorf(codes.InvalidArgument, "The supersession request is invalid: %v", err)
	}
	if errors.Is(err, agentstore.ErrSupersedeIDConflict) {
		return nil, status.Errorf(codes.InvalidArgument,
			"The commit names one id in both a write section and the supersession section (%v). "+
				"A request that both replaces an item's content and retires that item has not said which it means; send them as separate commits.", err)
	}
	if errors.Is(err, agentstore.ErrSupersedeDuplicate) {
		return nil, status.Errorf(codes.InvalidArgument,
			"The supersession section names one id twice (%v). "+
				"A prior's validity window can be closed only once and a replacement can be inserted only once per commit; no section was written.", err)
	}
	if errors.Is(err, agentstore.ErrEdgeNotFound) {
		return nil, status.Error(codes.NotFound, "A prior edge named by the supersession section was not found for this agent; no section was written.")
	}
	if errors.Is(err, agentstore.ErrChunkNotFound) {
		return nil, status.Error(codes.NotFound, "A prior chunk named by the supersession section was not found for this agent; no section was written.")
	}
	// A supersession's replacement is INSERTED, so a reused id is a caller conflict.
	// Reported ahead of the generic AlreadyExists below, which speaks about the
	// append-only log and would send this caller to the wrong section.
	if errors.Is(err, agentstore.ErrSupersedeReplacementExists) {
		glog.Warningf("CommitMemory supersession conflict: ent=%s agent=%s: %v", entID, aid, err)
		return nil, status.Errorf(codes.AlreadyExists,
			"A supersession replacement id already exists for this agent (%v). The replacement is inserted, not upserted, so a reused id is rejected rather than overwriting the row that holds it.", err)
	}
	// The execution log is append-only, so a re-used step_id fails the commit with
	// AlreadyExists (graph nodes/edges and vector chunks are idempotent and do not
	// conflict). That is a caller conflict, not a server fault — surface it as
	// AlreadyExists (the gateway maps it to HTTP 409) rather than collapsing to
	// Internal.
	if errors.Is(err, agentstore.ErrAlreadyExists) {
		glog.Warningf("CommitMemory conflict: ent=%s agent=%s: %v", entID, aid, err)
		return nil, status.Error(codes.AlreadyExists,
			"An execution-log step_id already exists for this agent: the log is append-only and step_id must be unique; re-committing an existing step_id is rejected.")
	}
	// The caller asked (reject_on_truncation) to fail rather than store a degraded
	// embedding, and the model truncated at least one chunk. FailedPrecondition, not
	// InvalidArgument: the request was well-formed and would have been accepted
	// without the flag — what failed is a precondition about the content fitting the
	// embedding model, which only the model can report. The message names the chunks
	// so the caller can split exactly those and retry.
	if errors.Is(err, agentstore.ErrEmbeddingTruncated) {
		glog.Warningf("CommitMemory rejected on truncation: ent=%s agent=%s: %v", entID, aid, err)
		return nil, status.Errorf(codes.FailedPrecondition,
			"The commit was rejected because reject_on_truncation is set and the embedding model truncated content that exceeds its input limit (%v). Split the affected chunks into smaller chunks and re-commit.", err)
	}
	if err != nil {
		glog.Errorf("CommitMemory: ent=%s agent=%s: %v", entID, aid, err)
		return nil, status.Error(codes.Internal, "Failed to commit memory.")
	}
	glog.Infof("CommitMemory: ent=%s agent=%s log=%d vec=%d nodes=%d edges=%d truncated=%d",
		entID, aid, receipt.ExecutionLogRows, receipt.VectorRows, receipt.GraphNodeRows, receipt.GraphEdgeRows, len(receipt.TruncatedChunkIDs))
	// A truncated chunk is a SUCCESSFUL commit that stored a degraded embedding, so
	// it is reported in the receipt rather than as an error — but log it at warning
	// so the condition is visible in operations without a caller having to notice.
	if n := len(receipt.TruncatedChunkIDs); n > 0 {
		glog.Warningf("CommitMemory embedded %d chunk(s) truncated: ent=%s agent=%s chunks=%v",
			n, entID, aid, receipt.TruncatedChunkIDs)
	}
	return &agentpb.CommitMemoryResponse{
		CommitTimestamp:    timestamppb.New(receipt.CommitTimestamp),
		ExecutionLogRows:   receipt.ExecutionLogRows,
		VectorRows:         receipt.VectorRows,
		GraphNodeRows:      receipt.GraphNodeRows,
		GraphEdgeRows:      receipt.GraphEdgeRows,
		TruncatedChunkIds:  receipt.TruncatedChunkIDs,
		ScopeId:            aid,
		EdgeSupersessions:  receipt.EdgeSupersessions,
		ChunkSupersessions: receipt.ChunkSupersessions,
	}, nil
}

// QueryMemory evaluates the supplied sections against one read snapshot.
func (s *memoryService) QueryMemory(ctx context.Context, in *agentpb.QueryMemoryRequest) (*agentpb.QueryMemoryResponse, error) {
	// Query admission (add-free-tier, design D6b), before anything is read. A
	// formation's own recall arrives marked internal and is not limited.
	if err := s.appdata.QueryGate.Admit(ctx, 1); err != nil {
		return nil, err
	}
	// Fusion (linked semantic+graph) is not yet implemented; the standalone
	// graph section below is. Reject fusion explicitly rather than silently
	// dropping the link.
	if in.GetLink() {
		return nil, status.Error(codes.Unimplemented, "Vector+graph fusion is not yet available.")
	}

	aid, err := scopeIDOf(in)
	if err != nil {
		return nil, err
	}
	// The route scope plus any additional scopes, admitted per namespace and checked
	// for co-residency before any statement runs. With none named this is the
	// pre-existing single-scope resolution, unchanged.
	rs, err := s.admitQueryScopes(ctx, aid, in.GetAdditionalScopes())
	if err != nil {
		return nil, err
	}
	entID, dbPath, width, genEnabled, scopes := rs.entID, rs.dbPath, rs.width, rs.genEnabled, rs.set

	q := &agentstore.MemoryQuery{}
	if in.GetAsOf() != nil {
		if !s.appdata.StorageCapabilities().PhysicalTimeTravel {
			return nil, status.Error(codes.Unimplemented, "Physical as_of snapshot reads are not supported by the active storage backend; use bi-temporal as_of_valid and as_of_tx queries instead.")
		}
		q.AsOf = in.GetAsOf().AsTime()
	}
	if sem := in.GetSemantic(); sem != nil {
		emb := sem.GetEmbedding()
		var lexicalFallback bool
		if len(emb) == 0 {
			// No precomputed vector: embed query_text server-side, or fall back
			// to PostgreSQL tsvector lexical search when no embedder is configured
			// and the caller did not explicitly ask for vector-only similarity.
			if strings.TrimSpace(sem.GetQueryText()) == "" {
				return nil, status.Error(codes.InvalidArgument, "The semantic section requires either an embedding or query_text.")
			}
			if !genEnabled {
				if s.appdata.Storage != nil &&
					s.appdata.Storage.Driver == storage.DriverPostgres &&
					sem.GetRetrievalMode() != agentpb.RetrievalMode_RETRIEVAL_MODE_VECTOR_ONLY {
					lexicalFallback = true
				} else {
					return nil, status.Error(codes.Unimplemented, "Server-side embedding of query_text is not configured for this region; supply a precomputed embedding.")
				}
			}
			q.Semantic = &agentstore.SemanticQuery{QueryText: sem.GetQueryText(), Limit: sem.GetLimit()}
		} else {
			if len(emb) != width {
				return nil, status.Errorf(codes.InvalidArgument, "The query embedding has width %d but this database expects %d.", len(emb), width)
			}
			q.Semantic = &agentstore.SemanticQuery{Embedding: emb, Limit: sem.GetLimit()}
		}
		filters, err := toStoreMetadataFilters(metaSectionSemantic, sem.GetFilters())
		if err != nil {
			return nil, err
		}
		q.Semantic.Filters = filters
		// Retrieval mode (add-hybrid-retrieval). UNSPECIFIED and VECTOR_ONLY both
		// resolve to the vector channel alone when an embedder or vector is
		// present; on PostgreSQL without an embedder, UNSPECIFIED and HYBRID fall
		// back to RetrievalLexicalOnly.
		switch sem.GetRetrievalMode() {
		case agentpb.RetrievalMode_RETRIEVAL_MODE_HYBRID:
			if lexicalFallback {
				q.Semantic.Mode = agentstore.RetrievalLexicalOnly
			} else {
				q.Semantic.Mode = agentstore.RetrievalHybrid
			}
		case agentpb.RetrievalMode_RETRIEVAL_MODE_UNSPECIFIED,
			agentpb.RetrievalMode_RETRIEVAL_MODE_VECTOR_ONLY:
			if lexicalFallback {
				q.Semantic.Mode = agentstore.RetrievalLexicalOnly
			} else {
				q.Semantic.Mode = agentstore.RetrievalVectorOnly
			}
		default:
			// An unknown mode is REFUSED rather than defaulted. Defaulting would answer a
			// question the caller did not ask and report success, which is the silent
			// downgrade this surface refuses everywhere else (an unknown metadata operator
			// excludes rather than degrading to equality, for the same reason).
			return nil, status.Errorf(codes.InvalidArgument,
				"Unknown retrieval_mode %v.", sem.GetRetrievalMode())
		}
		// Reranking (add-retrieval-reranking). The flag is carried into the store,
		// which owns the stage because that is where the candidate set exists.
		//
		// The refusals live there too and surface as typed errors mapped below: a
		// region with no configured endpoint, and a request with no query text for a
		// reranker to score against. Neither is served unreranked, because a caller
		// who asked for a quality guarantee and got an ordinary ranking has no field
		// to inspect and no way to know the difference.
		q.Semantic.Rerank = sem.GetRerank()
		// Bi-temporal bounds (add-temporal-vectors), resolved exactly as the graph
		// section resolves its identically-named pair, down to REJECTING as_of_tx
		// without as_of_valid rather than ignoring it: a caller who supplies a bound
		// that cannot take effect should be told, and two sections sharing a
		// vocabulary must not differ in whether a request is legal. These are NOT
		// in.GetAsOf(), which moves the physical read snapshot for every section.
		if v := sem.GetAsOfValid(); v != nil {
			q.Semantic.AsOfValid = v.AsTime()
		}
		if v := sem.GetAsOfTx(); v != nil {
			if sem.GetAsOfValid() == nil {
				return nil, status.Error(codes.InvalidArgument, "The semantic as_of_tx requires as_of_valid to be set.")
			}
			q.Semantic.AsOfTx = v.AsTime()
		}
	}
	if g := in.GetGraph(); g != nil {
		gq, err := toStoreGraphQuery(g)
		if err != nil {
			return nil, err
		}
		q.Graph = gq
	}
	if lq := in.GetLog(); lq != nil {
		spec := &agentstore.LogQuerySpec{Limit: lq.GetLimit()}
		if lq.GetSince() != nil {
			spec.Since = lq.GetSince().AsTime()
		}
		// Metadata filters on the log section (add-uniform-metadata), through the
		// SAME validator the semantic section's go through — same cap, same key
		// charset, same refusal of an operator this version does not implement. One
		// grammar in three places is the capability, so a section that validated
		// differently would be a dialect rather than an application of it.
		filters, err := toStoreMetadataFilters(metaSectionLog, lq.GetMetadata())
		if err != nil {
			return nil, err
		}
		spec.Filters = filters
		q.Log = spec
	}

	res, err := s.appdata.AgentStore.QueryMemory(ctx, dbPath, entID, scopes, q)
	if st, ok := scanBudgetStatus(err); ok {
		glog.Warningf("QueryMemory refused by the scan budget: ent=%s agent=%s: %v", entID, aid, err)
		return nil, st
	}
	if errors.Is(err, agentstore.ErrInvalidGraphQuery) {
		return nil, status.Error(codes.InvalidArgument, graphQueryInvalidMessage(err))
	}
	// The two multi-scope gaps are reported as the caller's own narrowing, naming
	// the alternative, rather than as an internal failure. Both are unreachable for
	// a single-scope query.
	if errors.Is(err, agentstore.ErrMultiScopeFilters) {
		return nil, status.Error(codes.InvalidArgument,
			"Metadata filters are not supported across several scopes; query each scope on its own to filter.")
	}
	if errors.Is(err, agentstore.ErrMultiScopeGenerate) {
		return nil, status.Error(codes.InvalidArgument,
			"A multi-scope semantic section needs a precomputed embedding; server-side query embedding is single-scope.")
	}
	// The two hybrid refusals (add-hybrid-retrieval). Both are the caller's own
	// request being unserveable rather than a failure, and both name what to do.
	if errors.Is(err, agentstore.ErrHybridNeedsQueryText) {
		return nil, status.Error(codes.InvalidArgument,
			"Hybrid retrieval matches words, so it needs query_text; a precomputed embedding alone cannot be searched lexically.")
	}
	// FailedPrecondition, not InvalidArgument: the request is well-formed and the
	// caller can do nothing about it. The state of the workspace's enterprise is what
	// has to change, and that is an operator action (`jennah lexical-enable`).
	if errors.Is(err, agentstore.ErrLexicalNotReady) {
		return nil, status.Error(codes.FailedPrecondition,
			"Hybrid retrieval is not enabled for this enterprise, or its existing memory is still being indexed.")
	}
	// The two reranking refusals (add-retrieval-reranking), and the reason both are
	// refusals rather than a fallback to the plain ranking: an unreranked result is
	// not a degraded result a caller could detect, it is an ordinary one, so serving
	// it would answer a request for a quality guarantee with something the caller
	// cannot tell apart from the guarantee.
	if errors.Is(err, agentstore.ErrRerankNeedsQueryText) {
		return nil, status.Error(codes.InvalidArgument,
			"Reranking scores content against a query, so it needs query_text; a precomputed embedding alone carries no query to score against.")
	}
	// FailedPrecondition rather than InvalidArgument, for the reason the lexical
	// readiness refusal above is: the request is well-formed, and what has to change
	// is the region's configuration, which is an operator action. Deliberately NOT
	// Unimplemented any more: reranking is implemented, and the same request against
	// a workspace in a configured region succeeds.
	if errors.Is(err, agentstore.ErrRerankUnavailable) {
		return nil, status.Error(codes.FailedPrecondition,
			"Reranking is not configured for this workspace's region, so the request cannot be served; retry without rerank to get the ordinary ranking.")
	}
	if err != nil {
		glog.Errorf("QueryMemory: ent=%s agent=%s: %v", entID, aid, err)
		return nil, status.Error(codes.Internal, "Failed to query memory.")
	}

	out := &agentpb.QueryMemoryResponse{}
	if !res.ReadTimestamp.IsZero() {
		out.ReadTimestamp = timestamppb.New(res.ReadTimestamp)
	}
	if q.Semantic != nil {
		sr := &agentpb.SemanticResult{}
		for _, m := range res.Semantic {
			sr.Matches = append(sr.Matches, semanticMatchToPB(m))
		}
		out.Semantic = sr
	}
	if q.Graph != nil {
		gr := &agentpb.GraphResult{}
		for _, row := range res.Graph {
			st, err := structpb.NewStruct(row)
			if err != nil {
				glog.Errorf("QueryMemory: graph row to struct: ent=%s agent=%s: %v", entID, aid, err)
				return nil, status.Error(codes.Internal, "Failed to query memory.")
			}
			gr.Rows = append(gr.Rows, st)
		}
		out.Graph = gr
	}
	if q.Log != nil {
		lr := &agentpb.LogResult{}
		for _, st := range res.Log {
			lr.Steps = append(lr.Steps, &agentpb.ExecutionLogStep{
				ScopeId:        st.ScopeID,
				StepId:         st.StepID,
				ThoughtProcess: st.ThoughtProcess,
				ToolUsed:       st.ToolUsed,
				ToolInput:      st.ToolInput,
				ToolOutput:     st.ToolOutput,
				Timestamp:      timestamppb.New(st.Timestamp),
				Metadata:       st.Metadata,
			})
		}
		out.Log = lr
	}
	return out, nil
}

// InspectMemory lists the stored rows of the supplied sections at one read
// snapshot, for debugging. Unlike QueryMemory it takes no anchor: a section is
// requested by presence, and the vector section returns content only (the store
// never selects the embedding column). Tenancy resolution is identical.
// inspectStoreError maps the store errors an inspect can surface to their
// caller-facing status, returning nil for anything that is ours rather than the
// caller's (which the handler logs and reports as Internal).
//
// An unreadable page token is deliberately the CALLER's error and deliberately
// loud: a caller walking a listing to exhaustion must never be handed a silent
// restart, which would be indistinguishable from a complete enumeration. The
// message does not name which section's token failed — the store does not report
// that, and guessing would be worse than being unspecific.
func inspectStoreError(err error) error {
	switch {
	case errors.Is(err, agentstore.ErrAgentNotFound):
		return status.Error(codes.NotFound, authz.NotFoundMessage(authz.FamilyAgent))
	case errors.Is(err, agentstore.ErrInvalidPageToken):
		return status.Error(codes.InvalidArgument,
			"A page_token is not valid. Pass back a next_*_token exactly as returned by a prior response; tokens are opaque and must not be constructed or edited.")
	}
	return nil
}

// toStoreInspect maps an inspect request to the store's section spec. It is a
// pure function, extracted from the handler so the mapping is testable without a
// store — the same shape toStoreMetadataFilters uses.
//
// A section is requested by PRESENCE, and each carries its own page token: an
// empty token starts a walk, a non-empty one resumes it. The tokens are passed
// through untouched; the store owns decoding them and owns rejecting one it
// cannot read.
func toStoreInspect(in *agentpb.InspectMemoryRequest) (*agentstore.MemoryInspect, error) {
	spec := &agentstore.MemoryInspect{}
	if in.GetAsOf() != nil {
		spec.AsOf = in.GetAsOf().AsTime()
	}
	if v := in.GetVectors(); v != nil {
		spec.Vectors = &agentstore.InspectVectorsSpec{Limit: v.GetLimit(), PageToken: v.GetPageToken()}
	}
	if g := in.GetGraph(); g != nil {
		spec.Graph = &agentstore.InspectGraphSpec{
			NodeLimit: g.GetNodeLimit(), EdgeLimit: g.GetEdgeLimit(),
			NodePageToken: g.GetNodePageToken(), EdgePageToken: g.GetEdgePageToken(),
		}
	}
	if lq := in.GetLog(); lq != nil {
		ls := &agentstore.LogQuerySpec{Limit: lq.GetLimit(), PageToken: lq.GetPageToken()}
		if lq.GetSince() != nil {
			ls.Since = lq.GetSince().AsTime()
		}
		spec.Log = ls
	}
	if spec.Vectors == nil && spec.Graph == nil && spec.Log == nil {
		return nil, status.Error(codes.InvalidArgument, "At least one section (vectors, graph, or log) must be requested.")
	}
	return spec, nil
}

func (s *memoryService) InspectMemory(ctx context.Context, in *agentpb.InspectMemoryRequest) (*agentpb.InspectMemoryResponse, error) {
	// Rate-limited but not counted against the daily query allowance, so browsing a
	// workspace does not spend it (add-free-tier, design D6b).
	if err := s.appdata.QueryGate.Admit(ctx, 0); err != nil {
		return nil, err
	}
	aid, err := scopeIDOf(in)
	if err != nil {
		return nil, err
	}
	tgt, err := s.resolveTarget(ctx, aid)
	if err != nil {
		return nil, err
	}
	entID, dbPath := tgt.entID, tgt.dbPath
	// Admitted in the namespace the scope's KIND selects, which resolveTarget read off
	// the same row it routed by.
	scopes, err := s.admitScopes(ctx, tgt.ns, aid)
	if err != nil {
		return nil, err
	}

	spec, err := toStoreInspect(in)
	if err != nil {
		return nil, err
	}
	if !spec.AsOf.IsZero() && !s.appdata.StorageCapabilities().PhysicalTimeTravel {
		return nil, status.Error(codes.Unimplemented, "Physical as_of snapshot reads are not supported by the active storage backend.")
	}

	res, err := s.appdata.AgentStore.InspectMemory(ctx, dbPath, entID, scopes, spec)
	if err != nil {
		if mapped := inspectStoreError(err); mapped != nil {
			return nil, mapped
		}
		glog.Errorf("InspectMemory: ent=%s agent=%s: %v", entID, aid, err)
		return nil, status.Error(codes.Internal, "Failed to inspect memory.")
	}

	out := &agentpb.InspectMemoryResponse{}
	if !res.ReadTimestamp.IsZero() {
		out.ReadTimestamp = timestamppb.New(res.ReadTimestamp)
	}
	// Continuation tokens are set only for the sections that were REQUESTED; the
	// store leaves the rest empty, and empty means exhausted. Assigning
	// unconditionally is therefore safe and keeps the mapping trivial.
	out.NextChunkToken = res.NextChunkToken
	out.NextNodeToken = res.NextNodeToken
	out.NextEdgeToken = res.NextEdgeToken
	out.NextLogToken = res.NextLogToken
	if spec.Vectors != nil {
		vr := &agentpb.VectorInspectResult{}
		for _, c := range res.Chunks {
			vr.Chunks = append(vr.Chunks, chunkInfoToPB(c))
		}
		out.Vectors = vr
	}
	if spec.Graph != nil {
		gr := &agentpb.GraphInspectResult{}
		for _, n := range res.Nodes {
			props, err := mapToStruct(n.Properties)
			if err != nil {
				glog.Errorf("InspectMemory: node props to struct: ent=%s agent=%s node=%s: %v", entID, aid, n.NodeID, err)
				return nil, status.Error(codes.Internal, "Failed to inspect memory.")
			}
			gr.Nodes = append(gr.Nodes, &agentpb.GraphNode{
				NodeId: n.NodeID,
				Label:  n.Label,
				// The entity class, reported wherever the node is (add-memory-ontology).
				// An unclassified node leaves it empty, which is a proto3 scalar's
				// default and therefore absent from the JSON, so a scope that never
				// declared a vocabulary sees the listing it always saw.
				NodeType:   n.NodeType,
				Properties: props,
				UpdatedAt:  tsOrNil(n.UpdatedAt),
				Metadata:   n.Metadata,
			})
		}
		for _, e := range res.Edges {
			props, err := mapToStruct(e.Properties)
			if err != nil {
				glog.Errorf("InspectMemory: edge props to struct: ent=%s agent=%s edge=%s: %v", entID, aid, e.EdgeID, err)
				return nil, status.Error(codes.Internal, "Failed to inspect memory.")
			}
			ge := &agentpb.GraphEdge{
				EdgeId:           e.EdgeID,
				SourceNodeId:     e.SourceNodeID,
				TargetNodeId:     e.TargetNodeID,
				RelationshipType: e.RelationshipType,
				Properties:       props,
				UpdatedAt:        tsOrNil(e.UpdatedAt),
				Metadata:         e.Metadata,
			}
			// Valid-time window (fix-inspect-edge-validity), on the terms chunkInfoToPB
			// reports a chunk's: a NULL column stays absent rather than defaulted, so
			// an absent invalid_at reads as an open window and a present one marks a
			// retired relationship.
			if e.ValidAt != nil {
				ge.ValidAt = timestamppb.New(*e.ValidAt)
			}
			if e.InvalidAt != nil {
				ge.InvalidAt = timestamppb.New(*e.InvalidAt)
			}
			gr.Edges = append(gr.Edges, ge)
		}
		out.Graph = gr
	}
	if spec.Log != nil {
		lr := &agentpb.LogResult{}
		for _, st := range res.Log {
			lr.Steps = append(lr.Steps, &agentpb.ExecutionLogStep{
				StepId:         st.StepID,
				ThoughtProcess: st.ThoughtProcess,
				ToolUsed:       st.ToolUsed,
				ToolInput:      st.ToolInput,
				ToolOutput:     st.ToolOutput,
				Timestamp:      timestamppb.New(st.Timestamp),
				Metadata:       st.Metadata,
			})
		}
		out.Log = lr
	}
	return out, nil
}

// SupersedeEdge closes a currently-held graph edge and inserts its replacement in
// one transaction under the token tenant and route agent, preserving the prior
// edge as queryable history (add-temporal-graph). Supersession is caller-driven:
// the platform never infers which facts conflict.
//
// It is the SINGLE-ITEM FORM of CommitMemory's supersession section and holds no
// path of its own (fix-supersession-transport-drift): it builds the equivalent
// commit and calls the same handler, so its validation, its clamp, its refusals,
// and its commit timestamp are that handler's. A caller reaching the operation by
// either route gets the same answer, which is what the two routes contradicting
// each other for a month is the argument for.
func (s *memoryService) SupersedeEdge(ctx context.Context, in *agentpb.SupersedeEdgeRequest) (*agentpb.SupersedeEdgeResponse, error) {
	resp, err := s.CommitMemory(ctx, &agentpb.CommitMemoryRequest{
		ScopeId:         in.GetScopeId(),
		AgentInstanceId: in.GetAgentInstanceId(),
		Supersessions: &agentpb.SupersessionWrite{
			Edges: []*agentpb.EdgeSupersession{{
				PriorEdgeId: in.GetPriorEdgeId(),
				NewEdge:     in.GetNewEdge(),
			}},
		},
	})
	if err != nil {
		return nil, err
	}
	return &agentpb.SupersedeEdgeResponse{CommitTimestamp: resp.GetCommitTimestamp()}, nil
}

// retrievalChannels maps the store's channel bitmask to the repeated proto enum.
//
// It never returns an empty slice for a real result: the store stamps ChannelVector
// on every vector hit and ChannelLexical on every lexical one, so an empty mask means
// a result that reached here without passing through either reader. That is a bug
// rather than a state to represent, and an empty `channels` would be indistinguishable
// from an old server to a client, so it is logged nowhere and simply cannot arise from
// the two readers.
func retrievalChannels(c agentstore.RetrievalChannel) []agentpb.RetrievalChannel {
	var out []agentpb.RetrievalChannel
	if c.Has(agentstore.ChannelVector) {
		out = append(out, agentpb.RetrievalChannel_RETRIEVAL_CHANNEL_VECTOR)
	}
	if c.Has(agentstore.ChannelLexical) {
		out = append(out, agentpb.RetrievalChannel_RETRIEVAL_CHANNEL_LEXICAL)
	}
	return out
}

// SupersedeChunk closes a currently-held semantic passage and writes its
// replacement in one transaction, preserving the prior passage's content as
// readable history (add-temporal-vectors). The vector counterpart of
// SupersedeEdge; like it, supersession is caller-driven: the platform never infers
// which passages conflict.
//
// Also the single-item form of the same commit section, on the same terms. It
// leaves reject_on_truncation UNSET, which is how this operation's contract of
// reporting truncation rather than refusing it survives the fold: refusing would
// leave a caller with a fact they have decided is stale and no way to retire it,
// and this request has no field to ask for that refusal with.
func (s *memoryService) SupersedeChunk(ctx context.Context, in *agentpb.SupersedeChunkRequest) (*agentpb.SupersedeChunkResponse, error) {
	resp, err := s.CommitMemory(ctx, &agentpb.CommitMemoryRequest{
		ScopeId:         in.GetScopeId(),
		AgentInstanceId: in.GetAgentInstanceId(),
		Supersessions: &agentpb.SupersessionWrite{
			Chunks: []*agentpb.ChunkSupersession{{
				PriorChunkId: in.GetPriorChunkId(),
				NewChunk:     in.GetNewChunk(),
			}},
		},
	})
	if err != nil {
		return nil, err
	}
	// The commit reports truncation by naming the chunks; this operation writes
	// exactly one, so a non-empty list is that chunk.
	return &agentpb.SupersedeChunkResponse{
		CommitTimestamp: resp.GetCommitTimestamp(),
		Truncated:       len(resp.GetTruncatedChunkIds()) > 0,
	}, nil
}

// timePtrFromPB converts an optional protobuf Timestamp into a *time.Time.
// A nil timestamp yields nil.
func timePtrFromPB(ts *timestamppb.Timestamp) *time.Time {
	if ts == nil {
		return nil
	}
	t := ts.AsTime()
	return &t
}

// structToMap converts an optional protobuf Struct (free-form node/edge
// properties) into a plain Go map. A nil struct yields nil.
func structToMap(st *structpb.Struct) map[string]any {
	if st == nil {
		return nil
	}
	return st.AsMap()
}

// Item-kind nouns for metadata rejections. They are the words that appear in the
// error a caller reads, so they are spelled the way the caller's request spells the
// thing: "chunk" is what the vector section calls it, and the others match their own
// sections. metaKindChunk keeps the wording the chunk path used before the rules
// were shared, so extracting the mechanism changed no chunk error text.
const (
	metaKindChunk = "chunk"
	metaKindNode  = "graph node"
	metaKindEdge  = "graph edge"
	metaKindStep  = "log step"
)

// toStoreLogStep maps a committed execution-log step onto the store's LogStep.
//
// It is a function rather than an inline literal because of what went wrong inline:
// the step's `metadata` map was never copied off the request. The store wrote a
// step's set and every read path returned it, so the schema, the filter and the
// listings were all in place while the one line that carried a caller's tags in was
// missing — which made every tag on a log step silently disappear and every
// metadata-filtered log read match nothing. A mapping with a test that pins every
// field is the guard against a repeat; a literal buried in a 90-line RPC is not.
//
// The step's metadata goes through the SAME validator the other three item kinds use
// (same cap, same key charset, same wording but for the noun), because one grammar in
// four places is the capability. What differs is that there is no existing set to
// replace: the log is append-only, so a reused StepId is a conflict rather than an
// overwrite and a step's tags are written exactly once with it. That is the step's own
// write semantics showing through, not a different rule for metadata.
func toStoreLogStep(log *agentpb.ExecutionLogStep) (*agentstore.LogStep, error) {
	if strings.TrimSpace(log.GetStepId()) == "" {
		return nil, status.Error(codes.InvalidArgument, "The log step_id is required.")
	}
	md, err := toStoreMetadata(metaKindStep, log.GetStepId(), log.GetMetadata())
	if err != nil {
		return nil, err
	}
	return &agentstore.LogStep{
		StepID:         log.GetStepId(),
		ThoughtProcess: log.GetThoughtProcess(),
		ToolUsed:       log.GetToolUsed(),
		ToolInput:      log.GetToolInput(),
		ToolOutput:     log.GetToolOutput(),
		Metadata:       md,
	}, nil
}

// toStoreMetadata validates one item's metadata map and copies it into the form the
// store takes. It is the single mapping for every item kind.
//
// NIL AND EMPTY ARE DIFFERENT AND BOTH ARE PRESERVED. A nil map means the caller sent
// no metadata field at all, and the store reads that as "leave this item's set
// alone"; an explicitly empty map means "this item's set is empty", which is the only
// way a caller can clear one. Collapsing the two would make a key impossible to
// remove — a write would only ever add. proto3 map presence gives us the distinction
// for free, and this is where it must not be thrown away.
func toStoreMetadata(kind, id string, md map[string]string) (map[string]string, error) {
	if md == nil {
		return nil, nil
	}
	if err := validateMetadata(kind, id, md); err != nil {
		return nil, err
	}
	out := make(map[string]string, len(md))
	for k, v := range md {
		out[k] = v
	}
	return out, nil
}

// validateMetadata applies the shared metadata rules (add-uniform-metadata) to ONE
// item's metadata set: the per-item key bound, the key charset, and the value length
// bound. kind and id name the offending item so the message points at it.
//
// It is the single validator for every item kind. That is the point rather than a
// convenience: the capability's guarantee is that the same key is accepted or
// rejected identically on a chunk, a node, an edge, and a log step, and one function
// is the only way to make that true by construction instead of by four sites
// remembering to agree.
func validateMetadata(kind, id string, md map[string]string) error {
	if len(md) > agentstore.MaxMetadataKeysPerItem {
		return status.Errorf(codes.InvalidArgument,
			"The %s %q carries %d metadata keys but at most %d are allowed.", kind, id, len(md), agentstore.MaxMetadataKeysPerItem)
	}
	for k, val := range md {
		if !agentstore.ValidMetadataKey(k) {
			return status.Errorf(codes.InvalidArgument,
				"The metadata key %q on %s %q is not allowed: keys may contain only letters, digits, underscore, dot, and hyphen, and must be 1-%d characters.",
				k, kind, id, agentstore.MaxMetadataKeyLen)
		}
		if !agentstore.ValidMetadataValue(val) {
			return status.Errorf(codes.InvalidArgument,
				"The metadata value for key %q on %s %q is longer than the %d-character maximum.",
				k, kind, id, agentstore.MaxMetadataValueLen)
		}
	}
	return nil
}

// toStoreMetadataOp maps a proto filter operator to its store counterpart,
// reporting whether this version implements it.
//
// The mapping is exhaustive and explicit rather than arithmetic on the enum
// value: the two enums are independent types that happen to line up today, and a
// value added to one but not the other must fail here rather than silently
// resolving to whatever shares its number. UNSPECIFIED maps to equality, which is
// what the proto documents, so a client that omits the operator keeps working.
//
// Negation and disjunction are intentionally absent (add-metadata-filter-
// operators, design decision 4); when their enum values are added they will land
// in the default arm and be refused until implemented.
func toStoreMetadataOp(op agentpb.MetadataFilter_Operator) (agentstore.MetadataOp, bool) {
	switch op {
	case agentpb.MetadataFilter_OPERATOR_UNSPECIFIED, agentpb.MetadataFilter_OPERATOR_EQUALS:
		return agentstore.MetaOpEqual, true
	case agentpb.MetadataFilter_OPERATOR_LESS_THAN:
		return agentstore.MetaOpLess, true
	case agentpb.MetadataFilter_OPERATOR_LESS_THAN_OR_EQUAL:
		return agentstore.MetaOpLessOrEqual, true
	case agentpb.MetadataFilter_OPERATOR_GREATER_THAN:
		return agentstore.MetaOpGreater, true
	case agentpb.MetadataFilter_OPERATOR_GREATER_THAN_OR_EQUAL:
		return agentstore.MetaOpGreaterOrEqual, true
	}
	return 0, false
}

// Section nouns for metadata-filter rejections, used the same way the item-kind
// nouns above are. metaSectionSemantic preserves the wording the semantic section
// used when it was the only section that could carry a filter.
const (
	metaSectionSemantic = "semantic"
	metaSectionGraph    = "graph"
	metaSectionLog      = "log"
)

// toStoreMetadataFilters validates and maps ONE query section's metadata filters.
// It enforces the per-section cap and rejects any operator this version does not
// implement rather than silently treating it as equality — a filter that quietly
// means something other than what the caller asked for would return a
// plausible-looking but wrong result set, which is worse than a refusal.
//
// section names the section in a rejection. The validation itself does not vary by
// section, and must not: one grammar available in three places is the whole point of
// add-uniform-metadata, so a section that validated a filter differently would be a
// dialect rather than an application of the mechanism.
//
// The cap and the key-charset check apply to EVERY filter regardless of operator:
// an ordered comparison is as capable of naming a hostile key as an equality is,
// and it costs the same to evaluate, so neither validation is relaxed for the
// operators added by add-metadata-filter-operators.
func toStoreMetadataFilters(section string, in []*agentpb.MetadataFilter) ([]agentstore.MetadataFilter, error) {
	if len(in) == 0 {
		return nil, nil
	}
	if len(in) > agentstore.MaxMetadataFilters {
		return nil, status.Errorf(codes.InvalidArgument,
			"The %s section carries %d metadata filters but at most %d are allowed.", section, len(in), agentstore.MaxMetadataFilters)
	}
	out := make([]agentstore.MetadataFilter, 0, len(in))
	for _, f := range in {
		op, ok := toStoreMetadataOp(f.GetOperator())
		if !ok {
			return nil, status.Errorf(codes.Unimplemented,
				"The metadata filter operator %v is not supported yet; available operators are equality and the four ordered comparisons (less-than, less-than-or-equal, greater-than, greater-than-or-equal).",
				f.GetOperator())
		}
		if !agentstore.ValidMetadataKey(f.GetKey()) {
			return nil, status.Errorf(codes.InvalidArgument,
				"The metadata filter key %q is not allowed: keys may contain only letters, digits, underscore, dot, and hyphen, and must be 1-%d characters.",
				f.GetKey(), agentstore.MaxMetadataKeyLen)
		}
		out = append(out, agentstore.MetadataFilter{Key: f.GetKey(), Value: f.GetValue(), Op: op})
	}
	return out, nil
}

// semanticMatchToPB maps one semantic match to its proto form. It is a named
// function for the same reason chunkInfoToPB is: the validity window's absence
// cases carry meaning, and keeping the mapping pure makes them testable
// (TestSemanticMatchToPBValidityWindow).
func semanticMatchToPB(m agentstore.SemanticMatch) *agentpb.SemanticMatch {
	pm := &agentpb.SemanticMatch{
		ScopeId:    m.ScopeID,
		ChunkId:    m.ChunkID,
		RawContent: m.RawContent,
		Distance:   m.Distance,
		Metadata:   m.Metadata,
		// Channel provenance (add-hybrid-retrieval), so a caller can tell why a
		// chunk was recalled. Always populated, including in vector-only mode.
		Channels:     retrievalChannels(m.Channels),
		LexicalScore: m.LexicalScore,
		RrfScore:     m.FusedScore,
		// Reranking provenance (add-retrieval-reranking). Zero and false unless
		// the request asked for reranking. RerankTruncated says the score was
		// computed on a PREFIX of the raw_content returned beside it, which is
		// reported rather than left silent for the same reason an unservable
		// rerank is refused: neither is detectable from the result itself.
		RerankScore:     m.RerankScore,
		RerankTruncated: m.RerankTruncated,
	}
	// The chunk's valid-time start (fix-date-blind-reconcile), left NIL when the
	// chunk has none recorded rather than sent as a zero timestamp. Absent means
	// "valid since the beginning of time", which is a different claim from "valid
	// since year zero", and the caller comparing this against a date needs to be
	// able to tell them apart. Memory formation is that caller: it refuses a
	// revision that would retire a memory newer than the conversation, and a
	// fabricated zero would make every legacy chunk look ancient rather than
	// undated.
	if m.ValidAt != nil {
		pm.ValidAt = timestamppb.New(*m.ValidAt)
	}
	// The valid-time end (fix-match-validity-end), NIL while the window is open.
	// The default arm ranks only open windows, so it never sets this and its
	// response is unchanged; an as_of_valid read sets it on a chunk retired since
	// the instant read at, which is how the caller tells that passage from a
	// current one.
	if m.InvalidAt != nil {
		pm.InvalidAt = timestamppb.New(*m.InvalidAt)
	}
	return pm
}

// chunkInfoToPB maps a stored chunk listing to its proto form. It exists as a
// named function rather than inline because its truncation-state mapping carries
// the one piece of semantics in this file that is easy to get subtly wrong, and
// keeping it pure makes that testable (TestChunkInfoToPBTruncationPresence).
//
// Truncation state uses EXPLICIT PRESENCE and the nil (SQL NULL) case is
// MEANINGFUL: a chunk written before truncation tracking existed has a state that
// was never measured, and leaving the field ABSENT is what communicates that.
// Collapsing nil to false would assert that unmeasured history was embedded in
// full (the exact false reassurance this reporting exists to remove), so the
// zero value must never be sent for an unknown state.
func chunkInfoToPB(c agentstore.ChunkInfo) *agentpb.VectorChunkInfo {
	info := &agentpb.VectorChunkInfo{
		ChunkId:    c.ChunkID,
		RawContent: c.RawContent,
		UpdatedAt:  tsOrNil(c.UpdatedAt),
		Metadata:   c.Metadata,
	}
	if c.Truncated != nil {
		info.Truncated = proto.Bool(*c.Truncated)
	}
	if c.TokenCount != nil {
		info.TokenCount = proto.Int64(*c.TokenCount)
	}
	// Bi-temporal validity (add-temporal-vectors). A NULL column stays absent on the
	// wire rather than becoming a zero timestamp, because absence is the answer: an
	// open window for the two ends, and "no value recorded" for the two starts.
	if c.ValidAt != nil {
		info.ValidAt = timestamppb.New(*c.ValidAt)
	}
	if c.InvalidAt != nil {
		info.InvalidAt = timestamppb.New(*c.InvalidAt)
	}
	if c.AssertedAt != nil {
		info.AssertedAt = timestamppb.New(*c.AssertedAt)
	}
	if c.ExpiredAt != nil {
		info.ExpiredAt = timestamppb.New(*c.ExpiredAt)
	}
	return info
}

// tsOrNil wraps a store timestamp as a protobuf Timestamp, or nil when the time
// is zero so the field is omitted rather than emitted as the epoch.
func tsOrNil(t time.Time) *timestamppb.Timestamp {
	if t.IsZero() {
		return nil
	}
	return timestamppb.New(t)
}

// mapToStruct converts a stored property map back into a protobuf Struct for
// the response. A nil map yields a nil Struct, which marshals as an absent
// `properties` field.
func mapToStruct(m map[string]any) (*structpb.Struct, error) {
	if m == nil {
		return nil, nil
	}
	return structpb.NewStruct(m)
}

// toStoreGraphQuery maps the proto GraphQuery (structured traversal) to the
// store type the clamped GQL builder consumes. It validates the small surface
// the builder does not: filter values must be strings (the filterable columns
// are STRING). The tenant/agent clamp is added by the builder, never here.
// graphQueryInvalidMessage states a rejected graph query to the caller, naming the
// builder's reason (which filter key, and which keys are allowed) when the store
// kept it. The reason is the builder's own validation text about the caller's
// request, never generated GQL or a bound value, so it is safe to return.
func graphQueryInvalidMessage(err error) string {
	var gqe *agentstore.GraphQueryError
	if errors.As(err, &gqe) && gqe.Reason != nil {
		return "The graph query section is invalid: " + gqe.Reason.Error() + "."
	}
	return "The graph query section is invalid."
}

func toStoreGraphQuery(g *agentpb.GraphQuery) (*agentstore.GraphQuery, error) {
	start, err := toStoreNodePattern(g.GetStart())
	if err != nil {
		return nil, err
	}
	q := &agentstore.GraphQuery{Start: start, Limit: g.GetLimit()}
	// Bi-temporal time-travel (add-temporal-graph). These are a predicate over the
	// edge validity columns evaluated at the current snapshot, deliberately DISTINCT
	// from QueryMemoryRequest.as_of (the physical Spanner read timestamp) so valid-
	// time can reach past the version-retention window. Both bind as parameters in
	// the clamped builder. as_of_tx only constrains transaction-time alongside a
	// valid-time anchor, so it is meaningless without as_of_valid.
	if v := g.GetAsOfValid(); v != nil {
		q.AsOfValid = v.AsTime()
	}
	if v := g.GetAsOfTx(); v != nil {
		if g.GetAsOfValid() == nil {
			return nil, status.Error(codes.InvalidArgument, "The graph as_of_tx requires as_of_valid to be set.")
		}
		q.AsOfTx = v.AsTime()
	}
	for _, st := range g.GetSteps() {
		node, err := toStoreNodePattern(st.GetNode())
		if err != nil {
			return nil, err
		}
		// The EDGE's metadata filters, distinct from the node's below: a hop can
		// narrow the relationship it traverses and the node it reaches independently.
		edgeMeta, err := toStoreMetadataFilters(metaSectionGraph, st.GetMetadata())
		if err != nil {
			return nil, err
		}
		q.Steps = append(q.Steps, agentstore.GraphStepPattern{
			RelationshipType: st.GetRelationshipType(),
			Direction:        toStoreDirection(st.GetDirection()),
			Node:             node,
			Metadata:         edgeMeta,
		})
	}
	return q, nil
}

// toStoreNodePattern maps one node match. It carries TWO filter lists that are
// mapped and validated SEPARATELY and never merged (add-uniform-metadata):
//
//   - Filters names first-class COLUMNS. Its keys are allowlisted by the builder
//     (NodeId, Label) precisely so a caller cannot filter on a clamp column, and its
//     values must be strings because those columns are STRING.
//   - Metadata names caller-written TAGS. Its keys are validated against the shared
//     key charset, and a key that happens to spell a column name is just a tag name.
//
// If one list served both, resolving a key would mean asking "is this a column
// name?", which hands a caller-chosen string the power to decide which branch it
// takes. Two lists means the caller's own structure decides, never a name collision.
func toStoreNodePattern(n *agentpb.GraphNodeMatch) (agentstore.GraphNodePattern, error) {
	var np agentstore.GraphNodePattern
	if n == nil {
		return np, nil
	}
	np.Label = n.GetLabel()
	for _, f := range n.GetFilters() {
		v := f.GetValue().AsInterface()
		sv, ok := v.(string)
		if !ok {
			return np, status.Errorf(codes.InvalidArgument, "The graph filter %q must be a string value.", f.GetKey())
		}
		np.Filters = append(np.Filters, agentstore.GraphPropFilter{Key: f.GetKey(), Value: sv})
	}
	meta, err := toStoreMetadataFilters(metaSectionGraph, n.GetMetadata())
	if err != nil {
		return np, err
	}
	np.Metadata = meta
	return np, nil
}

func toStoreDirection(d agentpb.GraphDirection) agentstore.GraphDirection {
	switch d {
	case agentpb.GraphDirection_GRAPH_DIRECTION_INCOMING:
		return agentstore.GraphDirIncoming
	case agentpb.GraphDirection_GRAPH_DIRECTION_ANY:
		return agentstore.GraphDirAny
	default: // UNSPECIFIED or OUTGOING
		return agentstore.GraphDirOutgoing
	}
}
