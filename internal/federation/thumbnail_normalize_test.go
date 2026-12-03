package federation

import (
	"bytes"
	"context"
	"image"
	"image/png"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/vidra/vidra-core/internal/imagenorm"
	"github.com/vidra/vidra-core/internal/storage"
)

func servePoster(w *redirectWorld, body []byte) {
	w.otherMux.Handle("/poster.png", http.HandlerFunc(func(rw http.ResponseWriter, _ *http.Request) {
		rw.Header().Set("Content-Type", "image/png")
		_, _ = rw.Write(body)
	}))
}

func cachedThumbnail(t *testing.T, body []byte) []byte {
	t.Helper()
	w := newRedirectWorld(t, false)
	servePoster(w, body)
	dir := t.TempDir()
	blobs, err := storage.NewLocal(dir)
	if err != nil {
		t.Fatal(err)
	}
	svc := NewService(w.repo, WithBaseURL("https://videos.example"), WithAllowPrivateFetch(true), WithMediaStorage(blobs))
	id := uuid.New()
	svc.cacheRemoteThumbnail(context.Background(), id, w.other.URL+"/poster.png")
	got, err := os.ReadFile(filepath.Join(dir, "remote-thumbnails", id.String()+".jpg"))
	if err != nil {
		t.Fatalf("thumbnail not stored: %v", err)
	}
	return got
}

// A remote poster far larger than any card shows it is stored downscaled.
func TestRemoteThumbnailIsStoredNormalised(t *testing.T) {
	img := image.NewNRGBA(image.Rect(0, 0, 3000, 2000))
	for i := range img.Pix {
		img.Pix[i] = 0xff
	}
	var src bytes.Buffer
	if err := png.Encode(&src, img); err != nil {
		t.Fatal(err)
	}
	got := cachedThumbnail(t, src.Bytes())
	cfg, _, err := image.DecodeConfig(bytes.NewReader(got))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Width > 1920 || cfg.Height > 1920 {
		t.Fatalf("stored at %dx%d, want within 1920x1920", cfg.Width, cfg.Height)
	}
}

// A poster the normaliser cannot decode is still cached as fetched: a
// normalise failure never costs the video its preview.
func TestRemoteThumbnailUndecodableIsStoredAsFetched(t *testing.T) {
	img := image.NewNRGBA(image.Rect(0, 0, 64, 64))
	var src bytes.Buffer
	if err := png.Encode(&src, img); err != nil {
		t.Fatal(err)
	}
	broken := src.Bytes()[:src.Len()/2]
	if got := cachedThumbnail(t, broken); !bytes.Equal(got, broken) {
		t.Fatal("the original bytes must be stored when normalising fails")
	}
}

func bigPoster(t *testing.T) []byte {
	t.Helper()
	img := image.NewNRGBA(image.Rect(0, 0, 3000, 2000))
	for i := range img.Pix {
		img.Pix[i] = 0xff
	}
	var src bytes.Buffer
	if err := png.Encode(&src, img); err != nil {
		t.Fatal(err)
	}
	return src.Bytes()
}

// A full federation gate stores the poster as fetched, at once: remote
// deliveries must not queue for the decode budget interactive uploads share.
func TestRemoteThumbnailFullGateStoresTheOriginalWithoutWaiting(t *testing.T) {
	gate := imagenorm.NewGate(1)
	if !gate.TryEnter() {
		t.Fatal("empty gate refused")
	}
	old, oldWait := remoteThumbGate, remoteThumbWait
	remoteThumbGate, remoteThumbWait = gate, 30*time.Second
	t.Cleanup(func() { remoteThumbGate, remoteThumbWait = old, oldWait })

	src := bigPoster(t)
	start := time.Now()
	got := cachedThumbnail(t, src)
	if d := time.Since(start); d > 5*time.Second {
		t.Fatalf("a full gate waited %v", d)
	}
	if !bytes.Equal(got, src) {
		t.Fatal("a full gate must store the original bytes")
	}
}

// Normal operation releases its gate slot, so a stream of deliveries is not
// locked out after the first.
func TestRemoteThumbnailReleasesTheGate(t *testing.T) {
	gate := imagenorm.NewGate(1)
	old := remoteThumbGate
	remoteThumbGate = gate
	t.Cleanup(func() { remoteThumbGate = old })
	cachedThumbnail(t, bigPoster(t))
	if !gate.TryEnter() {
		t.Fatal("gate slot leaked by cacheRemoteThumbnail")
	}
}
