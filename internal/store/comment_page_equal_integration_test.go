//go:build integration

package store

import (
	"context"
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/vidra/vidra-core/internal/store/sqlcgen"
)

// referenceListComments and referenceCountComments are the statements
// ListCommentsByVideo and CountCommentsByVideo were before they learned to stop
// at the page: every predicate inline, one sort over the whole thread. They are
// the definition of the right answer, kept here so the faster statements can
// never drift from it unnoticed.
const referenceListComments = `SELECT c.id, c.video_id, c.user_id, c.body, c.parent_id, c.created_at, c.updated_at, c.deleted_at, c.hearted,
       c.held_for_review,
       (c.id IS NOT DISTINCT FROM v.pinned_comment_id)::boolean AS pinned,
       COALESCE(u.username, '')::text AS author_username,
       COALESCE(u.display_name, '')::text AS author_display_name,
       c.remote_actor_url,
       COALESCE(c.remote_author_name, '')::text AS remote_author_name,
       COALESCE(ra.domain, '')::text AS author_domain
FROM comments c
JOIN videos v ON v.id = c.video_id
LEFT JOIN users u ON u.id = c.user_id
LEFT JOIN remote_actors ra ON ra.actor_url = c.remote_actor_url
WHERE c.video_id = $1
  AND NOT EXISTS (
      SELECT 1 FROM muted_accounts m
      WHERE m.muter_id = $2 AND m.muted_id = c.user_id
  )
  AND NOT EXISTS (
      SELECT 1 FROM user_blocks ub
      WHERE ub.blocker_id = $2 AND ub.blocked_id = c.user_id
  )
  AND NOT EXISTS (
      SELECT 1 FROM blocked_instances bi WHERE bi.domain = ra.domain
  )
  AND NOT EXISTS (
      SELECT 1 FROM muted_instances mi
      WHERE mi.muter_id = $2 AND mi.domain = ra.domain
  )
  -- The per-remote-ACCOUNT block, RETROACTIVELY (A29 parity, migration 0142).
  -- The rehearsal measured the gap here and nowhere else: blocking a remote
  -- account removed its remote VIDEOS from six viewer-facing queries, and left
  -- the comments it had already written sitting under the blocker's own video —
  -- against the settings page's own promise that "their replies stay off your
  -- videos". Hiding is a READ filter, so an unblock restores the thread exactly.
  -- remote_actor_block_reach carries both scopes: the viewer's own blocks and
  -- the admin's instance-wide per-actor blocks (blocker_id NULL, hidden for
  -- everyone including anonymous readers).
  AND NOT EXISTS (
      SELECT 1 FROM remote_actor_block_reach rab
      WHERE (rab.blocker_id = $2 OR rab.blocker_id IS NULL)
        AND rab.actor_url = c.remote_actor_url
  )
  -- Held comments (0161): only their author, and callers the HTTP layer marked
  -- as reviewers (include_held), see them — in the rows and in the count.
  AND (NOT c.held_for_review
       OR $3::boolean
       OR c.user_id = $2)
ORDER BY (c.id IS NOT DISTINCT FROM v.pinned_comment_id) DESC, c.created_at DESC, c.id DESC
LIMIT $5 OFFSET $4
`

const referenceCountComments = `SELECT count(*)::bigint
FROM comments c
JOIN videos v ON v.id = c.video_id
LEFT JOIN remote_actors ra ON ra.actor_url = c.remote_actor_url
WHERE c.video_id = $1
  AND NOT EXISTS (
      SELECT 1 FROM muted_accounts m
      WHERE m.muter_id = $2 AND m.muted_id = c.user_id
  )
  AND NOT EXISTS (
      SELECT 1 FROM user_blocks ub
      WHERE ub.blocker_id = $2 AND ub.blocked_id = c.user_id
  )
  AND NOT EXISTS (
      SELECT 1 FROM blocked_instances bi WHERE bi.domain = ra.domain
  )
  AND NOT EXISTS (
      SELECT 1 FROM muted_instances mi
      WHERE mi.muter_id = $2 AND mi.domain = ra.domain
  )
  -- The per-remote-ACCOUNT block, RETROACTIVELY (A29 parity, migration 0142).
  -- The rehearsal measured the gap here and nowhere else: blocking a remote
  -- account removed its remote VIDEOS from six viewer-facing queries, and left
  -- the comments it had already written sitting under the blocker's own video —
  -- against the settings page's own promise that "their replies stay off your
  -- videos". Hiding is a READ filter, so an unblock restores the thread exactly.
  -- remote_actor_block_reach carries both scopes: the viewer's own blocks and
  -- the admin's instance-wide per-actor blocks (blocker_id NULL, hidden for
  -- everyone including anonymous readers).
  AND NOT EXISTS (
      SELECT 1 FROM remote_actor_block_reach rab
      WHERE (rab.blocker_id = $2 OR rab.blocker_id IS NULL)
        AND rab.actor_url = c.remote_actor_url
  )
  -- Held comments (0161): only their author, and callers the HTTP layer marked
  -- as reviewers (include_held), see them — in the rows and in the count.
  AND (NOT c.held_for_review
       OR $3::boolean
       OR c.user_id = $2)
`

// TestCommentPageMatchesTheReferenceStatement compares the paged statements
// with the reference for every pin, viewer, reviewer flag and page: same rows,
// same order, same pinned flag, same total. The thread repeats created_at so
// the id tiebreak decides, and holds every kind of row a reader can be denied.
func TestCommentPageMatchesTheReferenceStatement(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	st, err := New(ctx, dsn(t))
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	t.Cleanup(st.Close)

	sfx := uuid.NewString()[:8]
	exec := func(what, sql string, args ...any) {
		t.Helper()
		if _, err := st.Pool.Exec(ctx, sql, args...); err != nil {
			t.Fatalf("seed %s: %v", what, err)
		}
	}
	mkUser := func(name string) uuid.UUID {
		t.Helper()
		var id uuid.UUID
		if err := st.Pool.QueryRow(ctx,
			`INSERT INTO users (username, email, password_hash) VALUES ($1, $2, 'x') RETURNING id`,
			name+"-"+sfx, name+"-"+sfx+"@example.test",
		).Scan(&id); err != nil {
			t.Fatalf("seed user %s: %v", name, err)
		}
		t.Cleanup(func() { _, _ = st.Pool.Exec(context.Background(), `DELETE FROM users WHERE id = $1`, id) })
		return id
	}
	owner, viewer, muted, blocked := mkUser("cp-owner"), mkUser("cp-viewer"), mkUser("cp-muted"), mkUser("cp-blocked")
	authors := []uuid.UUID{owner, viewer, muted, blocked, mkUser("cp-a"), mkUser("cp-b")}
	exec("mute", `INSERT INTO muted_accounts (muter_id, muted_id) VALUES ($1, $2)`, viewer, muted)
	exec("block", `INSERT INTO user_blocks (blocker_id, blocked_id) VALUES ($1, $2)`, viewer, blocked)

	var channelID, videoID uuid.UUID
	if err := st.Pool.QueryRow(ctx,
		`INSERT INTO channels (owner_id, handle, display_name) VALUES ($1, $2, 'Page') RETURNING id`,
		owner, "cp-"+sfx).Scan(&channelID); err != nil {
		t.Fatalf("seed channel: %v", err)
	}
	if err := st.Pool.QueryRow(ctx,
		`INSERT INTO videos (channel_id, title, privacy, state) VALUES ($1, 'Page thread', 'public', 'published') RETURNING id`,
		channelID).Scan(&videoID); err != nil {
		t.Fatalf("seed video: %v", err)
	}

	// Remote authors: one plain, one on an instance the admin blocked, one on
	// an instance the viewer muted.
	domains := map[string]string{"ok": "ok-" + sfx + ".example.test", "gone": "gone-" + sfx + ".example.test", "quiet": "quiet-" + sfx + ".example.test"}
	actor := func(kind string) string { return "https://" + domains[kind] + "/users/a" }
	for kind, d := range domains {
		exec("remote actor", `INSERT INTO remote_actors (actor_url, actor_type, preferred_username, domain, public_key_pem)
			VALUES ($1, 'Person', 'a', $2, 'x')`, actor(kind), d)
	}
	exec("blocked instance", `INSERT INTO blocked_instances (domain) VALUES ($1)`, domains["gone"])
	exec("muted instance", `INSERT INTO muted_instances (muter_id, domain) VALUES ($1, $2)`, viewer, domains["quiet"])
	t.Cleanup(func() {
		bg := context.Background()
		for _, d := range domains {
			_, _ = st.Pool.Exec(bg, `DELETE FROM blocked_instances WHERE domain = $1`, d)
			_, _ = st.Pool.Exec(bg, `DELETE FROM remote_actors WHERE domain = $1`, d)
		}
	})

	// 180 local comments in 40 timestamps (ties), every 11th held, plus remote ones.
	exec("comments", `INSERT INTO comments (video_id, user_id, body, created_at, held_for_review)
		SELECT $1, ($2::uuid[])[1 + i % 6], 'c' || i, date_trunc('second', now()) - make_interval(mins => i % 40), i % 11 = 0
		FROM generate_series(1, 180) AS i`, videoID, authors)
	for i, kind := range []string{"ok", "gone", "quiet", "ok", "gone", "quiet", "ok"} {
		exec("remote comment", `INSERT INTO comments (video_id, body, remote_actor_url, remote_author_name, remote_object_url, created_at)
			VALUES ($1, 'r', $2, 'A', $3, date_trunc('second', now()) - make_interval(mins => $4))`,
			videoID, actor(kind), fmt.Sprintf("https://%s/c/%d", domains[kind], i), i*5)
	}

	pick := func(what, where string, args ...any) uuid.UUID {
		t.Helper()
		var id uuid.UUID
		if err := st.Pool.QueryRow(ctx, `SELECT id FROM comments WHERE video_id = $1 AND `+where+` ORDER BY created_at, id LIMIT 1`,
			append([]any{videoID}, args...)...).Scan(&id); err != nil {
			t.Fatalf("pick %s: %v", what, err)
		}
		return id
	}
	pins := map[string]*uuid.UUID{"none": nil}
	for what, id := range map[string]uuid.UUID{
		"oldest":         pick("oldest", `user_id = $2 AND NOT held_for_review`, authors[4]),
		"by muted":       pick("by muted", `user_id = $2 AND NOT held_for_review`, muted),
		"held":           pick("held", `held_for_review AND user_id = $2`, authors[5]),
		"held by viewer": pick("held by viewer", `held_for_review AND user_id = $2`, viewer),
		"remote":         pick("remote", `remote_actor_url = $2`, actor("ok")),
		"remote blocked": pick("remote blocked", `remote_actor_url = $2`, actor("gone")),
		"remote muted":   pick("remote muted", `remote_actor_url = $2`, actor("quiet")),
	} {
		pins[what] = &id
	}

	viewers := map[string]pgtype.UUID{
		"anonymous": {},
		"viewer":    {Bytes: viewer, Valid: true},
		"owner":     {Bytes: owner, Valid: true},
	}
	type row struct {
		id     uuid.UUID
		pinned bool
		author string
	}
	compared := 0
	for pinName, pin := range pins {
		exec("pin", `UPDATE videos SET pinned_comment_id = $2 WHERE id = $1`, videoID, pin)
		func() {
			// One snapshot for both sides.
			tx, err := st.Pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
			if err != nil {
				t.Fatalf("begin: %v", err)
			}
			defer func() { _ = tx.Rollback(ctx) }()
			q := sqlcgen.New(tx)
			for viewerName, v := range viewers {
				for _, held := range []bool{false, true} {
					label := fmt.Sprintf("pin=%s viewer=%s include_held=%v", pinName, viewerName, held)
					var wantTotal int64
					if err := tx.QueryRow(ctx, referenceCountComments, videoID, v, held).Scan(&wantTotal); err != nil {
						t.Fatalf("%s: reference count: %v", label, err)
					}
					total, err := q.CountCommentsByVideo(ctx, sqlcgen.CountCommentsByVideoParams{VideoID: videoID, ViewerID: v, IncludeHeld: held})
					if err != nil || total != wantTotal {
						t.Errorf("%s: total = %d, %v; want %d", label, total, err, wantTotal)
					}
					for _, off := range []int32{0, 1, 2, 19, 20, 21, 100, int32(wantTotal) - 1, int32(wantTotal), 500} {
						for _, lim := range []int32{0, 1, 2, 20, 100, 1000} {
							rows, err := tx.Query(ctx, referenceListComments, videoID, v, held, off, lim)
							if err != nil {
								t.Fatalf("%s: reference list: %v", label, err)
							}
							want, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (row, error) {
								var x sqlcgen.ListCommentsByVideoRow
								err := r.Scan(&x.ID, &x.VideoID, &x.UserID, &x.Body, &x.ParentID, &x.CreatedAt, &x.UpdatedAt,
									&x.DeletedAt, &x.Hearted, &x.HeldForReview, &x.Pinned, &x.AuthorUsername,
									&x.AuthorDisplayName, &x.RemoteActorUrl, &x.RemoteAuthorName, &x.AuthorDomain)
								return row{x.ID, x.Pinned, x.AuthorUsername + "|" + x.RemoteAuthorName + "|" + x.AuthorDomain}, err
							})
							if err != nil {
								t.Fatalf("%s: scan reference: %v", label, err)
							}
							page, err := q.ListCommentsByVideo(ctx, sqlcgen.ListCommentsByVideoParams{
								VideoID: videoID, ViewerID: v, IncludeHeld: held, ResultOffset: off, ResultLimit: lim,
							})
							if err != nil {
								t.Fatalf("%s off=%d lim=%d: ListCommentsByVideo: %v", label, off, lim, err)
							}
							got := make([]row, 0, len(page))
							for _, x := range page {
								got = append(got, row{x.ID, x.Pinned, x.AuthorUsername + "|" + x.RemoteAuthorName + "|" + x.AuthorDomain})
							}
							if !slices.Equal(got, want) {
								t.Errorf("%s off=%d lim=%d: rows differ\n got %v\nwant %v", label, off, lim, got, want)
							}
							compared += len(want)
						}
					}
				}
			}
		}()
	}
	// An unread fixture would pass every comparison above.
	if compared < 10000 {
		t.Fatalf("only %d rows were compared; the fixture was not read", compared)
	}
}
