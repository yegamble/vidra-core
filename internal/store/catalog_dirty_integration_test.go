//go:build integration

package store

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

func TestCatalogDirtyHintsAreTransactionalStatementChangesBeforeBootstrap(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	st, err := New(ctx, dsn(t))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	tx, err := st.Pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(context.Background()) }()
	count := func() int64 {
		t.Helper()
		var n int64
		if err := tx.QueryRow(ctx, `SELECT count(*) FROM search_catalog_dirty`).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	change := func(want int64, sql string, args ...any) {
		t.Helper()
		before := count()
		if _, err := tx.Exec(ctx, sql, args...); err != nil {
			t.Fatal(err)
		}
		if got := count() - before; got != want {
			t.Fatalf("dirty delta=%d, want %d: %s", got, want, sql)
		}
	}
	// `go test` runs packages in parallel against one database, so this test
	// must never hold anything another package can wait for: it touches only
	// rows it created, and takes no lock above ROW EXCLUSIVE on a table that
	// outlives it. A stronger one, held while this transaction waits for another
	// lock, is a deadlock (40P01) with any concurrent canonical write.
	sharedLocksStayWeak := func() {
		t.Helper()
		var held string
		if err := tx.QueryRow(ctx, `SELECT coalesce(string_agg(l.relation::regclass || ' ' || l.mode, ', '), '')
			FROM pg_locks l JOIN pg_class c ON c.oid = l.relation
			WHERE l.pid = pg_backend_pid() AND l.locktype = 'relation' AND c.relpersistence <> 't'
			  AND l.mode NOT IN ('AccessShareLock','RowShareLock','RowExclusiveLock')`).Scan(&held); err != nil || held != "" {
			t.Fatalf("locks that block other packages' writes: %q, %v", held, err)
		}
	}
	owner, channel, video := uuid.New(), uuid.New(), uuid.New()
	change(1, `INSERT INTO users(id,username,email,password_hash) VALUES ($1,$2,$3,'x')`, owner, owner.String(), owner.String()+"@example.test")
	change(1, `INSERT INTO channels(id,owner_id,handle,display_name) VALUES ($1,$2,$3,'channel')`, channel, owner, channel.String())
	// One bulk statement creates one hint, including private drafts. Filtering
	// by present eligibility could miss a concurrent publication transaction.
	//
	// The bulk rows live in a savepoint and leave by its rollback. Deleting
	// them instead scans, once per row, every table that references videos
	// without an index on that column (notifications is the large one). Those
	// tables keep what earlier runs left in a database that is not fresh, so
	// the DELETE grew with every run until it passed this test's deadline.
	const seedVideos = `INSERT INTO videos(id,channel_id,title) SELECT CASE WHEN n=1 THEN $1::uuid ELSE uuid_generate_v4() END,$2,'draft' FROM generate_series(1,$3::int) n`
	bulk, err := tx.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	started := time.Now()
	change(1, seedVideos, video, channel, 15492) // tx statements run inside the open savepoint
	t.Logf("15,492 synthetic video INSERTs coalesced to one hint in %s", time.Since(started))
	for _, s := range []struct {
		want int64
		sql  string
	}{
		{0, `UPDATE videos SET title=title WHERE channel_id=$1`},
		{1, `UPDATE videos SET sensitive_flags=ARRAY['sex'] WHERE channel_id=$1`},
		{1, `UPDATE videos SET privacy='public',state='published' WHERE channel_id=$1`},
		{1, `UPDATE videos SET description='changed',updated_at=clock_timestamp() WHERE channel_id=$1`},
	} {
		change(s.want, s.sql, channel)
	}
	if err := bulk.Rollback(ctx); err != nil {
		t.Fatal(err)
	}
	// The rest runs on three videos: still several rows per statement, so a
	// hint per row would still show, and few enough to delete at the end.
	change(1, seedVideos, video, channel, 3)
	change(1, `INSERT INTO video_metadata(video_id,duration_seconds) VALUES ($1,1)`, video)
	change(1, `INSERT INTO video_tags(video_id,tag) VALUES ($1,'first'),($1,'second')`, video)
	change(1, `INSERT INTO video_blocks(video_id) VALUES ($1)`, video)
	// Every statement names this test's own rows: a table-wide UPDATE inside
	// this REPEATABLE READ transaction fails with 40001 the moment another
	// package deletes or updates a user or video it created. The videos
	// statements stay multi-row, so coalescing is still proven.
	type statement struct {
		sql  string
		args []any
	}
	for _, s := range []statement{
		{`UPDATE videos SET title=title WHERE channel_id=$1`, []any{channel}},
		{`UPDATE videos SET title='absent' WHERE false`, nil},
		{`INSERT INTO video_tags(video_id,tag) SELECT video_id,'absent' FROM video_tags WHERE false`, nil},
		{`DELETE FROM video_blocks WHERE false`, nil},
		{`UPDATE users SET is_active=NOT is_active WHERE id=$1`, []any{owner}},
		{`UPDATE video_metadata SET width=123 WHERE video_id=$1`, []any{video}},
		{`UPDATE video_blocks SET reason='changed audit detail' WHERE video_id=$1`, []any{video}},
		{`INSERT INTO video_view_counts(video_id,views) VALUES ($1,10)`, []any{video}},
	} {
		change(0, s.sql, s.args...)
	}
	for _, s := range []statement{
		{`UPDATE videos SET sensitive_flags=ARRAY['sex'] WHERE channel_id=$1`, []any{channel}},
		{`UPDATE videos SET privacy='public',state='published' WHERE channel_id=$1`, []any{channel}},
		{`UPDATE videos SET description='changed',updated_at=clock_timestamp() WHERE channel_id=$1`, []any{channel}},
		{`UPDATE channels SET display_name='renamed' WHERE id=$1`, []any{channel}},
		{`UPDATE users SET unlisted=NOT unlisted WHERE id=$1`, []any{owner}},
		{`UPDATE video_metadata SET duration_seconds=2 WHERE video_id=$1`, []any{video}},
		{`UPDATE video_tags SET tag=tag||'x' WHERE video_id=$1`, []any{video}},
	} {
		change(1, s.sql, s.args...)
	}
	change(1, `DELETE FROM video_blocks WHERE video_id=$1`, video)
	change(1, `DELETE FROM video_tags WHERE video_id=$1`, video)
	change(1, `DELETE FROM video_metadata WHERE video_id=$1`, video)
	// Empty TRUNCATE still invalidates the catalog; cascades can run it while
	// old rows are not available as transition relations. TRUNCATE takes ACCESS
	// EXCLUSIVE, so it runs on a private stand-in that the trigger function
	// cannot tell from video_tags (same TG_TABLE_NAME), and the trigger seen
	// firing there is then matched against the one on each canonical table.
	sp, err := tx.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := sp.Exec(ctx, `CREATE TEMP TABLE video_tags (LIKE public.video_tags);
		CREATE TRIGGER search_catalog_dirty_truncate AFTER TRUNCATE ON pg_temp.video_tags
			FOR EACH STATEMENT EXECUTE FUNCTION public.search_catalog_mark_dirty()`); err != nil {
		t.Fatal(err)
	}
	change(1, `TRUNCATE pg_temp.video_tags`) // tx statements run inside the open savepoint
	change(1, `TRUNCATE pg_temp.video_tags`)
	var same int64
	if err := sp.QueryRow(ctx, `SELECT count(*) FROM pg_trigger seen JOIN pg_trigger canonical
		ON (canonical.tgname, canonical.tgtype, canonical.tgfoid, canonical.tgenabled, canonical.tgargs, canonical.tgqual::text)
		   IS NOT DISTINCT FROM (seen.tgname, seen.tgtype, seen.tgfoid, seen.tgenabled, seen.tgargs, seen.tgqual::text)
		WHERE seen.tgrelid = 'pg_temp.video_tags'::regclass
		  AND canonical.tgrelid IN ('public.videos'::regclass, 'public.channels'::regclass, 'public.users'::regclass,
		      'public.video_metadata'::regclass, 'public.video_tags'::regclass, 'public.video_blocks'::regclass)`).Scan(&same); err != nil || same != 6 {
		t.Fatalf("canonical tables carrying the TRUNCATE trigger seen firing: %d of 6, %v", same, err)
	}
	sharedLocksStayWeak()
	if err := sp.Rollback(ctx); err != nil {
		t.Fatal(err)
	}
	before := count()
	sp, err = tx.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := sp.Exec(ctx, `UPDATE channels SET display_name='rolled back' WHERE id=$1`, channel); err != nil {
		t.Fatal(err)
	}
	_ = sp.Rollback(ctx)
	if count() != before {
		t.Fatal("rolled-back canonical change retained a hint")
	}
	// If durable invalidation cannot be inserted, the business write must fail.
	// The writer here is a role that may change channels but not insert hints,
	// which needs no lock on search_catalog_dirty (a rejecting constraint needs
	// ACCESS EXCLUSIVE on the one table every canonical write in every package
	// inserts into). Creating the role needs CREATEROLE, as the CI user has.
	sp, err = tx.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	writer := "catalog_dirty_writer_" + strings.ReplaceAll(uuid.NewString(), "-", "")
	if _, err := sp.Exec(ctx, `CREATE ROLE `+writer+`; GRANT SELECT, UPDATE ON channels TO `+writer+`; SET LOCAL ROLE `+writer); err != nil {
		t.Fatal(err)
	}
	sharedLocksStayWeak()
	var denied *pgconn.PgError
	if _, err := sp.Exec(ctx, `UPDATE channels SET display_name='must fail' WHERE id=$1`, channel); err == nil {
		t.Fatal("canonical write succeeded without durable invalidation, or the trigger no longer inserts with the writer's rights")
	} else if !errors.As(err, &denied) || denied.Code != "42501" || !strings.Contains(denied.Message, "search_catalog_dirty") {
		t.Fatalf("canonical write failed for another reason than its unwritable hint: %v", err)
	}
	if err := sp.Rollback(ctx); err != nil {
		t.Fatal(err)
	}
	var name string
	if err := tx.QueryRow(ctx, `SELECT display_name FROM channels WHERE id=$1`, channel).Scan(&name); err != nil || name != "renamed" {
		t.Fatalf("failed write changed canonical state: %q, %v", name, err)
	}
	change(1, `DELETE FROM videos WHERE channel_id=$1`, channel)
	change(1, `DELETE FROM channels WHERE id=$1`, channel)
	change(1, `DELETE FROM users WHERE id=$1`, owner)
	sharedLocksStayWeak()
	var installed, unique int64
	if err := tx.QueryRow(ctx, `SELECT count(*) FROM pg_trigger WHERE NOT tgisinternal AND tgname LIKE 'search_catalog_dirty_%'`).Scan(&installed); err != nil || installed != 24 {
		t.Fatalf("missing statement triggers: %d, %v", installed, err)
	}
	if err := tx.QueryRow(ctx, `SELECT count(DISTINCT id) FROM search_catalog_dirty`).Scan(&unique); err != nil || unique != count() {
		t.Fatalf("hint identities reused: %d, %v", unique, err)
	}
}
