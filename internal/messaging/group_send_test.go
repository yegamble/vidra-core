package messaging

import (
	"context"
	"errors"
	"slices"
	"testing"

	"github.com/google/uuid"
)

// pairBlocker blocks the listed pairs, in either direction, or fails outright.
type pairBlocker struct {
	pairs [][2]uuid.UUID
	err   error
}

func (b pairBlocker) IsBlockedBetween(_ context.Context, x, y uuid.UUID) (bool, error) {
	if b.err != nil {
		return false, b.err
	}
	return slices.Contains(b.pairs, [2]uuid.UUID{x, y}) || slices.Contains(b.pairs, [2]uuid.UUID{y, x}), nil
}

// fakeGroup puts a group into the fake: the first member made it, and the
// rest joined in the order given.
func fakeGroup(f *fakeRepo, members ...uuid.UUID) uuid.UUID {
	id := uuid.New()
	f.convs[id] = &fakeConv{id: id, group: true, createdBy: members[0]}
	f.participants[id] = map[uuid.UUID]bool{}
	for _, m := range members {
		f.participants[id][m] = true
		f.joined[id] = append(f.joined[id], m)
	}
	return id
}

// A send addressed its notification to "the other participant", one arbitrary
// member, and refused the whole send over a block with that one member. In a
// group every other member is a recipient, and a block between two members
// keeps them from notifying each other without stopping either from writing.
func TestGroupSendReachesEveryOtherMemberExceptAcrossABlock(t *testing.T) {
	ctx := context.Background()
	ada, bob, cy, dee := uuid.New(), uuid.New(), uuid.New(), uuid.New()
	repo := newFakeRepo(ada, bob, cy, dee)
	group := fakeGroup(repo, ada, bob, cy, dee)
	svc := NewService(repo, WithBlocker(pairBlocker{pairs: [][2]uuid.UUID{{cy, ada}}}))

	if _, err := svc.SendMessage(ctx, ada, group, "hello all", nil); err != nil {
		t.Fatalf("SendMessage in a group with one blocked member = %v, want it sent", err)
	}
	got, err := svc.Recipients(ctx, group, ada)
	if err != nil {
		t.Fatalf("Recipients: %v", err)
	}
	slices.SortFunc(got, func(a, b uuid.UUID) int { return slices.Compare(a[:], b[:]) })
	want := []uuid.UUID{bob, dee}
	slices.SortFunc(want, func(a, b uuid.UUID) int { return slices.Compare(a[:], b[:]) })
	if !slices.Equal(got, want) {
		t.Fatalf("Recipients = %v, want bob and dee (cy and ada have a block between them)", got)
	}

	// A block lookup that fails leaves that member out: no notification is
	// better than one sent across a block nobody could check.
	unsure := NewService(repo, WithBlocker(pairBlocker{err: errors.New("blocks unavailable")}))
	if got, err := unsure.Recipients(ctx, group, ada); err != nil || len(got) != 0 {
		t.Fatalf("Recipients with the block lookup down = %v, %v; want nobody", got, err)
	}
}

// A pair keeps its rule: a block refuses the send, and so does being unable to
// find out. Before, a failed participant lookup skipped the block check.
func TestPairSendIsRefusedWhenTheBlockCannotBeChecked(t *testing.T) {
	ctx := context.Background()
	ada, bob := uuid.New(), uuid.New()
	repo := newFakeRepo(ada, bob)
	open := NewService(repo)
	conv, err := open.StartConversation(ctx, ada, bob)
	if err != nil {
		t.Fatalf("StartConversation: %v", err)
	}
	if got, err := open.Recipients(ctx, conv.ID, ada); err != nil || !slices.Equal(got, []uuid.UUID{bob}) {
		t.Fatalf("Recipients of a pair = %v, %v; want bob", got, err)
	}

	blocked := NewService(repo, WithBlocker(pairBlocker{pairs: [][2]uuid.UUID{{ada, bob}}}))
	if _, err := blocked.SendMessage(ctx, ada, conv.ID, "hi", nil); !errors.Is(err, ErrBlocked) {
		t.Fatalf("SendMessage across a block = %v, want ErrBlocked", err)
	}

	repo.othersErr = errors.New("participants unavailable")
	guarded := NewService(repo, WithBlocker(pairBlocker{}))
	if _, err := guarded.SendMessage(ctx, ada, conv.ID, "hi", nil); err == nil {
		t.Fatal("SendMessage went through although the other participant could not be looked up")
	}
	if len(repo.messages) != 0 {
		t.Fatalf("%d messages stored by refused sends, want 0", len(repo.messages))
	}
}

// A read receipt names one reader. A group has several, and showing an
// arbitrary one of them as "seen" would be wrong for all the others.
func TestGroupHasNoReadReceipt(t *testing.T) {
	ctx := context.Background()
	ada, bob, cy := uuid.New(), uuid.New(), uuid.New()
	repo := newFakeRepo(ada, bob, cy)
	group := fakeGroup(repo, ada, bob, cy)
	svc := NewService(repo)
	msg, err := svc.SendMessage(ctx, ada, group, "hello", nil)
	if err != nil {
		t.Fatalf("SendMessage: %v", err)
	}
	if err := svc.MarkRead(ctx, bob, group, &msg.ID); err != nil {
		t.Fatalf("MarkRead: %v", err)
	}
	if id, ok, err := svc.PeerReadWatermark(ctx, ada, group); err != nil || ok {
		t.Fatalf("PeerReadWatermark in a group = (%s, %v, %v), want none", id, ok, err)
	}
}
