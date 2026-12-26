package messaging

import (
	"context"
	"testing"

	"github.com/google/uuid"
)

// An encrypted conversation has no rows in messages, so "read up to the newest
// message" found nothing and returned without recording anything: its unread
// count could never be cleared. Opening a conversation now also stamps when it
// was read.
func TestMarkReadStampsWhenTheConversationWasRead(t *testing.T) {
	ctx := context.Background()
	ada, bob := uuid.New(), uuid.New()
	repo := newFakeRepo(ada, bob)
	svc := NewService(repo)
	conv, err := svc.StartConversation(ctx, ada, bob)
	if err != nil {
		t.Fatalf("StartConversation: %v", err)
	}

	// No plaintext message exists, as in an encrypted conversation.
	if err := svc.MarkRead(ctx, bob, conv.ID, nil); err != nil {
		t.Fatalf("MarkRead: %v", err)
	}
	if got := repo.readAt[conv.ID][bob]; got != 1 {
		t.Fatalf("bob's conversation was stamped read %d times, want 1", got)
	}
	if got := repo.readAt[conv.ID][ada]; got != 0 {
		t.Fatalf("ada's conversation was stamped read %d times, want 0", got)
	}

	// Someone outside the conversation stamps nothing.
	if err := svc.MarkRead(ctx, uuid.New(), conv.ID, nil); err != ErrNotParticipant {
		t.Fatalf("MarkRead by a stranger = %v, want ErrNotParticipant", err)
	}
	if got := len(repo.readAt[conv.ID]); got != 1 {
		t.Fatalf("%d people have a read stamp, want 1", got)
	}
}
