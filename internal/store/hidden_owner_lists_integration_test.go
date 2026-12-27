//go:build integration

package store

import (
	"context"
	"slices"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/vidra/vidra-core/internal/store/sqlcgen"
)

// Every public list must drop a video while its owner is banned or closed, and
// show it again afterwards. The predicate is repeated in each statement, so each
// statement is asked. The search index is not among them: it ignores account
// status by design, and its results pass through "search hydration" here.
func TestHiddenOwnerLeavesEveryList(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	st, err := New(ctx, dsn(t))
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	defer st.Close()
	// One REPEATABLE READ transaction, so the rows other packages commit while
	// this runs stay out of it. READ COMMITTED would not do that: each statement
	// there sees whatever was committed before it, and the totals below would
	// be compared across two different sets of other packages' videos.
	tx, err := st.Pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(context.Background()) }()
	q := sqlcgen.New(tx)
	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := tx.Exec(ctx, sql, args...); err != nil {
			t.Fatalf("%s: %v", sql, err)
		}
	}
	owner, viewer, channel, source, video, playlist := uuid.New(), uuid.New(), uuid.New(), uuid.New(), uuid.New(), uuid.New()
	for _, id := range []uuid.UUID{owner, viewer} {
		exec(`INSERT INTO users (id, username, email, password_hash) VALUES ($1::uuid, $1::text, $1::text || '@example.test', 'x')`, id)
	}
	exec(`INSERT INTO channels (id, owner_id, handle, display_name) VALUES ($1::uuid, $2, $1::text, 'c')`, channel, owner)
	for _, id := range []uuid.UUID{source, video} {
		exec(`INSERT INTO videos (id, channel_id, title, privacy, state, category) VALUES ($1::uuid, $2, 'zyxgarden ' || $1::text, 'public', 'published', 'music')`, id, channel)
	}
	// Somebody else's videos: a snapshot is only filled when there are more
	// candidates than it holds.
	exec(`INSERT INTO channels (id, owner_id, handle, display_name) VALUES ($1::uuid, $1, 'v' || $1::text, 'v')`, viewer)
	exec(`INSERT INTO videos (channel_id, title, privacy, state) SELECT $1, 'other', 'public', 'published' FROM generate_series(1, 2)`, viewer)
	// Enough views to lead the ranked lists whatever else the database holds.
	exec(`INSERT INTO video_view_counts (video_id, views) VALUES ($1, 4000000000000)`, video)
	// And enough on the others to lead once the owner is hidden. A refresh
	// stores whichever video leads; were that another package's, its test
	// could delete it under the refresh and the snapshot's foreign key fail.
	exec(`INSERT INTO video_view_counts (video_id, views) SELECT id, 3000000000000 FROM videos WHERE channel_id = $1`, viewer)
	exec(`INSERT INTO channel_follows (follower_id, channel_id) VALUES ($1, $2)`, viewer, channel)
	exec(`INSERT INTO playlists (id, owner_id, channel_id, title, visibility) VALUES ($1, $2, $2, 'p', 'public')`, playlist, viewer)
	exec(`INSERT INTO playlist_items (playlist_id, video_id, position) VALUES ($1, $2, 0)`, playlist, video)
	exec(`INSERT INTO saved_videos (user_id, video_id) VALUES ($1, $2)`, viewer, video)
	exec(`INSERT INTO watch_history (user_id, video_id, position_seconds) VALUES ($1, $2, 30)`, viewer, video)

	as := pgtype.UUID{Bytes: viewer, Valid: true}
	music, word := "music", "zyxgarden"
	const n = 100
	lists := map[string]func() ([]uuid.UUID, error){
		"feed": func() ([]uuid.UUID, error) {
			r, err := q.ListPublicVideosSorted(ctx, sqlcgen.ListPublicVideosSortedParams{Sort: "views", ResultLimit: n})
			return listed(r, func(v sqlcgen.ListPublicVideosSortedRow) uuid.UUID { return v.ID }), err
		},
		"recent": func() ([]uuid.UUID, error) {
			r, err := q.ListPublicVideosRecent(ctx, sqlcgen.ListPublicVideosRecentParams{ResultLimit: n})
			return listed(r, func(v sqlcgen.ListPublicVideosRecentRow) uuid.UUID { return v.ID }), err
		},
		"ranked": func() ([]uuid.UUID, error) {
			r, err := q.ListPublicVideosRanked(ctx, sqlcgen.ListPublicVideosRankedParams{Sort: "views", ResultLimit: n})
			return listed(r, func(v sqlcgen.ListPublicVideosRankedRow) uuid.UUID { return v.ID }), err
		},
		"recent, signed in": func() ([]uuid.UUID, error) {
			r, err := q.ListPublicVideosRecentViewer(ctx, sqlcgen.ListPublicVideosRecentViewerParams{ViewerID: viewer, ResultLimit: n})
			return listed(r, func(v sqlcgen.ListPublicVideosRecentViewerRow) uuid.UUID { return v.ID }), err
		},
		"ranked, signed in": func() ([]uuid.UUID, error) {
			r, err := q.ListPublicVideosRankedViewer(ctx, sqlcgen.ListPublicVideosRankedViewerParams{ViewerID: viewer, Sort: "views", ResultLimit: n})
			return listed(r, func(v sqlcgen.ListPublicVideosRankedViewerRow) uuid.UUID { return v.ID }), err
		},
		"channel": func() ([]uuid.UUID, error) {
			r, err := q.ListPublicVideosByChannel(ctx, sqlcgen.ListPublicVideosByChannelParams{ChannelID: channel, Sort: "-published_at", ResultLimit: n})
			return listed(r, func(v sqlcgen.ListPublicVideosByChannelRow) uuid.UUID { return v.ID }), err
		},
		"channel, oldest first": func() ([]uuid.UUID, error) {
			r, err := q.ListPublicVideosByChannel(ctx, sqlcgen.ListPublicVideosByChannelParams{ChannelID: channel, Sort: "published_at", ResultLimit: n})
			return listed(r, func(v sqlcgen.ListPublicVideosByChannelRow) uuid.UUID { return v.ID }), err
		},
		"account": func() ([]uuid.UUID, error) {
			r, err := q.ListPublicVideosByOwner(ctx, sqlcgen.ListPublicVideosByOwnerParams{OwnerID: owner, Sort: "-published_at", ResultLimit: n})
			return listed(r, func(v sqlcgen.ListPublicVideosByOwnerRow) uuid.UUID { return v.ID }), err
		},
		"search hydration": func() ([]uuid.UUID, error) {
			r, err := q.ListPublicVideosByIDs(ctx, sqlcgen.ListPublicVideosByIDsParams{Ids: []uuid.UUID{video}})
			return listed(r, func(v sqlcgen.ListPublicVideosByIDsRow) uuid.UUID { return v.ID }), err
		},
		"local search": func() ([]uuid.UUID, error) {
			r, err := q.SearchPublicVideos(ctx, sqlcgen.SearchPublicVideosParams{Query: word, ResultLimit: n})
			return listed(r, func(v sqlcgen.SearchPublicVideosRow) uuid.UUID { return v.ID }), err
		},
		"local search, scan": func() ([]uuid.UUID, error) {
			r, err := q.SearchPublicVideosScan(ctx, sqlcgen.SearchPublicVideosScanParams{Query: word, ResultLimit: n})
			return listed(r, func(v sqlcgen.SearchPublicVideosScanRow) uuid.UUID { return v.ID }), err
		},
		"related": func() ([]uuid.UUID, error) {
			r, err := q.ListRelatedVideosFallback(ctx, sqlcgen.ListRelatedVideosFallbackParams{ChannelID: channel, ExcludeID: source, Category: &music, ResultLimit: n})
			return listed(r, func(v sqlcgen.ListRelatedVideosFallbackRow) uuid.UUID { return v.ID }), err
		},
		"related, other channel": func() ([]uuid.UUID, error) {
			r, err := q.ListRelatedVideosFallback(ctx, sqlcgen.ListRelatedVideosFallbackParams{ChannelID: uuid.New(), ExcludeID: source, Category: &music, ResultLimit: n})
			return listed(r, func(v sqlcgen.ListRelatedVideosFallbackRow) uuid.UUID { return v.ID }), err
		},
		"subscriptions": func() ([]uuid.UUID, error) {
			r, err := q.ListSubscriptionVideos(ctx, sqlcgen.ListSubscriptionVideosParams{FollowerID: viewer, ResultLimit: n})
			return listed(r, func(v sqlcgen.ListSubscriptionVideosRow) uuid.UUID { return v.ID }), err
		},
		"playlist": func() ([]uuid.UUID, error) {
			r, err := q.ListPlaylistItems(ctx, sqlcgen.ListPlaylistItemsParams{PlaylistID: playlist, ViewerID: as, ResultLimit: n})
			return listed(r, func(v sqlcgen.ListPlaylistItemsRow) uuid.UUID { return v.ID }), err
		},
		"saved": func() ([]uuid.UUID, error) {
			r, err := q.ListSavedVideos(ctx, sqlcgen.ListSavedVideosParams{UserID: viewer, ResultLimit: n})
			return listed(r, func(v sqlcgen.ListSavedVideosRow) uuid.UUID { return v.ID }), err
		},
		"history": func() ([]uuid.UUID, error) {
			r, err := q.ListWatchHistory(ctx, sqlcgen.ListWatchHistoryParams{UserID: viewer, ResultLimit: n})
			return listed(r, func(v sqlcgen.ListWatchHistoryRow) uuid.UUID { return v.ID }), err
		},
		"continue watching": func() ([]uuid.UUID, error) {
			r, err := q.ListWatchHistoryInProgress(ctx, sqlcgen.ListWatchHistoryInProgressParams{UserID: viewer, ResultLimit: n})
			return listed(r, func(v sqlcgen.ListWatchHistoryInProgressRow) uuid.UUID { return v.ID }), err
		},
	}
	// The snapshots are read twice: filled before the owner was hidden, when the
	// reader has to drop the video, and refilled after, when it is not stored.
	snapshots := map[string]func() ([]uuid.UUID, error){
		"trending": func() ([]uuid.UUID, error) {
			r, err := q.ListTrendingSnapshot(ctx, sqlcgen.ListTrendingSnapshotParams{ResultLimit: n})
			return listed(r, func(v sqlcgen.ListTrendingSnapshotRow) uuid.UUID { return v.ID }), err
		},
		"popular": func() ([]uuid.UUID, error) {
			r, err := q.ListPopularSnapshot(ctx, sqlcgen.ListPopularSnapshotParams{ResultLimit: n})
			return listed(r, func(v sqlcgen.ListPopularSnapshotRow) uuid.UUID { return v.ID }), err
		},
	}
	refresh := func() {
		t.Helper()
		if _, err := q.RefreshTrendingSnapshot(ctx, 1); err != nil {
			t.Fatal(err)
		}
		if _, err := q.RefreshPopularSnapshot(ctx, 1); err != nil {
			t.Fatal(err)
		}
	}
	// Totals that other packages' videos count towards, so they only have to drop.
	totals := map[string]func() (int64, error){
		"instance": func() (int64, error) { return q.CountPublicVideos(ctx) },
		"local":    func() (int64, error) { return q.CountPublicVideosLocal(ctx, sqlcgen.CountPublicVideosLocalParams{}) },
		"feed":     func() (int64, error) { return q.CountPublicVideosSorted(ctx, sqlcgen.CountPublicVideosSortedParams{}) },
		"feed, signed in": func() (int64, error) {
			return q.CountPublicVideosViewer(ctx, sqlcgen.CountPublicVideosViewerParams{ViewerID: viewer})
		},
		"local search": func() (int64, error) {
			return q.CountSearchPublicVideos(ctx, sqlcgen.CountSearchPublicVideosParams{Query: word})
		},
		"local search, scan": func() (int64, error) {
			return q.CountSearchPublicVideosScan(ctx, sqlcgen.CountSearchPublicVideosScanParams{Query: word})
		},
		"playlist badge": func() (int64, error) {
			p, err := q.GetPlaylistByID(ctx, playlist)
			return p.VideoCount, err
		},
		"playlist badge, own list": func() (int64, error) {
			p, err := q.ListPlaylistsByOwner(ctx, sqlcgen.ListPlaylistsByOwnerParams{OwnerID: viewer, ResultLimit: 1})
			return p[0].VideoCount, err
		},
		"playlist badge, channel tab": func() (int64, error) {
			p, err := q.ListPlaylistsByChannel(ctx, sqlcgen.ListPlaylistsByChannelParams{ChannelID: viewer, ResultLimit: 1})
			return p[0].VideoCount, err
		},
		"playlist badge, export": func() (int64, error) {
			p, err := q.ListPlaylistsByOwnerForExport(ctx, viewer)
			return p[0].VideoCount, err
		},
	}
	before := map[string]int64{}
	for name, total := range totals {
		if before[name], err = total(); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
	}
	// The totals beside those lists.
	counts := map[string]func() (int64, error){
		"channel": func() (int64, error) {
			return q.CountPublicVideosByChannelVisible(ctx, sqlcgen.CountPublicVideosByChannelVisibleParams{ChannelID: channel})
		},
		"account": func() (int64, error) {
			return q.CountPublicVideosByOwnerVisible(ctx, sqlcgen.CountPublicVideosByOwnerVisibleParams{OwnerID: owner})
		},
		"subscriptions": func() (int64, error) {
			return q.CountSubscriptionVideos(ctx, viewer)
		},
		"playlist": func() (int64, error) {
			return q.CountPlaylistItems(ctx, sqlcgen.CountPlaylistItemsParams{PlaylistID: playlist, ViewerID: as})
		},
		"saved":             func() (int64, error) { return q.CountSavedVideos(ctx, viewer) },
		"history":           func() (int64, error) { return q.CountWatchHistory(ctx, viewer) },
		"continue watching": func() (int64, error) { return q.CountWatchHistoryInProgress(ctx, viewer) },
	}
	check := func(when string, shown bool) {
		t.Helper()
		for name, list := range lists {
			ids, err := list()
			if err != nil {
				t.Fatalf("%s: %s: %v", when, name, err)
			}
			if got := slices.Contains(ids, video); got != shown {
				t.Errorf("%s: %s lists the video = %v, want %v", when, name, got, shown)
			}
		}
		for name, count := range counts {
			if got, err := count(); err != nil || (got > 0) != shown {
				t.Errorf("%s: %s total = (%d, %v), want shown %v", when, name, got, err, shown)
			}
		}
	}
	for name, list := range snapshots {
		lists[name] = list
	}
	refresh()
	check("before", true)
	exec(`UPDATE users SET is_active = FALSE WHERE id = $1`, owner)
	check("hidden", false)
	for name, total := range totals {
		if got, err := total(); err != nil || got >= before[name] {
			t.Errorf("hidden: %s total = (%d, %v), want fewer than %d", name, got, err, before[name])
		}
	}
	if sent, err := q.NotifyFollowersOfNewVideo(ctx, video); err != nil || sent != 0 {
		t.Errorf("hidden: %d followers notified (%v), want 0", sent, err)
	}
	refresh()
	for _, table := range []string{"trending_videos", "popular_videos"} {
		var stored bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM `+table+` WHERE video_id = $1)`, video).Scan(&stored); err != nil || stored {
			t.Errorf("hidden: %s stores the video = (%v, %v)", table, stored, err)
		}
	}
	exec(`UPDATE users SET is_active = TRUE WHERE id = $1`, owner)
	refresh()
	check("restored", true)
}

func listed[R any](rows []R, id func(R) uuid.UUID) []uuid.UUID {
	out := make([]uuid.UUID, 0, len(rows))
	for _, r := range rows {
		out = append(out, id(r))
	}
	return out
}
