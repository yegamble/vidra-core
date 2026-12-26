package messaging

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/google/uuid"
)

// Three or more people make a group. The same people can have several, each
// its own conversation; it starts in the creator's inbox alone and reaches the
// others when someone writes in it.
func TestCreatingAGroup(t *testing.T) {
	ctx := context.Background()
	ada, bob, cy := uuid.New(), uuid.New(), uuid.New()
	repo := newFakeRepo(ada, bob, cy)
	blocks := &pairBlocker{}
	svc := NewService(repo, WithBlocker(blocks))

	// The creator named twice, and a member named twice, are each one member.
	first, err := svc.CreateGroup(ctx, ada, []uuid.UUID{bob, cy, bob, ada}, "  Launch  ")
	if err != nil {
		t.Fatalf("CreateGroup: %v", err)
	}
	second, err := svc.CreateGroup(ctx, ada, []uuid.UUID{bob, cy}, "")
	if err != nil {
		t.Fatalf("CreateGroup again: %v", err)
	}
	if first.ID == second.ID {
		t.Fatal("the same people got the same group twice; groups are never matched to an existing one")
	}
	got, err := svc.GetConversation(ctx, ada, first.ID)
	if err != nil {
		t.Fatalf("GetConversation: %v", err)
	}
	if got.Kind != KindGroup || got.Title != "Launch" || len(got.Members) != 3 || got.OwnerID != ada {
		t.Fatalf("group = kind %q title %q members %d owner %s; want group, Launch, 3, the creator", got.Kind, got.Title, len(got.Members), got.OwnerID)
	}
	for who, want := range map[uuid.UUID]int{ada: 2, bob: 0} {
		if page, total, err := svc.ListConversations(ctx, who, true, 20, 0); err != nil || len(page) != want || total != int64(want) {
			t.Fatalf("inbox before anyone wrote = %d rows, total %d, %v; want %d", len(page), total, err, want)
		}
	}
	if _, err := svc.SendMessage(ctx, cy, first.ID, "hello all", nil); err != nil {
		t.Fatalf("a member sending: %v", err)
	}
	if page, total, err := svc.ListConversations(ctx, bob, true, 20, 0); err != nil || len(page) != 1 || total != 1 {
		t.Fatalf("inbox after a message = %d rows, total %d, %v; want one row", len(page), total, err)
	}

	for name, tc := range map[string]struct {
		members []uuid.UUID
		title   string
		want    error
	}{
		"one other person is a pair, not a group": {[]uuid.UUID{bob}, "", ErrGroupTooSmall},
		"only yourself":              {[]uuid.UUID{ada, ada}, "", ErrGroupTooSmall},
		"someone who does not exist": {[]uuid.UUID{bob, uuid.New()}, "", ErrRecipientNotFound},
		"a title over 80 characters": {[]uuid.UUID{bob, cy}, strings.Repeat("é", 81), ErrTitleTooLong},
		"more than twenty people":    {manyUsers(repo, MaxGroupMembers), "", ErrGroupFull},
	} {
		if _, err := svc.CreateGroup(ctx, ada, tc.members, tc.title); !errors.Is(err, tc.want) {
			t.Errorf("%s = %v, want %v", name, err, tc.want)
		}
	}
	if _, err := svc.CreateGroup(ctx, ada, manyUsers(repo, MaxGroupMembers-1), strings.Repeat("é", 80)); err != nil {
		t.Errorf("twenty people with an 80-character title: %v", err)
	}

	// A block between the creator and anyone named refuses the group, and so
	// does a block that cannot be checked.
	blocks.pairs = append(blocks.pairs, [2]uuid.UUID{cy, ada})
	if _, err := svc.CreateGroup(ctx, ada, []uuid.UUID{bob, cy}, ""); !errors.Is(err, ErrBlocked) {
		t.Fatalf("a group with someone who blocked the creator = %v, want ErrBlocked", err)
	}
	blocks.pairs, blocks.err = nil, errors.New("block lookup down")
	if _, err := svc.CreateGroup(ctx, ada, []uuid.UUID{bob, cy}, ""); err == nil {
		t.Fatal("a group was made while the blocks could not be checked")
	}
}

// manyUsers registers n new accounts in the fake.
func manyUsers(f *fakeRepo, n int) []uuid.UUID {
	ids := make([]uuid.UUID, n)
	for i := range ids {
		ids[i] = uuid.New()
		f.users[ids[i]] = true
	}
	return ids
}
