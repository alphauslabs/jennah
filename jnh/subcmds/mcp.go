// The Model Context Protocol command: `jnh mcp`.
//
// This is the one command in the CLI whose standard output is not a rendering of
// a result. It speaks newline-delimited JSON-RPC to whatever launched it, so the
// stream belongs to the protocol and to nothing else, and `cli-surface`'s
// rendering contract is explicitly exempted here rather than quietly ignored.
//
// IT IS A BRIDGE, NOT A SERVER (add-remote-mcp, rebuild-mcp-surface). The MCP
// surface has one implementation, and it is the platform's remote endpoint (/mcp,
// internal/mcpsurface). This command relays each message a local host writes to
// that endpoint and writes each answer back, adding three things the endpoint
// cannot: the write target and approval policy from flags, the user's own `jnh
// login` session as the credential (renewed when it expires), and the stdio
// framing. It publishes no
// tool of its own, so a tool changed on the platform reaches stdio hosts with no
// `jnh` release.
package subcmds

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strings"
	"sync"
	"time"

	agentpb "github.com/alphauslabs/jennah-sdk-go/jennah/agent/v1"
	authpb "github.com/alphauslabs/jennah-sdk-go/jennah/auth/v1"
	"github.com/alphauslabs/jennah/pkg/mcpsurface"
	"github.com/spf13/cobra"
	"google.golang.org/protobuf/encoding/protojson"
)

// The environment variables a host configuration can pin the server with. An MCP
// host configures a server as a command line and an environment block, and some
// hosts make the environment the easier of the two to write, so every setting has
// both spellings and neither is the "real" one.
const (
	mcpMemoryEnv      = "JENNAH_MCP_MEMORY"
	mcpApproversEnv   = "JENNAH_MCP_APPROVERS"
	mcpQuorumEnv      = "JENNAH_MCP_QUORUM"
	mcpApprovalTTLEnv = "JENNAH_MCP_APPROVAL_TTL"
)

// mcpRelayTimeout bounds one relayed message. Every tool on the surface returns
// promptly (a formation is submitted, not awaited), so a message that has not
// been answered in this long is stuck.
const mcpRelayTimeout = 2 * time.Minute

// mcpMaxLine bounds one message from the host, matching the endpoint's own bound.
const mcpMaxLine = 4 << 20

// mcpStandardHeadersFrom is the protocol version from which a request must carry
// its method (and a tool call its tool name) in headers as well as in its body.
const mcpStandardHeadersFrom = "2026-07-28"

// mcpOptions is what a human pinned in the host's configuration.
type mcpOptions struct {
	memory      string
	approvers   []string
	quorum      string
	approvalTTL string
}

// mcpBridge relays one host's session to the remote endpoint.
type mcpBridge struct {
	cl     *apiClient
	creds  *Credentials
	url    string
	http   *http.Client
	stderr io.Writer

	mu      sync.Mutex
	out     io.Writer // the protocol stream; written one whole line at a time
	version string    // negotiated on the older handshake; empty until then
}

// MCPCmd returns the `jnh mcp` command: a stdio bridge to the platform's MCP
// endpoint.
func MCPCmd() *cobra.Command {
	var o mcpOptions
	cmd := &cobra.Command{
		Use:   "mcp",
		Short: "Serve Jennah to an MCP host over stdio",
		Long: `Serve Jennah to an MCP host over stdio: memory, datasets, approvals, and
managed agents, within what your credential can read.

This command does not print a result. Its standard output is the Model Context
Protocol, and everything it has to report, including its failures, goes to
standard error. It is meant to be launched by a host, not run at a terminal.

It relays the host to the platform's MCP endpoint, so it needs network access to
the platform, and the tools a host sees are the platform's: they change when the
platform does, with no jnh upgrade.

Reads are bounded by the credential: a model can read any memory scope, dataset,
or approval it reaches, and nothing else. Writes are pinned here: with --memory
(or $` + mcpMemoryEnv + `), the model can remember into that one scope, and its
memory reads default to it; without it, nothing is remembered. No tool accepts a
write target, so a prompt injected into the conversation cannot send a write
elsewhere. The command checks at startup that the --memory scope is reachable.

With --approver, the platform also offers request_approval, and the approvers,
quorum and lifetime given here are the only ones a request can use: no tool lets
the model choose who is asked.

It authenticates exactly as every other jnh command does: the stored login, or
--api-key / $JENNAH_API_KEY. It holds no capability its credential does not.

A host that can reach a URL can use the endpoint directly instead, with an API
key and no local process; the MCP documentation shows how.`,
		Example: `  # In a host's server configuration
  jnh mcp --memory my.agent

  # The same, with the scope in the environment block instead
  JENNAH_MCP_MEMORY=my.agent jnh mcp

  # Read-only: no memory to write to
  jnh mcp

  # With approvals put to two people, both of whom must approve
  jnh mcp --memory my.agent --approver lead@acme.example --approver ops@acme.example --quorum all`,
		Args: cobra.NoArgs,
		// The cli-surface exemption. Its standard output is a protocol, so there
		// is no result to render in any format, and an explicit --output is
		// refused rather than ignored.
		Annotations: protocolOutput(),
		RunE: func(cmd *cobra.Command, args []string) error {
			return runMCPStdio(cmd.Context(), o)
		},
	}
	// No shorthands. The shared presentation flags own the short letters, and a
	// private shorthand that collided with one would make it unreachable here
	// (see TestNoCommandShadowsASharedFlag).
	cmd.Flags().StringVar(&o.memory, "memory", "", "memory scope remembering writes to and memory reads default to (default $"+mcpMemoryEnv+"; none: read-only memory)")
	cmd.Flags().StringArrayVar(&o.approvers, "approver", nil, "address an approval is put to; repeat for several (default $"+mcpApproversEnv+", comma-separated)")
	cmd.Flags().StringVar(&o.quorum, "quorum", "", "how many approvers must approve: any or all (default any; $"+mcpQuorumEnv+")")
	cmd.Flags().StringVar(&o.approvalTTL, "approval-ttl", "", "how long an approval stays answerable, such as 2h (default the platform's; $"+mcpApprovalTTLEnv+")")
	cmd.AddCommand(mcpConnectCmd())
	return cmd
}

type mcpConnectOutput struct {
	URL    string          `json:"url"`
	Secret string          `json:"secret"`
	Key    json.RawMessage `json:"key"`
}

func mcpConnectCmd() *cobra.Command {
	var (
		agents    []string
		subjects  []string
		datasets  []string
		memory    string
		approvers []string
		quorum    string
		label     string
		expiresIn string
		expiresAt string
	)
	cmd := &cobra.Command{
		Use:   "connect",
		Short: "Mint a least-privilege API key and print remote MCP connection details",
		Long: `Mint a least-privilege API key for a remote HTTP MCP host and print its /mcp
endpoint URL and Authorization header.

Reads are bounded by the selectors you pass (--agents, --subjects, --datasets);
at least one selector is required. Writes are optional: pass --memory to allow
remembering into a single scope covered by --agents or --subjects, and --approver
(optionally with --quorum any|all) to enable request_approval.

The minted secret is printed once and cannot be retrieved again. Use -o json to
capture {url, secret, key} in a script.`,
		Example: `  # Read one agent and one dataset, with memory writes and approval quorum
  jnh mcp connect --agents support.bot --memory support.bot --datasets orders --approver ops@example.com --quorum all

  # Read-only access to an agent subtree, expiring in 90 days
  jnh mcp connect --agents 'support.*' --expires-in 90d`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if pres.projecting() {
				return refuse(ReasonConflictingFlags,
					"%s cannot be used when minting an MCP key: its secret is shown exactly once and would be dropped",
					projectionFlag()).withHint("use -o json to capture the URL, secret, and key metadata")
			}
			agents = cleanSlice(agents)
			subjects = cleanSlice(subjects)
			datasets = cleanSlice(datasets)
			approvers = cleanSlice(approvers)
			memory = strings.TrimSpace(memory)
			quorum = strings.ToLower(strings.TrimSpace(quorum))
			label = strings.TrimSpace(label)

			switch quorum {
			case "", "any", "all":
			default:
				return fmt.Errorf("--quorum %q: use any or all", quorum)
			}
			if quorum != "" && len(approvers) == 0 {
				return refuse(ReasonConflictingFlags, "--quorum configures approvals, which need at least one --approver")
			}
			if len(agents) == 0 && len(subjects) == 0 && len(datasets) == 0 {
				return fmt.Errorf("choose at least one --agents, --subjects, or --datasets selector for the MCP host to read")
			}
			if memory != "" && !memoryCoveredBySelectors(memory, agents, subjects) {
				return fmt.Errorf("--memory %q must be matched by at least one --agents or --subjects selector", memory)
			}
			if label == "" {
				label = defaultMCPConnectLabel(memory, agents, subjects, datasets)
			}
			scopes := mcpConnectScopes(agents, subjects, datasets, approvers, memory)
			in, err := buildCreateAPIKeyRequest(label, scopes, agents, datasets, subjects, expiresIn, expiresAt, time.Now())
			if err != nil {
				return err
			}

			ctx := cmd.Context()
			cl, creds, err := session()
			if err != nil {
				return err
			}
			if err := refuseManagementByKey(creds, "mint an API key for MCP"); err != nil {
				return err
			}

			var out authpb.CreateApiKeyResponse
			if err := withRefresh(ctx, cl, creds, func(tok string) (int, error) {
				return cl.createApiKey(ctx, tok, in, &out)
			}); err != nil {
				return err
			}

			endpointURL := buildMCPEndpointURL(cl.endpoint, memory, approvers, quorum)
			if pres.format.structured() {
				keyJSON, err := protojson.Marshal(out.GetKey())
				if err != nil {
					return err
				}
				raw, err := json.Marshal(mcpConnectOutput{
					URL:    endpointURL,
					Secret: out.GetSecret(),
					Key:    json.RawMessage(keyJSON),
				})
				if err != nil {
					return err
				}
				if pres.format == FormatJSON && !pres.compact {
					var buf bytes.Buffer
					if err := json.Indent(&buf, raw, "", "  "); err != nil {
						return err
					}
					_, err = fmt.Fprintln(stdout, buf.String())
					return err
				}
				_, err = fmt.Fprintln(stdout, string(raw))
				return err
			}

			fmt.Fprintf(stdout, "URL:        %s\n", endpointURL)
			fmt.Fprintf(stdout, "Header:     Authorization: Bearer %s\n", out.GetSecret())
			fmt.Fprintf(stdout, "API key id: %s\n", out.GetKey().GetKeyId())
			fmt.Fprintln(stdout)
			fmt.Fprintln(stdout, "This secret is shown exactly once and cannot be retrieved again. Store it now.")
			printKeyReach(in)
			return nil
		},
	}
	f := cmd.Flags()
	f.StringSliceVar(&agents, "agents", nil, "agent selectors the MCP host may read (comma-separated or repeated)")
	f.StringSliceVar(&subjects, "subjects", nil, "subject-scope selectors the MCP host may read (comma-separated or repeated)")
	f.StringSliceVar(&datasets, "datasets", nil, "dataset selectors the MCP host may read (comma-separated or repeated)")
	f.StringVar(&memory, "memory", "", "memory scope the MCP host may write to (must be matched by --agents or --subjects)")
	f.StringArrayVar(&approvers, "approver", nil, "approver email address for request_approval; repeat for several")
	f.StringVar(&quorum, "quorum", "", "approval quorum when --approver is set: any or all (default any)")
	f.StringVar(&label, "label", "", "human-readable label for the minted API key (default derived from targets)")
	f.StringVar(&expiresIn, "expires-in", "", "expire the key this long from now: 90d, 6w, 1y, 12h, or any Go duration; never expires when unset")
	f.StringVar(&expiresAt, "expires-at", "", "expire the key at a date or instant: 2027-01-31 (end of that day), \"2027-01-31 09:00\", or RFC3339; never expires when unset")
	return cmd
}

func cleanSlice(in []string) []string {
	var out []string
	for _, s := range in {
		if s = strings.TrimSpace(s); s != "" {
			out = append(out, s)
		}
	}
	return out
}

// selectorMatches reports whether selector sel covers resource id:
// "*" matches everything, "prefix.*" matches "prefix" and "prefix.<anything>",
// and any other selector matches only the exact id.
func selectorMatches(sel, id string) bool {
	if sel == "" || id == "" {
		return false
	}
	if sel == "*" {
		return true
	}
	if prefix, ok := strings.CutSuffix(sel, ".*"); ok {
		if prefix == "" {
			return false
		}
		return id == prefix || strings.HasPrefix(id, prefix+".")
	}
	return sel == id
}

func memoryCoveredBySelectors(memory string, agents, subjects []string) bool {
	for _, sel := range agents {
		if selectorMatches(sel, memory) {
			return true
		}
	}
	for _, sel := range subjects {
		if selectorMatches(sel, memory) {
			return true
		}
	}
	return false
}

// mcpConnectScopes derives the least-privilege API key scopes matching /mcp
// and app/src/lib/mcpconnect.ts.
func mcpConnectScopes(agents, subjects, datasets, approvers []string, memory string) []string {
	var scopes []string
	if len(agents) > 0 || len(subjects) > 0 {
		scopes = append(scopes, "agent.agents:read", "agent.memory:read")
	}
	if memory != "" {
		scopes = append(scopes, "agent.memory:write")
	}
	if len(datasets) > 0 {
		scopes = append(scopes, "datastore.datasets:read", "datastore.schema:read", "datastore.data:read")
	}
	if len(approvers) > 0 {
		scopes = append(scopes, "approval.requests:create", "approval.requests:read")
	}
	return scopes
}

func defaultMCPConnectLabel(memory string, agents, subjects, datasets []string) string {
	var named []string
	if memory != "" {
		named = append(named, memory)
	}
	for _, a := range agents {
		if a != memory {
			named = append(named, a)
		}
	}
	for _, s := range subjects {
		if s != memory {
			named = append(named, s)
		}
	}
	named = append(named, datasets...)
	if len(named) > 3 {
		return "MCP: " + strings.Join(named[:3], ", ") + ", ..."
	}
	return "MCP: " + strings.Join(named, ", ")
}

func buildMCPEndpointURL(base, memory string, approvers []string, quorum string) string {
	u := strings.TrimRight(base, "/") + "/mcp"
	q := url.Values{}
	if memory != "" {
		q.Set("memory", memory)
	}
	for _, a := range approvers {
		q.Add("approver", a)
	}
	if len(approvers) > 0 {
		if quorum == "" {
			quorum = "any"
		}
		q.Set("quorum", quorum)
	}
	if enc := q.Encode(); enc != "" {
		return u + "?" + enc
	}
	return u
}

// runMCPStdio pins the configuration, takes standard output away from the rest of
// the process, and relays until the host disconnects.
func runMCPStdio(ctx context.Context, o mcpOptions) error {
	// Standard output is reserved BEFORE anything else runs, including the
	// credential work below, because the credential work is exactly the sort of
	// thing that prints.
	protocol := reserveStdout()

	b, err := newMCPBridge(ctx, o, protocol)
	if err != nil {
		return err
	}
	return b.run(ctx, os.Stdin)
}

// reserveStdout takes standard output away from the rest of the process and
// returns the only remaining handle to it.
//
// A single stray line corrupts the JSON-RPC framing and ends the session, and the
// risk is not this package's own printing but a shared helper or a dependency
// writing a line nobody remembered was there. So os.Stdout is pointed at standard
// error, and every writer that resolves os.Stdout when it writes follows it there,
// while the protocol writer keeps the original handle.
func reserveStdout() *os.File {
	protocol := os.Stdout
	os.Stdout = os.Stderr
	return protocol
}

// mcpQuery renders the pinned approval configuration as the endpoint's query
// parameters, so the platform parses one configuration form whichever transport
// a host uses.
func (o mcpOptions) query() (url.Values, error) {
	q := url.Values{}
	approvers := o.approvers
	if len(approvers) == 0 {
		if env := strings.TrimSpace(os.Getenv(mcpApproversEnv)); env != "" {
			approvers = strings.Split(env, ",")
		}
	}
	for _, a := range approvers {
		if a = strings.TrimSpace(a); a != "" {
			q.Add("approver", a)
		}
	}
	quorum := firstNonEmpty(o.quorum, os.Getenv(mcpQuorumEnv))
	switch strings.ToLower(strings.TrimSpace(quorum)) {
	case "":
	case "any", "all":
		q.Set("quorum", strings.ToLower(strings.TrimSpace(quorum)))
	default:
		return nil, fmt.Errorf("--quorum %q: use any or all", quorum)
	}
	if ttl := strings.TrimSpace(firstNonEmpty(o.approvalTTL, os.Getenv(mcpApprovalTTLEnv))); ttl != "" {
		if d, err := time.ParseDuration(ttl); err != nil || d <= 0 {
			return nil, fmt.Errorf("--approval-ttl %q: give a duration such as 2h", ttl)
		}
		q.Set("approval_ttl", ttl)
	}
	if (q.Has("quorum") || q.Has("approval_ttl")) && !q.Has("approver") {
		return nil, errors.New("--quorum and --approval-ttl configure approvals, which need at least one --approver")
	}
	return q, nil
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if strings.TrimSpace(v) != "" {
			return v
		}
	}
	return ""
}

// newMCPBridge resolves the credential and, when a memory scope is given,
// verifies it is reachable before any message is relayed.
func newMCPBridge(ctx context.Context, o mcpOptions, protocol io.Writer) (*mcpBridge, error) {
	memory := strings.TrimSpace(firstNonEmpty(o.memory, os.Getenv(mcpMemoryEnv)))
	q, err := o.query()
	if err != nil {
		return nil, err
	}
	cl, creds, err := session()
	if err != nil {
		return nil, err
	}

	// Reachability is checked HERE, at launch, so a credential whose reach does not
	// cover the memory scope produces one readable line in the host's server log
	// rather than a failure in the middle of a conversation.
	if memory != "" {
		var out agentpb.GetScopeResponse
		if err := withRefresh(ctx, cl, creds, func(tok string) (int, error) {
			return cl.getScope(ctx, tok, memory, &out)
		}); err != nil {
			return nil, fmt.Errorf("memory scope %q is not reachable with this credential: %w", memory, err)
		}
		q.Set("memory", memory)
	}

	u := cl.endpoint + "/mcp"
	if len(q) > 0 {
		u += "?" + q.Encode()
	}
	return &mcpBridge{cl: cl, creds: creds, url: u, out: protocol, stderr: os.Stderr,
		http: &http.Client{Timeout: mcpRelayTimeout}}, nil
}

// errNoEndpoint is a platform that predates the remote endpoint: the bridge has
// nothing to relay to.
var errNoEndpoint = errors.New("the platform at this endpoint does not serve MCP yet; upgrade the platform, or use an older jnh")

// run relays every line the host writes until it disconnects, and waits for the
// answers still in flight. Messages are relayed concurrently, as a host may have
// several requests outstanding; answers are written one whole line at a time.
func (b *mcpBridge) run(ctx context.Context, in io.Reader) error {
	r := bufio.NewReaderSize(in, 64<<10)
	var wg sync.WaitGroup
	var fatal error
	var fatalOnce sync.Once
	for {
		line, err := readLine(r)
		if len(bytes.TrimSpace(line)) > 0 {
			wg.Add(1)
			go func(msg []byte) {
				defer wg.Done()
				if err := b.relay(ctx, msg); errors.Is(err, errNoEndpoint) {
					fatalOnce.Do(func() { fatal = err })
				} else if err != nil {
					fmt.Fprintf(b.stderr, "jnh mcp: %v\n", err)
				}
			}(line)
		}
		if err != nil {
			wg.Wait()
			if errors.Is(err, io.EOF) {
				return fatal
			}
			return err
		}
	}
}

// readLine reads one newline-terminated message, bounded by mcpMaxLine.
func readLine(r *bufio.Reader) ([]byte, error) {
	var line []byte
	for {
		chunk, err := r.ReadSlice('\n')
		line = append(line, chunk...)
		if len(line) > mcpMaxLine {
			return nil, fmt.Errorf("a message from the host exceeds %d bytes", mcpMaxLine)
		}
		if !errors.Is(err, bufio.ErrBufferFull) {
			return line, err
		}
	}
}

// rpcMessage is the part of a JSON-RPC message the bridge reads: enough to set
// the headers the endpoint requires, never the arguments themselves.
type rpcMessage struct {
	ID     json.RawMessage `json:"id"`
	Method string          `json:"method"`
	Params struct {
		Name            string `json:"name"`
		ProtocolVersion string `json:"protocolVersion"`
		Meta            struct {
			ProtocolVersion string `json:"io.modelcontextprotocol/protocolVersion"`
		} `json:"_meta"`
	} `json:"params"`
}

// relay sends one message to the endpoint and writes the answer, if any.
func (b *mcpBridge) relay(ctx context.Context, msg []byte) error {
	var m rpcMessage
	_ = json.Unmarshal(msg, &m) // a malformed message is the endpoint's to refuse
	version := m.Params.Meta.ProtocolVersion
	if version == "" {
		b.mu.Lock()
		version = b.version
		b.mu.Unlock()
	}

	var resp *http.Response
	err := withRefresh(ctx, b.cl, b.creds, func(tok string) (int, error) {
		if resp != nil {
			resp.Body.Close()
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, b.url, bytes.NewReader(msg))
		if err != nil {
			return 0, err
		}
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/json, text/event-stream")
		req.Header.Set("Authorization", "Bearer "+tok)
		if version != "" {
			req.Header.Set("Mcp-Protocol-Version", version)
			// From this version a request names its method, and a tool call its
			// tool, in headers too, and the endpoint refuses one that does not.
			if version >= mcpStandardHeadersFrom && m.Method != "" {
				req.Header.Set("Mcp-Method", m.Method)
				if m.Method == "tools/call" && m.Params.Name != "" {
					req.Header.Set("Mcp-Name", m.Params.Name)
				}
			}
		}
		resp, err = b.http.Do(req)
		if err != nil {
			return 0, err
		}
		return resp.StatusCode, nil
	})
	if err != nil {
		return b.answerError(m, fmt.Errorf("could not reach the platform: %w", err))
	}
	defer resp.Body.Close()

	switch {
	case resp.StatusCode == http.StatusAccepted:
		return nil // a notification: nothing to answer
	case resp.StatusCode == http.StatusNotFound && !strings.HasPrefix(resp.Header.Get("Content-Type"), "application/json"):
		// The gateway's answer for a route it does not have, rather than the
		// endpoint's: there is no endpoint to relay to.
		return errNoEndpoint
	}
	ct, _, _ := mime.ParseMediaType(resp.Header.Get("Content-Type"))
	switch ct {
	case "application/json":
		body, err := io.ReadAll(io.LimitReader(resp.Body, mcpMaxLine))
		if err != nil {
			return b.answerError(m, err)
		}
		b.noteVersion(m, body)
		return b.write(body)
	case "text/event-stream":
		return b.relayEvents(m, resp.Body)
	}
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
	return b.answerError(m, fmt.Errorf("the platform answered HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(body))))
}

// relayEvents writes each message an event stream carries, so the endpoint
// answering with SSE instead of JSON needs no bridge release.
func (b *mcpBridge) relayEvents(m rpcMessage, body io.Reader) error {
	sc := bufio.NewScanner(body)
	sc.Buffer(make([]byte, 64<<10), mcpMaxLine)
	var data []byte
	flush := func() error {
		if len(data) == 0 {
			return nil
		}
		b.noteVersion(m, data)
		err := b.write(data)
		data = nil
		return err
	}
	for sc.Scan() {
		line := sc.Bytes()
		if len(line) == 0 {
			if err := flush(); err != nil {
				return err
			}
			continue
		}
		if d, ok := bytes.CutPrefix(line, []byte("data:")); ok {
			if len(data) > 0 {
				data = append(data, '\n')
			}
			data = append(data, bytes.TrimPrefix(d, []byte(" "))...)
		}
	}
	if err := flush(); err != nil {
		return err
	}
	return sc.Err()
}

// noteVersion records the version an older-protocol `initialize` negotiated, and
// reports a mismatch the endpoint was required to answer rather than refuse: on
// that handshake the host ends the session, and the host's server log, which
// reads this process's standard error, is where an operator looks for why.
func (b *mcpBridge) noteVersion(m rpcMessage, body []byte) {
	if m.Method != "initialize" {
		return
	}
	var r struct {
		Result struct {
			ProtocolVersion string `json:"protocolVersion"`
		} `json:"result"`
	}
	if json.Unmarshal(body, &r) != nil || r.Result.ProtocolVersion == "" {
		return
	}
	b.mu.Lock()
	b.version = r.Result.ProtocolVersion
	b.mu.Unlock()
	if asked := m.Params.ProtocolVersion; asked != "" && !slices.Contains(mcpsurface.ImplementedVersions(), asked) {
		fmt.Fprintf(b.stderr, "jnh mcp: %s\n", mcpsurface.MismatchReport(asked, r.Result.ProtocolVersion))
	}
}

// write sends one message to the host as one line.
func (b *mcpBridge) write(msg []byte) error {
	msg = bytes.TrimSpace(msg)
	b.mu.Lock()
	defer b.mu.Unlock()
	if _, err := b.out.Write(append(msg, '\n')); err != nil {
		return err
	}
	return nil
}

// answerError answers a request the bridge could not relay with a JSON-RPC error,
// so the host sees a failed call rather than one that never returns. A
// notification has no id and gets no answer; the failure is reported instead.
func (b *mcpBridge) answerError(m rpcMessage, err error) error {
	if len(m.ID) == 0 || string(m.ID) == "null" {
		return err
	}
	reply, merr := json.Marshal(map[string]any{
		"jsonrpc": "2.0",
		"id":      m.ID,
		"error":   map[string]any{"code": -32603, "message": "jnh mcp: " + err.Error()},
	})
	if merr != nil {
		return err
	}
	if werr := b.write(reply); werr != nil {
		return werr
	}
	return err
}
