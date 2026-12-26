package messaging

import (
	"context"
	"errors"
	"testing"

	"github.com/google/uuid"
)

// Anyone can leave a group, and from then on is a stranger to it. Only the
// owner can take someone else out: the creator while they are a member, and
// after that whoever has been in the group longest.
func TestLeavingAndRemovingFromAGroup(t *testing.T) {
	ctx := context.Background()
	ada, bob, cy, dee := uuid.New(), uuid.New(), uuid.New(), uuid.New()
	repo := newFakeRepo(ada, bob, cy, dee)
	svc := NewService(repo)
	group := fakeGroup(repo, ada, bob, cy, dee) // ada made it; the rest joined in this order
	owner := func() uuid.UUID {
		t.Helper()
		g, err := svc.GetConversation(ctx, dee, group)
		if err != nil {
			t.Fatalf("GetConversation: %v", err)
		}
		return g.OwnerID
	}
	if owner() != ada {
		t.Fatalf("owner = %s, want the creator", owner())
	}

	// A member who is not the owner cannot remove anyone; a stranger learns nothing.
	if err := svc.RemoveMember(ctx, bob, group, cy); !errors.Is(err, ErrNotGroupOwner) {
		t.Fatalf("a non-owner removing a member = %v, want ErrNotGroupOwner", err)
	}
	if err := svc.RemoveMember(ctx, uuid.New(), group, cy); !errors.Is(err, ErrNotParticipant) {
		t.Fatalf("a stranger removing a member = %v, want ErrNotParticipant", err)
	}
	if err := svc.RemoveMember(ctx, ada, group, uuid.New()); !errors.Is(err, ErrMemberNotFound) {
		t.Fatalf("removing someone who is not in the group = %v, want ErrMemberNotFound", err)
	}

	// The owner removes cy. cy is out, and was not recorded as having left.
	if err := svc.RemoveMember(ctx, ada, group, cy); err != nil {
		t.Fatalf("owner removing a member: %v", err)
	}
	if _, err := svc.SendMessage(ctx, cy, group, "still here?", nil); !errors.Is(err, ErrNotParticipant) {
		t.Fatalf("a removed member sending = %v, want ErrNotParticipant", err)
	}
	if repo.departed[group][cy] {
		t.Fatal("a removed member was recorded as having left, so could never be added back")
	}

	// The creator leaves. Ownership passes to bob, the longest-standing member
	// left, and ada can neither read the group nor act in it.
	if err := svc.RemoveMember(ctx, ada, group, ada); err != nil {
		t.Fatalf("leaving: %v", err)
	}
	if !repo.departed[group][ada] {
		t.Fatal("leaving was not recorded, so the others could add her straight back")
	}
	if _, err := svc.GetConversation(ctx, ada, group); !errors.Is(err, ErrNotParticipant) {
		t.Fatalf("reading a group after leaving it = %v, want ErrNotParticipant", err)
	}
	if owner() != bob {
		t.Fatalf("owner after the creator left = %s, want bob", owner())
	}
	if err := svc.RemoveMember(ctx, bob, group, dee); err != nil {
		t.Fatalf("the new owner removing a member: %v", err)
	}

	// A pair is not something you leave.
	pair, err := svc.StartConversation(ctx, bob, dee)
	if err != nil {
		t.Fatalf("StartConversation: %v", err)
	}
	if err := svc.RemoveMember(ctx, bob, pair.ID, bob); !errors.Is(err, ErrNotGroup) {
		t.Fatalf("leaving a pair = %v, want ErrNotGroup", err)
	}
}
