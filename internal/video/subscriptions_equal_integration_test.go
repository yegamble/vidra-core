//go:build integration

package video_test

import (
	"context"
	"fmt"
	"slices"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/vidra/vidra-core/internal/store/sqlcgen"
)

// referenceSubscriptionVideos is what ListSubscriptionVideos was before it
// learned to pick the page first: every followed row built with its card data,
// then sorted. It defines the right answer for the statement that replaced it.
// Its parameters are (follower, local_only, offset, limit).
const referenceSubscriptionVideos = `SELECT feed.id, feed.remote, feed.channel_id, feed.title, feed.description,
       feed.privacy, feed.state, feed.created_at, feed.updated_at, feed.views,
       feed.has_thumbnail, feed.channel_handle, feed.channel_display_name,
       feed.author_display_name,
       feed.duration_seconds, feed.domain, feed.watch_url, feed.stream_url,
       feed.is_sensitive, feed.sensitive_flags, feed.sensitive_reason, feed.listed_at, feed.short_code
FROM (
    SELECT v.id,
           false AS remote,
           v.channel_id,
           v.title, v.description, v.privacy, v.state,
           v.created_at, v.updated_at,
           COALESCE(vc.views, 0)::bigint AS views,
           EXISTS (
               SELECT 1 FROM video_files f
               WHERE f.video_id = v.id AND f.kind = 'thumbnail'
           ) AS has_thumbnail,
           c.handle AS channel_handle, c.display_name AS channel_display_name,
           au.display_name AS author_display_name,
           vm.duration_seconds,
           ''::text AS domain,
           ''::text AS watch_url,
           NULL::text AS stream_url,
           v.is_sensitive, v.sensitive_flags,
           v.sensitive_reason,
           COALESCE(v.peertube_published_at, v.created_at)::timestamptz AS listed_at, v.short_code
    FROM videos v
    JOIN channels c ON c.id = v.channel_id
    JOIN users au ON au.id = c.owner_id
    LEFT JOIN video_view_counts vc ON vc.video_id = v.id
    LEFT JOIN video_metadata vm ON vm.video_id = v.id
    WHERE v.privacy IN ('public', 'internal') AND v.state = 'published'
      AND NOT EXISTS (SELECT 1 FROM video_blocks b WHERE b.video_id = v.id)
      AND NOT EXISTS (
          SELECT 1 FROM muted_accounts m
          WHERE m.muter_id = $1 AND m.muted_id = c.owner_id
      )
      -- §13: owners the follower has BLOCKED are hidden too.
      AND NOT EXISTS (
          SELECT 1 FROM user_blocks ub
          WHERE ub.blocker_id = $1 AND ub.blocked_id = c.owner_id
      )
      AND v.channel_id IN (
          SELECT channel_id FROM channel_follows WHERE follower_id = $1
      )
    UNION ALL
    SELECT rv.id,
           true AS remote,
           '00000000-0000-0000-0000-000000000000'::uuid AS channel_id,
           rv.title, rv.description, ''::text AS privacy, ''::text AS state,
           COALESCE(rv.published_at, rv.fetched_at) AS created_at, rv.updated_at,
           0::bigint AS views,
           (rv.thumbnail_key IS NOT NULL) AS has_thumbnail,
           (ra.preferred_username || '@' || ra.domain)::text AS channel_handle,
           ra.preferred_username AS channel_display_name,
           ''::text AS author_display_name,
           rv.duration_seconds,
           ra.domain,
           rv.watch_url,
           rv.stream_url,
           rv.is_sensitive, rv.sensitive_flags,
           ''::text AS sensitive_reason,
           COALESCE(rv.published_at, rv.fetched_at)::timestamptz AS listed_at, ''::text AS short_code
    FROM remote_videos rv
    JOIN remote_actors ra ON ra.actor_url = rv.remote_actor_url
    -- local_only is the zero-value-safe polarity: a caller that sets nothing
    -- (every direct query user) keeps the remote branch.
    WHERE NOT $2::bool
      AND EXISTS (
          SELECT 1 FROM remote_channel_follows rcf
          WHERE rcf.user_id = $1
            AND rcf.remote_actor_url = rv.remote_actor_url
            AND rcf.state = 'accepted'
      )
      AND NOT EXISTS (SELECT 1 FROM blocked_instances bi WHERE bi.domain = ra.domain)
      AND NOT EXISTS (SELECT 1 FROM remote_video_blocks rb WHERE rb.remote_video_id = rv.id)
      AND NOT EXISTS (
          SELECT 1 FROM muted_instances mi
          WHERE mi.muter_id = $1 AND mi.domain = ra.domain
      )
      -- The per-remote-ACCOUNT block (A29-F7, migration 0138). Before it, the
      -- only control a viewer had against one remote person was blocking their
      -- whole instance — one troll costing them every creator on that server.
      -- One-directional like every other viewer control: it hides them from the
      -- blocker, not the blocker from them.
      --
      -- Read through remote_actor_block_reach (0142), which is where "blocked
      -- for this reader" is defined ONCE: it expands a block of an ACCOUNT along
      -- attributedTo to every channel actor that account owns — the rehearsal's
      -- finding that a block of @name@domain hid nothing because the videos are
      -- attributed to the Group — and unions in the admin's instance-wide
      -- per-actor blocks as rows with a NULL blocker_id, which is why the
      -- predicate reads "mine OR everyone's". A NULL viewer (anonymous) keeps
      -- only the admin half, which is exactly the difference between the scopes.
      AND NOT EXISTS (
          SELECT 1 FROM remote_actor_block_reach rab
          WHERE (rab.blocker_id = $1 OR rab.blocker_id IS NULL)
            AND rab.actor_url = rv.remote_actor_url
      )
) AS feed
ORDER BY feed.listed_at DESC, feed.id DESC
LIMIT $4 OFFSET $3
`

// TestSubscriptionFeedMatchesTheReferenceStatement compares the subscriptions
// feed with its reference for every page, with and without the remote half:
// same rows, same card data, same order. The viewer follows local channels
// (among them a muted, a blocked and an unlisted owner) and remote actors whose
// follow is accepted, pending, on a muted instance, and one blocked video.
func TestSubscriptionFeedMatchesTheReferenceStatement(t *testing.T) {
	ctx := context.Background()
	st := openStore(t)
	sfx := seedReadPath(t, st, readPathShape{Owners: 40, Videos: 600, Flags: true})
	exec := func(what, sql string, args ...any) {
		t.Helper()
		if _, err := st.Pool.Exec(ctx, sql, args...); err != nil {
			t.Fatalf("seed %s: %v", what, err)
		}
	}
	var viewer uuid.UUID
	if err := st.Pool.QueryRow(ctx, `SELECT id FROM users WHERE username = 'rpu' || $1 || '_1'`, sfx).Scan(&viewer); err != nil {
		t.Fatalf("pick viewer: %v", err)
	}
	exec("unlist an owner", `UPDATE users SET unlisted = true WHERE username = 'rpu' || $1 || '_6'`, sfx)
	// Owners 2-13: plain ones, the muted (3, 4), the blocked (4, 5), the unlisted (6).
	exec("follows", `INSERT INTO channel_follows (follower_id, channel_id)
		SELECT $2, c.id FROM channels c
		WHERE c.handle IN (SELECT 'rpc' || $1 || '_' || i FROM generate_series(2, 13) AS i)`, sfx, viewer)
	// Publication times repeat, so the id tiebreak decides; remote rows share them.
	exec("tie publication times", `UPDATE videos v SET created_at = date_trunc('week', v.created_at)
		FROM channels c WHERE c.id = v.channel_id AND c.handle LIKE 'rpc' || $1 || '\_%'`, sfx)

	actor := func(kind string) string { return "https://" + kind + "-" + sfx + ".example.test/users/a" }
	for _, kind := range []string{"accepted", "pending", "quiet", "unfollowed"} {
		exec("remote actor", `INSERT INTO remote_actors (actor_url, actor_type, preferred_username, domain, public_key_pem)
			VALUES ($1, 'Person', 'a', $2, 'x')`, actor(kind), kind+"-"+sfx+".example.test")
		exec("remote videos", `INSERT INTO remote_videos (object_url, remote_actor_url, title, duration_seconds, published_at, watch_url, stream_url, thumbnail_key)
			SELECT $1 || '/v/' || i, $1, 'Remote ' || i, 60 + i,
			       CASE WHEN i % 4 <> 0 THEN date_trunc('week', now()) - make_interval(weeks => i % 6) END,
			       $1 || '/w/' || i, CASE WHEN i % 3 = 0 THEN $1 || '/s/' || i END, CASE WHEN i % 2 = 0 THEN 'rk/' || i END
			FROM generate_series(1, 25) AS i`, actor(kind))
	}
	t.Cleanup(func() {
		_, _ = st.Pool.Exec(context.Background(), `DELETE FROM remote_actors WHERE actor_url LIKE '%-' || $1 || '.example.test/users/a'`, sfx)
		_, _ = st.Pool.Exec(context.Background(), `DELETE FROM remote_videos WHERE remote_actor_url LIKE '%-' || $1 || '.example.test/users/a'`, sfx)
	})
	exec("remote follows", `INSERT INTO remote_channel_follows (user_id, remote_actor_url, state)
		VALUES ($1, $2, 'accepted'), ($1, $3, 'pending'), ($1, $4, 'accepted')`, viewer, actor("accepted"), actor("pending"), actor("quiet"))
	exec("muted instance", `INSERT INTO muted_instances (muter_id, domain) VALUES ($1, $2)`, viewer, "quiet-"+sfx+".example.test")
	exec("blocked remote video", `INSERT INTO remote_video_blocks (remote_video_id)
		SELECT id FROM remote_videos WHERE remote_actor_url = $1 ORDER BY object_url LIMIT 3`, actor("accepted"))

	tx, err := st.Pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
	if err != nil {
		t.Fatalf("begin: %v", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	q := sqlcgen.New(tx)

	line := func(r sqlcgen.ListSubscriptionVideosRow) string {
		stream := "-"
		if r.StreamUrl != nil {
			stream = *r.StreamUrl
		}
		return card(r.ID, r.Title, r.ChannelHandle, r.AuthorDisplayName, r.Views, r.HasThumbnail, r.IsSensitive, r.DurationSeconds) +
			fmt.Sprintf("|%v|%s|%s|%s|%s|%s|%s|%s", r.Remote, r.ChannelID, r.Privacy, r.Domain, r.WatchUrl, stream, r.ListedAt, r.CreatedAt)
	}
	compared, remote := 0, 0
	for _, localOnly := range []bool{false, true} {
		for _, pg := range [][2]int32{{24, 0}, {24, 24}, {7, 113}, {1, 0}, {0, 0}, {1000, 0}, {50, 100000}} {
			label := fmt.Sprintf("local_only=%v page=%v", localOnly, pg)
			rows, err := tx.Query(ctx, referenceSubscriptionVideos, viewer, localOnly, pg[1], pg[0])
			if err != nil {
				t.Fatalf("%s: reference: %v", label, err)
			}
			ref, err := pgx.CollectRows(rows, pgx.RowToStructByPos[sqlcgen.ListSubscriptionVideosRow])
			if err != nil {
				t.Fatalf("%s: scan reference: %v", label, err)
			}
			page, err := q.ListSubscriptionVideos(ctx, sqlcgen.ListSubscriptionVideosParams{
				FollowerID: viewer, LocalOnly: localOnly, ResultOffset: pg[1], ResultLimit: pg[0],
			})
			if err != nil {
				t.Fatalf("%s: ListSubscriptionVideos: %v", label, err)
			}
			want, got := make([]string, 0, len(ref)), make([]string, 0, len(page))
			for _, r := range ref {
				want = append(want, line(r))
				if r.Remote {
					remote++
				}
			}
			for _, r := range page {
				got = append(got, line(r))
			}
			if !slices.Equal(got, want) {
				t.Errorf("%s: rows differ\n got %v\nwant %v", label, got, want)
			}
			compared += len(want)
		}
	}
	// An unread fixture would pass every comparison above.
	if compared < 300 || remote < 20 {
		t.Fatalf("compared %d rows, %d of them remote; the fixture was not read", compared, remote)
	}
}
