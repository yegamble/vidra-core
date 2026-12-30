//go:build integration

package store

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/vidra/vidra-core/internal/store/sqlcgen"
)

// The rules that keep a private note private live in SQL, so they are proven here.
func TestStaffMessages(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	st, err := New(ctx, dsn(t))
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	t.Cleanup(st.Close)
	q := sqlcgen.New(st.Pool)
	seed := func() uuid.UUID {
		t.Helper()
		name := "staffmsg-" + uuid.NewString()[:8]
		var id uuid.UUID
		if err := st.Pool.QueryRow(ctx, `INSERT INTO users (username, email, password_hash)
			VALUES ($1, $2, '') RETURNING id`, name, name+"@example.test").Scan(&id); err != nil {
			t.Fatalf("seed: %v", err)
		}
		t.Cleanup(func() { _, _ = st.Pool.Exec(context.Background(), `DELETE FROM users WHERE id = $1`, id) })
		return id
	}
	note := func(user uuid.UUID, text string, send bool) uuid.UUID {
		t.Helper()
		s, err := q.CreateAccountSanction(ctx, sqlcgen.CreateAccountSanctionParams{UserID: user, Kind: "note", InternalNote: text, Send: send})
		if err != nil || s.SentAt.Valid != send {
			t.Fatalf("note = %+v, %v", s, err)
		}
		return s.ID
	}
	unread := func(user uuid.UUID) (n int) {
		t.Helper()
		if err := st.Pool.QueryRow(ctx, `SELECT count(*) FROM notifications WHERE user_id = $1 AND type = 'staff_message' AND read_at IS NULL`, user).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	read := func(user, id uuid.UUID) int64 {
		t.Helper()
		n, err := q.MarkStaffMessagesRead(ctx, sqlcgen.MarkStaffMessagesReadParams{ID: id, UserID: user})
		if err != nil {
			t.Fatal(err)
		}
		return n
	}
	user, other := seed(), seed()
	private := note(user, "private", false)
	first := note(user, "first", true)
	second := note(user, "second", true)
	for range 2 {
		if err := q.NotifyStaffMessage(ctx, user); err != nil {
			t.Fatal(err)
		}
	}
	if unread(user) != 1 {
		t.Errorf("%d unread notices, want one however many messages", unread(user))
	}
	if _, err := q.CreateAccountSanction(ctx, sqlcgen.CreateAccountSanctionParams{UserID: user, Kind: "warning", Reason: "r", InternalNote: "n", Send: true}); err == nil {
		t.Error("a warning's staff text was marked as sent")
	}

	msgs, err := q.ListStaffMessages(ctx, user)
	if err != nil || len(msgs) != 2 || msgs[0].Body != "second" || msgs[1].Body != "first" {
		t.Fatalf("messages = %+v, %v", msgs, err)
	}
	if n := read(user, private) + read(other, first); n != 0 {
		t.Errorf("marked %d rows through a private note or another account", n)
	}
	// Seeing the first says nothing about the second, which arrived later.
	if n := read(user, first); n != 1 || unread(user) != 1 {
		t.Errorf("read first = %d rows with %d notices left, want 1 and 1", n, unread(user))
	}
	if msgs, _ = q.ListStaffMessages(ctx, user); msgs[0].ReadAt.Valid || !msgs[1].ReadAt.Valid {
		t.Errorf("after the first: %+v", msgs)
	}
	was := msgs[1].ReadAt.Time
	if n := read(user, second); n != 2 || unread(user) != 0 {
		t.Errorf("read second = %d rows with %d notices left, want 2 and 0", n, unread(user))
	}
	if msgs, _ = q.ListStaffMessages(ctx, user); !msgs[0].ReadAt.Valid || !msgs[1].ReadAt.Time.Equal(was) {
		t.Errorf("the first reading must be kept: %+v", msgs)
	}
	// Two writers: the one that started first may be the one that commits last.
	tx, err := st.Pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(context.Background()) }()
	if _, err := tx.Exec(ctx, `SELECT 1`); err != nil {
		t.Fatal(err)
	}
	quick := note(user, "started last", true)
	if _, err := q.WithTx(tx).CreateAccountSanction(ctx, sqlcgen.CreateAccountSanctionParams{UserID: user, Kind: "note", InternalNote: "started first", Send: true}); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	read(user, quick)
	if msgs, _ = q.ListStaffMessages(ctx, user); msgs[0].Body != "started first" || msgs[0].ReadAt.Valid {
		t.Errorf("a message nobody saw was marked read: %+v", msgs[0])
	}
	var touched bool
	if err := st.Pool.QueryRow(ctx, `SELECT acknowledged_at IS NOT NULL FROM account_sanctions WHERE id = $1`, private).Scan(&touched); err != nil || touched {
		t.Errorf("the private note was marked read: %v, %v", touched, err)
	}
}
