//go:build integration

package store

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/vidra/vidra-core/internal/store/sqlcgen"
)

// What an account was reported for outlives the video, comment or message, stays
// with the account it was about, and goes when staff or the law say so.
func TestAccountReportRecords(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	st, err := New(ctx, dsn(t))
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	t.Cleanup(st.Close)
	tx, err := st.Pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(context.Background()) }()
	q := sqlcgen.New(tx)
	one := func(sql string, args ...any) (id uuid.UUID) {
		t.Helper()
		if err := tx.QueryRow(ctx, sql, args...).Scan(&id); err != nil {
			t.Fatalf("%s: %v", sql, err)
		}
		return id
	}
	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := tx.Exec(ctx, sql, args...); err != nil {
			t.Fatalf("%s: %v", sql, err)
		}
	}
	user := func() uuid.UUID {
		name := "rr-" + uuid.NewString()[:8]
		return one(`INSERT INTO users (username, email, password_hash) VALUES ($1, $1 || '@example.test', '') RETURNING id`, name)
	}
	channel := func(owner uuid.UUID) uuid.UUID {
		return one(`INSERT INTO channels (owner_id, handle, display_name) VALUES ($1, $2, 'c') RETURNING id`, owner, "rr"+uuid.NewString()[:8])
	}
	video := func(ch uuid.UUID) uuid.UUID {
		return one(`INSERT INTO videos (channel_id, title) VALUES ($1, 'v') RETURNING id`, ch)
	}
	resolve := func(report, by uuid.UUID, status string) {
		t.Helper()
		if _, err := q.ResolveReport(ctx, sqlcgen.ResolveReportParams{ID: report, Status: status, ResolvedBy: pgtype.UUID{Bytes: by, Valid: true}}); err != nil {
			t.Fatal(err)
		}
	}
	upheld := func(id uuid.UUID) []sqlcgen.ListUpheldReportsRow {
		t.Helper()
		rows, err := q.ListUpheldReports(ctx, sqlcgen.ListUpheldReportsParams{UserID: id, MaxReports: 1})
		if err != nil {
			t.Fatal(err)
		}
		return rows
	}
	reporters := func(id uuid.UUID, want int64) {
		t.Helper()
		if n, err := q.CountRecentReporters(ctx, sqlcgen.CountRecentReportersParams{UserID: id, WindowDays: 90}); err != nil || n != want {
			t.Errorf("reporters = %d, %v; want %d", n, err, want)
		}
	}
	const byVideo = `INSERT INTO reports (reporter_id, target_type, video_id, reason, predefined_reasons) VALUES ($1, 'video', $2, 'secret words', '{spam}') RETURNING id`
	const byComment = `INSERT INTO reports (reporter_id, target_type, comment_id, reason) VALUES ($1, 'comment', $2, 'r') RETURNING id`

	owner, buyer, ann, ben, mod := user(), user(), user(), user(), user()
	ch, sold := channel(owner), channel(buyer)
	clip, moved := video(ch), video(ch)
	first := one(byVideo, ann, clip)
	second := one(byVideo, ann, moved)
	comment := one(`INSERT INTO comments (video_id, user_id, body) VALUES ($1, $2, 'c') RETURNING id`, video(sold), owner)
	one(byComment, ben, comment)
	one(byVideo, owner, clip) // one's own
	one(`INSERT INTO reports (target_type, reported_user_id, reason, remote_reporter_actor_url, remote_reporter_domain, remote_flag_activity_id)
		VALUES ('account', $1, 'r', 'https://a.example/x', 'a.example', $2) RETURNING id`, owner, uuid.NewString())
	reporters(owner, 3)
	if rows := upheld(owner); len(rows) != 0 {
		t.Errorf("upheld before staff decided: %+v", rows)
	}

	// It stays with whoever had the video when it was reported.
	exec(`UPDATE videos SET channel_id = $2 WHERE id = $1`, moved, sold)
	resolve(second, mod, "accepted")
	resolve(first, mod, "accepted")
	if rows := upheld(owner); len(rows) != 1 || rows[0].Total != 2 || !rows[0].ReportExists || rows[0].TargetType != "video" || rows[0].Reasons[0] != "spam" {
		t.Errorf("upheld = %+v", rows)
	}
	reporters(buyer, 0)

	// Everything reported is deleted, the comment before staff got to it.
	exec(`DELETE FROM videos WHERE id IN ($1, $2)`, clip, moved)
	exec(`DELETE FROM comments WHERE id = $1`, comment)
	if rows := upheld(owner); len(rows) != 1 || rows[0].Total != 2 || rows[0].ReportExists {
		t.Errorf("upheld after deletion = %+v", rows)
	}
	reporters(owner, 3)

	// An admin can still take one back, by an id the report no longer has.
	if _, err := q.DeleteReport(ctx, second); err != nil {
		t.Fatal(err)
	}
	if rows := upheld(owner); len(rows) != 1 || rows[0].Total != 1 || rows[0].ReportID != first {
		t.Errorf("upheld after taking one back = %+v", rows)
	}

	// The first owner is gone when staff decide: it is nobody's, not the new owner's.
	leaver := user()
	passed := video(channel(leaver))
	orphan := one(byVideo, ann, passed)
	exec(`UPDATE videos SET channel_id = $2 WHERE id = $1`, passed, sold)
	name := uuid.NewString()
	if n, err := q.AnonymizeDeletedUser(ctx, sqlcgen.AnonymizeDeletedUserParams{ID: leaver, Username: "deleted-" + name, Email: name + "@deleted.invalid"}); err != nil || n != 1 {
		t.Fatalf("anonymize = %d, %v", n, err)
	}
	resolve(orphan, mod, "accepted")
	if rows := upheld(buyer); len(rows) != 0 {
		t.Errorf("a report about someone else was upheld against the new owner: %+v", rows)
	}
	reporters(buyer, 0)

	// A direct message, and a report an older version deletes with no more than this.
	sender := user()
	talk := one(`INSERT INTO conversations DEFAULT VALUES RETURNING id`)
	msg := one(`INSERT INTO messages (conversation_id, sender_id, body) VALUES ($1, $2, 'm') RETURNING id`, talk, sender)
	dm := one(`INSERT INTO reports (reporter_id, target_type, message_id, message_body_snapshot, reason) VALUES ($1, 'message', $2, 'm', 'r') RETURNING id`, ann, msg)
	resolve(dm, mod, "accepted")
	if rows := upheld(sender); len(rows) != 1 || rows[0].TargetType != "message" {
		t.Errorf("message = %+v", rows)
	}
	exec(`DELETE FROM reports WHERE id = $1`, dm)
	if rows := upheld(sender); len(rows) != 0 {
		t.Errorf("a deleted report is still upheld: %+v", rows)
	}

	// Staff change their mind; an admin deletes a report outright.
	other, again := user(), user()
	flip := one(byVideo, ann, video(channel(other)))
	resolve(flip, mod, "accepted")
	resolve(flip, mod, "rejected")
	if rows := upheld(other); len(rows) != 0 {
		t.Errorf("a withdrawn decision is still upheld: %+v", rows)
	}
	reporters(other, 0)
	resolve(flip, mod, "accepted")
	if n, err := q.DeleteReport(ctx, flip); err != nil || n != 1 || len(upheld(other)) != 0 {
		t.Errorf("DeleteReport = %d, %v, leaving %+v", n, err, upheld(other))
	}

	// Retention: what was not upheld goes once its report is gone, not before.
	gone, kept, yes := video(channel(again)), video(channel(again)), video(channel(again))
	one(byVideo, ann, gone)
	open := one(byVideo, ann, kept)
	resolve(one(byVideo, ann, yes), mod, "accepted")
	exec(`UPDATE account_report_records SET reported_at = now() - interval '91 days' WHERE user_id = $1`, again)
	exec(`DELETE FROM videos WHERE id = $1`, gone)
	exec(`DELETE FROM channels WHERE id = (SELECT channel_id FROM videos WHERE id = $1)`, yes)
	late := video(channel(again))
	one(byVideo, ben, late)
	exec(`DELETE FROM videos WHERE id = $1`, late)
	if err := q.DeleteTracesOfDeletedAccounts(ctx); err != nil {
		t.Fatal(err)
	}
	// Who reported is forgotten then too, and only recent reporters count.
	reporters(again, 1)
	var named int
	if err := tx.QueryRow(ctx, `SELECT count(reporter_id) FROM account_report_records WHERE user_id = $1 AND status = 'accepted'`, again).Scan(&named); err != nil || named != 0 {
		t.Errorf("%d old upheld reports still name who reported, %v", named, err)
	}
	left := func(id uuid.UUID) (n int) {
		t.Helper()
		if err := tx.QueryRow(ctx, `SELECT count(*) FROM account_report_records WHERE user_id = $1`, id).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	if n := left(again); n != 3 {
		t.Errorf("%d records left, want the open one, the upheld one and the recent one", n)
	}
	resolve(open, mod, "accepted")
	if rows := upheld(again); len(rows) != 1 || rows[0].Total != 2 {
		t.Errorf("an old report could not be upheld: %+v", rows)
	}

	// Deleting the account deletes its record, and resolving later adds none.
	suffix := uuid.NewString()
	if n, err := q.AnonymizeDeletedUser(ctx, sqlcgen.AnonymizeDeletedUserParams{ID: again, Username: "deleted-" + suffix, Email: suffix + "@deleted.invalid"}); err != nil || n != 1 {
		t.Fatalf("anonymize = %d, %v", n, err)
	}
	resolve(open, mod, "rejected")
	if n := left(again); n != 0 {
		t.Errorf("%d records outlived the account", n)
	}
}
