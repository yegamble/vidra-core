package admin

import (
	"context"
	"time"

	"github.com/google/uuid"

	"github.com/vidra/vidra-core/internal/moderation"
	"github.com/vidra/vidra-core/internal/pgconv"
	"github.com/vidra/vidra-core/internal/store/sqlcgen"
)

// What an account would get if automatic restrictions were switched on. Nothing
// applies them: this only says whom they would affect, so staff can judge the
// rules first.
const (
	// TierVeryStrong: comments hidden from others, uploads held, flagged to staff.
	TierVeryStrong = "very_strong"
	// TierModerate: uploads reviewed by staff until LapsesAt.
	TierModerate = "moderate"
	// TierWeak: a weak or lapsed match on an account that is also in trouble.
	// Uploads reviewed by staff.
	TierWeak = "weak"
)

const (
	// previewGraceDays without new trouble forgive a moderate match.
	previewGraceDays = 30
	// Trouble that makes a weak match count, within previewWindowDays: this many
	// different people reporting the account or its content, this many disliking
	// its videos while fewer like them, or a warning or suspension.
	previewWindowDays   = 90
	previewMinReporters = 3
	previewMinDislikes  = 10
	// A severe spammer: staff accepted spam reports from this many different people,
	// all filed within this many days.
	previewSpamReporters  = 3
	previewSpamWindowDays = 30
)

// PreviewedAccount is an account that would be restricted, with the banned or
// suspended account it matches best.
type PreviewedAccount struct {
	ID                    uuid.UUID
	Username, DisplayName string
	CreatedAt             time.Time
	Tier                  string
	// Held is the penalised account; HeldBanned is false for a suspension.
	HeldID       uuid.UUID
	HeldUsername string
	HeldBanned   bool
	// HeldSince is when that penalty began, HeldFirstSince when the first of an
	// unbroken run did: a suspension can be extended or turned into a ban.
	HeldSince, HeldFirstSince time.Time
	// Matches counts the penalised accounts it matches, Held included.
	Matches int64
	// Confirmed: staff decided they are one person. OpenedAfter: it was opened
	// after the first penalty. Shared lists the kinds of thing in common.
	Confirmed, OpenedAfter bool
	Shared                 []string
	Reporters, Dislikes    int64
	// WarnedAt is the latest warning, or the end of the latest suspension.
	WarnedAt *time.Time
	// LapsesAt is when a moderate match is forgiven; nil for the other tiers.
	LapsesAt *time.Time
}

// PreviewedSpammer is an account staff accepted enough spam reports about for a
// moderator to be asked to suspend it.
type PreviewedSpammer struct {
	ID                    uuid.UUID
	Username, DisplayName string
	CreatedAt             time.Time
	// Reporters are different people, a remote server being one.
	Reporters, Reports int64
	LastReportedAt     time.Time
}

// RestrictionPreview is whom automatic restrictions would affect right now.
type RestrictionPreview struct {
	// Held accounts are banned or suspended; Comparable of them have something
	// recorded to compare with.
	Held, Comparable int64
	// How many accounts each tier has, listed or not.
	VeryStrong, Moderate, Weak int64
	// Matches that would lead to nothing: Lapsed moderate ones, and Waiting weak ones.
	Lapsed, Waiting int64
	Accounts        []PreviewedAccount
	// SevereSpam counts the severe spammers, listed or not. They need no match, so
	// one can be in Accounts too.
	SevereSpam int64
	Spammers   []PreviewedSpammer
}

// PreviewRestrictions works out whom automatic restrictions would affect. It
// changes nothing, and never names or counts staff.
func (s *Service) PreviewRestrictions(ctx context.Context) (RestrictionPreview, error) {
	rows, err := s.repo.PreviewRestrictions(ctx, sqlcgen.PreviewRestrictionsParams{
		Few: linkFew, Crowd: linkCrowd, MaxAccounts: linkMaxAccounts, GraceDays: previewGraceDays,
		WindowDays: previewWindowDays, MinReporters: previewMinReporters, MinDislikes: previewMinDislikes,
	})
	if err != nil || len(rows) == 0 {
		return RestrictionPreview{}, err
	}
	t := rows[0]
	out := RestrictionPreview{Held: t.Held, Comparable: t.Comparable, VeryStrong: t.VeryStrong, Moderate: t.Moderate,
		Weak: t.Weak, Lapsed: t.Lapsed, Waiting: t.Waiting}
	for _, r := range rows {
		if !r.UserID.Valid {
			continue // totals only
		}
		a := PreviewedAccount{
			ID: r.UserID.Bytes, Username: r.Username, DisplayName: r.DisplayName, CreatedAt: r.CreatedAt.Time, Tier: r.Outcome,
			HeldID: r.HeldID.Bytes, HeldUsername: r.HeldUsername, HeldBanned: r.HeldBanned, HeldSince: r.HeldSince.Time, HeldFirstSince: r.HeldFirstSince.Time,
			Matches: r.Matches, Confirmed: r.Confirmed, OpenedAfter: r.OpenedAfter,
			Reporters: r.Reporters, Dislikes: r.Dislikes, WarnedAt: pgconv.TimeOrNil(r.WarnedAt),
		}
		if a.Tier == TierModerate {
			a.LapsesAt = pgconv.TimeOrNil(r.LapsesAt)
		}
		for _, k := range []struct {
			kind string
			has  bool
		}{{"device", r.Device}, {"address", r.Address}, {"network", r.Network}} {
			if k.has {
				a.Shared = append(a.Shared, k.kind)
			}
		}
		out.Accounts = append(out.Accounts, a)
	}
	spammers, err := s.repo.PreviewSevereSpammers(ctx, sqlcgen.PreviewSevereSpammersParams{
		SpamReason: moderation.ReasonSpam, WindowDays: previewSpamWindowDays, MinReporters: previewSpamReporters, MaxAccounts: linkMaxAccounts,
	})
	if err != nil {
		return RestrictionPreview{}, err
	}
	for _, r := range spammers {
		out.SevereSpam = r.Total
		out.Spammers = append(out.Spammers, PreviewedSpammer{ID: r.ID, Username: r.Username, DisplayName: r.DisplayName,
			CreatedAt: r.CreatedAt, Reporters: r.Reporters, Reports: r.Reports, LastReportedAt: r.LastReportedAt})
	}
	return out, nil
}
