package store

import (
	"context"

	"github.com/vidra/vidra-core/internal/store/sqlcgen"
)

// E2EERepo is the encrypted-messaging repository: the sqlc queries, plus a way
// to run a send's writes as one transaction.
type E2EERepo struct {
	*sqlcgen.Queries
	s *Store
}

// E2EERepository returns the repository to hand e2ee.NewService.
func (s *Store) E2EERepository() *E2EERepo {
	return &E2EERepo{Queries: s.Queries(), s: s}
}

// InTx runs fn against queries bound to one transaction and commits only if fn
// returns nil. One message is one envelope row per device: inside a single
// transaction they either all exist or none do, and they share one created_at
// (now() is the transaction's start time), which is what lets a reader count
// messages rather than envelopes.
func (r *E2EERepo) InTx(ctx context.Context, fn func(*sqlcgen.Queries) error) error {
	tx, err := r.s.Pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if err := fn(r.Queries.WithTx(tx)); err != nil {
		return err
	}
	return tx.Commit(ctx)
}
