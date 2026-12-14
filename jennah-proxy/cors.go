package main

import (
	"net/http"
	"net/url"
	"strings"
)

// withCORS wraps h with CORS handling for browser SPAs on a different origin
// than the proxy. Loopback origins (127.0.0.1/localhost/::1, any port/scheme)
// are always allowed for local dev; extraOrigins is a comma-separated list of
// additional exact origins (e.g. a hosted frontend). It answers preflight
// OPTIONS and echoes an allowed request's Origin.
//
// The API authenticates via a Bearer token the caller already holds (not
// cookies), so requests are not credentialed; we never set
// Access-Control-Allow-Credentials and only ever echo a specific, matched
// Origin rather than "*".
func withCORS(h http.Handler, extraOrigins string) http.Handler {
	allowed := map[string]bool{}
	for _, o := range strings.Split(extraOrigins, ",") {
		if o = strings.TrimSpace(o); o != "" {
			allowed[o] = true
		}
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// The MCP endpoint is not for browsers and is never offered to one: no CORS
		// headers, and no preflight answered on its behalf. It refuses any request
		// carrying an Origin itself (add-remote-mcp).
		if r.URL.Path == mcpPath || strings.HasPrefix(r.URL.Path, mcpPathPrefix) {
			h.ServeHTTP(w, r)
			return
		}
		origin := r.Header.Get("Origin")
		if origin != "" && (allowed[origin] || isLoopbackOrigin(origin)) {
			w.Header().Set("Access-Control-Allow-Origin", origin)
			w.Header().Add("Vary", "Origin")
			w.Header().Set("Access-Control-Allow-Methods", "GET, POST, OPTIONS")
			w.Header().Set("Access-Control-Allow-Headers", "Authorization, Content-Type")
			w.Header().Set("Access-Control-Max-Age", "600")
		}
		if r.Method == http.MethodOptions {
			// Preflight: headers set above are the whole response.
			w.WriteHeader(http.StatusNoContent)
			return
		}
		h.ServeHTTP(w, r)
	})
}

// isLoopbackOrigin reports whether origin's host is a loopback address, so the
// local test harness works without configuration.
func isLoopbackOrigin(origin string) bool {
	u, err := url.Parse(origin)
	if err != nil {
		return false
	}
	switch u.Hostname() {
	case "127.0.0.1", "localhost", "::1":
		return true
	default:
		return false
	}
}
