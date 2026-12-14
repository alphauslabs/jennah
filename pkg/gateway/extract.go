package gateway

import (
	"encoding/json"
	"net/url"
	"strings"

	authv3 "github.com/envoyproxy/go-control-plane/envoy/service/auth/v3"
)

// Governance header names injected into upstream requests by ext_authz and
// scrubbed from untrusted client requests to prevent header spoofing.
const (
	HeaderOrgID            = "x-jennah-org-id"
	HeaderActorID          = "x-jennah-actor-id"
	HeaderAuthType         = "x-jennah-auth-type"
	HeaderKeyID            = "x-jennah-key-id"
	HeaderRole             = "x-jennah-role"
	HeaderPolicyID         = "x-jennah-policy-id"
	HeaderModel            = "x-jennah-model"
	HeaderMCPTool          = "x-jennah-mcp-tool"
	HeaderCaptureDataset   = "x-jennah-capture-dataset"
	HeaderApprovalID       = "x-jennah-approval-id"
	HeaderApprovalRequired = "x-jennah-approval-required"
	HeaderGatewaySecret    = "x-jennah-gateway-secret"
)

// RequestInfo holds the normalized attributes extracted from an incoming Envoy
// ext_authz HTTP request context.
type RequestInfo struct {
	Method     string
	Path       string
	Host       string
	AuthToken  string
	ApprovalID string
	Model      string
	MCPMethod  string
	MCPTool    string
}

// ExtractRequest inspects an Envoy AttributeContext_HttpRequest and pulls out
// the caller credential, optional approval ID, and target model or MCP tool.
func ExtractRequest(httpReq *authv3.AttributeContext_HttpRequest) RequestInfo {
	if httpReq == nil {
		return RequestInfo{}
	}
	headers := normalizedHeaders(httpReq)
	rawPath := httpReq.GetPath()
	cleanPath := rawPath
	if idx := strings.IndexByte(cleanPath, '?'); idx >= 0 {
		cleanPath = cleanPath[:idx]
	}

	info := RequestInfo{
		Method:     httpReq.GetMethod(),
		Path:       cleanPath,
		Host:       httpReq.GetHost(),
		AuthToken:  extractToken(headers),
		ApprovalID: strings.TrimSpace(headers[HeaderApprovalID]),
		Model:      strings.TrimSpace(headers[HeaderModel]),
	}

	if info.Model == "" {
		info.Model = extractModelFromPath(cleanPath)
	}

	body := httpReq.GetRawBody()
	if len(body) == 0 && httpReq.GetBody() != "" {
		body = []byte(httpReq.GetBody())
	}
	if len(body) > 0 {
		extractFromJSONBody(body, &info)
	}
	return info
}

func normalizedHeaders(httpReq *authv3.AttributeContext_HttpRequest) map[string]string {
	out := make(map[string]string, len(httpReq.GetHeaders()))
	for k, v := range httpReq.GetHeaders() {
		out[strings.ToLower(k)] = v
	}
	if hm := httpReq.GetHeaderMap(); hm != nil {
		for _, hv := range hm.GetHeaders() {
			k := strings.ToLower(hv.GetKey())
			if _, exists := out[k]; exists {
				continue
			}
			if len(hv.GetRawValue()) > 0 {
				out[k] = string(hv.GetRawValue())
			} else {
				out[k] = hv.GetValue()
			}
		}
	}
	return out
}

func extractToken(headers map[string]string) string {
	if authz := strings.TrimSpace(headers["authorization"]); authz != "" {
		if len(authz) > 7 && strings.EqualFold(authz[:7], "bearer ") {
			return strings.TrimSpace(authz[7:])
		}
	}
	// Anthropic SDKs pass API keys via x-api-key.
	if key := strings.TrimSpace(headers["x-api-key"]); key != "" {
		return key
	}
	return ""
}

// extractModelFromPath parses AWS Bedrock-style paths such as
// /model/anthropic.claude-sonnet-4/converse or /model/<url-encoded-arn>/invoke.
func extractModelFromPath(p string) string {
	const prefix = "/model/"
	idx := strings.Index(p, prefix)
	if idx < 0 {
		return ""
	}
	rest := p[idx+len(prefix):]
	if slash := strings.IndexByte(rest, '/'); slash >= 0 {
		rest = rest[:slash]
	}
	if rest == "" {
		return ""
	}
	if decoded, err := url.PathUnescape(rest); err == nil {
		return strings.TrimSpace(decoded)
	}
	return strings.TrimSpace(rest)
}

func extractFromJSONBody(body []byte, info *RequestInfo) {
	var envelope struct {
		Model   string          `json:"model"`
		JSONRPC string          `json:"jsonrpc"`
		Method  string          `json:"method"`
		Params  json.RawMessage `json:"params"`
	}
	if err := json.Unmarshal(body, &envelope); err != nil {
		return
	}
	if info.Model == "" && strings.TrimSpace(envelope.Model) != "" {
		info.Model = strings.TrimSpace(envelope.Model)
	}
	if envelope.JSONRPC == "2.0" || strings.HasPrefix(info.Path, "/mcp") {
		if m := strings.TrimSpace(envelope.Method); m != "" {
			info.MCPMethod = m
			if m == "tools/call" && len(envelope.Params) > 0 {
				var params struct {
					Name string `json:"name"`
				}
				if json.Unmarshal(envelope.Params, &params) == nil {
					info.MCPTool = strings.TrimSpace(params.Name)
				}
			}
		}
	}
}
