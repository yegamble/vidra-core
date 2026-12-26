package httpapi

import (
	"encoding/json"
	"net/http"
	"testing"
)

// Every conversation says what kind it is, so a client that asks for groups
// can tell a pair row from a group row without guessing from other fields.
func TestConversationsSayWhatKindTheyAre(t *testing.T) {
	srv := videoServer(t)
	adaTok, _ := registerAndUser(t, srv, `{"username":"ada","email":"ada@example.test","password":"supersecret"}`)
	_, bobID := registerAndUser(t, srv, `{"username":"bob","email":"bob@example.test","password":"supersecret"}`)
	conv := startPlainConversation(t, srv, adaTok, bobID)
	if rec := sendJSONAuth(srv, http.MethodPost, "/api/v1/conversations/"+conv+"/messages", `{"body":"hello"}`, adaTok); rec.Code != http.StatusCreated {
		t.Fatalf("send = %d, want 201; body=%s", rec.Code, rec.Body.String())
	}

	for _, path := range []string{"/api/v1/me/conversations", "/api/v1/me/conversations?include_groups=true"} {
		rec := sendJSONAuth(srv, http.MethodGet, path, "", adaTok)
		var page struct {
			Total         int64 `json:"total"`
			Conversations []struct {
				ID      string            `json:"id"`
				Kind    string            `json:"kind"`
				Members []json.RawMessage `json:"members"`
			} `json:"conversations"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &page); err != nil || rec.Code != http.StatusOK {
			t.Fatalf("GET %s = %d, %v; body=%s", path, rec.Code, err, rec.Body.String())
		}
		if page.Total != 1 || len(page.Conversations) != 1 || page.Conversations[0].Kind != "direct" || page.Conversations[0].Members != nil {
			t.Fatalf("GET %s = %+v; want one direct conversation without a member list", path, page)
		}
	}

	rec := sendJSONAuth(srv, http.MethodGet, "/api/v1/conversations/"+conv, "", adaTok)
	var one struct {
		Kind        string `json:"kind"`
		OtherUserID string `json:"other_user_id"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &one); err != nil || rec.Code != http.StatusOK || one.Kind != "direct" || one.OtherUserID != bobID {
		t.Fatalf("GET conversation = %d %+v, %v; want kind direct with bob", rec.Code, one, err)
	}
}
