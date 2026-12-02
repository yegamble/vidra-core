package httpapi

import (
	"context"
	"net/http"
	"strings"
	"testing"

	"github.com/vidra/vidra-core/internal/storage"
	"github.com/vidra/vidra-core/internal/video"
)

// A file sent to a video that is ALREADY public and published takes it out of
// `published` (AttachOriginal → processing) and then rewrites, in place, bytes
// the edge is holding: the original at its deterministic key and — when a
// thumbnailer is configured — the poster, regenerated from the new file. That
// is the same loss of eligibility a privacy flip is, reached by a route that
// changes neither privacy nor any PATCH field, so nothing purged it.
//
// The assertions are on the whole URL set, like every other test of this seam:
// a re-upload that named only the poster would leave the original, the
// unversioned download routes and the previous generation's segments cached.

// reuploadPurgeServer is purgeServer with a thumbnailer, so that the re-upload
// really does regenerate the poster — the overwrite is the defect, and a harness
// without one would pass while the poster stayed untouched.
func reuploadPurgeServer(t *testing.T) (*Server, storage.Backend, *transcodeFakeRepo, *purgeRecorder) {
	t.Helper()
	opt, rec := testCDNPurge(t)
	srv, blobs, tcRepo, _, _ := videoServerFullWith(t, testConfig(), []Option{opt},
		video.WithThumbnailer(fakeThumbnailer{jpg: []byte("\xff\xd8\xff\xe0auto-frame")}))
	return srv, blobs, tcRepo, rec
}

// publishedVideoWithChosenPoster publishes a public video and THEN sets the
// creator's poster. The order matters with a thumbnailer wired: publishing
// generates a poster of its own, so a poster uploaded first would already have
// been replaced by the time the test looked.
func publishedVideoWithChosenPoster(t *testing.T, srv *Server, blobs storage.Backend, tcRepo *transcodeFakeRepo, tok string) string {
	t.Helper()
	id := createVideo(t, srv, tok, "ada", `{"title":"Clip","privacy":"public"}`)
	if r := uploadVideoFile(srv, id, "clip.mp4", "video/mp4", "video-bytes", tok); r.Code != http.StatusCreated {
		t.Fatalf("publish upload = %d; body=%s", r.Code, r.Body.String())
	}
	seedReadyHLS(t, tcRepo, blobs, id)
	if r := uploadThumbnail(srv, id, "poster.png", "image/png", "poster-bytes", tok); r.Code != http.StatusCreated {
		t.Fatalf("thumbnail upload = %d; body=%s", r.Code, r.Body.String())
	}
	return id
}

func TestReuploadToAPublishedVideoPurgesEdgeCopies(t *testing.T) {
	srv, blobs, tcRepo, rec := reuploadPurgeServer(t)
	tok := createChannelFor(t, srv, "ada", "ada@example.test", "ada")
	id := publishedVideoWithChosenPoster(t, srv, blobs, tcRepo, tok)
	// What the edge could be holding BEFORE the re-upload, poster version
	// included: afterwards the row names the regenerated poster's bytes.
	want := wantVideoPurgePaths(t, srv, id)

	if r := uploadVideoFile(srv, id, "clip.mp4", "video/mp4", "new-video-bytes", tok); r.Code != http.StatusCreated {
		t.Fatalf("re-upload = %d; body=%s", r.Code, r.Body.String())
	}
	waitForPurge(t, rec, want)

	// The premise, asserted rather than assumed: the poster's bytes DID change.
	if got := getThumbnail(srv, id, "").Body.String(); got == "poster-bytes" {
		t.Fatalf("the re-upload left the poster untouched; this test no longer exercises a replacement")
	}
}

// The resumable path reaches the same transition from a different caller — the
// finalize worker, which runs outside any request — so a purge hung on the
// multipart handler alone would miss every upload large enough to be chunked.
func TestChunkedReuploadToAPublishedVideoPurgesEdgeCopies(t *testing.T) {
	srv, blobs, tcRepo, rec := reuploadPurgeServer(t)
	tok := createChannelFor(t, srv, "ada", "ada@example.test", "ada")
	id := publishedVideoWithChosenPoster(t, srv, blobs, tcRepo, tok)
	want := wantVideoPurgePaths(t, srv, id)

	body := []byte("new-video-bytes!") // exactly one 16-byte chunk
	sess := openUploadSession(t, srv, id, "clip.mp4", len(body), tok)
	if r := putChunkAuth(srv, sess.UploadID, 0, body, tok); r.Code != http.StatusOK {
		t.Fatalf("put chunk = %d; body=%s", r.Code, r.Body.String())
	}
	finishUploadSession(t, srv, sess.UploadID, tok)
	waitForPurge(t, rec, want)
}

// A first upload has nothing at the edge to invalidate: the video was a draft,
// which is outside the fence, and a purge here would be a call per URL spent on
// every single publish.
func TestFirstUploadPurgesNothing(t *testing.T) {
	srv, _, _, rec := reuploadPurgeServer(t)
	tok := createChannelFor(t, srv, "ada", "ada@example.test", "ada")
	id := createVideo(t, srv, tok, "ada", `{"title":"Clip","privacy":"public"}`)
	if r := uploadVideoFile(srv, id, "clip.mp4", "video/mp4", "video-bytes", tok); r.Code != http.StatusCreated {
		t.Fatalf("upload = %d; body=%s", r.Code, r.Body.String())
	}
	assertNoPurge(t, rec)
}

// probingThumbnailer runs probe from INSIDE the publish pipeline — the only
// moment a re-uploaded video is observably `processing` in a harness whose
// upload handler processes synchronously.
type probingThumbnailer struct{ probe *func() }

func (p probingThumbnailer) Thumbnail(context.Context, string, int) ([]byte, error) {
	if *p.probe != nil {
		(*p.probe)()
	}
	return []byte("\xff\xd8\xff\xe0auto-frame"), nil
}

func (p probingThumbnailer) ThumbnailAt(ctx context.Context, key string, _ float64) ([]byte, error) {
	return p.Thumbnail(ctx, key, 0)
}

// ONE purge at the transition is enough only because of what the origin does
// next: while the video is `processing` it must refuse every public media route,
// so an edge that was just emptied has nothing to refill from until the video
// republishes with its new bytes. And the refusal itself must not be storable —
// an edge that negative-caches a 404 would otherwise keep answering "not found"
// for a video that is published again.
func TestProcessingVideoMediaIsNotServedToAnonymous(t *testing.T) {
	var probe func()
	srv, blobs, tcRepo, _, _ := videoServerFullWith(t, testConfig(), nil,
		video.WithThumbnailer(probingThumbnailer{probe: &probe}))
	tok := createChannelFor(t, srv, "ada", "ada@example.test", "ada")
	id := publishedVideoWithChosenPoster(t, srv, blobs, tcRepo, tok)

	routes := []string{"/thumbnail", "/original", "/storyboard.jpg", "/hls/master.m3u8"}
	// Published: the two assets this fixture stores are served, so the 404s
	// below are the gate's and not a missing object's.
	for _, route := range []string{"/thumbnail", "/original", "/hls/master.m3u8"} {
		if r := sendJSONAuth(srv, http.MethodGet, "/api/v1/videos/"+id+route, "", ""); r.Code != http.StatusOK {
			t.Fatalf("published GET %s = %d, want 200", route, r.Code)
		}
	}

	probed := 0
	probe = func() {
		for _, route := range routes {
			r := sendJSONAuth(srv, http.MethodGet, "/api/v1/videos/"+id+route, "", "")
			if r.Code != http.StatusNotFound {
				t.Errorf("processing GET %s = %d, want 404", route, r.Code)
			}
			if cc := r.Header().Get("Cache-Control"); !strings.Contains(cc, "no-store") {
				t.Errorf("processing GET %s Cache-Control = %q, want no-store", route, cc)
			}
			if !strings.Contains(r.Body.String(), "video not found") {
				t.Errorf("processing GET %s body = %s, want the ordinary not-found envelope", route, r.Body.String())
			}
		}
		probed++
	}
	if r := uploadVideoFile(srv, id, "clip.mp4", "video/mp4", "new-video-bytes", tok); r.Code != http.StatusCreated {
		t.Fatalf("re-upload = %d; body=%s", r.Code, r.Body.String())
	}
	if probed != 1 {
		t.Fatalf("the probe ran %d times, want once during processing", probed)
	}
}
