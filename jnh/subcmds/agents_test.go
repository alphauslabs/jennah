package subcmds

import (
	"strings"
	"testing"

	agentpb "github.com/alphauslabs/jennah-sdk-go/jennah/agent/v1"
)

func agentInstance(status agentpb.AgentStatus, detail string) *agentpb.AgentInstance {
	return &agentpb.AgentInstance{AgentInstanceId: "a1", Status: status, StatusDetail: detail}
}

func TestAgentTerminal(t *testing.T) {
	// ACTIVE is terminal success — this is today's synchronous create response,
	// so --wait returns without polling.
	if done, err := agentTerminal(agentInstance(agentpb.AgentStatus_AGENT_STATUS_ACTIVE, "")); !done || err != nil {
		t.Fatalf("ACTIVE: done=%v err=%v, want done=true err=nil", done, err)
	}

	// PROVISIONING is not terminal — keep polling.
	if done, err := agentTerminal(agentInstance(agentpb.AgentStatus_AGENT_STATUS_PROVISIONING, "")); done || err != nil {
		t.Fatalf("PROVISIONING: done=%v err=%v, want done=false err=nil", done, err)
	}

	// FAILED is terminal and surfaces status_detail.
	done, err := agentTerminal(agentInstance(agentpb.AgentStatus_AGENT_STATUS_FAILED, "region quota exceeded"))
	if !done || err == nil {
		t.Fatalf("FAILED: done=%v err=%v, want done=true err!=nil", done, err)
	}
	if !strings.Contains(err.Error(), "region quota exceeded") {
		t.Fatalf("FAILED error = %q, want it to carry status_detail", err.Error())
	}

	// FAILED with no detail still errors, with a placeholder.
	if _, err := agentTerminal(agentInstance(agentpb.AgentStatus_AGENT_STATUS_FAILED, "")); err == nil {
		t.Fatal("FAILED with no detail: want an error")
	}

	// A nil agent, or one whose status the response omitted, is not terminal.
	if done, err := agentTerminal(nil); done || err != nil {
		t.Fatalf("nil: done=%v err=%v, want done=false err=nil", done, err)
	}
	if done, err := agentTerminal(&agentpb.AgentInstance{}); done || err != nil {
		t.Fatalf("unset status: done=%v err=%v, want done=false err=nil", done, err)
	}
}
