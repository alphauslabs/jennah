package subcmds

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"

	"cloud.google.com/go/spanner"
	database "cloud.google.com/go/spanner/admin/database/apiv1"
	"github.com/alphauslabs/jennah/jennah/app"
	"github.com/alphauslabs/jennah/jennah/params"
	"github.com/alphauslabs/jennah/pkg/agentstore"
	yaml "github.com/goccy/go-yaml"
	"github.com/google/uuid"
	"github.com/spf13/cobra"
	"golang.org/x/sync/errgroup"
)

// BeirCmd runs a BEIR-format retrieval benchmark against the live data plane,
// comparing the vector channel alone against hybrid retrieval over ONE ingested
// corpus (add-hybrid-retrieval group 8).
//
// IT EXISTS BECAUSE LONGMEMEVAL CANNOT ANSWER THE QUESTION. Measured 2026-09-02,
// hybrid changed nothing there: identical scores on every type, and of 49 retrieved
// evidence chunks, ZERO were found by the lexical channel alone. That is a property
// of the corpus rather than a result about the channel. LongMemEval was already at
// 100% any@10 so there was almost no headroom, and its six question types are
// natural-language recall about a user's life, containing essentially none of the
// rare identifiers, codes and proper nouns the lexical channel was built for.
//
// A corpus that can discriminate needs two things LongMemEval lacks: headroom, and
// queries whose answers turn on a literal term. SciFact has both. 59% of its
// query/gold pairs share a term appearing in 20 or fewer of the 5,183 documents.
//
// IT IS A SEPARATE COMMAND, not a flag on longmemeval, because the corpus model and
// the scoring unit both differ. LongMemEval builds a per-question haystack and scores
// SESSION COVERAGE; BEIR has one shared corpus scored against qrels. Behind flags in
// one file that would be two loaders and two scorers pretending to be one command.
//
// ONE INGEST SERVES BOTH MODES, which is the methodological gain over the
// LongMemEval runs. Those re-ingested per mode, so the two runs read different chunk
// rows; here both modes query identical rows and the retrieval mode is the only
// variable. It is also far cheaper: 5,183 embeddings once, against ~15,000 per
// LongMemEval run.
//
//	jennah beir --config config.yaml --corpus ~/scifact --enterprise <id>
//
// HYBRID REQUIRES the enterprise to have the lexical channel enabled and its chunks
// indexed (`jennah lexical-enable`), or the hybrid half refuses. The vector half runs
// regardless.
func BeirCmd() *cobra.Command {
	var (
		corpusDir  string
		region     string
		enterprise string
		topK       int
		batch      int
		workers    int
		limit      int
		split      string
		out        string
		keep       bool
		rerank     bool
	)
	cmd := &cobra.Command{
		Use:          "beir",
		Short:        "Run a BEIR-format retrieval benchmark comparing vector-only against hybrid retrieval",
		SilenceUsage: true,
		Long: `Ingest a BEIR-format corpus ONCE and query it in both retrieval modes, so the
only difference between the two result sets is the mode.

Expects a directory holding the standard BEIR layout:

  corpus.jsonl      {"_id", "title", "text"}
  queries.jsonl     {"_id", "text"}
  qrels/<split>.tsv query-id <TAB> corpus-id <TAB> score   (header row skipped)

Each document becomes one chunk (title and text concatenated, which is standard BEIR
practice), embedded server-side. Both modes then query the SAME stored chunks, so
neither can be advantaged by a different ingest.

Reports recall@k, nDCG@10 and MRR@10 per mode, plus which retrieval channel found
each relevant document. That last column is the point: a hybrid gain with
lexical-only near zero came from reordering hits the vector channel already had,
which is a different claim from the channel adding recall.

Hybrid requires the enterprise to have the lexical channel enabled and indexed:

  jennah lexical-enable --enterprise <id> --config <config>

The corpus workspace is destroyed on the way out unless --keep.`,
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx := context.Background()
			if params.Config == "" {
				return fmt.Errorf("--config is required")
			}
			if corpusDir == "" {
				return fmt.Errorf("--corpus is required (a directory holding corpus.jsonl, queries.jsonl and qrels/)")
			}
			b, err := os.ReadFile(params.Config)
			if err != nil {
				return fmt.Errorf("read config %q: %w", params.Config, err)
			}
			var cfg app.Config
			if err := yaml.Unmarshal(b, &cfg); err != nil {
				return fmt.Errorf("parse config: %w", err)
			}
			if cfg.DataPlane == nil {
				return fmt.Errorf("no dataPlane block is configured")
			}
			regionName := region
			if regionName == "" {
				regionName = cfg.DataPlane.DefaultRegion
			}
			rc := cfg.DataPlane.Regions[regionName]
			if rc == nil || rc.Database == "" {
				return fmt.Errorf("region %q has no database configured", regionName)
			}
			if rc.EmbeddingEndpoint == "" {
				return fmt.Errorf("region %q has no embeddingEndpoint; this benchmark embeds server-side", regionName)
			}

			docs, queries, qrels, err := loadBeir(corpusDir, split)
			if err != nil {
				return err
			}
			// Deterministic query order, so --limit takes the same slice every run and
			// the two modes see the same questions.
			qids := make([]string, 0, len(qrels))
			for qid := range qrels {
				qids = append(qids, qid)
			}
			sort.Strings(qids)
			if limit > 0 && limit < len(qids) {
				qids = qids[:limit]
			}
			if len(qids) == 0 {
				return fmt.Errorf("no queries with judgements in split %q", split)
			}

			sc, err := spanner.NewClient(ctx, cfg.MainDB())
			if err != nil {
				return fmt.Errorf("spanner client: %w", err)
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
			// --rerank installs the stage on this harness's own store, before the
			// corpus is ingested, so a misconfigured endpoint costs a second rather
			// than a 5,000-document embed.
			if rerank {
				rr, err := newRerankerFor(ctx, cfg)
				if err != nil {
					return fmt.Errorf("--rerank: %w", err)
				}
				if !rr.Configured() {
					return fmt.Errorf("--rerank: no region in --config has a rerankerEndpoint, so every reranked query would be refused")
				}
				store.SetReranker(rr)
				fmt.Printf("rerank: ON (candidates retrieved wider than --topk, reranked back to it)\n")
			}

			fmt.Printf("beir: corpus=%s docs=%d queries=%d split=%s region=%s topk=%d enterprise=%s\n",
				corpusDir, len(docs), len(qids), split, regionName, topK, enterprise)

			// One workspace holds the whole corpus. Both modes query it.
			agentID := uuid.NewString()
			scope := agentstore.TrustedScope(agentID)
			if err := store.InsertAgent(ctx, rc.Database, &agentstore.Agent{
				EnterpriseID:    enterprise,
				AgentInstanceID: agentID,
				AgentName:       "beir-" + filepath.Base(corpusDir),
				Region:          regionName,
				Status:          agentstore.StatusActive,
			}); err != nil {
				return fmt.Errorf("InsertAgent: %w", err)
			}
			if !keep {
				defer func() {
					if _, err := store.DestroyAgent(context.Background(), rc.Database, enterprise, agentID); err != nil {
						fmt.Printf("warning: destroy workspace %s: %v\n", agentID, err)
					}
				}()
			}

			fmt.Printf("ingesting %d documents...\n", len(docs))
			if err := ingestBeir(ctx, store, rc.Database, enterprise, scope, docs, batch, workers); err != nil {
				return err
			}
			fmt.Printf("ingested %d documents into workspace %s\n", len(docs), agentID)

			// Every arm over the SAME rows, the same queries and the same order, so
			// the only difference between two result sets is the retrieval setting
			// named in the label. The reranked arms are added only when --rerank is
			// given, so an ordinary run costs no ranking calls.
			arms := []struct {
				name   string
				mode   agentstore.RetrievalMode
				rerank bool
			}{
				{"vector", agentstore.RetrievalVectorOnly, false},
				{"hybrid", agentstore.RetrievalHybrid, false},
			}
			if rerank {
				arms = append(arms,
					struct {
						name   string
						mode   agentstore.RetrievalMode
						rerank bool
					}{"vector+rerank", agentstore.RetrievalVectorOnly, true},
					struct {
						name   string
						mode   agentstore.RetrievalMode
						rerank bool
					}{"hybrid+rerank", agentstore.RetrievalHybrid, true})
			}
			results := map[string]*beirScore{}
			for _, m := range arms {
				fmt.Printf("querying: mode=%s (%d queries)\n", m.name, len(qids))
				sb, err := runBeirQueries(ctx, store, rc.Database, enterprise, scope, qids, queries, qrels, topK, m.mode, m.rerank, m.name)
				if err != nil {
					// A hybrid refusal is reported and does NOT abort: the vector half is a
					// real result worth keeping, and the most likely cause is that the
					// enterprise was never enabled, which the message says.
					fmt.Printf("  mode=%s FAILED: %v\n", m.name, err)
					continue
				}
				results[m.name] = sb
			}
			printBeirComparison(results, topK)
			if out != "" {
				if err := writeBeirJSON(out, corpusDir, regionName, split, topK, len(docs), len(qids), results); err != nil {
					return err
				}
				fmt.Printf("\nwrote results to %s\n", out)
			}
			return nil
		},
	}
	cmd.Flags().SortFlags = false
	cmd.Flags().StringVar(&corpusDir, "corpus", "", "Directory holding corpus.jsonl, queries.jsonl and qrels/ (REQUIRED)")
	cmd.Flags().StringVar(&split, "split", "test", "qrels split to score against")
	cmd.Flags().StringVar(&region, "region", "", "Jennah region id (empty = config defaultRegion); must have an embeddingEndpoint")
	cmd.Flags().StringVar(&enterprise, "enterprise", "", "Enterprise UUID to run as (REQUIRED; hybrid needs it lexical-enabled)")
	cmd.Flags().IntVar(&topK, "topk", 10, "Results retrieved per query")
	cmd.Flags().IntVar(&limit, "limit", 0, "Max queries to run (0 = all judged queries in the split)")
	cmd.Flags().IntVar(&batch, "batch", 64, "Documents embedded and committed per transaction")
	cmd.Flags().IntVar(&workers, "workers", 4, "Concurrent commit transactions during ingest")
	cmd.Flags().StringVar(&out, "out", "", "Optional path to write the comparison as JSON")
	cmd.Flags().BoolVar(&keep, "keep", false, "Do not destroy the corpus workspace afterwards")
	cmd.Flags().BoolVar(&rerank, "rerank", false, "Also run vector+rerank and hybrid+rerank arms over the same ingest (add-retrieval-reranking), so all four are comparable in one run. SPENDS a reranking call per query per reranked arm. SciFact is a PRECISION corpus (one gold document, graded by nDCG@10), which is the metric family rerankers are built for, unlike LongMemEval's multi-hop cover@k")
	return cmd
}

// beirDoc is one corpus document.
type beirDoc struct {
	ID    string `json:"_id"`
	Title string `json:"title"`
	Text  string `json:"text"`
}

// content is what gets embedded and indexed: title and text together, which is what
// BEIR baselines index, so a number here is comparable to a published one.
func (d beirDoc) content() string {
	t := strings.TrimSpace(d.Title)
	x := strings.TrimSpace(d.Text)
	if t == "" {
		return x
	}
	return t + "\n\n" + x
}

// loadBeir reads the three standard files. qrels maps query id to the relevant
// document ids and their graded relevance.
func loadBeir(dir, split string) ([]beirDoc, map[string]string, map[string]map[string]int, error) {
	var docs []beirDoc
	if err := eachJSONLine(filepath.Join(dir, "corpus.jsonl"), func(line []byte) error {
		var d beirDoc
		if err := json.Unmarshal(line, &d); err != nil {
			return err
		}
		if d.ID != "" {
			docs = append(docs, d)
		}
		return nil
	}); err != nil {
		return nil, nil, nil, fmt.Errorf("read corpus: %w", err)
	}

	queries := map[string]string{}
	if err := eachJSONLine(filepath.Join(dir, "queries.jsonl"), func(line []byte) error {
		var q struct {
			ID   string `json:"_id"`
			Text string `json:"text"`
		}
		if err := json.Unmarshal(line, &q); err != nil {
			return err
		}
		if q.ID != "" {
			queries[q.ID] = q.Text
		}
		return nil
	}); err != nil {
		return nil, nil, nil, fmt.Errorf("read queries: %w", err)
	}

	path := filepath.Join(dir, "qrels", split+".tsv")
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("read qrels: %w", err)
	}
	qrels := map[string]map[string]int{}
	for i, line := range strings.Split(strings.TrimSpace(string(raw)), "\n") {
		if i == 0 {
			continue // header
		}
		f := strings.Split(strings.TrimSpace(line), "\t")
		if len(f) < 3 {
			continue
		}
		score, err := strconv.Atoi(strings.TrimSpace(f[2]))
		if err != nil || score <= 0 {
			continue
		}
		if qrels[f[0]] == nil {
			qrels[f[0]] = map[string]int{}
		}
		qrels[f[0]][f[1]] = score
	}
	return docs, queries, qrels, nil
}

// eachJSONLine streams a .jsonl file. The buffer is raised because a BEIR abstract
// can exceed bufio's default line limit, which would otherwise truncate a document
// silently and quietly change what was measured.
func eachJSONLine(path string, fn func([]byte) error) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 0, 1<<20), 8<<20)
	for sc.Scan() {
		line := sc.Bytes()
		if len(strings.TrimSpace(string(line))) == 0 {
			continue
		}
		if err := fn(line); err != nil {
			return err
		}
	}
	return sc.Err()
}

// ingestBeir writes the corpus as one chunk per document, embedded server-side.
func ingestBeir(ctx context.Context, store *agentstore.Store, dbPath, ent string,
	scope agentstore.ScopeSet, docs []beirDoc, batch, workers int,
) error {
	var batches [][]agentstore.VectorUpsert
	var cur []agentstore.VectorUpsert
	for _, d := range docs {
		cur = append(cur, agentstore.VectorUpsert{
			ChunkID:      d.ID,
			RawContent:   d.content(),
			Generate:     true, // managed embedding via ML.PREDICT
			ModelVersion: agentstore.EmbeddingModelName,
		})
		if len(cur) >= batch {
			batches = append(batches, cur)
			cur = nil
		}
	}
	if len(cur) > 0 {
		batches = append(batches, cur)
	}
	if workers < 1 {
		workers = 1
	}
	g, gctx := errgroup.WithContext(ctx)
	g.SetLimit(workers)
	for _, b := range batches {
		b := b
		g.Go(func() error {
			if _, err := store.CommitMemory(gctx, dbPath, ent, scope, &agentstore.MemoryCommit{Vectors: b}); err != nil {
				return fmt.Errorf("CommitMemory: %w", err)
			}
			return nil
		})
	}
	return g.Wait()
}

// beirScore accumulates one mode's results.
type beirScore struct {
	mode    string
	queries int
	// recallSum is the sum of per-query recall@k; hits counts queries with at least
	// one relevant document retrieved.
	recallSum float64
	hits      int
	ndcgSum   float64
	mrrSum    float64
	// Channel attribution over RELEVANT documents that were retrieved.
	vectorOnly  int
	lexicalOnly int
	both        int
}

// runBeirQueries runs every query in one mode and scores it.
func runBeirQueries(ctx context.Context, store *agentstore.Store, dbPath, ent string,
	scope agentstore.ScopeSet, qids []string, queries map[string]string,
	qrels map[string]map[string]int, topK int, mode agentstore.RetrievalMode, rerank bool, label string,
) (*beirScore, error) {
	sb := &beirScore{mode: label}
	for _, qid := range qids {
		text := strings.TrimSpace(queries[qid])
		if text == "" {
			continue
		}
		res, err := store.QueryMemory(ctx, dbPath, ent, scope, &agentstore.MemoryQuery{
			Semantic: &agentstore.SemanticQuery{
				QueryText: text, Limit: int32(topK), Mode: mode, Rerank: rerank,
			},
		})
		if err != nil {
			return nil, fmt.Errorf("query %s: %w", qid, err)
		}
		rel := qrels[qid]
		sb.queries++

		var found int
		var dcg float64
		firstRank := 0
		for i, m := range res.Semantic {
			score, isRel := rel[m.ChunkID]
			if !isRel {
				continue
			}
			found++
			if firstRank == 0 {
				firstRank = i + 1
			}
			// Standard graded DCG with log2 discount over the retrieved ranking.
			dcg += (math.Pow(2, float64(score)) - 1) / math.Log2(float64(i+2))
			switch c := m.Channels; {
			case c.Has(agentstore.ChannelVector) && c.Has(agentstore.ChannelLexical):
				sb.both++
			case c.Has(agentstore.ChannelLexical):
				sb.lexicalOnly++
			default:
				sb.vectorOnly++
			}
		}
		if len(rel) > 0 {
			sb.recallSum += float64(found) / float64(len(rel))
		}
		if found > 0 {
			sb.hits++
			sb.mrrSum += 1 / float64(firstRank)
		}
		// IDEAL DCG over the graded judgements, capped at k: the best achievable
		// ordering puts the highest-graded documents first. Without this cap a query
		// with more relevant documents than k could never reach nDCG 1 and would drag
		// the mean down for a reason that is not the retriever's doing.
		grades := make([]int, 0, len(rel))
		for _, g := range rel {
			grades = append(grades, g)
		}
		sort.Sort(sort.Reverse(sort.IntSlice(grades)))
		var idcg float64
		for i, g := range grades {
			if i >= topK {
				break
			}
			idcg += (math.Pow(2, float64(g)) - 1) / math.Log2(float64(i+2))
		}
		if idcg > 0 {
			sb.ndcgSum += dcg / idcg
		}
	}
	return sb, nil
}

func (s *beirScore) recall() float64 { return safeDiv(s.recallSum, float64(s.queries)) }
func (s *beirScore) ndcg() float64   { return safeDiv(s.ndcgSum, float64(s.queries)) }
func (s *beirScore) mrr() float64    { return safeDiv(s.mrrSum, float64(s.queries)) }
func (s *beirScore) hitRate() float64 {
	return safeDiv(float64(s.hits), float64(s.queries))
}

func safeDiv(a, b float64) float64 {
	if b == 0 {
		return 0
	}
	return a / b
}

// printBeirComparison renders both modes side by side.
// beirArmOrder is every arm this harness can run, in report order. The reporter
// iterates THIS rather than the results map, so an arm that failed still prints as
// "did not run" instead of vanishing, and a run that reports nothing for an arm is
// distinguishable from one that never attempted it.
//
// It is also the list an arm has to be added to. A reranked arm was once added to
// the query loop and not to this list, so it ran, spent 300 ranking calls, and had
// its result silently dropped by the reporter.
var beirArmOrder = []string{"vector", "vector+rerank", "hybrid", "hybrid+rerank"}

func printBeirComparison(results map[string]*beirScore, topK int) {
	fmt.Printf("\n=== BEIR retrieval comparison (top-%d) ===\n", topK)
	fmt.Printf("%-14s %7s %9s %9s %9s %9s\n", "mode", "n", fmt.Sprintf("recall@%d", topK), "nDCG@10", "MRR@10", "hit-rate")
	for _, name := range beirArmOrder {
		s := results[name]
		if s == nil {
			fmt.Printf("%-14s %7s %9s %9s %9s %9s\n", name, "-", "-", "-", "-", "(did not run)")
			continue
		}
		fmt.Printf("%-14s %7d %9.4f %9.4f %9.4f %9.4f\n",
			name, s.queries, s.recall(), s.ndcg(), s.mrr(), s.hitRate())
	}
	// The comparison a default decision rests on: reranking against the plain
	// ranking, in the mode nearly every caller is in.
	if v, r := results["vector"], results["vector+rerank"]; v != nil && r != nil {
		fmt.Printf("\nnDCG@10 delta (vector+rerank - vector): %+.4f\n", r.ndcg()-v.ndcg())
		fmt.Printf("recall@%d delta:                        %+.4f\n", topK, r.recall()-v.recall())
	}

	if h := results["hybrid"]; h != nil {
		tot := h.vectorOnly + h.lexicalOnly + h.both
		fmt.Printf("\n--- retrieved RELEVANT documents by channel (hybrid) ---\n")
		fmt.Printf("vector-only=%d  lexical-only=%d  both=%d  (lex-only %s)\n",
			h.vectorOnly, h.lexicalOnly, h.both, pct(h.lexicalOnly, tot))
		fmt.Println("lexical-only is relevant content ONLY the lexical channel reached.")
		fmt.Println("Near zero means any score change came from reordering, not new recall.")
		if v := results["vector"]; v != nil {
			d := h.ndcg() - v.ndcg()
			fmt.Printf("\nnDCG@10 delta (hybrid - vector): %+.4f\n", d)
		}
	}
}

// writeBeirJSON records the comparison for publication.
func writeBeirJSON(path, corpusDir, region, split string, topK, docs, queries int, results map[string]*beirScore) error {
	type modeOut struct {
		Mode                string  `json:"mode"`
		Queries             int     `json:"queries"`
		RecallAtK           float64 `json:"recall_at_k"`
		NDCGAt10            float64 `json:"ndcg_at_10"`
		MRRAt10             float64 `json:"mrr_at_10"`
		HitRate             float64 `json:"hit_rate"`
		VectorOnlyRelevant  int     `json:"vector_only_relevant"`
		LexicalOnlyRelevant int     `json:"lexical_only_relevant"`
		BothRelevant        int     `json:"both_relevant"`
	}
	out := struct {
		Corpus  string    `json:"corpus"`
		Split   string    `json:"split"`
		Region  string    `json:"region"`
		TopK    int       `json:"top_k"`
		Docs    int       `json:"corpus_docs"`
		Queries int       `json:"queries_judged"`
		Modes   []modeOut `json:"modes"`
	}{Corpus: corpusDir, Split: split, Region: region, TopK: topK, Docs: docs, Queries: queries}
	for _, name := range beirArmOrder {
		s := results[name]
		if s == nil {
			continue
		}
		out.Modes = append(out.Modes, modeOut{
			Mode: s.mode, Queries: s.queries,
			RecallAtK: s.recall(), NDCGAt10: s.ndcg(), MRRAt10: s.mrr(), HitRate: s.hitRate(),
			VectorOnlyRelevant: s.vectorOnly, LexicalOnlyRelevant: s.lexicalOnly, BothRelevant: s.both,
		})
	}
	b, err := json.MarshalIndent(out, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(path, b, 0o644)
}
