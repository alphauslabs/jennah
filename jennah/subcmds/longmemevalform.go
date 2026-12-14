package subcmds

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"cloud.google.com/go/spanner"
	agentpb "github.com/alphauslabs/jennah-sdk-go/jennah/agent/v1"
	"github.com/alphauslabs/jennah/jennah/app"
	"github.com/alphauslabs/jennah/jennah/services"
	"github.com/alphauslabs/jennah/pkg/agentstore"
	"github.com/alphauslabs/jennah/pkg/authctx"
	"github.com/alphauslabs/jennah/pkg/authstore"
	"github.com/alphauslabs/jennah/pkg/authz"
	"github.com/alphauslabs/jennah/pkg/cognition"
	"github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/service/bedrockruntime"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// Formation ingest for the LongMemEval harness (add-memory-cognition task 12.2).
//
// WHAT IT MEASURES, AND WHY IT IS THE SAME METRIC. The default harness commits one
// chunk per conversation turn, so the gold evidence is a set of turn ids and hit@k
// asks "was the evidence-bearing TURN retrieved". Formation stores facts extracted
// FROM turns, under content-derived ids, so that question has no answer: the unit
// in the index is no longer a turn.
//
// The receipts close the gap without any new platform surface. Forming one session
// per call means every candidate id in that call's receipt came from that session,
// so the harness can build the SAME evidenceBySession map it builds from turn ids,
// and every downstream metric is computed unchanged. What is being compared is then
// exactly the interesting thing: with the same corpus, the same questions and the
// same scoring, does memory the platform CHOSE retrieve as well as memory the
// caller authored?
//
// TWO WAYS THIS CAN LEGITIMATELY SCORE ZERO for a question, and neither is a bug:
//
//   - An answer session whose content reconciliation judged already `known` writes
//     nothing, so it contributes no evidence chunk. The fact is in memory, under an
//     earlier session's id.
//   - An answer session that `revised` an earlier fact RETIRES the earlier chunk,
//     which then stops being returned by an ordinary query. If the retired chunk was
//     another session's evidence, that session's coverage drops.
//
// Both are formation working as designed and both cost retrieval score. Reporting
// them is the point of running this, so the ingest counts them and the caller
// prints them rather than smoothing them away.
//
// IT IS EXPENSIVE. Two generative calls per session, and a LongMemEval haystack is
// tens of sessions per question, so a question costs ~100 model calls and a
// hundred-question run costs ~10,000. Use --limit.

// formIngester ingests a question's haystack by forming memory from it, through
// the real FormMemory handler.
//
// The handler rather than the store, for the same reason dp-smoke's formation mode
// uses it: formation's behavior lives in the handler and the pipeline, and a
// store-level version would have to re-implement the proto-to-store translation and
// would then be measuring its own copy.
type formIngester struct {
	svc agentpb.MemoryServiceServer
	// model names the formation model when it is not the region's (Bedrock under
	// --form-bedrock-model), for the results file.
	model    string
	identity *authctx.Identity
	grants   authz.SelectorGrants

	// Counters across the whole run, reported at the end. They are what turns "the
	// score is lower" into "the score is lower BECAUSE".
	sessions   int
	formed     int // sessions that wrote at least one chunk
	empty      int // sessions that wrote nothing (nothing memorable, or all known)
	candidates int
	rejected   int
	revised    int

	// retried counts sessions that needed a re-issue under their formation key to
	// succeed. It is reported because a run with a nonzero value took longer than
	// its session count suggests, and because a rising value is the signal that the
	// model or the transport is degrading while the score stays flat.
	retried int

	// undated counts sessions submitted with NO observation instant, because their
	// haystack date was missing or would not parse (fix-date-blind-reconcile). Such a
	// session forms memory valid from ingest rather than from when it happened, which
	// is the pre-change behaviour and is fine, but it must be VISIBLE: a run where
	// this is nonzero has that many sessions whose supersessions cannot be ordered
	// against the rest, and reading its knowledge-update score without knowing that
	// would be reading a corpus quirk as a platform result.
	undated int

	// Structure detection, counted on the turns actually submitted
	// (`fix-formation-structured-loss` task 2.3). A detector firing on a large
	// fraction of turns is the wrong detector, and this is where that is cheap to
	// learn rather than after the prompt and schema depend on it.
	structure structureCounts

	// What the platform DID about the structures it found, read back off the
	// receipts. Detection firing is not the outcome: a run where the detector fires
	// 37 times and preserves nothing scores exactly like one with no detector at
	// all, and the two are indistinguishable without these.
	preserved  int // candidates whose preservation claim the platform verified
	disclosed  int // structures reported as summarised away
	disclosing int // turns carrying at least one such report
}

// structureCounts is what detection did to a corpus. Shared by the live --form run
// and by the --detect-only scan, so the two cannot report the number differently.
type structureCounts struct {
	turns        int
	turnsWith    int
	sessions     int
	sessionsWith int
	tables       int
	codeBlocks   int

	// assistantWith and userWith split the firing turns by speaker. The defect was
	// diagnosed on `single-session-assistant`, and the reading was that assistants
	// are the participants who emit structured output rather than that assistant
	// content is treated differently. This is the counter that checks that reading
	// instead of assuming it.
	assistantWith int
	userWith      int

	// rawTurnsWith counts the same turns BEFORE the harness prefixes each one with
	// its session date. It exists because that prefix is glued onto the front of the
	// first line, so a turn whose content OPENS with a table has its header row
	// turned into "[2023/05/24] | agent | shift |", which no longer agrees with the
	// delimiter row beneath it and stops being detected. That is an artifact of this
	// harness and not of the platform (a real caller prefixes nothing), and the gap
	// between the two numbers is how large the artifact is.
	rawTurnsWith int
}

// observe counts one session's worth of submitted turns.
func (s *structureCounts) observe(turns []*agentpb.ConversationTurn, raw []string) {
	s.sessions++
	sessionHas := false
	for i, t := range turns {
		s.turns++
		found := cognition.DetectStructures(t.GetContent())
		if len(found) > 0 {
			s.turnsWith++
			sessionHas = true
			if t.GetRole() == agentpb.TurnRole_TURN_ROLE_ASSISTANT {
				s.assistantWith++
			} else {
				s.userWith++
			}
			for _, f := range found {
				switch f.Kind {
				case cognition.StructureTable:
					s.tables++
				case cognition.StructureCodeBlock:
					s.codeBlocks++
				}
			}
		}
		if i < len(raw) && len(cognition.DetectStructures(raw[i])) > 0 {
			s.rawTurnsWith++
		}
	}
	if sessionHas {
		s.sessionsWith++
	}
}

// report renders the counts as the line a run prints and a results file can quote.
func (s structureCounts) report() string {
	return fmt.Sprintf("structure: turns=%d with=%d (%s) sessions=%d with=%d (%s) tables=%d fences=%d assistant=%d user=%d undated-turns-with=%d",
		s.turns, s.turnsWith, sharePct(s.turnsWith, s.turns),
		s.sessions, s.sessionsWith, sharePct(s.sessionsWith, s.sessions),
		s.tables, s.codeBlocks, s.assistantWith, s.userWith, s.rawTurnsWith)
}

func sharePct(num, den int) string {
	if den == 0 {
		return "n/a"
	}
	return fmt.Sprintf("%.2f%%", 100*float64(num)/float64(den))
}

// sessionObservedAt turns a haystack date into the formation's observation instant,
// or nil where the corpus does not usably date the session.
//
// WHAT IT BUYS. The instant becomes the valid-time start of the memory formed from
// the session and the boundary of every supersession that formation performs
// (fix-date-blind-reconcile), so formed memory carries the CORPUS's timeline rather
// than the ingest run's. Without it every session in a haystack spanning years would
// claim to have become true at the same instant, supersessions would order by ingest
// order, and the knowledge-update and temporal-reasoning arms would be scoring a
// timeline the harness invented.
//
// NIL RATHER THAN AN ERROR OR A GUESS, and both halves of that matter. Failing the
// ingest would let one malformed date in a 500-question corpus cost a two-hour run.
// Guessing (the run's clock, the previous session's date, a date scraped from the
// turn text) would silently fabricate the ordering this exists to establish, which is
// worse than not having it: an undated session is visible in the run summary's
// `undated=` count, whereas a guessed one is indistinguishable from a real answer.
//
// The date prefix `sessionTurns` writes into each turn's TEXT is separate and
// unaffected. That is what the GENERATOR reads; this is what the PLATFORM records.
func sessionObservedAt(sessDate string) *timestamppb.Timestamp {
	t, err := time.Parse(lmeDateLayout, sessDate)
	if err != nil {
		return nil
	}
	// UTC, because the layout carries no zone and `time.Parse` would otherwise hand
	// back a wall time in UTC anyway. Making it explicit is what stops a later reader
	// from assuming the dataset's dates are local to anything.
	return timestamppb.New(t.UTC())
}

// sessionTurns builds the turns one haystack session is submitted as.
//
// SHARED with the --detect-only scan deliberately, for the same reason the two
// ingest modes share `scoreQuestion`: the whole value of the scan is that it reports
// what the formation run would see, and two copies of this would drift while still
// reporting one number. It returns the raw contents alongside so the scan can
// measure the cost of the date prefix (see structureCounts.rawTurnsWith).
func sessionTurns(sess []lmeTurn, sessDate string) (turns []*agentpb.ConversationTurn, raw []string) {
	for _, turn := range sess {
		content := strings.TrimSpace(turn.Content)
		if content == "" {
			continue
		}
		raw = append(raw, content)
		// The session date is prefixed onto EVERY turn, matching what the per-turn
		// path does.
		//
		// It was once prefixed onto the first turn only, on the reasoning that the
		// model sees the whole session at once so saying it once is enough. That was
		// measured and was wrong (2026-08-26): on `gpt4_59149c77` the extractor kept
		// the date for a fact whose turn said "today" and dropped it for one three
		// turns later, and the temporal question then had no date to compute with.
		// Whether the model attends to a date stated once, several turns earlier, is
		// not something to leave to chance when the cost of repeating it is a few
		// tokens.
		if sessDate != "" {
			content = "[" + sessDate + "] " + content
		}
		turns = append(turns, &agentpb.ConversationTurn{
			Role:    lmeRole(turn.Role),
			Content: content,
		})
	}
	return turns, raw
}

// answerScan reports which questions could POSSIBLY be affected by structure
// preservation, by looking only at the sessions that carry a question's gold answer.
//
// WHY THIS IS A DIFFERENT QUESTION FROM scanStructures. That one asks how often the
// detector fires anywhere in a corpus, which is what bounds over-preservation. This
// asks how often a structure sits in the evidence a question is actually answered
// from, which is what bounds how much any measurement could possibly move. A sweep
// over questions whose answers live in prose cannot produce evidence about
// preservation however large it is, so this is the scan that says whether widening a
// sample is worth paying for.
//
// IT IS AN UPPER BOUND AND NOT A PREDICTION. A structure sitting in an answer session
// does not mean the answer depends on its entries: the table may be incidental to a
// question about something else in the same conversation. What the scan rules out is
// the reverse, which is the useful direction: a question with NO structure in its
// answer sessions cannot be affected by preservation at all.
type answerScan struct {
	questions  int
	withStruct int
	byType     map[string]int
	totalType  map[string]int
	ids        []string
	order      []string
}

func scanAnswerStructures(questions []lmeQuestion) answerScan {
	s := answerScan{byType: map[string]int{}, totalType: map[string]int{}}
	for _, q := range questions {
		s.questions++
		if s.totalType[q.QuestionType] == 0 {
			s.order = append(s.order, q.QuestionType)
		}
		s.totalType[q.QuestionType]++

		answer := map[string]bool{}
		for _, id := range q.AnswerSessionIDs {
			answer[id] = true
		}
		hits := 0
		for si, sess := range q.HaystackSessions {
			sessID := fmt.Sprintf("__idx%d", si)
			if si < len(q.HaystackSessIDs) && q.HaystackSessIDs[si] != "" {
				sessID = q.HaystackSessIDs[si]
			}
			if !answer[sessID] {
				continue
			}
			sessDate := ""
			if si < len(q.HaystackDates) {
				sessDate = q.HaystackDates[si]
			}
			turns, raw := sessionTurns(sess, sessDate)
			for i, t := range turns {
				// Either form counts. The dated form is what formation sees, but the
				// harness's date prefix can break a table whose header opens a turn,
				// and a question should not drop off a CANDIDATE list because of a
				// benchmark artifact. Inclusive is the right direction here.
				if len(cognition.DetectStructures(t.GetContent())) > 0 ||
					(i < len(raw) && len(cognition.DetectStructures(raw[i])) > 0) {
					hits++
				}
			}
		}
		if hits > 0 {
			s.withStruct++
			s.byType[q.QuestionType]++
			s.ids = append(s.ids, fmt.Sprintf("%-18s %-26s %d turn(s)", q.QuestionID, q.QuestionType, hits))
		}
	}
	return s
}

// report renders the per-type breakdown and the qualifying question ids.
func (s answerScan) report() string {
	var b strings.Builder
	fmt.Fprintf(&b, "answer-bearing structures: %d of %d questions (%s)\n",
		s.withStruct, s.questions, sharePct(s.withStruct, s.questions))
	sorted := append([]string(nil), s.order...)
	sort.Strings(sorted)
	for _, t := range sorted {
		fmt.Fprintf(&b, "    %-26s %3d of %3d  (%s)\n", t, s.byType[t], s.totalType[t], sharePct(s.byType[t], s.totalType[t]))
	}
	if len(s.ids) > 0 {
		b.WriteString("  questions preservation could affect:\n")
		for _, id := range s.ids {
			fmt.Fprintf(&b, "    %s\n", id)
		}
	}
	return b.String()
}

// scanStructures counts detection firings across a sample without forming anything.
//
// NO MODEL CALLS AND NO SPANNER, which is the point: detection is deterministic and
// content-only, so its firing rate is knowable over the whole dataset for free,
// where a --form sweep costs two model calls per session and hours of wall clock.
// Task 2.4 decides whether the rule set is right, and it should decide on the corpus
// rather than on the six questions a judged run can afford.
func scanStructures(questions []lmeQuestion) structureCounts {
	var s structureCounts
	for _, q := range questions {
		for si, sess := range q.HaystackSessions {
			sessDate := ""
			if si < len(q.HaystackDates) {
				sessDate = q.HaystackDates[si]
			}
			turns, raw := sessionTurns(sess, sessDate)
			if len(turns) == 0 {
				continue
			}
			s.observe(turns, raw)
		}
	}
	return s
}

// harnessSpecs is the generative configuration a harness run uses: the
// deployment's own, with the run's override applied when it states one.
//
// An override of 0 leaves every region's configured bound EXACTLY as the served
// deployment has it, which is the whole point (design D6): a measurement runs
// under the bound production applies, so the two cannot drift apart through
// nobody remembering to keep a flag and a constant in step. A positive value
// replaces it, and is still held to cognition.MaxGenerativeTimeout, so a run
// cannot quietly measure a model no deployment could serve.
func harnessSpecs(cfg app.Config, override time.Duration) map[string]cognition.GenerativeSpec {
	specs := cfg.GenerativeSpecs()
	if override <= 0 {
		return specs
	}
	for id, s := range specs {
		s.Timeout = override
		specs[id] = s
	}
	return specs
}

// newFormIngester builds the formation path, or explains why it cannot.
// modelTimeout is the run's override of the region's configured bound; 0 means
// the region's own, which is what production applies, so a run that needs more
// is measuring a model the platform could not serve unchanged.
func newFormIngester(ctx context.Context, cfg app.Config, sc *spanner.Client, store *agentstore.Store, enterprise, regionName string, modelTimeout time.Duration, br bedrockFormFlags) (*formIngester, error) {
	rc := cfg.DataPlane.Regions[regionName]
	if !rc.GenerativeConfigured() {
		return nil, fmt.Errorf("region %q has no generativeEndpoint configured, so it refuses formation by design", regionName)
	}
	// AuthStore is wired because the FormMemory handler resolves the scope's declared
	// vocabulary through it (add-memory-ontology). Without it the resolver sees a nil
	// store, returns "none resolved", and the run forms UNCLASSIFIED no matter what
	// the enterprise declares.
	//
	// That failure is worth naming because of the shape it takes here: a vocabulary
	// experiment would complete, score, and report NO REGRESSION, which is the result
	// it was looking for, while having measured nothing at all. A measurement whose
	// null hypothesis is the same as its failure mode has to be wired deliberately.
	appdata := &app.Data{Config: cfg, SpannerClient: sc, AgentStore: store, AuthStore: authstore.New(sc)}
	var err error
	if appdata.FormationModels, err = cognition.NewRegistry(harnessSpecs(cfg, modelTimeout)); err != nil {
		return nil, fmt.Errorf("build the model registry: %w", err)
	}
	endpoint, err := appdata.FormationModels.For(regionName)
	if err != nil {
		return nil, fmt.Errorf("resolve the model for %s: %w", regionName, err)
	}
	// Built with 0: the bound rides on the ENDPOINT now, so the client carries the
	// platform default and each call is held to whatever its region configured.
	if appdata.FormationModel, err = cognition.NewVertexModel(ctx, 0); err != nil {
		return nil, fmt.Errorf("generative credentials: %w", err)
	}
	// Preflight once for the whole run rather than per question: a bad model id
	// should cost one second, not a hundred questions' worth of spawns.
	if p, canProbe := appdata.FormationModel.(cognition.Prober); canProbe {
		if err := p.Probe(ctx, endpoint); err != nil {
			return nil, err
		}
	}
	var formModel string
	if br.model != "" {
		bm, ep, err := newHarnessBedrock(ctx, br, endpoint)
		if err != nil {
			return nil, err
		}
		appdata.FormationModel = bm
		formModel = ep.QualifiedModel()
		fmt.Printf("  form: model=%s bound=%v maxOutput=%d thinking=%q per call (the region's bound and level, on Bedrock)\n",
			formModel, ep.Bound(), ep.MaxOutputTokens, ep.ThinkingLevel)
	} else {
		fmt.Printf("  form: model=%s at %s bound=%v per call (2 model calls per SESSION; a haystack is tens of sessions per question)\n",
			endpoint.Model, endpoint.Location, endpoint.Bound())
	}
	return &formIngester{
		model: formModel,
		svc:   services.NewMemory(ctx, appdata),
		// The identity and reach the gateway would have supplied. The harness has no
		// caller, so it grants itself blanket reach over the ids it generates.
		identity: &authctx.Identity{
			UserID: "longmemeval", Email: "longmemeval@localhost", EnterpriseID: enterprise,
		},
		grants: authz.NewSelectorGrants(map[authz.Namespace]authz.SelectorSet{
			authz.NamespaceAgent: authz.NewSelectorSet(authz.BlanketSelector),
		}),
	}, nil
}

// ingest forms memory from every session of a question's haystack, and returns the
// gold-evidence map keyed the same way the per-turn path keys it.
//
// SEQUENTIAL, unlike the per-turn ingest's concurrent commits. Two reasons, and the
// second is the one that matters: a formation reads what the scope already holds in
// order to reconcile against it, so two concurrent formations on one scope would
// each be judging against a view missing the other's writes, and the `known` and
// `revised` decisions this is trying to measure would come out differently
// depending on how the goroutines interleaved. A benchmark whose result depends on
// scheduling is not a benchmark.
func (f *formIngester) ingest(ctx context.Context, agentID string, q lmeQuestion) (map[string]map[string]bool, int, error) {
	answerSess := map[string]bool{}
	for _, id := range q.AnswerSessionIDs {
		answerSess[id] = true
	}
	evidenceBySession := map[string]map[string]bool{}
	total := 0

	for si, sess := range q.HaystackSessions {
		sessID := fmt.Sprintf("__idx%d", si)
		if si < len(q.HaystackSessIDs) && q.HaystackSessIDs[si] != "" {
			sessID = q.HaystackSessIDs[si]
		}
		sessDate := ""
		if si < len(q.HaystackDates) {
			sessDate = q.HaystackDates[si]
		}

		turns, raw := sessionTurns(sess, sessDate)
		if len(turns) == 0 {
			continue
		}
		f.structure.observe(turns, raw)

		// WHEN THIS SESSION HAPPENED, passed as the formation's observation instant.
		// A session the corpus does not date is submitted undated and counted; see
		// sessionObservedAt for why that is the right failure.
		observedAt := sessionObservedAt(sessDate)
		if observedAt == nil {
			f.undated++
		}

		receipt, err := f.formWithRetry(ctx, &agentpb.FormMemoryRequest{
			ScopeId:      agentID,
			Turns:        turns,
			ObservedAt:   observedAt,
			FormationKey: lmeFormationKey(agentID, sessID, turns, observedAt),
		})
		if err != nil {
			return nil, 0, fmt.Errorf("FormMemory(session %s): %w", sessID, err)
		}

		f.sessions++
		f.candidates += len(receipt.GetCandidates())
		f.revised += int(receipt.GetChunkSupersessions() + receipt.GetEdgeSupersessions())
		for _, d := range receipt.GetSummarizedStructures() {
			f.disclosing++
			f.disclosed += int(d.GetSummarizedCount())
		}
		for _, c := range receipt.GetCandidates() {
			if c.GetPreservesStructure() {
				f.preserved++
			}
		}
		wrote := 0
		for _, c := range receipt.GetCandidates() {
			switch c.GetDecision() {
			case agentpb.MemoryDecision_MEMORY_DECISION_REJECTED:
				f.rejected++
				continue
			case agentpb.MemoryDecision_MEMORY_DECISION_KNOWN:
				// Nothing was written for this candidate, so it is not evidence: the
				// fact lives under whichever earlier session first stated it.
				continue
			}
			// Only FACT candidates land as vector chunks, and only chunks are
			// retrieved by the semantic query this harness scores.
			if c.GetKind() != agentpb.CandidateKind_CANDIDATE_KIND_FACT {
				continue
			}
			wrote++
			total++
			if answerSess[sessID] {
				if evidenceBySession[sessID] == nil {
					evidenceBySession[sessID] = map[string]bool{}
				}
				evidenceBySession[sessID][c.GetCandidateId()] = true
			}
		}
		if wrote == 0 {
			f.empty++
		} else {
			f.formed++
		}
	}
	return evidenceBySession, total, nil
}

// withCtx puts the run's identity and reach on the per-question context, so a
// cancelled run stops forming rather than carrying a context that outlives it.
func (f *formIngester) withCtx(ctx context.Context) context.Context {
	return authz.WithSelectors(authctx.With(ctx, f.identity), f.grants)
}

// summary is the line printed at the end of a --form run: what formation actually
// did to the corpus, which is what a lower or higher score has to be read against.
func (f *formIngester) summary() string {
	return fmt.Sprintf("form: sessions=%d wrote=%d empty=%d candidates=%d rejected=%d supersessions=%d undated=%d retried=%d\n  %s\n  outcome: preserved=%d summarized=%d in-turns=%d",
		f.sessions, f.formed, f.empty, f.candidates, f.rejected, f.revised, f.undated, f.retried,
		f.structure.report(), f.preserved, f.disclosed, f.disclosing)
}

// lmeRole maps the dataset's role strings onto the wire enum. Anything that is not
// recognisably the assistant is treated as the user, because the dataset's
// vocabulary is not fixed and an unset role is refused by the handler.
func lmeRole(role string) agentpb.TurnRole {
	switch strings.ToLower(strings.TrimSpace(role)) {
	case "assistant", "system", "bot", "ai":
		return agentpb.TurnRole_TURN_ROLE_ASSISTANT
	default:
		return agentpb.TurnRole_TURN_ROLE_USER
	}
}

// lmeFormationKeyPrefix identifies keys minted by the benchmark harness, so a key
// seen in a log can be attributed. The platform treats a key as opaque.
const lmeFormationKeyPrefix = "lme-"

// lmeFormationKey derives a formation key from the request's own content.
//
// IT MUST NOT VARY BETWEEN AN ATTEMPT AND ITS RETRY, which rules out a timestamp,
// a counter, or an attempt number: the key IS the retry's safety, and a key unique
// per call would turn a retried commit into a second, different formation.
// Extraction is not deterministic, so that failure would not be a duplicate but
// two divergent accounts of one conversation, both reported as successes.
//
// The workspace is mixed in because the same session against two workspaces is two
// formations. observedAt is mixed in because the platform's own fingerprint covers
// that field: a key stable across a CHANGED observed_at would be refused as reused
// on a different request, which is correct but useless, so the key tracks it.
func lmeFormationKey(agentID, sessID string, turns []*agentpb.ConversationTurn, observedAt *timestamppb.Timestamp) string {
	h := sha256.New()
	write := func(s string) { fmt.Fprintf(h, "%d:%s", len(s), s) }
	write(agentID)
	write(sessID)
	if observedAt != nil {
		fmt.Fprintf(h, "t%d:", observedAt.GetSeconds())
	}
	for _, t := range turns {
		fmt.Fprintf(h, "r%d:", int32(t.GetRole()))
		write(t.GetContent())
	}
	return lmeFormationKeyPrefix + hex.EncodeToString(h.Sum(nil))
}

// formWithRetry re-issues a formation that failed in a way a re-issue can fix.
//
// WHY THIS IS SAFE, and it rests entirely on the formation key: the key row exists
// if and only if the formation it describes COMMITTED (see agentstore's
// FormationKeyWrite). So a call that timed out without committing left no key, and
// the retry forms cleanly; a call that committed but whose response was lost finds
// its key claimed and is answered from the stored receipt rather than forming a
// second time. Retrying without a key would risk the latter silently writing the
// conversation twice.
//
// WHAT IT RETRIES is deliberately narrow. DeadlineExceeded is the case this exists
// for: a unary generateContent cannot tell a hung connection from a slow answer, so
// the bound fires on both, and a stall is precisely what a retry fixes while a
// genuinely slow model is not helped by trying again. Unavailable and
// ResourceExhausted are the ordinary transport and quota cases. Everything else,
// including InvalidArgument and any refusal, returns immediately: those are answers,
// not failures, and repeating them wastes a bound that is now minutes long.
//
// Attempts are few for the same reason. At a 5m bound three attempts is a 15m
// worst case for ONE session, which is already a long time to spend on a stall; the
// backoff is short because the bound, not the wait, is what paces this.
func (f *formIngester) formWithRetry(ctx context.Context, req *agentpb.FormMemoryRequest) (*agentpb.FormMemoryResponse, error) {
	const maxAttempts = 3
	var lastErr error
	for attempt := 1; attempt <= maxAttempts; attempt++ {
		receipt, err := f.svc.FormMemory(f.withCtx(ctx), req)
		if err == nil {
			if attempt > 1 {
				f.retried++
			}
			return receipt, nil
		}
		lastErr = err
		if attempt == maxAttempts || !retryableFormation(err) {
			return nil, err
		}
		backoff := time.Duration(1<<attempt) * time.Second // 2s, 4s
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(backoff):
		}
	}
	return nil, lastErr
}

// retryableFormation reports whether re-issuing the identical request could
// plausibly succeed. A cancelled parent context is never retryable: the run is
// going away, and the next attempt would fail the same way after another bound.
func retryableFormation(err error) bool {
	if errors.Is(err, context.Canceled) {
		return false
	}
	switch status.Code(err) {
	case codes.DeadlineExceeded, codes.Unavailable, codes.ResourceExhausted:
		return true
	}
	return false
}

// bedrockFormFlags is --form-bedrock-*: formation on an Amazon Bedrock model, the
// measurement add-byo-formation-model task 2.5 needs.
type bedrockFormFlags struct {
	model     string
	region    string
	profile   string
	maxOutput int
}

// harnessBedrock runs every formation call on one Bedrock endpoint, whatever
// endpoint the handler resolved for the region.
//
// The handler still resolves the region's endpoint, because that is the platform
// path and the harness drives it in-process. Only the model behind it changes, and
// the region's time bound and thinking level are carried over so the comparison
// against the region's own model varies the model and nothing else. A served BYO
// formation reaches its model through the handler's own routing instead (task 6.1);
// this is a measurement seam, not that.
type harnessBedrock struct {
	m  *cognition.BedrockModel
	ep cognition.Endpoint
}

func (h harnessBedrock) Generate(ctx context.Context, regionEP cognition.Endpoint, req cognition.GenerateRequest) (cognition.GenerateResponse, error) {
	ep := h.ep
	ep.Timeout = regionEP.Timeout
	ep.ThinkingLevel = regionEP.ThinkingLevel
	return h.m.Generate(ctx, ep, req)
}

func newHarnessBedrock(ctx context.Context, br bedrockFormFlags, region cognition.Endpoint) (harnessBedrock, cognition.Endpoint, error) {
	opts := []func(*config.LoadOptions) error{config.WithRegion(br.region)}
	// The profile option rather than AWS_PROFILE: it wins over access keys the shell
	// exports, which AWS_PROFILE does not.
	if br.profile != "" {
		opts = append(opts, config.WithSharedConfigProfile(br.profile))
	}
	awsCfg, err := config.LoadDefaultConfig(ctx, opts...)
	if err != nil {
		return harnessBedrock{}, cognition.Endpoint{}, fmt.Errorf("--form-bedrock-model: AWS config: %w", err)
	}
	ep := cognition.Endpoint{
		Provider:        cognition.ProviderBedrock,
		AWSRegion:       br.region,
		Model:           br.model,
		MaxOutputTokens: cognition.DefaultClaudeMaxOutputTokens,
		Timeout:         region.Timeout,
		ThinkingLevel:   region.ThinkingLevel,
	}
	if br.maxOutput > 0 {
		if err := cognition.ValidateMaxOutputTokens(br.maxOutput); err != nil {
			return harnessBedrock{}, cognition.Endpoint{}, fmt.Errorf("--form-bedrock-max-output: %w", err)
		}
		ep.MaxOutputTokens = br.maxOutput
	}
	return harnessBedrock{m: cognition.NewBedrockModel(bedrockruntime.NewFromConfig(awsCfg), 0), ep: ep}, ep, nil
}
