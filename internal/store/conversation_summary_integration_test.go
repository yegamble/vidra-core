//go:build integration

package store

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/vidra/vidra-core/internal/store/sqlcgen"
)

// GetConversationSummary against real PostgreSQL: a participant gets the inbox
// projection even before any message exists, and everyone else gets no row.
func TestGetConversationSummary(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	st, err := New(ctx, dsn(t))
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	defer st.Close()
	q := st.Queries()

	ada, bob, carol := seedDMUser(t, st, "ada"), seedDMUser(t, st, "bob"), seedDMUser(t, st, "carol")
	defer func() {
		_, _ = st.Pool.Exec(context.Background(), `DELETE FROM users WHERE id = ANY($1)`, []uuid.UUID{ada, bob, carol})
	}()
	key := ada.String() + ":" + bob.String()
	conv, err := q.CreateConversation(ctx, &key)
	if err != nil {
		t.Fatalf("CreateConversation: %v", err)
	}
	defer func() { _, _ = st.Pool.Exec(context.Background(), `DELETE FROM conversations WHERE id = $1`, conv.ID) }()
	for _, u := range []uuid.UUID{ada, bob} {
		if err := q.AddConversationParticipant(ctx, sqlcgen.AddConversationParticipantParams{ConversationID: conv.ID, UserID: u}); err != nil {
			t.Fatalf("AddConversationParticipant: %v", err)
		}
	}
	get := func(u uuid.UUID) (sqlcgen.GetConversationSummaryRow, error) {
		return q.GetConversationSummary(ctx, sqlcgen.GetConversationSummaryParams{UserID: u, ConversationID: conv.ID})
	}

	// Never messaged: still resolvable, with the OTHER participant and no preview.
	row, err := get(bob)
	if err != nil {
		t.Fatalf("bob before any message: %v", err)
	}
	if row.OtherUserID != ada || row.LastMessageBody != "" || row.UnreadCount != 0 {
		t.Fatalf("bob before any message = %+v, want ada, empty preview, 0 unread", row)
	}

	if _, err := q.CreateMessage(ctx, sqlcgen.CreateMessageParams{ConversationID: conv.ID, SenderID: ada, Body: "hi bob"}); err != nil {
		t.Fatalf("CreateMessage: %v", err)
	}
	if row, err = get(bob); err != nil || row.LastMessageBody != "hi bob" || row.UnreadCount != 1 {
		t.Fatalf("bob after a message = %+v (err %v), want preview 'hi bob' and 1 unread", row, err)
	}
	if row, err = get(ada); err != nil || row.OtherUserID != bob || row.UnreadCount != 0 {
		t.Fatalf("ada after her own message = %+v (err %v), want bob and 0 unread", row, err)
	}

	// A non-participant and an unknown id are the same answer: no row.
	if _, err := get(carol); !errors.Is(err, pgx.ErrNoRows) {
		t.Fatalf("carol = %v, want pgx.ErrNoRows", err)
	}
	if _, err := q.GetConversationSummary(ctx, sqlcgen.GetConversationSummaryParams{UserID: ada, ConversationID: uuid.New()}); !errors.Is(err, pgx.ErrNoRows) {
		t.Fatalf("unknown id = %v, want pgx.ErrNoRows", err)
	}
}
