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

// LongMemEvalCmd runs the LongMemEval benchmark's RETRIEVAL stage against the
// live data plane resolved from --config. For each benchmark question it spawns a
// throwaway agent, ingests the question's chat history ("haystack") as one memory
// chunk per turn (managed embedding via ML.PREDICT), then issues a single semantic
// QueryMemory with the question text and scores whether the gold evidence turns
// surface in the top-k. Results are aggregated per question_type — exactly the
// per-ability breakdown LongMemEval reports — so you can see which abilities the
// unified-memory retrieval path is weak on before investing in fusion.
//
// This is deliberately the BASELINE cut: it measures retrieval quality
// (hit@k / MRR against the gold evidence sessions), NOT end-to-end answer
// correctness. Answer generation + an LLM judge are a later stage; retrieval
// recall is the prerequisite signal and needs no LLM key. It reuses the same
// store layer the RPC handlers call (like dp-smoke), so it exercises the real
// Spanner KNN path without needing a deployed server or a token.
//
//	jennah longmemeval --config /etc/jennah/config.yaml \
//	    --dataset longmemeval_s.json --limit 20 --topk 10
//
// Managed embedding is REQUIRED: the target region must have an embeddingEndpoint
// configured, because retrieval quality is only meaningful with real embeddings
// (synthetic vectors would make hit@k noise). The enterprise id defaults to the
// shared smoke-test UUID; each question gets a fresh agent that is destroyed after
// scoring (unless --keep), so re-runs do not accumulate rows.
func LongMemEvalCmd() *cobra.Command {
	var (
		dataset        string
		region         string
		enterprise     string
		limit          int
		perType        int
		topK           int
		formIngest     bool
		formTimeout    time.Duration
		formBedrock    bedrockFormFlags
		detectOnly     bool
		batch          int
		workers        int
		typeFilter     string
		questionFilter string
		out            string
		keep           bool
		mode           string
		resume         string
		contextMode    string
		provider       string
		rerank         bool
		rerankStrip    string

		judge         bool
		genModel      string
		judgeModel    string
		noGenThinking bool
		judgeDebug    bool
		judgeRepeats  int
	)

	cmd := &cobra.Command{
		Use:   "longmemeval",
		Short: "Run the LongMemEval retrieval benchmark (hit@k / MRR by question_type) against the live data plane",
		Long: `Ingest each LongMemEval question's chat history as per-turn memory chunks
(managed embedding), run one semantic QueryMemory per question, and score whether
the gold evidence turns land in the top-k. Aggregates cover@k, session-recall and
any@k per question_type; --judge adds answer generation and LLM grading on top.

Talks to the store layer directly (same as the RPC handlers) against the
data-plane database resolved from --config. Requires a region with an
embeddingEndpoint configured, and ADC that can reach the data-plane instance.

INGEST ONCE, MEASURE MANY TIMES. A full ingest is hours and real embedding spend,
and nothing about it changes when top-k, the retrieval mode, the context layout or
the judge does. Run it once with --keep --out results.json; the file records each
question's agent id and the gold-evidence map it was scored against. Every later
experiment is then --resume results.json with different measurement flags, which
costs minutes plus judge tokens:

    jennah longmemeval --dataset lme_s.json --per-type 15 --keep --out run.json
    jennah longmemeval --dataset lme_s.json --resume run.json --topk 30 --judge
    jennah longmemeval --dataset lme_s.json --resume run.json --keep=false

A resumed run refuses the flags that describe an ingest, takes region and
enterprise from the file, verifies every agent exists under that enterprise and
carries this harness's agent name before reading or writing it, and keeps the
agents unless --keep=false says otherwise. The last line above is the cleanup.

REPEAT BEFORE BELIEVING A DIFFERENCE. Five identical sweeps of a 6-question sample
scored 83.3 / 100 / 100 / 83.3 / 83.3 with byte-identical ingest, so the noise
floor is one question wide. --judge-repeats 3 reports the mean of three
independent draws per question, which is what a configuration comparison needs.`,
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx := cmd.Context()

			if dataset == "" {
				return fmt.Errorf("--dataset is required (path to a LongMemEval JSON file, e.g. longmemeval_s.json)")
			}
			if params.Config == "" {
				return fmt.Errorf("--config is required")
			}
			if enterprise == "" {
				return fmt.Errorf("--enterprise resolved empty")
			}
			// Fill the model names from the provider before anything validates them,
			// so `--judge` alone works under either provider and `--provider
			// anthropic` alone does not inherit the other one's model.
			if genModel == "" {
				genModel = defaultModelFor(provider)
			}
			if judgeModel == "" {
				judgeModel = defaultModelFor(provider)
			}
			if err := checkProvider(provider, genModel, judgeModel, cmd.Flags().Changed("no-gen-thinking")); err != nil {
				return err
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

			if formBedrock.model == "" && (cmd.Flags().Changed("form-bedrock-region") || cmd.Flags().Changed("form-bedrock-profile") || cmd.Flags().Changed("form-bedrock-max-output")) {
				return fmt.Errorf("--form-bedrock-region, --form-bedrock-profile and --form-bedrock-max-output need --form-bedrock-model")
			}
			if formBedrock.model != "" && !formIngest {
				return fmt.Errorf("--form-bedrock-model needs --form: it selects the formation model, and a per-turn ingest forms nothing")
			}

			// --resume: the ingest already happened and the results file is the
			// handle to it. Everything that would DESCRIBE an ingest is refused here,
			// before a client exists or a token is spent, because such a flag cannot
			// change what was ingested and can only misdescribe it in the new file.
			var rf *resultsFile
			if resume != "" {
				for _, f := range []string{"form", "form-timeout", "batch", "workers", "detect-only"} {
					if cmd.Flags().Changed(f) {
						return fmt.Errorf("--%s does not apply to --resume: the ingest it describes already happened, and the results file records what it did", f)
					}
				}
				var err error
				if rf, err = readResultsFile(resume); err != nil {
					return err
				}
				// Identity comes from the file. The workspaces live in that region's
				// database under that enterprise and cannot be scored from anywhere
				// else, so a flag that disagrees is refused with the file's value
				// rather than silently overridden. An --enterprise mismatch would
				// otherwise report every workspace as missing, which looks exactly
				// like a destroyed run.
				if rf.Region != "" {
					if cmd.Flags().Changed("region") && region != rf.Region {
						return fmt.Errorf("--region %q disagrees with %q, which recorded region %q; the agents live in that region's database", region, resume, rf.Region)
					}
					region = rf.Region
				}
				// WHAT SCORED THE FILE vs what is about to score it. Said out loud
				// rather than refused: re-scoring one arm's workspaces under a second
				// provider is a deliberate and useful thing to do (it is how the two
				// judges were compared at all), so this is the line that keeps it
				// deliberate. It matters more since vertex became the default, because
				// the default no longer matches the provider that scored the record.
				if judge && rf.StageBProvider != "" && rf.StageBProvider != provider {
					fmt.Printf("  resume: %q was scored by provider %q (gen=%s judge=%s); this run scores with %q, so the two numbers are different configurations and are not comparable as levels\n",
						resume, rf.StageBProvider, rf.GenModel, rf.JudgeModel, provider)
				}
				if rf.Enterprise != "" {
					if cmd.Flags().Changed("enterprise") && enterprise != rf.Enterprise {
						return fmt.Errorf("--enterprise %q disagrees with %q, which recorded enterprise %q; every agent would fail its ownership check", enterprise, resume, rf.Enterprise)
					}
					enterprise = rf.Enterprise
				}
			}

			// Load config exactly as dp-smoke does.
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
				return fmt.Errorf("region %q has no embeddingEndpoint configured; managed embedding is required for meaningful retrieval scoring (synthetic vectors would make hit@k noise)", regionName)
			}

			// Load + parse the dataset.
			questions, err := loadLongMemEval(dataset)
			if err != nil {
				return fmt.Errorf("load dataset: %w", err)
			}
			// Under --resume the population being selected from is the FILE's question
			// list, not the dataset's: the run can only score workspaces that exist,
			// and an id the file does not name has none. entries stays aligned with
			// questions through every filter below.
			var entries []questionOut
			population := "dataset"
			if rf != nil {
				population = "results file"
				questions, entries, err = resumePlan(rf, questions)
				if err != nil {
					return err
				}
			}

			sel, err := selectQuestions(questions, typeFilter, questionFilter, perType, limit, population)
			if err != nil {
				return err
			}
			questions = pick(questions, sel)
			if entries != nil {
				entries = pick(entries, sel)
			}
			if len(questions) == 0 {
				return fmt.Errorf("no questions to run (dataset empty or filtered out)")
			}
			// A resumed run KEEPS by default. The workspaces it was handed are a
			// completed ingest it did not pay for (hours, and real embedding spend),
			// so an unset flag must not spend it; --keep=false is the explicit form
			// that destroys, and it is also the documented cleanup. Decided here,
			// before anything is printed, so the run can say which it will do.
			destroy := !keep
			if rf != nil {
				destroy = cmd.Flags().Changed("keep") && !keep
			}

			// The ingest label a resumed run reports is the FILE's, not one derived
			// from the flags: --form is refused under --resume, so deriving it would
			// report every resumed formation run as per-turn.
			ingestMode := ingestPerTurn
			if formIngest {
				ingestMode = ingestForm
			}
			if rf != nil {
				ingestMode = rf.Ingest
			}
			// Formed chunks carry no turn coordinate to expand and no timestamp to
			// order by, so the round layout has nothing to work with; say so rather
			// than let a flag silently mean nothing.
			//
			// ONLY rounds is forced now (add-superseded-memory-context). History is the
			// first mode formation can use that ranked cannot express, and it is the
			// mode this arm exists to be measured under, so forcing it away would
			// silently discard the measurement it was asked for.
			if ingestMode == ingestForm && contextMode == ctxRounds {
				contextMode = ctxRanked
				fmt.Printf("  context: forced to %q (formed chunks carry no turn coordinate to expand)\n", ctxRanked)
			}
			// Per-turn ingest supersedes nothing and its chunks carry no source
			// reference, so both appendix modes have nothing to append and degenerate
			// to ranked. Accepted rather than refused so ONE flag can drive a paired
			// run of both arms, but said out loud: a per-turn number in either mode is
			// its ranked number, and reading it as an appendix result would be wrong.
			if ingestMode == ingestPerTurn {
				switch contextMode {
				case ctxHistory:
					fmt.Printf("  context: %q on per-turn ingest renders as %q (per-turn ingest supersedes nothing)\n",
						ctxHistory, ctxRanked)
				case ctxSource:
					fmt.Printf("  context: %q on per-turn ingest renders as %q (per-turn chunks carry no source reference)\n",
						ctxSource, ctxRanked)
				case ctxAttributed:
					fmt.Printf("  context: %q on per-turn ingest renders as %q (per-turn chunks carry no source reference, so the gate has nothing to classify)\n",
						ctxAttributed, ctxRanked)
				case ctxCombined:
					fmt.Printf("  context: %q on per-turn ingest renders as %q (per-turn ingest supersedes nothing and its chunks carry no source reference)\n",
						ctxCombined, ctxRanked)
				}
			}

			fmt.Printf("longmemeval: dataset=%s questions=%d region=%s db=%s topk=%d batch=%d workers=%d enterprise=%s\n",
				dataset, len(questions), regionName, rc.Database, topK, batch, workers, enterprise)
			if rf != nil {
				// Say what THIS run will do with the agents, not what a resume does in
				// general: the destroy is the irreversible half, and a line that reads
				// the same either way is worth nothing at the moment it matters.
				fate := "agents are KEPT after scoring (--keep=false destroys them)"
				if destroy {
					fate = "agents will be DESTROYED after scoring (--keep=false was passed)"
				}
				fmt.Printf("  resume: file=%s ingest=%s; no haystack is ingested, agents are verified before use, %s\n",
					resume, ingestMode, fate)
				if rf.Form != nil {
					fmt.Printf("  resume: the ingest formed sessions=%d wrote=%d empty=%d candidates=%d rejected=%d supersessions=%d\n",
						rf.Form.Sessions, rf.Form.Wrote, rf.Form.Empty, rf.Form.Candidates, rf.Form.Rejected, rf.Form.Supersessions)
				}
			}

			// --detect-only stops here (`fix-formation-structured-loss` task 2.3).
			//
			// Structure detection is deterministic and content-only, so its firing
			// rate over a corpus is knowable with NO model calls and NO data plane,
			// where a --form sweep costs two generative calls per session. That is
			// what makes it cheap to learn whether the rule set is right BEFORE the
			// extraction prompt and the response schema depend on it, and cheap
			// enough to ask of the whole dataset rather than of the six questions a
			// judged run can afford.
			//
			// It uses the same sample selection and the same turn rendering as the
			// run it precedes, so the number describes the corpus that run will see.
			if detectOnly {
				fmt.Printf("  %s\n", scanStructures(questions).report())
				// The corpus-wide rate above bounds OVER-preservation. This bounds how
				// much preservation could possibly move a score, by looking only at the
				// sessions a question is answered from: a sweep over questions whose
				// answers live in prose cannot produce evidence about preservation
				// however large it is.
				fmt.Printf("  %s", scanAnswerStructures(questions).report())
				return nil
			}

			// Wire the store the same way run()/dp-smoke do.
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

			// --rerank: the harness builds its own Store, so it has to install the
			// reranker itself. Wired BEFORE any ingest, so a misconfigured endpoint or a
			// missing credential costs one second rather than the first question's worth
			// of embeddings, exactly as --form's preflight does.
			//
			// This is also why the stage lives in the store rather than in the service
			// layer: this harness drives the store directly, and the corpus the merge
			// decision rests on is measured through here.
			if rerank {
				switch rerankStrip {
				case stripNone, stripDate, stripBoth:
				default:
					return fmt.Errorf("--rerank-strip must be %q, %q or %q, got %q", stripNone, stripDate, stripBoth, rerankStrip)
				}
				rr, err := newRerankerFor(ctx, cfg)
				if err != nil {
					return fmt.Errorf("--rerank: %w", err)
				}
				if !rr.Configured() {
					return fmt.Errorf("--rerank: no region in --config has a rerankerEndpoint, so every question would be refused")
				}
				store.SetReranker(stripReranker{inner: rr, mode: rerankStrip})
				fmt.Printf("  rerank: ON (candidates retrieved wider than --topk, reranked back to it; strip=%s)\n", rerankStrip)
			}

			// The retrieval mode under measurement. Parsed BEFORE any ingest, because a
			// typo'd mode discovered after ingesting a few hundred questions would have
			// spent real embedding tokens to learn it.
			var retrievalMode agentstore.RetrievalMode
			switch mode {
			case "vector":
				retrievalMode = agentstore.RetrievalVectorOnly
			case "hybrid":
				retrievalMode = agentstore.RetrievalHybrid
			default:
				return fmt.Errorf("--retrieval-mode must be 'vector' or 'hybrid', got %q", mode)
			}

			// Ensure the shared schema exists (idempotent), so a fresh region works.
			width := rc.EmbeddingDimensions
			if width <= 0 {
				width = agentstore.DefaultEmbeddingDimensions
			}
			if err := store.EnsureDataPlaneSchema(ctx, rc.Database, width); err != nil {
				return fail("EnsureDataPlaneSchema", err)
			}

			// Formation ingest (--form): the platform decides what to store instead of
			// the harness committing one chunk per turn. Built BEFORE the run rather
			// than lazily, so a misconfigured region or a bad credential costs one
			// second instead of the first question's worth of formations.
			var fi *formIngester
			if formIngest {
				fi, err = newFormIngester(ctx, cfg, sc, store, enterprise, regionName, formTimeout, formBedrock)
				if err != nil {
					return fmt.Errorf("--form: %w", err)
				}
			}

			// Stage B (optional): answer generation + LLM judge.
			var jdg *judger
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
				jdg = newJudger(sb, judgeDebug)
				fmt.Printf("  judge: provider=%s gen=%s judge=%s gen_thinking=%v repeats=%d context=%s\n",
					provider, genModel, judgeModel, provider == providerAnthropic && !noGenThinking,
					judgeRepeats, contextMode)
			}

			run := &lmeRun{
				dbPath: rc.Database, region: regionName, enterprise: enterprise,
				batch: batch, workers: workers,
				topK: topK, mode: retrievalMode, rerank: rerank,
				jdg: jdg, judgeRepeats: judgeRepeats, contextMode: contextMode,
				ingest: ingestMode, destroy: destroy,
			}

			agg := newScoreboard(topK, mode)
			for i, q := range questions {
				var (
					res questionResult
					err error
				)
				if entries != nil {
					res, err = resumeQuestion(ctx, store, run, entries[i], q)
				} else {
					res, err = runQuestion(ctx, store, run, fi, q)
				}
				if err != nil {
					// A single bad question should not abort the whole run; record and continue.
					fmt.Printf("  [%d/%d] %s (%s): ERROR: %v\n", i+1, len(questions), q.QuestionID, q.QuestionType, err)
					continue
				}
				agg.add(res)
				verdict := ""
				switch {
				case res.judged && res.judgeDraws > 1:
					// The fraction, not a verdict: a question that came back 2 of 3 is
					// the thing the noise floor analysis says a single draw hides.
					verdict = fmt.Sprintf(" answer=%d/%d", res.judgeCorrect, res.judgeDraws)
				case res.judged:
					verdict = fmt.Sprintf(" answer=%s", map[bool]string{true: "CORRECT", false: "WRONG"}[res.correct])
				}
				fmt.Printf("  [%d/%d] %s (%s): chunks=%d sessions=%d/%d covered=%v%s\n",
					i+1, len(questions), q.QuestionID, q.QuestionType, res.chunks, res.coveredSessions, res.answerSessions, res.fullyCovered(), verdict)
			}

			agg.print()
			// What formation actually did to the corpus, printed beside the score
			// because the score cannot be read without it: a lower number caused by
			// `known` decisions writing nothing is a different finding from a lower
			// number caused by bad extraction, and only these counters tell them apart.
			if fi != nil {
				fmt.Printf("\n%s\n", fi.summary())
			}

			if out != "" {
				meta := runMeta{
					dataset: dataset, region: regionName, enterprise: enterprise,
					ingest: ingestMode, contextMode: contextMode, judgeRepeats: judgeRepeats, rerank: rerank,
				}
				// Only when something was actually graded. A retrieval-only run has no
				// generator and no judge, and recording the flags' defaults there would
				// name models that never saw the corpus.
				if judge {
					meta.provider, meta.genModel, meta.judgeModel = provider, genModel, judgeModel
				}
				switch {
				case fi != nil:
					meta.form = &formOut{
						Model:    fi.model,
						Sessions: fi.sessions, Wrote: fi.formed, Empty: fi.empty,
						Candidates: fi.candidates, Rejected: fi.rejected, Supersessions: fi.revised,
					}
				case rf != nil:
					// Copied through, not dropped: these counters describe the ingest
					// this run scored, and a resumed formation file without them cannot
					// explain its own number (a cover@k lowered by `known` decisions
					// writing nothing is a different result from one lowered by bad
					// extraction, and only these separate them).
					meta.form = rf.Form
				}
				if err := agg.writeJSON(out, meta); err != nil {
					return fmt.Errorf("write --out: %w", err)
				}
				fmt.Printf("\nwrote results to %s\n", out)
				if keep || (rf != nil && !destroy) {
					fmt.Printf("agents were KEPT: re-score them with --resume %s, and clean up with --resume %s --keep=false\n", out, out)
				}
			}

			glog.Flush()
			return nil
		},
	}

	cmd.Flags().SortFlags = false
	cmd.Flags().StringVar(&dataset, "dataset", "", "Path to a LongMemEval JSON file (e.g. longmemeval_s.json) (REQUIRED)")
	cmd.Flags().StringVar(&region, "region", "", "Jennah region id to target (empty = config defaultRegion); must have an embeddingEndpoint")
	cmd.Flags().StringVar(&enterprise, "enterprise", "00000000-0000-4000-8000-000000000001", "Enterprise UUID used as the test tenant (EnterpriseId row clamp)")
	cmd.Flags().IntVar(&limit, "limit", 0, "Max questions to run (0 = all); the dataset is large, start small")
	cmd.Flags().IntVar(&perType, "per-type", 0, "Sample the first N questions of EACH type (0 = off); makes a small run span every ability instead of one contiguous type block")
	cmd.Flags().IntVar(&topK, "topk", 10, "Semantic top-k retrieved per question (the k in hit@k / MRR)")
	cmd.Flags().BoolVar(&formIngest, "form", false, "Ingest through memory:form (the platform decides what to store) instead of one chunk per turn, and score the SAME way. SPENDS REAL MODEL TOKENS: 2 generative calls per SESSION, so ~100 per question. Each session is submitted with its haystack date as the formation's observation instant, so formed memory carries the corpus's own valid-time and a supersession lands on the timeline the questions ask about; a session whose date is missing or unparsable is submitted undated and counted as `undated=` in the run summary. Use with --limit")
	cmd.Flags().BoolVar(&detectOnly, "detect-only", false, "Report how often structure detection fires over the selected sample and exit. No model calls, no data-plane writes, no cost: use it to check the detector against the whole dataset before a --form run depends on it")
	cmd.Flags().IntVar(&batch, "batch", 64, "Chunks embedded+committed per memory:commit transaction during ingest")
	cmd.Flags().DurationVar(&formTimeout, "form-timeout", 0, "Per-call deadline for the formation model under --form. 0 = THE REGION'S OWN CONFIGURED BOUND (generativeTimeout, or the 120s platform default), which is what the served deployment applies, so a default run and production agree on the bound by construction rather than by anyone keeping a flag and a constant in step. A positive value overrides it for this run, which means the run is measuring a model this deployment would not serve unchanged UNDER ITS CURRENT CONFIGURATION: the fix for a model that legitimately needs longer is that region's generativeTimeout, not this flag. Values above the platform ceiling (cognition.MaxGenerativeTimeout, 140s) are refused, because no deployment could honour them. A timeout under --form drops the WHOLE question and leaves its kept agent outside the results file")
	cmd.Flags().StringVar(&formBedrock.model, "form-bedrock-model", "", "EXPERIMENT (--form): run formation on this Amazon Bedrock model or inference profile (e.g. global.anthropic.claude-sonnet-5-5) instead of the region's configured model, through the same BedrockModel a BYO formation model uses (add-byo-formation-model). The region's time bound and thinking level still apply; the output bound is the Bedrock default unless --form-bedrock-max-output says otherwise. Uses the local AWS credentials of --form-bedrock-profile, not a customer role. SPENDS Bedrock tokens on that account")
	cmd.Flags().StringVar(&formBedrock.region, "form-bedrock-region", "ap-northeast-1", "AWS region the --form-bedrock-model calls are sent to")
	cmd.Flags().StringVar(&formBedrock.profile, "form-bedrock-profile", "", "AWS shared-config profile for --form-bedrock-model (empty = the default credential chain)")
	cmd.Flags().IntVar(&formBedrock.maxOutput, "form-bedrock-max-output", 0, "Per-call output bound for --form-bedrock-model (0 = cognition.DefaultClaudeMaxOutputTokens)")
	cmd.Flags().IntVar(&workers, "workers", 4, "Concurrent commit transactions per question during ingest (parallelizes the ML.PREDICT embedding latency)")
	cmd.Flags().StringVar(&questionFilter, "questions", "", "Comma-separated question_id allowlist. Applied BEFORE --per-type/--limit, and an id that matches nothing is an error. Use it to study a property stratified sampling cannot reach: --detect-only lists the questions whose ANSWER sessions carry a structure, and there are 19 of them scattered across the 500")
	cmd.Flags().StringVar(&typeFilter, "types", "", "Comma-separated question_type allowlist (empty = all types)")
	cmd.Flags().BoolVar(&rerank, "rerank", false, "Rerank the candidate set with the region's configured reranking model (add-retrieval-reranking). Composes with either --retrieval-mode. It retrieves WIDER than --topk and returns the reranked top --topk, so it can promote a chunk the plain ranking would have cut: measured on this corpus, cover@10 has a ceiling of 88.9% at plain top-10 and 98.9% from 50 candidates. Refused if the region has no rerankerEndpoint, never served unreranked. SPENDS a reranking call per question")
	cmd.Flags().StringVar(&rerankStrip, "rerank-strip", stripNone, "EXPERIMENT (--rerank): strip this harness's own rendering prefix from each record before the reranker scores it. 'none' sends the chunk as stored, 'date' removes the leading [session date], 'date+role' also removes the user:/assistant: label. It changes only what the RERANKER is shown, never what is stored, returned or scored against, so a run stays comparable with an unstripped one. Exists to tell a negative reranking result apart from an artifact of how this benchmark renders turns")
	cmd.Flags().StringVar(&mode, "retrieval-mode", "vector", "Retrieval mode under measurement: 'vector' (exact cosine, the platform default) or 'hybrid' (vector + lexical, fused by rank). A hybrid run REQUIRES the target enterprise to have the lexical channel enabled and its chunks indexed: run 'jennah lexical-enable --enterprise <id>' first, or every question fails. Run both modes over the SAME dataset and top-k to get a comparison (add-hybrid-retrieval group 8)")
	cmd.Flags().StringVar(&out, "out", "", "Path to write the results as JSON. With --keep this file is the HANDLE to the agents the run left behind: it records each question's agent id and gold-evidence map, and --resume scores them again without re-ingesting")
	cmd.Flags().BoolVar(&keep, "keep", false, "Do not destroy each question's agent after scoring. Pair it with --out: the results file is what picks the agents back up (--resume), and without it a kept ingest is orphaned. Under --resume the default flips to keeping, so --keep=false is how a resumed run cleans up")
	cmd.Flags().StringVar(&resume, "resume", "", "Score the agents recorded in a previous run's --out file instead of ingesting. Takes region, enterprise and ingest mode from the file (an explicit flag that disagrees is refused), refuses --form/--batch/--workers/--detect-only, verifies every agent before touching it, and KEEPS the agents unless --keep=false is passed explicitly. --dataset is still required: the questions, gold answers and turn contents come from it")
	cmd.Flags().StringVar(&contextMode, "context", ctxRanked, "How the generator's context is assembled (--judge): 'ranked' is the flat rank-ordered list of retrieved chunks, 'rounds' expands each hit to its conversational round and groups by session in date order, 'history' is 'ranked' plus a labelled block of SUPERSEDED chunks each carrying the period it held, 'source' is 'ranked' plus the conversation TURNS the retrieved facts were extracted from, followed back through each formed chunk's source reference. 'attributed' is 'source' with a gate on it: a fact whose text says the agent supplied it expands its turns WHOLE, a fact that does not expands only its own user turns, clipped, which is the split the source measurement found (expansion lifted the types whose fact lost a detail and regressed the type whose fact had already resolved the question, and no clip length served both). 'combined' is 'attributed' plus the superseded block, each block present only when it has something to render. Retrieval metrics are identical in every mode. 'ranked' is the DEFAULT because rounds did not earn its cost: measured on 90 questions at 3 draws each, ranked 92.6% and rounds 91.5%, a difference within the noise on that sample (80 of 90 questions scored identically), while rounds produced ~4x the context and so ~4x the generation tokens. --form forces 'ranked' when 'rounds' is asked for (formed chunks carry no turn coordinate) but accepts 'history', 'source', 'attributed' and 'combined', which are the modes the formation arm exists to be measured under. All four render as 'ranked' on per-turn ingest, which supersedes nothing and whose chunks carry no source reference. None of them is the default: that is a claim a measurement has to support, and each is measured against 'ranked' on the same workspaces first")
	cmd.Flags().BoolVar(&judge, "judge", false, "Stage B: generate an answer from the retrieved context and LLM-judge it vs the gold answer. Which model does that is --provider, which defaults to vertex and needs application default credentials; --provider anthropic needs ANTHROPIC_API_KEY and spends Claude tokens")
	cmd.Flags().IntVar(&judgeRepeats, "judge-repeats", 1, "Generate and judge each question N times and report the MEAN correctness (--judge). The measured noise floor is one question wide, so a single draw cannot tell a one-question improvement from a coin flip; 3 is the convention for any configuration comparison. Multiplies Claude spend by N")
	cmd.Flags().StringVar(&provider, "provider", providerVertex, "Which inference provider runs stage B, BOTH the answer generation and the grading (--judge): 'vertex' calls the run region's configured generativeEndpoint (its project and location, this run's model) with application default credentials, 'anthropic' calls the messages API with ANTHROPIC_API_KEY. 'vertex' is the DEFAULT because a forgotten flag should spend the budget there is more of; it is cents per arm against dollars, and an exhausted Anthropic quota has already cost one measurement mid-run. BUT every number recorded in benchmarks/longmemeval-results.md was scored by opus through 'anthropic', so a run meant to EXTEND that record must pass --provider anthropic, and a vertex-scored figure is a separate configuration never compared as a level against an opus-scored one. The results file records which scored it, and a resume whose file was scored by the other provider says so out loud. One selection governs both calls: generating with one provider and grading with another would produce a score no recorded field could describe. A model name that does not belong to the selected provider is refused before the first question")
	cmd.Flags().StringVar(&genModel, "gen-model", "", "Model for answer generation (--judge). Empty means the selected --provider's own default: "+defaultModelFor(providerVertex)+" for vertex, "+defaultModelFor(providerAnthropic)+" for anthropic. Defaulting per provider rather than to one fixed name is what lets --provider be flipped without every run also having to restate two model flags")
	cmd.Flags().StringVar(&judgeModel, "judge-model", "", "Model for grading the answer (--judge). Empty means the selected --provider's own default, as --gen-model")
	cmd.Flags().BoolVar(&noGenThinking, "no-gen-thinking", false, "Disable adaptive thinking on the generation call to cut output tokens (--judge)")
	cmd.Flags().BoolVar(&judgeDebug, "judge-debug", false, "Print the assembled context exactly as the generator was given it, then the question and gold answer, then one answer/verdict pair per draw (--judge). The context is the half that says whether a wrong answer was a retrieval failure or a generation one")
	return cmd
}

const (
	// lmeAgentName is the workspace name every agent this harness creates carries.
	// It is what --resume vouches for: a results file is a text file anyone can
	// edit, so an id in one is input rather than authority, and this name is how a
	// workspace the harness created is told from a real one under the same
	// enterprise that a hand-edited file happens to point at.
	lmeAgentName = "longmemeval"

	// The two ingest modes, as the results file spells them.
	ingestPerTurn = "per-turn"
	ingestForm    = "form"
)

// --- Dataset model -----------------------------------------------------------

// lmeTurn is one message in a LongMemEval session. HasAnswer marks an evidence
// turn (the gold answer is derivable from it); it is absent on non-evidence turns.
type lmeTurn struct {
	Role      string `json:"role"`
	Content   string `json:"content"`
	HasAnswer bool   `json:"has_answer"`
}

// lmeQuestion is one LongMemEval item: a question plus its haystack of sessions.
// haystack_sessions[i] is the list of turns for haystack_session_ids[i], and
// answer_session_ids lists which of those sessions contain the evidence.
type lmeQuestion struct {
	QuestionID   string `json:"question_id"`
	QuestionType string `json:"question_type"`
	Question     string `json:"question"`
	// Answer is unused by the retrieval baseline and its JSON type varies across
	// items (string, number, ...), so keep it raw rather than forcing a Go type.
	Answer           json.RawMessage `json:"answer"`
	QuestionDate     string          `json:"question_date"`
	HaystackSessIDs  []string        `json:"haystack_session_ids"`
	HaystackDates    []string        `json:"haystack_dates"` // one timestamp per session (aligned with HaystackSessions)
	HaystackSessions [][]lmeTurn     `json:"haystack_sessions"`
	AnswerSessionIDs []string        `json:"answer_session_ids"`
}

// isAbstention reports whether this is an abstention item (the answer is NOT in
// the haystack; the assistant should decline). LongMemEval marks these with an
// "_abs" question_id suffix. Retrieval hit@k is not meaningful for them (there is
// no gold evidence to retrieve), so they are counted separately.
func (q lmeQuestion) isAbstention() bool {
	return strings.HasSuffix(q.QuestionID, "_abs")
}

// selectQuestions applies --types, --questions, --per-type and --limit and
// returns the INDICES of the questions that survive, in their original order.
//
// It returns indices rather than questions because --resume carries a per-
// question record alongside each question and the two must stay aligned; a
// filter that rewrote one slice in place would silently pair a question with
// another question's workspace. population names what the caller is selecting
// from ("dataset", or "results file" under --resume), which is the only thing
// that differs between the two callers and the thing an error has to get right.
func selectQuestions(questions []lmeQuestion, typeFilter, questionFilter string, perType, limit int, population string) ([]int, error) {
	sel := make([]int, 0, len(questions))
	for i := range questions {
		sel = append(sel, i)
	}
	if typeFilter != "" {
		want := map[string]bool{}
		for _, t := range strings.Split(typeFilter, ",") {
			want[strings.TrimSpace(t)] = true
		}
		kept := sel[:0]
		for _, i := range sel {
			if want[questions[i].QuestionType] {
				kept = append(kept, i)
			}
		}
		sel = kept
	}
	// --questions selects an explicit set by id, and it exists because
	// stratified sampling cannot reach a rare property.
	//
	// `--per-type N` takes the FIRST N of each type in dataset order, which is
	// right for spanning every ability and useless for studying anything
	// sparse. Only 19 of 500 questions carry a structure in the sessions their
	// answer comes from, scattered through the dataset, so `--per-type 15`
	// (90 questions) reaches exactly ONE of them, the same one `--per-type 1`
	// already had. Widening the sweep 15x would have added no evidence at all
	// about structure preservation while costing hours of formation.
	//
	// It is applied BEFORE --per-type and --limit, so an explicit set is never
	// silently thinned by a stratifier the caller left at its default.
	if questionFilter != "" {
		want := map[string]bool{}
		for _, id := range strings.Split(questionFilter, ",") {
			if id = strings.TrimSpace(id); id != "" {
				want[id] = true
			}
		}
		kept := sel[:0]
		for _, i := range sel {
			if want[questions[i].QuestionID] {
				kept = append(kept, i)
				delete(want, questions[i].QuestionID)
			}
		}
		sel = kept
		// An id that matched nothing is REPORTED, not ignored. A typo would
		// otherwise silently shrink the sample and quietly change what the run
		// measured, which is the failure mode a benchmark can least afford.
		if len(want) > 0 {
			missing := make([]string, 0, len(want))
			for id := range want {
				missing = append(missing, id)
			}
			sort.Strings(missing)
			return nil, fmt.Errorf("--questions: no question in the %s has id %s", population, strings.Join(missing, ", "))
		}
	}
	// --per-type stratifies the sample: take the first N questions of each
	// type (in dataset order), so a small run spans every ability instead of
	// falling entirely inside one type's contiguous block. Applied after the
	// --types filter; --limit (if set) still caps the total afterward.
	if perType > 0 {
		seen := map[string]int{}
		kept := sel[:0]
		for _, i := range sel {
			if t := questions[i].QuestionType; seen[t] < perType {
				seen[t]++
				kept = append(kept, i)
			}
		}
		sel = kept
	}
	if limit > 0 && limit < len(sel) {
		sel = sel[:limit]
	}
	return sel, nil
}

// pick materialises a selection of indices.
func pick[T any](all []T, sel []int) []T {
	out := make([]T, 0, len(sel))
	for _, i := range sel {
		out = append(out, all[i])
	}
	return out
}

func loadLongMemEval(path string) ([]lmeQuestion, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var qs []lmeQuestion
	if err := json.Unmarshal(b, &qs); err != nil {
		return nil, fmt.Errorf("expected a JSON array of LongMemEval questions: %w", err)
	}
	return qs, nil
}

// --- Per-question run --------------------------------------------------------

// questionResult is the retrieval outcome for one question. Scoring is
// session-coverage based: LongMemEval multi-hop items (multi-session, temporal,
// knowledge-update) need evidence from SEVERAL answer sessions, so the strict
// signal is whether top-k covered ALL of them — not whether any one turn surfaced.
type questionResult struct {
	// What this question WAS, recorded so a run's results file can be scored
	// again without re-ingesting. questionID and agentID together are the resume
	// handle; evidence is the map coverage was scored against, kept because the
	// formation map cannot be re-derived at all and the per-turn one would
	// silently rescore an old run if a later change altered the builder.
	questionID string
	agentID    string
	ingest     string // ingestPerTurn | ingestForm
	evidence   map[string]map[string]bool
	// contextMode is what actually assembled the generator's context, which is
	// not always what was asked for: a chunk id that is not a turn coordinate
	// falls the question back to the ranked rendering.
	contextMode string

	qtype  string
	abs    bool // abstention item (no gold evidence to retrieve)
	chunks int  // chunks ingested
	// scored is true only when the item had gold evidence and was actually
	// evaluated. Abstention items and (rare) items with no evidence are not scored.
	scored bool
	// anyHit is the LENIENT metric: ≥1 evidence turn appeared in top-k. Kept only
	// as a foil to show the gap against the strict metric.
	anyHit bool
	// answerSessions is the number of distinct answer sessions this item needs
	// evidence from; coveredSessions is how many had ≥1 evidence turn in top-k.
	answerSessions  int
	coveredSessions int
	// Channel attribution over the evidence chunks that were RETRIEVED
	// (add-hybrid-retrieval task 8.3). Counted per evidence chunk rather than per
	// question, because one question's evidence can be found by different channels.
	//
	// This is what makes the comparison interpretable rather than merely favourable.
	// A hybrid run that scores better tells you nothing about WHY; these counters say
	// whether the improvement came from the lexical channel reaching evidence the
	// vector channel missed, which is the claim the capability was built on. If hybrid
	// wins while lexicalOnly stays near zero, the gain came from re-ranking the
	// vector channel's own hits and the lexical channel is along for the ride.
	//
	// All three are zero in vector-only mode except vectorOnly, which then equals the
	// retrieved-evidence count.
	vectorOnlyEvidence  int
	lexicalOnlyEvidence int
	bothEvidence        int
	// Stage B (judging). judged is set when an answer was generated + graded;
	// correct is the judge's verdict. Independent of the retrieval buckets:
	// abstention items are judged too (did the model correctly decline?).
	//
	// judgeDraws / judgeCorrect are the same thing counted over --judge-repeats
	// independent generate-and-judge pairs. The measured noise floor on this
	// benchmark is one question wide and sits entirely in generation and judging,
	// so a single draw cannot tell a one-question improvement from a coin flip;
	// the fraction is the estimator a configuration comparison actually needs.
	// correct stays the verdict a single-draw run reports, so a run left at the
	// default prints and records exactly what it did before repeats existed.
	judged       bool
	correct      bool
	judgeDraws   int
	judgeCorrect int

	// The history mode's two counters (add-superseded-memory-context), both REPORTED
	// and neither a metric.
	//
	// supersededRendered is how many retired chunks the generator was shown, which is
	// this mode's context cost, reported for the reason rounds' 4.15x was: a rendering
	// that buys accuracy by handing the model more text has to show both halves.
	//
	// supersededEvidence is how many of those were GOLD EVIDENCE, and it exists to
	// settle a reading the coverage figures cannot. A correctly retired evidence
	// chunk reads as a coverage miss in the formation arm, so `cover@k` there is not
	// comparable to per-turn's in either direction; this counter says, per question,
	// how many of those misses were retirement working as designed.
	//
	// Deliberately NOT folded into cover@k. Making one arm's coverage move would hide
	// the incomparability rather than expose it, and the whole point of the counter is
	// to be readable beside the number it qualifies.
	supersededRendered int
	supersededEvidence int

	// The source mode's four counters (add-formation-source-reference), all REPORTED
	// and none a metric.
	//
	// sourceTurnsRendered and sourceChars are the mode's context cost, the second in
	// the same unit the rounds experiment was judged in (rounds paid ~4.15x the
	// characters for nothing, and that is the bar this has to clear).
	//
	// sourceMissingTurns and sourceUnresolved are the delivery check, and they are
	// separate on purpose. A chunk with no turn list is the MODEL's attribution
	// having been unusable, which is expected at some rate; a chunk whose step did
	// not resolve is the PLATFORM having failed to write or return the reference,
	// which is a defect. A run that conflated them could not tell a model shortfall
	// from a bug.
	sourceTurnsRendered int
	sourceChars         int
	sourceMissingTurns  int
	sourceUnresolved    int
	// sourceClipped is how many of the rendered turns were cut to their head. Cost
	// accounting for the clip, reported beside the chars it saved.
	sourceClipped int

	// The gate's counters (add-attribution-gated-expansion), zero in every ungated
	// mode. agentFacts/userFacts are how the expandable chunks classified,
	// wholeTurns is what the agent rule rendered unclipped, withheldTurns is what the
	// user rule refused, and bothRuleTurns is where the permissive rule decided it.
	agentFacts    int
	userFacts     int
	wholeTurns    int
	withheldTurns int
	bothRuleTurns int
}

// answerRate is the fraction of judged draws that came back correct.
func (r questionResult) answerRate() float64 {
	if r.judgeDraws == 0 {
		return 0
	}
	return float64(r.judgeCorrect) / float64(r.judgeDraws)
}

// coverage is the fraction of answer sessions covered in top-k (partial credit).
func (r questionResult) coverage() float64 {
	if r.answerSessions == 0 {
		return 0
	}
	return float64(r.coveredSessions) / float64(r.answerSessions)
}

// fullyCovered reports whether EVERY answer session was covered — the strict
// cover@k signal.
func (r questionResult) fullyCovered() bool {
	return r.answerSessions > 0 && r.coveredSessions == r.answerSessions
}

// --- Per-turn ingest, as pure functions of the dataset -----------------------
//
// The per-turn ingest is deterministic: the same dataset produces the same chunk
// ids, the same text and the same evidence map every time (five repeat sweeps
// recorded byte-identical chunk counts). These three functions are what makes
// that USABLE rather than merely true. Round expansion renders a turn the query
// did not return, and --resume re-scores a run it did not ingest; both have to
// produce exactly what ingest produced, and the only way to guarantee that
// without a chunk-by-id read the store does not expose is to share the code.

// lmeSessionID is the id ingest keys a session's evidence under, with the stable
// positional fallback for a dataset that omits the id.
func lmeSessionID(q lmeQuestion, si int) string {
	if si < len(q.HaystackSessIDs) && q.HaystackSessIDs[si] != "" {
		return q.HaystackSessIDs[si]
	}
	return fmt.Sprintf("__idx%d", si)
}

// lmeSessionDate is the session's timestamp, or "" if the dataset has none.
func lmeSessionDate(q lmeQuestion, si int) string {
	if si < len(q.HaystackDates) {
		return q.HaystackDates[si]
	}
	return ""
}

// renderTurn is the exact text ingest upserts for one turn: the session
// timestamp (so temporal-reasoning questions have the dates they need, as
// LongMemEval's reference setup does), then the role, then the trimmed content.
// It returns "" for a turn ingest skips, which is any turn with empty content.
//
// Round expansion calls it with an empty date, because in that layout the date
// is on the session header instead of on every line; the text after the prefix
// is the same string either way, which is what the expansion has to guarantee.
func renderTurn(sessDate string, turn lmeTurn) string {
	content := strings.TrimSpace(turn.Content)
	if content == "" {
		return ""
	}
	raw := turn.Role + ": " + content
	if sessDate != "" {
		raw = "[" + sessDate + "] " + raw
	}
	return raw
}

// perTurnChunks is the whole per-turn ingest: one vector upsert per non-empty
// turn, with a chunk id encoding (sessionIdx, turnIdx).
func perTurnChunks(q lmeQuestion) []agentstore.VectorUpsert {
	var out []agentstore.VectorUpsert
	for si, sess := range q.HaystackSessions {
		sessDate := lmeSessionDate(q, si)
		for ti, turn := range sess {
			raw := renderTurn(sessDate, turn)
			if raw == "" {
				continue
			}
			out = append(out, agentstore.VectorUpsert{
				ChunkID:      lmeChunkID(si, ti),
				RawContent:   raw,
				Generate:     true, // managed embedding via ML.PREDICT
				ModelVersion: agentstore.EmbeddingModelName,
			})
		}
	}
	return out
}

// perTurnEvidence builds the gold-evidence set PER ANSWER SESSION, plus the
// number of chunks the ingest writes.
//
// For each session in answer_session_ids, the precise evidence chunks are its
// has_answer turns; if a listed answer session has no has_answer turn flagged,
// it falls back to accepting any of its turns (belt and suspenders for
// session-only marking). evidenceBySession[sessionID] = the acceptable chunk ids.
//
// The count it returns is the non-empty-turn total, which is what --resume
// compares against a results file's chunks_ingested to catch a resume pointed at
// a different copy of the dataset (the cleaned and original LongMemEval files
// share question ids but not their turns).
func perTurnEvidence(q lmeQuestion) (map[string]map[string]bool, int) {
	answerSess := map[string]bool{}
	for _, id := range q.AnswerSessionIDs {
		answerSess[id] = true
	}
	evidenceBySession := map[string]map[string]bool{}
	sessionChunks := map[string][]string{} // sessionID -> all its chunk ids (for fallback)
	addEvidence := func(sid, cid string) {
		if evidenceBySession[sid] == nil {
			evidenceBySession[sid] = map[string]bool{}
		}
		evidenceBySession[sid][cid] = true
	}

	total := 0
	for si, sess := range q.HaystackSessions {
		sessID := lmeSessionID(q, si)
		sessDate := lmeSessionDate(q, si)
		isAns := answerSess[sessID]
		for ti, turn := range sess {
			if renderTurn(sessDate, turn) == "" {
				continue
			}
			chunkID := lmeChunkID(si, ti)
			if isAns {
				sessionChunks[sessID] = append(sessionChunks[sessID], chunkID)
				if turn.HasAnswer {
					addEvidence(sessID, chunkID)
				}
			}
			total++
		}
	}
	// Fallback: an answer session with no has_answer turn flagged accepts any of
	// its turns as evidence.
	for sid, chunks := range sessionChunks {
		if len(evidenceBySession[sid]) == 0 {
			for _, cid := range chunks {
				addEvidence(sid, cid)
			}
		}
	}
	return evidenceBySession, total
}

// lmeRun is one run's fixed configuration: where it talks to, what it measures,
// and what it does with a workspace when it is done.
//
// Bundled rather than passed positionally because --resume splits the run in two
// (an ingesting half and a scoring half that can happen days apart) and both
// halves need most of these; a twelve-argument signature growing by one per flag
// is how the two halves start disagreeing about what they measured.
type lmeRun struct {
	dbPath     string
	region     string
	enterprise string

	// Ingest shape. Meaningless under --resume, which refuses the flags that set
	// them because the ingest they describe already happened.
	batch   int
	workers int

	// Measurement. Free to vary between an ingest and a resume of it: that is the
	// whole point of being able to resume.
	topK         int
	mode         agentstore.RetrievalMode
	rerank       bool
	jdg          *judger
	judgeRepeats int
	contextMode  string

	// ingest is the label the results file records (ingestPerTurn / ingestForm).
	// A resumed run copies it from the file rather than re-deriving it, because
	// the flag that would have derived it is refused.
	ingest string

	// destroy tears the workspace down after it is scored. An ingesting run
	// destroys by default; a resumed run KEEPS by default, because its workspaces
	// are a completed ingest it did not pay for.
	destroy bool
}

// runQuestion ingests one question's haystack into a fresh agent, runs the
// semantic query, scores it, and (unless keep) destroys the agent.
func runQuestion(ctx context.Context, store *agentstore.Store, r *lmeRun, fi *formIngester, q lmeQuestion) (questionResult, error) {
	agentID := uuid.NewString()
	// The harness drives the store directly: no request, no caller to authorize,
	// so the memory calls clamp to a TrustedScope built from the id it just made.
	scope := agentstore.TrustedScope(agentID)
	if err := store.InsertAgent(ctx, r.dbPath, &agentstore.Agent{
		EnterpriseID:    r.enterprise,
		AgentInstanceID: agentID,
		// The name --resume vouches for. A results file is a text file anyone can
		// edit, so an id in one is input rather than authority, and this is what
		// tells a workspace this harness created from one it merely was pointed at.
		AgentName: lmeAgentName,
		// The region column is informational for the per-turn path (routing already
		// resolved to dbPath), but NOT for --form: the FormMemory handler resolves
		// the scope's region from this row and picks the generative endpoint from
		// it, so an empty value would silently send the run at the default region's
		// model. Written unconditionally rather than only under --form, so the two
		// paths do not differ in a way nobody would think to check.
		Region: r.region,
		Status: agentstore.StatusActive,
	}); err != nil {
		return questionResult{}, fmt.Errorf("InsertAgent: %w", err)
	}
	if r.destroy {
		defer func() {
			if _, derr := store.DestroyAgent(ctx, r.dbPath, r.enterprise, agentID); derr != nil {
				fmt.Printf("    ! cleanup DestroyAgent(%s) failed (agent left behind): %v\n", agentID, derr)
			}
		}()
	}

	// FORMATION INGEST (--form): the platform decides what to store, and the
	// evidence map is built from the receipts rather than from turn ids. Everything
	// downstream (retrieval, coverage, the judge) is unchanged, which is what makes
	// the two runs comparable.
	if fi != nil {
		evidenceBySession, total, err := fi.ingest(ctx, agentID, q)
		if err != nil {
			return questionResult{}, err
		}
		res, err := scoreQuestion(ctx, store, r, scope, q, evidenceBySession, total)
		if err != nil {
			return questionResult{}, err
		}
		res.agentID = agentID
		return res, nil
	}

	// Ingest: one chunk per turn, and the gold-evidence map that scores it. Both
	// are pure functions of the dataset (perTurnChunks / perTurnEvidence), because
	// round expansion and --resume need to reproduce exactly what was written here
	// without a second copy of the rules that produced it.
	evidenceBySession, total := perTurnEvidence(q)

	batch := max(r.batch, 1)
	var batches [][]agentstore.VectorUpsert
	var cur []agentstore.VectorUpsert
	for _, up := range perTurnChunks(q) {
		cur = append(cur, up)
		if len(cur) >= batch {
			batches = append(batches, cur)
			cur = nil
		}
	}
	if len(cur) > 0 {
		batches = append(batches, cur)
	}

	// Commit the batches concurrently: the ML.PREDICT embedding call dominates each
	// commit's latency, so running `workers` commits in flight parallelizes that
	// wait. Distinct ChunkIds never collide on the vector table's
	// (EnterpriseId, AgentInstanceId, ChunkId) primary key, so concurrent
	// transactions touch disjoint rows. The first error cancels the rest.
	workers := r.workers
	if workers < 1 {
		workers = 1
	}
	g, gctx := errgroup.WithContext(ctx)
	g.SetLimit(workers)
	for _, b := range batches {
		b := b
		g.Go(func() error {
			if _, err := store.CommitMemory(gctx, r.dbPath, r.enterprise, scope, &agentstore.MemoryCommit{Vectors: b}); err != nil {
				return fmt.Errorf("CommitMemory: %w", err)
			}
			return nil
		})
	}
	if err := g.Wait(); err != nil {
		return questionResult{}, err
	}

	res, err := scoreQuestion(ctx, store, r, scope, q, evidenceBySession, total)
	if err != nil {
		return questionResult{}, err
	}
	res.agentID = agentID
	return res, nil
}

// resumeQuestion is runQuestion's other half: no ingest, and the workspace comes
// from a results file rather than from a uuid this process just minted.
//
// THE VOUCH CHECK IS THE WHOLE FUNCTION. Everything below GetAgent is the
// ordinary scoring path; everything at it is `smoke-harness-safety`'s "a harness
// mutates only what it created" applied to a workspace list that arrived in a
// text file. GetAgent is enterprise-scoped, so an id belonging to another tenant
// is simply absent, and the name check catches a hand-edited file pointing at a
// real workspace under the same enterprise. A question that fails either is
// reported and skipped exactly as an ingest error is, with no query and no
// destroy issued against that id.
func resumeQuestion(ctx context.Context, store *agentstore.Store, r *lmeRun, e questionOut, q lmeQuestion) (questionResult, error) {
	agent, err := store.GetAgent(ctx, r.enterprise, e.AgentID)
	if err != nil {
		if errors.Is(err, agentstore.ErrAgentNotFound) {
			return questionResult{}, fmt.Errorf("workspace %s is not under enterprise %s (destroyed, or the file is from another tenant); nothing was read or written", e.AgentID, r.enterprise)
		}
		return questionResult{}, fmt.Errorf("GetAgent(%s): %w", e.AgentID, err)
	}
	if agent.AgentName != lmeAgentName {
		return questionResult{}, fmt.Errorf("workspace %s is named %q, not %q: this harness did not create it, so it is neither queried nor destroyed", e.AgentID, agent.AgentName, lmeAgentName)
	}

	res, err := scoreQuestion(ctx, store, r, agentstore.TrustedScope(e.AgentID), q, evidenceIn(e.Evidence), e.Chunks)
	if err != nil {
		return questionResult{}, err
	}
	res.agentID = e.AgentID
	if e.Ingest != "" {
		res.ingest = e.Ingest
	}
	// Destroy AFTER a successful score and only here, so the cleanup path can
	// never reach a workspace the vouch check refused or a query failed on.
	if r.destroy {
		if _, derr := store.DestroyAgent(ctx, r.dbPath, r.enterprise, e.AgentID); derr != nil {
			fmt.Printf("    ! cleanup DestroyAgent(%s) failed (agent left behind): %v\n", e.AgentID, derr)
		}
	}
	return res, nil
}

// scoreQuestion is the half both ingest paths share: retrieve with the question
// text, score coverage against whatever the gold-evidence map turned out to be, and
// optionally judge the answer.
//
// Shared deliberately. The whole value of --form is that the two ingests are
// compared under IDENTICAL scoring, and two copies of this would drift into
// measuring slightly different things while still reporting one number.
func scoreQuestion(ctx context.Context, store *agentstore.Store, r *lmeRun, scope agentstore.ScopeSet,
	q lmeQuestion, evidenceBySession map[string]map[string]bool, total int,
) (questionResult, error) {
	res := questionResult{
		questionID:  q.QuestionID,
		ingest:      r.ingest,
		evidence:    evidenceBySession,
		contextMode: r.contextMode,
		qtype:       q.QuestionType,
		abs:         q.isAbstention(),
		chunks:      total,
	}

	// Query: single semantic search with the question text, in the mode under
	// measurement. Everything else about the run is identical between modes, which is
	// what makes the two numbers comparable: same corpus, same ingest, same top-k,
	// same scoring code.
	qres, err := store.QueryMemory(ctx, r.dbPath, r.enterprise, scope, &agentstore.MemoryQuery{
		Semantic: &agentstore.SemanticQuery{
			QueryText: q.Question, Limit: int32(r.topK), Mode: r.mode, Rerank: r.rerank,
		},
	})
	if err != nil {
		return questionResult{}, fmt.Errorf("QueryMemory: %w", err)
	}

	// Retrieval scoring, on the chunks the query RETURNED and before any context
	// assembly runs (see scoreRetrieval).
	scoreRetrieval(&res, evidenceBySession, qres.Semantic)

	// Stage B (optional): generate an answer from the retrieved context and grade
	// it. Judged for EVERY item, including abstention (did the model correctly
	// decline when the answer isn't in memory?).
	//
	// EVERY RETRIEVAL METRIC ABOVE IS ALREADY COMPUTED, and that ordering is the
	// requirement rather than a convenience. Context assembly expands each hit to
	// its conversational round, which can pull in a gold evidence turn the query
	// did not return; scoring after assembly would credit retrieval for a turn
	// arithmetic supplied, and two runs differing only in how the generator's
	// context was rendered would then report different cover@k.
	if r.jdg != nil {
		if _, err := runStageB(ctx, store, r.stageB(), scope, q, answerText(q), qres.Semantic, evidenceBySession, &res); err != nil {
			return questionResult{}, err
		}
	}
	return res, nil
}

// stageBStore is the part of the store stage B reads: the superseded query and the
// source mode's step read. An interface so the LoCoMo harness's tests can drive the
// same code over a fake.
type stageBStore interface {
	QueryMemory(ctx context.Context, dbPath, entID string, sc agentstore.ScopeSet, q *agentstore.MemoryQuery) (*agentstore.MemoryResult, error)
	LogStepsByID(ctx context.Context, dbPath, entID string, sc agentstore.ScopeSet, stepIDs []string) (map[string]agentstore.LogStep, error)
}

// stageBRun is the measurement half of a run's configuration, which is all stage B
// needs. Both harnesses build one from their own run type.
type stageBRun struct {
	dbPath       string
	enterprise   string
	topK         int
	mode         agentstore.RetrievalMode
	rerank       bool
	jdg          *judger
	judgeRepeats int
	contextMode  string
}

func (r *lmeRun) stageB() stageBRun {
	return stageBRun{
		dbPath: r.dbPath, enterprise: r.enterprise, topK: r.topK, mode: r.mode, rerank: r.rerank,
		jdg: r.jdg, judgeRepeats: r.judgeRepeats, contextMode: r.contextMode,
	}
}

// runStageB generates and judges one item's answer from the matches its query
// returned, filling res's stage-B fields and returning each draw's answer text.
//
// SHARED BY BOTH HARNESSES (add-locomo-harness design D6), moved out of
// scoreQuestion unchanged. The caller has already computed every retrieval metric,
// and that ordering is the requirement: nothing this function reads or renders may
// reach one.
func runStageB(ctx context.Context, store stageBStore, r stageBRun, scope agentstore.ScopeSet,
	q stageBQuestion, gold string, matches []agentstore.SemanticMatch,
	evidenceBySession map[string]map[string]bool, res *questionResult,
) ([]string, error) {
	// The SUPERSEDED block's second query (add-superseded-memory-context). It runs
	// here, AFTER scoreRetrieval, and that ordering is the requirement rather than
	// a convenience: the retired chunks it returns must not reach any retrieval
	// metric, and the only way to be sure is for the metric to have been computed
	// before they exist.
	//
	// It mirrors the first query in every dimension a result depends on (question
	// text, limit, retrieval mode, reranking) so the block is the retired passages
	// most relevant to the question, ranked the same way the current ones were,
	// rather than an enumeration of everything the workspace ever retired.
	//
	// Only in the modes that render the block (history, and combined, which places
	// it between the ranked list and the Sources block), and only when judging: no
	// other mode renders it, and a retrieval-only run has no generator to render it
	// for.
	var superseded []agentstore.SemanticMatch
	if r.contextMode == ctxHistory || r.contextMode == ctxCombined {
		sres, err := store.QueryMemory(ctx, r.dbPath, r.enterprise, scope, &agentstore.MemoryQuery{
			Semantic: &agentstore.SemanticQuery{
				QueryText: q.promptText(), Limit: int32(r.topK), Mode: r.mode, Rerank: r.rerank,
				Superseded: true,
			},
		})
		if err != nil {
			return nil, fmt.Errorf("QueryMemory (superseded): %w", err)
		}
		superseded = sres.Semantic
		res.supersededRendered = len(superseded)
		// How many of the retired chunks were GOLD EVIDENCE. This is the number that
		// speaks to the standing caveat on every formation retrieval figure: a
		// correctly retired evidence chunk reads as a coverage miss, and without
		// this counter there is no way to tell that case from a genuine one.
		for _, m := range superseded {
			for _, ev := range evidenceBySession {
				if ev[m.ChunkID] {
					res.supersededEvidence++
					break
				}
			}
		}
	}
	// The SOURCE mode's step read (add-formation-source-reference). Like the
	// superseded query it runs AFTER scoreRetrieval, for the same reason: the
	// turns it recovers reach the generator and must not reach a metric.
	//
	// One read per question rather than one per chunk: the distinct steps the
	// matches reference are collected first, so a question whose ten hits came
	// from three conversations costs one read of three ids.
	// The gated modes read exactly the same steps over exactly the same bounded
	// prefix: the gate changes which of a step's turns are rendered, never which
	// steps are fetched, so neither new mode costs a read the source mode did not
	// already pay.
	var steps map[string]agentstore.LogStep
	if r.contextMode == ctxSource || r.contextMode == ctxAttributed || r.contextMode == ctxCombined {
		if ids := sourceStepIDs(matches); len(ids) > 0 {
			got, err := store.LogStepsByID(ctx, r.dbPath, r.enterprise, scope, ids)
			if err != nil {
				return nil, fmt.Errorf("LogStepsByID: %w", err)
			}
			steps = got
		}
	}
	body, used, note, sc := assembleContext(r.contextMode, q, matches, superseded, steps)
	res.contextMode = used
	res.sourceTurnsRendered = sc.turns
	res.sourceChars = sc.chars
	res.sourceMissingTurns = sc.missingTurns
	res.sourceUnresolved = sc.unresolved
	res.sourceClipped = sc.clipped
	res.agentFacts = sc.agentFacts
	res.userFacts = sc.userFacts
	res.wholeTurns = sc.wholeTurns
	res.withheldTurns = sc.withheldTurns
	res.bothRuleTurns = sc.bothRuleTurns
	r.jdg.debugContext(body, note, q.promptText(), gold)

	// N independent generate-and-judge pairs, not one answer judged N times:
	// the measured variance is in generation as much as in judging.
	prompt := genPrompt(q, body)
	repeats := max(r.judgeRepeats, 1)
	answers := make([]string, 0, repeats)
	for i := 0; i < repeats; i++ {
		correct, ans, err := r.jdg.evaluateAnswer(ctx, prompt, q.promptText(), gold)
		if err != nil {
			return nil, err
		}
		answers = append(answers, ans)
		res.judgeDraws++
		if correct {
			res.judgeCorrect++
		}
	}
	res.judged = true
	res.correct = res.judgeCorrect == res.judgeDraws
	return answers, nil
}

// scoreRetrieval computes coverage, any@k and channel attribution for one
// question over the chunks the query RETURNED.
//
// IT TAKES THE MATCH LIST AND NOTHING ELSE, which is the requirement rather than
// a signature preference. Round expansion can add a gold evidence turn the query
// never returned (that is the point of expanding), and a metric computed after
// assembly would credit retrieval with a turn that arithmetic supplied. Two runs
// differing only in how the generator's context was rendered must report the
// same cover@k, srecall and any@k, and the only way to be sure of that is for
// the metric to be unable to see the context at all.
//
// Only items with gold evidence are scored; abstention items leave scored=false
// and are counted aside.
func scoreRetrieval(res *questionResult, evidenceBySession map[string]map[string]bool, matches []agentstore.SemanticMatch) {
	if res.abs || len(evidenceBySession) == 0 {
		return
	}
	res.scored = true
	res.answerSessions = len(evidenceBySession)
	retrieved := make(map[string]bool, len(matches))
	channels := make(map[string]agentstore.RetrievalChannel, len(matches))
	for _, m := range matches {
		retrieved[m.ChunkID] = true
		channels[m.ChunkID] = m.Channels
	}
	// A session is covered if any of its acceptable evidence chunks was retrieved.
	for _, ev := range evidenceBySession {
		for cid := range ev {
			if retrieved[cid] {
				// Attribute the hit to the channel(s) that found it, before the break
				// below leaves the loop. Counted per evidence chunk, so a session
				// needing two chunks found by different channels reports both.
				switch c := channels[cid]; {
				case c.Has(agentstore.ChannelVector) && c.Has(agentstore.ChannelLexical):
					res.bothEvidence++
				case c.Has(agentstore.ChannelLexical):
					res.lexicalOnlyEvidence++
				default:
					res.vectorOnlyEvidence++
				}
				res.coveredSessions++
				res.anyHit = true
				break
			}
		}
	}
}

// answerText renders the gold answer as a string. LongMemEval's answer field
// varies in JSON type (string, number, ...), so unquote a JSON string and fall
// back to the raw bytes otherwise.
func answerText(q lmeQuestion) string {
	return rawAnswerText(q.Answer)
}

// rawAnswerText is answerText over a bare answer value, shared with the LoCoMo
// harness, whose answer field varies in type the same way.
func rawAnswerText(raw json.RawMessage) string {
	s := strings.TrimSpace(string(raw))
	if len(s) >= 2 && s[0] == '"' {
		var unquoted string
		if err := json.Unmarshal(raw, &unquoted); err == nil {
			return unquoted
		}
	}
	return s
}

// --- Scoreboard --------------------------------------------------------------

type typeStat struct {
	n          int     // scored (non-abstention, has-evidence) questions
	anyHits    int     // any@k count (≥1 evidence turn retrieved) — lenient foil
	fullCovers int     // cover@k count (ALL answer sessions covered) — strict
	covSum     float64 // sum of per-question coverage fractions (→ mean session-recall)
	abs        int     // abstention questions seen (not scored for retrieval)
	skipped    int     // non-abstention questions with no evidence sessions
	// Channel attribution over retrieved evidence (add-hybrid-retrieval task 8.3),
	// summed per type. Zero everywhere but vectorOnly in vector-only mode.
	vectorOnly  int
	lexicalOnly int
	both        int
	// Stage B (judging) — independent of the retrieval buckets above.
	//
	// judged counts QUESTIONS; draws counts the generate-and-judge pairs run over
	// them (--judge-repeats). accSum is the sum of per-question correct fractions,
	// so accuracy is accSum/judged: every question weighs the same however many
	// draws it got, which is what makes a repeated run comparable with a single
	// one. At one draw per question accSum is the correct count and the number is
	// bit-for-bit what this harness reported before repeats existed.
	judged       int
	draws        int
	correctDraws int
	accSum       float64
	// chunks is what INGEST wrote for this type's questions, summed.
	//
	// Recorded because it is half of what a --form run is comparing. Formation
	// trades index size against what survives extraction, and an accuracy number
	// with no index size beside it hides which side of that trade a result came
	// from: an ingest that stored five times as much and answered slightly better
	// has not obviously won. Counted for every question, not only scored ones,
	// because ingest happened regardless of whether retrieval could be scored.
	chunks    int
	questions int // questions whose ingest contributed to chunks
	// The history mode's two counters, summed (add-superseded-memory-context):
	// retired chunks shown to the generator, and how many of those were gold
	// evidence. Both zero in every other mode, since no other mode runs the query
	// that fills them.
	supersededRendered int
	supersededEvidence int
	// The source mode's counters, summed. Zero in every other mode.
	sourceTurnsRendered int
	sourceChars         int
	sourceMissingTurns  int
	sourceUnresolved    int
	sourceClipped       int
	// The gate's counters, summed (add-attribution-gated-expansion). Zero in every
	// ungated mode.
	agentFacts    int
	userFacts     int
	wholeTurns    int
	withheldTurns int
	bothRuleTurns int
}

type scoreboard struct {
	topK int
	// mode names the retrieval mode this run measured, and it is printed with the
	// results. A recorded comparison whose two halves cannot be told apart is not a
	// comparison, and the numbers alone do not say which mode produced them.
	mode   string
	byType map[string]*typeStat
	order  []string // first-seen order of types
	// questions is every result in run order, which is what makes a run resumable
	// and what makes two runs diffable question by question. The per-type
	// aggregates cannot answer "which question changed when top-k went from 10 to
	// 30", and that reversal is exactly how the last one was found.
	questions []questionResult
}

func newScoreboard(topK int, mode string) *scoreboard {
	return &scoreboard{topK: topK, mode: mode, byType: map[string]*typeStat{}}
}

func (s *scoreboard) stat(t string) *typeStat {
	st, ok := s.byType[t]
	if !ok {
		st = &typeStat{}
		s.byType[t] = st
		s.order = append(s.order, t)
	}
	return st
}

func (s *scoreboard) add(r questionResult) {
	s.questions = append(s.questions, r)
	st := s.stat(r.qtype)
	st.chunks += r.chunks
	st.questions++
	switch {
	case r.abs:
		st.abs++
	case !r.scored:
		// Non-abstention item with no gold evidence sessions: cannot score
		// retrieval, so don't dilute the retrieval denominators with it.
		st.skipped++
	default:
		st.n++
		st.covSum += r.coverage()
		if r.anyHit {
			st.anyHits++
		}
		if r.fullyCovered() {
			st.fullCovers++
		}
		st.vectorOnly += r.vectorOnlyEvidence
		st.lexicalOnly += r.lexicalOnlyEvidence
		st.both += r.bothEvidence
	}
	// Judging is tracked independently — every judged item counts, including
	// abstention and evidence-less ones.
	if r.judged {
		st.judged++
		st.draws += r.judgeDraws
		st.correctDraws += r.judgeCorrect
		st.accSum += r.answerRate()
	}
	// Summed over EVERY question rather than only scored ones, for the reason chunks
	// is: the block was rendered regardless of whether retrieval could be scored, and
	// its cost was paid either way.
	st.supersededRendered += r.supersededRendered
	st.supersededEvidence += r.supersededEvidence
	st.sourceTurnsRendered += r.sourceTurnsRendered
	st.sourceChars += r.sourceChars
	st.sourceMissingTurns += r.sourceMissingTurns
	st.sourceUnresolved += r.sourceUnresolved
	st.sourceClipped += r.sourceClipped
	st.agentFacts += r.agentFacts
	st.userFacts += r.userFacts
	st.wholeTurns += r.wholeTurns
	st.withheldTurns += r.withheldTurns
	st.bothRuleTurns += r.bothRuleTurns
}

func (s *scoreboard) print() {
	k := s.topK
	fmt.Printf("\n=== LongMemEval retrieval baseline (top-%d, mode=%s) ===\n", k, s.mode)
	fmt.Printf("%-28s %5s %8s %8s %8s %5s %5s\n",
		"question_type", "n", fmt.Sprintf("cover@%d", k), "srecall", fmt.Sprintf("any@%d", k), "abst", "skip")
	types := append([]string(nil), s.order...)
	sort.Strings(types)
	var tn, tcov, tany, tabs, tskip int
	var tcovsum float64
	for _, t := range types {
		st := s.byType[t]
		tn += st.n
		tcov += st.fullCovers
		tany += st.anyHits
		tcovsum += st.covSum
		tabs += st.abs
		tskip += st.skipped
		fmt.Printf("%-28s %5d %8s %8s %8s %5d %5d\n",
			t, st.n, pct(st.fullCovers, st.n), ratio(st.covSum, st.n), pct(st.anyHits, st.n), st.abs, st.skipped)
	}
	fmt.Printf("%-28s %5d %8s %8s %8s %5d %5d\n",
		"OVERALL", tn, pct(tcov, tn), ratio(tcovsum, tn), pct(tany, tn), tabs, tskip)

	// Channel attribution (add-hybrid-retrieval task 8.3), printed only when the
	// lexical channel actually contributed something. In vector-only mode every hit
	// is attributed to the vector channel and the block would say nothing.
	//
	// It is the difference between "hybrid scored better" and "hybrid scored better
	// BECAUSE the lexical channel reached evidence the vector channel missed". Only
	// the second justifies the capability, and only the lexical-only column shows it:
	// a gain with lexical-only near zero came from re-ranking hits the vector channel
	// already had.
	var tvec, tlex, tboth int
	for _, t := range types {
		st := s.byType[t]
		tvec += st.vectorOnly
		tlex += st.lexicalOnly
		tboth += st.both
	}
	if tlex > 0 || tboth > 0 {
		fmt.Printf("\n--- retrieved evidence by channel (top-%d, mode=%s) ---\n", k, s.mode)
		fmt.Printf("%-28s %8s %8s %8s %10s\n", "question_type", "vec", "lex", "both", "lex-only%")
		for _, t := range types {
			st := s.byType[t]
			tot := st.vectorOnly + st.lexicalOnly + st.both
			fmt.Printf("%-28s %8d %8d %8d %10s\n",
				t, st.vectorOnly, st.lexicalOnly, st.both, pct(st.lexicalOnly, tot))
		}
		tot := tvec + tlex + tboth
		fmt.Printf("%-28s %8d %8d %8d %10s\n", "OVERALL", tvec, tlex, tboth, pct(tlex, tot))
		fmt.Println("lex-only% is the share of retrieved evidence ONLY the lexical channel found;")
		fmt.Println("a hybrid gain with this near zero came from reordering, not from new recall.")
	}
	// Index size, printed next to the quality numbers rather than left in the
	// per-question lines. It is the other half of what a --form run trades, and a
	// reader comparing two runs should not have to add up scrollback to find it.
	var tchunks, tq int
	for _, t := range types {
		tchunks += s.byType[t].chunks
		tq += s.byType[t].questions
	}
	if tchunks > 0 {
		fmt.Printf("%-28s %5d chunk(s) ingested (%s per question)\n", "INDEX", tchunks, ratio(float64(tchunks), tq))
	}
	// The history mode's cost and its diagnostic, printed beside the index for the
	// same reason: they qualify the numbers above and a reader should not have to
	// open the results file to find them.
	var tsup, tsupEv int
	for _, t := range types {
		tsup += s.byType[t].supersededRendered
		tsupEv += s.byType[t].supersededEvidence
	}
	if tsup > 0 {
		fmt.Printf("%-28s %5d superseded chunk(s) shown to the generator (%s per question), %d of them gold evidence\n",
			"HISTORY", tsup, ratio(float64(tsup), tq), tsupEv)
		fmt.Println("A gold-evidence chunk in the superseded block is a coverage MISS above that was")
		fmt.Println("retirement working as designed; cover@k in this arm is not comparable to per-turn's.")
	}
	// The source mode's cost and its delivery check, printed on the same terms.
	var tsrcTurns, tsrcChars, tsrcMissing, tsrcUnresolved, tsrcClipped int
	for _, t := range types {
		tsrcTurns += s.byType[t].sourceTurnsRendered
		tsrcChars += s.byType[t].sourceChars
		tsrcMissing += s.byType[t].sourceMissingTurns
		tsrcUnresolved += s.byType[t].sourceUnresolved
		tsrcClipped += s.byType[t].sourceClipped
	}
	if tsrcTurns > 0 || tsrcMissing > 0 || tsrcUnresolved > 0 {
		fmt.Printf("%-28s %5d source turn(s) shown to the generator (%s per question), %s chars per question, %d clipped to %d chars\n",
			"SOURCES", tsrcTurns, ratio(float64(tsrcTurns), tq), ratio(float64(tsrcChars), tq), tsrcClipped, sourceTurnClipChars)
		fmt.Printf("%-28s %5d retrieved chunk(s) carried no turn list, %d referenced a step that did not resolve\n",
			"", tsrcMissing, tsrcUnresolved)
		if tsrcUnresolved > 0 {
			fmt.Println("An unresolved reference is a PLATFORM defect (the step was not written or not")
			fmt.Println("returned), unlike a missing turn list, which is the extractor's attribution.")
		}
	}
	// The gate's own report (add-attribution-gated-expansion), printed only by the
	// modes that classify.
	//
	// The SHARE is the first number here rather than a footnote, because it is what
	// says the measurement happened at all. A run whose classifier matched nothing
	// renders exactly what a clipped source run renders, so it would score as an
	// ordinary result while having exercised nothing; and a run that classified but
	// withheld nothing had no assistant turn to keep out of a user's fact, which is a
	// different finding from the gate not paying.
	var tAgent, tUser, tWhole, tWithheld, tBoth int
	for _, t := range types {
		tAgent += s.byType[t].agentFacts
		tUser += s.byType[t].userFacts
		tWhole += s.byType[t].wholeTurns
		tWithheld += s.byType[t].withheldTurns
		tBoth += s.byType[t].bothRuleTurns
	}
	if classified := tAgent + tUser; classified > 0 {
		fmt.Printf("%-28s %5d of %d expandable chunk(s) classified agent-attributed (%s), markers: %s\n",
			"ATTRIBUTION", tAgent, classified, pct(tAgent, classified), attributionRule)
		fmt.Printf("%-28s %5d turn(s) rendered whole under the agent rule, %d withheld under the user rule, %d admitted by both\n",
			"", tWhole, tWithheld, tBoth)
		if tAgent == 0 {
			fmt.Println("NOTHING classified agent-attributed, so this run rendered what the clipped source")
			fmt.Println("mode renders and did not exercise the gate; its score is not a result about it.")
		}
		if tWithheld == 0 {
			// Said precisely, because the gate has TWO halves and only one of them is
			// idle here. No user-attributed fact reached another speaker's turn, so the
			// user rule changed nothing; the agent rule may still have done all its
			// work, and the whole-turn count above is how much.
			fmt.Println("NOTHING was withheld: no user-attributed fact referenced another speaker's turn,")
			fmt.Println("so the user rule was inert and any difference from 'source' is the agent rule")
			fmt.Println("rendering whole what the clip would have cut.")
		}
	}
	fmt.Printf("\ncover@%d = ALL answer sessions had an evidence turn in top-%d (strict, multi-hop).\n", k, k)
	fmt.Printf("srecall  = mean fraction of answer sessions covered (partial credit).\n")
	fmt.Printf("any@%d   = ≥1 evidence turn in top-%d (lenient foil).\n", k, k)
	if tabs > 0 {
		fmt.Printf("abst     = abstention items (no gold evidence); reported but not scored.\n")
	}
	if tskip > 0 {
		fmt.Printf("skip     = non-abstention items with no evidence sessions; excluded.\n")
	}

	// Stage B: answer accuracy, shown only if any item was judged.
	var tjud, tdraws, tcorrect int
	var taccsum float64
	for _, st := range s.byType {
		tjud += st.judged
		tdraws += st.draws
		tcorrect += st.correctDraws
		taccsum += st.accSum
	}
	if tjud > 0 {
		fmt.Printf("\n=== Answer accuracy (LLM-judged, top-%d context) ===\n", k)
		fmt.Printf("%-28s %5s %7s %8s\n", "question_type", "n", "draws", "accuracy")
		for _, t := range types {
			st := s.byType[t]
			fmt.Printf("%-28s %5d %7d %8s\n", t, st.judged, st.draws, pctf(st.accSum, st.judged))
		}
		fmt.Printf("%-28s %5d %7d %8s\n", "OVERALL", tjud, tdraws, pctf(taccsum, tjud))
		// The mean is spelled out because it is not the number this table used to
		// print. A run at one draw per question reports the old quantity exactly; a
		// repeated run reports the estimator that a one-question difference can be
		// read against, and the two must not be mistaken for each other in a doc.
		fmt.Printf("\naccuracy = MEAN over questions of (draws judged correct / draws), %d draw(s)\n", drawsPerQuestion(tdraws, tjud))
		fmt.Printf("           per question; equals judged-correct / judged at one draw.\n")
		fmt.Printf("           Denominator includes abstention items.\n")
	}
}

// drawsPerQuestion reports the repeat count a run used, from the totals, so the
// footnote does not have to be handed the flag.
func drawsPerQuestion(draws, judged int) int {
	if judged == 0 {
		return 0
	}
	return draws / judged
}

// --- Results file ------------------------------------------------------------
//
// These types are the file, and they are package-level rather than local to
// writeJSON because --resume READS them back. A results file is now the handle
// to the workspaces a run left behind, so the writer and the reader have to be
// the same declaration or a resume would be parsing a guess at what was written.

type typeOut struct {
	Type          string  `json:"question_type"`
	N             int     `json:"n"`
	FullCovers    int     `json:"full_covers"`
	CoverAtK      float64 `json:"cover_at_k"`     // strict: all answer sessions covered
	SessionRecall float64 `json:"session_recall"` // mean fraction of answer sessions covered
	AnyHits       int     `json:"any_hits"`
	AnyAtK        float64 `json:"any_at_k"` // lenient foil
	Abstentions   int     `json:"abstentions"`
	Skipped       int     `json:"skipped"`
	Judged        int     `json:"judged"`
	Correct       int     `json:"correct"`
	// Draws and CorrectDraws are the generate-and-judge pairs behind Judged
	// (--judge-repeats). Accuracy is the MEAN of the per-question fractions, not
	// CorrectDraws/Draws: pooling draws would let a question that happened to be
	// repeated more often weigh more, and at one draw the two coincide anyway.
	Draws        int     `json:"draws"`
	CorrectDraws int     `json:"correct_draws"`
	Accuracy     float64 `json:"answer_accuracy"`
	// What ingest wrote, so a results file carries both halves of the trade
	// rather than only the half that flatters whichever ingest produced it.
	Chunks     int     `json:"chunks_ingested"`
	ChunksPerQ float64 `json:"chunks_per_question"`
	// Which channel found the retrieved evidence (add-hybrid-retrieval task 8.3).
	// A comparison file without these can say that hybrid won but not why, and
	// "why" is the part that justifies the capability.
	VectorOnlyEvidence  int `json:"vector_only_evidence"`
	LexicalOnlyEvidence int `json:"lexical_only_evidence"`
	BothEvidence        int `json:"both_evidence"`
}

type formOut struct {
	// Model names the formation model when it is not the region's configured one
	// (--form-bedrock-model). Empty means the region's, which is every file written
	// before the flag existed.
	Model         string `json:"model,omitempty"`
	Sessions      int    `json:"sessions"`
	Wrote         int    `json:"sessions_that_wrote"`
	Empty         int    `json:"sessions_that_wrote_nothing"`
	Candidates    int    `json:"candidates"`
	Rejected      int    `json:"candidates_rejected"`
	Supersessions int    `json:"supersessions"`
}

// questionOut is one question's record: what was ingested, where it went, and
// how it scored.
//
// AgentID and Evidence are what make the file a resume handle rather than a
// report. Evidence is serialised for BOTH ingest modes even though the per-turn
// map is derivable from the dataset: the formation map exists only in the
// receipts and cannot be re-derived at all, so deriving one and reading the
// other would be two code paths where the spec wants one, and a later change to
// the per-turn builder would silently rescore an old run against a map it never
// used. The chunk ids are sorted on write so two runs over one ingest produce
// byte-identical files.
type questionOut struct {
	QuestionID string `json:"question_id"`
	Type       string `json:"question_type"`
	AgentID    string `json:"agent_id"`
	Ingest     string `json:"ingest"`
	Chunks     int    `json:"chunks_ingested"`
	// Evidence maps an answer session id to the chunk ids accepted as its
	// evidence: the map coverage was scored against.
	Evidence map[string][]string `json:"evidence"`
	// Outcomes, beside the record rather than only in the per-type aggregate, so
	// two configurations can be diffed question by question. That is how the
	// top-10-correct/top-30-wrong reversal was found, and no aggregate shows it.
	Abstention      bool   `json:"abstention"`
	Scored          bool   `json:"scored"`
	AnswerSessions  int    `json:"answer_sessions"`
	CoveredSessions int    `json:"covered_sessions"`
	AnyHit          bool   `json:"any_hit"`
	JudgeDraws      int    `json:"judge_draws"`
	JudgeCorrect    int    `json:"judge_correct"`
	ContextMode     string `json:"context_mode"`
	// The history mode's counters. Additive with `omitempty`: a pre-change file has
	// neither, and absent correctly means zero, so an older results file still reads
	// and still resumes.
	SupersededRendered int `json:"superseded_rendered,omitempty"`
	SupersededEvidence int `json:"superseded_evidence,omitempty"`
	// The source mode's counters, additive with `omitempty` on the same terms: a
	// pre-change file has none and absent correctly means zero.
	SourceTurnsRendered int `json:"source_turns_rendered,omitempty"`
	SourceChars         int `json:"source_chars,omitempty"`
	SourceMissingTurns  int `json:"source_missing_turns,omitempty"`
	SourceUnresolved    int `json:"source_unresolved,omitempty"`
	SourceClipped       int `json:"source_clipped,omitempty"`
	// The gate's counters, additive on the same terms.
	AgentFacts    int `json:"agent_facts,omitempty"`
	UserFacts     int `json:"user_facts,omitempty"`
	WholeTurns    int `json:"whole_turns,omitempty"`
	WithheldTurns int `json:"withheld_turns,omitempty"`
	BothRuleTurns int `json:"both_rule_turns,omitempty"`
}

// resultsFile is a run's whole record: the run-level parameters the ingest
// depended on, the per-type aggregates, and the per-question records.
type resultsFile struct {
	Dataset string `json:"dataset"`
	Region  string `json:"region"`
	// Enterprise is recorded because a resume's vouch check is enterprise-scoped:
	// GetAgent under the wrong tenant reports every workspace as missing, which
	// looks exactly like a destroyed run.
	Enterprise string `json:"enterprise"`
	TopK       int    `json:"top_k"`
	Ingest     string `json:"ingest"`
	// ContextMode and JudgeRepeats describe the MEASUREMENT, not the ingest, and
	// they are recorded because a prompt-rendering change is part of the
	// configuration a number came from.
	ContextMode  string `json:"context_mode"`
	JudgeRepeats int    `json:"judge_repeats"`
	// SourceExpandDepth is how many of the highest-ranked chunks the source mode
	// expanded, written only by a source-mode run. It is recorded for the reason
	// TopK is: the depth is a compile-time constant today, and a constant is only
	// unambiguous while it is unchanged, whereas results files outlive the build
	// that wrote them.
	SourceExpandDepth int `json:"source_expand_depth,omitempty"`
	// SourceClipChars is the per-turn clip length the source mode applied, recorded
	// on the same terms and for the same reason as the depth. In a gated mode it is
	// the length the USER rule applied; the agent rule renders whole, which is what
	// the gate is for.
	SourceClipChars int `json:"source_clip_chars,omitempty"`
	// AttributionRule is the classifier a gated run used, written only by a gated
	// run. Recorded for a sharper reason than the depth: widening the marker set
	// makes a different classifier and therefore a different measurement, so a score
	// without it beside cannot be compared to another gated score.
	AttributionRule string `json:"attribution_rule,omitempty"`
	// StageBProvider, GenModel and JudgeModel say WHAT SCORED THIS RUN
	// (add-stage-b-provider).
	//
	// Recorded because a score is a property of the memory, the rendering AND the
	// model that read it, and until this change a results file named only the first
	// two. Every file written before it was scored by whatever the defaults were at
	// the time, which is recoverable only from the git history of this file.
	// Additive: their absence means the run predates the recording, not that nothing
	// scored it.
	StageBProvider string `json:"stage_b_provider,omitempty"`
	GenModel       string `json:"gen_model,omitempty"`
	JudgeModel     string `json:"judge_model,omitempty"`
	// The temperatures the stage-B calls ran at, written by a provider that sets
	// them explicitly. The generator runs hot so repeated draws are independent and
	// the grader runs cold so a grade does not wobble; a reader of a noise floor
	// needs to know which.
	//
	// POINTERS, because the grader's temperature is ZERO and zero is the value that
	// matters most here. With a plain float64 and `omitempty`, the one setting a
	// reader must not assume would be the one field the file never wrote, and a
	// cold grader would look exactly like an unrecorded one. A provider that does
	// not set temperatures explicitly writes neither field.
	GenTemperature   *float64 `json:"gen_temperature,omitempty"`
	JudgeTemperature *float64 `json:"judge_temperature,omitempty"`
	// Rerank records whether the reranking stage produced these results. It belongs
	// beside retrieval_mode rather than with the judging fields: it changes what was
	// RETRIEVED, so two files that differ only here are not comparable as retrieval
	// numbers unless the difference is the thing being measured.
	Rerank bool `json:"rerank"`
	// TotalChunks is the run's whole index size, which is the number the two
	// ingest modes are actually compared on. Per type it is noise; summed it is
	// the compression ratio.
	TotalChunks int           `json:"total_chunks_ingested"`
	Form        *formOut      `json:"form,omitempty"`
	Mode        string        `json:"retrieval_mode"`
	Types       []typeOut     `json:"types"`
	Questions   []questionOut `json:"questions"`
}

// runMeta is the run-level half of a results file: everything the scoreboard
// does not itself know.
type runMeta struct {
	dataset      string
	region       string
	enterprise   string
	ingest       string
	contextMode  string
	judgeRepeats int
	rerank       bool
	// What scored it: empty on a retrieval-only run, which grades nothing.
	provider   string
	genModel   string
	judgeModel string
	// form is the formation ingest's counters, either from this run's ingester or
	// copied through from the file a resume was given. A resumed formation run
	// did not form anything, and dropping the counters would leave its file
	// unable to explain its own score.
	form *formOut
}

// evidenceOut renders an evidence map for the file: session id to SORTED chunk
// ids, so the same ingest scored twice writes the same bytes.
func evidenceOut(ev map[string]map[string]bool) map[string][]string {
	out := make(map[string][]string, len(ev))
	for sid, cids := range ev {
		ids := make([]string, 0, len(cids))
		for cid := range cids {
			ids = append(ids, cid)
		}
		sort.Strings(ids)
		out[sid] = ids
	}
	return out
}

// evidenceIn is evidenceOut's inverse, used by --resume to score against the map
// the ingesting run actually used.
func evidenceIn(ev map[string][]string) map[string]map[string]bool {
	out := make(map[string]map[string]bool, len(ev))
	for sid, ids := range ev {
		set := make(map[string]bool, len(ids))
		for _, id := range ids {
			set[id] = true
		}
		out[sid] = set
	}
	return out
}

// writeJSON records a run's per-type results and its per-question records.
//
// IT RECORDS THE INGEST MODE, and that is not decoration. A --form run and a
// per-turn run produce structurally identical files, so without this field two
// results are indistinguishable by content and the comparison this harness exists
// to support becomes a guess about which file was which. The formation counters
// ride along for the same reason: a cover@k that dropped because sessions were
// judged already-known is a different result from one that dropped because
// extraction was poor, and only those numbers separate them.
func (s *scoreboard) writeJSON(path string, meta runMeta) error {
	out := resultsFile{
		Dataset: meta.dataset, Region: meta.region, Enterprise: meta.enterprise,
		TopK: s.topK, Ingest: meta.ingest, ContextMode: meta.contextMode,
		JudgeRepeats: meta.judgeRepeats, Rerank: meta.rerank, Form: meta.form, Mode: s.mode,
		StageBProvider: meta.provider, GenModel: meta.genModel, JudgeModel: meta.judgeModel,
	}
	if meta.provider == providerVertex {
		gen, jdg := float64(vertexGenTemperature), float64(vertexJudgeTemperature)
		out.GenTemperature, out.JudgeTemperature = &gen, &jdg
	}
	switch meta.contextMode {
	case ctxSource:
		out.SourceExpandDepth = sourceExpandDepth
		out.SourceClipChars = sourceTurnClipChars
	case ctxAttributed, ctxCombined:
		out.SourceExpandDepth = sourceExpandDepth
		out.SourceClipChars = sourceTurnClipChars
		out.AttributionRule = attributionRule
	}
	types := append([]string(nil), s.order...)
	sort.Strings(types)
	for _, t := range types {
		st := s.byType[t]
		out.Types = append(out.Types, typeOut{
			Type: t, N: st.n, FullCovers: st.fullCovers,
			CoverAtK:      rateVal(st.fullCovers, st.n),
			SessionRecall: rateVal64(st.covSum, st.n),
			AnyHits:       st.anyHits, AnyAtK: rateVal(st.anyHits, st.n),
			Abstentions: st.abs, Skipped: st.skipped,
			Judged: st.judged, Correct: st.correctDraws,
			Draws: st.draws, CorrectDraws: st.correctDraws,
			Accuracy: rateVal64(st.accSum, st.judged),
			Chunks:   st.chunks, ChunksPerQ: rateVal64(float64(st.chunks), st.questions),
			VectorOnlyEvidence: st.vectorOnly, LexicalOnlyEvidence: st.lexicalOnly,
			BothEvidence: st.both,
		})
		out.TotalChunks += st.chunks
	}
	for _, r := range s.questions {
		out.Questions = append(out.Questions, questionOut{
			QuestionID: r.questionID, Type: r.qtype, AgentID: r.agentID,
			Ingest: r.ingest, Chunks: r.chunks, Evidence: evidenceOut(r.evidence),
			Abstention: r.abs, Scored: r.scored,
			AnswerSessions: r.answerSessions, CoveredSessions: r.coveredSessions,
			AnyHit: r.anyHit, JudgeDraws: r.judgeDraws, JudgeCorrect: r.judgeCorrect,
			ContextMode:         r.contextMode,
			SupersededRendered:  r.supersededRendered,
			SupersededEvidence:  r.supersededEvidence,
			SourceTurnsRendered: r.sourceTurnsRendered,
			SourceChars:         r.sourceChars,
			SourceMissingTurns:  r.sourceMissingTurns,
			SourceUnresolved:    r.sourceUnresolved,
			SourceClipped:       r.sourceClipped,
			AgentFacts:          r.agentFacts,
			UserFacts:           r.userFacts,
			WholeTurns:          r.wholeTurns,
			WithheldTurns:       r.withheldTurns,
			BothRuleTurns:       r.bothRuleTurns,
		})
	}
	b, err := json.MarshalIndent(out, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(path, b, 0o644)
}

// readResultsFile reads a results file as a RESUME TARGET, which is a stricter
// thing than reading it as a report: every field a resume acts on has to be
// present, because the alternative to refusing here is scoring against a
// half-described run and reporting the number as if it meant something.
func readResultsFile(path string) (*resultsFile, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("--resume: read %q: %w", path, err)
	}
	var rf resultsFile
	if err := json.Unmarshal(b, &rf); err != nil {
		return nil, fmt.Errorf("--resume: parse %q: %w", path, err)
	}
	if len(rf.Questions) == 0 {
		return nil, fmt.Errorf("--resume: %q was written by a run that recorded no workspaces, so there is nothing to pick back up; only a run made with --keep --out records the per-question section a resume needs", path)
	}
	for i, e := range rf.Questions {
		switch {
		case e.QuestionID == "":
			return nil, fmt.Errorf("--resume: %q is malformed: entry %d has no question_id", path, i)
		case e.AgentID == "":
			return nil, fmt.Errorf("--resume: %q is malformed: entry %d (%s) has no agent_id", path, i, e.QuestionID)
		}
	}
	if rf.Ingest == "" {
		rf.Ingest = ingestPerTurn
	}
	return &rf, nil
}

// resumePlan resolves a results file's records against the dataset the resuming
// run was given, in the file's order.
//
// BOTH CHECKS RUN BEFORE ANYTHING IS SCORED, and both list every offender rather
// than the first: a resume aimed at the wrong dataset file should say so once,
// not one question at a time over a run that then reports a number.
//
// The chunk-count check is the one that catches the likely mistake. The cleaned
// and the original LongMemEval files share question ids but not their turns, so
// a resume against the wrong one resolves every id happily and then scores
// against an evidence map describing different content. Formation entries have
// no derivable count, so that arm is trusted on the id match alone and the check
// is weaker there by construction.
func resumePlan(rf *resultsFile, dataset []lmeQuestion) ([]lmeQuestion, []questionOut, error) {
	byID := make(map[string]lmeQuestion, len(dataset))
	for _, q := range dataset {
		byID[q.QuestionID] = q
	}
	var missing, mismatched []string
	qs := make([]lmeQuestion, 0, len(rf.Questions))
	es := make([]questionOut, 0, len(rf.Questions))
	for _, e := range rf.Questions {
		q, ok := byID[e.QuestionID]
		if !ok {
			missing = append(missing, e.QuestionID)
			continue
		}
		if e.Ingest == ingestPerTurn || (e.Ingest == "" && rf.Ingest == ingestPerTurn) {
			if _, total := perTurnEvidence(q); total != e.Chunks {
				mismatched = append(mismatched, fmt.Sprintf("%s (file %d, dataset %d)", e.QuestionID, e.Chunks, total))
			}
		}
		qs = append(qs, q)
		es = append(es, e)
	}
	if len(missing) > 0 {
		return nil, nil, fmt.Errorf("--resume: %d question(s) in the results file are not in --dataset: %s", len(missing), strings.Join(missing, ", "))
	}
	if len(mismatched) > 0 {
		return nil, nil, fmt.Errorf("--resume: --dataset is not the file that was ingested; chunk counts differ for %d question(s): %s", len(mismatched), strings.Join(mismatched, ", "))
	}
	return qs, es, nil
}

// --- small formatting helpers ---

func pct(num, den int) string {
	if den == 0 {
		return "   n/a"
	}
	return fmt.Sprintf("%5.1f%%", 100*float64(num)/float64(den))
}

// pctf is pct for a quantity that is already a sum of fractions (the repeated-
// judging mean), so a run at one draw prints the identical string pct did.
func pctf(sum float64, den int) string {
	if den == 0 {
		return "   n/a"
	}
	return fmt.Sprintf("%5.1f%%", 100*sum/float64(den))
}

func ratio(sum float64, den int) string {
	if den == 0 {
		return "   n/a"
	}
	return fmt.Sprintf("%.3f", sum/float64(den))
}

func rateVal(num, den int) float64 {
	if den == 0 {
		return 0
	}
	return float64(num) / float64(den)
}

func rateVal64(sum float64, den int) float64 {
	if den == 0 {
		return 0
	}
	return sum / float64(den)
}
