package notification

import (
	"context"
	"testing"

	"github.com/google/uuid"
)

// A conversation has one unread message notification, however many messages
// arrive: it names the newest sender. Reading it lets the next message make a
// new one, and each conversation has its own.
func TestOneUnreadMessageNotificationPerConversation(t *testing.T) {
	repo := &fakeRepo{}
	svc := NewService(repo)
	ctx := context.Background()
	me, bob, cy := uuid.New(), uuid.New(), uuid.New()
	group, pair := uuid.New(), uuid.New()
	unread := func() []Item {
		t.Helper()
		items, _, err := svc.List(ctx, me, true, 50, 0)
		if err != nil {
			t.Fatalf("List: %v", err)
		}
		return items
	}
	for _, sender := range []uuid.UUID{bob, cy, bob, cy} {
		if err := svc.NotifyMessage(ctx, me, sender, group); err != nil {
			t.Fatalf("NotifyMessage: %v", err)
		}
	}
	got := unread()
	if len(got) != 1 || got[0].ConversationID != group.String() || len(repo.notifs) != 1 || uuid.UUID(repo.notifs[0].ActorID.Bytes) != cy {
		t.Fatalf("after four messages in one conversation: %d unread, %+v; want one, from the newest sender", len(got), got)
	}
	if err := svc.NotifyMessage(ctx, me, bob, pair); err != nil {
		t.Fatalf("NotifyMessage: %v", err)
	}
	if got := unread(); len(got) != 2 {
		t.Fatalf("a message in another conversation: %d unread, want 2", len(got))
	}
	if err := svc.MarkConversationRead(ctx, me, group); err != nil {
		t.Fatalf("MarkConversationRead: %v", err)
	}
	if err := svc.NotifyMessage(ctx, me, bob, group); err != nil {
		t.Fatalf("NotifyMessage: %v", err)
	}
	all, _, err := svc.List(ctx, me, false, 50, 0)
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if got := unread(); len(got) != 2 || len(all) != 3 {
		t.Fatalf("after reading the thread and a new message: %d unread of %d; want 2 of 3", len(got), len(all))
	}
}
