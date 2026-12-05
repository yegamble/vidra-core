package httpapi

import (
	"context"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/vidra/vidra-core/internal/store/sqlcgen"
)

// The self-reactivation queries (0198) over authFakeRepo, each mirroring its
// SQL predicate exactly (a looser fake would let a refusal test pass for the
// wrong reason). The real statements are proven against Postgres in
// internal/store/self_reactivation_integration_test.go.

func (f *authFakeRepo) userKeyByID(id uuid.UUID) (string, sqlcgen.User, bool) {
	for k, u := range f.users {
		if u.ID == id {
			return k, u, true
		}
	}
	return "", sqlcgen.User{}, false
}

func (f *authFakeRepo) hasMFA(id uuid.UUID) bool { return f.mfaOf != nil && f.mfaOf(id) }

func (f *authFakeRepo) SelfDeactivateUser(_ context.Context, id uuid.UUID) (int64, error) {
	k, u, ok := f.userKeyByID(id)
	if !ok || !u.IsActive || u.DeletedAt.Valid {
		return 0, nil
	}
	u.IsActive = false
	f.users[k] = u
	if f.selfDeactivated == nil {
		f.selfDeactivated = map[uuid.UUID]bool{}
	}
	f.selfDeactivated[id] = true
	return 1, nil
}

func (f *authFakeRepo) ClearSelfDeactivation(_ context.Context, id uuid.UUID) error {
	delete(f.selfDeactivated, id)
	return nil
}

func (f *authFakeRepo) GetSelfReactivationState(_ context.Context, id uuid.UUID) (sqlcgen.GetSelfReactivationStateRow, error) {
	_, u, ok := f.userKeyByID(id)
	if !ok {
		return sqlcgen.GetSelfReactivationStateRow{}, pgx.ErrNoRows
	}
	_, banned := f.bans[id]
	return sqlcgen.GetSelfReactivationStateRow{
		Deleted: u.DeletedAt.Valid, HasMarker: f.selfDeactivated[id], Banned: banned, MfaEnrolled: f.hasMFA(id),
	}, nil
}

func (f *authFakeRepo) ReactivateSelfDeactivatedAccount(ctx context.Context, id uuid.UUID) (bool, error) {
	if f.lostReactivationRace {
		f.lostReactivationRace = false
		if _, err := f.ReactivateSelfDeactivatedAccount(ctx, id); err != nil { // the winner
			return false, err
		}
		return false, nil
	}
	k, u, ok := f.userKeyByID(id)
	if _, banned := f.bans[id]; !ok || u.IsActive || u.DeletedAt.Valid || !f.selfDeactivated[id] || banned || f.hasMFA(id) {
		return false, nil
	}
	u.IsActive = true
	f.users[k] = u
	delete(f.selfDeactivated, id)
	return true, f.RevokeAllUserSessions(ctx, id)
}
