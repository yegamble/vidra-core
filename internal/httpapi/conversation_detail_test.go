package httpapi

import (
	"encoding/json"
	"net/http"
	"testing"

	"github.com/google/uuid"
)

// A thread opened by its id alone — a notification link, a bookmark, a reload —
// has to be able to name its other participant. Before this endpoint the client
// could only learn that from the loaded inbox pages or a `?to=` query hint, so
// a conversation outside those (or one with no message yet) rendered with no
// peer and, for an encrypted thread, no composer.
func TestGetConversation(t *testing.T) {
	srv := videoServer(t)
	adaTok, adaID := registerAndUser(t, srv, `{"username":"ada","email":"ada@example.test","password":"supersecret"}`)
	bobTok, bobID := registerAndUser(t, srv, `{"username":"bob","email":"bob@example.test","password":"supersecret"}`)
	carolTok, _ := registerAndUser(t, srv, `{"username":"carol","email":"carol@example.test","password":"supersecret"}`)

	convID := startPlainConversation(t, srv, adaTok, bobID)
	path := "/api/v1/conversations/" + convID

	get := func(tok string) conversationSummaryView {
		t.Helper()
		rec := getWithAuth(srv, path, tok)
		if rec.Code != http.StatusOK {
			t.Fatalf("GET %s = %d, want 200; body=%s", path, rec.Code, rec.Body.String())
		}
		var v conversationSummaryView
		if err := json.Unmarshal(rec.Body.Bytes(), &v); err != nil {
			t.Fatalf("unmarshal: %v", err)
		}
		return v
	}

	// Nothing has been sent yet: each side still learns who the other is.
	if v := get(bobTok); v.ID != convID || v.OtherUserID != adaID || v.OtherUsername != "ada" || v.LastMessageBody != "" || v.UnreadCount != 0 {
		t.Fatalf("bob before any message = %+v, want ada as the other participant and an empty preview", v)
	}
	if v := get(adaTok); v.OtherUserID != bobID || v.OtherUsername != "bob" {
		t.Fatalf("ada before any message = %+v, want bob as the other participant", v)
	}

	// After a message the same projection carries the preview and unread count
	// the inbox row would.
	if rec := sendJSONAuth(srv, http.MethodPost, path+"/messages", `{"body":"hi bob"}`, adaTok); rec.Code != http.StatusCreated {
		t.Fatalf("send = %d, want 201; body=%s", rec.Code, rec.Body.String())
	}
	if v := get(bobTok); v.LastMessageBody != "hi bob" || v.UnreadCount != 1 {
		t.Fatalf("bob after a message = %+v, want preview 'hi bob' and 1 unread", v)
	}
	if v := get(adaTok); v.UnreadCount != 0 {
		t.Fatalf("ada (the sender) unread = %d, want 0", v.UnreadCount)
	}

	// Existence is not leaked: an outsider, an unknown id and a malformed id are
	// indistinguishable 404s; no token is 401.
	for name, rec := range map[string]int{
		"non-participant": getWithAuth(srv, path, carolTok).Code,
		"unknown id":      getWithAuth(srv, "/api/v1/conversations/"+uuid.NewString(), adaTok).Code,
		"malformed id":    getWithAuth(srv, "/api/v1/conversations/not-a-uuid", adaTok).Code,
	} {
		if rec != http.StatusNotFound {
			t.Errorf("%s = %d, want 404", name, rec)
		}
	}
	if rec := getWithAuth(srv, path, ""); rec.Code != http.StatusUnauthorized {
		t.Errorf("anonymous = %d, want 401", rec.Code)
	}
}

// An encrypted thread is the case that needed this most: its envelopes are
// opaque, so without an inbound one the client had no way to learn the peer.
func TestGetConversationEncrypted(t *testing.T) {
	srv := videoServer(t)
	adaTok, _ := registerAndUser(t, srv, `{"username":"ada","email":"ada@example.test","password":"supersecret"}`)
	bobTok, bobID := registerAndUser(t, srv, `{"username":"bob","email":"bob@example.test","password":"supersecret"}`)

	rec := sendJSONAuth(srv, http.MethodPost, "/api/v1/conversations", `{"recipient_id":"`+bobID+`","encrypted":true}`, adaTok)
	if rec.Code != http.StatusCreated {
		t.Fatalf("start encrypted = %d, want 201; body=%s", rec.Code, rec.Body.String())
	}
	var conv conversationView
	_ = json.Unmarshal(rec.Body.Bytes(), &conv)

	got := getWithAuth(srv, "/api/v1/conversations/"+conv.ID, bobTok)
	if got.Code != http.StatusOK {
		t.Fatalf("GET encrypted conversation = %d, want 200; body=%s", got.Code, got.Body.String())
	}
	var v conversationSummaryView
	_ = json.Unmarshal(got.Body.Bytes(), &v)
	if !v.Encrypted || v.OtherUsername != "ada" {
		t.Fatalf("encrypted detail = %+v, want encrypted with ada as the other participant", v)
	}
}
