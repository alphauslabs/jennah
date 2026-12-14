package services

import (
	"context"
	"errors"
	"strings"

	agentpb "github.com/alphauslabs/jennah-sdk-go/jennah/agent/v1"
	"github.com/alphauslabs/jennah/pkg/agentstore"
	"github.com/alphauslabs/jennah/pkg/authctx"
	"github.com/alphauslabs/jennah/pkg/authstore"
	"github.com/golang/glog"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// DeclareMemoryVocabulary declares the vocabulary formed memory is classified
// against, for the caller's active enterprise or for one scope in it.
//
// Management-class at BOTH levels (settings.enterprise:update), so an agent
// cannot turn on or retune a formation behavior change for its own memory. The
// permission is enforced by the registry, not here.
func (s *memoryService) DeclareMemoryVocabulary(ctx context.Context, in *agentpb.DeclareMemoryVocabularyRequest) (*agentpb.DeclareMemoryVocabularyResponse, error) {
	id, ok := authctx.From(ctx)
	if !ok {
		return nil, status.Error(codes.Unauthenticated, "No caller identity was found.")
	}
	scopeID, err := s.resolveVocabularyScope(ctx, id.EnterpriseID, in.GetScopeId())
	if err != nil {
		return nil, err
	}

	// REQUIRED even when empty. An unset vocabulary is neither an empty
	// declaration nor a removal, and guessing which one the caller meant is how a
	// client that builds its request incrementally silently destroys the
	// vocabulary it meant to leave alone. Removal has its own RPC.
	if in.GetVocabulary() == nil {
		return nil, status.Error(codes.InvalidArgument,
			"The vocabulary field is required. A vocabulary carrying no entity classes is an EMPTY declaration, "+
				"which turns classification off at this level; to stop declaring one here entirely, "+
				"use RemoveMemoryVocabulary instead.")
	}

	v := vocabularyFromProto(in.GetVocabulary())
	if err := s.appdata.AuthStore.DeclareVocabulary(ctx, id.EnterpriseID, scopeID, v); err != nil {
		// ValidateVocabulary already returns a typed InvalidArgument naming the
		// bound or the class at fault, so it is relayed rather than flattened.
		if status.Code(err) == codes.InvalidArgument {
			return nil, err
		}
		glog.Errorf("DeclareMemoryVocabulary: ent=%s scope=%q: %v", id.EnterpriseID, scopeID, err)
		return nil, status.Error(codes.Internal, "Failed to declare the memory vocabulary.")
	}
	glog.Infof("DeclareMemoryVocabulary: ent=%s scope=%q classes=%d relations=%d by=%s",
		id.EnterpriseID, scopeID, len(v.EntityClasses), len(v.RelationTypes), id.UserID)

	return &agentpb.DeclareMemoryVocabularyResponse{Vocabulary: vocabularyToProto(v)}, nil
}

// RemoveMemoryVocabulary removes the declaration at one level, restoring
// inheritance at the scope level and leaving none at the enterprise level.
//
// Removes no memory: every entity already written keeps the class it was given.
func (s *memoryService) RemoveMemoryVocabulary(ctx context.Context, in *agentpb.RemoveMemoryVocabularyRequest) (*agentpb.RemoveMemoryVocabularyResponse, error) {
	id, ok := authctx.From(ctx)
	if !ok {
		return nil, status.Error(codes.Unauthenticated, "No caller identity was found.")
	}
	scopeID, err := s.resolveVocabularyScope(ctx, id.EnterpriseID, in.GetScopeId())
	if err != nil {
		return nil, err
	}
	if err := s.appdata.AuthStore.RemoveVocabulary(ctx, id.EnterpriseID, scopeID); err != nil {
		glog.Errorf("RemoveMemoryVocabulary: ent=%s scope=%q: %v", id.EnterpriseID, scopeID, err)
		return nil, status.Error(codes.Internal, "Failed to remove the memory vocabulary.")
	}
	glog.Infof("RemoveMemoryVocabulary: ent=%s scope=%q by=%s", id.EnterpriseID, scopeID, id.UserID)
	return &agentpb.RemoveMemoryVocabularyResponse{}, nil
}

// GetMemoryVocabulary reports the declaration AT one level and the vocabulary
// that RESOLVES for it, as two separate answers.
//
// Two fields because one cannot carry the difference. A scope that declares
// nothing and inherits, and a scope that declares an empty vocabulary and
// therefore classifies nothing, are different states that a single field would
// render identically.
//
// NOT management-class: reading what classifies a scope's memory is not the same
// act as changing it (settings.enterprise:read).
func (s *memoryService) GetMemoryVocabulary(ctx context.Context, in *agentpb.GetMemoryVocabularyRequest) (*agentpb.GetMemoryVocabularyResponse, error) {
	id, ok := authctx.From(ctx)
	if !ok {
		return nil, status.Error(codes.Unauthenticated, "No caller identity was found.")
	}
	scopeID, err := s.resolveVocabularyScope(ctx, id.EnterpriseID, in.GetScopeId())
	if err != nil {
		return nil, err
	}

	out := &agentpb.GetMemoryVocabularyResponse{}

	// The declaration at this level. ABSENT leaves the field nil, which is what
	// carries "declares nothing" as distinct from "declares nothing useful".
	decl, err := s.appdata.AuthStore.GetVocabulary(ctx, id.EnterpriseID, scopeID)
	switch {
	case err == nil:
		out.Declaration = vocabularyToProto(decl)
	case errors.Is(err, authstore.ErrVocabularyNotFound):
		// Leave nil.
	default:
		glog.Errorf("GetMemoryVocabulary: read declaration ent=%s scope=%q: %v", id.EnterpriseID, scopeID, err)
		return nil, status.Error(codes.Internal, "Failed to read the memory vocabulary.")
	}

	resolved, ok, err := s.appdata.AuthStore.ResolveVocabulary(ctx, id.EnterpriseID, scopeID)
	if err != nil {
		glog.Errorf("GetMemoryVocabulary: resolve ent=%s scope=%q: %v", id.EnterpriseID, scopeID, err)
		return nil, status.Error(codes.Internal, "Failed to resolve the memory vocabulary.")
	}
	if ok {
		out.Resolved = vocabularyToProto(resolved)
	}
	return out, nil
}

// resolveVocabularyScope validates the request's scope target and returns the
// stored ScopeId for it.
//
// An empty scope_id means the ENTERPRISE level and is returned as the sentinel
// without a lookup, since there is no scope to find. A non-empty one is resolved
// through the scope directory, so declaring a vocabulary for a scope that does
// not exist is NOT FOUND rather than a row that silently never resolves for
// anything. The directory is keyed by the caller's own enterprise, so this
// cannot reach another tenant's scope.
func (s *memoryService) resolveVocabularyScope(ctx context.Context, entID, requested string) (string, error) {
	scopeID := strings.TrimSpace(requested)
	if scopeID == authstore.EnterpriseScopeID {
		return authstore.EnterpriseScopeID, nil
	}
	_, err := s.appdata.AgentStore.GetAgent(ctx, entID, scopeID)
	switch {
	case err == nil:
		return scopeID, nil
	case errors.Is(err, agentstore.ErrAgentNotFound):
		return "", status.Errorf(codes.NotFound, "The scope %q was not found.", scopeID)
	default:
		glog.Errorf("resolveVocabularyScope: ent=%s scope=%q: %v", entID, scopeID, err)
		return "", status.Error(codes.Internal, "Failed to resolve the scope.")
	}
}

// vocabularyFromProto converts the wire shape to the stored document. A nil
// vocabulary is the caller's problem and is rejected before this is reached.
func vocabularyFromProto(in *agentpb.MemoryVocabulary) authstore.Vocabulary {
	v := authstore.Vocabulary{}
	for _, c := range in.GetEntityClasses() {
		v.EntityClasses = append(v.EntityClasses, authstore.EntityClass{
			Name:        strings.TrimSpace(c.GetName()),
			Description: strings.TrimSpace(c.GetDescription()),
		})
	}
	for _, r := range in.GetRelationTypes() {
		rt := authstore.RelationType{
			Name:        strings.TrimSpace(r.GetName()),
			Description: strings.TrimSpace(r.GetDescription()),
		}
		for _, sig := range r.GetSignatures() {
			rt.Signatures = append(rt.Signatures, authstore.RelationSignature{
				SourceClass: strings.TrimSpace(sig.GetSourceClass()),
				TargetClass: strings.TrimSpace(sig.GetTargetClass()),
			})
		}
		v.RelationTypes = append(v.RelationTypes, rt)
	}
	return v
}

// vocabularyToProto converts the stored document back to the wire shape. It
// always returns a non-nil message: the CALLER decides whether to set the field,
// because presence is what carries "declared" and this function cannot know
// which level it is describing.
func vocabularyToProto(v authstore.Vocabulary) *agentpb.MemoryVocabulary {
	out := &agentpb.MemoryVocabulary{}
	for _, c := range v.EntityClasses {
		out.EntityClasses = append(out.EntityClasses, &agentpb.EntityClass{
			Name: c.Name, Description: c.Description,
		})
	}
	for _, r := range v.RelationTypes {
		rt := &agentpb.RelationType{Name: r.Name, Description: r.Description}
		for _, sig := range r.Signatures {
			rt.Signatures = append(rt.Signatures, &agentpb.RelationSignature{
				SourceClass: sig.SourceClass, TargetClass: sig.TargetClass,
			})
		}
		out.RelationTypes = append(out.RelationTypes, rt)
	}
	return out
}
