package authz

// Submitted formations (add-remote-mcp).
//
// SubmitFormation is FormMemory accepted now and run later, and the remote MCP
// endpoint calls both new methods with whatever key a host was configured with. So
// the properties pinned here are the ones that decide whether that works at all:
// both are data-plane (a key can hold their permissions), and each takes exactly
// the permission of the memory operation it stands in for.

import (
	"testing"

	agentpb "github.com/alphauslabs/jennah-sdk-go/jennah/agent/v1"
)

func TestSubmittedFormationPermissions(t *testing.T) {
	for method, want := range map[string]Permission{
		// The same write as FormMemory, so the same permission: a role that may
		// form memory may submit a formation, and no role gains one without it.
		agentpb.MemoryService_SubmitFormation_FullMethodName: AgentMemoryWrite,
		// A finished formation's receipt names what was stored, so reading one is
		// reading memory.
		agentpb.MemoryService_GetFormation_FullMethodName: AgentMemoryRead,
	} {
		got, ok := RequiredPermission(method)
		if !ok {
			t.Errorf("%s is not registered", method)
			continue
		}
		if got != want {
			t.Errorf("%s requires %q, want %q", method, got, want)
		}
		if IsManagement(got) {
			t.Errorf("%s requires management-class %q, which no API key can hold; the remote MCP endpoint could never call it", method, got)
		}
	}

	form, _ := RequiredPermission(agentpb.MemoryService_FormMemory_FullMethodName)
	submit, _ := RequiredPermission(agentpb.MemoryService_SubmitFormation_FullMethodName)
	if form != submit {
		t.Errorf("SubmitFormation requires %q but FormMemory requires %q; one write must not be reachable under two permissions", submit, form)
	}
}
