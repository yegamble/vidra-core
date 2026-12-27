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

// A suspension (0218) blocks the session lookup until its deadline with no job
// involved, and the expiry reopens only what the suspension itself closed.
func TestSuspensionEnforcementAndExpiry(t *testing.T) {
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
	seed := func(active, hide bool) (uuid.UUID, uuid.UUID) {
		t.Helper()
		name := "susp-" + uuid.NewString()[:8]
		var id uuid.UUID
		if err := st.Pool.QueryRow(ctx, `INSERT INTO users (username, email, password_hash, role, is_active)
			VALUES ($1, $2, '', 'user', $3) RETURNING id`, name, name+"@example.test", active).Scan(&id); err != nil {
			t.Fatalf("seed: %v", err)
		}
		t.Cleanup(func() { _, _ = st.Pool.Exec(context.Background(), `DELETE FROM users WHERE id = $1`, id) })
		sess, err := q.CreateSession(ctx, sqlcgen.CreateSessionParams{UserID: id, RefreshHash: name, ExpiresAt: time.Now().Add(time.Hour)})
		if err != nil {
			t.Fatalf("session: %v", err)
		}
		if _, err := q.CreateAccountSanction(ctx, sqlcgen.CreateAccountSanctionParams{UserID: id, Kind: "suspension", Reason: "r",
			HideContent: hide, EndsAt: pgtype.Timestamptz{Time: time.Now().Add(time.Hour), Valid: true}}); err != nil {
			t.Fatalf("suspend: %v", err)
		}
		return id, sess.ID
	}
	elapse := func(id uuid.UUID) {
		exec(`UPDATE account_sanctions SET ends_at = now() - interval '1 second' WHERE user_id = $1`, id)
	}

	visible, sess := seed(true, false)
	if _, err := q.GetActiveSessionForAccessToken(ctx, sess); !errors.Is(err, pgx.ErrNoRows) {
		t.Errorf("suspended session lookup = %v, want no rows", err)
	}
	rows, err := q.ListUsers(ctx, sqlcgen.ListUsersParams{UserFilter: "suspended", ResultLimit: 200})
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	found := false
	for _, r := range rows {
		found = found || (r.ID == visible && r.SuspendedUntil.Valid)
	}
	if !found {
		t.Error("the suspended filter missed a suspended account")
	}
	if _, err := q.CreateAccountSanction(ctx, sqlcgen.CreateAccountSanctionParams{UserID: visible, Kind: "suspension", Reason: "r",
		EndsAt: pgtype.Timestamptz{Time: time.Now().Add(time.Hour), Valid: true}}); err == nil {
		t.Error("a second open suspension was accepted")
	}
	elapse(visible)
	if _, err := q.GetActiveSessionForAccessToken(ctx, sess); err != nil {
		t.Errorf("session after the deadline = %v, want it honoured before any worker runs", err)
	}

	for name, tc := range map[string]struct {
		prep string
		want int64
	}{
		"hidden content returns":       {"", 1},
		"a banned account stays shut":  {`INSERT INTO user_bans (user_id, reason) VALUES ($1, 'x')`, 0},
		"an owner closure stays shut":  {`INSERT INTO user_self_deactivations (user_id) VALUES ($1)`, 0},
		"a deleted account stays shut": {`UPDATE users SET deleted_at = now() WHERE id = $1`, 0},
	} {
		id, _ := seed(false, true)
		if n, err := q.ExpireSuspension(ctx, id); err != nil || n != 0 {
			t.Fatalf("%s: expiry before the deadline = (%d, %v)", name, n, err)
		}
		elapse(id)
		if tc.prep != "" {
			exec(tc.prep, id)
		}
		if n, err := q.ExpireSuspension(ctx, id); err != nil || n != tc.want {
			t.Errorf("%s: reopened = (%d, %v), want %d", name, n, err, tc.want)
		}
		var active bool
		if err := st.Pool.QueryRow(ctx, `SELECT is_active FROM users WHERE id = $1`, id).Scan(&active); err != nil || active != (tc.want == 1) {
			t.Errorf("%s: is_active = (%v, %v)", name, active, err)
		}
	}
}

// The rules around a suspension that live only in SQL.
func TestSuspensionSideRules(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	st, err := New(ctx, dsn(t))
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	t.Cleanup(st.Close)
	q := sqlcgen.New(st.Pool)
	seed := func(role string) uuid.UUID {
		t.Helper()
		name := "side-" + uuid.NewString()[:8]
		var id uuid.UUID
		if err := st.Pool.QueryRow(ctx, `INSERT INTO users (username, email, password_hash, role)
			VALUES ($1, $2, '', $3) RETURNING id`, name, name+"@example.test", role).Scan(&id); err != nil {
			t.Fatalf("seed: %v", err)
		}
		t.Cleanup(func() { _, _ = st.Pool.Exec(context.Background(), `DELETE FROM users WHERE id = $1`, id) })
		return id
	}
	suspend := func(id uuid.UUID) {
		t.Helper()
		if _, err := q.CreateAccountSanction(ctx, sqlcgen.CreateAccountSanctionParams{UserID: id, Kind: "suspension", Reason: "r",
			EndsAt: pgtype.Timestamptz{Time: time.Now().Add(time.Hour), Valid: true}}); err != nil {
			t.Fatalf("suspend: %v", err)
		}
	}

	t.Run("a suspended admin is not a safety net", func(t *testing.T) {
		tx, err := st.Pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead})
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = tx.Rollback(context.Background()) }()
		admin := seed("admin")
		tq := q.WithTx(tx)
		before, err := tq.CountActiveAdmins(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := tq.CreateAccountSanction(ctx, sqlcgen.CreateAccountSanctionParams{UserID: admin, Kind: "suspension", Reason: "r",
			EndsAt: pgtype.Timestamptz{Time: time.Now().Add(time.Hour), Valid: true}}); err != nil {
			t.Fatal(err)
		}
		if after, err := tq.CountActiveAdmins(ctx); err != nil || after != before-1 {
			t.Errorf("active admins = (%d, %v), want %d", after, err, before-1)
		}
	})

	t.Run("erasure takes the history with it", func(t *testing.T) {
		id := seed("user")
		suspend(id)
		s := uuid.NewString()
		if n, err := q.AnonymizeDeletedUser(ctx, sqlcgen.AnonymizeDeletedUserParams{ID: id, Username: "deleted-" + s, Email: s + "@deleted.invalid"}); err != nil || n != 1 {
			t.Fatalf("anonymize = (%d, %v)", n, err)
		}
		if rows, err := q.ListAccountSanctions(ctx, id); err != nil || len(rows) != 0 {
			t.Errorf("history after erasure = (%d rows, %v), want none", len(rows), err)
		}
	})

	t.Run("two staff acting on each other do not deadlock", func(t *testing.T) {
		a, b := seed("admin"), seed("admin")
		begin := func(target uuid.UUID) *sqlcgen.Queries {
			t.Helper()
			tx, err := st.Pool.Begin(ctx)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = tx.Rollback(context.Background()) })
			if _, err := tx.Exec(ctx, `SET LOCAL lock_timeout = '2s'`); err != nil {
				t.Fatal(err)
			}
			tq := q.WithTx(tx)
			if _, err := tq.LockUserForSanction(ctx, target); err != nil {
				t.Fatal(err)
			}
			return tq
		}
		onB, onA := begin(b), begin(a)
		note := func(tq *sqlcgen.Queries, by, target uuid.UUID) error {
			_, err := tq.CreateAccountSanction(ctx, sqlcgen.CreateAccountSanctionParams{UserID: target, Kind: "warning", Reason: "r",
				CreatedBy: pgtype.UUID{Bytes: by, Valid: true}})
			return err
		}
		if err := errors.Join(note(onB, a, b), note(onA, b, a)); err != nil {
			t.Errorf("crossed sanctions: %v", err)
		}
	})
}
