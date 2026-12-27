package httpapi

import (
	"context"
	"crypto/subtle"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/labstack/echo/v5"

	"github.com/vidra/vidra-core/internal/live"
)

const maxLiveTitleLen = 200

// maxLiveScheduleHorizon bounds how far ahead a live may be announced. A year is
// "sane" for a creator planning a premiere and short enough that a typo'd year
// (2062) is caught instead of publishing a countdown nobody will ever see.
const maxLiveScheduleHorizon = 366 * 24 * time.Hour

// validateLiveSchedule checks a planned start: nil (unscheduled) is always fine;
// otherwise it must be strictly in the future and within the horizon. The time
// is only ANNOUNCED — nothing ever starts a stream because of it.
func validateLiveSchedule(at *time.Time, now time.Time) []FieldError {
	if at == nil {
		return nil
	}
	if !at.After(now) {
		return []FieldError{{Field: "scheduled_start_at", Message: "must be in the future"}}
	}
	if at.After(now.Add(maxLiveScheduleHorizon)) {
		return []FieldError{{Field: "scheduled_start_at", Message: "must be within one year from now"}}
	}
	return nil
}

// createLiveStreamRequest is the POST /channels/{handle}/live body.
// ReplayEnabled is a pointer so an omitted field is distinguishable from an
// explicit false: when omitted, the handler seeds the instance default
// (live_default_save_replay, config-parity W11).
type createLiveStreamRequest struct {
	Title         string `json:"title"`
	Description   string `json:"description"`
	Privacy       string `json:"privacy"`
	Permanent     bool   `json:"permanent"`
	ReplayEnabled *bool  `json:"replay_enabled"`
	// ScheduledStartAt is the optional planned start (RFC 3339). Announcement
	// only; validated in the handler against the clock.
	ScheduledStartAt *time.Time `json:"scheduled_start_at"`
}

func (r createLiveStreamRequest) Validate() []FieldError {
	return validateLiveFields(r.Title, r.Privacy)
}

// validateLiveFields is the shared create/edit validation for a live stream's
// title and privacy.
func validateLiveFields(title, privacy string) []FieldError {
	var errs []FieldError
	if strings.TrimSpace(title) == "" {
		errs = append(errs, FieldError{Field: "title", Message: "is required"})
	} else if len(title) > maxLiveTitleLen {
		errs = append(errs, FieldError{Field: "title", Message: "must be at most 200 characters"})
	}
	switch privacy {
	case "", "public", "unlisted", "private":
	default:
		errs = append(errs, FieldError{Field: "privacy", Message: "must be public, unlisted, or private"})
	}
	return errs
}

// updateLiveStreamRequest is the PATCH /live/{id} body — the editable metadata of
// an existing live stream (never the key or live state).
type updateLiveStreamRequest struct {
	Title         string `json:"title"`
	Description   string `json:"description"`
	Privacy       string `json:"privacy"`
	Permanent     bool   `json:"permanent"`
	ReplayEnabled bool   `json:"replay_enabled"`
	// ScheduledStartAt REPLACES the planned start, like every other field of
	// this full-replace body: omitted or null clears it.
	ScheduledStartAt *time.Time `json:"scheduled_start_at"`
}

func (r updateLiveStreamRequest) Validate() []FieldError {
	return validateLiveFields(r.Title, r.Privacy)
}

// liveStreamView is the public projection of a live stream. The stream key is
// NEVER included here — it is returned only by create/regenerate.
type liveStreamView struct {
	ID            string     `json:"id"`
	ChannelID     string     `json:"channel_id"`
	Title         string     `json:"title"`
	Description   string     `json:"description"`
	Privacy       string     `json:"privacy"`
	State         string     `json:"state"`
	Permanent     bool       `json:"permanent"`
	ReplayEnabled bool       `json:"replay_enabled"`
	StartedAt     *time.Time `json:"started_at,omitempty"`
	// ScheduledStartAt is the planned start, present only while the stream is
	// not live (going live consumes it). Announcement metadata, public to
	// whoever may already read this stream.
	ScheduledStartAt   *time.Time `json:"scheduled_start_at,omitempty"`
	CreatedAt          time.Time  `json:"created_at"`
	UpdatedAt          time.Time  `json:"updated_at"`
	ChannelHandle      string     `json:"channel_handle,omitempty"`
	ChannelDisplayName string     `json:"channel_display_name,omitempty"`
	// HLSURL is the live playlist path, present only while the stream is live and
	// a media server (LIVE_HLS_ROOT) is configured to serve it.
	HLSURL string `json:"hls_url,omitempty"`
	// ViewerCount is how many distinct viewers fetched this stream's live
	// playlist in the last rolling window (internal/live/viewers.go).
	//
	// A POINTER, and omitted when nil, because "nobody is watching" and "this
	// instance cannot tell" are different statements and a creator mid-broadcast
	// must not be shown a confident 0 for the second one. It is nil for a stream
	// that is not live, and on an instance with no Redis.
	ViewerCount *int64 `json:"viewer_count,omitempty"`
	// Termination describes a broadcast that a PERSON ended (migration 0141).
	// Present only for a viewer entitled to read it — the creator, a channel
	// content manager, or staff — never on the public projection.
	Termination *liveTerminationView `json:"termination,omitempty"`
}

// liveTerminationView is the creator-facing answer to "why did my stream stop".
//
// Before this a terminated stream was indistinguishable from one whose publisher
// dropped off: the row simply read `ended`. The code is what the UI turns into a
// sentence; Reason is the moderator's own words, and is absent when they left
// none. ByModerator separates a takedown from the creator's own End stream,
// which stores a timestamp and nothing else.
type liveTerminationView struct {
	TerminatedAt time.Time `json:"terminated_at"`
	ByModerator  bool      `json:"by_moderator"`
	ReasonCode   string    `json:"reason_code,omitempty"`
	Reason       string    `json:"reason,omitempty"`
}

// newLiveStreamView projects a stream. The request is passed because two of the
// fields depend on WHO is asking (the termination reason) or on a lookup (the
// viewer count), not only on the row.
func (s *Server) newLiveStreamView(c *echo.Context, st live.Stream) liveStreamView {
	v := liveStreamView{
		ID: st.ID.String(), ChannelID: st.ChannelID.String(), Title: st.Title,
		Description: st.Description, Privacy: st.Privacy, State: st.State, Permanent: st.Permanent,
		ReplayEnabled: st.ReplayEnabled, StartedAt: st.StartedAt, ScheduledStartAt: st.ScheduledStartAt,
		CreatedAt: st.CreatedAt, UpdatedAt: st.UpdatedAt,
		ChannelHandle: st.ChannelHandle, ChannelDisplayName: st.ChannelDisplayName,
	}
	if st.State == live.StateLive && s.cfg.LiveHLSRoot != "" {
		v.HLSURL = liveHLSMasterURL(st.ID)
		if n, ok := s.livesvc.Viewers().Count(c.Request().Context(), st.ID); ok {
			v.ViewerCount = &n
		}
	}
	if s.mayReadLiveTermination(c, st) {
		v.Termination = newLiveTerminationView(st)
	}
	return v
}

// newLiveTerminationView renders the termination block, or nil when the stream
// simply is not terminated.
func newLiveTerminationView(st live.Stream) *liveTerminationView {
	if !st.Terminated() {
		return nil
	}
	return &liveTerminationView{
		TerminatedAt: *st.TerminatedAt,
		ByModerator:  st.TerminatedByModerator(),
		ReasonCode:   st.TerminationReasonCode,
		Reason:       st.TerminationReason,
	}
}

// mayReadLiveTermination decides who is told that a stream was ended by a
// person, and why.
//
// The creator and their channel's content managers, because the whole point is
// that the person it was aimed at finds out (the loop A16 closed for a blocked
// video, which was invisible to its own creator). Staff, because they act on it.
// NOT the public: a takedown notice on a public page is a punishment nobody
// ruled on, and the moderator's free text is written for the creator, not for an
// audience.
//
// canManageChannelContent is only consulted for a caller who is not already the
// owner or staff, so an anonymous read costs no query at all.
func (s *Server) mayReadLiveTermination(c *echo.Context, st live.Stream) bool {
	if !st.Terminated() {
		return false
	}
	userID, role, ok := principalFromContext(c)
	if !ok {
		return false
	}
	if userID == st.OwnerID || isStaff(role) {
		return true
	}
	return s.canManageChannelContent(c.Request().Context(), userID, st.ChannelID)
}

// Public "Live now" listing pagination bounds (mirrors the video-feed convention).
const (
	defaultLivePublicLimit = 30
	maxLivePublicLimit     = 100
)

// liveStreamCardView is one entry of the public "Live now" listing — the minimal,
// truthful projection of a currently-live PUBLIC stream for a discovery rail. It
// deliberately omits fields the rail cannot honestly use: no privacy/state (every
// entry is public+live) and no stream key. It DOES carry a concurrent-viewer
// count now that one exists (internal/live/viewers.go), omitted rather than
// zeroed on an instance that cannot measure it. is_live is
// always true here (this is the card contract that can cheaply carry it; the video
// feed card intentionally does NOT, since live streams are a disjoint table from
// videos). A thumbnail/preview is omitted because live streams have no
// server-generated poster yet.
type liveStreamCardView struct {
	ID                 string     `json:"id"`
	Title              string     `json:"title"`
	Description        string     `json:"description,omitempty"`
	ChannelHandle      string     `json:"channel_handle"`
	ChannelDisplayName string     `json:"channel_display_name"`
	StartedAt          *time.Time `json:"started_at,omitempty"`
	IsLive             bool       `json:"is_live"`
	// HLSURL is the live playlist path, present only when a media server
	// (LIVE_HLS_ROOT) is configured to serve it (every listed stream is live).
	HLSURL string `json:"hls_url,omitempty"`
	// ViewerCount is the concurrent-viewer count. Nil (omitted) when this
	// instance cannot tell — see liveStreamView.ViewerCount for why that is not
	// rendered as 0.
	ViewerCount *int64 `json:"viewer_count,omitempty"`
}

// liveStreamPublicListResponse is the public "Live now" listing envelope.
type liveStreamPublicListResponse struct {
	LiveStreams []liveStreamCardView `json:"live_streams"`
	pageMeta
}

// handleListLivePublicStreams lists the currently-live PUBLIC streams across all
// channels for the home "Live now" rail, most-recently-started first. Public (no
// auth required); unlisted/private and offline/ended streams never appear. Never
// returns a stream key. This is a read surface: like the sibling public detail
// GET /live/{id}, it is NOT gated on the live feature toggle (that gate guards
// creation/ingest) — when live is disabled there are simply no live streams to
// list.
//
// It is behind optionalAuth so it can be filtered FOR the caller: a stream owner
// the viewer has muted or blocked drops out, the same per-viewer clause the
// feed, search, subscriptions and the channel page carry (A16 ruling).
// principalFromContext reports (uuid.Nil, false) for an anonymous caller, which
// passes a NULL viewer to the query and changes nothing for them.
func (s *Server) handleListLivePublicStreams(c *echo.Context) error {
	page := parsePage(c, defaultLivePublicLimit, maxLivePublicLimit)
	viewerID, _, viewerAuthed := principalFromContext(c)
	cards, total, err := s.livesvc.ListLivePublic(c.Request().Context(), viewerID, viewerAuthed, page.Limit, page.Offset)
	if err != nil {
		return err
	}
	views := make([]liveStreamCardView, 0, len(cards))
	for _, cd := range cards {
		v := liveStreamCardView{
			ID: cd.ID.String(), Title: cd.Title, Description: cd.Description,
			ChannelHandle: cd.ChannelHandle, ChannelDisplayName: cd.ChannelDisplayName,
			StartedAt: cd.StartedAt, IsLive: true,
		}
		if s.cfg.LiveHLSRoot != "" {
			v.HLSURL = liveHLSMasterURL(cd.ID)
		}
		if n, ok := s.livesvc.Viewers().Count(c.Request().Context(), cd.ID); ok {
			v.ViewerCount = &n
		}
		views = append(views, v)
	}
	return c.JSON(http.StatusOK, liveStreamPublicListResponse{LiveStreams: views, pageMeta: page.meta(total)})
}

// liveUpcomingCardView is one entry of the public "Upcoming" listing.
type liveUpcomingCardView struct {
	ID                 string    `json:"id"`
	Title              string    `json:"title"`
	Description        string    `json:"description,omitempty"`
	ChannelHandle      string    `json:"channel_handle"`
	ChannelDisplayName string    `json:"channel_display_name"`
	ScheduledStartAt   time.Time `json:"scheduled_start_at"`
}

type liveUpcomingListResponse struct {
	LiveStreams []liveUpcomingCardView `json:"live_streams"`
	pageMeta
}

// handleListUpcomingLiveStreams lists PUBLIC, not-yet-live streams that carry a
// planned start, soonest first; ?channel=<handle> narrows it to one channel for
// the channel page. Public read (optionalAuth) with the "Live now" rail's
// visibility: unlisted/private never appear and a muted or blocked owner drops
// out for the muter. Like its sibling it is not gated on the live toggle.
func (s *Server) handleListUpcomingLiveStreams(c *echo.Context) error {
	page := parsePage(c, defaultLivePublicLimit, maxLivePublicLimit)
	// With live switched off an announcement is a promise nobody can keep, so the
	// list is empty rather than 403 (it is a public read, like "Live now").
	if !s.liveEnabled() {
		return c.JSON(http.StatusOK, liveUpcomingListResponse{LiveStreams: []liveUpcomingCardView{}, pageMeta: page.meta(0)})
	}
	viewerID, _, viewerAuthed := principalFromContext(c)
	cards, total, err := s.livesvc.ListUpcoming(c.Request().Context(), viewerID, viewerAuthed,
		strings.TrimSpace(c.QueryParam("channel")), page.Limit, page.Offset)
	if err != nil {
		return err
	}
	views := make([]liveUpcomingCardView, 0, len(cards))
	for _, cd := range cards {
		views = append(views, liveUpcomingCardView{
			ID: cd.ID.String(), Title: cd.Title, Description: cd.Description,
			ChannelHandle: cd.ChannelHandle, ChannelDisplayName: cd.ChannelDisplayName,
			ScheduledStartAt: cd.ScheduledStartAt,
		})
	}
	return c.JSON(http.StatusOK, liveUpcomingListResponse{LiveStreams: views, pageMeta: page.meta(total)})
}

// liveStreamKeyView carries the raw stream key + ingest URL, returned only on
// create and key regeneration (the key is shown exactly once).
type liveStreamKeyView struct {
	StreamKey string `json:"stream_key"`
	RTMPURL   string `json:"rtmp_url,omitempty"`
	// RTMPSURL is the TLS ingest URL, present only when LIVE_RTMPS_URL is set.
	RTMPSURL string `json:"rtmps_url,omitempty"`
}

type createLiveStreamResponse struct {
	LiveStream liveStreamView `json:"live_stream"`
	StreamKey  string         `json:"stream_key"`
	RTMPURL    string         `json:"rtmp_url,omitempty"`
	RTMPSURL   string         `json:"rtmps_url,omitempty"`
}

type liveStreamListResponse struct {
	LiveStreams []liveStreamView `json:"live_streams"`
	pageMeta
}

// handleCreateLiveStream creates a live stream for a channel the caller owns and
// returns it plus the stream key (once) and the RTMP ingest URL. Behind
// requireAuth; non-owner channel → 403, unknown channel → 404.
func (s *Server) handleCreateLiveStream(c *echo.Context) error {
	userID, _, err := mustPrincipal(c)
	if err != nil {
		return err
	}
	// Two gates, in the house order: the runtime admin SETTING answers 403
	// feature_disabled, and a deployment whose ingest plane is missing (setting
	// on, LIVE_RTMP_URL empty) answers 503 live_not_configured. Before the
	// second gate this returned 201 with a stream key and no rtmp_url — the
	// creator got a credential and nowhere to publish it.
	if !s.liveEnabled() {
		return &FeatureDisabledError{Feature: "live"}
	}
	if !s.liveIngestConfigured() {
		return &LiveNotConfiguredError{}
	}
	var in createLiveStreamRequest
	if err := bindAndValidate(c, &in); err != nil {
		return err
	}
	if fields := validateLiveSchedule(in.ScheduledStartAt, time.Now()); len(fields) > 0 {
		return &ValidationError{Fields: fields}
	}
	ctx := c.Request().Context()
	ch, err := s.channelsvc.GetByHandle(ctx, c.Param("handle"))
	if err != nil {
		return channelError(err)
	}
	// Owner OR editor collaborator (migration 0097) may run the channel's streams.
	if !s.canManageChannelContent(ctx, userID, ch.ID) {
		return echo.NewHTTPError(http.StatusForbidden, "you do not manage this channel")
	}
	// An omitted replay_enabled is seeded from live_default_save_replay
	// (config-parity W11); an explicit client value always wins. The default
	// is a no-op while live_allow_replay is off (PT parity) — no replay would
	// be produced anyway, so a stream created then must not carry a dormant
	// opt-in the owner never asked for.
	replayEnabled := s.liveDefaultSaveReplay()
	if in.ReplayEnabled != nil {
		replayEnabled = *in.ReplayEnabled
	}
	stream, key, err := s.livesvc.Create(ctx, ch.ID, live.CreateInput{
		Title:            strings.TrimSpace(in.Title),
		Description:      strings.TrimSpace(in.Description),
		Privacy:          in.Privacy,
		Permanent:        in.Permanent,
		ReplayEnabled:    replayEnabled,
		ScheduledStartAt: in.ScheduledStartAt,
	})
	if err != nil {
		return err
	}
	return c.JSON(http.StatusCreated, createLiveStreamResponse{
		LiveStream: s.newLiveStreamView(c, stream),
		StreamKey:  key,
		RTMPURL:    s.cfg.LiveRTMPURL,
		RTMPSURL:   s.cfg.LiveRTMPSURL,
	})
}

// handleUpdateLiveStream edits a live stream the caller owns (title, description,
// privacy, permanent, replay_enabled). Behind requireAuth; a non-owner or unknown
// id is 404 (existence is not leaked). It never rotates the key or changes the
// live state.
func (s *Server) handleUpdateLiveStream(c *echo.Context) error {
	userID, _, err := mustPrincipal(c)
	if err != nil {
		return err
	}
	id, err := pathUUID(c, "id", "live stream not found")
	if err != nil {
		return err
	}
	var in updateLiveStreamRequest
	if err := bindAndValidate(c, &in); err != nil {
		return err
	}
	ctx := c.Request().Context()
	stream, err := s.livesvc.Get(ctx, id)
	if err != nil || (stream.OwnerID != userID && !s.canManageChannelContent(ctx, userID, stream.ChannelID)) {
		return echo.NewHTTPError(http.StatusNotFound, "live stream not found")
	}
	// A schedule the client merely echoes back unchanged is not re-validated:
	// the full-replace body means an edit of the TITLE resends the old planned
	// start, and that must not start failing 422 the moment the time passes.
	// Anything new or changed is held to the future/horizon rule, and a stream
	// that is already on air cannot be announced.
	if in.ScheduledStartAt != nil && !(stream.ScheduledStartAt != nil && stream.ScheduledStartAt.Equal(*in.ScheduledStartAt)) {
		fields := validateLiveSchedule(in.ScheduledStartAt, time.Now())
		if len(fields) == 0 && stream.State == live.StateLive {
			fields = []FieldError{{Field: "scheduled_start_at", Message: "cannot be set while the stream is live"}}
		}
		if len(fields) > 0 {
			return &ValidationError{Fields: fields}
		}
	}
	updated, err := s.livesvc.Update(ctx, id, live.UpdateInput{
		Title:            strings.TrimSpace(in.Title),
		Description:      strings.TrimSpace(in.Description),
		Privacy:          in.Privacy,
		Permanent:        in.Permanent,
		ReplayEnabled:    in.ReplayEnabled,
		ScheduledStartAt: in.ScheduledStartAt,
	})
	if err != nil {
		return echo.NewHTTPError(http.StatusNotFound, "live stream not found")
	}
	return c.JSON(http.StatusOK, s.newLiveStreamView(c, updated))
}

// handleListLiveStreams lists the caller's live streams for a channel they own.
// Behind requireAuth; non-owner → 403, unknown channel → 404. No stream keys.
func (s *Server) handleListLiveStreams(c *echo.Context) error {
	userID, _, err := mustPrincipal(c)
	if err != nil {
		return err
	}
	ctx := c.Request().Context()
	ch, err := s.channelsvc.GetByHandle(ctx, c.Param("handle"))
	if err != nil {
		return channelError(err)
	}
	// Owner OR editor collaborator (migration 0097).
	if !s.canManageChannelContent(ctx, userID, ch.ID) {
		return echo.NewHTTPError(http.StatusForbidden, "you do not manage this channel")
	}
	page := parsePage(c, defaultVideoFeedLimit, maxVideoFeedLimit)
	streams, total, err := s.livesvc.ListByChannel(ctx, ch.ID, page.Limit32(), page.Offset32())
	if err != nil {
		return err
	}
	views := make([]liveStreamView, 0, len(streams))
	for _, st := range streams {
		views = append(views, s.newLiveStreamView(c, st))
	}
	return c.JSON(http.StatusOK, liveStreamListResponse{LiveStreams: views, pageMeta: page.meta(total)})
}

// handleGetLiveStream returns a live stream's public metadata. Behind
// optionalAuth: a private stream is visible only to its channel owner (else 404,
// so its existence is not leaked). Never returns the stream key.
func (s *Server) handleGetLiveStream(c *echo.Context) error {
	id, err := pathUUID(c, "id", "live stream not found")
	if err != nil {
		return err
	}
	stream, err := s.livesvc.Get(c.Request().Context(), id)
	if err != nil || ownerHidden(c, stream.OwnerHidden, stream.OwnerID) {
		return echo.NewHTTPError(http.StatusNotFound, "live stream not found")
	}
	if stream.Privacy == "private" {
		userID, _, ok := principalFromContext(c)
		if !ok || (userID != stream.OwnerID && !s.canManageChannelContent(c.Request().Context(), userID, stream.ChannelID)) {
			return echo.NewHTTPError(http.StatusNotFound, "live stream not found")
		}
	}
	return c.JSON(http.StatusOK, s.newLiveStreamView(c, stream))
}

// handleRegenerateLiveStreamKey rotates a live stream's key and returns the new
// one (once). Behind requireAuth; non-owner/unknown → 404 (existence not leaked).
func (s *Server) handleRegenerateLiveStreamKey(c *echo.Context) error {
	userID, _, err := mustPrincipal(c)
	if err != nil {
		return err
	}
	id, err := pathUUID(c, "id", "live stream not found")
	if err != nil {
		return err
	}
	ctx := c.Request().Context()
	stream, err := s.livesvc.Get(ctx, id)
	if err != nil || (stream.OwnerID != userID && !s.canManageChannelContent(ctx, userID, stream.ChannelID)) {
		return echo.NewHTTPError(http.StatusNotFound, "live stream not found")
	}
	key, err := s.livesvc.RegenerateKey(ctx, id)
	if err != nil {
		return err
	}
	return c.JSON(http.StatusOK, liveStreamKeyView{StreamKey: key, RTMPURL: s.cfg.LiveRTMPURL, RTMPSURL: s.cfg.LiveRTMPSURL})
}

// liveIngestRequest is the JSON body of the internal RTMP ingest hooks — the
// media server (or a harness) presents the raw stream key of the publisher.
type liveIngestRequest struct {
	StreamKey string `json:"stream_key"`
}

const ingestSecretHeader = "X-Ingest-Secret"

// ingestAuthorized gates the ingest hooks: they are disabled (404) unless an
// ingest secret is configured, and require the media server to present it
// (constant-time compared). Returns an *echo.HTTPError to send, or nil to proceed.
func (s *Server) ingestAuthorized(c *echo.Context) *echo.HTTPError {
	if s.cfg.LiveIngestSecret == "" {
		return echo.NewHTTPError(http.StatusNotFound, "live ingest is not enabled")
	}
	presented := c.Request().Header.Get(ingestSecretHeader)
	if subtle.ConstantTimeCompare([]byte(presented), []byte(s.cfg.LiveIngestSecret)) != 1 {
		return echo.NewHTTPError(http.StatusUnauthorized, "invalid ingest secret")
	}
	return nil
}

// ingestIdentity extracts the publisher identity the media server presents. It
// accepts BOTH the nginx-rtmp callback form (application/x-www-form-urlencoded
// with a `name` field) and a JSON `{stream_key}` body (curl/harness). At publish
// time `name` is the raw stream key; after the on-publish redirect renames the
// session it is the stream ID (see handleLiveIngestStart). isForm reports whether
// the request is the nginx-rtmp form callback (which expects a redirect rename).
func ingestIdentity(c *echo.Context) (ident string, isForm bool) {
	if v := strings.TrimSpace(c.FormValue("name")); v != "" {
		return v, true
	}
	var in liveIngestRequest
	_ = c.Bind(&in)
	return strings.TrimSpace(in.StreamKey), false
}

// handleLiveIngestStart is the RTMP ingest "on-publish" hook: the media server
// posts the publisher's stream key; a matching stream is flipped to live (allow
// the publish). Authenticated by the ingest shared secret, NOT a user token. An
// unknown/invalid key is 404 (deny). Not enabled (404) without LIVE_INGEST_SECRET.
//
// For the nginx-rtmp form callback the response is a 302 redirect whose last path
// segment is the stream ID: nginx-rtmp renames the RTMP session to that name, so
// every downstream path (HLS segments, the recording) is keyed by the stream ID
// and the raw stream key never touches the filesystem. A JSON caller (harness)
// gets a 200 with the resolved id instead.
func (s *Server) handleLiveIngestStart(c *echo.Context) error {
	if err := s.ingestAuthorized(c); err != nil {
		return err
	}
	ident, isForm := ingestIdentity(c)
	if ident == "" {
		return echo.NewHTTPError(http.StatusBadRequest, "stream_key is required")
	}
	id, needsRename, err := s.livesvc.StartByIdentity(c.Request().Context(), ident)
	if errors.Is(err, live.ErrInstanceLiveLimit) || errors.Is(err, live.ErrUserLiveLimit) || errors.Is(err, live.ErrOwnerBlocked) {
		// Policy refusals of an otherwise well-formed publish: the
		// simultaneous-live caps (config-parity W11) and a deactivated owner
		// (the A16 account block, which nothing else on this path can see —
		// there is no session here, only a stream key). nginx-rtmp treats any
		// non-2xx/3xx on_publish response as a deny, so a 403 closes the
		// publisher's session; the JSON body serves harness/log diagnostics.
		msg := "instance simultaneous-live limit reached"
		switch {
		case errors.Is(err, live.ErrUserLiveLimit):
			msg = "user simultaneous-live limit reached"
		case errors.Is(err, live.ErrOwnerBlocked):
			msg = "stream owner is blocked"
		}
		return echo.NewHTTPError(http.StatusForbidden, msg)
	}
	if err != nil {
		return echo.NewHTTPError(http.StatusNotFound, "no live stream for that key")
	}
	if isForm && needsRename {
		// Rename the nginx-rtmp session to the stream ID, so every downstream
		// path (HLS segments, the recording) is keyed by the id and the raw key
		// never touches the filesystem. A post-rename re-invocation
		// (needsRename=false) is allowed without redirecting again, so the
		// module does not loop.
		//
		// The Location is the BARE id and must stay that way. nginx-rtmp-module
		// branches on the header value itself in
		// ngx_rtmp_notify_publish_handle: a value that does not start with
		// "rtmp://" becomes the session's new name, while one that does is
		// treated as a PUSH RELAY target and the session keeps its ORIGINAL
		// name. This used to send "rtmp://localhost/live/<id>", so the module
		// renamed nothing, tried to dial itself ("relay: no address"), and wrote
		// every segment and every recording under the raw stream key — which the
		// api, serving "<id>.m3u8", then 404d for the whole broadcast (A26).
		return c.Redirect(http.StatusFound, id.String())
	}
	if isForm {
		return c.NoContent(http.StatusOK) // allow the (already-renamed) publish
	}
	return c.JSON(http.StatusOK, map[string]string{"id": id.String(), "state": live.StateLive})
}

// handleLiveIngestStop is the RTMP "on-publish-done" hook: the stream identified
// by the key (harness/pre-rename) or the stream ID (media server, post-rename)
// returns to offline (permanent) or ended (one-shot). Same auth as start. When
// the stream has replay enabled, the finished recording is republished as a VOD
// best-effort in the background (never blocking or failing this hook).
func (s *Server) handleLiveIngestStop(c *echo.Context) error {
	if err := s.ingestAuthorized(c); err != nil {
		return err
	}
	ident, _ := ingestIdentity(c)
	if ident == "" {
		return echo.NewHTTPError(http.StatusBadRequest, "stream_key is required")
	}
	stream, err := s.livesvc.StopByIdentity(c.Request().Context(), ident)
	if err != nil {
		return echo.NewHTTPError(http.StatusNotFound, "no live stream for that key")
	}
	// The session is over, so its viewer set is meaningless. Dropping it here
	// rather than letting the 90-second TTL do it matters for a PERMANENT stream:
	// one that goes live again within the window would otherwise open on the last
	// session's tail — phantom viewers on a brand-new broadcast, which is exactly
	// the number nobody can explain afterwards.
	s.livesvc.Viewers().Reset(c.Request().Context(), stream.ID)
	if stream.ReplayEnabled {
		// Detached: the recording ingest + transcode outlive this request, and a
		// replay must never delay or fail the stop hook.
		go s.livesvc.RunReplay(context.WithoutCancel(c.Request().Context()), stream.ID)
	}
	return c.NoContent(http.StatusNoContent)
}

// handleDeleteLiveStream deletes a live stream. Behind requireAuth;
// non-owner/unknown → 404. Idempotent for the owner.
func (s *Server) handleDeleteLiveStream(c *echo.Context) error {
	userID, _, err := mustPrincipal(c)
	if err != nil {
		return err
	}
	id, err := pathUUID(c, "id", "live stream not found")
	if err != nil {
		return err
	}
	ctx := c.Request().Context()
	stream, err := s.livesvc.Get(ctx, id)
	if err != nil || (stream.OwnerID != userID && !s.canManageChannelContent(ctx, userID, stream.ChannelID)) {
		return echo.NewHTTPError(http.StatusNotFound, "live stream not found")
	}
	if err := s.livesvc.Delete(ctx, id); err != nil {
		return err
	}
	return c.NoContent(http.StatusNoContent)
}
