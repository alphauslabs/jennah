package postgres

import (
	"time"

	"github.com/alphauslabs/jennah/pkg/gatewaystore"
	"github.com/jackc/pgx/v5/pgxpool"
)

// Store implements gatewaystore.Backend over PostgreSQL 16+.
type Store struct {
	pool  *pgxpool.Pool
	clock func() time.Time
}

var (
	_ gatewaystore.Backend       = (*Store)(nil)
	_ gatewaystore.BatchRecorder = (*Store)(nil)
)

// New constructs a PostgreSQL gatewaystore Backend backed by pool.
func New(pool *pgxpool.Pool) *Store {
	return &Store{
		pool:  pool,
		clock: func() time.Time { return time.Now().UTC() },
	}
}

// SetClock overrides the wall clock (used by tests).
func (s *Store) SetClock(fn func() time.Time) {
	if fn != nil {
		s.clock = fn
	}
}

func (s *Store) now() time.Time {
	return s.clock().UTC().Truncate(time.Microsecond)
}

func nonNilStrings(ss []string) []string {
	if ss == nil {
		return []string{}
	}
	return ss
}
