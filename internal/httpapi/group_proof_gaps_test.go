package httpapi

import (
	"encoding/json"
	"net/http"
	"testing"
	"time"

	"github.com/vidra/vidra-core/internal/ratelimit"
)

// Someone who has left a group is a stranger to its files too: they can
// neither fetch one that was shared while they were a member nor add another.
func TestAttachmentsAreClosedToSomeoneWhoLeftTheGroup(t *testing.T) {
	e := newGroupEnv(t)
	group := e.group(t, "Files", e.bobID, e.cyID)

	rec := uploadAttachment(e.srv, group, "pic.png", "image/png", "\x89PNGfake", e.ada)
	if rec.Code != http.StatusCreated {
		t.Fatalf("upload = %d, want 201; body=%s", rec.Code, rec.Body.String())
	}
	var up uploadAttachmentResponse
	_ = json.Unmarshal(rec.Body.Bytes(), &up)
	if rec := sendJSONAuth(e.srv, http.MethodPost, "/api/v1/conversations/"+group+"/messages",
		`{"body":"look","attachment_ids":["`+up.AttachmentID+`"]}`, e.ada); rec.Code != http.StatusCreated {
		t.Fatalf("send = %d, want 201; body=%s", rec.Code, rec.Body.String())
	}
	// The control: a member can fetch it.
	if rec := sendJSONAuth(e.srv, http.MethodGet, "/api/v1/attachments/"+up.AttachmentID, "", e.cy); rec.Code != http.StatusOK {
		t.Fatalf("a member's download = %d, want 200", rec.Code)
	}

	if rec := sendJSONAuth(e.srv, http.MethodDelete, "/api/v1/conversations/"+group+"/members/"+e.cyID, "", e.cy); rec.Code != http.StatusNoContent {
		t.Fatalf("leave = %d, want 204; body=%s", rec.Code, rec.Body.String())
	}
	if rec := sendJSONAuth(e.srv, http.MethodGet, "/api/v1/attachments/"+up.AttachmentID, "", e.cy); rec.Code != http.StatusNotFound {
		t.Fatalf("download after leaving = %d, want 404", rec.Code)
	}
	if rec := uploadAttachment(e.srv, group, "x.png", "image/png", "x", e.cy); rec.Code != http.StatusNotFound {
		t.Fatalf("upload after leaving = %d, want 404; body=%s", rec.Code, rec.Body.String())
	}
	// Bob is still in, and nothing changed for him.
	if rec := sendJSONAuth(e.srv, http.MethodGet, "/api/v1/attachments/"+up.AttachmentID, "", e.bob); rec.Code != http.StatusOK {
		t.Fatalf("a remaining member's download = %d, want 200", rec.Code)
	}
}

// Making groups spends the same hourly budget as adding people to them, so one
// account cannot pull people into group after group. Opening a one-to-one
// conversation does not spend it.
func TestMakingGroupsIsRateLimited(t *testing.T) {
	limit := ratelimit.NewLimiter(ratelimit.NewMemoryCounter(), 2, time.Hour)
	srv, _, _, _, _ := videoServerFullWith(t, testConfig(), []Option{WithGroupChangeRateLimiter(limit)})
	adaTok, adaID := registerAndUser(t, srv, `{"username":"ada","email":"ada@example.test","password":"supersecret"}`)
	bobTok, bobID := registerAndUser(t, srv, `{"username":"bob","email":"bob@example.test","password":"supersecret"}`)
	_, cyID := registerAndUser(t, srv, `{"username":"cyd","email":"cyd@example.test","password":"supersecret"}`)
	body := `{"recipient_ids":` + idList(bobID, cyID) + `}`
	make := func(token, payload string) int {
		return sendJSONAuth(srv, http.MethodPost, "/api/v1/conversations", payload, token).Code
	}

	for i := 1; i <= 2; i++ {
		if code := make(adaTok, body); code != http.StatusCreated {
			t.Fatalf("group %d = %d, want 201", i, code)
		}
	}
	rec := sendJSONAuth(srv, http.MethodPost, "/api/v1/conversations", body, adaTok)
	if rec.Code != http.StatusTooManyRequests || rec.Header().Get("Retry-After") == "" {
		t.Fatalf("third group = %d (Retry-After %q), want 429 with Retry-After", rec.Code, rec.Header().Get("Retry-After"))
	}
	// A pair is not a group: it is still allowed, and so is someone else's group.
	if code := make(adaTok, `{"recipient_id":"`+bobID+`"}`); code != http.StatusCreated && code != http.StatusOK {
		t.Fatalf("opening a pair after the group budget is spent = %d, want it allowed", code)
	}
	if code := make(bobTok, `{"recipient_ids":`+idList(adaID, cyID)+`}`); code != http.StatusCreated {
		t.Fatalf("another account's first group = %d, want 201", code)
	}
}
