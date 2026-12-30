package httpapi

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/vidra/vidra-core/internal/notification"
	"github.com/vidra/vidra-core/internal/observability"
)

func staffMessages(t *testing.T, f *modFixture, tok string) ([]staffMessageView, string) {
	t.Helper()
	rec := sendJSONAuth(f.env.srv, http.MethodGet, "/api/v1/me/staff-messages", "", tok)
	if rec.Code != 200 {
		t.Fatalf("staff messages = %d", rec.Code)
	}
	var out staffMessageListResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	return out.Messages, rec.Body.String()
}

// A note stays private unless staff sent it, and then says nothing about who did.
func TestOnlyASentNoteReachesItsSubject(t *testing.T) {
	f := newModFixture(t)
	told := &notifFakeRepo{}
	f.env.srv.notifsvc = notification.NewService(told)
	if got := sanction(f, f.mo, f.umaID, `{"kind":"note","internal_note":"private one"}`); got != 204 {
		t.Fatalf("private note = %d", got)
	}
	if msgs, _ := staffMessages(t, f, f.uma); len(msgs) != 0 || len(told.notifs) != 0 {
		t.Fatalf("a private note reached its subject: %+v, %+v", msgs, told.notifs)
	}
	if got := sanction(f, f.mo, f.umaID, `{"kind":"note","internal_note":"please add sources","send_to_user":true}`); got != 204 {
		t.Fatalf("sent note = %d", got)
	}
	msgs, raw := staffMessages(t, f, f.uma)
	if len(msgs) != 1 || msgs[0].Body != "please add sources" || msgs[0].ReadAt != nil {
		t.Fatalf("messages = %+v", msgs)
	}
	for _, leak := range []string{"private one", "created_by", f.moID} {
		if strings.Contains(raw, leak) {
			t.Errorf("the message gives away %q", leak)
		}
	}
	if len(told.notifs) != 1 || told.notifs[0].Type != notification.TypeStaffMessage || told.notifs[0].UserID.String() != f.umaID || told.notifs[0].ActorID.Valid {
		t.Errorf("notices = %+v, want one unsigned", told.notifs)
	}
	ev := findAudit(auditEvents(t, f.env.logs), observability.ActionAdminUserSanction, "success")
	if ev == nil || strings.Contains(f.env.logs.String(), "please add sources") || !strings.Contains(f.env.logs.String(), "sent=true") {
		t.Error("the audit must say a note was sent, and never its text")
	}
}

func TestReadingAStaffMessageShowsStaff(t *testing.T) {
	f := newModFixture(t)
	sanction(f, f.mo, f.umaID, `{"kind":"note","internal_note":"private"}`)
	sanction(f, f.mo, f.umaID, `{"kind":"note","internal_note":"hello","send_to_user":true}`)
	private, sent := f.env.authRepo.sanctions[0].ID.String(), f.env.authRepo.sanctions[1].ID.String()
	read := func(tok, id string) int { return f.post(tok, "/api/v1/me/staff-messages/"+id+"/read", "") }
	if a, b := read(f.mo2, sent), read(f.uma, private); a != 404 || b != 404 {
		t.Errorf("someone else's = %d, a private note = %d; want 404 for both", a, b)
	}
	if a, b := read(f.uma, sent), read(f.uma, sent); a != 204 || b != 204 {
		t.Errorf("read = %d then %d, want 204", a, b)
	}
	if msgs, _ := staffMessages(t, f, f.uma); msgs[0].ReadAt == nil {
		t.Error("still unread")
	}
	if f.env.authRepo.sanctions[0].AcknowledgedAt.Valid || !f.env.authRepo.sanctions[1].AcknowledgedAt.Valid {
		t.Error("staff must see the sent note read and the private one untouched")
	}
}

func TestOnlyNotesCanBeSent(t *testing.T) {
	f := newModFixture(t)
	if got := sanction(f, f.mo, f.umaID, `{"kind":"warning","reason":"r","internal_note":"staff only","send_to_user":true}`); got != 422 {
		t.Errorf("sending a warning's note = %d, want 422", got)
	}
	if got := sanction(f, f.mo, f.adaID, `{"kind":"note","internal_note":"hi","send_to_user":true}`); got != 403 {
		t.Errorf("a moderator messaging an admin = %d, want 403", got)
	}
}
