package agentstore

import (
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"
)

// fix-agent-auth-error-text: AN INVALID SUPERSESSION NAMES THE API FIELD.
//
// CommitMemory forwards these details to the caller, who wrote `prior_edge_id` and
// `new_edge.valid_at`, not the server's PriorEdgeID and NewEdge.ValidAt.

var goFieldSpellings = []string{"PriorEdgeID", "PriorChunkID", "NewEdge.", "NewChunk.", "agentstore"}

func TestSupersedeTextNamesAPIFields(t *testing.T) {
	atVal := time.Date(2026, 10, 22, 0, 0, 0, 0, time.UTC)
	at := &atVal
	edge := func(prior, id string, valid *time.Time) *MemoryCommit {
		return &MemoryCommit{EdgeSupersessions: []EdgeSupersession{{PriorEdgeID: prior, NewEdge: GraphEdgeWrite{EdgeID: id, ValidAt: valid}}}}
	}
	chunk := func(prior, id string, valid *time.Time) *MemoryCommit {
		return &MemoryCommit{ChunkSupersessions: []ChunkSupersession{{PriorChunkID: prior, NewChunk: VectorUpsert{ChunkID: id, ValidAt: valid}}}}
	}
	cases := []struct {
		name   string
		commit *MemoryCommit
		want   string
	}{
		{"edge without boundary", edge("e1", "e2", nil), "new_edge.valid_at"},
		{"edge without prior", edge("", "e2", at), "prior_edge_id"},
		{"edge reusing the prior id", edge("e1", "e1", at), "new_edge.edge_id"},
		{"chunk without boundary", chunk("c1", "c2", nil), "new_chunk.valid_at"},
		{"chunk without prior", chunk("", "c2", at), "prior_chunk_id"},
		{"chunk reusing the prior id", chunk("c1", "c1", at), "new_chunk.chunk_id"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			err := validateSupersessions(c.commit)
			if !errors.Is(err, ErrInvalidSupersede) {
				t.Fatalf("err = %v, want ErrInvalidSupersede", err)
			}
			if !strings.Contains(err.Error(), c.want) {
				t.Errorf("message %q does not name %s", err, c.want)
			}
			for _, bad := range goFieldSpellings {
				if strings.Contains(err.Error(), bad) {
					t.Errorf("message %q contains %q", err, bad)
				}
			}
		})
	}

	// The truncation refusal wraps the caller's own chunk ids; it is forwarded too.
	trunc := fmt.Errorf("%w: %v", ErrEmbeddingTruncated, []string{"c1", "c2"})
	if strings.Contains(trunc.Error(), "agentstore") {
		t.Errorf("truncation message %q names the package", trunc)
	}
}
