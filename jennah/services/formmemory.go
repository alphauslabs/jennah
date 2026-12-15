package services

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	agentpb "github.com/alphauslabs/jennah-sdk-go/jennah/agent/v1"
	"github.com/alphauslabs/jennah/pkg/agentstore"
	"github.com/alphauslabs/jennah/pkg/authctx"
	"github.com/alphauslabs/jennah/pkg/cognition"
	"github.com/alphauslabs/jennah/pkg/entitlements"
	"github.com/alphauslabs/jennah/pkg/querygate"
	"github.com/alphauslabs/jennah/pkg/redact"
	"github.com/golang/glog"
	"github.com/google/uuid"
	"google.golang.org/genproto/googleapis/rpc/errdetails"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// FormMemory forms memory from raw conversation: it extracts candidate facts and
// relationships with a language model, reconciles them against what the scope
// already holds, and applies the result as ONE CommitMemory.
//
// The tenant comes from the verified token and the scope from the route, exactly as
// every other memory RPC resolves them, and neither is ever read from model output.
// The formation itself holds no store path: it reaches Spanner only through the
// commit and query handlers this file hands it, so the platform keeps one isolation
// boundary rather than two.
func (s *memoryService) FormMemory(ctx context.Context, in *agentpb.FormMemoryRequest) (*agentpb.FormMemoryResponse, error) {
	p, err := s.prepareFormation(ctx, in)
	if err != nil {
		return nil, err
	}

	// THE PRE-CHECK, and the reason it lives here rather than in the formation.
	// AgentFormationKeys is not agent memory, so it is not reachable through the two
	// handlers the cognition package is allowed to use; answering a resend before
	// spending two model calls is the handler's job. A key that has never been used
	// falls through, which is the ordinary first-formation case.
	if key := strings.TrimSpace(in.GetFormationKey()); key != "" {
		blob, ts, err := s.appdata.AgentStore.LookupFormationReceipt(ctx, p.rs.dbPath, p.rs.entID, p.scopes, key, p.fingerprint)
		switch {
		case err == nil:
			return replayedReceipt(blob, ts, key)
		case errors.Is(err, agentstore.ErrFormationKeyReused):
			return nil, formationKeyReusedError(key)
		case errors.Is(err, agentstore.ErrFormationKeyNotFound):
			// The ordinary path: form.
		default:
			glog.Errorf("formation: read key ent=%s scope=%s key=%s: %v", p.rs.entID, p.route, key, err)
			return nil, status.Error(codes.Internal, "Failed to check the formation key.")
		}
	}
	return s.runFormation(ctx, p, in, nil)
}

// formationPlan is what prepareFormation resolved for one formation: everything a
// formation needs that can be decided, and refused, from the request alone.
type formationPlan struct {
	route    string
	rs       *scopeTarget
	scopes   agentstore.ScopeSet
	byo      *byoRoute
	endpoint cognition.Endpoint
	budget   outputBudget
	// fingerprint is the request hash a formation key is checked against.
	fingerprint string
}

// prepareFormation runs every check that refuses a formation on the request alone
// (add-remote-mcp splits it out of FormMemory): validation, the scope's target and
// the caller's reach over it, the model the formation would run on, and the
// formation ceiling and output budget. FormMemory runs it before forming, and
// SubmitFormation before accepting, so a submission is refused for exactly what a
// formation would be refused for and is never accepted only to fail on it.
func (s *memoryService) prepareFormation(ctx context.Context, in *agentpb.FormMemoryRequest) (*formationPlan, error) {
	if err := validateFormRequest(in); err != nil {
		return nil, err
	}
	route := strings.TrimSpace(in.GetScopeId())
	rs, err := s.resolveTarget(ctx, route)
	if err != nil {
		return nil, err
	}
	scopes, err := s.admitScopes(ctx, rs.ns, route)
	if err != nil {
		return nil, err
	}

	// Formation requires server-side embeddings for candidate recall and chunk
	// commits. Refuse up front before invoking any extraction LLM when no
	// embedding provider is configured on the active storage backend.
	if s.appdata.Storage != nil && !rs.genEnabled {
		return nil, status.Errorf(codes.FailedPrecondition,
			"Memory formation is not available in region %q because no server-side embedding provider is configured. "+
				"Configure embeddingProvider (or embeddingEndpoint on Spanner) before calling memory:form.", rs.region)
	}

	// The enterprise's OWN formation model, read strongly on every formation
	// (add-byo-formation-model, design D6, D7). With one, the formation runs on it
	// and on nothing else: none of the platform-model checks below apply, and no
	// failure from here on can reach the platform's model.
	byo, err := s.resolveBYOFormation(ctx, rs)
	if err != nil {
		return nil, err
	}

	var endpoint cognition.Endpoint
	var budget outputBudget
	if byo != nil {
		// Exempt from the formation ceiling, the output budget and overage (design
		// D9): the enterprise pays its provider for this inference. The submission
		// cap and the in-flight limit below still apply.
		endpoint = byo.endpoint
	} else {
		// The generative model for THIS scope's region. A region with none refuses
		// rather than borrowing another region's: a region-pinned scope whose
		// conversation is inferred elsewhere breaks a residency commitment in the one
		// direction nothing downstream can detect.
		endpoint, err = s.appdata.FormationModels.For(rs.region)
		if err != nil {
			return nil, status.Errorf(codes.FailedPrecondition,
				"Memory formation is not available in region %q. Formation runs inference in the scope's own region, "+
					"so a region without a configured model refuses it rather than sending this workspace's conversation elsewhere.", rs.region)
		}
		if s.appdata.FormationModel == nil {
			return nil, status.Error(codes.FailedPrecondition, "Memory formation is not available on this deployment.")
		}

		// The formation ceiling, checked BEFORE anything is spent. Report-only on first
		// ship, so today it records the refusal it would have made and admits the call;
		// see internal/entitlements/reportonly.go.
		//
		// Checked BEFORE the formation-key pre-check, deliberately. A caller over the
		// ceiling is refused whether or not they carry a key, and doing the cheap
		// refusal first means neither answer depends on the order of the other.
		// One read serves both the count ceiling and the output budget below.
		usage := s.newFormationWindowRead(rs.entID)
		if err := s.checkFormationCeiling(ctx, rs.entID, usage); err != nil {
			return nil, err
		}
		// The output budget (add-free-cost-bounds, design D1), on the same terms and
		// before anything is spent.
		budget, err = s.checkFormationOutputBudget(ctx, usage)
		if err != nil {
			return nil, err
		}
	}
	return &formationPlan{
		route: route, rs: rs, scopes: scopes, byo: byo,
		endpoint: endpoint, budget: budget,
		fingerprint: cognition.Fingerprint(in),
	}, nil
}

// runFormation forms memory under a prepared plan: it takes an in-flight slot,
// runs the pipeline, meters what it spent and maps a failure onto a status. finish,
// when set, rides the formation's commit so a submitted formation is marked
// finished in the same transaction as its memory (add-remote-mcp); FormMemory
// passes nil.
func (s *memoryService) runFormation(ctx context.Context, p *formationPlan, in *agentpb.FormMemoryRequest,
	finish *agentstore.FormationFinishWrite) (*agentpb.FormMemoryResponse, error) {
	route, rs, scopes, byo, endpoint, budget := p.route, p.rs, p.scopes, p.byo, p.endpoint, p.budget

	// In flight on this node from here (add-free-cost-bounds, design D2): after the
	// key pre-check, so a replay is never limited, and released when the handler
	// returns, after the formation's usage rows are written, so the stored count
	// already includes it when the next formation reads it.
	// outputAllowance is what this formation may spend in total, after what the
	// node's other formations in flight hold; zero means no formation-wide bound.
	release, outputAllowance, err := s.admitFormationInflight(ctx, rs.entID, budget)
	if err != nil {
		return nil, err
	}
	defer release()

	// The scope's declared vocabulary, resolved ONCE per formation (add-memory-
	// ontology). Resolved here rather than inside cognition because resolution is a
	// control-plane read and that package is deliberately a client of the public
	// memory surfaces rather than a reader of platform storage.
	//
	// A RESOLUTION FAILURE DOES NOT FAIL THE FORMATION. Nothing validates against a
	// vocabulary, so the worst an unavailable one can cost is that this formation
	// classifies nothing, and every entity it writes stays eligible for a class on
	// any later assertion because unclassified is written as no class rather than as
	// a base class. Refusing a formation the caller is entitled to, over a read that
	// only steers it, would trade a recoverable non-answer for an outright failure.
	vocab, err := s.resolveFormationVocabulary(ctx, rs.entID, route)
	if err != nil {
		glog.Errorf("formation: resolve vocabulary ent=%s scope=%s: %v (forming unclassified)", rs.entID, route, err)
	}

	// The tier's formation parameters (add-free-tier). cognition stays tier-agnostic:
	// the handler reads them from the caller's resolved entitlements and hands them
	// in. endpoint is this formation's own copy of the region's, so clearing its
	// thinking level changes nothing for any other caller.
	limits := cognition.DefaultLimits()
	var tier entitlements.Tier
	if st, ok := entitlements.From(ctx); ok {
		e := st.Ent()
		tier = st.Tier
		if e.MaxFormationInputTokens > 0 {
			limits.MaxInputTokens = int(e.MaxFormationInputTokens)
		}
		// The tier's thinking and output clamps exist to bound the PLATFORM'S
		// inference cost, so they do not touch a BYO model, which runs at the level
		// and bound its enterprise chose and pays for (design D7).
		if byo == nil {
			// The model's default level rather than the region's: omitting the setting is
			// how model.go asks for the default. It can only lower the level, so the
			// region's time and output bounds, sized for its configured level, still hold.
			if !e.FormationThinkingRegionDefault {
				endpoint.ThinkingLevel = ""
			}
			// The tier's per-call output bound (add-free-cost-bounds, design D1): the
			// lower of it and the region's, so a tier can never raise a call above what
			// the region validated at startup.
			if b := e.FormationMaxOutputTokens; b > 0 && (endpoint.MaxOutputTokens == 0 || b < int64(endpoint.MaxOutputTokens)) {
				endpoint.MaxOutputTokens = int(b)
			}
		}
	}
	limits.MaxOutputTokens = int(outputAllowance)

	model := s.appdata.FormationModel
	if byo != nil {
		model = byo.model
	}
	f, err := cognition.New(cognition.Params{
		Model:           model,
		Endpoint:        endpoint,
		Limits:          limits,
		Vocabulary:      vocab,
		ConsumesNoUnits: byo != nil,
		// The egress seam. redact.None{} masks nothing, and naming it here is the
		// deployment writing that down rather than a call site that forgot the seam
		// exists; cognition.New refuses a nil one for exactly that reason.
		Scrubber: redact.None{},
		Commit:   s.formationCommit(rs, scopes, finish),
		Query:    s.formationRecall,
	})
	if err != nil {
		glog.Errorf("formation: build path ent=%s scope=%s: %v", rs.entID, route, err)
		return nil, status.Error(codes.Internal, "Failed to start memory formation.")
	}

	// Named up front because a formation that fails or stores nothing has no
	// commit timestamp to be named by, and its token row still needs a key.
	formationID := uuid.NewString()
	receipt, err := f.Form(ctx, route, in)
	// A BYO formation's token row names the provider and the customer's model, so
	// usage grouped by model keeps it apart from the platform's (design D9).
	recordedModel := endpoint.Model
	if byo != nil {
		recordedModel = byo.name()
	}
	s.recordFormationTokens(ctx, rs, route, recordedModel, formationID, f.Usage(), receipt, byo != nil)
	s.recordFormationUsage(ctx, rs, route, formationID, f.Usage(), receipt, byo != nil)
	if err != nil {
		// A submitted formation whose attempt lost its formation to a newer one
		// wrote nothing. That is not a failure to map: the runner walks away.
		if errors.Is(err, agentstore.ErrFormationFenced) {
			return nil, err
		}
		if byo != nil {
			if mapped, ok := byoFormationError(err, byo); ok {
				return nil, mapped
			}
		}
		if errors.Is(err, cognition.ErrInputTooLarge) && tier != "" {
			// Named with the tier, so a caller can tell a plan limit from a malformed
			// request. No model call was made, so nothing was metered.
			return nil, status.Errorf(codes.InvalidArgument,
				"The submitted conversation exceeds the %s plan's formation input cap of %d tokens: %v",
				tier, limits.MaxInputTokens, err)
		}
		// The bound goes with the error because it is per REGION: a caller in a
		// region bounded at 90s must be told 90, not the platform default they are
		// not running under.
		// The output bound the failing call was made under, which is lower than the
		// endpoint's when the output budget clamped it.
		outputBound := f.OutputBound()
		if outputBound == 0 {
			outputBound = endpoint.MaxOutputTokens
		}
		return nil, formationError(err, in.GetFormationKey(), endpoint.Bound(), outputBound)
	}
	return receipt, nil
}

// recordFormationUsage writes the formation's meter row, the one the formation
// ceiling counts, for EVERY formation that reached the model: one that committed,
// one that completed and stored nothing, and one that failed after a model call
// (add-free-tier, design D4). The meter counts inference spent, not memory stored:
// a formation that stored nothing still made its calls, and the ones that fail are
// where runaway output lands.
//
// No row when Usage().Attempts is zero, which is what leaves a replayed key, a
// ceiling refusal and an input-bound refusal unmetered without special-casing them.
// Attempts rather than Calls: a call abandoned at its time bound reports no usage,
// but it reached the model, and a formation that timed out is metered.
//
// Detached from the request's cancellation with its own short bound, for the
// token row's reason: a formation that failed on its deadline arrives here with an
// expired context, and its inference was spent. Best-effort: a failure is logged
// and the formation's outcome is unchanged.
func (s *memoryService) recordFormationUsage(ctx context.Context, rs *scopeTarget, route, formationID string,
	usage cognition.Usage, receipt *agentpb.FormMemoryResponse, byo bool) {
	if usage.Attempts == 0 {
		return
	}
	// The commit instant when it committed, which traces the row to its
	// execution-log step; otherwise the formation's UUID, which its token row uses.
	id := formationID
	if receipt.GetCommitTimestamp() != nil {
		id = formationIDOf(receipt)
	}
	wctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), formationTokenWriteTimeout)
	defer cancel()
	if byo {
		// Metered once like any other, with 0 units and the BYO mark (design D9).
		if err := s.appdata.AgentStore.RecordBYOFormation(wctx, rs.entID, route, rs.region, id); err != nil {
			glog.Errorf("formation: record BYO usage ent=%s scope=%s formation=%s: %v", rs.entID, route, id, err)
		}
		return
	}
	units := cognition.Units(usage)
	if err := s.appdata.AgentStore.RecordFormation(wctx, rs.entID, route, rs.region, id, units); err != nil {
		glog.Errorf("formation: record usage ent=%s scope=%s formation=%s units=%d: %v", rs.entID, route, id, units, err)
	}
}

// formationTokenWriteTimeout bounds the token-row write, which runs under a
// context detached from the request's.
const formationTokenWriteTimeout = 5 * time.Second

// recordFormationTokens writes the formation's token row when any model call
// reported usage, on success and failure alike: a formation that stored nothing,
// or failed after a model call, still spent tokens.
//
// No row when Usage().Calls is zero, which is what leaves a replayed key, a
// ceiling refusal and an input-bound refusal unrecorded without special-casing
// them: none of them reached the model.
//
// DETACHED FROM THE REQUEST'S CANCELLATION, with its own short bound. A formation
// that failed on its deadline arrives here with an expired context, and that is
// exactly a formation whose tokens were spent and must be recorded.
//
// Best-effort: a failure is logged and the formation's outcome is unchanged.
func (s *memoryService) recordFormationTokens(ctx context.Context, rs *scopeTarget, route, model, formationID string,
	usage cognition.Usage, receipt *agentpb.FormMemoryResponse, byo bool) {
	if usage.Calls == 0 {
		return
	}
	id, ok := authctx.From(ctx)
	if !ok {
		glog.Errorf("formation: record tokens ent=%s scope=%s formation=%s: no identity on the request", rs.entID, route, formationID)
		return
	}
	// The CREDENTIAL is the caller. On the API-key path UserID is the key's
	// creator, and recording it would attribute every key's spend to whoever
	// minted the key.
	kind, caller := agentstore.CallerKindUser, id.UserID
	if id.ViaAPIKey {
		kind, caller = agentstore.CallerKindAPIKey, id.APIKeyID
	}
	row := agentstore.FormationTokens{
		EnterpriseID: rs.entID,
		FormationID:  formationID,
		ScopeID:      route,
		Region:       rs.region,
		Model:        model,
		CallerKind:   kind,
		CallerID:     caller,
		InputTokens:  usage.InputTokens,
		OutputTokens: usage.OutputTokens,
		// The same value as the meter row's: both rows take it from the same usage.
		Units: cognition.Units(usage),
		Byo:   byo,
	}
	if byo {
		row.Units = 0
	}
	if ts := receipt.GetCommitTimestamp(); ts != nil {
		row.CommittedAt = ts.AsTime()
	}
	wctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), formationTokenWriteTimeout)
	defer cancel()
	if err := s.appdata.AgentStore.RecordFormationTokens(wctx, row); err != nil {
		glog.Errorf("formation: record tokens ent=%s scope=%s formation=%s in=%d out=%d: %v",
			rs.entID, route, formationID, usage.InputTokens, usage.OutputTokens, err)
	}
}

// formationRecall is the query seam handed to a formation: the public QueryMemory
// path, with the context marked internal so the query gate does not count or limit
// the formation's own recall (the formation ceiling already bounds it). The mark is
// an unexported context key, so no request can claim it.
func (s *memoryService) formationRecall(ctx context.Context, in *agentpb.QueryMemoryRequest) (*agentpb.QueryMemoryResponse, error) {
	return s.QueryMemory(querygate.Internal(ctx), in)
}

// checkFormationCeiling evaluates the formation ceiling over the window the
// caller's effective tier declares (add-free-tier): the UTC month on paid tiers,
// the UTC day on Free, the whole trial on the trial.
//
// ResourceExhausted naming the limit, which is what makes a refusal
// DISTINGUISHABLE from a successful formation that stored nothing: the two are
// easy to confuse from the outside (neither produced memory) and they demand
// opposite responses, so one is an error carrying the ceiling and the other is a
// receipt carrying candidates.
//
// usage is the request's shared window read, so this check and the output budget
// cost one round trip between them (add-free-cost-bounds).
//
// An enterprise billable for overage (add-marketplace-overage-metering, design D3)
// is admitted past its allowance into its overage band and refused at the band's
// end, with ReasonFormationOverageLimit rather than the plain allowance refusal: the
// two need different recoveries (raise the multiple, versus upgrade or wait), and
// the console keys on the reason. Billability and the multiple come from the same
// window read, never the credential, so a changed cap or a cancelled subscription
// applies to the next formation. Only Pro, Scale and Team ever enter the band,
// whatever subscriptions exist.
//
// It keeps checkCeiling's two fail-open paths (no entitlement state, a failed read)
// and its report-only behavior, but cannot be checkCeiling itself: the ceiling of
// a billable enterprise depends on the same read that produces the count.
func (s *memoryService) checkFormationCeiling(ctx context.Context, entID string, usage *formationWindowRead) error {
	st, ok := entitlements.From(ctx)
	if !ok {
		return nil
	}
	e := st.Ent()
	allowance := e.MaxFormationUnits
	if allowance == entitlements.Unlimited || allowance <= 0 {
		return nil
	}
	w, err := usage.get(ctx)
	if err != nil {
		glog.Warningf("checkFormationCeiling: limit=%s tier=%s: count failed, admitting: %v", entitlements.LimitFormations, st.Tier, err)
		return nil
	}
	// Formations in flight on this node are not recorded yet; counting them keeps
	// concurrent requests from all reading the same count (add-free-cost-bounds,
	// design D2). Each counts 1 unit, the floor every one of them will consume: its
	// real units are unknown until it finishes, so this never over-refuses
	// (add-formation-units, design D3).
	inflight, _ := s.inflight.counts(entID)
	used := w.Units + inflight

	if !w.Billable || !offersOverage(st.EffectiveTier(time.Now())) {
		if ceilingExceeded(entitlements.LimitFormations, st.Tier, used, allowance) {
			return ceilingRefusal(entitlements.LimitFormations, allowance,
				"memory formation units "+e.FormationWindow.Noun(), used, 0)
		}
		return nil
	}
	halves := w.MultipleHalves(entitlements.DefaultOverageMultipleHalves)
	band := e.OverageBand(halves)
	if ceilingExceeded(entitlements.LimitFormations, st.Tier, used, allowance+band) {
		return overageLimitRefusal(st.Tier, allowance, band, halves, used, e.FormationWindow)
	}
	return nil
}

// ReasonFormationOverageLimit is the ErrorInfo.Reason for a formation refused at
// the end of a billable enterprise's overage band. A root or administrator can
// raise the limit; nothing else lifts it before the window resets.
const ReasonFormationOverageLimit = "FORMATION_OVERAGE_LIMIT"

// metadataUnitsUsed is the ErrorInfo.Metadata key carrying the window's formation
// units at the refusal.
const metadataUnitsUsed = "units_used"

// OffersOverage reports whether a tier can enter the overage band at all. Free,
// the trial, and enterprise never do, whatever subscriptions exist.
func OffersOverage(t entitlements.Tier) bool {
	switch t {
	case entitlements.TierPro, entitlements.TierScale, entitlements.TierTeam:
		return true
	}
	return false
}

func offersOverage(t entitlements.Tier) bool { return OffersOverage(t) }

// overageLimitRefusal is the refusal at a billable enterprise's hard ceiling: the
// allowance plus the overage band. It names the band, the units used, and who can
// change the limit, so a caller knows the recovery is a person, not a wait.
func overageLimitRefusal(tier entitlements.Tier, allowance, band, halves, used int64, window entitlements.Window) error {
	st := status.New(codes.ResourceExhausted, fmt.Sprintf(
		"Your organization reached its formation overage limit: %d units %s, which is your plan's %d units plus an overage band of %d units (%sx the plan's monthly fee). "+
			"A root or administrator can raise the overage limit on the Billing page; otherwise it resets with the allowance.",
		used, window.Noun(), allowance, band, strconv.FormatFloat(float64(halves)/2, 'f', -1, 64)))
	withDetails, err := st.WithDetails(&errdetails.ErrorInfo{
		Reason: ReasonFormationOverageLimit,
		Domain: entitlements.Domain,
		Metadata: map[string]string{
			entitlements.MetadataTier:  string(tier),
			entitlements.MetadataLimit: strconv.FormatInt(allowance+band, 10),
			metadataUnitsUsed:          strconv.FormatInt(used, 10),
		},
	})
	if err != nil {
		return st.Err()
	}
	return withDetails.Err()
}

// formationIDOf names the formation a usage row counted, as the instant its memory
// committed.
//
// Readable rather than hashed, so a usage row and its ScopeId column together say
// "the formation that committed in this scope at this instant", which is enough to
// find the execution-log step holding the turns it formed from. A digest would be
// unique and would trace back to nothing without recomputing it.
//
// Two formations in DIFFERENT regions could in principle report the same data-plane
// commit instant, which would collide on this table's key and lose one meter row to
// an AlreadyExists. That is accepted rather than defended against: the row is
// metering, the loss is one uncounted formation, and widening the key to remove a
// coincidence this unlikely would cost every read.
func formationIDOf(receipt *agentpb.FormMemoryResponse) string {
	return receipt.GetCommitTimestamp().AsTime().UTC().Format(time.RFC3339Nano)
}

// formationCommit is the commit seam handed to a formation: the SAME private
// commit path the public CommitMemory RPC runs, plus the idempotency record that
// must land in its transaction.
//
// EVERY FORMATION COMMIT KEEPS A STEP ALREADY RECORDED (fix-reform-step-conflict).
// The step id is derived from the conversation, so forming the same conversation
// again names the step an earlier formation wrote; the commit keeps that step and
// writes the rest, and the receipt's log row count is 0.
//
// It converts between the two packages' idea of a receipt so neither depends on the
// other's types: cognition renders the stored blob and never sees agentstore, while
// agentstore stores the blob and never learns its shape.
//
// finish, when set, is the submitted formation this commit finishes. Its receipt is
// rendered from the same record as the key's, so the two can never disagree.
func (s *memoryService) formationCommit(rs *scopeTarget, scopes agentstore.ScopeSet, finish *agentstore.FormationFinishWrite) cognition.CommitFn {
	return func(ctx context.Context, req *agentpb.CommitMemoryRequest, rec *cognition.IdempotencyRecord) (*agentpb.CommitMemoryResponse, error) {
		fw := &formationWrite{logIfAbsent: true}
		var render func(r *agentstore.CommitReceipt) ([]byte, error)
		if rec != nil {
			render = func(r *agentstore.CommitReceipt) ([]byte, error) {
				return rec.Render(cognition.Counts{
					ExecutionLogRows:   r.ExecutionLogRows,
					VectorRows:         r.VectorRows,
					GraphNodeRows:      r.GraphNodeRows,
					GraphEdgeRows:      r.GraphEdgeRows,
					EdgeSupersessions:  r.EdgeSupersessions,
					ChunkSupersessions: r.ChunkSupersessions,
				})
			}
		}
		if rec != nil && rec.Key != "" {
			fw.key = &agentstore.FormationKeyWrite{
				Key:         rec.Key,
				Fingerprint: rec.Fingerprint,
				Render:      render,
			}
		}
		if finish != nil {
			if render == nil {
				return nil, fmt.Errorf("formation: a submitted formation's commit carries no receipt to store")
			}
			fin := *finish
			fin.Render = render
			fw.finish = &fin
		}
		return s.commitMemory(ctx, req, fw)
	}
}

// validateFormRequest rejects what a formation must not accept, before anything is
// resolved or spent.
func validateFormRequest(in *agentpb.FormMemoryRequest) error {
	if len(in.GetTurns()) == 0 {
		return status.Error(codes.InvalidArgument, "At least one conversation turn is required.")
	}
	for i, t := range in.GetTurns() {
		// An unset role is refused rather than defaulted. Who said a thing is most of
		// what decides whether it is worth remembering, so attributing a statement to
		// the wrong speaker changes what gets stored.
		if t.GetRole() == agentpb.TurnRole_TURN_ROLE_UNSPECIFIED {
			return status.Errorf(codes.InvalidArgument, "Turn %d has no role; every turn must say who produced it.", i)
		}
		if strings.TrimSpace(t.GetContent()) == "" && len(t.GetTools()) == 0 {
			return status.Errorf(codes.InvalidArgument, "Turn %d is empty.", i)
		}
	}
	if n := len(in.GetFormationKey()); n > agentstore.MaxFormationKeyLen {
		return status.Errorf(codes.InvalidArgument,
			"The formation_key is %d characters; at most %d are allowed.", n, agentstore.MaxFormationKeyLen)
	}
	// observed_at (fix-date-blind-reconcile) is checked for being a WELL-FORMED
	// timestamp and for nothing else. It becomes the valid-time start of everything
	// this formation writes, and an out-of-range protobuf timestamp would otherwise
	// reach the substrate as a garbage instant that `AsTime` silently produced.
	//
	// NOT CLAMPED AGAINST THE WALL CLOCK, deliberately. `memory:commit` lets a
	// caller set any valid-time and the platform does not second-guess it there, so
	// formation refusing a future or distant-past date would be the stricter of two
	// surfaces onto the same column. A caller stating when their conversation
	// happened is making a claim the platform records, not one it adjudicates.
	if ts := in.GetObservedAt(); ts != nil {
		if err := ts.CheckValid(); err != nil {
			return status.Errorf(codes.InvalidArgument, "The observed_at timestamp is not a valid instant: %v", err)
		}
	}
	return nil
}

// replayedReceipt reassembles a stored receipt for a resent formation.
func replayedReceipt(blob []byte, ts time.Time, key string) (*agentpb.FormMemoryResponse, error) {
	out, err := cognition.DecodeReceipt(blob, ts)
	if err != nil {
		glog.Errorf("formation: stored receipt for key %s is unreadable: %v", key, err)
		return nil, status.Error(codes.Internal, "The stored formation receipt could not be read.")
	}
	return out, nil
}

// formationKeyReusedError is the refusal for a key spent on a DIFFERENT
// conversation. InvalidArgument rather than AlreadyExists, because an identical
// resend is a SUCCESS carrying the original receipt and this is an error: sharing a
// status code between the two would erase the distinction the fingerprint exists to
// draw.
func formationKeyReusedError(key string) error {
	return status.Errorf(codes.InvalidArgument,
		"The formation_key %q was already used for a different conversation. "+
			"A key makes ONE formation resendable; mint a new one for a new conversation.", key)
}

// formationError maps a formation failure onto a status code, naming the bound or
// the condition rather than returning one opaque error a caller has to guess at.
func formationError(err error, key string, bound time.Duration, outputBound int) error {
	switch {
	case errors.Is(err, cognition.ErrOutputBound):
		// A CALL THAT RAN OUT OF OUTPUT, most often while still reasoning
		// (add-formation-output-bound). Aborted because the caller's move is a resend
		// under the key, which can finish since reasoning volume varies between
		// identical calls. Not ResourceExhausted, which is the monthly ceiling's code
		// and reads as "stop until the month resets"; not DeadlineExceeded, which
		// points at generativeTimeout, the wrong setting; not Internal, which says
		// the platform broke.
		return status.Errorf(codes.Aborted,
			"The formation model stopped at its output bound of %d tokens before finishing. Nothing was written. "+
				"Resend with the same formation_key to try again; if this recurs, submit the conversation in smaller parts.",
			outputBound)
	case errors.Is(err, cognition.ErrDegenerateExtraction):
		// The model answered with items and no content (add-byo-formation-model,
		// design D2a). Aborted for the output bound's reason: a resend can finish,
		// since the answer varies between identical calls, and the caller has to be
		// told so rather than shown a formation that quietly stored nothing.
		return status.Error(codes.Aborted,
			"The formation model returned an extraction with no content. Nothing was written. "+
				"Resend with the same formation_key to try again.")
	case errors.Is(err, context.DeadlineExceeded):
		// A SLOW MODEL IS NOT A PLATFORM FAULT, and the two demand opposite
		// responses from a caller: report an internal error, resend a timeout. Folded
		// into Internal, as this was, a caller could tell them apart by nothing.
		//
		// Not Unavailable either. Unavailable says the service is down and invites a
		// backoff-and-retry storm; a model answering slowly is up, and the caller's
		// correct move is to resend under the key or to size their own client
		// timeout, which they can only do from a number.
		return status.Errorf(codes.DeadlineExceeded,
			"The formation model did not answer within %ds. Nothing was written. "+
				"Resend with the same formation_key to try again; if this recurs, the region's generativeTimeout is below the model's tail latency.",
			int(bound.Round(time.Second)/time.Second))
	case errors.Is(err, cognition.ErrTooManyTurns), errors.Is(err, cognition.ErrInputTooLarge), errors.Is(err, cognition.ErrNoTurns):
		// The message carries the bound and the submitted size, from the wrapped
		// error, so a caller can size their next submission without guessing.
		return status.Errorf(codes.InvalidArgument, "The submitted conversation exceeds a formation bound: %v", err)
	case errors.Is(err, agentstore.ErrFormationKeyClaimed):
		// A concurrent formation under the same key won the race. The caller's own
		// intent WAS carried out, by that formation, so this is not a failure to
		// report as one: resending under the same key returns its receipt.
		return formationConflict(ReasonFormationKeyClaimed, fmt.Sprintf(
			"Another formation under formation_key %q committed first; resend with the same key to receive its receipt.", key))
	case isVolumeRefusal(err):
		// A volume refusal raised INSIDE the formation (add-scope-volume-bounds): the
		// ceiling on its commit. The scan budget never refuses a recall, since a
		// recall names one scope, but its reason is matched here too so that holds
		// only by the budget's rule and not by this switch. Both run through the
		// public handlers, which have already rendered an
		// actionable refusal naming the scope and the limit, so it is passed through
		// rather than flattened into Internal. Recognized by its ErrorInfo reason, not
		// by its code, so no other failure with the same code is passed through.
		inner, _ := volumeRefusal(err)
		return inner
	case errors.Is(err, agentstore.ErrSupersedeReplacementExists):
		// The staleness race the design accepts: another formation retired the same
		// assertion first, and this formation's replacement cannot be inserted.
		// Nothing was written. Aborted rather than AlreadyExists because the caller's
		// correct response is to retry, not to change the request.
		return formationConflict(ReasonFormationSupersededFirst,
			"Another formation replaced the same memory first, so this formation wrote nothing. "+
				"Resend it; the retry reconciles against the now-current state.")
	case status.Code(err) == codes.AlreadyExists:
		// A BACKSTOP (fix-reform-step-conflict). The commit handler has already
		// classified this as a conflict, and the cases above take the known ones; a
		// formation's own step can no longer raise it, since the formation commit
		// keeps a step already recorded. Should another conflict reach here, it is
		// still a conflict and not a platform fault: Internal would tell the caller
		// not to bother resending, which is the opposite of the right move.
		glog.Warningf("formation: commit conflict: %v", err)
		return formationConflict(ReasonFormationWriteConflict,
			"Another write to this workspace conflicted with this formation, so it wrote nothing. "+
				"Resend it; the retry reconciles against the now-current state.")
	}
	glog.Errorf("formation: %v", err)
	return status.Error(codes.Internal, "Memory formation failed.")
}

// formationConflict is an Aborted refusal for a formation another write beat to the
// commit, carrying reason as its ErrorInfo so a caller can branch on which conflict
// it was (design D6): the gateway sends Aborted as 409, the same as AlreadyExists,
// so the code alone does not say.
func formationConflict(reason, msg string) error {
	st := status.New(codes.Aborted, msg)
	withDetails, err := st.WithDetails(&errdetails.ErrorInfo{Reason: reason, Domain: entitlements.Domain})
	if err != nil {
		return st.Err()
	}
	return withDetails.Err()
}

// resolveFormationVocabulary reads the vocabulary that steers one formation and
// converts it into the shape the cognition package renders.
//
// The conversion is deliberate rather than a shared type. `internal/cognition` holds
// its own Vocabulary so it depends on nothing in the control plane, which is what
// lets it stay a client of the public memory surfaces; `internal/authstore` holds
// the stored shape. Translating between them here is the cost of that separation,
// and it is a dozen lines.
//
// An error is returned rather than swallowed so the caller can log it, but the
// caller does NOT fail the formation over it: see the call site.
func (s *memoryService) resolveFormationVocabulary(ctx context.Context, entID, scopeID string) (cognition.Vocabulary, error) {
	if s.appdata.AuthStore == nil {
		return cognition.Vocabulary{}, nil
	}
	v, ok, err := s.appdata.AuthStore.ResolveVocabulary(ctx, entID, scopeID)
	if err != nil || !ok {
		return cognition.Vocabulary{}, err
	}
	out := cognition.Vocabulary{}
	for _, c := range v.EntityClasses {
		out.EntityClasses = append(out.EntityClasses, cognition.EntityClass{
			Name: c.Name, Description: c.Description,
		})
	}
	for _, r := range v.RelationTypes {
		rt := cognition.RelationType{Name: r.Name, Description: r.Description}
		for _, sig := range r.Signatures {
			rt.Signatures = append(rt.Signatures, cognition.RelationSignature{
				SourceClass: sig.SourceClass, TargetClass: sig.TargetClass,
			})
		}
		out.RelationTypes = append(out.RelationTypes, rt)
	}
	return out, nil
}
