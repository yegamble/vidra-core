//go:build integration

// Integration coverage for the backfill's SQL against a live PostgreSQL: the
// keyset listing and, above all, the compare-and-swap guards. Run with:
//
//	DATABASE_URL=postgres://vidra:vidra@localhost:5432/vidra?sslmode=disable \
//	go test -tags=integration ./internal/imagebackfill/
package imagebackfill

import (
	"bytes"
	"context"
	"os"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/vidra/vidra-core/internal/imagenorm"
	"github.com/vidra/vidra-core/internal/media"
	"github.com/vidra/vidra-core/internal/storage"
	"github.com/vidra/vidra-core/internal/store"
	"github.com/vidra/vidra-core/internal/store/sqlcgen"
)

func TestBackfillAgainstPostgres(t *testing.T) {
	dsn := os.Getenv("DATABASE_URL")
	if dsn == "" {
		t.Skip("DATABASE_URL not set; skipping integration test")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	st, err := store.New(ctx, dsn)
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	t.Cleanup(st.Close)
	blobs, err := storage.NewLocal(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := st.Pool.Exec(ctx, sql, args...); err != nil {
			t.Fatalf("%s: %v", sql, err)
		}
	}

	suffix := uuid.NewString()[:8]
	var user, channel, video, playlist uuid.UUID
	scan := func(dst *uuid.UUID, sql string, args ...any) {
		t.Helper()
		if err := st.Pool.QueryRow(ctx, sql, args...).Scan(dst); err != nil {
			t.Fatalf("%s: %v", sql, err)
		}
	}
	scan(&user, `INSERT INTO users (username, email, password_hash) VALUES ($1, $2, 'x') RETURNING id`, "bf-"+suffix, "bf-"+suffix+"@example.test")
	t.Cleanup(func() { _, _ = st.Pool.Exec(context.Background(), `DELETE FROM users WHERE id = $1`, user) })
	scan(&channel, `INSERT INTO channels (owner_id, handle, display_name) VALUES ($1, $2, 'Bf') RETURNING id`, user, "bf_"+suffix)
	scan(&video, `INSERT INTO videos (channel_id, title, privacy, state) VALUES ($1, 't', 'public', 'published') RETURNING id`, channel)
	scan(&playlist, `INSERT INTO playlists (owner_id, title, visibility, thumbnail_ext) VALUES ($1, 'p', 'public', 'jpg') RETURNING id`, user)

	huge := jpegBytes(t, 1400, 1000)
	put := func(key string) {
		t.Helper()
		if _, err := blobs.Put(ctx, key, bytes.NewReader(huge)); err != nil {
			t.Fatal(err)
		}
	}
	userKey := "avatars/users/" + user.String() + ".jpg"
	chanKey := "banners/channels/" + channel.String() + ".jpg"
	posterKey := media.VideoThumbnailKey(video)
	coverKey := media.PlaylistThumbnailKey(playlist, "jpg")
	for _, k := range []string{userKey, chanKey, coverKey} {
		put(k)
	}
	// A poster is only rewritten when it is over its 1920 px box (an in-bound
	// image the encoder wrote is "already fine"), so it needs a bigger fixture
	// than the 512 px avatar one; the earlier run of this test failed here.
	hugePoster := jpegBytes(t, 2400, 1500)
	if _, err := blobs.Put(ctx, posterKey, bytes.NewReader(hugePoster)); err != nil {
		t.Fatal(err)
	}
	exec(`INSERT INTO user_images (user_id, kind, storage_key, content_type, size_bytes) VALUES ($1,'avatar',$2,'image/jpeg',$3)`, user, userKey, len(huge))
	exec(`INSERT INTO channel_images (channel_id, kind, storage_key, content_type, size_bytes) VALUES ($1,'banner',$2,'image/jpeg',$3)`, channel, chanKey, len(huge))
	exec(`INSERT INTO video_files (video_id, kind, storage_key, content_type, size_bytes, sha256) VALUES ($1,'thumbnail',$2,'image/jpeg',$3,'old')`, video, posterKey, len(hugePoster))
	// A reference-mode poster for another video must be left alone.
	var video2 uuid.UUID
	scan(&video2, `INSERT INTO videos (channel_id, title, privacy, state) VALUES ($1, 't', 'public', 'published') RETURNING id`, channel)
	put("thumbnails/imported-source.jpg")
	exec(`INSERT INTO video_files (video_id, kind, storage_key, content_type, size_bytes) VALUES ($1,'thumbnail','thumbnails/imported-source.jpg','image/jpeg',$2)`, video2, len(huge))

	run := func(apply bool) *Report {
		rep, err := Run(ctx, Config{Apply: apply, PageSize: 1}, Deps{
			Blobs: blobs, Log: quiet(),
			Sources: Sources(st.Queries(), nil),
		})
		if err != nil {
			t.Fatal(err)
		}
		return rep
	}

	// Other rows may exist in a shared database; assert on THIS test's rows.
	run(false)
	var n int64
	if err := st.Pool.QueryRow(ctx, `SELECT size_bytes FROM user_images WHERE user_id=$1`, user).Scan(&n); err != nil || n != int64(len(huge)) {
		t.Fatalf("dry run changed the row: %d %v", n, err)
	}

	run(true)
	var size int64
	var sha string
	var updated, created time.Time
	if err := st.Pool.QueryRow(ctx, `SELECT size_bytes, updated_at, created_at FROM user_images WHERE user_id=$1`, user).Scan(&size, &updated, &created); err != nil {
		t.Fatal(err)
	}
	if size >= int64(len(huge)) || !updated.After(created) {
		t.Fatalf("user avatar: size=%d updated=%v created=%v", size, updated, created)
	}
	if err := st.Pool.QueryRow(ctx, `SELECT size_bytes, sha256 FROM video_files WHERE video_id=$1`, video).Scan(&size, &sha); err != nil || sha == "old" || len(sha) != 64 || size >= int64(len(hugePoster)) {
		t.Fatalf("poster row: size=%d sha=%q err=%v", size, sha, err)
	}
	if err := st.Pool.QueryRow(ctx, `SELECT size_bytes FROM video_files WHERE video_id=$1`, video2).Scan(&size); err != nil || size != int64(len(huge)) {
		t.Fatalf("a reference-mode poster was rewritten: %d %v", size, err)
	}
	if rc, err := blobs.Open(ctx, "thumbnails/imported-source.jpg"); err != nil {
		t.Fatal(err)
	} else {
		_ = rc.Close()
	}

	// Second run: nothing left to do for the rows this test owns.
	rep := run(true)
	if s := rep.Classes[imagenorm.Avatar]; s == nil || s.AlreadyFine < 1 {
		t.Fatalf("second run: %+v", rep.Classes)
	}
	var ext string
	if err := st.Pool.QueryRow(ctx, `SELECT thumbnail_ext FROM playlists WHERE id=$1`, playlist).Scan(&ext); err != nil || ext != "jpg" {
		t.Fatalf("cover ext %q %v", ext, err)
	}
	// The compare-and-swap refuses a row that moved on since it was listed.
	var fileID uuid.UUID
	scan(&fileID, `SELECT id FROM video_files WHERE video_id=$1 AND kind='thumbnail'`, video)
	rows, err := st.Queries().SwapPosterRowForBackfill(ctx, sqlcgen.SwapPosterRowForBackfillParams{
		NewContentType: "image/jpeg", NewSizeBytes: 1, NewSha256: "x", ID: fileID, StorageKey: posterKey, OldSizeBytes: 1, OldSha256: "stale"})
	if err != nil || rows != 0 {
		t.Fatalf("stale swap applied: rows=%d err=%v", rows, err)
	}
}
