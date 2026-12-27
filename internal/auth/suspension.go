package auth

import (
	"context"
	"errors"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// SuspendedError means staff suspended the account until a stated time (0218).
// It unwraps to ErrAccountDisabled, so every sign-in path that already refuses a
// disabled account refuses this one too; login alone tells the holder when it
// ends and why, and only after the password is proven.
type SuspendedError struct {
	Until  time.Time
	Reason string
	// AppealToken is set by login only; see appealtoken.go.
	AppealToken string

	sanctionID uuid.UUID
}

func (e *SuspendedError) Error() string { return "auth: account is suspended" }
func (e *SuspendedError) Unwrap() error { return ErrAccountDisabled }

// checkSuspended returns a *SuspendedError while a suspension is in force. A
// lookup failure is returned too: not knowing must not open a session.
func (s *Service) checkSuspended(ctx context.Context, userID uuid.UUID) error {
	row, err := s.repo.GetActiveSuspension(ctx, userID)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	return &SuspendedError{Until: row.EndsAt.Time, Reason: row.Reason, sanctionID: row.ID}
}
