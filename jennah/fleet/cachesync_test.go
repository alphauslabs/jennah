package fleet

import (
	"testing"
	"time"

	"github.com/alphauslabs/jennah/pkg/cpcache"
)

// A zero-start batch (a group with no checkpoint) is broadcast in bounded chunks,
// and no table's watermark ever advances past a delta that has not yet been
// broadcast (fix-cache-watermark-per-group, design D4).
func TestProduceChunkedBroadcast(t *testing.T) {
	base := time.Date(2026, 10, 12, 0, 0, 0, 0, time.UTC)
	// Two tables interleaved, each ordered by commit timestamp within its table,
	// as the puller emits them.
	var batch []cpcache.Delta
	for i := 0; i < 1200; i++ {
		table := cpcache.TableEnterprises
		if i%3 == 0 {
			table = cpcache.TableAgentDirectory
		}
		batch = append(batch, cpcache.Delta{Table: table, CommitTs: base.Add(time.Duration(i) * time.Second)})
	}

	var sizes []int
	sent := map[string][]time.Time{} // table -> commit timestamps broadcast so far
	advanced := map[string]time.Time{}
	broadcast := func(chunk []cpcache.Delta) bool {
		sizes = append(sizes, len(chunk))
		for _, d := range chunk {
			sent[d.Table] = append(sent[d.Table], d.CommitTs)
		}
		return true
	}
	advance := func(table string, ts time.Time) {
		// Every delta of this table at or below ts must already have been sent.
		for _, d := range batch {
			if d.Table != table || d.CommitTs.After(ts) {
				continue
			}
			found := false
			for _, s := range sent[table] {
				if s.Equal(d.CommitTs) {
					found = true
					break
				}
			}
			if !found {
				t.Fatalf("watermark %s advanced to %v before delta at %v was broadcast", table, ts, d.CommitTs)
			}
		}
		if ts.Before(advanced[table]) {
			t.Fatalf("watermark %s moved backwards: %v -> %v", table, advanced[table], ts)
		}
		advanced[table] = ts
	}

	broadcastChunked(batch, maxDeltasPerBroadcast, broadcast, advance)

	if want := []int{500, 500, 200}; len(sizes) != len(want) || sizes[0] != want[0] || sizes[1] != want[1] || sizes[2] != want[2] {
		t.Fatalf("chunk sizes = %v, want %v", sizes, want)
	}
	for _, table := range []string{cpcache.TableEnterprises, cpcache.TableAgentDirectory} {
		want := cpcache.MaxCommitTsByTable(batch)[table]
		if !advanced[table].Equal(want) {
			t.Fatalf("final watermark %s = %v, want %v", table, advanced[table], want)
		}
	}
}

// A chunk that fails to send stops the batch: nothing after it is broadcast and
// no watermark advances for it, so the remainder is re-emitted on the next poll.
func TestProduceChunkFailureStopsAdvance(t *testing.T) {
	base := time.Date(2026, 10, 12, 0, 0, 0, 0, time.UTC)
	var batch []cpcache.Delta
	for i := 0; i < 1200; i++ {
		batch = append(batch, cpcache.Delta{Table: cpcache.TableApiKeys, CommitTs: base.Add(time.Duration(i) * time.Second)})
	}

	calls := 0
	broadcast := func(chunk []cpcache.Delta) bool {
		calls++
		return calls == 1 // the second chunk fails
	}
	var last time.Time
	advance := func(table string, ts time.Time) { last = ts }

	broadcastChunked(batch, maxDeltasPerBroadcast, broadcast, advance)

	if calls != 2 {
		t.Fatalf("broadcast calls = %d, want 2 (stop after the failed chunk)", calls)
	}
	if want := batch[499].CommitTs; !last.Equal(want) {
		t.Fatalf("watermark = %v, want the first chunk's max %v", last, want)
	}
}
