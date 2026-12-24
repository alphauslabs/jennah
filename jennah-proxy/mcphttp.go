package main

// The remote MCP endpoint (rebuild-mcp-surface): `/mcp`, serving the one
// MCP surface (internal/mcpsurface) over streamable HTTP to hosted agent runtimes,
// and to `jnh mcp`, which relays a local host's stdio here.
//
// STATELESS, so any instance answers any request and a deploy loses nothing a host
// relies on: every request builds its own server, bound to the configuration in
// its query string and the credential in its header, and drops both when it
// returns. Nothing a host needs is held here between requests; a submitted
// formation's state lives in the platform.
//
// THE WRITE TARGET IS THE URL. `memory` (where remembering writes) and the
// approval policy are what a human wrote into the host's configuration, as the
// flags are for stdio; no tool can express them. Reads are bounded by the
// credential, server-side, as for any API call.

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	approvalpb "github.com/alphauslabs/jennah-sdk-go/jennah/approval/v1"
	authpb "github.com/alphauslabs/jennah-sdk-go/jennah/auth/v1"
	"github.com/alphauslabs/jennah/pkg/authz"
	"github.com/alphauslabs/jennah/pkg/mcpsurface"
	"github.com/alphauslabs/jennah/pkg/token"
	"github.com/golang/glog"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

const (
	// mcpPath is the endpoint, and mcpPathPrefix the old per-workspace form,
	// which now answers with a pointer to it.
	mcpPath       = "/mcp"
	mcpPathPrefix = "/mcp/"
	// mcpMaxBody bounds one request. A conversation submitted for formation is
	// the largest thing a tool call carries, and the platform bounds that well
	// below this; anything larger is refused before it is parsed.
	mcpMaxBody = 4 << 20
	// maxApprovalTTL bounds a configured approval lifetime. The platform has its
	// own bound and refuses beyond it; this one only stops a typo (an extra zero)
	// from reaching it as a request.
	maxApprovalTTL = 30 * 24 * time.Hour
)

// mcpHandler serves `/mcp`.
type mcpHandler struct {
	conn                grpc.ClientConnInterface
	version             string
	enableManagedAgents bool
	oauthEnabled        bool
	publicBaseURL       string
	// logf receives one line per request. A field so a test can capture it.
	logf func(format string, args ...any)
}

func (h *mcpHandler) wwwAuthenticate(r *http.Request) string {
	if !h.oauthEnabled {
		return `Bearer realm="jennah"`
	}
	metaURL := resolvePublicBaseURL(h.publicBaseURL, r) + oauthProtectedResourceMCPPath
	return fmt.Sprintf(`Bearer realm="jennah", resource_metadata=%q`, metaURL)
}

func newMCPHandler(conn grpc.ClientConnInterface, version string) *mcpHandler {
	return &mcpHandler{conn: conn, version: version, logf: glog.Infof}
}

func (h *mcpHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	start := time.Now()
	rec := &statusRecorder{ResponseWriter: w, status: http.StatusOK}
	var memory, method, tool string
	defer func() {
		// Never the credential, the arguments or the results: a tool call carries a
		// user's conversation, and an approval carries what it asks for.
		h.logf("mcp: memory=%q method=%q tool=%q status=%d latency=%v",
			memory, method, tool, rec.status, time.Since(start).Round(time.Millisecond))
	}()

	if r.URL.Path != mcpPath {
		old := strings.TrimPrefix(r.URL.Path, mcpPathPrefix)
		if old != "" && !strings.Contains(old, "/") && authz.IsValidAgentID(old) {
			mcpRefuse(rec, http.StatusNotFound, fmt.Sprintf("Not found. The MCP endpoint is now /mcp; to remember into %s, use /mcp?memory=%s.", old, old))
			return
		}
		mcpRefuse(rec, http.StatusNotFound, "Not found. The MCP endpoint is /mcp.")
		return
	}
	memory = r.URL.Query().Get("memory")
	// Hosted runtimes do not send an Origin; browsers do. This endpoint is not for
	// browsers, and refusing them is what keeps a page from driving it with a
	// credential the browser holds.
	if r.Header.Get("Origin") != "" {
		mcpRefuse(rec, http.StatusForbidden, "The MCP endpoint does not serve browser requests.")
		return
	}
	bearer, ok := bearerOf(r)
	if !ok {
		rec.Header().Set("WWW-Authenticate", h.wwwAuthenticate(r))
		mcpRefuse(rec, http.StatusUnauthorized,
			"A bearer credential is required: send Authorization: Bearer <API key or OAuth token>.")
		return
	}
	backend := newMCPBackend(h.conn, bearer)
	var cfg mcpsurface.Config
	var err error
	if strings.HasPrefix(bearer, token.OAuthAccessPrefix) {
		who, werr := backend.WhoAmI(r.Context())
		if werr != nil {
			if status.Code(werr) == codes.Unauthenticated {
				rec.Header().Set("WWW-Authenticate", h.wwwAuthenticate(r))
				mcpRefuse(rec, http.StatusUnauthorized, "The OAuth access token is invalid, expired, or revoked.")
				return
			}
			mcpRefuse(rec, http.StatusServiceUnavailable, "Could not verify the OAuth grant.")
			return
		}
		grant := who.GetOauthGrant()
		if grant == nil {
			rec.Header().Set("WWW-Authenticate", h.wwwAuthenticate(r))
			mcpRefuse(rec, http.StatusUnauthorized, "The OAuth grant could not be resolved.")
			return
		}
		cfg = oauthGrantMCPConfig(grant)
		if conflictErr := checkOAuthQueryConflict(r.URL.Query(), cfg); conflictErr != nil {
			mcpRefuse(rec, http.StatusForbidden, conflictErr.Error())
			return
		}
		memory = cfg.Memory
	} else {
		cfg, err = mcpConfigOf(r.URL.Query())
		if err != nil {
			mcpRefuse(rec, http.StatusBadRequest, err.Error())
			return
		}
	}
	cfg.IncludeManagedAgents = h.enableManagedAgents

	// Read the body once, bounded, so the request can be logged by method and tool
	// without logging anything it carries, and handed on unchanged.
	if r.Body != nil {
		body, err := io.ReadAll(http.MaxBytesReader(rec, r.Body, mcpMaxBody))
		if err != nil {
			var tooBig *http.MaxBytesError
			if errors.As(err, &tooBig) {
				mcpRefuse(rec, http.StatusRequestEntityTooLarge, fmt.Sprintf("The request exceeds %d bytes.", mcpMaxBody))
				return
			}
			mcpRefuse(rec, http.StatusBadRequest, "The request body could not be read.")
			return
		}
		method, tool = rpcNames(body)
		r.Body = io.NopCloser(bytes.NewReader(body))
	}

	opts := mcpsurface.Options{
		Version:    h.version,
		CheckReach: true,
		Report:     func(s string) { glog.Warningf("mcp: memory=%q: %s", memory, s) },
	}
	mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server {
		return mcpsurface.NewServer(cfg, backend, opts)
	}, &mcp.StreamableHTTPOptions{Stateless: true, JSONResponse: true}).ServeHTTP(rec, r)
}

// bearerOf extracts the bearer credential. Any credential is forwarded as it is;
// the platform decides whether it is valid, exactly as for the REST API.
func bearerOf(r *http.Request) (string, bool) {
	f := strings.Fields(r.Header.Get("Authorization"))
	if len(f) != 2 || !strings.EqualFold(f[0], "Bearer") || f[1] == "" {
		return "", false
	}
	return f[1], true
}

// mcpConfigOf builds the surface's configuration from the URL's query: the
// memory scope remembering writes to, and the approval policy. An unknown
// parameter is refused rather than ignored, so a misspelled `aprover=` is an
// error at connection instead of a server that silently publishes no approval
// tool.
func mcpConfigOf(q url.Values) (mcpsurface.Config, error) {
	cfg := mcpsurface.Config{}
	for k := range q {
		switch k {
		case "memory", "approver", "quorum", "approval_ttl":
		default:
			return cfg, fmt.Errorf("Unknown query parameter %q. The MCP endpoint accepts memory, approver, quorum and approval_ttl.", k)
		}
	}
	if len(q["memory"]) > 1 {
		return cfg, errors.New("memory names one scope; give it once.")
	}
	cfg.Memory = strings.TrimSpace(q.Get("memory"))
	for _, a := range q["approver"] {
		for _, one := range strings.Split(a, ",") {
			if one = strings.TrimSpace(one); one != "" {
				cfg.Approvers = append(cfg.Approvers, one)
			}
		}
	}
	switch strings.ToLower(q.Get("quorum")) {
	case "", "any":
		cfg.Quorum = approvalpb.Quorum_QUORUM_ANY_ONE
	case "all":
		cfg.Quorum = approvalpb.Quorum_QUORUM_ALL
	default:
		return cfg, fmt.Errorf("quorum %q is not supported; use any or all.", q.Get("quorum"))
	}
	if v := q.Get("approval_ttl"); v != "" {
		d, err := time.ParseDuration(v)
		if err != nil || d <= 0 || d > maxApprovalTTL {
			return cfg, fmt.Errorf("approval_ttl %q is not a duration between 1s and %v, such as 2h.", v, maxApprovalTTL)
		}
		cfg.ApprovalTTL = d
	}
	if (q.Has("quorum") || q.Has("approval_ttl")) && len(cfg.Approvers) == 0 {
		return cfg, errors.New("quorum and approval_ttl configure approvals, which need at least one approver.")
	}
	return cfg, cfg.Validate()
}

func oauthGrantMCPConfig(g *authpb.OAuthGrant) mcpsurface.Config {
	cfg := mcpsurface.Config{
		Memory:    strings.TrimSpace(g.GetMemoryScope()),
		Approvers: append([]string(nil), g.GetApprovers()...),
	}
	switch strings.ToLower(g.GetQuorum()) {
	case "all":
		cfg.Quorum = approvalpb.Quorum_QUORUM_ALL
	default:
		cfg.Quorum = approvalpb.Quorum_QUORUM_ANY_ONE
	}
	if secs := g.GetApprovalTtlSeconds(); secs > 0 {
		cfg.ApprovalTTL = time.Duration(secs) * time.Second
	}
	return cfg
}

// checkOAuthQueryConflict refuses query parameters that conflict with the write
// targets pinned on an OAuth grant.
func checkOAuthQueryConflict(q url.Values, pinned mcpsurface.Config) error {
	if len(q) == 0 {
		return nil
	}
	for k := range q {
		switch k {
		case "memory", "approver", "quorum", "approval_ttl":
		default:
			return fmt.Errorf("Unknown query parameter %q.", k)
		}
	}
	if q.Has("memory") {
		if strings.TrimSpace(q.Get("memory")) != pinned.Memory {
			return errors.New("Query parameter memory conflicts with the OAuth grant's pinned memory scope.")
		}
	}
	if q.Has("approver") {
		var reqApprovers []string
		for _, a := range q["approver"] {
			for _, one := range strings.Split(a, ",") {
				if one = strings.ToLower(strings.TrimSpace(one)); one != "" {
					reqApprovers = append(reqApprovers, one)
				}
			}
		}
		if len(reqApprovers) != len(pinned.Approvers) {
			return errors.New("Query parameter approver conflicts with the OAuth grant's pinned approvers.")
		}
		pinnedSet := make(map[string]bool, len(pinned.Approvers))
		for _, a := range pinned.Approvers {
			pinnedSet[strings.ToLower(strings.TrimSpace(a))] = true
		}
		for _, a := range reqApprovers {
			if !pinnedSet[a] {
				return errors.New("Query parameter approver conflicts with the OAuth grant's pinned approvers.")
			}
		}
	}
	if q.Has("quorum") {
		want := "any"
		if pinned.Quorum == approvalpb.Quorum_QUORUM_ALL {
			want = "all"
		}
		if len(pinned.Approvers) == 0 || strings.ToLower(strings.TrimSpace(q.Get("quorum"))) != want {
			return errors.New("Query parameter quorum conflicts with the OAuth grant's pinned quorum.")
		}
	}
	if q.Has("approval_ttl") {
		d, err := time.ParseDuration(q.Get("approval_ttl"))
		if err != nil || len(pinned.Approvers) == 0 || d != pinned.ApprovalTTL {
			return errors.New("Query parameter approval_ttl conflicts with the OAuth grant's pinned approval_ttl.")
		}
	}
	return nil
}

// rpcNames reads a JSON-RPC message's method, and the tool name when it is a tool
// call, for the request log. Nothing else in the body is read.
func rpcNames(body []byte) (method, tool string) {
	var m struct {
		Method string `json:"method"`
		Params struct {
			Name string `json:"name"`
		} `json:"params"`
	}
	if json.Unmarshal(body, &m) != nil {
		return "", ""
	}
	if m.Method == "tools/call" {
		tool = m.Params.Name
	}
	return m.Method, tool
}

func mcpRefuse(w http.ResponseWriter, code int, msg string) {
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.WriteHeader(code)
	_, _ = io.WriteString(w, msg+"\n")
}

// statusRecorder keeps the status a handler wrote, for the request log.
type statusRecorder struct {
	http.ResponseWriter
	status int
}

func (s *statusRecorder) WriteHeader(code int) {
	s.status = code
	s.ResponseWriter.WriteHeader(code)
}

func (s *statusRecorder) Flush() {
	if f, ok := s.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}
