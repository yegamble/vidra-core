//go:build integration

package store

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/vidra/vidra-core/internal/store/sqlcgen"
)

// Someone you blocked cannot reach you through a shared group: their messages
// are absent from the thread you read, from the group's preview and from its
// unread count. Everyone else still sees them, and a pair is left whole.
func TestBlockedSendersAreHiddenInGroups(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	st, err := New(ctx, dsn(t))
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	defer st.Close()
	q := st.Queries()

	ada, bob, cy := seedDMUser(t, st, "ada"), seedDMUser(t, st, "bob"), seedDMUser(t, st, "cy")
	defer func() {
		_, _ = st.Pool.Exec(context.Background(), `DELETE FROM users WHERE id = ANY($1)`, []uuid.UUID{ada, bob, cy})
	}()
	var group uuid.UUID
	if err := st.Pool.QueryRow(ctx,
		`INSERT INTO conversations (kind, created_by) VALUES ('group', $1) RETURNING id`, ada).Scan(&group); err != nil {
		t.Fatalf("create group: %v", err)
	}
	key := "blocked-reads:" + ada.String() + ":" + cy.String()
	pair, err := q.CreateConversation(ctx, &key)
	if err != nil {
		t.Fatalf("CreateConversation: %v", err)
	}
	defer func() {
		_, _ = st.Pool.Exec(context.Background(), `DELETE FROM conversations WHERE id = ANY($1)`, []uuid.UUID{group, pair.ID})
	}()
	for conv, members := range map[uuid.UUID][]uuid.UUID{group: {ada, bob, cy}, pair.ID: {ada, cy}} {
		for _, u := range members {
			if err := q.AddConversationParticipant(ctx, sqlcgen.AddConversationParticipantParams{ConversationID: conv, UserID: u}); err != nil {
				t.Fatalf("AddConversationParticipant: %v", err)
			}
		}
	}
	say := func(conv, from uuid.UUID, body string, at time.Time) uuid.UUID {
		t.Helper()
		var id uuid.UUID
		if err := st.Pool.QueryRow(ctx,
			`INSERT INTO messages (conversation_id, sender_id, body, created_at) VALUES ($1, $2, $3, $4) RETURNING id`,
			conv, from, body, at).Scan(&id); err != nil {
			t.Fatalf("insert message: %v", err)
		}
		return id
	}
	t0 := time.Now().Add(-time.Hour)
	say(group, bob, "from bob", t0)
	newest := say(group, cy, "from cy", t0.Add(time.Minute))
	say(pair.ID, cy, "cy, one to one", t0)
	if _, err := q.BlockUser(ctx, sqlcgen.BlockUserParams{BlockerID: ada, BlockedID: cy}); err != nil {
		t.Fatalf("BlockUser: %v", err)
	}

	thread := func(conv, viewer uuid.UUID) []string {
		t.Helper()
		rows, err := q.ListMessages(ctx, sqlcgen.ListMessagesParams{ConversationID: conv, ViewerID: viewer, ResultLimit: 50})
		if err != nil {
			t.Fatalf("ListMessages: %v", err)
		}
		var bodies []string
		for _, r := range rows {
			bodies = append(bodies, r.Body)
		}
		return bodies
	}
	summary := func(viewer uuid.UUID) sqlcgen.GetConversationSummaryRow {
		t.Helper()
		row, err := q.GetConversationSummary(ctx, sqlcgen.GetConversationSummaryParams{ConversationID: group, UserID: viewer})
		if err != nil {
			t.Fatalf("GetConversationSummary: %v", err)
		}
		return row
	}
	inboxRow := func(viewer uuid.UUID) sqlcgen.ListConversationsRow {
		t.Helper()
		rows, err := q.ListConversations(ctx, sqlcgen.ListConversationsParams{UserID: viewer, IncludeGroups: true, ResultLimit: 50})
		if err != nil {
			t.Fatalf("ListConversations: %v", err)
		}
		for _, r := range rows {
			if r.ID == group {
				return r
			}
		}
		t.Fatalf("the group is not in the inbox")
		return sqlcgen.ListConversationsRow{}
	}

	// ada blocked cy: the group reads as if cy had said nothing.
	if got := thread(group, ada); len(got) != 1 || got[0] != "from bob" {
		t.Fatalf("the blocker's thread = %v, want only bob's message", got)
	}
	older, err := q.ListMessagesBefore(ctx, sqlcgen.ListMessagesBeforeParams{
		ConversationID: group, ViewerID: ada, BeforeCreatedAt: t0.Add(time.Hour), BeforeID: newest, ResultLimit: 50,
	})
	if err != nil || len(older) != 1 || older[0].Body != "from bob" {
		t.Fatalf("the blocker's older page = %d rows, %v; want only bob's message", len(older), err)
	}
	if row := inboxRow(ada); row.LastMessageBody != "from bob" || row.UnreadCount != 1 {
		t.Fatalf("the blocker's inbox row = preview %q, unread %d; want bob's message and 1", row.LastMessageBody, row.UnreadCount)
	}
	if row := summary(ada); row.LastMessageBody != "from bob" || row.UnreadCount != 1 {
		t.Fatalf("the blocker's summary = preview %q, unread %d; want bob's message and 1", row.LastMessageBody, row.UnreadCount)
	}

	// bob blocked nobody and sees everything; cy, who was blocked, still reads the group.
	if got := thread(group, bob); len(got) != 2 || got[0] != "from cy" {
		t.Fatalf("another member's thread = %v, want both messages, newest first", got)
	}
	if row := inboxRow(bob); row.LastMessageBody != "from cy" || row.UnreadCount != 1 {
		t.Fatalf("another member's inbox row = preview %q, unread %d; want cy's message and 1", row.LastMessageBody, row.UnreadCount)
	}
	if got := thread(group, cy); len(got) != 2 {
		t.Fatalf("the blocked member's thread = %v, want both messages", got)
	}
	// The pair between them keeps its history.
	if got := thread(pair.ID, ada); len(got) != 1 {
		t.Fatalf("the pair's thread = %v, want its one message still there", got)
	}
}
