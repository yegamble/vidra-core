//go:build integration

package media

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/vidra/vidra-core/internal/storage"
)

// The first byte of a download must not wait for a request per fragment. A
// fragmented input is served over HTTP and every request ffmpeg makes is
// counted: reading front to back takes one per input.
func TestHLSMuxReadsRemoteInputsSequentially(t *testing.T) {
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("ffmpeg not on PATH")
	}
	dir := t.TempDir()
	for name, in := range map[string][]string{
		"v.mp4": {"-f", "lavfi", "-i", "testsrc=size=64x64:rate=10:duration=20", "-g", "10", "-pix_fmt", "yuv420p"},
		"a.mp4": {"-f", "lavfi", "-i", "sine=duration=20", "-c:a", "aac", "-frag_duration", "1000000"},
	} {
		args := append([]string{"-nostdin", "-loglevel", "error"}, in...)
		args = append(args, "-movflags", "+frag_keyframe+empty_moov+default_base_moof", filepath.Join(dir, name))
		if out, err := exec.Command("ffmpeg", args...).CombinedOutput(); err != nil {
			t.Fatalf("fixture %s: %v: %s", name, err, out)
		}
	}
	var requests atomic.Int32
	files := http.FileServer(http.Dir(dir))
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		files.ServeHTTP(w, r)
	}))
	defer srv.Close()

	rc, err := NewHLSMuxer(muxURLBackend{base: srv.URL + "/"}).Mux(t.Context(), "v.mp4", "a.mp4")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rc.Close() }()
	out := filepath.Join(dir, "out.mp4")
	f, err := os.Create(out)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := io.Copy(f, rc); err != nil {
		t.Fatalf("mux: %v", err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	if got := requests.Load(); got != 2 {
		t.Errorf("requests = %d, want one per input", got)
	}
	// Nothing may be lost by not seeking: every packet of both inputs arrives.
	hash := func(maps ...string) string {
		args := append([]string{"-nostdin", "-loglevel", "error"}, maps...)
		b, err := exec.Command("ffmpeg", append(args, "-c", "copy", "-f", "streamhash", "-")...).Output()
		if err != nil {
			t.Fatalf("hash: %v", err)
		}
		return string(b)
	}
	want := hash("-i", filepath.Join(dir, "v.mp4"), "-i", filepath.Join(dir, "a.mp4"), "-map", "0:v", "-map", "1:a")
	if got := hash("-i", out); got != want {
		t.Errorf("streams differ:\n%s\nwant\n%s", got, want)
	}
}

// muxURLBackend presigns every key to a plain URL under base.
type muxURLBackend struct {
	storage.Backend
	base string
}

func (b muxURLBackend) PresignGet(_ context.Context, key string, _ time.Duration) (string, error) {
	return b.base + key, nil
}
