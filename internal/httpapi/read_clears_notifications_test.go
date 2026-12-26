package httpapi

import (
	"net/http"
	"testing"
)

// Reading a thread must clear the notifications that announced its messages.
// Before this, the only ways a message notification became read were opening
// that one notification or "mark all read", so the bell kept counting messages
// the user had already read in the thread itself.
func TestReadingAConversationClearsItsMessageNotifications(t *testing.T) {
	srv := videoServer(t)
	adaTok, _ := registerAndUser(t, srv, `{"username":"ada","email":"ada@example.test","password":"supersecret"}`)
	bobTok, bobID := registerAndUser(t, srv, `{"username":"bob","email":"bob@example.test","password":"supersecret"}`)
	carolTok, _ := registerAndUser(t, srv, `{"username":"carol","email":"carol@example.test","password":"supersecret"}`)

	fromAda := startPlainConversation(t, srv, adaTok, bobID)
	fromCarol := startPlainConversation(t, srv, carolTok, bobID)
	send := func(conv, tok string) {
		t.Helper()
		if rec := sendJSONAuth(srv, http.MethodPost, "/api/v1/conversations/"+conv+"/messages", `{"body":"hello"}`, tok); rec.Code != http.StatusCreated {
			t.Fatalf("send = %d, want 201; body=%s", rec.Code, rec.Body.String())
		}
	}
	send(fromAda, adaTok)
	send(fromAda, adaTok)
	send(fromCarol, carolTok)
	if n := unreadCount(t, srv, bobTok); n != 3 {
		t.Fatalf("bob unread notifications = %d, want 3", n)
	}

	// Bob reads Ada's thread: her two notifications clear, Carol's stays.
	if rec := sendJSONAuth(srv, http.MethodPost, "/api/v1/conversations/"+fromAda+"/read", "", bobTok); rec.Code != http.StatusNoContent {
		t.Fatalf("mark read = %d, want 204; body=%s", rec.Code, rec.Body.String())
	}
	if n := unreadCount(t, srv, bobTok); n != 1 {
		t.Fatalf("bob unread notifications after reading ada's thread = %d, want 1 (carol's)", n)
	}

	// Someone who is not in the conversation cannot clear anything through it.
	if rec := sendJSONAuth(srv, http.MethodPost, "/api/v1/conversations/"+fromCarol+"/read", "", adaTok); rec.Code != http.StatusNotFound {
		t.Fatalf("non-participant mark read = %d, want 404", rec.Code)
	}
	if n := unreadCount(t, srv, bobTok); n != 1 {
		t.Fatalf("bob unread notifications after an outsider's attempt = %d, want 1", n)
	}
}
