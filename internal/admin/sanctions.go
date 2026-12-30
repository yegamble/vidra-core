package admin

import (
	"context"
	"errors"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/vidra/vidra-core/internal/pgconv"
	"github.com/vidra/vidra-core/internal/store/sqlcgen"
)

// Sanction kinds, as stored in account_sanctions.kind (0218).
const (
	SanctionNote       = "note"
	SanctionWarning    = "warning"
	SanctionSuspension = "suspension"
	SanctionBan        = "ban"
)

// Bounds on a sanction. The text caps are also CHECKs in 0218.
const (
	MaxSanctionNoteLen = 2000
	MinSuspension      = time.Hour
	MaxSuspension      = 365 * 24 * time.Hour
)

var (
	// ErrAdminProtected: an administrator is demoted before being sanctioned, so
	// a suspended account can never be counted as the admin who still remains.
	ErrAdminProtected = errors.New("admin: demote an administrator before sanctioning the account")
	// ErrSuspendedPromotion: end the suspension before making someone an admin.
	ErrSuspendedPromotion = errors.New("admin: a suspended account cannot be made an administrator")
	// ErrAlreadyBanned: the account already has a ban in force.
	ErrAlreadyBanned = errors.New("admin: the account is already banned")
	// ErrNotSuspended: there is no suspension to lift.
	ErrNotSuspended = errors.New("admin: the account is not suspended")
	// ErrInvalidSanction: the caller skipped the HTTP layer's validation.
	ErrInvalidSanction = errors.New("admin: invalid sanction")
)

// SanctionInput describes one enforcement action or private note.
type SanctionInput struct {
	Kind        string
	Reason      string // shown to the account holder
	Note        string // staff only
	Duration    time.Duration
	HideContent bool
	// Send also delivers a note to its subject; refused for the other kinds,
	// which already tell them.
	Send      bool
	ActorRole string
}

// SanctionResult is a recorded action and the account around it.
// VisibilityChanged reports that the account's public content appeared or
// disappeared, which is what the media mirror has to re-evaluate.
type SanctionResult struct {
	Sanction          sqlcgen.AccountSanction
	User              sqlcgen.User
	VisibilityChanged bool
}

// guardSanction applies who-may-act-on-whom. Notes are exempt from the
// owner/admin rules because they change nothing about the account.
func guardSanction(callerID uuid.UUID, target sqlcgen.User, kind, actorRole string) error {
	if actorRole == RoleModerator && (target.Role != RoleUser || target.IsOwner || callerID == target.ID) {
		return ErrModeratorForbidden
	}
	if target.DeletedAt.Valid {
		return ErrDeletedAccount
	}
	if kind == SanctionNote {
		return nil
	}
	if callerID == target.ID {
		return ErrSelfChange
	}
	if target.IsOwner {
		return ErrOwnerProtected
	}
	if target.Role == RoleAdmin {
		return ErrAdminProtected
	}
	return nil
}

// Sanction records a note, warning, suspension or ban, and puts it in force.
func (s *Service) Sanction(ctx context.Context, callerID, targetID uuid.UUID, in SanctionInput) (SanctionResult, error) {
	in.Reason, in.Note = strings.TrimSpace(in.Reason), strings.TrimSpace(in.Note)
	if utf8.RuneCountInString(in.Reason) > MaxBanReasonLen || utf8.RuneCountInString(in.Note) > MaxSanctionNoteLen ||
		(in.Send && in.Kind != SanctionNote) {
		return SanctionResult{}, ErrInvalidSanction
	}
	var res SanctionResult
	err := s.inTx(ctx, pgx.TxOptions{}, func(repo Repository) error {
		target, err := lockTarget(ctx, repo, targetID)
		if err != nil {
			return err
		}
		if err := guardSanction(callerID, target, in.Kind, in.ActorRole); err != nil {
			return err
		}
		res.User = target
		params := sqlcgen.CreateAccountSanctionParams{
			UserID: targetID, Kind: in.Kind, Reason: in.Reason, InternalNote: in.Note, CreatedBy: pgconv.UUID(callerID), Send: in.Send,
		}
		switch in.Kind {
		case SanctionNote, SanctionWarning:
		case SanctionSuspension:
			if in.Duration < MinSuspension || in.Duration > MaxSuspension {
				return ErrInvalidSanction
			}
			open, err := openSuspension(ctx, repo, targetID)
			if err != nil {
				return err
			}
			banned, err := isBanned(ctx, repo, targetID)
			if err != nil {
				return err
			}
			if banned {
				return ErrAlreadyBanned
			}
			if err := closeSanctions(ctx, repo, callerID, targetID, SanctionSuspension); err != nil {
				return err
			}
			params.EndsAt = pgconv.Time(time.Now().Add(in.Duration))
			// An account someone else closed (its owner, usually) is suspended as it
			// is: the flag is not ours to set now or to restore later.
			if target.IsActive || (open != nil && open.HideContent) {
				params.HideContent = in.HideContent
				if err := setActive(ctx, repo, &res, !in.HideContent); err != nil {
					return err
				}
			}
		case SanctionBan:
			banned, err := isBanned(ctx, repo, targetID)
			if err != nil {
				return err
			}
			if banned {
				return ErrAlreadyBanned
			}
			if in.ActorRole == RoleModerator {
				if err := guardClosedAccount(ctx, repo, target); err != nil {
					return err
				}
			}
			if err := closeSanctions(ctx, repo, callerID, targetID, SanctionSuspension); err != nil {
				return err
			}
			// A row left open by a ban that was lifted without history (see
			// withdrawSanction) must not keep an appeal alive against this one.
			if err := closeSanctions(ctx, repo, callerID, targetID, SanctionBan); err != nil {
				return err
			}
			if err := setActive(ctx, repo, &res, false); err != nil {
				return err
			}
			// A ban outranks the owner's own closure: they may no longer reopen it.
			if err := repo.ClearSelfDeactivation(ctx, targetID); err != nil {
				return err
			}
			if err := repo.UpsertUserBan(ctx, sqlcgen.UpsertUserBanParams{
				UserID: targetID, Reason: in.Reason, BannedBy: pgconv.UUID(callerID)}); err != nil {
				return err
			}
		default:
			return ErrInvalidSanction
		}
		if res.Sanction, err = repo.CreateAccountSanction(ctx, params); err != nil {
			return err
		}
		if in.Kind == SanctionSuspension || in.Kind == SanctionBan {
			// Here, not after the commit: a session left behind would be refused
			// during the suspension and work again after it.
			return repo.RevokeAllUserSessions(ctx, targetID)
		}
		return nil
	})
	if err != nil {
		return SanctionResult{}, err
	}
	return res, nil
}

// LiftSuspension ends a suspension early.
func (s *Service) LiftSuspension(ctx context.Context, callerID, targetID uuid.UUID, actorRole string) (SanctionResult, error) {
	var res SanctionResult
	err := s.inTx(ctx, pgx.TxOptions{}, func(repo Repository) error {
		target, err := lockTarget(ctx, repo, targetID)
		if err != nil {
			return err
		}
		// An admin may lift any suspension; only a moderator is limited by role.
		if err := guardSanction(callerID, target, SanctionNote, actorRole); err != nil {
			return err
		}
		res.User = target
		open, err := openSuspension(ctx, repo, targetID)
		if err != nil {
			return err
		}
		if open == nil {
			return ErrNotSuspended
		}
		res.Sanction = *open
		if err := closeSanctions(ctx, repo, callerID, targetID, SanctionSuspension); err != nil {
			return err
		}
		banned, err := isBanned(ctx, repo, targetID)
		if err != nil || banned || !open.HideContent {
			return err
		}
		return setActive(ctx, repo, &res, true)
	})
	if err != nil {
		return SanctionResult{}, err
	}
	return res, nil
}

// guardClosedAccount keeps a moderator from banning an account that is already
// closed for another reason, usually by its owner. A moderator may lift bans, so
// a ban and its lifting would together reopen what only an admin may reopen.
func guardClosedAccount(ctx context.Context, repo Repository, target sqlcgen.User) error {
	if target.IsActive {
		return nil
	}
	if banned, err := isBanned(ctx, repo, target.ID); err != nil || banned {
		return err
	}
	open, err := openSuspension(ctx, repo, target.ID)
	if err != nil {
		return err
	}
	if open == nil || !open.HideContent {
		return ErrModeratorForbidden
	}
	return nil
}

// Sanctions lists an account's enforcement history, newest first. It carries
// staff notes, so a moderator reads it only for accounts they may act on: never
// their own, and never another staff member's.
func (s *Service) Sanctions(ctx context.Context, callerID, targetID uuid.UUID, actorRole string) ([]sqlcgen.ListAccountSanctionsRow, error) {
	target, err := s.repo.GetUserByID(ctx, targetID)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	if err := guardSanction(callerID, target, SanctionNote, actorRole); err != nil && !errors.Is(err, ErrDeletedAccount) {
		return nil, err
	}
	return s.repo.ListAccountSanctions(ctx, targetID)
}

// ExpireSuspensions closes suspensions whose time is up and returns the accounts
// whose hidden content became public again. Access itself does not wait for
// this unless the content was hidden: see migration 0218.
func (s *Service) ExpireSuspensions(ctx context.Context) ([]uuid.UUID, error) {
	due, err := s.repo.ListExpiredSuspensionUsers(ctx)
	if err != nil {
		return nil, err
	}
	var reopened []uuid.UUID
	var errs []error
	for _, id := range due {
		var n int64
		err := s.inTx(ctx, pgx.TxOptions{}, func(repo Repository) error {
			if _, err := repo.LockUserForSanction(ctx, id); err != nil {
				return err
			}
			var err error
			n, err = repo.ExpireSuspension(ctx, id)
			return err
		})
		if err != nil {
			errs = append(errs, err)
			continue
		}
		if n > 0 {
			reopened = append(reopened, id)
		}
	}
	return reopened, errors.Join(errs...)
}

func lockTarget(ctx context.Context, repo Repository, id uuid.UUID) (sqlcgen.User, error) {
	if _, err := repo.LockUserForSanction(ctx, id); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return sqlcgen.User{}, ErrNotFound
		}
		return sqlcgen.User{}, err
	}
	return repo.GetUserByID(ctx, id)
}

func openSuspension(ctx context.Context, repo Repository, id uuid.UUID) (*sqlcgen.AccountSanction, error) {
	row, err := repo.GetOpenSuspension(ctx, id)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &row, nil
}

func isBanned(ctx context.Context, repo Repository, id uuid.UUID) (bool, error) {
	_, err := repo.GetUserBan(ctx, id)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	return err == nil, err
}

func closeSanctions(ctx context.Context, repo Repository, by, id uuid.UUID, kind string) error {
	return repo.CloseOpenSanctions(ctx, sqlcgen.CloseOpenSanctionsParams{
		LiftedBy: pgconv.UUID(by), UserID: id, Kind: kind})
}

func setActive(ctx context.Context, repo Repository, res *SanctionResult, active bool) error {
	if res.User.IsActive == active {
		return nil
	}
	u, err := repo.AdminUpdateUser(ctx, sqlcgen.AdminUpdateUserParams{ID: res.User.ID, IsActive: &active})
	if err != nil {
		return err
	}
	res.User, res.VisibilityChanged = u, true
	return nil
}

// SuspendedUntil returns when the suspension in force ends, or nil.
func (s *Service) SuspendedUntil(ctx context.Context, id uuid.UUID) (*time.Time, error) {
	open, err := openSuspension(ctx, s.repo, id)
	if err != nil || open == nil || !open.EndsAt.Time.After(time.Now()) {
		return nil, err
	}
	return &open.EndsAt.Time, nil
}
