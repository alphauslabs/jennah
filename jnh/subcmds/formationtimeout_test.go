package subcmds

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	agentpb "github.com/alphauslabs/jennah-sdk-go/jennah/agent/v1"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
)

// add-formation-cli: a formation is not bounded by the general request timeout.
// The platform lets a formation run for minutes, and abandoning the request is
// expected to cancel it there, so the CLI must not give up first.

func TestNewClientBoundsFormationByThePlatformCeiling(t *testing.T) {
	c := newClient("https://example.test")
	if c.http.Timeout != generalTimeout {
		t.Errorf("general timeout = %v, want %v", c.http.Timeout, generalTimeout)
	}
	if c.formation.Timeout != 30*time.Minute {
		t.Errorf("formation timeout = %v, want 30m (the platform's request ceiling)", c.formation.Timeout)
	}
}

// A formation slower than the general timeout completes; any other call that slow
// still fails at the general bound.
func TestFormationOutlivesTheGeneralTimeout(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(300 * time.Millisecond)
		if strings.HasSuffix(r.URL.Path, "/memory:form") {
			writeProto(w, &agentpb.FormMemoryResponse{ScopeId: "a"})
			return
		}
		writeProto(w, &agentpb.CommitMemoryResponse{})
	}))
	defer srv.Close()
	c := &apiClient{
		endpoint:  srv.URL,
		http:      &http.Client{Timeout: 100 * time.Millisecond},
		formation: &http.Client{Timeout: 5 * time.Second},
	}
	ctx := context.Background()

	var out agentpb.FormMemoryResponse
	if _, err := c.formMemory(ctx, "tok", agentPath, "a", &agentpb.FormMemoryRequest{
		Turns: []*agentpb.ConversationTurn{{Role: agentpb.TurnRole_TURN_ROLE_USER, Content: "hi"}},
	}, &out); err != nil {
		t.Fatalf("a formation slower than the general timeout failed: %v", err)
	}
	if out.GetScopeId() != "a" {
		t.Fatalf("receipt = %+v", &out)
	}

	var cout agentpb.CommitMemoryResponse
	_, err := c.commitMemory(ctx, "tok", agentPath, "a", &agentpb.CommitMemoryRequest{}, &cout)
	if err == nil {
		t.Fatal("a non-formation call slower than the general timeout must still time out")
	}
	var te interface{ Timeout() bool }
	if !errors.As(err, &te) || !te.Timeout() {
		t.Fatalf("commit error = %v, want a client timeout", err)
	}
}

// writeProto answers a fake gateway request with m as protojson.
func writeProto(w http.ResponseWriter, m proto.Message) {
	b, err := protojson.Marshal(m)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write(b)
}
