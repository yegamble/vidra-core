package store

import (
	"context"

	"github.com/vidra/vidra-core/internal/store/sqlcgen"
)

// MessagingRepo is the messaging repository: the sqlc queries, plus a way to
// run a membership change as one transaction.
type MessagingRepo struct {
	*sqlcgen.Queries
	s *Store
}

// MessagingRepository returns the repository to hand messaging.NewService.
func (s *Store) MessagingRepository() *MessagingRepo {
	return &MessagingRepo{Queries: s.Queries(), s: s}
}

// InTx runs fn against queries bound to one transaction and commits only if fn
// returns nil. Adding someone to a group locks the group's row, then counts its
// members, then inserts: each statement sees what earlier transactions
// committed, which a single statement holding the same lock would not, so the
// member cap holds when two adds arrive together.
func (r *MessagingRepo) InTx(ctx context.Context, fn func(*sqlcgen.Queries) error) error {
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
