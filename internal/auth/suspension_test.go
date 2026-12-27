package auth

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/vidra/vidra-core/internal/store/sqlcgen"
)

// Every sign-in path ends in issueTokensForSession, so this is the guard that
// covers provider sign-ins as well as passwords.
func TestSuspendedAccountGetsNoSession(t *testing.T) {
	repo := newFakeRepo()
	svc := NewService(repo, NewTokenIssuer("test-secret-test-secret-test-secret-0", "v", "v", time.Minute), time.Hour)
	id, until := uuid.New(), time.Now().Add(time.Hour)
	repo.suspended = map[uuid.UUID]sqlcgen.AccountSanction{id: {EndsAt: pgtype.Timestamptz{Time: until, Valid: true}, Reason: "r"}}

	_, _, err := svc.issueTokensForSession(context.Background(), sqlcgen.User{ID: id, IsActive: true}, "")
	var sus *SuspendedError
	if !errors.As(err, &sus) || !sus.Until.Equal(until) || !errors.Is(err, ErrAccountDisabled) {
		t.Fatalf("err = %v, want a SuspendedError that is also ErrAccountDisabled", err)
	}
	repo.suspended, repo.suspensionErr = nil, errors.New("database down")
	if _, _, err := svc.issueTokensForSession(context.Background(), sqlcgen.User{ID: id, IsActive: true}, ""); err == nil {
		t.Fatal("a failed suspension lookup opened a session")
	}
}
