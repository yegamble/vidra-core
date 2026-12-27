package auth

import (
	"context"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/vidra/vidra-core/internal/store/sqlcgen"
)

func (f *fakeRepo) GetActiveSuspension(_ context.Context, id uuid.UUID) (sqlcgen.AccountSanction, error) {
	if f.suspensionErr != nil {
		return sqlcgen.AccountSanction{}, f.suspensionErr
	}
	if s, ok := f.suspended[id]; ok {
		return s, nil
	}
	return sqlcgen.AccountSanction{}, pgx.ErrNoRows
}

func (f *fakeRepo) GetBanInForce(_ context.Context, id uuid.UUID) (sqlcgen.GetBanInForceRow, error) {
	if b, ok := f.bans[id]; ok {
		return b, nil
	}
	return sqlcgen.GetBanInForceRow{}, pgx.ErrNoRows
}
