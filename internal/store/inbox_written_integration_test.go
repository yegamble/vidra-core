//go:build integration

package store

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/vidra/vidra-core/internal/store/sqlcgen"
)

// The inbox rule against real PostgreSQL: ListConversations and
// CountConversations show a conversation only once somebody has written in it,
// and agree with each other in every state.
func TestInboxListsOnlyConversationsWrittenIn(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	st, err := New(ctx, dsn(t))
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	t.Cleanup(st.Close)
	q := st.Queries()

	ada, bob := seedDMUser(t, st, "ada"), seedDMUser(t, st, "bob")
	defer func() {
		_, _ = st.Pool.Exec(context.Background(), `DELETE FROM users WHERE id = ANY($1)`, []uuid.UUID{ada, bob})
	}()
	// One conversation per state, so each arm of the rule is proven alone.
	open := func(name string) uuid.UUID {
		t.Helper()
		key := name + ":" + ada.String() + ":" + bob.String()
		conv, err := q.CreateConversation(ctx, &key)
		if err != nil {
			t.Fatalf("CreateConversation %s: %v", name, err)
		}
		t.Cleanup(func() { _, _ = st.Pool.Exec(context.Background(), `DELETE FROM conversations WHERE id = $1`, conv.ID) })
		for _, u := range []uuid.UUID{ada, bob} {
			if err := q.AddConversationParticipant(ctx, sqlcgen.AddConversationParticipantParams{ConversationID: conv.ID, UserID: u}); err != nil {
				t.Fatalf("AddConversationParticipant %s: %v", name, err)
			}
		}
		return conv.ID
	}
	listed := func(when string, want ...uuid.UUID) {
		t.Helper()
		for name, u := range map[string]uuid.UUID{"ada": ada, "bob": bob} {
			rows, err := q.ListConversations(ctx, sqlcgen.ListConversationsParams{UserID: u, ResultLimit: 50})
			if err != nil {
				t.Fatalf("%s: ListConversations(%s): %v", when, name, err)
			}
			total, err := q.CountConversations(ctx, sqlcgen.CountConversationsParams{UserID: u})
			if err != nil {
				t.Fatalf("%s: CountConversations(%s): %v", when, name, err)
			}
			got := map[uuid.UUID]bool{}
			for _, r := range rows {
				got[r.ID] = true
			}
			if len(rows) != len(want) || int(total) != len(want) {
				t.Fatalf("%s: %s sees %d rows, total %d; want %d", when, name, len(rows), total, len(want))
			}
			for _, id := range want {
				if !got[id] {
					t.Fatalf("%s: %s's inbox is missing conversation %s", when, name, id)
				}
			}
		}
	}

	unwritten := open("unwritten")
	listed("opened, nothing sent")

	// A message row alone lists it: the send's touch is best-effort and may have failed.
	untouched := open("untouched")
	if _, err := q.CreateMessage(ctx, sqlcgen.CreateMessageParams{ConversationID: untouched, SenderID: ada, Body: "hi"}); err != nil {
		t.Fatalf("CreateMessage: %v", err)
	}
	listed("a message whose touch never ran", untouched)

	// A touch alone lists it: every message can later expire and be swept, and
	// the conversation must not vanish from both inboxes when that happens.
	swept := open("swept")
	time.Sleep(5 * time.Millisecond) // updated_at must move off created_at
	if err := q.TouchConversation(ctx, swept); err != nil {
		t.Fatalf("TouchConversation: %v", err)
	}
	listed("written in, then every message gone", untouched, swept)

	// An encrypted envelope alone lists it.
	enc := open("encrypted")
	if _, err := st.Pool.Exec(ctx, `UPDATE conversations SET encrypted = true WHERE id = $1`, enc); err != nil {
		t.Fatalf("mark encrypted: %v", err)
	}
	dev := uuid.New()
	if _, err := st.Pool.Exec(ctx, `INSERT INTO e2ee_devices (id,user_id,device_name,identity_key,signing_key) VALUES ($1,$2,'test',$3,$4)`,
		dev, ada, "ik-"+dev.String(), "sk-"+dev.String()); err != nil {
		t.Fatalf("seed device: %v", err)
	}
	if _, err := st.Pool.Exec(ctx, `INSERT INTO e2ee_messages (conversation_id,sender_device_id,recipient_device_id,message_type,ciphertext) VALUES ($1,$2,$2,0,'x')`, enc, dev); err != nil {
		t.Fatalf("seed envelope: %v", err)
	}
	listed("an encrypted envelope whose touch never ran", untouched, swept, enc)

	// The unwritten one stays reachable by id for both participants throughout,
	// but its times read as now: the real ones say when it was opened and left.
	var opened time.Time
	if err := st.Pool.QueryRow(ctx, `SELECT created_at FROM conversations WHERE id = $1`, unwritten).Scan(&opened); err != nil {
		t.Fatalf("read created_at: %v", err)
	}
	for name, u := range map[string]uuid.UUID{"ada": ada, "bob": bob} {
		row, err := q.GetConversationSummary(ctx, sqlcgen.GetConversationSummaryParams{UserID: u, ConversationID: unwritten})
		if err != nil {
			t.Fatalf("%s GetConversationSummary(unwritten): %v", name, err)
		}
		if !row.UpdatedAt.After(opened) || !row.LastMessageAt.After(opened) {
			t.Fatalf("%s sees updated_at=%s last_message_at=%s for a conversation opened at %s; want later than that", name, row.UpdatedAt, row.LastMessageAt, opened)
		}
	}
	// A written one keeps its real time, which is what orders the inbox.
	var touched time.Time
	if err := st.Pool.QueryRow(ctx, `SELECT updated_at FROM conversations WHERE id = $1`, swept).Scan(&touched); err != nil {
		t.Fatalf("read updated_at: %v", err)
	}
	row, err := q.GetConversationSummary(ctx, sqlcgen.GetConversationSummaryParams{UserID: bob, ConversationID: swept})
	if err != nil || !row.UpdatedAt.Equal(touched) {
		t.Fatalf("written conversation updated_at = %s (err %v), want its real %s", row.UpdatedAt, err, touched)
	}
}
