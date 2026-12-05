//go:build integration

package store

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/vidra/vidra-core/internal/store/sqlcgen"
)

// selfReactivationFixture is one fresh account against the real schema, cleaned
// up through users → ON DELETE CASCADE.
func selfReactivationFixture(t *testing.T) (*Store, uuid.UUID) {
	t.Helper()
	ctx := t.Context()
	st, err := New(ctx, dsn(t))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(st.Close)
	suffix := uuid.NewString()[:8]
	var id uuid.UUID
	if err := st.Pool.QueryRow(ctx,
		`INSERT INTO users (username, email, password_hash, role) VALUES ($1, $2, 'x', 'user') RETURNING id`,
		"selfreact-"+suffix, "selfreact-"+suffix+"@example.test").Scan(&id); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = st.Pool.Exec(context.Background(), `DELETE FROM users WHERE id = $1`, id) })
	return st, id
}

func selfReactivationRow(t *testing.T, st *Store, id uuid.UUID) (active, marker bool) {
	t.Helper()
	if err := st.Pool.QueryRow(t.Context(),
		`SELECT u.is_active, EXISTS (SELECT 1 FROM user_self_deactivations d WHERE d.user_id = u.id) FROM users u WHERE u.id = $1`,
		id).Scan(&active, &marker); err != nil {
		t.Fatal(err)
	}
	return active, marker
}

func TestSelfDeactivationWritesFlagAndMarkerTogether(t *testing.T) {
	st, id := selfReactivationFixture(t)
	q := st.Queries()
	ctx := t.Context()
	if n, err := q.SelfDeactivateUser(ctx, id); err != nil || n != 1 {
		t.Fatalf("SelfDeactivateUser = %d, %v; want 1", n, err)
	}
	if active, marker := selfReactivationRow(t, st, id); active || !marker {
		t.Fatalf("after self-deactivate: active=%v marker=%v, want false/true", active, marker)
	}
	// An account that is already inactive is not marked: a staff action that
	// got there first keeps the account out of its owner's hands.
	other, otherID := selfReactivationFixture(t)
	if err := other.Queries().DeactivateUser(ctx, otherID); err != nil {
		t.Fatal(err)
	}
	if n, err := q.SelfDeactivateUser(ctx, otherID); err != nil || n != 0 {
		t.Fatalf("SelfDeactivateUser on an inactive account = %d, %v; want 0", n, err)
	}
	if _, marker := selfReactivationRow(t, st, otherID); marker {
		t.Fatal("an account already disabled by staff must not get a marker")
	}
}

func TestSelfReactivationConditionalWrite(t *testing.T) {
	ctx := t.Context()
	reactivate := func(st *Store, id uuid.UUID) bool {
		t.Helper()
		ok, err := st.SelfReactivationRepository().ReactivateSelfDeactivatedAccount(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		return ok
	}

	t.Run("marked account reopens once and loses its sessions", func(t *testing.T) {
		st, id := selfReactivationFixture(t)
		q := st.Queries()
		if _, err := q.CreateSession(ctx, sqlcgen.CreateSessionParams{UserID: id, RefreshHash: uuid.NewString(), UserAgent: "t", ExpiresAt: time.Now().Add(time.Hour)}); err != nil {
			t.Fatal(err)
		}
		if _, err := q.SelfDeactivateUser(ctx, id); err != nil {
			t.Fatal(err)
		}
		if !reactivate(st, id) {
			t.Fatal("a self-deactivated account must reactivate")
		}
		if active, marker := selfReactivationRow(t, st, id); !active || marker {
			t.Fatalf("after reactivate: active=%v marker=%v, want true/false", active, marker)
		}
		var live int
		if err := st.Pool.QueryRow(ctx, `SELECT count(*) FROM sessions WHERE user_id = $1 AND revoked_at IS NULL`, id).Scan(&live); err != nil {
			t.Fatal(err)
		}
		if live != 0 {
			t.Fatalf("%d sessions survived reactivation, want 0", live)
		}
		if reactivate(st, id) {
			t.Fatal("a second reactivation must change nothing")
		}
	})

	t.Run("inactive without a marker stays shut", func(t *testing.T) {
		// The imported-suspended / pre-0155-ban shape: inactive, no ban row,
		// no marker.
		st, id := selfReactivationFixture(t)
		if _, err := st.Pool.Exec(ctx, `UPDATE users SET is_active = FALSE WHERE id = $1`, id); err != nil {
			t.Fatal(err)
		}
		if reactivate(st, id) {
			t.Fatal("an inactive account with no marker must not reactivate")
		}
	})

	t.Run("marker plus ban row stays shut", func(t *testing.T) {
		st, id := selfReactivationFixture(t)
		q := st.Queries()
		if _, err := q.SelfDeactivateUser(ctx, id); err != nil {
			t.Fatal(err)
		}
		if err := q.UpsertUserBan(ctx, sqlcgen.UpsertUserBanParams{UserID: id, Reason: ""}); err != nil {
			t.Fatal(err)
		}
		if reactivate(st, id) {
			t.Fatal("a banned account must not reactivate")
		}
		if _, marker := selfReactivationRow(t, st, id); !marker {
			t.Fatal("a refused reactivation must not consume the marker")
		}
	})

	t.Run("confirmed second factor stays shut", func(t *testing.T) {
		st, id := selfReactivationFixture(t)
		q := st.Queries()
		if _, err := q.SelfDeactivateUser(ctx, id); err != nil {
			t.Fatal(err)
		}
		if _, err := st.Pool.Exec(ctx, `INSERT INTO user_mfa (user_id, totp_secret_sealed, enabled) VALUES ($1, 'sealed', TRUE)`, id); err != nil {
			t.Fatal(err)
		}
		if reactivate(st, id) {
			t.Fatal("an MFA-enrolled account must not reactivate on a password alone")
		}
		state, err := q.GetSelfReactivationState(ctx, id)
		if err != nil || !state.MfaEnrolled || !state.HasMarker || state.Banned || state.Deleted {
			t.Fatalf("state = %+v, %v", state, err)
		}
	})

	t.Run("staff disable after self-deactivate clears the marker", func(t *testing.T) {
		st, id := selfReactivationFixture(t)
		q := st.Queries()
		if _, err := q.SelfDeactivateUser(ctx, id); err != nil {
			t.Fatal(err)
		}
		// The admin edit's transaction: the users write, then the marker
		// delete; the ban row lands afterwards.
		tx, err := st.Pool.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		tq := q.WithTx(tx)
		inactive := false
		if _, err := tq.AdminUpdateUser(ctx, sqlcgen.AdminUpdateUserParams{ID: id, IsActive: &inactive}); err != nil {
			t.Fatal(err)
		}
		if err := tq.ClearSelfDeactivation(ctx, id); err != nil {
			t.Fatal(err)
		}
		if err := tx.Commit(ctx); err != nil {
			t.Fatal(err)
		}
		// The window before the ban row exists.
		if reactivate(st, id) {
			t.Fatal("reactivation between the staff disable and its ban row must be refused")
		}
		if err := q.UpsertUserBan(ctx, sqlcgen.UpsertUserBanParams{UserID: id, Reason: ""}); err != nil {
			t.Fatal(err)
		}
		if reactivate(st, id) {
			t.Fatal("reactivation after the staff flow completed must be refused")
		}
	})

	t.Run("reactivation waiting on a staff disable sees its marker delete", func(t *testing.T) {
		st, id := selfReactivationFixture(t)
		q := st.Queries()
		if _, err := q.SelfDeactivateUser(ctx, id); err != nil {
			t.Fatal(err)
		}
		tx, err := st.Pool.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = tx.Rollback(ctx) }()
		tq := q.WithTx(tx)
		var staffPID int32
		if err := tx.QueryRow(ctx, `SELECT pg_backend_pid()`).Scan(&staffPID); err != nil {
			t.Fatal(err)
		}
		inactive := false
		if _, err := tq.AdminUpdateUser(ctx, sqlcgen.AdminUpdateUserParams{ID: id, IsActive: &inactive}); err != nil {
			t.Fatal(err)
		}
		// The staff transaction holds the row; start the reactivation now, while
		// the marker is still committed, and wait until IT — a reactivation
		// statement, blocked by THIS staff transaction — is waiting. Any other
		// lock wait on a shared database must not satisfy the wait.
		done := make(chan bool, 1)
		go func() {
			ok, err := st.SelfReactivationRepository().ReactivateSelfDeactivatedAccount(ctx, id)
			if err != nil {
				t.Error(err)
			}
			done <- ok
		}()
		deadline := time.Now().Add(10 * time.Second)
		for {
			var waiting int
			if err := st.Pool.QueryRow(ctx,
				`SELECT count(*) FROM pg_stat_activity
				 WHERE $1::int = ANY (pg_blocking_pids(pid))
				   AND (query LIKE '-- name: LockUserForReactivation %'
				        OR query LIKE '-- name: ReactivateSelfDeactivatedUser %')`, staffPID).Scan(&waiting); err != nil {
				t.Fatal(err)
			}
			if waiting > 0 {
				break
			}
			if time.Now().After(deadline) {
				t.Fatal("the reactivation never blocked on the staff transaction's row lock")
			}
			time.Sleep(20 * time.Millisecond)
		}
		if err := tq.ClearSelfDeactivation(ctx, id); err != nil {
			t.Fatal(err)
		}
		if err := tx.Commit(ctx); err != nil {
			t.Fatal(err)
		}
		if <-done {
			t.Fatal("a reactivation that waited on a staff disable must not overtake it")
		}
		if active, _ := selfReactivationRow(t, st, id); active {
			t.Fatal("the account must stay disabled")
		}
	})

	t.Run("tombstone stays shut and loses its marker", func(t *testing.T) {
		st, id := selfReactivationFixture(t)
		q := st.Queries()
		if _, err := q.SelfDeactivateUser(ctx, id); err != nil {
			t.Fatal(err)
		}
		suffix := uuid.NewString()[:8]
		if n, err := q.AnonymizeDeletedUser(ctx, sqlcgen.AnonymizeDeletedUserParams{ID: id, Username: "deleted-" + suffix, Email: "deleted-" + suffix + "@deleted.invalid"}); err != nil || n != 1 {
			t.Fatalf("AnonymizeDeletedUser = %d, %v", n, err)
		}
		if _, marker := selfReactivationRow(t, st, id); marker {
			t.Fatal("the tombstone must clear the marker")
		}
		if reactivate(st, id) {
			t.Fatal("a tombstone must not reactivate")
		}
	})

	t.Run("discarded account loses its marker", func(t *testing.T) {
		st, id := selfReactivationFixture(t)
		q := st.Queries()
		if _, err := q.SelfDeactivateUser(ctx, id); err != nil {
			t.Fatal(err)
		}
		if err := q.DeactivateUser(ctx, id); err != nil {
			t.Fatal(err)
		}
		if _, marker := selfReactivationRow(t, st, id); marker {
			t.Fatal("the staff-side DeactivateUser must clear the marker")
		}
	})
}
