package auth

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/vidra/vidra-core/internal/pgconv"
	"github.com/vidra/vidra-core/internal/pseudonym"
	"github.com/vidra/vidra-core/internal/secretbox"
	"github.com/vidra/vidra-core/internal/store/sqlcgen"
)

// nameConflict classifies a lost uniqueness race on an account write. The two
// answers are different refusals: another ACCOUNT holds the name (or address),
// or a CHANNEL holds it. Callers map them to different response codes; every
// account-creating path here goes through this so they cannot disagree.
func nameConflict(err error) error {
	if pgconv.IsHandleReserved(err) {
		return ErrHandleReserved
	}
	return ErrConflict
}

// Sentinel errors the HTTP layer maps to status codes. They never carry
// sensitive detail.
var (
	// ErrConflict means the username or email is already taken.
	ErrConflict = errors.New("auth: username or email already taken")
	// ErrHandleReserved means the username is held by a CHANNEL. Accounts and
	// channels share one handle namespace (migration 0142) because ActivityPub
	// gives them one — `@name@domain` names an actor without saying which kind —
	// and while both could hold the same name, every channel-scoped federation
	// feature keyed on that handle addressed the wrong actor.
	ErrHandleReserved = errors.New("auth: username reserved by a channel")
	// ErrInvalidCredentials is returned for both unknown account and wrong
	// password, so callers cannot probe which emails exist.
	ErrInvalidCredentials = errors.New("auth: invalid credentials")
	// ErrAccountDisabled means the account exists but is deactivated.
	ErrAccountDisabled = errors.New("auth: account is disabled")
	// ErrInvalidRefresh means the refresh token is unknown, revoked, or expired.
	ErrInvalidRefresh = errors.New("auth: invalid or expired refresh token")
	// ErrInvalidPassword means a password confirmation (e.g. for a sensitive
	// self-service action) did not match the account's password.
	ErrInvalidPassword = errors.New("auth: incorrect password")
	// ErrEmailVerificationRequired means the account was created while the
	// registration email-verification gate was active and its email is still
	// unverified — the session is withheld until the verification link is
	// followed (config-parity W7).
	ErrEmailVerificationRequired = errors.New("auth: email verification required")
	// ErrOwnerClaimRequired means the instance is awaiting its owner: the users
	// table is empty and an unclaimed owner-claim token exists, so every normal
	// signup path refuses until POST /setup/claim-owner creates the admin.
	ErrOwnerClaimRequired = errors.New("auth: owner claim required")
	// ErrRegistrationClosed means the instance is not accepting new accounts
	// (registration_enabled off). The password path has answered this since W7
	// from the HTTP layer; the provider paths reach it through the service
	// because only they know whether an assertion is a LOGIN for an existing
	// identity — which stays allowed — or a signup.
	ErrRegistrationClosed = errors.New("auth: registration is closed")
	// ErrRegistrationPending means the signup was filed for review instead of
	// creating an account (registration_require_approval). It is returned for
	// the attempt that files the request AND for every later attempt while the
	// request is unresolved, so the applicant is told the same thing each time.
	ErrRegistrationPending = errors.New("auth: registration awaiting approval")
	// ErrSessionRevoked means the access token's session no longer authorizes
	// anything: it was revoked or has expired, the account was deactivated or
	// hard-deleted, or the token names no session at all. Deliberately one error
	// for all of those — the HTTP layer answers the same 401 regardless.
	ErrSessionRevoked = errors.New("auth: session revoked")
	// ErrSessionLookupUnavailable means the session store could not be ASKED —
	// the database is unreachable, the pool is exhausted, the query timed out.
	// It is deliberately NOT ErrSessionRevoked: nothing was learned about this
	// session, so answering "invalid or expired token" would be a lie with two
	// costs. It tells every signed-in client its session is dead, turning a
	// database blip into a fleet-wide sign-out; and it makes the admin status
	// page — whose whole job is to report that the database is down — the first
	// thing that stops answering. The HTTP layer maps this to 503, so the
	// request is still refused; only the REASON changes.
	//
	// The underlying driver error is deliberately not wrapped: it can carry a
	// DSN, and this error's text reaches an unauthenticated caller.
	ErrSessionLookupUnavailable = errors.New("auth: the session store is unavailable")
	// ErrPasswordNotSet means the account has no password to change (the
	// OAuth/ATProto-only shape: an empty stored hash bcrypt can never verify).
	// The caller is pointed at the password-reset flow, which CAN set one.
	ErrPasswordNotSet = errors.New("auth: account has no password set")
	// ErrOwnerClaimInvalid means the presented owner-claim token is wrong,
	// already redeemed, or no claim is pending. Deliberately one error for all
	// three so the endpoint is non-probing.
	ErrOwnerClaimInvalid = errors.New("auth: invalid or already-used owner-claim token")
)

// Repository is the data access the auth service needs. *sqlcgen.Queries
// satisfies it directly, so the production wiring is a one-liner and tests can
// substitute an in-memory fake.
type Repository interface {
	CreateUser(ctx context.Context, arg sqlcgen.CreateUserParams) (sqlcgen.User, error)
	GetUserByEmail(ctx context.Context, lowerEmail string) (sqlcgen.User, error)
	// GetUserByLoginIdentifier resolves a sign-in identifier that may be an
	// email OR a username, in one round trip, email taking precedence. It is
	// the ONLY lookup Login may use: unlike GetUserByUsername it does not
	// filter on is_active, so the disabled check stays after the password
	// compare and cannot become an enumeration oracle.
	GetUserByLoginIdentifier(ctx context.Context, lowerIdentifier string) (sqlcgen.User, error)
	GetUserByID(ctx context.Context, id uuid.UUID) (sqlcgen.User, error)
	GetPublicUserProfileByUsername(ctx context.Context, lowerUsername string) (sqlcgen.GetPublicUserProfileByUsernameRow, error)
	// Public account search (GET /api/v1/search/accounts) — the list form of
	// GetPublicUserProfileByUsername's visibility rule.
	SearchPublicAccounts(ctx context.Context, arg sqlcgen.SearchPublicAccountsParams) ([]sqlcgen.SearchPublicAccountsRow, error)
	CountSearchPublicAccounts(ctx context.Context, arg sqlcgen.CountSearchPublicAccountsParams) (int64, error)
	CountUsers(ctx context.Context) (int64, error)
	UpdateUserProfile(ctx context.Context, arg sqlcgen.UpdateUserProfileParams) (sqlcgen.User, error)
	DeactivateUser(ctx context.Context, id uuid.UUID) error
	// SelfDeactivateUser is the OWNER closing their account: the flag and the
	// self-deactivation marker (0198) in one statement, only for an account
	// that is active right now. Returns the rows changed.
	SelfDeactivateUser(ctx context.Context, id uuid.UUID) (int64, error)
	// GetSelfReactivationState explains whether an inactive account's owner may
	// reopen it (reactivate.go). Read only after the password is proven.
	GetSelfReactivationState(ctx context.Context, id uuid.UUID) (sqlcgen.GetSelfReactivationStateRow, error)

	CreateSession(ctx context.Context, arg sqlcgen.CreateSessionParams) (sqlcgen.CreateSessionRow, error)
	GetSessionByRefreshHash(ctx context.Context, refreshHash string) (sqlcgen.GetSessionByRefreshHashRow, error)
	// GetActiveSessionForAccessToken is the per-request revocation check behind
	// every authenticated route: it resolves the session an access token is
	// bound to and returns no row when the session is revoked or expired, or the
	// account is disabled or tombstoned.
	GetActiveSessionForAccessToken(ctx context.Context, id uuid.UUID) (sqlcgen.GetActiveSessionForAccessTokenRow, error)
	// GetActiveSuspension returns the suspension in force, or pgx.ErrNoRows.
	GetActiveSuspension(ctx context.Context, userID uuid.UUID) (sqlcgen.AccountSanction, error)
	// GetBanInForce returns the ban in force, or pgx.ErrNoRows.
	GetBanInForce(ctx context.Context, userID uuid.UUID) (sqlcgen.GetBanInForceRow, error)
	RevokeSession(ctx context.Context, id uuid.UUID) error
	// RotateSession revokes a session because its refresh token was exchanged.
	// The reason matters: only a REPLAYED rotated token is the compromise
	// signal that escalates to revoking everything.
	RotateSession(ctx context.Context, id uuid.UUID) error
	RevokeAllUserSessions(ctx context.Context, userID uuid.UUID) error
	// RevokeOtherUserSessions revokes every session for the user except one —
	// "sign out my other devices", used by the password change.
	RevokeOtherUserSessions(ctx context.Context, arg sqlcgen.RevokeOtherUserSessionsParams) error

	CreatePasswordResetToken(ctx context.Context, arg sqlcgen.CreatePasswordResetTokenParams) (sqlcgen.PasswordResetToken, error)
	GetPasswordResetToken(ctx context.Context, tokenHash string) (sqlcgen.PasswordResetToken, error)
	MarkPasswordResetTokenUsed(ctx context.Context, id uuid.UUID) error
	DeleteUnusedPasswordResetTokens(ctx context.Context, userID uuid.UUID) error
	UpdateUserPassword(ctx context.Context, arg sqlcgen.UpdateUserPasswordParams) error

	CreateEmailVerificationToken(ctx context.Context, arg sqlcgen.CreateEmailVerificationTokenParams) (sqlcgen.EmailVerificationToken, error)
	GetEmailVerificationToken(ctx context.Context, tokenHash string) (sqlcgen.EmailVerificationToken, error)
	MarkEmailVerificationTokenUsed(ctx context.Context, id uuid.UUID) error
	DeleteUnusedEmailVerificationTokens(ctx context.Context, userID uuid.UUID) error
	// LatestUnusedEmailVerificationTokenAt is when the account's newest unused
	// verification token was issued — the anonymous resend's cooldown clock.
	// pgx.ErrNoRows when nothing is outstanding.
	LatestUnusedEmailVerificationTokenAt(ctx context.Context, userID uuid.UUID) (time.Time, error)
	SetUserEmailVerified(ctx context.Context, id uuid.UUID) error

	// Two-step email change (AUTH-05, migration 0129). The pending request
	// lives in its own table so the live users.email is untouched until the
	// token delivered to the NEW address is consumed.
	CreateEmailChangeRequest(ctx context.Context, arg sqlcgen.CreateEmailChangeRequestParams) (sqlcgen.EmailChangeRequest, error)
	GetPendingEmailChangeRequest(ctx context.Context, userID uuid.UUID) (sqlcgen.EmailChangeRequest, error)
	// DeleteUnusedEmailChangeRequests supersedes (a new request kills the old
	// token) and cancels. The row count distinguishes "there was something
	// pending" from "there was nothing".
	DeleteUnusedEmailChangeRequests(ctx context.Context, userID uuid.UUID) (int64, error)
	// ConfirmEmailChange consumes the token and moves the address in ONE
	// statement, so the switch is atomic and a double confirmation cannot both
	// win. No row means the token was unknown, used, expired, or another
	// account's.
	ConfirmEmailChange(ctx context.Context, arg sqlcgen.ConfirmEmailChangeParams) (sqlcgen.ConfirmEmailChangeRow, error)

	// Step-up assertions (0144): the server-side record that a provider
	// re-authentication happened, for accounts whose only credential is an
	// external provider. See stepup.go for why these are rows and not a
	// stateless token.
	CreateStepUpToken(ctx context.Context, arg sqlcgen.CreateStepUpTokenParams) (sqlcgen.StepUpToken, error)
	// ConsumeStepUpToken spends one assertion in ONE statement, so a token
	// cannot be spent twice by two concurrent requests. No rows = every
	// invalid case, indistinguishably.
	ConsumeStepUpToken(ctx context.Context, arg sqlcgen.ConsumeStepUpTokenParams) (sqlcgen.ConsumeStepUpTokenRow, error)
	DeleteUnusedStepUpTokensForSession(ctx context.Context, sessionID uuid.UUID) (int64, error)
	DeleteExpiredStepUpTokens(ctx context.Context) (int64, error)
	// MoveStepUpTokensToSession carries a live assertion across a refresh
	// rotation — see Refresh, where the reason lives.
	MoveStepUpTokensToSession(ctx context.Context, arg sqlcgen.MoveStepUpTokensToSessionParams) (int64, error)
	// ListOAuthIdentitiesByUser is how the auth service answers "which
	// providers could satisfy a step-up for this account" — the list the 403
	// names so a client can offer the right button.
	ListOAuthIdentitiesByUser(ctx context.Context, userID uuid.UUID) ([]sqlcgen.OauthIdentity, error)

	CreateRegistrationRequest(ctx context.Context, arg sqlcgen.CreateRegistrationRequestParams) (sqlcgen.CreateRegistrationRequestRow, error)
	CreateProviderRegistrationRequest(ctx context.Context, arg sqlcgen.CreateProviderRegistrationRequestParams) (sqlcgen.CreateProviderRegistrationRequestRow, error)
	GetPendingProviderRegistrationRequest(ctx context.Context, arg sqlcgen.GetPendingProviderRegistrationRequestParams) (sqlcgen.GetPendingProviderRegistrationRequestRow, error)
	ListRegistrationRequests(ctx context.Context, arg sqlcgen.ListRegistrationRequestsParams) ([]sqlcgen.ListRegistrationRequestsRow, error)
	CountRegistrationRequests(ctx context.Context, status *string) (int64, error)
	ApproveRegistrationRequest(ctx context.Context, arg sqlcgen.ApproveRegistrationRequestParams) (sqlcgen.ApproveRegistrationRequestRow, error)
	// RejectRegistrationRequest returns the applicant it just rejected (no rows =
	// unknown or already resolved), so the rejection notice can reach them without
	// a second query racing this one.
	RejectRegistrationRequest(ctx context.Context, arg sqlcgen.RejectRegistrationRequestParams) (sqlcgen.RejectRegistrationRequestRow, error)

	// Owner-claim bootstrap (0104) — see ownerclaim.go.
	UpsertOwnerClaimToken(ctx context.Context, tokenHash string) (sqlcgen.OwnerClaimToken, error)
	GetUnclaimedOwnerClaimToken(ctx context.Context) (sqlcgen.OwnerClaimToken, error)
	ClaimOwnerAndCreateAdmin(ctx context.Context, arg sqlcgen.ClaimOwnerAndCreateAdminParams) (sqlcgen.ClaimOwnerAndCreateAdminRow, error)
	// TransferInstanceOwner moves users.is_owner to another admin in one
	// statement (ownertransfer.go). The claim above and this are the only two
	// writers of the marker.
	TransferInstanceOwner(ctx context.Context, newOwnerID uuid.UUID) (sqlcgen.TransferInstanceOwnerRow, error)
	// GetInstanceOwner reads the marker's holder for the host-side recovery
	// subcommand (ownerrecovery.go); pgx.ErrNoRows when nobody holds it.
	GetInstanceOwner(ctx context.Context) (sqlcgen.User, error)
}

// sessionRevokedRotated is the sessions.revoked_reason written when a refresh
// token is exchanged (migration 0128). It is the ONLY reason whose reuse
// escalates to revoking every session.
const sessionRevokedRotated = "rotated"

// defaultResetTTL is how long a password-reset token stays valid.
const defaultResetTTL = time.Hour

// defaultVerifyTTL is how long an email-verification token stays valid. It is
// longer than a reset token because a new user may not check email immediately.
const defaultVerifyTTL = 24 * time.Hour

// Service holds the auth application logic.
type Service struct {
	repo       Repository
	issuer     *TokenIssuer
	refreshTTL time.Duration
	resetTTL   time.Duration
	verifyTTL  time.Duration
	mailer     Mailer
	// publicBaseURL is the instance origin used to build links in account mail;
	// "" when the operator has not configured one.
	publicBaseURL string
	now           func() time.Time // injectable clock for tests

	// newUserHistoryFn resolves the new_user_history_enabled instance setting
	// (config-parity W7): the watch-history preference seeded onto accounts at
	// creation. nil = seed true (the shipped behaviour).
	newUserHistoryFn func() bool
	// verificationGateFn reports whether the registration email-verification
	// gate is EFFECTIVE right now (registration_require_email_verification AND
	// an outbound mail path exists). nil = gate off. Consulted at registration
	// (hold the session, mark the account pending) and at login (refuse a
	// still-pending account). The check is against the CURRENT setting, so
	// turning the gate off releases held accounts; accounts created while it
	// was off are never retroactively locked (their pending flag is false —
	// the grandfather clause).
	verificationGateFn func() bool
	// registrationPolicyFn resolves the live registration policy (enabled,
	// requireApproval) for the paths that create accounts INSIDE the service —
	// the OIDC and ATProto signups. nil leaves both paths unpoliced, which is
	// what every caller that does not wire it (tests, the importer) expects.
	registrationPolicyFn func() (bool, bool)
	// signupTermsFn resolves what a new account must accept right now
	// (WithSignupTermsFunc); nil = nothing to accept or record.
	signupTermsFn func() SignupTerms

	// fixedOwnerClaimToken pins owner-claim mints to a deterministic value
	// (WithFixedOwnerClaimToken — dev/test-only). "" = random mint.
	fixedOwnerClaimToken string

	// TOTP MFA collaborators (WithMFA). mfaRepo nil = feature not wired: the
	// MFA endpoints answer ErrMFAUnavailable and login is unchanged.
	mfaRepo MFARepository
	// reactivator runs the self-reactivation write (reactivate.go). nil =
	// not wired: every reactivation is refused and login gives no hint.
	reactivator   SelfReactivator
	mfaCipher     *secretbox.Cipher // nil in dev → secrets stored raw
	mfaIssuerName string            // otpauth:// issuer label
	mfaTokens     *TokenIssuer      // single-purpose mfa_token minting/parsing

	// lockStore backs the per-account failed-login backoff (loginlock.go);
	// nil = no per-account throttling.
	lockStore LoginLockStore
	// delayOnlyPrefix: per-prefix backoff slows but never locks (see
	// WithDelayOnlyPrefixBackoff); sleep is the test seam for the delay.
	delayOnlyPrefix bool
	sleep           func(time.Duration)

	// deviceStore backs new-device recognition and notices (devices.go);
	// nil = off.
	deviceStore DeviceStore
	// fingerprintStore and fingerprintKey record account fingerprints
	// (fingerprints.go); both nil disables them.
	fingerprintStore FingerprintStore
	fingerprintKey   *pseudonym.Digester
	// async runs background sends; nil = a goroutine (tests set it inline).
	async func(func())

	// onRegistrationRequest is the WithRegistrationRequestHook callback (nil = none).
	onRegistrationRequest func(context.Context, uuid.UUID)
}

// NewService builds the auth service. refreshTTL is the refresh-token lifetime.
// Optional behavior (a real password-reset mailer, a custom reset-token TTL) is
// supplied via Options; the defaults are a no-op mailer and a 1h reset TTL.
func NewService(repo Repository, issuer *TokenIssuer, refreshTTL time.Duration, opts ...Option) *Service {
	s := &Service{
		repo:       repo,
		issuer:     issuer,
		refreshTTL: refreshTTL,
		resetTTL:   defaultResetTTL,
		verifyTTL:  defaultVerifyTTL,
		mailer:     noopMailer{},
		now:        time.Now,
	}
	for _, opt := range opts {
		opt(s)
	}
	return s
}

// Option configures optional Service behavior at construction time.
type Option func(*Service)

// WithMailer injects a concrete mailer for account-security messages
// (password reset, email verification). Default: a no-op that drops the
// message. A nil mailer is ignored.
func WithMailer(m Mailer) Option {
	return func(s *Service) {
		if m != nil {
			s.mailer = m
		}
	}
}

// WithPublicBaseURL wires the instance's canonical public origin
// (config.PublicBaseURL) so account mail can carry a working link. Empty is the
// normal state on an instance that has not configured one, and every message
// that uses it omits the link rather than inventing a host — the same posture
// as SendNewReportAlert's queueURL.
func WithPublicBaseURL(base string) Option {
	return func(s *Service) { s.publicBaseURL = strings.TrimRight(strings.TrimSpace(base), "/") }
}

// signInURL is the instance's sign-in page, or "" when no public base URL is
// configured.
func (s *Service) signInURL() string {
	if s.publicBaseURL == "" {
		return ""
	}
	return s.publicBaseURL + "/login"
}

// consoleURL is the instance's admin console, or "" when no public base URL is
// configured — the same rule signInURL follows. It rides on the notice the NEW
// owner receives, because the one thing they need after a transfer is the way
// in to what they now own.
func (s *Service) consoleURL() string {
	if s.publicBaseURL == "" {
		return ""
	}
	return s.publicBaseURL + "/admin"
}

// WithResetTTL overrides the password-reset token lifetime (default 1h). A
// non-positive duration is ignored.
func WithResetTTL(d time.Duration) Option {
	return func(s *Service) {
		if d > 0 {
			s.resetTTL = d
		}
	}
}

// WithNewUserHistoryEnabledFunc wires the live new_user_history_enabled
// instance setting: f is consulted at account creation to seed the per-user
// watch-history preference. nil is ignored (seed true).
func WithNewUserHistoryEnabledFunc(f func() bool) Option {
	return func(s *Service) {
		if f != nil {
			s.newUserHistoryFn = f
		}
	}
}

// WithEmailVerificationGateFunc wires the EFFECTIVE registration
// email-verification gate (registration_require_email_verification AND mail
// wired — cmd/api folds both in). nil is ignored (gate off).
func WithEmailVerificationGateFunc(f func() bool) Option {
	return func(s *Service) {
		if f != nil {
			s.verificationGateFn = f
		}
	}
}

// WithRegistrationPolicyFunc wires the live registration policy —
// (registration_enabled, registration_require_approval) — for the provider
// signup paths. The password path reads the same two settings in the HTTP
// layer; the provider paths cannot, because the decision depends on whether
// the verified assertion resolves to an existing identity, which only the
// service knows. nil is ignored (unpoliced, the pre-slice behaviour).
func WithRegistrationPolicyFunc(f func() (bool, bool)) Option {
	return func(s *Service) {
		if f != nil {
			s.registrationPolicyFn = f
		}
	}
}

// WithRegistrationRequestHook registers a best-effort callback fired with the
// request id after a registration request (password or provider) is filed in
// approval mode — the seam the staff push notification uses without this
// package depending on notifications. A hook failure is the callback's concern.
func WithRegistrationRequestHook(fn func(context.Context, uuid.UUID)) Option {
	return func(s *Service) { s.onRegistrationRequest = fn }
}

// newUserHistoryEnabled resolves the history-preference seed for a new account.
func (s *Service) newUserHistoryEnabled() bool {
	if s.newUserHistoryFn != nil {
		return s.newUserHistoryFn()
	}
	return true
}

// refuseSignupByPolicy is the provider-path twin of the HTTP layer's
// registration gate: it errors ErrRegistrationClosed when the instance is not
// accepting accounts, and reports requireApproval so the caller can file a
// request instead of creating one. Callers reach it only on the CREATE branch,
// after an existing identity has been ruled out — a closed instance must keep
// signing in the accounts it already has.
func (s *Service) refuseSignupByPolicy() (requireApproval bool, err error) {
	if s.registrationPolicyFn == nil {
		return false, nil
	}
	enabled, approval := s.registrationPolicyFn()
	if !enabled {
		return false, ErrRegistrationClosed
	}
	return approval, nil
}

// EmailVerificationGateActive reports whether the registration
// email-verification gate is effective right now.
func (s *Service) EmailVerificationGateActive() bool {
	return s.verificationGateFn != nil && s.verificationGateFn()
}

// Tokens is the access + refresh pair returned by register/login/refresh.
type Tokens struct {
	AccessToken  string
	RefreshToken string
}

// issueTokens mints an access token and a persisted, rotating refresh token for
// the user. The raw refresh token is returned to the caller exactly once; only
// its hash is stored.
// The session row is created FIRST so the access token can carry its id: the
// binding is what lets a later revocation invalidate the access token, not just
// the refresh token (see Claims.SessionID).
func (s *Service) issueTokens(ctx context.Context, user sqlcgen.User, userAgent string) (Tokens, error) {
	tokens, _, err := s.issueTokensForSession(ctx, user, userAgent)
	return tokens, err
}

// issueTokensForSession is issueTokens plus the id of the session row it just
// created. Only Refresh needs the id — to carry a live step-up assertion onto
// the session that replaces the one it was bound to — so the plain form stays
// the one every other caller uses.
func (s *Service) issueTokensForSession(ctx context.Context, user sqlcgen.User, userAgent string) (Tokens, uuid.UUID, error) {
	// The one door every sign-in goes through, so no path can forget this.
	if err := s.checkSuspended(ctx, user.ID); err != nil {
		return Tokens{}, uuid.Nil, err
	}
	raw, hash, err := generateRefreshToken()
	if err != nil {
		return Tokens{}, uuid.Nil, err
	}
	sess, err := s.repo.CreateSession(ctx, sqlcgen.CreateSessionParams{
		UserID:      user.ID,
		RefreshHash: hash,
		UserAgent:   userAgent,
		ExpiresAt:   s.now().Add(s.refreshTTL),
	})
	if err != nil {
		return Tokens{}, uuid.Nil, err
	}
	access, err := s.issuer.IssueForSession(user.ID, user.Role, sess.ID.String())
	if err != nil {
		return Tokens{}, uuid.Nil, err
	}
	s.recordFingerprints(ctx, user.ID, userAgent)
	return Tokens{AccessToken: access, RefreshToken: raw}, sess.ID, nil
}

// RegisterInput is validated, normalized registration data.
type RegisterInput struct {
	Username string
	Email    string
	Password string
	// Accepted is what the person signing up said yes to; the service checks
	// it against the instance's signup terms and records it with the account.
	Accepted SignupAcceptance
}

// LoginInput is validated login data. Sign-in accepts an email OR a username;
// Email is kept as the legacy field so existing callers compile unchanged.
type LoginInput struct {
	// Email is the email-only sign-in field. Used when Identifier is empty.
	Email string
	// Identifier is the email-or-username sign-in string. When non-empty it
	// takes precedence over Email — the HTTP layer 422s a body that sets both,
	// so exactly one is ever meaningful.
	Identifier string
	Password   string
	// ClientIP is the caller's address, used ONLY to derive the coarse prefix
	// the failed-login backoff is scoped to; it is never stored.
	ClientIP string
}

// loginIdentifier collapses Email/Identifier to the single, trimmed string the
// account lookup is keyed by. Exactly one lookup per attempt is a security
// invariant, so the service never sees two candidate identifiers.
func (in LoginInput) loginIdentifier() string {
	if s := strings.TrimSpace(in.Identifier); s != "" {
		return s
	}
	return strings.TrimSpace(in.Email)
}

// Register creates an account and returns it with a fresh access + refresh token
// pair. Every account registers as "user" — the admin is created only via the
// owner-claim flow (ownerclaim.go), never by registering first. Username/email
// uniqueness is enforced by the database; a violation maps to ErrConflict.
func (s *Service) Register(ctx context.Context, in RegisterInput, userAgent string) (sqlcgen.User, Tokens, error) {
	if err := s.refuseIfOwnerUnclaimed(ctx); err != nil {
		return sqlcgen.User{}, Tokens{}, err
	}
	consent, err := s.signupConsent(in.Accepted)
	if err != nil {
		return sqlcgen.User{}, Tokens{}, err
	}
	hash, err := HashPassword(in.Password)
	if err != nil {
		return sqlcgen.User{}, Tokens{}, err
	}

	user, err := s.repo.CreateUser(ctx, consent.onCreate(sqlcgen.CreateUserParams{
		Username:     strings.TrimSpace(in.Username),
		Email:        strings.TrimSpace(in.Email),
		PasswordHash: hash,
		Role:         "user",
		// Seed the per-user watch-history preference from the instance setting
		// (new_user_history_enabled, config-parity W7).
		HistoryEnabled: s.newUserHistoryEnabled(),
	}, ConsentSourceSignup))
	if err != nil {
		if pgconv.IsUniqueViolation(err) {
			return sqlcgen.User{}, Tokens{}, nameConflict(err)
		}
		return sqlcgen.User{}, Tokens{}, err
	}

	tokens, err := s.issueTokens(ctx, user, userAgent)
	if err != nil {
		return sqlcgen.User{}, Tokens{}, err
	}
	return user, tokens, nil
}

// RegisterPendingVerification creates an account HELD behind the registration
// email-verification gate (config-parity W7): the account exists with
// pending_email_verification set, no session is issued, and a verification
// message is sent. Login is refused (ErrEmailVerificationRequired) until the
// link is followed. The caller decides when to use this instead of Register
// (the gate is effective). Like Register, the account is always "user" — the
// admin exists only via the owner-claim flow (ownerclaim.go).
func (s *Service) RegisterPendingVerification(ctx context.Context, in RegisterInput) (sqlcgen.User, error) {
	if err := s.refuseIfOwnerUnclaimed(ctx); err != nil {
		return sqlcgen.User{}, err
	}
	consent, err := s.signupConsent(in.Accepted)
	if err != nil {
		return sqlcgen.User{}, err
	}
	hash, err := HashPassword(in.Password)
	if err != nil {
		return sqlcgen.User{}, err
	}

	user, err := s.repo.CreateUser(ctx, consent.onCreate(sqlcgen.CreateUserParams{
		Username:                 strings.TrimSpace(in.Username),
		Email:                    strings.TrimSpace(in.Email),
		PasswordHash:             hash,
		Role:                     "user",
		PendingEmailVerification: true,
		HistoryEnabled:           s.newUserHistoryEnabled(),
	}, ConsentSourceSignup))
	if err != nil {
		if pgconv.IsUniqueViolation(err) {
			return sqlcgen.User{}, nameConflict(err)
		}
		return sqlcgen.User{}, err
	}
	// The verification send is returned ALONGSIDE the created user: a mailer
	// hiccup must not orphan the signup (a retry would 409 on the existing
	// account), so the HTTP layer logs the failure and still answers 202. The
	// operator recovery path is the admin email_verified override.
	if err := s.RequestEmailVerification(ctx, user.ID); err != nil {
		return user, err
	}
	return user, nil
}

// CountUsers reports the total number of accounts (the registration_user_limit
// gate's denominator; approximate under concurrent signups by design).
func (s *Service) CountUsers(ctx context.Context) (int64, error) {
	return s.repo.CountUsers(ctx)
}

// LoginResult is the outcome of a successful credential verification: either a
// completed session (Tokens) or, when the account has TOTP MFA enabled, a
// pending challenge — MFARequired with a short-lived single-purpose MFAToken
// and NO session tokens (the session is only issued by CompleteMFAChallenge).
type LoginResult struct {
	User        sqlcgen.User
	Tokens      Tokens
	MFARequired bool
	MFAToken    string
}

// Login verifies credentials presented as an email OR a username. Without MFA
// it returns the account with an access + refresh token pair; with TOTP enabled
// it withholds the session and returns an mfa_token instead (see LoginResult).
// Unknown account and wrong password are indistinguishable
// (ErrInvalidCredentials).
//
// SECURITY INVARIANTS — the lookup resolves at most ONE account (email column
// first, so the owner of an address is the only account that string can reach)
// and its password is the only one compared. A match with a wrong password is a
// flat ErrInvalidCredentials; there is deliberately no retry against the other
// column, which would let one identifier reach two accounts. A total miss still
// runs the dummy compare, and the disabled/verification/MFA gates all stay
// behind the compare so none of them answers before a credential is proven.
func (s *Service) Login(ctx context.Context, in LoginInput, userAgent string) (LoginResult, error) {
	user, err := s.authenticatePassword(ctx, in, userAgent)
	if err != nil {
		return LoginResult{}, err
	}
	// Before the inactive check: a suspension that hides content is inactive too,
	// and before MFA, so a suspended holder is told so without a second factor.
	if err := s.checkSuspended(ctx, user.ID); err != nil {
		var sus *SuspendedError
		if errors.As(err, &sus) {
			sus.AppealToken = s.loginAppealToken(ctx, user.ID, sus.sanctionID)
		}
		return LoginResult{}, err
	}
	if !user.IsActive {
		// The password is proven, so the account holder may learn that THEY
		// closed this account and can reopen it (POST /auth/reactivate), or that
		// staff banned it and how to appeal. Every other inactive account —
		// deleted, imported suspended, closed before 0198 — keeps the one generic
		// answer.
		if s.selfReactivationRefusal(ctx, user) == "" {
			return LoginResult{}, ErrAccountDeactivatedSelf
		}
		return LoginResult{}, s.bannedRefusal(ctx, user.ID)
	}
	// Email-verification hold (config-parity W7): an account created while the
	// registration verification gate was active stays sessionless until its
	// email is verified. Checked against the CURRENT effective gate, so
	// disabling the setting releases held accounts; pre-gate accounts carry
	// pending=false and are never retroactively locked (grandfather clause).
	if user.PendingEmailVerification && !user.EmailVerified && s.EmailVerificationGateActive() {
		return LoginResult{}, ErrEmailVerificationRequired
	}

	// MFA gate: credentials alone do not make a session on an MFA-enabled
	// account — the caller must complete the TOTP/recovery-code challenge.
	mfa, err := s.mfaEnabled(ctx, user.ID)
	if err != nil {
		return LoginResult{}, err
	}
	if mfa {
		mfaToken, err := s.mfaTokens.Issue(user.ID, user.Role)
		if err != nil {
			return LoginResult{}, err
		}
		return LoginResult{User: user, MFARequired: true, MFAToken: mfaToken}, nil
	}

	tokens, err := s.issueTokens(ctx, user, userAgent)
	if err != nil {
		return LoginResult{}, err
	}
	s.noteSignIn(ctx, user, userAgent)
	return LoginResult{User: user, Tokens: tokens}, nil
}

// SessionAccount resolves an ACTIVE refresh-cookie session to its account and
// session id WITHOUT rotating or revoking anything — a read, not a use.
//
// It exists for exactly one question, asked by the provider callbacks: "is a
// session already signed in here?" (A05 ruling 3). A callback that answered it
// with Refresh would rotate the caller's refresh token as a side effect of
// looking, and a callback that answered it with the bearer token could not:
// a top-level navigation from an identity provider carries cookies and no
// Authorization header. A revoked or expired session is not a session, and is
// reported as absent rather than as an error — the caller's next move is the
// same either way.
func (s *Service) SessionAccount(ctx context.Context, rawRefresh string) (sqlcgen.User, uuid.UUID, bool) {
	if rawRefresh == "" {
		return sqlcgen.User{}, uuid.Nil, false
	}
	sess, err := s.repo.GetSessionByRefreshHash(ctx, hashRefreshToken(rawRefresh))
	if err != nil || sess.RevokedAt.Valid || !sess.ExpiresAt.After(s.now()) {
		return sqlcgen.User{}, uuid.Nil, false
	}
	user, err := s.UserByID(ctx, sess.UserID)
	if err != nil || !user.IsActive || s.checkSuspended(ctx, user.ID) != nil {
		return sqlcgen.User{}, uuid.Nil, false
	}
	return user, sess.ID, true
}

// Refresh rotates a refresh token: it validates the presented token, revokes the
// old session, and issues a new access + refresh pair. Presenting an
// already-revoked token is treated as theft — all of that user's sessions are
// revoked and ErrInvalidRefresh is returned.
func (s *Service) Refresh(ctx context.Context, rawRefresh, userAgent string) (sqlcgen.User, Tokens, error) {
	sess, err := s.repo.GetSessionByRefreshHash(ctx, hashRefreshToken(rawRefresh))
	if err != nil {
		return sqlcgen.User{}, Tokens{}, ErrInvalidRefresh
	}
	if sess.RevokedAt.Valid {
		// Reuse of a ROTATED token — the token was exchanged and is being
		// presented again — is the compromise signal: assume theft and revoke
		// everything. A token revoked because the user was DELIBERATELY signed
		// out (logout, "sign out everywhere", a password change, deactivation,
		// the §1 delete) is a different event: that client is simply retrying
		// on its first 401, and escalating would let any signed-out device take
		// down the session the sign-out was meant to keep — including the
		// browser a password was just changed in.
		if sess.RevokedReason == sessionRevokedRotated || sess.RevokedReason == "" {
			// "" is the pre-0128 unclassified state: escalate, as before.
			_ = s.repo.RevokeAllUserSessions(ctx, sess.UserID)
		}
		return sqlcgen.User{}, Tokens{}, ErrInvalidRefresh
	}
	if !sess.ExpiresAt.After(s.now()) {
		return sqlcgen.User{}, Tokens{}, ErrInvalidRefresh
	}

	user, err := s.UserByID(ctx, sess.UserID)
	if err != nil {
		return sqlcgen.User{}, Tokens{}, ErrInvalidRefresh
	}

	// Before the rotation: a lookup that fails must leave the old token usable,
	// and a suspension is only ever explained to someone who proved the password.
	if err := s.checkSuspended(ctx, user.ID); err != nil {
		if errors.Is(err, ErrAccountDisabled) {
			err = ErrInvalidRefresh
		}
		return sqlcgen.User{}, Tokens{}, err
	}
	if err := s.repo.RotateSession(ctx, sess.ID); err != nil {
		return sqlcgen.User{}, Tokens{}, err
	}
	tokens, newSessionID, err := s.issueTokensForSession(ctx, user, userAgent)
	if errors.Is(err, ErrAccountDisabled) {
		return sqlcgen.User{}, Tokens{}, ErrInvalidRefresh
	}
	if err != nil {
		return sqlcgen.User{}, Tokens{}, err
	}
	// A live step-up assertion moves onto the session that replaces the one it
	// was bound to. Without this the capability cannot work in a browser at
	// all: a step-up completes as a TOP-LEVEL redirect, the landing page load
	// discards the in-memory access token and redeems a new one here, and that
	// rotation destroys the binding before the form it unlocks can be
	// submitted — the row is still unspent and the answer is still 403.
	//
	// It grants nothing: rotating required the previous refresh token, which
	// only the browser that earned the assertion held, so this is the same
	// browser continuing. Another browser's rotation moves only ITS OWN rows,
	// and a spent or expired row is excluded by the statement itself.
	//
	// Best-effort on purpose: a failure here costs the user one repeated
	// challenge, while failing the refresh would sign them out.
	_, _ = s.repo.MoveStepUpTokensToSession(ctx, sqlcgen.MoveStepUpTokensToSessionParams{
		FromSessionID: sess.ID,
		ToSessionID:   newSessionID,
	})
	return user, tokens, nil
}

// Logout revokes the session for the presented refresh token. It is idempotent:
// an unknown or already-revoked token is a no-op (no error), so logout never
// leaks whether a token was valid.
func (s *Service) Logout(ctx context.Context, rawRefresh string) error {
	sess, err := s.repo.GetSessionByRefreshHash(ctx, hashRefreshToken(rawRefresh))
	if err != nil {
		return nil
	}
	return s.repo.RevokeSession(ctx, sess.ID)
}

// LogoutAll revokes every active session for a user (e.g. "sign out everywhere").
func (s *Service) LogoutAll(ctx context.Context, userID uuid.UUID) error {
	return s.repo.RevokeAllUserSessions(ctx, userID)
}

// ErrAccountNotFound means no active account matches the authenticated subject
// (e.g. a still-valid token for a since-deleted user).
var ErrAccountNotFound = errors.New("auth: account not found")

// Parse validates an access token and returns its claims. It is the entry point
// the HTTP auth middleware uses to authenticate a request.
func (s *Service) Parse(token string) (*Claims, error) {
	return s.issuer.Parse(token)
}

// UserByID loads the current account for an authenticated subject. A disabled
// account is treated as not found so a deactivated user cannot keep acting on a
// still-valid token.
func (s *Service) UserByID(ctx context.Context, id uuid.UUID) (sqlcgen.User, error) {
	user, err := s.repo.GetUserByID(ctx, id)
	if err != nil {
		return sqlcgen.User{}, ErrAccountNotFound
	}
	if !user.IsActive {
		return sqlcgen.User{}, ErrAccountNotFound
	}
	return user, nil
}

// AccountHidden reports whether the account is banned or closed, so its content
// is not public. Unlike UserByID it keeps a failed lookup apart from that.
func (s *Service) AccountHidden(ctx context.Context, id uuid.UUID) (bool, error) {
	user, err := s.repo.GetUserByID(ctx, id)
	if errors.Is(err, pgx.ErrNoRows) {
		return true, nil
	}
	return err == nil && (!user.IsActive || user.DeletedAt.Valid), err
}

// PublicProfileByUsername resolves only active accounts that explicitly opted
// into a public profile. The query intentionally makes private and unknown
// accounts indistinguishable to callers.
func (s *Service) PublicProfileByUsername(ctx context.Context, username string) (sqlcgen.GetPublicUserProfileByUsernameRow, error) {
	profile, err := s.repo.GetPublicUserProfileByUsername(ctx, strings.TrimSpace(username))
	if err != nil {
		return sqlcgen.GetPublicUserProfileByUsernameRow{}, ErrAccountNotFound
	}
	return profile, nil
}

// SearchPublicAccounts returns one page of PUBLICLY VISIBLE accounts whose
// username or display name contains query, plus the total under the same
// predicate.
//
// "Publicly visible" is not re-decided here. It is the rule
// GetPublicUserProfileByUsername already enforces — active AND profile_public —
// expressed once in SQL so the list and the profile lookup cannot disagree,
// plus the account-level discovery opt-out (unlisted) that a search result
// list, unlike a direct profile URL, has to honour. See SearchPublicAccounts in
// queries/users.sql for the full reasoning; the important property is that an
// account absent from GET /users/{username}/profile is absent from here too.
//
// viewerAuthed=false means an anonymous caller, for whom the per-viewer
// mute/block predicates are no-ops. The caller validates/clamps query, limit,
// and offset.
func (s *Service) SearchPublicAccounts(ctx context.Context, query string, viewerID uuid.UUID, viewerAuthed bool, limit, offset int32) ([]sqlcgen.SearchPublicAccountsRow, int64, error) {
	viewer := pgtype.UUID{Bytes: viewerID, Valid: viewerAuthed}
	rows, err := s.repo.SearchPublicAccounts(ctx, sqlcgen.SearchPublicAccountsParams{
		Query:        strings.TrimSpace(query),
		ViewerID:     viewer,
		ResultLimit:  limit,
		ResultOffset: offset,
	})
	if err != nil {
		return nil, 0, err
	}
	total, err := s.repo.CountSearchPublicAccounts(ctx, sqlcgen.CountSearchPublicAccountsParams{
		Query:    strings.TrimSpace(query),
		ViewerID: viewer,
	})
	if err != nil {
		return nil, 0, err
	}
	return rows, total, nil
}

// ProfileInput is a partial account-profile update: nil fields are unchanged.
type ProfileInput struct {
	DisplayName *string
	Bio         *string
	// Unlisted toggles the account-level discovery opt-out (product-decisions
	// §16): when true, the account's channels/videos are excluded from public
	// discovery surfaces while direct URLs keep serving.
	Unlisted *bool
	// HistoryEnabled toggles the per-user watch-history preference (config-
	// parity W7): while false, watch-progress/history writes are skipped.
	HistoryEnabled *bool
	// ProfilePublic controls whether GET /users/{username}/profile exists.
	ProfilePublic *bool
	// ShowBluesky toggles displaying the account's linked Bluesky/ATProto handle
	// on its public profile (0102). nil leaves it unchanged; default false.
	ShowBluesky *bool
	// Search & recommendation preferences (search-service W4): the user half of
	// the two-factor personalization gate. nil leaves each unchanged.
	SearchHistoryEnabled               *bool
	PersonalizedSearchEnabled          *bool
	PersonalizedRecommendationsEnabled *bool
	// SensitiveContentPolicy is the per-user sensitive-content policy override
	// (0100): nil leaves it unchanged; a non-nil value sets it, where the empty
	// string clears the override (inherit the instance policy) and a non-empty
	// value (validated by the HTTP layer against the four enum strings) sets it.
	SensitiveContentPolicy *string
}

// UpdateProfile updates the authenticated account's presentation fields
// (display name, bio, unlisted flag). Identity fields (username, email) are
// intentionally not changed here — those need their own re-verification flow.
func (s *Service) UpdateProfile(ctx context.Context, id uuid.UUID, in ProfileInput) (sqlcgen.User, error) {
	// Sensitive-content policy is tri-state (0100): unchanged unless the caller
	// provided the field, in which case a trimmed enum value sets the override and
	// an empty string clears it to NULL (inherit). trimPtr already trims; a nil
	// pointer after trimming means "clear to NULL".
	setSensitive := in.SensitiveContentPolicy != nil
	var sensitiveVal *string
	if trimmed := pgconv.TrimPtr(in.SensitiveContentPolicy); trimmed != nil && *trimmed != "" {
		sensitiveVal = trimmed
	}
	user, err := s.repo.UpdateUserProfile(ctx, sqlcgen.UpdateUserProfileParams{
		ID:                                 id,
		DisplayName:                        pgconv.TrimPtr(in.DisplayName),
		Bio:                                pgconv.TrimPtr(in.Bio),
		Unlisted:                           in.Unlisted,
		HistoryEnabled:                     in.HistoryEnabled,
		ProfilePublic:                      in.ProfilePublic,
		ShowBluesky:                        in.ShowBluesky,
		SearchHistoryEnabled:               in.SearchHistoryEnabled,
		PersonalizedSearchEnabled:          in.PersonalizedSearchEnabled,
		PersonalizedRecommendationsEnabled: in.PersonalizedRecommendationsEnabled,
		SetSensitiveContentPolicy:          setSensitive,
		SensitiveContentPolicy:             sensitiveVal,
	})
	if err != nil {
		return sqlcgen.User{}, ErrAccountNotFound
	}
	return user, nil
}
