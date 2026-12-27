package httpapi

import (
	"errors"
	"net/http"
	"strings"
	"testing"

	"github.com/vidra/vidra-core/internal/notification"
)

func sanction(f *modFixture, tok, id, body string) int {
	return sendJSONAuth(f.env.srv, http.MethodPost, "/api/v1/admin/users/"+id+"/sanctions", body, tok).Code
}

func TestSanctionPermissionsAndValidation(t *testing.T) {
	f := newModFixture(t)
	ownerID := userIDByName(t, adminUsers(t, f.env.srv, "", f.owner).Users, "mona")
	const warn = `{"kind":"warning","reason":"spam"}`
	for _, tc := range []struct {
		name, tok, target, body string
		want                    int
	}{
		{"user cannot", f.uma, f.vicID, warn, 403},
		{"moderator warns user", f.mo, f.vicID, warn, 204},
		{"moderator notes user", f.mo, f.vicID, `{"kind":"note","internal_note":"watch"}`, 204},
		{"moderator cannot touch moderator", f.mo, f.mo2ID, warn, 403},
		{"moderator cannot touch self", f.mo, f.moID, warn, 403},
		{"admin cannot sanction owner", f.ada, ownerID, warn, 422},
		{"admin cannot sanction admin", f.owner, f.adaID, warn, 422},
		{"admin cannot sanction self", f.ada, f.adaID, warn, 422},
		{"unknown kind", f.ada, f.vicID, `{"kind":"shame","reason":"x"}`, 422},
		{"reason required", f.ada, f.vicID, `{"kind":"ban"}`, 422},
		{"duration required", f.ada, f.vicID, `{"kind":"suspension","reason":"x"}`, 422},
		{"too short", f.ada, f.vicID, `{"kind":"suspension","reason":"x","duration_seconds":3599}`, 422},
		{"overflowing", f.ada, f.vicID, `{"kind":"suspension","reason":"x","duration_seconds":9223372036854775807}`, 422},
		{"duration on a ban", f.ada, f.vicID, `{"kind":"ban","reason":"x","duration_seconds":3600}`, 422},
		{"unknown account", f.ada, "00000000-0000-4000-8000-000000000001", warn, 404},
	} {
		if got := sanction(f, tc.tok, tc.target, tc.body); got != tc.want {
			t.Errorf("%s = %d, want %d", tc.name, got, tc.want)
		}
	}
}

func TestSuspensionLocksOutTellsWhyAndLifts(t *testing.T) {
	f := newModFixture(t)
	const login = `{"email":"uma@example.test","password":"supersecret"}`
	if got := sanction(f, f.mo, f.umaID, `{"kind":"suspension","reason":"cool off","internal_note":"third time","duration_seconds":3600}`); got != 204 {
		t.Fatalf("suspend = %d", got)
	}
	rec := sendJSONAuth(f.env.srv, http.MethodPost, "/api/v1/auth/login", login, "")
	body := rec.Body.String()
	if rec.Code != 403 || !strings.Contains(body, `"account_suspended"`) || !strings.Contains(body, "suspended_until") || !strings.Contains(body, "cool off") {
		t.Fatalf("login = %d %s", rec.Code, body)
	}
	if strings.Contains(body, "third time") {
		t.Fatal("the staff-only note reached the account holder")
	}
	wrong := sendJSONAuth(f.env.srv, http.MethodPost, "/api/v1/auth/login", `{"email":"uma@example.test","password":"wrong-password"}`, "")
	if wrong.Code != 401 || strings.Contains(wrong.Body.String(), "suspend") {
		t.Fatalf("wrong password = %d %s; must not reveal the suspension", wrong.Code, wrong.Body.String())
	}
	if rec := sendJSONAuth(f.env.srv, http.MethodGet, "/api/v1/auth/me", "", f.uma); rec.Code != 401 {
		t.Errorf("old session = %d, want 401", rec.Code)
	}
	if strings.Contains(f.env.logs.String(), "cool off") || strings.Contains(f.env.logs.String(), "third time") {
		t.Error("sanction prose reached the log")
	}
	lift := func() int {
		return sendJSONAuth(f.env.srv, http.MethodDelete, "/api/v1/admin/users/"+f.umaID+"/suspension", "", f.mo).Code
	}
	if got := lift(); got != 204 {
		t.Fatalf("lift = %d", got)
	}
	if got := lift(); got != 409 {
		t.Errorf("second lift = %d, want 409", got)
	}
	if rec := sendJSONAuth(f.env.srv, http.MethodPost, "/api/v1/auth/login", login, ""); rec.Code != 200 {
		t.Errorf("login after lift = %d", rec.Code)
	}
}

func TestBanReplacesASuspensionAndCannotRepeat(t *testing.T) {
	f := newModFixture(t)
	for i, tc := range []struct {
		body string
		want int
	}{
		{`{"kind":"suspension","reason":"a","duration_seconds":3600,"hide_content":true}`, 204},
		{`{"kind":"suspension","reason":"longer","duration_seconds":7200,"hide_content":true}`, 204},
		{`{"kind":"ban","reason":"b"}`, 204},
		{`{"kind":"ban","reason":"again"}`, 409},
		{`{"kind":"suspension","reason":"c","duration_seconds":3600}`, 409},
	} {
		if got := sanction(f, f.ada, f.umaID, tc.body); got != tc.want {
			t.Fatalf("step %d = %d, want %d", i, got, tc.want)
		}
	}
	rec := sendJSONAuth(f.env.srv, http.MethodGet, "/api/v1/admin/users/"+f.umaID+"/sanctions", "", f.mo)
	if rec.Code != 200 || strings.Count(rec.Body.String(), `"kind":`) != 3 {
		t.Fatalf("history = %d %s", rec.Code, rec.Body.String())
	}
	if rec := patchUser(f.env, f.mo, f.umaID, `{"is_active":true}`); rec.Code != 200 {
		t.Fatalf("unban = %d", rec.Code)
	}
}

// Notes are about people, including staff: a moderator must not read their own
// file or a colleague's.
func TestModeratorCannotReadStaffHistory(t *testing.T) {
	f := newModFixture(t)
	if got := sanction(f, f.owner, f.moID, `{"kind":"note","internal_note":"watch this one"}`); got != 204 {
		t.Fatalf("note = %d", got)
	}
	for id, want := range map[string]int{f.moID: 403, f.mo2ID: 403, f.adaID: 403, f.umaID: 200} {
		rec := sendJSONAuth(f.env.srv, http.MethodGet, "/api/v1/admin/users/"+id+"/sanctions", "", f.mo)
		if rec.Code != want || strings.Contains(rec.Body.String(), "watch this one") {
			t.Errorf("moderator reads %s = %d, want %d; body=%s", id, rec.Code, want, rec.Body.String())
		}
	}
}

// A suspended account must not become the administrator that lets the last
// usable one leave.
func TestSuspendedAccountCannotBePromoted(t *testing.T) {
	f := newModFixture(t)
	if got := sanction(f, f.ada, f.umaID, `{"kind":"suspension","reason":"x","duration_seconds":3600}`); got != 204 {
		t.Fatalf("suspend = %d", got)
	}
	if rec := patchUser(f.env, f.ada, f.umaID, `{"role":"admin"}`); rec.Code != 422 {
		t.Fatalf("promotion = %d, want 422", rec.Code)
	}
	if rec := patchUser(f.env, f.ada, f.umaID, `{"is_active":true}`); rec.Code != 200 {
		t.Fatalf("reactivate = %d", rec.Code)
	}
	if rec := patchUser(f.env, f.ada, f.umaID, `{"role":"admin"}`); rec.Code != 200 {
		t.Fatalf("promotion afterwards = %d", rec.Code)
	}
}

// Lifting a ban reopens the account, so a moderator who could ban an account its
// owner closed could reopen it. One our own suspension hid is a different case.
func TestModeratorCannotBanAClosedAccount(t *testing.T) {
	f := newModFixture(t)
	if rec := sendJSONAuth(f.env.srv, http.MethodPost, "/api/v1/auth/me/deactivate", `{"password":"supersecret"}`, f.uma); rec.Code >= 300 {
		t.Fatalf("self-deactivate = %d; body=%s", rec.Code, rec.Body.String())
	}
	if got := sanction(f, f.mo, f.umaID, `{"kind":"ban","reason":"x"}`); got != 403 {
		t.Errorf("moderator bans a closed account = %d, want 403", got)
	}
	if rec := patchUser(f.env, f.mo, f.umaID, `{"is_active":false,"ban_reason":"x"}`); rec.Code != 403 {
		t.Errorf("moderator PATCH-bans a closed account = %d, want 403", rec.Code)
	}
	if got := sanction(f, f.ada, f.umaID, `{"kind":"ban","reason":"x"}`); got != 204 {
		t.Errorf("admin bans a closed account = %d, want 204", got)
	}
	if got := sanction(f, f.mo, f.vicID, `{"kind":"suspension","reason":"x","duration_seconds":3600,"hide_content":true}`); got != 204 {
		t.Fatalf("suspend = %d", got)
	}
	if got := sanction(f, f.mo, f.vicID, `{"kind":"ban","reason":"x"}`); got != 204 {
		t.Errorf("moderator bans a hide-suspended account = %d, want 204", got)
	}
}

// A warning reaches the person inside the site too, without naming who sent it.
// The other kinds do not: they sign the person out, and a note is staff-only.
func TestOnlyAWarningIsAnnouncedInApp(t *testing.T) {
	f := newModFixture(t)
	told := &notifFakeRepo{}
	f.env.srv.notifsvc = notification.NewService(told)
	for _, body := range []string{
		`{"kind":"note","internal_note":"watch this one"}`,
		`{"kind":"warning","reason":"off topic"}`,
		`{"kind":"suspension","reason":"r","duration_seconds":3600}`,
		`{"kind":"ban","reason":"r"}`,
	} {
		if got := sanction(f, f.mo, f.umaID, body); got != 204 {
			t.Fatalf("%s = %d, want 204", body, got)
		}
	}
	if len(told.notifs) != 1 {
		t.Fatalf("notices = %+v, want one", told.notifs)
	}
	if n := told.notifs[0]; n.Type != notification.TypeAccountWarning || n.UserID.String() != f.umaID || n.ActorID.Valid {
		t.Errorf("notice = %+v, want an unsigned warning to the account holder", n)
	}
}

// The notice is a side effect: losing it must not fail the warning.
func TestWarningStandsWhenItsNoticeFails(t *testing.T) {
	f := newModFixture(t)
	f.env.srv.notifsvc = notification.NewService(&notifFakeRepo{createErr: errors.New("down")})
	if got := sanction(f, f.mo, f.umaID, `{"kind":"warning","reason":"r"}`); got != 204 {
		t.Errorf("warning = %d, want 204", got)
	}
}
