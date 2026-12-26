package e2ee

import (
	"context"
	"errors"
	"testing"
	"time"
)

// An encrypted send must carry at least one envelope for a device of the
// OTHER participant. One addressed only to the sender's own devices used to be
// accepted: it stored rows, bumped the conversation and so surfaced, for the
// other person, a conversation holding nothing they could ever read.
func TestSendMustReachTheOtherParticipant(t *testing.T) {
	ctx := context.Background()
	repo := newFakeRepo(time.Now)
	svc := NewService(repo)
	ada, bob := repo.addUser(), repo.addUser()
	laptop := mustDevice(t, svc, ada, "ada-laptop")
	phone := mustDevice(t, svc, ada, "ada-phone")
	bobDev := mustDevice(t, svc, bob, "bob-phone")
	conv, err := svc.StartConversation(ctx, ada, bob)
	if err != nil {
		t.Fatalf("start: %v", err)
	}
	toSelf := Envelope{RecipientDeviceID: phone.ID, MessageType: 1, Ciphertext: "self"}
	toBob := Envelope{RecipientDeviceID: bobDev.ID, MessageType: 1, Ciphertext: "peer"}

	var invalid *InvalidError
	if _, err := svc.Send(ctx, ada, conv.ID, laptop.ID, []Envelope{toSelf}, nil); !errors.As(err, &invalid) {
		t.Fatalf("send to own devices only = %v, want InvalidError", err)
	}
	if rows, _ := svc.ListMessages(ctx, ada, conv.ID, 50, 0); len(rows) != 0 {
		t.Fatalf("a refused send stored %d envelopes, want none", len(rows))
	}

	// The ordinary fan-out — the peer's device plus the sender's other one — is
	// unaffected, and so is a send to the peer alone.
	if res, err := svc.Send(ctx, ada, conv.ID, laptop.ID, []Envelope{toSelf, toBob}, nil); err != nil || res.EnvelopeCount != 2 {
		t.Fatalf("fan-out send = (%+v, %v), want 2 envelopes", res, err)
	}
	if _, err := svc.Send(ctx, ada, conv.ID, laptop.ID, []Envelope{toBob}, nil); err != nil {
		t.Fatalf("send to the peer alone = %v, want nil", err)
	}
}
