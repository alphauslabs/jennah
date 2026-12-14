package cpcache

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"cloud.google.com/go/spanner"
	"github.com/golang/glog"
	"google.golang.org/api/iterator"
)

// Puller is the pluggable change source. It isolates change detection from the
// transport (hedge), the apply logic (Cache.Apply), and the cache, so the
// initial commit-timestamp polling implementation can later be swapped for a
// Spanner change-streams consumer without touching the rest of the system.
type Puller interface {
	// Changes emits batches of deltas for rows whose commit timestamp advanced
	// beyond `since` (a per-table watermark; a missing/zero entry means "from the
	// beginning"). Each returned batch is ordered by commit timestamp within a
	// table. The channel is closed when ctx is done. The caller is responsible for
	// broadcasting a batch and only then persisting the advanced watermark, so a
	// crash between emit and persist merely re-emits (idempotent apply).
	Changes(ctx context.Context, since map[string]time.Time) (<-chan []Delta, error)
}

// PollingPuller detects changes by polling each cached table for rows whose
// commit-timestamp column (UpdatedAt) advanced past the watermark, bounded above
// by now-safetyMargin to avoid the commit-timestamp visibility race (a
// transaction that commits with a timestamp the poller already scanned past).
// Deletes are surfaced as delete deltas from the DeletedAt tombstone.
type PollingPuller struct {
	sc           *spanner.Client
	pollInterval time.Duration
	safetyMargin time.Duration
	now          func() time.Time // injectable for tests; defaults to time.Now
}

// NewPollingPuller returns a polling puller over sc. pollInterval is the gap
// between polls (~500ms–1s); safetyMargin is how far below now() the scan
// ceiling sits (~1–2s).
func NewPollingPuller(sc *spanner.Client, pollInterval, safetyMargin time.Duration) *PollingPuller {
	return &PollingPuller{sc: sc, pollInterval: pollInterval, safetyMargin: safetyMargin, now: time.Now}
}

var _ Puller = (*PollingPuller)(nil)

// Changes implements Puller. It polls immediately, then every pollInterval,
// advancing an in-memory cursor per table so a row is emitted once per change.
// The durable watermark is the caller's responsibility (advance-after-broadcast).
func (p *PollingPuller) Changes(ctx context.Context, since map[string]time.Time) (<-chan []Delta, error) {
	out := make(chan []Delta)
	cursor := make(map[string]time.Time, len(Tables))
	for _, t := range Tables {
		cursor[t] = since[t]
	}
	go func() {
		defer close(out)
		ticker := time.NewTicker(p.pollInterval)
		defer ticker.Stop()
		for {
			batch, err := p.poll(ctx, cursor)
			if err != nil {
				glog.Errorf("cpcache: poll failed: %v", err)
			} else if len(batch) > 0 {
				select {
				case out <- batch:
				case <-ctx.Done():
					return
				}
			}
			select {
			case <-ticker.C:
			case <-ctx.Done():
				return
			}
		}
	}()
	return out, nil
}

// poll queries every table once for the window (cursor, now-safetyMargin],
// appends the resulting deltas, and advances the in-memory cursor to the highest
// commit timestamp emitted per table.
func (p *PollingPuller) poll(ctx context.Context, cursor map[string]time.Time) ([]Delta, error) {
	upper := p.now().Add(-p.safetyMargin)
	var out []Delta
	for _, table := range Tables {
		deltas, err := p.pollTable(ctx, table, cursor[table], upper)
		if err != nil {
			return out, fmt.Errorf("poll %s: %w", table, err)
		}
		for _, d := range deltas {
			out = append(out, d)
			if d.CommitTs.After(cursor[table]) {
				cursor[table] = d.CommitTs
			}
		}
	}
	return out, nil
}

// pollTable runs one table's windowed commit-timestamp scan and builds deltas. A
// row with its DeletedAt tombstone set becomes an OpDelete; otherwise OpUpsert.
func (p *PollingPuller) pollTable(ctx context.Context, table string, since, upper time.Time) ([]Delta, error) {
	scan := scannerByTable[table]
	stmt := spanner.Statement{
		SQL: fmt.Sprintf(
			`SELECT %s FROM %s WHERE UpdatedAt > @since AND UpdatedAt <= @upper ORDER BY UpdatedAt`,
			strings.Join(colsByTable[table], ", "), table),
		Params: map[string]any{"since": since, "upper": upper},
	}
	iter := p.sc.Single().Query(ctx, stmt)
	defer iter.Stop()

	var out []Delta
	for {
		r, err := iter.Next()
		if err == iterator.Done {
			return out, nil
		}
		if err != nil {
			return out, err
		}
		key, row, commitTs, deleted, serr := scan(r)
		if serr != nil {
			return out, serr
		}
		op := OpUpsert
		if deleted {
			op = OpDelete
		}
		out = append(out, Delta{Table: table, Key: key, Op: op, Row: row, CommitTs: commitTs})
	}
}

// MaxCommitTsByTable returns the highest commit timestamp seen per table in a
// delta batch. The leader advances each table's durable watermark to this value
// after broadcasting the batch (see the producer in jennah/fleet). Tables with no
// delta in the batch are absent from the result.
func MaxCommitTsByTable(batch []Delta) map[string]time.Time {
	out := make(map[string]time.Time)
	for _, d := range batch {
		if d.CommitTs.After(out[d.Table]) {
			out[d.Table] = d.CommitTs
		}
	}
	return out
}

// ErrNoWatermarkGroup is returned when a checkpoint is read or written without a
// hedge group name. An empty group would collapse every group onto one shared key,
// which is exactly the cross-group coupling the per-group key exists to prevent.
var ErrNoWatermarkGroup = errors.New("cpcache: watermark group name is empty")

// ReadWatermarks loads group's per-table durable watermarks from CacheWatermarks.
// A table with no row (or a NULL watermark) maps to the zero time, so a group's
// first-ever leader polls from the beginning. It reads ONLY group's rows: another
// group's progress records what that group's followers were sent, not this one's,
// and adopting it would skip changes this group never broadcast.
func ReadWatermarks(ctx context.Context, sc *spanner.Client, group string) (map[string]time.Time, error) {
	if group == "" {
		return nil, ErrNoWatermarkGroup
	}
	out := make(map[string]time.Time, len(Tables))
	for _, t := range Tables {
		out[t] = time.Time{}
	}
	iter := sc.Single().Read(ctx, "CacheWatermarks", spanner.Key{group}.AsPrefix(), []string{"TableName", "Watermark"})
	defer iter.Stop()
	for {
		r, err := iter.Next()
		if err == iterator.Done {
			return out, nil
		}
		if err != nil {
			return nil, err
		}
		var name string
		var wm spanner.NullTime
		if err := r.Columns(&name, &wm); err != nil {
			return nil, err
		}
		if wm.Valid {
			out[name] = wm.Time
		}
	}
}

// WriteWatermark durably advances group's watermark for one table. The caller
// invokes it only after the batch's deltas have been broadcast, so failover never
// skips a change. No other group's row is touched.
func WriteWatermark(ctx context.Context, sc *spanner.Client, group, table string, ts time.Time) error {
	if group == "" {
		return ErrNoWatermarkGroup
	}
	_, err := sc.Apply(ctx, []*spanner.Mutation{
		spanner.InsertOrUpdateMap("CacheWatermarks", map[string]any{"GroupName": group, "TableName": table, "Watermark": ts}),
	})
	return err
}

// GCTombstones hard-deletes tombstoned rows (DeletedAt older than cutoff) from
// the three cached tables, reclaiming space once every node has had time to see
// the delete delta and/or reload. cutoff MUST be older than the self-heal reload
// interval so a delete is never GC'd before followers converge on it. Returns the
// total rows removed. Leader-run (see the producer loop).
func GCTombstones(ctx context.Context, sc *spanner.Client, cutoff time.Time) (int64, error) {
	var total int64
	for _, table := range Tables {
		n, err := sc.PartitionedUpdate(ctx, spanner.Statement{
			SQL:    fmt.Sprintf(`DELETE FROM %s WHERE DeletedAt IS NOT NULL AND DeletedAt < @cutoff`, table),
			Params: map[string]any{"cutoff": cutoff},
		})
		if err != nil {
			return total, fmt.Errorf("gc %s: %w", table, err)
		}
		total += n
	}
	glog.Infof("cpcache: GC removed %d tombstoned row(s) older than %s", total, cutoff.UTC().Format(time.RFC3339))
	return total, nil
}
