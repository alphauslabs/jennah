# LongMemEval — Jennah memory-platform results

Benchmarking Jennah's public memory APIs (`memory:commit` / `memory:query`) against
[LongMemEval](https://github.com/xiaowu0162/LongMemEval), run via the `jennah longmemeval`
subcommand. Date: **2026-07-23**.

## Setup

| | |
|---|---|
| Dataset | `longmemeval_s_cleaned.json` (500 questions; ~115k-token haystack each) |
| Sample | **15 questions per type = 90** (stratified; the dataset is grouped by type, so a plain top-N sample would hit one type only) |
| Region / DB | `ap-northeast-1` (Spanner data plane) |
| Ingest | one memory chunk per conversation turn, managed embedding (`gemini-embedding-001` via Spanner `ML.PREDICT`) |
| Retrieval | one `SemanticQuery{QueryText}` per question (exact COSINE KNN) |
| Answer gen + judge | `claude-opus-4-8` for both, adaptive thinking |

**Metrics.** Retrieval: `cover@k` = ALL of a question's gold answer-sessions had an evidence
turn in the top-k (strict, multi-hop); `srecall` = mean fraction of answer-sessions covered;
`any@k` = ≥1 evidence turn in top-k (lenient foil). Answer: LLM-judged accuracy vs the gold
answer (denominator includes abstention items).

> Caveats: N=15/type is a small sample; per-question LLM verdicts are non-deterministic
> run-to-run, so read aggregates as signal ±a few points. LongMemEval is a **semantic-recall**
> benchmark (evidence is semantically near the question) — see "Fusion verdict" below.

---

## Retrieval coverage

### Lenient metric (`any@k`) — the trap

First stratified run reported **100% `any@10` on every type** (MRR 0.961, 84/90 at rank #1).
This is a metric artifact: `any@k` fires if *one* evidence turn lands in top-k, and multi-hop
questions need several. It says nothing about full multi-hop coverage.

### Strict metric (`cover@k`) — top-10 vs top-30

| question_type | cover@10 | cover@30 |
|---|---|---|
| single-session-preference | 100.0% | 100.0% |
| single-session-assistant | 93.3% | 100.0% |
| single-session-user | 93.3% | 93.3% |
| knowledge-update | 86.7% | 100.0% |
| temporal-reasoning | 86.7% | 93.3% |
| **multi-session** | **60.0%** | **86.7%** |
| **OVERALL** | **86.7%** | **95.6%** |

(`srecall`: OVERALL 0.933 @10 → 0.977 @30. `any@k`: 97.8% @10 → 98.9% @30.)

> This table is from the retrieval-only runs made **before** the session-date prefix was
> added to chunk text (Bugs & fixes, item 1). That prefix changes each chunk's embedding, and
> it moved one `temporal-reasoning` question into the top-30. With the prefix, cover@30 is
> **87/90 = 96.7%** (`temporal-reasoning` 15/15, everything else as shown); that is the
> current configuration's number and every post-fix 90-question run reproduces it.

**Read:** the only real gap under the strict metric was **multi-session (60% @10)**, and it
largely closed by widening depth to top-30 (86.7%). The missing evidence sessions were just
ranked 11–30 — plain semantic KNN retrieves them with more depth.

---

## Answer accuracy (LLM-judged)

Three configurations, showing the effect of each fix:

| question_type | B1: top-10, **date bug** | B2: top-10, **date fixed** | B3 (final): top-30, **date fixed + prompt polish** |
|---|---|---|---|
| single-session-assistant | 100% | 100% | 100% |
| temporal-reasoning | **0%** | 93.3% | **100%** |
| knowledge-update | 73.3% | 93.3% | 85.7%¹ |
| single-session-user | 86.7% | 86.7% | 85.7%¹ |
| single-session-preference | 60% | 66.7% | **93.3%** |
| multi-session | 46.7% | 66.7% | **86.7%** |
| **OVERALL** | **61.1%** | **84.4%** | **92.0%** |

¹ B3 `n=14` for these two types — one question each dropped to a transient `529 overloaded`
from the Anthropic API (the harness logs and continues). The small dips vs B2 are within
run-to-run noise, not regressions. A retry-with-backoff was added afterward so future runs
land 90/90.

**Final headline (B3): 97.7% retrieval coverage@30, 92.0% answer accuracy** — pure semantic
retrieval + opus, no graph/fusion.

> **Correction (2026-09-06): the coverage figure is 96.7%, not 97.7%.** B3's 97.7% is 86/88,
> and the two questions the 529s dropped were one covered `knowledge-update` item and the one
> `single-session-user` item that has never been covered at any k. Removing an uncovered
> question from the denominator inflates the ratio. A full 90/90 run at the same
> configuration is 87/90 = **96.7%**, reproduced exactly on 2026-09-06 (see "Drift check"
> under the experiment section below). The 92.0% answer accuracy is unaffected in kind but
> was also computed over 88; the 90-question, 3-draw figure is 92.6% (ranked).

---

## Bugs & fixes found along the way

Every weakness surfaced was a **harness or prompt artifact**, not a Jennah capability gap:

1. **Dropped session dates → temporal 0%.** Chunks were ingested as `role: content` with no
   timestamp; LongMemEval temporal questions require per-session `haystack_dates` + the
   `question_date`. Fix: prefix each chunk `[<date>] role: content` and pass the question date
   as "Current date:" to the generator. Temporal went **0% → 100%** (and knowledge-update rose
   too — dates disambiguate which fact is "latest").
2. **Top-k too shallow → multi-session low.** Fixed by retrieving deeper (`--topk 30`);
   multi-session coverage 60% → 86.7%.
3. **Over-conservative generation prompt → preference misses.** The prompt told the model to
   decline when a fact wasn't in context, which backfired on "apply my known preferences to a
   new request" questions (it refused instead of using known preferences). Fix: distinguish
   factual recall (decline if absent) from advice/recommendation (apply known preferences).
   Preference accuracy 66.7% → 93.3%, with factual types holding steady (no hallucination).
4. **Transient `529` robustness.** Added exponential-backoff retry (429/5xx) on top of the SDK
   retries for sustained overload.

---

## Fusion verdict

The central question motivating this exercise was whether to implement cross-section **fusion**
(`link` / `fusion_direction`, currently `Unimplemented` — the `add-memory-linkage` work).

**Answer: LongMemEval does not justify building fusion.** The one gap that looked structural
(multi-session) closed with retrieval *depth*, not linkage. The supersession angle (stale
preferences → a bi-temporal-graph opportunity) turned out to be a prompt artifact, not a memory
limitation. LongMemEval is a semantic-recall benchmark — its evidence is semantically near the
question, which plain KNN handles well. Fusion (graph multi-hop) earns its keep on **non-semantic
linkage** ("what did the person I met at the conference recommend?"), which this benchmark does
not test. Justifying fusion would need a linkage-oriented eval.

---

## Formation ingest (`--form`)

Everything above ingests **one chunk per conversation turn**: the harness decides the
chunking. `--form` instead sends each session through `memory:form` and lets the
platform decide what is worth storing, then scores the result **identically**. What is
being compared is the interesting thing: on the same corpus, the same questions and the
same scoring, does memory the platform *chose* retrieve as well as memory the caller
authored, and at what index size?

Sample in this section is **1 question per type = 6** (formation costs 2 model calls per
*session*, and a haystack is tens of sessions per question). Formation model
`gemini-3.7-flash`; answer generation and judging unchanged. **The accuracy figures here
were superseded on 2026-09-07** by a 90-question, 3-draw paired run: see "The
90-question formation comparison" below, which is the number to quote. The compression
figure replicated; the accuracy figure did not survive the larger sample.

| Ingest | Date | Chunks | cover@10 | Answer accuracy |
|---|---|---|---|---|
| per-turn | 2026-08-31 | 2,989 | 100% | 83.3% (5/6) |
| formation | 2026-08-26 | 498 | 100% | 50.0% (3/6) |
| formation + structure preservation | 2026-08-31 | **487** | 100% | **66.7% (4/6)** |

**Formation compresses ~6.1x at equal retrieval coverage.** That is the headline, and it
matters because semantic search is exact COSINE KNN over a contiguous key range, so scan
cost is linear in chunk count: a 6x smaller index is a permanently ~6x cheaper query.
Formation also builds a graph the per-turn baseline has none of, so the comparison
understates it slightly.

**Compression is not free, and the cost shows up in answers.** Formation loses questions
per-turn ingest gets right, with *full retrieval coverage on both*, meaning the evidence
chunk was retrieved and the answer still was not derivable from it. That is lossy
extraction, and it is the honest cost of storing 6x less.

### Structured content (2026-08-31)

One of those losses was diagnosed and fixed. Extraction converts content into prose
facts, and when it met a 7-agent x 7-day shift rotation it kept the table's **schema**
and dropped its **cells**: the stored fact said the team "operates across 4 shifts and
consists of 7 agents", and the question "what was Admon's Sunday rotation" became
unanswerable. Worse, formation reported success, so the caller had every reason to
believe the schedule was in memory.

Formation now scans each turn for a markdown table or fenced block *before* the model
call, lets extraction preserve a recognised one as a single fact keeping the rows
intact, verifies the claim against the stored text, and reports any structure no
candidate preserved (`summarizedStructures`). See
[Forming memory](https://getjennah.alphaus.cloud/docs/forming/#tables-code-and-other-structured-content).

Result: `single-session-assistant` went WRONG to CORRECT, with the preserved table
ranking **first** in the retrieved context. Every other verdict was unchanged, and the
index got 2% *smaller* (487 vs 498) because a preserved table is one chunk replacing the
two or three that previously described it.

Detection is deliberately narrow, and its rate was measured over the **whole 500-question
dataset** before anything depended on it:

| | turns | firing | sessions | firing |
|---|---|---|---|---|
| full dataset | 246,738 | 2,725 (**1.10%**) | 23,867 | 1,146 (**4.80%**) |

98.9% of firing turns are **assistant** turns, which confirms with data what the failure
suggested: `single-session-assistant` fails not because assistant content is handled
differently but because assistants are the participants who emit structured output.

### The structural subset (2026-09-01)

Stratified sampling cannot study a rare property. Only **19 of 500 questions (3.8%)**
carry a structure in the sessions their answer comes from, scattered through the
dataset, so `--per-type 15` (90 questions) reaches exactly **one** of them, the same one
`--per-type 1` already had. Widening the sweep 15x would have cost hours and added no
evidence about preservation at all. `--detect-only` lists the 19; `--questions` runs them.

All three configurations on those same 19 questions:

| config | chunks | k | cover@k | srecall | accuracy |
|---|---|---|---|---|---|
| per-turn | 9,189 | 10 | 84.2% | 0.930 | 84.2% (16/19) |
| per-turn | 9,189 | 30 | 94.7% | 0.974 | 84.2% (16/19) |
| **formation** | **1,592** | **10** | **94.7%** | **0.982** | 84.2% (16/19) |

**Formation at top-10 matches per-turn at top-30**: same coverage, slightly better
srecall, with 5.8x fewer chunks and a third of the retrieval depth. Compression is not
costing multi-hop coverage on this subset, it is buying it, because dense facts stop one
session's chunks from crowding each other out of the top-k. On a subset that is 42%
`multi-session` (against 27% of the dataset), that is where it pays.

**Accuracy is not retrieval-limited here.** Going k=10 to k=30 moves coverage ten points
and accuracy zero, and `any@k` is 100% in every configuration. The three questions that
fail were never missing their evidence. Whatever caps this subset at 84.2% is generation,
judging, or genuine question difficulty, not Spanner KNN.

On the four questions whose retrieved context actually contained a **preserved** table,
formation scored 4/4 and per-turn scored 4/4. That is parity rather than a gain, and
parity is the correct target: per-turn stores the raw table verbatim so it never had a
gap to close, while formation did (`7161e7e2` was WRONG under pre-fix formation and has
always been right under per-turn). Preservation's job is to remove formation's
disadvantage on structured content, not to beat verbatim storage, and on this subset it
has. What is NOT measured here is the pre-fix counterfactual on the other three.

**The pre-fix counterfactual (2026-09-01).** The comparison above cannot say what
preservation bought, because per-turn never had the gap it closes. So formation was
re-run on the four table questions with the detector disabled and the structure
paragraph stripped from the extraction prompt, which is the rollback path the design
names, verified by the detector reporting 0 firings on input where the shipped binary
finds 33:

| | 3d86fd0a | 7024f17c | 01493427 | 7161e7e2 | total |
|---|---|---|---|---|---|
| pre-fix formation | CORRECT | CORRECT | CORRECT | **WRONG** | 3/4 |
| post-fix formation | CORRECT | CORRECT | CORRECT | **CORRECT** | 4/4 |

**The fix is worth exactly one question, and it is the diagnosed one.** Two things
follow. First, `7161e7e2`'s failure is REPRODUCIBLE rather than variance: it failed
again six days after diagnosis, with the same two stored facts ("operates across four
daily shifts", "consists of 7 members"), zero table rows in the retrieved context, and
the model naming its own gap ("it doesn't include the specific shift rotation
assignments for Admon"). On a corpus where most questions flip between runs, this one
does not. Second, **"answer-bearing structure" over-counts the addressable set by about
4x**: three of the four questions were answered correctly without their table, because
the structure was incidental and a prose summary sufficed. Preservation matters when an
answer needs a specific CELL, not merely when a table sits in the evidence, so the 19
questions the scan identifies are an upper bound and the real addressable set is nearer
5 of 500.

Two individual movements worth keeping, both against intuition:

- `7024f17c` is CORRECT at top-10 and **WRONG at top-30**. Twenty extra chunks of
  distraction displaced the answer, which is a useful counterweight to "more depth is
  better".
- `eac54add` is WRONG in both per-turn configurations and **CORRECT under formation**.

All three arms land on 16/19 through different questions, which is the noise signature
below rather than a real difference between them.

### The 90-question formation comparison (2026-09-07)

Every formation number above rests on 6 questions, one per type, and the plan called the
resulting accuracy gap "one question wide on a sample whose noise floor is one question
wide", i.e. unmeasured. This is the measurement: **the same 90 questions, both arms, 3
judge draws each, paired off a single ingest per arm.** Formation ingested 4,334 sessions
in 10h02m; scoring both arms is minutes. Formation forces `ranked` context, so the
per-turn file paired against is the ranked 3-draw one, not rounds.

| | per-turn | formation |
|---|---|---|
| chunks | 44,842 | **7,374** |
| draws correct | 250/270 | 178/270 |
| answer accuracy | **92.6%** | **65.9%** |

**Compression replicates; parity does not.** 6.08x fewer chunks, against 6.1x measured at
n=6, so that headline holds at fifteen times the sample. The accuracy gap, previously
indistinguishable from noise, is **26.7 points** and is not close to the noise floor: one
question is 3 draws and the gap is 72.

Per type, with the per-turn arm's own figures beside it:

| type | per-turn | formation | delta | fm cover@30 | fm n | fm skip |
|---|---|---|---|---|---|---|
| single-session-assistant | 100.0% | **17.8%** | -82.2 | 100.0% | 5 | **10** |
| temporal-reasoning | 95.6% | 71.1% | -24.4 | 100.0% | 15 | 0 |
| single-session-preference | 97.8% | 75.6% | -22.2 | 100.0% | 15 | 0 |
| knowledge-update | 93.3% | 75.6% | -17.8 | 86.7% | 15 | 0 |
| multi-session | 86.7% | 68.9% | -17.8 | 100.0% | 15 | 0 |
| single-session-user | 82.2% | **86.7%** | **+4.4** | 100.0% | 15 | 0 |

**Read `n` and `skip` before reading formation's `cover@30`.** A question whose gold
evidence map comes back empty is counted `skipped` and kept out of the retrieval
denominators by design, so `single-session-assistant`'s 100% sits on 5 questions while
per-turn's sits on 15. Answer accuracy is unaffected: judging is tracked independently
and every judged item counts, so both arms are scored over the same 90 questions
throughout the table above.

**Retrieval is not what is failing.** Formation matched or beat per-turn on `cover@30` in
five of six types, including `multi-session` at 100% against 86.7%, reproducing the
structural-subset finding that dense facts stop one session's chunks from crowding each
other out of the top-k. Of the 34 questions where formation lost draws, **24 were fully
covered**: the evidence was retrieved and the answer still was not derivable.

**What a fully-covered loss actually looks like.** `07741c44` asks "Where do I initially
keep my old sneakers?" (gold: *under my bed*). Formation scored 0/3; per-turn 3/3;
`cover@30` was 100% with both answer sessions covered. The top-ranked retrieved facts
were:

```
1. The user planned to take their old sneakers to a cobbler for polishing and
   conditioning on the weekend of August 12-13, 2023.
2. The user planned to donate their old dress shoes to a local charity thrift
   store on August 12, 2023.
```

Extraction kept the plan and dropped the location. The generator answered "I don't have
that information", which is the correct behaviour given what it was handed. Nothing about
supersession, validity or linkage is involved: the fact is simply not in memory.

**So `cover@k` is not the same measurement for the two arms, in either direction.** For
per-turn, a covered session means the evidence *turn* was retrieved. For formation, it
means *a chunk derived from that session* was retrieved, and that chunk is a lossy
summary which may not carry the evidence at all (`07741c44`: 100% covered, 0/3). It also
runs the other way: `830ce83f` ("Where did Rachel move to?", gold *the suburbs*) scored
**1/2 covered and 3/3 correct** under formation, because the Chicago chunk from the
earlier session had been *correctly retired* (`InvalidAt` = the later session's date) by
the date-aware reconcile and the query rightly did not return it. Correct supersession
reads as a coverage miss. Do not compare formation `cover@k` against per-turn's; use it
only to compare formation configurations with each other, and read `n`/`skip` beside it.

**What the losses actually are (2026-09-07, nine classified by `--judge-debug` plus the
stored chunks).** The first worked example above was extraction loss, and on its own it
pointed at step 4 alone. Classifying the rest of the total losses in the two types the
graph section targets changes that:

| shape | questions | what the stored chunks show |
|---|---|---|
| **extraction loss** (fact or its date never formed) | `07741c44` sneakers, `gpt4_e072b769` Ibotta start date, `gpt4_fa19884c` bluegrass discovery, `9ea5eabc` Hawaii dated only "prior to May 2023" while Paris kept "April 2023" | the detail the question needs is absent; the surrounding fact is present |
| **supersession / history** (the facts exist, the relationship between them is not surfaced) | `031748ae` engineers led, `830ce83f` Rachel *under 3.8 flash*, `gpt4_7f6b06db` trip order | `031748ae`: "team of 4" formed, then **correctly retired** (`InvalidAt 2023-08-05`) when "five" arrived; the question asks for both values and the query hides retired chunks. `830ce83f`/3.8: both values live, neither retired, generator hedges. `gpt4_7f6b06db`: the same Yosemite trip formed twice from two sessions and never reconciled, plus a *planned* Dubai trip read as taken |
| **generator** | `9a707b81` baking class | fact present and correctly dated; the model miscounted days. Per-turn also scored 2/3 |

So the gap is **roughly half extraction loss and a third supersession-shaped**, not one
thing. Step 4 (source reference on the formed chunk, expand at read time) addresses the
first row and is half-built already: the raw turns are durably stored in the formation's
execution-log step (`turnsLogStep`, same transaction), and only the pointer back is
missing. Step 3 addresses the second row, and `031748ae` sharpens what it has to do: a
`knowledge-update` question needs the **retired** value as well as the current one, so
the read path (or at minimum the harness's `--form` arm) must render superseded facts
with their validity window ("led 4 engineers, 2023-05-10 to 2023-08-05; leads five since
2023-10-24") rather than hide them. Retirement is doing its job; the generator is never
told what was retired.

**`single-session-assistant` is the one to fix first**, and it is a different failure from
the rest. Ten of its fifteen questions have **no gold evidence at all**: formation judged
the answer-bearing session unmemorable and wrote nothing, so no chunk carries its id.
Three more failed with full coverage. This is the same population the structured-content
fix already touched (98.9% of structure-bearing turns are assistant turns), and the
mechanism is consistent with it: formation extracts facts *about the user*, and these
questions turn on what the *assistant* said. The 2026-08-31 preservation fix addressed
structured assistant content; unstructured assistant content is still being dropped.

**One type got better.** `single-session-user` is +4.4 points, the only arm-level win, and
`multi-session` retrieval improved even as its accuracy fell. Formation is not uniformly
worse; it is worse wherever the answer needs a detail extraction discarded.

Raw data: `benchmarks/data/kept-form-per-type15-top30-ingest-<type>.json` (ingest
handles, one per type) and `kept-form-per-type15-top30-judged3x-<type>.json` (scores),
paired against `kept-per-type15-top30-ranked-3x.json`.

### Is the extraction loss a model problem? (2026-09-07)

Before building step 4, the cheapest alternative explanation had to be ruled out: that
the formation gap is "Flash is a weak extractor" rather than "extraction is lossy by
construction". The project reaches no Gemini 3.x pro tier (3.1/3.5/3.7-pro all 404 at
`global`; the usable models are `gemini-3.7-flash` and `gemini-3.8-flash`), so the test
is the newer flash generation: **`knowledge-update` re-formed with 3.8 flash**, same
prompts, same 15 questions, same scoring, against the 3.7 arm above and per-turn.

| arm | chunks | cover@30 | correct | accuracy |
|---|---|---|---|---|
| per-turn | 7,367 | 100.0% | 42/45 | **93.3%** |
| formation, 3.7 flash | 1,268 | 86.7% | 34/45 | 75.6% |
| formation, 3.8 flash | 1,355 | 93.3% | 31/45 | **68.9%** |

**A newer model does not close the gap; it widens it by one question.** Fourteen of the
fifteen questions scored identically under the two models, including the same three at
0/3 (`031748ae`, `07741c44`, `9ea5eabc`) and the same coin-flip at 1/3 (`6a1eabeb`). The
sneakers question was re-checked directly against the 3.8 agents: the formed fact is
near-identical ("planned to drop off old sneakers at a cobbler...") and "under my bed" is
gone again. Two flash generations make the same extraction choice on the same session,
which is what "prompt and architecture, not model" looks like.

The one question that moved is `830ce83f` (Rachel's move): 3/3 under 3.7, **0/3 under
3.8**. 3.7's reconcile judged "moved back to the suburbs" a revision of "moved to a
Chicago apartment" and retired the older chunk (`InvalidAt` set); 3.8's did not, both
chunks stayed live, and the generator hedged between them. Across the type 3.8 emitted
more candidates (1,998 vs 1,889) and fewer supersessions (15 vs 21): it extracts more and
reconciles less, which is the wrong direction for `knowledge-update`.

Two operational facts came out of the run. 3.8 flash thinks by default and its calls run
to 20-35s, and one exceeded `cognition.DefaultModelTimeout` (60s), which dropped a whole
question from the first attempt; the harness now has `--form-timeout`, and the run was
done at 300s. **Production constructs the model with the same 60s default, so 3.8 flash
is not deployable as the formation model without raising that bound.** It also formed at
about half 3.7's rate (2h11m for 712 sessions against 1h41m).

Verdict: the extraction loss is not bought back by a better model of the same family.
Steps 3, 4 and 5 stand. If the model lever is revisited, the untried variant is 3.7 flash
with a thinking budget on the reconcile call specifically, since reconciliation is where
the two models diverged.

Raw data: `kept-form38-per-type15-top30-ingest-knowledge-update-s<1..5>.json` (five
3-question slices; the run was sliced because the machine's low-memory watchdog killed one
attempt and a kept formation run has no per-question checkpoint) and the matching
`...-judged3x-...-s<N>.json`.

### Fixing the assistant-output loss (2026-09-08)

2b's largest single loss was `single-session-assistant` at 17.8% against per-turn's
100%, with **10 of 15 questions forming no gold evidence at all**. The cause was in
the extraction prompt, not the pipeline: the renderer already labels every turn with
its speaker, but the prompt defined facts as attributes of "the people and things
being discussed" and excluded "restatements of what the agent just said". Extracting
a fact FROM an assistant turn is such a restatement, so the instruction forbade the
behaviour the benchmark was asking for. `fix-formation-assistant-output-loss` adds a
paragraph making agent-supplied substance memorable and attributed, and reframes the
exclusion around turns that add nothing rather than around who spoke. No schema
change, no code path change.

Both types re-formed with the same model (`gemini-3.7-flash`), same 15 questions,
top-30, 3 draws:

| type | arm | chunks | n | skip | correct | accuracy |
|---|---|---|---|---|---|---|
| single-session-assistant | per-turn | 7,489 | 15 | 0 | 45/45 | 100% |
| | formation, before | 1,167 | 5 | **10** | 8/45 | 17.8% |
| | **formation, after** | 1,865 | 12 | **3** | 21/45 | **46.7%** |
| single-session-user (control) | per-turn | 7,652 | 15 | 0 | 37/45 | 82.2% |
| | formation, before | 1,179 | 15 | 0 | 39/45 | 86.7% |
| | **formation, after** | 1,865 | 15 | 0 | 41/45 | **91.1%** |

**The defect is largely fixed and nothing regressed.** On the target, skips fell 10 to
3, five questions improved and none got worse, and +13 draws is far outside the
one-question (3-draw) noise floor. Formation now writes memory for the answer-bearing
session in 12 of 15 cases instead of 5. The control moved +2 draws, which is inside
the noise, so widening what counts as memorable did not dilute retrieval on the type
where it had least to add.

Attribution works. `c4f10528` asks which restaurant the agent recommended (gold: Miss
Bee Providore), and the workspace now holds two distinct chunks:

```
The assistant recommended several dining options near Cihampelas Walk in Bandung,
  including Miss Bee Providore, Bakery & Co, Raa Cha Suki & BBQ, Sumoboo, ...
The user plans to visit Miss Bee Providore and order the signature Nasi Goreng
  and chocolate brownie.
```

**The cost is index size, and it is not boilerplate.** Both types grew about 59%
(target +698 chunks, control +686), so formation's compression against per-turn falls
from roughly 6.1x to about 4x. That growth was checked rather than assumed: across the
control type's 15 agents, of 463 agent-attributed chunks, **337 are recommendation-
shaped, 96 are answer-shaped, and 0 match acknowledgement, greeting, apology or
offer-of-help patterns**. Sampled content is real substance the user could ask about
later (writing reference books, note-taking apps, Bali surf schools, vermouths for a
Negroni, paint colours to match a rug, a presentation outline, a Brexit exchange-rate
figure). The prompt is storing what it was asked to store.

That is why the growth was accepted rather than tightened away. LongMemEval's control
type never asks about the agent's contributions, so on this benchmark that content can
only show its cost and never its value; narrowing the prompt to protect the compression
number would have traded away the fix on a type still 24 draws behind per-turn. The
honest statement of the trade is that remembering both sides of a conversation costs
index in proportion to how much the agent contributed. **Callers who need the 6x index
saving and never ask what the agent said are the ones paying for a capability they do
not use**, and that, not this benchmark, is the argument for making the breadth
configurable later.

**Still open on this type**: 3 questions form no evidence and 24 draws separate
formation from per-turn, so this is a large improvement rather than parity. Two of the
three remaining skips (`1903aded`, `89527b6b`) were skips before the change too.

Raw data: `kept-form-v2-per-type15-top30-ingest-<type>.json` and the matching
`...-judged3x-<type>.json` for `single-session-assistant` and `single-session-user`.

### Showing the generator what was retired (2026-09-09)

Step 3 of the improvement plan, built as `add-superseded-memory-context`. Formation
retires a fact when a later one contradicts it, and the ordinary query hides retired
chunks by design, so a question asking for the EARLIER value was unanswerable from a
workspace that held the answer. The platform gained an opt-in superseded retrieval arm
(same query, same ranking, over chunks whose valid-time window is CLOSED and whose
assertion is still open), and the harness gained `--context history`: the ranked list,
then a labelled block of retired chunks each carrying the period it held.

Paired against the same 90 kept formation agents, same top-30, same 3 draws, so the
only difference is what the generator was handed. **No re-ingest**: this is a read-side
change scored off the existing memory, which is what `--keep` was for.

| type | ranked | history | delta | draws | block shown / gold-ev |
|---|---|---|---|---|---|
| `knowledge-update` | 75.6% | **88.9%** | **+13.3** | 34 → 40 | 18 / 11 |
| `temporal-reasoning` | 71.1% | 68.9% | -2.2 | 32 → 31 | 3 / 0 |
| `multi-session` | 68.9% | 66.7% | -2.2 | 31 → 30 | 2 / 0 |
| `single-session-user` | 86.7% | 86.7% | 0.0 | 39 → 39 | 4 / 1 |
| `single-session-assistant` | 17.8% | 20.0% | +2.2 | 8 → 9 | 3 / 0 |
| `single-session-preference` | 75.6% | 77.8% | +2.2 | 34 → 35 | 4 / 0 |
| **OVERALL** | **65.9%** | **68.1%** | **+2.2** | **178 → 184** of 270 | 34 / 12 |

**The overall number is not the result; the composition is.** Every draw of the +6 is
`knowledge-update`, and the other five types net to exactly zero. Read the headline
against the noise instead: 64 of the 90 questions rendered NO block at all, so their
context was byte-identical to the ranked run, and those 64 still moved **+4 net draws
on their own** (6 up, 3 down). That is a direct measurement of generate-and-judge
variance on this sample, and it is nearly as large as the whole gain. **A +2.2 overall
is not distinguishable from noise. The `knowledge-update` result is.**

**Where the mechanism shows, it shows cleanly.** Bucketing all 90 questions by what the
block actually contained:

| bucket | n | net draws | up / down |
|---|---|---|---|
| no block (context identical to ranked) | 64 | +4 | 6 / 3 |
| block carrying gold evidence | 11 | **+5** | **2 / 0** |
| block carrying no gold evidence | 15 | **-3** | **0 / 3** |

A block that contains the evidence never hurt a question and lifted two; a block that
does not contain it never helped one and cost three. That is the finding to carry
forward, and it is sharper than the type-level table.

**`031748ae` is the diagnosed case and it closed.** 0/3 → 3/3. The block rendered the
retired value with its window, and the generator used both halves:

```
Superseded (each of these was later replaced; it describes what was true during the stated period only):
- [held 2023-05-11 02:02 to 2023-08-05 21:11] The user is a Senior Software Engineer leading a team of 4 engineers.

Q:      How many engineers do I lead when I just started ... How many engineers do I lead now?
ANSWER: When you started the role, you led 4 engineers. Now you lead 5 engineers.  (CORRECT)
```

`6a1eabeb` also went 1/3 → 3/3 with a gold-evidence block. The third `knowledge-update`
mover, `9ea5eabc` (0/3 → 1/3), had NO block, so its context was identical to the ranked
run and its movement is variance, not this change.

**The context cost is negligible and that is itself informative.** 34 retired chunks
across 90 questions, 0.38 per question, against rounds' 4.15x context blow-up for
nothing. Eighteen of the 34 are `knowledge-update`, and 11 of the 12 gold-evidence ones
are. Outside the type whose semantics ARE supersession, the block is nearly always
absent, and when present it is nearly always the wrong chunk.

**Reading.** The mode earns its place on `knowledge-update` and is inert-to-slightly-negative
everywhere else, so it stays an opt-in flag and does NOT become the default, on the same
rule that kept rounds off the default. The store-side arm is deliberately not exposed on
the memory query RPC: a caller cannot set it, no proto or SDK changed, and whether it
becomes a caller-facing option is a decision this measurement now informs rather than
one it presumes. The obvious next question is whether the block should be suppressed
when the retired chunk is not plausibly responsive, since 15 questions paid for a block
that could not help them and three of them lost a draw to it.

**What this does NOT address.** The other two supersession-shaped losses are
reconcile-side and no rendering reaches them: `830ce83f` under 3.8 flash had both values
live and neither retired (it is 3/3 here under 3.7 anyway), and `gpt4_7f6b06db` formed
the same trip twice and never reconciled (0/3 → 1/3, no block, variance). Nor the four
extraction-loss questions, which are step 4's.

Raw data: `kept-form-per-type15-top30-history3x-<type>.json`, six files, paired against
`kept-form-per-type15-top30-judged3x-<type>.json`.

### Expanding a formed fact to the turns it came from (2026-09-13)

Step 4 of the improvement plan, built as `add-formation-source-reference`. Formation
compresses ~6x into prose facts, and four of the nine classified losses were questions
where the evidence chunk WAS retrieved and the answer still was not in it, because
extraction had dropped the detail. Every formed fact now carries `jennah.source_step`
and `jennah.source_turns`; the step carries `jennah.turn_offsets`; `--context source`
follows the reference and shows the generator the turns the fact was drawn from.

This needed a **re-ingest**, so the v3 agents are also the first 90-question formation
run carrying the assistant-output prompt fix (`fix-formation-assistant-output-loss`,
2026-09-08). That makes two results here, not one: what the prompt fix was worth at 90
questions, and what expansion is worth on top of it.

| type | old (09-07) | v3 `ranked` | v3 `history` | v3 `source` |
|---|---|---|---|---|
| `knowledge-update` | 75.6% | 68.9% | **82.2%** | 80.0% |
| `temporal-reasoning` | 71.1% | 80.0% | 80.0% | **97.8%** |
| `multi-session` | 68.9% | 71.1% | 68.9% | **75.6%** |
| `single-session-user` | 86.7% | 91.1% | 93.3% | **93.3%** |
| `single-session-assistant` | 17.8% | 44.4% | 46.7% | **64.4%** |
| `single-session-preference` | 75.6% | **86.7%** | 84.4% | 73.3% |
| **OVERALL** | **65.9%** | **73.7%** | **75.9%** | **80.7%** |

Draw-weighted, 3 draws on 90 questions: 178 → 199 → 205 → **218 of 270**.

**Both steps paid, and they are separable.** The prompt fix is worth **+7.8 points**
(65.9% → 73.7%) at 90 questions, which is the first measurement of it beyond the two
types it was developed on. Expansion is worth a further **+7.0** (73.7% → 80.7%).
Formation has gone 65.9% → 80.7% against per-turn's 92.6%, closing a little over half
the 26.7-point gap that 2b opened.

**+19 draws is well outside the noise.** Seventeen questions moved: 12 up (+27 draws),
5 down (-8). For scale, the history measurement's 64 unchanged-context questions moved
+4 draws by themselves. This is not that.

**The platform delivered every reference.** Across all 90 questions: **0 chunks with an
unusable turn list, 0 dangling step references.** Every formed chunk in the expanded
prefix carried a reference that resolved and sliced. That is the counter that would
have exposed a write-side or read-side defect, and it is clean.

**Where it helps and where it hurts, which is the finding worth keeping.**

- `temporal-reasoning` **80.0% → 97.8%**, the largest move in the table. Spot-checking
  `gpt4_fa19884c` (0/3 → 3/3) shows why: the turns carry the relative phrasing
  extraction had resolved away, "playing my new Fender CD-60S for three weeks now",
  "a workshop I attended two weeks ago", against the session date. The generator can do
  the arithmetic; the formed fact had already committed to an answer.
- `single-session-assistant` **44.4% → 64.4%**. Same shape: the agent's specifics
  survive in the turn when the fact summarised them.
- `single-session-preference` **86.7% → 73.3%**, 3 of the 5 regressions, and it has the
  largest blocks in the run (14.6 turns and 10,035 chars per question against the
  corpus's 12.9 and 7,268). `caf03d32` went 3/3 → 0/3, and the debug output is
  unambiguous: attribution was CORRECT, and the expanded assistant turns were
  1,500-character recipe dumps that buried a one-line fact like "The user follows a
  gluten-free diet".

So expansion helps where the fact lost a DETAIL the question needs, and hurts where the
fact had cleanly RESOLVED something and the raw turn is long and noisy. Extraction's
compression is not uniformly a loss; on preference questions it is doing real work, and
handing back the source undoes it.

**`history` and `source` are not interchangeable, and each wins its own type.** On
`knowledge-update`, history (82.2%) beats source (80.0%), which is what the supersession
mechanism is for. A combined mode was deliberately not built until each was measured
alone; on this evidence it is worth building, and worth gating per type rather than
applied to everything.

**Cost.** Expansion is bounded to the top 10 of 30 retrieved chunks
(`source_expand_depth: 10`, recorded in every source file). That bound exists because a
pilot measured unbounded expansion at **6.1x** the ranked context, worse than the 4.15x
that got the round mode rejected; bounded, it is about **2.6x** (7,268 chars of block
against a ~4,600-char ranked context), and 13 turns per question. Index size grew to
**12,054 chunks from 7,374** (+63.5%), which is the prompt fix's extraction breadth
rather than the provenance metadata, since metadata rows are not chunks.

**Attribution quality spot check** (task 6.4, across three types): in every case examined
the rendered turns genuinely contained the fact's content. On `caf03d32` turn 0 carried
the beef-stew fact and turn 3 the yogurt instructions; on `gpt4_fa19884c` five turns each
matched their fact; the pilot's sneakers case matched too. **The regression is not
mis-attribution, it is verbosity**, which is the more tractable problem of the two.

**Caveat on the delivery counters**: they describe the expanded prefix (top 10), not the
whole retrieved set, because a chunk past the bound was never a candidate for expansion
and counting it would report a failure the run did not look for.

#### The clipped arm (2026-09-14)

The preference regression was volume, so the obvious test was to remove volume: clip
every expanded turn to its first **600 characters** (design D5, second amendment). The
number is from the corpus, not a guess. Over every haystack turn, user turns are p50
184 / p90 369 characters and assistant turns p50 1,704 / p90 2,862, so at 600, 97% of
user turns render whole and 89% of assistant turns are cut. Same 90 agents, same top-10
depth, same 3 draws; the only difference is the clip, recorded per file as
`source_clip_chars: 600`.

| type | `ranked` | `source` | `source` clipped | clipped vs unclipped |
|---|---|---|---|---|
| `knowledge-update` | 68.9% | 80.0% | 80.0% | 0 |
| `temporal-reasoning` | 80.0% | 97.8% | 95.6% | -1 draw |
| `multi-session` | 71.1% | 75.6% | 75.6% | 0 |
| `single-session-user` | 91.1% | 93.3% | 93.3% | 0 |
| `single-session-assistant` | 44.4% | **64.4%** | **44.4%** | **-9 draws** |
| `single-session-preference` | 86.7% | **73.3%** | **82.2%** | **+4 draws** |
| **OVERALL** | 73.7% | **80.7%** | 78.5% | -6 draws (218 → 212) |

**The clip did exactly what it was built to do, and exactly what the design said it
risked.** Preference recovered: `caf03d32`, the 3/3 → 0/3 loss whose expanded turns were
recipe dumps, went back to **3/3**, and `75832dbd` moved 0/3 → 1/3. The mechanism
diagnosis was right: it was volume. And the assistant type gave back **every draw**
expansion had won it, landing at 44.4%, which is `ranked` to the decimal: `18dcd5a5`
and `7e00a6cb` both 3/3 → 0/3, `fea54f57` 2/3 → 0/3, `ceb54acb` 3/3 → 2/3. The other
three movers (`6a1eabeb`, `9ea5eabc`, `gpt4_7f6b06db`) are the usual coin flips and net
to zero.

**What that says about where the answers live.** The head-clip rested on a guess that an
assistant turn names its subject early, so the fact-bearing part survives a cut. For this
corpus that is false: the specifics `single-session-assistant` questions ask for (the
items in a list, the quantities in a recipe, the figure in an answer) are distributed
through the long turn, not concentrated at its start. Preference questions, by contrast,
are answered from short user turns and are only hurt by the assistant text around them.
**The two types need opposite treatment of the same turn role, so no single length rule
can serve both.** Neither arm is the shape to ship: unclipped wins overall and loses
preference; clipped saves preference and forfeits assistant.

**Cost.** 165 of 1,167 rendered turns were clipped (14%), and those 14% carried 32% of
the block: 4,926 characters per question against 7,268 unclipped, about 2.1x the ranked
context against 2.6x. Delivery stayed clean: 0 missing turn lists, 0 unresolved.

**The label-free next step this points at.** The harness could gate by question type,
but a real caller has no type label. What a caller does have is the retrieved fact's
own attribution: the extraction prompt already requires a fact drawn from the agent's
turn to say so ("The assistant recommended ..."). So the rule the data supports is
*expand by what the fact claims*: a fact attributed to the agent expands its assistant
turn whole, because that is where its specifics are; a fact attributed to the user
expands its (short) user turn whole and does not pull in the long assistant turns
beside it. That needs no dataset label, no re-ingest, and is a re-score off these same
agents. It is the experiment to run before any of this reaches a caller-facing option.

**Step 2 of the follow-up list, settled here rather than in its own section.** The v3
`ranked` arm scored `knowledge-update` at 68.9% against the old arm's 75.6%, a -3 draw
drop under a "+7.8 for the prompt fix" claim. It is two questions, and neither is a
regression: `4d6b87c8` (3/3 → 1/3) re-scored **CORRECT** on the identical v3 context,
whose 21 facts include only one assistant-attributed fact and whose coverage is 2/2 as
before; its answer hedges ("25 ... would bring it to 27") and the judge flips on it.
`6a1eabeb` is the documented flipper (4/5 across five repeat formations). Supersessions
are identical between the ingests (21 and 21) and no evidence chunk left the top 30, so
index dilution and reconcile drift are both ruled out. **The +7.8 stands.**

Raw data: `kept-form-v3-per-type15-top30-source3x-clip600-<slice>.json`, paired against
the unclipped `...-source3x-<slice>.json` and `...-ranked3x-<slice>.json` on the same
agents.

Raw data: `kept-form-v3-per-type15-top30-ingest-<type>-s<1..5>.json` (thirty slice
handles, plus `knowledge-update-s2b`) and `kept-form-v3-per-type15-top30-<mode>3x-<slice>.json`
for `ranked`, `history` and `source`.

### Classifying formed entities against a declared vocabulary (2026-09-19)

`add-memory-ontology`. A tenant declares entity classes and relation types; extraction
picks each relationship entity's class by INDEX into a list rendered in the system
prompt, and the platform resolves the index to a class name before writing it. The
change's justification is **queryability** ("every Person this scope knows about" is
expressible for the first time), so the bar here was NO REGRESSION outside the noise
floor, not a gain.

Fresh 90-question formation ingest under a 7-class vocabulary (Person, Organization,
Place, Event, Product, Activity, Topic) declared at the enterprise level, same 90
question ids as the v3 arm, same `--topk 30 --context source`, 3 draws.

| type | v3 `source` (baseline) | + vocabulary | delta |
|---|---|---|---|
| `knowledge-update` | 80.0% | **93.3%** | +13.3 |
| `temporal-reasoning` | 97.8% | 93.3% | -4.5 |
| `multi-session` | 75.6% | 77.8% | +2.2 |
| `single-session-user` | 93.3% | 91.1% | -2.2 |
| `single-session-assistant` | **64.4%** | 46.7% | **-17.7** |
| `single-session-preference` | 73.3% | 77.8% | +4.5 |
| **OVERALL** | **80.7%** | **80.0%** | **-0.7** |

Draw-weighted: **216 of 270** against the baseline's 218 of 270.

**Overall: no regression.** A two-draw difference is smaller than one question (three
draws), so it is inside the noise floor by the measure this file established, and the
archive bar is met.

**Per type: two large moves that happen to cancel, and they should not be read as
results.** `knowledge-update` +13.3 and `single-session-assistant` -17.7 are each larger
than one question on a 15-question subsample. Before treating either as an effect of the
vocabulary, note what this comparison actually varies:

- **Formation is non-deterministic at ingest.** The noise-floor section below measured
  74-81 chunks and 106-120 candidates from the *same* input across five runs, and states
  that the formation arm's floor is "strictly wider" than the one-question per-turn floor
  it measured. This is a fresh ingest, so the vocabulary and ordinary re-ingest variance
  are confounded.
- **The per-type floor is unmeasured.** The one-question floor was measured over six
  questions of the aggregate, not per type at n=15.

So the honest reading is: the overall number is flat and trustworthy; the per-type
numbers are one draw each from distributions whose width nobody has measured at this
sample size. `single-session-assistant` landing at exactly 46.7%, the figure the
assistant-output prompt fix produced on 2026-09-08, is a coincidence worth noticing and
not evidence of anything on its own.

**The control was run, and it exonerates the vocabulary (2026-09-19).** The same 15
`single-session-assistant` questions were re-ingested WITHOUT a vocabulary on the same
binary, verified genuinely unclassified (0 of 989 written nodes carry a class), and
judged identically:

| arm | vocabulary | ingested | draws | |
|---|---|---|---|---|
| v3 baseline | no | 2026-09-13 | 29/45 | 64.4% |
| vocabulary run | **yes** | 2026-09-18 | 21/45 | 46.7% |
| **control** | no | 2026-09-19 | **18/45** | **40.0%** |

**The no-vocabulary control scored LOWER than the vocabulary run**, by 3 draws (one
question, inside the noise floor). So the vocabulary has no detectable effect on this
arm, and the -17.7 against the baseline is not attributable to it. The hypothesis is
dead: a vocabulary does not cost assistant-output recall on this sample.

**What it surfaced instead is a real, separate regression.** The control is **-11 draws
(-24.4 points) against the v3 baseline** with no vocabulary involved in either. Something
between 2026-09-13 and 2026-09-19 cost this arm roughly a quarter of its accuracy, and
this change is not it: the no-vocabulary extraction path is asserted byte-identical to
the pre-change constants (prompt and schema both), so a scope resolving no vocabulary
runs the code it ran before. The remaining candidates are ordinary re-ingest variance on
an arm whose per-type floor has never been measured, and drift in the hosted
`gemini-3.7-flash` behind the endpoint. **That is worth its own investigation, and it
means the v3 numbers should not be treated as a stable reference point until it is
understood.**

It also puts the overall comparison in context: the vocabulary arm's 80.0% was measured
against a binary/model combination that scores this type ~24 points below where the
baseline measured it, and still came out flat overall.

**Classification coverage.** 6,170 of 6,254 written nodes carry a class (98.7%), across
all seven declared classes. So the vocabulary reached the model and the model used it;
this is not a null run dressed as a pass.

**Deadlines.** Three of the 90 questions hit the region's own 120s per-call model bound
during ingest and were dropped whole (`knowledge-update` 6a1eabeb, `single-session-assistant`
7e00a6cb and e9327a54); all three completed on a retry. The baseline arm carries a
`knowledge-update-s2b` retry slice for the same reason, so this is the ingest's existing
tail-latency behavior rather than something the vocabulary introduced. The three
orphaned agents the timeouts left behind were destroyed.

Raw data: `kept-form-vocab-per-type15-top30-ingest-<type>.json` (six handles, plus
`retry-assistant` and `probe`) and `kept-form-vocab-per-type15-top30-source3x-<type>.json`.
The control is `kept-form-control-novocab-assistant-ingest.json` and
`kept-form-control-novocab-assistant-source3x.json`.

### Scoring with Gemini 3.8 Flash instead of opus (2026-09-20)

`add-stage-b-provider`. Stage B (answer generation, then LLM-judge grading) can now run
against Vertex as well as the Anthropic messages API, selected by `--provider`. **Every
other number in this file was generated and judged by opus, and a Vertex-scored figure is
a separate configuration rather than a new reading of an old one.** The two are never
compared as levels; what a second provider buys is a measurement that does not stop when
one vendor's quota does, and a way to check whether a finding depends on the judge.

The pairing here is `gemini-3.8-flash` in BOTH roles, on Vertex AI
`global`, generation at temperature 1.0 and grading at 0.0,
with the prompts byte-identical to the opus path (a test asserts it).

**Noise floor: no movement at all.** Three identical scorings of the same 15
`single-session-assistant` workspaces, same `source` rendering, 3 draws each, 135
question-draws in total:

| repeat | score |
|---|---|
| r1 | 18/45 (40.0%) |
| r2 | 18/45 (40.0%) |
| r3 | 18/45 (40.0%) |

Every question landed 3/3 or 0/3, in all three repeats. **That is not a frozen
generator**: a `--judge-debug` run over the same slice shows the three draws wording the
same answer differently ("the Day Shift from 8:00 AM to 4:00 PM", "the 8 am - 4 pm shift
(Day Shift)"). Generation varies and the verdict does not, because on this type the
variation is phrasing rather than substance. The opus pairing's one-question wobble comes
from questions where the substance itself moves, and this type has none of those.

**Read that as a floor for this type, not for the benchmark.** Zero observed spread over
15 questions of one type does not license a claim about `multi-session`, which is where
every documented coin-flip question lives and which this sweep never sampled.

**Agreement with opus on the same rendering is near-total.** Scored against the 2026-09-13
clipped `source` arm over the same workspaces, the two pairings agree on 14 of 15
questions; the single disagreement is `ceb54acb` (opus 2/3, Gemini 0/3), and the totals
are 20/45 opus against 18/45 Gemini, two draws apart. On the seven questions the fresh
opus control also scored on 2026-09-19, agreement is 7 of 7 and both score 12/21.

So on this type the provider difference is about one question, and the questions the
formation arm gets wrong are the same questions under both judges. That is worth knowing
before anyone treats a judge-dependent result as a judge artifact.

Raw data: `kept-form-v3-per-type15-top30-vertex38-floor-r{1,2,3}-single-session-assistant-s<N>.json`.

#### Cross-type agreement with opus (2026-09-20)

The floor above covers one type. This is the other six, and it cost nothing on the
Anthropic side: the 2026-09-13 clipped `source` arm already holds opus verdicts for all
90 questions on these same workspaces in exactly the rendering the current binary
produces, so scoring those 90 under Gemini pairs question for question.

| type | opus | Gemini 3.8 Flash | delta | agree |
|---|---|---|---|---|
| `knowledge-update` | 36/45 (80.0%) | 39/45 (86.7%) | +6.7 | 13/15 |
| `multi-session` | 34/45 (75.6%) | 32/45 (71.1%) | -4.4 | 14/15 |
| `single-session-assistant` | 20/45 (44.4%) | 18/45 (40.0%) | -4.4 | 14/15 |
| `single-session-preference` | 37/45 (82.2%) | 32/45 (71.1%) | **-11.1** | **12/15** |
| `single-session-user` | 42/45 (93.3%) | 42/45 (93.3%) | 0.0 | 15/15 |
| `temporal-reasoning` | 43/45 (95.6%) | 45/45 (100.0%) | +4.4 | 15/15 |
| **OVERALL** | **212/270 (78.5%)** | **208/270 (77.0%)** | **-1.5** | **83/90** |

The opus column reproduces the recorded clipped arm exactly (212/270), which is the check
that the two runs are the same configuration and not merely similar ones.

**Overall the two judges are four draws apart on 270 and agree on 83 of 90 questions.**
That is close enough to say a Gemini-scored arm is a usable instrument for comparing
renderings, which is what these arms are for.

**Five of the seven disagreements are questions already sitting on the decision
boundary**, scoring 1/3 or 2/3 under one judge or the other. Only two are clean 0/3
against 3/3: `4d6b87c8`, already documented in this file as re-scoring CORRECT on an
identical context, and `caf03d32`, the preference question whose expanded turns were
recipe dumps. (**Superseded**: `caf03d32` fails the same way on the per-turn arm, which
expands nothing. See "Why `single-session-preference` loses under this pairing".)

**The exception to watch is `single-session-preference`**: 11 points apart and the
weakest agreement at 12 of 15. That is precisely the type the attribution gate's user
rule targets, so a Gemini-scored attributed-versus-source comparison is noisiest exactly
where it is most load-bearing. Read that type's delta against this disagreement rate, not
against the overall one.

**Within-run instability differs between the pairings, and Gemini's is lower**: across
the same 90 questions, opus split its three draws on 6 questions and Gemini on 3. So the
zero-spread floor measured on `single-session-assistant` does not generalise to zero
everywhere, but it is directionally right: this pairing wobbles less. `single-session-
preference` holds two of Gemini's three split questions.

Raw data: `kept-form-v3-per-type15-top30-vertex38-source3x-<type>-s<N>.json` (31 handles,
90 questions), paired against `...-source3x-clip600-<type>-s<N>.json`.

### A correction: `--context source` has clipped since 2026-09-14

Recorded here because two runs on 2026-09-19 were framed against the wrong baseline
before it was caught.

The 80.7% `source` figure in "Expanding a formed fact to the turns it came from" is the
**unclipped** arm. The clip landed in the binary the next day and was kept, so
`--context source` in any build after 2026-09-14 renders the **clipped** arm, whose
overall figure is **78.5%** and whose `single-session-assistant` figure is 44.4% rather
than 64.4%.

The evidence that this is what happened rather than provider drift or a regression: the
fresh opus `source` control run on 2026-09-19 reproduces the 2026-09-13 CLIPPED arm
question for question on every `single-session-assistant` question both reached (12/21,
identical verdicts), and the Gemini floor above lands two draws from the same clipped
arm. Three scorings, two providers, one rendering.

**So any control scored by a current binary must be read against 78.5%**, and a run that
wants the unclipped arm needs the constant changed. This does not affect within-run
comparisons, which is what every arm here is judged on: a control and a treatment scored
by the same binary in the same batch are comparable whatever the constant is.

### Expanding by what the fact claims (2026-09-20)

`add-attribution-gated-expansion`. `--context attributed` decides per retrieved fact
which of its source turns the generator sees: a fact whose text says the AGENT supplied
it expands its turns WHOLE, and a fact that does not expands only its own user turns,
clipped. The classifier reads the fact's subject ("the assistant", "the agent",
start-anchored), which is the phrasing the extraction prompt requires; the turn's speaker
comes from the header the step recorded. Neither reads a dataset label.

**SCORED BY GEMINI 3.8 FLASH, NOT OPUS.** The opus attempt died at 36 of 90 questions
when the Anthropic quota ran out, and this is the same 90 workspaces re-scored under the
Vertex pairing, control and treatment in the same batch minutes apart. It is therefore
comparable to the Gemini-scored control beside it and NOT to 78.5% or 80.7%. Judge
agreement for this pairing is in "Cross-type agreement with opus" above.

| type | `source` (control) | `attributed` | delta | turns withheld |
|---|---|---|---|---|
| `knowledge-update` | 86.7% | 86.7% | 0.0 | 4 |
| `multi-session` | 71.1% | 73.3% | +2.2 | 4 |
| `single-session-assistant` | **40.0%** | **53.3%** | **+13.3** | 2 |
| `single-session-preference` | 71.1% | 80.0%¹ | +8.9¹ | 3 |
| `single-session-user` | 93.3% | 93.3% | 0.0 | 2 |
| `temporal-reasoning` | 100.0% | 100.0% | 0.0 | 0 |
| **OVERALL** | **208/270 (77.0%)** | **219/270 (81.1%)**¹ | **+4.1**¹ | 15 |

¹ **Corrected 2026-09-22: the 80.0% is the highest of four scorings and the +8.9 does not
survive a repeat.** Three fresh repeats of this type give 68.9 / 71.1 / 73.3, averaging
exactly the control's 71.1%. Every type was subsequently repeated three times as well:
the arm's OVERALL over four scorings is **80.4%**, and `single-session-preference` is the
only cell that moves materially. See "Repeating the preference type" and "Repeating every
type" below.

**Do not read the +11 draws as the gate's effect. Three of them are noise, and the run
says so itself.** Partitioning the 90 questions by whether the gate actually changed the
context:

| partition | n | control | attributed | net |
|---|---|---|---|---|
| gate acted (rendered a turn whole or withheld one) | 55 | 121/165 | 129/165 | **+8** |
| context BYTE-IDENTICAL to the control | 35 | 87/105 | 90/105 | +3 |

The second row is a free noise measurement on this pairing, and it is not zero:
`75832dbd` swung 0/3 to 3/3 on input that did not change by a byte. That is also the
number to read the preference column against, because 3 of that type's 4 gained draws are
exactly this question. **The preference result is mostly noise; what the type actually
shows is that the gate did not regress it, which is what it was built for.**

> That call was right and understated. Repeated three times (below), `75832dbd` scores
> 3, 0, 0, 1 against a control of 0: it is a coin-flip question and this run caught it
> high. With it behaving, the preference column's whole gain is gone.

**The clean signal is `single-session-assistant`: +6 draws, both movers gate-acted.**
`18dcd5a5` and `7e00a6cb` each went 0/3 to 3/3, with 4 and 6 agent-attributed facts and
5 turns rendered whole apiece. That is the mechanism the change predicted, on the type
the clipped arm had forfeited entirely.

**The withhold half of the gate is nearly inert, and that is the finding to carry
forward.** Across all 90 questions it withheld 15 turns and only one turn was reached by
both rules; formed facts overwhelmingly reference user turns, so there is rarely another
speaker's turn to keep out. What the gate does on this corpus is the AGENT rule refusing
the clip: clipped turns fall from 165 to 26. Any future work on the user rule should be
sized against 15 turns, not against the type-level table.

**Cost**: the Sources block grows from 4,925 to 6,851 characters per question, about
+39%. That is the price of unclipping agent-authored turns, and it sits well under the
4.15x that got round expansion rejected.

Raw data: `kept-form-v3-per-type15-top30-vertex38-attributed3x-<type>-s<N>.json` against
`...-vertex38-source3x-<type>-s<N>.json`, 31 handles each.

### Adding the retired block on top of the gate (2026-09-20)

`--context combined`: the gated Sources block WITH the history mode's superseded block.
The two appendices had each won their own type when measured alone, and nothing had given
one workspace both. Same 90 workspaces, same Gemini pairing, same batch as the two arms
above, so all three are comparable to each other and none of them to an opus-scored
figure.

| type | `source` | `attributed` | `combined` | com - att | questions with a block |
|---|---|---|---|---|---|
| `knowledge-update` | 86.7% | 86.7% | 82.2% | -2 | 11 |
| `multi-session` | 71.1% | 73.3% | 71.1% | -1 | 2 |
| `single-session-assistant` | 40.0% | **53.3%** | **53.3%** | 0 | 4 |
| `single-session-preference` | 71.1% | 80.0% | 77.8% | -1 | 2 |
| `single-session-user` | 93.3% | 93.3% | 93.3% | 0 | 2 |
| `temporal-reasoning` | 100.0% | 100.0% | 100.0% | 0 | 7 |
| **OVERALL** | 77.0% | **81.1%** | **79.6%** | **-4** | 28 |

**The verdict is no detectable effect, not a loss.** Partitioning the way the attributed
arm was partitioned:

| partition | n | attributed | combined | net |
|---|---|---|---|---|
| a superseded block rendered | 28 | 81/84 | 79/84 | -2 |
| context BYTE-IDENTICAL to `attributed` | 62 | 138/186 | 136/186 | -2 |

Half the difference is on questions whose context did not change by a byte, and the other
half is ONE question: `6a1eabeb`, which this file already documents as a 4/5 flipper. Read
beside the attributed arm's identical-context partition (+3 over 35 questions), these two
rows put this pairing's noise at roughly ±3 draws per run, which is larger than the whole
effect being measured.

**The block was not idle, which is what makes the null informative.** It rendered on 28 of
90 questions, showing 38 retired chunks of which 13 were gold evidence. So the generator
was shown the retired value on the questions that turn on one, and scored the same.

**Bucketed by what the block held**, the 2026-09-09 result does not replicate: there,
under opus, evidence-bearing blocks went +5 draws (n=11) and non-responsive ones -3
(n=15). Here evidence-bearing blocks are -2 (n=12) and non-responsive ones exactly 0
(n=16). Both halves are inside this pairing's noise, so the honest statement is that this
run neither confirms nor contradicts the earlier split; it is too small to do either.

**What this does not measure is the cost.** `source_chars` counts the Sources block only,
so it reads 6,851 characters per question in both arms; the superseded block's own text is
additional and uncounted. A mode that adds context for no measured gain should be adopted
only with that number in hand.

**So `attributed` stands as the better of the two**, and `combined` stays built, measured
and off. That is the same disposition `rounds` and `rerank` got, for the same reason: a
default is a claim a measurement has to support.

Raw data: `kept-form-v3-per-type15-top30-vertex38-combined3x-<type>-s<N>.json`, 31 handles.

### The per-turn arm under Gemini 3.8 Flash (2026-09-22)

Every Gemini-scored figure above is a formation arm, which left the series with no
Gemini-scored per-turn number to put beside them: a reader comparing 81.1% to 92.6% would
be comparing two ingest modes AND two judges at once. This closes that, and it cost one
resume of the 2026-09-06 agents, which are still live. Same 90 questions, `ranked`
context, top-30, 3 draws, the same pairing as the three arms above (`gemini-3.8-flash`
generating at 1.0 and grading at 0.0). 47 minutes wall clock.

**The totals are identical, and that is a coincidence, not an agreement.**

| type | opus | Gemini 3.8 Flash | delta | agree |
|---|---|---|---|---|
| `knowledge-update` | 42/45 (93.3%) | 44/45 (97.8%) | +4.4 | 13/15 |
| `multi-session` | 39/45 (86.7%) | 40/45 (88.9%) | +2.2 | 12/15 |
| `single-session-assistant` | 45/45 (100.0%) | 45/45 (100.0%) | 0.0 | 15/15 |
| `single-session-preference` | 44/45 (97.8%) | 37/45 (82.2%) | **-15.6** | **12/15** |
| `single-session-user` | 37/45 (82.2%) | 39/45 (86.7%) | +4.4 | 14/15 |
| `temporal-reasoning` | 43/45 (95.6%) | 45/45 (100.0%) | +4.4 | 13/15 |
| **OVERALL** | **250/270 (92.6%)** | **250/270 (92.6%)** | **0.0** | **79/90** |

The two judges disagree on **11 of 90 questions**; five types gain 16 draws between them
and `single-session-preference` gives back 7. **Quote the 79/90, never the identical
total**, which is what two double-digit disagreements cancelling looks like.

**`single-session-preference` is the same weak type the formation arm found, and this is
the second independent measurement of it.** There: 11 points apart, 12/15. Here: 15.6
points apart, 12/15. Two different ingest modes, two different context renderings, one
type, the same answer. That is no longer a property of an arm, and it is the standing
reason not to publish a per-type preference figure without saying which pairing produced
it. **It is NOT mostly a judging difference**, which is what this section first concluded:
the subsection below traces all three disagreeing questions and finds two of them are the
generator recommending something the rubric forbids.

**One question disagrees identically in both arms.** `caf03d32` is opus 3/3 against Gemini
0/3 here, exactly as in the cross-type table. The formation writeup attributed that one to
its expanded turns being recipe dumps; the per-turn arm expands nothing, so that
explanation does not survive. The disagreement travels with the question, and the
subsection below says why.

**Gemini's lower within-run instability replicates**: 3 split-draw questions against opus's
6, the same 3-against-6 the formation arm measured. Two arms, same ratio. Read that as a
within-run statistic only: re-running three `single-session-preference` questions at
identical settings moved two of them, so between-run movement on that type is larger than
this ratio suggests.

Retrieval is byte-for-byte the recorded baseline (96.7% cover@30, srecall 0.981, 44,842
chunks), which is the check that this is the same configuration resumed and not a new one.
Retrieval never touches stage B, so that was expected; its value is that a surprise there
would have meant the wrong agents.

**What this licenses.** A fully Gemini-scored pair now exists on the same 90 questions:
per-turn **93.3%** against formation-`attributed` **80.4%**, both the mean of four
scorings ("Repeating every type" below; 92.6% and 81.1% are the single runs this section
and the gate's recorded first), one judge, so the 12.9-point gap is an ingest-mode
difference and nothing else. That is the comparison to publish, and it is the first
version of it that does not smuggle a judge change into the number.

> **SUPERSEDED for the formation half.** The formation model moved to `gemini-3.8-flash`
> (2026-09-25), so 80.4% describes a configuration that is not deployed; the re-baselined
> arm is **79.3%**. With `generativeThinking: high` on formation (2026-09-28) the arm is
> **84.6%**, making the gap to per-turn **8.7 points**. Which of 79.3 and 84.6 to quote
> depends on whether `high` is deployed, since it costs ~3x formation latency and +38%
> index. The per-turn 93.3% is unaffected by all of it: that path makes no generative
> call.

Raw data: `kept-per-type15-top30-vertex38-ranked3x.json`, paired against
`kept-per-type15-top30-ranked-3x.json`.

#### Why `single-session-preference` loses under this pairing (2026-09-22)

Two arms now put this type 11 to 15 points below opus, which was enough to call it a
judge property and stop. That was too quick. `--judge-debug` over the three questions the
per-turn arm disagrees on says **two of the three are the GENERATOR and only one is the
judge.**

| question | Gemini | opus | what the debug shows |
|---|---|---|---|
| `195a1a1b` | 0/3 | 2/3 | generation: every draw recommends a prohibited activity |
| `caf03d32` | 0/3 | 3/3 | generation: personalised on the wrong retrieved interest |
| `38146c39` | 1/3 | 3/3 | judge: three equivalent answers graded CORRECT/WRONG/CORRECT |

**`195a1a1b` is not a grading artifact.** Gold: relaxing activities before 9:30 pm, and
explicitly *not* phone or TV. The three answers recommend, in order, an indie film; "use
apps like Calm, Headspace, or Insight Timer"; and "**Screen an Indie Film:** watch a
unique indie movie". The judge failed all three citing exactly that, and it was right on
the text.

**The mechanism is a distractor, not a retrieval miss.** `cover@30` on this type is 100%:
the gold evidence is always retrieved. What rides along with it is the problem. The
top-30 for `195a1a1b` holds that user's dance classes, San Juan Islands scenic drives,
snorkeling, fishing spots, film curation and guided meditations; one chunk is responsive.
The generator personalises on whatever it finds, and on this type one of those interests
is the forbidden one. `caf03d32` is the same failure in a milder form: the verdict reads
"assumed plant-based preferences instead of addressing the user's specific past success
with beef stew", which is the wrong interest rather than a banned one.

**This supersedes the explanation `caf03d32` was given in "Cross-type agreement with
opus"**, where its expanded turns being recipe dumps was offered. The per-turn arm expands
nothing and it fails the same way, so the cause is the generator choosing the wrong
retrieved interest, which the expansion then amplified.

**Why this type and no other.** Preference gold answers are rubrics carrying a NEGATIVE
clause ("they would not prefer ..."). Every other type asks for a checkable fact, where an
irrelevant chunk in context is inert. Here it is a trap: an answer can be helpful,
well-grounded and still fail for recommending the forbidden thing. That is the same
distractor problem `attributed` addresses on other types, and it is why a context change
can move this type without touching the others.

**What could not be determined.** The harness binds generation and judging to one
provider, so nothing here isolates whether opus scored higher because its generator
avoided the prohibition or because its judge forgave it. The run that would have answered
it died: the Anthropic quota is exhausted again (regains 2026-10-01). The claim this
section supports is only that at least two of the three Gemini failures are real answer
defects, not grading noise.

**This type's figure is the softest in the table.** Re-running those same three questions
at identical settings moved two of them (`caf03d32` 0/3 → 1/3, `38146c39` 1/3 → 2/3): 1/9
draws became 3/9. The 3-against-6 split-draw statistic above counts splits WITHIN one run
and still holds; between-run movement on this type is larger than it implies. **Do not
quote a per-type preference number without a repeat**, under either pairing.

Debug logs are not kept as raw data (they carry full contexts); reproduce with
`--questions 195a1a1b,38146c39,caf03d32 --judge-debug` against
`kept-per-type15-top30-ingest.json`.

#### Repeating the preference type (2026-09-22)

The subsection above said not to quote a per-type preference figure without a repeat.
This is the repeat: three identical rescorings of all 15 `single-session-preference`
questions on BOTH Gemini-scored cells, 3 draws each, against the single run each cell was
published from. **One cell survives and one does not.**

| scoring | per-turn `ranked` | formation `attributed` |
|---|---|---|
| as published | 82.2% | **80.0%** |
| repeat 1 | 86.7% | 68.9% |
| repeat 2 | 82.2% | 71.1% |
| repeat 3 | 86.7% | 73.3% |
| **mean of four** | **84.4%** | **73.3%** |
| spread | 4.4 (2 draws) | **11.1 (5 draws)** |

**Per-turn is fine.** Four scorings inside 4.4 points, the published 82.2% at the low end
of a 84.4% mean. Four of fifteen questions move at all and none by more than one draw.
`195a1a1b` is 0/3 in all four, which is the other half of the finding above: a generator
that reliably recommends the forbidden activity is not noise, it is a defect, and it
reproduces.

**The formation `attributed` cell does not survive.** Its published 80.0% is the MAXIMUM
of four scorings, and the three fresh repeats average **71.1%**, which is the `source`
control's figure to the decimal. The +8.9 that table reports for this type is one lucky
run. `75832dbd` is most of it: 3, 0, 0, 1 across the four, control 0, on a context the
gate never touched.

**What it does to the headline.** Substituting the preference mean into the arm's overall:

| preference cell used | formation `attributed` overall |
|---|---|
| as published (36/45) | 219/270 (81.1%) |
| mean of four scorings (33/45) | 216/270 (**80.0%**) |
| three fresh repeats only (32/45) | 215/270 (79.6%) |

So the arm is **80.0%**, not 81.1%, and the honest gap over the `source` control narrows
from +4.1 to about +3. Note that 79.6% is also exactly the `combined` arm's figure, so
`attributed` and `combined` are less distinguishable than that comparison reported; the
disposition does not change (`attributed` is still the one to keep, on the strength of
`single-session-assistant`, which is where its clean signal always was).

The per-turn arm's overall is barely affected: 250/270 becomes 251/270 (93.0%) at the
preference mean, inside its own noise.

**The rule this produces.** One scoring of one type on 15 questions can be five draws off.
Every per-type figure in this file that a decision rests on should be repeated, and the
ones that have been are marked. The per-arm OVERALL numbers are steadier because they
average six types, which is why the 92.6% and the 77/81/80 series held up while a single
cell inside them did not.

Raw data: `kept-per-type15-top30-vertex38-ranked3x-pref-r{1,2,3}.json` and
`kept-form-v3-per-type15-top30-vertex38-attributed3x-pref-r{1,2,3}-s{1..5}.json`.

#### Repeating every type (2026-09-22)

The preference repeat made the rule above, so the other five types got the same treatment:
three identical rescorings of each, on both Gemini-scored cells, 93 invocations and about
3h45m. **Every cell in both published tables has now been scored four times**, and the
answer is that preference was the only bad one.

Per-turn `ranked`:

| type | published | r1 | r2 | r3 | mean | spread |
|---|---|---|---|---|---|---|
| `knowledge-update` | 97.8 | 100.0 | 100.0 | 95.6 | 98.3 | 4.4 |
| `multi-session` | 88.9 | 88.9 | 91.1 | 93.3 | 90.6 | 4.4 |
| `single-session-assistant` | 100.0 | 100.0 | 100.0 | 100.0 | **100.0** | **0.0** |
| `single-session-preference` | 82.2 | 86.7 | 82.2 | 86.7 | 84.4 | 4.4 |
| `single-session-user` | 86.7 | 86.7 | 86.7 | 86.7 | **86.7** | **0.0** |
| `temporal-reasoning` | 100.0 | 100.0 | 100.0 | 100.0 | **100.0** | **0.0** |
| **OVERALL** | **92.6** | 93.7 | 93.3 | 93.7 | **93.3** | **1.1** |

Formation `attributed`:

| type | published | r1 | r2 | r3 | mean | spread |
|---|---|---|---|---|---|---|
| `knowledge-update` | 86.7 | 82.2 | 86.7 | 86.7 | 85.6 | 4.4 |
| `multi-session` | 73.3 | 77.8 | 75.6 | 80.0 | 76.7 | 6.7 |
| `single-session-assistant` | 53.3 | 53.3 | 53.3 | 53.3 | **53.3** | **0.0** |
| `single-session-preference` | 80.0 | 68.9 | 71.1 | 73.3 | 73.3 | **11.1** |
| `single-session-user` | 93.3 | 93.3 | 93.3 | 93.3 | **93.3** | **0.0** |
| `temporal-reasoning` | 100.0 | 100.0 | 100.0 | 100.0 | **100.0** | **0.0** |
| **OVERALL** | **81.1** | 79.3 | 80.0 | 81.1 | **80.4** | **1.9** |

**`single-session-preference` is the outlier and nothing else comes close.** Its 11.1 is
two and a half times the next widest cell. Four of the twelve cells are flat at 0.0 across
four scorings, and every remaining one sits at 4.4 or 6.7, which is two or three draws.

**The gate's load-bearing claim is the steadiest number in the file.** Formation
`single-session-assistant` is 53.3% in all four scorings, against the `source` control's
40.0%. That is the finding `attributed` was adopted on, and repetition does not touch it.

**Corrected headline figures**, replacing the preference-only estimate in the subsection
above (which guessed 80.0% from substituting one cell; the full repeat says 80.4%):

| arm | as published | mean of four scorings |
|---|---|---|
| per-turn `ranked` | 92.6% | **93.3%** |
| formation `attributed` | 81.1% | **80.4%** |
| gap | 11.5 | **12.9** |

Both published figures were single draws from a distribution about 1 to 2 points wide, and
they erred in opposite directions, which is exactly why the gap moved more than either
arm. **Publish the four-scoring means.**

Raw data: `kept-per-type15-top30-vertex38-ranked3x-<type>-r{1,2,3}.json` (15 files) and
`kept-form-v3-per-type15-top30-vertex38-attributed3x-<type>-r{1,2,3}-s<N>.json` (78 files).

#### Why formation's `single-session-assistant` sits at 53.3% (2026-09-22)

The repeat above makes this the type to explain: 53.3% against per-turn's 100%, the widest
gap left in the file, and the one cell whose four scorings are IDENTICAL. **It is perfectly
bimodal**: 8 questions score 3/3 in all four scorings and 7 score 0/3 in all four. Nothing
is on a decision boundary, so this is not a judging or sampling problem. It is content.

**Every question in this type has the same shape**: "remind me what YOU said". The gold is
one specific detail from an earlier assistant turn, a name, a count, or one item out of a
list the assistant produced.

**The losses are WRITE-side, not read-side.** Of the 7 failures:

- **3 are `skipped`** (`1903aded`, `89527b6b`, `ceb54acb`): their gold evidence map is
  EMPTY, meaning no formed chunk traces back to the turn holding the answer. Nothing was
  written from it.
- **4 are covered and still wrong** (`cc539528`, `dc439ea3`, `e9327a54`, `fea54f57`): a
  chunk traced to the gold turn WAS retrieved, and the detail it held was not in it.

Two were opened up, and they are the same failure at different severities:

`dc439ea3` asks which traditional game the assistant said is performed at powwows (gold:
*Hoop Dance*). Retrieved at top-30, the generator answered "I do not have that information
in the provided context", which was correct behaviour. **Re-running it at `--topk 130`
pulls the agent's ENTIRE memory, all 117 formed chunks, and the string "hoop" appears in
none of them.** Formation kept the assistant's powwow recommendation list as one fact and
dropped the game. This is not a retrieval failure at any depth: the fact was never written.

`cc539528` asks which back-end languages the assistant recommended (gold: *Ruby, Python or
PHP*). The answer came back "Node.js, Python, SQL, and Java". The formed fact kept the
topic of the assistant's turn and substituted its contents.

**So the mechanism is compression over ENUMERATED assistant output.** The assistant's long
answer is one turn holding a list; extraction forms one fact that keeps its headline and
drops or garbles the items. A question asking for item N survives only if the item made it
into the summary. Per-turn scores 100% here because it stores that turn verbatim: 499
chunks per question against formation's 135.

**This is also the type where `cover@30` is most misleading.** `dc439ea3` is scored
covered=1/1 while the answer is absent from memory entirely, because coverage asks whether
a chunk traced to the gold turn was retrieved, not whether the gold FACT survived
formation. Read this type's coverage figure as provenance, never as availability.

**Why the existing fixes took it only this far.** Its history is 17.8% (2026-09-07) →
46.7% with the assistant-output prompt fix → 64.4% unclipped `source` → 40.0% once `source`
clipped → 53.3% with `attributed`. Only the first of those is a write-side change; the rest
alter what the generator is shown. **Read-side work is close to exhausted on this type**,
because at least 5 of the 7 remaining failures are details that are not in memory for any
renderer to show. The next gain has to come from extraction: the write path has to stop
summarising an assistant turn that enumerates.

Reproduce: `--questions dc439ea3 --topk 130 --judge-debug` against
`kept-form-v3-per-type15-top30-ingest-single-session-assistant-s5.json`.

#### Write-side spike: one fact per item (2026-09-22)

The first write-side change since 2026-09-08, and a direct test of the section above.
`extractSystem` gains a paragraph saying a turn supplying several distinct items is
SEVERAL facts: extract one per item or part, keep each item's own particulars with it,
and state the ordering where a question could turn on it. Written speaker-neutrally,
because the prompt's standing invariant is that memorability must not depend on who
spoke. The 15 `single-session-assistant` workspaces were re-formed under it, same five
slices, same region, same formation model (`gemini-3.7-flash`), and scored identically to
the arm it is compared against.

| arm | scorings | mean | spread | chunks |
|---|---|---|---|---|
| v3 `attributed` | 53.3 / 53.3 / 53.3 / 53.3 | **53.3%** | 0.0 | 2,018 |
| v4 spike | 73.3 / 73.3 / 73.3 | **73.3%** | **0.0** | 3,842 (**+90%**) |

**+20.0 points, zero variance in both arms, no regressions.** Three questions flip 0/3 to
3/3 and hold across every scoring: `1903aded` (the 7th job on a list, which was `skipped`
under v3 and is now covered), `e9327a54` (the Sugar Factory's location, a per-item detail),
and `fea54f57`. The other eight stay 3/3 and the remaining four stay 0/3.

**The predicted ceiling was wrong in both directions, which is the interesting part.**
`fea54f57` was called unreachable (plain prose, no parts to split) and it flipped;
`cc539528` ("which back-end languages did you recommend") was the prime target and did not
move. So the mechanism is NOT cleanly "lists get split": the change raises extraction
fidelity on long assistant turns more broadly, and which property decides a given question
is not yet established. A design that gated this syntactically, by widening
`DetectStructures` to enumerated lists rather than changing the prompt, would have missed
`fea54f57` entirely, and the earlier check showed list syntax does not separate this
type's passes from its failures at all. **The change works because it is unconditional,
which is also exactly why it is expensive.**

**`dc439ea3` is confirmed out of reach.** Its entire v4 memory, all 301 chunks pulled at
`--topk 400`, contains no mention of the hoop dance, same as under v3. Its dataset
`has_answer` flag marks a 127-character user question rather than the assistant turn that
holds the answer, so no extraction change addresses it.

**NOT ADOPTED, and the blocker is scope, not the result.** The measurement covers one type
of six; the prompt is platform-wide, so every workspace pays the +90% growth while only
this type is shown to gain. Two specific risks: `knowledge-update`, where more facts per
turn means more rivals for the same top-k slot on a corpus built around supersession, and
`single-session-user` at 93.3%, which has the most to lose and nothing to win. The ratio
is also worse than the precedent it follows: the 2026-09-08 assistant-output fix bought
+28.9 points at about +59% growth.

**The decision needs the other five types re-formed under the same prompt.** At this
type's rate that is roughly 16 hours of ingest for all five, or about 6.5 for the two
named above, which are the ones that would fail first.

Raw data: `kept-form-v4-enum-per-type15-top30-ingest-single-session-assistant-s{1..5}.json`
(the spike ingest, agents KEPT), `...-vertex38-attributed3x-single-session-assistant-s<N>.json`
and `...-vertex38-attributed3x-r{2,3}-single-session-assistant-s<N>.json` (three scorings).
The prompt itself is uncommitted in `internal/cognition/extract.go`.

#### The spike's adoption gate: the two types that should have regressed (2026-09-23)

The spike was withheld pending the two types most likely to be hurt by over-extraction:
`single-session-user`, at 93.3% with the most to lose and nothing to win, and
`knowledge-update`, where more facts per turn means more rivals for the same top-k slot on
the corpus built around supersession. Both re-formed under the v4 prompt, same slices,
same formation model, three scorings each.

| type | v3 `attributed` | v4 spike | delta | chunks |
|---|---|---|---|---|
| `single-session-assistant` | 53.3 (spread 0.0) | 73.3 (spread 0.0) | **+20.0** | 2,018 → 3,842 (+90%) |
| `single-session-user` | 93.3 (spread 0.0) | 93.3 (spread 0.0) | **+0.0** | 1,998 → 3,837 (+92%) |
| `knowledge-update` | 85.6 (spread 4.4) | 91.9 (spread 6.7) | **+6.3** | 2,066 → 3,883 (+88%) |

**Neither predicted regression happened.** `single-session-user` is flat to the draw, four
v3 scorings and three v4 scorings all at 93.3%: the doubled index neither bought nor cost
it anything. `knowledge-update` GAINED 6.3, which is the opposite of the crowding-out
prediction.

**`knowledge-update`'s gain confirms the mechanism on a type that is not assistant-heavy.**
Its clean mover is `07741c44`, 0/3 to 3/3 in all three scorings. That is the question this
file uses as ITS CANONICAL EXAMPLE of a fully-covered formation loss: "Where do I initially
keep my old sneakers?", gold *under my bed*, where formation kept the plan ("take them to
a cobbler") and dropped the location. One fact per item recovers exactly that. The other
two movers are noise: `9ea5eabc` at [0,0,1] is a single draw, and `6a1eabeb` at [1,2,3]
against a v3 3/3 is this file's documented 4/5 flipper.

**Index growth is constant across types, at +88% to +92%.** It is therefore NOT a property
of enumerated agent output; it is what this prompt costs everywhere, and it will be paid by
every workspace whether or not that workspace's questions benefit.

**Projected arm effect.** With three of six types measured and the other three assumed
flat, the formation `attributed` overall moves from 80.4% to about **84.8%** (+4.4), which
would be the largest single gain since the arm existed. That projection is only as good as
the assumption: `temporal-reasoning` sits at 100% and can only lose, and
`single-session-preference` is this file's noisiest cell.

**Status: the gate passed, adoption still needs the remaining three types**
(`multi-session`, `single-session-preference`, `temporal-reasoning`), about 9.7 hours of
forming at the measured 12.9 min/question. The accuracy case is now positive on three of
three; what remains is a cost decision that is not the benchmark's to make, since +90%
chunks is roughly a doubling of stored bytes and embedding spend per workspace.

Raw data: `kept-form-v4-enum-per-type15-top30-ingest-<type>-s<N>.json` and
`...-vertex38-attributed3x[-r{2,3}]-<type>-s<N>.json` for both types.

#### The spike, all six types: REJECTED (2026-09-23)

The remaining three types complete the picture, and they reverse the recommendation. Every
type re-formed under the v4 prompt, three scorings each, against the v3 `attributed`
baselines at four scorings each.

| type | v3 mean | v4 mean | delta | v3 spread | v4 spread | chunks |
|---|---|---|---|---|---|---|
| `knowledge-update` | 85.6 | 91.9 | **+6.3** | 4.4 | 6.7 | +88% |
| `multi-session` | 76.7 | 64.4 | **-12.2** | 6.7 | 4.4 | +81% |
| `single-session-assistant` | 53.3 | 73.3 | **+20.0** | 0.0 | 0.0 | +90% |
| `single-session-preference` | 73.3 | 75.6 | +2.2 | 11.1 | 4.4 | +96% |
| `single-session-user` | 93.3 | 93.3 | +0.0 | 0.0 | 0.0 | +92% |
| `temporal-reasoning` | 100.0 | 91.1 | **-8.9** | 0.0 | 6.7 | +97% |
| **OVERALL** | **80.4** | **81.6** | **+1.2** | | | **+91%** |

**The overall gain is inside the arm's own noise.** The `attributed` arm measured a
1.9-point spread across four scorings, and this is +1.2. **For +91% index growth, the
honest reading is no measurable improvement.**

**It is a redistribution, not a gain.** Two real wins (`single-session-assistant` +20.0 at
zero spread in both arms, `knowledge-update` +6.3) paid for by two real losses
(`multi-session` -12.2 and `temporal-reasoning` -8.9, the latter from a 100% that was
stable across four v3 scorings). `single-session-preference`'s +2.2 sits inside its own
11.1 spread and should not be counted either way.

**The projection was wrong and the reason is instructive.** After three types it read
+4.4 overall, on the assumption the remaining three were flat. Two of them were the
opposite. **Three types is not enough to project a six-type arm from**, especially when the
three chosen were the ones a hypothesis nominated.

**Crowding-out is FALSIFIED as the mechanism.** The obvious explanation for a denser index
hurting multi-hop questions is that evidence falls out of the top-k. It does not:
`cover@30` is **100% in BOTH arms** for `multi-session` and `temporal-reasoning`, srecall
100% in both, and `knowledge-update`'s coverage actually IMPROVES (86.7% to 93.3%). The
evidence is retrieved in every case and the answer still gets worse. The three
`multi-session` questions that lost draws are all fully covered in both arms.

**What is left is a fixed-slot information argument.** Splitting a turn into atomic facts
does not change how many facts the generator sees, only what each one carries. Thirty
slots holding thirty fragments carry less than thirty holding thirty bundles, and the
bundling is itself information: a fact listing several things together states that they
belong together. A single-detail question gains (the detail now has its own slot); a
question needing several related things loses (they are scattered across more facts than
fit). That predicts exactly the split observed, gains on
`single-session-assistant`/`knowledge-update` and losses on
`multi-session`/`temporal-reasoning`, and it is testable read-side by raising `--topk` on
the existing v4 agents, with no re-ingest.

**Disposition: REJECTED as a platform default**, on the same grounds `rounds`, `rerank` and
`combined` were: a default is a claim a measurement has to support, and this measurement
does not support one. The +20.0 on `single-session-assistant` remains the largest
single-type gain recorded and is worth returning to IF a form of it can be found that does
not fragment multi-hop evidence. The earlier finding that `fea54f57` (prose, no list) also
flipped says a syntactic gate will not be that form.

Raw data: `kept-form-v4-enum-per-type15-top30-ingest-<type>-s<N>.json` (31 handles, agents
KEPT) and `...-vertex38-attributed3x[-r{2,3}]-<type>-s<N>.json` (three scorings, all six
types). The prompt change is uncommitted in `internal/cognition/extract.go` and should be
REVERTED unless the follow-up below is taken up.

#### The top-k test: the fixed-slot hypothesis is FALSIFIED too (2026-09-23)

The section above proposed that v4's multi-hop losses were a fixed-slot effect: a doubled
index means top-30 carries half the information per slot, so doubling depth should recover
them. Both arms rescored at `--topk 60`, three scorings each, 186 invocations, read-side
only. Scoring BOTH arms at the new depth is the whole point: at one arm only, "v4 recovers"
cannot be told from "depth helps everything".

| type | v3@30 | v3@60 | d | v4@30 | v4@60 | d | v4-v3 @60 |
|---|---|---|---|---|---|---|---|
| `knowledge-update` | 85.6 | 86.7 | +1.1 | 91.9 | 94.8 | +3.0 | +8.1 |
| `multi-session` | 76.7 | 74.1 | -2.6 | 64.4 | 63.0 | -1.5 | **-11.1** |
| `single-session-assistant` | 53.3 | 53.3 | +0.0 | 73.3 | 73.3 | +0.0 | +20.0 |
| `single-session-preference` | 73.3 | 80.0 | +6.7 | 75.6 | 74.8 | -0.7 | -5.2 |
| `single-session-user` | 93.3 | 92.6 | -0.7 | 93.3 | 93.3 | +0.0 | +0.7 |
| `temporal-reasoning` | 100.0 | 100.0 | +0.0 | 91.1 | 94.8 | +3.7 | -5.2 |
| **OVERALL** | **80.4** | **81.1** | **+0.7** | **81.6** | **82.3** | **+0.7** | **+1.2** |

**The gap is +1.2 at depth 30 and +1.2 at depth 60.** Both arms gain the same +0.7 from
doubling depth. Depth changes nothing about the comparison, which is as clean a null as
this benchmark produces.

**`multi-session` did not recover. It got slightly WORSE in both arms** (-2.6 and -1.5),
so the type that motivated the hypothesis moves the wrong way when given more room.
`single-session-assistant` is unmoved to the decimal in both arms, which is expected: its
questions need one session, so depth cannot matter.

**What the falsification means, and it is the durable finding here.** Coverage was already
100% (crowding-out, falsified earlier) and more slots do not help (fixed-slot, falsified
now). So the relational information multi-hop questions need is not sitting unretrieved or
crowded out: **it was destroyed at formation time.** A fact listing several things together
asserts that they belong together, and splitting it into atoms deletes that assertion. No
read-side knob recovers it, at any depth, because it is not in the index in any form. That
is the same lesson as `single-session-assistant`'s missing details, one level up: the loss
is in what was written, not in what was shown.

**Depth 60 is also not worth adopting on its own**: +0.7 on the v3 arm for 2x the context,
which is the ratio `rounds` was rejected at.

**FINAL DISPOSITION: the v4 prompt is rejected, and `--topk 30` stays the default.** The
+20.0 on `single-session-assistant` is real, reproducible at zero spread, and cannot be had
without paying -12.2 on `multi-session`, -8.9 on `temporal-reasoning`, and +91% index. A
future attempt needs to add per-item facts WITHOUT removing the bundled one, which trades
still more index for the chance of keeping both, and should be sized against this result
before anyone spends another twenty hours on it.

Raw data: `kept-form-v{3,4}-...-top60-vertex38-attributed3x-r{1,2,3}-<type>-s<N>.json`,
186 files.

### The formation arm re-baselined on gemini-3.8-flash (2026-09-25)

The formation model moved from `gemini-3.7-flash` to `gemini-3.8-flash`, which makes every
3.7-formed figure in this file a measurement of a configuration that no longer exists. This
is the replacement: all 90 questions re-formed under the SHIPPED extraction prompt, same v3
slice partition so it pairs question for question, same scoring (`attributed`, top-30, 3
draws, 3.8-flash judging), three scoring passes. Only the formation model differs.

| type | v3 (3.7) | spread | g38 (3.8) | spread | delta |
|---|---|---|---|---|---|
| `knowledge-update` | 85.6% | 4.4 | 82.2% | 4.4 | -3.3 |
| `multi-session` | 76.7% | 6.7 | 65.2% | 2.2 | **-11.5** |
| `single-session-assistant` | 53.3% | 0.0 | 60.0% | 0.0 | **+6.7** |
| `single-session-preference` | 73.3% | 11.1 | 78.5% | 4.4 | +5.2 |
| `single-session-user` | 93.3% | 0.0 | 89.6% | 2.2 | -3.7 |
| `temporal-reasoning` | 100.0% | 0.0 | 100.0% | 0.0 | +0.0 |
| **OVERALL** | **80.4%** | | **79.3%** | | **-1.1** |

**79.3% supersedes 80.4% as the formation arm's figure.** The -1.1 is inside the arm's own
1.9-point noise band, so the honest statement is that the model change did not measurably
move the arm. Index grew 19% (12,054 to 14,309 chunks) and forming got about 1.7x slower
per question (8.3 s/session under 3.7, ~14 s/session under 3.8), which are the real costs.
**Per-turn is untouched at 93.3%**: it makes no generative call, so no formation-model
change can reach it.

**`single-session-assistant` gained 6.7 at zero spread in both arms**, on the arm's worst
cell. 3.8 extracts assistant-authored detail better than 3.7 for free. Still 60.0% against
per-turn's 100%, so narrowed rather than closed.

The run was clean: 0 failures, 0 abandoned calls, and **`retried=0`** across ~4,400
formation calls. The retry added beforehand was therefore never exercised in anger; it is
proven by the formation key's if-and-only-if guarantee and its unit tests, not by a live
stall. The earlier "expect ~6 stalls in 90 questions" projection, extrapolated from a
single incident, was far too pessimistic.

#### `multi-session` is one question, not a trend (2026-09-25)

The -11.5 looked like the second write-side change in a row to hit multi-hop hardest, after
`add-attribution-gated-expansion`'s v4 prompt cost it -12.2. **It is not.** Attributing the
drop:

| | draws |
|---|---|
| total | **-5.17 of 45** |
| `gpt4_a56e767c` alone | **-3.00 (58%)** |
| three already-unstable questions (`3a704032`, `46a3abf7`, `6d550036`) | -2.17 combined |
| **delta excluding `gpt4_a56e767c`** | **-5.2 points, inside the type's own 6.7 spread** |

The three minor contributors scored [2,1,2,1], [0,1,0,2] and [1,3,2,3] under v3: coin-flip
questions behaving like coin flips. Reading a type label across two experiments and calling
it a pattern was pattern-matching, not evidence.

**What actually happened to `gpt4_a56e767c`**, and it is worth keeping. The question is
"How many movie festivals that I attended?", gold **four**: Austin, Seattle International,
Portland, and AFI Fest, each named in a different session. `cover@30` is 100% in both arms.
Both arms formed AFI Fest, Austin and Portland correctly. The difference is Seattle:

- **3.7** formed the correct fact ("...at the **Seattle** International Film Festival") AND
  a second, WRONG one placing the same Q&A at Portland. The generator saw four distinct
  festivals and answered four.
- **3.8** formed only the wrong one. Three festivals, answered three, scored 0/3.

So 3.7 was right partly BY REDUNDANCY: holding both the correct and the incorrect version
of one event meant the correct one was still there to count.

#### Entity misattribution is NOT a 3.8 property (2026-09-25)

The above suggested 3.8 might attach events to the wrong named entity more often, which
would matter far more than a benchmark point: on a counting question it shows up as a wrong
number, but anywhere else it is a confidently wrong fact with no signal at all. Checked by
extracting (quoted title, venue/organisation) pairs from every formed fact in the
`multi-session` type and testing whether that pair co-occurs inside any single haystack
turn. A pair in a fact but in no turn is an entity the formation joined that the corpus
never joined.

| arm | facts | flagged | rate |
|---|---|---|---|
| v3 (3.7) | 1,963 | 4 | 0.2% |
| g38 (3.8) | 2,324 | 4 | 0.2% |

**Identical, and three of the four in each arm are detector artifacts** (a regex splitting a
museum list, an entity spanning two turns). The real rate is about 1 in 2,000 facts in both.

**Critically, the `Weight of Water` to Portland misattribution appears in BOTH arms.** 3.7
makes exactly the same error. So the defect is a pre-existing property of formation, not
something 3.8 introduced.

**The finding is therefore about CONSOLIDATION, not accuracy.** 3.8 forms a tidier index:
it merged 3.7's three separate Portland facts into one and dropped the duplicate account of
the Q&A. That is the behaviour one would ask for, and here it removed the redundancy that
had been masking a misattribution underneath. A less redundant memory is a more fragile one
when a fact is wrong, because nothing else in the index contradicts it. That is a property
worth stating in its own right and not a reason to prefer the older model.

Raw data: `kept-form-g38-per-type15-top30-ingest-<type>-s<N>.json` (32 handles, agents KEPT)
and `...-vertex38-attributed3x-r{1,2,3}-<type>-s<N>.json` (three scorings, all six types).
`knowledge-update` was formed a day earlier as the upgrade screen, under the identical
configuration, and is the same arm.

### Formation thinking level: `high` on `single-session-assistant` (2026-09-26)

The generative API takes a reasoning level, and this platform had never set one: the
request carried temperature, MIME type and schema only, so every formation ran at the
model's default. `generativeThinking` is now a per-region setting beside
`generativeTimeout`, validated at startup and refused for an unknown value, because the
API rejects one per call and the alternative is a region that starts clean and fails every
formation.

Measured first on a probe, against an extraction-shaped prompt on `gemini-3.8-flash`:
**350 thought tokens at the default, 407 at `medium`, 660 at `high`**, for the same size
answer. On a trivial prompt `high` and `medium` are indistinguishable (117 vs 124) and
`low` disables thinking entirely, so the extra effort engages only when the task is hard.

The screen is `single-session-assistant`, the arm's worst cell and the one whose failure
mechanism is characterised (details destroyed at formation time, proven by 100% coverage
and by depth moving nothing). Nothing else changed: shipped prompt, same model, same
slices, same scoring.

| | default | `high` |
|---|---|---|
| score | 60.0% (spread 0.0) | **80.0%** (spread 0.0) |
| chunks | 2,411 | 3,303 (**+37%**) |
| forming | ~12 min/question | **~37 min/question (~3x)** |

**+20.0 points, zero spread in both arms.** `cc539528`, `e9327a54` and `fea54f57` each go
0/3 to 3/3 and hold in every scoring. All three are questions this file already diagnosed
as write-side losses, so more reasoning recovers exactly the class of failure that was
characterised, which is the strongest form this evidence could take.

**It matches what the v4 prompt bought on this type (+20.0) without v4's cost elsewhere**,
because the extraction instructions did not change. v4 traded multi-hop away to buy this
cell; `high` does not, at least not on this type.

**The cost is wall clock, and it was mis-estimated twice before being measured.** The token
probe suggested ~1.9x and a partial reading suggested ~3.5x; it settled at **~3x**.
Formation is two calls per session on every `memory:form`, so this is a 3x latency increase
on the platform's highest-volume operation. **Do not size this from tokens**: thought
tokens roughly doubled while wall clock tripled, and the two do not track.

**The retry earned itself here.** `retried=2` on this run: `high` produced two stalls, each
of which would have destroyed a whole question silently under the pre-2026-09-25 harness.
Every run before this one reported `retried=0`, so this is the first live exercise of that
path rather than a proof by construction.

**NOT adopted as a default.** One type of six, at 3x latency and +37% index. But
`generativeThinking` is per-REGION, so this is deployable selectively rather than
all-or-nothing: a region or tier where write latency is tolerable can run `high` while the
default path does not. That is a product decision and this is the number it needs.

Raw data: `kept-form-g38think-per-type15-top30-ingest-single-session-assistant-s{1..5}.json`
and `...-vertex38-attributed3x-r{1,2,3}-single-session-assistant-s<N>.json`.

#### `high` on the other two large gaps (2026-09-27)

`multi-session` (65.2%) and `knowledge-update` (82.2%) were the arm's other two big
deficits against per-turn. Same treatment: only the thinking level differs.

| type | default | spread | `high` | spread | delta | chunks |
|---|---|---|---|---|---|---|
| `knowledge-update` | 82.2% | 4.4 | **98.5%** | 2.2 | **+16.3** | 2,426 -> 3,280 |
| `single-session-assistant` | 60.0% | 0.0 | 80.0% | 0.0 | **+20.0** | 2,411 -> 3,303 |
| `multi-session` | 65.2% | 2.2 | 61.5% | 2.2 | -3.7 | 2,328 -> 3,238 |

**`knowledge-update` reaches 98.5%, which is per-turn parity** (per-turn is 98.3%), on a
type that was 16 points behind. Its clean movers are `031748ae` and `07741c44`, both 0/3 to
3/3. **`07741c44` is this file's canonical example of a fully-covered formation loss**: the
sneakers question where extraction kept the plan ("take them to a cobbler") and dropped the
location ("under my bed"). Reasoning recovers it. That is the second time a characterised
write-side loss has been closed by this knob rather than by a prompt.

**`multi-session`'s -3.7 is inside both arms' 2.2 spread and should not be read as a
regression**, but the per-question detail is more interesting than the number: `6d550036`
gains cleanly ([1,1,2] to [3,3,3]) and `gpt4_d84a3211` loses cleanly (3/3 to 0/3), with one
more wobbling a single draw. One clean gain, one clean loss. This is the same type whose
last real-looking drop turned out to be one question, so the standing lesson applies: on a
15-question cell, a delta smaller than the spread is a question moving, not a trend.

**Projected arm effect, holding the other three types flat: 79.3% to 83.6%.** That
projection is explicitly the thing this file has been burned by twice (three types once
projected +4.4 against an actual +1.2), and the three unmeasured types are the two that can
only lose (`temporal-reasoning` at 100%, `single-session-user` at 89.6%) plus the noisiest
cell in the file. `multi-session` has just demonstrated that `high` can take a clean 3/3
question to 0/3, so downside on those is real rather than theoretical.

**Cost is unchanged and is still what decides adoption**: ~3x formation wall clock and
about +35% index, paid on every `memory:form`.

Raw data: `kept-form-g38think-per-type15-top30-ingest-<type>-s<N>.json` and
`...-vertex38-attributed3x-r{1,2,3}-<type>-s<N>.json`.

#### The complete `high` arm, all six types (2026-09-28)

The three remaining types, including the two that could only lose. Same isolation
throughout: only the formation thinking level differs, and **stage B is untouched**, so the
memory changed and the instrument did not (`newVertexStageB` builds its endpoints through
`ParseEndpoint`, which never carries a thinking level; only `NewRegistry` does).

| type | default | spread | `high` | spread | delta |
|---|---|---|---|---|---|
| `knowledge-update` | 82.2% | 4.4 | **98.5%** | 2.2 | **+16.3** |
| `single-session-assistant` | 60.0% | 0.0 | **80.0%** | 0.0 | **+20.0** |
| `single-session-user` | 89.6% | 2.2 | **93.3%** | 0.0 | +3.7 |
| `temporal-reasoning` | 100.0% | 0.0 | 100.0% | 0.0 | +0.0 |
| `single-session-preference` | 78.5% | 4.4 | 74.1% | 4.4 | -4.4 |
| `multi-session` | 65.2% | 2.2 | 61.5% | 2.2 | -3.7 |
| **OVERALL** | **79.3%** | | **84.6%** | | **+5.3** |

**The pure-downside types did not go down, which is what this run existed to find out.**
`temporal-reasoning` held 100.0% exactly and `single-session-user` GAINED 3.7 to 93.3% at
zero spread. The projection from three types said 83.6%; the measured six is 84.6%. This
is the first projection in this file that proved conservative rather than optimistic, and
it does not retire the rule that produced it: three types still cannot predict six, and
being wrong in the generous direction is luck, not method.

**Both negatives sit inside their own spread** (-4.4 against 4.4, -3.7 against 2.2), so
neither is distinguishable from noise. `single-session-preference` remains the cell with
the worst instability history in this file and should not be read either way without a
repeat.

**Spreads TIGHTENED almost everywhere**: 4.4 to 2.2 on `knowledge-update`, 2.2 to 0.0 on
both `multi-session`'s partner types. Four of six cells now have zero or half their former
spread. That is the quieter finding and possibly the more useful one: reasoning appears to
make formation more CONSISTENT, not merely better, and measurement noise has been the
binding constraint on every comparison in this file.

**The gap to per-turn closes from 14.1 to 8.7 points**, with two types at parity or better
(`temporal-reasoning` equal, `single-session-user` 93.3% against per-turn's 86.7%).

**The trade:** +5.3 points for **~3x formation wall clock** and **+38% index** (14,309 to
19,687 chunks), paid on every `memory:form`. Since `generativeThinking` is per-REGION this
is a deployment choice rather than all-or-nothing.

**The retry earned itself four times** across the `high` runs (`retried=` 2, 2 and 2 minus
one shared count), each a stall that would have destroyed a whole question silently under
the pre-2026-09-25 harness. Every run before `high` reported zero, so the slower path is
where that code stopped being theoretical.

Raw data: `kept-form-g38think-per-type15-top30-ingest-<type>-s<N>.json` (31 handles, agents
KEPT) and `...-vertex38-attributed3x-r{1,2,3}-<type>-s<N>.json`, all six types.

### Measured noise floor (2026-08-31)

Before reading anything into a 6-question accuracy figure, here is what the same figure
does on its own. Five repeat sweeps of the per-turn arm, identical settings, identical
input (ingest is deterministic: chunk counts were byte-identical every run), so all
variance is answer generation and judging:

| question_type | r1 | r2 | r3 | r4 | r5 | correct |
|---|---|---|---|---|---|---|
| single-session-user | Y | Y | Y | Y | Y | 5/5 |
| single-session-preference | Y | Y | Y | Y | Y | 5/5 |
| temporal-reasoning | Y | Y | Y | Y | Y | 5/5 |
| knowledge-update | Y | Y | Y | Y | Y | 5/5 |
| single-session-assistant | Y | Y | Y | Y | Y | 5/5 |
| **multi-session** | N | Y | Y | N | N | **2/5** |

Per-run aggregate: **83.3%, 100%, 100%, 83.3%, 83.3%** (mean 90.0%, 27/30).

**The noise is one question wide, and it is entirely `multi-session`.** Five of six
questions are perfectly stable; the aggregate swings only because one question is close
to a fair coin (3/7 correct across all observations, with full retrieval coverage and
all evidence threads present in the context every time). So an observed difference of
one question between two configurations means nothing on this sample, in either
direction.

Two consequences for the formation comparison above:

- The per-turn arm's 83.3% is one draw from a distribution spanning 83.3% to 100%. Its
  apparent exact reproduction of the 2026-08-26 baseline was partly luck.
- `multi-session` being wrong for both ingests is **noise, not a shared hard case**, and
  should not be cited as evidence about either.

`knowledge-update` looked like an exception and is not one. On a first reading it was
5/5 here and 6/6 across per-turn observations while failing 1/3 under formation, which
suggested a formation-specific extraction weakness in the type that leans hardest on
supersession. **Five repeat formation runs of `6a1eabeb` settled it: 4/5 correct, so 5/8
across all formation observations against 6/6 per-turn.** At those sample sizes the
difference is not distinguishable from chance, and the apparent pattern was an artifact
of which three observations happened to exist.

The mechanism behind the hypothesis fails independently, which is the more useful part.
Correct answers came back with 0, 1, and 3 supersessions, and the one wrong run had 1,
the same count as two correct runs, so **supersession firing does not predict the
verdict on this question at all**. Whatever `knowledge-update` is measuring here, it is
not whether the revision was detected.

Formation adds its own non-determinism on top of the generation and judging noise above:
the same input produced 74 to 81 chunks and 106 to 120 candidates across those five runs.
So the formation arm's noise floor is strictly wider than the per-turn floor measured
here, and the per-turn table is a **lower bound** for it.

> The stable, mechanism-confirmed result on this sample is the structured-content fix
> (`single-session-assistant`, verified by the preserved table ranking first in the
> retrieved context), not the overall accuracy figure. **A 6-question sample cannot
> resolve differences of one or two questions.** Widen the sample before reading
> anything into the number.

## How to run an experiment (2026-09-05)

The two measured facts above (the noise floor is one question wide, and accuracy is
not retrieval-limited) say that most of what is worth trying next is a change to what
the generator is handed, measured on the same ingested memory. The harness is built for
that shape of experiment: **ingest once, measure many times, and repeat before
believing a difference.**

### Ingest once, keep the agents

```sh
jennah longmemeval --config ./config.yaml --region ap-northeast-1 \
  --dataset longmemeval_s_cleaned.json --per-type 15 --topk 30 --batch 64 --workers 4 \
  --keep --out run.json
```

`--keep` leaves each question's agent in place and `--out` records what was left: the
agent id, the ingest mode, the chunk count, and the gold-evidence map each question was
scored against. That file is the handle. Without `--out` a kept run is orphaned memory
in prod with nothing naming it.

### Resume for every later experiment

```sh
jennah longmemeval --config ./config.yaml --dataset longmemeval_s_cleaned.json \
  --resume run.json --topk 30 --judge --judge-repeats 3 \
  --provider anthropic \
  --out judged-3x.json
```

**`--provider anthropic` is not optional in that command, and it is the newest way to get
a number that looks fine and is not comparable to anything here.** Since
`add-stage-b-provider` (2026-09-20) the default provider is **vertex**, chosen because
this deployment has far more Vertex quota than Anthropic quota and a default is what a
forgotten flag spends. Every figure in this file was scored by opus through the Anthropic
provider, so a run meant to extend the series has to say so. A run that does not is a
perfectly good Gemini-scored measurement and belongs in its own section, beside the
pairing that produced it.

No ingest, so an experiment costs minutes plus judge tokens instead of 1.5–2 hours and
~$1–2 of embeddings. A resumed run:

- takes the region, enterprise and ingest mode **from the file**, and refuses an
  explicit `--region`/`--enterprise` that disagrees;
- refuses `--form`, `--batch`, `--workers` and `--detect-only` before touching the data
  plane, because the ingest they describe already happened;
- checks every question id against `--dataset` first, and for per-turn entries compares
  the derived turn count against the recorded `chunks_ingested`, which is what catches a
  resume pointed at the original file instead of the cleaned one (they share ids);
- verifies each agent exists under the run's enterprise and carries the harness's own
  agent name before reading or writing it, and reports-and-skips the ones it cannot
  vouch for;
- **keeps the agents** unless `--keep=false` is passed explicitly.

Anything under Measurement is free to vary between the ingest and a resume of it:
`--topk`, `--retrieval-mode`, `--judge`, `--provider`, the models, `--judge-repeats`,
`--context`. The resumed run's own `--out` records the values it used, the provider and
both model names included, and a resume whose file was scored by the other provider says
so before it spends anything.

### Repeat three times, compare means

`--judge-repeats N` runs N independent generate-and-judge pairs per question and reports
the **mean** of the per-question fractions, per type and overall. **Three is the
convention for any configuration comparison here.** A single draw cannot distinguish a
one-question improvement from the coin-flip question the noise floor section documents,
and the per-question line prints `answer=2/3` so a wobbling question is visible rather
than rounded into a verdict. At `--judge-repeats 1` every number is exactly what this
harness reported before repeats existed.

Cost is N times the Claude spend of one judged pass, against an ingest cost an order of
magnitude larger that the resume no longer pays.

### Clean up when the experiment is done

```sh
jennah longmemeval --config ./config.yaml --dataset longmemeval_s_cleaned.json \
  --resume run.json --keep=false
```

Kept agents accumulate in the **live** database (~15k chunks per per-type-15 run at
top-30), and the results file is the only record of what was left behind. Losing the
file means the agents stay until someone sweeps `AgentName = 'longmemeval'` by hand.

### Measured: rounds vs ranked (2026-09-06)

The first experiment run this way, and a **negative result**. One ingest of 90 questions
(`--per-type 15 --topk 30 --keep`), then both context layouts scored as resumes off the
same 90 agents, each at `--judge-repeats 3`.

| Arm | Draws | Answer accuracy (mean) |
|---|---|---|
| `--context ranked` (the pre-2026-09-05 rendering) | 270 | **92.6%** |
| `--context rounds` (round expansion, session-grouped, date-ordered) | 270 | **91.5%** |

Per type, rounds minus ranked: `multi-session` 82.2 vs 86.7, `single-session-user` 88.9
vs 82.2, `single-session-preference` 91.1 vs 97.8, `temporal-reasoning` 93.3 vs 95.6,
`knowledge-update` 93.3 both, `single-session-assistant` 100.0 both.

**The difference is noise.** Paired per question: **80 of 90 questions scored identically**,
4 went up under rounds, 6 went down, for a net of 247/270 draws against 250/270. A 4-6
split among ten discordant questions is what a fair coin does. All nine questions that
moved were non-unanimous within at least one arm, which is the coin-flip signature the
noise-floor section describes, and no question failed 3/3 in one arm while passing 3/3
in the other in a way that survived a re-check: `dd2973ad` looked like the one systematic
regression (3/3 ranked, 0/3 rounds) and then answered correctly under **both** layouts on
a follow-up draw.

**What round expansion actually costs.** On `dd2973ad`, the assembled context went from
12,044 characters (ranked) to 49,909 (rounds), a **4.15x increase**, from 30 retrieved
turns to 50 rendered turns across 16 dated session blocks. The multiplier is far larger
than the turn count suggests because the partner of a retrieved user turn is usually a
long assistant reply, and the expansion is indiscriminate: the top session block of that
question is

```
Session 2 (2023/05/20 (Sat) 12:17):
  user: Hi Chat
  assistant: Hello! How can I assist you today?
```

a retrieved pleasantry expanded into a full round of nothing.

**Reading.** Rounds buys no measurable accuracy on this sample and costs roughly 4x the
generation input tokens. It is not evidence that whole rounds are the wrong idea; it is
evidence that *unconditional* expansion of every hit is, because it spends most of its
extra context on turns that carry nothing. The obvious next cut is to expand selectively
(skip rounds whose retrieved turn is short or low-scoring), and that is cheap to test now
that the ingest is reusable. **`--context` now defaults to `ranked` because of this
result.** It was specified as `rounds` before the measurement existed; leaving it there
would have made every later experiment pay ~4x the generation tokens on a hypothesis
this run disproved.

**Every number in this section is a harness and prompt result, not a platform result.**
The retrieval metrics are byte-identical across all three runs above (cover@30 96.7%,
srecall 0.981, any@30 98.9%), by construction: coverage is computed on the chunks the
query returned, before any expansion. Nothing here says anything about what Jennah
retrieved. It says only how the same retrieved memory was laid out for the generator.

### Drift check: 97.7% vs 96.7% (2026-09-06)

The new ingest reported cover@30 of 96.7% against B3's recorded 97.7% at what should be
the same configuration. Retrieval is deterministic, so that could not be judge noise, and
it was chased before anything was built on top of it. Every 90-question run in `data/`,
per type:

| question_type | R@10 | R@30 | B1@10 | B2@10 | B3@30 | 2026-09-06 @30 |
|---|---|---|---|---|---|---|
| knowledge-update | 13/15 | 15/15 | 13/15 | 13/15 | 14/**14** | 15/15 |
| multi-session | 9/15 | 13/15 | 9/15 | 10/15 | 13/15 | 13/15 |
| single-session-assistant | 14/15 | 15/15 | 14/15 | 15/15 | 15/15 | 15/15 |
| single-session-preference | 15/15 | 15/15 | 15/15 | 15/15 | 15/15 | 15/15 |
| single-session-user | 14/15 | 14/15 | 14/15 | 14/15 | 14/**14** | 14/15 |
| temporal-reasoning | 13/15 | 14/15 | 13/15 | 13/15 | 15/15 | 15/15 |
| **OVERALL** | 78/90 | 86/90 | 78/90 | 80/90 | **86/88** | **87/90** |
| `any@k` hits | 88 | 89 | 88 | 89 | 88 | 89 |

**Nothing drifted. Three known things stack:**

1. **R@30 to B3, `temporal-reasoning` 14 to 15.** The date-prefix fix (Bugs & fixes, item 1)
   changed every chunk's text and therefore its embedding, and moved one temporal question
   into the top-30. Documented at the time; the retrieval table above predates it.
2. **B3 is 86/88, not 86/90.** Its two 529 casualties were one covered `knowledge-update`
   question and the single `single-session-user` question that has never been covered.
   87/90 minus those two is exactly 86/88. Dropping an uncovered question from the
   denominator is what made 97.7% out of 96.7%.
3. **One question has never had an evidence turn in the top-30, in any run.** `any@k` is
   89/90 in every post-fix run and the miss is always `5d3d2817`.

So **96.7% is the number, and it has been stable since the date fix.** The headline above
is corrected accordingly.

**What `5d3d2817` actually is.** "What was my previous occupation?", gold "marketing
specialist at a small startup". The retriever put a turn from the correct session at
**rank 1**: `s26_t8`, "my new role as a senior marketing analyst. In my previous role at the
startup, I was responsible for...", a near-paraphrase of the question that never states the
title. The flagged evidence turn, `s26_t4`, gives the title as an aside inside a question
about Trello, so its embedding is about project-management tools. The generator answered
exactly what its context supported ("at a startup... no specific job title") and was marked
wrong. That is a genuine chunk-level KNN limitation: the answer is a clause inside a turn
about something else.

Probing the kept agent at wider depths: **uncovered at top-30, covered at top-50.** The
evidence turn sits somewhere in ranks 31 to 50. Round expansion cannot reach it (the rank-1
hit's partner is `s26_t9`), and no prompt change can. Retrieving 50 and reranking to 10 is
the mechanism that would, which makes this the one named, reproducible test case for
`add-retrieval-reranking`, on agents that are already ingested.

This took about ten minutes, almost all of it reading the per-question records the results
file now carries and probing one kept agent at three depths. Before this change it would
have been an afternoon and an ingest.

### Context assembly is a HARNESS result, not a platform result

`--context ranked` (the default) is the flat rank-ordered list this harness has always
used. `--context rounds` expands each retrieved turn to its conversational round and
renders the context grouped by session in date order; it is kept as a flag, not a
default, for the reason measured above. `--form` forces `ranked`, because formed chunks
carry no turn coordinate to expand.

Two things to hold onto when reading any number from this flag:

- **Retrieval metrics do not move.** `cover@k`, `srecall`, `any@k` and channel
  attribution are computed on the chunks the query returned, before expansion. Round
  expansion can pull in a gold evidence turn the query missed, and it is deliberately
  not credited with it.
- **A difference here is a prompt result.** It says the generator was handed the same
  memory in a better shape, not that the memory platform retrieved more. The results
  file records `context_mode` per question so the rendering is part of the recorded
  configuration rather than something inferred later.

The generation prompt is written from the question text alone. It never reads the
dataset's `question_type` or the `_abs` abstention suffix, and there is a test that two
items with identical text and opposite labels produce byte-identical prompts. Branching
on them would score higher and would be a harness win reported as a capability.

## Reproduce

```sh
# Retrieval only (fast, embeddings-only cost):
jennah longmemeval --config ./config.yaml --region ap-northeast-1 \
  --dataset longmemeval_s_cleaned.json --per-type 15 --topk 30 --batch 64 --workers 4 \
  --out results.json

# Full (retrieval + answer generation + LLM judge). --provider anthropic is what every
# number in this file was scored with, and needs ANTHROPIC_API_KEY; drop it to score with
# Gemini through Vertex for cents, which is the DEFAULT and is a separate series:
jennah longmemeval --config ./config.yaml --region ap-northeast-1 \
  --dataset longmemeval_s_cleaned.json --per-type 15 --topk 30 --batch 64 --workers 4 \
  --judge --judge-debug --provider anthropic --out results.json

# Judged, kept, and repeated: the shape any configuration comparison should use.
jennah longmemeval --config ./config.yaml --region ap-northeast-1 \
  --dataset longmemeval_s_cleaned.json --per-type 15 --topk 30 --batch 64 --workers 4 \
  --judge --judge-repeats 3 --provider anthropic --keep --out run.json

# ... then vary only the measurement, against the agents that run left behind:
jennah longmemeval --config ./config.yaml --dataset longmemeval_s_cleaned.json \
  --resume run.json --judge --judge-repeats 3 --provider anthropic \
  --context rounds --out rounds-3x.json

# ... and destroy them when finished:
jennah longmemeval --config ./config.yaml --dataset longmemeval_s_cleaned.json \
  --resume run.json --keep=false
```

Requires prod ADC that can reach the data-plane instance and a region with an `embeddingEndpoint`.
Approx. cost of the judged 90-question run **under `--provider anthropic`**: ~$5–13 in Claude
tokens; embeddings ~$1–2 (GCP). Under the default Vertex provider the judging cost is cents, which
is why it is the default; see "Scoring with Gemini 3.8 Flash instead of opus".
Wall-clock ~1.5–2 h (managed-embedding ingest dominates). A `--resume` of that run is
minutes plus judge tokens, times `--judge-repeats`.

## Raw data

Per-run `--out` JSON in [`data/`](./data/):

| File | Run |
|---|---|
| `retrieval-top10-lenient.json` | stratified 90, top-10, lenient `any@k` (the metric-artifact run) |
| `retrieval-top10-strict.json` | stratified 90, top-10, strict `cover@k` |
| `retrieval-top30-strict.json` | stratified 90, top-30, strict `cover@k` |
| `answers-top10-datebug.json` | B1 — judged, top-10, before the date fix (temporal 0%) |
| `answers-top10-datefixed.json` | B2 — judged, top-10, date fixed |
| `answers-top30-final.json` | B3 — judged, top-30, date fixed + prompt polish (final) |
| `turn-per-type1-top10-judged.json` | per-turn arm of the 2026-08-26 formation comparison (no chunk counts: predates the instrumentation) |
| `form-per-type1-top10-judged.json` | formation arm, 2026-08-26 (no chunk counts) |
| `turn-per-type1-top10-counted.json` | per-turn arm re-run 2026-08-31, with `total_chunks_ingested` |
| `form-per-type1-top10-structure.json` | formation arm 2026-08-31, with structure preservation |
| `kept-per-type15-top30-ingest.json` | **2026-09-06 ingest, agents KEPT and still live.** 90 questions, top-30, 44,842 chunks. This file is the resume handle for those agents: `--resume` it rather than re-ingesting |
| `kept-per-type15-top30-rounds-3x.json` | rounds arm, 3 draws, resumed off the file above |
| `kept-per-type15-top30-ranked-3x.json` | ranked arm, 3 draws, same agents. **The per-turn side of the 90-question formation comparison** |
| `kept-form-per-type15-top30-ingest-<type>.json` | **2026-09-07 formation ingest, agents KEPT and still live.** Six files, one per question type, 90 questions and 7,374 chunks in total. Each is the resume handle for its type's agents |
| `kept-form-per-type15-top30-judged3x-<type>.json` | formation arm scored, 3 draws, resumed off the six files above |
| `kept-form38-per-type15-top30-ingest-knowledge-update-s<1..5>.json` | the gemini-3.8-flash extraction-model check, five 3-question slices, and the matching `...-judged3x-...-s<N>.json`. A dead end (68.9% against 3.7 flash's 75.6%); destroy per slice when done |
| `kept-form-v2-per-type15-top30-ingest-<type>.json` | **2026-09-08, the assistant-output fix.** `single-session-assistant` (target) and `single-session-user` (control), re-formed under the corrected extraction prompt, agents KEPT; scores in the matching `...-judged3x-<type>.json` |
| `kept-form-per-type15-top30-history3x-<type>.json` | **2026-09-09, `--context history`.** The same six formation ingests re-scored with the superseded block, 3 draws. Read-side only, no re-ingest; pairs question-for-question with `...-judged3x-<type>.json` |
| `kept-form-v3-per-type15-top30-ingest-<type>-s<N>.json` | **2026-09-13, the source-reference re-ingest, agents KEPT and still live.** 90 questions, 12,054 chunks, carrying BOTH the assistant-output prompt fix and `jennah.source_step` / `jennah.source_turns`. THIRTY slice handles (five per type) plus `knowledge-update-s2b`, not six per-type files: this machine's low-memory watchdog killed the per-type attempt twice, and `--out` is written only when an invocation finishes, so the invocation is the checkpoint |
| `kept-form-v3-per-type15-top30-<mode>3x-<slice>.json` | the v3 arm scored three ways at 3 draws, `ranked` / `history` / `source`, one file per slice per mode |
| `kept-form-v3-per-type15-top30-source3x-clip600-<slice>.json` | **2026-09-14**, the same agents in `source` mode with every expanded turn clipped to 600 characters (`source_clip_chars: 600` recorded). The comparison arm for the volume hypothesis; saved preference, forfeited the assistant type |
| `kept-form-v3-per-type15-top30-source3x-control-<slice>.json` | **2026-09-19**, the opus `source` control that the Anthropic quota killed at 13 of 31 slices. 37 questions, kept because it is the evidence that a current binary's `source` reproduces the CLIPPED arm question for question |
| `kept-form-v3-per-type15-top30-attributed3x-<slice>.json` | 2026-09-19, the opus `attributed` arm from the same blocked batch: 36 questions, paired with the control above. Superseded by the Gemini-scored pair below, kept as the partial it is |
| `kept-form-v3-per-type15-top30-vertex38-floor-r{1,2,3}-single-session-assistant-s<N>.json` | **2026-09-20**, the Gemini 3.8 Flash pairing's noise floor: three identical scorings of one type, 18/45 every time |
| `kept-form-v3-per-type15-top30-vertex38-source3x-<slice>.json` | **2026-09-20**, the Gemini-scored `source` control over all 90 questions. Doubles as the cross-type judge-agreement run against `...-source3x-clip600-<slice>.json` |
| `kept-form-v3-per-type15-top30-vertex38-attributed3x-<slice>.json` | **2026-09-20**, the `attributed` arm, same pairing and same batch as the control above. The gate's measurement: +8 draws over the 55 questions it touched |
| `kept-form-v3-per-type15-top30-vertex38-combined3x-<slice>.json` | **2026-09-20**, the `combined` arm (gated sources + superseded block), same pairing. No detectable effect against `attributed`: -4 draws, half of them on byte-identical contexts |
| `kept-per-type15-top30-vertex38-ranked3x.json` | **2026-09-22**, the PER-TURN arm under the Gemini pairing, resumed off the 2026-09-06 ingest. 250/270 (92.6%), the same total as opus on 79/90 question agreement. The Gemini-scored counterpart the formation arms had no partner for |
| `kept-per-type15-top30-vertex38-ranked3x-pref-r{1,2,3}.json` | **2026-09-22**, three repeats of `single-session-preference` on the per-turn arm. 86.7 / 82.2 / 86.7 against the published 82.2%: the cell is stable |
| `kept-form-v3-per-type15-top30-vertex38-attributed3x-pref-r{1,2,3}-s{1..5}.json` | **2026-09-22**, the same three repeats on the formation `attributed` arm, five slices each. 68.9 / 71.1 / 73.3 against the published 80.0%: the cell is NOT stable, and it takes the arm's overall from 81.1% to 80.0% |
| `kept-per-type15-top30-vertex38-ranked3x-<type>-r{1,2,3}.json` | **2026-09-22**, three repeats of the OTHER FIVE types on the per-turn arm, 15 files. Arm overall over four scorings: 93.3%, spread 1.1 |
| `kept-form-v3-per-type15-top30-vertex38-attributed3x-<type>-r{1,2,3}-s<N>.json` | **2026-09-22**, the same on the formation `attributed` arm, 78 files (26 slices x 3). Arm overall over four scorings: 80.4%, spread 1.9; `single-session-assistant` is 53.3% in all four |

> **Why the formation ingest is six files.** `--out` is written only when a run finishes
> and the per-question line does not print the agent id, so one crash late in a
> 10-hour kept run would leave formed agents in prod with their evidence maps
> unrecoverable (for formation those maps exist only in the receipts). Running
> `--types <type> --per-type 15` six times makes the same 90-question selection while
> checkpointing after each type. A restart skips any type whose file already exists.

> **Both arms' agents are deliberately still in the live database** (as of 2026-09-13):
> 90 per-turn from `kept-per-type15-top30-ingest.json`, and 90 formation across the
> **thirty** `kept-form-v3-...-ingest-<type>-s<N>.json` slice handles plus
> `knowledge-update-s2b`. Thirty rather than six because this machine's low-memory
> watchdog kills long ingests and `--out` is written only when an invocation finishes,
> so the invocation is the checkpoint. They are kept because the follow-ups this result
> motivates (per-type gating of `history` and `source`) re-score the same memory for
> free. Destroy an arm with `--resume <its handle file> --keep=false`.
>
> **The 2026-09-07 formation arm and both `kept-form-v2-...` agents were destroyed
> 2026-09-13**, 120 workspaces in total, after the v3 writeup landed. Their handle files
> are kept in `benchmarks/data/` because they still document what those runs measured;
> the files no longer name anything live.
>
> Those handle files are the only things naming a kept agent; if one is lost, its agents
> can be found by sweeping `AgentName = 'longmemeval'`, or recovered from the run log's
> `agentId=` traces, which carry the ids even though the per-question output line does
> not print them.
>
> To remove a single orphaned agent left by an interrupted ingest, do NOT hand-write
> `DELETE FROM AgentInstances`: `store.DestroyAgent` spans two databases, hard-deleting
> the data-plane row so its cascade fires and *tombstoning* the control-plane
> `AgentDirectory` row. Deleting only the data-plane row leaves a live directory row
> naming an agent that no longer exists.
