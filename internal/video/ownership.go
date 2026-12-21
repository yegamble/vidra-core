package video

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/vidra/vidra-core/internal/store/sqlcgen"
)

// Video ownership changes (T21, migration 0165; PeerTube's "give ownership"):
// the owner offers a video to another local user, who accepts it into one of
// their own channels or refuses. A video's owner is derived from its channel,
// so the accept IS a channel move — the cross-owner counterpart of the
// same-owner move in UpdateForActor.

var (
	// ErrOwnershipUnavailable means no ownership repository is wired.
	ErrOwnershipUnavailable = errors.New("video: ownership changes are not available")
	// ErrRecipientNotFound means the named account cannot receive a video:
	// unknown, banned, deleted, blocked either way, or the giver themselves.
	// One error for all of them, so the give route cannot tell them apart.
	ErrRecipientNotFound = errors.New("video: no such recipient")
	// ErrOwnershipCooldown means an offer from this giver to this recipient
	// ended — refused, or withdrawn by the giver — within
	// OwnershipRefusalCooldown.
	ErrOwnershipCooldown = errors.New("video: an offer to this recipient ended too recently")
	// ErrOwnershipNotFound means no such request exists for the caller: none
	// addressed to them (accept/refuse), or no pending one they made (cancel).
	ErrOwnershipNotFound = errors.New("video: ownership change not found")
	// ErrOwnershipPending means the video already has a pending request.
	ErrOwnershipPending = errors.New("video: an ownership change is already pending")
	// ErrNotSettled means the video's upload or processing has not finished.
	ErrNotSettled = errors.New("video: still uploading or processing")
	// ErrOwnershipAnswered means the request was already accepted or refused.
	ErrOwnershipAnswered = errors.New("video: ownership change already answered")
	// ErrOwnershipStale means the giver no longer owns the video.
	ErrOwnershipStale = errors.New("video: the giver no longer owns the video")
	// ErrOwnershipExpired means the request outlived OwnershipOfferWindow.
	ErrOwnershipExpired = errors.New("video: ownership change expired")
	// ErrMediaWorkInFlight means media work on the video is unfinished: an
	// upload or replacement session, or a finalize, import or transcode job.
	ErrMediaWorkInFlight = errors.New("video: media work in flight")
)

// OwnershipRepository is the data access for ownership change requests.
// The store wrapper serializes acceptance and staff moves with media writes.
type OwnershipRepository interface {
	MoveVideoDirectly(ctx context.Context, videoID, fromChannelID, channelID, nextOwnerID uuid.UUID) error
	ResolveOwnershipRecipient(ctx context.Context, arg sqlcgen.ResolveOwnershipRecipientParams) (sqlcgen.ResolveOwnershipRecipientRow, error)
	CreateVideoOwnershipChange(ctx context.Context, arg sqlcgen.CreateVideoOwnershipChangeParams) (sqlcgen.VideoOwnershipChange, error)
	ExpireStaleVideoOwnershipChanges(ctx context.Context, arg sqlcgen.ExpireStaleVideoOwnershipChangesParams) (int64, error)
	HasPendingVideoOwnershipChange(ctx context.Context, videoID uuid.UUID) (bool, error)
	HasRecentOwnershipRefusal(ctx context.Context, arg sqlcgen.HasRecentOwnershipRefusalParams) (bool, error)
	CancelVideoOwnershipChange(ctx context.Context, arg sqlcgen.CancelVideoOwnershipChangeParams) (int64, error)
	ListIncomingVideoOwnershipChanges(ctx context.Context, arg sqlcgen.ListIncomingVideoOwnershipChangesParams) ([]sqlcgen.ListIncomingVideoOwnershipChangesRow, error)
	CountIncomingVideoOwnershipChanges(ctx context.Context, nextOwnerID uuid.UUID) (int64, error)
	GetVideoOwnershipChange(ctx context.Context, id uuid.UUID) (sqlcgen.VideoOwnershipChange, error)
	AcceptVideoOwnershipChange(ctx context.Context, arg sqlcgen.AcceptVideoOwnershipChangeParams) (sqlcgen.AcceptVideoOwnershipChangeRow, error)
	RefuseVideoOwnershipChange(ctx context.Context, arg sqlcgen.RefuseVideoOwnershipChangeParams) (int64, error)
	SumVideoStorageUsage(ctx context.Context, videoID uuid.UUID) (int64, error)
	VideoMediaWorkInFlight(ctx context.Context, videoID uuid.UUID) (bool, error)
}

// MoveRecipient resolves the account for the staff picker and again on write.
// The selected channel must still belong to that account at commit time.
func (s *Service) MoveRecipient(ctx context.Context, ownerID uuid.UUID, username string) (uuid.UUID, error) {
	if s.own == nil {
		return uuid.Nil, ErrOwnershipUnavailable
	}
	to, err := s.own.ResolveOwnershipRecipient(ctx, sqlcgen.ResolveOwnershipRecipientParams{
		InitiatorID: ownerID, Username: strings.TrimSpace(username),
	})
	if errors.Is(err, pgx.ErrNoRows) || (err == nil && to.ID == ownerID) {
		return uuid.Nil, ErrRecipientNotFound
	}
	return to.ID, err
}

// MoveDirectly is reserved for the staff route. It bypasses the offer, while
// retaining media and quota checks on the receiving account.
func (s *Service) MoveDirectly(ctx context.Context, id, from, channelID uuid.UUID, username string, fits func(context.Context, uuid.UUID, int64) error) error {
	v, err := s.GetByID(ctx, id)
	if err != nil {
		return err
	}
	if v.ChannelID != from {
		return ErrOwnershipStale
	}
	to, err := s.MoveRecipient(ctx, v.OwnerID, username)
	if err != nil {
		return err
	}
	if target, err := s.repo.GetChannelByID(ctx, channelID); err != nil || target.OwnerID != to {
		return ErrMoveRefused
	}
	if err := s.readyForTransfer(ctx, v); err != nil {
		return err
	}
	size, err := s.own.SumVideoStorageUsage(ctx, id)
	if err != nil {
		return err
	}
	if err := fits(ctx, to, size); err != nil {
		return err
	}
	if err := s.own.MoveVideoDirectly(ctx, id, from, channelID, to); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrOwnershipStale
		}
		return err
	}
	s.fireUpdateHooks(ctx, v, true)
	return nil
}

const (
	// OwnershipOfferWindow is how long a request stays answerable. An older
	// pending request is expired: it cannot be accepted, and it no longer
	// blocks a new offer of the same video.
	OwnershipOfferWindow = 30 * 24 * time.Hour
	// OwnershipRefusalCooldown is how long after an offer ends — refused by the
	// recipient, or withdrawn by the giver — the same giver may not offer the
	// same recipient another video, so neither a "no" nor offer → withdraw →
	// offer again pushes the recipient a fresh notification straight away.
	OwnershipRefusalCooldown = 24 * time.Hour
)

// WithOwnershipRepository wires ownership change requests.
func WithOwnershipRepository(r OwnershipRepository) Option {
	return func(s *Service) { s.own = r }
}

// settledForTransfer reports whether a video's upload has finished. A draft
// may still be receiving its file (an upload session owned by the GIVER) and a
// processing video is being finalized, so the bytes the recipient's quota is
// checked against are not known yet.
func settledForTransfer(state string) bool {
	return state != "draft" && state != "processing"
}

// readyForTransfer is settledForTransfer plus "no media work in flight": a
// transfer waits until every upload, replacement, finalize, import or
// transcode on the video has finished, so its result lands with the owner who
// started it and its bytes are known before the recipient's quota is checked.
// The accept statement re-checks the same thing in SQL.
func (s *Service) readyForTransfer(ctx context.Context, v sqlcgen.GetVideoByIDRow) error {
	if !settledForTransfer(v.State) {
		return ErrNotSettled
	}
	busy, err := s.own.VideoMediaWorkInFlight(ctx, v.ID)
	if err != nil {
		return err
	}
	if busy {
		return ErrMediaWorkInFlight
	}
	return nil
}

// GiveOwnership lets the owner or a moderator/admin offer a video. The
// initiator stored on the request must remain the video owner: acceptance,
// stale-offer checks, blocks and the refusal cooldown all use that identity.
// Staff act on their behalf, but cannot offer another user's video to themselves.
//
// Every check that does not depend on the recipient runs BEFORE the username
// is resolved, and every ineligible recipient answers ErrRecipientNotFound,
// so no answer reveals more about an account than "can receive videos".
func (s *Service) GiveOwnership(ctx context.Context, actorID, videoID uuid.UUID, username string, staff bool) (sqlcgen.VideoOwnershipChange, bool, error) {
	if s.own == nil {
		return sqlcgen.VideoOwnershipChange{}, false, ErrOwnershipUnavailable
	}
	v, err := s.GetByID(ctx, videoID)
	if err != nil {
		return sqlcgen.VideoOwnershipChange{}, false, err
	}
	if v.OwnerID != actorID && !staff {
		return sqlcgen.VideoOwnershipChange{}, false, ErrForbidden
	}
	if err := s.readyForTransfer(ctx, v); err != nil {
		return sqlcgen.VideoOwnershipChange{}, false, err
	}
	// A pending request the giver can no longer honour (they lost the video,
	// or it outlived the offer window) must not block the current owner.
	if _, err := s.own.ExpireStaleVideoOwnershipChanges(ctx, sqlcgen.ExpireStaleVideoOwnershipChangesParams{
		VideoID: videoID, ExpiredBefore: time.Now().Add(-OwnershipOfferWindow),
	}); err != nil {
		return sqlcgen.VideoOwnershipChange{}, false, err
	}
	if pending, err := s.own.HasPendingVideoOwnershipChange(ctx, videoID); err != nil {
		return sqlcgen.VideoOwnershipChange{}, false, err
	} else if pending {
		return sqlcgen.VideoOwnershipChange{}, false, ErrOwnershipPending
	}
	to, err := s.own.ResolveOwnershipRecipient(ctx, sqlcgen.ResolveOwnershipRecipientParams{
		InitiatorID: v.OwnerID, Username: strings.TrimSpace(username),
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return sqlcgen.VideoOwnershipChange{}, false, ErrRecipientNotFound
	}
	if err != nil {
		return sqlcgen.VideoOwnershipChange{}, false, err
	}
	if to.ID == actorID || to.ID == v.OwnerID {
		return sqlcgen.VideoOwnershipChange{}, false, ErrRecipientNotFound
	}
	// Honor blocks and mutes involving the actual sender too. Resolve the
	// same account again so a concurrent rename cannot mix two identities.
	if actorID != v.OwnerID {
		recipient, err := s.own.ResolveOwnershipRecipient(ctx, sqlcgen.ResolveOwnershipRecipientParams{
			InitiatorID: actorID, Username: strings.TrimSpace(username),
		})
		if errors.Is(err, pgx.ErrNoRows) || (err == nil && recipient.ID != to.ID) {
			return sqlcgen.VideoOwnershipChange{}, false, ErrRecipientNotFound
		}
		if err != nil {
			return sqlcgen.VideoOwnershipChange{}, false, err
		}
		to.MutedInitiator = to.MutedInitiator || recipient.MutedInitiator
	}
	if cooling, err := s.own.HasRecentOwnershipRefusal(ctx, sqlcgen.HasRecentOwnershipRefusalParams{
		InitiatorID: v.OwnerID, NextOwnerID: to.ID, RefusedAfter: time.Now().Add(-OwnershipRefusalCooldown),
	}); err != nil {
		return sqlcgen.VideoOwnershipChange{}, false, err
	} else if cooling {
		return sqlcgen.VideoOwnershipChange{}, false, ErrOwnershipCooldown
	}
	oc, err := s.own.CreateVideoOwnershipChange(ctx, sqlcgen.CreateVideoOwnershipChangeParams{
		VideoID: videoID, InitiatorID: v.OwnerID, NextOwnerID: to.ID, VideoTitle: v.Title,
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return sqlcgen.VideoOwnershipChange{}, false, ErrOwnershipPending
	}
	if err != nil {
		return sqlcgen.VideoOwnershipChange{}, false, err
	}
	return oc, !to.MutedInitiator, nil
}

// ListIncomingOwnershipChanges pages the requests addressed to userID, newest
// first, with the total for the page envelope. Titles are the snapshot taken
// when each was offered; a pending request that can no longer be accepted reads
// 'expired'.
func (s *Service) ListIncomingOwnershipChanges(ctx context.Context, userID uuid.UUID, limit, offset int32) ([]sqlcgen.ListIncomingVideoOwnershipChangesRow, int64, error) {
	if s.own == nil {
		return nil, 0, ErrOwnershipUnavailable
	}
	rows, err := s.own.ListIncomingVideoOwnershipChanges(ctx, sqlcgen.ListIncomingVideoOwnershipChangesParams{
		NextOwnerID: userID, ExpiredBefore: time.Now().Add(-OwnershipOfferWindow),
		ResultLimit: limit, ResultOffset: offset,
	})
	if err != nil {
		return nil, 0, err
	}
	total, err := s.own.CountIncomingVideoOwnershipChanges(ctx, userID)
	return rows, total, err
}

// pendingChangeFor loads a pending request addressed to actorID. A request
// for someone else is ErrOwnershipNotFound, exactly like a missing one.
func (s *Service) pendingChangeFor(ctx context.Context, actorID, changeID uuid.UUID) (sqlcgen.VideoOwnershipChange, error) {
	if s.own == nil {
		return sqlcgen.VideoOwnershipChange{}, ErrOwnershipUnavailable
	}
	oc, err := s.own.GetVideoOwnershipChange(ctx, changeID)
	if errors.Is(err, pgx.ErrNoRows) || (err == nil && oc.NextOwnerID != actorID) {
		return sqlcgen.VideoOwnershipChange{}, ErrOwnershipNotFound
	}
	if err != nil {
		return sqlcgen.VideoOwnershipChange{}, err
	}
	if oc.Status != "pending" {
		return sqlcgen.VideoOwnershipChange{}, ErrOwnershipAnswered
	}
	if !oc.CreatedAt.After(time.Now().Add(-OwnershipOfferWindow)) {
		return sqlcgen.VideoOwnershipChange{}, ErrOwnershipExpired
	}
	return oc, nil
}

// AcceptOwnershipChange answers a request addressed to actorID by moving the
// video into channelID, which must be one of actorID's channels. fits is the
// caller's storage-quota gate for the video's stored bytes (the one uploads
// use); nil checks nothing. The checks before the write give each refusal its
// own error; the write itself (AcceptVideoOwnershipChange) re-checks all of
// them in the statement that flips the request and moves the video, so a
// change in between — the giver losing the video, a concurrent answer — moves
// nothing (ErrOwnershipStale). After the move the same side effects fire as
// for a same-owner move (fireUpdateHooks). Returns the moved video's id and the
// channel it left.
func (s *Service) AcceptOwnershipChange(ctx context.Context, actorID, changeID, channelID uuid.UUID, fits func(context.Context, int64) error) (sqlcgen.AcceptVideoOwnershipChangeRow, error) {
	var none sqlcgen.AcceptVideoOwnershipChangeRow
	oc, err := s.pendingChangeFor(ctx, actorID, changeID)
	if err != nil {
		return none, err
	}
	v, err := s.GetByID(ctx, oc.VideoID)
	if err != nil || v.OwnerID != oc.InitiatorID {
		return none, ErrOwnershipStale
	}
	if err := s.readyForTransfer(ctx, v); err != nil {
		return none, err
	}
	if target, terr := s.repo.GetChannelByID(ctx, channelID); terr != nil || target.OwnerID != actorID {
		return none, ErrMoveRefused
	}
	if fits != nil {
		bytes, err := s.own.SumVideoStorageUsage(ctx, v.ID)
		if err != nil {
			return none, err
		}
		if err := fits(ctx, bytes); err != nil {
			return none, err
		}
	}
	moved, err := s.own.AcceptVideoOwnershipChange(ctx, sqlcgen.AcceptVideoOwnershipChangeParams{
		ID: changeID, NextOwnerID: actorID, ChannelID: channelID,
		ExpiredBefore: time.Now().Add(-OwnershipOfferWindow),
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return none, ErrOwnershipStale
	}
	if err != nil {
		return none, err
	}
	// The statement's own from_channel_id: the owner may have moved the video
	// between their channels since v was read, and the retract must address the
	// channel it actually left.
	v.ChannelID = moved.FromChannelID
	s.fireUpdateHooks(ctx, v, true)
	return moved, nil
}

// RefuseOwnershipChange answers a request addressed to actorID with a no. The
// video is untouched and its owner may offer it again.
func (s *Service) RefuseOwnershipChange(ctx context.Context, actorID, changeID uuid.UUID) error {
	if _, err := s.pendingChangeFor(ctx, actorID, changeID); err != nil {
		return err
	}
	n, err := s.own.RefuseVideoOwnershipChange(ctx, sqlcgen.RefuseVideoOwnershipChangeParams{ID: changeID, NextOwnerID: actorID})
	if err != nil {
		return err
	}
	if n == 0 {
		return ErrOwnershipAnswered // a concurrent answer won
	}
	return nil
}

// CancelOwnershipChange lets the owner or staff withdraw the owner's offer.
// A caller without permission gets the same answer as a missing offer.
func (s *Service) CancelOwnershipChange(ctx context.Context, actorID, videoID uuid.UUID, staff bool) error {
	if s.own == nil {
		return ErrOwnershipUnavailable
	}
	v, err := s.GetByID(ctx, videoID)
	if errors.Is(err, ErrNotFound) || (err == nil && v.OwnerID != actorID && !staff) {
		return ErrOwnershipNotFound
	}
	if err != nil {
		return err
	}
	n, err := s.own.CancelVideoOwnershipChange(ctx, sqlcgen.CancelVideoOwnershipChangeParams{
		VideoID: videoID, InitiatorID: v.OwnerID,
	})
	if err != nil {
		return err
	}
	if n == 0 {
		return ErrOwnershipNotFound
	}
	return nil
}
