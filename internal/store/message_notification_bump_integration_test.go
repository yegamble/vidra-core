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

// A conversation's unread message notification is moved, not multiplied: the
// statement that does it touches the recipient's one unread row for that
// conversation and nothing else.
func TestBumpUnreadMessageNotification(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	st, err := New(ctx, dsn(t))
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	defer st.Close()
	q := st.Queries()
	ada, bob, cy := seedDMUser(t, st, "ada"), seedDMUser(t, st, "bob"), seedDMUser(t, st, "cy")
	defer func() {
		_, _ = st.Pool.Exec(context.Background(), `DELETE FROM users WHERE id = ANY($1)`, []uuid.UUID{ada, bob, cy})
	}()
	key := "bump:" + ada.String() + ":" + bob.String()
	conv, err := q.CreateConversation(ctx, &key)
	if err != nil {
		t.Fatalf("CreateConversation: %v", err)
	}
	defer func() {
		_, _ = st.Pool.Exec(context.Background(), `DELETE FROM conversations WHERE id = $1`, conv.ID)
	}()
	uid := func(id uuid.UUID) pgtype.UUID { return pgtype.UUID{Bytes: id, Valid: true} }
	bump := func(recipient, actor uuid.UUID) int64 {
		t.Helper()
		n, err := q.BumpUnreadMessageNotification(ctx, sqlcgen.BumpUnreadMessageNotificationParams{
			UserID: recipient, ActorID: uid(actor), ConversationID: uid(conv.ID),
		})
		if err != nil {
			t.Fatalf("BumpUnreadMessageNotification: %v", err)
		}
		return n
	}
	if n := bump(ada, bob); n != 0 {
		t.Fatalf("with nothing unread, moved %d rows; want 0", n)
	}
	first, err := q.CreateNotification(ctx, sqlcgen.CreateNotificationParams{
		UserID: ada, Type: "message", ActorID: uid(bob), ConversationID: uid(conv.ID),
	})
	if err != nil {
		t.Fatalf("CreateNotification: %v", err)
	}
	// A comment notification for the same person is not a message one.
	if _, err := q.CreateNotification(ctx, sqlcgen.CreateNotificationParams{UserID: ada, Type: "follow", ActorID: uid(bob)}); err != nil {
		t.Fatalf("CreateNotification: %v", err)
	}
	if n := bump(ada, cy); n != 1 {
		t.Fatalf("with one unread, moved %d rows; want 1", n)
	}
	if n := bump(cy, bob); n != 0 {
		t.Fatalf("another recipient's bump moved %d rows; want 0", n)
	}
	var actor uuid.UUID
	var total int
	if err := st.Pool.QueryRow(ctx,
		`SELECT actor_id, (SELECT count(*) FROM notifications WHERE user_id = $2 AND type = 'message') FROM notifications WHERE id = $1`,
		first.ID, ada).Scan(&actor, &total); err != nil {
		t.Fatalf("read back: %v", err)
	}
	if actor != cy || total != 1 {
		t.Fatalf("after a second message: actor %s, %d message notifications; want the newest sender and 1", actor, total)
	}
	if err := q.MarkConversationNotificationsRead(ctx, sqlcgen.MarkConversationNotificationsReadParams{UserID: ada, ConversationID: uid(conv.ID)}); err != nil {
		t.Fatalf("MarkConversationNotificationsRead: %v", err)
	}
	if n := bump(ada, bob); n != 0 {
		t.Fatalf("after the thread was read, moved %d rows; want 0 so a new one is made", n)
	}
}
