package mcpsurface

import (
	"context"
	"fmt"
	"slices"
	"strings"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// ImplementedVersions is what the surface declares it implements, newest first.
// A runtime value rather than a constant, as in the SDK: a protocol version is
// data, and a new one arrives as another string rather than as a code change.
func ImplementedVersions() []string { return mcp.SupportedProtocolVersions() }

// reportVersionMismatch makes a version mismatch legible on the one handshake
// where the specification forbids refusing it.
//
// MCP negotiates two different ways and they disagree about who ends the session.
// On the newer protocol a request at a version the server does not implement is
// refused outright, with an error carrying both the requested version and the
// implemented set; the SDK does that already and nothing here is involved. On the
// older `initialize` handshake, which most shipping hosts use, the lifecycle
// specification requires the server to ANSWER with a version it does support and
// leaves the disconnect to the client. Refusing there would be non-conformant, and
// a host would present it as a server that broke during initialization.
//
// So on that path the wire answer is the one the specification requires, and the
// mismatch goes to report: without it the session simply ends with nothing
// anywhere saying why. A nil report reports nothing.
func reportVersionMismatch(report func(string)) mcp.Middleware {
	return func(next mcp.MethodHandler) mcp.MethodHandler {
		return func(ctx context.Context, method string, req mcp.Request) (mcp.Result, error) {
			res, err := next(ctx, method, req)
			if report == nil || method != "initialize" || err != nil {
				return res, err
			}
			params, _ := req.GetParams().(*mcp.InitializeParams)
			result, _ := res.(*mcp.InitializeResult)
			if params == nil || result == nil {
				return res, err
			}
			implemented := ImplementedVersions()
			if slices.Contains(implemented, params.ProtocolVersion) {
				return res, err
			}
			report(MismatchReport(params.ProtocolVersion, result.ProtocolVersion))
			return res, err
		}
	}
}

// MismatchReport is the text a mismatch the server had to answer is reported
// with: the version asked for, the versions implemented, the version answered
// with, and that the disconnect which follows is expected.
func MismatchReport(requested, answered string) string {
	return fmt.Sprintf("the host asked for MCP protocol version %q, which this server does not implement. "+
		"It implements %s, and answered with %q because the lifecycle specification requires an answer here rather than a refusal. "+
		"The host disconnects if it cannot speak that; if the session ends now, that is why.",
		requested, strings.Join(ImplementedVersions(), ", "), answered)
}
