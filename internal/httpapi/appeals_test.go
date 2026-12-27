package httpapi

import (
	"encoding/json"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/vidra/vidra-core/internal/mail"
	"github.com/vidra/vidra-core/internal/notification"
)

func mySanctions(t *testing.T, f *modFixture, tok string) []mySanctionView {
	t.Helper()
	rec := sendJSONAuth(f.env.srv, http.MethodGet, "/api/v1/me/sanctions", "", tok)
	var out mySanctionListResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil || rec.Code != 200 {
		t.Fatalf("my sanctions = %d %s", rec.Code, rec.Body.String())
	}
	return out.Sanctions
}

func appealQueue(t *testing.T, f *modFixture, tok, query string) []appealQueueView {
	t.Helper()
	rec := sendJSONAuth(f.env.srv, http.MethodGet, "/api/v1/admin/appeals"+query, "", tok)
	var out appealQueueResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil || rec.Code != 200 {
		t.Fatalf("queue = %d %s", rec.Code, rec.Body.String())
	}
	return out.Appeals
}

func (f *modFixture) post(tok, path, body string) int {
	return sendJSONAuth(f.env.srv, http.MethodPost, path, body, tok).Code
}

func TestWarningIsAcknowledgedAppealedAndWithdrawn(t *testing.T) {
	f := newModFixture(t)
	if got := sanction(f, f.mo, f.umaID, `{"kind":"warning","reason":"off topic","internal_note":"second time"}`); got != 204 {
		t.Fatalf("warn = %d", got)
	}
	if got := sanction(f, f.mo, f.umaID, `{"kind":"note","internal_note":"private thought"}`); got != 204 {
		t.Fatalf("note = %d", got)
	}
	raw := sendJSONAuth(f.env.srv, http.MethodGet, "/api/v1/me/sanctions", "", f.uma).Body.String()
	for _, secret := range []string{"second time", "private thought", "created_by", "decided_by", "internal_note"} {
		if strings.Contains(raw, secret) {
			t.Errorf("the holder's view carries %q: %s", secret, raw)
		}
	}
	mine := mySanctions(t, f, f.uma)
	if len(mine) != 1 || !mine[0].InForce || mine[0].Appeal != nil {
		t.Fatalf("mine = %+v", mine)
	}
	base := "/api/v1/me/sanctions/" + mine[0].ID
	for _, tc := range []struct {
		name, tok, path, body string
		want                  int
	}{
		{"someone else cannot acknowledge", f.mo2, base + "/acknowledge", "", 404},
		{"acknowledge", f.uma, base + "/acknowledge", "", 204},
		{"acknowledge again", f.uma, base + "/acknowledge", "", 204},
		{"someone else cannot appeal", f.mo2, base + "/appeal", `{"message":"let me"}`, 404},
		{"empty appeal", f.uma, base + "/appeal", `{"message":"  "}`, 422},
		{"too long", f.uma, base + "/appeal", `{"message":"` + strings.Repeat("a", 2001) + `"}`, 422},
		{"appeal", f.uma, base + "/appeal", `{"message":"it was on topic"}`, 204},
		{"only once", f.uma, base + "/appeal", `{"message":"please"}`, 409},
		{"a note cannot be appealed", f.uma, "/api/v1/me/sanctions/" + f.env.authRepo.sanctions[1].ID.String() + "/appeal", `{"message":"x"}`, 404},
	} {
		if got := f.post(tc.tok, tc.path, tc.body); got != tc.want {
			t.Errorf("%s = %d, want %d", tc.name, got, tc.want)
		}
	}
	q := appealQueue(t, f, f.mo, "")
	if len(q) != 1 || q[0].Message != "it was on topic" || q[0].Username != "uma" || q[0].Kind != "warning" {
		t.Fatalf("queue = %+v", q)
	}
	decide := "/api/v1/admin/appeals/" + q[0].ID + "/decision"
	for _, tc := range []struct {
		name, tok, body string
		want            int
	}{
		{"a user cannot decide", f.uma, `{"decision":"accept"}`, 403},
		{"unknown decision", f.mo, `{"decision":"maybe"}`, 422},
		{"accept", f.mo, `{"decision":"accept","reply":"fair point"}`, 204},
		{"decided once", f.ada, `{"decision":"decline"}`, 409},
	} {
		if got := f.post(tc.tok, decide, tc.body); got != tc.want {
			t.Errorf("%s = %d, want %d", tc.name, got, tc.want)
		}
	}
	if got := f.post(f.mo, "/api/v1/admin/appeals/"+uuid.NewString()+"/decision", `{"decision":"accept"}`); got != 404 {
		t.Errorf("unknown appeal = %d", got)
	}
	mine = mySanctions(t, f, f.uma)
	if mine[0].InForce || mine[0].AcknowledgedAt == nil || mine[0].Appeal == nil || mine[0].Appeal.Status != "accepted" || mine[0].Appeal.Reply != "fair point" {
		t.Errorf("after accept = %+v appeal=%+v", mine[0], mine[0].Appeal)
	}
	if len(appealQueue(t, f, f.mo, "")) != 0 || len(appealQueue(t, f, f.mo, "?status=all")) != 1 {
		t.Error("a decided appeal must leave the waiting queue and stay in the full list")
	}
	if logs := f.env.logs.String(); strings.Contains(logs, "on topic") || strings.Contains(logs, "fair point") {
		t.Error("appeal prose reached the log")
	}
}

// Accepting must give access back; declining must not.
func TestAppealDecisionControlsAccess(t *testing.T) {
	const login = `{"email":"uma@example.test","password":"supersecret"}`
	for _, tc := range []struct {
		name, body, decision string
		want                 int
	}{
		{"suspension accepted", `{"kind":"suspension","reason":"r","duration_seconds":3600}`, "accept", 200},
		{"hidden suspension accepted", `{"kind":"suspension","reason":"r","duration_seconds":3600,"hide_content":true}`, "accept", 200},
		{"ban accepted", `{"kind":"ban","reason":"r"}`, "accept", 200},
		{"suspension declined", `{"kind":"suspension","reason":"r","duration_seconds":3600}`, "decline", 403},
		{"ban declined", `{"kind":"ban","reason":"r"}`, "decline", 403},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newModFixture(t)
			if got := sanction(f, f.ada, f.umaID, tc.body); got != 204 {
				t.Fatalf("sanction = %d", got)
			}
			if _, err := f.env.srv.adminsvc.Appeal(t.Context(), uuid.MustParse(f.umaID), f.env.authRepo.sanctions[0].ID, "sorry"); err != nil {
				t.Fatalf("appeal: %v", err)
			}
			q := appealQueue(t, f, f.mo, "")
			if len(q) != 1 {
				t.Fatalf("queue = %+v", q)
			}
			if got := f.post(f.mo, "/api/v1/admin/appeals/"+q[0].ID+"/decision", `{"decision":"`+tc.decision+`"}`); got != 204 {
				t.Fatalf("decide = %d", got)
			}
			if got := f.post("", "/api/v1/auth/login", login); got != tc.want {
				t.Errorf("login = %d, want %d", got, tc.want)
			}
			hist := sendJSONAuth(f.env.srv, http.MethodGet, "/api/v1/admin/users/"+f.umaID+"/sanctions", "", f.mo)
			if hist.Code != 200 {
				t.Errorf("history = %d", hist.Code)
			}
		})
	}
}

// Ending the action any other way settles its appeal: staff must not be able to
// "accept" it into undoing a later ban.
func TestAppealClosesWithItsSanction(t *testing.T) {
	f := newModFixture(t)
	sanction(f, f.ada, f.umaID, `{"kind":"suspension","reason":"r","duration_seconds":3600}`)
	if _, err := f.env.srv.adminsvc.Appeal(t.Context(), uuid.MustParse(f.umaID), f.env.authRepo.sanctions[0].ID, "sorry"); err != nil {
		t.Fatal(err)
	}
	id := appealQueue(t, f, f.ada, "")[0].ID
	sanction(f, f.ada, f.umaID, `{"kind":"ban","reason":"worse"}`)
	if len(appealQueue(t, f, f.ada, "")) != 0 {
		t.Error("a settled appeal still waits")
	}
	if all := appealQueue(t, f, f.ada, "?status=all"); len(all) != 1 || all[0].Status != "closed" {
		t.Errorf("all = %+v", all)
	}
	if got := f.post(f.ada, "/api/v1/admin/appeals/"+id+"/decision", `{"decision":"accept"}`); got != 409 {
		t.Errorf("accept = %d, want 409", got)
	}
	if u := f.env.authRepo.users["uma@example.test"]; u.IsActive {
		t.Error("the ban was undone through an old appeal")
	}
}

// A warned moderator's appeal is for admins: colleagues neither see nor decide it.
func TestStaffAppealsAreAdminOnly(t *testing.T) {
	f := newModFixture(t)
	sanction(f, f.ada, f.moID, `{"kind":"warning","reason":"tone"}`)
	base := "/api/v1/me/sanctions/" + mySanctions(t, f, f.mo)[0].ID
	if got := f.post(f.mo, base+"/appeal", `{"message":"hm"}`); got != 204 {
		t.Fatalf("appeal = %d", got)
	}
	if n := len(appealQueue(t, f, f.mo2, "?status=all")) + len(appealQueue(t, f, f.mo, "")); n != 0 {
		t.Errorf("moderators see %d staff appeals", n)
	}
	id := appealQueue(t, f, f.ada, "")[0].ID
	for _, tok := range []string{f.mo, f.mo2} {
		if got := f.post(tok, "/api/v1/admin/appeals/"+id+"/decision", `{"decision":"accept"}`); got != 403 {
			t.Errorf("moderator decides = %d, want 403", got)
		}
	}
	if got := f.post(f.ada, "/api/v1/admin/appeals/"+id+"/decision", `{"decision":"accept"}`); got != 204 {
		t.Errorf("admin decides = %d", got)
	}
}

// Everyone who should hear about an appeal does, and it leaves an audit trail.
func TestAppealTellsPeopleAndIsAudited(t *testing.T) {
	f := newModFixture(t)
	told := &notifFakeRepo{}
	f.env.srv.notifsvc = notification.NewService(told)
	sanction(f, f.mo, f.umaID, `{"kind":"warning","reason":"r"}`)
	if got := f.post(f.uma, "/api/v1/me/sanctions/"+mySanctions(t, f, f.uma)[0].ID+"/appeal", `{"message":"m"}`); got != 204 {
		t.Fatalf("appeal = %d", got)
	}
	id := appealQueue(t, f, f.mo, "")[0].ID
	if got := f.post(f.mo, "/api/v1/admin/appeals/"+id+"/decision", `{"decision":"decline","reply":"it stands"}`); got != 204 {
		t.Fatalf("decide = %d", got)
	}
	if want := []string{"new:" + id, "decided:" + id}; !slices.Equal(told.appealsTold, want) {
		t.Errorf("notified %v, want %v", told.appealsTold, want)
	}
	if want := (mail.AppealNotice{Kind: "warning", Reply: "it stands"}); len(f.mailer.appealAnswers) != 1 || f.mailer.appealAnswers[0] != want {
		t.Errorf("mailed %+v, want one %+v", f.mailer.appealAnswers, want)
	}
	events := auditEvents(t, f.env.logs)
	for _, action := range []string{"account.appeal", "admin.appeal.decide"} {
		if findAudit(events, action, "success") == nil {
			t.Errorf("no %s audit event", action)
		}
	}
}

// A ban lifted by a version that kept no history leaves its row open. Accepting
// an appeal against that row must not reopen an account its owner then closed.
func TestAcceptingAStaleBanLeavesAClosedAccountClosed(t *testing.T) {
	f := newModFixture(t)
	repo, uma := f.env.authRepo, uuid.MustParse(f.umaID)
	sanction(f, f.ada, f.umaID, `{"kind":"ban","reason":"r"}`)
	if _, err := f.env.srv.adminsvc.Appeal(t.Context(), uma, repo.sanctions[0].ID, "m"); err != nil {
		t.Fatal(err)
	}
	_ = repo.DeleteUserBan(t.Context(), uma)
	repo.selfDeactivated = map[uuid.UUID]bool{uma: true}
	id := appealQueue(t, f, f.mo, "")[0].ID
	if got := f.post(f.mo, "/api/v1/admin/appeals/"+id+"/decision", `{"decision":"accept"}`); got != 204 {
		t.Fatalf("decide = %d", got)
	}
	if repo.users["uma@example.test"].IsActive {
		t.Error("the owner's closed account was reopened")
	}
}

// The same stale row must not become a way around a newer ban.
func TestANewBanClosesAnAppealAgainstAStaleOne(t *testing.T) {
	for name, ban := range map[string]func(*modFixture) int{
		"sanction route": func(f *modFixture) int { return sanction(f, f.ada, f.umaID, `{"kind":"ban","reason":"again"}`) },
		"account edit": func(f *modFixture) int {
			return patchUser(f.env, f.ada, f.umaID, `{"is_active":false,"ban_reason":"again"}`).Code
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := newModFixture(t)
			uma := uuid.MustParse(f.umaID)
			sanction(f, f.ada, f.umaID, `{"kind":"ban","reason":"r"}`)
			if _, err := f.env.srv.adminsvc.Appeal(t.Context(), uma, f.env.authRepo.sanctions[0].ID, "m"); err != nil {
				t.Fatal(err)
			}
			id := appealQueue(t, f, f.ada, "")[0].ID
			_ = f.env.authRepo.DeleteUserBan(t.Context(), uma)
			if got := ban(f); got >= 300 {
				t.Fatalf("second ban = %d", got)
			}
			if got := f.post(f.ada, "/api/v1/admin/appeals/"+id+"/decision", `{"decision":"accept"}`); got != 409 {
				t.Errorf("accept = %d, want 409", got)
			}
			if f.env.authRepo.users["uma@example.test"].IsActive {
				t.Error("the newer ban was undone")
			}
		})
	}
}

func TestAppealDecisionRefusals(t *testing.T) {
	f := newModFixture(t)
	appeal := func(id, body string) string {
		t.Helper()
		sanction(f, f.ada, id, body)
		rows := f.env.authRepo.sanctions
		if _, err := f.env.srv.adminsvc.Appeal(t.Context(), uuid.MustParse(id), rows[len(rows)-1].ID, "m"); err != nil {
			t.Fatal(err)
		}
		return "/api/v1/admin/appeals/" + f.env.authRepo.appeals[len(f.env.authRepo.appeals)-1].ID.String() + "/decision"
	}
	const accept = `{"decision":"accept"}`
	// A warned moderator who has since become an administrator.
	own := appeal(f.moID, `{"kind":"warning","reason":"r"}`)
	if got := f.post(f.mo2, own, accept); got != 403 {
		t.Errorf("colleague = %d, want 403", got)
	}
	if findAudit(auditEvents(t, f.env.logs), "admin.appeal.decide", "failure") == nil {
		t.Error("a refused decision left no audit event")
	}
	if rec := patchUser(f.env, f.owner, f.moID, `{"role":"admin"}`); rec.Code != 200 {
		t.Fatalf("promote = %d", rec.Code)
	}
	if got := f.post(loginToken(t, f.env.srv, "mod@example.test", "supersecret"), own, accept); got != 422 {
		t.Errorf("own appeal = %d, want 422", got)
	}
	// Deleted while the decision waited for the account's row.
	gone := appeal(f.umaID, `{"kind":"warning","reason":"r"}`)
	u := f.env.authRepo.users["uma@example.test"]
	u.DeletedAt = pgtype.Timestamptz{Time: time.Now(), Valid: true}
	f.env.authRepo.users["uma@example.test"] = u
	if got := f.post(f.ada, gone, accept); got != 422 {
		t.Errorf("deleted account = %d, want 422", got)
	}
}
