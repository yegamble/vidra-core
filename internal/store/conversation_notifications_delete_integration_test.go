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

// Leaving a conversation drops that person's message notifications for it,
// read or not, and nothing else: not their other notifications, not their
// message notifications for other conversations, not anyone else's.
func TestDeleteConversationMessageNotifications(t *testing.T) {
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
		c, err := q.CreateGroupConversation(ctx, sqlcgen.CreateGroupConversationParams{CreatedBy: ada})
		if err != nil {
			t.Fatalf("CreateGroupConversation: %v", err)
		}
		convs[i] = c.ID
	}
	defer func() {
		_, _ = st.Pool.Exec(context.Background(), `DELETE FROM conversations WHERE id = ANY($1)`, convs[:])
	}()
	uid := func(id uuid.UUID) pgtype.UUID { return pgtype.UUID{Bytes: id, Valid: true} }
	notify := func(user uuid.UUID, kind string, conv pgtype.UUID) uuid.UUID {
		t.Helper()
		n, err := q.CreateNotification(ctx, sqlcgen.CreateNotificationParams{UserID: user, Type: kind, ActorID: uid(ada), ConversationID: conv})
		if err != nil {
			t.Fatalf("CreateNotification: %v", err)
		}
		return n.ID
	}
	unread := notify(bob, "message", uid(convs[0]))
	read := notify(bob, "message", uid(convs[0]))
	if _, err := st.Pool.Exec(ctx, `UPDATE notifications SET read_at = now() WHERE id = $1`, read); err != nil {
		t.Fatalf("mark read: %v", err)
	}
	keep := []uuid.UUID{
		notify(bob, "message", uid(convs[1])), // another conversation
		notify(bob, "follow", pgtype.UUID{}),  // another kind
		notify(ada, "message", uid(convs[0])), // another person
	}

	if err := q.DeleteConversationMessageNotifications(ctx, sqlcgen.DeleteConversationMessageNotificationsParams{
		UserID: bob, ConversationID: uid(convs[0]),
	}); err != nil {
		t.Fatalf("DeleteConversationMessageNotifications: %v", err)
	}

	count := func(ids ...uuid.UUID) int {
		t.Helper()
		var n int
		if err := st.Pool.QueryRow(ctx, `SELECT count(*) FROM notifications WHERE id = ANY($1)`, ids).Scan(&n); err != nil {
			t.Fatalf("count: %v", err)
		}
		return n
	}
	if n := count(unread, read); n != 0 {
		t.Fatalf("%d of the leaver's message notifications for the conversation remain, want 0", n)
	}
	if n := count(keep...); n != len(keep) {
		t.Fatalf("%d of %d unrelated notifications remain, want all of them", n, len(keep))
	}
}
