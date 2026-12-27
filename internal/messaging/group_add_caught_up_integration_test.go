//go:build integration

package messaging_test

import (
	"context"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/vidra/vidra-core/internal/messaging"
	"github.com/vidra/vidra-core/internal/store"
	"github.com/vidra/vidra-core/internal/store/sqlcgen"
)

// Someone added to a group can read everything written before they came, but
// none of it was sent to them: it must not arrive as a badge of hundreds of
// unread messages. What is written after they join is unread as usual.
func TestAddedMemberStartsCaughtUp(t *testing.T) {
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
			Username: "cu_" + suf, Email: "cu_" + suf + "@example.test", PasswordHash: "x", Role: "user",
		})
		if err != nil {
			t.Fatalf("CreateUser: %v", err)
		}
		users[i] = u.ID
	}
	defer func() {
		_, _ = st.Pool.Exec(context.Background(), `DELETE FROM users WHERE id = ANY($1)`, users)
	}()
	ana, ben, cal, newcomer := users[0], users[1], users[2], users[3]

	group, err := svc.CreateGroup(ctx, ana, []uuid.UUID{ben, cal}, "Caught up")
	if err != nil {
		t.Fatalf("CreateGroup: %v", err)
	}
	defer func() {
		_, _ = st.Pool.Exec(context.Background(), `DELETE FROM conversations WHERE id = $1`, group.ID)
	}()
	for _, body := range []string{"one", "two", "three"} {
		if _, err := svc.SendMessage(ctx, ana, group.ID, body, nil); err != nil {
			t.Fatalf("SendMessage: %v", err)
		}
	}
	unread := func(who uuid.UUID) int64 {
		t.Helper()
		got, err := svc.GetConversation(ctx, who, group.ID)
		if err != nil {
			t.Fatalf("GetConversation: %v", err)
		}
		return got.UnreadCount
	}
	// The control: someone who was there for the three messages has three unread.
	if n := unread(ben); n != 3 {
		t.Fatalf("an existing member has %d unread, want 3", n)
	}

	if err := svc.AddMember(ctx, ben, group.ID, newcomer); err != nil {
		t.Fatalf("AddMember: %v", err)
	}
	if n := unread(newcomer); n != 0 {
		t.Fatalf("a newly added member has %d unread from before they joined, want 0", n)
	}
	// They can still read what came before.
	msgs, err := svc.ListMessages(ctx, newcomer, group.ID, 50, 0)
	if err != nil || len(msgs) != 3 {
		t.Fatalf("the newcomer reads %d earlier messages (err=%v), want 3", len(msgs), err)
	}

	if _, err := svc.SendMessage(ctx, ana, group.ID, "four", nil); err != nil {
		t.Fatalf("SendMessage: %v", err)
	}
	if n := unread(newcomer); n != 1 {
		t.Fatalf("after one new message the newcomer has %d unread, want 1", n)
	}
}
