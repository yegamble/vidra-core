package admin

import (
	"context"
	"errors"
	"strings"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/vidra/vidra-core/internal/pgconv"
	"github.com/vidra/vidra-core/internal/store/sqlcgen"
)

// Appeal states. The first three are stored (0220); AppealClosed is read from
// the sanction, when it ended some other way before anyone answered.
const (
	AppealOpen     = "open"
	AppealAccepted = "accepted"
	AppealDeclined = "declined"
	AppealClosed   = "closed"
)

// Bounds on the texts of an appeal, also CHECKs in 0220.
const (
	MaxAppealMessageLen = 2000
	MaxAppealReplyLen   = 1000
)

var (
	// ErrAlreadyAppealed: a sanction is appealed once.
	ErrAlreadyAppealed = errors.New("admin: this action was already appealed")
	// ErrSanctionEnded: nothing is in force any more, so there is nothing to appeal.
	ErrSanctionEnded = errors.New("admin: this action is no longer in force")
	// ErrAppealSettled: the appeal was answered, or its sanction ended.
	ErrAppealSettled = errors.New("admin: this appeal no longer needs an answer")
)

// AppealStatus is what everyone is shown for a stored status.
func AppealStatus(stored string, inForce bool) string {
	if stored == AppealOpen && !inForce {
		return AppealClosed
	}
	return stored
}

// HolderSanctions lists what an account holder may see of their own record.
func (s *Service) HolderSanctions(ctx context.Context, userID uuid.UUID) ([]sqlcgen.ListHolderSanctionsRow, error) {
	return s.repo.ListHolderSanctions(ctx, userID)
}

// AcknowledgeWarning records that the holder has read a warning.
func (s *Service) AcknowledgeWarning(ctx context.Context, userID, sanctionID uuid.UUID) error {
	n, err := s.repo.AcknowledgeWarning(ctx, sqlcgen.AcknowledgeWarningParams{ID: sanctionID, UserID: userID})
	if err == nil && n == 0 {
		return ErrNotFound
	}
	return err
}

// StaffMessages lists the notes staff sent to this account holder.
func (s *Service) StaffMessages(ctx context.Context, userID uuid.UUID) ([]sqlcgen.ListStaffMessagesRow, error) {
	return s.repo.ListStaffMessages(ctx, userID)
}

// MarkStaffMessagesRead records that the holder read this message and every
// earlier one. Anything that was not sent to them is ErrNotFound.
func (s *Service) MarkStaffMessagesRead(ctx context.Context, userID, messageID uuid.UUID) error {
	n, err := s.repo.MarkStaffMessagesRead(ctx, sqlcgen.MarkStaffMessagesReadParams{ID: messageID, UserID: userID})
	if err == nil && n == 0 {
		return ErrNotFound
	}
	return err
}

// Appeal files the holder's one appeal against a sanction in force. Another
// account's sanction, or a staff note, is ErrNotFound like an unknown one.
func (s *Service) Appeal(ctx context.Context, userID, sanctionID uuid.UUID, message string) (sqlcgen.AccountAppeal, error) {
	message = strings.TrimSpace(message)
	if message == "" || utf8.RuneCountInString(message) > MaxAppealMessageLen {
		return sqlcgen.AccountAppeal{}, ErrInvalidSanction
	}
	row, err := s.repo.GetHolderSanctionForAppeal(ctx, sqlcgen.GetHolderSanctionForAppealParams{ID: sanctionID, UserID: userID})
	if errors.Is(err, pgx.ErrNoRows) {
		return sqlcgen.AccountAppeal{}, ErrNotFound
	}
	if err != nil {
		return sqlcgen.AccountAppeal{}, err
	}
	if !row.InForce {
		return sqlcgen.AccountAppeal{}, ErrSanctionEnded
	}
	ap, err := s.repo.CreateAccountAppeal(ctx, sqlcgen.CreateAccountAppealParams{SanctionID: sanctionID, Message: message})
	if errors.Is(err, pgx.ErrNoRows) {
		return sqlcgen.AccountAppeal{}, ErrAlreadyAppealed
	}
	return ap, err
}

// Appeals is the staff queue; waitingOnly keeps what still needs an answer. A
// moderator sees only ordinary accounts, as in Sanctions.
func (s *Service) Appeals(ctx context.Context, actorRole string, waitingOnly bool, limit, offset int32) ([]sqlcgen.ListAccountAppealsRow, int64, error) {
	ordinary := actorRole != RoleAdmin
	total, err := s.repo.CountAccountAppeals(ctx, sqlcgen.CountAccountAppealsParams{WaitingOnly: waitingOnly, OrdinaryOnly: ordinary})
	if err != nil {
		return nil, 0, err
	}
	rows, err := s.repo.ListAccountAppeals(ctx, sqlcgen.ListAccountAppealsParams{
		WaitingOnly: waitingOnly, OrdinaryOnly: ordinary, ResultLimit: limit, ResultOffset: offset})
	return rows, total, err
}

// AppealDecision is an answered appeal and the account around it.
type AppealDecision struct {
	SanctionResult
	Kind string
}

// DecideAppeal answers an appeal. Accepting it also withdraws the sanction, in
// the same transaction, so nobody is told they won and stays locked out.
func (s *Service) DecideAppeal(ctx context.Context, callerID, appealID uuid.UUID, actorRole string, accept bool, reply string) (AppealDecision, error) {
	reply = strings.TrimSpace(reply)
	if utf8.RuneCountInString(reply) > MaxAppealReplyLen {
		return AppealDecision{}, ErrInvalidSanction
	}
	var res AppealDecision
	var subject uuid.UUID
	err := s.inTx(ctx, pgx.TxOptions{}, func(repo Repository) error {
		ap, err := getAppeal(ctx, repo, appealID)
		if err != nil {
			return err
		}
		target, err := lockTarget(ctx, repo, ap.UserID)
		if err != nil {
			return err
		}
		subject = ap.UserID
		res.User, res.Kind = target, ap.Kind
		if err := guardSanction(callerID, target, SanctionNote, actorRole); err != nil {
			return err
		}
		if callerID == target.ID {
			return ErrSelfChange
		}
		// Again under the lock: the sanction may have ended while we waited.
		if ap, err = getAppeal(ctx, repo, appealID); err != nil {
			return err
		}
		if AppealStatus(ap.Status, ap.InForce) != AppealOpen {
			return ErrAppealSettled
		}
		status := AppealDeclined
		if accept {
			status = AppealAccepted
		}
		n, err := repo.DecideAccountAppeal(ctx, sqlcgen.DecideAccountAppealParams{
			ID: appealID, Status: status, Reply: reply, DecidedBy: pgconv.UUID(callerID)})
		if err != nil {
			return err
		}
		if n == 0 {
			return ErrAppealSettled
		}
		if !accept {
			return nil
		}
		return withdrawSanction(ctx, repo, callerID, ap, &res.SanctionResult)
	})
	if err != nil {
		// Whose appeal it was, so a refusal can be audited against the account.
		return AppealDecision{SanctionResult: SanctionResult{User: sqlcgen.User{ID: subject}}}, err
	}
	return res, nil
}

func getAppeal(ctx context.Context, repo Repository, id uuid.UUID) (sqlcgen.GetAccountAppealRow, error) {
	ap, err := repo.GetAccountAppeal(ctx, id)
	if errors.Is(err, pgx.ErrNoRows) {
		return ap, ErrNotFound
	}
	return ap, err
}

// withdrawSanction undoes one sanction in force, under the account's row lock.
func withdrawSanction(ctx context.Context, repo Repository, callerID uuid.UUID, ap sqlcgen.GetAccountAppealRow, res *SanctionResult) error {
	if err := repo.LiftSanction(ctx, sqlcgen.LiftSanctionParams{ID: ap.SanctionID, LiftedBy: pgconv.UUID(callerID)}); err != nil {
		return err
	}
	switch ap.Kind {
	case SanctionSuspension:
		banned, err := isBanned(ctx, repo, ap.UserID)
		if err != nil || banned || !ap.HideContent {
			return err
		}
		return setActive(ctx, repo, res, true)
	case SanctionBan:
		// Without a ban row the ban was already lifted, by a version that kept no
		// history; an account closed since then is not ours to reopen.
		banned, err := isBanned(ctx, repo, ap.UserID)
		if err != nil {
			return err
		}
		if err := closeSanctions(ctx, repo, callerID, ap.UserID, SanctionBan); err != nil {
			return err
		}
		if !banned {
			return nil
		}
		if err := repo.DeleteUserBan(ctx, ap.UserID); err != nil {
			return err
		}
		return setActive(ctx, repo, res, true)
	}
	return nil
}
