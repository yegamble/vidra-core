package store

import (
	"context"

	"github.com/vidra/vidra-core/internal/store/sqlcgen"
)

// SearchOutboxRepo is the search outbox drainer's repository: the sqlc queries,
// except that ClaimDueSearchEvents is serialised across every drainer.
type SearchOutboxRepo struct {
	*sqlcgen.Queries
	s *Store
}

// SearchOutboxRepository returns the repository to hand searchevents.NewDrainer.
func (s *Store) SearchOutboxRepository() *SearchOutboxRepo {
	return &SearchOutboxRepo{Queries: s.Queries(), s: s}
}

// ClaimDueSearchEvents runs the head-of-line claim under one advisory lock
// shared by every api instance (vidra-core#267).
//
// The claim decides where the queue's head is from its statement snapshot. Its
// row locks already stop a second claimer at any row the first one leased --
// but only rows the statement actually locks: one the stale snapshot filters
// out (a previously rejected row that another drainer has just re-leased)
// would be stepped over, and the rows after it sent while it is in flight.
// Taking the lock in its own statement first means the claim, a SEPARATE
// statement, gets a fresh snapshot that includes the previous holder's leases,
// so the ordering does not rest on row-lock re-evaluation alone. This is
// DEFENCE IN DEPTH and NO TEST PINS IT: removing the lock turns no test red,
// because the claim's own FOR UPDATE re-check already orders claimers that
// collide on a row, and the stale-snapshot case above could not be made
// deterministic. The lock is held only for the claim itself, never across
// delivery; the leases are what keep a second drainer off the in-flight rows.
func (r *SearchOutboxRepo) ClaimDueSearchEvents(ctx context.Context, arg sqlcgen.ClaimDueSearchEventsParams) ([]sqlcgen.ClaimDueSearchEventsRow, error) {
	tx, err := r.s.Pool.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended('vidra.search_outbox.claim', 0))`); err != nil {
		return nil, err
	}
	rows, err := r.Queries.WithTx(tx).ClaimDueSearchEvents(ctx, arg)
	if err != nil {
		return nil, err
	}
	return rows, tx.Commit(ctx)
}
