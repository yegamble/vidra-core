//go:build integration

package store

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/vidra/vidra-core/internal/store/sqlcgen"
)

// MarkConversationNotificationsRead against real PostgreSQL: it reads exactly
// the caller's unread `message` rows for one conversation and nothing else.
func TestMarkConversationNotificationsRead(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	st, err := New(ctx, dsn(t))
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	defer st.Close()
	q := st.Queries()

	ada, bob := seedDMUser(t, st, "ada"), seedDMUser(t, st, "bob")
	defer func() {
		_, _ = st.Pool.Exec(context.Background(), `DELETE FROM users WHERE id = ANY($1)`, []uuid.UUID{ada, bob})
	}()
	var convs [2]uuid.UUID
	for i := range convs {
		conv, err := q.CreateConversation(ctx, nil)
		if err != nil {
			t.Fatalf("CreateConversation: %v", err)
		}
		convs[i] = conv.ID
		defer func() { _, _ = st.Pool.Exec(context.Background(), `DELETE FROM conversations WHERE id = $1`, conv.ID) }()
	}
	// Bob: two message rows for conv 0, one for conv 1, one non-message row.
	// Ada: one message row for conv 0, which Bob's read must not touch.
	insert := func(user uuid.UUID, typ string, conv *uuid.UUID) {
		t.Helper()
		if _, err := st.Pool.Exec(ctx,
			`INSERT INTO notifications (user_id, type, actor_id, conversation_id) VALUES ($1, $2, $3, $4)`,
			user, typ, ada, conv); err != nil {
			t.Fatalf("seed notification: %v", err)
		}
	}
	insert(bob, "message", &convs[0])
	insert(bob, "message", &convs[0])
	insert(bob, "message", &convs[1])
	insert(bob, "follow", nil)
	insert(ada, "message", &convs[0])

	if err := q.MarkConversationNotificationsRead(ctx, sqlcgen.MarkConversationNotificationsReadParams{
		UserID: bob, ConversationID: pgUUIDVal(convs[0]),
	}); err != nil {
		t.Fatalf("MarkConversationNotificationsRead: %v", err)
	}
	unread := func(user uuid.UUID) (n int) {
		t.Helper()
		if err := st.Pool.QueryRow(ctx,
			`SELECT count(*) FROM notifications WHERE user_id = $1 AND read_at IS NULL`, user).Scan(&n); err != nil {
			t.Fatalf("count: %v", err)
		}
		return n
	}
	if got := unread(bob); got != 2 {
		t.Fatalf("bob unread = %d, want 2 (the other conversation's message and the follow)", got)
	}
	if got := unread(ada); got != 1 {
		t.Fatalf("ada unread = %d, want 1 (untouched by bob's read)", got)
	}
}
