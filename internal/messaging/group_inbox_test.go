package messaging

import (
	"context"
	"testing"

	"github.com/google/uuid"
)

// A group row carries who is in it: a client cannot name a group from one
// "other participant". A caller that does not ask for groups gets none, so a
// client that predates them never reads a group as a pair.
func TestInboxCarriesGroupsOnlyWhenAsked(t *testing.T) {
	ctx := context.Background()
	ada, bob, cy := uuid.New(), uuid.New(), uuid.New()
	repo := newFakeRepo(ada, bob, cy)
	svc := NewService(repo)
	pair, err := svc.StartConversation(ctx, ada, bob)
	if err != nil {
		t.Fatalf("StartConversation: %v", err)
	}
	group := fakeGroup(repo, ada, bob, cy)
	for _, conv := range []uuid.UUID{pair.ID, group} {
		if _, err := svc.SendMessage(ctx, bob, conv, "hello", nil); err != nil {
			t.Fatalf("SendMessage: %v", err)
		}
	}

	plain, total, err := svc.ListConversations(ctx, ada, false, 20, 0)
	if err != nil || total != 1 || len(plain) != 1 || plain[0].ID != pair.ID || plain[0].Kind != KindDirect || plain[0].Members != nil {
		t.Fatalf("inbox without groups = %+v (total %d), %v; want only the pair, with no member list", plain, total, err)
	}

	all, total, err := svc.ListConversations(ctx, ada, true, 20, 0)
	if err != nil || total != 2 || len(all) != 2 {
		t.Fatalf("inbox with groups = %d rows (total %d), %v; want 2", len(all), total, err)
	}
	for _, c := range all {
		if want := map[uuid.UUID]int{pair.ID: 0, group: 3}[c.ID]; len(c.Members) != want {
			t.Fatalf("conversation %s (%s) carries %d members, want %d", c.ID, c.Kind, len(c.Members), want)
		}
	}

	// Opened by id — from a notification — a group names its members too.
	one, err := svc.GetConversation(ctx, cy, group)
	if err != nil || one.Kind != KindGroup || len(one.Members) != 3 {
		t.Fatalf("GetConversation(group) = %+v, %v; want the group with its 3 members", one, err)
	}
}
