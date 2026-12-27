package httpapi

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"
)

// A group's members can be named by username as well as by id, in the same
// request: a client that has a typed handle does not need a lookup first, and
// must not have to open a pair with someone just to learn their id.
func TestGroupMembersCanBeNamedByUsername(t *testing.T) {
	e := newGroupEnv(t)
	create := func(body string) (int, conversationView) {
		t.Helper()
		rec := sendJSONAuth(e.srv, http.MethodPost, "/api/v1/conversations", body, e.ada)
		var v conversationView
		_ = json.Unmarshal(rec.Body.Bytes(), &v)
		return rec.Code, v
	}
	members := func(id string) int {
		t.Helper()
		var s conversationSummaryView
		_ = json.Unmarshal(sendJSONAuth(e.srv, http.MethodGet, "/api/v1/conversations/"+id, "", e.ada).Body.Bytes(), &s)
		return len(s.Members)
	}

	code, mixed := create(`{"recipient_ids":` + idList(e.bobID) + `,"recipient_usernames":["CYD","dee","bob"," ada "]}`)
	if code != http.StatusCreated || mixed.Kind != "group" || members(mixed.ID) != 4 {
		t.Fatalf("ids and usernames together = %d, kind %q, %d members; want a group of four (repeats and the caller counted once)", code, mixed.Kind, members(mixed.ID))
	}
	code, byName := create(`{"recipient_usernames":["bob","cyd"]}`)
	if code != http.StatusCreated || byName.Kind != "group" || members(byName.ID) != 3 {
		t.Fatalf("usernames alone = %d, kind %q, %d members; want a group of three", code, byName.Kind, members(byName.ID))
	}
	pair := startPlainConversation(t, e.srv, e.ada, e.bobID)
	if code, one := create(`{"recipient_usernames":["bob"]}`); code != http.StatusCreated || one.ID != pair || one.Kind != "direct" {
		t.Fatalf("one username in the list = %d, id %q kind %q; want the existing pair", code, one.ID, one.Kind)
	}
	for name, tc := range map[string]struct {
		body string
		want int
	}{
		"a username nobody has":              {`{"recipient_usernames":["bob","nobody"]}`, http.StatusNotFound},
		"recipient_username beside the list": {`{"recipient_username":"bob","recipient_usernames":["cyd","dee"]}`, http.StatusUnprocessableEntity},
		"more than nineteen names in all":    {`{"recipient_ids":` + idList(e.bobID) + `,"recipient_usernames":["` + strings.Repeat(`x","`, 18) + `cyd"]}`, http.StatusUnprocessableEntity},
		"an empty name":                      {`{"recipient_usernames":["bob"," "]}`, http.StatusUnprocessableEntity},
		"only yourself, by name":             {`{"recipient_usernames":["ada"]}`, http.StatusUnprocessableEntity},
	} {
		if code, _ := create(tc.body); code != tc.want {
			t.Errorf("%s = %d, want %d", name, code, tc.want)
		}
	}
}
