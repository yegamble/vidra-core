package auth

import (
	"context"
	"errors"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// An appeal token lets someone who cannot sign in read and appeal ONE sanction.
// It is signed, not stored: the database already allows one appeal per sanction,
// so using it twice changes nothing. Its own audience keeps it from ever being an
// access or mfa token, and it opens no session.
const (
	appealAudienceSuffix = ":appeal"
	// Mailed: as long as the longest suspension, because the mail may be the only
	// way in. Handed out by login: long enough to write an appeal.
	mailedAppealTTL = 365 * 24 * time.Hour
	loginAppealTTL  = time.Hour
)

// ErrInvalidAppealToken: the token is malformed, expired, or for another purpose.
var ErrInvalidAppealToken = errors.New("auth: invalid appeal token")

// BannedError means staff banned the account. Like SuspendedError it unwraps to
// ErrAccountDisabled, and only login returns it, after the password is proven.
type BannedError struct {
	Reason string
	// AppealToken is empty when there is nothing to appeal through it.
	AppealToken string
}

func (e *BannedError) Error() string { return "auth: account is banned" }
func (e *BannedError) Unwrap() error { return ErrAccountDisabled }

func (t *TokenIssuer) forAppeal(ttl time.Duration) *TokenIssuer {
	return &TokenIssuer{secret: t.secret, issuer: t.issuer, audience: t.audience + appealAudienceSuffix, ttl: ttl, now: t.now}
}

// MailedAppealToken mints the token for the link in a suspension or ban notice.
func (s *Service) MailedAppealToken(userID, sanctionID uuid.UUID) (string, error) {
	// The session claim names the sanction: the one thing this token is bound to.
	return s.issuer.forAppeal(mailedAppealTTL).IssueForSession(userID, "", sanctionID.String())
}

// ParseAppealToken returns the account and the sanction a token was minted for.
func (s *Service) ParseAppealToken(token string) (userID, sanctionID uuid.UUID, err error) {
	claims, err := s.issuer.forAppeal(0).Parse(token)
	if err != nil {
		return uuid.Nil, uuid.Nil, ErrInvalidAppealToken
	}
	userID, uerr := uuid.Parse(claims.Subject)
	sanctionID, serr := uuid.Parse(claims.SessionID)
	if uerr != nil || serr != nil {
		return uuid.Nil, uuid.Nil, ErrInvalidAppealToken
	}
	return userID, sanctionID, nil
}

// loginAppealToken is the token a refused login carries, or "". An account with
// two-factor gets none: a password alone must not spend its only appeal, and the
// mailed link still works. Not knowing whether it has two-factor counts as yes.
func (s *Service) loginAppealToken(ctx context.Context, userID, sanctionID uuid.UUID) string {
	if s.mfaRepo != nil {
		row, err := s.mfaRepo.GetUserMFA(ctx, userID)
		if row.Enabled || (err != nil && !errors.Is(err, pgx.ErrNoRows)) {
			return ""
		}
	}
	token, err := s.issuer.forAppeal(loginAppealTTL).IssueForSession(userID, "", sanctionID.String())
	if err != nil {
		return ""
	}
	return token
}

// bannedRefusal is login's answer for an inactive account: a *BannedError when
// staff banned it, otherwise the generic refusal.
func (s *Service) bannedRefusal(ctx context.Context, userID uuid.UUID) error {
	ban, err := s.repo.GetBanInForce(ctx, userID)
	if err != nil {
		return ErrAccountDisabled
	}
	out := &BannedError{Reason: ban.Reason}
	if ban.SanctionID.Valid {
		out.AppealToken = s.loginAppealToken(ctx, userID, ban.SanctionID.Bytes)
	}
	return out
}
