package store

import (
	"context"
	"errors"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// SelfReactivationRepo is the auth service's self-reactivation seam: the one
// write that needs a transaction the sqlc queries cannot express alone.
type SelfReactivationRepo struct {
	s *Store
}

// SelfReactivationRepository returns the repository to hand auth.WithSelfReactivation.
func (s *Store) SelfReactivationRepository() *SelfReactivationRepo {
	return &SelfReactivationRepo{s: s}
}

// ReactivateSelfDeactivatedAccount reopens an account its owner closed, and
// reports whether it did.
//
// It locks the users row first (LockUserForReactivation) and runs the
// conditional write as a SEPARATE statement, so under READ COMMITTED the
// eligibility subqueries read a snapshot taken after every concurrent writer
// of is_active has committed — a staff ban that cleared the marker while this
// waited is seen, not overtaken (the OwnershipRepo pattern). On success the
// account's sessions are revoked in the same transaction: the revoke at
// deactivation was best-effort, and a reopened account must not wake up still
// signed in on a device its owner walked away from.
func (r *SelfReactivationRepo) ReactivateSelfDeactivatedAccount(ctx context.Context, userID uuid.UUID) (bool, error) {
	tx, err := r.s.Pool.Begin(ctx)
	if err != nil {
		return false, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	q := r.s.Queries().WithTx(tx)
	if _, err := q.LockUserForReactivation(ctx, userID); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return false, nil
		}
		return false, err
	}
	n, err := q.ReactivateSelfDeactivatedUser(ctx, userID)
	if err != nil {
		return false, err
	}
	if n == 0 {
		return false, nil
	}
	if err := q.RevokeAllUserSessions(ctx, userID); err != nil {
		return false, err
	}
	return true, tx.Commit(ctx)
}
