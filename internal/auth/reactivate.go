package auth

import (
	"context"
	"fmt"

	"github.com/google/uuid"

	"github.com/vidra/vidra-core/internal/store/sqlcgen"
)

// ErrAccountDeactivatedSelf is Login's answer for an inactive account whose
// owner closed it and may reopen it with ReactivateAccount. It is only ever
// returned AFTER the password is proven, and it wraps ErrAccountDisabled so a
// caller that only knows the generic refusal still refuses.
var ErrAccountDeactivatedSelf = fmt.Errorf("%w: deactivated by its owner", ErrAccountDisabled)

// Why a proven-password reactivation was refused. These go to the audit trail
// ONLY; the HTTP answer is the generic "account is disabled" for all of them,
// so a caller holding the password learns nothing about bans or deletions it
// could not already see from login.
const (
	ReactivationRefusedDeleted  = "deleted"
	ReactivationRefusedBanned   = "banned"
	ReactivationRefusedNoMarker = "no_marker"
	ReactivationRefusedMFA      = "mfa_enrolled"
	// ReactivationRefusedUnavailable: no SelfReactivator is wired (fail closed).
	ReactivationRefusedUnavailable = "unavailable"
	// ReactivationRefusedStateChanged: every check passed but the conditional
	// write changed nothing and the account is still inactive — a concurrent
	// staff action won the row. (A concurrent reactivation that won is a
	// success, not this.)
	ReactivationRefusedStateChanged = "state_changed"
	// ReactivationRefusedUnreadable: the account's state could not be read.
	ReactivationRefusedUnreadable = "state_unreadable"
)

// ReactivationRefusedError is a proven-password reactivation the rules refused.
// It unwraps to ErrAccountDisabled. UserID and Reason are for the audit trail.
type ReactivationRefusedError struct {
	UserID uuid.UUID
	Reason string
}

func (e *ReactivationRefusedError) Error() string {
	return "auth: account is disabled (self-reactivation refused: " + e.Reason + ")"
}

func (e *ReactivationRefusedError) Unwrap() error { return ErrAccountDisabled }

// SelfReactivator performs the reactivation write: lock the account row,
// reactivate it only if it is still eligible (consuming the marker), and revoke
// its sessions — one transaction. *store.SelfReactivationRepo implements it.
type SelfReactivator interface {
	ReactivateSelfDeactivatedAccount(ctx context.Context, userID uuid.UUID) (bool, error)
}

// WithSelfReactivation wires the reactivation write. Without it every
// reactivation is refused and Login never hints at one.
func WithSelfReactivation(r SelfReactivator) Option {
	return func(s *Service) { s.reactivator = r }
}

// ReactivateResult is a successful ReactivateAccount. Reactivated is false when
// the account was already active (the idempotent answer).
type ReactivateResult struct {
	UserID      uuid.UUID
	Reactivated bool
}

// ReactivateAccount lets the owner of an account THEY deactivated switch it
// back on by proving its password. It issues no session: the owner signs in
// through Login afterwards, so the email-verification and MFA gates still
// apply and this cannot be a login bypass.
//
// The credential check is Login's own (authenticatePassword): the same lookup,
// dummy compare and per-account backoff, so an unknown account, a wrong
// password and a locked account answer exactly as login does. Only after the
// password is proven does the account's state matter:
//
//   - already active: success, changing nothing (it tells someone holding the
//     password nothing new);
//   - otherwise reactivated only when inactive, not deleted, carrying the
//     self-deactivation marker (0198), not banned, and with no confirmed
//     second factor — else a ReactivationRefusedError.
//
// MFA-enrolled accounts are refused for now: login protects them with a second
// factor, and a password alone must not reopen one. They stay admin-only until
// a reactivation that also takes the second factor exists.
func (s *Service) ReactivateAccount(ctx context.Context, in LoginInput, userAgent string) (ReactivateResult, error) {
	user, err := s.authenticatePassword(ctx, in, userAgent)
	if err != nil {
		return ReactivateResult{}, err
	}
	if user.IsActive {
		return ReactivateResult{UserID: user.ID}, nil
	}
	if reason := s.selfReactivationRefusal(ctx, user); reason != "" {
		return ReactivateResult{}, &ReactivationRefusedError{UserID: user.ID, Reason: reason}
	}
	ok, err := s.reactivator.ReactivateSelfDeactivatedAccount(ctx, user.ID)
	if err != nil {
		return ReactivateResult{}, err
	}
	if !ok {
		// Eligible a moment ago, not now: something else wrote the row. The
		// common case is a double submit whose other request won — the account
		// is active, so this caller gets the same idempotent success rather
		// than a 403 about an account that is open.
		if now, err := s.repo.GetUserByID(ctx, user.ID); err == nil && now.IsActive && !now.DeletedAt.Valid {
			return ReactivateResult{UserID: user.ID}, nil
		}
		// Otherwise report what changed if it can be read, or only that it did.
		reason := s.selfReactivationRefusal(ctx, user)
		if reason == "" {
			reason = ReactivationRefusedStateChanged
		}
		return ReactivateResult{}, &ReactivationRefusedError{UserID: user.ID, Reason: reason}
	}
	return ReactivateResult{UserID: user.ID, Reactivated: true}, nil
}

// selfReactivationRefusal returns "" when user's owner may reactivate it, and
// otherwise the audit reason it may not. Any failure to read the state refuses
// (fail closed). user must be inactive and its password already proven.
func (s *Service) selfReactivationRefusal(ctx context.Context, user sqlcgen.User) string {
	if s.reactivator == nil {
		return ReactivationRefusedUnavailable
	}
	st, err := s.repo.GetSelfReactivationState(ctx, user.ID)
	switch {
	case err != nil:
		return ReactivationRefusedUnreadable
	case st.Deleted || user.DeletedAt.Valid:
		return ReactivationRefusedDeleted
	case st.Banned:
		return ReactivationRefusedBanned
	case !st.HasMarker:
		return ReactivationRefusedNoMarker
	case st.MfaEnrolled:
		return ReactivationRefusedMFA
	}
	return ""
}

// authenticatePassword is the credential half of Login, shared with
// ReactivateAccount so there is one implementation of it.
//
// SECURITY INVARIANTS — the lookup resolves at most ONE account (email column
// first, so the owner of an address is the only account that string can reach)
// and its password is the only one compared. A match with a wrong password is a
// flat ErrInvalidCredentials; there is deliberately no retry against the other
// column, which would let one identifier reach two accounts. A total miss still
// runs the dummy compare, and every account-state answer stays with the caller,
// behind the compare, so none of them answers before a credential is proven.
func (s *Service) authenticatePassword(ctx context.Context, in LoginInput, userAgent string) (sqlcgen.User, error) {
	user, err := s.repo.GetUserByLoginIdentifier(ctx, in.loginIdentifier())
	if err != nil {
		// Run a dummy compare to keep timing roughly constant whether or not the
		// account exists, reducing user-enumeration via response time.
		dummyPasswordCompare(in.Password)
		return sqlcgen.User{}, ErrInvalidCredentials
	}
	// Backoff (loginlock.go): a locked (account, prefix) is refused BEFORE the
	// password is looked at, with the same error and the same bcrypt cost as an
	// unknown account, so a lock cannot be told apart from either.
	gate := s.gateLogin(ctx, user, in.ClientIP, userAgent)
	if gate.refuse {
		dummyPasswordCompare(in.Password)
		return sqlcgen.User{}, ErrInvalidCredentials
	}
	if err := CheckPassword(user.PasswordHash, in.Password); err != nil {
		s.loginFailed(ctx, user, gate)
		return sqlcgen.User{}, ErrInvalidCredentials
	}
	s.loginSucceeded(ctx, user, gate)
	return user, nil
}
