//go:build integration

package account

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/vidra/vidra-core/internal/storage"
	"github.com/vidra/vidra-core/internal/store"
	"github.com/vidra/vidra-core/internal/store/sqlcgen"
	"github.com/vidra/vidra-core/internal/video"
)

// Deleting an account anonymises its users row instead of removing it, so no
// cascade takes it out of its group chats. Left in, the deleted account keeps a
// place in the group and, where it made the group, stays its owner: the only
// one allowed to remove people, and nobody can sign in as it. This goes through
// the real deletion path and reads the membership back.
func TestAccountDeleteLeavesGroupChats(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	st, err := store.New(ctx, dsn(t))
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	defer st.Close()
	q := st.Queries()
	blobs, err := storage.NewLocal(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}

	suffix := time.Now().UnixNano()
	mkUser := func(name string) sqlcgen.User {
		u, err := q.CreateUser(ctx, sqlcgen.CreateUserParams{
			Username:     fmt.Sprintf("%s-%d", name, suffix),
			Email:        fmt.Sprintf("%s-%d@example.test", name, suffix),
			PasswordHash: "$2a$12$fakefakefakefakefakefakefakefakefakefakefakefakefakefe",
			Role:         "user",
		})
		if err != nil {
			t.Fatalf("create user %s: %v", name, err)
		}
		t.Cleanup(func() {
			_, _ = st.Pool.Exec(context.Background(), `DELETE FROM users WHERE id = $1`, u.ID)
		})
		return u
	}
	creator, second, third := mkUser("grp-creator"), mkUser("grp-second"), mkUser("grp-third")

	group, err := q.CreateGroupConversation(ctx, sqlcgen.CreateGroupConversationParams{CreatedBy: creator.ID})
	if err != nil {
		t.Fatalf("create group: %v", err)
	}
	pairKey := fmt.Sprintf("it-pair-%d", suffix)
	pair, err := q.CreateConversation(ctx, &pairKey)
	if err != nil {
		t.Fatalf("create pair: %v", err)
	}
	t.Cleanup(func() {
		_, _ = st.Pool.Exec(context.Background(), `DELETE FROM conversations WHERE id = ANY($1)`, []uuid.UUID{group.ID, pair.ID})
	})
	join := func(conversation uuid.UUID, users ...sqlcgen.User) {
		for i, u := range users {
			// Spaced joins, so "longest-standing" is not decided by a tie.
			if _, err := st.Pool.Exec(ctx,
				`INSERT INTO conversation_participants (conversation_id, user_id, joined_at) VALUES ($1, $2, now() + make_interval(secs => $3))`,
				conversation, u.ID, i); err != nil {
				t.Fatalf("join: %v", err)
			}
		}
	}
	join(group.ID, creator, second, third)
	join(pair.ID, creator, second)
	message, err := q.CreateMessage(ctx, sqlcgen.CreateMessageParams{ConversationID: group.ID, SenderID: creator.ID, Body: "hello all"})
	if err != nil {
		t.Fatalf("create message: %v", err)
	}

	if err := NewService(q, blobs, video.NewService(q, blobs)).Delete(ctx, creator.ID); err != nil {
		t.Fatalf("Delete: %v", err)
	}

	members, err := q.ListConversationMembers(ctx, []uuid.UUID{group.ID})
	if err != nil {
		t.Fatalf("list members: %v", err)
	}
	if len(members) != 2 {
		t.Fatalf("group has %d members after its creator's account was deleted, want the 2 who remain", len(members))
	}
	for _, m := range members {
		if m.UserID == creator.ID {
			t.Fatal("the deleted account is still a member of the group")
		}
	}
	// With the creator gone from the list, the owner is its first row.
	if members[0].UserID != second.ID {
		t.Fatalf("longest-standing remaining member is %s, want %s", members[0].UserID, second.ID)
	}

	// What the others can still read is untouched: the message stays, and so
	// does the one-to-one conversation, which is the other person's too.
	var kept int
	if err := st.Pool.QueryRow(ctx, `SELECT count(*) FROM messages WHERE id = $1`, message.ID).Scan(&kept); err != nil || kept != 1 {
		t.Fatalf("the deleted account's group message: count=%d err=%v, want it kept", kept, err)
	}
	if err := st.Pool.QueryRow(ctx, `SELECT count(*) FROM conversation_participants WHERE conversation_id = $1`, pair.ID).Scan(&kept); err != nil || kept != 2 {
		t.Fatalf("one-to-one conversation has %d participant rows (err=%v), want both kept", kept, err)
	}
}
