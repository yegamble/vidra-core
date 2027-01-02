//go:build integration

package store

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/vidra/vidra-core/internal/store/sqlcgen"
)

// Who counts as a severe spammer, and everything that must not make one.
func TestPreviewSevereSpammers(t *testing.T) {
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
	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := tx.Exec(ctx, sql, args...); err != nil {
			t.Fatalf("%s: %v", sql, err)
		}
	}
	names := map[uuid.UUID]string{}
	seed := func(label string) (id uuid.UUID) {
		t.Helper()
		name := "sp-" + uuid.NewString()[:8]
		if err := tx.QueryRow(ctx, `INSERT INTO users (username, email, password_hash) VALUES ($1, $2, '') RETURNING id`,
			name, name+"@example.test").Scan(&id); err != nil {
			t.Fatal(err)
		}
		names[id] = label
		return id
	}
	people := []uuid.UUID{seed("p1"), seed("p2"), seed("p3")}
	spam, other := []string{"rights", "spamOrMisleading"}, []string{"hatefulOrAbusive"}
	report := func(by, about uuid.UUID, reasons []string, status string, days int) {
		t.Helper()
		exec(`INSERT INTO reports (reporter_id, target_type, reported_user_id, reason, predefined_reasons, status, created_at, resolved_at)
			VALUES ($1, 'account', $2, 'spam', $3, $4, now() - make_interval(days => $5), CASE WHEN $4 <> 'open' THEN now() END)`, by, about, reasons, status, days)
	}
	// Two people who always count, so the third decides.
	nearly := func(label string) uuid.UUID {
		id := seed(label)
		report(people[0], id, spam, "accepted", 5)
		report(people[1], id, spam, "accepted", 6)
		return id
	}
	full := func(label string) uuid.UUID {
		id := nearly(label)
		report(people[2], id, spam, "accepted", 7)
		return id
	}

	full("plain")
	nearly("two")
	report(people[2], nearly("otherreason"), other, "accepted", 5)
	report(people[2], nearly("open"), spam, "open", 5)
	report(people[2], nearly("rejected"), spam, "rejected", 5)
	report(people[2], nearly("old"), spam, "accepted", 31)
	self := nearly("self")
	report(self, self, spam, "accepted", 5)

	// The same person twice, about a comment and the account, is one person; the
	// content being gone since makes no difference.
	comment := func(by uuid.UUID) (id uuid.UUID) {
		t.Helper()
		if err := tx.QueryRow(ctx, `WITH c AS (INSERT INTO channels (owner_id, handle, display_name) VALUES ($1, $2, 'c') RETURNING id),
			v AS (INSERT INTO videos (channel_id, title) SELECT id, 'v' FROM c RETURNING id)
			INSERT INTO comments (video_id, user_id, body) SELECT id, $3, 'c' FROM v RETURNING id`, people[0], "sp"+uuid.NewString()[:8], by).Scan(&id); err != nil {
			t.Fatal(err)
		}
		return id
	}
	onComment := func(by, about uuid.UUID) {
		t.Helper()
		c := comment(about)
		id, err := q.CreateCommentReport(ctx, sqlcgen.CreateCommentReportParams{ReporterID: by, CommentID: pgtype.UUID{Bytes: c, Valid: true}, Reason: "r", PredefinedReasons: spam})
		if err != nil {
			t.Fatal(err)
		}
		exec(`UPDATE reports SET status = 'accepted', resolved_at = now() WHERE id = $1`, id)
		exec(`DELETE FROM comments WHERE id = $1`, c)
	}
	onComment(people[1], nearly("sameperson"))
	onComment(people[2], nearly("commented"))
	// A remote server is one person, however many of its people report.
	flag := func(about uuid.UUID, domain string) {
		exec(`INSERT INTO reports (target_type, reported_user_id, reason, predefined_reasons, status, resolved_at, remote_reporter_actor_url, remote_reporter_domain, remote_flag_activity_id)
			VALUES ('account', $1, 'r', $2, 'accepted', now(), $3, $4, $3)`, about, spam, "https://"+domain+"/"+uuid.NewString(), domain)
	}
	flag(nearly("remote"), "a.example")
	server := seed("oneserver")
	report(people[0], server, spam, "accepted", 5)
	flag(server, "a.example")
	onRemote := comment(server)
	exec(`INSERT INTO reports (target_type, comment_id, reason, predefined_reasons, status, resolved_at, remote_reporter_actor_url, remote_reporter_domain, remote_flag_activity_id)
		VALUES ('comment', $1, 'r', $2, 'accepted', now(), 'https://a.example/x', 'a.example', 'https://a.example/y')`, onRemote, spam)

	// Already penalised, or dealt with by a penalty that is over.
	sanction := func(id uuid.UUID, kind string, began int, ends, lifted any) {
		t.Helper()
		exec(`INSERT INTO account_sanctions (user_id, kind, reason, created_at, ends_at, lifted_at)
			VALUES ($1, $2, 'r', now() - make_interval(days => $3), now() + $4::interval, now() + $5::interval)`, id, kind, began, ends, lifted)
	}
	sanction(full("suspended"), "suspension", 9, "9 days", nil)
	sanction(full("served"), "suspension", 9, "-1 days", nil)
	sanction(full("lifted"), "suspension", 9, "9 days", "-1 days")
	sanction(full("unbanned"), "ban", 9, nil, "-1 days")
	sanction(full("relapsed"), "suspension", 20, "-10 days", "-10 days")
	sanction(full("warned"), "warning", 1, nil, nil)
	banned := full("banned")
	exec(`INSERT INTO user_bans (user_id, reason) VALUES ($1, 'r')`, banned)
	exec(`UPDATE users SET is_active = false WHERE id = $1`, full("closed"))
	exec(`UPDATE users SET role = 'moderator' WHERE id = $1`, full("staff"))
	// Back at it after serving a suspension, reported by the same three people again.
	again := seed("again")
	for round, status := range []string{"accepted", "rejected", "accepted"} {
		for _, by := range people {
			file := func() (uuid.UUID, error) {
				return q.CreateAccountReport(ctx, sqlcgen.CreateAccountReportParams{ReporterID: by, ReportedUserID: pgtype.UUID{Bytes: again, Valid: true}, Reason: "r", PredefinedReasons: spam})
			}
			id, err := file()
			if err != nil {
				t.Fatalf("round %d: %v", round, err)
			}
			if _, err := file(); !errors.Is(err, pgx.ErrNoRows) {
				t.Fatalf("round %d, while the last one is open: %v, want no row", round, err)
			}
			if _, err := q.ResolveReport(ctx, sqlcgen.ResolveReportParams{ID: id, Status: status}); err != nil {
				t.Fatal(err)
			}
			if round == 0 { // the first round was ten days ago
				exec(`UPDATE reports SET created_at = now() - interval '10 days' WHERE id = $1`, id)
				exec(`UPDATE account_report_records SET reported_at = now() - interval '10 days' WHERE report_id = $1`, id)
			}
		}
	}
	sanction(again, "suspension", 9, "-1 days", nil)
	top := full("top")
	flag(top, "b.example")

	ask := func(limit int32) []sqlcgen.PreviewSevereSpammersRow {
		t.Helper()
		rows, err := q.PreviewSevereSpammers(ctx, sqlcgen.PreviewSevereSpammersParams{SpamReason: "spamOrMisleading", WindowDays: 30, MinReporters: 3, MaxAccounts: limit})
		if err != nil {
			t.Fatal(err)
		}
		return rows
	}
	rows := ask(100000)
	got := map[string]sqlcgen.PreviewSevereSpammersRow{}
	for _, r := range rows {
		if l, ok := names[r.ID]; ok {
			got[l] = r
		}
	}
	if r := got["again"]; r.Reporters != 3 || r.Reports != 3 {
		t.Errorf("again = %+v, want only the reports since the suspension", r)
	}
	for _, l := range []string{"plain", "commented", "remote", "relapsed", "warned", "again", "top"} {
		if _, ok := got[l]; !ok {
			t.Errorf("%s is missing", l)
		}
		delete(got, l)
	}
	for l, r := range got {
		t.Errorf("%s is listed: %+v", l, r)
	}
	for i, r := range rows {
		if i > 0 && r.Reporters > rows[i-1].Reporters {
			t.Errorf("row %d has more reporters than the one before", i)
		}
		if r.ID == top && (r.Reporters != 4 || r.Reports != 4 || time.Since(r.LastReportedAt) > time.Hour) {
			t.Errorf("top = %+v", r)
		}
	}
	if one := ask(1); len(one) != 1 || one[0].Total != int64(len(rows)) {
		t.Errorf("limited = %+v, want a total of %d", one, len(rows))
	}
}
