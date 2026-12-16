//go:build integration

package store

import (
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/vidra/vidra-core/internal/store/sqlcgen"
)

func TestEncryptedRecoveryStorage(t *testing.T) {
	ctx := t.Context()
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	st, err := New(ctx, dsn(t))
	check(err)
	defer st.Close()
	tx, err := st.Pool.Begin(ctx)
	check(err)
	defer tx.Rollback(ctx)
	q := sqlcgen.New(tx)
	a, b, c := uuid.New(), uuid.New(), uuid.New()
	key := a.String() + b.String()
	thread, err := q.CreateE2EEConversation(ctx, &key)
	check(err)
	for _, id := range []uuid.UUID{a, b, c} {
		_, err := tx.Exec(ctx, "INSERT INTO users (id, username, email, password_hash) VALUES ($1,$2,$3,'x')", id, id.String()[:12], id.String()+"@example.test")
		check(err)
		if id == c {
			continue
		}
		check(q.AddConversationParticipant(ctx, sqlcgen.AddConversationParticipantParams{ConversationID: thread.ID, UserID: id}))
		_, err = tx.Exec(ctx, "INSERT INTO e2ee_devices (id,user_id,device_name,identity_key,signing_key) VALUES ($1,$1,'test','key','sign')", id)
		check(err)
	}
	create := func(user uuid.UUID, k string, want int64) {
		n, err := q.CreateRecovery(ctx, sqlcgen.CreateRecoveryParams{UserID: user, PublicKey: k, WrappedKey: k, Archive: k})
		check(err)
		if n != want {
			t.Fatal("unexpected enrollment result", n)
		}
	}
	create(a, "original", 1)
	create(a, "overwrite", 0)
	row, err := q.GetRecovery(ctx, a)
	check(err)
	if row.Archive != "original" || row.WrappedKey != "original" {
		t.Fatal("replaced backup")
	}
	send := sqlcgen.CreateE2EEMessageParams{
		ConversationID: thread.ID, SenderDeviceID: a, RecipientDeviceID: b,
		Ciphertext: "olm", SenderRecovery: "own", RecipientRecovery: "peer",
	}
	_, err = q.CreateE2EEMessage(ctx, send)
	check(err)
	create(b, "new", 1)
	msg, err := q.CreateE2EEMessage(ctx, send)
	check(err)
	send.ExpiresAt = pgtype.Timestamptz{Time: time.Now().Add(time.Hour), Valid: true}
	_, err = q.CreateE2EEMessage(ctx, send)
	check(err)
	// Additional fan-out envelopes and old clients send no account copies.
	send.ExpiresAt = pgtype.Timestamptz{}
	send.SenderRecovery, send.RecipientRecovery = "", ""
	_, err = q.CreateE2EEMessage(ctx, send)
	check(err)
	list := func(user uuid.UUID) []sqlcgen.E2eeRecoveryItem {
		items, err := q.ListRecoveryItems(ctx, sqlcgen.ListRecoveryItemsParams{UserID: user, ResultLimit: 5})
		check(err)
		return items
	}
	if items := list(b); len(items) != 1 || items[0].ID != msg.ID || items[0].Ciphertext != "peer" || items[0].SenderID != a || len(list(c)) != 0 {
		t.Fatal("recipient isolation or expiry")
	}
	items := list(a)
	if len(items) != 2 || items[0].Ciphertext != "own" || items[0].ID.String() >= items[1].ID.String() {
		t.Fatal("sender recovery")
	}
	// now() is identical throughout this transaction, exercising the id tie-break.
	page, err := q.ListRecoveryItems(ctx, sqlcgen.ListRecoveryItemsParams{UserID: a, ResultOffset: 1, ResultLimit: 1})
	check(err)
	if len(page) != 1 || page[0] != items[1] {
		t.Fatal("unstable recovery page")
	}
	check(q.DeleteE2EEDevicesByUser(ctx, b))
	if _, err = q.GetRecovery(ctx, b); !errors.Is(err, pgx.ErrNoRows) || len(list(b)) != 0 {
		t.Fatal("purge")
	}
	k, err := q.GetRecoveryKey(ctx, a)
	check(err)
	if k != "original" || len(list(a)) != 2 {
		t.Fatal("unrelated backup altered")
	}
}
