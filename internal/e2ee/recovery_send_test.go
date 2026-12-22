package e2ee

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/vidra/vidra-core/internal/store/sqlcgen"
)

type captureCopies struct {
	*fakeRepo
	params []sqlcgen.CreateE2EEMessageParams
}

func (r *captureCopies) CreateE2EEMessage(ctx context.Context, a sqlcgen.CreateE2EEMessageParams) (sqlcgen.E2eeMessage, error) {
	r.params = append(r.params, a)
	return r.fakeRepo.CreateE2EEMessage(ctx, a)
}

func TestRecoverySend(t *testing.T) {
	ctx := t.Context()
	repo := &captureCopies{fakeRepo: newFakeRepo(time.Now)}
	svc := NewService(repo)
	a, b := repo.addUser(), repo.addUser()
	sender := mustDevice(t, svc, a, "me")
	first, second := mustDevice(t, svc, b, "one"), mustDevice(t, svc, b, "two")
	conv, err := svc.StartConversation(ctx, a, b)
	if err != nil {
		t.Fatal(err)
	}
	env := []Envelope{{RecipientDeviceID: first.ID, Ciphertext: "abc"}, {RecipientDeviceID: second.ID, Ciphertext: "xyz"}}
	mine, theirs := strings.Repeat("A", 256), strings.Repeat("B", 256)
	send := func(expiry *int64, peer string) error {
		_, err := svc.SendWithRecovery(ctx, a, conv.ID, sender.ID, env, expiry, mine, peer)
		return err
	}
	timer := int64(300)
	if send(&timer, theirs) == nil || send(nil, "bad") == nil || send(nil, strings.Repeat("C", 65540)) == nil || len(repo.params) != 0 {
		t.Fatal("invalid backup was accepted")
	}
	if err := send(nil, theirs); err != nil {
		t.Fatal(err)
	}
	if len(repo.params) != 2 || repo.params[0].SenderRecovery != mine || repo.params[0].RecipientRecovery != theirs || repo.params[1].SenderRecovery != "" || repo.params[1].RecipientRecovery != "" {
		t.Fatal("expected one recovery copy per owner across all envelopes")
	}
}
