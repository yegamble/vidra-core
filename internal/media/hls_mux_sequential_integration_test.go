//go:build integration

package media

import (
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"sync/atomic"
	"testing"
)

// A download's first byte must not wait for a request per fragment, and a store
// that drops the connection must not cost the viewer any of the file: ffmpeg has
// to resume where it stopped, because a mux that loses packets still exits 0 and
// would be saved as a finished download.
func TestHLSMuxRemoteReadsAreSequentialAndResumable(t *testing.T) {
	dir := t.TempDir()
	run := func(args ...string) string {
		t.Helper()
		out, err := exec.Command("ffmpeg", append([]string{"-nostdin", "-v", "error"}, args...)...).Output()
		if err != nil {
			t.Fatalf("ffmpeg %v: %v", args, err)
		}
		return string(out)
	}
	video, audio := filepath.Join(dir, "v.mp4"), filepath.Join(dir, "a.mp4")
	run("-f", "lavfi", "-i", "testsrc2=duration=20:size=640x360:rate=24", "-c:v", "libx264",
		"-preset", "ultrafast", "-qp", "0", "-g", "24", // 20 fragments, each too large to read past instead of seeking
		"-movflags", "+frag_keyframe+empty_moov+default_base_moof", video)
	run("-f", "lavfi", "-i", "sine=duration=20", "-c:a", "aac", "-frag_duration", "1000000",
		"-movflags", "+empty_moov+default_base_moof", audio)
	want := run("-i", video, "-i", audio, "-map", "0:v", "-map", "1:a", "-c", "copy", "-f", "streamhash", "-")

	// ffmpeg versions differ by a request or two; visiting the fragments costs
	// one each.
	const maxRequests = 8
	for name, cut := range map[string]bool{"uninterrupted": false, "connection dropped": true} {
		t.Run(name, func(t *testing.T) {
			var requests atomic.Int32
			var dropped atomic.Bool
			files := http.FileServer(http.Dir(dir))
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				requests.Add(1)
				if cut && r.URL.Path == "/v.mp4" && dropped.CompareAndSwap(false, true) {
					w = &droppingWriter{ResponseWriter: w, left: 200_000}
				}
				files.ServeHTTP(w, r)
			}))
			defer srv.Close()
			rc, err := NewHLSMuxer(urlBackend{base: srv.URL}).Mux(t.Context(), "v.mp4", "a.mp4")
			if err != nil {
				t.Fatal(err)
			}
			body, err := io.ReadAll(rc)
			_ = rc.Close()
			if err != nil {
				t.Fatalf("mux: %v", err)
			}
			out := filepath.Join(t.TempDir(), "out.mp4")
			if err := os.WriteFile(out, body, 0o600); err != nil {
				t.Fatal(err)
			}
			if got := run("-i", out, "-c", "copy", "-f", "streamhash", "-"); got != want {
				t.Errorf("streams differ from the inputs:\n%s\nwant\n%s", got, want)
			}
			if got := requests.Load(); got > maxRequests {
				t.Errorf("requests = %d, want at most %d", got, maxRequests)
			}
			if cut && !dropped.Load() {
				t.Error("the connection was never dropped")
			}
		})
	}
}

// droppingWriter severs the connection once left bytes of body were written.
type droppingWriter struct {
	http.ResponseWriter
	left int
}

func (w *droppingWriter) Write(p []byte) (int, error) {
	if len(p) < w.left {
		w.left -= len(p)
		return w.ResponseWriter.Write(p)
	}
	_, _ = w.ResponseWriter.Write(p[:w.left])
	_ = http.NewResponseController(w.ResponseWriter).Flush()
	panic(http.ErrAbortHandler)
}
