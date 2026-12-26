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

// Against real PostgreSQL: a new group is one conversation with every member
// in it, listed for its maker at once and for the others once it is written in.
func TestCreateGroupAgainstPostgres(t *testing.T) {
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

	users := make([]uuid.UUID, 4)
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
	maker, others := users[0], users[1:]

	first, err := svc.CreateGroup(ctx, maker, others, "Launch")
	if err != nil {
		t.Fatalf("CreateGroup: %v", err)
	}
	second, err := svc.CreateGroup(ctx, maker, others, "")
	if err != nil {
		t.Fatalf("CreateGroup again: %v", err)
	}
	defer func() {
		_, _ = st.Pool.Exec(context.Background(), `DELETE FROM conversations WHERE id = ANY($1)`, []uuid.UUID{first.ID, second.ID})
	}()
	if first.ID == second.ID {
		t.Fatal("the same people got the same group twice")
	}
	got, err := svc.GetConversation(ctx, others[2], first.ID)
	if err != nil {
		t.Fatalf("GetConversation as a member: %v", err)
	}
	if got.Kind != messaging.KindGroup || got.Title != "Launch" || len(got.Members) != 4 || got.OwnerID != maker {
		t.Fatalf("group = kind %q title %q members %d owner %s; want group, Launch, 4, its maker", got.Kind, got.Title, len(got.Members), got.OwnerID)
	}
	inbox := func(who uuid.UUID) (int, int64) {
		t.Helper()
		page, total, err := svc.ListConversations(ctx, who, true, 20, 0)
		if err != nil {
			t.Fatalf("ListConversations: %v", err)
		}
		return len(page), total
	}
	if rows, total := inbox(maker); rows != 2 || total != 2 {
		t.Fatalf("maker's inbox = %d rows, total %d; want 2 and 2", rows, total)
	}
	if rows, total := inbox(others[0]); rows != 0 || total != 0 {
		t.Fatalf("a member's inbox before anyone wrote = %d rows, total %d; want none", rows, total)
	}
	if _, err := svc.SendMessage(ctx, others[1], first.ID, "hello all", nil); err != nil {
		t.Fatalf("SendMessage: %v", err)
	}
	if rows, total := inbox(others[0]); rows != 1 || total != 1 {
		t.Fatalf("a member's inbox after a message = %d rows, total %d; want one row", rows, total)
	}
	if recipients, err := svc.Recipients(ctx, first.ID, others[1]); err != nil || len(recipients) != 3 {
		t.Fatalf("recipients of a message = %d, %v; want the three other members", len(recipients), err)
	}
}
