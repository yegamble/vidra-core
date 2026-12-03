package httpapi

import (
	"bytes"
	"context"
	"errors"
	"image"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/vidra/vidra-core/internal/imagenorm"
	"github.com/vidra/vidra-core/internal/media"
	"github.com/vidra/vidra-core/internal/observability"
	"github.com/vidra/vidra-core/internal/video"
)

// Creator-uploaded video posters and playlist covers go through the same
// re-encode seam as identity images (identity_image_normalize.go). These tests
// use uploadImageBytes, not the passthrough helpers: the real decoder runs.

func getAuthed(srv *Server, path, tok string) *httptest.ResponseRecorder {
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, path, nil)
	req.Header.Set("authorization", "Bearer "+tok)
	srv.Handler().ServeHTTP(rec, req)
	return rec
}

func storedDims(t *testing.T, srv *Server, path, tok string) (w, h int, body []byte) {
	t.Helper()
	g := getAuthed(srv, path, tok)
	if g.Code != http.StatusOK {
		t.Fatalf("GET %s = %d", path, g.Code)
	}
	body = g.Body.Bytes()
	cfg, _, err := image.DecodeConfig(bytes.NewReader(body))
	if err != nil {
		t.Fatalf("served bytes do not decode: %v", err)
	}
	return cfg.Width, cfg.Height, body
}

func TestVideoPosterIsNormalisedBeforeStorage(t *testing.T) {
	srv := videoServer(t)
	tok := createChannelFor(t, srv, "ada", "ada@example.test", "ada")
	id := createVideo(t, srv, tok, "ada", `{"title":"Poster","privacy":"public"}`)
	post, get := "/api/v1/videos/"+id+"/thumbnail", "/api/v1/videos/"+id+"/thumbnail"

	// Oversized: downscaled to the poster bound (longest edge 1920), aspect
	// kept, smaller on disk.
	big := testJPEG(3840, 2160, "big")
	if rec := uploadImageBytes(srv, post, "p.jpg", big, tok); rec.Code != http.StatusCreated {
		t.Fatalf("upload = %d; body=%s", rec.Code, rec.Body.String())
	}
	w, h, body := storedDims(t, srv, get, tok)
	if w != 1920 || h != 1080 {
		t.Errorf("stored %dx%d, want 1920x1080", w, h)
	}
	if len(body) >= len(big) {
		t.Errorf("stored %d bytes from a %d byte upload; want smaller", len(body), len(big))
	}

	// Small: never upscaled. The filename lies; the type follows the bytes.
	if rec := uploadImageBytes(srv, post, "p.png", testJPEG(320, 180, "small"), tok); rec.Code != http.StatusCreated {
		t.Fatalf("small upload = %d; body=%s", rec.Code, rec.Body.String())
	}
	if w, h, body = storedDims(t, srv, get, tok); w != 320 || h != 180 {
		t.Errorf("small poster stored %dx%d, want 320x180", w, h)
	}
	if ct := http.DetectContentType(body); ct != "image/jpeg" {
		t.Errorf("stored type = %s, want image/jpeg", ct)
	}

	// Portrait: a 1080x1920 poster is already inside the box and keeps its size
	// (it must not shrink below the server's own auto-generated frame); a 4K
	// portrait halves to it.
	if rec := uploadImageBytes(srv, post, "p.jpg", testJPEG(1080, 1920, "portrait"), tok); rec.Code != http.StatusCreated {
		t.Fatalf("portrait upload = %d; body=%s", rec.Code, rec.Body.String())
	}
	if w, h, _ = storedDims(t, srv, get, tok); w != 1080 || h != 1920 {
		t.Errorf("portrait poster stored %dx%d, want 1080x1920", w, h)
	}
	if rec := uploadImageBytes(srv, post, "p.jpg", testJPEG(2160, 3840, "portrait4k"), tok); rec.Code != http.StatusCreated {
		t.Fatalf("4k portrait upload = %d; body=%s", rec.Code, rec.Body.String())
	}
	if w, h, _ = storedDims(t, srv, get, tok); w != 1080 || h != 1920 {
		t.Errorf("4k portrait poster stored %dx%d, want 1080x1920", w, h)
	}
}

func TestPlaylistCoverIsNormalisedBeforeStorage(t *testing.T) {
	srv := videoServer(t)
	tok := createChannelFor(t, srv, "ada", "ada@example.test", "ada")
	pl := createPlaylist(t, srv, tok, `{"title":"Faves","visibility":"public"}`)
	path := "/api/v1/playlists/" + pl.ID + "/thumbnail"
	big := testPNG(2560, 1440, "cover")
	if rec := uploadImageBytes(srv, path, "c.png", big, tok); rec.Code != http.StatusCreated {
		t.Fatalf("upload = %d; body=%s", rec.Code, rec.Body.String())
	}
	if w, h, body := storedDims(t, srv, path, tok); w != 1920 || h != 1080 || len(body) >= len(big) {
		t.Errorf("stored %dx%d (%d bytes from %d), want 1920x1080 and smaller", w, h, len(body), len(big))
	}
	if rec := uploadImageBytes(srv, path, "c.png", testPNG(200, 100, "s"), tok); rec.Code != http.StatusCreated {
		t.Fatalf("small upload = %d", rec.Code)
	}
	if w, h, _ := storedDims(t, srv, path, tok); w != 200 || h != 100 {
		t.Errorf("small cover stored %dx%d, want 200x100", w, h)
	}
}

// Refusals reuse the identity-image codes and metric; nothing is stored.
func TestPosterAndCoverRefusals(t *testing.T) {
	m := observability.NewMetrics()
	srv, _, _, _, _ := videoServerFullWith(t, testConfig(), []Option{WithMetrics(m)})
	tok := createChannelFor(t, srv, "ada", "ada@example.test", "ada")
	id := createVideo(t, srv, tok, "ada", `{"title":"Poster","privacy":"public"}`)
	pl := createPlaylist(t, srv, tok, `{"title":"Faves","visibility":"public"}`)
	posts := map[string]string{"poster": "/api/v1/videos/" + id + "/thumbnail", "cover": "/api/v1/playlists/" + pl.ID + "/thumbnail"}

	for name, path := range posts {
		for what, data := range map[string][]byte{
			"corrupt": testJPEG(64, 64, "x")[:100],
			"text":    []byte("not an image"),
			"gif":     []byte("GIF89a\x01\x00\x01\x00\x00\x00\x00;"),
		} {
			rec := uploadImageBytes(srv, path, "p.jpg", data, tok)
			if rec.Code != http.StatusUnsupportedMediaType {
				t.Errorf("%s %s = %d, want 415", name, what, rec.Code)
			}
			if strings.Contains(rec.Body.String(), "imagenorm") {
				t.Errorf("%s %s leaks the decoder text: %s", name, what, rec.Body.String())
			}
		}
		if g := getAuthed(srv, path, tok); g.Code != http.StatusNotFound {
			t.Errorf("%s: a refused upload stored something (%d)", name, g.Code)
		}
	}
	if out := scrapeMetrics(t, m); !strings.Contains(out, `vidra_image_normalize_refused_total{reason="unsupported"} 6`) {
		t.Errorf("refusals not counted\n%s", grepLines(out, "vidra_image_normalize"))
	}

	for _, tc := range []struct {
		err    error
		status int
	}{{imagenorm.ErrTooLarge, http.StatusRequestEntityTooLarge}, {imagenorm.ErrBusy, http.StatusServiceUnavailable}, {errors.New("x"), http.StatusInternalServerError}} {
		srv.imageNorm.normalize = func(context.Context, imagenorm.Class, []byte) (imagenorm.Result, error) {
			return imagenorm.Result{}, tc.err
		}
		for name, path := range posts {
			rec := uploadImageBytes(srv, path, "p.jpg", testJPEG(8, 8, "x"), tok)
			if rec.Code != tc.status {
				t.Errorf("%s %v = %d, want %d", name, tc.err, rec.Code, tc.status)
			}
			if (tc.status == http.StatusServiceUnavailable) != (rec.Header().Get("Retry-After") != "") {
				t.Errorf("%s %v: Retry-After = %q", name, tc.err, rec.Header().Get("Retry-After"))
			}
		}
	}
}

// The account's slot is released on every path out of the handler, and a second
// concurrent upload is refused while the first holds it.
func TestPosterSlotReleasedOnEveryPath(t *testing.T) {
	srv := videoServer(t)
	tok := createChannelFor(t, srv, "ada", "ada@example.test", "ada")
	id := createVideo(t, srv, tok, "ada", `{"title":"Poster","privacy":"public"}`)
	pl := createPlaylist(t, srv, tok, `{"title":"Faves","visibility":"public"}`)
	posts := []string{"/api/v1/videos/" + id + "/thumbnail", "/api/v1/playlists/" + pl.ID + "/thumbnail"}
	held := func() int { srv.imageNorm.mu.Lock(); defer srv.imageNorm.mu.Unlock(); return len(srv.imageNorm.busy) }

	var next error
	real := srv.imageNorm.normalize
	srv.imageNorm.normalize = func(ctx context.Context, c imagenorm.Class, b []byte) (imagenorm.Result, error) {
		if next != nil {
			return imagenorm.Result{}, next
		}
		return real(ctx, c, b)
	}
	for _, path := range posts {
		for _, e := range []error{imagenorm.ErrUnsupported, imagenorm.ErrTooLarge, imagenorm.ErrBusy, errors.New("boom"), nil} {
			next = e
			rec := uploadImageBytes(srv, path, "p.jpg", testJPEG(32, 32, "s"), tok)
			if held() != 0 {
				t.Fatalf("%s err=%v (status %d): slot still held", path, e, rec.Code)
			}
		}
		// A store failure (the filename-derived key is the encoder's, so force the
		// post-normalise error with an unknown video).
	}
	if rec := uploadImageBytes(srv, "/api/v1/playlists/00000000-0000-0000-0000-000000000000/thumbnail", "p.jpg", testJPEG(32, 32, "s"), tok); rec.Code != http.StatusNotFound || held() != 0 {
		t.Errorf("store failure: status %d held=%d, want 404 and 0", rec.Code, held())
	}

	// In flight: the second upload by the same account is 429 until the first is stored.
	next = nil
	entered, release := make(chan struct{}), make(chan struct{})
	var first atomic.Bool
	srv.imageNorm.normalize = func(ctx context.Context, c imagenorm.Class, b []byte) (imagenorm.Result, error) {
		if first.CompareAndSwap(false, true) {
			close(entered)
			<-release
		}
		return real(ctx, c, b)
	}
	done := make(chan int, 1)
	go func() { done <- uploadImageBytes(srv, posts[0], "p.jpg", testJPEG(32, 32, "1"), tok).Code }()
	select {
	case <-entered:
	case <-time.After(10 * time.Second):
		t.Fatal("never reached the decoder")
	}
	if rec := uploadImageBytes(srv, posts[1], "c.jpg", testJPEG(32, 32, "2"), tok); rec.Code != http.StatusTooManyRequests || rec.Header().Get("Retry-After") == "" {
		t.Errorf("concurrent upload = %d, want 429 with Retry-After", rec.Code)
	}
	close(release)
	if code := <-done; code != http.StatusCreated {
		t.Errorf("first = %d, want 201", code)
	}
	if held() != 0 {
		t.Error("slot held after the first finished")
	}
}

// A non-owner's cover upload is refused with the 404 an unknown playlist gets,
// BEFORE the body is read, scanned or decoded: the work is the owner's to ask for.
func TestPlaylistCoverOwnershipCheckedBeforeDecode(t *testing.T) {
	srv := videoServer(t)
	tok := createChannelFor(t, srv, "ada", "ada@example.test", "ada")
	other := registerAndToken(t, srv, `{"username":"bob","email":"bob@example.test","password":"supersecret"}`)
	pl := createPlaylist(t, srv, tok, `{"title":"Faves","visibility":"public"}`)
	var calls atomic.Int32
	srv.imageNorm.normalize = func(context.Context, imagenorm.Class, []byte) (imagenorm.Result, error) {
		calls.Add(1)
		return imagenorm.Result{}, errors.New("must not be reached")
	}
	path := "/api/v1/playlists/" + pl.ID + "/thumbnail"
	for name, p := range map[string]string{
		"non-owner": path,
		"unknown":   "/api/v1/playlists/00000000-0000-0000-0000-000000000000/thumbnail",
	} {
		tk := other
		if name == "unknown" {
			tk = tok
		}
		rec := uploadImageBytes(srv, p, "c.jpg", testJPEG(32, 32, "x"), tk)
		if rec.Code != http.StatusNotFound {
			t.Errorf("%s = %d, want 404", name, rec.Code)
		}
	}
	if calls.Load() != 0 {
		t.Errorf("normaliser invoked %d times for an upload the caller may not make", calls.Load())
	}
}

// Both poster/cover routes cap the body before the multipart parser reads it,
// and the JSON frame-pick variant of the poster route still works under that cap.
func TestPosterAndCoverBodyCap(t *testing.T) {
	cfg := testConfig()
	cfg.HTTPBodyLimit = "1G" // an operator who raised the general limit
	srv := videoServerCfg(t, cfg,
		video.WithProber(fakeProber{md: media.Metadata{DurationSeconds: 10, Width: 320, Height: 240}}),
		video.WithThumbnailer(fakeThumbnailer{jpg: []byte("\xff\xd8\xff\xe0framejpeg")}),
	)
	tok := createChannelFor(t, srv, "ada", "ada@example.test", "ada")
	id := createPublishedVideo(t, srv, tok, "ada", `{"title":"Clip","privacy":"public"}`)
	pl := createPlaylist(t, srv, tok, `{"title":"Faves","visibility":"public"}`)
	var calls atomic.Int32
	srv.imageNorm.normalize = func(context.Context, imagenorm.Class, []byte) (imagenorm.Result, error) {
		calls.Add(1)
		return imagenorm.Result{}, errors.New("must not be reached")
	}
	for name, path := range map[string]string{
		"poster": "/api/v1/videos/" + id + "/thumbnail",
		"cover":  "/api/v1/playlists/" + pl.ID + "/thumbnail",
	} {
		// Declared too large: refused from the header, the body never read.
		unread := &countingReader{}
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, path, unread)
		req.ContentLength = maxIdentityImageBytes + identityImageFormOverhead + 1
		req.Header.Set("Content-Type", "multipart/form-data; boundary=x")
		req.Header.Set("authorization", "Bearer "+tok)
		srv.Handler().ServeHTTP(rec, req)
		if rec.Code != http.StatusRequestEntityTooLarge {
			t.Errorf("%s declared oversize = %d, want 413", name, rec.Code)
		}
		if unread.n != 0 {
			t.Errorf("%s: read %d body bytes of a request refused by its declared length", name, unread.n)
		}
	}
	if calls.Load() != 0 {
		t.Errorf("an oversized body reached the normaliser %d times", calls.Load())
	}
	if rec := frameThumbnail(srv, id, `{"at_seconds":5}`, tok); rec.Code != http.StatusCreated {
		t.Errorf("frame-pick under the body cap = %d, want 201; body=%s", rec.Code, rec.Body.String())
	}
}
