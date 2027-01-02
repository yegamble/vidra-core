//go:build integration

package store

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/vidra/vidra-core/migrations"
)

// Undoing 0225 keeps each person's newest report, and the account's whole record.
func TestAccountReportsAgainDown(t *testing.T) {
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
	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := tx.Exec(ctx, sql, args...); err != nil {
			t.Fatalf("%s: %v", sql, err)
		}
	}
	down, err := migrations.FS.ReadFile("0225_account_reports_again.down.sql")
	if err != nil {
		t.Fatal(err)
	}
	var ids [3]uuid.UUID
	for i := range ids {
		n := "rd-" + uuid.NewString()[:8]
		if err := tx.QueryRow(ctx, `INSERT INTO users (username, email, password_hash) VALUES ($1, $2, '') RETURNING id`,
			n, n+"@example.test").Scan(&ids[i]); err != nil {
			t.Fatal(err)
		}
	}
	// A temporary table hides the real one, which other packages' tests use.
	exec(`CREATE TEMP TABLE reports (LIKE public.reports INCLUDING DEFAULTS) ON COMMIT DROP`)
	exec(`CREATE UNIQUE INDEX reports_reporter_open_account_idx ON reports (reporter_id, reported_user_id)
		WHERE reported_user_id IS NOT NULL AND status = 'open'`)
	exec(`CREATE TRIGGER account_report_records_track AFTER INSERT OR DELETE OR UPDATE OF status, resolved_at ON reports
		FOR EACH ROW EXECUTE FUNCTION account_report_records_track()`)
	about := ids[2]
	for _, r := range []struct {
		by     uuid.UUID
		reason string
		status string
		days   int
	}{{ids[0], "oldest", "accepted", 3}, {ids[0], "older", "rejected", 2}, {ids[0], "newest", "open", 1}, {ids[1], "only", "accepted", 9}} {
		exec(`INSERT INTO reports (reporter_id, target_type, reported_user_id, reason, status, created_at)
			VALUES ($1, 'account', $2, $3, $4, now() - make_interval(days => $5))`, r.by, about, r.reason, r.status, r.days)
	}

	exec(string(down))

	var left string
	var records int
	if err := tx.QueryRow(ctx, `SELECT (SELECT string_agg(reason, ' ' ORDER BY reason) FROM reports),
		(SELECT count(*) FROM account_report_records WHERE user_id = $1)`, about).Scan(&left, &records); err != nil {
		t.Fatal(err)
	}
	if left != "newest only" || records != 4 {
		t.Errorf("left %q and %d records, want \"newest only\" and 4", left, records)
	}
}
