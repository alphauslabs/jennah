package services

import (
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	agentpb "github.com/alphauslabs/jennah-sdk-go/jennah/agent/v1"
	"github.com/alphauslabs/jennah/pkg/agentstore"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/structpb"
)

// The truncation state crossing the wire has THREE states, not two, and the
// third is the point (add-vector-chunk-fidelity): a chunk whose state was never
// measured must arrive ABSENT, not false. If it ever arrives as false, a caller
// auditing for silently-truncated history reads unmeasured chunks as known-good —
// which is the failure this whole change exists to remove. Because proto3 sends
// nothing for a zero value, that distinction lives entirely in this mapping.
func TestChunkInfoToPBTruncationPresence(t *testing.T) {
	updated := time.Date(2026, 7, 31, 12, 0, 0, 0, time.UTC)

	t.Run("unknown state is absent, never false", func(t *testing.T) {
		// A chunk written before truncation tracking existed: both columns NULL.
		got := chunkInfoToPB(agentstore.ChunkInfo{ChunkID: "old", RawContent: "x", UpdatedAt: updated})
		if got.Truncated != nil {
			t.Fatalf("unmeasured chunk reported Truncated=%v; it must be absent so unknown is not read as known-good", *got.Truncated)
		}
		if got.TokenCount != nil {
			t.Fatalf("unmeasured chunk invented a TokenCount=%d", *got.TokenCount)
		}
		// The getters collapse absent to the zero value, which is exactly why the
		// pointer — not the getter — is what a caller must consult.
		if got.GetTruncated() {
			t.Fatal("GetTruncated() should be false for absent, but presence must still be checked via the pointer")
		}
	})

	t.Run("measured untruncated is present and false", func(t *testing.T) {
		f := false
		n := int64(128)
		got := chunkInfoToPB(agentstore.ChunkInfo{
			ChunkID:    "clean",
			Truncated:  &f,
			TokenCount: &n,
		})
		if got.Truncated == nil {
			t.Fatal("measured-untruncated chunk arrived absent; false and unknown must stay distinguishable")
		}
		if *got.Truncated {
			t.Fatalf("Truncated = true, want false")
		}
		if got.TokenCount == nil || *got.TokenCount != 128 {
			t.Fatalf("TokenCount = %v, want 128", got.TokenCount)
		}
	})

	t.Run("truncated is present and true", func(t *testing.T) {
		tr := true
		n := int64(2048)
		got := chunkInfoToPB(agentstore.ChunkInfo{
			ChunkID:    "degraded",
			Truncated:  &tr,
			TokenCount: &n,
		})
		if got.Truncated == nil || !*got.Truncated {
			t.Fatalf("Truncated = %v, want true", got.Truncated)
		}
		if got.TokenCount == nil || *got.TokenCount != 2048 {
			t.Fatalf("TokenCount = %v, want 2048", got.TokenCount)
		}
	})

	t.Run("a measured flag with no token count keeps each field independent", func(t *testing.T) {
		// The bring-your-own-vector shape: Truncated FALSE (the platform embedded
		// nothing, so it truncated nothing) with no token count ever measured.
		f := false
		got := chunkInfoToPB(agentstore.ChunkInfo{
			ChunkID:   "byo",
			Truncated: &f,
		})
		if got.Truncated == nil || *got.Truncated {
			t.Fatalf("Truncated = %v, want present-and-false for a caller-supplied embedding", got.Truncated)
		}
		if got.TokenCount != nil {
			t.Fatalf("TokenCount = %d, want absent: no count was measured for a caller-supplied embedding", *got.TokenCount)
		}
	})
}

// A match's validity window crosses the wire with its absences intact
// (fix-match-validity-end): an open window sends no end, so a default-arm response
// is unchanged, and a closed one sends the end, so an as_of_valid read can show a
// passage retired since. Run for both result shapes: a single-scope match carries
// no scope id, a multi-scope one does.
func TestSemanticMatchToPBValidityWindow(t *testing.T) {
	start := time.Date(2026, 9, 1, 0, 0, 0, 0, time.UTC)
	end := time.Date(2026, 10, 7, 8, 7, 30, 0, time.UTC)
	for _, scope := range []string{"", "code.code-reviewer-agent"} {
		t.Run("scope="+scope, func(t *testing.T) {
			open := semanticMatchToPB(agentstore.SemanticMatch{ScopeID: scope, ChunkID: "c1", RawContent: "x",
				ValidAt: &start})
			if open.GetScopeId() != scope {
				t.Fatalf("ScopeId = %q, want %q", open.GetScopeId(), scope)
			}
			if !open.GetValidAt().AsTime().Equal(start) {
				t.Errorf("ValidAt = %v, want %v", open.GetValidAt(), start)
			}
			if open.InvalidAt != nil {
				t.Errorf("an open window sent InvalidAt = %v; it must stay absent", open.InvalidAt)
			}

			closed := semanticMatchToPB(agentstore.SemanticMatch{ScopeID: scope, ChunkID: "c1", RawContent: "x",
				ValidAt: &start, InvalidAt: &end})
			if closed.InvalidAt == nil || !closed.GetInvalidAt().AsTime().Equal(end) {
				t.Errorf("a closed window sent InvalidAt = %v, want %v", closed.InvalidAt, end)
			}

			undated := semanticMatchToPB(agentstore.SemanticMatch{ScopeID: scope, ChunkID: "c1", RawContent: "x"})
			if undated.ValidAt != nil || undated.InvalidAt != nil {
				t.Errorf("a chunk with no recorded window sent ValidAt=%v InvalidAt=%v; both must stay absent",
					undated.ValidAt, undated.InvalidAt)
			}
		})
	}
}

// Filter validation is the caller-facing edge of the metadata surface
// (add-vector-chunk-fidelity): the cap, the key charset, and — the one that
// matters most — refusing an operator this version does not implement instead of
// silently treating it as equality. A filter that quietly means something other
// than what was asked returns a plausible but wrong result set, which is worse
// than a refusal because nothing surfaces the discrepancy.
func TestToStoreMetadataFilters(t *testing.T) {
	t.Run("no filters maps to nil", func(t *testing.T) {
		got, err := toStoreMetadataFilters(metaSectionSemantic, nil)
		if err != nil || got != nil {
			t.Fatalf("got (%v, %v), want (nil, nil)", got, err)
		}
	})

	t.Run("equality and unspecified both map to equality", func(t *testing.T) {
		got, err := toStoreMetadataFilters(metaSectionSemantic, []*agentpb.MetadataFilter{
			{Key: "source", Value: "slack", Operator: agentpb.MetadataFilter_OPERATOR_EQUALS},
			{Key: "day", Value: "2026-07-30"}, // operator omitted: an older client
		})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if len(got) != 2 || got[0].Key != "source" || got[1].Value != "2026-07-30" {
			t.Fatalf("filters mapped wrong: %+v", got)
		}
	})

	// Every proto operator must map to the store counterpart that means the same
	// thing (add-metadata-filter-operators). The mapping is hand-written rather
	// than arithmetic on the enum value, so a transposition here would be silent:
	// a caller asking for `>` would get `<` and see a plausible, wrong result set.
	t.Run("every implemented operator maps to its counterpart", func(t *testing.T) {
		for _, tc := range []struct {
			proto agentpb.MetadataFilter_Operator
			want  agentstore.MetadataOp
		}{
			{agentpb.MetadataFilter_OPERATOR_UNSPECIFIED, agentstore.MetaOpEqual},
			{agentpb.MetadataFilter_OPERATOR_EQUALS, agentstore.MetaOpEqual},
			{agentpb.MetadataFilter_OPERATOR_LESS_THAN, agentstore.MetaOpLess},
			{agentpb.MetadataFilter_OPERATOR_LESS_THAN_OR_EQUAL, agentstore.MetaOpLessOrEqual},
			{agentpb.MetadataFilter_OPERATOR_GREATER_THAN, agentstore.MetaOpGreater},
			{agentpb.MetadataFilter_OPERATOR_GREATER_THAN_OR_EQUAL, agentstore.MetaOpGreaterOrEqual},
		} {
			got, err := toStoreMetadataFilters(metaSectionSemantic, []*agentpb.MetadataFilter{
				{Key: "date", Value: "2026-07-01", Operator: tc.proto},
			})
			if err != nil {
				t.Fatalf("operator %v: unexpected error: %v", tc.proto, err)
			}
			if len(got) != 1 || got[0].Op != tc.want {
				t.Fatalf("operator %v mapped to %v, want %v", tc.proto, got[0].Op, tc.want)
			}
		}
	})

	t.Run("a mixed-operator section maps through intact", func(t *testing.T) {
		got, err := toStoreMetadataFilters(metaSectionSemantic, []*agentpb.MetadataFilter{
			{Key: "source", Value: "daily"}, // omitted operator
			{Key: "date", Value: "2026-07-01", Operator: agentpb.MetadataFilter_OPERATOR_GREATER_THAN_OR_EQUAL},
			{Key: "date", Value: "2026-07-31", Operator: agentpb.MetadataFilter_OPERATOR_LESS_THAN_OR_EQUAL},
		})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		want := []agentstore.MetadataFilter{
			{Key: "source", Value: "daily", Op: agentstore.MetaOpEqual},
			{Key: "date", Value: "2026-07-01", Op: agentstore.MetaOpGreaterOrEqual},
			{Key: "date", Value: "2026-07-31", Op: agentstore.MetaOpLessOrEqual},
		}
		if len(got) != len(want) {
			t.Fatalf("mapped %d filters, want %d", len(got), len(want))
		}
		for i := range want {
			if got[i] != want[i] {
				t.Fatalf("filter %d = %+v, want %+v", i, got[i], want[i])
			}
		}
	})

	t.Run("unimplemented operator is refused, not reinterpreted", func(t *testing.T) {
		_, err := toStoreMetadataFilters(metaSectionSemantic, []*agentpb.MetadataFilter{
			{Key: "day", Value: "2026-07-01", Operator: agentpb.MetadataFilter_Operator(99)},
		})
		if status.Code(err) != codes.Unimplemented {
			t.Fatalf("got %v, want Unimplemented", err)
		}
	})

	// The cap and the key charset are not relaxed for the ordered comparisons —
	// a range filter can name a hostile key exactly as an equality can.
	t.Run("validation applies to every operator", func(t *testing.T) {
		cmp := agentpb.MetadataFilter_OPERATOR_GREATER_THAN

		if _, err := toStoreMetadataFilters(metaSectionSemantic, []*agentpb.MetadataFilter{
			{Key: "has space", Value: "v", Operator: cmp},
		}); status.Code(err) != codes.InvalidArgument {
			t.Fatalf("bad key with a comparison operator: got %v, want InvalidArgument", err)
		}

		var many []*agentpb.MetadataFilter
		for i := 0; i <= agentstore.MaxMetadataFilters; i++ {
			many = append(many, &agentpb.MetadataFilter{Key: fmt.Sprintf("k%d", i), Value: "v", Operator: cmp})
		}
		if _, err := toStoreMetadataFilters(metaSectionSemantic, many); status.Code(err) != codes.InvalidArgument {
			t.Fatalf("over cap with comparison operators: got %v, want InvalidArgument", err)
		}
	})

	t.Run("over the cap is InvalidArgument", func(t *testing.T) {
		var many []*agentpb.MetadataFilter
		for i := 0; i <= agentstore.MaxMetadataFilters; i++ {
			many = append(many, &agentpb.MetadataFilter{Key: fmt.Sprintf("k%d", i), Value: "v"})
		}
		if _, err := toStoreMetadataFilters(metaSectionSemantic, many); status.Code(err) != codes.InvalidArgument {
			t.Fatalf("got %v, want InvalidArgument", err)
		}
		// Exactly at the cap is allowed.
		if _, err := toStoreMetadataFilters(metaSectionSemantic, many[:agentstore.MaxMetadataFilters]); err != nil {
			t.Fatalf("cap-many filters rejected: %v", err)
		}
	})

	t.Run("bad key is InvalidArgument", func(t *testing.T) {
		for _, k := range []string{"", "has space", "quote'", "a$b", strings.Repeat("k", 129)} {
			if _, err := toStoreMetadataFilters(metaSectionSemantic, []*agentpb.MetadataFilter{{Key: k, Value: "v"}}); status.Code(err) != codes.InvalidArgument {
				t.Fatalf("key %q: got %v, want InvalidArgument", k, err)
			}
		}
	})

	t.Run("values are unconstrained", func(t *testing.T) {
		// Only KEYS are charset-constrained; a value is opaque data and binds as a
		// parameter, so hostile content is a non-event.
		got, err := toStoreMetadataFilters(metaSectionSemantic, []*agentpb.MetadataFilter{
			{Key: "note", Value: `x'); DROP TABLE AgentVectorMeta; --`},
		})
		if err != nil {
			t.Fatalf("hostile value rejected: %v", err)
		}
		if got[0].Value != `x'); DROP TABLE AgentVectorMeta; --` {
			t.Fatalf("value altered: %q", got[0].Value)
		}
	})
}

// validateMetadata is the single rule for every item kind (add-uniform-metadata).
// The capability's central promise is that a key is accepted or rejected the SAME
// WAY on a chunk, a graph node, a graph edge, and a log step, so the test that
// matters is not that a bad key is refused — it is that the four kinds refuse it
// identically, differing only in the noun naming the item.
func TestValidateMetadata(t *testing.T) {
	kinds := []string{metaKindChunk, metaKindNode, metaKindEdge, metaKindStep}

	t.Run("a bad key is rejected identically on every kind", func(t *testing.T) {
		for _, k := range []string{"", "has space", "quote'", "a$b", strings.Repeat("k", 129)} {
			for _, kind := range kinds {
				err := validateMetadata(kind, "item-1", map[string]string{k: "v"})
				if status.Code(err) != codes.InvalidArgument {
					t.Fatalf("kind %q key %q: got %v, want InvalidArgument", kind, k, err)
				}
			}
		}
	})

	t.Run("an over-large set is rejected identically on every kind", func(t *testing.T) {
		over := map[string]string{}
		for i := 0; i <= agentstore.MaxMetadataKeysPerItem; i++ {
			over[fmt.Sprintf("k%d", i)] = "v"
		}
		at := map[string]string{}
		for i := 0; i < agentstore.MaxMetadataKeysPerItem; i++ {
			at[fmt.Sprintf("k%d", i)] = "v"
		}
		for _, kind := range kinds {
			if err := validateMetadata(kind, "item-1", over); status.Code(err) != codes.InvalidArgument {
				t.Fatalf("kind %q over the bound: got %v, want InvalidArgument", kind, err)
			}
			if err := validateMetadata(kind, "item-1", at); err != nil {
				t.Fatalf("kind %q exactly at the bound was rejected: %v", kind, err)
			}
		}
	})

	// Sharing the mechanism must not have moved the wording a chunk caller already
	// sees. Both chunk messages are pinned literally, because the refactor's only
	// observable risk was that the extracted form phrased them differently.
	t.Run("chunk rejection text is unchanged by the extraction", func(t *testing.T) {
		over := map[string]string{}
		for i := 0; i <= agentstore.MaxMetadataKeysPerItem; i++ {
			over[fmt.Sprintf("k%d", i)] = "v"
		}
		err := validateMetadata(metaKindChunk, "c1", over)
		want := `The chunk "c1" carries 33 metadata keys but at most 32 are allowed.`
		if status.Convert(err).Message() != want {
			t.Fatalf("count message = %q, want %q", status.Convert(err).Message(), want)
		}

		err = validateMetadata(metaKindChunk, "c1", map[string]string{"has space": "v"})
		want = `The metadata key "has space" on chunk "c1" is not allowed: keys may contain only letters, digits, underscore, dot, and hyphen, and must be 1-128 characters.`
		if status.Convert(err).Message() != want {
			t.Fatalf("key message = %q, want %q", status.Convert(err).Message(), want)
		}
	})

	// A value carries no charset rule — it binds as a parameter, so hostile content
	// is a non-event, and the published contract says "any string". The only bound
	// is the length the Value column itself imposes, which exists so an oversized
	// value is a clean InvalidArgument instead of a failed transaction.
	t.Run("values are opaque up to the column bound", func(t *testing.T) {
		if err := validateMetadata(metaKindStep, "s1", map[string]string{
			"note": `x'); DROP TABLE AgentExecutionLogMeta; --`,
		}); err != nil {
			t.Fatalf("hostile value rejected: %v", err)
		}
		if err := validateMetadata(metaKindStep, "s1", map[string]string{
			"big": strings.Repeat("x", agentstore.MaxMetadataValueLen+1),
		}); status.Code(err) != codes.InvalidArgument {
			t.Fatalf("over-long value: got %v, want InvalidArgument", err)
		}
	})

	t.Run("an empty or nil set is accepted", func(t *testing.T) {
		for _, kind := range kinds {
			if err := validateMetadata(kind, "item-1", nil); err != nil {
				t.Fatalf("kind %q nil set: %v", kind, err)
			}
			if err := validateMetadata(kind, "item-1", map[string]string{}); err != nil {
				t.Fatalf("kind %q empty set: %v", kind, err)
			}
		}
	})
}

// add-uniform-metadata 9.2: an injection-shaped metadata key is rejected IDENTICALLY
// on every item kind and in every query section.
//
// "Identically" is the assertion, not "rejected". Any one of these paths refusing a
// hostile key is unremarkable; what the capability promises is that a caller cannot
// find a kind or a section where the rule is looser. So the same key list runs
// through every write kind and every filter section and the outcomes are compared
// against each other, not merely against success.
func TestMetadataInjectionRejectedIdenticallyEverywhere(t *testing.T) {
	// Keys shaped to break out of a predicate, a JSON path, or an identifier. None
	// can actually reach query text — keys bind as parameters — so the charset is
	// defense in depth, and this test is what keeps the depth uniform.
	hostile := []string{
		`x') OR (1=1`,
		`a" OR "1"="1`,
		`k; DROP TABLE AgentVectorMeta`,
		`$.nested`,
		`@entId`,
		`Key = 'x'`,
		"tab\there",
		"new\nline",
	}

	// Every write kind goes through one validator, so the kind only changes the noun.
	writeKinds := []string{metaKindChunk, metaKindNode, metaKindEdge, metaKindStep}
	// Every filter section goes through one validator too.
	sections := []string{metaSectionSemantic, metaSectionGraph, metaSectionLog}

	for _, key := range hostile {
		t.Run(fmt.Sprintf("key=%q", key), func(t *testing.T) {
			var codesSeen []codes.Code

			for _, kind := range writeKinds {
				_, err := toStoreMetadata(kind, "item-1", map[string]string{key: "v"})
				if err == nil {
					t.Fatalf("%s accepted the key", kind)
				}
				codesSeen = append(codesSeen, status.Code(err))
				// The message differs only by the noun and the id, which is what proves
				// one rule produced all four.
				want := fmt.Sprintf(
					"The metadata key %q on %s %q is not allowed: keys may contain only letters, digits, underscore, dot, and hyphen, and must be 1-%d characters.",
					key, kind, "item-1", agentstore.MaxMetadataKeyLen)
				if got := status.Convert(err).Message(); got != want {
					t.Errorf("%s message = %q, want %q", kind, got, want)
				}
			}

			for _, section := range sections {
				_, err := toStoreMetadataFilters(section, []*agentpb.MetadataFilter{{Key: key, Value: "v"}})
				if err == nil {
					t.Fatalf("%s section accepted the key as a filter", section)
				}
				codesSeen = append(codesSeen, status.Code(err))
			}

			for _, c := range codesSeen {
				if c != codes.InvalidArgument {
					t.Errorf("one path rejected with %v while others used InvalidArgument; the rule is not uniform", c)
				}
			}
		})
	}
}

// add-uniform-metadata 7.6, at the proto boundary: a graph node match carries two
// filter lists and each is validated by its OWN rule. Neither can be used to express
// the other, so which list a key is in decides what it means — a name collision never
// does.
func TestGraphMatchFilterListsAreIndependent(t *testing.T) {
	// A tag name in the COLUMN list is refused by the builder's allowlist. It does
	// not fall through to being treated as metadata.
	q, err := toStoreGraphQuery(&agentpb.GraphQuery{
		Start: &agentpb.GraphNodeMatch{Filters: []*agentpb.PropertyFilter{
			{Key: "session", Value: structpb.NewStringValue("s-991")},
		}},
	})
	if err != nil {
		t.Fatalf("mapping a column filter should not fail here (the builder owns the allowlist): %v", err)
	}
	if len(q.Start.Filters) != 1 || q.Start.Filters[0].Key != "session" {
		t.Fatalf("column filter did not map into Filters: %+v", q.Start.Filters)
	}
	if len(q.Start.Metadata) != 0 {
		t.Errorf("a column filter leaked into the metadata list: %+v", q.Start.Metadata)
	}

	// A column name in the METADATA list maps as an ordinary tag name and stays in
	// the metadata list, where it can only ever match a stored tag of that name.
	q2, err := toStoreGraphQuery(&agentpb.GraphQuery{
		Start: &agentpb.GraphNodeMatch{Metadata: []*agentpb.MetadataFilter{
			{Key: "AgentInstanceId", Value: "other-scope"},
		}},
	})
	if err != nil {
		t.Fatalf("a column-named metadata key was refused: %v", err)
	}
	if len(q2.Start.Metadata) != 1 || q2.Start.Metadata[0].Key != "AgentInstanceId" {
		t.Fatalf("metadata filter did not map into Metadata: %+v", q2.Start.Metadata)
	}
	if len(q2.Start.Filters) != 0 {
		t.Errorf("a metadata filter leaked into the column list: %+v", q2.Start.Filters)
	}

	// A hop carries the edge's filters and the reached node's filters separately.
	q3, err := toStoreGraphQuery(&agentpb.GraphQuery{
		Start: &agentpb.GraphNodeMatch{},
		Steps: []*agentpb.GraphStep{{
			RelationshipType: "KNOWS",
			Metadata:         []*agentpb.MetadataFilter{{Key: "source", Value: "slack"}},
			Node:             &agentpb.GraphNodeMatch{Metadata: []*agentpb.MetadataFilter{{Key: "session", Value: "s-991"}}},
		}},
	})
	if err != nil {
		t.Fatalf("toStoreGraphQuery: %v", err)
	}
	if len(q3.Steps) != 1 {
		t.Fatalf("got %d steps, want 1", len(q3.Steps))
	}
	if len(q3.Steps[0].Metadata) != 1 || q3.Steps[0].Metadata[0].Key != "source" {
		t.Errorf("edge filters = %+v, want the edge's own", q3.Steps[0].Metadata)
	}
	if len(q3.Steps[0].Node.Metadata) != 1 || q3.Steps[0].Node.Metadata[0].Key != "session" {
		t.Errorf("reached-node filters = %+v, want the node's own", q3.Steps[0].Node.Metadata)
	}
}

// A nil metadata map and an EMPTY one mean different things and both must survive the
// mapping (add-uniform-metadata). Nil is "the caller sent no metadata, leave the set
// alone"; empty is "the set is empty", which is the only way a caller can clear one.
// Collapsing them would make a key impossible to remove.
func TestToStoreMetadataPreservesNilVersusEmpty(t *testing.T) {
	got, err := toStoreMetadata(metaKindNode, "n1", nil)
	if err != nil {
		t.Fatalf("nil map: %v", err)
	}
	if got != nil {
		t.Errorf("a nil map became %v; the store would read that as a clear rather than as no-change", got)
	}

	got, err = toStoreMetadata(metaKindNode, "n1", map[string]string{})
	if err != nil {
		t.Fatalf("empty map: %v", err)
	}
	if got == nil {
		t.Error("an empty map became nil; a caller could then never clear an item's metadata")
	}
	if len(got) != 0 {
		t.Errorf("an empty map became %v", got)
	}
}

// A graph row carrying an element's metadata must survive the trip through
// structpb, which is how a traversal row reaches the caller (add-uniform-metadata
// 7.1).
//
// This is a narrow test for a specific trap: structpb.NewStruct recurses into
// map[string]interface{} and REFUSES map[string]string outright. The store's tag
// sets are map[string]string everywhere else, so returning one directly in a row
// would compile, pass every store test, and then fail at the gateway the first time
// a traversal matched a tagged element — turning a successful query into an
// Internal error, and only for callers who had tagged something.
func TestGraphRowMetadataSurvivesStructpb(t *testing.T) {
	row := map[string]any{
		"n0_id":       "n1",
		"n0_label":    "Person",
		"n0_metadata": map[string]any{"session": "s-991", "source": "slack"},
		"e0_id":       "e1",
		"e0_type":     "KNOWS",
		"e0_metadata": map[string]any{"session": "s-991"},
		"n1_label":    nil,
	}
	st, err := structpb.NewStruct(row)
	if err != nil {
		t.Fatalf("a tagged graph row would fail at the gateway: %v", err)
	}
	got := st.AsMap()
	md, ok := got["n0_metadata"].(map[string]any)
	if !ok {
		t.Fatalf("n0_metadata came back as %T", got["n0_metadata"])
	}
	if md["session"] != "s-991" || md["source"] != "slack" {
		t.Errorf("node tags did not round-trip: %v", md)
	}
	if md2, _ := got["e0_metadata"].(map[string]any); md2["session"] != "s-991" {
		t.Errorf("edge tags did not round-trip: %v", got["e0_metadata"])
	}

	// The typed form is what would have been returned by accident, and it must be
	// refused — otherwise this test is pinning nothing.
	if _, err := structpb.NewStruct(map[string]any{"n0_metadata": map[string]string{"a": "b"}}); err == nil {
		t.Error("structpb now accepts map[string]string; the widening in rowMetadata may no longer be needed")
	}
}

// Page tokens must reach the store untouched, per section
// (add-inspect-pagination). The mapping is hand-written and the four tokens are
// interchangeable strings, so a transposition here — nodes' token arriving as
// edges' — would compile, run, and silently walk the wrong listing. That is what
// this pins.
func TestToStoreInspect_PageTokensMapPerSection(t *testing.T) {
	spec, err := toStoreInspect(&agentpb.InspectMemoryRequest{
		Vectors: &agentpb.InspectVectors{Limit: 10, PageToken: "chunk-tok"},
		Graph:   &agentpb.InspectGraph{NodeLimit: 20, EdgeLimit: 30, NodePageToken: "node-tok", EdgePageToken: "edge-tok"},
		Log:     &agentpb.InspectLog{Limit: 40, PageToken: "log-tok"},
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if spec.Vectors.PageToken != "chunk-tok" || spec.Vectors.Limit != 10 {
		t.Errorf("vectors mapped wrong: %+v", spec.Vectors)
	}
	if spec.Graph.NodePageToken != "node-tok" || spec.Graph.EdgePageToken != "edge-tok" {
		t.Errorf("graph tokens crossed or dropped: %+v", spec.Graph)
	}
	if spec.Graph.NodeLimit != 20 || spec.Graph.EdgeLimit != 30 {
		t.Errorf("graph limits crossed: %+v", spec.Graph)
	}
	if spec.Log.PageToken != "log-tok" || spec.Log.Limit != 40 {
		t.Errorf("log mapped wrong: %+v", spec.Log)
	}
}

// A request with no tokens must produce exactly the spec it produced before
// pagination existed — empty tokens throughout, meaning "first page".
func TestToStoreInspect_NoTokensIsFirstPage(t *testing.T) {
	spec, err := toStoreInspect(&agentpb.InspectMemoryRequest{
		Vectors: &agentpb.InspectVectors{Limit: 5},
		Graph:   &agentpb.InspectGraph{NodeLimit: 5, EdgeLimit: 5},
		Log:     &agentpb.InspectLog{Limit: 5},
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if spec.Vectors.PageToken != "" || spec.Graph.NodePageToken != "" ||
		spec.Graph.EdgePageToken != "" || spec.Log.PageToken != "" {
		t.Fatalf("absent tokens should map to empty, got %+v / %+v / %+v",
			spec.Vectors, spec.Graph, spec.Log)
	}
}

// An unrequested section stays nil, and a request naming none at all is refused —
// pagination must not have made a section implicitly present.
func TestToStoreInspect_SectionsAreRequestedByPresence(t *testing.T) {
	spec, err := toStoreInspect(&agentpb.InspectMemoryRequest{
		Vectors: &agentpb.InspectVectors{Limit: 5, PageToken: "t"},
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if spec.Graph != nil || spec.Log != nil {
		t.Fatalf("unrequested sections should stay nil, got graph=%+v log=%+v", spec.Graph, spec.Log)
	}

	if _, err := toStoreInspect(&agentpb.InspectMemoryRequest{}); status.Code(err) != codes.InvalidArgument {
		t.Fatalf("a request naming no section: got %v, want InvalidArgument", err)
	}
}

// An unreadable page token is the caller's error and must surface as
// InvalidArgument, never as Internal and never swallowed into a silent first page.
func TestInspectStoreError_Mapping(t *testing.T) {
	if got := status.Code(inspectStoreError(agentstore.ErrInvalidPageToken)); got != codes.InvalidArgument {
		t.Errorf("invalid page token mapped to %v, want InvalidArgument", got)
	}
	if got := status.Code(inspectStoreError(agentstore.ErrAgentNotFound)); got != codes.NotFound {
		t.Errorf("agent not found mapped to %v, want NotFound", got)
	}
	// Anything else is ours, not the caller's: nil means "handler logs it and
	// reports Internal", which must not be pre-empted here.
	if mapped := inspectStoreError(errors.New("some spanner failure")); mapped != nil {
		t.Errorf("an unrecognized error should fall through to Internal, got %v", mapped)
	}
}

// The log step's write path carries its metadata, and this pins EVERY field of the
// mapping rather than only the one that was missing.
//
// The defect it guards against was not a wrong rule, it was an absent line: the
// step's `metadata` map was never copied off the request, while the schema, the
// child-table write, the filter and all three read paths were in place. So a caller
// who tagged a step got a clean 200 and no tags, and a metadata-filtered log read
// matched nothing — a silent wrong answer rather than a refusal. Nothing failed,
// which is exactly why it survived: every existing test exercised the validator or
// the store directly and none of them went through this mapping.
//
// Pinning every field is deliberate. The next field added to ExecutionLogStep can
// fail to be copied the same way, and a test that only checked metadata would not
// notice.
func TestToStoreLogStep(t *testing.T) {
	t.Run("every field is carried, metadata included", func(t *testing.T) {
		got, err := toStoreLogStep(&agentpb.ExecutionLogStep{
			StepId:         "step-104",
			ThoughtProcess: "checked the invoice totals",
			ToolUsed:       "sql",
			ToolInput:      "select 1",
			ToolOutput:     "1",
			Metadata:       map[string]string{"session": "s-991", "source": "slack"},
		})
		if err != nil {
			t.Fatalf("rejected: %v", err)
		}
		want := agentstore.LogStep{
			StepID:         "step-104",
			ThoughtProcess: "checked the invoice totals",
			ToolUsed:       "sql",
			ToolInput:      "select 1",
			ToolOutput:     "1",
			Metadata:       map[string]string{"session": "s-991", "source": "slack"},
		}
		if got.StepID != want.StepID || got.ThoughtProcess != want.ThoughtProcess ||
			got.ToolUsed != want.ToolUsed || got.ToolInput != want.ToolInput ||
			got.ToolOutput != want.ToolOutput {
			t.Fatalf("step fields = %+v, want %+v", *got, want)
		}
		if len(got.Metadata) != len(want.Metadata) {
			t.Fatalf("metadata = %v, want %v", got.Metadata, want.Metadata)
		}
		for k, v := range want.Metadata {
			if got.Metadata[k] != v {
				t.Fatalf("metadata[%q] = %q, want %q", k, got.Metadata[k], v)
			}
		}
	})

	// Nil and empty stay distinct on the way to the store, exactly as they do for the
	// other three kinds. A step is written once so it can never be re-tagged either
	// way, but collapsing them here would make the mapping the one that differs.
	t.Run("nil and empty are preserved as different", func(t *testing.T) {
		got, err := toStoreLogStep(&agentpb.ExecutionLogStep{StepId: "s1"})
		if err != nil {
			t.Fatalf("rejected: %v", err)
		}
		if got.Metadata != nil {
			t.Fatalf("absent metadata became %v, want nil", got.Metadata)
		}
		got, err = toStoreLogStep(&agentpb.ExecutionLogStep{
			StepId:   "s1",
			Metadata: map[string]string{},
		})
		if err != nil {
			t.Fatalf("rejected: %v", err)
		}
		if got.Metadata == nil || len(got.Metadata) != 0 {
			t.Fatalf("empty metadata became %v, want an empty non-nil map", got.Metadata)
		}
	})

	// The step's tags go through the shared validator, so a key the other kinds
	// refuse is refused here with the log step's noun and nothing else different.
	t.Run("a bad key is refused with the shared wording", func(t *testing.T) {
		_, err := toStoreLogStep(&agentpb.ExecutionLogStep{
			StepId:   "s1",
			Metadata: map[string]string{"has space": "v"},
		})
		if status.Code(err) != codes.InvalidArgument {
			t.Fatalf("got %v, want InvalidArgument", err)
		}
		if !strings.Contains(status.Convert(err).Message(), `on log step "s1"`) {
			t.Fatalf("message = %q, want it to name the log step", status.Convert(err).Message())
		}
	})

	t.Run("a missing step id is still refused here", func(t *testing.T) {
		if _, err := toStoreLogStep(&agentpb.ExecutionLogStep{ThoughtProcess: "x"}); status.Code(err) != codes.InvalidArgument {
			t.Fatalf("got %v, want InvalidArgument", err)
		}
	})
}

// TestGraphQueryInvalidMessageNamesTheReason verifies the InvalidArgument a caller
// receives for a rejected graph query states why, and degrades to the bare
// sentence for a classification with no reason attached.
func TestGraphQueryInvalidMessageNamesTheReason(t *testing.T) {
	reason := errors.New(`unsupported node filter key "Foo" (allowed: Label, NodeId, NodeType)`)
	got := graphQueryInvalidMessage(fmt.Errorf("query: %w", &agentstore.GraphQueryError{Reason: reason}))
	if want := `The graph query section is invalid: unsupported node filter key "Foo" (allowed: Label, NodeId, NodeType).`; got != want {
		t.Errorf("message = %q, want %q", got, want)
	}
	if got := graphQueryInvalidMessage(agentstore.ErrInvalidGraphQuery); got != "The graph query section is invalid." {
		t.Errorf("bare sentinel message = %q", got)
	}
}
