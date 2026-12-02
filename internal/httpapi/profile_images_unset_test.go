package httpapi

import (
	"errors"
	"net/http"
	"testing"

	"github.com/vidra/vidra-core/internal/delivery"
	"github.com/vidra/vidra-core/internal/profileimage"
	"github.com/vidra/vidra-core/internal/storage"
)

// TestUnsetIdentityImageIsBrieflyCacheable. A video card asks for its channel's
// avatar without knowing whether one is set, so "no avatar" is the answer to
// most of those requests — and it used to carry no cache policy at all, which
// made every card on every page view a fresh round trip for the same 404.
//
// The window is the one a SET avatar already has: a newly uploaded image
// appears no later than a replaced one would.
func TestUnsetIdentityImageIsBrieflyCacheable(t *testing.T) {
	srv := profileImageServerWith(t, testConfig())
	tok, userID := registerUser(t, srv, `{"username":"ada","email":"ada@example.test","password":"supersecret"}`)
	if rec := postJSONAuth(srv, "/api/v1/channels", `{"handle":"ada","display_name":"Ada"}`, tok); rec.Code != http.StatusCreated {
		t.Fatalf("channel create = %d; body=%s", rec.Code, rec.Body.String())
	}

	for _, path := range []string{
		"/api/v1/channels/ada/avatar",
		"/api/v1/channels/ada/banner",
		"/api/v1/users/" + userID + "/avatar",
		"/api/v1/users/" + userID + "/banner",
	} {
		rec := getPath(srv, path)
		if rec.Code != http.StatusNotFound {
			t.Fatalf("%s = %d, want 404", path, rec.Code)
		}
		if got := rec.Header().Get("Cache-Control"); got != delivery.CacheShortLived {
			t.Errorf("%s: Cache-Control = %q, want %q", path, got, delivery.CacheShortLived)
		}
		// A credential scopes the answer to one caller, as it does for the image.
		if got := getWithAuth(srv, path, tok).Header().Get("Cache-Control"); got != delivery.CacheNoStore {
			t.Errorf("%s with a credential: Cache-Control = %q, want %q", path, got, delivery.CacheNoStore)
		}
	}

	// An unknown channel is not "this channel has no avatar": the handle may be
	// claimed a moment later, and nothing bounds how many of them can be asked
	// for. It stays uncached — and says so, rather than leaving the lifetime to
	// whichever cache is asked (unstorableErrors).
	rec := getPath(srv, "/api/v1/channels/nobody/avatar")
	if rec.Code != http.StatusNotFound {
		t.Fatalf("unknown channel = %d, want 404", rec.Code)
	}
	if got := rec.Header().Get("Cache-Control"); got != delivery.CacheNoStore {
		t.Errorf("unknown channel: Cache-Control = %q, want %q", got, delivery.CacheNoStore)
	}
}

// TestFailedIdentityImageLookupIsNotRemembered. Only "no image is set" may be
// cached. A lookup that FAILED says nothing about the channel, and a browser
// that remembered it would show the placeholder for five minutes over an
// avatar that exists — where, uncached, the next request simply heals.
func TestFailedIdentityImageLookupIsNotRemembered(t *testing.T) {
	blobs, err := storage.NewLocal(t.TempDir())
	if err != nil {
		t.Fatalf("storage.NewLocal: %v", err)
	}
	repo := newImageFakeRepo()
	srv := profileImageServerWith(t, testConfig(), WithProfileImageService(profileimage.NewService(repo, blobs)))
	tok, userID := registerUser(t, srv, `{"username":"ada","email":"ada@example.test","password":"supersecret"}`)
	if rec := postJSONAuth(srv, "/api/v1/channels", `{"handle":"ada","display_name":"Ada"}`, tok); rec.Code != http.StatusCreated {
		t.Fatalf("channel create = %d; body=%s", rec.Code, rec.Body.String())
	}

	repo.getErr = errors.New("connection reset")
	for _, path := range []string{"/api/v1/channels/ada/avatar", "/api/v1/users/" + userID + "/avatar"} {
		rec := getPath(srv, path)
		if rec.Code != http.StatusInternalServerError {
			t.Errorf("%s = %d, want 500", path, rec.Code)
		}
		// Not merely unstated: a 500 with no Cache-Control leaves the choice to
		// the cache, and unstorableErrors now makes it for every error shape.
		if got := rec.Header().Get("Cache-Control"); got != delivery.CacheNoStore {
			t.Errorf("%s: a failed lookup carried Cache-Control %q, want %q", path, got, delivery.CacheNoStore)
		}
	}
}
