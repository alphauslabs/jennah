package querygate

import (
	"context"
	"time"

	"cloud.google.com/go/civil"
	"cloud.google.com/go/spanner"
	"google.golang.org/grpc/codes"
)

// ControlPlaneDDL is the shared daily query and memory-write counts, in MainDB, applied by
// `jennah migrate`. Additive and idempotent.
//
// One row per (enterprise, UTC day), incremented by each serving node's flusher.
// Kept a week: the gate only ever reads today's row, and the margin is for an
// operator reading yesterday's. This is an ADMISSION counter, approximate by a
// bounded overshoot; it is not a billing meter (that is add-usage-metering's).
var ControlPlaneDDL = []string{
	`CREATE TABLE IF NOT EXISTS EnterpriseQueryCounts (
		EnterpriseId STRING(64) NOT NULL,
		Day          DATE       NOT NULL,
		Count        INT64      NOT NULL,
		UpdatedAt    TIMESTAMP  NOT NULL OPTIONS (allow_commit_timestamp=true),
	) PRIMARY KEY (EnterpriseId, Day DESC),
	  ROW DELETION POLICY (OLDER_THAN(UpdatedAt, INTERVAL 7 DAY))`,

	// The memory write gate's daily item count (add-free-cost-bounds, design D3).
	// Same shape and retention as the query count, in its own table so the two
	// allowances never share a row.
	`CREATE TABLE IF NOT EXISTS EnterpriseWriteCounts (
		EnterpriseId STRING(64) NOT NULL,
		Day          DATE       NOT NULL,
		Count        INT64      NOT NULL,
		UpdatedAt    TIMESTAMP  NOT NULL OPTIONS (allow_commit_timestamp=true),
	) PRIMARY KEY (EnterpriseId, Day DESC),
	  ROW DELETION POLICY (OLDER_THAN(UpdatedAt, INTERVAL 7 DAY))`,
}

// The tables the two gates count into.
const (
	QueryCountsTable = "EnterpriseQueryCounts"
	WriteCountsTable = "EnterpriseWriteCounts"
)

// SpannerStore is the Store over the control-plane database. Table is the count
// table; empty means QueryCountsTable.
type SpannerStore struct {
	Client *spanner.Client
	Table  string
}

func (s SpannerStore) table() string {
	if s.Table == "" {
		return QueryCountsTable
	}
	return s.Table
}

// Add increments the (enterprise, day) row by delta in one read-write transaction
// and returns the total. delta 0 reads without writing, as one strong single read
// rather than a read-write transaction: it is on a heavy write's request path
// (Spec.FreshAbove), and it needs no lock.
func (s SpannerStore) Add(ctx context.Context, enterpriseID string, day time.Time, delta int64) (int64, error) {
	d := civil.DateOf(day.UTC())
	if delta == 0 {
		row, err := s.Client.Single().ReadRow(ctx, s.table(), spanner.Key{enterpriseID, d}, []string{"Count"})
		if spanner.ErrCode(err) == codes.NotFound {
			return 0, nil
		}
		if err != nil {
			return 0, err
		}
		var total int64
		if err := row.Column(0, &total); err != nil {
			return 0, err
		}
		return total, nil
	}
	var total int64
	_, err := s.Client.ReadWriteTransaction(ctx, func(ctx context.Context, txn *spanner.ReadWriteTransaction) error {
		total = 0
		row, err := txn.ReadRow(ctx, s.table(), spanner.Key{enterpriseID, d}, []string{"Count"})
		switch {
		case spanner.ErrCode(err) == codes.NotFound:
		case err != nil:
			return err
		default:
			if err := row.Column(0, &total); err != nil {
				return err
			}
		}
		if delta == 0 {
			return nil
		}
		total += delta
		return txn.BufferWrite([]*spanner.Mutation{spanner.InsertOrUpdate(s.table(),
			[]string{"EnterpriseId", "Day", "Count", "UpdatedAt"},
			[]any{enterpriseID, d, total, spanner.CommitTimestamp})})
	})
	return total, err
}
