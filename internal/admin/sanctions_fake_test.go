package admin

import (
	"context"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/vidra/vidra-core/internal/store/sqlcgen"
)

func (f *fakeRepo) CreateAccountSanction(_ context.Context, a sqlcgen.CreateAccountSanctionParams) (sqlcgen.AccountSanction, error) {
	row := sqlcgen.AccountSanction{ID: uuid.New(), UserID: a.UserID, Kind: a.Kind, Reason: a.Reason, InternalNote: a.InternalNote,
		HideContent: a.HideContent, EndsAt: a.EndsAt, CreatedAt: time.Now(), CreatedBy: a.CreatedBy}
	f.sanctions = append(f.sanctions, row)
	return row, nil
}

func (f *fakeRepo) ListAccountSanctions(_ context.Context, id uuid.UUID) ([]sqlcgen.ListAccountSanctionsRow, error) {
	var out []sqlcgen.ListAccountSanctionsRow
	for i := len(f.sanctions) - 1; i >= 0; i-- {
		if r := f.sanctions[i]; r.UserID == id {
			out = append(out, sqlcgen.ListAccountSanctionsRow{ID: r.ID, UserID: r.UserID, Kind: r.Kind, Reason: r.Reason,
				InternalNote: r.InternalNote, HideContent: r.HideContent, EndsAt: r.EndsAt, CreatedAt: r.CreatedAt, LiftedAt: r.LiftedAt})
		}
	}
	return out, nil
}

func (f *fakeRepo) GetOpenSuspension(_ context.Context, id uuid.UUID) (sqlcgen.AccountSanction, error) {
	for _, r := range f.sanctions {
		if r.UserID == id && r.Kind == "suspension" && !r.LiftedAt.Valid {
			return r, nil
		}
	}
	return sqlcgen.AccountSanction{}, pgx.ErrNoRows
}

func (f *fakeRepo) CloseOpenSanctions(_ context.Context, a sqlcgen.CloseOpenSanctionsParams) error {
	for i, r := range f.sanctions {
		if r.UserID == a.UserID && r.Kind == a.Kind && !r.LiftedAt.Valid {
			f.sanctions[i].LiftedAt = pgtype.Timestamptz{Time: time.Now(), Valid: true}
			f.sanctions[i].LiftedBy = a.LiftedBy
		}
	}
	return nil
}

func (f *fakeRepo) LockUserForSanction(ctx context.Context, id uuid.UUID) (uuid.UUID, error) {
	if _, err := f.GetUserByID(ctx, id); err != nil {
		return uuid.Nil, pgx.ErrNoRows
	}
	return id, nil
}

func (f *fakeRepo) ListExpiredSuspensionUsers(context.Context) ([]uuid.UUID, error) { return nil, nil }
func (f *fakeRepo) ExpireSuspension(context.Context, uuid.UUID) (int64, error)      { return 0, nil }

// Appeals are proven over HTTP and in the store; this fake only satisfies the interface.
func (f *fakeRepo) LiftSanction(context.Context, sqlcgen.LiftSanctionParams) error { return nil }
func (f *fakeRepo) ListHolderSanctions(context.Context, uuid.UUID) ([]sqlcgen.ListHolderSanctionsRow, error) {
	return nil, nil
}
func (f *fakeRepo) AcknowledgeWarning(context.Context, sqlcgen.AcknowledgeWarningParams) (int64, error) {
	return 0, nil
}
func (f *fakeRepo) GetHolderSanctionForAppeal(context.Context, sqlcgen.GetHolderSanctionForAppealParams) (sqlcgen.GetHolderSanctionForAppealRow, error) {
	return sqlcgen.GetHolderSanctionForAppealRow{}, pgx.ErrNoRows
}
func (f *fakeRepo) CreateAccountAppeal(context.Context, sqlcgen.CreateAccountAppealParams) (sqlcgen.AccountAppeal, error) {
	return sqlcgen.AccountAppeal{}, pgx.ErrNoRows
}
func (f *fakeRepo) ListAccountAppeals(context.Context, sqlcgen.ListAccountAppealsParams) ([]sqlcgen.ListAccountAppealsRow, error) {
	return nil, nil
}
func (f *fakeRepo) CountAccountAppeals(context.Context, sqlcgen.CountAccountAppealsParams) (int64, error) {
	return 0, nil
}
func (f *fakeRepo) GetAccountAppeal(context.Context, uuid.UUID) (sqlcgen.GetAccountAppealRow, error) {
	return sqlcgen.GetAccountAppealRow{}, pgx.ErrNoRows
}
func (f *fakeRepo) DecideAccountAppeal(context.Context, sqlcgen.DecideAccountAppealParams) (int64, error) {
	return 0, nil
}
func (f *fakeRepo) ListStaffMessages(context.Context, uuid.UUID) ([]sqlcgen.ListStaffMessagesRow, error) {
	return nil, nil
}
func (f *fakeRepo) MarkStaffMessagesRead(context.Context, sqlcgen.MarkStaffMessagesReadParams) (int64, error) {
	return 0, nil
}

func (f *fakeRepo) ListUpheldReports(context.Context, sqlcgen.ListUpheldReportsParams) ([]sqlcgen.ListUpheldReportsRow, error) {
	return nil, nil
}
func (f *fakeRepo) CountRecentReporters(context.Context, sqlcgen.CountRecentReportersParams) (int64, error) {
	return 0, nil
}
func (f *fakeRepo) ListKnownDevices(context.Context, uuid.UUID) ([]sqlcgen.ListKnownDevicesRow, error) {
	return nil, nil
}

func (f *fakeRepo) CountAccountFingerprints(context.Context, sqlcgen.CountAccountFingerprintsParams) (sqlcgen.CountAccountFingerprintsRow, error) {
	return sqlcgen.CountAccountFingerprintsRow{}, nil
}

func (f *fakeRepo) ListLinkedAccounts(context.Context, sqlcgen.ListLinkedAccountsParams) ([]sqlcgen.ListLinkedAccountsRow, error) {
	return nil, nil
}

func (f *fakeRepo) PreviewRestrictions(context.Context, sqlcgen.PreviewRestrictionsParams) ([]sqlcgen.PreviewRestrictionsRow, error) {
	return nil, nil
}

func (f *fakeRepo) PreviewSevereSpammers(context.Context, sqlcgen.PreviewSevereSpammersParams) ([]sqlcgen.PreviewSevereSpammersRow, error) {
	return nil, nil
}

func (f *fakeRepo) ReviewAccountLink(context.Context, sqlcgen.ReviewAccountLinkParams) (int64, error) {
	return 1, nil
}

func (f *fakeRepo) ClearAccountLinkReview(context.Context, sqlcgen.ClearAccountLinkReviewParams) error {
	return nil
}
