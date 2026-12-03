//go:build integration

package peertubeimport

import (
	"bytes"
	"context"
	"image"
	_ "image/jpeg"
	_ "image/png"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/vidra/vidra-core/internal/storage"
)

// TestPeerTubeImportNormalisesOversizedImages drives the real run (so
// importOneActorImage and importOneThumbnail) against a source that serves a
// far-oversized picture for every artwork request. The stored objects must be
// the downscaled re-encode, with the size and content type the rows record
// taken from the stored bytes, and a second run must neither fetch nor rewrite.
func TestPeerTubeImportNormalisesOversizedImages(t *testing.T) {
	base := os.Getenv("DATABASE_URL")
	if base == "" {
		t.Skip("DATABASE_URL not set; skipping integration test")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 120*time.Second)
	defer cancel()
	src, _ := newScratchDB(t, ctx, base)
	dest, _ := newScratchDB(t, ctx, base)
	applyMigrations(t, ctx, dest)
	seedPeerTube(t, ctx, src, "fixture-password-hash", secretPrivKeyAlice)

	big := solidPNGBytes(t, 3000, 3000)
	var hits atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.URL.Path, "/storyboards/") {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		hits.Add(1)
		w.Header().Set("Content-Type", "image/png")
		_, _ = w.Write(big)
	}))
	defer srv.Close()
	mustExec(t, ctx, src, `UPDATE actor SET url=$1 || '/accounts/' || "preferredUsername" WHERE "serverId" IS NULL`, srv.URL)

	dir := t.TempDir()
	media, err := storage.NewLocal(dir)
	if err != nil {
		t.Fatal(err)
	}
	imp := NewImporter(dest, NewSourceFromPool(src), Options{Policy: PolicySkip, MediaMode: MediaModeReference, DestMedia: media})
	version, err := imp.Preflight(ctx)
	if err != nil {
		t.Fatal(err)
	}
	first, err := imp.Run(ctx, version, nil)
	if err != nil {
		t.Fatal(err)
	}
	if first.Entities[KindActorAvatar].Imported < 1 || first.Entities[KindActorBanner].Imported != 1 || first.Entities[KindThumbnail].Imported != 1 {
		t.Fatalf("avatar/banner/thumbnail not all imported: %+v %+v %+v",
			first.Entities[KindActorAvatar], first.Entities[KindActorBanner], first.Entities[KindThumbnail])
	}

	// check asserts one stored slot: the object on disk is the downscaled
	// re-encode (the 3000 px source exceeds every bound, so dimensions prove it), and the row's size and content type describe THOSE bytes.
	check := func(what, key, ct string, size int64, maxW, maxH int) {
		t.Helper()
		blob, err := os.ReadFile(filepath.Join(dir, filepath.FromSlash(key)))
		if err != nil {
			t.Fatalf("%s: blob %q not on disk: %v", what, key, err)
		}
		if size != int64(len(blob)) {
			t.Errorf("%s: row size = %d, stored object is %d bytes", what, size, len(blob))
		}
		cfg, format, err := image.DecodeConfig(bytes.NewReader(blob))
		if err != nil {
			t.Fatalf("%s: stored object is not an image: %v", what, err)
		}
		if cfg.Width > maxW || cfg.Height > maxH {
			t.Errorf("%s: stored at %dx%d, want within %dx%d", what, cfg.Width, cfg.Height, maxW, maxH)
		}
		if ct != "image/"+format {
			t.Errorf("%s: content type %q does not match the stored %s bytes", what, ct, format)
		}
	}

	var aliceID uuid.UUID
	if err := dest.QueryRow(ctx, `SELECT id FROM users WHERE username='alice'`).Scan(&aliceID); err != nil {
		t.Fatal(err)
	}
	type slot struct {
		key, ct string
		size    int64
	}
	readSlot := func(kind string) slot {
		var s slot
		if err := dest.QueryRow(ctx, `SELECT storage_key, content_type, size_bytes FROM user_images WHERE user_id=$1 AND kind=$2`, aliceID, kind).
			Scan(&s.key, &s.ct, &s.size); err != nil {
			t.Fatalf("read %s: %v", kind, err)
		}
		return s
	}
	avatar, banner := readSlot("avatar"), readSlot("banner")
	check("avatar", avatar.key, avatar.ct, avatar.size, 512, 512)
	check("banner", banner.key, banner.ct, banner.size, 2048, 2048)

	var thumbKey, thumbCT string
	var thumbSize int64
	if err := dest.QueryRow(ctx, `SELECT storage_key, content_type, size_bytes FROM video_files WHERE kind='thumbnail'`).Scan(&thumbKey, &thumbCT, &thumbSize); err != nil {
		t.Fatalf("read thumbnail row: %v", err)
	}
	// Poster bound is looser than 1280x720 here on purpose: the point is that it
	// shrank below the 3000 px source, not the exact class numbers.
	check("poster", thumbKey, thumbCT, thumbSize, 1280, 1280)

	// Second run: nothing fetched, nothing rewritten.
	before := hits.Load()
	second, err := imp.Run(ctx, version, nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, k := range []string{KindActorAvatar, KindActorBanner, KindThumbnail} {
		if n := second.Entities[k].Imported; n != 0 {
			t.Errorf("second run re-imported %d %s", n, k)
		}
	}
	if after := hits.Load(); after != before {
		t.Errorf("second run fetched %d more images", after-before)
	}
	if got := readSlot("avatar"); got != avatar {
		t.Errorf("avatar slot changed on re-run: %+v -> %+v", avatar, got)
	}
	if got := readSlot("banner"); got != banner {
		t.Errorf("banner slot changed on re-run: %+v -> %+v", banner, got)
	}
}
