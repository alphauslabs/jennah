package fleet

import (
	"context"
	"encoding/json"
	"time"

	"github.com/alphauslabs/jennah/internal"
	"github.com/alphauslabs/jennah/jennah/app"
	"github.com/alphauslabs/jennah/pkg/cluster"
	"github.com/alphauslabs/jennah/pkg/cpcache"
	"github.com/golang/glog"
)

// Bootstrap performs the synchronous cold-start reload of the control-plane
// cache from Spanner, so a node serves from a warm cache from its first request
// (missing entries still fall through to Spanner, so a bootstrap failure is
// non-fatal — it only costs a brief warm-up of live reads). No-op when the cache
// is disabled.
func Bootstrap(ctx context.Context, appdata *app.Data) {
	if appdata.CPCache == nil {
		return
	}
	start := time.Now()
	if err := appdata.CPCache.LoadAll(ctx, appdata.SpannerClient); err != nil {
		glog.Errorf("cpcache: bootstrap reload failed (falling through to live reads): %v", err)
		return
	}
	glog.Infof("cpcache: bootstrap reload complete in %v", time.Since(start))
}

// RunCacheSync is the per-node control-plane-cache lifecycle loop, started once
// from run(). Independent of leadership it runs the periodic self-heal full
// reload (the convergence backstop for any dropped broadcast). When this node is
// the hedge leader it additionally runs the change producer — the sole Spanner
// poller — starting it on gaining leadership (resuming from the checkpointed
// watermark) and stopping it on losing leadership. No-op when the cache is
// disabled. Signals completion on done.
func RunCacheSync(ctx context.Context, appdata *app.Data, done chan error) {
	defer func() { done <- nil }()
	if !appdata.CacheParams.Enabled || appdata.CPCache == nil {
		return
	}
	p := appdata.CacheParams

	reload := time.NewTicker(p.ReloadInterval)
	defer reload.Stop()
	leaderPoll := time.NewTicker(time.Second)
	defer leaderPoll.Stop()

	var prodCancel context.CancelFunc
	stopProducer := func() {
		if prodCancel != nil {
			prodCancel()
			prodCancel = nil
		}
	}
	defer stopProducer()

	for {
		select {
		case <-ctx.Done():
			return
		case <-reload.C:
			// Self-heal on every node, leader or follower.
			if err := appdata.CPCache.LoadAll(ctx, appdata.SpannerClient); err != nil {
				glog.Errorf("cpcache: self-heal reload failed: %v", err)
			} else {
				glog.Infof("cpcache: self-heal reload complete")
			}
		case <-leaderPoll.C:
			leader := appdata.IsLeader.Load() == 1
			switch {
			case leader && prodCancel == nil:
				pctx, cancel := context.WithCancel(ctx)
				prodCancel = cancel
				go func() {
					// Released here as well as by stopProducer, so the child
					// context goes away whenever the producer returns — not only
					// when leadership is lost. Cancel funcs are idempotent, so
					// both paths firing is fine.
					defer cancel()
					runProducer(pctx, appdata)
				}()
			case !leader && prodCancel != nil:
				glog.Infof("cpcache: lost leadership; stopping producer")
				stopProducer()
			}
		}
	}
}

// producerBackoff is the wait before retrying producer startup after a transient
// error (watermark read / puller start).
const producerBackoff = 5 * time.Second

// runProducer is the leader-only change producer. It resumes from the checkpointed
// watermark, consumes delta batches from the puller, and for each batch: applies
// it to the local cache (so the leader's own cache stays current without relying
// on hedge self-delivery), fans it out to followers, and only then advances the
// durable watermark. It also periodically GCs tombstones. It runs until ctx is
// cancelled (leadership lost or shutdown), retrying transient startup errors.
func runProducer(ctx context.Context, appdata *app.Data) {
	p := appdata.CacheParams
	sc := appdata.SpannerClient
	puller := cpcache.NewPollingPuller(sc, p.PollInterval, p.SafetyMargin)
	glog.Infof("cpcache: gained leadership; starting producer (poll=%v margin=%v)", p.PollInterval, p.SafetyMargin)

	for {
		if ctx.Err() != nil {
			return
		}
		// This group's checkpoint only: another group's progress records what ITS
		// followers were sent, not ours (fix-cache-watermark-per-group).
		since, err := cpcache.ReadWatermarks(ctx, sc, appdata.LockName)
		if err != nil {
			glog.Errorf("cpcache: read watermarks (group=%s) failed: %v", appdata.LockName, err)
			if !sleep(ctx, producerBackoff) {
				return
			}
			continue
		}
		ch, err := puller.Changes(ctx, since)
		if err != nil {
			glog.Errorf("cpcache: start puller failed: %v", err)
			if !sleep(ctx, producerBackoff) {
				return
			}
			continue
		}

		gc := time.NewTicker(p.ReloadInterval)
		for {
			select {
			case <-ctx.Done():
				gc.Stop()
				return
			case batch, ok := <-ch:
				if !ok {
					gc.Stop()
					return // puller channel closes only on ctx done
				}
				produceBatch(ctx, appdata, batch)
			case <-gc.C:
				// Reap tombstones older than two reload intervals, so every node
				// has certainly seen the delete (via delta or reload) first.
				cutoff := time.Now().Add(-2 * p.ReloadInterval)
				if _, err := cpcache.GCTombstones(ctx, sc, cutoff); err != nil {
					glog.Errorf("cpcache: tombstone GC failed: %v", err)
				}
			}
		}
	}
}

// PublishRow applies one delta locally and broadcasts it to the group, WITHOUT
// touching any watermark. It lets a write path make the row it just committed
// resolvable fleet-wide immediately, instead of waiting for the leader's next poll.
//
// WHY NOT produceBatch: that also advances the durable per-table watermark, which
// records the group LEADER's position in the change source. A write path moving it could
// make the leader skip changes it has not yet read. Propagation stays leader-driven
// — this publisher polls nothing and scans nothing, it broadcasts a row whose
// contents and commit timestamp the caller already holds — so the reason the cache
// is leader-driven (keeping every node off the change source) is preserved.
//
// Best-effort, exactly as the leader's broadcast is: a dropped publish leaves the
// row to arrive on the leader's next poll, with the periodic full reload behind
// that. Callers may use this to NARROW the window before a write is visible
// fleet-wide; they may not treat it as closing it.
//
// d.CommitTs must be the row's real commit timestamp so ordering against the
// leader's own stream stays last-writer-wins and a later re-delivery of the same
// row is idempotent.
func PublishRow(ctx context.Context, appdata *app.Data, d cpcache.Delta) {
	if appdata.CPCache == nil {
		return
	}
	appdata.CPCache.Apply(d)

	ev := internal.NewEvent([]cpcache.Delta{d}, "jennah", CtrlBroadcastCacheDelta)
	b, err := json.Marshal(ev)
	if err != nil {
		glog.Errorf("cpcache: marshal published delta failed (table=%s): %v", d.Table, err)
		return
	}
	// SkipSelf: already applied above. No watermark write — see the doc comment.
	//
	// The per-peer result IS inspected here, unlike the leader's broadcast below.
	// Broadcast returns a BroadcastOutput per peer carrying its own Error, and
	// discarding it makes a publish that reached NOBODY indistinguishable from one
	// that worked — at which point the only thing keeping the window closed is the
	// leader's poll, silently. The whole point of publishing is to beat that poll, so
	// failing to beat it has to be visible.
	if appdata.Cluster == nil {
		return
	}
	outs := appdata.Cluster.Broadcast(ctx, b, cluster.BroadcastArgs{SkipSelf: true})
	var failed int
	for _, o := range outs {
		if o.Error != nil {
			failed++
			glog.Errorf("cpcache: publish to peer %s failed (table=%s): %v", o.ID, d.Table, o.Error)
		}
	}
	glog.Infof("cpcache: published 1 delta from a write path (table=%s commitTs=%v peers=%d failed=%d)",
		d.Table, d.CommitTs, len(outs), failed)
}

// maxDeltasPerBroadcast bounds one hedge broadcast. A leader starting with no
// checkpoint for its group (a new region, or a group whose checkpoint was never
// seeded) polls from the beginning and receives every live row of the cached
// tables as ONE batch; unchunked, that is one unbounded hedge message.
const maxDeltasPerBroadcast = 500

// produceBatch applies a delta batch locally, broadcasts it to followers in
// chunks, and after each chunk advances this group's durable per-table watermark
// to that chunk's max commit timestamp. The order matters: a watermark advances
// only after the deltas it covers were broadcast, so a crash mid-batch merely
// re-emits (idempotent apply on the followers).
func produceBatch(ctx context.Context, appdata *app.Data, batch []cpcache.Delta) {
	if len(batch) == 0 {
		return
	}
	for _, d := range batch {
		appdata.CPCache.Apply(d)
	}

	group := appdata.LockName
	broadcast := func(chunk []cpcache.Delta) bool {
		ev := internal.NewEvent(chunk, "jennah", CtrlBroadcastCacheDelta)
		b, err := json.Marshal(ev)
		if err != nil {
			glog.Errorf("cpcache: marshal delta batch failed: %v", err)
			return false
		}
		// Fire-and-forget to the rest of the group (SkipSelf: we already applied
		// locally). Best-effort by design; the self-heal reload converges any node
		// that missed it.
		if appdata.Cluster != nil {
			appdata.Cluster.Broadcast(ctx, b, cluster.BroadcastArgs{SkipSelf: true})
		}
		glog.Infof("cpcache: leader broadcast %d delta(s) to followers (group=%s watermarks=%v)",
			len(chunk), group, cpcache.MaxCommitTsByTable(chunk))
		return true
	}
	advance := func(table string, ts time.Time) {
		if err := cpcache.WriteWatermark(ctx, appdata.SpannerClient, group, table, ts); err != nil {
			glog.Errorf("cpcache: persist watermark %s (group=%s): %v", table, group, err)
			return
		}
		// Logged on SUCCESS too, not just on failure. The watermark is the group
		// leader's position in the change source, and "only the group's leader
		// advances the group's watermark" is an invariant now that a write path can
		// also broadcast (PublishRow), and now that each deployment region runs its
		// own group and leader. Nobody could check it while a successful advance
		// was silent.
		glog.Infof("cpcache: leader advanced watermark %s to %v (group=%s)", table, ts, group)
	}
	broadcastChunked(batch, maxDeltasPerBroadcast, broadcast, advance)
}

// broadcastChunked sends batch in order as chunks of at most size deltas, and
// after each chunk is sent advances each table it touched to that chunk's max
// commit timestamp. The puller orders a batch by commit timestamp within each
// table, so every chunk boundary is a valid per-table prefix: no watermark ever
// covers a delta that has not yet been broadcast. A chunk that fails to send
// stops the batch with no further advance, leaving the rest to be re-emitted.
func broadcastChunked(batch []cpcache.Delta, size int, broadcast func([]cpcache.Delta) bool, advance func(table string, ts time.Time)) {
	for len(batch) > 0 {
		n := min(size, len(batch))
		chunk := batch[:n]
		batch = batch[n:]
		if !broadcast(chunk) {
			return
		}
		for table, ts := range cpcache.MaxCommitTsByTable(chunk) {
			advance(table, ts)
		}
	}
}

// sleep waits d or until ctx is done; it returns false if ctx was cancelled.
func sleep(ctx context.Context, d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	}
}
