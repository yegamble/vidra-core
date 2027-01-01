// Package admin implements administrator user management for vidra-core: listing
// and searching accounts, and editing a user's role, active flag, and storage
// quota. It is HTTP-agnostic and testable without a server. These operations are
// restricted to admins by the HTTP layer (requireRole); the service enforces the
// safety invariants (an admin cannot demote or deactivate themselves into lockout).
package admin

import (
	"context"
	"errors"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/vidra/vidra-core/internal/store/sqlcgen"
)

// User roles.
const (
	RoleUser      = "user"
	RoleModerator = "moderator"
	RoleAdmin     = "admin"
)

// ValidRole reports whether r is an assignable role.
func ValidRole(r string) bool {
	return r == RoleUser || r == RoleModerator || r == RoleAdmin
}

// Sentinel errors the HTTP layer maps to status codes.
var (
	// ErrNotFound means no user matches the lookup.
	ErrNotFound = errors.New("admin: user not found")
	// ErrSelfChange means an admin tried to demote or deactivate their own account.
	ErrSelfChange = errors.New("admin: cannot demote or deactivate yourself")
	// ErrDeletedAccount means an admin tried to reactivate a hard-deleted
	// (tombstoned) account. Deletion anonymises the row irreversibly — the
	// username, address, display name and bio are gone — so re-enabling it
	// would republish a profile page for a person who asked to be erased
	// without restoring anything they had. The row stays listed and readable.
	ErrDeletedAccount = errors.New("admin: account is deleted and cannot be reactivated")
	// ErrOwnerProtected means an admin tried to demote, deactivate or delete
	// THE instance owner — the account that redeemed the first-run claim token
	// (0104/0131). Vidra has no owner ROLE: the owner holds `admin` like anyone
	// else, so without this guard the person who installed the instance could be
	// removed by an admin they themselves promoted. The owner's own self-guards
	// are unaffected — this only restrains other admins.
	ErrOwnerProtected = errors.New("admin: the instance owner cannot be demoted, deactivated or deleted by another admin")
	// ErrLastAdmin means a change would leave the instance with no account that
	// can reach its own admin console: it removes the last active admin's role,
	// access or account. Reachable in practice from the SELF-service side — the
	// sole admin deactivating or deleting their own account through
	// /auth/me/deactivate or DELETE /auth/me, where the admin routes' self-guard
	// does not apply. The recovery from zero admins is a database edit, so this
	// is refused rather than warned about.
	ErrLastAdmin = errors.New("admin: this is the last active admin; the instance would have none")
	// ErrModeratorForbidden means a moderator tried something beyond banning or
	// unbanning an ordinary account (PeerTube MANAGE_USERS: regular users only,
	// no role changes). Enforced per action in the service, not per route.
	ErrModeratorForbidden = errors.New("admin: moderators can only ban or unban ordinary accounts")
	// ErrBanReasonTooLong: the reason is stored and mailed to the user, capped at MaxBanReasonLen.
	ErrBanReasonTooLong = errors.New("admin: ban reason is too long")
)

// MaxBanReasonLen bounds a ban reason in characters (also a CHECK in 0155).
const MaxBanReasonLen = 500

// Repository is the data access the admin service needs. *sqlcgen.Queries
// satisfies it directly; tests substitute an in-memory fake.
type Repository interface {
	ListUsers(ctx context.Context, arg sqlcgen.ListUsersParams) ([]sqlcgen.ListUsersRow, error)
	CountUsersMatching(ctx context.Context, query string) (sqlcgen.CountUsersMatchingRow, error)
	GetUserByID(ctx context.Context, id uuid.UUID) (sqlcgen.User, error)
	AdminUpdateUser(ctx context.Context, arg sqlcgen.AdminUpdateUserParams) (sqlcgen.User, error)
	RevokeAllUserSessions(ctx context.Context, userID uuid.UUID) error
	SumUserStorageUsage(ctx context.Context, ownerID uuid.UUID) (int64, error)
	// CountActiveAdmins counts accounts that can still administer the instance
	// (role='admin' AND is_active AND deleted_at IS NULL) — the set the
	// last-admin guard must never empty.
	CountActiveAdmins(ctx context.Context) (int64, error)
	// Instance-wide aggregates for the admin overview (Stats). Each is a single
	// trivially-real COUNT/SUM over a committed column — no time-series store.
	CountUsers(ctx context.Context) (int64, error)
	CountPublicVideos(ctx context.Context) (int64, error)
	CountComments(ctx context.Context) (int64, error)
	SumAllStorageUsage(ctx context.Context) (int64, error)
	CountFederatedPeers(ctx context.Context) (int64, error)
	// UserHasMFAEnabled reports whether ONE account has a CONFIRMED second
	// factor (a pending enrollment does not count). The list carries the same
	// fact inline; this is for the single-user views.
	UserHasMFAEnabled(ctx context.Context, userID uuid.UUID) (bool, error)
	// ClearSelfDeactivation drops the owner's self-deactivation marker (0198);
	// every staff write of is_active runs it in the same transaction.
	ClearSelfDeactivation(ctx context.Context, userID uuid.UUID) error
	// The ban explanation (0155): written with a deactivation, cleared with a reactivation.
	UpsertUserBan(ctx context.Context, arg sqlcgen.UpsertUserBanParams) error
	DeleteUserBan(ctx context.Context, userID uuid.UUID) error
	GetUserBan(ctx context.Context, userID uuid.UUID) (sqlcgen.UserBan, error)
	// The enforcement history and timed suspensions (0218); see sanctions.go.
	CreateAccountSanction(ctx context.Context, arg sqlcgen.CreateAccountSanctionParams) (sqlcgen.AccountSanction, error)
	ListAccountSanctions(ctx context.Context, userID uuid.UUID) ([]sqlcgen.ListAccountSanctionsRow, error)
	GetOpenSuspension(ctx context.Context, userID uuid.UUID) (sqlcgen.AccountSanction, error)
	CloseOpenSanctions(ctx context.Context, arg sqlcgen.CloseOpenSanctionsParams) error
	LockUserForSanction(ctx context.Context, id uuid.UUID) (uuid.UUID, error)
	ListExpiredSuspensionUsers(ctx context.Context) ([]uuid.UUID, error)
	ExpireSuspension(ctx context.Context, userID uuid.UUID) (int64, error)
	LiftSanction(ctx context.Context, arg sqlcgen.LiftSanctionParams) error
	// Appeals and the holder's own view of their record (0220); see appeals.go.
	ListHolderSanctions(ctx context.Context, userID uuid.UUID) ([]sqlcgen.ListHolderSanctionsRow, error)
	ListStaffMessages(ctx context.Context, userID uuid.UUID) ([]sqlcgen.ListStaffMessagesRow, error)
	MarkStaffMessagesRead(ctx context.Context, arg sqlcgen.MarkStaffMessagesReadParams) (int64, error)
	AcknowledgeWarning(ctx context.Context, arg sqlcgen.AcknowledgeWarningParams) (int64, error)
	GetHolderSanctionForAppeal(ctx context.Context, arg sqlcgen.GetHolderSanctionForAppealParams) (sqlcgen.GetHolderSanctionForAppealRow, error)
	CreateAccountAppeal(ctx context.Context, arg sqlcgen.CreateAccountAppealParams) (sqlcgen.AccountAppeal, error)
	ListAccountAppeals(ctx context.Context, arg sqlcgen.ListAccountAppealsParams) ([]sqlcgen.ListAccountAppealsRow, error)
	CountAccountAppeals(ctx context.Context, arg sqlcgen.CountAccountAppealsParams) (int64, error)
	GetAccountAppeal(ctx context.Context, id uuid.UUID) (sqlcgen.GetAccountAppealRow, error)
	DecideAccountAppeal(ctx context.Context, arg sqlcgen.DecideAccountAppealParams) (int64, error)
	// Accounts that look linked (0222, 0223); see investigation.go.
	ListKnownDevices(ctx context.Context, userID uuid.UUID) ([]sqlcgen.ListKnownDevicesRow, error)
	CountAccountFingerprints(ctx context.Context, arg sqlcgen.CountAccountFingerprintsParams) (sqlcgen.CountAccountFingerprintsRow, error)
	ListLinkedAccounts(ctx context.Context, arg sqlcgen.ListLinkedAccountsParams) ([]sqlcgen.ListLinkedAccountsRow, error)
	ReviewAccountLink(ctx context.Context, arg sqlcgen.ReviewAccountLinkParams) (int64, error)
	PreviewRestrictions(ctx context.Context, arg sqlcgen.PreviewRestrictionsParams) ([]sqlcgen.PreviewRestrictionsRow, error)
	PreviewSevereSpammers(ctx context.Context, arg sqlcgen.PreviewSevereSpammersParams) ([]sqlcgen.PreviewSevereSpammersRow, error)
	ClearAccountLinkReview(ctx context.Context, arg sqlcgen.ClearAccountLinkReviewParams) error
	// What an account was reported for (0224).
	ListUpheldReports(ctx context.Context, arg sqlcgen.ListUpheldReportsParams) ([]sqlcgen.ListUpheldReportsRow, error)
	CountRecentReporters(ctx context.Context, arg sqlcgen.CountRecentReportersParams) (int64, error)
	// Per-user rolling-24h upload quota override (user_daily_quotas) and the
	// ledger it is measured against.
	GetUserDailyQuota(ctx context.Context, userID uuid.UUID) (int64, error)
	UpsertUserDailyQuota(ctx context.Context, arg sqlcgen.UpsertUserDailyQuotaParams) error
	DeleteUserDailyQuota(ctx context.Context, userID uuid.UUID) error
	SumUploadUsageSince(ctx context.Context, arg sqlcgen.SumUploadUsageSinceParams) (int64, error)
}

// Service holds the admin application logic.
type Service struct {
	repo Repository
	tx   TxRunner
}

// TxRunner runs fn against a Repository bound to one database transaction,
// committing when fn returns nil and rolling back otherwise.
type TxRunner func(ctx context.Context, opts pgx.TxOptions, fn func(Repository) error) error

// WithTx wires the transaction runner the multi-write edit uses.
func WithTx(r TxRunner) Option { return func(s *Service) { s.tx = r } }

// Option customises the admin service.
type Option func(*Service)

// inTx runs fn transactionally when a runner is wired, else directly.
func (s *Service) inTx(ctx context.Context, opts pgx.TxOptions, fn func(Repository) error) error {
	if s.tx == nil {
		return fn(s.repo)
	}
	return s.tx(ctx, opts, fn)
}

// NewService builds the admin service.
func NewService(repo Repository, opts ...Option) *Service {
	s := &Service{repo: repo}
	for _, o := range opts {
		o(s)
	}
	return s
}

// ListUsers reads the page and the three search-wide group counts from one
// snapshot, including when the requested page is empty.
func (s *Service) ListUsers(ctx context.Context, args sqlcgen.ListUsersParams) (users []sqlcgen.ListUsersRow, counts sqlcgen.CountUsersMatchingRow, err error) {
	err = s.inTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly}, func(repo Repository) error {
		var readErr error
		users, readErr = repo.ListUsers(ctx, args)
		if readErr != nil {
			return readErr
		}
		counts, readErr = repo.CountUsersMatching(ctx, args.Query)
		return readErr
	})
	return
}

// MFAEnabled reports whether the account has a confirmed second factor. An
// admin console needs it to answer "who has two-factor on" and to know whether
// its "remove second factor" action applies at all — the answer is a boolean
// about the account, never anything about the secret behind it.
func (s *Service) MFAEnabled(ctx context.Context, userID uuid.UUID) (bool, error) {
	return s.repo.UserHasMFAEnabled(ctx, userID)
}

// UpdateUserInput is a partial admin edit of an account; nil Role/IsActive/
// EmailVerified/BypassQuarantine are unchanged. The storage quota is tri-state:
// untouched unless SetStorageQuota is true, in which case a nil
// StorageQuotaBytes resets the account to the instance default (NULL) and a
// value overrides it (0 = unlimited). EmailVerified lets an admin mark an
// address confirmed without the token round-trip (or revoke that
// confirmation). BypassQuarantine exempts a trusted account from the
// QUARANTINE_NEW_UPLOADS gate (product-decisions.md §10/§11).
type UpdateUserInput struct {
	Role              *string
	IsActive          *bool
	EmailVerified     *bool
	BypassQuarantine  *bool
	SetStorageQuota   bool
	StorageQuotaBytes *int64
	// SetDailyQuota/DailyQuotaBytes are the same tri-state for the per-user
	// rolling-24h upload quota: nil resets to the instance default, a value
	// overrides it (0 = unlimited).
	SetDailyQuota   bool
	DailyQuotaBytes *int64
	// ActorRole is the caller's role. Empty means admin (internal callers); a
	// moderator is restricted to ban/unban of ordinary accounts.
	ActorRole string
	// BanReason is stored with a deactivation (nil/empty = none given).
	BanReason *string
}

// Ban returns the explanation stored with a deactivation (ok=false when none).
func (s *Service) Ban(ctx context.Context, userID uuid.UUID) (sqlcgen.UserBan, bool) {
	b, err := s.repo.GetUserBan(ctx, userID)
	return b, err == nil
}

// UpdateResult carries both sides of an admin edit. The audit envelope's
// `changes` array wants before/after pairs, and the pre-image only exists inside
// the service — UpdateUser already reads the target to run its guards, so
// handing it back costs nothing, while recovering it in the handler would cost
// a second read on every admin edit.
type UpdateResult struct {
	Before sqlcgen.User
	After  sqlcgen.User
	// DailyBefore/DailyAfter are the per-user daily quota override either side
	// of the edit (nil = instance default); only meaningful with SetDailyQuota.
	DailyBefore *int64
	DailyAfter  *int64
	// Banned: this edit put a ban in force. SuspensionEnded: it closed an open
	// suspension. Either can happen without IsActive changing.
	Banned, SuspensionEnded bool
	// BanID is the history row of the ban this edit made.
	BanID uuid.UUID
}

// UpdateUser edits a user's role, active flag, and/or storage quota. An admin
// may not demote (to a non-admin role) or deactivate their own account — that
// returns ErrSelfChange to avoid locking the last admin out (quota changes on
// oneself are allowed; they carry no lockout risk). Reactivating a tombstoned
// account returns ErrDeletedAccount. An unknown target returns ErrNotFound.
// Deactivating a user revokes their sessions so the ban takes effect
// immediately (best-effort).
func (s *Service) UpdateUser(ctx context.Context, callerID, targetID uuid.UUID, in UpdateUserInput) (sqlcgen.User, error) {
	res, err := s.UpdateUserDetailed(ctx, callerID, targetID, in)
	return res.After, err
}

// UpdateUserDetailed is UpdateUser plus the row as it was before the write.
func (s *Service) UpdateUserDetailed(ctx context.Context, callerID, targetID uuid.UUID, in UpdateUserInput) (UpdateResult, error) {
	// The daily-quota override and the users row are ONE edit: a failure of the
	// second write must not leave the first applied, so both run in a single
	// transaction when one is wired (boot) and sequentially otherwise (fakes).
	var dailyBefore, dailyAfter *int64
	var updated sqlcgen.User
	var target sqlcgen.User
	var banned, suspensionEnded bool
	var banID uuid.UUID
	err := s.inTx(ctx, pgx.TxOptions{}, func(repo Repository) error {
		var terr error
		if target, terr = lockTarget(ctx, repo, targetID); terr != nil {
			return terr
		}
		if err := s.checkUpdate(ctx, repo, callerID, target, in); err != nil {
			return err
		}
		if in.SetDailyQuota {
			var derr error
			if dailyBefore, derr = dailyOverride(ctx, repo, targetID); derr != nil {
				return derr
			}
			if in.DailyQuotaBytes == nil {
				derr = repo.DeleteUserDailyQuota(ctx, targetID)
			} else {
				derr = repo.UpsertUserDailyQuota(ctx, sqlcgen.UpsertUserDailyQuotaParams{
					UserID: targetID, DailyQuotaBytes: *in.DailyQuotaBytes})
			}
			if derr != nil {
				return derr
			}
			dailyAfter = in.DailyQuotaBytes
		}
		var uerr error
		updated, uerr = repo.AdminUpdateUser(ctx, sqlcgen.AdminUpdateUserParams{
			ID:                targetID,
			Role:              in.Role,
			IsActive:          in.IsActive,
			EmailVerified:     in.EmailVerified,
			BypassQuarantine:  in.BypassQuarantine,
			SetStorageQuota:   in.SetStorageQuota,
			StorageQuotaBytes: in.StorageQuotaBytes,
		})
		if uerr != nil || in.IsActive == nil {
			return uerr
		}
		// A staff write of is_active — ban, unban or re-enable — takes the
		// account out of its owner's hands: the self-deactivation marker (0198)
		// goes, so POST /auth/reactivate can no longer reopen it. It runs AFTER
		// the users write, as a separate statement in this transaction: that
		// write holds the row lock, so this statement's snapshot includes a
		// self-deactivation that committed while the write waited, and the
		// reactivation (which takes the same lock first) cannot land between
		// the two.
		if err := repo.ClearSelfDeactivation(ctx, targetID); err != nil {
			return err
		}
		// Either direction also settles an open suspension: a ban replaces it (so
		// its expiry can never reopen a banned account) and an unban ends it.
		open, err := openSuspension(ctx, repo, targetID)
		if err != nil {
			return err
		}
		suspensionEnded = open != nil
		if err := closeSanctions(ctx, repo, callerID, targetID, SanctionSuspension); err != nil {
			return err
		}
		if !*in.IsActive {
			// The explanation is written in the same transaction, BEFORE
			// sessions are revoked, so a failure here can leave neither a
			// revoked-but-unexplained ban nor a disabled account with no ban
			// row. An already-banned account keeps its ORIGINAL reason, time
			// and actor.
			// banErr != nil means there is no ban row yet.
			if _, banErr := repo.GetUserBan(ctx, targetID); target.IsActive || banErr != nil {
				reason := ""
				if in.BanReason != nil {
					reason = strings.TrimSpace(*in.BanReason)
				}
				if err := repo.UpsertUserBan(ctx, sqlcgen.UpsertUserBanParams{
					UserID: targetID, Reason: reason, BannedBy: pgtype.UUID{Bytes: callerID, Valid: true},
				}); err != nil {
					return err
				}
				banned = true
				// As in Sanction: no older ban row may outlive this one.
				if err := closeSanctions(ctx, repo, callerID, targetID, SanctionBan); err != nil {
					return err
				}
				ban, err := repo.CreateAccountSanction(ctx, sqlcgen.CreateAccountSanctionParams{
					UserID: targetID, Kind: SanctionBan, Reason: reason, CreatedBy: pgtype.UUID{Bytes: callerID, Valid: true},
				})
				banID = ban.ID
				return err
			}
			return nil
		}
		if err := closeSanctions(ctx, repo, callerID, targetID, SanctionBan); err != nil {
			return err
		}
		return repo.DeleteUserBan(ctx, targetID)
	})
	if err != nil {
		return UpdateResult{}, err
	}
	if in.IsActive != nil && !*in.IsActive {
		// Best-effort: a disabled account's tokens stop resolving anyway.
		_ = s.repo.RevokeAllUserSessions(ctx, targetID)
	}
	return UpdateResult{Before: target, After: updated, DailyBefore: dailyBefore, DailyAfter: dailyAfter,
		Banned: banned, SuspensionEnded: suspensionEnded, BanID: banID}, nil
}

// checkUpdate runs every guard on an admin edit against the row the edit has
// already locked, so they judge the account as it is now. It cannot tell a stale
// is_active=true from a deliberate unban: whoever may lift a ban still can.
func (s *Service) checkUpdate(ctx context.Context, repo Repository, callerID uuid.UUID, target sqlcgen.User, in UpdateUserInput) error {
	if in.ActorRole == RoleModerator {
		onlyBan := in.Role == nil && in.EmailVerified == nil && in.BypassQuarantine == nil && !in.SetStorageQuota && !in.SetDailyQuota
		if !onlyBan || target.Role != RoleUser || target.IsOwner || callerID == target.ID {
			return ErrModeratorForbidden
		}
		if in.IsActive != nil && !*in.IsActive {
			if err := guardClosedAccount(ctx, repo, target); err != nil {
				return err
			}
		}
		// A moderator lifts BANS only: an account its owner closed (or a staff
		// action with no ban row) is not theirs to reopen.
		if in.IsActive != nil && *in.IsActive && !target.IsActive {
			if _, err := repo.GetUserBan(ctx, target.ID); err != nil {
				return ErrModeratorForbidden
			}
		}
	}
	if in.BanReason != nil && utf8.RuneCountInString(*in.BanReason) > MaxBanReasonLen {
		return ErrBanReasonTooLong
	}
	// A tombstone accepts NO admin write. Reactivation is refused because
	// deletion is the one admin action with no inverse — it anonymises the row
	// in place, so "Reactivate" would restore a public profile for
	// `deleted-<suffix>` and nothing else. The rest (role, quota, both flags)
	// is refused because those writes are inert: the session lookup requires
	// deleted_at IS NULL, so the row can never authenticate and no rule they
	// set can ever apply. Accepting them made the console report a change that
	// would never take effect, which is worse than refusing the write.
	if target.DeletedAt.Valid {
		return ErrDeletedAccount
	}
	// What this edit takes away, in the two senses that can lock an instance
	// out: the admin role, and the ability to sign in at all.
	demoting := in.Role != nil && *in.Role != RoleAdmin
	deactivating := in.IsActive != nil && !*in.IsActive
	if callerID == target.ID {
		if demoting || deactivating {
			return ErrSelfChange
		}
	} else if target.IsOwner && (demoting || deactivating) {
		// Checked AFTER the self guard so the owner keeps reading the message it
		// always read for its own edits.
		return ErrOwnerProtected
	}
	if demoting || deactivating {
		if err := ensureAdminRemains(ctx, repo, target); err != nil {
			return err
		}
	}
	if in.Role != nil && *in.Role == RoleAdmin && target.Role != RoleAdmin {
		// An administrator who cannot sign in would still count as the last one.
		open, err := openSuspension(ctx, repo, target.ID)
		if err != nil {
			return err
		}
		if open != nil {
			return ErrSuspendedPromotion
		}
	}
	return nil
}

// ensureAdminRemains refuses a change that would strip the last active admin of
// its role or its access. target must be the CURRENT row: an account that is not
// already a live admin cannot be the last one, so the count is only paid when
// the change actually matters.
//
// This is a check-then-write guard, not an atomic one. It closes every
// sequential path; two admins removing each other in the same instant can still
// both pass their own count (each sees the other still live).
//
// The A16 rulings slice looked at closing it and did not, for a reason worth
// writing down rather than re-deriving. The guard has FOUR write paths — the
// admin PATCH, self-deactivation, self-deletion and the admin hard delete — and
// they only serialize against each other if they share ONE lock, which means the
// count and the write must sit in the same transaction. Two of them are a single
// UPDATE and could carry a `SELECT ... FOR UPDATE` roster lock inside the
// statement (READ COMMITTED re-evaluates a locked row's qual after the wait,
// which is exactly the recheck this needs). The other two cannot: the hard
// delete is a multi-table erasure that also deletes blobs and fans a federation
// Delete out, and holding a roster lock across that is worse than the race. And
// a partial fold buys almost nothing, because a mixed race — one admin PATCHing
// while the other self-deletes — stays open unless every path takes the lock.
//
// So the real fix is a transaction seam (or an advisory lock) threaded through
// admin, auth and account together, which is a structural change, not a
// surgical one. Recorded, not half-built.
func ensureAdminRemains(ctx context.Context, repo Repository, target sqlcgen.User) error {
	if target.Role != RoleAdmin || !target.IsActive || target.DeletedAt.Valid {
		return nil
	}
	// A suspended admin is not in the count below, so losing one costs nothing.
	open, err := openSuspension(ctx, repo, target.ID)
	if err != nil {
		return err
	}
	if open != nil && open.EndsAt.Time.After(time.Now()) {
		return nil
	}
	n, err := repo.CountActiveAdmins(ctx)
	if err != nil {
		return err
	}
	if n <= 1 {
		return ErrLastAdmin
	}
	return nil
}

// CheckAdminRemoval reports whether targetID may lose its administrator standing
// — by demotion, deactivation or deletion. It is the guard's entry point for the
// SELF-service routes (POST /auth/me/deactivate, DELETE /auth/me), which have no
// admin caller to compare against and are the only paths from which an instance
// can actually reach zero admins. An unknown id is not an admin, so it passes.
func (s *Service) CheckAdminRemoval(ctx context.Context, targetID uuid.UUID) error {
	target, err := s.repo.GetUserByID(ctx, targetID)
	if err != nil {
		return nil
	}
	return ensureAdminRemains(ctx, s.repo, target)
}

// CheckDelete is the pre-flight for an admin hard-deleting another account
// (DELETE /admin/users/{id}). It refuses removing the instance owner and
// removing the last active admin, with the same errors the PATCH route uses, so
// the two routes cannot drift apart. Deleting an already-deleted row is left
// alone: the delete service answers that with its own 404, and re-refusing it
// here would change a shipped answer.
func (s *Service) CheckDelete(ctx context.Context, callerID, targetID uuid.UUID) error {
	target, err := s.repo.GetUserByID(ctx, targetID)
	if err != nil {
		return ErrNotFound
	}
	if target.DeletedAt.Valid {
		return nil
	}
	if target.IsOwner && callerID != targetID {
		return ErrOwnerProtected
	}
	return ensureAdminRemains(ctx, s.repo, target)
}

// DailyOverride returns an account's per-user daily quota override (nil = the
// instance default applies; 0 = unlimited).
func (s *Service) DailyOverride(ctx context.Context, userID uuid.UUID) (*int64, error) {
	return dailyOverride(ctx, s.repo, userID)
}

func dailyOverride(ctx context.Context, repo Repository, userID uuid.UUID) (*int64, error) {
	v, err := repo.GetUserDailyQuota(ctx, userID)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &v, nil
}

// DailyUsed returns the bytes ledgered against the account in the trailing 24h
// (the same ledger the upload gates sum).
func (s *Service) DailyUsed(ctx context.Context, userID uuid.UUID) (int64, error) {
	return s.repo.SumUploadUsageSince(ctx, sqlcgen.SumUploadUsageSinceParams{
		UserID: userID, CreatedAt: time.Now().Add(-24 * time.Hour)})
}

// StorageUsed returns an account's current storage usage in bytes (the same
// aggregate the quota service enforces against), for the admin user view.
func (s *Service) StorageUsed(ctx context.Context, userID uuid.UUID) (int64, error) {
	return s.repo.SumUserStorageUsage(ctx, userID)
}

// Stats is the instance-wide overview the admin dashboard renders as cards.
// Every field is a live, trivially-real aggregate over a committed column;
// there are deliberately NO period-over-period deltas — no time-series store
// exists to compute them (that is a W3 analytics dependency).
type Stats struct {
	// Users is the total number of accounts (active or not).
	Users int64
	// PublishedVideos is the count of public, published videos — the same total
	// NodeInfo advertises as local posts.
	PublishedVideos int64
	// MediaStoredBytes is the total stored bytes of every video file across all
	// accounts (originals, renditions, thumbnails).
	MediaStoredBytes int64
	// FederatedPeers is the number of distinct remote instances we have cached
	// actors from.
	FederatedPeers int64
	// Comments is the total number of local comments.
	Comments int64
}

// Stats aggregates the instance-wide admin-overview counts. Each is a single
// COUNT/SUM; any repository error is returned so the handler fails rather than
// serving misleading zeros.
func (s *Service) Stats(ctx context.Context) (Stats, error) {
	users, err := s.repo.CountUsers(ctx)
	if err != nil {
		return Stats{}, err
	}
	videos, err := s.repo.CountPublicVideos(ctx)
	if err != nil {
		return Stats{}, err
	}
	stored, err := s.repo.SumAllStorageUsage(ctx)
	if err != nil {
		return Stats{}, err
	}
	peers, err := s.repo.CountFederatedPeers(ctx)
	if err != nil {
		return Stats{}, err
	}
	comments, err := s.repo.CountComments(ctx)
	if err != nil {
		return Stats{}, err
	}
	return Stats{
		Users:            users,
		PublishedVideos:  videos,
		MediaStoredBytes: stored,
		FederatedPeers:   peers,
		Comments:         comments,
	}, nil
}
