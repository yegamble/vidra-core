//go:build integration

package e2ee_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/vidra/vidra-core/internal/e2ee"
	"github.com/vidra/vidra-core/internal/store/sqlcgen"
)

// One message is one envelope per device. Stored as separate statements, the
// envelopes of a single message each got their own created_at, so nothing
// could count "messages" for a person with two devices without counting some
// twice, and a failure part-way left some devices holding a message the sender
// was told had failed.
func TestEncryptedSendIsOneTransaction(t *testing.T) {
	st, q := connect(t)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	svc := e2ee.NewService(st.E2EERepository())
	ada, bob := seedUser(ctx, t, q), seedUser(ctx, t, q)
	adaLaptop, err := svc.RegisterDevice(ctx, ada, "ada-laptop", "idk-a1", "sgk-a1")
	if err != nil {
		t.Fatalf("RegisterDevice: %v", err)
	}
	adaPhone, err := svc.RegisterDevice(ctx, ada, "ada-phone", "idk-a2", "sgk-a2")
	if err != nil {
		t.Fatalf("RegisterDevice: %v", err)
	}
	bobLaptop, err := svc.RegisterDevice(ctx, bob, "bob-laptop", "idk-b1", "sgk-b1")
	if err != nil {
		t.Fatalf("RegisterDevice: %v", err)
	}
	bobPhone, err := svc.RegisterDevice(ctx, bob, "bob-phone", "idk-b2", "sgk-b2")
	if err != nil {
		t.Fatalf("RegisterDevice: %v", err)
	}
	conv, err := svc.StartConversation(ctx, ada, bob)
	if err != nil {
		t.Fatalf("StartConversation: %v", err)
	}

	sent, err := svc.Send(ctx, ada, conv.ID, adaLaptop.ID, []e2ee.Envelope{
		{RecipientDeviceID: bobLaptop.ID, MessageType: 0, Ciphertext: "for-bob-laptop"},
		{RecipientDeviceID: bobPhone.ID, MessageType: 0, Ciphertext: "for-bob-phone"},
		{RecipientDeviceID: adaPhone.ID, MessageType: 0, Ciphertext: "for-ada-phone"},
	}, nil)
	if err != nil {
		t.Fatalf("Send: %v", err)
	}
	got, err := svc.ListMessages(ctx, bob, conv.ID, 10, 0)
	if err != nil || len(got) != 2 {
		t.Fatalf("bob's envelopes = (%d, %v), want 2", len(got), err)
	}
	mine, err := svc.ListMessages(ctx, ada, conv.ID, 10, 0)
	if err != nil || len(mine) != 1 {
		t.Fatalf("ada's envelopes = (%d, %v), want 1", len(mine), err)
	}
	for _, env := range append(got, mine...) {
		if !env.CreatedAt.Equal(sent.CreatedAt) {
			t.Errorf("envelope for device %s created_at = %s, want the message's %s",
				env.RecipientDeviceID, env.CreatedAt.Format(time.RFC3339Nano), sent.CreatedAt.Format(time.RFC3339Nano))
		}
	}
	// A write that fails after an envelope is stored leaves nothing behind.
	boom := errors.New("boom")
	err = st.E2EERepository().InTx(ctx, func(tx *sqlcgen.Queries) error {
		if _, err := tx.CreateE2EEMessage(ctx, sqlcgen.CreateE2EEMessageParams{
			ConversationID: conv.ID, SenderDeviceID: adaLaptop.ID, RecipientDeviceID: bobLaptop.ID,
			MessageType: 1, Ciphertext: "must-not-survive",
		}); err != nil {
			return err
		}
		return boom
	})
	if !errors.Is(err, boom) {
		t.Fatalf("InTx = %v, want the function's error", err)
	}
	if again, err := svc.ListMessages(ctx, bob, conv.ID, 10, 0); err != nil || len(again) != 2 {
		t.Fatalf("bob's envelopes after a failed write = (%d, %v), want still 2", len(again), err)
	}
}
