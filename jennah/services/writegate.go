package services

import (
	"context"

	agentpb "github.com/alphauslabs/jennah-sdk-go/jennah/agent/v1"
	"github.com/alphauslabs/jennah/pkg/entitlements"
	"github.com/golang/glog"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/structpb"
)

// This file is the memory write gate's hook on the public write RPCs
// (add-free-cost-bounds, design D3 and D4). It runs in the public CommitMemory
// wrapper only, which SupersedeChunk and SupersedeEdge also go through. Formation
// commits through commitMemory directly, so it is exempt by construction: no
// context mark exists that a caller could forge.

// admitWrite refuses a public memory write that carries an item over the caller's
// size cap, or that the write gate does not admit. The size check runs first, so a
// malformed request never spends rate or allowance; both run before anything is
// resolved, translated or written.
func (s *memoryService) admitWrite(ctx context.Context, in *agentpb.CommitMemoryRequest) error {
	if err := checkItemSizes(ctx, in); err != nil {
		return err
	}
	return s.appdata.WriteGate.Admit(ctx, commitWeight(in))
}

// commitWeight is the number of memory items a commit writes, which is what the
// write gate's daily allowance counts: one per chunk, node, edge, log step, and
// supersession. A rewrite of an existing item counts like a new one, because it is
// embedded and written again.
func commitWeight(in *agentpb.CommitMemoryRequest) int64 {
	n := int64(len(in.GetVectors()))
	if g := in.GetGraph(); g != nil {
		n += int64(len(g.GetNodes()) + len(g.GetEdges()))
	}
	if in.GetLog() != nil {
		n++
	}
	if sup := in.GetSupersessions(); sup != nil {
		n += int64(len(sup.GetEdges()) + len(sup.GetChunks()))
	}
	return n
}

// checkItemSizes refuses the whole request when any item's caller-supplied content
// exceeds the tier's MaxMemoryItemBytes, or its log step exceeds MaxLogStepBytes. Size is the bytes of the content the
// caller supplies: a chunk's raw content, a node's label, type and properties, an
// edge's relationship type and properties (by encoded size), and every item's
// metadata keys and values. A precomputed embedding does not count; its size is fixed by the
// database. Refuses rather than clamps, as the submission cap does: a truncated
// item would store something the caller did not write.
func checkItemSizes(ctx context.Context, in *agentpb.CommitMemoryRequest) error {
	st, ok := entitlements.From(ctx)
	if !ok {
		return nil
	}
	max, logMax := st.Ent().MaxMemoryItemBytes, st.Ent().MaxLogStepBytes
	capped := func(m int64) bool { return m != entitlements.Unlimited && m > 0 }
	if !capped(max) && !capped(logMax) {
		return nil
	}
	const itemContent = "raw content, label, type, properties and metadata; a precomputed embedding does not count"
	check := func(kind, id string, size int, max int64, content string) error {
		if !capped(max) || int64(size) <= max {
			return nil
		}
		enforced := entitlements.EnforcedFor(entitlements.LimitMemoryItemBytes, st.Tier)
		action := "would-refuse"
		if enforced {
			action = "refused"
		}
		glog.Warningf("entitlements: limit=%s tier=%s kind=%s id=%s size=%d max=%d enforced=%v action=%s",
			entitlements.LimitMemoryItemBytes, st.Tier, kind, id, size, max, enforced, action)
		if !enforced {
			return nil
		}
		return status.Errorf(codes.InvalidArgument,
			"The %s %q is %d bytes, over the %s plan's largest %s of %d bytes (%s). Nothing in this request was written.",
			kind, id, size, st.Tier, kind, max, content)
	}
	if l := in.GetLog(); l != nil {
		if err := check("log step", l.GetStepId(), logStepSize(l), logMax,
			"thought process, tool used, tool input and output, and metadata"); err != nil {
			return err
		}
	}
	for _, v := range in.GetVectors() {
		if err := check("chunk", v.GetChunkId(), chunkSize(v), max, itemContent); err != nil {
			return err
		}
	}
	if g := in.GetGraph(); g != nil {
		for _, n := range g.GetNodes() {
			if err := check("node", n.GetNodeId(), nodeSize(n), max, itemContent); err != nil {
				return err
			}
		}
		for _, e := range g.GetEdges() {
			if err := check("edge", e.GetEdgeId(), edgeSize(e), max, itemContent); err != nil {
				return err
			}
		}
	}
	if sup := in.GetSupersessions(); sup != nil {
		for _, cs := range sup.GetChunks() {
			if err := check("chunk", cs.GetNewChunk().GetChunkId(), chunkSize(cs.GetNewChunk()), max, itemContent); err != nil {
				return err
			}
		}
		for _, es := range sup.GetEdges() {
			if err := check("edge", es.GetNewEdge().GetEdgeId(), edgeSize(es.GetNewEdge()), max, itemContent); err != nil {
				return err
			}
		}
	}
	return nil
}

func chunkSize(v *agentpb.VectorChunk) int {
	return len(v.GetRawContent()) + metadataSize(v.GetMetadata())
}

func nodeSize(n *agentpb.GraphNode) int {
	return len(n.GetLabel()) + len(n.GetNodeType()) + propertiesSize(n.GetProperties()) + metadataSize(n.GetMetadata())
}

func edgeSize(e *agentpb.GraphEdge) int {
	return len(e.GetRelationshipType()) + propertiesSize(e.GetProperties()) + metadataSize(e.GetMetadata())
}

func logStepSize(l *agentpb.ExecutionLogStep) int {
	return len(l.GetThoughtProcess()) + len(l.GetToolUsed()) + len(l.GetToolInput()) + len(l.GetToolOutput()) +
		metadataSize(l.GetMetadata())
}

func metadataSize(md map[string]string) int {
	n := 0
	for k, v := range md {
		n += len(k) + len(v)
	}
	return n
}

// propertiesSize measures properties by their encoded size as sent. That is
// within a few bytes per field of the JSON they are stored as (see structToJSON),
// and it costs no allocation: building the map and serializing it to JSON took about
// 5us per item, on every write the cap applies to.
func propertiesSize(p *structpb.Struct) int {
	if p == nil {
		return 0
	}
	return proto.Size(p)
}
