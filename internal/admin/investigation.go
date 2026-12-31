package admin

import (
	"context"
	"errors"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/vidra/vidra-core/internal/pgconv"
	"github.com/vidra/vidra-core/internal/store/sqlcgen"
)

// What staff can decide about two accounts that look linked (0223).
const (
	LinkConfirmed = "confirmed"
	LinkDismissed = "dismissed"
)

// How strongly a link suggests one person. A device is strong and an address
// moderate while only a few accounts share it; a network is always weak, because
// a whole neighbourhood or mobile carrier can be on one.
const (
	StrengthStrong   = "strong"
	StrengthModerate = "moderate"
	StrengthWeak     = "weak"

	// linkFew is the most accounts a household plausibly has.
	linkFew = 5
	// linkCrowd: an address or network more accounts than this share identifies
	// nobody (a VPN exit, a school, a proxy in front of the whole site). Counts
	// stop at one more than this.
	linkCrowd = 50
	// linkMaxAccounts bounds one answer; Total says how many there were.
	linkMaxAccounts = 100
	// maxUpheldReports bounds the reports one answer lists.
	maxUpheldReports = 50
)

// ErrInvalidVerdict: the caller skipped the HTTP layer's validation.
var ErrInvalidVerdict = errors.New("admin: invalid link verdict")

// AccountSummary is an account as an investigation shows it: enough to tell what
// state it is in, never its email address.
type AccountSummary struct {
	ID             uuid.UUID
	Username       string
	DisplayName    string
	Role           string
	IsOwner        bool
	IsActive       bool
	CreatedAt      time.Time
	BannedAt       *time.Time
	SuspendedUntil *time.Time
}

// LinkEvidence is one kind of thing two accounts share.
type LinkEvidence struct {
	Kind string // device, address or network
	// Shared is how many of them; Accounts is how many accounts use the least
	// common one, the two compared included and, for a moderator, staff left out.
	Shared, Accounts        int64
	LastSeenAt, OtherSeenAt time.Time
}

// LinkReview is what staff decided about a pair. DecidedBy is nil once that
// staff account is gone.
type LinkReview struct {
	Verdict   string
	DecidedBy *string
	DecidedAt time.Time
}

// LinkedAccount is an account that may belong to the same person. Strength is
// empty when nothing is shared any more and only the review is left.
type LinkedAccount struct {
	Account  AccountSummary
	Strength string
	Evidence []LinkEvidence
	Review   *LinkReview
}

// Investigation is everything core knows that could tie an account to others.
type Investigation struct {
	Account AccountSummary
	Devices []sqlcgen.ListKnownDevicesRow
	// Recorded fingerprints, and those skipped because a crowd shares them. None
	// recorded means there was nothing to compare, not that nothing is linked.
	Recorded, TooCommon int64
	Linked              []LinkedAccount
	Total               int64
	// IncludesStaff is false for a moderator, who is not shown staff accounts.
	IncludesStaff bool
	// Upheld is the newest reports staff accepted about the account, UpheldTotal
	// all of them. RecentReporters is how many people reported it within
	// previewWindowDays, whatever became of it short of a rejection.
	Upheld                       []sqlcgen.ListUpheldReportsRow
	UpheldTotal, RecentReporters int64
}

// Investigate gathers the accounts that look linked to one. A moderator may ask
// only about ordinary accounts, and is told only about ordinary accounts.
func (s *Service) Investigate(ctx context.Context, callerID, targetID uuid.UUID, actorRole string) (Investigation, error) {
	target, err := s.investigable(ctx, callerID, targetID, actorRole)
	if err != nil {
		return Investigation{}, err
	}
	out := Investigation{IncludesStaff: actorRole == RoleAdmin, Account: AccountSummary{
		ID: target.ID, Username: target.Username, DisplayName: target.DisplayName, Role: target.Role,
		IsOwner: target.IsOwner, IsActive: target.IsActive, CreatedAt: target.CreatedAt,
	}}
	ban, err := s.repo.GetUserBan(ctx, targetID)
	switch {
	case err == nil:
		out.Account.BannedAt = &ban.BannedAt
	case !errors.Is(err, pgx.ErrNoRows):
		return Investigation{}, err
	}
	if out.Account.SuspendedUntil, err = s.SuspendedUntil(ctx, targetID); err != nil {
		return Investigation{}, err
	}
	if out.Devices, err = s.repo.ListKnownDevices(ctx, targetID); err != nil {
		return Investigation{}, err
	}
	if out.Upheld, err = s.repo.ListUpheldReports(ctx, sqlcgen.ListUpheldReportsParams{UserID: targetID, MaxReports: maxUpheldReports}); err != nil {
		return Investigation{}, err
	}
	if len(out.Upheld) > 0 {
		out.UpheldTotal = out.Upheld[0].Total
	}
	if out.RecentReporters, err = s.repo.CountRecentReporters(ctx, sqlcgen.CountRecentReportersParams{UserID: targetID, WindowDays: previewWindowDays}); err != nil {
		return Investigation{}, err
	}
	n, err := s.repo.CountAccountFingerprints(ctx, sqlcgen.CountAccountFingerprintsParams{
		UserID: targetID, Crowd: linkCrowd, IncludeStaff: out.IncludesStaff})
	if err != nil {
		return Investigation{}, err
	}
	out.Recorded, out.TooCommon = n.Recorded, n.TooCommon
	rows, err := s.repo.ListLinkedAccounts(ctx, sqlcgen.ListLinkedAccountsParams{
		UserID: targetID, Few: linkFew, Crowd: linkCrowd, MaxAccounts: linkMaxAccounts, IncludeStaff: out.IncludesStaff,
	})
	if err != nil {
		return Investigation{}, err
	}
	// One row per account and kind, an account's rows together.
	for _, r := range rows {
		if len(out.Linked) == 0 || out.Linked[len(out.Linked)-1].Account.ID != r.ID {
			out.Total = r.Total
			out.Linked = append(out.Linked, linkedAccount(r))
		}
		if r.Kind != "" {
			l := &out.Linked[len(out.Linked)-1]
			l.Evidence = append(l.Evidence, LinkEvidence{Kind: r.Kind, Shared: r.Shared, Accounts: r.Accounts,
				LastSeenAt: r.Seen, OtherSeenAt: r.OtherSeen})
		}
	}
	return out, nil
}

func linkedAccount(r sqlcgen.ListLinkedAccountsRow) LinkedAccount {
	l := LinkedAccount{
		Account: AccountSummary{
			ID: r.ID, Username: r.Username, DisplayName: r.DisplayName, Role: r.Role, IsOwner: r.IsOwner,
			IsActive: r.IsActive, CreatedAt: r.CreatedAt,
			BannedAt: pgconv.TimeOrNil(r.BannedAt), SuspendedUntil: pgconv.TimeOrNil(r.SuspendedUntil),
		},
		Strength: [...]string{"", StrengthWeak, StrengthModerate, StrengthStrong}[min(max(r.Weight, 0), 3)],
	}
	if r.Verdict != nil {
		l.Review = &LinkReview{Verdict: *r.Verdict, DecidedBy: r.DecidedBy, DecidedAt: r.DecidedAt.Time}
	}
	return l
}

// ReviewLink records what staff decided about a pair of accounts, or withdraws
// the decision when verdict is empty. It changes neither account. An error comes
// with the account it is about.
func (s *Service) ReviewLink(ctx context.Context, callerID, targetID, otherID uuid.UUID, verdict, actorRole string) (refused uuid.UUID, err error) {
	if targetID == otherID || (verdict != "" && verdict != LinkConfirmed && verdict != LinkDismissed) {
		return targetID, ErrInvalidVerdict
	}
	for _, id := range []uuid.UUID{targetID, otherID} {
		if _, err := s.investigable(ctx, callerID, id, actorRole); err != nil {
			return id, err
		}
	}
	if verdict == "" {
		return targetID, s.repo.ClearAccountLinkReview(ctx, sqlcgen.ClearAccountLinkReviewParams{UserID: targetID, OtherID: otherID})
	}
	n, err := s.repo.ReviewAccountLink(ctx, sqlcgen.ReviewAccountLinkParams{
		UserID: targetID, OtherID: otherID, Verdict: verdict, DecidedBy: callerID})
	if err == nil && n == 0 {
		err = ErrDeletedAccount // one of them, since the check above
	}
	return targetID, err
}

// investigable loads an account the caller may investigate: the same rule as
// reading its enforcement history, except that a deleted one has nothing left.
func (s *Service) investigable(ctx context.Context, callerID, id uuid.UUID, actorRole string) (sqlcgen.User, error) {
	u, err := s.repo.GetUserByID(ctx, id)
	if errors.Is(err, pgx.ErrNoRows) {
		return u, ErrNotFound
	}
	if err != nil {
		return u, err
	}
	return u, guardSanction(callerID, u, SanctionNote, actorRole)
}
