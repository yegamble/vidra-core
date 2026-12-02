package httpapi

import (
	"net/http"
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
