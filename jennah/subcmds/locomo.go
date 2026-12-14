package subcmds

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"sort"
	"strings"
	"time"

	"cloud.google.com/go/spanner"
	database "cloud.google.com/go/spanner/admin/database/apiv1"
	"github.com/alphauslabs/jennah/jennah/app"
	"github.com/alphauslabs/jennah/jennah/params"
	"github.com/alphauslabs/jennah/pkg/agentstore"
	yaml "github.com/goccy/go-yaml"
	"github.com/golang/glog"
	"github.com/google/uuid"
	"github.com/spf13/cobra"
	"golang.org/x/sync/errgroup"
)

// LoCoMoCmd runs the LoCoMo QA benchmark against the live data plane
// (add-locomo-harness).
//
// THE STRUCTURAL INVERSION OF THE LONGMEMEVAL HARNESS. There, each question owns a
// throwaway workspace: ingested, read by one query, destroyed. Here each
// CONVERSATION owns one: ingested once, read by every selected question of that
// conversation, destroyed (or kept) only after the last of them. A workspace read by
// one query measures retrieval from a haystack; a workspace read by two hundred
// measures memory, which is the thing LoCoMo has and LongMemEval does not.
//
// Stage B (generation, judging, repeats, provider) and the context modes are the
// LongMemEval harness's, shared rather than copied (runStageB, assembleContext,
// genPrompt), so a judged number here means what one there means.
func LoCoMoCmd() *cobra.Command {
	var (
		dataset        string
		region         string
		enterprise     string
		convFilter     string
		catFilter      string
		questionFilter string
		perCategory    int
		limit          int
		topK           int
		formIngest     bool
		formTimeout    time.Duration
		speakers       string
		batch          int
		workers        int
		mode           string
		out            string
		keep           bool
		resume         string
		contextMode    string
		dryRun         bool

		judge         bool
		provider      string
		genModel      string
		judgeModel    string
		noGenThinking bool
		judgeDebug    bool
		judgeRepeats  int
	)

	cmd := &cobra.Command{
		Use:   "locomo",
		Short: "Run the LoCoMo QA benchmark (retrieval by category, optional LLM-judged accuracy) against the live data plane",
		Long: `Ingest each selected LoCoMo conversation ONCE into its own workspace, then score
every selected question of that conversation against it: one semantic QueryMemory
per question, retrieval scored against the dataset's gold evidence turns, and with
--judge an answer generated from the retrieved context and graded by an LLM.

Retrieval metrics are SESSION-granular on both ingest arms, because a formed chunk
can be attributed to the session it was formed from and nothing finer; that is the
only granularity a per-turn and a --form run are compared on. The per-turn arm also
reports the stricter TURN-granular metrics, labelled as such and never compared
across arms.

Adversarial questions (category 5) are abstention items: the corpus's
adversarial_answer is the trap a naive model gives, not the gold, so it is never
shown to the generator or the judge. Accuracy is reported over all questions and
over answerable questions alone, each with its denominator.

INGEST ONCE, MEASURE MANY TIMES. Ten conversations is a handle small enough to keep:

    jennah locomo --dataset ~/locomo10.json --per-category 5 --keep --out run.json
    jennah locomo --dataset ~/locomo10.json --resume run.json --topk 30 --judge --judge-repeats 3
    jennah locomo --dataset ~/locomo10.json --resume run.json --keep=false

--dry-run prints the selection's shape and projected cost and exits without
reading --config or contacting anything.`,
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx := cmd.Context()

			if dataset == "" {
				return fmt.Errorf("--dataset is required (path to locomo10.json from github.com/snap-research/locomo)")
			}
			if enterprise == "" {
				return fmt.Errorf("--enterprise resolved empty")
			}
			switch speakers {
			case speakersUsers, speakersAB:
			default:
				return fmt.Errorf("--speaker-roles must be %q or %q, got %q", speakersUsers, speakersAB, speakers)
			}
			switch contextMode {
			case ctxRounds, ctxRanked, ctxHistory, ctxSource, ctxAttributed, ctxCombined:
			default:
				return fmt.Errorf("--context must be one of %q, %q, %q, %q, %q, %q; got %q",
					ctxRanked, ctxRounds, ctxHistory, ctxSource, ctxAttributed, ctxCombined, contextMode)
			}
			if judgeRepeats < 1 {
				return fmt.Errorf("--judge-repeats must be at least 1, got %d", judgeRepeats)
			}
			if cmd.Flags().Changed("judge-repeats") && !judge {
				return fmt.Errorf("--judge-repeats needs --judge: there is nothing to repeat without answer generation and grading")
			}
			if genModel == "" {
				genModel = defaultModelFor(provider)
			}
			if judgeModel == "" {
				judgeModel = defaultModelFor(provider)
			}
			if err := checkProvider(provider, genModel, judgeModel, cmd.Flags().Changed("no-gen-thinking")); err != nil {
				return err
			}
			var retrievalMode agentstore.RetrievalMode
			switch mode {
			case "vector":
				retrievalMode = agentstore.RetrievalVectorOnly
			case "hybrid":
				retrievalMode = agentstore.RetrievalHybrid
			default:
				return fmt.Errorf("--retrieval-mode must be 'vector' or 'hybrid', got %q", mode)
			}

			// --resume: refuse every flag that shapes an ingest BEFORE anything else,
			// because such a flag cannot change what was ingested and can only
			// misdescribe it in the new file.
			var rf *locomoResultsFile
			if resume != "" {
				if err := refuseIngestFlags(cmd); err != nil {
					return err
				}
				var err error
				if rf, err = readLoCoMoResults(resume); err != nil {
					return err
				}
				if rf.Region != "" {
					if cmd.Flags().Changed("region") && region != rf.Region {
						return fmt.Errorf("--region %q disagrees with %q, which recorded region %q; the workspaces live in that region's database", region, resume, rf.Region)
					}
					region = rf.Region
				}
				if rf.Enterprise != "" {
					if cmd.Flags().Changed("enterprise") && enterprise != rf.Enterprise {
						return fmt.Errorf("--enterprise %q disagrees with %q, which recorded enterprise %q; every workspace would fail its ownership check", enterprise, resume, rf.Enterprise)
					}
					enterprise = rf.Enterprise
				}
				speakers = rf.Speakers
				if judge && rf.StageBProvider != "" && rf.StageBProvider != provider {
					fmt.Printf("  resume: %q was scored by provider %q (gen=%s judge=%s); this run scores with %q, so the two numbers are different configurations and are not comparable as levels\n",
						resume, rf.StageBProvider, rf.GenModel, rf.JudgeModel, provider)
				}
			}

			// Load and resolve the dataset BEFORE reading the config: a run that is
			// going to fail on its selection should fail before it needs credentials,
			// and --dry-run needs neither.
			corpus, err := loadLoCoMo(dataset)
			if err != nil {
				return fmt.Errorf("load dataset: %w", err)
			}
			convs := corpus.Conversations
			population := "dataset"
			var resumed map[string]*locomoConvOut
			if rf != nil {
				population = "results file"
				if convs, resumed, err = locomoResumePlan(rf, corpus); err != nil {
					return err
				}
				// With no selection flag, a resume scores exactly the questions the file
				// recorded, so re-scoring a kept run reproduces it. Any selection flag
				// opts into widening: every question of a recorded conversation is then
				// selectable, which costs judge tokens only.
				widen := false
				for _, f := range []string{"conversations", "categories", "questions", "per-category", "limit"} {
					widen = widen || cmd.Flags().Changed(f)
				}
				if !widen {
					convs = restrictToFile(convs, rf)
				}
			}
			plans, err := selectLoCoMo(convs, corpus.Dropped, convFilter, catFilter, questionFilter, perCategory, limit, population)
			if err != nil {
				return err
			}
			if len(plans) == 0 {
				return fmt.Errorf("no questions to run (dataset empty or filtered out)")
			}
			for i := range plans {
				plans[i].resume = resumed[plans[i].conv.ID]
			}

			ingestMode := ingestPerTurn
			if formIngest {
				ingestMode = ingestForm
			}
			if rf != nil {
				ingestMode = rf.Ingest
			}

			fmt.Printf("locomo: dataset=%s ingest=%s speakers=%s topk=%d\n", dataset, ingestMode, speakers, topK)
			sel := planShape(plans)
			fmt.Println(sel.report())
			printDefects(corpus, plans)

			if dryRun {
				fmt.Print(projectCost(plans, sel, ingestMode, batch, judge, judgeRepeats, rf != nil))
				return nil
			}

			if params.Config == "" {
				return fmt.Errorf("--config is required")
			}
			cb, err := os.ReadFile(params.Config)
			if err != nil {
				return fmt.Errorf("read config %q: %w", params.Config, err)
			}
			var cfg app.Config
			if err := yaml.Unmarshal(cb, &cfg); err != nil {
				return fmt.Errorf("parse config: %w", err)
			}
			if cfg.MainDB() == "" {
				return fmt.Errorf("mainDB missing from config")
			}
			if cfg.DataPlane == nil {
				return fmt.Errorf("dataPlane block missing from config; /v1/agents is disabled")
			}
			regionName, rc, err := cfg.DataPlane.ResolveRegion(region)
			if err != nil {
				return fmt.Errorf("resolve region: %w", err)
			}
			if rc.EmbeddingEndpoint == "" {
				return fmt.Errorf("region %q has no embeddingEndpoint configured; managed embedding is required for meaningful retrieval scoring", regionName)
			}

			// A resumed run KEEPS by default: its workspaces are an ingest it did not
			// pay for, and here one workspace carries a whole conversation's questions.
			destroy := !keep
			if rf != nil {
				destroy = cmd.Flags().Changed("keep") && !keep
			}

			// The context modes degrade on this corpus exactly as they do on
			// LongMemEval, and are said out loud on the same terms.
			if ingestMode == ingestForm && contextMode == ctxRounds {
				contextMode = ctxRanked
				fmt.Printf("  context: forced to %q (formed chunks carry no turn coordinate to expand)\n", ctxRanked)
			}
			if ingestMode == ingestPerTurn {
				switch contextMode {
				case ctxHistory, ctxSource, ctxAttributed, ctxCombined:
					fmt.Printf("  context: %q on per-turn ingest renders as %q (per-turn ingest supersedes nothing and its chunks carry no source reference)\n",
						contextMode, ctxRanked)
				}
				// The mapping is accepted on either arm so one flag set drives a paired
				// run, and recorded on both; said once here because on this arm it
				// cannot change a single byte written (design D4).
				fmt.Printf("  speakers: %q is recorded, but does not reach the platform on per-turn ingest (a committed chunk carries no role; the speaker is in its text under either mapping)\n", speakers)
			}

			fmt.Printf("  region=%s db=%s enterprise=%s batch=%d workers=%d mode=%s\n",
				regionName, rc.Database, enterprise, batch, workers, mode)
			if rf != nil {
				fate := "workspaces are KEPT after scoring (--keep=false destroys them)"
				if destroy {
					fate = "workspaces will be DESTROYED after scoring (--keep=false was passed)"
				}
				fmt.Printf("  resume: file=%s; nothing is ingested, workspaces are verified before use, %s\n", resume, fate)
			}

			sc, err := spanner.NewClient(ctx, cfg.MainDB())
			if err != nil {
				return fmt.Errorf("spanner client (control plane): %w", err)
			}
			defer sc.Close()
			dbAdmin, err := database.NewDatabaseAdminClient(ctx)
			if err != nil {
				return fmt.Errorf("database admin client: %w", err)
			}
			defer dbAdmin.Close()
			appdata := &app.Data{Config: cfg}
			appdata.SpannerClient = sc
			store := agentstore.New(sc, dbAdmin, appdata.DataPlaneClient)

			width := rc.EmbeddingDimensions
			if width <= 0 {
				width = agentstore.DefaultEmbeddingDimensions
			}
			if err := store.EnsureDataPlaneSchema(ctx, rc.Database, width); err != nil {
				return fail("EnsureDataPlaneSchema", err)
			}

			run := &locomoRun{
				dbPath: rc.Database, region: regionName, enterprise: enterprise,
				batch: batch, workers: workers,
				topK: topK, mode: retrievalMode, contextMode: contextMode, judgeRepeats: judgeRepeats,
				ingest: ingestMode, speakers: speakers, destroy: destroy,
			}

			var fi *formIngester
			ingest := perTurnIngest(store, run)
			if formIngest {
				if fi, err = newFormIngester(ctx, cfg, sc, store, enterprise, regionName, formTimeout, bedrockFormFlags{}); err != nil {
					return fmt.Errorf("--form: %w", err)
				}
				ingest = func(ctx context.Context, agentID string, conv *locomoConversation) (map[string][]string, int, int, error) {
					return fi.ingestConversation(ctx, fi, agentID, conv, run.speakers)
				}
			}

			if judge {
				var sb stageB
				switch provider {
				case providerAnthropic:
					if os.Getenv("ANTHROPIC_API_KEY") == "" {
						return fmt.Errorf("--judge needs ANTHROPIC_API_KEY set (answer generation + grading spend Claude tokens)")
					}
					sb = newAnthropicStageB(genModel, judgeModel, !noGenThinking)
				case providerVertex:
					v, err := newVertexStageB(ctx, harnessSpecs(cfg, 0), region, genModel, judgeModel)
					if err != nil {
						return err
					}
					fmt.Printf("  judge: provider=%s endpoint=%s\n", providerVertex, v.describe())
					sb = v
				}
				run.jdg = newJudger(sb, judgeDebug)
				fmt.Printf("  judge: provider=%s gen=%s judge=%s gen_thinking=%v repeats=%d context=%s\n",
					provider, genModel, judgeModel, provider == providerAnthropic && !noGenThinking, judgeRepeats, contextMode)
			}

			board := newLoCoMoBoard(topK, mode, ingestMode, speakers)
			for i, p := range plans {
				before := 0
				if fi != nil {
					before = fi.candidates
				}
				res := runLoCoMoConversation(ctx, store, run, ingest, p, i+1, len(plans))
				if fi != nil {
					res.candidates = fi.candidates - before
				}
				board.add(res)
			}

			board.print()
			if fi != nil {
				fmt.Printf("\n%s\n", fi.summary())
			}

			if out != "" {
				meta := locomoMeta{
					dataset: dataset, region: regionName, enterprise: enterprise,
					contextMode: contextMode, judgeRepeats: judgeRepeats,
					normalised: corpus.Normalised, dropped: corpus.Dropped,
				}
				if judge {
					meta.provider, meta.genModel, meta.judgeModel = provider, genModel, judgeModel
				}
				switch {
				case fi != nil:
					meta.form = &formOut{
						Sessions: fi.sessions, Wrote: fi.formed, Empty: fi.empty,
						Candidates: fi.candidates, Rejected: fi.rejected, Supersessions: fi.revised,
					}
				case rf != nil:
					meta.form = rf.Form
				}
				if err := board.writeJSON(out, meta); err != nil {
					return fmt.Errorf("write --out: %w", err)
				}
				fmt.Printf("\nwrote results to %s\n", out)
				// Said only when a workspace actually survived: a conversation whose
				// ingest failed was torn down whatever --keep says.
				kept := 0
				for _, c := range board.convs {
					if c.agentID != "" && c.err == "" {
						kept++
					}
				}
				switch {
				case !destroy && kept > 0:
					fmt.Printf("%d workspace(s) were KEPT: re-score them with --resume %s, and clean up with --resume %s --keep=false\n", kept, out, out)
				case !destroy:
					fmt.Println("no workspace survived (every ingest failed and was torn down), so there is nothing to resume or clean up")
				}
			}
			glog.Flush()
			return nil
		},
	}

	cmd.Flags().SortFlags = false
	cmd.Flags().StringVar(&dataset, "dataset", "", "Path to locomo10.json (github.com/snap-research/locomo) (REQUIRED)")
	cmd.Flags().StringVar(&region, "region", "", "Jennah region id to target (empty = config defaultRegion); must have an embeddingEndpoint")
	cmd.Flags().StringVar(&enterprise, "enterprise", "00000000-0000-4000-8000-000000000001", "Enterprise UUID used as the test tenant")
	cmd.Flags().StringVar(&convFilter, "conversations", "", "Comma-separated conversation id allowlist (e.g. conv-26,conv-30). A conversation is the unit of ingest cost; an id that matches nothing is an error")
	cmd.Flags().StringVar(&catFilter, "categories", "", "Comma-separated category allowlist, by number (1-5) or name (multi-hop, temporal, open-domain, single-hop, adversarial)")
	cmd.Flags().StringVar(&questionFilter, "questions", "", "Comma-separated question id allowlist (conv-26/q3). Applied BEFORE --per-category/--limit; an id that matches nothing, or names a question the loader dropped, is an error")
	cmd.Flags().IntVar(&perCategory, "per-category", 0, "Take the first N questions of EACH category in EACH selected conversation (0 = off). Per conversation rather than globally, so a small sample still spans all ten conversations")
	cmd.Flags().IntVar(&limit, "limit", 0, "Max questions overall (0 = all), applied last, in conversation order")
	cmd.Flags().IntVar(&topK, "topk", 10, "Semantic top-k retrieved per question")
	cmd.Flags().BoolVar(&formIngest, "form", false, "Ingest through memory:form instead of one chunk per turn: each conversation's sessions formed in order into its one workspace, each session anchored at its corpus date. SPENDS REAL MODEL TOKENS: 2 generative calls per SESSION (272 sessions for the whole corpus)")
	cmd.Flags().DurationVar(&formTimeout, "form-timeout", 0, "Per-call deadline for the formation model under --form (0 = the region's own configured bound, which is what production applies)")
	cmd.Flags().StringVar(&speakers, "speaker-roles", speakersUsers, "How the two human speakers are submitted to formation: 'users' (DEFAULT, both as user turns carrying the speaker's name) or 'ab' (speaker B as the assistant, a MEASURED ALTERNATIVE). Recorded in the results file on both arms; on per-turn ingest it does not reach the platform and the run says so")
	cmd.Flags().IntVar(&batch, "batch", 64, "Chunks embedded+committed per memory:commit transaction during per-turn ingest")
	cmd.Flags().IntVar(&workers, "workers", 4, "Concurrent commit transactions per conversation during per-turn ingest")
	cmd.Flags().StringVar(&mode, "retrieval-mode", "vector", "Retrieval mode under measurement: 'vector' or 'hybrid'")
	cmd.Flags().StringVar(&out, "out", "", "Path to write the results as JSON. With --keep this file is the HANDLE to the workspaces the run left behind")
	cmd.Flags().BoolVar(&keep, "keep", false, "Do not destroy each conversation's workspace after its last question. Pair it with --out. Under --resume the default flips to keeping, so --keep=false is how a resumed run cleans up")
	cmd.Flags().StringVar(&resume, "resume", "", "Score the workspaces recorded in a previous run's --out file instead of ingesting. Takes region, enterprise, ingest mode and speaker mapping from the file, refuses the flags that shape an ingest, verifies every workspace before touching it, and KEEPS them unless --keep=false. Any question of a recorded conversation can be scored, so widening a sample costs judge tokens only")
	cmd.Flags().StringVar(&contextMode, "context", ctxRanked, "How the generator's context is assembled (--judge): 'ranked', 'rounds', 'history', 'source', 'attributed' or 'combined', as in jennah longmemeval. Retrieval metrics are identical in every mode")
	cmd.Flags().BoolVar(&dryRun, "dry-run", false, "Print the selection's shape and projected cost (chunks, formation calls, stage-B calls) and exit. Reads no --config and contacts nothing")
	cmd.Flags().BoolVar(&judge, "judge", false, "Stage B: generate an answer from the retrieved context and LLM-judge it, through --provider")
	cmd.Flags().IntVar(&judgeRepeats, "judge-repeats", 1, "Generate and judge each question N times and report the MEAN correctness (--judge); 3 is the convention for any comparison")
	cmd.Flags().StringVar(&provider, "provider", providerVertex, "Which inference provider runs stage B (--judge): 'vertex' or 'anthropic', as in jennah longmemeval")
	cmd.Flags().StringVar(&genModel, "gen-model", "", "Model for answer generation (--judge); empty means the provider's default")
	cmd.Flags().StringVar(&judgeModel, "judge-model", "", "Model for grading (--judge); empty means the provider's default")
	cmd.Flags().BoolVar(&noGenThinking, "no-gen-thinking", false, "Disable adaptive thinking on the generation call (--judge, anthropic)")
	cmd.Flags().BoolVar(&judgeDebug, "judge-debug", false, "Print each question's assembled context, reference and per-draw verdict (--judge)")
	return cmd
}

const (
	// locomoAgentName is the workspace name every workspace this harness creates
	// carries, and what --resume vouches for: an id in a results file is input,
	// not authority.
	locomoAgentName = "locomo"

	// locomoUnavailableReference is the reference an adversarial item is judged
	// against. SYNTHESISED, never the corpus's adversarial_answer, which is the trap
	// (design D5). It is the shape the shared judge prompt already grades: "if the
	// reference answer indicates the information is unavailable, an answer that
	// appropriately declines is CORRECT; a fabricated answer is INCORRECT".
	locomoUnavailableReference = "The conversation does not contain this information; it is not mentioned, so the correct answer is that the information is not available."
)

// locomoIngestFlags are the flags that describe an ingest, refused under --resume by
// name (spec "A results file describes a run well enough to score it again").
var locomoIngestFlags = []string{"form", "form-timeout", "speaker-roles", "batch", "workers"}

func refuseIngestFlags(cmd *cobra.Command) error {
	for _, f := range locomoIngestFlags {
		if cmd.Flags().Changed(f) {
			return fmt.Errorf("--%s does not apply to --resume: the ingest it describes already happened, and the results file records what it did", f)
		}
	}
	return nil
}

// locomoStore is the part of the store the harness drives, so the run loop can be
// tested over a fake.
type locomoStore interface {
	stageBStore
	InsertAgent(ctx context.Context, dbPath string, a *agentstore.Agent) error
	GetAgent(ctx context.Context, enterpriseID, agentInstanceID string) (*agentstore.Agent, error)
	DestroyAgent(ctx context.Context, dbPath, enterpriseID, agentInstanceID string) (*agentstore.Receipt, error)
	CommitMemory(ctx context.Context, dbPath, entID string, sc agentstore.ScopeSet, c *agentstore.MemoryCommit) (*agentstore.CommitReceipt, error)
}

var _ locomoStore = (*agentstore.Store)(nil)

// --- Selection -----------------------------------------------------------------

// locomoPlan is one conversation to run and the questions selected from it.
type locomoPlan struct {
	conv      *locomoConversation
	questions []locomoQuestion
	// resume is the conversation's record in the results file being resumed, or nil
	// on an ingesting run.
	resume *locomoConvOut
}

// splitList reads a comma-separated flag into its non-empty, trimmed entries.
func splitList(s string) []string {
	var out []string
	for _, f := range strings.Split(s, ",") {
		if f = strings.TrimSpace(f); f != "" {
			out = append(out, f)
		}
	}
	return out
}

// selectLoCoMo applies --conversations, --categories, --questions, --per-category
// and --limit, and returns the conversations that have at least one selected
// question, each with its selection.
//
// IT SELECTS QUESTIONS, NEVER THE HAYSTACK (design D9). Each returned conversation
// is ingested whole, every session and every turn, whichever of its questions were
// chosen; the only thing a selection removes from ingest is a conversation none of
// whose questions survived. A haystack thinned to the sampled questions' evidence
// would be a different and easier benchmark.
//
// An allowlist entry that matches nothing is an error, before anything is ingested,
// so a typo cannot silently shrink a sample.
func selectLoCoMo(convs []*locomoConversation, dropped []locomoDrop, convFilter, catFilter, questionFilter string, perCategory, limit int, population string) ([]locomoPlan, error) {
	if ids := splitList(convFilter); len(ids) > 0 {
		want := map[string]bool{}
		for _, id := range ids {
			want[id] = true
		}
		var kept []*locomoConversation
		for _, c := range convs {
			if want[c.ID] {
				kept = append(kept, c)
				delete(want, c.ID)
			}
		}
		if len(want) > 0 {
			return nil, fmt.Errorf("--conversations: no conversation in the %s has id %s", population, strings.Join(sortedKeys(want), ", "))
		}
		convs = kept
	}
	cats := map[int]bool{}
	for _, name := range splitList(catFilter) {
		c, ok := locomoCategoryByName(name)
		if !ok {
			return nil, fmt.Errorf("--categories: %q is not a LoCoMo category (1-5, or multi-hop, temporal, open-domain, single-hop, adversarial)", name)
		}
		cats[c] = true
	}
	wantQ := map[string]bool{}
	for _, id := range splitList(questionFilter) {
		wantQ[id] = true
	}

	var plans []locomoPlan
	for _, c := range convs {
		var sel []locomoQuestion
		seen := map[int]int{}
		for _, q := range c.Questions {
			if len(cats) > 0 && !cats[q.Category] {
				continue
			}
			if len(wantQ) > 0 {
				if !wantQ[q.ID] {
					continue
				}
				delete(wantQ, q.ID)
			}
			if perCategory > 0 {
				if seen[q.Category] >= perCategory {
					continue
				}
				seen[q.Category]++
			}
			sel = append(sel, q)
		}
		if len(sel) > 0 {
			plans = append(plans, locomoPlan{conv: c, questions: sel})
		}
	}
	if len(wantQ) > 0 {
		droppedBy := map[string]string{}
		for _, d := range dropped {
			droppedBy[d.QuestionID] = d.EvidenceID
		}
		var msgs []string
		for _, id := range sortedKeys(wantQ) {
			if ev, ok := droppedBy[id]; ok {
				msgs = append(msgs, fmt.Sprintf("%s (dropped by the loader: evidence id %q does not resolve)", id, ev))
			} else {
				msgs = append(msgs, id)
			}
		}
		return nil, fmt.Errorf("--questions: no selectable question in the %s has id %s", population, strings.Join(msgs, ", "))
	}
	if limit > 0 {
		left := limit
		var kept []locomoPlan
		for _, p := range plans {
			if left == 0 {
				break
			}
			if len(p.questions) > left {
				p.questions = p.questions[:left]
			}
			left -= len(p.questions)
			kept = append(kept, p)
		}
		plans = kept
	}
	return plans, nil
}

func sortedKeys(m map[string]bool) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// planShape measures what a selection will ingest and score.
func planShape(plans []locomoPlan) locomoShape {
	convs := make([]*locomoConversation, 0, len(plans))
	qs := map[string][]locomoQuestion{}
	for _, p := range plans {
		convs = append(convs, p.conv)
		qs[p.conv.ID] = p.questions
	}
	return shapeOf(convs, qs)
}

// printDefects lists what the loader normalised and dropped in the selected
// conversations, so a run's denominator is traceable to what the loader did.
func printDefects(corpus *locomoCorpus, plans []locomoPlan) {
	in := map[string]bool{}
	for _, p := range plans {
		in[p.conv.ID] = true
	}
	for _, p := range plans {
		for _, q := range p.questions {
			if q.Normalised != "" {
				fmt.Printf("  evidence normalised: %s %s\n", q.ID, q.Normalised)
			}
		}
	}
	for _, d := range corpus.Dropped {
		if in[strings.SplitN(d.QuestionID, "/", 2)[0]] {
			fmt.Printf("  question DROPPED: %s (evidence id %q does not resolve)\n", d.QuestionID, d.EvidenceID)
		}
	}
	fmt.Printf("  loader: %d question(s) normalised, %d dropped across the whole corpus\n", corpus.Normalised, len(corpus.Dropped))
}

// projectCost is --dry-run's accounting: what a run of this selection would write
// and call, before anything is spent.
func projectCost(plans []locomoPlan, s locomoShape, ingest string, batch int, judge bool, repeats int, resumed bool) string {
	var b strings.Builder
	switch {
	case resumed:
		b.WriteString("  projection: resume, so nothing is ingested\n")
	case ingest == ingestForm:
		// The formation calls are per session that has at least one turn to submit.
		sessions := 0
		for _, p := range plans {
			for _, sess := range p.conv.Sessions {
				for _, t := range sess.Turns {
					if renderLoCoMoTurn("", t) != "" {
						sessions++
						break
					}
				}
			}
		}
		fmt.Fprintf(&b, "  projection: formation sessions=%d formation model calls=%d (2 per session), sequential per conversation\n", sessions, 2*sessions)
	default:
		commits := 0
		for _, p := range plans {
			n := len(locomoPerTurnChunks(p.conv))
			commits += (n + max(batch, 1) - 1) / max(batch, 1)
		}
		fmt.Fprintf(&b, "  projection: per-turn chunks=%d (embedded once each) commits=%d at --batch %d\n", s.turns, commits, batch)
	}
	fmt.Fprintf(&b, "  projection: queries=%d (one per question)", s.questions)
	if judge {
		fmt.Fprintf(&b, ", stage-B calls=%d (%d question(s) x %d draw(s) x generate+judge)", 2*s.questions*repeats, s.questions, repeats)
	}
	b.WriteString("\n")
	return b.String()
}

// --- The stage-B adapter -------------------------------------------------------

// locomoItem is a LoCoMo question as stage B reads it.
type locomoItem struct {
	q    locomoQuestion
	conv *locomoConversation
}

func (i locomoItem) promptText() string { return i.q.Text }

// promptDate is empty: the corpus gives a question no date, and the sessions carry
// theirs in every turn. Inventing one (the last session's, say) would be a guess the
// corpus does not license.
func (i locomoItem) promptDate() string { return "" }
func (i locomoItem) corpusLabels() (string, bool) {
	return locomoCategoryName(i.q.Category), i.q.isAdversarial()
}
func (i locomoItem) rounds() roundExpander { return locomoRounds{conv: i.conv} }

// reference is what the judge grades against: the corpus's answer, or for an
// adversarial item the synthesised statement of unavailability. Never the trap.
func (i locomoItem) reference() string {
	if i.q.isAdversarial() {
		return locomoUnavailableReference
	}
	return rawAnswerText(i.q.Answer)
}

// locomoRounds expands per-turn hits to their round. The chunk id is the dataset's
// own turn id, so the turn is a lookup rather than arithmetic.
type locomoRounds struct{ conv *locomoConversation }

// locomoPartner is the other half of a turn's round: the nearest preceding turn the
// ingest wrote, which is what the turn replies to, or for a session's opening turn
// the nearest following one. Two humans, so the rule is symmetric where
// LongMemEval's is user-to-assistant.
func locomoPartner(sess locomoSession, ti int) (int, bool) {
	for i := ti - 1; i >= 0; i-- {
		if renderLoCoMoTurn("", sess.Turns[i]) != "" {
			return i, true
		}
	}
	for i := ti + 1; i < len(sess.Turns); i++ {
		if renderLoCoMoTurn("", sess.Turns[i]) != "" {
			return i, true
		}
	}
	return 0, false
}

func (r locomoRounds) expandRounds(matches []agentstore.SemanticMatch) (string, bool, bool) {
	if len(matches) == 0 {
		return "", false, false
	}
	turns := map[int]map[int]bool{}
	add := func(si, ti int) {
		if turns[si] == nil {
			turns[si] = map[int]bool{}
		}
		turns[si][ti] = true
	}
	for _, m := range matches {
		p, ok := r.conv.pos[m.ChunkID]
		if !ok {
			return "", false, false
		}
		add(p.session, p.turn)
		if pi, found := locomoPartner(r.conv.Sessions[p.session], p.turn); found {
			add(p.session, pi)
		}
	}
	order := make([]int, 0, len(turns))
	for si := range turns {
		order = append(order, si)
	}
	sort.Ints(order)
	dated := true
	for _, si := range order {
		if !r.conv.Sessions[si].Dated {
			dated = false
			break
		}
	}
	if dated {
		sort.SliceStable(order, func(i, j int) bool {
			return r.conv.Sessions[order[i]].When.Before(r.conv.Sessions[order[j]].When)
		})
	}
	var b strings.Builder
	for n, si := range order {
		sess := r.conv.Sessions[si]
		if n > 0 {
			b.WriteString("\n")
		}
		if date := sess.Date(); date != "" {
			fmt.Fprintf(&b, "Session %d (%s):\n", sess.Num, date)
		} else {
			fmt.Fprintf(&b, "Session %d:\n", sess.Num)
		}
		tis := make([]int, 0, len(turns[si]))
		for ti := range turns[si] {
			tis = append(tis, ti)
		}
		sort.Ints(tis)
		for _, ti := range tis {
			if line := renderLoCoMoTurn("", sess.Turns[ti]); line != "" {
				fmt.Fprintf(&b, "  %s\n", line)
			}
		}
	}
	return b.String(), dated, true
}

// --- Per-turn ingest and the evidence maps -------------------------------------

// locomoPerTurnChunks is the whole per-turn ingest for one conversation: one vector
// upsert per turn that renders, under the dataset's own turn id (design D2).
func locomoPerTurnChunks(conv *locomoConversation) []agentstore.VectorUpsert {
	var out []agentstore.VectorUpsert
	for _, sess := range conv.Sessions {
		for _, t := range sess.Turns {
			raw := renderLoCoMoTurn(sess.Date(), t)
			if raw == "" {
				continue
			}
			out = append(out, agentstore.VectorUpsert{
				ChunkID:      t.DiaID,
				RawContent:   raw,
				Generate:     true,
				ModelVersion: agentstore.EmbeddingModelName,
			})
		}
	}
	return out
}

// locomoPerTurnSessionChunks is which chunk the per-turn ingest wrote from which
// session: the per-conversation map the results file records.
func locomoPerTurnSessionChunks(conv *locomoConversation) map[string][]string {
	out := map[string][]string{}
	for _, sess := range conv.Sessions {
		for _, t := range sess.Turns {
			if renderLoCoMoTurn("", t) != "" {
				out[sess.ID()] = append(out[sess.ID()], t.DiaID)
			}
		}
	}
	return out
}

// sessionOf is the session id an evidence turn belongs to: a parse of the id, which
// the loader verified agrees with the session for every turn (design D2).
func sessionOf(diaID string) string {
	s, _, _ := parseDiaID(diaID)
	return fmt.Sprintf("session_%d", s)
}

// locomoPerTurnEvidence builds both of a question's maps on the per-turn arm.
//
// Turn-granular: its gold turns that ingest wrote. Session-granular: those same
// chunks grouped under their sessions, NOT every chunk of those sessions, mirroring
// perTurnEvidence's has_answer behaviour (design D3).
func locomoPerTurnEvidence(conv *locomoConversation, q locomoQuestion) (map[string]map[string]bool, []string) {
	written := map[string]bool{}
	for _, c := range locomoPerTurnChunks(conv) {
		written[c.ChunkID] = true
	}
	sessions := map[string]map[string]bool{}
	var turns []string
	for _, id := range q.Evidence {
		if !written[id] {
			continue
		}
		turns = append(turns, id)
		sid := sessionOf(id)
		if sessions[sid] == nil {
			sessions[sid] = map[string]bool{}
		}
		sessions[sid][id] = true
	}
	return sessions, turns
}

// locomoFormEvidence builds a question's session-granular map on the formation arm:
// for each session holding one of its gold turns, every chunk formation wrote from
// that session. Looser than the per-turn arm's by construction (a formed chunk can
// be attributed no more finely than its session), and stated wherever the arms are
// reported together. A session that wrote nothing contributes no entry, exactly as
// in formIngester.ingest.
func locomoFormEvidence(q locomoQuestion, sessionChunks map[string][]string) map[string]map[string]bool {
	out := map[string]map[string]bool{}
	for _, id := range q.Evidence {
		sid := sessionOf(id)
		if out[sid] != nil {
			continue
		}
		if chunks := sessionChunks[sid]; len(chunks) > 0 {
			set := make(map[string]bool, len(chunks))
			for _, c := range chunks {
				set[c] = true
			}
			out[sid] = set
		}
	}
	return out
}

// locomoIngestFunc ingests one conversation into a workspace, returning the chunks it
// wrote per session, the total, and the turns it skipped.
type locomoIngestFunc func(ctx context.Context, agentID string, conv *locomoConversation) (sessionChunks map[string][]string, chunks, skipped int, err error)

// perTurnIngest is the per-turn ingest: batched commits run concurrently, as the
// LongMemEval ingest's are, since the embedding call dominates each commit.
func perTurnIngest(store locomoStore, r *locomoRun) locomoIngestFunc {
	return func(ctx context.Context, agentID string, conv *locomoConversation) (map[string][]string, int, int, error) {
		ups := locomoPerTurnChunks(conv)
		batch := max(r.batch, 1)
		g, gctx := errgroup.WithContext(ctx)
		g.SetLimit(max(r.workers, 1))
		scope := agentstore.TrustedScope(agentID)
		for i := 0; i < len(ups); i += batch {
			b := ups[i:min(i+batch, len(ups))]
			g.Go(func() error {
				if _, err := store.CommitMemory(gctx, r.dbPath, r.enterprise, scope, &agentstore.MemoryCommit{Vectors: b}); err != nil {
					return fmt.Errorf("CommitMemory: %w", err)
				}
				return nil
			})
		}
		if err := g.Wait(); err != nil {
			return nil, 0, 0, err
		}
		skipped := 0
		for _, sess := range conv.Sessions {
			for _, t := range sess.Turns {
				if renderLoCoMoTurn("", t) == "" {
					skipped++
				}
			}
		}
		return locomoPerTurnSessionChunks(conv), len(ups), skipped, nil
	}
}

// --- The run loop --------------------------------------------------------------

// locomoRun is one run's fixed configuration.
type locomoRun struct {
	dbPath     string
	region     string
	enterprise string

	// Ingest shape, refused under --resume.
	batch    int
	workers  int
	ingest   string
	speakers string

	// Measurement, free to vary between an ingest and a resume of it.
	topK         int
	mode         agentstore.RetrievalMode
	jdg          *judger
	judgeRepeats int
	contextMode  string

	destroy bool
}

func (r *locomoRun) stageB() stageBRun {
	return stageBRun{
		dbPath: r.dbPath, enterprise: r.enterprise, topK: r.topK, mode: r.mode,
		jdg: r.jdg, judgeRepeats: r.judgeRepeats, contextMode: r.contextMode,
	}
}

// locomoResult is one question's outcome. The embedded questionResult carries the
// retrieval and stage-B fields the LongMemEval harness computes, computed by the same
// code; the rest is what this corpus adds.
type locomoResult struct {
	questionResult
	convID   string
	category int
	// turnEvidence is the turn-granular map: the question's written gold turns. Nil
	// on the formation arm, which has no turn coordinate (design D3).
	turnEvidence   []string
	turnsRetrieved int
	// reciprocalRank is 1/rank of the first retrieved chunk the session-granular map
	// accepts, 0 if none was retrieved.
	reciprocalRank float64
	// officialHits counts draws whose answer passed the official evaluator's
	// category-5 substring check. A secondary figure for comparability with
	// published numbers, never the score (design D5).
	officialHits int
	// err is set when the question failed; notRun when its conversation never got as
	// far as scoring it.
	err    string
	notRun bool
}

// turnCovered reports whether EVERY written gold turn was retrieved: the turn-
// granular strict metric.
func (r locomoResult) turnCovered() bool {
	return len(r.turnEvidence) > 0 && r.turnsRetrieved == len(r.turnEvidence)
}

// locomoConvResult is one conversation's outcome: its workspace, what ingest wrote,
// and every selected question's result.
type locomoConvResult struct {
	convID        string
	agentID       string
	ingest        string
	speakers      string
	sessions      int
	chunks        int
	skipped       int
	candidates    int
	sessionChunks map[string][]string
	// err is a conversation-level failure (ingest, or a resumed workspace that
	// failed its vouch check); every question is then not run.
	err     string
	results []locomoResult
}

// runLoCoMoConversation runs one conversation: one workspace, ingested once (or
// vouched for, under --resume), every selected question scored against it, and the
// workspace destroyed or kept after the last of them.
//
// FAILURE ISOLATION IS THE THING TO GET RIGHT (design D1). An ingest failure is
// conversation-fatal: the workspace is torn down and every question recorded as not
// run. A query or judging failure is question-local: reported and skipped, and the
// workspace the remaining questions need is left alone.
func runLoCoMoConversation(ctx context.Context, store locomoStore, r *locomoRun, ingest locomoIngestFunc, p locomoPlan, n, total int) locomoConvResult {
	res := locomoConvResult{convID: p.conv.ID, ingest: r.ingest, speakers: r.speakers, sessions: len(p.conv.Sessions)}
	notRun := func(why string) locomoConvResult {
		res.err = why
		for _, q := range p.questions {
			res.results = append(res.results, locomoResult{
				questionResult: questionResult{questionID: q.ID, qtype: locomoCategoryName(q.Category), abs: q.isAdversarial(), ingest: r.ingest},
				convID:         p.conv.ID, category: q.Category, notRun: true, err: why,
			})
		}
		fmt.Printf("  [%d/%d] %s: NOT RUN (%d question(s)): %s\n", n, total, p.conv.ID, len(p.questions), why)
		return res
	}

	if p.resume != nil {
		res.agentID, res.chunks, res.skipped, res.candidates = p.resume.AgentID, p.resume.Chunks, p.resume.SkippedTurns, p.resume.Candidates
		res.sessionChunks = p.resume.SessionChunks
		if err := vouchLoCoMo(ctx, store, r.enterprise, p.resume.AgentID); err != nil {
			return notRun(err.Error())
		}
	} else {
		res.agentID = uuid.NewString()
		if err := store.InsertAgent(ctx, r.dbPath, &agentstore.Agent{
			EnterpriseID:    r.enterprise,
			AgentInstanceID: res.agentID,
			AgentName:       locomoAgentName,
			// Written for the reason the LongMemEval harness writes it: the formation
			// handler resolves the scope's region from this row.
			Region: r.region,
			Status: agentstore.StatusActive,
		}); err != nil {
			return notRun(fmt.Sprintf("InsertAgent: %v", err))
		}
		sessionChunks, chunks, skipped, err := ingest(ctx, res.agentID, p.conv)
		if err != nil {
			// Torn down whatever --keep says: a half-ingested workspace is not a
			// handle to anything a results file could describe.
			if _, derr := store.DestroyAgent(ctx, r.dbPath, r.enterprise, res.agentID); derr != nil {
				fmt.Printf("    ! cleanup DestroyAgent(%s) failed (workspace left behind): %v\n", res.agentID, derr)
			}
			id := res.agentID
			res.agentID = ""
			return notRun(fmt.Sprintf("ingest of %s into %s failed: %v", p.conv.ID, id, err))
		}
		res.sessionChunks, res.chunks, res.skipped = sessionChunks, chunks, skipped
	}
	fmt.Printf("  [%d/%d] %s: workspace=%s sessions=%d chunks=%d skipped=%d questions=%d\n",
		n, total, p.conv.ID, res.agentID, res.sessions, res.chunks, res.skipped, len(p.questions))

	scope := agentstore.TrustedScope(res.agentID)
	for qi, q := range p.questions {
		sessionEv, turnEv := locomoEvidenceFor(p, q, r.ingest, res.sessionChunks)
		qr, err := scoreLoCoMoQuestion(ctx, store, r, scope, locomoItem{q: q, conv: p.conv}, sessionEv, turnEv)
		if err != nil {
			fmt.Printf("    [%d/%d] %s (%s): ERROR: %v\n", qi+1, len(p.questions), q.ID, locomoCategoryName(q.Category), err)
			res.results = append(res.results, locomoResult{
				questionResult: questionResult{questionID: q.ID, qtype: locomoCategoryName(q.Category), abs: q.isAdversarial(), ingest: r.ingest},
				convID:         p.conv.ID, category: q.Category, err: err.Error(),
			})
			continue
		}
		qr.agentID = res.agentID
		res.results = append(res.results, qr)
		verdict := ""
		switch {
		case qr.judged && qr.judgeDraws > 1:
			verdict = fmt.Sprintf(" answer=%d/%d", qr.judgeCorrect, qr.judgeDraws)
		case qr.judged:
			verdict = fmt.Sprintf(" answer=%s", map[bool]string{true: "CORRECT", false: "WRONG"}[qr.correct])
		}
		turns := ""
		if qr.turnEvidence != nil {
			turns = fmt.Sprintf(" turns=%d/%d", qr.turnsRetrieved, len(qr.turnEvidence))
		}
		fmt.Printf("    [%d/%d] %s (%s): sessions=%d/%d%s rr=%.2f%s\n",
			qi+1, len(p.questions), q.ID, locomoCategoryName(q.Category), qr.coveredSessions, qr.answerSessions, turns, qr.reciprocalRank, verdict)
	}

	// Only after the last question, and only a workspace this run created or
	// vouched for: notRun returned above for every other case.
	if r.destroy {
		if _, derr := store.DestroyAgent(ctx, r.dbPath, r.enterprise, res.agentID); derr != nil {
			fmt.Printf("    ! cleanup DestroyAgent(%s) failed (workspace left behind): %v\n", res.agentID, derr)
		}
	}
	return res
}

// vouchLoCoMo is the resume check: the workspace exists under the run's enterprise
// and carries this harness's name. A results file is a text file anyone can edit,
// so an id in it is input, not authority.
func vouchLoCoMo(ctx context.Context, store locomoStore, enterprise, agentID string) error {
	agent, err := store.GetAgent(ctx, enterprise, agentID)
	if err != nil {
		if errors.Is(err, agentstore.ErrAgentNotFound) {
			return fmt.Errorf("workspace %s is not under enterprise %s (destroyed, or the file is from another tenant); nothing was read or written", agentID, enterprise)
		}
		return fmt.Errorf("GetAgent(%s): %w", agentID, err)
	}
	if agent.AgentName != locomoAgentName {
		return fmt.Errorf("workspace %s is named %q, not %q: this harness did not create it, so it is neither queried nor destroyed", agentID, agent.AgentName, locomoAgentName)
	}
	return nil
}

// locomoEvidenceFor is the map a question is scored against. On a resumed run a
// question the file recorded is scored against the RECORDED maps, so a later change
// to a builder cannot silently re-score an old run against a map it never used; a
// question the file did not record (a widened sample) is derived from the dataset on
// the per-turn arm and from the recorded per-session chunks on the formation arm.
func locomoEvidenceFor(p locomoPlan, q locomoQuestion, ingest string, sessionChunks map[string][]string) (map[string]map[string]bool, []string) {
	if p.resume != nil {
		if rec, ok := p.resume.recorded[q.ID]; ok {
			return evidenceIn(rec.EvidenceSessions), rec.EvidenceTurns
		}
	}
	if ingest == ingestForm {
		return locomoFormEvidence(q, sessionChunks), nil
	}
	return locomoPerTurnEvidence(p.conv, q)
}

// scoreLoCoMoQuestion queries one question against its conversation's workspace,
// scores retrieval at both granularities on the chunks the query returned, and
// optionally judges the answer through the shared stage B.
func scoreLoCoMoQuestion(ctx context.Context, store locomoStore, r *locomoRun, scope agentstore.ScopeSet,
	item locomoItem, sessionEv map[string]map[string]bool, turnEv []string,
) (locomoResult, error) {
	res := locomoResult{
		questionResult: questionResult{
			questionID: item.q.ID, ingest: r.ingest, evidence: sessionEv, contextMode: r.contextMode,
			qtype: locomoCategoryName(item.q.Category),
		},
		convID: item.q.ConvID, category: item.q.Category, turnEvidence: turnEv,
	}
	qres, err := store.QueryMemory(ctx, r.dbPath, r.enterprise, scope, &agentstore.MemoryQuery{
		Semantic: &agentstore.SemanticQuery{QueryText: item.q.Text, Limit: int32(r.topK), Mode: r.mode},
	})
	if err != nil {
		return locomoResult{}, fmt.Errorf("QueryMemory: %w", err)
	}
	scoreLoCoMoRetrieval(&res, sessionEv, turnEv, qres.Semantic)
	// Marked AFTER retrieval scoring: scoreRetrieval skips abstention items because
	// LongMemEval's carry no evidence, and LoCoMo's adversarial items do (design D5).
	res.abs = item.q.isAdversarial()

	if r.jdg != nil {
		answers, err := runStageB(ctx, store, r.stageB(), scope, item, item.reference(), qres.Semantic, sessionEv, &res.questionResult)
		if err != nil {
			return locomoResult{}, err
		}
		if item.q.isAdversarial() {
			for _, a := range answers {
				if officialAbstains(a) {
					res.officialHits++
				}
			}
		}
	}
	return res, nil
}

// scoreLoCoMoRetrieval computes every retrieval metric over the matches the query
// RETURNED, before any context assembly (spec "Retrieval metrics do not depend on
// context assembly").
//
// The session-granular metrics are scoreRetrieval's, called rather than copied, so
// cover@k, srecall and any@k mean here exactly what they mean in the LongMemEval
// record. MRR and the turn-granular counts are this corpus's additions.
func scoreLoCoMoRetrieval(res *locomoResult, sessionEv map[string]map[string]bool, turnEv []string, matches []agentstore.SemanticMatch) {
	res.abs = false
	scoreRetrieval(&res.questionResult, sessionEv, matches)
	retrieved := make(map[string]bool, len(matches))
	for _, m := range matches {
		retrieved[m.ChunkID] = true
	}
	for rank, m := range matches {
		accepted := false
		for _, ev := range sessionEv {
			if ev[m.ChunkID] {
				accepted = true
				break
			}
		}
		if accepted {
			res.reciprocalRank = 1 / float64(rank+1)
			break
		}
	}
	res.turnEvidence, res.turnsRetrieved = turnEv, 0
	for _, id := range turnEv {
		if retrieved[id] {
			res.turnsRetrieved++
		}
	}
}

// officialAbstains is the official evaluator's category-5 rule: the output contains
// "no information available" or "not mentioned".
func officialAbstains(answer string) bool {
	a := strings.ToLower(answer)
	return strings.Contains(a, "no information available") || strings.Contains(a, "not mentioned")
}

// --- Scoreboard ----------------------------------------------------------------

// locomoBoard aggregates a run's conversations.
type locomoBoard struct {
	topK     int
	mode     string
	ingest   string
	speakers string
	convs    []locomoConvResult
}

func newLoCoMoBoard(topK int, mode, ingest, speakers string) *locomoBoard {
	return &locomoBoard{topK: topK, mode: mode, ingest: ingest, speakers: speakers}
}

func (b *locomoBoard) add(c locomoConvResult) { b.convs = append(b.convs, c) }

// locomoCatStat is one category's aggregate over the questions that were scored.
type locomoCatStat struct {
	n          int // retrieval-scored questions
	fullCovers int
	anyHits    int
	covSum     float64
	rrSum      float64
	// The turn-granular counts, per-turn arm only.
	turnN      int
	turnFull   int
	turnRecall float64
	// skipped counts questions with no session-granular evidence to score against
	// (on the formation arm, an evidence session that wrote nothing).
	skipped int
	// Stage B.
	judged       int
	draws        int
	correctDraws int
	accSum       float64
	officialHits int
	// Errors and not-run, kept out of every denominator above.
	failed int
	notRun int
}

func (b *locomoBoard) stats() (map[int]*locomoCatStat, []int) {
	byCat := map[int]*locomoCatStat{}
	for _, c := range b.convs {
		for _, r := range c.results {
			st := byCat[r.category]
			if st == nil {
				st = &locomoCatStat{}
				byCat[r.category] = st
			}
			switch {
			case r.notRun:
				st.notRun++
				continue
			case r.err != "":
				st.failed++
				continue
			}
			if r.scored {
				st.n++
				st.covSum += r.coverage()
				st.rrSum += r.reciprocalRank
				if r.fullyCovered() {
					st.fullCovers++
				}
				if r.anyHit {
					st.anyHits++
				}
			} else {
				st.skipped++
			}
			if len(r.turnEvidence) > 0 {
				st.turnN++
				st.turnRecall += float64(r.turnsRetrieved) / float64(len(r.turnEvidence))
				if r.turnCovered() {
					st.turnFull++
				}
			}
			if r.judged {
				st.judged++
				st.draws += r.judgeDraws
				st.correctDraws += r.judgeCorrect
				st.accSum += r.answerRate()
				st.officialHits += r.officialHits
			}
		}
	}
	cats := make([]int, 0, len(byCat))
	for c := range byCat {
		cats = append(cats, c)
	}
	sort.Ints(cats)
	return byCat, cats
}

// accuracySplit is the two populations a LoCoMo accuracy is reported over, because
// published figures disagree on which they mean (spec "Adversarial items are scored
// as abstentions and reported both ways").
type accuracySplit struct {
	allN, answerableN     int
	allAcc, answerableAcc float64
	advDraws, advOfficial int
}

func splitAccuracy(byCat map[int]*locomoCatStat) accuracySplit {
	var s accuracySplit
	var allSum, ansSum float64
	for c, st := range byCat {
		s.allN += st.judged
		allSum += st.accSum
		if c == locomoAdversarial {
			s.advDraws += st.draws
			s.advOfficial += st.officialHits
			continue
		}
		s.answerableN += st.judged
		ansSum += st.accSum
	}
	s.allAcc = rateVal64(allSum, s.allN)
	s.answerableAcc = rateVal64(ansSum, s.answerableN)
	return s
}

func (b *locomoBoard) print() {
	k := b.topK
	byCat, cats := b.stats()
	perTurn := b.ingest == ingestPerTurn

	// Ingest cost per conversation, apart from scoring cost: the two scale with
	// different things, and a single total hides which half a change paid for.
	fmt.Printf("\n=== LoCoMo ingest (%s, speakers=%s) ===\n", b.ingest, b.speakers)
	fmt.Printf("%-10s %-36s %8s %7s %7s %10s | %9s %6s %7s\n", "conv", "workspace", "sessions", "chunks", "skipped", "candidates", "questions", "draws", "not-run")
	var tq, td, tnr int
	for _, c := range b.convs {
		q, d, nr := 0, 0, 0
		for _, r := range c.results {
			if r.notRun {
				nr++
				continue
			}
			q++
			d += r.judgeDraws
		}
		tq, td, tnr = tq+q, td+d, tnr+nr
		ws := c.agentID
		if c.err != "" && ws == "" {
			ws = "(none)"
		}
		fmt.Printf("%-10s %-36s %8d %7d %7d %10d | %9d %6d %7d\n", c.convID, ws, c.sessions, c.chunks, c.skipped, c.candidates, q, d, nr)
	}
	fmt.Printf("%-10s %-36s %8s %7s %7s %10s | %9d %6d %7d\n", "TOTAL", "", "", "", "", "", tq, td, tnr)

	fmt.Printf("\n=== LoCoMo retrieval (top-%d, mode=%s, ingest=%s) ===\n", k, b.mode, b.ingest)
	head := fmt.Sprintf("%-13s %5s %9s %8s %8s %6s %5s", "category", "n", fmt.Sprintf("cover@%d", k), "srecall", fmt.Sprintf("any@%d", k), "mrr", "skip")
	if perTurn {
		head += fmt.Sprintf(" | %10s %8s", fmt.Sprintf("tcover@%d", k), "trecall")
	}
	fmt.Println(head)
	var tot locomoCatStat
	row := func(name string, st locomoCatStat) {
		line := fmt.Sprintf("%-13s %5d %9s %8s %8s %6s %5d", name, st.n, pct(st.fullCovers, st.n), ratio(st.covSum, st.n), pct(st.anyHits, st.n), ratio(st.rrSum, st.n), st.skipped)
		if perTurn {
			line += fmt.Sprintf(" | %10s %8s", pct(st.turnFull, st.turnN), ratio(st.turnRecall, st.turnN))
		}
		fmt.Println(line)
	}
	for _, c := range cats {
		st := byCat[c]
		row(fmt.Sprintf("%d %s", c, locomoCategoryName(c)), *st)
		tot.n += st.n
		tot.fullCovers += st.fullCovers
		tot.anyHits += st.anyHits
		tot.covSum += st.covSum
		tot.rrSum += st.rrSum
		tot.skipped += st.skipped
		tot.turnN += st.turnN
		tot.turnFull += st.turnFull
		tot.turnRecall += st.turnRecall
		tot.failed += st.failed
		tot.notRun += st.notRun
	}
	row("OVERALL", tot)
	fmt.Printf("\nSESSION-granular (the only granularity compared across arms): cover@%d = every evidence\n", k)
	fmt.Printf("session had an accepted chunk in top-%d; srecall = mean fraction of evidence sessions covered;\n", k)
	fmt.Printf("any@%d = at least one; mrr = mean 1/rank of the first accepted chunk.\n", k)
	if perTurn {
		fmt.Printf("TURN-granular (per-turn arm only, NOT comparable to a formation run): tcover@%d = every gold\n", k)
		fmt.Printf("turn retrieved; trecall = mean fraction of gold turns retrieved (the official evaluator's recall_acc).\n")
		fmt.Println("Per-turn accepts only an evidence session's GOLD turns; formation accepts every chunk formed from it.")
	} else {
		fmt.Println("Formation accepts EVERY chunk formed from an evidence session, looser than per-turn's gold turns, so")
		fmt.Println("its coverage is flattered by whatever the session's non-evidence turns contributed.")
	}
	if tot.failed > 0 || tot.notRun > 0 {
		fmt.Printf("%d question(s) failed and %d were not run; both are excluded from every figure above.\n", tot.failed, tot.notRun)
	}

	// The agent-attributed share, printed by the gated modes, so a gate firing on a
	// human persona is visible rather than assumed (design D4).
	var agentF, userF int
	for _, c := range b.convs {
		for _, r := range c.results {
			agentF += r.agentFacts
			userF += r.userFacts
		}
	}
	if agentF+userF > 0 {
		fmt.Printf("ATTRIBUTION  %d of %d expandable chunk(s) classified agent-attributed (%s) under speakers=%s\n",
			agentF, agentF+userF, pct(agentF, agentF+userF), b.speakers)
	}

	acc := splitAccuracy(byCat)
	if acc.allN == 0 {
		return
	}
	fmt.Printf("\n=== LoCoMo answer accuracy (LLM-judged, top-%d context, speakers=%s) ===\n", k, b.speakers)
	fmt.Printf("%-24s %5s %7s %8s\n", "category", "n", "draws", "accuracy")
	for _, c := range cats {
		st := byCat[c]
		fmt.Printf("%-24s %5d %7d %8s\n", fmt.Sprintf("%d %s", c, locomoCategoryName(c)), st.judged, st.draws, pctf(st.accSum, st.judged))
	}
	fmt.Printf("%-24s %5d %7s %8s\n", "ALL QUESTIONS", acc.allN, "", pctf(acc.allAcc*float64(acc.allN), acc.allN))
	fmt.Printf("%-24s %5d %7s %8s\n", "ANSWERABLE ONLY", acc.answerableN, "", pctf(acc.answerableAcc*float64(acc.answerableN), acc.answerableN))
	fmt.Println("\naccuracy = MEAN over questions of (draws judged correct / draws). ALL counts adversarial items")
	fmt.Println("(judged correct when the answer declines); ANSWERABLE excludes them. Name which one you quote.")
	if acc.advDraws > 0 {
		fmt.Printf("adversarial, official substring check (\"no information available\" / \"not mentioned\"): %d of %d draws (%s).\n",
			acc.advOfficial, acc.advDraws, pct(acc.advOfficial, acc.advDraws))
		fmt.Println("Secondary and labelled: it measures phrasing compliance, not memory. The judged figure is the score.")
	}
}

// --- Results file --------------------------------------------------------------

// locomoCategoryOut is one category's aggregate in the results file. Every metric's
// name carries its granularity, and the file's `granularity` map says so in words.
type locomoCategoryOut struct {
	Category      int     `json:"category"`
	Name          string  `json:"name"`
	N             int     `json:"n"`
	CoverAtK      float64 `json:"session_cover_at_k"`
	SessionRecall float64 `json:"session_recall"`
	AnyAtK        float64 `json:"session_any_at_k"`
	MRR           float64 `json:"session_mrr"`
	Skipped       int     `json:"skipped"`
	TurnN         int     `json:"turn_n,omitempty"`
	TurnCoverAtK  float64 `json:"turn_cover_at_k,omitempty"`
	TurnRecall    float64 `json:"turn_recall,omitempty"`
	Judged        int     `json:"judged"`
	Draws         int     `json:"draws"`
	CorrectDraws  int     `json:"correct_draws"`
	Accuracy      float64 `json:"answer_accuracy"`
	OfficialHits  int     `json:"official_abstain_draws,omitempty"`
	Failed        int     `json:"failed"`
	NotRun        int     `json:"not_run"`
}

// locomoAccuracyOut is the dual accuracy report, each figure with its denominator.
type locomoAccuracyOut struct {
	AllQuestions        float64 `json:"all_questions"`
	AllN                int     `json:"all_questions_n"`
	AnswerableOnly      float64 `json:"answerable_only"`
	AnswerableN         int     `json:"answerable_only_n"`
	AdversarialDraws    int     `json:"adversarial_draws"`
	AdversarialOfficial int     `json:"adversarial_official_abstain_draws"`
}

// locomoConvOut is one conversation's record: the per-conversation section a resume
// needs, and that a file without is refused for.
type locomoConvOut struct {
	ConversationID string `json:"conversation_id"`
	AgentID        string `json:"agent_id"`
	Ingest         string `json:"ingest"`
	Speakers       string `json:"speaker_roles"`
	Sessions       int    `json:"sessions"`
	Chunks         int    `json:"chunks_ingested"`
	SkippedTurns   int    `json:"skipped_turns"`
	Candidates     int    `json:"formation_candidates,omitempty"`
	// SessionChunks is which chunk ingest wrote from which session. On the formation
	// arm it is the session-granular evidence map itself (every chunk of an evidence
	// session is accepted), and the only place it exists: it cannot be re-derived.
	SessionChunks map[string][]string `json:"session_chunks"`
	Error         string              `json:"error,omitempty"`

	// recorded is this conversation's question records, indexed on read.
	recorded map[string]locomoQuestionOut
}

// locomoQuestionOut is one question's record.
type locomoQuestionOut struct {
	QuestionID     string `json:"question_id"`
	ConversationID string `json:"conversation_id"`
	Category       int    `json:"category"`
	Adversarial    bool   `json:"adversarial"`
	// EvidenceSessions is the session-granular map the question was scored against;
	// EvidenceTurns the turn-granular one, per-turn arm only.
	EvidenceSessions map[string][]string `json:"evidence_sessions"`
	EvidenceTurns    []string            `json:"evidence_turns,omitempty"`
	Scored           bool                `json:"scored"`
	AnswerSessions   int                 `json:"answer_sessions"`
	CoveredSessions  int                 `json:"covered_sessions"`
	AnyHit           bool                `json:"any_hit"`
	ReciprocalRank   float64             `json:"reciprocal_rank"`
	TurnsRetrieved   int                 `json:"turns_retrieved,omitempty"`
	JudgeDraws       int                 `json:"judge_draws"`
	JudgeCorrect     int                 `json:"judge_correct"`
	OfficialHits     int                 `json:"official_abstain_draws,omitempty"`
	ContextMode      string              `json:"context_mode,omitempty"`
	AgentFacts       int                 `json:"agent_facts,omitempty"`
	UserFacts        int                 `json:"user_facts,omitempty"`
	NotRun           bool                `json:"not_run,omitempty"`
	Error            string              `json:"error,omitempty"`
}

// locomoResultsFile is a run's whole record.
type locomoResultsFile struct {
	Harness    string `json:"harness"`
	Dataset    string `json:"dataset"`
	Region     string `json:"region"`
	Enterprise string `json:"enterprise"`
	Ingest     string `json:"ingest"`
	Speakers   string `json:"speaker_roles"`
	Mode       string `json:"retrieval_mode"`
	TopK       int    `json:"top_k"`
	// ContextMode and JudgeRepeats describe the measurement, not the ingest.
	ContextMode      string   `json:"context_mode"`
	JudgeRepeats     int      `json:"judge_repeats"`
	StageBProvider   string   `json:"stage_b_provider,omitempty"`
	GenModel         string   `json:"gen_model,omitempty"`
	JudgeModel       string   `json:"judge_model,omitempty"`
	GenTemperature   *float64 `json:"gen_temperature,omitempty"`
	JudgeTemperature *float64 `json:"judge_temperature,omitempty"`
	// What the loader did, so a run's denominator traces to it.
	EvidenceNormalised int      `json:"evidence_normalised_questions"`
	Dropped            []string `json:"dropped_questions"`
	// Granularity names the granularity of every reported metric. A number whose
	// granularity is not recorded is not comparable to anything.
	Granularity   map[string]string   `json:"granularity"`
	Accuracy      locomoAccuracyOut   `json:"accuracy"`
	Form          *formOut            `json:"form,omitempty"`
	Categories    []locomoCategoryOut `json:"categories"`
	Conversations []locomoConvOut     `json:"conversations"`
	Questions     []locomoQuestionOut `json:"questions"`
}

// locomoMeta is the run-level half of a results file the board does not know.
type locomoMeta struct {
	dataset      string
	region       string
	enterprise   string
	contextMode  string
	judgeRepeats int
	provider     string
	genModel     string
	judgeModel   string
	normalised   int
	dropped      []locomoDrop
	form         *formOut
}

func (b *locomoBoard) results(meta locomoMeta) locomoResultsFile {
	out := locomoResultsFile{
		Harness: "locomo", Dataset: meta.dataset, Region: meta.region, Enterprise: meta.enterprise,
		Ingest: b.ingest, Speakers: b.speakers, Mode: b.mode, TopK: b.topK,
		ContextMode: meta.contextMode, JudgeRepeats: meta.judgeRepeats,
		StageBProvider: meta.provider, GenModel: meta.genModel, JudgeModel: meta.judgeModel,
		EvidenceNormalised: meta.normalised, Dropped: []string{}, Form: meta.form,
		Granularity: map[string]string{
			"session_cover_at_k": "session", "session_recall": "session", "session_any_at_k": "session", "session_mrr": "session",
		},
	}
	if b.ingest == ingestPerTurn {
		out.Granularity["turn_cover_at_k"] = "turn (per-turn arm only; not comparable to a formation run)"
		out.Granularity["turn_recall"] = "turn (per-turn arm only; not comparable to a formation run)"
	}
	if meta.provider == providerVertex {
		gen, jdg := float64(vertexGenTemperature), float64(vertexJudgeTemperature)
		out.GenTemperature, out.JudgeTemperature = &gen, &jdg
	}
	for _, d := range meta.dropped {
		out.Dropped = append(out.Dropped, fmt.Sprintf("%s: %s", d.QuestionID, d.EvidenceID))
	}
	byCat, cats := b.stats()
	for _, c := range cats {
		st := byCat[c]
		out.Categories = append(out.Categories, locomoCategoryOut{
			Category: c, Name: locomoCategoryName(c), N: st.n,
			CoverAtK: rateVal(st.fullCovers, st.n), SessionRecall: rateVal64(st.covSum, st.n),
			AnyAtK: rateVal(st.anyHits, st.n), MRR: rateVal64(st.rrSum, st.n), Skipped: st.skipped,
			TurnN: st.turnN, TurnCoverAtK: rateVal(st.turnFull, st.turnN), TurnRecall: rateVal64(st.turnRecall, st.turnN),
			Judged: st.judged, Draws: st.draws, CorrectDraws: st.correctDraws, Accuracy: rateVal64(st.accSum, st.judged),
			OfficialHits: st.officialHits, Failed: st.failed, NotRun: st.notRun,
		})
	}
	acc := splitAccuracy(byCat)
	out.Accuracy = locomoAccuracyOut{
		AllQuestions: acc.allAcc, AllN: acc.allN, AnswerableOnly: acc.answerableAcc, AnswerableN: acc.answerableN,
		AdversarialDraws: acc.advDraws, AdversarialOfficial: acc.advOfficial,
	}
	for _, c := range b.convs {
		sc := map[string][]string{}
		for sid, ids := range c.sessionChunks {
			sorted := append([]string(nil), ids...)
			sort.Strings(sorted)
			sc[sid] = sorted
		}
		out.Conversations = append(out.Conversations, locomoConvOut{
			ConversationID: c.convID, AgentID: c.agentID, Ingest: c.ingest, Speakers: c.speakers,
			Sessions: c.sessions, Chunks: c.chunks, SkippedTurns: c.skipped, Candidates: c.candidates,
			SessionChunks: sc, Error: c.err,
		})
		for _, r := range c.results {
			out.Questions = append(out.Questions, locomoQuestionOut{
				QuestionID: r.questionID, ConversationID: r.convID, Category: r.category, Adversarial: r.abs,
				EvidenceSessions: evidenceOut(r.evidence), EvidenceTurns: r.turnEvidence,
				Scored: r.scored, AnswerSessions: r.answerSessions, CoveredSessions: r.coveredSessions,
				AnyHit: r.anyHit, ReciprocalRank: r.reciprocalRank, TurnsRetrieved: r.turnsRetrieved,
				JudgeDraws: r.judgeDraws, JudgeCorrect: r.judgeCorrect, OfficialHits: r.officialHits,
				ContextMode: r.contextMode, AgentFacts: r.agentFacts, UserFacts: r.userFacts,
				NotRun: r.notRun, Error: r.err,
			})
		}
	}
	return out
}

func (b *locomoBoard) writeJSON(path string, meta locomoMeta) error {
	bs, err := json.MarshalIndent(b.results(meta), "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(path, bs, 0o644)
}

// readLoCoMoResults reads a results file as a RESUME TARGET: every field a resume
// acts on has to be present, and a file written without the per-conversation section
// is refused by name rather than failing on a missing field.
func readLoCoMoResults(path string) (*locomoResultsFile, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("--resume: read %q: %w", path, err)
	}
	var rf locomoResultsFile
	if err := json.Unmarshal(b, &rf); err != nil {
		return nil, fmt.Errorf("--resume: parse %q: %w", path, err)
	}
	if len(rf.Conversations) == 0 {
		return nil, fmt.Errorf("--resume: %q has no per-conversation section, so it names no workspace to pick back up; only a `jennah locomo --keep --out` file can be resumed", path)
	}
	for i, c := range rf.Conversations {
		switch {
		case c.ConversationID == "":
			return nil, fmt.Errorf("--resume: %q is malformed: conversation entry %d has no conversation_id", path, i)
		case c.AgentID == "" && c.Error == "":
			return nil, fmt.Errorf("--resume: %q is malformed: conversation %s has no agent_id", path, c.ConversationID)
		}
	}
	if rf.Ingest == "" {
		return nil, fmt.Errorf("--resume: %q records no ingest mode", path)
	}
	if rf.Speakers == "" {
		rf.Speakers = speakersUsers
	}
	return &rf, nil
}

// restrictToFile narrows each conversation to the questions the results file
// recorded, in dataset order. Shallow copies, so the loaded corpus is untouched.
func restrictToFile(convs []*locomoConversation, rf *locomoResultsFile) []*locomoConversation {
	want := map[string]bool{}
	for _, q := range rf.Questions {
		want[q.QuestionID] = true
	}
	out := make([]*locomoConversation, 0, len(convs))
	for _, c := range convs {
		cp := *c
		cp.Questions = nil
		for _, q := range c.Questions {
			if want[q.ID] {
				cp.Questions = append(cp.Questions, q)
			}
		}
		out = append(out, &cp)
	}
	return out
}

// locomoResumePlan resolves a results file's conversations against the dataset, in
// the file's order, and indexes each one's question records. A conversation the
// file recorded as failed (no workspace) is left out: there is nothing to score.
//
// On the per-turn arm the chunk count is checked against what the dataset would
// write, which catches a resume pointed at a different copy of the corpus.
func locomoResumePlan(rf *locomoResultsFile, corpus *locomoCorpus) ([]*locomoConversation, map[string]*locomoConvOut, error) {
	byID := map[string]*locomoConversation{}
	for _, c := range corpus.Conversations {
		byID[c.ID] = c
	}
	recorded := map[string]map[string]locomoQuestionOut{}
	for _, q := range rf.Questions {
		if recorded[q.ConversationID] == nil {
			recorded[q.ConversationID] = map[string]locomoQuestionOut{}
		}
		// A question that failed or was not run was never scored against anything,
		// so it has no map to honour and is re-derived like a new one.
		if !q.NotRun && q.Error == "" {
			recorded[q.ConversationID][q.QuestionID] = q
		}
	}
	var convs []*locomoConversation
	resumed := map[string]*locomoConvOut{}
	var missing, mismatched []string
	for i := range rf.Conversations {
		e := &rf.Conversations[i]
		if e.AgentID == "" {
			continue
		}
		c, ok := byID[e.ConversationID]
		if !ok {
			missing = append(missing, e.ConversationID)
			continue
		}
		ingest := e.Ingest
		if ingest == "" {
			ingest = rf.Ingest
		}
		if ingest == ingestPerTurn {
			if n := len(locomoPerTurnChunks(c)); n != e.Chunks {
				mismatched = append(mismatched, fmt.Sprintf("%s (file %d, dataset %d)", c.ID, e.Chunks, n))
			}
		}
		e.recorded = recorded[e.ConversationID]
		convs = append(convs, c)
		resumed[c.ID] = e
	}
	if len(missing) > 0 {
		return nil, nil, fmt.Errorf("--resume: %d conversation(s) in the results file are not in --dataset: %s", len(missing), strings.Join(missing, ", "))
	}
	if len(mismatched) > 0 {
		return nil, nil, fmt.Errorf("--resume: --dataset is not the file that was ingested; chunk counts differ for %s", strings.Join(mismatched, ", "))
	}
	if len(convs) == 0 {
		return nil, nil, fmt.Errorf("--resume: every conversation in the results file failed its ingest, so there is no workspace to score")
	}
	return convs, resumed, nil
}
