package httpapi

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/labstack/echo/v5"

	"github.com/vidra/vidra-core/internal/audit"
	"github.com/vidra/vidra-core/internal/observability"
	"github.com/vidra/vidra-core/internal/video"
)

// Video ownership changes (T21, migration 0165): the owner offers a video to
// another local user, who answers from GET /me/video-ownership-changes. Writes
// ride the general API rate limit every other route here does.

type giveOwnershipRequest struct {
	Username string `json:"username"`
}

func (r giveOwnershipRequest) Validate() []FieldError {
	if strings.TrimSpace(r.Username) == "" {
		return []FieldError{{Field: "username", Message: "is required"}}
	}
	return nil
}

// Offers never move the video directly. Only the recipient can accept.
func (s *Server) handleGiveVideoOwnership(c *echo.Context) error {
	userID, role, err := mustPrincipal(c)
	if err != nil {
		return err
	}
	id, err := pathUUID(c, "id", "video not found")
	if err != nil {
		return err
	}
	var in giveOwnershipRequest
	if err := bindAndValidate(c, &in); err != nil {
		return err
	}
	ctx := c.Request().Context()
	oc, notify, err := s.videosvc.GiveOwnership(ctx, userID, id, in.Username, isStaff(role))
	if err != nil {
		return ownershipError(err)
	}
	s.auditEvent(c, audit.Event{
		Action: observability.ActionVideoOffer, Result: observability.ResultSuccess,
		ActorID: userID.String(), ResourceType: "video", ResourceID: id.String(),
		Reason: "owner=" + oc.InitiatorID.String() + " request=" + oc.ID.String(),
	})
	if notify && s.notifsvc != nil {
		if nerr := s.notifsvc.NotifyVideoOwnershipRequest(ctx, oc.NextOwnerID, userID); nerr != nil {
			s.logger.WarnContext(ctx, "notify video ownership request failed", "error", nerr, "video_id", id)
		}
	}
	return c.NoContent(http.StatusNoContent)
}

func (s *Server) handleCancelVideoOwnership(c *echo.Context) error {
	userID, role, err := mustPrincipal(c)
	if err != nil {
		return err
	}
	id, err := pathUUID(c, "id", "ownership change not found")
	if err != nil {
		return err
	}
	if err := s.videosvc.CancelOwnershipChange(c.Request().Context(), userID, id, isStaff(role)); err != nil {
		return ownershipError(err)
	}
	s.auditEvent(c, audit.Event{
		Action: observability.ActionVideoWithdraw, Result: observability.ResultSuccess,
		ActorID: userID.String(), ResourceType: "video", ResourceID: id.String(),
	})
	return c.NoContent(http.StatusNoContent)
}

type ownershipVideoView struct {
	ID    string `json:"id"`
	Title string `json:"title"`
}

type ownershipInitiatorView struct {
	Username    string `json:"username"`
	DisplayName string `json:"display_name"`
}

type videoOwnershipChangeView struct {
	ID        string                 `json:"id"`
	Status    string                 `json:"status"`
	CreatedAt time.Time              `json:"created_at"`
	UpdatedAt time.Time              `json:"updated_at"`
	Video     ownershipVideoView     `json:"video"`
	Initiator ownershipInitiatorView `json:"initiator"`
}

type videoOwnershipChangeListResponse struct {
	Changes []videoOwnershipChangeView `json:"changes"`
	pageMeta
}

// handleListVideoOwnershipChanges: GET /me/video-ownership-changes — the
// requests addressed to the caller, newest first, standard page envelope.
func (s *Server) handleListVideoOwnershipChanges(c *echo.Context) error {
	userID, _, err := mustPrincipal(c)
	if err != nil {
		return err
	}
	page := parsePage(c, defaultVideoFeedLimit, maxVideoFeedLimit)
	rows, total, err := s.videosvc.ListIncomingOwnershipChanges(c.Request().Context(), userID, page.Limit32(), page.Offset32())
	if err != nil {
		return ownershipError(err)
	}
	views := make([]videoOwnershipChangeView, 0, len(rows))
	for _, r := range rows {
		views = append(views, videoOwnershipChangeView{
			ID: r.ID.String(), Status: r.Status, CreatedAt: r.CreatedAt, UpdatedAt: r.UpdatedAt,
			Video:     ownershipVideoView{ID: r.VideoID.String(), Title: r.VideoTitle},
			Initiator: ownershipInitiatorView{Username: r.InitiatorUsername, DisplayName: r.InitiatorDisplayName},
		})
	}
	return c.JSON(http.StatusOK, videoOwnershipChangeListResponse{Changes: views, pageMeta: page.meta(total)})
}

type acceptOwnershipRequest struct {
	ChannelID string `json:"channel_id"`
}

func (r acceptOwnershipRequest) Validate() []FieldError {
	if _, err := uuid.Parse(r.ChannelID); err != nil {
		return []FieldError{{Field: "channel_id", Message: "must be a channel id"}}
	}
	return nil
}

// handleAcceptVideoOwnership: POST /me/video-ownership-changes/{id}/accept
// {channel_id}. The recipient takes the video into one of their channels,
// within their storage quota (the gate uploads use). 204 on success; the move
// is audited exactly like a same-owner one (content.video.move, ids only).
func (s *Server) handleAcceptVideoOwnership(c *echo.Context) error {
	userID, _, err := mustPrincipal(c)
	if err != nil {
		return err
	}
	id, err := pathUUID(c, "id", "ownership change not found")
	if err != nil {
		return err
	}
	var in acceptOwnershipRequest
	if err := bindAndValidate(c, &in); err != nil {
		return err
	}
	target := uuid.MustParse(in.ChannelID) // Validate() proved it parses
	fits := func(ctx context.Context, bytes int64) error { return s.checkUploadQuotas(ctx, userID, bytes) }
	moved, err := s.videosvc.AcceptOwnershipChange(c.Request().Context(), userID, id, target, fits)
	if err != nil {
		return ownershipError(err)
	}
	s.audit(c, observability.ActionVideoMove, observability.ResultSuccess, userID.String(),
		"video="+moved.ID.String()+" from="+moved.FromChannelID.String()+" to="+target.String())
	return c.NoContent(http.StatusNoContent)
}

// handleRefuseVideoOwnership: POST /me/video-ownership-changes/{id}/refuse.
func (s *Server) handleRefuseVideoOwnership(c *echo.Context) error {
	userID, _, err := mustPrincipal(c)
	if err != nil {
		return err
	}
	id, err := pathUUID(c, "id", "ownership change not found")
	if err != nil {
		return err
	}
	if err := s.videosvc.RefuseOwnershipChange(c.Request().Context(), userID, id); err != nil {
		return ownershipError(err)
	}
	return c.NoContent(http.StatusNoContent)
}

// ownershipError maps the ownership-change sentinels; anything else falls
// through to the video mapping (a foreign or missing video is 404).
func ownershipError(err error) error {
	switch {
	case errors.Is(err, video.ErrOwnershipUnavailable):
		return echo.NewHTTPError(http.StatusServiceUnavailable, "ownership changes are not available")
	case errors.Is(err, video.ErrRecipientNotFound):
		return echo.NewHTTPError(http.StatusNotFound, "user not found")
	case errors.Is(err, video.ErrOwnershipPending):
		return echo.NewHTTPError(http.StatusConflict, "an ownership change for this video is already pending")
	case errors.Is(err, video.ErrNotSettled):
		return echo.NewHTTPError(http.StatusConflict, "the video is still uploading or processing")
	case errors.Is(err, video.ErrOwnershipCooldown):
		return echo.NewHTTPError(http.StatusConflict, "an offer from this owner to this user ended recently. Try again later")
	case errors.Is(err, video.ErrOwnershipNotFound):
		return echo.NewHTTPError(http.StatusNotFound, "ownership change not found")
	case errors.Is(err, video.ErrOwnershipAnswered):
		return echo.NewHTTPError(http.StatusConflict, "this ownership change was already answered")
	case errors.Is(err, video.ErrOwnershipStale):
		return echo.NewHTTPError(http.StatusConflict, "the video is no longer owned by the user who offered it")
	case errors.Is(err, video.ErrOwnershipExpired):
		return echo.NewHTTPError(http.StatusConflict, "this ownership change has expired")
	case errors.Is(err, video.ErrMediaWorkInFlight):
		return echo.NewHTTPError(http.StatusConflict, "the video is still being uploaded or processed; try again once that finishes")
	}
	return videoError(err)
}
