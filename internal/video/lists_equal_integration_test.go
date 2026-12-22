//go:build integration

package video_test

import (
	"context"
	"fmt"
	"slices"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/vidra/vidra-core/internal/store/sqlcgen"
)

// referenceChannelVideos and referenceRelatedFallback are what
// ListPublicVideosByChannel and ListRelatedVideosFallback were before they
// learned to stop at the page: one pass over every candidate row, one sort.
// They define the right answer for the statements that replaced them.
const referenceChannelVideos = `SELECT v.id, v.channel_id, v.title, v.description, v.privacy, v.state,
       v.created_at, v.updated_at,
       COALESCE(vc.views, 0)::bigint AS views,
       EXISTS (
           SELECT 1 FROM video_files f
           WHERE f.video_id = v.id AND f.kind = 'thumbnail'
       ) AS has_thumbnail,
       c.handle AS channel_handle, c.display_name AS channel_display_name,
       au.display_name AS author_display_name,
       vm.duration_seconds, v.is_sensitive, v.sensitive_flags, v.sensitive_reason, COALESCE(v.peertube_published_at, v.created_at)::timestamptz AS listed_at, v.short_code
FROM videos v
JOIN channels c ON c.id = v.channel_id
JOIN users au ON au.id = c.owner_id
LEFT JOIN video_view_counts vc ON vc.video_id = v.id
LEFT JOIN video_metadata vm ON vm.video_id = v.id
WHERE v.channel_id = $1 AND (v.privacy = 'public' OR (v.privacy = 'internal' AND $2::uuid IS NOT NULL))
  AND v.state = 'published'
  AND NOT EXISTS (SELECT 1 FROM video_blocks b WHERE b.video_id = v.id)
  -- A16 ruling: the per-viewer mute/block clause, verbatim from
  -- ListPublicVideosSorted. It was missing here alone, so a muted account's own
  -- channel page kept listing everything the mute hid everywhere else, and an
  -- autosuggest channel hit linked straight to it. viewer_id is NULL for an
  -- anonymous caller, which makes both NOT EXISTS trivially true.
  AND NOT EXISTS (
      SELECT 1 FROM muted_accounts m
      WHERE m.muter_id = $2 AND m.muted_id = c.owner_id
  )
  AND NOT EXISTS (
      SELECT 1 FROM user_blocks ub
      WHERE ub.blocker_id = $2 AND ub.blocked_id = c.owner_id
  )
  -- Sensitive-content "hide" moved INTO the query (it used to be a Go-side skip
  -- over the whole result set). With a LIMIT that filter has to be in SQL or a
  -- page would silently return fewer rows than asked for and the total would
  -- count rows the caller can never see.
  AND NOT (v.is_sensitive AND vidra_sensitive_hidden(v.is_sensitive, v.sensitive_flags, $3::bool, $2::uuid))
ORDER BY
    CASE WHEN $4::text = 'published_at' THEN COALESCE(v.peertube_published_at, v.created_at) END ASC,
    CASE WHEN $4::text <> 'published_at' THEN COALESCE(v.peertube_published_at, v.created_at) END DESC,
    v.id DESC
LIMIT $6 OFFSET $5
`

const referenceRelatedFallback = `SELECT v.id, v.channel_id, v.title, v.description, v.privacy, v.state,
       v.created_at, v.updated_at,
       COALESCE(vc.views, 0)::bigint AS views,
       EXISTS (
           SELECT 1 FROM video_files f
           WHERE f.video_id = v.id AND f.kind = 'thumbnail'
       ) AS has_thumbnail,
       c.handle AS channel_handle, c.display_name AS channel_display_name,
       au.display_name AS author_display_name,
       vm.duration_seconds, v.is_sensitive, v.sensitive_flags, v.sensitive_reason, COALESCE(v.peertube_published_at, v.created_at)::timestamptz AS listed_at, v.short_code,
       (v.channel_id = $1)::bool AS same_channel
FROM videos v
JOIN channels c ON c.id = v.channel_id
JOIN users au ON au.id = c.owner_id
LEFT JOIN video_view_counts vc ON vc.video_id = v.id
LEFT JOIN video_metadata vm ON vm.video_id = v.id
WHERE v.privacy = 'public' AND v.state = 'published'
  AND v.id <> $2
  AND NOT EXISTS (SELECT 1 FROM video_blocks b WHERE b.video_id = v.id)
  AND NOT EXISTS (
      SELECT 1 FROM muted_accounts m
      WHERE m.muter_id = $3 AND m.muted_id = c.owner_id
  )
  AND NOT EXISTS (
      SELECT 1 FROM user_blocks ub
      WHERE ub.blocker_id = $3 AND ub.blocked_id = c.owner_id
  )
  AND NOT EXISTS (SELECT 1 FROM users u WHERE u.id = c.owner_id AND u.unlisted)
  AND NOT (v.is_sensitive AND vidra_sensitive_hidden(v.is_sensitive, v.sensitive_flags, $4::bool, $3::uuid))
  AND (
      v.channel_id = $1
      OR ($5::text IS NOT NULL AND v.category = $5)
  )
ORDER BY same_channel DESC, views DESC, v.created_at DESC, v.id DESC
LIMIT $6
`

// TestChannelAndRelatedListsMatchTheReferenceStatements compares both
// statements with their reference for every viewer, hide policy, sort, page
// and category: same rows, same card data, same order. The fixture's viewer
// mutes and blocks owners and has a per-flag policy; one owner is unlisted.
func TestChannelAndRelatedListsMatchTheReferenceStatements(t *testing.T) {
	ctx := context.Background()
	st := openStore(t)
	sfx := seedReadPath(t, st, readPathShape{Owners: 40, Videos: 600, Flags: true})
	if _, err := st.Pool.Exec(ctx, `UPDATE users SET unlisted = true WHERE username = 'rpu' || $1 || '_6'`, sfx); err != nil {
		t.Fatalf("unlist an owner: %v", err)
	}
	// Publication times repeat inside a channel, so the id tiebreak decides.
	if _, err := st.Pool.Exec(ctx, `UPDATE videos v SET created_at = date_trunc('week', v.created_at)
		FROM channels c WHERE c.id = v.channel_id AND c.handle LIKE 'rpc' || $1 || '\_%'`, sfx); err != nil {
		t.Fatalf("tie publication times: %v", err)
	}
	var viewer uuid.UUID
	if err := st.Pool.QueryRow(ctx, `SELECT id FROM users WHERE username = 'rpu' || $1 || '_1'`, sfx).Scan(&viewer); err != nil {
		t.Fatalf("pick viewer: %v", err)
	}

	tx, err := st.Pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
	if err != nil {
		t.Fatalf("begin: %v", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	q := sqlcgen.New(tx)

	// Owners 1-8: the viewer, plain ones, the muted (3, 4), the blocked (4, 5)
	// and the unlisted (6). Each channel with one of its videos to exclude.
	type channel struct{ id, video uuid.UUID }
	var channels []channel
	for i := 1; i <= 8; i++ {
		var c channel
		if err := tx.QueryRow(ctx, `SELECT c.id, (SELECT v.id FROM videos v WHERE v.channel_id = c.id ORDER BY v.id LIMIT 1)
			FROM channels c WHERE c.handle = 'rpc' || $1 || '_' || $2::int`, sfx, i).Scan(&c.id, &c.video); err != nil {
			t.Fatalf("pick channel %d: %v", i, err)
		}
		channels = append(channels, c)
	}
	viewers := map[string]pgtype.UUID{"anonymous": {}, "viewer": {Bytes: viewer, Valid: true}}
	compared := 0

	for ci, ch := range channels {
		for vn, v := range viewers {
			for _, hide := range []bool{false, true} {
				for _, sort := range []string{"published_at", "-published_at", ""} {
					for _, pg := range [][2]int32{{24, 0}, {5, 0}, {5, 5}, {5, 13}, {100, 0}, {10, 100}, {0, 0}} {
						label := fmt.Sprintf("channel %d viewer=%s hide=%v sort=%q page=%v", ci+1, vn, hide, sort, pg)
						rows, err := tx.Query(ctx, referenceChannelVideos, ch.id, v, hide, sort, pg[1], pg[0])
						if err != nil {
							t.Fatalf("%s: reference: %v", label, err)
						}
						ref, err := pgx.CollectRows(rows, pgx.RowToStructByPos[sqlcgen.ListPublicVideosByChannelRow])
						if err != nil {
							t.Fatalf("%s: scan reference: %v", label, err)
						}
						page, err := q.ListPublicVideosByChannel(ctx, sqlcgen.ListPublicVideosByChannelParams{
							ChannelID: ch.id, ViewerID: v, HideSensitive: hide, Sort: sort, ResultOffset: pg[1], ResultLimit: pg[0],
						})
						if err != nil {
							t.Fatalf("%s: ListPublicVideosByChannel: %v", label, err)
						}
						want, got := make([]string, 0, len(ref)), make([]string, 0, len(page))
						for _, r := range ref {
							want = append(want, card(r.ID, r.Title, r.ChannelHandle, r.AuthorDisplayName, r.Views, r.HasThumbnail, r.IsSensitive, r.DurationSeconds)+"|"+r.Privacy+"|"+r.ListedAt.String())
						}
						for _, r := range page {
							got = append(got, card(r.ID, r.Title, r.ChannelHandle, r.AuthorDisplayName, r.Views, r.HasThumbnail, r.IsSensitive, r.DurationSeconds)+"|"+r.Privacy+"|"+r.ListedAt.String())
						}
						if !slices.Equal(got, want) {
							t.Errorf("%s: rows differ\n got %v\nwant %v", label, got, want)
						}
						compared += len(want)
					}
				}
			}
		}
	}

	music, gaming, none := "music", "gaming", "no-such-category"
	for ci, ch := range channels {
		for _, exclude := range []uuid.UUID{ch.video, uuid.New()} {
			for _, category := range []*string{nil, &music, &gaming, &none} {
				for vn, v := range viewers {
					for _, hide := range []bool{false, true} {
						for _, limit := range []int32{0, 1, 5, 12, 50, 1000} {
							label := fmt.Sprintf("related: channel %d viewer=%s hide=%v limit=%d", ci+1, vn, hide, limit)
							if category != nil {
								label += " category=" + *category
							}
							rows, err := tx.Query(ctx, referenceRelatedFallback, ch.id, exclude, v, hide, category, limit)
							if err != nil {
								t.Fatalf("%s: reference: %v", label, err)
							}
							ref, err := pgx.CollectRows(rows, pgx.RowToStructByPos[sqlcgen.ListRelatedVideosFallbackRow])
							if err != nil {
								t.Fatalf("%s: scan reference: %v", label, err)
							}
							page, err := q.ListRelatedVideosFallback(ctx, sqlcgen.ListRelatedVideosFallbackParams{
								ChannelID: ch.id, ExcludeID: exclude, ViewerID: v, HideSensitive: hide, Category: category, ResultLimit: limit,
							})
							if err != nil {
								t.Fatalf("%s: ListRelatedVideosFallback: %v", label, err)
							}
							want, got := make([]string, 0, len(ref)), make([]string, 0, len(page))
							for _, r := range ref {
								want = append(want, card(r.ID, r.Title, r.ChannelHandle, r.AuthorDisplayName, r.Views, r.HasThumbnail, r.IsSensitive, r.DurationSeconds)+fmt.Sprintf("|%v", r.SameChannel))
							}
							for _, r := range page {
								got = append(got, card(r.ID, r.Title, r.ChannelHandle, r.AuthorDisplayName, r.Views, r.HasThumbnail, r.IsSensitive, r.DurationSeconds)+fmt.Sprintf("|%v", r.SameChannel))
							}
							if !slices.Equal(got, want) {
								t.Errorf("%s: rows differ\n got %v\nwant %v", label, got, want)
							}
							compared += len(want)
						}
					}
				}
			}
		}
	}
	// An unread fixture would pass every comparison above.
	if compared < 5000 {
		t.Fatalf("only %d rows were compared; the fixture was not read", compared)
	}
}
