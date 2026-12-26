package httpapi

import (
	"bytes"
	"encoding/json"
	"log/slog"
	"net/http"
	"strings"
	"testing"

	"github.com/vidra/vidra-core/internal/observability"
)

// groupEnv is a server with four accounts, its audit log captured.
type groupEnv struct {
	srv                       *Server
	log                       *bytes.Buffer
	ada, bob, cy, dee         string // tokens
	adaID, bobID, cyID, deeID string
}

func newGroupEnv(t *testing.T) *groupEnv {
	t.Helper()
	e := &groupEnv{log: &bytes.Buffer{}}
	e.srv, _, _, _, _ = videoServerFullWith(t, testConfig(), []Option{WithLogger(slog.New(slog.NewJSONHandler(e.log, nil)))})
	e.ada, e.adaID = registerAndUser(t, e.srv, `{"username":"ada","email":"ada@example.test","password":"supersecret"}`)
	e.bob, e.bobID = registerAndUser(t, e.srv, `{"username":"bob","email":"bob@example.test","password":"supersecret"}`)
	e.cy, e.cyID = registerAndUser(t, e.srv, `{"username":"cyd","email":"cyd@example.test","password":"supersecret"}`)
	e.dee, e.deeID = registerAndUser(t, e.srv, `{"username":"dee","email":"dee@example.test","password":"supersecret"}`)
	return e
}

func idList(ids ...string) string { return `["` + strings.Join(ids, `","`) + `"]` }

// group makes a group as ada with the given others and returns its id.
func (e *groupEnv) group(t *testing.T, title string, others ...string) string {
	t.Helper()
	rec := sendJSONAuth(e.srv, http.MethodPost, "/api/v1/conversations", `{"title":"`+title+`","recipient_ids":`+idList(others...)+`}`, e.ada)
	if rec.Code != http.StatusCreated {
		t.Fatalf("create group = %d; body=%s", rec.Code, rec.Body.String())
	}
	var v conversationView
	if err := json.Unmarshal(rec.Body.Bytes(), &v); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if v.Kind != "group" || v.Title != title || v.Encrypted {
		t.Fatalf("created = kind %q title %q encrypted %v; want a plaintext group titled %q", v.Kind, v.Title, v.Encrypted, title)
	}
	return v.ID
}

// inbox returns the caller's inbox rows and total.
func (e *groupEnv) inbox(t *testing.T, token, query string) conversationListResponse {
	t.Helper()
	rec := sendJSONAuth(e.srv, http.MethodGet, "/api/v1/me/conversations"+query, "", token)
	if rec.Code != http.StatusOK {
		t.Fatalf("inbox = %d; body=%s", rec.Code, rec.Body.String())
	}
	var out conversationListResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("unmarshal inbox: %v", err)
	}
	return out
}

// Three or more people make a group: one row per member with a matching
// total, kept from clients that did not ask for groups, and a message in it
// notifies every other member with a link to that conversation.
func TestThreeOrMorePeopleMakeAGroup(t *testing.T) {
	e := newGroupEnv(t)
	launch := e.group(t, "Launch", e.bobID, e.cyID, e.deeID)
	again := e.group(t, "Launch", e.bobID, e.cyID, e.deeID)
	if launch == again {
		t.Fatal("the same people got the same group twice")
	}

	// Before anyone writes, the groups are in their maker's inbox only, and
	// only for a client that asks for groups.
	if got := e.inbox(t, e.ada, "?include_groups=true"); len(got.Conversations) != 2 || got.Total != 2 {
		t.Fatalf("maker's inbox = %d rows, total %d; want 2 and 2", len(got.Conversations), got.Total)
	}
	if got := e.inbox(t, e.ada, ""); len(got.Conversations) != 0 || got.Total != 0 {
		t.Fatalf("maker's inbox without the opt-in = %d rows, total %d; want none", len(got.Conversations), got.Total)
	}
	if got := e.inbox(t, e.bob, "?include_groups=true"); len(got.Conversations) != 0 || got.Total != 0 {
		t.Fatalf("a member's inbox before anyone wrote = %d rows, total %d; want none", len(got.Conversations), got.Total)
	}

	if rec := sendJSONAuth(e.srv, http.MethodPost, "/api/v1/conversations/"+launch+"/messages", `{"body":"hello all"}`, e.ada); rec.Code != http.StatusCreated {
		t.Fatalf("send = %d; body=%s", rec.Code, rec.Body.String())
	}
	for name, token := range map[string]string{"bob": e.bob, "cy": e.cy, "dee": e.dee} {
		got := e.inbox(t, token, "?include_groups=true")
		if len(got.Conversations) != 1 || got.Total != 1 {
			t.Fatalf("%s's inbox = %d rows, total %d; want one row for the group", name, len(got.Conversations), got.Total)
		}
		row := got.Conversations[0]
		if row.ID != launch || row.Kind != "group" || row.Title != "Launch" || len(row.Members) != 4 || row.OwnerID != e.adaID || row.UnreadCount != 1 {
			t.Fatalf("%s's row = %+v; want the group, titled, four members, owned by its maker, one unread", name, row)
		}
		var notes notificationListResponse
		if err := json.Unmarshal(listNotifications(e.srv, token).Body.Bytes(), &notes); err != nil {
			t.Fatalf("unmarshal notifications: %v", err)
		}
		if len(notes.Notifications) != 1 || notes.Notifications[0].Type != "message" || notes.Notifications[0].ConversationID != launch {
			t.Fatalf("%s's notifications = %+v; want one message notification for the group", name, notes.Notifications)
		}
	}
	var mine notificationListResponse
	_ = json.Unmarshal(listNotifications(e.srv, e.ada).Body.Bytes(), &mine)
	if len(mine.Notifications) != 0 {
		t.Fatalf("the sender was notified of their own message: %+v", mine.Notifications)
	}

	ev := findAudit(auditEvents(t, e.log), observability.ActionGroupCreate, observability.ResultSuccess)
	if ev == nil || ev["actor_id"] != e.adaID || ev["resource_type"] != "conversation" {
		t.Fatalf("group creation audit event = %v; want one by the maker on a conversation", ev)
	}
	if bytes.Contains(e.log.Bytes(), []byte("hello all")) || bytes.Contains(e.log.Bytes(), []byte(`"Launch"`)) {
		t.Fatal("a message body or a group title reached the log")
	}
}

func TestGroupCreationRefusals(t *testing.T) {
	e := newGroupEnv(t)
	pair := startPlainConversation(t, e.srv, e.ada, e.bobID)
	many := make([]string, 20)
	for i := range many {
		many[i] = "00000000-0000-4000-8000-0000000000" + string(rune('a'+i/10)) + string(rune('0'+i%10))
	}
	for name, tc := range map[string]struct {
		body string
		want int
	}{
		"an encrypted group":                {`{"encrypted":true,"recipient_ids":` + idList(e.bobID, e.cyID) + `}`, http.StatusUnprocessableEntity},
		"someone who does not exist":        {`{"recipient_ids":` + idList(e.bobID, many[0]) + `}`, http.StatusNotFound},
		"twenty others":                     {`{"recipient_ids":` + idList(many...) + `}`, http.StatusUnprocessableEntity},
		"an entry that is not an id":        {`{"recipient_ids":["nope","` + e.bobID + `"]}`, http.StatusUnprocessableEntity},
		"only yourself":                     {`{"recipient_ids":` + idList(e.adaID) + `}`, http.StatusUnprocessableEntity},
		"a title on a pair":                 {`{"title":"Us","recipient_ids":` + idList(e.bobID) + `}`, http.StatusUnprocessableEntity},
		"a title with recipient_id":         {`{"title":"Us","recipient_id":"` + e.bobID + `"}`, http.StatusUnprocessableEntity},
		"recipient_id beside recipient_ids": {`{"recipient_id":"` + e.bobID + `","recipient_ids":` + idList(e.cyID, e.deeID) + `}`, http.StatusUnprocessableEntity},
		"a title over 80 characters":        {`{"title":"` + strings.Repeat("é", 81) + `","recipient_ids":` + idList(e.bobID, e.cyID) + `}`, http.StatusUnprocessableEntity},
	} {
		if rec := sendJSONAuth(e.srv, http.MethodPost, "/api/v1/conversations", tc.body, e.ada); rec.Code != tc.want {
			t.Errorf("%s = %d, want %d; body=%s", name, rec.Code, tc.want, rec.Body.String())
		}
	}
	// One other person named in recipient_ids is the pair, not a group of two.
	rec := sendJSONAuth(e.srv, http.MethodPost, "/api/v1/conversations", `{"recipient_ids":`+idList(e.bobID, e.adaID, e.bobID)+`}`, e.ada)
	var v conversationView
	_ = json.Unmarshal(rec.Body.Bytes(), &v)
	if rec.Code != http.StatusCreated || v.ID != pair || v.Kind != "direct" {
		t.Fatalf("one other in recipient_ids = %d, id %q kind %q; want the existing pair %q", rec.Code, v.ID, v.Kind, pair)
	}
	// A block between the maker and anyone named refuses the group.
	if rec := sendJSONAuth(e.srv, http.MethodPost, "/api/v1/me/blocks/"+e.adaID, "", e.cy); rec.Code >= 300 {
		t.Fatalf("block = %d; body=%s", rec.Code, rec.Body.String())
	}
	if rec := sendJSONAuth(e.srv, http.MethodPost, "/api/v1/conversations", `{"recipient_ids":`+idList(e.bobID, e.cyID)+`}`, e.ada); rec.Code != http.StatusForbidden {
		t.Fatalf("a group with someone who blocked the maker = %d, want 403; body=%s", rec.Code, rec.Body.String())
	}
}

// Who may do what in a group, and what every route answers to someone who has left.
func TestGroupMembershipOverHTTP(t *testing.T) {
	e := newGroupEnv(t)
	group := e.group(t, "Launch", e.bobID, e.cyID)
	base := "/api/v1/conversations/" + group
	send := func(token, body string) (int, string) {
		rec := sendJSONAuth(e.srv, http.MethodPost, base+"/messages", `{"body":"`+body+`"}`, token)
		var m messageView
		_ = json.Unmarshal(rec.Body.Bytes(), &m)
		return rec.Code, m.ID
	}
	code, firstID := send(e.ada, "before dee")
	if code != http.StatusCreated {
		t.Fatalf("send = %d", code)
	}

	// bob, who did not make the group, adds dee; she reads what came before.
	rec := sendJSONAuth(e.srv, http.MethodPost, base+"/members", `{"username":"dee"}`, e.bob)
	var after conversationSummaryView
	_ = json.Unmarshal(rec.Body.Bytes(), &after)
	if rec.Code != http.StatusOK || len(after.Members) != 4 {
		t.Fatalf("add = %d with %d members, want 200 and 4; body=%s", rec.Code, len(after.Members), rec.Body.String())
	}
	var history messageListResponse
	_ = json.Unmarshal(sendJSONAuth(e.srv, http.MethodGet, base+"/messages", "", e.dee).Body.Bytes(), &history)
	if len(history.Messages) != 1 || history.Messages[0].ID != firstID {
		t.Fatalf("the newcomer reads %d earlier messages, want the one sent before she joined", len(history.Messages))
	}

	// Only the owner removes someone else; anyone leaves.
	if rec := sendJSONAuth(e.srv, http.MethodDelete, base+"/members/"+e.cyID, "", e.bob); rec.Code != http.StatusForbidden {
		t.Fatalf("a non-owner removing a member = %d, want 403", rec.Code)
	}
	if rec := sendJSONAuth(e.srv, http.MethodDelete, base+"/members/"+e.cyID, "", e.ada); rec.Code != http.StatusNoContent {
		t.Fatalf("the owner removing a member = %d, want 204", rec.Code)
	}
	if rec := sendJSONAuth(e.srv, http.MethodDelete, base+"/members/"+e.deeID, "", e.dee); rec.Code != http.StatusNoContent {
		t.Fatalf("leaving = %d, want 204", rec.Code)
	}

	// dee has left: every route on the group answers as it would to a stranger.
	for name, req := range map[string]struct{ method, path, body string }{
		"read the conversation": {http.MethodGet, base, ""},
		"read its messages":     {http.MethodGet, base + "/messages", ""},
		"send":                  {http.MethodPost, base + "/messages", `{"body":"still here?"}`},
		"mark read":             {http.MethodPost, base + "/read", ""},
		"report a message":      {http.MethodPost, "/api/v1/messages/" + firstID + "/report", `{"reason":"spam"}`},
		"delete a message":      {http.MethodDelete, "/api/v1/messages/" + firstID, ""},
		"add someone":           {http.MethodPost, base + "/members", `{"user_id":"` + e.cyID + `"}`},
		"remove someone":        {http.MethodDelete, base + "/members/" + e.bobID, ""},
		"leave again":           {http.MethodDelete, base + "/members/" + e.deeID, ""},
	} {
		if rec := sendJSONAuth(e.srv, req.method, req.path, req.body, e.dee); rec.Code != http.StatusNotFound {
			t.Errorf("after leaving, %s = %d, want 404; body=%s", name, rec.Code, rec.Body.String())
		}
	}
	if got := e.inbox(t, e.dee, "?include_groups=true"); len(got.Conversations) != 0 || got.Total != 0 {
		t.Fatalf("the group is still in the inbox of someone who left: %d rows, total %d", len(got.Conversations), got.Total)
	}

	// Someone who left cannot be put back; someone who was removed can.
	if rec := sendJSONAuth(e.srv, http.MethodPost, base+"/members", `{"user_id":"`+e.deeID+`"}`, e.bob); rec.Code != http.StatusConflict {
		t.Fatalf("adding back someone who left = %d, want 409", rec.Code)
	}
	if rec := sendJSONAuth(e.srv, http.MethodPost, base+"/members", `{"user_id":"`+e.cyID+`"}`, e.bob); rec.Code != http.StatusOK {
		t.Fatalf("adding back someone who was removed = %d, want 200", rec.Code)
	}

	// The maker leaves; the longest-standing member owns the group.
	if rec := sendJSONAuth(e.srv, http.MethodDelete, base+"/members/"+e.adaID, "", e.ada); rec.Code != http.StatusNoContent {
		t.Fatalf("the maker leaving = %d, want 204", rec.Code)
	}
	var now conversationSummaryView
	_ = json.Unmarshal(sendJSONAuth(e.srv, http.MethodGet, base, "", e.cy).Body.Bytes(), &now)
	if now.OwnerID != e.bobID || len(now.Members) != 2 {
		t.Fatalf("after the maker left: owner %q with %d members; want bob and 2", now.OwnerID, len(now.Members))
	}

	events := auditEvents(t, e.log)
	for _, action := range []string{observability.ActionGroupMemberAdd, observability.ActionGroupMemberRemove, observability.ActionGroupLeave} {
		if ev := findAudit(events, action, observability.ResultSuccess); ev == nil || ev["resource_id"] != group {
			t.Errorf("audit event %s = %v; want one on the group", action, ev)
		}
	}
}

// A member who mutes a group is not notified of its messages; its unread count
// still moves, and nobody else is affected.
func TestMutingAGroupOverHTTP(t *testing.T) {
	e := newGroupEnv(t)
	group := e.group(t, "Launch", e.bobID, e.cyID)
	base := "/api/v1/conversations/" + group
	notified := func(token string) int {
		t.Helper()
		var notes notificationListResponse
		if err := json.Unmarshal(listNotifications(e.srv, token).Body.Bytes(), &notes); err != nil {
			t.Fatalf("unmarshal notifications: %v", err)
		}
		return len(notes.Notifications)
	}
	if rec := sendJSONAuth(e.srv, http.MethodPut, base+"/mute", `{"muted":true}`, e.bob); rec.Code != http.StatusNoContent {
		t.Fatalf("mute = %d, want 204; body=%s", rec.Code, rec.Body.String())
	}
	if rec := sendJSONAuth(e.srv, http.MethodPost, base+"/messages", `{"body":"hello all"}`, e.ada); rec.Code != http.StatusCreated {
		t.Fatalf("send = %d", rec.Code)
	}
	if b, c := notified(e.bob), notified(e.cy); b != 0 || c != 1 {
		t.Fatalf("notifications: the member who muted has %d, another member %d; want 0 and 1", b, c)
	}
	row := e.inbox(t, e.bob, "?include_groups=true").Conversations[0]
	if !row.Muted || row.UnreadCount != 1 {
		t.Fatalf("the muted row = muted %v, unread %d; want muted and 1 unread", row.Muted, row.UnreadCount)
	}
	if row := e.inbox(t, e.cy, "?include_groups=true").Conversations[0]; row.Muted {
		t.Fatal("one member's mute shows on another member's row")
	}
	if rec := sendJSONAuth(e.srv, http.MethodPut, base+"/mute", `{"muted":false}`, e.bob); rec.Code != http.StatusNoContent {
		t.Fatalf("unmute = %d, want 204", rec.Code)
	}
	if rec := sendJSONAuth(e.srv, http.MethodPost, base+"/messages", `{"body":"again"}`, e.ada); rec.Code != http.StatusCreated {
		t.Fatalf("send = %d", rec.Code)
	}
	if b := notified(e.bob); b != 1 {
		t.Fatalf("after unmuting, notifications = %d, want 1", b)
	}

	pair := startPlainConversation(t, e.srv, e.ada, e.bobID)
	for name, tc := range map[string]struct {
		path, token, body string
		want              int
	}{
		"a stranger":      {base + "/mute", e.dee, `{"muted":true}`, http.StatusNotFound},
		"a pair":          {"/api/v1/conversations/" + pair + "/mute", e.ada, `{"muted":true}`, http.StatusUnprocessableEntity},
		"no value":        {base + "/mute", e.ada, `{}`, http.StatusUnprocessableEntity},
		"without a token": {base + "/mute", "", `{"muted":true}`, http.StatusUnauthorized},
	} {
		if rec := sendJSONAuth(e.srv, http.MethodPut, tc.path, tc.body, tc.token); rec.Code != tc.want {
			t.Errorf("%s = %d, want %d; body=%s", name, rec.Code, tc.want, rec.Body.String())
		}
	}
}
