package httpapi

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/vidra/vidra-core/internal/audit"
	"github.com/vidra/vidra-core/internal/observability"
	"github.com/vidra/vidra-core/internal/store/sqlcgen"
)

func (f *authFakeRepo) PreviewRestrictions(_ context.Context, a sqlcgen.PreviewRestrictionsParams) ([]sqlcgen.PreviewRestrictionsRow, error) {
	f.links.previewed = a
	return f.links.preview, nil
}

func (f *authFakeRepo) PreviewSevereSpammers(_ context.Context, a sqlcgen.PreviewSevereSpammersParams) ([]sqlcgen.PreviewSevereSpammersRow, error) {
	f.links.spamAsked = a
	return f.links.spammers, nil
}

func previewRestrictions(f *modFixture, tok string) (int, string) {
	rec := sendJSONAuth(f.env.srv, http.MethodGet, "/api/v1/admin/restriction-preview", "", tok)
	return rec.Code, rec.Body.String()
}

func TestPreviewRestrictions(t *testing.T) {
	f := newModFixture(t)
	links := &f.env.authRepo.links
	at := func(ts time.Time) pgtype.Timestamptz { return pgtype.Timestamptz{Time: ts, Valid: true} }
	id := func() pgtype.UUID { return pgtype.UUID{Bytes: uuid.New(), Valid: true} }
	now := time.Now()
	strong := sqlcgen.PreviewRestrictionsRow{Held: 5, Comparable: 4, VeryStrong: 1, Moderate: 1, Lapsed: 2, Waiting: 7,
		UserID: id(), Username: "again", CreatedAt: at(now), Outcome: "very_strong", HeldID: id(), HeldUsername: "gone", HeldBanned: true,
		HeldSince: at(now), HeldFirstSince: at(now.Add(-time.Hour)), Matches: 2, OpenedAfter: true, Device: true, Network: true, LapsesAt: at(now)}
	moderate := strong
	moderate.Outcome, moderate.HeldBanned, moderate.Device, moderate.Network, moderate.Confirmed = "moderate", false, false, false, true
	links.preview = []sqlcgen.PreviewRestrictionsRow{strong, moderate}
	links.spammers = []sqlcgen.PreviewSevereSpammersRow{{ID: uuid.New(), Username: "buy", CreatedAt: now, Reporters: 3, Reports: 4, LastReportedAt: now, Total: 120}}

	for _, tok := range []string{f.mo, f.ada} {
		code, body := previewRestrictions(f, tok)
		var got restrictionPreviewResponse
		if err := json.Unmarshal([]byte(body), &got); code != 200 || err != nil {
			t.Fatalf("preview = %d %s", code, body)
		}
		if got.PenalisedCount != 5 || got.ComparableCount != 4 || got.LapsedCount != 2 || got.WaitingCount != 7 || len(got.Accounts) != 2 {
			t.Fatalf("got %s", body)
		}
		if a := got.Accounts[0]; a.Match.Penalty != "ban" || a.Match.Since.Sub(a.Match.FirstAt) != time.Hour || strings.Join(a.Shared, ",") != "device,network" || a.LapsesAt != nil || a.WarnedAt != nil || a.MatchCount != 2 {
			t.Errorf("very strong = %+v", a)
		}
		if a := got.Accounts[1]; a.Match.Penalty != "suspension" || a.Shared == nil || len(a.Shared) != 0 || a.LapsesAt == nil || !a.Confirmed {
			t.Errorf("moderate = %+v", a)
		}
	}
	_, body := previewRestrictions(f, f.mo)
	var got restrictionPreviewResponse
	_ = json.Unmarshal([]byte(body), &got)
	if got.SevereSpamCount != 120 || len(got.Spammers) != 1 || got.Spammers[0].Username != "buy" || got.Spammers[0].Reporters != 3 || got.Spammers[0].Reports != 4 || got.Spammers[0].LastReportedAt.IsZero() {
		t.Errorf("spammers = %s", body)
	}
	// The web page repeats these limits in words.
	if want := (sqlcgen.PreviewSevereSpammersParams{SpamReason: "spamOrMisleading", WindowDays: 30, MinReporters: 3, MaxAccounts: 100}); links.spamAsked != want {
		t.Errorf("spam limits = %+v", links.spamAsked)
	}
	want := sqlcgen.PreviewRestrictionsParams{MaxAccounts: 100, Crowd: 50, Few: 5, WindowDays: 90, GraceDays: 30, MinReporters: 3, MinDislikes: 10}
	if links.previewed != want {
		t.Errorf("limits = %+v", links.previewed)
	}
	if ev := findAudit(auditEvents(t, f.env.logs), observability.ActionAdminRestrictionPreview, "success"); ev == nil || ev["reason"] != "listed=2 spam=1" {
		t.Errorf("lookup not recorded: %v", ev)
	}

	// Nobody to list still answers with the totals.
	links.preview, links.spammers = []sqlcgen.PreviewRestrictionsRow{{Held: 3, Waiting: 1}}, nil
	if code, body := previewRestrictions(f, f.mo); code != 200 || !strings.Contains(body, `"accounts":[]`) || !strings.Contains(body, `"severe_spam_accounts":[]`) || !strings.Contains(body, `"penalised_count":3`) {
		t.Errorf("empty = %d %s", code, body)
	}
	for tok, want := range map[string]int{"": 401, f.uma: 403} {
		if code, _ := previewRestrictions(f, tok); code != want {
			t.Errorf("status = %d, want %d", code, want)
		}
	}
}

func TestPreviewRestrictionsNeedsTheAuditLog(t *testing.T) {
	f := newModFixture(t)
	f.env.authRepo.links.preview = []sqlcgen.PreviewRestrictionsRow{{UserID: pgtype.UUID{Valid: true}, Username: "hidden-link"}}
	for _, log := range []*audit.Service{nil, audit.NewService(&failingAudit{})} {
		f.env.srv.auditLog = log
		if code, body := previewRestrictions(f, f.ada); code != 503 || strings.Contains(body, "hidden-link") {
			t.Errorf("unrecorded = %d %s", code, body)
		}
	}
}
