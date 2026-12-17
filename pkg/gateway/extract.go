package gateway

import (
	"bytes"
	"encoding/json"
	"io"
	"net/url"
	"sort"
	"strings"

	authv3 "github.com/envoyproxy/go-control-plane/envoy/service/auth/v3"
)

// Governance headers ext_authz injects upstream. Client copies are ignored and
// stripped; x-jennah-approval-id is the only one read from the client.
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

// PathFormBedrock marks a model taken from a Bedrock /model/<id>/... path. A
// later path form adds its name here and its body spelling in sameModel.
const PathFormBedrock = "bedrock"

// RequestInfo.Invalid reasons. Check denies these before any policy rule runs.
const (
	// A body was present but is not a JSON object, e.g. a truncated prefix.
	InvalidBody = "unparseable_body"
	// The path model and the body model differ.
	InvalidModelMismatch = "model_mismatch"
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
	// PathForm names the path form Model came from, empty when the path named none.
	PathForm  string
	MCPMethod string
	MCPTool   string
	// Lowercase x-jennah-* names the client sent, stripped on allow.
	ClientHeaders []string
	// One of the Invalid* reasons, or empty when the request can be evaluated.
	Invalid string
	// GatewayTokenID is the gateway token that authenticated the call. Check sets
	// it from the credential, never from the request.
	GatewayTokenID string
}

// ExtractRequest reads the path and headers: credential, approval ID, client
// x-jennah-* header names, and the path model. Never the body or a client model
// header; ParseBody reads the body once the caller is authenticated.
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
	}
	for k := range headers {
		if strings.HasPrefix(k, "x-jennah-") {
			info.ClientHeaders = append(info.ClientHeaders, k)
		}
	}
	sort.Strings(info.ClientHeaders)

	info.Model, info.PathForm = extractModelFromPath(cleanPath)
	return info
}

// ParseBody fills the body model, MCP method and tool from the JSON body. A
// body that is not one exact-key JSON object, or a body model that does not
// name the path model, sets info.Invalid: an empty model would match no rule.
func ParseBody(httpReq *authv3.AttributeContext_HttpRequest, info *RequestInfo) {
	if httpReq == nil || info == nil {
		return
	}
	body := httpReq.GetRawBody()
	if len(body) == 0 && httpReq.GetBody() != "" {
		body = []byte(httpReq.GetBody())
	}
	body = bytes.TrimSpace(body)
	if len(body) == 0 {
		return
	}
	bodyModel, ok := extractFromJSONBody(body, info)
	if !ok {
		info.Invalid = InvalidBody
		return
	}
	if bodyModel == "" {
		return
	}
	if info.PathForm != "" {
		// The path model is the canonical id; the body may spell it its own way.
		if !sameModel(info.PathForm, info.Model, bodyModel) {
			info.Invalid = InvalidModelMismatch
		}
		return
	}
	info.Model = bodyModel
}

// sameModel reports whether a body model names the path model under the path
// form's rule. A later form adds its own case before the default.
func sameModel(form, pathModel, bodyModel string) bool {
	switch form {
	case PathFormBedrock:
		return pathModel == bodyModel
	default:
		return pathModel == bodyModel
	}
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
// /model/anthropic.claude-sonnet-4/converse or /model/<url-encoded-arn>/invoke
// and reports which form matched. Both are empty when no form matches.
func extractModelFromPath(p string) (model, form string) {
	const prefix = "/model/"
	idx := strings.Index(p, prefix)
	if idx < 0 {
		return "", ""
	}
	rest := p[idx+len(prefix):]
	if slash := strings.IndexByte(rest, '/'); slash >= 0 {
		rest = rest[:slash]
	}
	if rest == "" {
		return "", ""
	}
	if decoded, err := url.PathUnescape(rest); err == nil {
		rest = decoded
	}
	if model = strings.TrimSpace(rest); model == "" {
		return "", ""
	}
	return model, PathFormBedrock
}

// extractFromJSONBody fills the MCP fields of info and returns the body model.
// ok is false unless the body is one exact-key object with string envelope
// fields and, for tools/call, a params object held to the same rule.
func extractFromJSONBody(body []byte, info *RequestInfo) (bodyModel string, ok bool) {
	fields, ok := topLevelFields(body)
	if !ok {
		return "", false
	}
	str := func(key string) (string, bool) {
		raw, present := fields[key]
		if !present {
			return "", true
		}
		return asString(raw)
	}
	model, ok := str("model")
	if !ok {
		return "", false
	}
	jsonrpc, ok := str("jsonrpc")
	if !ok {
		return "", false
	}
	method, ok := str("method")
	if !ok {
		return "", false
	}
	if (jsonrpc == "2.0" || strings.HasPrefix(info.Path, "/mcp")) && method != "" {
		info.MCPMethod = method
		if method == "tools/call" && len(fields["params"]) > 0 {
			params, ok := topLevelFields(fields["params"])
			if !ok {
				return "", false
			}
			if raw, present := params["name"]; present {
				name, ok := asString(raw)
				if !ok {
					return "", false
				}
				info.MCPTool = name
			}
		}
	}
	return model, true
}

// asString decodes a JSON string value. null is not a string: Unmarshal would
// leave the Go string empty with no error, and an empty model matches no rule.
func asString(raw json.RawMessage) (string, bool) {
	var s string
	if bytes.Equal(bytes.TrimSpace(raw), []byte("null")) || json.Unmarshal(raw, &s) != nil {
		return "", false
	}
	return strings.TrimSpace(s), true
}

// topLevelFields decodes one JSON object keyed exactly as written; a non-object,
// a repeated key, or trailing content fails. Struct decoding would fold key case
// and keep the last duplicate while the provider reads the exact key.
func topLevelFields(body []byte) (map[string]json.RawMessage, bool) {
	dec := json.NewDecoder(bytes.NewReader(body))
	if tok, err := dec.Token(); err != nil || tok != json.Delim('{') {
		return nil, false
	}
	fields := make(map[string]json.RawMessage)
	for dec.More() {
		tok, err := dec.Token()
		if err != nil {
			return nil, false
		}
		key, isString := tok.(string)
		if !isString {
			return nil, false
		}
		if _, dup := fields[key]; dup {
			return nil, false
		}
		var raw json.RawMessage
		if err := dec.Decode(&raw); err != nil {
			return nil, false
		}
		fields[key] = raw
	}
	if tok, err := dec.Token(); err != nil || tok != json.Delim('}') {
		return nil, false
	}
	if _, err := dec.Token(); err != io.EOF {
		return nil, false
	}
	return fields, true
}
