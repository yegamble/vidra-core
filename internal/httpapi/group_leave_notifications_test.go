package httpapi

import (
	"net/http"
	"strings"
	"testing"
)

// Someone who leaves a group, or is removed from it, can no longer open it. A
// message notification left behind would keep their bell counting and lead to
// "conversation not found", with no way to clear it but "mark all read".
func TestLeavingAGroupDropsItsMessageNotifications(t *testing.T) {
	e := newGroupEnv(t)
	group := e.group(t, "Trip", e.bobID, e.cyID)
	other := e.group(t, "Other", e.bobID, e.cyID)
	for _, conv := range []string{group, other} {
		if rec := sendJSONAuth(e.srv, http.MethodPost, "/api/v1/conversations/"+conv+"/messages", `{"body":"hello"}`, e.ada); rec.Code != http.StatusCreated {
			t.Fatalf("send = %d, want 201; body=%s", rec.Code, rec.Body.String())
		}
	}
	for name, tok := range map[string]string{"bob": e.bob, "cyd": e.cy} {
		if n := unreadCount(t, e.srv, tok); n != 2 {
			t.Fatalf("%s unread notifications = %d, want 2 (one per group)", name, n)
		}
	}

	// Bob leaves; Ada, the owner, removes Cyd.
	if rec := sendJSONAuth(e.srv, http.MethodDelete, "/api/v1/conversations/"+group+"/members/"+e.bobID, "", e.bob); rec.Code != http.StatusNoContent {
		t.Fatalf("leave = %d, want 204; body=%s", rec.Code, rec.Body.String())
	}
	if rec := sendJSONAuth(e.srv, http.MethodDelete, "/api/v1/conversations/"+group+"/members/"+e.cyID, "", e.ada); rec.Code != http.StatusNoContent {
		t.Fatalf("remove = %d, want 204; body=%s", rec.Code, rec.Body.String())
	}

	for name, tok := range map[string]string{"bob": e.bob, "cyd": e.cy} {
		// The group they are still in keeps its notification.
		if n := unreadCount(t, e.srv, tok); n != 1 {
			t.Fatalf("%s unread notifications after leaving one group = %d, want 1 (the other group's)", name, n)
		}
		list := listNotifications(e.srv, tok).Body.String()
		if strings.Contains(list, group) {
			t.Fatalf("%s still has a notification pointing at the group they are no longer in: %s", name, list)
		}
		if !strings.Contains(list, other) {
			t.Fatalf("%s lost the notification of the group they are still in: %s", name, list)
		}
	}
}
