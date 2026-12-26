package httpapi

import (
	"encoding/json"
	"net/http"
	"testing"
	"time"
)

// Opening a conversation is not sending a message. Starting one creates the
// row and both participants at once, so the other person's inbox used to gain
// an entry — "No messages yet", or "Encrypted conversation" — for something
// nobody had written. The inbox now lists a conversation only once a message
// has been sent in it, for both participants; the opener's own draft is the
// client's to show.
func TestInboxOmitsConversationsNobodyHasWrittenIn(t *testing.T) {
	srv := videoServer(t)
	adaTok, _ := registerAndUser(t, srv, `{"username":"ada","email":"ada@example.test","password":"supersecret"}`)
	bobTok, bobID := registerAndUser(t, srv, `{"username":"bob","email":"bob@example.test","password":"supersecret"}`)

	inbox := func(tok string) conversationListResponse {
		t.Helper()
		rec := getWithAuth(srv, "/api/v1/me/conversations", tok)
		if rec.Code != http.StatusOK {
			t.Fatalf("inbox = %d; body=%s", rec.Code, rec.Body.String())
		}
		var out conversationListResponse
		if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
			t.Fatalf("unmarshal inbox: %v", err)
		}
		return out
	}
	assertEmpty := func(when string) {
		t.Helper()
		for name, tok := range map[string]string{"ada": adaTok, "bob": bobTok} {
			if got := inbox(tok); len(got.Conversations) != 0 || got.Total != 0 {
				t.Fatalf("%s: %s's inbox = %d rows, total %d; want none", when, name, len(got.Conversations), got.Total)
			}
		}
	}

	// A plaintext and an encrypted conversation, both opened and left unwritten.
	plain := startPlainConversation(t, srv, adaTok, bobID)
	rec := sendJSONAuth(srv, http.MethodPost, "/api/v1/conversations", `{"recipient_id":"`+bobID+`","encrypted":true}`, adaTok)
	if rec.Code != http.StatusCreated {
		t.Fatalf("start encrypted = %d; body=%s", rec.Code, rec.Body.String())
	}
	assertEmpty("after opening two conversations and sending nothing")

	// Each participant can still open the unwritten thread by its id.
	for name, tok := range map[string]string{"ada": adaTok, "bob": bobTok} {
		if rec := getWithAuth(srv, "/api/v1/conversations/"+plain, tok); rec.Code != http.StatusOK {
			t.Fatalf("%s GET unwritten conversation = %d, want 200", name, rec.Code)
		}
	}

	// The first message lists it, once, for both.
	if rec := sendJSONAuth(srv, http.MethodPost, "/api/v1/conversations/"+plain+"/messages", `{"body":"hi bob"}`, adaTok); rec.Code != http.StatusCreated {
		t.Fatalf("send = %d; body=%s", rec.Code, rec.Body.String())
	}
	for name, tok := range map[string]string{"ada": adaTok, "bob": bobTok} {
		got := inbox(tok)
		if len(got.Conversations) != 1 || got.Total != 1 || got.Conversations[0].ID != plain {
			t.Fatalf("after the first message, %s's inbox = %+v (total %d); want exactly the written conversation", name, got.Conversations, got.Total)
		}
	}
}

// Hiding the inbox row is not enough if the timestamps still tell. The other
// person can ask to start the same conversation and get the existing one back;
// its created_at would then say "they opened this at 14:02 and wrote nothing".
// Until somebody writes, the conversation's times read as the moment of asking.
func TestUnwrittenConversationDoesNotRevealWhenItWasOpened(t *testing.T) {
	srv := videoServer(t)
	adaTok, adaID := registerAndUser(t, srv, `{"username":"ada","email":"ada@example.test","password":"supersecret"}`)
	bobTok, bobID := registerAndUser(t, srv, `{"username":"bob","email":"bob@example.test","password":"supersecret"}`)

	convID := startPlainConversation(t, srv, adaTok, bobID)
	time.Sleep(20 * time.Millisecond)
	asked := time.Now()

	rec := sendJSONAuth(srv, http.MethodPost, "/api/v1/conversations", `{"recipient_id":"`+adaID+`"}`, bobTok)
	if rec.Code != http.StatusCreated {
		t.Fatalf("bob start = %d; body=%s", rec.Code, rec.Body.String())
	}
	var started conversationView
	if err := json.Unmarshal(rec.Body.Bytes(), &started); err != nil {
		t.Fatalf("unmarshal start: %v", err)
	}
	if started.ID != convID {
		t.Fatalf("bob got conversation %s, want the existing %s", started.ID, convID)
	}
	if started.CreatedAt.Before(asked) || started.UpdatedAt.Before(asked) {
		t.Fatalf("start reveals created_at=%s updated_at=%s, both before bob asked at %s", started.CreatedAt, started.UpdatedAt, asked)
	}

	rec = getWithAuth(srv, "/api/v1/conversations/"+convID, bobTok)
	if rec.Code != http.StatusOK {
		t.Fatalf("bob GET = %d; body=%s", rec.Code, rec.Body.String())
	}
	var got conversationSummaryView
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatalf("unmarshal summary: %v", err)
	}
	if got.UpdatedAt.Before(asked) || got.LastMessageAt.Before(asked) {
		t.Fatalf("GET reveals updated_at=%s last_message_at=%s, both before bob asked at %s", got.UpdatedAt, got.LastMessageAt, asked)
	}

	// Once written in, the real times are back: they order the inbox.
	if rec := sendJSONAuth(srv, http.MethodPost, "/api/v1/conversations/"+convID+"/messages", `{"body":"hi"}`, adaTok); rec.Code != http.StatusCreated {
		t.Fatalf("send = %d; body=%s", rec.Code, rec.Body.String())
	}
	sent := time.Now()
	time.Sleep(20 * time.Millisecond)
	rec = getWithAuth(srv, "/api/v1/conversations/"+convID, bobTok)
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatalf("unmarshal summary: %v", err)
	}
	if got.UpdatedAt.After(sent) {
		t.Fatalf("after a message, updated_at=%s is later than the send at %s", got.UpdatedAt, sent)
	}
}
