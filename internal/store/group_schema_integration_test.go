//go:build integration

package store

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/vidra/vidra-core/internal/store/sqlcgen"
)

// The inbox projection joins "the other participant", so a conversation with
// three members came back once per other member, with a total to match. No
// route can create a group yet; this pins what the one-to-one reads do with
// one before any route can. Against real PostgreSQL: a group is absent from
// the one-to-one list, count and single read, a direct conversation beside it
// is still there once, and the schema refuses a group that is encrypted or
// that carries a pair key.
func TestGroupsStayOutOfTheOneToOneInbox(t *testing.T) {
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
	join := func(conv uuid.UUID, users ...uuid.UUID) {
		t.Helper()
		for _, u := range users {
			if err := q.AddConversationParticipant(ctx, sqlcgen.AddConversationParticipantParams{ConversationID: conv, UserID: u}); err != nil {
				t.Fatalf("AddConversationParticipant: %v", err)
			}
		}
	}
	written := func(conv uuid.UUID, from uuid.UUID) {
		t.Helper()
		if _, err := q.CreateMessage(ctx, sqlcgen.CreateMessageParams{ConversationID: conv, SenderID: from, Body: "hello"}); err != nil {
			t.Fatalf("CreateMessage: %v", err)
		}
	}

	key := "group-schema:" + ada.String() + ":" + bob.String()
	direct, err := q.CreateConversation(ctx, &key)
	if err != nil {
		t.Fatalf("CreateConversation: %v", err)
	}
	var group uuid.UUID
	if err := st.Pool.QueryRow(ctx,
		`INSERT INTO conversations (kind, title, created_by) VALUES ('group', 'Launch', $1) RETURNING id`, ada,
	).Scan(&group); err != nil {
		t.Fatalf("insert group: %v", err)
	}
	defer func() {
		_, _ = st.Pool.Exec(context.Background(), `DELETE FROM conversations WHERE id = ANY($1)`, []uuid.UUID{direct.ID, group})
	}()
	join(direct.ID, ada, bob)
	join(group, ada, bob, cy)
	written(direct.ID, bob)
	written(group, cy)

	rows, err := q.ListConversations(ctx, sqlcgen.ListConversationsParams{UserID: ada, ResultLimit: 50})
	if err != nil {
		t.Fatalf("ListConversations: %v", err)
	}
	if len(rows) != 1 || rows[0].ID != direct.ID || rows[0].OtherUserID != bob {
		t.Fatalf("one-to-one list = %d rows %+v, want only the direct conversation with bob", len(rows), rows)
	}
	if n, err := q.CountConversations(ctx, ada); err != nil || n != 1 {
		t.Fatalf("CountConversations = %d, %v; want 1", n, err)
	}
	if _, err := q.GetConversationSummary(ctx, sqlcgen.GetConversationSummaryParams{ConversationID: group, UserID: ada}); err == nil {
		t.Fatal("the one-to-one read returned a group, naming one arbitrary member as its other participant")
	}
	if _, err := q.GetConversationSummary(ctx, sqlcgen.GetConversationSummaryParams{ConversationID: direct.ID, UserID: ada}); err != nil {
		t.Fatalf("direct summary: %v", err)
	}

	// A send asks who else is in the conversation, and what kind it is.
	others, err := q.ListOtherParticipants(ctx, sqlcgen.ListOtherParticipantsParams{ConversationID: group, UserID: ada})
	if err != nil || len(others) != 2 || others[0].Kind != "group" || others[1].Kind != "group" {
		t.Fatalf("ListOtherParticipants(group) = %+v, %v; want bob and cy, kind group", others, err)
	}
	if got := map[uuid.UUID]bool{others[0].UserID: true, others[1].UserID: true}; !got[bob] || !got[cy] {
		t.Fatalf("ListOtherParticipants(group) = %+v, want bob and cy", others)
	}
	pair, err := q.ListOtherParticipants(ctx, sqlcgen.ListOtherParticipantsParams{ConversationID: direct.ID, UserID: ada})
	if err != nil || len(pair) != 1 || pair[0].UserID != bob || pair[0].Kind != "direct" {
		t.Fatalf("ListOtherParticipants(pair) = %+v, %v; want bob, kind direct", pair, err)
	}

	// Membership order is what removal rights fall back on when the creator leaves.
	var joined time.Time
	if err := st.Pool.QueryRow(ctx,
		`SELECT joined_at FROM conversation_participants WHERE conversation_id = $1 AND user_id = $2`, group, cy,
	).Scan(&joined); err != nil || time.Since(joined) > time.Minute {
		t.Fatalf("joined_at = %v, %v; want the time the member was added", joined, err)
	}

	for name, stmt := range map[string]string{
		"encrypted group":     `INSERT INTO conversations (kind, encrypted) VALUES ('group', TRUE)`,
		"group with pair key": `INSERT INTO conversations (kind, dm_key) VALUES ('group', 'group-schema:refused')`,
		"unknown kind":        `INSERT INTO conversations (kind) VALUES ('channel')`,
		"empty title":         `INSERT INTO conversations (kind, title) VALUES ('group', '')`,
	} {
		if _, err := st.Pool.Exec(ctx, stmt); err == nil {
			_, _ = st.Pool.Exec(context.Background(), `DELETE FROM conversations WHERE dm_key = 'group-schema:refused' OR (kind <> 'direct' AND created_by IS NULL)`)
			t.Errorf("%s: the schema accepted it", name)
		}
	}
}
