package services

import (
	"context"
	"encoding/base64"
	"testing"

	agentpb "github.com/alphauslabs/jennah-sdk-go/jennah/agent/v1"
	"github.com/alphauslabs/jennah/jennah/app"
	"github.com/alphauslabs/jennah/pkg/agentstore"
	"github.com/alphauslabs/jennah/pkg/pagetoken"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// fix-listing-page-token-errors: the agent and scope listings answer an
// uninterpretable page token with INVALID_ARGUMENT, not INTERNAL. The store has
// no Spanner client: the refusal happens before any query, so none is needed.
func TestListings_UninterpretableTokenIsInvalidArgument(t *testing.T) {
	ctx := callerCtx(t, "ent-1")
	appdata := &app.Data{AgentStore: &agentstore.Store{}}
	agents := &agentService{ctx: context.Background(), appdata: appdata}
	scopes := &scopeService{ctx: context.Background(), appdata: appdata}

	for name, tok := range map[string]string{
		"not base64": "!!!not base64!!!",
		"not utf-8":  base64.RawURLEncoding.EncodeToString([]byte("\xff\xfe")),
	} {
		_, err := agents.ListAgents(ctx, &agentpb.ListAgentsRequest{PageToken: tok})
		if status.Code(err) != codes.InvalidArgument || status.Convert(err).Message() != pagetoken.Message {
			t.Errorf("ListAgents %s: got %v, want InvalidArgument with pagetoken.Message", name, err)
		}
		_, err = scopes.ListScopes(ctx, &agentpb.ListScopesRequest{PageToken: tok})
		if status.Code(err) != codes.InvalidArgument || status.Convert(err).Message() != pagetoken.Message {
			t.Errorf("ListScopes %s: got %v, want InvalidArgument with pagetoken.Message", name, err)
		}
	}
}
