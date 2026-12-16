package e2ee

import (
	"context"
	"crypto/ecdh"
	"encoding/base64"
	"errors"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/vidra/vidra-core/internal/store/sqlcgen"
)

var ErrRecoveryExists = errors.New("passcode recovery already enabled")

type recoveryStore interface {
	CreateRecovery(context.Context, sqlcgen.CreateRecoveryParams) (int64, error)
	GetRecovery(context.Context, uuid.UUID) (sqlcgen.E2eeRecovery, error)
	GetRecoveryKey(context.Context, uuid.UUID) (string, error)
	ListRecoveryItems(context.Context, sqlcgen.ListRecoveryItemsParams) ([]sqlcgen.E2eeRecoveryItem, error)
}

var _ recoveryStore = (*sqlcgen.Queries)(nil)

type RecoveryRequest struct {
	Action     string    `json:"action"`
	PeerID     uuid.UUID `json:"peer_id"`
	Offset     int32     `json:"offset"`
	PublicKey  string    `json:"public_key"`
	WrappedKey string    `json:"wrapped_key"`
	Archive    string    `json:"archive"`
}
type RecoveryResponse struct {
	PublicKey  string                     `json:"public_key"`
	PeerKey    string                     `json:"peer_key,omitempty"`
	WrappedKey string                     `json:"wrapped_key,omitempty"`
	Archive    string                     `json:"archive,omitempty"`
	Items      []sqlcgen.E2eeRecoveryItem `json:"items,omitempty"`
}

func recoveryKey(ctx context.Context, r recoveryStore, id uuid.UUID) (string, error) {
	key, err := r.GetRecoveryKey(ctx, id)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", nil
	}
	return key, err
}

func opaque(value string, limit int) bool {
	if len(value) < 64 || len(value) > limit {
		return false
	}
	_, err := base64.StdEncoding.Strict().DecodeString(value)
	return err == nil
}

func (s *Service) Recovery(ctx context.Context, user uuid.UUID, in RecoveryRequest) (out RecoveryResponse, err error) {
	r, ok := s.repo.(recoveryStore)
	if !ok {
		return out, ErrHistoryUnavailable
	}
	invalid := &InvalidError{Reason: "invalid recovery fields"}
	switch in.Action {
	case "keys":
		if in.PeerID != uuid.Nil {
			if err = s.gatePeerAccess(ctx, user, in.PeerID); err != nil {
				return out, err
			}
			if out.PeerKey, err = recoveryKey(ctx, r, in.PeerID); err != nil {
				return out, err
			}
		}
		out.PublicKey, err = recoveryKey(ctx, r, user)
	case "create":
		if len(in.PublicKey) != 88 || !opaque(in.WrappedKey, 4096) || !opaque(in.Archive, 4<<20) {
			return out, invalid
		}
		point, e := base64.StdEncoding.Strict().DecodeString(in.PublicKey)
		if e != nil {
			return out, invalid
		}
		if _, e = ecdh.P256().NewPublicKey(point); e != nil {
			return out, invalid
		}
		n, e := r.CreateRecovery(ctx, sqlcgen.CreateRecoveryParams{UserID: user, PublicKey: in.PublicKey, WrappedKey: in.WrappedKey, Archive: in.Archive})
		if e != nil {
			return out, e
		}
		if n == 0 {
			return out, ErrRecoveryExists
		}
		out.PublicKey = in.PublicKey
	case "read":
		if in.Offset < 0 {
			return out, invalid
		}
		if in.Offset == 0 {
			row, e := r.GetRecovery(ctx, user)
			if errors.Is(e, pgx.ErrNoRows) {
				return out, ErrHistoryMissing
			}
			if e != nil {
				return out, e
			}
			out.PublicKey, out.WrappedKey, out.Archive = row.PublicKey, row.WrappedKey, row.Archive
		}
		out.Items, err = r.ListRecoveryItems(ctx, sqlcgen.ListRecoveryItemsParams{UserID: user, ResultLimit: 50, ResultOffset: in.Offset})
	default:
		return out, invalid
	}
	return out, err
}
