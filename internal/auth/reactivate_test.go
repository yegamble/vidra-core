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

func newReactivationService(repo *fakeRepo) *Service {
	return NewService(repo, newTestIssuer(), time.Hour, WithSelfReactivation(repo))
}

func selfDeactivated(t *testing.T, repo *fakeRepo, svc *Service) (sqlcgen.User, Tokens) {
	t.Helper()
	u, tok := register(t, svc, "ada", "ada@example.test")
	if err := svc.DeactivateAccount(context.Background(), u.ID, "supersecret"); err != nil {
		t.Fatalf("DeactivateAccount: %v", err)
	}
	return u, tok
}

func reactivateInput(password string) LoginInput {
	return LoginInput{Identifier: "ada@example.test", Password: password, ClientIP: "192.0.2.1"}
}

func TestDeactivateAccountWritesTheSelfDeactivationMarker(t *testing.T) {
	repo := newFakeRepo()
	svc := newReactivationService(repo)
	u, _ := selfDeactivated(t, repo, svc)
	if _, got, _ := repo.userByID(u.ID); got.IsActive {
		t.Fatal("the account must be inactive")
	}
	if !repo.selfDeactivated[u.ID] {
		t.Fatal("self-deactivation must write the marker with the flag")
	}
}

func TestReactivateAccountThenLogin(t *testing.T) {
	ctx := context.Background()
	repo := newFakeRepo()
	svc := newReactivationService(repo)
	u, tok := selfDeactivated(t, repo, svc)
	// A session minted before deactivation whose best-effort revoke "failed".
	for _, s := range repo.sessions {
		if s.UserID == u.ID {
			s.RevokedAt = pgtype.Timestamptz{}
		}
	}

	res, err := svc.ReactivateAccount(ctx, reactivateInput("supersecret"), "test-agent")
	if err != nil {
		t.Fatalf("ReactivateAccount: %v", err)
	}
	if !res.Reactivated || res.UserID != u.ID {
		t.Fatalf("result = %+v, want a reactivation of %s", res, u.ID)
	}
	if repo.selfDeactivated[u.ID] {
		t.Fatal("the marker must be consumed")
	}
	if _, _, err := svc.Refresh(ctx, tok.RefreshToken, "test-agent"); !errors.Is(err, ErrInvalidRefresh) {
		t.Fatalf("a pre-deactivation session must not survive reactivation: %v", err)
	}
	login, err := svc.Login(ctx, reactivateInput("supersecret"), "test-agent")
	if err != nil || login.Tokens.AccessToken == "" {
		t.Fatalf("normal login after reactivation = %+v, %v", login, err)
	}

	// A second run is a consistent no-op success.
	again, err := svc.ReactivateAccount(ctx, reactivateInput("supersecret"), "test-agent")
	if err != nil || again.Reactivated || again.UserID != u.ID {
		t.Fatalf("second reactivation = %+v, %v; want an already-active success", again, err)
	}
}

func TestReactivateAccountCredentialFailuresAreLoginsAnswer(t *testing.T) {
	ctx := context.Background()
	repo := newFakeRepo()
	svc := newReactivationService(repo)
	u, _ := selfDeactivated(t, repo, svc)
	for name, in := range map[string]LoginInput{
		"wrong password":  reactivateInput("not-the-password"),
		"unknown account": {Identifier: "nobody@example.test", Password: "supersecret"},
	} {
		if _, err := svc.ReactivateAccount(ctx, in, "test-agent"); !errors.Is(err, ErrInvalidCredentials) {
			t.Errorf("%s: err = %v, want ErrInvalidCredentials", name, err)
		}
	}
	if _, got, _ := repo.userByID(u.ID); got.IsActive {
		t.Fatal("a failed credential must not reactivate")
	}
}

func TestReactivateAccountRefusals(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		name   string
		setup  func(repo *fakeRepo, u sqlcgen.User)
		reason string
	}{
		{"no marker (imported or pre-0198)", func(repo *fakeRepo, u sqlcgen.User) {
			delete(repo.selfDeactivated, u.ID)
		}, ReactivationRefusedNoMarker},
		{"staff disable after self-deactivate", func(repo *fakeRepo, u sqlcgen.User) {
			_ = repo.DeactivateUser(ctx, u.ID)
		}, ReactivationRefusedNoMarker},
		{"marker plus ban row", func(repo *fakeRepo, u sqlcgen.User) {
			repo.banned = map[uuid.UUID]bool{u.ID: true}
		}, ReactivationRefusedBanned},
		{"confirmed second factor", func(repo *fakeRepo, u sqlcgen.User) {
			repo.mfaEnrolled = map[uuid.UUID]bool{u.ID: true}
		}, ReactivationRefusedMFA},
		{"tombstoned", func(repo *fakeRepo, u sqlcgen.User) {
			k, row, _ := repo.userByID(u.ID)
			row.DeletedAt = pgtype.Timestamptz{Time: time.Now(), Valid: true}
			repo.byEmail[k] = row
		}, ReactivationRefusedDeleted},
	} {
		t.Run(tc.name, func(t *testing.T) {
			repo := newFakeRepo()
			svc := newReactivationService(repo)
			u, _ := selfDeactivated(t, repo, svc)
			tc.setup(repo, u)
			_, err := svc.ReactivateAccount(ctx, reactivateInput("supersecret"), "test-agent")
			var refused *ReactivationRefusedError
			if !errors.As(err, &refused) || refused.Reason != tc.reason || refused.UserID != u.ID {
				t.Fatalf("err = %v, want a %q refusal", err, tc.reason)
			}
			if !errors.Is(err, ErrAccountDisabled) {
				t.Fatal("a refusal must read as ErrAccountDisabled to every caller")
			}
			if _, got, _ := repo.userByID(u.ID); got.IsActive {
				t.Fatal("a refused reactivation must leave the account inactive")
			}
			// Login gives no hint for an account its owner cannot reopen.
			if _, err := svc.Login(ctx, reactivateInput("supersecret"), "test-agent"); err != ErrAccountDisabled {
				t.Fatalf("login = %v, want exactly ErrAccountDisabled", err)
			}
		})
	}
}

func TestReactivateAccountFailsClosedWhenUnwired(t *testing.T) {
	ctx := context.Background()
	repo := newFakeRepo()
	svc := newTestService(repo)
	selfDeactivated(t, repo, svc)
	_, err := svc.ReactivateAccount(ctx, reactivateInput("supersecret"), "test-agent")
	var refused *ReactivationRefusedError
	if !errors.As(err, &refused) || refused.Reason != ReactivationRefusedUnavailable {
		t.Fatalf("err = %v, want an unavailable refusal", err)
	}
	if _, err := svc.Login(ctx, reactivateInput("supersecret"), "test-agent"); err != ErrAccountDisabled {
		t.Fatalf("login = %v, want exactly ErrAccountDisabled when reactivation is not wired", err)
	}
}

func TestLoginHintsSelfDeactivationOnlyAfterThePassword(t *testing.T) {
	ctx := context.Background()
	repo := newFakeRepo()
	svc := newReactivationService(repo)
	selfDeactivated(t, repo, svc)

	if _, err := svc.Login(ctx, reactivateInput("not-the-password"), "test-agent"); err != ErrInvalidCredentials {
		t.Fatalf("wrong password = %v, want exactly ErrInvalidCredentials", err)
	}
	_, err := svc.Login(ctx, reactivateInput("supersecret"), "test-agent")
	if !errors.Is(err, ErrAccountDeactivatedSelf) {
		t.Fatalf("right password = %v, want ErrAccountDeactivatedSelf", err)
	}
	if !errors.Is(err, ErrAccountDisabled) {
		t.Fatal("the hint must still read as ErrAccountDisabled to callers that only know that")
	}
}

// TestReactivateAccountDoubleSubmitIsASuccess: two concurrent reactivations of
// the same account both pass the checks; one wins the conditional write. The
// loser must not tell its caller "account is disabled" about an account that
// is now active — it gets the idempotent success.
func TestReactivateAccountDoubleSubmitIsASuccess(t *testing.T) {
	ctx := context.Background()
	repo := newFakeRepo()
	svc := newReactivationService(repo)
	u, _ := selfDeactivated(t, repo, svc)
	repo.lostReactivationRace = true
	res, err := svc.ReactivateAccount(ctx, reactivateInput("supersecret"), "test-agent")
	if err != nil {
		t.Fatalf("losing a double submit = %v, want success", err)
	}
	if res.Reactivated || res.UserID != u.ID {
		t.Fatalf("result = %+v, want the already-active answer for %s", res, u.ID)
	}
}

// TestReactivateAttemptsShareLoginsBackoff: reactivation runs Login's own
// credential check, so failed reactivations advance the SAME per-account
// backoff — they are not a second, unthrottled password-guessing door — and a
// lock earned on either route holds on both.
func TestReactivateAttemptsShareLoginsBackoff(t *testing.T) {
	e := newLockEnv(t)
	reactivate := func(ip, pw string) error {
		_, err := e.svc.ReactivateAccount(context.Background(), LoginInput{Identifier: "alice", Password: pw, ClientIP: ip}, "ua")
		return err
	}
	for i := 0; i < prefixThreshold; i++ {
		if err := reactivate("203.0.113.7", "wrong"); !errors.Is(err, ErrInvalidCredentials) {
			t.Fatalf("reactivate attempt %d: %v", i, err)
		}
	}
	// Login from that prefix is now locked, even with the right password.
	if err := e.login("203.0.113.7", "supersecret"); !errors.Is(err, ErrInvalidCredentials) {
		t.Fatalf("login after %d failed reactivations = %v, want the lock's ErrInvalidCredentials", prefixThreshold, err)
	}
	// And the lock holds on the reactivation route too.
	if err := reactivate("203.0.113.7", "supersecret"); !errors.Is(err, ErrInvalidCredentials) {
		t.Fatalf("reactivate while locked = %v, want ErrInvalidCredentials", err)
	}
}
