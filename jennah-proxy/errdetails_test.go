package main

import (
	"testing"

	"google.golang.org/protobuf/reflect/protoregistry"
)

// TestErrorInfoTypeRegistered guards the blank errdetails import in main.go.
// grpc-gateway's error handler protojson-marshals the full google.rpc.Status,
// including any ErrorInfo detail attached by the gRPC handlers (e.g. trial
// expiry). That marshal resolves the detail's Any
// against this binary's global proto type registry; if google.rpc.ErrorInfo is
// not registered, marshaling fails and the client sees the opaque fallback
// {"code":13,"message":"failed to marshal error message"} instead of the real
// code/message/detail.
//
// This test deliberately does NOT import errdetails itself — go list confirms
// nothing else in the proxy links it — so the type is registered only via the
// blank import in main.go. Removing that import fails this test.
func TestErrorInfoTypeRegistered(t *testing.T) {
	const url = "type.googleapis.com/google.rpc.ErrorInfo"
	if _, err := protoregistry.GlobalTypes.FindMessageByURL(url); err != nil {
		t.Fatalf("%s not registered — the blank errdetails import in main.go was likely removed: %v", url, err)
	}
}
