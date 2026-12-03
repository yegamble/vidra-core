//go:build integration

package peertubeimport

import (
	"bytes"
	"context"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/vidra/vidra-core/internal/media"
	"github.com/vidra/vidra-core/internal/mediaroute"
	"github.com/vidra/vidra-core/internal/storage"
)

// edgePurgeCall is one invocation of Options.PurgeEdge, with what a SECOND
// connection could read from the destination at that moment: a purge issued
// before the change commits invalidates the edge while the origin still serves
// the old bytes, and the edge simply re-caches them.
type edgePurgeCall struct {
	paths       []string
	complete    bool
	seenPoster  string
	seenBoard   string
	seenPrivacy string
}

// A re-sync is the one writer of public media that runs outside every HTTP
// handler, so nothing in internal/httpapi can purge for it. These are the cases
// that decide whether a shared cache keeps serving what the import replaced.
func TestPeerTubeImportPurgesTheEdgeCopyAResyncReplaces(t *testing.T) {
	base := os.Getenv("DATABASE_URL")
	if base == "" {
		t.Skip("DATABASE_URL not set; skipping integration test")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Second)
	defer cancel()

	src, _ := newScratchDB(t, ctx, base)
	dest, _ := newScratchDB(t, ctx, base)
	applyMigrations(t, ctx, dest)
	seedPeerTube(t, ctx, src, "fixture-password-hash", secretPrivKeyAlice)

	// Every poster the source serves is different bytes, so a replacement
	// changes the content hash the versioned URL is derived from.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "image/jpeg")
		_, _ = w.Write(append(append([]byte{}, jpegBytes...), r.URL.Path...))
	}))
	defer srv.Close()
	mustExec(t, ctx, src,
		`UPDATE "actor" SET url = $1 || '/accounts/' || "preferredUsername" WHERE "serverId" IS NULL`, srv.URL)
	destMedia, err := storage.NewLocal(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}

	var (
		mu    sync.Mutex
		calls []edgePurgeCall
	)
	record := func(_ context.Context, paths []string, complete bool) {
		call := edgePurgeCall{paths: slices.Clone(paths), complete: complete}
		// The pool, not the importer's transaction: only committed rows show.
		if err := dest.QueryRow(ctx, `SELECT v.privacy,
				COALESCE((SELECT sha256 FROM video_files f WHERE f.video_id=v.id AND f.kind='thumbnail'),''),
				COALESCE((SELECT sha256 FROM video_files f WHERE f.video_id=v.id AND f.kind='storyboard'),'')
			FROM videos v WHERE v.title='First Video'`).Scan(&call.seenPrivacy, &call.seenPoster, &call.seenBoard); err != nil {
			t.Errorf("read the destination from inside the purge hook: %v", err)
		}
		mu.Lock()
		defer mu.Unlock()
		calls = append(calls, call)
	}
	var (
		version int
		logs    bytes.Buffer
		report  *Report
	)
	// run performs one import and returns the purges it asked for; logs and
	// report are that run's.
	run := func(what string, authoritative, hooked bool) []edgePurgeCall {
		t.Helper()
		logs.Reset()
		opts := Options{
			Policy: PolicySkip, MediaMode: MediaModeReference, DestMedia: destMedia,
			SourceAuthoritative: authoritative,
			Logger:              slog.New(slog.NewTextHandler(&logs, nil)),
		}
		if hooked {
			opts.PurgeEdge = record
		}
		imp := NewImporter(dest, NewSourceFromPool(src), opts)
		if version == 0 {
			if version, err = imp.Preflight(ctx); err != nil {
				t.Fatalf("preflight: %v", err)
			}
		}
		mu.Lock()
		calls = nil
		mu.Unlock()
		if report, err = imp.Run(ctx, version, nil); err != nil {
			t.Fatalf("%s: %v", what, err)
		}
		mu.Lock()
		defer mu.Unlock()
		return calls
	}
	// replaceSourcePoster is what a creator changing a thumbnail on the source
	// looks like to the import: a NEW row, with a new id and a new file.
	replaceSourcePoster := func(id int, filename string) {
		t.Helper()
		mustExec(t, ctx, src, `UPDATE "thumbnail" SET id = $1, filename = $2 WHERE "videoId" = 1`, id, filename)
	}

	// ── a first import has no predecessor at the edge ──
	if got := run("first run", false, true); len(got) != 0 {
		t.Fatalf("first import asked for %d purges (%v); a row that did not exist was never cached", len(got), got)
	}
	var vidID uuid.UUID
	if err := dest.QueryRow(ctx, `SELECT id FROM videos WHERE title='First Video'`).Scan(&vidID); err != nil {
		t.Fatalf("read video: %v", err)
	}
	fileSHA := func(kind string) string {
		t.Helper()
		var sum string
		if err := dest.QueryRow(ctx,
			`SELECT sha256 FROM video_files WHERE video_id=$1 AND kind=$2`, vidID, kind).Scan(&sum); err != nil {
			t.Fatalf("read %s: %v", kind, err)
		}
		return sum
	}
	posterSHA := func() string { t.Helper(); return fileSHA("thumbnail") }
	firstSHA := posterSHA()
	if mediaroute.ThumbnailVersion(firstSHA) == "" {
		t.Fatalf("the imported poster has no usable content hash (%q); the versioned URL cannot be named", firstSHA)
	}

	// ── an unchanged source replaces nothing ──
	if got := run("unchanged run", false, true); len(got) != 0 {
		t.Fatalf("an unchanged re-run asked for %d purges (%v)", len(got), got)
	}

	// ── the poster of a public video is replaced ──
	replaceSourcePoster(71, "v1-thumb-b.jpg")
	got := run("poster re-sync", false, true)
	want := mediaroute.VideoThumbnailPurgePaths(vidID, mediaroute.ThumbnailVersion(firstSHA))
	if len(got) != 1 || !slices.Equal(got[0].paths, want) || !got[0].complete {
		t.Fatalf("poster re-sync purged %v\nwant one complete call naming the bare URL and the DISPLACED bytes' ?v= URL: %v", got, want)
	}
	secondSHA := posterSHA()
	if secondSHA == firstSHA {
		t.Fatal("the poster was not replaced; the purge above describes nothing")
	}
	if got[0].seenPoster != secondSHA {
		t.Errorf("when the purge fired another connection read poster %q, want the replacement %q: the purge must follow the commit",
			got[0].seenPoster, secondSHA)
	}

	// ── the storyboard sprite of a public video is replaced ──
	firstBoard := fileSHA("storyboard")
	mustExec(t, ctx, src, `UPDATE storyboard SET id = 99, filename = 'v1-storyboard-new.jpg' WHERE "videoId" = 1`)
	got = run("storyboard re-sync", false, true)
	if len(got) != 1 || !slices.Equal(got[0].paths, []string{mediaroute.Video(vidID, "/storyboard.jpg")}) || !got[0].complete {
		t.Fatalf("storyboard re-sync purged %v, want one complete call naming the sprite's URL", got)
	}
	if now := fileSHA("storyboard"); now == firstBoard || got[0].seenBoard != now {
		t.Errorf("sprite before %q, after %q, seen by the hook %q: want it replaced and already committed when purged",
			firstBoard, now, got[0].seenBoard)
	}

	// ── no CDN: the same replacement, no hook, no panic ──
	replaceSourcePoster(72, "v1-thumb-c.jpg")
	run("poster re-sync without a hook", false, false)
	thirdSHA := posterSHA()
	if thirdSHA == secondSHA {
		t.Fatal("without a purge hook the poster was not replaced at all")
	}

	// ── the source takes the video private ──
	// With a REAL ladder: the master row plus the objects the destination store
	// actually holds, because the purge set is only complete if it was built by
	// listing that store.
	masterKey := media.HLSKeyPrefix(vidID) + "/master.m3u8"
	mustExec(t, ctx, dest, `INSERT INTO streaming_playlists(video_id, master_key, state)
		VALUES ($1, $2, 'ready') ON CONFLICT (video_id) DO UPDATE SET master_key = EXCLUDED.master_key, state = 'ready'`, vidID, masterKey)
	for _, rel := range []string{"master.m3u8", "720p/playlist.m3u8", "720p/seg_0.ts", "720p/seg_1.ts", "480p/seg_0.ts"} {
		if _, err := destMedia.Put(ctx, media.HLSKeyPrefix(vidID)+"/"+rel, strings.NewReader("x")); err != nil {
			t.Fatalf("seed %s: %v", rel, err)
		}
	}
	var ladderUpdated time.Time
	if err := dest.QueryRow(ctx, `SELECT updated_at FROM streaming_playlists WHERE video_id=$1`, vidID).Scan(&ladderUpdated); err != nil {
		t.Fatalf("read ladder: %v", err)
	}
	// The ?v= tag the route and its cache entries carry (hlsCacheVersion), spelt
	// out here so the test does not borrow the answer from the code it checks.
	ladderVersion := strconv.FormatInt(ladderUpdated.UnixNano(), 36)
	mustExec(t, ctx, src, `UPDATE "video" SET privacy = 3 WHERE id = 1`)
	got = run("privacy re-sync", true, true)
	if len(got) != 1 {
		t.Fatalf("a public video turned private asked for %d purges (%v), want exactly one", len(got), got)
	}
	if got[0].seenPrivacy != "private" {
		t.Errorf("when the purge fired another connection read privacy %q, want private: the purge must follow the commit", got[0].seenPrivacy)
	}
	var privacy string
	if err := dest.QueryRow(ctx, `SELECT privacy FROM videos WHERE id=$1`, vidID).Scan(&privacy); err != nil || privacy != "private" {
		t.Fatalf("privacy = %q (%v), want private", privacy, err)
	}
	for _, p := range append(
		mediaroute.VideoThumbnailPurgePaths(vidID, mediaroute.ThumbnailVersion(thirdSHA)),
		mediaroute.Video(vidID, "/original"),
		mediaroute.Video(vidID, "/download/original"),
		mediaroute.Video(vidID, "/storyboard.jpg"),
	) {
		if !slices.Contains(got[0].paths, p) {
			t.Errorf("the privacy flip did not purge %s", p)
		}
	}
	for _, p := range got[0].paths {
		if !strings.HasPrefix(p, mediaroute.Video(vidID, "/")) {
			t.Errorf("the privacy flip purged %s, which is not this video's", p)
		}
	}
	// The ladder's children have no rows; they are named by listing the
	// destination store, and the set is then COMPLETE — to the hook, in the log
	// and in the report.
	for _, rel := range []string{"720p/seg_0.ts", "720p/seg_1.ts", "480p/seg_0.ts"} {
		if want := mediaroute.HLSChild(vidID, rel, ladderVersion); !slices.Contains(got[0].paths, want) {
			t.Errorf("the privacy flip did not purge the segment URL %s", want)
		}
	}
	for _, p := range got[0].paths {
		if strings.Contains(p, "playlist.m3u8") || strings.Contains(p, "master.m3u8") {
			t.Errorf("purged %s; playlists are never at the edge", p)
		}
	}
	if !got[0].complete {
		t.Error("complete = false although the ladder's tree was listed from the destination store")
	}
	if !slices.Contains(got[0].paths, mediaroute.Video(vidID, "/download/audio")) {
		t.Error("the ladder-derived /download/audio was not purged; the seeded ladder row was not seen")
	}
	if out := logs.String(); strings.Contains(out, "NOT purged") {
		t.Errorf("a complete takedown warned that copies were left: %q", out)
	}
	for _, d := range report.Deferred {
		if strings.Contains(d, "CDN edge") {
			t.Errorf("a complete takedown put a CDN line in the report: %q", d)
		}
	}

	// ── a video that is no longer public has nothing at the edge ──
	if got := run("second private re-sync", true, true); len(got) != 0 {
		t.Errorf("an already-private video asked for %d more purges (%v)", len(got), got)
	}
	replaceSourcePoster(73, "v1-thumb-d.jpg")
	if got := run("private poster re-sync", true, true); len(got) != 0 {
		t.Errorf("replacing a PRIVATE video's poster asked for %d purges (%v); it was never handed to a shared cache", len(got), got)
	}
	if posterSHA() == thirdSHA {
		t.Error("the private video's poster was not replaced")
	}
}
