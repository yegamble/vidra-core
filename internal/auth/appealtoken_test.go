package auth

import (
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/vidra/vidra-core/internal/store/sqlcgen"
)

func TestAppealTokenRoundTripAndExpiry(t *testing.T) {
	svc, _, _ := newMFAService(t, nil)
	user, sanction := uuid.New(), uuid.New()
	token, err := svc.MailedAppealToken(user, sanction)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		after time.Duration
		ok    bool
	}{{0, true}, {364 * 24 * time.Hour, true}, {366 * 24 * time.Hour, false}} {
		svc.issuer.now = func() time.Time { return time.Now().Add(tc.after) }
		u, s, err := svc.ParseAppealToken(token)
		if tc.ok && (err != nil || u != user || s != sanction) {
			t.Errorf("after %v = %v %v %v", tc.after, u, s, err)
		}
		if !tc.ok && !errors.Is(err, ErrInvalidAppealToken) {
			t.Errorf("after %v = %v, want refused", tc.after, err)
		}
	}
	svc.issuer.now = time.Now
	if _, err := svc.issuer.Parse(token); err == nil {
		t.Error("an appeal token passes as an access token")
	}
	if _, err := svc.mfaTokens.Parse(token); err == nil {
		t.Error("an appeal token passes as an mfa token")
	}
	access, _ := svc.issuer.IssueForSession(user, "user", sanction.String())
	if _, _, err := svc.ParseAppealToken(access); err == nil {
		t.Error("an access token passes as an appeal token")
	}
}

// A password alone must not spend a two-factor account's only appeal.
func TestRefusedLoginWithholdsTheAppealTokenFromTwoFactorAccounts(t *testing.T) {
	svc, repo, mfa := newMFAService(t, nil)
	user, _ := register(t, svc, "ada", "ada@example.test")
	in := LoginInput{Email: "ada@example.test", Password: "supersecret"}
	refusal := func() string {
		t.Helper()
		_, err := svc.Login(t.Context(), in, "ua")
		var sus *SuspendedError
		var ban *BannedError
		switch {
		case errors.As(err, &sus):
			return sus.AppealToken
		case errors.As(err, &ban):
			return ban.AppealToken
		}
		t.Fatalf("login = %v, want a refusal", err)
		return ""
	}
	suspend := map[uuid.UUID]sqlcgen.AccountSanction{user.ID: {ID: uuid.New(), EndsAt: pgtype.Timestamptz{Time: time.Now().Add(time.Hour), Valid: true}}}
	repo.suspended = suspend
	token := refusal()
	if token == "" {
		t.Fatal("no token without two-factor")
	}
	svc.issuer.now = func() time.Time { return time.Now().Add(loginAppealTTL + time.Minute) }
	if _, _, err := svc.ParseAppealToken(token); err == nil || loginAppealTTL > time.Hour {
		t.Error("the token from a login outlives its hour")
	}
	svc.issuer.now = time.Now
	mfa.getErr = errors.New("database down")
	if refusal() != "" {
		t.Error("a token was handed out without knowing about two-factor")
	}
	mfa.getErr = nil
	repo.suspended = nil
	enr, err := svc.BeginTOTPEnrollment(t.Context(), user.ID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := svc.VerifyTOTPEnrollment(t.Context(), user.ID, totpCode(t, enr.Secret, time.Now())); err != nil {
		t.Fatal(err)
	}
	repo.suspended = suspend
	if refusal() != "" {
		t.Error("a suspended two-factor account got a token for a password")
	}
	repo.suspended = nil
	u := repo.byEmail["ada@example.test"]
	u.IsActive = false
	repo.byEmail["ada@example.test"] = u
	repo.bans = map[uuid.UUID]sqlcgen.GetBanInForceRow{user.ID: {Reason: "r", SanctionID: pgtype.UUID{Bytes: uuid.New(), Valid: true}}}
	if refusal() != "" {
		t.Error("a banned two-factor account got a token for a password")
	}
}
