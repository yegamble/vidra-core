package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/vidra/vidra-core/internal/audit"
	"github.com/vidra/vidra-core/internal/observability"
	"github.com/vidra/vidra-core/internal/store/sqlcgen"
)

// linkFakes is what the investigation reads; the SQL behind it is proven in
// internal/store.
type linkFakes struct {
	devices []sqlcgen.ListKnownDevicesRow
	counts  sqlcgen.CountAccountFingerprintsRow
	linked  []sqlcgen.ListLinkedAccountsRow
	asked   sqlcgen.ListLinkedAccountsParams
	counted sqlcgen.CountAccountFingerprintsParams
	gone    bool
	reviews []sqlcgen.ReviewAccountLinkParams
	cleared []sqlcgen.ClearAccountLinkReviewParams
	// see admin_restriction_preview_test.go
	preview   []sqlcgen.PreviewRestrictionsRow
	previewed sqlcgen.PreviewRestrictionsParams
	spammers  []sqlcgen.PreviewSevereSpammersRow
	spamAsked sqlcgen.PreviewSevereSpammersParams
	upheld    []sqlcgen.ListUpheldReportsRow
	recent    sqlcgen.CountRecentReportersParams
}

func (f *authFakeRepo) ListUpheldReports(context.Context, sqlcgen.ListUpheldReportsParams) ([]sqlcgen.ListUpheldReportsRow, error) {
	return f.links.upheld, nil
}

func (f *authFakeRepo) CountRecentReporters(_ context.Context, a sqlcgen.CountRecentReportersParams) (int64, error) {
	f.links.recent = a
	return 3, nil
}

func (f *authFakeRepo) ListKnownDevices(context.Context, uuid.UUID) ([]sqlcgen.ListKnownDevicesRow, error) {
	return f.links.devices, nil
}

func (f *authFakeRepo) CountAccountFingerprints(_ context.Context, a sqlcgen.CountAccountFingerprintsParams) (sqlcgen.CountAccountFingerprintsRow, error) {
	f.links.counted = a
	return f.links.counts, nil
}

func (f *authFakeRepo) ListLinkedAccounts(_ context.Context, a sqlcgen.ListLinkedAccountsParams) ([]sqlcgen.ListLinkedAccountsRow, error) {
	f.links.asked = a
	return f.links.linked, nil
}

func (f *authFakeRepo) ReviewAccountLink(_ context.Context, a sqlcgen.ReviewAccountLinkParams) (int64, error) {
	if f.links.gone {
		return 0, nil
	}
	f.links.reviews = append(f.links.reviews, a)
	return 1, nil
}

func (f *authFakeRepo) ClearAccountLinkReview(_ context.Context, a sqlcgen.ClearAccountLinkReviewParams) error {
	f.links.cleared = append(f.links.cleared, a)
	return nil
}

type failingAudit struct{ httpAuditFakeRepo }

func (*failingAudit) InsertAuditLog(context.Context, sqlcgen.InsertAuditLogParams) error {
	return errors.New("down")
}

func investigate(f *modFixture, tok, id string) (int, string) {
	rec := sendJSONAuth(f.env.srv, http.MethodGet, "/api/v1/admin/users/"+id+"/investigation", "", tok)
	return rec.Code, rec.Body.String()
}

func TestInvestigateAccount(t *testing.T) {
	f := newModFixture(t)
	links := &f.env.authRepo.links
	vic, verdict, by := uuid.MustParse(f.vicID), "confirmed", "ada"
	now := time.Now()
	links.devices = []sqlcgen.ListKnownDevicesRow{{DeviceHash: "secret-hash", Label: "Chrome on macOS", FirstSeenAt: now, LastSeenAt: now}}
	links.counts = sqlcgen.CountAccountFingerprintsRow{Recorded: 4, TooCommon: 1}
	row := sqlcgen.ListLinkedAccountsRow{ID: vic, Username: "vic", Role: "user", IsActive: true, Weight: 3, Total: 2,
		Kind: "device", Shared: 1, Accounts: 2, Seen: now, OtherSeen: now}
	second := row
	second.Kind, second.Shared = "network", 3
	// Only a review is left of this one.
	reviewed := sqlcgen.ListLinkedAccountsRow{ID: uuid.New(), Username: "old", Role: "user", Total: 2, Verdict: &verdict, DecidedBy: &by}
	links.linked = []sqlcgen.ListLinkedAccountsRow{row, second, reviewed}

	// The second went with the video it was about.
	links.upheld = []sqlcgen.ListUpheldReportsRow{
		{ReportID: vic, ReportExists: true, TargetType: "comment", Reasons: []string{"spam"}, ReportedAt: now, UpheldAt: now, Total: 7},
		{TargetType: "video", Reasons: []string{}, ReportedAt: now, UpheldAt: now, Total: 7},
	}

	code, body := investigate(f, f.mo, f.umaID)
	if code != 200 {
		t.Fatalf("investigate = %d %s", code, body)
	}
	var got investigationResponse
	if err := json.Unmarshal([]byte(body), &got); err != nil {
		t.Fatal(err)
	}
	if got.Account.Username != "uma" || got.RecordedCount != 4 || got.TooCommonCount != 1 || got.LinkedTotal != 2 || len(got.Devices) != 1 || len(got.Linked) != 2 {
		t.Fatalf("got %s", body)
	}
	if l := got.Linked[0]; l.Strength == nil || *l.Strength != "strong" || len(l.Evidence) != 2 || l.Evidence[1].SharedCount != 3 || l.Review != nil {
		t.Errorf("first link = %+v", l)
	}
	if l := got.Linked[1]; l.Strength != nil || l.Evidence == nil || len(l.Evidence) != 0 || l.Review == nil || l.Review.Verdict != "confirmed" || *l.Review.DecidedBy != "ada" {
		t.Errorf("reviewed link = %+v", l)
	}
	if u := got.UpheldReports; len(u) != 2 || got.UpheldReportTotal != 7 || u[0].ReportID != f.vicID || !u[0].Exists || u[0].Reasons[0] != "spam" || u[1].Exists {
		t.Errorf("upheld = %+v", u)
	}
	if got.RecentReporterCount != 3 || links.recent.WindowDays != 90 || links.recent.UserID.String() != f.umaID {
		t.Errorf("recent reporters = %d, asked %+v", got.RecentReporterCount, links.recent)
	}
	for _, leak := range []string{"secret-hash", "digest", "@example.test", `"email"`} {
		if strings.Contains(body, leak) {
			t.Errorf("response carries %q: %s", leak, body)
		}
	}
	// The web page repeats the crowd limit in words.
	if links.asked.Crowd != 50 || links.counted.Crowd != 50 || links.asked.Few != 5 {
		t.Errorf("limits = %+v", links.asked)
	}
	// A moderator is not shown staff; an admin is.
	if got.IncludesStaff || links.asked.IncludeStaff || links.counted.IncludeStaff || links.asked.UserID.String() != f.umaID {
		t.Errorf("moderator asked %+v", links.asked)
	}
	if code, _ := investigate(f, f.ada, f.umaID); code != 200 || !links.asked.IncludeStaff || !links.counted.IncludeStaff {
		t.Errorf("admin = %d, asked %+v", code, links.asked)
	}
	ev := findAudit(auditEvents(t, f.env.logs), observability.ActionAdminUserInvestigate, "success")
	if ev == nil || !strings.Contains(ev["reason"].(string), "target="+f.umaID) {
		t.Errorf("lookup not recorded: %v", ev)
	}
}

func TestInvestigatePermissions(t *testing.T) {
	f := newModFixture(t)
	for _, tc := range []struct {
		name, tok, target string
		want              int
	}{
		{"nobody", "", f.vicID, 401},
		{"user", f.uma, f.vicID, 403},
		{"moderator on staff", f.mo, f.mo2ID, 403},
		{"moderator on themselves", f.mo, f.moID, 403},
		{"admin on staff", f.ada, f.moID, 200},
		{"unknown", f.ada, uuid.NewString(), 404},
		{"malformed", f.ada, "nope", 404},
	} {
		if got, body := investigate(f, tc.tok, tc.target); got != tc.want {
			t.Errorf("%s = %d, want %d: %s", tc.name, got, tc.want, body)
		}
	}
}

// The lookup is the sensitive act: unrecorded, it must not answer.
func TestInvestigateNeedsTheAuditLog(t *testing.T) {
	f := newModFixture(t)
	f.env.srv.auditLog = audit.NewService(&failingAudit{})
	f.env.authRepo.links.linked = []sqlcgen.ListLinkedAccountsRow{{ID: uuid.New(), Username: "hidden-link", Total: 1}}
	for range 2 {
		if code, body := investigate(f, f.ada, f.umaID); code != 503 || strings.Contains(body, "hidden-link") {
			t.Fatalf("unrecorded lookup = %d %s", code, body)
		}
		f.env.srv.auditLog = nil // and with no log wired at all
	}
}

func TestReviewAccountLink(t *testing.T) {
	f := newModFixture(t)
	const confirm = `{"verdict":"confirmed"}`
	for _, tc := range []struct {
		name, tok, method, a, b, body string
		want                          int
	}{
		{"user", f.uma, http.MethodPut, f.umaID, f.vicID, confirm, 403},
		{"moderator, second is staff", f.mo, http.MethodPut, f.umaID, f.mo2ID, confirm, 403},
		{"moderator, first is staff", f.mo, http.MethodDelete, f.mo2ID, f.umaID, "", 403},
		{"same account", f.ada, http.MethodPut, f.umaID, f.umaID, confirm, 422},
		{"unknown verdict", f.ada, http.MethodPut, f.umaID, f.vicID, `{"verdict":"maybe"}`, 422},
		{"unknown account", f.ada, http.MethodPut, f.umaID, uuid.NewString(), confirm, 404},
		{"moderator", f.mo, http.MethodPut, f.umaID, f.vicID, confirm, 204},
		{"admin withdraws", f.ada, http.MethodDelete, f.umaID, f.vicID, "", 204},
	} {
		rec := sendJSONAuth(f.env.srv, tc.method, "/api/v1/admin/users/"+tc.a+"/links/"+tc.b, tc.body, tc.tok)
		if rec.Code != tc.want {
			t.Errorf("%s = %d, want %d: %s", tc.name, rec.Code, tc.want, rec.Body.String())
		}
	}
	links := f.env.authRepo.links
	if len(links.reviews) != 1 || links.reviews[0].Verdict != "confirmed" || links.reviews[0].DecidedBy.String() != f.moID || len(links.cleared) != 1 {
		t.Errorf("written: %+v %+v", links.reviews, links.cleared)
	}
	// A refusal names the account it is about, here the second one.
	ev := findAudit(auditEvents(t, f.env.logs), observability.ActionAdminUserLinkReview, "failure")
	if ev == nil || !strings.Contains(ev["reason"].(string), "target="+f.mo2ID) {
		t.Errorf("refusal not recorded: %v", ev)
	}
	ev = findAudit(auditEvents(t, f.env.logs), observability.ActionAdminUserLinkReview, "success")
	if ev == nil || !strings.Contains(ev["reason"].(string), "other="+f.vicID+" verdict=confirmed") {
		t.Errorf("decision not recorded: %v", ev)
	}
	// Deleted between the check and the write.
	f.env.authRepo.links.gone = true
	if rec := sendJSONAuth(f.env.srv, http.MethodPut, "/api/v1/admin/users/"+f.umaID+"/links/"+f.vicID, confirm, f.ada); rec.Code != 422 {
		t.Errorf("deleted meanwhile = %d", rec.Code)
	}
	// The account looked up shows its own ban.
	if got := sanction(f, f.ada, f.vicID, `{"kind":"ban","reason":"spam"}`); got != 204 {
		t.Fatalf("ban = %d", got)
	}
	if _, body := investigate(f, f.ada, f.vicID); !strings.Contains(body, `"is_active":false`) || strings.Contains(body, `"banned_at":null`) {
		t.Errorf("banned account = %s", body)
	}
}
