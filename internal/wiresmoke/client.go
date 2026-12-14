// Package wiresmoke is the over-the-wire verification harness.
//
// Every case in it reaches the platform the way an external caller does: an HTTP
// request to the public gateway origin (jennah-proxy, a grpc-gateway), carrying a
// Bearer credential, with bodies in the gateway's own JSON encoding. Nothing here
// constructs a store handle or calls a handler in-process, which is the whole
// distinction from the store-level smokes (`dp-smoke`, `ds-smoke`,
// `approval-smoke`, `mp-smoke`): those prove storage semantics and nothing about
// the transport, the route, the token exchange, the entitlement check, or the
// access-control clamp.
//
// The package imports the SDK and internal support packages only. It must not
// import `jennah/subcmds`, which owns the cobra wiring and `ServiceDescs()`: the
// coverage guard lives there and reads this package's registry, so an import in
// the other direction would be a cycle.
package wiresmoke

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
)

// APIKeyPrefix is how an API-key credential spells itself. A key cannot mint
// another key (iam.apikeys:create is management-class and no key may hold one),
// so cases that need to mint one carry a precondition on this rather than
// failing inside the case.
const APIKeyPrefix = "jennah_sk_"

// requestTimeout bounds a single wire request. It is per-request, not per-case:
// a case that issues ten calls gets ten of these.
const requestTimeout = 30 * time.Second

// SchemaTimeout bounds a call the PLATFORM bounds by a budget longer than the
// default one. DeclareTables waits on Spanner's DDL queue for up to its own
// declare budget before answering PENDING, and a client that gave up first would
// turn the platform's designed answer into a transport error the case could not
// tell from a hung deployment.
const SchemaTimeout = 90 * time.Second

// cleanupTimeout bounds one cleanup call. Longer than the ordinary request bound
// because dropping a dataset issues DDL, and a cleanup cut short by its own
// deadline leaves behind exactly the resource it existed to remove.
const cleanupTimeout = 2 * time.Minute

// Client talks HTTP/JSON to the jennah proxy (a grpc-gateway), patterned on the
// jnh CLI but living in the jennah binary so it can reuse the SDK proto types
// directly: request/response bodies are (un)marshaled with protojson, which is
// exactly the wire format the gateway speaks.
type Client struct {
	endpoint string
	token    string
	http     *http.Client
}

// NewClient builds a client for endpoint (an http/https origin; TLS is implied by
// the scheme) authenticating as token.
// The per-request bound lives on the request CONTEXT rather than on the
// http.Client, so a call that needs a longer one can have it without a second
// connection pool. An http.Client.Timeout would cap every request through this
// transport at the shortest bound any caller wanted.
func NewClient(endpoint, token string) *Client {
	return &Client{
		endpoint: strings.TrimRight(endpoint, "/"),
		token:    token,
		http:     &http.Client{},
	}
}

// Endpoint is the gateway origin this client talks to.
func (c *Client) Endpoint() string { return c.endpoint }

// WithToken returns a second client against the same endpoint, authenticating as
// another credential and sharing this one's transport. Cases that mint a narrow
// key use it to act as that key without standing up a new connection pool.
func (c *Client) WithToken(token string) *Client {
	return &Client{endpoint: c.endpoint, token: token, http: c.http}
}

// IsAPIKey reports whether this client's credential is an API key rather than a
// JWT access token.
func (c *Client) IsAPIKey() bool { return strings.HasPrefix(c.token, APIKeyPrefix) }

// Do sends in (protojson-marshaled; nil = no body) to method+path with the Bearer
// credential and, on a 2xx, decodes the response into out (out may be nil). It
// always returns the HTTP status — including on a non-2xx, where err also carries
// the gateway's human-readable message — so callers can assert on the status
// (e.g. 404 NotFound, 501 Unimplemented) even when the call "fails".
func (c *Client) Do(ctx context.Context, method, path string, in, out proto.Message) (int, error) {
	return c.DoWithin(ctx, requestTimeout, method, path, in, out)
}

// DoWithin is Do under an explicit per-request bound, for the few calls the
// platform itself bounds by a budget longer than the default.
func (c *Client) DoWithin(ctx context.Context, timeout time.Duration, method, path string, in, out proto.Message) (int, error) {
	var body io.Reader
	if in != nil {
		b, err := protojson.Marshal(in)
		if err != nil {
			return 0, err
		}
		body = bytes.NewReader(b)
	}
	reqCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	req, err := http.NewRequestWithContext(reqCtx, method, c.endpoint+path, body)
	if err != nil {
		return 0, err
	}
	if in != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	req.Header.Set("Authorization", "Bearer "+c.token)

	resp, err := c.http.Do(req)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode >= 300 {
		return resp.StatusCode, fmt.Errorf("%s %s: HTTP %d: %s", method, path, resp.StatusCode, gatewayMessage(raw))
	}
	if out != nil {
		if err := (protojson.UnmarshalOptions{DiscardUnknown: true}).Unmarshal(raw, out); err != nil {
			return resp.StatusCode, fmt.Errorf("decode %s response: %w", path, err)
		}
	}
	return resp.StatusCode, nil
}

// RefusalMessage is the platform's own message out of a Client error, without the
// method and path the client prefixes. Those always differ between two requests
// naming different ids, so comparing whole error strings would say "different"
// for two refusals that are in fact identical, which is the property under test
// wherever the platform requires two refusals to be indistinguishable.
func RefusalMessage(err error) string {
	if err == nil {
		return ""
	}
	s := err.Error()
	// "<METHOD> <path>: HTTP <code>: <message>"
	const marker = ": HTTP "
	i := strings.LastIndex(s, marker)
	if i < 0 {
		return s
	}
	rest := s[i+len(marker):]
	if j := strings.Index(rest, ": "); j >= 0 {
		return rest[j+2:]
	}
	return rest
}

// gatewayMessage extracts the human-readable message from a grpc-gateway JSON
// status envelope ({"code","message","details"}); if the body is not that shape
// (e.g. a load-balancer plain-text error), it falls back to the trimmed raw body.
func gatewayMessage(body []byte) string {
	var gw struct {
		Message string `json:"message"`
	}
	if err := json.Unmarshal(body, &gw); err == nil && strings.TrimSpace(gw.Message) != "" {
		return strings.TrimSpace(gw.Message)
	}
	return strings.TrimSpace(string(body))
}
