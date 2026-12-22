package httpapi

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/labstack/echo/v5"

	"github.com/vidra/vidra-core/internal/channel"
	"github.com/vidra/vidra-core/internal/observability"
	"github.com/vidra/vidra-core/internal/pgconv"
	"github.com/vidra/vidra-core/internal/profileimage"
	"github.com/vidra/vidra-core/internal/store/sqlcgen"
	"github.com/vidra/vidra-core/internal/video"
)

// createChannelRequest is the POST /api/v1/channels body.
type createChannelRequest struct {
	Handle      string `json:"handle"`
	DisplayName string `json:"display_name"`
	Description string `json:"description"`
}

func (r createChannelRequest) Validate() []FieldError {
	var fes []FieldError
	// The alphabet lives in internal/channel, next to the rule migration 0143
	// mints renamed handles with — one definition, so a name the database
	// invents is a name this form would accept.
	if !channel.ValidateChannelHandle(strings.TrimSpace(r.Handle)) {
		fes = append(fes, FieldError{Field: "handle", Message: "must be 3–30 chars: letters, digits, or underscore"})
	}
	switch n := len(strings.TrimSpace(r.DisplayName)); {
	case n == 0:
		fes = append(fes, FieldError{Field: "display_name", Message: "is required"})
	case n > 50:
		fes = append(fes, FieldError{Field: "display_name", Message: "must be at most 50 characters"})
	}
	if len(r.Description) > 1000 {
		fes = append(fes, FieldError{Field: "description", Message: "must be at most 1000 characters"})
	}
	return fes
}

// channelView is the public projection of a channel.
type channelView struct {
	ID          string `json:"id"`
	OwnerID     string `json:"owner_id"`
	Handle      string `json:"handle"`
	DisplayName string `json:"display_name"`
	Description string `json:"description"`
	// Support is PeerTube's free-text "support" field (markdown, migration
	// 0159) — "Support me on Liberapay: <link>". Omitted when unset.
	Support       string    `json:"support,omitempty"`
	FollowerCount int64     `json:"follower_count"`
	CreatedAt     time.Time `json:"created_at"`
	// HasAvatar/HasBanner are set when the profile-image service is wired
	// (omitted otherwise); when true the image is served at
	// GET /channels/{handle}/avatar | /banner.
	HasAvatar *bool `json:"has_avatar,omitempty"`
	HasBanner *bool `json:"has_banner,omitempty"`
	// ActivitypubEnabled/AtprotoEnabled are the per-channel protocol
	// distribution flags (migration 0096): whether the channel publishes over
	// ActivityPub / ATProto. Owner-editable via PATCH.
	ActivitypubEnabled bool `json:"activitypub_enabled"`
	AtprotoEnabled     bool `json:"atproto_enabled"`
	// AtprotoActive is the effective ATProto distribution status: atproto_enabled
	// AND the channel owner has a linked Bluesky account AND the instance ATProto
	// extension is on. Computed only where cheap (single GET, /me/channels);
	// omitted (nil) in bulk listings and when the extension is not wired.
	AtprotoActive *bool `json:"atproto_active,omitempty"`
	// Role is the caller's role on the channel ("owner" | "editor"), set only on
	// GET /me/channels where the listing spans owned + collaborated channels;
	// omitted on public/single-channel views.
	Role string `json:"role,omitempty"`
	// IsFollowing is the CALLER's relationship with the channel on the single
	// channel GET: true when the authenticated caller follows it. Omitted (nil)
	// for anonymous callers and in bulk listings, where it would mean nothing.
	IsFollowing *bool `json:"is_following,omitempty"`
	// NotificationSetting is the caller's bell for the channel ("all" | "none",
	// migration 0101). Set wherever the caller demonstrably follows the channel
	// — the single GET when is_following is true, and every row of the FOLLOWING
	// list — and omitted everywhere else: a bell exists only on a subscription.
	NotificationSetting string `json:"notification_setting,omitempty"`
}

func newChannelView(c sqlcgen.Channel, followerCount int64) channelView {
	return channelView{
		ID:                 c.ID.String(),
		OwnerID:            c.OwnerID.String(),
		Handle:             c.Handle,
		DisplayName:        c.DisplayName,
		Description:        c.Description,
		Support:            pgconv.Deref(c.Support),
		FollowerCount:      followerCount,
		CreatedAt:          c.CreatedAt,
		ActivitypubEnabled: c.ActivitypubEnabled,
		AtprotoEnabled:     c.AtprotoEnabled,
	}
}

// channelListResponse wraps a list of channels.
type channelListResponse struct {
	Channels []channelView `json:"channels"`
	pageMeta
}

// followedChannelView is a channel the caller follows, with the follow time and
// the caller's notification bell added to the standard channel projection.
type followedChannelView struct {
	channelView
	FollowedAt time.Time `json:"followed_at"`
}

// setFollowNotificationsRequest is the bell-mode change body.
type setFollowNotificationsRequest struct {
	NotificationSetting string `json:"notification_setting"`
}

// followNotificationsResponse echoes the stored bell mode back.
type followNotificationsResponse struct {
	NotificationSetting string `json:"notification_setting"`
}

// followedChannelsResponse is a page of the caller's followed channels.
type followedChannelsResponse struct {
	Channels []followedChannelView `json:"channels"`
	pageMeta
}

// handleCreateChannel creates a channel owned by the authenticated user. 422
// when the caller is at the operator's per-user channel limit
// (max_channels_per_user, W8; 0 = unlimited).
func (s *Server) handleCreateChannel(c *echo.Context) error {
	userID, _, err := mustPrincipal(c)
	if err != nil {
		return err
	}
	var in createChannelRequest
	if err := bindAndValidate(c, &in); err != nil {
		return err
	}
	ch, err := s.channelsvc.Create(c.Request().Context(), userID, channel.CreateInput{
		Handle:      in.Handle,
		DisplayName: in.DisplayName,
		Description: in.Description,
	})
	if err != nil {
		if errors.Is(err, channel.ErrHandleReserved) {
			return &HandleReservedError{}
		}
		if errors.Is(err, channel.ErrConflict) {
			return echo.NewHTTPError(http.StatusConflict, "channel handle already taken")
		}
		if errors.Is(err, channel.ErrMaxReached) {
			return echo.NewHTTPError(http.StatusUnprocessableEntity,
				"you have reached the maximum number of channels allowed on this instance")
		}
		return err
	}
	// A just-created channel has no followers yet.
	view := s.channelViewFor(c.Request().Context(), ch, 0)
	view.AtprotoActive = s.atprotoActive(c.Request().Context(), ch)
	return c.JSON(http.StatusCreated, view)
}

// handleListMyChannels lists the authenticated user's channels: the ones they
// own plus the ones shared with them as an editor (migration 0097), each tagged
// with the caller's role. Paginated via ?limit (1–100, default 20)/?offset with
// a true total — it previously returned every channel unbounded and issued one
// follower-count query per row.
func (s *Server) handleListMyChannels(c *echo.Context) error {
	userID, _, err := mustPrincipal(c)
	if err != nil {
		return err
	}
	ctx := c.Request().Context()
	page := parsePage(c, defaultVideoFeedLimit, maxVideoFeedLimit)
	managed, total, err := s.channelsvc.ListManaged(ctx, userID, page.Limit32(), page.Offset32())
	if err != nil {
		return err
	}
	chans := make([]sqlcgen.Channel, len(managed))
	for i, m := range managed {
		chans[i] = m.Channel
	}
	// The follower count rides along on the row, and the image flags are one
	// query for the page; no per-channel query for either.
	views := s.channelViewsFor(ctx, chans, func(i int) int64 { return managed[i].FollowerCount })
	for i, m := range managed {
		views[i].AtprotoActive = s.atprotoActive(ctx, m.Channel)
		views[i].Role = m.Role
	}
	return c.JSON(http.StatusOK, channelListResponse{Channels: views, pageMeta: page.meta(total)})
}

// handleListFollowedChannels lists the LOCAL channels the authenticated user
// follows (the "FOLLOWING" list), most recently followed first. Paginated via
// ?limit (1–100, default 20) and ?offset.
func (s *Server) handleListFollowedChannels(c *echo.Context) error {
	userID, _, err := mustPrincipal(c)
	if err != nil {
		return err
	}
	page := parsePage(c, defaultVideoFeedLimit, maxVideoFeedLimit)
	ctx := c.Request().Context()
	followed, total, err := s.channelsvc.ListFollowed(ctx, userID, page.Limit32(), page.Offset32())
	if err != nil {
		return err
	}
	chans := make([]sqlcgen.Channel, len(followed))
	for i, f := range followed {
		chans[i] = f.Channel
	}
	base := s.channelViewsFor(ctx, chans, func(i int) int64 { return followed[i].FollowerCount })
	views := make([]followedChannelView, 0, len(followed))
	for i, f := range followed {
		view := base[i]
		// Every row here is by definition followed by the caller, so the bell
		// belongs on it — the FOLLOWING list is where a user manages bells.
		view.NotificationSetting = f.NotificationSetting
		views = append(views, followedChannelView{
			channelView: view,
			FollowedAt:  f.FollowedAt,
		})
	}
	return c.JSON(http.StatusOK, followedChannelsResponse{Channels: views, pageMeta: page.meta(total)})
}

// updateChannelRequest is the PATCH /api/v1/channels/{handle} body. Fields are
// optional; only those present are changed. The handle itself is immutable.
type updateChannelRequest struct {
	DisplayName *string `json:"display_name"`
	Description *string `json:"description"`
	// Support: markdown support text, at most video.MaxSupportLen characters;
	// "" clears it. Absent = unchanged.
	Support *string `json:"support"`
	// Per-channel protocol distribution flags (migration 0096). Owner-only, as
	// with the rest of PATCH. Absent = unchanged.
	ActivitypubEnabled *bool `json:"activitypub_enabled"`
	AtprotoEnabled     *bool `json:"atproto_enabled"`
}

func (r updateChannelRequest) Validate() []FieldError {
	var fes []FieldError
	if r.DisplayName == nil && r.Description == nil && r.Support == nil && r.ActivitypubEnabled == nil && r.AtprotoEnabled == nil {
		fes = append(fes, FieldError{Field: "display_name", Message: "at least one of display_name, description, support, activitypub_enabled, atproto_enabled is required"})
		return fes
	}
	if r.DisplayName != nil {
		switch n := len(strings.TrimSpace(*r.DisplayName)); {
		case n == 0:
			fes = append(fes, FieldError{Field: "display_name", Message: "must not be blank"})
		case n > 50:
			fes = append(fes, FieldError{Field: "display_name", Message: "must be at most 50 characters"})
		}
	}
	if r.Description != nil && len(*r.Description) > 1000 {
		fes = append(fes, FieldError{Field: "description", Message: "must be at most 1000 characters"})
	}
	if r.Support != nil && utf8.RuneCountInString(*r.Support) > video.MaxSupportLen {
		fes = append(fes, FieldError{Field: "support", Message: "must be at most 1000 characters"})
	}
	return fes
}

// handleUpdateChannel updates a channel owned by the authenticated user.
func (s *Server) handleUpdateChannel(c *echo.Context) error {
	userID, _, err := mustPrincipal(c)
	if err != nil {
		return err
	}
	var in updateChannelRequest
	if err := bindAndValidate(c, &in); err != nil {
		return err
	}
	ctx := c.Request().Context()
	ch, err := s.channelsvc.Update(ctx, userID, c.Param("handle"), channel.UpdateInput{
		DisplayName:        in.DisplayName,
		Description:        in.Description,
		Support:            in.Support,
		ActivitypubEnabled: in.ActivitypubEnabled,
		AtprotoEnabled:     in.AtprotoEnabled,
	})
	if err != nil {
		return channelError(err)
	}
	// Search: refresh the denormalized channel fields on its docs (search-service
	// W4). Best-effort.
	s.searchEvents.EnqueueChannelUpsert(ctx, ch.ID, ch.Handle, ch.DisplayName, ch.OwnerID)
	count, err := s.channelsvc.FollowerCount(ctx, ch.ID)
	if err != nil {
		return err
	}
	view := s.channelViewFor(ctx, ch, count)
	view.AtprotoActive = s.atprotoActive(ctx, ch)
	return c.JSON(http.StatusOK, view)
}

// handleDeleteChannel deletes a channel owned by the authenticated user.
func (s *Server) handleDeleteChannel(c *echo.Context) error {
	userID, _, err := mustPrincipal(c)
	if err != nil {
		return err
	}
	ctx := c.Request().Context()
	// Resolve the id before deletion so the search suppression targets it.
	var chID uuid.UUID
	if ch, gerr := s.channelsvc.GetByHandle(ctx, c.Param("handle")); gerr == nil {
		chID = ch.ID
	}
	// A channel delete cascades every one of its videos away at the DATABASE
	// (0006 ON DELETE CASCADE) without ever visiting the per-video delete
	// handler — so their edge copies must be snapshotted here, before the rows
	// that name them disappear (media_purge.go). Gated on the CDN being
	// configured: a default install pays zero extra reads for this. The
	// snapshot self-fences to public+published per video, so a channel of
	// drafts and private videos enumerates ids and collects nothing.
	type videoPurge struct {
		id   uuid.UUID
		snap edgePurgeSnapshot
	}
	var purges []videoPurge
	if chID != uuid.Nil && s.cdnConfigured() && s.videosvc != nil {
		if ids, verr := s.videosvc.VideoIDsByChannel(ctx, chID); verr != nil {
			// Best-effort like every purge: the delete must not fail, but a
			// listing failure means edge copies knowingly survive — say so.
			// (No keys or URLs in the log, as everywhere in the purge seam.)
			s.logger.WarnContext(ctx, "cdn purge skipped: could not enumerate the channel's videos before deletion",
				"channel_id", chID.String())
		} else {
			for _, vid := range ids {
				if snap := s.videoEdgePurgeSnapshot(ctx, vid); !snap.empty() {
					purges = append(purges, videoPurge{id: vid, snap: snap})
				}
			}
		}
	}
	// The channel's avatar/banner cascade with it too (0040 ON DELETE CASCADE),
	// at stable identity keys the edge may hold — snapshot them alongside the
	// videos (the helpers self-gate on the CDN and the image service).
	imageKinds := [...]string{profileimage.KindAvatar, profileimage.KindBanner}
	var imagePaths [len(imageKinds)]string
	if chID != uuid.Nil {
		for i, kind := range imageKinds {
			imagePaths[i] = s.channelImageEdgePath(ctx, chID, c.Param("handle"), kind)
		}
	}
	if err := s.channelsvc.Delete(ctx, userID, c.Param("handle")); err != nil {
		return channelError(err)
	}
	s.audit(c, observability.ActionChannelDelete, observability.ResultSuccess, userID.String(), c.Param("handle"))
	// Search: suppress the channel's docs (search-service W4). Best-effort.
	if chID != uuid.Nil {
		s.searchEvents.EnqueueChannelDelete(ctx, chID)
	}
	// After the delete commits, exactly like the per-video handler: detached,
	// best-effort, capped per video (media_purge.go).
	for _, p := range purges {
		s.purgeVideoEdgeCopies(ctx, p.id, p.snap)
	}
	for i, kind := range imageKinds {
		s.purgeEdgePath(ctx, kind, chID, imagePaths[i])
	}
	return c.NoContent(http.StatusNoContent)
}

// channelError maps channel service sentinels to HTTP error envelopes.
func channelError(err error) error {
	switch {
	case errors.Is(err, channel.ErrNotFound):
		return echo.NewHTTPError(http.StatusNotFound, "channel not found")
	case errors.Is(err, channel.ErrForbidden):
		return echo.NewHTTPError(http.StatusForbidden, "you do not own this channel")
	case errors.Is(err, channel.ErrHandleReserved):
		return &HandleReservedError{}
	case errors.Is(err, channel.ErrConflict):
		return echo.NewHTTPError(http.StatusConflict, "channel handle already taken")
	default:
		return err
	}
}

// handleGetChannel returns a channel by its public handle. No auth required.
func (s *Server) handleGetChannel(c *echo.Context) error {
	ctx := c.Request().Context()
	handle := c.Param("handle")
	ch, err := s.channelsvc.GetByHandle(ctx, handle)
	if err != nil {
		if errors.Is(err, channel.ErrNotFound) {
			// Migration 0142's HUMAN promise. A channel renamed out of a
			// namespace collision keeps answering at its old handle for a year:
			// links, bookmarks and anything a person wrote down still land on
			// the channel instead of on a 404 that says nothing. 301 rather
			// than 302 because the rename is permanent — only the courtesy
			// expires. The FEDERATED half of the same alias is a different
			// promise with a different lifetime and lives on the actor route,
			// where it is deliberately not bounded by expires_at.
			if to, ok := s.channelsvc.RenamedHandleRedirect(ctx, handle); ok {
				return c.Redirect(http.StatusMovedPermanently, "/api/v1/channels/"+url.PathEscape(to))
			}
			return echo.NewHTTPError(http.StatusNotFound, "channel not found")
		}
		return err
	}
	count, err := s.channelsvc.FollowerCount(ctx, ch.ID)
	if err != nil {
		return err
	}
	view := s.channelViewFor(ctx, ch, count)
	view.AtprotoActive = s.atprotoActive(ctx, ch)
	// Behind optionalAuth: a signed-in caller also learns their own relationship
	// with the channel (follow state + bell), which is what lets the channel page
	// paint the Follow button and the bell in their real state without a second
	// request. Anonymous callers get the unchanged public projection.
	if userID, _, ok := principalFromContext(c); ok {
		following, setting, ferr := s.channelsvc.FollowState(ctx, userID, ch.ID)
		if ferr != nil {
			return ferr
		}
		view.IsFollowing = &following
		if following {
			view.NotificationSetting = setting
		}
	}
	return c.JSON(http.StatusOK, view)
}

// atprotoActive computes a channel's effective ATProto distribution status for
// the studio Distribution surface: the instance ATProto extension is on, the
// channel opted in (atproto_enabled), AND the channel owner has a linked
// Bluesky account. Returns nil — omitting the field — when the ATProto
// extension is not wired/enabled on this instance (the studio hides the row).
func (s *Server) atprotoActive(ctx context.Context, ch sqlcgen.Channel) *bool {
	owner := s.atprotoActiveForOwner(ctx, ch.OwnerID)
	if owner == nil {
		return nil
	}
	active := *owner && ch.AtprotoEnabled
	return &active
}

// atprotoActiveForOwner reports whether ATProto cross-posting is live for the
// given owner: extension enabled on the instance AND the owner has a linked
// Bluesky account. Returns nil when the extension is not wired/enabled (the
// atproto_active field is then omitted). Callers combine it with a channel's
// own atproto_enabled flag.
func (s *Server) atprotoActiveForOwner(ctx context.Context, ownerID uuid.UUID) *bool {
	if s.atprotosvc == nil || !s.atprotosvc.Enabled() {
		return nil
	}
	linked := false
	if _, err := s.atprotosvc.Status(ctx, ownerID); err == nil {
		linked = true
	}
	return &linked
}

// handleFollowChannel makes the authenticated user follow a channel. Idempotent.
func (s *Server) handleFollowChannel(c *echo.Context) error {
	userID, _, err := mustPrincipal(c)
	if err != nil {
		return err
	}
	ctx := c.Request().Context()
	ch, created, err := s.channelsvc.Follow(ctx, userID, c.Param("handle"))
	if err != nil {
		return channelError(err)
	}
	// Notify the channel owner of a genuinely new follow (best-effort: never the
	// caller's concern; skipped when no notifier is wired or you follow your own).
	if created && s.notifsvc != nil {
		if nerr := s.notifsvc.NotifyFollow(ctx, userID, ch.ID); nerr != nil {
			s.logger.WarnContext(ctx, "notify follow failed", "error", nerr, "channel_id", ch.ID)
		}
	}
	return c.NoContent(http.StatusNoContent)
}

// handleSetFollowNotifications sets the authenticated caller's notification bell
// for a channel they follow: "all" (told about every new public video) or "none"
// (subscription kept, notifications muted). 404 when the handle is unknown OR the
// caller does not follow it — the bell is part of a subscription, so there is
// nothing to set otherwise, and the two cases are deliberately indistinguishable.
// 422 for an unsupported mode.
func (s *Server) handleSetFollowNotifications(c *echo.Context) error {
	userID, _, err := mustPrincipal(c)
	if err != nil {
		return err
	}
	var in setFollowNotificationsRequest
	if err := c.Bind(&in); err != nil {
		return echo.NewHTTPError(http.StatusBadRequest, "invalid request body")
	}
	err = s.channelsvc.SetFollowNotification(c.Request().Context(), userID, c.Param("handle"), in.NotificationSetting)
	if err != nil {
		if errors.Is(err, channel.ErrInvalidNotificationSetting) {
			return echo.NewHTTPError(http.StatusUnprocessableEntity,
				`notification_setting must be "all" or "none"`)
		}
		return channelError(err)
	}
	return c.JSON(http.StatusOK, followNotificationsResponse(in))
}

// handleUnfollowChannel removes the authenticated user's follow. Idempotent.
func (s *Server) handleUnfollowChannel(c *echo.Context) error {
	userID, _, err := mustPrincipal(c)
	if err != nil {
		return err
	}
	if err := s.channelsvc.Unfollow(c.Request().Context(), userID, c.Param("handle")); err != nil {
		return channelError(err)
	}
	return c.NoContent(http.StatusNoContent)
}
