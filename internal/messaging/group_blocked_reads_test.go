package messaging

import (
	"context"
	"slices"
	"testing"

	"github.com/google/uuid"
)

// The message queries hide, in a group, what the reader has blocked — so both
// ways of reading a thread must say who is reading. A read made for nobody
// would hide nothing.
func TestMessageReadsNameTheReader(t *testing.T) {
	ctx := context.Background()
	ada, bob, cy := uuid.New(), uuid.New(), uuid.New()
	repo := newFakeRepo(ada, bob, cy)
	svc := NewService(repo)
	group := fakeGroup(repo, ada, bob, cy)
	if _, err := svc.SendMessage(ctx, bob, group, "one", nil); err != nil {
		t.Fatalf("SendMessage: %v", err)
	}
	newest, err := svc.SendMessage(ctx, cy, group, "two", nil)
	if err != nil {
		t.Fatalf("SendMessage: %v", err)
	}
	if _, err := svc.ListMessages(ctx, ada, group, 50, 0); err != nil {
		t.Fatalf("ListMessages: %v", err)
	}
	if _, err := svc.ListMessagesBefore(ctx, ada, group, newest.ID, 50); err != nil {
		t.Fatalf("ListMessagesBefore: %v", err)
	}
	if want := []uuid.UUID{ada, ada}; !slices.Equal(repo.readers, want) {
		t.Fatalf("the reads were made for %v, want both for the caller", repo.readers)
	}
}
