package e2ee

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/vidra/vidra-core/internal/store/sqlcgen"
)

type recoveryRepo struct {
	*fakeRepo
	saved sqlcgen.E2eeRecovery
}

func (r *recoveryRepo) CreateRecovery(_ context.Context, p sqlcgen.CreateRecoveryParams) (int64, error) {
	if r.saved.UserID != uuid.Nil {
		return 0, nil
	}
	r.saved = sqlcgen.E2eeRecovery(p)
	return 1, nil
}
func (r *recoveryRepo) GetRecovery(_ context.Context, id uuid.UUID) (sqlcgen.E2eeRecovery, error) {
	if r.saved.UserID != id {
		return sqlcgen.E2eeRecovery{}, pgx.ErrNoRows
	}
	return r.saved, nil
}
func (r *recoveryRepo) GetRecoveryKey(ctx context.Context, id uuid.UUID) (string, error) {
	v, err := r.GetRecovery(ctx, id)
	return v.PublicKey, err
}
func (r *recoveryRepo) ListRecoveryItems(_ context.Context, p sqlcgen.ListRecoveryItemsParams) ([]sqlcgen.E2eeRecoveryItem, error) {
	if r.saved.UserID != p.UserID {
		return nil, pgx.ErrNoRows
	}
	return []sqlcgen.E2eeRecoveryItem{{UserID: p.UserID}}, nil
}
func TestRecoveryIsolation(t *testing.T) {
	ctx := t.Context()
	r := &recoveryRepo{fakeRepo: newFakeRepo(time.Now)}
	a, b := r.addUser(), r.addUser()
	s := NewService(r)
	in := RecoveryRequest{Action: "create", PublicKey: "BGsX0fLhLEJH+Lzm5WOkQPJ3A32BLeszoPShOUXYmMKWT+NC4v4af5uO5+tKfA+eFivOM1drMV7Oy7ZAaDe/UfU=", WrappedKey: strings.Repeat("A", 128), Archive: strings.Repeat("B", 256)}
	if _, err := s.Recovery(ctx, a, in); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Recovery(ctx, a, in); !errors.Is(err, ErrRecoveryExists) {
		t.Fatal("replaced key")
	}
	if _, err := s.Recovery(ctx, b, RecoveryRequest{Action: "read"}); !errors.Is(err, ErrHistoryMissing) {
		t.Fatal("wrong owner")
	}
	keys := RecoveryRequest{Action: "keys", PeerID: a}
	if _, err := s.Recovery(ctx, b, keys); !errors.Is(err, ErrNotAuthorized) {
		t.Fatal("public key exposed to outsider")
	}
	if _, err := s.StartConversation(ctx, a, b); err != nil {
		t.Fatal(err)
	}
	k, err := s.Recovery(ctx, b, keys)
	if err != nil || k.PeerKey != in.PublicKey || k.WrappedKey != "" || k.Archive != "" {
		t.Fatalf("invalid public lookup: %v", err)
	}
	out, err := s.Recovery(ctx, a, RecoveryRequest{Action: "read"})
	if err != nil || out.Archive != in.Archive || out.WrappedKey != in.WrappedKey || len(out.Items) != 1 {
		t.Fatalf("missing backup: %v", err)
	}
	if _, err := s.Recovery(ctx, a, RecoveryRequest{Action: "create"}); err == nil {
		t.Fatal("accepted empty backup")
	}
	if _, err := s.SyncHistory(ctx, a, HistorySyncRequest{DeviceID: uuid.New()}); !errors.Is(err, ErrRecoveryExists) {
		t.Fatal("automatic transfer bypassed passcode")
	}
}
