package httpapi

import (
	"context"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/vidra/vidra-core/internal/mail"
	"github.com/vidra/vidra-core/internal/store/sqlcgen"
)

func (f *authFakeRepo) sanctionByID(id uuid.UUID) *sqlcgen.AccountSanction {
	for i := range f.sanctions {
		if f.sanctions[i].ID == id {
			return &f.sanctions[i]
		}
	}
	return nil
}

func sanctionInForce(s *sqlcgen.AccountSanction) bool {
	return !s.LiftedAt.Valid && (!s.EndsAt.Valid || s.EndsAt.Time.After(time.Now()))
}

func (f *authFakeRepo) LiftSanction(_ context.Context, a sqlcgen.LiftSanctionParams) error {
	if s := f.sanctionByID(a.ID); s != nil && !s.LiftedAt.Valid {
		s.LiftedAt, s.LiftedBy = pgtype.Timestamptz{Time: time.Now(), Valid: true}, a.LiftedBy
	}
	return nil
}

func (f *authFakeRepo) ListHolderSanctions(_ context.Context, id uuid.UUID) ([]sqlcgen.ListHolderSanctionsRow, error) {
	var out []sqlcgen.ListHolderSanctionsRow
	for i := range f.sanctions {
		s := &f.sanctions[i]
		if s.UserID != id || s.Kind == "note" {
			continue
		}
		row := sqlcgen.ListHolderSanctionsRow{ID: s.ID, Kind: s.Kind, Reason: s.Reason, HideContent: s.HideContent,
			EndsAt: s.EndsAt, CreatedAt: s.CreatedAt, LiftedAt: s.LiftedAt, AcknowledgedAt: s.AcknowledgedAt, InForce: sanctionInForce(s)}
		for _, a := range f.appeals {
			if a.SanctionID == s.ID {
				row.AppealID = pgtype.UUID{Bytes: a.ID, Valid: true}
				row.AppealMessage, row.AppealStatus, row.AppealReply = &a.Message, &a.Status, &a.Reply
				row.AppealedAt, row.AppealDecidedAt = pgtype.Timestamptz{Time: a.CreatedAt, Valid: true}, a.DecidedAt
			}
		}
		out = append(out, row)
	}
	return out, nil
}

func (f *authFakeRepo) AcknowledgeWarning(_ context.Context, a sqlcgen.AcknowledgeWarningParams) (int64, error) {
	s := f.sanctionByID(a.ID)
	if s == nil || s.UserID != a.UserID || s.Kind != "warning" {
		return 0, nil
	}
	if !s.AcknowledgedAt.Valid {
		s.AcknowledgedAt = pgtype.Timestamptz{Time: time.Now(), Valid: true}
	}
	return 1, nil
}

func (f *authFakeRepo) GetHolderSanctionForAppeal(_ context.Context, a sqlcgen.GetHolderSanctionForAppealParams) (sqlcgen.GetHolderSanctionForAppealRow, error) {
	s := f.sanctionByID(a.ID)
	if s == nil || s.UserID != a.UserID || s.Kind == "note" {
		return sqlcgen.GetHolderSanctionForAppealRow{}, pgx.ErrNoRows
	}
	return sqlcgen.GetHolderSanctionForAppealRow{ID: s.ID, InForce: sanctionInForce(s)}, nil
}

func (f *authFakeRepo) CreateAccountAppeal(_ context.Context, a sqlcgen.CreateAccountAppealParams) (sqlcgen.AccountAppeal, error) {
	for _, x := range f.appeals {
		if x.SanctionID == a.SanctionID {
			return sqlcgen.AccountAppeal{}, pgx.ErrNoRows
		}
	}
	row := &sqlcgen.AccountAppeal{ID: uuid.New(), SanctionID: a.SanctionID, Message: a.Message, Status: "open", CreatedAt: time.Now()}
	f.appeals = append(f.appeals, row)
	return *row, nil
}

func (f *authFakeRepo) ListAccountAppeals(ctx context.Context, a sqlcgen.ListAccountAppealsParams) ([]sqlcgen.ListAccountAppealsRow, error) {
	var out []sqlcgen.ListAccountAppealsRow
	for _, x := range f.appeals {
		s := f.sanctionByID(x.SanctionID)
		u, err := f.GetUserByID(ctx, s.UserID)
		if err != nil {
			return nil, err
		}
		inForce := sanctionInForce(s)
		if (a.WaitingOnly && (x.Status != "open" || !inForce)) || (a.OrdinaryOnly && (u.Role != "user" || u.IsOwner)) {
			continue
		}
		out = append(out, sqlcgen.ListAccountAppealsRow{ID: x.ID, SanctionID: s.ID, Message: x.Message, Status: x.Status, Reply: x.Reply,
			CreatedAt: x.CreatedAt, DecidedAt: x.DecidedAt, UserID: u.ID, Username: u.Username, Kind: s.Kind, Reason: s.Reason, InForce: inForce})
	}
	return out, nil
}

func (f *authFakeRepo) CountAccountAppeals(ctx context.Context, a sqlcgen.CountAccountAppealsParams) (int64, error) {
	rows, err := f.ListAccountAppeals(ctx, sqlcgen.ListAccountAppealsParams{WaitingOnly: a.WaitingOnly, OrdinaryOnly: a.OrdinaryOnly})
	return int64(len(rows)), err
}

func (f *authFakeRepo) GetAccountAppeal(_ context.Context, id uuid.UUID) (sqlcgen.GetAccountAppealRow, error) {
	for _, x := range f.appeals {
		if x.ID == id {
			s := f.sanctionByID(x.SanctionID)
			return sqlcgen.GetAccountAppealRow{ID: x.ID, Status: x.Status, SanctionID: s.ID, UserID: s.UserID, Kind: s.Kind,
				HideContent: s.HideContent, InForce: sanctionInForce(s)}, nil
		}
	}
	return sqlcgen.GetAccountAppealRow{}, pgx.ErrNoRows
}

func (f *authFakeRepo) DecideAccountAppeal(_ context.Context, a sqlcgen.DecideAccountAppealParams) (int64, error) {
	for _, x := range f.appeals {
		if x.ID == a.ID && x.Status == "open" {
			x.Status, x.Reply, x.DecidedBy = a.Status, a.Reply, a.DecidedBy
			x.DecidedAt = pgtype.Timestamptz{Time: time.Now(), Valid: true}
			return 1, nil
		}
	}
	return 0, nil
}

func (m *captureResetMailer) SendAppealDecided(_ context.Context, _ string, n mail.AppealNotice) error {
	m.appealAnswers = append(m.appealAnswers, n)
	return nil
}

func (m *captureResetMailer) SendSanction(ctx context.Context, email string, n mail.SanctionNotice) error {
	m.sanctions = append(m.sanctions, n)
	if n.Kind == "warning" {
		return nil
	}
	return m.SendAccountSuspended(ctx, email, n.Reason)
}

func (f *authFakeRepo) GetBanInForce(ctx context.Context, id uuid.UUID) (sqlcgen.GetBanInForceRow, error) {
	ban, err := f.GetUserBan(ctx, id)
	if err != nil {
		return sqlcgen.GetBanInForceRow{}, err
	}
	if u, err := f.GetUserByID(ctx, id); err != nil || u.IsActive || u.DeletedAt.Valid {
		return sqlcgen.GetBanInForceRow{}, pgx.ErrNoRows
	}
	row := sqlcgen.GetBanInForceRow{Reason: ban.Reason}
	for _, s := range f.sanctions {
		if s.UserID == id && s.Kind == "ban" && !s.LiftedAt.Valid {
			row.SanctionID = pgtype.UUID{Bytes: s.ID, Valid: true}
		}
	}
	return row, nil
}

func (f *authFakeRepo) ListStaffMessages(_ context.Context, id uuid.UUID) ([]sqlcgen.ListStaffMessagesRow, error) {
	var out []sqlcgen.ListStaffMessagesRow
	for i := len(f.sanctions) - 1; i >= 0; i-- {
		if s := f.sanctions[i]; s.UserID == id && s.SentAt.Valid {
			out = append(out, sqlcgen.ListStaffMessagesRow{ID: s.ID, Body: s.InternalNote, SentAt: s.SentAt, ReadAt: s.AcknowledgedAt})
		}
	}
	return out, nil
}

func (f *authFakeRepo) MarkStaffMessagesRead(_ context.Context, a sqlcgen.MarkStaffMessagesReadParams) (int64, error) {
	seen := f.sanctionByID(a.ID)
	if seen == nil || seen.UserID != a.UserID || !seen.SentAt.Valid {
		return 0, nil
	}
	var n int64
	for i := range f.sanctions {
		s := &f.sanctions[i]
		if s.UserID != a.UserID || !s.SentAt.Valid || s.CreatedAt.After(seen.CreatedAt) {
			continue
		}
		if !s.AcknowledgedAt.Valid {
			s.AcknowledgedAt = pgtype.Timestamptz{Time: time.Now(), Valid: true}
		}
		n++
	}
	return n, nil
}
