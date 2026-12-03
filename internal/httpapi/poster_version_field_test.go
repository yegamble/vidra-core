package httpapi

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/vidra/vidra-core/internal/mediaroute"
	"github.com/vidra/vidra-core/internal/store/sqlcgen"
)

func posterDigest(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])
}

// seedPoster appends a poster row the way the write path leaves one, with an
// explicit age so "newest wins" is decided by created_at and not by call order.
func seedPoster(repo *videoFakeRepo, id string, sha string, age time.Duration) {
	vid := uuid.MustParse(id)
	if repo.files == nil {
		repo.files = map[uuid.UUID][]sqlcgen.VideoFile{}
	}
	repo.files[vid] = append(repo.files[vid], sqlcgen.VideoFile{
		ID: uuid.New(), VideoID: vid, Kind: "thumbnail", StorageKey: "t/" + id,
		Sha256: sha, CreatedAt: time.Now().Add(-age),
	})
}

type versionedCard struct {
	ID               string `json:"id"`
	ThumbnailVersion string `json:"thumbnail_version"`
}

// versionsOn reads every surface that renders a poster and returns the
// thumbnail_version each one gave for the video.
func versionsOn(t *testing.T, srv *Server, id, tok string) map[string]string {
	t.Helper()
	out := map[string]string{}
	list := func(name, path string) {
		rec := getWithAuth(srv, path, tok)
		if rec.Code != http.StatusOK {
			t.Fatalf("GET %s = %d; body=%s", path, rec.Code, rec.Body.String())
		}
		var body struct {
			Videos []versionedCard `json:"videos"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
			t.Fatalf("decode %s: %v", path, err)
		}
		for _, c := range body.Videos {
			if c.ID == id {
				out[name] = c.ThumbnailVersion
				return
			}
		}
		out[name] = "<absent>"
	}
	list("feed", "/api/v1/videos")
	list("channel", "/api/v1/channels/ada/videos")
	list("search", "/api/v1/videos/search?q=Clip")
	rec := getWithAuth(srv, "/api/v1/videos/"+id, tok)
	var d versionedCard
	switch rec.Code {
	case http.StatusOK:
		_ = json.Unmarshal(rec.Body.Bytes(), &d)
		out["detail"] = d.ThumbnailVersion
	case http.StatusNotFound: // e.g. the owner of a blocked video: no detail to read
		out["detail"] = "<absent>"
	default:
		t.Fatalf("detail = %d; body=%s", rec.Code, rec.Body.String())
	}
	return out
}

func wantAll(t *testing.T, got map[string]string, want string) {
	t.Helper()
	for name, v := range got {
		if v == "<absent>" {
			continue // a surface that does not list the video says nothing about it
		}
		if v != want {
			t.Errorf("%s thumbnail_version = %q, want %q", name, v, want)
		}
	}
}

func TestThumbnailVersionOnPublicVideo(t *testing.T) {
	srv, _, _, _, repo := videoServerFull(t, testConfig())
	_ = registerAndToken(t, srv, `{"username":"root","email":"root@example.test","password":"supersecret"}`)
	tok := createChannelFor(t, srv, "ada", "ada@example.test", "ada")
	id := createPublishedVideo(t, srv, tok, "ada", `{"title":"Clip","privacy":"public"}`)

	// No poster row: no version, and the field is omitted rather than null.
	wantAll(t, versionsOn(t, srv, id, ""), "")
	if rec := getVideo(srv, id, ""); json.Valid(rec.Body.Bytes()) {
		var raw map[string]any
		_ = json.Unmarshal(rec.Body.Bytes(), &raw)
		if _, ok := raw["thumbnail_version"]; ok {
			t.Errorf("thumbnail_version present with no poster row; want it omitted")
		}
	}

	// One row.
	old, newer := posterDigest("old poster"), posterDigest("new poster")
	seedPoster(repo, id, old, time.Hour)
	got := versionsOn(t, srv, id, "")
	wantAll(t, got, mediaroute.ThumbnailVersion(old))
	if got["feed"] == "<absent>" || got["detail"] == "" {
		t.Fatalf("feed and detail must both carry the version: %v", got)
	}

	// Two rows: the NEWEST wins, whichever was inserted first.
	seedPoster(repo, id, newer, time.Minute)
	wantAll(t, versionsOn(t, srv, id, ""), mediaroute.ThumbnailVersion(newer))
}

func TestThumbnailVersionEmptyWithoutADigest(t *testing.T) {
	for _, sha := range []string{"", "missing", "not-hex"} {
		srv, _, _, _, repo := videoServerFull(t, testConfig())
		tok := createChannelFor(t, srv, "ada", "ada@example.test", "ada")
		id := createPublishedVideo(t, srv, tok, "ada", `{"title":"Clip","privacy":"public"}`)
		seedPoster(repo, id, sha, time.Minute)
		wantAll(t, versionsOn(t, srv, id, ""), "")
	}
}

// A video an anonymous viewer cannot fetch from a shared cache never advertises
// a long-lived poster URL, not even to its own owner.
func TestThumbnailVersionNeverForAnIneligibleVideo(t *testing.T) {
	sha := posterDigest("poster")
	for _, tc := range []struct {
		name           string
		privacy, state string
	}{
		{"private", "private", "published"},
		{"unlisted", "unlisted", "published"},
		{"draft", "public", "draft"},
		{"scheduled", "public", "scheduled"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv, _, _, _, repo := videoServerFull(t, testConfig())
			tok := createChannelFor(t, srv, "ada", "ada@example.test", "ada")
			id := createPublishedVideo(t, srv, tok, "ada", `{"title":"Clip","privacy":"public"}`)
			seedPoster(repo, id, sha, time.Minute)
			row := repo.videos[uuid.MustParse(id)]
			row.Privacy, row.State = tc.privacy, tc.state
			repo.videos[uuid.MustParse(id)] = row
			wantAll(t, versionsOn(t, srv, id, tok), "")
		})
	}
}

func TestThumbnailVersionNeverBehindTheSensitiveWall(t *testing.T) {
	srv, _, _, _, repo := videoServerFull(t, testConfig())
	adminTok := registerAndToken(t, srv, `{"username":"root","email":"root@example.test","password":"supersecret"}`)
	tok := createChannelFor(t, srv, "ada", "ada@example.test", "ada")
	id := createPublishedVideo(t, srv, tok, "ada", `{"title":"Clip","privacy":"public","is_sensitive":true}`)
	seedPoster(repo, id, posterDigest("poster"), time.Minute)
	want := mediaroute.ThumbnailVersion(posterDigest("poster"))
	wantAll(t, versionsOn(t, srv, id, ""), want) // wall down: ordinary public media

	patchSettings(t, srv, adminTok, `{"sensitive_anonymous_access":"sign_in"}`)
	wantAll(t, versionsOn(t, srv, id, tok), "")
}

// One page of cards costs ONE digest query, never one per card.
func TestThumbnailVersionIsOneQueryPerPage(t *testing.T) {
	srv, _, _, _, repo := videoServerFull(t, testConfig())
	tok := createChannelFor(t, srv, "ada", "ada@example.test", "ada")
	for i := 0; i < 4; i++ {
		id := createPublishedVideo(t, srv, tok, "ada", `{"title":"Clip","privacy":"public"}`)
		seedPoster(repo, id, posterDigest(id), time.Minute)
	}
	repo.thumbDigestQueries, repo.fileByKindCalls = 0, 0
	rec := getWithAuth(srv, "/api/v1/videos", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("feed = %d", rec.Code)
	}
	var body struct {
		Videos []versionedCard `json:"videos"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &body)
	if len(body.Videos) != 4 {
		t.Fatalf("feed had %d cards, want 4", len(body.Videos))
	}
	for _, c := range body.Videos {
		if c.ThumbnailVersion != mediaroute.ThumbnailVersion(posterDigest(c.ID)) {
			t.Errorf("card %s version = %q", c.ID, c.ThumbnailVersion)
		}
	}
	if repo.thumbDigestQueries != 1 || repo.fileByKindCalls != 0 {
		t.Errorf("digest queries = %d, per-card lookups = %d; want 1 and 0", repo.thumbDigestQueries, repo.fileByKindCalls)
	}
}

// A moderator's block changes neither privacy nor state: it is a row in the
// moderation table. The owner's channel list and a moderator's detail read
// still show the video, and neither may advertise a long-lived poster URL.
func TestThumbnailVersionNeverForABlockedVideo(t *testing.T) {
	srv, _, _, _, repo := videoServerFull(t, testConfig())
	adminTok := registerAndToken(t, srv, `{"username":"root","email":"root@example.test","password":"supersecret"}`)
	tok := createChannelFor(t, srv, "ada", "ada@example.test", "ada")
	id := createPublishedVideo(t, srv, tok, "ada", `{"title":"Clip","privacy":"public"}`)
	seedPoster(repo, id, posterDigest("poster"), time.Minute)
	if got := versionsOn(t, srv, id, tok)["channel"]; got == "" {
		t.Fatalf("before the block the owner's list should carry a version; got %q", got)
	}
	if rec := sendJSONAuth(srv, http.MethodPost, "/api/v1/admin/videos/"+id+"/block", `{"reason":"spam"}`, adminTok); rec.Code != http.StatusNoContent {
		t.Fatalf("block = %d; body=%s", rec.Code, rec.Body.String())
	}
	owner := versionsOn(t, srv, id, tok)
	if owner["channel"] != "" {
		t.Errorf("owner channel list of a blocked video: thumbnail_version = %q, want empty", owner["channel"])
	}
	if got := versionsOn(t, srv, id, adminTok)["detail"]; got != "" {
		t.Errorf("moderator detail of a blocked video: thumbnail_version = %q, want empty", got)
	}
}

// A failed digest lookup degrades to unversioned cards, never to a failed page.
func TestThumbnailVersionLookupFailureLeavesCardsUnversioned(t *testing.T) {
	srv, _, _, _, repo := videoServerFull(t, testConfig())
	tok := createChannelFor(t, srv, "ada", "ada@example.test", "ada")
	id := createPublishedVideo(t, srv, tok, "ada", `{"title":"Clip","privacy":"public"}`)
	seedPoster(repo, id, posterDigest("poster"), time.Minute)
	repo.thumbDigestErr = errors.New("db down")
	for name, v := range versionsOn(t, srv, id, "") { // fails the test on any non-200
		if v != "" {
			t.Errorf("%s thumbnail_version = %q, want empty on a failed lookup", name, v)
		}
	}
}

// Rows created in the same instant: the higher id is the newest, as in SQL.
func TestThumbnailVersionTiesBreakByIDDesc(t *testing.T) {
	srv, _, _, _, repo := videoServerFull(t, testConfig())
	tok := createChannelFor(t, srv, "ada", "ada@example.test", "ada")
	id := createPublishedVideo(t, srv, tok, "ada", `{"title":"Clip","privacy":"public"}`)
	vid := uuid.MustParse(id)
	at := time.Now().Add(-time.Minute)
	lo, hi := uuid.MustParse("00000000-0000-0000-0000-000000000001"), uuid.MustParse("ffffffff-0000-0000-0000-000000000001")
	for _, r := range []struct {
		id  uuid.UUID
		sha string
	}{{hi, posterDigest("hi")}, {lo, posterDigest("lo")}} {
		repo.files[vid] = append(repo.files[vid], sqlcgen.VideoFile{ID: r.id, VideoID: vid, Kind: "thumbnail", Sha256: r.sha, CreatedAt: at})
	}
	wantAll(t, versionsOn(t, srv, id, ""), mediaroute.ThumbnailVersion(posterDigest("hi")))
}
