//go:build integration

package store

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/vidra/vidra-core/internal/store/sqlcgen"
)

// Fingerprints (0222) go after 90 days, except on an account
// staff closed or suspended, and always go when the account is deleted.
func TestAccountFingerprintRetention(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	st, err := New(ctx, dsn(t))
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	t.Cleanup(st.Close)
	q := sqlcgen.New(st.Pool)
	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := st.Pool.Exec(ctx, sql, args...); err != nil {
			t.Fatalf("%s: %v", sql, err)
		}
	}
	count := func(id uuid.UUID) (n int) {
		t.Helper()
		if err := st.Pool.QueryRow(ctx, `SELECT count(*) FROM account_fingerprints WHERE user_id = $1`, id).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	now := time.Now().UTC().Truncate(time.Microsecond)
	old := now.Add(-100 * 24 * time.Hour)
	digest := func(c string) string { return strings.Repeat(c, 64) }
	record := func(id uuid.UUID, at time.Time, digests ...string) {
		t.Helper()
		arg := sqlcgen.RecordAccountFingerprintsParams{UserID: id, Digests: digests}
		for range digests {
			arg.Kinds = append(arg.Kinds, "address")
			arg.FirstSeen, arg.LastSeen = append(arg.FirstSeen, at), append(arg.LastSeen, at)
		}
		if err := q.RecordAccountFingerprints(ctx, arg); err != nil {
			t.Fatalf("record: %v", err)
		}
	}
	seed := func(active bool) uuid.UUID {
		t.Helper()
		name := "fp-" + uuid.NewString()[:8]
		var id uuid.UUID
		if err := st.Pool.QueryRow(ctx, `INSERT INTO users (username, email, password_hash, role, is_active)
			VALUES ($1, $2, '', 'user', $3) RETURNING id`, name, name+"@example.test", active).Scan(&id); err != nil {
			t.Fatalf("seed: %v", err)
		}
		t.Cleanup(func() { _, _ = st.Pool.Exec(context.Background(), `DELETE FROM users WHERE id = $1`, id) })
		return id
	}
	open, closed, suspended, lifted, own := seed(true), seed(false), seed(true), seed(true), seed(true)
	if _, err := q.SelfDeactivateUser(ctx, own); err != nil {
		t.Fatalf("self-deactivate: %v", err)
	}
	for _, id := range []uuid.UUID{suspended, lifted} {
		exec(`INSERT INTO account_sanctions (user_id, kind, reason, ends_at) VALUES ($1, 'suspension', 'r', now() + interval '1 day')`, id)
	}
	exec(`UPDATE account_sanctions SET lifted_at = now() WHERE user_id = $1`, lifted)
	for _, id := range []uuid.UUID{open, closed, suspended, lifted, own} {
		record(id, old, digest("a"), digest("b"))
	}
	record(open, now, digest("a")) // seen again: this one stays
	prune := func(keep int64) {
		t.Helper()
		if _, err := q.PruneAccountFingerprints(ctx, now.Add(-90*24*time.Hour)); err != nil {
			t.Fatalf("prune: %v", err)
		}
		if _, err := q.CapAccountFingerprints(ctx, keep); err != nil {
			t.Fatalf("cap: %v", err)
		}
	}
	// A row that outlived a deletion goes too, however recent.
	gone := seed(false)
	record(gone, now, digest("a"))
	exec(`UPDATE users SET deleted_at = now() WHERE id = $1`, gone)
	prune(200)
	if n := count(gone); n != 0 {
		t.Errorf("a deleted account keeps %d, want 0", n)
	}
	for name, c := range map[string]struct {
		id   uuid.UUID
		want int
	}{"open": {open, 1}, "closed": {closed, 2}, "suspended": {suspended, 2}, "lifted": {lifted, 0}, "closed by its owner": {own, 0}} {
		if got := count(c.id); got != c.want {
			t.Errorf("%s account keeps %d, want %d", name, got, c.want)
		}
	}

	// Within the hour a repeat writes nothing; the cap keeps the newest.
	record(open, now.Add(30*time.Minute), digest("a"))
	var last time.Time
	if err := st.Pool.QueryRow(ctx, `SELECT last_seen_at FROM account_fingerprints WHERE user_id = $1`, open).Scan(&last); err != nil || !last.Equal(now) {
		t.Errorf("last seen = %v (%v), want %v", last, err, now)
	}
	record(open, now.Add(2*time.Hour), digest("c"))
	prune(1)
	var kept string
	if err := st.Pool.QueryRow(ctx, `SELECT digest FROM account_fingerprints WHERE user_id = $1`, open).Scan(&kept); err != nil || kept != digest("c") {
		t.Errorf("kept %q (%v), want the newest", kept, err)
	}

	// Backfill offers only accounts staff closed or suspended that have none, and
	// nothing that was already past 90 days when they were closed.
	bare, held, banned := seed(false), seed(true), seed(false)
	exec(`INSERT INTO account_sanctions (user_id, kind, reason, ends_at) VALUES ($1, 'suspension', 'r', now() + interval '1 day')`, held)
	exec(`INSERT INTO account_sanctions (user_id, kind, reason) VALUES ($1, 'ban', 'r')`, banned)
	exec(`INSERT INTO user_known_devices (user_id, device_hash, label, last_seen_at) VALUES ($1, 'stale', 'l', now() - interval '100 days'), ($1, 'fresh', 'l', now() - interval '80 days')`, banned)
	for _, id := range []uuid.UUID{bare, open, closed, own, held} {
		exec(`INSERT INTO user_known_devices (user_id, device_hash, label) VALUES ($1, 'hash', 'l')`, id)
		exec(`INSERT INTO login_throttles (user_id, scope, fail_count, window_start) VALUES ($1, 'ok:ip:203.0.113.0/24', 0, now()), ($1, 'ip:198.51.100.0/24', 3, now())`, id)
	}
	rows, err := q.ListFingerprintBackfill(ctx, (90 * 24 * time.Hour).Seconds())
	if err != nil {
		t.Fatal(err)
	}
	got, sawHeld := map[string]string{}, false
	for _, r := range rows {
		if r.UserID == open || r.UserID == closed || r.UserID == own {
			t.Errorf("backfill offered %v", r)
		}
		sawHeld = sawHeld || r.UserID == held
		if r.UserID == banned && r.Source != "fresh" {
			t.Errorf("backfill brought back %q, already past 90 days at the ban", r.Source)
		}
		if r.UserID == bare {
			got[r.Kind] = r.Source
		}
	}
	if !sawHeld {
		t.Error("backfill skipped a suspended account")
	}
	if len(got) != 2 || got["device"] != "hash" || got["network"] != "ip:203.0.113.0/24" {
		t.Errorf("backfill = %v", got)
	}

	// Deleting the account removes all of it, and nothing can write it back.
	if n, err := q.AnonymizeDeletedUser(ctx, sqlcgen.AnonymizeDeletedUserParams{ID: closed, Username: "deleted-" + closed.String(), Email: closed.String() + "@deleted.invalid"}); err != nil || n != 1 {
		t.Fatalf("anonymize = %d, %v", n, err)
	}
	record(closed, now, digest("d"))
	exec(`INSERT INTO user_known_devices (user_id, device_hash, label) VALUES ($1, 'late', 'l')`, closed)
	if err := q.DeleteTracesOfDeletedAccounts(ctx); err != nil {
		t.Fatal(err)
	}
	var left int
	if err := st.Pool.QueryRow(ctx, `SELECT (SELECT count(*) FROM account_fingerprints WHERE user_id = $1)
		+ (SELECT count(*) FROM user_known_devices WHERE user_id = $1)
		+ (SELECT count(*) FROM login_throttles WHERE user_id = $1)`, closed).Scan(&left); err != nil || left != 0 {
		t.Errorf("a deleted account keeps %d rows (%v)", left, err)
	}
}
