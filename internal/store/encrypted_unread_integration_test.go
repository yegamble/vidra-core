//go:build integration

package store

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/vidra/vidra-core/internal/store/sqlcgen"
)

// An encrypted thread never showed an unread badge: unread was counted from the
// plaintext messages table only. Against real PostgreSQL: it counts MESSAGES,
// not per-device envelopes; the caller's own sends and expired messages never
// count; reading clears it; and the migration leaves existing threads at zero.
func TestEncryptedConversationsCountUnreadMessages(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	st, err := New(ctx, dsn(t))
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	defer st.Close()
	q, repo := st.Queries(), st.E2EERepository()

	ada, bob := seedDMUser(t, st, "ada"), seedDMUser(t, st, "bob")
	defer func() {
		_, _ = st.Pool.Exec(context.Background(), `DELETE FROM users WHERE id = ANY($1)`, []uuid.UUID{ada, bob})
	}()
	device := func(owner uuid.UUID, name string) uuid.UUID {
		t.Helper()
		d, err := q.CreateE2EEDevice(ctx, sqlcgen.CreateE2EEDeviceParams{
			UserID: owner, DeviceName: name, IdentityKey: "idk-" + name, SigningKey: "sgk-" + name,
		})
		if err != nil {
			t.Fatalf("CreateE2EEDevice %s: %v", name, err)
		}
		return d.ID
	}
	adaLaptop := device(ada, "ada-laptop")
	bobLaptop, bobPhone := device(bob, "bob-laptop"), device(bob, "bob-phone")

	key := "unread:" + ada.String() + ":" + bob.String()
	conv, err := q.CreateE2EEConversation(ctx, &key)
	if err != nil {
		t.Fatalf("CreateE2EEConversation: %v", err)
	}
	defer func() {
		_, _ = st.Pool.Exec(context.Background(), `DELETE FROM conversations WHERE id = $1`, conv.ID)
	}()
	for _, u := range []uuid.UUID{ada, bob} {
		if err := q.AddConversationParticipant(ctx, sqlcgen.AddConversationParticipantParams{ConversationID: conv.ID, UserID: u}); err != nil {
			t.Fatalf("AddConversationParticipant: %v", err)
		}
	}

	// One message = one transaction holding an envelope per recipient device,
	// exactly as the service sends it.
	send := func(from uuid.UUID, expires pgtype.Timestamptz, to ...uuid.UUID) {
		t.Helper()
		err := repo.InTx(ctx, func(tx *sqlcgen.Queries) error {
			for _, d := range to {
				if _, err := tx.CreateE2EEMessage(ctx, sqlcgen.CreateE2EEMessageParams{
					ConversationID: conv.ID, SenderDeviceID: from, RecipientDeviceID: d,
					MessageType: 1, Ciphertext: "opaque", ExpiresAt: expires,
				}); err != nil {
					return err
				}
			}
			return tx.TouchConversation(ctx, conv.ID)
		})
		if err != nil {
			t.Fatalf("send: %v", err)
		}
	}
	unread := func(when string, user uuid.UUID, want int64) {
		t.Helper()
		rows, err := q.ListConversations(ctx, sqlcgen.ListConversationsParams{UserID: user, ResultLimit: 50})
		if err != nil {
			t.Fatalf("%s: ListConversations: %v", when, err)
		}
		listed := int64(-1)
		for _, r := range rows {
			if r.ID == conv.ID {
				listed = r.UnreadCount
			}
		}
		one, err := q.GetConversationSummary(ctx, sqlcgen.GetConversationSummaryParams{UserID: user, ConversationID: conv.ID})
		if err != nil {
			t.Fatalf("%s: GetConversationSummary: %v", when, err)
		}
		if listed != want || one.UnreadCount != want {
			t.Fatalf("%s: unread = %d in the inbox, %d on the conversation; want %d", when, listed, one.UnreadCount, want)
		}
	}
	never := pgtype.Timestamptz{}

	// Three messages to a person with two devices are three unread, not six.
	for range 3 {
		send(adaLaptop, never, bobLaptop, bobPhone)
	}
	unread("three messages to two devices", bob, 3)
	unread("the sender's own messages", ada, 0)

	// Bob replies: the copy fanned out to his own phone is not unread for him.
	send(bobLaptop, never, adaLaptop, bobPhone)
	unread("after his own reply", bob, 3)
	unread("the reply", ada, 1)

	// A disappearing message that has expired is not unread.
	send(adaLaptop, pgtype.Timestamptz{Time: time.Now().Add(-time.Minute), Valid: true}, bobLaptop, bobPhone)
	unread("an expired message", bob, 3)

	// Reading clears it; a later message counts again.
	if err := q.SetLastReadAt(ctx, sqlcgen.SetLastReadAtParams{ConversationID: conv.ID, UserID: bob}); err != nil {
		t.Fatalf("SetLastReadAt: %v", err)
	}
	unread("after reading", bob, 0)
	unread("ada is unaffected by bob reading", ada, 1)
	send(adaLaptop, never, bobLaptop, bobPhone)
	unread("a message after reading", bob, 1)

	// Upgrade: a thread that predates the column must not light up with every
	// message it ever held. Re-run the migration's backfill on such a row.
	if _, err := st.Pool.Exec(ctx, `UPDATE conversation_participants SET last_read_at = NULL WHERE conversation_id = $1`, conv.ID); err != nil {
		t.Fatalf("reset: %v", err)
	}
	unread("before the backfill", bob, 4)
	up, err := os.ReadFile(filepath.Join("..", "..", "migrations", "0214_participant_last_read_at.up.sql"))
	if err != nil {
		t.Fatalf("read migration: %v", err)
	}
	at := strings.Index(string(up), "UPDATE conversation_participants")
	if at < 0 {
		t.Fatal("migration 0214 has no backfill")
	}
	if _, err := st.Pool.Exec(ctx, string(up)[at:]); err != nil {
		t.Fatalf("backfill: %v", err)
	}
	unread("after the backfill", bob, 0)
	unread("after the backfill", ada, 0)
}
