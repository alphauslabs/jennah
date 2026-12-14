package subcmds

import (
	"context"
	"regexp"
	"strings"

	"github.com/alphauslabs/jennah/pkg/agentstore"
)

// An EXPERIMENT, not a platform behaviour, and it lives in the harness for that
// reason (add-retrieval-reranking, task 5.3).
//
// The first reranking measurement scored WORSE than plain retrieval on cover@10
// (84.4% against 88.9%), and one explanation had nothing to do with reranking: this
// harness ingests every turn as `[2023/05/24 (Wed) 08:18] user: <content>`, so every
// record the reranker scored opened with a bracketed timestamp and a role label.
// That prefix is how the BENCHMARK stores turns, not something the platform
// requires of a caller, and a relevance model given 50 records that all begin the
// same way may be scoring the wrapper as much as the content.
//
// Stripping it is therefore a question about the measurement rather than a change
// to the product: if the number moves, the negative result was partly an artifact
// of the corpus and has to be reported as such. If it does not, the negative is
// about reranking and is safe to record. Either way the store's behaviour is
// unchanged, and nothing here ships in the stage.

// lmeDatePrefixRe matches the leading `[<session date>] ` renderTurn writes.
var lmeDatePrefixRe = regexp.MustCompile(`^\[[^\]]*\]\s*`)

// lmeRolePrefixRe matches the leading `user: ` / `assistant: ` that follows it.
var lmeRolePrefixRe = regexp.MustCompile(`^[A-Za-z]+:\s*`)

// Strip modes for --rerank-strip.
const (
	stripNone = "none"
	stripDate = "date"
	stripBoth = "date+role"
)

// stripReranker wraps a Reranker and removes the harness's own prefix from each
// record before scoring. It changes ONLY what the reranker is shown: the ids, the
// order of the records sent, and every scored result that comes back are the
// store's own, so the comparison stays paired against the unstripped run.
type stripReranker struct {
	inner agentstore.Reranker
	mode  string
}

func (s stripReranker) Rerank(ctx context.Context, dbPath, query string, recs []agentstore.RerankRecord) ([]agentstore.RerankScore, error) {
	if s.mode == stripNone {
		return s.inner.Rerank(ctx, dbPath, query, recs)
	}
	out := make([]agentstore.RerankRecord, 0, len(recs))
	for _, r := range recs {
		out = append(out, agentstore.RerankRecord{ID: r.ID, Content: stripLmePrefix(r.Content, s.mode)})
	}
	return s.inner.Rerank(ctx, dbPath, query, out)
}

// stripLmePrefix removes the harness's rendering prefix from one chunk's content.
func stripLmePrefix(content, mode string) string {
	s := lmeDatePrefixRe.ReplaceAllString(content, "")
	if mode == stripBoth {
		s = lmeRolePrefixRe.ReplaceAllString(s, "")
	}
	return strings.TrimSpace(s)
}
