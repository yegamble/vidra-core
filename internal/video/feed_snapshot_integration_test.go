//go:build integration

package video_test

import (
	"context"
	"slices"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/vidra/vidra-core/internal/store/sqlcgen"
)

// TestFeedSnapshotMatchesTheLiveRanking holds the precomputed trending
// and popular orders to the statement they replace. Inside one transaction now() stands
// still, so a snapshot taken there must page exactly like the live ranking for
// every viewer and policy. It then shows what a stale snapshot may and may not
// do: keep an old order, but never show a video that has since been hidden.
// The transaction rolls back, so no other test sees the snapshot.
func TestFeedSnapshotMatchesTheLiveRanking(t *testing.T) {
	for sort, s := range map[string]struct {
		table   string
		refresh func(*sqlcgen.Queries, context.Context, int32) (int64, error)
		list    listSnapshot
	}{
		"trending": {"trending_videos", (*sqlcgen.Queries).RefreshTrendingSnapshot, (*sqlcgen.Queries).ListTrendingSnapshot},
		"popular": {"popular_videos", (*sqlcgen.Queries).RefreshPopularSnapshot, func(q *sqlcgen.Queries, ctx context.Context, arg sqlcgen.ListTrendingSnapshotParams) ([]sqlcgen.ListTrendingSnapshotRow, error) {
			page, err := q.ListPopularSnapshot(ctx, sqlcgen.ListPopularSnapshotParams(arg))
			rows := make([]sqlcgen.ListTrendingSnapshotRow, len(page))
			for i, r := range page {
				rows[i] = sqlcgen.ListTrendingSnapshotRow(r)
			}
			return rows, err
		}},
	} {
		t.Run(sort, func(t *testing.T) { testFeedSnapshot(t, sort, s.table, s.refresh, s.list) })
	}
}

type listSnapshot func(*sqlcgen.Queries, context.Context, sqlcgen.ListTrendingSnapshotParams) ([]sqlcgen.ListTrendingSnapshotRow, error)

func testFeedSnapshot(t *testing.T, sort, table string, refreshStmt func(*sqlcgen.Queries, context.Context, int32) (int64, error), list listSnapshot) {
	ctx := context.Background()
	st := openStore(t)
	sfx := seedReadPath(t, st, readPathShape{Owners: 40, Videos: 600, Flags: true})
	tx, err := st.Pool.Begin(ctx)
	if err != nil {
		t.Fatalf("begin: %v", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	q := sqlcgen.New(tx)
	exec := func(what, sql string, args ...any) {
		t.Helper()
		if _, err := tx.Exec(ctx, sql, args...); err != nil {
			t.Fatalf("%s: %v", what, err)
		}
	}
	var viewer uuid.UUID
	if err := tx.QueryRow(ctx, `SELECT id FROM users WHERE username = 'rpu' || $1 || '_1'`, sfx).Scan(&viewer); err != nil {
		t.Fatalf("pick viewer: %v", err)
	}
	exec("unlist an owner", `UPDATE users SET unlisted = true WHERE username = 'rpu' || $1 || '_6'`, sfx)
	exec("internal videos", `UPDATE videos v SET privacy = 'internal' FROM channels c
		WHERE c.id = v.channel_id AND c.handle LIKE 'rpc' || $1 || '\_%' AND v.title LIKE '%9'`, sfx)

	ids := func(authed, hide bool, limit, offset int32) (snapshot, live []string) {
		t.Helper()
		who := pgtype.UUID{Bytes: viewer, Valid: authed}
		got, err := list(q, ctx, sqlcgen.ListTrendingSnapshotParams{ViewerID: who, HideSensitive: hide, ResultLimit: limit, ResultOffset: offset})
		if err != nil {
			t.Fatalf("list snapshot: %v", err)
		}
		want, err := q.ListPublicVideosSorted(ctx, sqlcgen.ListPublicVideosSortedParams{Sort: sort, ViewerID: who, HideSensitive: hide, ResultLimit: limit, ResultOffset: offset})
		if err != nil {
			t.Fatalf("ListPublicVideosSorted: %v", err)
		}
		for _, r := range got {
			snapshot = append(snapshot, card(r.ID, r.Title, r.ChannelHandle, r.AuthorDisplayName, r.Views, r.HasThumbnail, r.IsSensitive, r.DurationSeconds))
		}
		for _, r := range want {
			live = append(live, card(r.ID, r.Title, r.ChannelHandle, r.AuthorDisplayName, r.Views, r.HasThumbnail, r.IsSensitive, r.DurationSeconds))
		}
		return snapshot, live
	}
	refresh := func(size int32) int64 {
		t.Helper()
		n, err := refreshStmt(q, ctx, size)
		if err != nil {
			t.Fatalf("refresh %s (%d): %v", sort, size, err)
		}
		return n
	}
	stored := func() (n int) {
		t.Helper()
		if err := tx.QueryRow(ctx, `SELECT count(*) FROM `+table).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}

	const size = 400
	if n := refresh(size); n != size || stored() != size {
		t.Fatalf("first refresh wrote %d positions and stored %d, want %d", n, stored(), size)
	}
	for _, authed := range []bool{false, true} {
		for _, hide := range []bool{false, true} {
			for _, pg := range [][2]int32{{24, 0}, {24, 24}, {7, 53}} {
				got, want := ids(authed, hide, pg[0], pg[1])
				if len(want) != int(pg[0]) || !slices.Equal(got, want) {
					t.Errorf("authed=%v hide=%v page=%v: snapshot and live ranking differ\n got %v\nwant %v", authed, hide, pg, got, want)
				}
			}
		}
	}
	if n := refresh(size); n != 0 {
		t.Errorf("an unchanged order rewrote %d positions, want 0", n)
	}

	// Stale order, live visibility.
	var top [2]uuid.UUID
	for i := range top {
		row := tx.QueryRow(ctx, `SELECT t.video_id FROM `+table+` t JOIN videos v ON v.id = t.video_id
			WHERE v.privacy = 'public' AND NOT v.is_sensitive ORDER BY t.position OFFSET $1 LIMIT 1`, i)
		if err := row.Scan(&top[i]); err != nil {
			t.Fatal(err)
		}
	}
	listed := func(id uuid.UUID) bool {
		rows, err := list(q, ctx, sqlcgen.ListTrendingSnapshotParams{ResultLimit: size})
		if err != nil {
			t.Fatal(err)
		}
		return slices.ContainsFunc(rows, func(r sqlcgen.ListTrendingSnapshotRow) bool { return r.ID == id })
	}
	if !listed(top[0]) || !listed(top[1]) {
		t.Fatal("the fixture's top videos are not listed to begin with")
	}
	exec("block", `INSERT INTO video_blocks (video_id) VALUES ($1)`, top[0])
	exec("make private", `UPDATE videos SET privacy = 'private' WHERE id = $1`, top[1])
	if listed(top[0]) || listed(top[1]) {
		t.Error("a video hidden after the refresh is still on the feed")
	}
	refresh(size)
	if got, want := ids(false, false, 24, 0); !slices.Equal(got, want) {
		t.Errorf("after the next refresh the order is still not the live one\n got %v\nwant %v", got, want)
	}

	// Shrinking drops the tail; an instance that fits has no snapshot at all.
	if refresh(100); stored() != 100 {
		t.Errorf("a snapshot of 100 stores %d positions", stored())
	}
	if refresh(1 << 30); stored() != 0 {
		t.Errorf("an instance smaller than the snapshot keeps %d positions, want none", stored())
	}
}
