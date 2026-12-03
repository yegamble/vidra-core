package httpapi

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/vidra/vidra-core/internal/cdn"
	"github.com/vidra/vidra-core/internal/delivery"
	"github.com/vidra/vidra-core/internal/storage"
)

const identityEdgeLifetime = "max-age=3600"

var identityEdgeMarker = "&" + delivery.EdgeOriginParam + "=" + delivery.EdgeOriginValue

func identityCDNServer(t *testing.T, opts ...Option) *Server {
	t.Helper()
	provider, err := cdn.New(cdn.Config{BaseURL: testCDNBase}, nil)
	if err != nil {
		t.Fatalf("cdn.New: %v", err)
	}
	return profileImageServerWith(t, testConfig(), append(opts, WithDeliveryCDN(provider.EdgeURL, provider.Purge))...)
}

// failingOpenStore is a media store whose reads fail with something that is not
// "not found": the failure the response must not keep a success lifetime for.
type failingOpenStore struct{ storage.Backend }

func (failingOpenStore) Open(context.Context, string) (io.ReadCloser, error) {
	return nil, errors.New("store is down")
}

func seedIdentityImages(t *testing.T, srv *Server) (tok string, paths []string) {
	t.Helper()
	tok, userID := registerUser(t, srv, `{"username":"ada","email":"ada@example.test","password":"supersecret"}`)
	if rec := postJSONAuth(srv, "/api/v1/channels", `{"handle":"ada","display_name":"Ada"}`, tok); rec.Code != http.StatusCreated {
		t.Fatalf("channel create = %d; body=%s", rec.Code, rec.Body.String())
	}
	for _, kind := range []string{"avatar", "banner"} {
		if rec := uploadImage(srv, "/api/v1/me/"+kind, "me.png", kind+"-bytes", tok); rec.Code != http.StatusCreated {
			t.Fatalf("user %s upload = %d; body=%s", kind, rec.Code, rec.Body.String())
		}
		if rec := uploadImage(srv, "/api/v1/channels/ada/"+kind, "c.png", "channel-"+kind+"-bytes", tok); rec.Code != http.StatusCreated {
			t.Fatalf("channel %s upload = %d; body=%s", kind, rec.Code, rec.Body.String())
		}
	}
	return tok, []string{
		"/api/v1/users/" + userID + "/avatar", "/api/v1/users/" + userID + "/banner",
		"/api/v1/channels/ada/avatar", "/api/v1/channels/ada/banner",
	}
}

func validatorsOf(t *testing.T, rec *httptest.ResponseRecorder) map[string]string {
	t.Helper()
	v := map[string]string{}
	if etag := rec.Header().Get("ETag"); etag != "" {
		v["If-None-Match"] = etag
	}
	if lm := rec.Header().Get("Last-Modified"); lm != "" {
		v["If-Modified-Since"] = lm
	}
	if len(v) == 0 {
		t.Fatal("no validator, so no 304 can be asked for")
	}
	return v
}

// A viewer talking to the origin keeps the five-minute policy and sees no edge
// lifetime: a browser cannot be purged and the URL is not versioned.
func TestIdentityImagesStayShortForBrowsers(t *testing.T) {
	srv := identityCDNServer(t)
	_, paths := seedIdentityImages(t, srv)
	for _, path := range paths {
		rec := getPath(srv, path)
		nm := getWithHeaders(srv, path, validatorsOf(t, rec))
		part := getWithHeaders(srv, path, map[string]string{"Range": "bytes=0-3"})
		for name, r := range map[string]*httptest.ResponseRecorder{"200": rec, "304": nm, "206": part} {
			if cc := r.Header().Get("Cache-Control"); cc != delivery.CacheShortLived {
				t.Errorf("%s %s: Cache-Control = %q, want %q", path, name, cc, delivery.CacheShortLived)
			}
			if got := r.Header().Get("CDN-Cache-Control"); got != "" {
				t.Errorf("%s %s: CDN-Cache-Control = %q on a viewer response", path, name, got)
			}
		}
	}
}

// The edge's own origin fetch carries the hour for the edge alone, on the
// verified bytes, a part of them, or a 304 — and on nothing else.
func TestIdentityImagesAreHeldLongByTheEdge(t *testing.T) {
	srv := identityCDNServer(t)
	tok, paths := seedIdentityImages(t, srv)
	for _, path := range paths {
		edge := path + "?" + identityEdgeMarker[1:]
		rec := getPath(srv, edge)
		for name, r := range map[string]*httptest.ResponseRecorder{
			"200": rec,
			"304": getWithHeaders(srv, edge, validatorsOf(t, rec)),
			"206": getWithHeaders(srv, edge, map[string]string{"Range": "bytes=0-3"}),
		} {
			if got := r.Header().Get("CDN-Cache-Control"); got != identityEdgeLifetime {
				t.Errorf("%s %s: CDN-Cache-Control = %q, want %q", path, name, got, identityEdgeLifetime)
			}
			if cc := r.Header().Get("Cache-Control"); cc != delivery.CacheSharedShortLived {
				t.Errorf("%s %s: Cache-Control = %q, want %q", path, name, cc, delivery.CacheSharedShortLived)
			}
		}
		for name, r := range map[string]*httptest.ResponseRecorder{
			"416":          getWithHeaders(srv, edge, map[string]string{"Range": "bytes=999999-"}),
			"credentialed": getWithHeaders(srv, edge, map[string]string{"Authorization": "Bearer " + tok}),
		} {
			if got := r.Header().Get("CDN-Cache-Control"); got != "" {
				t.Errorf("%s %s: CDN-Cache-Control = %q", path, name, got)
			}
		}
		if got := getWithHeaders(srv, edge, map[string]string{"Range": "bytes=999999-"}); got.Code != http.StatusRequestedRangeNotSatisfiable {
			t.Errorf("%s ranged past the end = %d, want 416", path, got.Code)
		}
	}
	// An unset image and an unknown channel are answers about nothing.
	for _, path := range []string{"/api/v1/channels/nobody/avatar?" + identityEdgeMarker[1:]} {
		if got := getPath(srv, path).Header().Get("CDN-Cache-Control"); got != "" {
			t.Errorf("%s: CDN-Cache-Control = %q on a 404", path, got)
		}
	}
}

// A failure after the lifetime was stamped must not keep it: a store error is
// not an answer anybody may remember.
func TestIdentityImageStoreFailureIsNotRemembered(t *testing.T) {
	srv := identityCDNServer(t, WithMediaStorage(failingOpenStore{}))
	_, paths := seedIdentityImages(t, srv)
	for _, path := range paths {
		for _, p := range []string{path, path + "?" + identityEdgeMarker[1:]} {
			rec := getPath(srv, p)
			if rec.Code < 500 {
				t.Fatalf("%s = %d, want a 5xx", p, rec.Code)
			}
			if cc := rec.Header().Get("Cache-Control"); cc != delivery.CacheNoStore {
				t.Errorf("%s: Cache-Control = %q on a %d, want %q", p, cc, rec.Code, delivery.CacheNoStore)
			}
			if got := rec.Header().Get("CDN-Cache-Control"); got != "" {
				t.Errorf("%s: CDN-Cache-Control = %q on a %d", p, got, rec.Code)
			}
		}
	}
}

// Only a PUBLIC playlist's cover is ever named by an edge purge, so only it is
// held for the hour; an unlisted cover, and a private one viewed by its owner,
// stay short.
func TestPlaylistCoverEdgeLifetimeFollowsPurgeability(t *testing.T) {
	provider, err := cdn.New(cdn.Config{BaseURL: testCDNBase}, nil)
	if err != nil {
		t.Fatalf("cdn.New: %v", err)
	}
	srv, _, _, _, _ := videoServerFullWith(t, testConfig(), []Option{WithDeliveryCDN(provider.EdgeURL, provider.Purge)})
	tok := createChannelFor(t, srv, "ada", "ada@example.test", "ada")
	ids := map[string]string{}
	for _, vis := range []string{"public", "unlisted", "private"} {
		pl := createPlaylist(t, srv, tok, `{"title":"`+vis+`","visibility":"`+vis+`"}`)
		if rec := uploadPlaylistThumbnail(srv, pl.ID, "cover.jpg", "cover-bytes", tok); rec.Code != http.StatusCreated {
			t.Fatalf("cover upload = %d; body=%s", rec.Code, rec.Body.String())
		}
		ids[vis] = pl.ID
	}
	for _, tc := range []struct {
		vis, token, wantEdge, wantCC string
	}{
		{"public", "", identityEdgeLifetime, delivery.CacheSharedShortLived},
		{"unlisted", "", "", delivery.CacheShortLived},
		{"private", tok, "", delivery.CacheNoStore},
	} {
		path := "/api/v1/playlists/" + ids[tc.vis] + "/thumbnail"
		rec := getWith(srv, path+"?"+identityEdgeMarker[1:], tc.token, "")
		if rec.Code != http.StatusOK {
			t.Fatalf("%s cover = %d", tc.vis, rec.Code)
		}
		if got := rec.Header().Get("CDN-Cache-Control"); got != tc.wantEdge {
			t.Errorf("%s edge fetch: CDN-Cache-Control = %q, want %q", tc.vis, got, tc.wantEdge)
		}
		if cc := rec.Header().Get("Cache-Control"); cc != tc.wantCC {
			t.Errorf("%s edge fetch: Cache-Control = %q, want %q", tc.vis, cc, tc.wantCC)
		}
	}
	// And the direct viewer is unchanged.
	rec := getWith(srv, "/api/v1/playlists/"+ids["public"]+"/thumbnail", "", "")
	if cc := rec.Header().Get("Cache-Control"); cc != delivery.CacheShortLived || rec.Header().Get("CDN-Cache-Control") != "" {
		t.Errorf("public cover for a viewer: Cache-Control %q, CDN-Cache-Control %q", cc, rec.Header().Get("CDN-Cache-Control"))
	}
}
