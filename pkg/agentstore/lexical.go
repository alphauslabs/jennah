package agentstore

import (
	"context"
	"errors"
	"fmt"
	"time"

	"cloud.google.com/go/spanner"
	"google.golang.org/api/iterator"
)

// LexicalAdoption is an enterprise's adoption state for the lexical retrieval
// channel (add-hybrid-retrieval).
//
// TWO INDEPENDENT GATES, not one flag with a timestamp. Adopted governs the write
// path and Ready governs the read path, and they are deliberately allowed to differ:
// the interval between them is the backfill, during which new chunks must be marked
// but the channel must not yet be served.
type LexicalAdoption struct {
	// Adopted gates WRITES: the commit path stamps the per-chunk marker when it is
	// true, so the index starts filling immediately on enable.
	Adopted bool
	// Since is the instant adoption was recorded, zero when not adopted.
	Since time.Time
	// Ready gates READS: the lexical channel is served only when it is true, which
	// happens once the enable path has counted zero unmarked chunks in every region.
	//
	// IT IS A SEPARATE FACT FROM Adopted, and the gap between them is the backfill.
	// Marking has to begin before serving can, or chunks committed during the sweep
	// land unmarked forever; but serving during the sweep would rank over a partial
	// index and silently return fewer results than the slice holds. One flag cannot
	// express both without choosing which of those to get wrong.
	Ready bool
	// ReadyAt is the instant readiness was recorded, zero when not ready.
	ReadyAt time.Time
}

// lexicalAdoption reads the enterprise's adoption state, preferring the
// control-plane cache and falling back to an authoritative read on a miss.
//
// THE FALLBACK IS NOT OPTIONAL, and this is where it differs from the other cached
// enterprise facts. AccessTokenSuperseded is deliberately cache-only, because a
// miss there fails open into the pre-existing behavior and costs at most a token
// living out its own TTL. A miss HERE would answer "not adopted" for an adopted
// enterprise, so the commit would leave the chunk unmarked and therefore outside the
// search index, permanently, since nothing re-visits a committed chunk. The
// enterprise's lexical channel would then rank over a subset of its own slice and
// silently return fewer results than the slice holds, which is exactly the
// non-truncation failure the index's partitioning exists to prevent, arriving by a
// different route (spec: "The channel is not served from a partially built index").
//
// A stale cache HIT is a different matter and needs no fallback. Stale-negative
// right after an enable leaves a bounded set of chunks unmarked, and the enable's
// backfill covers exactly those rows. Stale-positive right after a withdrawal marks
// a few chunks that need not be marked, costing index storage and nothing else. The
// distinction is that a hit's staleness is bounded by cache convergence while a miss
// is unbounded.
//
// THE FALLBACK READS A TABLE THIS PACKAGE DOES NOT OWN. Enterprises is authstore's,
// and this is the only statement in agentstore that names another package's
// control-plane table. It is a deliberate, narrow coupling rather than an accident:
// the cache path above already consumes the same column of the same row, so the
// dependency exists whether or not the fallback spells it out, and routing the miss
// case through authstore would mean either an import (authstore does not import this
// package, but the direction invites a cycle later) or an injected reader threaded
// through every Store constructor to serve a path taken only when the cache is cold.
// One column of one row, read by primary key, is the smaller cost.
func (s *Store) lexicalAdoption(ctx context.Context, entID string) (LexicalAdoption, error) {
	if s.cache != nil {
		if row, ok := s.cache.LookupEnterprise(entID); ok {
			return LexicalAdoption{
				Adopted: !row.LexicalEnabledAt.IsZero(),
				Since:   row.LexicalEnabledAt,
				Ready:   !row.LexicalReadyAt.IsZero(),
				ReadyAt: row.LexicalReadyAt,
			}, nil
		}
	}
	iter := s.cp.Single().Query(ctx, spanner.Statement{
		SQL:    `SELECT LexicalEnabledAt, LexicalReadyAt FROM Enterprises WHERE EnterpriseId = @entId`,
		Params: map[string]any{"entId": entID},
	})
	defer iter.Stop()
	row, err := iter.Next()
	switch {
	case errors.Is(err, iterator.Done):
		// No enterprise row. Not adopted, and not an error here: the caller's
		// authorization has already established the enterprise, and a commit is not the
		// place to re-litigate its existence.
		return LexicalAdoption{}, nil
	case err != nil:
		return LexicalAdoption{}, fmt.Errorf("read lexical adoption for %s: %w", entID, err)
	}
	var at, readyAt spanner.NullTime
	if err := row.Columns(&at, &readyAt); err != nil {
		return LexicalAdoption{}, fmt.Errorf("scan lexical adoption for %s: %w", entID, err)
	}
	return LexicalAdoption{
		Adopted: at.Valid, Since: at.Time,
		Ready: readyAt.Valid, ReadyAt: readyAt.Time,
	}, nil
}

// lexicalMarker turns an adoption state into the value written to
// AgentVectorContext.LexicalEnabled.
//
// TRUE when adopted and NULL (never FALSE) when not. Both are invisible to the
// lexical channel, because the tokenized column is conditional on this marker, but
// only NULL is outside the index's null filter and therefore free. Writing FALSE
// would buy identical query semantics at the full index write and storage cost,
// which is the entire thing the marker exists to avoid. See ddl.go.
func lexicalMarker(a LexicalAdoption) spanner.NullBool {
	if !a.Adopted {
		return spanner.NullBool{}
	}
	return spanner.NullBool{Bool: true, Valid: true}
}

// lexicalBackfillStmt marks every unmarked chunk the enterprise holds.
//
// `LexicalEnabled IS NULL` in the predicate is what makes the backfill IDEMPOTENT
// and cheap to re-run: a second pass matches nothing and writes nothing, so the
// operation can be repeated after a partial failure without re-writing rows that
// are already marked (and so without re-writing their index entries). That is also
// what makes it legal as Partitioned DML, which Spanner may apply more than once.
func lexicalBackfillStmt(entID string) spanner.Statement {
	return spanner.Statement{
		SQL: `UPDATE AgentVectorContext SET LexicalEnabled = TRUE
		       WHERE EnterpriseId = @entId AND LexicalEnabled IS NULL`,
		Params: map[string]any{"entId": entID},
	}
}

// lexicalUnmarkedStmt counts the enterprise's chunks that carry no marker.
func lexicalUnmarkedStmt(entID string) spanner.Statement {
	return spanner.Statement{
		SQL: `SELECT COUNT(*) FROM AgentVectorContext
		       WHERE EnterpriseId = @entId AND LexicalEnabled IS NULL`,
		Params: map[string]any{"entId": entID},
	}
}

// lexicalPurgeStmt clears the marker from every chunk that carries one, dropping the
// enterprise's entries from the search index.
//
// The mirror of lexicalBackfillStmt, and idempotent by the same construction: the
// `IS NOT NULL` predicate makes a second pass match nothing, which is also what makes
// it legal as Partitioned DML.
//
// It writes NULL and not FALSE, for the reason the whole marker design turns on: a
// FALSE row is INSIDE the index's null filter, so it would keep costing an index
// entry while matching nothing. Purging to FALSE would be the worst of both worlds
// and is exactly the mistake the column's nullability exists to prevent.
func lexicalPurgeStmt(entID string) spanner.Statement {
	return spanner.Statement{
		SQL: `UPDATE AgentVectorContext SET LexicalEnabled = NULL
		       WHERE EnterpriseId = @entId AND LexicalEnabled IS NOT NULL`,
		Params: map[string]any{"entId": entID},
	}
}

// PurgeLexicalMarker clears the marker from every chunk the enterprise holds in this
// data-plane database, removing its entries from the lexical search index and
// reclaiming their storage. It returns the number of chunks unmarked.
//
// IT EXISTS BECAUSE WITHDRAWAL ALONE DOES NOT RECLAIM ANYTHING. Clearing the
// enterprise's control-plane columns stops the channel being served and stops new
// chunks being indexed, both immediately, but it leaves every existing marker in
// place and therefore every existing index entry. That is the right default: a
// disable/re-enable cycle should not pay for the full sweep twice, and "stop serving
// this" is the common case. But it means an enterprise that withdrew kept paying for
// index storage with no way to stop, which is what this closes.
//
// Partitioned DML for the same reasons as the backfill, with the same consequence:
// NOT atomic, so a failure leaves some chunks unmarked and some not. Re-running is
// the fix, and re-running is free because the predicate matches only what remains.
//
// The caller MUST clear the enterprise's adoption first. Purging while adoption
// stands would be undone by the next commit to each affected scope, since the commit
// path stamps the marker from adoption, so the storage would return chunk by chunk
// with nothing reporting it.
func (s *Store) PurgeLexicalMarker(ctx context.Context, dbPath, entID string) (int64, error) {
	dp, err := s.dp(ctx, dbPath)
	if err != nil {
		return 0, fmt.Errorf("data-plane client for %s: %w", dbPath, err)
	}
	n, err := dp.PartitionedUpdate(ctx, lexicalPurgeStmt(entID))
	if err != nil {
		return 0, fmt.Errorf("purge lexical marker for %s: %w", entID, err)
	}
	return n, nil
}

// BackfillLexicalMarker marks every unmarked chunk the enterprise holds in this
// data-plane database, admitting its existing content to the lexical search index.
// It returns the number of chunks marked.
//
// This is the enable path (add-hybrid-retrieval task 2.7), and it is what makes good
// the spec's promise that a chunk written before the channel existed becomes
// searchable without the caller re-committing it. It also closes the cpcache
// staleness window on the commit path: a chunk that landed unmarked because the
// cache had not yet seen the enable is, by definition, an unmarked chunk, so this
// covers it with no special case.
//
// PARTITIONED DML, not an ordinary transaction. The statement may touch every chunk
// an enterprise owns, which is exactly the shape a single read-write transaction
// handles badly: it would hold locks across the enterprise's whole memory footprint
// while live commits are trying to write into it, and it can exceed a transaction's
// mutation limit outright. Partitioned DML is allowed to apply a statement more than
// once, which is safe here for the same reason the re-run is: the `IS NULL` predicate
// makes a second application a no-op.
//
// The consequence to know about is that it is NOT atomic. A failure partway leaves
// some scopes marked and some not, which is why readiness is a COUNT of what remains
// (LexicalUnmarkedChunks) rather than a flag this function sets on success.
func (s *Store) BackfillLexicalMarker(ctx context.Context, dbPath, entID string) (int64, error) {
	dp, err := s.dp(ctx, dbPath)
	if err != nil {
		return 0, fmt.Errorf("data-plane client for %s: %w", dbPath, err)
	}
	n, err := dp.PartitionedUpdate(ctx, lexicalBackfillStmt(entID))
	if err != nil {
		return 0, fmt.Errorf("backfill lexical marker for %s: %w", entID, err)
	}
	return n, nil
}

// LexicalUnmarkedChunks counts the enterprise's chunks that carry no adoption
// marker and are therefore absent from the lexical search index.
//
// THIS IS THE READINESS GATE (add-hybrid-retrieval task 2.8), and it is DERIVED
// rather than declared. A flag saying "the backfill finished" would be a second
// declaration of a fact the data already holds, and would go on saying so after a
// chunk landed unmarked for some other reason, such as a commit that ran while the
// control-plane cache was cold, say, or a backfill that failed partway through a
// non-atomic partitioned update. Counting the rows cannot drift from the rows.
//
// Zero means every chunk the enterprise holds is in the index, so the lexical
// channel ranks over the whole slice. Non-zero means it would rank over a subset and
// silently return fewer results than the slice contains, which is the non-truncation
// failure the index's partitioning exists to prevent, arriving by a different route.
// The channel must not be served for the enterprise until this is zero.
//
// It is a COUNT over the enterprise's chunks and therefore NOT a per-query check.
// The read path gates on adoption, which is cached; this is for the enable path and
// for an operator asking whether an enterprise is ready.
func (s *Store) LexicalUnmarkedChunks(ctx context.Context, dbPath, entID string) (int64, error) {
	dp, err := s.dp(ctx, dbPath)
	if err != nil {
		return 0, fmt.Errorf("data-plane client for %s: %w", dbPath, err)
	}
	iter := dp.Single().Query(ctx, lexicalUnmarkedStmt(entID))
	defer iter.Stop()
	row, err := iter.Next()
	if err != nil {
		return 0, fmt.Errorf("count unmarked chunks for %s: %w", entID, err)
	}
	var n int64
	if err := row.Columns(&n); err != nil {
		return 0, fmt.Errorf("scan unmarked count for %s: %w", entID, err)
	}
	return n, nil
}
