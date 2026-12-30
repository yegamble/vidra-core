package httpapi

import (
	"context"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/vidra/vidra-core/internal/store/sqlcgen"
)

func (f *authFakeRepo) CreateAccountSanction(_ context.Context, a sqlcgen.CreateAccountSanctionParams) (sqlcgen.AccountSanction, error) {
	row := sqlcgen.AccountSanction{ID: uuid.New(), UserID: a.UserID, Kind: a.Kind, Reason: a.Reason, InternalNote: a.InternalNote,
		HideContent: a.HideContent, EndsAt: a.EndsAt, CreatedAt: time.Now(), CreatedBy: a.CreatedBy}
	if a.Send {
		row.SentAt = pgtype.Timestamptz{Time: row.CreatedAt, Valid: true}
	}
	f.sanctions = append(f.sanctions, row)
	return row, nil
}

func (f *authFakeRepo) ListAccountSanctions(_ context.Context, id uuid.UUID) ([]sqlcgen.ListAccountSanctionsRow, error) {
	var out []sqlcgen.ListAccountSanctionsRow
	for i := len(f.sanctions) - 1; i >= 0; i-- {
		if r := f.sanctions[i]; r.UserID == id {
			out = append(out, sqlcgen.ListAccountSanctionsRow{ID: r.ID, UserID: r.UserID, Kind: r.Kind, Reason: r.Reason,
				InternalNote: r.InternalNote, HideContent: r.HideContent, EndsAt: r.EndsAt, CreatedAt: r.CreatedAt, LiftedAt: r.LiftedAt,
				SentAt: r.SentAt, AcknowledgedAt: r.AcknowledgedAt})
		}
	}
	return out, nil
}

func (f *authFakeRepo) GetOpenSuspension(_ context.Context, id uuid.UUID) (sqlcgen.AccountSanction, error) {
	for _, r := range f.sanctions {
		if r.UserID == id && r.Kind == "suspension" && !r.LiftedAt.Valid {
			return r, nil
		}
	}
	return sqlcgen.AccountSanction{}, pgx.ErrNoRows
}

func (f *authFakeRepo) CloseOpenSanctions(_ context.Context, a sqlcgen.CloseOpenSanctionsParams) error {
	for i, r := range f.sanctions {
		if r.UserID == a.UserID && r.Kind == a.Kind && !r.LiftedAt.Valid {
			f.sanctions[i].LiftedAt = pgtype.Timestamptz{Time: time.Now(), Valid: true}
			f.sanctions[i].LiftedBy = a.LiftedBy
		}
	}
	return nil
}

func (f *authFakeRepo) LockUserForSanction(ctx context.Context, id uuid.UUID) (uuid.UUID, error) {
	if _, err := f.GetUserByID(ctx, id); err != nil {
		return uuid.Nil, pgx.ErrNoRows
	}
	return id, nil
}

func (f *authFakeRepo) ListExpiredSuspensionUsers(context.Context) ([]uuid.UUID, error) {
	return nil, nil
}
func (f *authFakeRepo) ExpireSuspension(context.Context, uuid.UUID) (int64, error) { return 0, nil }

func (f *authFakeRepo) GetActiveSuspension(ctx context.Context, id uuid.UUID) (sqlcgen.AccountSanction, error) {
	r, err := f.GetOpenSuspension(ctx, id)
	if err == nil && !r.EndsAt.Time.After(time.Now()) {
		return sqlcgen.AccountSanction{}, pgx.ErrNoRows
	}
	return r, err
}

func (contractAuthRepo) GetActiveSuspension(context.Context, uuid.UUID) (sqlcgen.AccountSanction, error) {
	return sqlcgen.AccountSanction{}, pgx.ErrNoRows
}

func (contractAuthRepo) GetBanInForce(context.Context, uuid.UUID) (sqlcgen.GetBanInForceRow, error) {
	return sqlcgen.GetBanInForceRow{}, pgx.ErrNoRows
}
