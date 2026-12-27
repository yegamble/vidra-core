package messaging

import (
	"context"
	"errors"
	"slices"
	"testing"

	"github.com/google/uuid"
)

// A member can mute a group for themselves: they stop being a recipient of
// its notifications, nobody else is affected, and the group says it is muted.
func TestMutingAGroup(t *testing.T) {
	ctx := context.Background()
	ada, bob, cy := uuid.New(), uuid.New(), uuid.New()
	repo := newFakeRepo(ada, bob, cy)
	svc := NewService(repo)
	group := fakeGroup(repo, ada, bob, cy)
	recipients := func() []uuid.UUID {
		t.Helper()
		got, err := svc.Recipients(ctx, group, ada)
		if err != nil {
			t.Fatalf("Recipients: %v", err)
		}
		return got
	}

	if err := svc.SetMuted(ctx, bob, group, true); err != nil {
		t.Fatalf("SetMuted: %v", err)
	}
	if got := recipients(); !slices.Equal(got, []uuid.UUID{cy}) {
		t.Fatalf("recipients after bob muted = %v, want cy alone", got)
	}
	for who, want := range map[uuid.UUID]bool{bob: true, cy: false} {
		got, err := svc.GetConversation(ctx, who, group)
		if err != nil || got.Muted != want {
			t.Fatalf("muted = %v, %v; want %v", got.Muted, err, want)
		}
	}
	if err := svc.SetMuted(ctx, bob, group, false); err != nil {
		t.Fatalf("unmuting: %v", err)
	}
	if got := recipients(); len(got) != 2 {
		t.Fatalf("recipients after bob unmuted = %v, want both", got)
	}

	if err := svc.SetMuted(ctx, uuid.New(), group, true); !errors.Is(err, ErrNotParticipant) {
		t.Fatalf("a stranger muting = %v, want ErrNotParticipant", err)
	}
	pair, err := svc.StartConversation(ctx, ada, bob)
	if err != nil {
		t.Fatalf("StartConversation: %v", err)
	}
	if err := svc.SetMuted(ctx, ada, pair.ID, true); !errors.Is(err, ErrNotGroup) {
		t.Fatalf("muting a pair = %v, want ErrNotGroup", err)
	}
}
