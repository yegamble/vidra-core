package httpapi

import (
	"net/http"
	"testing"
	"time"

	"github.com/vidra/vidra-core/internal/ratelimit"
)

// Membership changes belong to groups. A pair has nothing to leave, and
// someone who is not in a conversation learns nothing about it by trying.
// (What leaving and removing do inside a group is covered in the messaging
// package and against PostgreSQL; an HTTP test cannot make a group until the
// route that creates one exists.)
func TestRemovingAMemberIsRefusedOutsideAGroup(t *testing.T) {
	srv := videoServer(t)
	adaTok, adaID := registerAndUser(t, srv, `{"username":"ada","email":"ada@example.test","password":"supersecret"}`)
	_, bobID := registerAndUser(t, srv, `{"username":"bob","email":"bob@example.test","password":"supersecret"}`)
	carolTok, carolID := registerAndUser(t, srv, `{"username":"carol","email":"carol@example.test","password":"supersecret"}`)
	conv := startPlainConversation(t, srv, adaTok, bobID)
	path := "/api/v1/conversations/" + conv + "/members/"

	for name, tc := range map[string]struct {
		token, member string
		want          int
	}{
		"leaving a pair":                    {adaTok, adaID, http.StatusUnprocessableEntity},
		"removing the other half of a pair": {adaTok, bobID, http.StatusUnprocessableEntity},
		"a stranger removing a participant": {carolTok, bobID, http.StatusNotFound},
		"a stranger \"leaving\"":            {carolTok, carolID, http.StatusNotFound},
		"an id that is not one":             {adaTok, "not-a-uuid", http.StatusNotFound},
	} {
		if rec := sendJSONAuth(srv, http.MethodDelete, path+tc.member, "", tc.token); rec.Code != tc.want {
			t.Errorf("%s = %d, want %d; body=%s", name, rec.Code, tc.want, rec.Body.String())
		}
	}
	if rec := sendJSONAuth(srv, http.MethodDelete, path+adaID, "", ""); rec.Code != http.StatusUnauthorized {
		t.Errorf("without a token = %d, want 401", rec.Code)
	}
	// Nothing above changed the pair.
	if rec := sendJSONAuth(srv, http.MethodPost, "/api/v1/conversations/"+conv+"/messages", `{"body":"still here"}`, adaTok); rec.Code != http.StatusCreated {
		t.Fatalf("send after the refused changes = %d, want 201; body=%s", rec.Code, rec.Body.String())
	}
}

// People are added to groups. A pair cannot grow into one, a stranger learns
// nothing by trying — not even which usernames exist — and one account can only
// put so many people into groups in an hour.
func TestAddingAMemberIsRefusedOutsideAGroup(t *testing.T) {
	limit := ratelimit.NewLimiter(ratelimit.NewMemoryCounter(), 4, time.Hour)
	srv, _, _, _, _ := videoServerFullWith(t, testConfig(), []Option{WithGroupChangeRateLimiter(limit)})
	adaTok, _ := registerAndUser(t, srv, `{"username":"ada","email":"ada@example.test","password":"supersecret"}`)
	_, bobID := registerAndUser(t, srv, `{"username":"bob","email":"bob@example.test","password":"supersecret"}`)
	carolTok, carolID := registerAndUser(t, srv, `{"username":"carol","email":"carol@example.test","password":"supersecret"}`)
	path := "/api/v1/conversations/" + startPlainConversation(t, srv, adaTok, bobID) + "/members"

	for _, tc := range []struct {
		name, token, body string
		want              int
	}{
		{"a stranger adding by id", carolTok, `{"user_id":"` + carolID + `"}`, http.StatusNotFound},
		{"a stranger naming someone who does not exist", carolTok, `{"username":"nobody"}`, http.StatusNotFound},
		{"neither id nor username", carolTok, `{}`, http.StatusUnprocessableEntity},
	} {
		if rec := sendJSONAuth(srv, http.MethodPost, path, tc.body, tc.token); rec.Code != tc.want {
			t.Errorf("%s = %d, want %d; body=%s", tc.name, rec.Code, tc.want, rec.Body.String())
		}
	}
	// carol has one request left in her budget of four; the fifth is refused.
	if rec := sendJSONAuth(srv, http.MethodPost, path, `{"user_id":"`+carolID+`"}`, carolTok); rec.Code != http.StatusNotFound {
		t.Fatalf("fourth request = %d, want 404", rec.Code)
	}
	rec := sendJSONAuth(srv, http.MethodPost, path, `{"user_id":"`+carolID+`"}`, carolTok)
	if rec.Code != http.StatusTooManyRequests || rec.Header().Get("Retry-After") == "" {
		t.Fatalf("over budget = %d (Retry-After %q), want 429 with Retry-After", rec.Code, rec.Header().Get("Retry-After"))
	}

	// ada is in the pair, and has her own budget.
	for name, tc := range map[string]struct {
		body string
		want int
	}{
		"growing a pair into a group":     {`{"user_id":"` + carolID + `"}`, http.StatusUnprocessableEntity},
		"naming someone who is not there": {`{"username":"nobody"}`, http.StatusNotFound},
		"an id that is not one":           {`{"user_id":"nope"}`, http.StatusUnprocessableEntity},
	} {
		if rec := sendJSONAuth(srv, http.MethodPost, path, tc.body, adaTok); rec.Code != tc.want {
			t.Errorf("%s = %d, want %d; body=%s", name, rec.Code, tc.want, rec.Body.String())
		}
	}
	if rec := sendJSONAuth(srv, http.MethodPost, path, `{"user_id":"`+carolID+`"}`, ""); rec.Code != http.StatusUnauthorized {
		t.Errorf("without a token = %d, want 401", rec.Code)
	}
}
