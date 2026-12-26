package httpapi

import (
	"net/http"
	"testing"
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
