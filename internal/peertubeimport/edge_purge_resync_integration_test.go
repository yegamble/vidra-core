//go:build integration

package peertubeimport

import (
	"context"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/vidra/vidra-core/internal/mediaroute"
	"github.com/vidra/vidra-core/internal/storage"
)

// A re-sync that makes a video's downloads unavailable while it stays public and
// watchable changes what the DOWNLOAD routes may answer, and those routes are
// edge-cacheable: the HTTP path purges them when an owner flips the same switch.
func TestPeerTubeImportPurgesTheDownloadRoutesAResyncCloses(t *testing.T) {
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
	mustExec(t, ctx, src, `ALTER TABLE video ADD COLUMN "downloadEnabled" boolean DEFAULT true`)
	destMedia, err := storage.NewLocal(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}

	var (
		mu    sync.Mutex
		calls []edgePurgeCall
	)
	// What ANOTHER connection read from the destination when the purge fired: a
	// purge issued before the change commits would evict the edge copy while the
	// origin still answers downloads, and the edge would re-cache it.
	var seenDownload []bool
	record := func(_ context.Context, paths []string, complete bool) {
		var enabled bool
		if err := dest.QueryRow(ctx, `SELECT download_enabled FROM videos WHERE title='First Video'`).Scan(&enabled); err != nil {
			t.Errorf("read the destination from inside the purge hook: %v", err)
		}
		mu.Lock()
		defer mu.Unlock()
		calls = append(calls, edgePurgeCall{paths: slices.Clone(paths), complete: complete})
		seenDownload = append(seenDownload, enabled)
	}
	var version int
	run := func(what string, authoritative bool) []edgePurgeCall {
		t.Helper()
		imp := NewImporter(dest, NewSourceFromPool(src), Options{
			Policy: PolicySkip, MediaMode: MediaModeReference, DestMedia: destMedia,
			SourceAuthoritative: authoritative, PurgeEdge: record,
			Logger: slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelError})),
		})
		if version == 0 {
			if version, err = imp.Preflight(ctx); err != nil {
				t.Fatalf("preflight: %v", err)
			}
		}
		mu.Lock()
		calls = nil
		mu.Unlock()
		if _, err := imp.Run(ctx, version, nil); err != nil {
			t.Fatalf("%s: %v", what, err)
		}
		mu.Lock()
		defer mu.Unlock()
		return slices.Clone(calls)
	}

	run("first run", true)
	var vidID uuid.UUID
	if err := dest.QueryRow(ctx, `SELECT id FROM videos WHERE title='First Video'`).Scan(&vidID); err != nil {
		t.Fatalf("read video: %v", err)
	}
	// A ladder, so the derived downloads (/download/audio, one pair per rung) exist.
	mustExec(t, ctx, dest, `INSERT INTO streaming_playlists(video_id, master_key, state)
		VALUES ($1, 'streaming-playlists/fixture/master.m3u8', 'ready') ON CONFLICT (video_id) DO NOTHING`, vidID)
	mustExec(t, ctx, dest, `INSERT INTO video_renditions (video_id, height, width, key_prefix)
		VALUES ($1, 720, 1280, 'hls/vidra-transcode/') ON CONFLICT DO NOTHING`, vidID)
	if got := run("unchanged run", true); len(got) != 0 {
		t.Fatalf("an unchanged re-sync asked for %d purges (%v)", len(got), got)
	}

	// ── the source closes downloads on a video that stays public ──
	mustExec(t, ctx, src, `UPDATE video SET "downloadEnabled" = false WHERE id = 1`)
	got := run("downloads closed", true)
	if len(got) != 1 {
		t.Fatalf("closing downloads asked for %d purges (%v), want exactly one", len(got), got)
	}
	var enabled bool
	if err := dest.QueryRow(ctx, `SELECT download_enabled FROM videos WHERE id=$1`, vidID).Scan(&enabled); err != nil || enabled {
		t.Fatalf("download_enabled = %v (%v), want false: the purge must describe a change that happened", enabled, err)
	}
	for _, want := range []string{
		mediaroute.Video(vidID, "/download/original"),
		mediaroute.Video(vidID, "/download/audio"),
		mediaroute.RenditionDownload(vidID, 720, true),
		mediaroute.RenditionDownload(vidID, 720, false),
	} {
		if !slices.Contains(got[0].paths, want) {
			t.Errorf("closing downloads did not purge %s (got %v)", want, got[0].paths)
		}
	}
	// Playback is untouched: the same object is behind /original, and purging it
	// would cold-start every viewer to enforce a gate that does not apply to it.
	for _, p := range got[0].paths {
		if !strings.Contains(p, "/download/") {
			t.Errorf("closing downloads purged %s, which is not a download route", p)
		}
	}
	if !got[0].complete {
		t.Error("complete = false although every download route is named by rows")
	}
	mu.Lock()
	if len(seenDownload) != 1 || seenDownload[0] {
		t.Errorf("when the purge fired another connection read download_enabled=%v, want false: the purge must follow the commit", seenDownload)
	}
	mu.Unlock()

	// ── closing again, opening, and a private video need no purge ──
	if got := run("second run", true); len(got) != 0 {
		t.Errorf("an unchanged closed video asked for %d more purges (%v)", len(got), got)
	}
	mustExec(t, ctx, src, `UPDATE video SET "downloadEnabled" = true WHERE id = 1`)
	if got := run("downloads reopened", true); len(got) != 0 {
		t.Errorf("OPENING downloads asked for %d purges (%v); nothing the edge holds became wrong", len(got), got)
	}
}

// Avatars and banners are served at one stable URL whose bytes a re-sync
// replaces in place, and the identity-image routes are edge-cacheable (a 200 is
// shared-cacheable for the short window; "no image set" is a private 404 and so
// is never held). The HTTP handlers purge the URL when an owner replaces an
// image; the import has to do the same.
func TestPeerTubeImportPurgesTheActorImagesAResyncReplaces(t *testing.T) {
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

	// Every generation of the source serves different bytes, so a replacement
	// changes what is stored.
	var generation atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.URL.Path, "bob") || strings.Contains(r.URL.Path, "remote") || strings.Contains(r.URL.Path, "weird") {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "image/png")
		_, _ = w.Write(append(append([]byte{}, pngBytes...), []byte(strings.Repeat("g", int(generation.Load())))...))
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
		sizes = map[string]int64{} // path -> what ANOTHER connection read for THAT slot when it was purged
	)
	// slotSize is the committed size of the one image slot a purged path names.
	// Per slot, not one fixed row: the three replacements run on concurrent
	// workers, so the banner's purge can legitimately fire before the avatar's
	// row is written, and only its own slot says whether ITS purge followed ITS
	// write.
	slotSize := func(mediaPath string) int64 {
		var size int64
		var err error
		switch {
		case strings.HasSuffix(mediaPath, "/avatar") && strings.Contains(mediaPath, "/users/"):
			err = dest.QueryRow(ctx, `SELECT size_bytes FROM user_images WHERE kind='avatar'
				AND user_id=(SELECT id FROM users WHERE username='alice')`).Scan(&size)
		case strings.HasSuffix(mediaPath, "/banner") && strings.Contains(mediaPath, "/users/"):
			err = dest.QueryRow(ctx, `SELECT size_bytes FROM user_images WHERE kind='banner'
				AND user_id=(SELECT id FROM users WHERE username='alice')`).Scan(&size)
		case strings.HasSuffix(mediaPath, "/channels/alice_channel/avatar"):
			err = dest.QueryRow(ctx, `SELECT size_bytes FROM channel_images WHERE kind='avatar'
				AND channel_id=(SELECT id FROM channels WHERE handle='alice_channel')`).Scan(&size)
		default:
			t.Errorf("purged an unexpected path %s", mediaPath)
		}
		if err != nil {
			t.Errorf("read the destination from inside the purge hook: %v", err)
		}
		return size
	}
	record := func(_ context.Context, paths []string, complete bool) {
		// The pool, not the importer's transaction: only committed rows show.
		seen := make(map[string]int64, len(paths))
		for _, p := range paths {
			seen[p] = slotSize(p)
		}
		mu.Lock()
		defer mu.Unlock()
		calls = append(calls, edgePurgeCall{paths: slices.Clone(paths), complete: complete})
		for p, n := range seen {
			sizes[p] = n
		}
	}
	var version int
	run := func(what string, hooked bool) []edgePurgeCall {
		t.Helper()
		opts := Options{
			Policy: PolicySkip, MediaMode: MediaModeReference, DestMedia: destMedia,
			Logger: slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelError})),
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
		if _, err := imp.Run(ctx, version, nil); err != nil {
			t.Fatalf("%s: %v", what, err)
		}
		mu.Lock()
		defer mu.Unlock()
		return slices.Clone(calls)
	}

	// ── a first import fills EMPTY slots: a missing image answers a private 404,
	// which no shared cache holds, so there is nothing to invalidate ──
	if got := run("first run", true); len(got) != 0 {
		t.Fatalf("filling empty avatar slots asked for %d purges (%v)", len(got), got)
	}
	if got := run("unchanged run", true); len(got) != 0 {
		t.Fatalf("an unchanged re-run asked for %d purges (%v)", len(got), got)
	}
	var aliceID uuid.UUID
	if err := dest.QueryRow(ctx, `SELECT id FROM users WHERE username='alice'`).Scan(&aliceID); err != nil {
		t.Fatal(err)
	}
	var before int64
	if err := dest.QueryRow(ctx, `SELECT size_bytes FROM user_images WHERE user_id=$1 AND kind='avatar'`, aliceID).Scan(&before); err != nil {
		t.Fatal(err)
	}

	// ── the source replaces the account avatar, its banner and the channel avatar ──
	generation.Store(7)
	mustExec(t, ctx, src, `UPDATE "actorImage" SET id = id + 100 WHERE id IN (1, 2, 3)`)
	got := run("images replaced", true)
	var named []string
	for _, c := range got {
		if !c.complete {
			t.Errorf("a one-URL purge reported complete=false: %v", c.paths)
		}
		named = append(named, c.paths...)
	}
	for _, want := range []string{
		mediaroute.UserImage(aliceID, "avatar"),
		mediaroute.UserImage(aliceID, "banner"),
		mediaroute.ChannelImage("alice_channel", "avatar"),
	} {
		if !slices.Contains(named, want) {
			t.Errorf("replacing the image did not purge %s (purged %v)", want, named)
		}
	}
	if len(named) != 3 {
		t.Errorf("purged %v, want exactly the three replaced slots", named)
	}
	var after int64
	if err := dest.QueryRow(ctx, `SELECT size_bytes FROM user_images WHERE user_id=$1 AND kind='avatar'`, aliceID).Scan(&after); err != nil || after == before {
		t.Fatalf("avatar size %d -> %d (%v): the image was not replaced, so the purge describes nothing", before, after, err)
	}
	mu.Lock()
	for mediaPath, seen := range sizes {
		// slotSize reads the committed row now that the run is over: the slot's
		// replacement size. What the hook saw at purge time must already be it.
		if want := slotSize(mediaPath); seen != want {
			t.Errorf("when %q was purged another connection read size %d for that slot, want the replacement's %d: the purge must follow the write", mediaPath, seen, want)
		}
	}
	mu.Unlock()

	// ── a write that FAILS after the blob landed still purges ──
	// The object is written before the row, so an error from the row leaves the
	// origin serving new bytes under the URL the edge holds.
	mustExec(t, ctx, dest, `CREATE FUNCTION refuse_image() RETURNS trigger AS $$ BEGIN RAISE EXCEPTION 'image row refused'; END $$ LANGUAGE plpgsql`)
	mustExec(t, ctx, dest, `CREATE TRIGGER refuse_image BEFORE INSERT OR UPDATE ON user_images FOR EACH ROW EXECUTE FUNCTION refuse_image()`)
	generation.Store(8)
	mustExec(t, ctx, src, `UPDATE "actorImage" SET id = id + 100 WHERE id = 101`)
	failedWrite := run("replacement whose row write fails", true)
	if len(failedWrite) != 1 || !slices.Equal(failedWrite[0].paths, []string{mediaroute.UserImage(aliceID, "avatar")}) {
		t.Errorf("a replacement whose row write failed purged %v, want exactly one call naming the avatar URL", failedWrite)
	}
	mustExec(t, ctx, dest, `DROP TRIGGER refuse_image ON user_images`)
	mustExec(t, ctx, dest, `DROP FUNCTION refuse_image()`)
	// The failed row left the ledger untouched, so the next run redoes the
	// replacement and purges again.
	if retry := run("retry after the failed write", true); len(retry) != 1 {
		t.Errorf("the retry purged %v, want exactly one call", retry)
	}

	// ── nothing changed, nothing purged; and no CDN means no hook and no panic ──
	if got := run("settled run", true); len(got) != 0 {
		t.Errorf("a settled re-run asked for %d purges (%v)", len(got), got)
	}
	generation.Store(9)
	mustExec(t, ctx, src, `UPDATE "actorImage" SET id = id + 100 WHERE id = 201`)
	run("replaced without a hook", false)
}
