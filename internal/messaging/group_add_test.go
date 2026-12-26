package messaging

import (
	"context"
	"errors"
	"testing"

	"github.com/google/uuid"
)

// Any member can add someone to a group, and the newcomer reads it from the
// start. An add is refused across a block between the two of them, for someone
// who left the group, and once the group is full.
func TestAddingSomeoneToAGroup(t *testing.T) {
	ctx := context.Background()
	ada, bob, cy, dee, eve := uuid.New(), uuid.New(), uuid.New(), uuid.New(), uuid.New()
	repo := newFakeRepo(ada, bob, cy, dee, eve)
	blocks := &pairBlocker{}
	svc := NewService(repo, WithBlocker(blocks))
	group := fakeGroup(repo, ada, bob, cy)
	if _, err := svc.SendMessage(ctx, ada, group, "before dee joined", nil); err != nil {
		t.Fatalf("SendMessage: %v", err)
	}

	// A stranger cannot add anyone, and learns nothing; nobody is added to a pair.
	if err := svc.AddMember(ctx, dee, group, eve); !errors.Is(err, ErrNotParticipant) {
		t.Fatalf("a stranger adding someone = %v, want ErrNotParticipant", err)
	}
	pair, err := svc.StartConversation(ctx, ada, bob)
	if err != nil {
		t.Fatalf("StartConversation: %v", err)
	}
	if err := svc.AddMember(ctx, ada, pair.ID, cy); !errors.Is(err, ErrNotGroup) {
		t.Fatalf("adding someone to a pair = %v, want ErrNotGroup", err)
	}
	if err := svc.AddMember(ctx, ada, group, uuid.New()); !errors.Is(err, ErrRecipientNotFound) {
		t.Fatalf("adding an account that does not exist = %v, want ErrRecipientNotFound", err)
	}

	// bob, who did not make the group, adds dee. She can read what came before.
	if err := svc.AddMember(ctx, bob, group, dee); err != nil {
		t.Fatalf("a member adding someone: %v", err)
	}
	msgs, err := svc.ListMessages(ctx, dee, group, 50, 0)
	if err != nil || len(msgs) != 1 {
		t.Fatalf("the newcomer reads %d earlier messages, %v; want 1", len(msgs), err)
	}
	// Adding someone who is already in is not an error and changes nothing.
	if err := svc.AddMember(ctx, ada, group, dee); err != nil {
		t.Fatalf("adding a member again: %v", err)
	}
	if n := len(repo.joined[group]); n != 4 {
		t.Fatalf("members = %d, want 4", n)
	}

	// A block between the adder and the person added refuses the add, in
	// either direction; if the block cannot be checked the add is refused too.
	blocks.pairs = append(blocks.pairs, [2]uuid.UUID{eve, ada})
	if err := svc.AddMember(ctx, ada, group, eve); !errors.Is(err, ErrBlocked) {
		t.Fatalf("adding someone who blocked the adder = %v, want ErrBlocked", err)
	}
	blocks.err = errors.New("block lookup down")
	if err := svc.AddMember(ctx, bob, group, eve); err == nil {
		t.Fatal("an add went through while the block could not be checked")
	}
	blocks.err = nil

	// cy leaves. Nobody can put him back.
	if err := svc.RemoveMember(ctx, cy, group, cy); err != nil {
		t.Fatalf("leaving: %v", err)
	}
	if err := svc.AddMember(ctx, bob, group, cy); !errors.Is(err, ErrMemberLeft) {
		t.Fatalf("adding back someone who left = %v, want ErrMemberLeft", err)
	}
	// dee is removed by the owner. She can be added again.
	if err := svc.RemoveMember(ctx, ada, group, dee); err != nil {
		t.Fatalf("removing: %v", err)
	}
	if err := svc.AddMember(ctx, bob, group, dee); err != nil {
		t.Fatalf("adding back someone who was removed: %v", err)
	}
}

func TestAGroupHoldsAtMostTwentyMembers(t *testing.T) {
	ctx := context.Background()
	members := make([]uuid.UUID, MaxGroupMembers)
	for i := range members {
		members[i] = uuid.New()
	}
	extra := uuid.New()
	repo := newFakeRepo(append(members, extra)...)
	svc := NewService(repo)
	group := fakeGroup(repo, members[:MaxGroupMembers-1]...)

	if err := svc.AddMember(ctx, members[0], group, members[MaxGroupMembers-1]); err != nil {
		t.Fatalf("adding member number %d: %v", MaxGroupMembers, err)
	}
	if err := svc.AddMember(ctx, members[0], group, extra); !errors.Is(err, ErrGroupFull) {
		t.Fatalf("adding member number %d = %v, want ErrGroupFull", MaxGroupMembers+1, err)
	}
	if n := len(repo.joined[group]); n != MaxGroupMembers {
		t.Fatalf("members = %d, want %d", n, MaxGroupMembers)
	}
}
