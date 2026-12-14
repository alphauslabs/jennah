// Package reranker is the Vertex AI Ranking API client behind the semantic
// section's optional reranking stage (add-retrieval-reranking).
//
// WHY THE RANKING API AND NOT A GEMINI PROMPT. A generative reranker returns an
// ordering embedded in prose, which has to be parsed back out and can malform,
// drop ids, or invent them. The Ranking API is a purpose-built scorer that returns
// a score per record. The cost of preferring it is a second outbound service
// (`discoveryengine`, with its own enablement, IAM and quota); the cost of the
// alternative is a worse mechanism on a read path, which is not a trade this
// platform should make.
//
// RESIDENCY. The API publishes a `global` ranking config and no regional one
// (reconfirmed 2026-09-06), so a compliant configuration here is a declared global
// one. That is the same posture generative inference already has: the platform's
// rule is that the endpoint is CONFIGURED per region with its location DECLARED,
// refusing where unset and never borrowing another region's, and `global` is an
// explicitly permitted declaration rather than a way around the rule. It is not a
// guarantee of in-region processing and this package does not pretend otherwise.
package reranker

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/alphauslabs/jennah/pkg/agentstore"
	"golang.org/x/oauth2/google"
)

// maxRecordsPerRequest is the Ranking API's documented ceiling. The stage's
// candidate depth is far below it, so this is a guard against a future depth
// change silently truncating a request rather than a limit anyone reaches today.
const maxRecordsPerRequest = 1000

// ErrNoEndpointInRegion is returned when the workspace's region has no reranking
// endpoint configured. Reranking is UNAVAILABLE there, and that is the designed
// outcome rather than a fault, on exactly the terms cognition.ErrNoModelInRegion
// describes for formation: the alternative is sending a region-pinned workspace's
// chunk content somewhere nobody configured.
//
// It is deliberately not an "unimplemented": reranking is implemented, and the
// same request against a workspace in a configured region succeeds.
var ErrNoEndpointInRegion = fmt.Errorf("reranker: no reranking endpoint configured for this region")

// Config is one region's reranking configuration, already validated by
// app.ValidateRerankerEndpoints.
type Config struct {
	// DBPath is the region's data-plane database path. It is the key QueryMemory
	// has in hand, which is why the resolver is keyed on it rather than on a region
	// id.
	DBPath string
	// Endpoint is the ranking config path,
	// projects/P/locations/L/rankingConfigs/C, with the leading host optional.
	Endpoint string
	// Model is the ranking model, e.g. semantic-ranker-default-004.
	Model string
}

// rankingConfigRe matches the configured ranking config path. Strict about the
// whole path for the reason cognition.ParseEndpoint is: a path that nearly matches
// is a typo, and a wrong location segment is the one that exports data.
var rankingConfigRe = regexp.MustCompile(`^(?://[^/]+/)?projects/([^/]+)/locations/([^/]+)/rankingConfigs/([^/]+)$`)

// endpoint is a parsed ranking config.
type endpoint struct {
	project  string
	location string
	config   string
	model    string
}

// url is the rank URL for this endpoint. The host is unprefixed for the global
// location and region-prefixed otherwise, matching how every other Google API
// keeps a regional call in its region.
func (e endpoint) url() string {
	host := "discoveryengine.googleapis.com"
	if e.location != "global" {
		host = e.location + "-" + host
	}
	return fmt.Sprintf("https://%s/v1/projects/%s/locations/%s/rankingConfigs/%s:rank",
		host, e.project, e.location, e.config)
}

// Reranker implements agentstore.Reranker over the Ranking API.
//
// It resolves per data-plane database and has NO default and NO fallback, which is
// the same absence cognition.Registry is built around: a resolver that answered an
// unconfigured region with some other region's endpoint would be indistinguishable
// from a working one in every test that did not check which region answered, and
// the damage leaves no trace in the returned ranking.
type Reranker struct {
	byDB   map[string]endpoint
	client *http.Client
}

var _ agentstore.Reranker = (*Reranker)(nil)

// New builds a reranker over the configured regions. A region with an empty
// endpoint is OMITTED rather than rejected: not configuring one is how an operator
// says reranking is unavailable there. A malformed endpoint IS rejected, because
// that is a typo, and treating it as "unavailable" would turn a broken config into
// a quiet feature outage.
func New(ctx context.Context, cfgs []Config) (*Reranker, error) {
	r := &Reranker{byDB: map[string]endpoint{}}
	sorted := append([]Config(nil), cfgs...)
	sort.Slice(sorted, func(i, j int) bool { return sorted[i].DBPath < sorted[j].DBPath })
	for _, c := range sorted {
		if strings.TrimSpace(c.Endpoint) == "" {
			continue
		}
		m := rankingConfigRe.FindStringSubmatch(strings.TrimSpace(c.Endpoint))
		if m == nil {
			return nil, fmt.Errorf("reranker: %q is not a ranking config path "+
				"(want //discoveryengine.googleapis.com/projects/P/locations/L/rankingConfigs/C)", c.Endpoint)
		}
		r.byDB[c.DBPath] = endpoint{project: m[1], location: m[2], config: m[3], model: c.Model}
	}
	if len(r.byDB) == 0 {
		return r, nil
	}
	// One authenticated client for the process. Built here rather than per request
	// so a missing credential fails at startup, where it costs a second, instead of
	// on the first caller who opts into reranking.
	client, err := google.DefaultClient(ctx, "https://www.googleapis.com/auth/cloud-platform")
	if err != nil {
		return nil, fmt.Errorf("reranker: credentials: %w", err)
	}
	client.Timeout = 30 * time.Second
	r.client = client
	return r, nil
}

// Configured reports whether any region can rerank.
func (r *Reranker) Configured() bool { return r != nil && len(r.byDB) > 0 }

// rankRequest is the Ranking API request body.
type rankRequest struct {
	Model                         string       `json:"model,omitempty"`
	Query                         string       `json:"query"`
	Records                       []rankRecord `json:"records"`
	IgnoreRecordDetailsInResponse bool         `json:"ignoreRecordDetailsInResponse"`
}

type rankRecord struct {
	ID      string `json:"id"`
	Content string `json:"content"`
}

type rankResponse struct {
	Records []struct {
		ID    string  `json:"id"`
		Score float64 `json:"score"`
	} `json:"records"`
}

// Rerank scores recs against query for the data plane at dbPath.
func (r *Reranker) Rerank(ctx context.Context, dbPath, query string, recs []agentstore.RerankRecord) ([]agentstore.RerankScore, error) {
	ep, ok := r.byDB[dbPath]
	if !ok {
		return nil, ErrNoEndpointInRegion
	}
	if len(recs) > maxRecordsPerRequest {
		return nil, fmt.Errorf("reranker: %d records exceeds the API's limit of %d", len(recs), maxRecordsPerRequest)
	}

	// The record ids handed to the API are POSITIONAL, not the caller's ids.
	//
	// The store's ids are scope-qualified chunk ids containing a NUL separator and
	// whatever a caller named their chunk, none of which an external API has any
	// reason to accept or echo back intact. Indices are unambiguous, cannot collide,
	// and keep chunk naming inside the platform. The mapping back is this slice.
	body := rankRequest{Model: ep.model, Query: query, Records: make([]rankRecord, 0, len(recs))}
	truncated := make([]bool, len(recs))
	for i, rec := range recs {
		content, cut := truncateForRanking(rec.Content)
		truncated[i] = cut
		body.Records = append(body.Records, rankRecord{ID: fmt.Sprintf("%d", i), Content: content})
	}

	buf, err := json.Marshal(body)
	if err != nil {
		return nil, fmt.Errorf("reranker: encode request: %w", err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, ep.url(), bytes.NewReader(buf))
	if err != nil {
		return nil, fmt.Errorf("reranker: build request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	// The quota and enablement project, taken from the ranking config's own path.
	//
	// WITHOUT IT A USER CREDENTIAL FAILS, and it fails misleadingly. A user
	// credential carries no project of its own, so Google checks API enablement and
	// bills quota against the credential's client project rather than against the
	// project in the URL. The resulting 403 says SERVICE_DISABLED and names
	// `consumer: projects/<this project>`, which is the resource path echoed back,
	// not the consumer it actually checked. Enabling the API on the project in the
	// path therefore changes nothing and looks like a propagation delay.
	//
	// A service account resolves its own project and would not need this, so the
	// failure appears only where the branch measurement runs: locally, under ADC.
	// Setting it explicitly is correct in both cases, since the project whose
	// ranking config is being used is the project that should be billed for it.
	req.Header.Set("X-Goog-User-Project", ep.project)
	resp, err := r.client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("reranker: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		var msg bytes.Buffer
		_, _ = msg.ReadFrom(http.MaxBytesReader(nil, resp.Body, 4096))
		return nil, fmt.Errorf("reranker: %s: %s", resp.Status, strings.TrimSpace(msg.String()))
	}
	var out rankResponse
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return nil, fmt.Errorf("reranker: decode response: %w", err)
	}

	scores := make([]agentstore.RerankScore, 0, len(out.Records))
	for _, rec := range out.Records {
		var idx int
		if _, err := fmt.Sscanf(rec.ID, "%d", &idx); err != nil || idx < 0 || idx >= len(recs) {
			return nil, fmt.Errorf("reranker: response names record %q, which was not sent", rec.ID)
		}
		scores = append(scores, agentstore.RerankScore{
			ID:        recs[idx].ID,
			Score:     rec.Score,
			Truncated: truncated[idx],
		})
	}
	return scores, nil
}

// rankingTokenBudget is the -004 models' per-record limit. The -003 and -002
// models take half of it; the platform defaults to -004 precisely so this is the
// number that applies.
const rankingTokenBudget = 1024

// charsPerToken is the conservative characters-per-token ratio used to decide
// whether a record will be truncated by the API.
//
// AN ESTIMATE, AND DELIBERATELY A CONSERVATIVE ONE. The API tokenizes with its own
// model and this package does not have that tokenizer, so the honest options were
// to guess low or to report nothing. Guessing low means some records are reported
// as truncated that were not, which overstates a caveat; guessing high would mean
// silently under-reporting real truncation, which is the failure this field exists
// to prevent. The asymmetry decides it.
const charsPerToken = 3

// truncateForRanking cuts content to what the ranking model will actually read and
// reports whether anything was lost.
//
// The API truncates over-long records on its own, so this does not change WHAT is
// ranked. It exists to make the truncation observable: cutting here means the
// platform knows it happened, and the caller is told on the result rather than
// receiving a score computed on a prefix with nothing to indicate it.
func truncateForRanking(content string) (string, bool) {
	const budget = rankingTokenBudget * charsPerToken
	if len(content) <= budget {
		return content, false
	}
	// Cut on a rune boundary so the API is never sent a partial UTF-8 sequence.
	cut := budget
	for cut > 0 && !utf8Start(content[cut]) {
		cut--
	}
	return content[:cut], true
}

// utf8Start reports whether b begins a UTF-8 rune (not a continuation byte).
func utf8Start(b byte) bool { return b&0xC0 != 0x80 }

// Regions reports how many regions have a reranking endpoint, for the startup log.
func (r *Reranker) Regions() int {
	if r == nil {
		return 0
	}
	return len(r.byDB)
}
