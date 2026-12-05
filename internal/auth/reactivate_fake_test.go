package auth

import (
	"context"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/vidra/vidra-core/internal/store/sqlcgen"
)

// The self-reactivation queries (0198) over fakeRepo. Each mirrors its SQL's
// predicate exactly: a fake looser than the query would let a refusal test
// pass for the wrong reason.

func (f *fakeRepo) userByID(id uuid.UUID) (string, sqlcgen.User, bool) {
	for k, u := range f.byEmail {
		if u.ID == id {
			return k, u, true
		}
	}
	return "", sqlcgen.User{}, false
}

// SelfDeactivateUser: flag and marker together, only for an active, live account.
func (f *fakeRepo) SelfDeactivateUser(_ context.Context, id uuid.UUID) (int64, error) {
	k, u, ok := f.userByID(id)
	if !ok || !u.IsActive || u.DeletedAt.Valid {
		return 0, nil
	}
	u.IsActive = false
	f.byEmail[k] = u
	if f.selfDeactivated == nil {
		f.selfDeactivated = map[uuid.UUID]bool{}
	}
	f.selfDeactivated[id] = true
	return 1, nil
}

func (f *fakeRepo) GetSelfReactivationState(_ context.Context, id uuid.UUID) (sqlcgen.GetSelfReactivationStateRow, error) {
	_, u, ok := f.userByID(id)
	if !ok {
		return sqlcgen.GetSelfReactivationStateRow{}, pgx.ErrNoRows
	}
	return sqlcgen.GetSelfReactivationStateRow{
		Deleted:     u.DeletedAt.Valid,
		HasMarker:   f.selfDeactivated[id],
		Banned:      f.banned[id],
		MfaEnrolled: f.mfaEnrolled[id],
	}, nil
}

// ReactivateSelfDeactivatedAccount mirrors the store's transaction: the
// conditional write, the marker consumed, every session revoked.
func (f *fakeRepo) ReactivateSelfDeactivatedAccount(ctx context.Context, id uuid.UUID) (bool, error) {
	if f.lostReactivationRace {
		f.lostReactivationRace = false
		if _, err := f.ReactivateSelfDeactivatedAccount(ctx, id); err != nil { // the winner
			return false, err
		}
		return false, nil
	}
	k, u, ok := f.userByID(id)
	if !ok || u.IsActive || u.DeletedAt.Valid || !f.selfDeactivated[id] || f.banned[id] || f.mfaEnrolled[id] {
		return false, nil
	}
	u.IsActive = true
	f.byEmail[k] = u
	delete(f.selfDeactivated, id)
	return true, f.RevokeAllUserSessions(ctx, id)
}
