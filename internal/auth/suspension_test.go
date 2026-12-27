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

// A refresh proves only possession of a token, so it must not be told about the
// suspension, and a failed lookup must not cost the caller their session.
func TestRefreshDuringSuspension(t *testing.T) {
	repo := newFakeRepo()
	svc := NewService(repo, NewTokenIssuer("test-secret-test-secret-test-secret-0", "v", "v", time.Minute), time.Hour)
	ctx := context.Background()
	user, tokens, err := svc.Register(ctx, RegisterInput{Username: "uma", Email: "uma@example.test", Password: "supersecret"}, "")
	if err != nil {
		t.Fatalf("register: %v", err)
	}
	repo.suspensionErr = errors.New("database down")
	if _, _, err := svc.Refresh(ctx, tokens.RefreshToken, ""); err == nil || errors.Is(err, ErrInvalidRefresh) {
		t.Fatalf("refresh with the lookup down = %v, want the outage reported as one", err)
	}
	repo.suspensionErr = nil
	_, tokens, err = svc.Refresh(ctx, tokens.RefreshToken, "")
	if err != nil {
		t.Fatalf("the outage cost the caller their session: %v", err)
	}
	repo.suspended = map[uuid.UUID]sqlcgen.AccountSanction{user.ID: {EndsAt: pgtype.Timestamptz{Time: time.Now().Add(time.Hour), Valid: true}, Reason: "secret"}}
	var sus *SuspendedError
	if _, _, err := svc.Refresh(ctx, tokens.RefreshToken, ""); !errors.Is(err, ErrInvalidRefresh) || errors.As(err, &sus) {
		t.Fatalf("refresh while suspended = %v, want a plain ErrInvalidRefresh", err)
	}
}
