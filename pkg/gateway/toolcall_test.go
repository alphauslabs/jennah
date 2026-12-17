package gateway

import (
	"fmt"
	"strings"
	"testing"

	corev3 "github.com/envoyproxy/go-control-plane/envoy/config/core/v3"
	authv3 "github.com/envoyproxy/go-control-plane/envoy/service/auth/v3"
	"google.golang.org/protobuf/types/known/structpb"
)

func TestToolCallIsKeptAsReceived(t *testing.T) {
	parse := func(body string) RequestInfo {
		info := RequestInfo{Method: "POST", Path: "/mcp"}
		ParseBody(&authv3.AttributeContext_HttpRequest{RawBody: []byte(body)}, &info)
		return info
	}
	info := parse(`{"jsonrpc":"2.0", "id": 7.0 ,"method":"tools/call","params":{"name":" refund\u003acreate ","arguments":{ "b": 1.0,"a":"\u0041s3cret" }}}`)
	if info.call == nil || string(info.call.id) != "7.0" || string(info.call.tool) != `" refund\u003acreate "` ||
		string(info.call.arguments) != `{ "b": 1.0,"a":"\u0041s3cret" }` {
		t.Fatalf("call = %+v", info.call)
	}
	if info.MCPTool != "refund:create" {
		t.Errorf("MCPTool = %q, want it trimmed for policies", info.MCPTool)
	}
	if printed := fmt.Sprintf("%v %+v", info, info); strings.Contains(printed, "s3cret") {
		t.Errorf("printing RequestInfo shows the arguments: %s", printed)
	}

	for _, body := range []string{
		`{"jsonrpc":"2.0","method":"tools/call"}`,
		`{"jsonrpc":"2.0","method":"tools/call","params":{}}`,
	} {
		if c := parse(body).call; c == nil || c.id != nil || c.tool != nil || c.arguments != nil {
			t.Errorf("%s: call = %+v, want one with nothing in it", body, c)
		}
	}
	for _, body := range []string{
		`{"jsonrpc":"2.0","id":1,"method":"tools/list"}`,
		`{"model":"m","messages":[]}`,
	} {
		if c := parse(body).call; c != nil {
			t.Errorf("%s: call = %+v, want none", body, c)
		}
	}

	facts, err := structpb.NewStruct(map[string]any{
		"body": "object", "model": "", "jsonrpc": "2.0", "method": "tools/call", "tool": "refund:create",
	})
	if err != nil {
		t.Fatal(err)
	}
	remote := RequestInfo{Method: "POST", Path: "/mcp"}
	resolveRequestFacts(&authv3.AttributeContext{
		ContextExtensions: map[string]string{requestSourceKey: requestSourceMetadata},
		MetadataContext:   &corev3.Metadata{FilterMetadata: map[string]*structpb.Struct{requestFactsKey: facts}},
	}, true, &remote)
	if remote.Invalid != "" || remote.MCPTool != "refund:create" || remote.call != nil {
		t.Errorf("from metadata: %+v, want the tool and no call", remote)
	}
}
