package auth

import (
	"context"

	"github.com/google/uuid"
)

// DeactivateAccount disables the authenticated account after confirming its
// password. A disabled account cannot log in (Login → ErrAccountDisabled) and
// its access tokens stop resolving (UserByID treats inactive as not-found); all
// of its sessions are revoked, so it is signed out everywhere. Deactivation is
// reversible by the owner (ReactivateAccount, which needs the password and is
// refused for MFA-enrolled accounts) and by an administrator.
//
// The flag and the self-deactivation marker (0198) are written in ONE
// statement: the marker is the only evidence ReactivateAccount accepts that
// the owner, not staff, closed the account.
//
// Hard deletion (anonymising the account and purging its content) is the
// separate, irreversible internal/account.Service.Delete flow
// (product-decisions.md §1).
func (s *Service) DeactivateAccount(ctx context.Context, userID uuid.UUID, password string) error {
	if err := s.ConfirmPassword(ctx, userID, password); err != nil {
		return err
	}
	user, err := s.UserByID(ctx, userID)
	if err != nil {
		return err
	}
	// Zero rows means the account stopped being active after the lookup above
	// (a staff action got there first). It is off either way, and with no
	// marker it stays admin-only, which is the answer that action wanted.
	if _, err := s.repo.SelfDeactivateUser(ctx, user.ID); err != nil {
		return err
	}
	// Best-effort: the account is already disabled; failing to revoke sessions
	// must not fail the deactivation (a disabled account's tokens stop resolving
	// anyway).
	_ = s.repo.RevokeAllUserSessions(ctx, user.ID)
	return nil
}

// ConfirmPassword re-verifies the authenticated account's current password
// before a sensitive action (deactivation, the §1 hard delete). A passwordless
// account (OAuth-only: empty hash — bcrypt can never verify it) always fails
// with ErrInvalidPassword; an unknown/inactive subject is ErrAccountNotFound.
func (s *Service) ConfirmPassword(ctx context.Context, userID uuid.UUID, password string) error {
	user, err := s.UserByID(ctx, userID)
	if err != nil {
		return err
	}
	if err := CheckPassword(user.PasswordHash, password); err != nil {
		return ErrInvalidPassword
	}
	return nil
}
