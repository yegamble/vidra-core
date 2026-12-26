//go:build integration

package messaging_test

import (
	"context"
	"errors"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/vidra/vidra-core/internal/messaging"
	"github.com/vidra/vidra-core/internal/store"
	"github.com/vidra/vidra-core/internal/store/sqlcgen"
)

// Against real PostgreSQL: a group one short of full takes exactly one of
// several adds that arrive together, and the member count never passes the
// cap. Someone who left stays out; someone who was removed can come back.
func TestGroupCapHoldsUnderConcurrentAdds(t *testing.T) {
	dsn := os.Getenv("DATABASE_URL")
	if dsn == "" {
		t.Skip("DATABASE_URL not set; skipping integration test")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	st, err := store.New(ctx, dsn)
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	defer st.Close()
	q := st.Queries()
	svc := messaging.NewService(st.MessagingRepository())

	const racers = 4
	users := make([]uuid.UUID, messaging.MaxGroupMembers-1+racers)
	for i := range users {
		suf := strings.ReplaceAll(uuid.NewString(), "-", "")[:12]
		u, err := q.CreateUser(ctx, sqlcgen.CreateUserParams{
			Username: "grp_" + suf, Email: "grp_" + suf + "@example.test", PasswordHash: "x", Role: "user",
		})
		if err != nil {
			t.Fatalf("CreateUser: %v", err)
		}
		users[i] = u.ID
	}
	defer func() {
		_, _ = st.Pool.Exec(context.Background(), `DELETE FROM users WHERE id = ANY($1)`, users)
	}()
	members, waiting := users[:messaging.MaxGroupMembers-1], users[messaging.MaxGroupMembers-1:]

	var group uuid.UUID
	if err := st.Pool.QueryRow(ctx,
		`INSERT INTO conversations (kind, title, created_by) VALUES ('group', 'Cap', $1) RETURNING id`, members[0],
	).Scan(&group); err != nil {
		t.Fatalf("create group: %v", err)
	}
	defer func() {
		_, _ = st.Pool.Exec(context.Background(), `DELETE FROM conversations WHERE id = $1`, group)
	}()
	for _, m := range members {
		if err := q.AddConversationParticipant(ctx, sqlcgen.AddConversationParticipantParams{ConversationID: group, UserID: m}); err != nil {
			t.Fatalf("AddConversationParticipant: %v", err)
		}
	}
	count := func() int64 {
		t.Helper()
		n, err := q.CountConversationParticipants(ctx, group)
		if err != nil {
			t.Fatalf("CountConversationParticipants: %v", err)
		}
		return n
	}

	// One place left, four different members each adding a different person.
	errs := make([]error, racers)
	var wg sync.WaitGroup
	for i := range racers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			errs[i] = svc.AddMember(ctx, members[i], group, waiting[i])
		}()
	}
	wg.Wait()
	added, full := 0, 0
	for _, err := range errs {
		switch {
		case err == nil:
			added++
		case errors.Is(err, messaging.ErrGroupFull):
			full++
		default:
			t.Errorf("an add ended with %v, want success or ErrGroupFull", err)
		}
	}
	if added != 1 || full != racers-1 || count() != messaging.MaxGroupMembers {
		t.Fatalf("added=%d full=%d members=%d; want 1, %d and %d", added, full, count(), racers-1, messaging.MaxGroupMembers)
	}

	// members[1] leaves and cannot be put back; members[2] is removed and can be.
	if err := svc.RemoveMember(ctx, members[1], group, members[1]); err != nil {
		t.Fatalf("leaving: %v", err)
	}
	if err := svc.AddMember(ctx, members[0], group, members[1]); !errors.Is(err, messaging.ErrMemberLeft) {
		t.Fatalf("adding back someone who left = %v, want ErrMemberLeft", err)
	}
	if err := svc.RemoveMember(ctx, members[0], group, members[2]); err != nil {
		t.Fatalf("removing: %v", err)
	}
	if err := svc.AddMember(ctx, members[3], group, members[2]); err != nil {
		t.Fatalf("adding back someone who was removed: %v", err)
	}
	if n := count(); n != messaging.MaxGroupMembers-1 {
		t.Fatalf("members = %d, want %d", n, messaging.MaxGroupMembers-1)
	}
}
