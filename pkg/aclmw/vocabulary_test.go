package aclmw

// Reach on the memory-vocabulary surface (fix-vocabulary-permissions).
//
// These operations used to live on AuthService, which this package deliberately
// leaves outside the selector layer. Their requests carried a scope_id that
// NOTHING checked: a caller holding the management permission could retune the
// classification of any scope in the enterprise, including a subject scope whose
// per-person memory they could not read.
//
// Moving them onto MemoryService is what fixed it, and the fix is the absence of
// code rather than the presence of any: the interceptor below already enforced
// this rule for every other scoped method. These tests assert that the new
// methods actually landed inside it, because "we moved the RPC" and "the rule now
// applies" are different claims and only the second one matters.

import (
	"testing"

	agentpb "github.com/alphauslabs/jennah-sdk-go/jennah/agent/v1"
	"github.com/alphauslabs/jennah/pkg/authz"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// vocabularyMethods is the set under test, one per verb. The rule is the same for
// all three: the read is gated exactly as the writes are, because a caller who
// could read the vocabulary of a scope they cannot reach would learn both that the
// scope exists and how its memory is typed.
var vocabularyMethods = map[string]any{
	agentpb.MemoryService_DeclareMemoryVocabulary_FullMethodName: &agentpb.DeclareMemoryVocabularyRequest{},
	agentpb.MemoryService_RemoveMemoryVocabulary_FullMethodName:  &agentpb.RemoveMemoryVocabularyRequest{},
	agentpb.MemoryService_GetMemoryVocabulary_FullMethodName:     &agentpb.GetMemoryVocabularyRequest{},
}

// withScope returns the request for method, naming scopeID.
func vocabularyRequest(method, scopeID string) any {
	switch method {
	case agentpb.MemoryService_DeclareMemoryVocabulary_FullMethodName:
		return &agentpb.DeclareMemoryVocabularyRequest{ScopeId: scopeID}
	case agentpb.MemoryService_RemoveMemoryVocabulary_FullMethodName:
		return &agentpb.RemoveMemoryVocabularyRequest{ScopeId: scopeID}
	default:
		return &agentpb.GetMemoryVocabularyRequest{ScopeId: scopeID}
	}
}

// A scope-level call by a caller with no covering selector is refused, and the
// refusal reads as the scope's own not-found rather than as a permission error.
func TestVocabularyScopeLevelRequiresReach(t *testing.T) {
	for method := range vocabularyMethods {
		t.Run(method, func(t *testing.T) {
			g := grantWith(authz.NewSet(authz.AgentVocabularyManage, authz.AgentVocabularyRead), "support.*")
			ran, err := invoke(t, member(), g, method, vocabularyRequest(method, "finance.ledger"))
			if ran {
				t.Error("the handler ran for a scope the caller cannot reach")
			}
			if status.Code(err) != codes.NotFound {
				t.Fatalf("err = %v, want NotFound: a reach refusal must not be distinguishable from the "+
					"answer for a scope that does not exist", err)
			}
		})
	}
}

// The enterprise level names no scope, so there is nothing to reach. A caller with
// the permission and NO selectors at all must still be able to declare the default.
//
// This is the case that would break if the methods were ever given a path
// parameter or a defaulted scope: the interceptor skips its check only because the
// id is empty.
func TestVocabularyEnterpriseLevelNeedsNoReach(t *testing.T) {
	for method := range vocabularyMethods {
		t.Run(method, func(t *testing.T) {
			g := &authz.Grant{Permissions: authz.NewSet(authz.AgentVocabularyManage, authz.AgentVocabularyRead)}
			ran, err := invoke(t, member(), g, method, vocabularyRequest(method, ""))
			if err != nil || !ran {
				t.Fatalf("ran=%v err=%v, want the enterprise level to pass with no selectors: it names no scope", ran, err)
			}
		})
	}
}

// Reach in the wrong namespace funds nothing. An administrator delegated reach over
// a fleet of agent workspaces must not thereby be able to retune the vocabulary of
// a subject scope, whose per-person memory is the more sensitive of the two.
func TestVocabularyNamespaceFollowsScopeKind(t *testing.T) {
	r := kinds(map[string]authz.Namespace{
		"subj.alice":  authz.NamespaceSubject,
		"support.bot": authz.NamespaceAgent,
	})
	method := agentpb.MemoryService_DeclareMemoryVocabulary_FullMethodName

	// Agent reach covering BOTH ids by pattern. The agent-kind scope passes.
	g := grantWith(authz.NewSet(authz.AgentVocabularyManage), "*")
	ran, err := invokeKinds(t, r, member(), g, method, vocabularyRequest(method, "support.bot"))
	if err != nil || !ran {
		t.Fatalf("agent-kind scope: ran=%v err=%v, want it allowed by agent reach", ran, err)
	}

	// The same blanket AGENT reach does not reach a SUBJECT scope.
	ran, err = invokeKinds(t, r, member(), g, method, vocabularyRequest(method, "subj.alice"))
	if ran {
		t.Error("blanket agent reach declared a vocabulary for a subject scope")
	}
	if status.Code(err) != codes.NotFound {
		t.Fatalf("err = %v, want NotFound", err)
	}
}

// Reach does not substitute for the permission, and the permission does not
// substitute for reach. This interceptor only answers the second half; the first is
// authorizemw's, and the test states the boundary so neither is mistaken for the
// other.
//
// A caller with reach and no permission passes THIS interceptor and is refused
// earlier in the chain, which is why the assertion is about the interceptor's own
// answer rather than about the call succeeding.
func TestVocabularyReachIsNotThePermissionCheck(t *testing.T) {
	method := agentpb.MemoryService_DeclareMemoryVocabulary_FullMethodName
	g := grantWith(authz.NewSet(), "support.*") // reach, no permissions at all
	ran, err := invoke(t, member(), g, method, vocabularyRequest(method, "support.bot"))
	if err != nil || !ran {
		t.Fatalf("ran=%v err=%v: this interceptor checks reach only, so it must pass a reachable scope "+
			"and leave the permission to authorizemw", ran, err)
	}
}
