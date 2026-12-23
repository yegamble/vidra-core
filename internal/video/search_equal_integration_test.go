//go:build integration

package video_test

import (
	"context"
	"encoding/json"
	"fmt"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/vidra/vidra-core/internal/store/sqlcgen"
)

// TestLocalSearchMatchesTheScanStatements is the contract between the two
// forms of the local search: the index-driven SearchPublicVideos /
// CountSearchPublicVideos and the corpus-scan statements they were written
// from. video.SearchPublic picks between them by cost alone, so for every
// query, viewer, policy, filter, sort and page they must return the same rows
// with the same card data in the same order, and the same total.
//
// The queries cover a title match, a tag-only match, both at once, no match,
// mixed case, the remote arm, LIKE wildcards (which this path does not escape),
// and queries too short to yield a trigram. The viewer mutes, blocks and has a
// per-flag sensitive policy; one owner is unlisted; publication times repeat.
func TestLocalSearchMatchesTheScanStatements(t *testing.T) {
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
	exec("licenses", `UPDATE videos v SET license = 'cc-by' FROM channels c
		WHERE c.id = v.channel_id AND c.handle LIKE 'rpc' || $1 || '\_%' AND v.title LIKE '%7'`, sfx)
	// A tag that contains a title word, so one video can match both ways and
	// another by its tag alone.
	exec("tags that match the query", `INSERT INTO video_tags (video_id, tag)
		SELECT v.id, 'coffee-gear' FROM videos v JOIN channels c ON c.id = v.channel_id
		WHERE c.handle LIKE 'rpc' || $1 || '\_%' AND v.title LIKE '%3'`, sfx)

	actor := func(kind string) string { return "https://" + kind + "-" + sfx + ".example.test/users/a" }
	for _, kind := range []string{"plain", "quiet"} {
		exec("remote actor", `INSERT INTO remote_actors (actor_url, actor_type, preferred_username, domain, public_key_pem)
			VALUES ($1, 'Person', 'a', $2, 'x')`, actor(kind), kind+"-"+sfx+".example.test")
		exec("remote videos", `INSERT INTO remote_videos (object_url, remote_actor_url, title, duration_seconds, published_at, watch_url, thumbnail_key, is_sensitive)
			SELECT $1 || '/v/' || i, $1, (ARRAY['Remote coffee tour','remote Gopher talk','Other'])[1 + i % 3] || ' ' || i,
			       CASE WHEN i % 5 <> 0 THEN 60 + i * 40 END,
			       CASE WHEN i % 4 <> 0 THEN date_trunc('week', now()) - make_interval(weeks => i % 6) END,
			       $1 || '/w/' || i, CASE WHEN i % 2 = 0 THEN 'rk/' || i END, i % 7 = 0
			FROM generate_series(1, 30) AS i`, actor(kind))
	}
	t.Cleanup(func() {
		_, _ = st.Pool.Exec(context.Background(), `DELETE FROM remote_videos WHERE remote_actor_url LIKE '%-' || $1 || '.example.test/users/a'`, sfx)
		_, _ = st.Pool.Exec(context.Background(), `DELETE FROM remote_actors WHERE actor_url LIKE '%-' || $1 || '.example.test/users/a'`, sfx)
	})
	exec("muted instance", `INSERT INTO muted_instances (muter_id, domain) VALUES ($1, $2)`, viewer, "quiet-"+sfx+".example.test")
	exec("blocked remote video", `INSERT INTO remote_video_blocks (remote_video_id)
		SELECT id FROM remote_videos WHERE remote_actor_url = $1 ORDER BY object_url LIMIT 3`, actor("plain"))

	tx, err := st.Pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
	if err != nil {
		t.Fatalf("begin: %v", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	q := sqlcgen.New(tx)

	str := func(s string) *string { return &s }
	i32 := func(n int32) *int32 { return &n }
	ts := func(d time.Duration) pgtype.Timestamptz {
		return pgtype.Timestamptz{Time: time.Now().Add(d), Valid: true}
	}
	filters := []struct {
		name string
		set  func(*sqlcgen.CountSearchPublicVideosParams)
	}{
		{"none", func(*sqlcgen.CountSearchPublicVideosParams) {}},
		{"tag", func(a *sqlcgen.CountSearchPublicVideosParams) { a.Tag = str("rptag3") }},
		{"category", func(a *sqlcgen.CountSearchPublicVideosParams) { a.Category = str("music") }},
		{"language", func(a *sqlcgen.CountSearchPublicVideosParams) { a.Language = str("fr") }},
		{"license", func(a *sqlcgen.CountSearchPublicVideosParams) { a.License = str("cc-by") }},
		{"one_of", func(a *sqlcgen.CountSearchPublicVideosParams) { a.TagsOneOf = []string{"rptag3", "rptopic2", "absent"} }},
		{"all_of", func(a *sqlcgen.CountSearchPublicVideosParams) { a.TagsAllOf = []string{"rptag4", "rptopic4", "rptag4"} }},
		{"duration", func(a *sqlcgen.CountSearchPublicVideosParams) { a.DurationMin, a.DurationMax = i32(300), i32(1800) }},
		{"window", func(a *sqlcgen.CountSearchPublicVideosParams) {
			a.PublishedAfter, a.PublishedBefore = ts(-20*24*time.Hour), ts(-2*24*time.Hour)
		}},
	}
	queries := []string{
		"coffee", "COFFEE", "rptopic", "rptag1", "gopher deep", "remote", "tips 39", "zzznomatch" + sfx,
		"e%r", "t_p", `\`, "100", "go", "a", " ",
	}
	sorts := []string{"relevance", "published_at", "-published_at", "views", "-views"}
	pages := [][2]int32{{24, 0}, {7, 20}, {1, 0}, {1000, 0}, {24, 100000}}

	line := func(v any) string {
		b, err := json.Marshal(v)
		if err != nil {
			t.Fatalf("marshal row: %v", err)
		}
		return string(b)
	}
	compared, remote, matched := 0, 0, map[string]bool{}
	for _, query := range queries {
		for _, v := range []pgtype.UUID{{}, {Bytes: viewer, Valid: true}} {
			for _, hide := range []bool{false, true} {
				for _, f := range filters {
					args := sqlcgen.CountSearchPublicVideosParams{Query: query, ViewerID: v, HideSensitive: hide}
					f.set(&args)
					label := fmt.Sprintf("q=%q viewer=%v hide=%v filter=%s", query, v.Valid, hide, f.name)
					want, err := q.CountSearchPublicVideosScan(ctx, sqlcgen.CountSearchPublicVideosScanParams(args))
					if err != nil {
						t.Fatalf("%s: scan count: %v", label, err)
					}
					got, err := q.CountSearchPublicVideos(ctx, args)
					if err != nil {
						t.Fatalf("%s: count: %v", label, err)
					}
					if got != want {
						t.Errorf("%s: total %d, the scan statement counts %d", label, got, want)
					}
					if want > 0 {
						matched[query] = true
					}
					for si, sort := range sorts {
						for pi, pg := range pages {
							// Every sort and page without a filter; with one, the
							// default ordering's first and deep pages.
							if f.name != "none" && (si > 0 || pi > 1) {
								continue
							}
							rowArgs := sqlcgen.SearchPublicVideosParams{
								Query: args.Query, ViewerID: args.ViewerID, Tag: args.Tag, Category: args.Category,
								Language: args.Language, License: args.License, TagsOneOf: args.TagsOneOf, TagsAllOf: args.TagsAllOf,
								HideSensitive: args.HideSensitive, DurationMin: args.DurationMin, DurationMax: args.DurationMax,
								PublishedAfter: args.PublishedAfter, PublishedBefore: args.PublishedBefore,
								Sort: sort, ResultLimit: pg[0], ResultOffset: pg[1],
							}
							where := fmt.Sprintf("%s sort=%s page=%v", label, sort, pg)
							ref, err := q.SearchPublicVideosScan(ctx, sqlcgen.SearchPublicVideosScanParams(rowArgs))
							if err != nil {
								t.Fatalf("%s: scan rows: %v", where, err)
							}
							page, err := q.SearchPublicVideos(ctx, rowArgs)
							if err != nil {
								t.Fatalf("%s: rows: %v", where, err)
							}
							if len(page) != len(ref) {
								t.Errorf("%s: %d rows, the scan statement returns %d", where, len(page), len(ref))
								continue
							}
							for i := range ref {
								if g, w := line(page[i]), line(sqlcgen.SearchPublicVideosRow(ref[i])); g != w {
									t.Errorf("%s: row %d differs\n got %s\nwant %s", where, i, g, w)
									break
								}
								compared++
								if ref[i].Remote {
									remote++
								}
							}
						}
					}
				}
			}
		}
	}
	// A fixture that matched nothing would make every comparison above vacuous.
	for _, query := range []string{"coffee", "rptopic", "remote", "e%r", "go"} {
		if !matched[query] {
			t.Errorf("query %q matched nothing: the fixture no longer exercises it", query)
		}
	}
	if compared < 5000 || remote == 0 {
		t.Errorf("compared %d rows (%d remote): too few to mean anything", compared, remote)
	}
}
