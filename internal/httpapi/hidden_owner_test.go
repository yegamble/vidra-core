package httpapi

import (
	"encoding/json"
	"net/http"
	"net/url"
	"strings"
	"testing"

	"github.com/google/uuid"
)

// closed mirrors the queries' "the owner's content is hidden" predicate.
func (f *authFakeRepo) closed(id uuid.UUID) bool {
	if f == nil {
		return false
	}
	for _, u := range f.users {
		if u.ID == id {
			return !u.IsActive || u.DeletedAt.Valid
		}
	}
	return false
}

// The lists already leave out a banned owner's content; a link someone kept must
// not still open it. Staff can, to review it, and an unban brings it back.
func TestHiddenOwnerDirectLinks(t *testing.T) {
	cfg := testConfig()
	cfg.PublicBaseURL = "https://videos.example"
	srv := videoServerCfg(t, cfg)
	admin := createChannelFor(t, srv, "ada", "ada@example.test", "ada")
	bob := createChannelFor(t, srv, "bob", "bob@example.test", "bob")
	viewer := registerAndToken(t, srv, `{"username":"cyd","email":"cyd@example.test","password":"supersecret"}`)
	vid := createPublishedVideo(t, srv, bob, "bob", `{"title":"clip","privacy":"public"}`)
	stream := createLiveStream(srv, "bob", `{"title":"show","privacy":"public"}`, bob)
	var created createLiveStreamResponse
	if err := json.Unmarshal(stream.Body.Bytes(), &created); err != nil {
		t.Fatalf("create stream = %d; body=%s", stream.Code, stream.Body.String())
	}
	liveID := created.LiveStream.ID
	bobID := userIDByName(t, adminUsers(t, srv, "", admin).Users, "bob")

	pl := sendJSONAuth(srv, http.MethodPost, "/api/v1/playlists", `{"title":"mix","visibility":"public"}`, bob)
	var playlist struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(pl.Body.Bytes(), &playlist); err != nil || playlist.ID == "" {
		t.Fatalf("create playlist = %d; body=%s", pl.Code, pl.Body.String())
	}

	paths := []string{
		"/api/v1/playlists/" + playlist.ID,
		"/api/v1/videos/" + vid,
		"/api/v1/videos/" + vid + "/comments",
		"/api/v1/videos/" + vid + "/embed-privacy",
		"/api/v1/channels/bob",
		"/api/v1/channels/bob/playlists",
		"/api/v1/channels/bob/videos",
		"/api/v1/live/" + liveID,
		"/feeds/videos.xml?channel=bob",
		"/services/oembed?url=" + url.QueryEscape(cfg.PublicBaseURL+"/videos/"+vid),
	}
	expect := func(when, tok string, want int) {
		t.Helper()
		for _, p := range paths {
			if rec := sendJSONAuth(srv, http.MethodGet, p, "", tok); rec.Code != want {
				t.Errorf("%s: GET %s = %d, want %d; body=%s", when, p, rec.Code, want, rec.Body.String())
			}
		}
	}
	set := func(body string) {
		t.Helper()
		if rec := sendJSONAuth(srv, http.MethodPatch, "/api/v1/admin/users/"+bobID, body, admin); rec.Code != http.StatusOK {
			t.Fatalf("PATCH %s = %d; body=%s", body, rec.Code, rec.Body.String())
		}
	}

	expect("before", viewer, http.StatusOK)
	set(`{"is_active":false,"ban_reason":"spam"}`)
	expect("banned, signed in", viewer, http.StatusNotFound)
	expect("banned, signed out", "", http.StatusNotFound)
	// Feeds and oEmbed have no signed-in callers, so staff are strangers to them.
	paths = paths[:len(paths)-2]
	expect("banned, staff", admin, http.StatusOK)
	if rec := sendJSONAuth(srv, http.MethodGet, "/api/v1/channels/bob/videos", "", admin); !strings.Contains(rec.Body.String(), vid) {
		t.Errorf("staff cannot see the banned owner's videos: %s", rec.Body.String())
	}
	set(`{"is_active":true}`)
	expect("unbanned", viewer, http.StatusOK)
}
