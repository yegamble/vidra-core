package httpapi

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/labstack/echo/v5"

	"github.com/vidra/vidra-core/internal/audit"
	"github.com/vidra/vidra-core/internal/channel"
	"github.com/vidra/vidra-core/internal/delivery"
	"github.com/vidra/vidra-core/internal/imagenorm"
	"github.com/vidra/vidra-core/internal/ipfsmirror"
	"github.com/vidra/vidra-core/internal/moderation"
	"github.com/vidra/vidra-core/internal/observability"
	"github.com/vidra/vidra-core/internal/pgconv"
	"github.com/vidra/vidra-core/internal/searchevents"
	"github.com/vidra/vidra-core/internal/storage"
	"github.com/vidra/vidra-core/internal/store/sqlcgen"
	"github.com/vidra/vidra-core/internal/video"
	"github.com/vidra/vidra-core/internal/viewerprefs"
)

// validVideoPrivacy is the allowed privacy set; empty defaults to "private".
// "password" (CORE-17) is accepted here, but the service additionally requires
// the video to already hold >=1 password (else 400 password_required-style).
// "internal" is PeerTube's signed-in-accounts-only tier (video.PrivacyInternal).
var validVideoPrivacy = map[string]bool{"public": true, "unlisted": true, "private": true, "password": true, video.PrivacyInternal: true}

// maxSensitiveReasonLen caps the creator's content-warning text (§sensitive
// content), measured on the trimmed value.
const maxSensitiveReasonLen = 280

// createVideoRequest is the POST /api/v1/channels/{handle}/videos body.
type createVideoRequest struct {
	Title       string     `json:"title"`
	Description string     `json:"description"`
	Privacy     string     `json:"privacy"`
	Category    string     `json:"category"`
	Language    string     `json:"language"`
	License     string     `json:"license"`
	Tags        []string   `json:"tags"`
	PublishAt   *time.Time `json:"publish_at"`
	// Support is the markdown support text (migration 0159), at most
	// video.MaxSupportLen characters. Omitted (null) = INHERIT the channel's
	// support text; "" = deliberately none.
	Support *string `json:"support"`
	// IsSensitive optionally marks the video as sensitive content
	// (instance-platform-info); defaults to false.
	IsSensitive bool `json:"is_sensitive"`
	// SensitiveFlags are the kinds of sensitive content: violent, shocking,
	// sex. Any flag marks the video sensitive.
	SensitiveFlags []string `json:"sensitive_flags"`
	// SensitiveReason is the creator's optional content-warning text (trimmed,
	// capped at maxSensitiveReasonLen). Storable regardless of IsSensitive — the
	// frontend pairs them.
	SensitiveReason string `json:"sensitive_reason"`
	// CommentsPolicy is the per-video comment policy (config-parity W9):
	// enabled|disabled|requires_approval. Omitted/empty seeds the instance's
	// default_comment_policy setting.
	CommentsPolicy string `json:"comments_policy"`
	// DownloadEnabled is the per-video download policy (config-parity W9),
	// layered on the instance downloads_enabled gate. Omitted (null) seeds the
	// instance's default_download_enabled setting.
	DownloadEnabled *bool `json:"download_enabled"`
	// PublishAfterTranscode opts the video into the publish-after-transcode hold:
	// once processed it stays hidden from every public surface until its HLS
	// transcode completes (default false = publish while transcoding).
	PublishAfterTranscode bool `json:"publish_after_transcode"`
}

func (r createVideoRequest) Validate() []FieldError {
	var fes []FieldError
	switch n := len(strings.TrimSpace(r.Title)); {
	case n == 0:
		fes = append(fes, FieldError{Field: "title", Message: "is required"})
	case n > 200:
		fes = append(fes, FieldError{Field: "title", Message: "must be at most 200 characters"})
	}
	if len(r.Description) > 5000 {
		fes = append(fes, FieldError{Field: "description", Message: "must be at most 5000 characters"})
	}
	if r.Privacy != "" && !validVideoPrivacy[r.Privacy] {
		fes = append(fes, FieldError{Field: "privacy", Message: "must be one of public, unlisted, private, password"})
	}
	if r.CommentsPolicy != "" && !video.IsCommentsPolicy(r.CommentsPolicy) {
		fes = append(fes, FieldError{Field: "comments_policy", Message: "must be one of enabled, disabled, requires_approval"})
	}
	if len(strings.TrimSpace(r.SensitiveReason)) > maxSensitiveReasonLen {
		fes = append(fes, FieldError{Field: "sensitive_reason", Message: "must be at most 280 characters"})
	}
	fes = append(fes, validateSensitiveFlags(r.SensitiveFlags)...)
	fes = append(fes, validateSupport(r.Support)...)
	fes = append(fes, validateTaxonomy(r.Category, r.Language, r.License)...)
	fes = append(fes, validateTags(r.Tags)...)
	fes = append(fes, validatePublishAt(r.PublishAt)...)
	return fes
}

// validateSupport caps the optional support text at PeerTube's limit. Nil
// (absent) is fine; the cap counts characters, matching the column's CHECK.
func validateSupport(t *string) []FieldError {
	if t != nil && utf8.RuneCountInString(*t) > video.MaxSupportLen {
		return []FieldError{{Field: "support", Message: "must be at most 1000 characters"}}
	}
	return nil
}

// validatePublishAt requires a provided scheduled-publish time to lie in the
// future (§17). Nil (absent) is fine.
func validatePublishAt(t *time.Time) []FieldError {
	if t != nil && !t.After(time.Now()) {
		return []FieldError{{Field: "publish_at", Message: "must be in the future"}}
	}
	return nil
}

// validateTags enforces the free-form tag limits (product-decisions §18): at
// most video.MaxTagsPerVideo distinct tags after normalization, each at most
// video.MaxTagLen characters. Empty/duplicate entries are dropped silently by
// normalization, not rejected.
func validateTags(tags []string) []FieldError {
	var fes []FieldError
	normalized := video.NormalizeTags(tags)
	if len(normalized) > video.MaxTagsPerVideo {
		fes = append(fes, FieldError{Field: "tags", Message: "at most 5 tags are allowed"})
	}
	for _, t := range normalized {
		if len(t) > video.MaxTagLen {
			fes = append(fes, FieldError{Field: "tags", Message: "each tag must be at most 50 characters"})
			break
		}
	}
	return fes
}

// validateTaxonomy checks optional category/language/license values against the
// canonical GET /videos/config maps. Empty values are unset (skipped); a
// non-empty unknown value is a 422 field error.
func validateTaxonomy(category, language, license string) []FieldError {
	var fes []FieldError
	if category != "" && !video.IsCategory(category) {
		fes = append(fes, FieldError{Field: "category", Message: "unknown category"})
	}
	if language != "" && !video.IsLanguage(language) {
		fes = append(fes, FieldError{Field: "language", Message: "unknown language"})
	}
	if license != "" && !video.IsLicense(license) {
		fes = append(fes, FieldError{Field: "license", Message: "unknown license"})
	}
	return fes
}

// videoView is the public projection of a video. The technical metadata fields
// are populated on the detail endpoint once a probe has recorded them; they are
// omitted when unknown.
//
// A feed/search/subscriptions card may also be a REMOTE video
// (remote-content §3-4): Remote is true, Domain names the origin instance,
// WatchURL/StreamURL point at the origin, and the local-only fields
// (channel_id, privacy, state) are omitted. Its metadata detail lives at
// GET /remote-videos/{id} and its cached poster at
// GET /remote-videos/{id}/thumbnail.
type videoView struct {
	ID string `json:"id"`
	// ShortCode is the video's opaque 11-character public id (videos.short_code),
	// the one the /v/{code} watch URL is built from. Present on EVERY local view:
	// detail, create/update, and the feed/search/subscriptions/channel/saved/
	// history/playlist cards. Omitted only on remote federated cards, which have
	// no local code — the UNION feed queries select ''::text for those rows, and
	// a remote card links out via WatchURL instead.
	ShortCode   string `json:"short_code,omitempty"`
	Remote      bool   `json:"remote"`
	ChannelID   string `json:"channel_id,omitempty"`
	Title       string `json:"title"`
	Description string `json:"description"`
	Privacy     string `json:"privacy,omitempty"`
	State       string `json:"state,omitempty"`
	// IsSensitive marks sensitive content (instance-platform-info). Always
	// emitted; false for remote cards (no local flag exists for them).
	IsSensitive bool `json:"is_sensitive"`
	// SensitiveFlags are the kinds of sensitive content (violent, shocking,
	// sex); always emitted, [] when none.
	SensitiveFlags []string `json:"sensitive_flags"`
	// SensitiveReason is the creator's optional content-warning text, paired with
	// IsSensitive by the frontend. Always emitted (empty string when unset or on
	// remote cards).
	SensitiveReason string     `json:"sensitive_reason"`
	CreatedAt       time.Time  `json:"created_at"`
	PublishedAt     *time.Time `json:"published_at,omitempty"`
	DurationSeconds *int32     `json:"duration_seconds,omitempty"`
	Width           *int32     `json:"width,omitempty"`
	Height          *int32     `json:"height,omitempty"`
	// Domain, WatchURL, and StreamURL are the remote-card fields (set only when
	// Remote): the origin instance's domain, its human watch page, and the best
	// playable origin stream URL (HLS preferred; absent when the origin
	// advertises none — the card then links out via WatchURL).
	Domain    string  `json:"domain,omitempty"`
	WatchURL  string  `json:"watch_url,omitempty"`
	StreamURL *string `json:"stream_url,omitempty"`
	// HasThumbnail is set on the detail endpoint (nil/omitted on list/feed views,
	// which do not look it up); when set it reports whether a poster image is
	// available at GET /videos/{id}/thumbnail.
	HasThumbnail *bool `json:"has_thumbnail,omitempty"`
	// ThumbnailVersion is an opaque token naming the poster's current bytes:
	// append it as ?v= to the thumbnail URL and the URL is cacheable for a long
	// time. Empty/omitted when the video has no hashed poster or is not publicly
	// viewable (private, unlisted, unpublished, blocked, behind the sensitive
	// wall) — the client then uses the bare, short-lived URL.
	ThumbnailVersion string `json:"thumbnail_version,omitempty"`
	// SignInRequired is set on a LISTED sensitive video for a caller without
	// an account while sensitive_anonymous_access is sign_in: opening it
	// answers 401 sign_in_required, and its poster is withheld
	// (has_thumbnail=false). Absent otherwise.
	SignInRequired bool `json:"sign_in_required,omitempty"`
	// HasStoryboard is set on the detail endpoint; when true a seek-preview
	// storyboard is available at GET /videos/{id}/storyboard.jpg (+ .vtt map).
	HasStoryboard *bool `json:"has_storyboard,omitempty"`
	// HasChapters is set on the detail endpoint; when true a chapter list is
	// available at GET /videos/{id}/chapters (so the player fetches it only when
	// chapters exist). Same presence rule as has_thumbnail/has_storyboard.
	HasChapters *bool `json:"has_chapters,omitempty"`
	// Views is the recorded view count, set on the detail endpoint (omitted on
	// list/feed views, which do not look it up).
	Views *int64 `json:"views,omitempty"`
	// ChannelHandle and ChannelDisplayName identify the owning channel on
	// card/feed views, so the client can link a card to /channels/{handle} and
	// show the channel name. Omitted on the detail view (which does not join the
	// channel).
	ChannelHandle      *string `json:"channel_handle,omitempty"`
	ChannelDisplayName *string `json:"channel_display_name,omitempty"`
	// AuthorDisplayName is the uploader ACCOUNT's display name (config-parity
	// W5/W9: miniature_prefer_author_display_name), present alongside the
	// channel identity on local card/feed views and the detail view; omitted on
	// remote cards (no local account).
	AuthorDisplayName *string `json:"author_display_name,omitempty"`
	// CommentsPolicy is the per-video comment policy (config-parity W9):
	// enabled|disabled|requires_approval. Present on the create/update/detail views; omitted on
	// list/feed views and remote cards.
	CommentsPolicy string `json:"comments_policy,omitempty"`
	// CommentsEnabled is the EFFECTIVE comment availability on the DETAIL view:
	// the instance-wide comments_enabled setting AND this video's
	// comments_policy. Omitted elsewhere. Reading existing comments stays open
	// either way; this gates posting.
	CommentsEnabled *bool `json:"comments_enabled,omitempty"`
	// DownloadEnabled is the per-video download policy (config-parity W9),
	// present on the create/update/detail views. Effective availability is this
	// flag AND the instance downloads feature (GET /instance features.downloads);
	// moderators/admins bypass both.
	DownloadEnabled *bool `json:"download_enabled,omitempty"`
	// PublishAfterTranscode is the per-video publish-timing opt-in (owner-facing),
	// present on the create/update/detail views. When true a processed video stays
	// hidden (state 'transcoding') until its HLS transcode completes.
	PublishAfterTranscode *bool `json:"publish_after_transcode,omitempty"`
	// Transcoding is set on the DETAIL view only: true while a transcode job is
	// still live for this video (the frontend's "still processing" signal under
	// the player). It becomes false once the last job finishes — at which point
	// hls_url appears. Omitted (absent = false) elsewhere.
	Transcoding bool `json:"transcoding,omitempty"`
	// Category, Language, License are the optional taxonomy ids (see GET
	// /videos/config); omitted when unset. Populated on create/update/detail.
	Category *string `json:"category,omitempty"`
	Language *string `json:"language,omitempty"`
	License  *string `json:"license,omitempty"`
	// Support is the markdown support text (migration 0159) — PeerTube's
	// per-video "support" field. Omitted when unset. Set on the detail and
	// create/update views.
	Support *string `json:"support,omitempty"`
	// Tags is the video's free-form tag set (lowercased, alphabetical).
	// Populated on the create/update/detail views; omitted on list/feed views.
	Tags []string `json:"tags,omitempty"`
	// PublishAt is the scheduled publish time (§17), set on the detail,
	// create/update, and owner (studio) channel-list views while a schedule
	// exists; omitted when never scheduled. State stays 'scheduled' (public
	// surfaces filter on state=published) until the sweeper publishes it.
	PublishAt *time.Time `json:"publish_at,omitempty"`
	// Blocked marks a video a moderator has taken down, and is emitted ONLY on
	// the owner/editor channel-management listing (and only when true). A block
	// changes neither state nor privacy, so without it that listing shows a
	// blocked video as "published" while it 404s for everyone including its
	// owner — which is exactly what A16 slice 2 measured. Public feeds never
	// contain a blocked row, so it never appears there.
	Blocked bool `json:"blocked,omitempty"`
	// BlockReason is the moderator's reason for that block, emitted beside
	// Blocked on the same owner-only listing and only when non-empty. The A16
	// ruling settled what slice 2 left open: a creator told only that something
	// was taken down can neither appeal it nor avoid repeating it, so the reason
	// the moderator was already writing for the block-list is shown to them. It
	// is moderator prose about a named account, so it never leaves this surface
	// — no public feed, no other viewer's channel page.
	BlockReason string `json:"block_reason,omitempty"`
	// OriginallyPublishedAt is when the video was first published ELSEWHERE
	// (migration 0119) — a PeerTube import's originallyPublishedAt, or a date the
	// creator set by hand. Omitted when unset, which is the case for everything
	// first published on this instance; created_at remains the only date for
	// those. Set on the detail and create/update views; the list/feed cards do
	// not carry it.
	OriginallyPublishedAt *time.Time `json:"originally_published_at,omitempty"`
	// HLSURL is the master-playlist path for HLS playback, set on the detail
	// endpoint only once the transcoded playlist is ready (omitted otherwise).
	// Renditions lists the available ladder rungs alongside it.
	HLSURL     *string         `json:"hls_url,omitempty"`
	Renditions []renditionView `json:"renditions,omitempty"`
	// PackagingFormat and DASHURL are the same format discovery the playback
	// session carries, on the response a client reads FIRST. Without them a CMAF
	// video and an MPEG-TS video are indistinguishable — both serve HLS from
	// hls_url — so nothing can choose the DASH manifest that has been shipped
	// and unconsumed since phase 3. Set alongside hls_url; dash_url only for a
	// CMAF tree, and deliberately unversioned (see playbackTree).
	PackagingFormat string  `json:"packaging_format,omitempty"`
	DASHURL         *string `json:"dash_url,omitempty"`
	// IPFSPinned drives the card/feed IPFS badge (fix_plan P19): true when at
	// least one of the video's objects is pinned to IPFS. Emitted only when true
	// (a false/absent value means not pinned), and never for non-public videos —
	// only public+published videos have pinned media. Always absent when
	// IPFS_ENABLED is off.
	IPFSPinned bool `json:"ipfs_pinned,omitempty"`
	// IPFS carries the pinned CIDs on the DETAIL view, present only for a
	// public+published video with at least one pinned object; omitted otherwise.
	// CIDs are never emitted for non-public videos regardless of caller.
	IPFS *videoIPFSView `json:"ipfs,omitempty"`
}

// videoIPFSView is the detail `ipfs` object (schema VideoIPFS): validated CIDs +
// the gateway base a client resolves them under ({gateway_url}/ipfs/{cid}).
type videoIPFSView struct {
	OriginalCID string `json:"original_cid,omitempty"`
	HLSCID      string `json:"hls_cid,omitempty"`
	GatewayURL  string `json:"gateway_url,omitempty"`
}

func newVideoView(v sqlcgen.Video) videoView {
	downloadEnabled := v.DownloadEnabled
	publishAfterTranscode := v.PublishAfterTranscode
	return videoView{
		ID:                    v.ID.String(),
		ShortCode:             v.ShortCode,
		ChannelID:             v.ChannelID.String(),
		Title:                 v.Title,
		Description:           v.Description,
		Privacy:               v.Privacy,
		State:                 v.State,
		IsSensitive:           v.IsSensitive,
		SensitiveFlags:        nonNilStrings(v.SensitiveFlags),
		SensitiveReason:       v.SensitiveReason,
		CreatedAt:             v.CreatedAt,
		Category:              v.Category,
		Language:              v.Language,
		License:               v.License,
		Support:               v.Support,
		PublishAt:             video.TimePtr(v.PublishAt),
		OriginallyPublishedAt: video.TimePtr(v.OriginallyPublishedAt),
		PublishedAt:           video.TimePtr(v.PeertubePublishedAt),
		CommentsPolicy:        v.CommentsPolicy,
		DownloadEnabled:       &downloadEnabled,
		PublishAfterTranscode: &publishAfterTranscode,
	}
}

func videoViewFromRow(v sqlcgen.GetVideoByIDRow) videoView {
	handle, name, author := v.ChannelHandle, v.ChannelDisplayName, v.AuthorDisplayName
	downloadEnabled := v.DownloadEnabled
	publishAfterTranscode := v.PublishAfterTranscode
	view := videoView{
		ID:              v.ID.String(),
		ShortCode:       v.ShortCode,
		ChannelID:       v.ChannelID.String(),
		Title:           v.Title,
		Description:     v.Description,
		Privacy:         v.Privacy,
		State:           v.State,
		IsSensitive:     v.IsSensitive,
		SensitiveFlags:  nonNilStrings(v.SensitiveFlags),
		SensitiveReason: v.SensitiveReason,
		CreatedAt:       v.CreatedAt,
		Category:        v.Category,
		Language:        v.Language,
		License:         v.License,
		Support:         v.Support,
		PublishAt:       video.TimePtr(v.PublishAt),
		// Detail carries the owning channel so the frontend related-rail can link
		// and label without a second request (Wave A contract gap).
		ChannelHandle:         &handle,
		ChannelDisplayName:    &name,
		OriginallyPublishedAt: video.TimePtr(v.OriginallyPublishedAt),
		PublishedAt:           video.TimePtr(v.SourcePublished),
		CommentsPolicy:        v.CommentsPolicy,
		DownloadEnabled:       &downloadEnabled,
		PublishAfterTranscode: &publishAfterTranscode,
	}
	if author != "" {
		view.AuthorDisplayName = &author
	}
	return view
}

// handleCreateVideo creates a draft video under a channel owned by the caller.
func (s *Server) handleCreateVideo(c *echo.Context) error {
	userID, _, err := mustPrincipal(c)
	if err != nil {
		return err
	}
	var in createVideoRequest
	if err := bindAndValidate(c, &in); err != nil {
		return err
	}

	ctx := c.Request().Context()
	ch, err := s.channelsvc.GetByHandle(ctx, c.Param("handle"))
	if err != nil {
		return channelError(err) // ErrNotFound -> 404
	}
	// Owner OR an editor collaborator may publish to the channel (migration 0097).
	if !s.canManageChannelContent(ctx, userID, ch.ID) {
		return echo.NewHTTPError(http.StatusForbidden, "you do not manage this channel")
	}

	// Omitted fields seed from the instance publish defaults (config-parity
	// W9): an empty privacy/license/comments_policy and a null download_enabled
	// pass through unset and CreateDraft resolves them via the
	// WithPublishDefaultsFunc seam (default_video_privacy,
	// default_video_licence, default_comment_policy, default_download_enabled).
	v, err := s.videosvc.CreateDraft(ctx, ch.ID, video.CreateInput{
		Title:           in.Title,
		Description:     in.Description,
		Privacy:         in.Privacy,
		Category:        in.Category,
		Language:        in.Language,
		License:         in.License,
		Support:         in.Support,
		Tags:            in.Tags,
		PublishAt:       in.PublishAt,
		IsSensitive:     in.IsSensitive,
		SensitiveFlags:  in.SensitiveFlags,
		SensitiveReason: in.SensitiveReason,
		CommentsPolicy:  in.CommentsPolicy,
		DownloadEnabled: in.DownloadEnabled,

		PublishAfterTranscode: in.PublishAfterTranscode,
	})
	if err != nil {
		return videoError(err) // ErrPasswordRequired → 400
	}
	s.flagVideoWatchedWords(ctx, v.ID, v.Title, v.Description)
	view := newVideoView(v)
	s.attachVideoTags(ctx, &view, v.ID)
	return c.JSON(http.StatusCreated, view)
}

// flagVideoWatchedWords checks a video's title+description against the
// moderation watched-words list (§12), recording matches for the review queue.
// Best-effort: it never blocks the create/edit.
func (s *Server) flagVideoWatchedWords(ctx context.Context, videoID uuid.UUID, title, description string) {
	if s.watchwordsvc == nil {
		return
	}
	if _, err := s.watchwordsvc.FlagVideo(ctx, videoID, title+"\n"+description); err != nil {
		s.logger.WarnContext(ctx, "watched-word flagging failed", "error", err, "video_id", videoID)
	}
}

// attachVideoTags populates view.Tags from the stored tag set (best-effort: a
// lookup failure leaves tags absent rather than failing the request).
func (s *Server) attachVideoTags(ctx context.Context, view *videoView, videoID uuid.UUID) {
	if tags, err := s.videosvc.Tags(ctx, videoID); err == nil {
		view.Tags = tags
	}
}

// ipfsMirrorEnabled reports whether the IPFS mirror read surfaces should be
// consulted at all (master switch on + a mirror service wired on this build).
func (s *Server) ipfsMirrorEnabled() bool {
	return s.cfg.IPFSEnabled && s.ipfsmirrorsvc != nil
}

// ipfsWatchSurfaceEnabled additionally consults the runtime delivery toggle
// (delivery_ipfs_enabled), and gates the `ipfs` object on GET /videos/{id} — the
// object the watch page draws its "Use IPFS" control from, and the ONLY thing it
// draws it from (A31 confirmed the toggle gates on this object rather than on the
// card-only ipfs_pinned flag, which is the distinction the old unreachable-toggle
// defect turned on).
//
// It deliberately does NOT consult the gateway HEALTH probe, which the
// server-side redirect does. A dead gateway is already handled correctly on the
// client: the watch page probes the master playlist before switching hls.js and
// reports "IPFS · unavailable — playing from server" without interrupting
// playback (measured in the A31 lab, 120 frames, 0 dropped). Hiding the control
// on a probe that is up to five minutes old would take a working choice away from
// a viewer on the strength of a stale verdict. The redirect has no such client to
// fall back on, which is exactly why it is gated harder.
func (s *Server) ipfsWatchSurfaceEnabled() bool {
	return s.ipfsMirrorEnabled() && s.ipfsDeliverySettingOn()
}

// attachVideoIPFS populates the detail `ipfs` object for a PUBLIC+PUBLISHED video
// from the pin ledger (fix_plan P19.3). It is the CID-emission gate: CIDs are
// NEVER exposed for a non-public/non-published video regardless of caller, and
// the gateway URL is built only from the configured IPFS_GATEWAY_URL + validated
// CIDs (inside the mirror service). Best-effort — a lookup failure leaves the
// field absent rather than failing the read (IPFS is non-authoritative).
func (s *Server) attachVideoIPFS(ctx context.Context, view *videoView, videoID uuid.UUID, privacy, state string) {
	if !s.ipfsWatchSurfaceEnabled() || privacy != "public" || state != "published" {
		return
	}
	pins, ok, err := s.ipfsmirrorsvc.VideoPins(ctx, videoID)
	if err != nil {
		s.logger.WarnContext(ctx, "ipfs video pins lookup failed", "error", err, "video_id", videoID)
		return
	}
	if !ok {
		return
	}
	view.IPFS = &videoIPFSView{
		OriginalCID: pins.OriginalCID,
		HLSCID:      pins.HLSCID,
		GatewayURL:  pins.GatewayURL,
	}
}

// attachIPFSPinned sets ipfs_pinned=true on each LOCAL card whose video has at
// least one pinned object (fix_plan P19.3), resolved in one batched query for the
// whole page (never a per-card lookup). Remote cards carry no local ledger and are
// skipped. Best-effort — a lookup failure leaves every badge false.
func (s *Server) attachIPFSPinned(ctx context.Context, views []videoView) {
	if !s.ipfsMirrorEnabled() || len(views) == 0 {
		return
	}
	ids := make([]uuid.UUID, 0, len(views))
	for i := range views {
		if views[i].Remote {
			continue
		}
		if id, err := uuid.Parse(views[i].ID); err == nil {
			ids = append(ids, id)
		}
	}
	if len(ids) == 0 {
		return
	}
	pinned, err := s.ipfsmirrorsvc.PinnedVideoIDs(ctx, ids)
	if err != nil {
		s.logger.WarnContext(ctx, "ipfs pinned-videos lookup failed", "error", err)
		return
	}
	for i := range views {
		if views[i].Remote {
			continue
		}
		if id, err := uuid.Parse(views[i].ID); err == nil && pinned[id] {
			views[i].IPFSPinned = true
		}
	}
}

// attachThumbnailVersions sets thumbnail_version on each LOCAL card whose video
// is edge-eligible (videoEdgeEligible — the same fence that decides whether the
// poster bytes may be handed to a shared cache), resolved in one batched query
// for the whole page. A lookup failure leaves every card unversioned.
func (s *Server) attachThumbnailVersions(ctx context.Context, views []videoView) {
	if s.videosvc == nil {
		return
	}
	var ids []uuid.UUID
	idx := map[uuid.UUID][]int{}
	for i := range views {
		v := &views[i]
		if v.Remote || v.Blocked || !s.videoEdgeEligible(v.Privacy, v.State, v.IsSensitive) {
			continue
		}
		if id, err := uuid.Parse(v.ID); err == nil {
			if _, seen := idx[id]; !seen {
				ids = append(ids, id)
			}
			idx[id] = append(idx[id], i)
		}
	}
	if len(ids) == 0 {
		return
	}
	versions, err := s.videosvc.NewestThumbnailVersions(ctx, ids)
	if err != nil {
		s.logger.WarnContext(ctx, "poster version lookup failed", "error", err)
		return
	}
	for id, ver := range versions {
		for _, i := range idx[id] {
			views[i].ThumbnailVersion = ver
		}
	}
}

// videoBlocked reports whether a moderator has taken the video down.
func (s *Server) videoBlocked(ctx context.Context, id uuid.UUID) (bool, error) {
	if s.moderationsvc == nil {
		return false, nil
	}
	return s.moderationsvc.IsBlocked(ctx, id)
}

// handleGetVideo returns a video by id. Runs behind optionalAuth: public and
// unlisted videos are visible to anyone with the link; private/non-public-state
// videos are visible to their owner and to moderators/admins managing local
// content. Invisible videos are reported as 404 so their existence is not
// leaked. This exception is metadata-detail only: media/playback routes keep
// their own narrower authorization.
func (s *Server) handleGetVideo(c *echo.Context) error {
	id, err := pathUUID(c, "id", "video not found")
	if err != nil {
		return err
	}
	return s.respondVideo(c, id)
}

// handleResolveVideo answers with exactly what GET /videos/{id} would, for a
// video named by one of the two PUBLIC identifiers that are not its uuid:
//
//	?code=<11 base58 chars>  the short code a /v/{code} watch URL carries
//	?legacy_uuid=<uuid>      a uuid from a URL this instance no longer mints —
//	                         its own /videos/watch/{uuid} form, still held by
//	                         remote ActivityPub servers, or the SOURCE uuid of a
//	                         video imported from PeerTube (what /w/{shortUUID}
//	                         decodes to)
//
// It is ONE endpoint on a static path rather than two /videos/by-.../{x} paths
// because those collide in shape with /videos/{id}/{subresource} — 25 OpenAPI
// "paths should resolve unambiguously" warnings — while a static sibling of
// /videos/config and /videos/search collides with nothing.
//
// Two different error classes meet here and must not be merged. A request that
// names NO identifier, or both, is a caller mistake with nothing to hide: 400,
// as GET /services/oembed already answers a missing url. But a WELL-FORMED
// identifier that resolves to nothing, and a malformed one, both answer 404 —
// never 400 — per pathUUID's rule. Distinguishing them would let an
// unauthenticated caller tell a real unknown code from a badly-formed one, and
// an unlisted video is protected by the obscurity of its code alone.
func (s *Server) handleResolveVideo(c *echo.Context) error {
	code, legacy := c.QueryParam("code"), c.QueryParam("legacy_uuid")
	switch {
	case code != "" && legacy != "":
		return echo.NewHTTPError(http.StatusBadRequest, "give exactly one of code or legacy_uuid")
	case code != "":
		id, err := s.videosvc.IDByShortCode(c.Request().Context(), code)
		if err != nil {
			return videoError(err)
		}
		return s.respondVideo(c, id)
	case legacy != "":
		parsed, err := uuid.Parse(legacy)
		if err != nil {
			return echo.NewHTTPError(http.StatusNotFound, "video not found")
		}
		id, err := s.videosvc.IDByLegacyUUID(c.Request().Context(), parsed)
		if err != nil {
			return videoError(err)
		}
		return s.respondVideo(c, id)
	default:
		return echo.NewHTTPError(http.StatusBadRequest, "code or legacy_uuid is required")
	}
}

// respondVideo is the detail response for an already-resolved video id: the
// visibility check plus every follow-up lookup the watch page needs.
//
// It exists so the three ways of NAMING one video (uuid, short code, legacy
// uuid) share one body. Privacy, quarantine and password semantics are decided
// here exactly once, so a new naming scheme cannot accidentally expose a video
// the canonical route would have refused.
func (s *Server) respondVideo(c *echo.Context, id uuid.UUID) error {
	v, err := s.videoVisibleForDetail(c, id)
	if err != nil {
		return err
	}
	view := videoViewFromRow(v)
	// The EFFECTIVE comment availability (config-parity W9): the instance-wide
	// comments_enabled toggle AND this video's comments_policy. The watch page
	// shows/hides its composer from this one field.
	commentsEnabled := s.commentsEnabled() && v.CommentsPolicy != video.CommentsPolicyDisabled
	view.CommentsEnabled = &commentsEnabled
	if md, ok, err := s.videosvc.GetMetadata(c.Request().Context(), id); err == nil && ok {
		view.DurationSeconds = md.DurationSeconds
		view.Width = md.Width
		view.Height = md.Height
	}
	has := s.videosvc.HasThumbnail(c.Request().Context(), id)
	view.HasThumbnail = &has
	// A moderator's block lives in the moderation table, not in privacy/state,
	// and staff (and the list views) can still read a blocked video.
	if blocked, berr := s.videoBlocked(c.Request().Context(), id); has && !blocked && berr == nil {
		one := []videoView{view}
		s.attachThumbnailVersions(c.Request().Context(), one)
		view.ThumbnailVersion = one[0].ThumbnailVersion
	}
	hasSB := s.videosvc.HasStoryboard(c.Request().Context(), id)
	view.HasStoryboard = &hasSB
	hasCh := s.videosvc.HasChapters(c.Request().Context(), id)
	view.HasChapters = &hasCh
	views := s.videosvc.Views(c.Request().Context(), id)
	view.Views = &views
	s.attachVideoTags(c.Request().Context(), &view, id)
	if tree, ok := s.hlsDetail(c, id); ok {
		view.HLSURL = &tree.hlsURL
		view.Renditions = tree.renditions
		view.PackagingFormat = tree.format
		if tree.dashURL != "" {
			view.DASHURL = &tree.dashURL
		}
	}
	// "still processing" signal: true while any transcode job is live for the
	// video. Flips to false once the last job finishes (hls_url then appears).
	if s.transcodesvc != nil {
		view.Transcoding = s.transcodesvc.HasLiveJob(c.Request().Context(), id)
	}
	s.attachVideoIPFS(c.Request().Context(), &view, id, v.Privacy, v.State)
	return c.JSON(http.StatusOK, view)
}

// videoVisibleForDetail applies the ordinary read policy unless the caller is
// a moderator/admin, in which case any existing local video's metadata is
// returned for the Manage workflow. It is deliberately used only by
// handleGetVideo; sharing it with media/playback helpers would widen access to
// the underlying files.
func (s *Server) videoVisibleForDetail(c *echo.Context, videoID uuid.UUID) (sqlcgen.GetVideoByIDRow, error) {
	_, role, ok := principalFromContext(c)
	if !ok || !isStaff(role) {
		v, err := s.videoVisibleForRead(c, videoID)
		if err != nil {
			return sqlcgen.GetVideoByIDRow{}, err
		}
		// Quarantine rejection changes state to failed, not privacy. Keep that
		// metadata hidden instead of exposing a formerly held public upload.
		viewerID, _, authed := principalFromContext(c)
		if v.State == "failed" && (!authed || viewerID != v.OwnerID) {
			return sqlcgen.GetVideoByIDRow{}, echo.NewHTTPError(http.StatusNotFound, "video not found")
		}
		return v, nil
	}
	v, err := s.videosvc.GetByID(c.Request().Context(), videoID)
	if err != nil {
		return sqlcgen.GetVideoByIDRow{}, videoError(err)
	}
	return v, nil
}

// videoListResponse wraps a list of videos.
type videoListResponse struct {
	Videos []videoView `json:"videos"`
	pageMeta
}

// videoFeedResponse is the paginated cross-channel public feed. Scope is set on
// the public feed only ("local" or "all", remote-content §4); the
// subscriptions feed reuses this shape without it.
type videoFeedResponse struct {
	Videos []videoView `json:"videos"`
	Sort   string      `json:"sort"`
	Scope  string      `json:"scope,omitempty"`
	pageMeta
	// TotalIsLowerBound marks a total that stopped at video.CountCap. Public
	// feed only: the other lists that reuse this shape count every row.
	TotalIsLowerBound bool `json:"total_is_lower_bound,omitempty"`
}

const (
	defaultVideoFeedLimit = 20
	maxVideoFeedLimit     = 100
)

// feedItemView projects a feed item, including its discovery-card data (view
// count and poster availability). Remote cards (remote-content §3-4) carry
// remote/domain/watch_url/stream_url and omit the local-only channel_id/
// privacy/state (zero values, dropped by omitempty).
func feedItemView(it video.FeedItem) videoView {
	v := newVideoView(it.Video)
	// Card queries do not select the per-video publish policies; drop the
	// zero-valued fields newVideoView stamped so cards never claim a policy.
	v.CommentsPolicy = ""
	v.DownloadEnabled = nil
	views := it.Views
	v.Views = &views
	has := it.HasThumbnail
	v.HasThumbnail = &has
	handle := it.ChannelHandle
	v.ChannelHandle = &handle
	name := it.ChannelDisplayName
	v.ChannelDisplayName = &name
	if it.AuthorDisplayName != "" {
		author := it.AuthorDisplayName
		v.AuthorDisplayName = &author
	}
	v.DurationSeconds = it.DurationSeconds
	if it.PublishAt != nil {
		v.PublishAt = it.PublishAt // owner (studio) list: scheduled badge
	}
	v.Blocked = it.Blocked         // owner (studio) list: blocked badge
	v.BlockReason = it.BlockReason // ...and the moderator's reason (A16 ruling)
	if it.Remote {
		v.Remote = true
		v.ChannelID = "" // no local channel; omitted from the JSON
		v.Domain = it.Domain
		v.WatchURL = it.WatchURL
		v.StreamURL = it.StreamURL
	}
	return v
}

// handleListPublicVideos returns the public cross-channel feed. No auth
// required. Ordered by ?sort (recent|popular|trending|originally_published_at|name, default recent; unknown
// values fall back to recent). ?scope=local|all (default local; unknown values
// fall back to local): "all" adds federated remote videos to the feed for
// discovery (remote-content §4), flagged remote with origin domain +
// watch/stream URLs; remote cards respect the admin instance blocklist and a
// signed-in viewer's instance mutes, and drop out whenever a
// tag/category/language filter is active (remote videos carry no local
// taxonomy). Optional filters: ?tag (free-form tag, matched case-insensitively
// against the stored lowercased set), ?category and ?language (taxonomy ids
// from GET /videos/config; unknown values are 422 — the frontend
// filter-controls contract). Each item carries its view count and whether a
// poster image exists. Pagination via ?limit (1–100, default 20) and ?offset
// (>=0).
func (s *Server) handleListPublicVideos(c *echo.Context) error {
	sort := video.NormalizeFeedSort(c.QueryParam("sort"))
	scope := video.NormalizeFeedScope(c.QueryParam("scope"))
	page := parsePage(c, defaultVideoFeedLimit, maxVideoFeedLimit)
	filter := video.FeedFilter{
		Tag:      strings.TrimSpace(c.QueryParam("tag")),
		Category: strings.TrimSpace(c.QueryParam("category")),
		// ?language takes one id or a comma-separated list (a viewer's
		// preferred languages); a video matches ANY of them.
		Languages: splitLanguages(c.QueryParam("language")),
		// Sensitive-content policy "hide" is enforced server-side on the public
		// discovery surfaces only (instance-platform-info), now per-viewer (0100):
		// a signed-in caller's override wins, else the instance policy.
		HideSensitive: s.effectiveHideSensitive(c),
	}
	var fes []FieldError
	if len(filter.Tag) > video.MaxTagLen {
		fes = append(fes, FieldError{Field: "tag", Message: "must be at most 50 characters"})
	}
	if filter.Category != "" && !video.IsCategory(filter.Category) {
		fes = append(fes, FieldError{Field: "category", Message: "unknown category"})
	}
	for _, l := range filter.Languages {
		if !video.IsLanguage(l) {
			fes = append(fes, FieldError{Field: "language", Message: "unknown language"})
			break
		}
	}
	if len(filter.Languages) > viewerprefs.MaxPreferredLanguages {
		fes = append(fes, FieldError{Field: "language", Message: "at most 10 languages"})
	}
	if len(fes) > 0 {
		return &ValidationError{Fields: fes}
	}
	viewerID, _, authed := principalFromContext(c)
	build := func(ctx context.Context) (videoFeedResponse, error) {
		items, total, err := s.videosvc.ListPublic(ctx, sort, scope, filter, viewerID, authed, page.Limit32(), page.Offset32())
		if err != nil {
			return videoFeedResponse{}, err
		}
		views := make([]videoView, 0, len(items))
		for _, it := range items {
			views = append(views, feedItemView(it))
		}
		s.attachIPFSPinned(ctx, views)
		s.gateCards(ctx, !authed, views)
		return videoFeedResponse{Videos: views, Sort: sort, Scope: scope, pageMeta: page.meta(total.Rows), TotalIsLowerBound: total.LowerBound}, nil
	}
	if authed {
		resp, err := build(c.Request().Context())
		if err != nil {
			return err
		}
		return c.JSON(http.StatusOK, resp)
	}
	// Without an account the whole document is the same for every caller: the
	// rows are already shared (video.listPublicAnonymous) and nothing added
	// here reads the request. Measured on the cached path, the poster-version
	// query and the JSON encoding were ~60% of the api's CPU per request, so
	// the finished body is kept beside the rows it was built from. It lives in
	// the same cache, so a takedown drops it with the request that made it; a
	// replaced poster or a new IPFS pin shows up when the window ends, as a
	// view count already does. The sign-in wall is in the key because flipping
	// it changes cards without any video write.
	key, err := json.Marshal(struct {
		Sort, Scope   string
		Filter        video.FeedFilter
		Limit, Offset int32
		Gated         bool
	}{sort, scope, filter, page.Limit32(), page.Offset32(), s.sensitiveGated(true)})
	if err != nil {
		return err
	}
	body, err := video.AnonymousCached(c.Request().Context(), s.videosvc, "feed_body|"+string(key), func(ctx context.Context) ([]byte, error) {
		resp, err := build(ctx)
		if err != nil {
			return nil, err
		}
		// Encoder, not Marshal: c.JSON writes Encode's trailing newline, and
		// the two paths must produce the same bytes.
		var buf bytes.Buffer
		if err := json.NewEncoder(&buf).Encode(resp); err != nil {
			return nil, err
		}
		return buf.Bytes(), nil
	})
	if err != nil {
		return err
	}
	return c.JSONBlob(http.StatusOK, body)
}

// handleListSubscriptionVideos returns the authenticated user's "subscriptions"
// feed: public, published videos from the channels they follow, newest first,
// with discovery-card data. Pagination via ?limit (1–100, default 20) and ?offset.
func (s *Server) handleListSubscriptionVideos(c *echo.Context) error {
	userID, _, err := mustPrincipal(c)
	if err != nil {
		return err
	}
	page := parsePage(c, defaultVideoFeedLimit, maxVideoFeedLimit)
	items, total, err := s.videosvc.ListSubscriptions(c.Request().Context(), userID, page.Limit32(), page.Offset32())
	if err != nil {
		return err
	}
	views := make([]videoView, 0, len(items))
	for _, it := range items {
		views = append(views, feedItemView(it))
	}
	s.attachIPFSPinned(c.Request().Context(), views)
	s.gateCards(c.Request().Context(), anonymousCaller(c), views)
	return c.JSON(http.StatusOK, videoFeedResponse{Videos: views, Sort: "recent", pageMeta: page.meta(total)})
}

// maxSearchQueryLen bounds the search term to keep queries cheap.
const maxSearchQueryLen = 100

// videoSearchResponse is the paginated result of a public title search. Remote
// carries the typed remote-URI search hits (config-parity W13) resolved from a
// URI/handle-shaped query — present only on the first page (offset 0), when
// the caller's auth-state gate allows resolution AND something resolved;
// omitted otherwise (unresolvable/timeout degrades silently to local-only).
type videoSearchResponse struct {
	Query string `json:"query"`
	// CorrectedQuery is what was searched for instead when Query matched nothing and
	// has misspelt words. Videos and every count are then about it.
	CorrectedQuery string                   `json:"corrected_query,omitempty"`
	Videos         []videoView              `json:"videos"`
	Remote         []remoteSearchResultView `json:"remote,omitempty"`
	pageMeta
	// SearchTotal / TotalIsLowerBound / HasMore are vidra-search's own view of
	// the result set, passed through when it served the request. All three are
	// POINTERS and omitted when absent, because absent has to mean "unknown":
	// they are omitted on the local SQL path (but see TotalIsLowerBound), and they are omitted by a deployed
	// search service released before it grew the fields. A bare `false` for
	// has_more would tell a client it had reached the end of a list it had
	// barely started.
	//
	// SearchTotal is NOT the top-level `total`. `total` stays core's own
	// per-viewer count — the number of matches this caller could actually be
	// shown, which is what a "N results" label means. SearchTotal is the size of
	// the set the RANKER worked over. TotalIsLowerBound is true when either count
	// stopped early: the ranker at its recall cap (so paging can run out before
	// `total`), or core's own at video.CountCap, which is the one case where it
	// is set on the local SQL path. Either way render "N+", not "N". HasMore is the direct answer to "is there another
	// page" and is exact whenever present.
	SearchTotal       *int64 `json:"search_total,omitempty"`
	TotalIsLowerBound *bool  `json:"total_is_lower_bound,omitempty"`
	HasMore           *bool  `json:"has_more,omitempty"`
}

// handleSearchVideos searches public video titles. No auth required. Requires a
// non-empty ?q (<=100 chars); paginated via ?limit (1–100, default 20)/?offset.
//
// Ordering: ?sort is one of video.SearchSorts() — relevance (the default and the
// endpoint's behaviour before it took a sort at all), -published_at/published_at,
// -views/views. An unrecognised value is a 400, never a silent fallback.
//
// Optional facet filters mirror the feed: ?tag (free-form, matched
// case-insensitively), ?category, ?language and ?license (taxonomy ids from GET
// /videos/config; unknown values are 422). Any active taxonomy filter excludes
// remote results. On top of those, the search panel's own narrowing filters:
// ?duration_min/?duration_max (seconds, inclusive), ?published_after/
// ?published_before (RFC3339, inclusive), and ?tags_all_of/?tags_one_of (CSV).
//
// ROUTING (see searchServiceCanRank): the vidra-search path is taken only for
// the default relevance sort with none of the new filters active. Everything
// else runs on local SQL — on BOTH sides of the healthy/unhealthy line, so the
// result set does not change with the search service's mood.
func (s *Server) handleSearchVideos(c *echo.Context) error {
	q := strings.TrimSpace(c.QueryParam("q"))
	if q == "" {
		return echo.NewHTTPError(http.StatusBadRequest, "query parameter q is required")
	}
	if len(q) > maxSearchQueryLen {
		return echo.NewHTTPError(http.StatusBadRequest, "query parameter q is too long")
	}
	page := parsePage(c, defaultVideoFeedLimit, maxVideoFeedLimit)
	sortKey, err := parseSortParam(c, video.SearchSorts(), video.SearchSortDefault)
	if err != nil {
		return err
	}
	filter := video.SearchFilter{FeedFilter: video.FeedFilter{
		Tag:      strings.TrimSpace(c.QueryParam("tag")),
		Category: strings.TrimSpace(c.QueryParam("category")),
		Language: strings.TrimSpace(c.QueryParam("language")),
		License:  strings.TrimSpace(c.QueryParam("license")),
		// Sensitive-content policy "hide" is enforced server-side on the public
		// discovery surfaces only (instance-platform-info), now per-viewer (0100):
		// a signed-in caller's override wins, else the instance policy.
		HideSensitive: s.effectiveHideSensitive(c),
	}}
	if filter.DurationMin, filter.DurationMax, err = parseInt32RangeParams(c, "duration_min", "duration_max"); err != nil {
		return err
	}
	if filter.PublishedAfter, filter.PublishedBefore, err = parseTimeRangeParams(c, "published_after", "published_before"); err != nil {
		return err
	}
	filter.TagsAllOf = parseCSVParam(c, "tags_all_of")
	filter.TagsOneOf = parseCSVParam(c, "tags_one_of")
	var fes []FieldError
	if len(filter.Tag) > video.MaxTagLen {
		fes = append(fes, FieldError{Field: "tag", Message: "must be at most 50 characters"})
	}
	// A slice, not a map: the field errors go out in request order, and ranging
	// a map would shuffle them between identical requests.
	for _, set := range []struct {
		field string
		tags  []string
	}{{"tags_all_of", filter.TagsAllOf}, {"tags_one_of", filter.TagsOneOf}} {
		for _, t := range set.tags {
			if len(t) > video.MaxTagLen {
				fes = append(fes, FieldError{Field: set.field, Message: "each tag must be at most 50 characters"})
				break
			}
		}
	}
	if filter.Category != "" && !video.IsCategory(filter.Category) {
		fes = append(fes, FieldError{Field: "category", Message: "unknown category"})
	}
	if filter.Language != "" && !video.IsLanguage(filter.Language) {
		fes = append(fes, FieldError{Field: "language", Message: "unknown language"})
	}
	if filter.License != "" && !video.IsLicense(filter.License) {
		fes = append(fes, FieldError{Field: "license", Message: "unknown license"})
	}
	if len(fes) > 0 {
		return &ValidationError{Fields: fes}
	}
	viewerID, _, authed := principalFromContext(c)
	// Remote-URI search (config-parity W13): a URI/handle-shaped first-page
	// query kicks off remote resolution CONCURRENTLY with the local search,
	// under its own strict deadline (see search_remote.go). Later pages never
	// re-resolve (the remote hit rode page one).
	var remoteCh <-chan []remoteSearchResultView
	if page.Offset == 0 {
		remoteCh = s.startRemoteSearch(c, q)
	}
	// vidra-search routing (search-service W4/W9): when the service is the
	// authoritative path (wired AND the admin toggle on AND Healthy()), BOTH modes
	// route through it — it handles simple ranking too, and nothing else routes to
	// SQL. Admin-off or a prober/breaker-detected outage takes the local SQL backup
	// WITHOUT paying a per-request timeout; a per-request error/timeout while
	// healthy still falls back (ok == false) as the last-resort safety. The public
	// response contract is identical on every path.
	var views []videoView
	var total video.Total
	var svcPaging searchServicePaging
	source := "local"
	if s.useSearchService() && searchServiceCanRank(filter, sortKey) {
		// Core's own count (below) runs while the service ranks. It is cancelled
		// if the service does not answer and SQL has to: that counts for itself.
		ctx, cancel := context.WithCancel(c.Request().Context())
		defer cancel()
		counted := make(chan video.Total, 1) // buffered: nobody may be left to receive
		go func() {
			// A failed count is an unknown total, not a failed search.
			n, _ := s.videosvc.CountSearchPublic(ctx, q, filter, viewerID, authed, page.Limit32(), page.Offset32())
			counted <- n
		}()
		svcViews, paging, ok := s.searchViaService(c, q, filter, page.Limit, page.Offset, viewerID, authed)
		if ok && serviceAnsweredNothingOnPageOne(svcViews, page.Offset) {
			// A healthy service that returned NOTHING for the first page is the
			// cold-index case, and it is not an error, so the error-only fallback
			// below never saw it. Taking the service branch here would set
			// source="search" and then overwrite total with core's OWN SQL count —
			// shipping `{"videos": [], "total": 13528}`, an empty grid under
			// "13,528 results" with pagination through nothing. Search is never a
			// hard dependency: fall through to SQL, which answers coherently
			// whether the corpus is empty (nothing, total 0) or merely unindexed.
			ok = false
		}
		if ok {
			views, svcPaging = svcViews, paging
			source = "search"
			// The total stays core's own count of matching visible videos even
			// now that the service reports one: the service's number is not
			// per-viewer (see CountSearchPublic). The service's view of the set
			// rides along separately, in search_total/total_is_lower_bound.
			total = <-counted
			if paging.CorrectedQuery != "" {
				// That count was for the words as typed, which match nothing.
				total, _ = s.videosvc.CountSearchPublic(ctx, paging.CorrectedQuery, filter, viewerID, authed, page.Limit32(), page.Offset32())
			}
		} else {
			cancel()
			<-counted // so it does not outlive the request
		}
	}
	if source == "local" {
		items, n, err := s.videosvc.SearchPublic(c.Request().Context(), q, filter, sortKey, viewerID, authed, page.Limit32(), page.Offset32())
		if err != nil {
			return err
		}
		total = n
		views = make([]videoView, 0, len(items))
		for _, it := range items {
			views = append(views, feedItemView(it))
		}
	}
	s.attachIPFSPinned(c.Request().Context(), views)
	s.gateCards(c.Request().Context(), anonymousCaller(c), views)
	// Additive: record the search as a behavioural event (async via the outbox).
	s.emitSearchSubmitted(c, q, len(views), source)
	if total.LowerBound {
		// The flag is about the count a client prints, which is total: a
		// service that ranked everything must not make a floor look exact.
		floor := true
		svcPaging.TotalIsLowerBound = &floor
	}
	if listed := int64(page.Offset + len(views)); source == "search" && len(views) > 0 && total.Rows <= listed {
		// Core counts the videos containing the exact phrase. The service also matches
		// separate and similar words, so it can list more than were counted.
		total.Rows = listed
		if svcPaging.HasMore != nil && *svcPaging.HasMore {
			total.Rows++ // at least one more: total stays above what was listed
			floor := true
			svcPaging.TotalIsLowerBound = &floor
		}
	}
	resp := videoSearchResponse{
		Query: q, CorrectedQuery: svcPaging.CorrectedQuery, Videos: views, pageMeta: page.meta(total.Rows),
		SearchTotal:       svcPaging.Total,
		TotalIsLowerBound: svcPaging.TotalIsLowerBound,
		HasMore:           svcPaging.HasMore,
	}
	if remoteCh != nil {
		resp.Remote = <-remoteCh // always delivers within the resolve deadline
	}
	return c.JSON(http.StatusOK, resp)
}

// searchServiceCanRank reports whether vidra-search can HONESTLY serve this
// request. It is the mechanism that keeps the two backends consistent.
//
// The service's contract is a ranked, already-paged id list over a corpus IT
// filtered — it accepts tag/category/language/license and nothing else, and
// core's job is to hydrate the window it returns. That shape supports exactly one
// ordering, its own relevance, and exactly the filters it knows.
//
// So a request that asks for anything else must not go there:
//
//   - A non-relevance sort is a total order over the whole matching set. The
//     service returns the top-N by RELEVANCE; re-sorting that truncated slice by
//     date or views produces "the newest of the 200 most relevant", which is a
//     different and wrong answer, and one that would silently change the day the
//     corpus grew past the over-fetch.
//   - A duration, publish-window, or tag-set filter is unknown to the service.
//     Core could re-apply it after hydration, but the service would still have
//     ranked and paged over the UNFILTERED corpus, so a narrow filter would
//     return a near-empty page next to a total saying there were hundreds.
//
// Both cases therefore run on local SQL, where the sort and every predicate are
// real — and they do so whether or not the service is healthy, so the answer
// does not depend on its state. The default relevance search with no new filter
// keeps its existing routing exactly.
func searchServiceCanRank(filter video.SearchFilter, sort string) bool {
	return sort == video.SearchSortRelevance && !filter.Narrows()
}

// serviceAnsweredNothingOnPageOne reports the one degenerate answer the service
// path cannot ship: a first page with nothing on it.
//
// It is deliberately narrow. `total` staying core's per-viewer count while the
// page holds fewer rows than that is the DESIGN (the service ranks and pages;
// the count is core's), so this must not fire on any non-empty page. And past
// the end of the ranked list an empty page is the correct answer — "you have run
// out of results" — so it is scoped to offset 0, where an empty page can only
// mean the service knows nothing about a corpus core can still search itself.
// The query is always non-empty here: the handler 400s on a blank ?q.
//
// The cost of being wrong in this direction is one extra SQL search on a query
// that genuinely matches nothing, which returns the same empty list either way.
func serviceAnsweredNothingOnPageOne(views []videoView, offset int) bool {
	return offset == 0 && len(views) == 0
}

// handleListChannelVideos lists a channel's videos. Behind optionalAuth: the
// channel owner sees all of their videos; everyone else sees only public ones.
//
// BREAKING: this is now paginated (?limit 1–100 default 20, ?offset) and returns
// a total. It previously returned EVERY video in the channel, so a channel with
// 50k videos serialised 50k rows on every page load. ?sort accepts
// published_at (oldest first) or -published_at (newest first, the default and
// the previous fixed behaviour) — the Latest/Oldest chips the channel page
// already shows.
func (s *Server) handleListChannelVideos(c *echo.Context) error {
	ctx := c.Request().Context()
	ch, err := s.channelsvc.GetByHandle(ctx, c.Param("handle"))
	if err != nil {
		return channelError(err) // ErrNotFound -> 404
	}
	userID, _, authed := principalFromContext(c)
	manages := authed && s.canManageChannelContent(ctx, userID, ch.ID)
	hidden, err := s.authsvc.AccountHidden(ctx, ch.OwnerID)
	if err != nil {
		return err
	}
	if !manages && ownerHidden(c, hidden, ch.OwnerID) {
		return channelError(channel.ErrNotFound)
	}

	page := parsePage(c, defaultVideoFeedLimit, maxVideoFeedLimit)
	sort := video.NormalizeChannelSort(c.QueryParam("sort"))
	var items []video.FeedItem
	var total int64
	// The owner and editor collaborators (migration 0097) see the full list
	// (drafts, scheduled, private); everyone else sees only public videos. Staff
	// get the full list too once the owner is hidden: the public one is empty
	// then, and they still have to review the channel.
	if manages || hidden {
		items, total, err = s.videosvc.ListByChannel(ctx, ch.ID, sort, page.Limit32(), page.Offset32())
	} else {
		// Everyone else gets the PUBLIC list, filtered for THEM: an owner this
		// viewer has muted or blocked drops out of it, the same per-viewer
		// clause the feed, search and the subscriptions list carry (A16
		// ruling). principalFromContext reports (uuid.Nil, false) for an
		// anonymous caller, which passes a NULL viewer to the query.
		viewerID, _, viewerAuthed := principalFromContext(c)
		items, total, err = s.videosvc.ListPublicByChannel(ctx, ch.ID, viewerID, viewerAuthed, s.effectiveHideSensitive(c), sort, page.Limit32(), page.Offset32())
	}
	if err != nil {
		return err
	}
	views := make([]videoView, 0, len(items))
	for _, it := range items {
		views = append(views, feedItemView(it))
	}
	s.attachIPFSPinned(c.Request().Context(), views)
	s.gateCards(c.Request().Context(), anonymousCaller(c), views)
	return c.JSON(http.StatusOK, videoListResponse{Videos: views, pageMeta: page.meta(total)})
}

// updateVideoRequest is the PATCH /api/v1/videos/{id} body. Fields are optional;
// only those present are changed.
type updateVideoRequest struct {
	Title       *string `json:"title"`
	Description *string `json:"description"`
	Privacy     *string `json:"privacy"`
	Category    *string `json:"category"`
	Language    *string `json:"language"`
	License     *string `json:"license"`
	// Support: nil leaves the support text unchanged; "" clears it.
	Support   *string    `json:"support"`
	Tags      *[]string  `json:"tags"`
	PublishAt *time.Time `json:"publish_at"`
	// OriginallyPublishedAt: when the video was first published elsewhere; nil
	// leaves it unchanged. Unlike PublishAt it carries no schedule and is not
	// range-checked — a date in the past is the normal case, and a source that
	// records a wrong one is not something this endpoint can adjudicate.
	OriginallyPublishedAt *time.Time `json:"originally_published_at"`
	IsSensitive           *bool      `json:"is_sensitive"`
	// SensitiveFlags: nil leaves the flags unchanged; a non-nil array replaces
	// them ([] clears). A non-empty set also marks the video sensitive.
	SensitiveFlags *[]string `json:"sensitive_flags"`
	// SensitiveReason: nil leaves the content-warning text unchanged; a non-nil
	// value sets it (an empty string clears it). Trimmed, capped at
	// maxSensitiveReasonLen.
	SensitiveReason *string `json:"sensitive_reason"`
	// CommentsPolicy / DownloadEnabled are the per-video publish policies
	// (config-parity W9); nil leaves each unchanged.
	CommentsPolicy  *string `json:"comments_policy"`
	DownloadEnabled *bool   `json:"download_enabled"`
	// PublishAfterTranscode: nil leaves the flag unchanged; a non-nil value sets
	// it. Setting it true on an already-published, not-yet-public video whose
	// transcode is still running holds the video until that transcode completes.
	PublishAfterTranscode *bool `json:"publish_after_transcode"`
	// ChannelID moves the video within its owner's channels (T20).
	// nil or the video's current channel leaves it where it is.
	ChannelID *string `json:"channel_id"`
}

func (r updateVideoRequest) Validate() []FieldError {
	if r.ChannelID != nil {
		if _, err := uuid.Parse(*r.ChannelID); err != nil {
			return []FieldError{{Field: "channel_id", Message: "must be a channel id"}}
		}
	}
	if r.Title == nil && r.Description == nil && r.Privacy == nil &&
		r.Category == nil && r.Language == nil && r.License == nil && r.Support == nil && r.Tags == nil &&
		r.PublishAt == nil && r.OriginallyPublishedAt == nil &&
		r.IsSensitive == nil && r.SensitiveFlags == nil && r.SensitiveReason == nil &&
		r.CommentsPolicy == nil && r.DownloadEnabled == nil && r.PublishAfterTranscode == nil &&
		r.ChannelID == nil {
		return []FieldError{{Field: "title", Message: "at least one updatable field is required"}}
	}
	var fes []FieldError
	if r.Title != nil {
		switch n := len(strings.TrimSpace(*r.Title)); {
		case n == 0:
			fes = append(fes, FieldError{Field: "title", Message: "must not be blank"})
		case n > 200:
			fes = append(fes, FieldError{Field: "title", Message: "must be at most 200 characters"})
		}
	}
	if r.Description != nil && len(*r.Description) > 5000 {
		fes = append(fes, FieldError{Field: "description", Message: "must be at most 5000 characters"})
	}
	if r.Privacy != nil && !validVideoPrivacy[*r.Privacy] {
		fes = append(fes, FieldError{Field: "privacy", Message: "must be one of public, unlisted, private, password"})
	}
	if r.CommentsPolicy != nil && !video.IsCommentsPolicy(*r.CommentsPolicy) {
		fes = append(fes, FieldError{Field: "comments_policy", Message: "must be one of enabled, disabled, requires_approval"})
	}
	if r.SensitiveReason != nil && len(strings.TrimSpace(*r.SensitiveReason)) > maxSensitiveReasonLen {
		fes = append(fes, FieldError{Field: "sensitive_reason", Message: "must be at most 280 characters"})
	}
	if r.SensitiveFlags != nil {
		fes = append(fes, validateSensitiveFlags(*r.SensitiveFlags)...)
	}
	// A provided taxonomy field must be a known, non-empty id (clearing to unset
	// is not supported via update).
	fes = append(fes, validateTaxonomy(pgconv.Deref(r.Category), pgconv.Deref(r.Language), pgconv.Deref(r.License))...)
	if r.Category != nil && *r.Category == "" {
		fes = append(fes, FieldError{Field: "category", Message: "unknown category"})
	}
	if r.Language != nil && *r.Language == "" {
		fes = append(fes, FieldError{Field: "language", Message: "unknown language"})
	}
	if r.License != nil && *r.License == "" {
		fes = append(fes, FieldError{Field: "license", Message: "unknown license"})
	}
	if r.Tags != nil {
		fes = append(fes, validateTags(*r.Tags)...)
	}
	fes = append(fes, validateSupport(r.Support)...)
	fes = append(fes, validatePublishAt(r.PublishAt)...)
	return fes
}

// handleUpdateVideo updates a video owned by the authenticated user. A
// moderator/admin may manage any local video.
func (s *Server) handleUpdateVideo(c *echo.Context) error {
	userID, role, err := mustPrincipal(c)
	if err != nil {
		return err
	}
	id, err := pathUUID(c, "id", "video not found")
	if err != nil {
		return err
	}
	var in updateVideoRequest
	if err := bindAndValidate(c, &in); err != nil {
		return err
	}
	v, err := s.applyVideoUpdate(c, userID, role, id, in)
	if err != nil {
		return err
	}
	view := newVideoView(v)
	s.attachVideoTags(c.Request().Context(), &view, v.ID)
	return c.JSON(http.StatusOK, view)
}

// applyVideoUpdate is the single-video PATCH pipeline shared by
// handleUpdateVideo and the studio bulk endpoint (handleBulkVideos): the
// ownership/collaborator/staff decision, the move check, the edge-purge
// snapshots, UpdateForActor, the watched-words re-flag, the audit rows and the
// post-write purge. The bulk path calls THIS, never a parallel copy, so every
// side effect of a single edit still fires per item. Errors come back already
// mapped to their HTTP form (videoError / ValidationError).
func (s *Server) applyVideoUpdate(c *echo.Context, userID uuid.UUID, role string, id uuid.UUID, in updateVideoRequest) (sqlcgen.Video, error) {
	// Staff (admin/moderator) manage any local video via the moderation escape;
	// an editor collaborator (migration 0097) manages their channel's videos.
	// managedOther gates the moderation audit — it stays staff-only, so an
	// editor's ordinary edit is not logged as a moderation action.
	staff := isStaff(role)
	canManage := staff
	managedOther := false
	var moveTo *uuid.UUID
	var moveFrom uuid.UUID
	if existing, lookupErr := s.videosvc.GetByID(c.Request().Context(), id); lookupErr == nil {
		if staff {
			managedOther = existing.OwnerID != userID
		} else if existing.OwnerID != userID {
			canManage = s.canManageChannelContent(c.Request().Context(), userID, existing.ChannelID)
		}
		// Staff manage both ends of a move. For everyone else, require owner
		// or editor access to both. The service checks the same-owner rule
		// for every caller, including staff.
		if in.ChannelID != nil {
			target := uuid.MustParse(*in.ChannelID) // Validate() proved it parses
			if target != existing.ChannelID && (canManage || existing.OwnerID == userID) {
				if !staff && !s.canManageChannelContent(c.Request().Context(), userID, target) {
					return sqlcgen.Video{}, echo.NewHTTPError(http.StatusNotFound, "channel not found")
				}
				moveTo, moveFrom = &target, existing.ChannelID
			}
		}
	} else if in.ChannelID != nil {
		return sqlcgen.Video{}, videoError(lookupErr)
	}
	// Snapshot before the write: a video that has already left the Eligible
	// fence can no longer answer "what could an anonymous visitor have
	// fetched?", which is the question the edge's contents answer
	// (media_purge.go).
	//
	// Only for a PATCH that could move it out of public+published, because the
	// snapshot costs a handful of reads and the overwhelmingly common edit is a
	// title or a description. THE INVARIANT: any future field that can change
	// privacy or state belongs in this list. Missing one is a missed purge, not
	// a wrong one — the post-update check below is what decides.
	var purge edgePurgeSnapshot
	// is_sensitive is in the list since the sensitive sign-in wall: flagging a
	// video while that wall is up takes it out of the fence like a privacy flip.
	if in.Privacy != nil || in.PublishAt != nil || in.PublishAfterTranscode != nil || in.IsSensitive != nil {
		purge = s.videoEdgePurgeSnapshot(c.Request().Context(), id)
	}
	// The download gates are a SECOND fence (publicDownload, downloads.go) and
	// this is a separate snapshot because it invalidates a strictly smaller set:
	// closing downloads leaves the video Eligible and watchable, so only the
	// original, the VP9 alternate and the HLS-remuxed derivatives became
	// unauthorized — not the ladder they sit inside. Taken whenever the field is
	// present; the snapshot itself returns empty if the gates were already shut,
	// and the post-update check below decides whether to fire.
	var downloadPurge edgePurgeSnapshot
	if in.DownloadEnabled != nil {
		downloadPurge = s.videoDownloadPurgeSnapshot(c.Request().Context(), id)
	}
	v, err := s.videosvc.UpdateForActor(c.Request().Context(), userID, id, video.UpdateInput{
		Title:           in.Title,
		Description:     in.Description,
		Privacy:         in.Privacy,
		Category:        in.Category,
		Language:        in.Language,
		License:         in.License,
		Support:         in.Support,
		Tags:            in.Tags,
		PublishAt:       in.PublishAt,
		IsSensitive:     in.IsSensitive,
		SensitiveFlags:  in.SensitiveFlags,
		SensitiveReason: in.SensitiveReason,
		CommentsPolicy:  in.CommentsPolicy,
		DownloadEnabled: in.DownloadEnabled,
		ChannelID:       moveTo,
		FromChannelID:   moveFrom,

		OriginallyPublishedAt: in.OriginallyPublishedAt,
		PublishAfterTranscode: in.PublishAfterTranscode,
	}, canManage)
	if err != nil {
		if errors.Is(err, video.ErrPublished) {
			return sqlcgen.Video{}, &ValidationError{Fields: []FieldError{{Field: "publish_at", Message: "cannot be set after the video is published"}}}
		}
		return sqlcgen.Video{}, videoError(err)
	}
	// Re-flag the edited metadata against the watched-words list (best-effort;
	// an edit can newly introduce a flagged term — §12).
	s.flagVideoWatchedWords(c.Request().Context(), v.ID, v.Title, v.Description)
	if moveTo != nil {
		s.audit(c, observability.ActionVideoMove, observability.ResultSuccess, userID.String(),
			"video="+id.String()+" from="+moveFrom.String()+" to="+moveTo.String())
	}
	if managedOther {
		s.audit(c, observability.ActionVideoUpdate, observability.ResultSuccess, userID.String(),
			"video="+id.String()+" fields="+strings.Join(updateVideoFieldNames(in), ","))
	}
	// The trigger is the LOSS of eligibility, not the PATCH. An ordinary title
	// edit must not cold-start the edge for the whole ladder; a flip to
	// private/unlisted — or out of `published` — is the moment every shared copy
	// became unauthorized.
	if !s.videoEdgeEligible(v.Privacy, v.State, v.IsSensitive) {
		s.purgeVideoEdgeCopies(c.Request().Context(), id, purge)
	} else if in.DownloadEnabled != nil && !s.publicDownloadOf(v.Privacy, v.State, v.IsSensitive, v.DownloadEnabled) {
		// Still Eligible, so the ladder stays legitimately cached and the branch
		// above correctly did nothing — but the download gate just shut, and the
		// master file is at a stable, publicly derivable key. publicDownload is
		// re-read from the WRITTEN row rather than trusted from the request,
		// because the instance-wide toggle is the other half of it: an admin can
		// close downloads globally while this PATCH opens them per-video, and the
		// visitor-facing answer is the AND of both.
		s.purgeVideoEdgeCopies(c.Request().Context(), id, downloadPurge)
	}
	return v, nil
}

// updateVideoFieldNames returns only the names present in a managed PATCH.
// Audit reasons must never include creator-authored values.
func updateVideoFieldNames(in updateVideoRequest) []string {
	fields := make([]string, 0, 9)
	if in.Title != nil {
		fields = append(fields, "title")
	}
	if in.Description != nil {
		fields = append(fields, "description")
	}
	if in.Privacy != nil {
		fields = append(fields, "privacy")
	}
	if in.Category != nil {
		fields = append(fields, "category")
	}
	if in.Language != nil {
		fields = append(fields, "language")
	}
	if in.License != nil {
		fields = append(fields, "license")
	}
	if in.Support != nil {
		fields = append(fields, "support")
	}
	if in.Tags != nil {
		fields = append(fields, "tags")
	}
	if in.PublishAt != nil {
		fields = append(fields, "publish_at")
	}
	if in.IsSensitive != nil {
		fields = append(fields, "is_sensitive")
	}
	if in.SensitiveFlags != nil {
		fields = append(fields, "sensitive_flags")
	}
	if in.SensitiveReason != nil {
		fields = append(fields, "sensitive_reason")
	}
	if in.CommentsPolicy != nil {
		fields = append(fields, "comments_policy")
	}
	if in.DownloadEnabled != nil {
		fields = append(fields, "download_enabled")
	}
	if in.PublishAfterTranscode != nil {
		fields = append(fields, "publish_after_transcode")
	}
	if in.ChannelID != nil {
		fields = append(fields, "channel_id")
	}
	return fields
}

// handleDeleteVideo deletes a video owned by the authenticated user. A
// moderator/admin may delete any local video; the audit actor remains the
// authenticated caller, never the video's owner.
func (s *Server) handleDeleteVideo(c *echo.Context) error {
	userID, role, err := mustPrincipal(c)
	if err != nil {
		return err
	}
	id, err := pathUUID(c, "id", "video not found")
	if err != nil {
		return err
	}
	if err := s.applyVideoDelete(c, userID, role, id); err != nil {
		return err
	}
	return c.NoContent(http.StatusNoContent)
}

// applyVideoDelete is the single-video DELETE pipeline shared by
// handleDeleteVideo and the studio bulk endpoint: the staff/editor decision,
// the edge-purge snapshot, DeleteForActor (whose onDelete hooks drive the
// federation Delete, search outbox and storage cleanup), the audit row and the
// post-delete purge. Errors come back already mapped to their HTTP form.
func (s *Server) applyVideoDelete(c *echo.Context, userID uuid.UUID, role string, id uuid.UUID) error {
	// Staff delete any local video (moderation escape); an editor collaborator
	// (migration 0097) deletes their channel's videos.
	ctx := c.Request().Context()
	staff := isStaff(role)
	canManage := staff
	if !staff {
		if v, lookupErr := s.videosvc.GetByID(ctx, id); lookupErr == nil && v.OwnerID != userID {
			canManage = s.canManageChannelContent(ctx, userID, v.ChannelID)
		}
	}
	// The edge may still be holding this video's bytes, and deleting the video
	// deletes the rows that NAME them — so the key set is snapshotted here and
	// invalidated after the delete commits (media_purge.go).
	purge := s.videoEdgePurgeSnapshot(ctx, id)
	if err := s.videosvc.DeleteForActor(ctx, userID, id, canManage); err != nil {
		return videoError(err)
	}
	s.audit(c, observability.ActionVideoDelete, observability.ResultSuccess, userID.String(), id.String())
	s.purgeVideoEdgeCopies(ctx, id, purge)
	return nil
}

// videoFileView is the public projection of a stored video file. The storage
// key is internal and deliberately not exposed, and so is the content hash
// (phase-2 storage, work item 2): it is an operational column for verified
// storage migration, it has states — empty, 'missing' — that mean nothing to a
// client, and the field list here is written out rather than embedded exactly so
// a new column cannot reach the wire by being added to the row.
type videoFileView struct {
	ID           string    `json:"id"`
	Kind         string    `json:"kind"`
	ContentType  string    `json:"content_type"`
	OriginalName string    `json:"original_name"`
	SizeBytes    int64     `json:"size_bytes"`
	CreatedAt    time.Time `json:"created_at"`
}

func newVideoFileView(f sqlcgen.VideoFile) videoFileView {
	return videoFileView{
		ID:           f.ID.String(),
		Kind:         f.Kind,
		ContentType:  f.ContentType,
		OriginalName: f.OriginalName,
		SizeBytes:    f.SizeBytes,
		CreatedAt:    f.CreatedAt,
	}
}

// uploadVideoFileResponse is returned by the original-file upload: the video in
// its new (processing) state plus the stored file's metadata.
type uploadVideoFileResponse struct {
	Video videoView     `json:"video"`
	File  videoFileView `json:"file"`
}

// handleUploadVideoFile stores the original file for a video owned by the
// authenticated user (multipart form field "file") and moves the video to
// processing. Non-owner/unknown video → 404 (existence is not leaked). When a
// storage quota applies to the caller, an upload that would not fit is refused
// up front with 422 quota_exceeded — the multipart part is already buffered by
// the form parse, so its size is authoritative (not a client-declared header).
func (s *Server) handleUploadVideoFile(c *echo.Context) error {
	userID, _, err := mustPrincipal(c)
	if err != nil {
		return err
	}
	if !s.uploadsEnabled() {
		return &FeatureDisabledError{Feature: "uploads"}
	}
	id, err := pathUUID(c, "id", "video not found")
	if err != nil {
		return err
	}
	fh, err := c.FormFile("file")
	if err != nil {
		return echo.NewHTTPError(http.StatusBadRequest, `multipart form field "file" is required`)
	}
	f, err := fh.Open()
	if err != nil {
		return err
	}
	defer func() { _ = f.Close() }()

	ctx := c.Request().Context()
	// Ownership before the quota check so a non-manager still sees 404, then the
	// quota BEFORE storing anything. The usage counts the current original even
	// when this upload replaces it — simple and conservative. An editor
	// collaborator (migration 0097) uploads AS the channel owner: the quota and
	// stored bytes count against the owner, which canManageVideo returns.
	mv, canManage := s.canManageVideo(ctx, userID, id)
	if !canManage {
		return echo.NewHTTPError(http.StatusNotFound, "video not found")
	}
	if qerr := s.checkUploadQuotas(ctx, mv.OwnerID, fh.Size); qerr != nil {
		return qerr
	}
	_, file, err := s.videosvc.AttachOriginal(ctx, mv.OwnerID, id, video.UploadInput{
		Filename:    fh.Filename,
		ContentType: fh.Header.Get("Content-Type"),
		Reader:      f,
	})
	if err != nil {
		return videoError(err)
	}
	// Finalise synchronously: probe (if configured) and publish or fail. Real
	// transcoding will move this off the request path; for now it is immediate.
	v, err := s.videosvc.Process(ctx, id, file.StorageKey)
	if err != nil {
		// A safety-scan rejection is the one Process failure the CREATOR has to
		// see. It used to be reported as a 201 carrying state:"failed" — which
		// is how A28 found the creator learning nothing at all — and it must not
		// become a scrubbed 500 either. 422 with the neutral sentence.
		var rejected *video.MalwareRejectedError
		if errors.As(err, &rejected) {
			return &SafetyScanRejectedError{}
		}
		return err
	}
	return c.JSON(http.StatusCreated, uploadVideoFileResponse{
		Video: newVideoView(v),
		File:  newVideoFileView(file),
	})
}

// thumbnailFrameRequest is the application/json variant of POST
// /videos/{id}/thumbnail (UPLOAD-04 / W2.C5): pick the poster from an exact frame
// of the processed original. The multipart image-upload variant is unchanged.
// at_seconds is a pointer so a missing field is distinguishable from 0.
type thumbnailFrameRequest struct {
	AtSeconds *float64 `json:"at_seconds"`
}

// handleSetVideoThumbnail sets a video's poster (owner only, behind requireAuth;
// non-owner/unknown → 404). It dispatches on Content-Type: an application/json
// body {at_seconds} extracts that exact frame from the processed original
// server-side (frame-pick); otherwise a multipart form field "file" stores a
// creator-supplied image, replacing any previous or auto-generated thumbnail.
// The upload is accepted by CONTENT, not filename: it is re-encoded to a bounded
// JPEG/PNG (anything that is not a still JPEG/PNG/WebP → 415, over the size or
// pixel limits → 413, a second upload in flight for the account → 429, a full
// decode budget → 503). identityImageBodyLimit caps the body before it is parsed.
func (s *Server) handleSetVideoThumbnail(c *echo.Context) error {
	userID, _, err := mustPrincipal(c)
	if err != nil {
		return err
	}
	id, err := pathUUID(c, "id", "video not found")
	if err != nil {
		return err
	}
	// Owner OR editor collaborator (migration 0097). Once authorized, the write
	// executes as the channel owner (v.OwnerID) — the id the owner-gated thumbnail
	// methods expect.
	v, canManage := s.canManageVideo(c.Request().Context(), userID, id)
	if !canManage {
		return echo.NewHTTPError(http.StatusNotFound, "video not found")
	}
	ct := strings.ToLower(strings.TrimSpace(c.Request().Header.Get(echo.HeaderContentType)))
	if strings.HasPrefix(ct, echo.MIMEApplicationJSON) {
		return s.setThumbnailFromFrame(c, v.OwnerID, id)
	}
	fh, err := c.FormFile("file")
	if err != nil {
		return echo.NewHTTPError(http.StatusBadRequest, `multipart form field "file" is required`)
	}
	f, err := fh.Open()
	if err != nil {
		return err
	}
	defer func() { _ = f.Close() }()

	// A CREATOR-SUPPLIED poster is scanned; the frame-pick branch above is not,
	// because that image is derived by this instance from an original the
	// scanner already cleared.
	data, err := readScannable(f, maxIdentityImageBytes)
	if err != nil {
		return err
	}
	if err := s.scanBeforeStore(c.Request().Context(), "video_thumbnail", data); err != nil {
		return err
	}
	// Re-encode to a bounded JPEG/PNG before it is stored (the same seam as
	// avatars and banners). The caller's slot is held until the poster is
	// stored; the stored name and content type come from the encoder, not from
	// the upload's filename or Content-Type.
	name, out, release, err := s.normalizeUploadedImage(c, userID, imagenorm.Poster, data)
	if err != nil {
		return err
	}
	defer release()
	file, err := s.videosvc.SetThumbnail(c.Request().Context(), v.OwnerID, id, video.UploadInput{
		Filename: name,
		Reader:   bytes.NewReader(out),
	})
	if err != nil {
		return videoError(err)
	}
	return c.JSON(http.StatusCreated, newVideoFileView(file))
}

// setThumbnailFromFrame handles the application/json variant of the thumbnail POST
// (W2.C5): it extracts the frame at at_seconds from the video's processed original
// and stores it as the poster. A missing/malformed body → 400; not owner/unknown
// → 404; no processed original yet → 409; at_seconds outside [0, duration) → 422;
// no server-side frame extractor → 503.
func (s *Server) setThumbnailFromFrame(c *echo.Context, userID, id uuid.UUID) error {
	var in thumbnailFrameRequest
	if err := c.Bind(&in); err != nil {
		return echo.NewHTTPError(http.StatusBadRequest, "malformed or invalid request body")
	}
	if in.AtSeconds == nil {
		return echo.NewHTTPError(http.StatusBadRequest, `"at_seconds" is required`)
	}
	file, err := s.videosvc.SetThumbnailFromFrame(c.Request().Context(), userID, id, *in.AtSeconds)
	if err != nil {
		return videoError(err)
	}
	return c.JSON(http.StatusCreated, newVideoFileView(file))
}

// handleStreamVideoOriginal serves a video's stored original file. Behind
// optionalAuth: ordinary playback visibility applies (public/unlisted to
// anyone, private only to the owner; otherwise 404). The manager-only metadata
// detail exception does not apply, and a video without a stored original is
// 404. Range requests are honoured for seeking when the backend exposes a
// filesystem path.
func (s *Server) handleStreamVideoOriginal(c *echo.Context) error {
	id, err := pathUUID(c, "id", "video not found")
	if err != nil {
		return err
	}
	v, err := s.videoVisibleForMedia(c, id)
	if err != nil {
		return err
	}
	viewerID, _, authed := principalFromContext(c)
	f, err := s.videosvc.FileForView(c.Request().Context(), id, viewerID, authed, "original")
	if err != nil {
		return videoError(err)
	}
	return s.serveMediaAsset(c, mediaAsset{
		key:         f.StorageKey,
		contentType: f.ContentType,
		class:       delivery.ClassOriginal,
		size:        f.SizeBytes,
		eligible:    s.videoEdgeEligible(v.Privacy, v.State, v.IsSensitive),
		notFound:    "video not found",
	})
}

// handleGetVideoThumbnail serves a video's generated poster image under the
// ordinary media visibility policy; a video without a stored thumbnail is 404.
func (s *Server) handleGetVideoThumbnail(c *echo.Context) error {
	id, err := pathUUID(c, "id", "video not found")
	if err != nil {
		return err
	}
	v, err := s.videoVisibleForMedia(c, id)
	if err != nil {
		return err
	}
	viewerID, _, authed := principalFromContext(c)
	f, err := s.videosvc.FileForView(c.Request().Context(), id, viewerID, authed, "thumbnail")
	if err != nil {
		return videoError(err)
	}
	// The bare thumbnail URL is stable and owners can replace its bytes, so it
	// cannot honestly be long-lived: the delivery policy gives it a short
	// browser-private reuse window, and never retains authenticated or
	// password-token media. Only the URL that names this row's bytes earns more
	// (thumbnail_version.go).
	a := mediaAsset{
		key:         f.StorageKey,
		contentType: f.ContentType,
		class:       delivery.ClassThumbnail,
		mirrorClass: ipfsmirror.ClassThumbnail,
		eligible:    s.videoEdgeEligible(v.Privacy, v.State, v.IsSensitive),
		notFound:    "video not found",
	}
	switch verdict, canonical := s.posterVersionVerdict(c, id, f.Sha256, a.eligible); verdict {
	case posterVersionStale:
		c.Response().Header().Set("Cache-Control", delivery.CacheNoStore)
		return c.Redirect(http.StatusTemporaryRedirect, canonical)
	case posterVersionCurrent:
		a.versioned, a.pinnedSHA256 = true, f.Sha256
	}
	return s.serveMediaAsset(c, a)
}

// serveStoredObjectNamed is the API-PROXY delivery source in code — the
// authoritative path every media route falls back to. It streams the object at
// key, reporting a missing object as a 404 with notFoundMsg (so avatar routes
// don't say "video not found").
// When the backend exposes a local path (storage.PathProvider) it uses
// http.ServeContent so Range, conditional, and 206 handling come for free.
// A backend without a path can still return a seekable reader from Open (the
// S3 backend does — seeks become ranged GETs), which gets the same
// http.ServeContent treatment, conditional requests included when the reader
// carries the store's validators (storage.ObjectValidators); only a plain
// reader degrades to a full-body 200.
func (s *Server) serveStoredObjectNamed(c *echo.Context, key, contentType, notFoundMsg string) error {
	return s.serveStoredObjectSlice(c, key, contentType, notFoundMsg, nil)
}

// serveStoredObjectSlice is serveStoredObjectNamed for a byte range of the
// object answered as a complete response (see hlsByteSliceParam); a nil slice
// is the whole object. A slice that is not wholly inside the object is a 404.
func (s *Server) serveStoredObjectSlice(c *echo.Context, key, contentType, notFoundMsg string, slice *objectSlice) error {
	if s.media == nil {
		return echo.NewHTTPError(http.StatusServiceUnavailable, "media storage not configured")
	}
	if contentType != "" {
		c.Response().Header().Set("Content-Type", contentType)
	}
	if pp, ok := s.media.(storage.PathProvider); ok {
		path, err := pp.Path(key)
		if err != nil {
			return mediaObjectNotFound(c, notFoundMsg)
		}
		file, err := os.Open(path)
		if err != nil {
			if os.IsNotExist(err) {
				return mediaObjectNotFound(c, notFoundMsg)
			}
			return err
		}
		defer func() { _ = file.Close() }()
		info, err := file.Stat()
		if err != nil {
			return err
		}
		if slice != nil {
			if slice.offset+slice.length > info.Size() {
				return mediaObjectNotFound(c, notFoundMsg)
			}
			http.ServeContent(c.Response(), c.Request(), info.Name(), info.ModTime(),
				io.NewSectionReader(file, slice.offset, slice.length))
			return nil
		}
		http.ServeContent(c.Response(), c.Request(), info.Name(), info.ModTime(), file)
		return nil
	}
	rc, err := s.media.Open(c.Request().Context(), key)
	if err != nil {
		if errors.Is(err, storage.ErrNotFound) {
			return mediaObjectNotFound(c, notFoundMsg)
		}
		return err
	}
	defer func() { _ = rc.Close() }()
	if rs, ok := rc.(io.ReadSeeker); ok {
		// The store's validators, when its reader carries them, are what make
		// a conditional request answerable with a 304. Every cache policy this
		// api emits ends in must-revalidate, so without them "revalidate" means
		// "send the whole object again" — to each browser, and to a CDN edge
		// for every object each time its window lapses. A reader with none
		// leaves the zero modtime, which suppresses conditional handling. The
		// name is unused because Content-Type is already set above.
		var (
			modTime time.Time
			etag    string
		)
		if v, ok := rc.(storage.ObjectValidators); ok {
			if tag := v.ETag(); tag != "" {
				// A slice is a different representation of the same object
				// version, so it must not share the whole object's tag.
				if slice != nil {
					tag += "-" + strconv.FormatInt(slice.offset, 10) + "_" + strconv.FormatInt(slice.length, 10)
				}
				etag = `"` + tag + `"`
			}
			modTime = v.ModTime()
		}
		if slice != nil {
			section, err := newSliceReadSeeker(rs, *slice)
			if errors.Is(err, errSliceOutOfRange) {
				return mediaObjectNotFound(c, notFoundMsg)
			}
			if err != nil {
				return err
			}
			rs = section
		}
		// Only once the response is known to be the object: a 404 for a slice
		// outside it must not carry a validator.
		if etag != "" {
			c.Response().Header().Set("ETag", etag)
		}
		http.ServeContent(c.Response(), c.Request(), "", modTime, rs)
		return nil
	}
	if slice != nil {
		// A reader that cannot seek cannot prove the slice is inside the
		// object before the status line is written; the playlist's own byte
		// ranges still work against such a store, so decline rather than risk
		// a truncated 200.
		return mediaObjectNotFound(c, notFoundMsg)
	}
	c.Response().WriteHeader(http.StatusOK)
	_, err = io.Copy(c.Response(), rc)
	return err
}

// handleRecordVideoView records a view of a video (deduped per viewer per window
// when Redis is wired). Behind optionalAuth, it retains ordinary playback
// visibility. Always 204 on success — whether or not the view was newly counted.
func (s *Server) handleRecordVideoView(c *echo.Context) error {
	id, err := pathUUID(c, "id", "video not found")
	if err != nil {
		return err
	}
	viewerID, _, authed := principalFromContext(c)
	if err := s.videosvc.RecordView(c.Request().Context(), id, viewerID, authed, viewerKey(c, viewerID, authed)); err != nil {
		return videoError(err)
	}
	return c.NoContent(http.StatusNoContent)
}

// viewerKey derives a stable, non-identifying key for the viewer: the user id
// when authenticated, else the client IP. It is hashed so raw IPs/ids are not
// used as Redis keys (PII minimisation).
func viewerKey(c *echo.Context, viewerID uuid.UUID, authed bool) string {
	var raw string
	if authed {
		raw = "u:" + viewerID.String()
	} else {
		raw = "ip:" + c.RealIP()
	}
	sum := sha256.Sum256([]byte(raw))
	return hex.EncodeToString(sum[:])
}

// videoHiddenByBlock reports whether videoID is blocked and therefore hidden from
// this caller. A blocked video is hidden from everyone except moderators/admins
// (who may still view it, e.g. to confirm before unblocking). When no moderation
// service is wired (some tests), nothing is blocked.
func (s *Server) videoHiddenByBlock(c *echo.Context, videoID uuid.UUID) (bool, error) {
	if s.moderationsvc == nil {
		return false, nil
	}
	blocked, err := s.moderationsvc.IsBlocked(c.Request().Context(), videoID)
	if err != nil || !blocked {
		return false, err
	}
	_, role, _ := principalFromContext(c)
	if isStaff(role) {
		return false, nil
	}
	return true, nil
}

// ownerHidden reports whether something is hidden from this caller because its
// owner is banned or closed. The lists already leave such owners out; this is
// the same rule for a direct link. Staff still see it, to review it.
func ownerHidden(c *echo.Context, inactive bool, ownerID uuid.UUID) bool {
	if !inactive {
		return false
	}
	userID, role, ok := principalFromContext(c)
	return !ok || (userID != ownerID && !isStaff(role))
}

// visibleChannel loads the :handle channel for a public read, answering 404 when
// its owner's content is hidden from this caller.
func (s *Server) visibleChannel(c *echo.Context) (sqlcgen.Channel, error) {
	ctx := c.Request().Context()
	ch, err := s.channelsvc.GetByHandle(ctx, c.Param("handle"))
	if err != nil {
		return ch, err
	}
	hidden, err := s.authsvc.AccountHidden(ctx, ch.OwnerID)
	if err != nil {
		return sqlcgen.Channel{}, err
	}
	if ownerHidden(c, hidden, ch.OwnerID) {
		return sqlcgen.Channel{}, channel.ErrNotFound
	}
	return ch, nil
}

// quarantineHidesVideo reports whether a quarantined video is hidden from this
// caller. Owners and moderation staff may inspect it.
func quarantineHidesVideo(c *echo.Context, state string, ownerID uuid.UUID) bool {
	if state != "quarantined" {
		return false
	}
	userID, role, ok := principalFromContext(c)
	return !ok || (userID != ownerID && !isStaff(role))
}

// scheduledHidesVideo keeps a scheduled video private until the publish
// sweeper flips it to published. Its owner may preview it meanwhile.
func scheduledHidesVideo(c *echo.Context, state string, ownerID uuid.UUID) bool {
	if state != "scheduled" {
		return false
	}
	userID, _, ok := principalFromContext(c)
	return !ok || userID != ownerID
}

// transcodingHidesVideo keeps a publish-after-transcode held video off public
// surfaces until its transcode completes and the release path publishes it.
// Owners and moderation staff may inspect it meanwhile (like quarantine — NOT
// scheduled's owner-only rule).
func transcodingHidesVideo(c *echo.Context, state string, ownerID uuid.UUID) bool {
	if state != "transcoding" {
		return false
	}
	userID, role, ok := principalFromContext(c)
	return !ok || (userID != ownerID && !isStaff(role))
}

// videoVisibleForRead resolves a video under the ordinary read/media policy: an
// unknown id → 404; a private video → owner only (else 404 so existence is not
// leaked); a blocked video → moderators only; quarantined → owner + moderators;
// scheduled → owner. GET /videos/{id} layers its metadata-only manager exception
// separately. On any failure this returns an *echo.HTTPError; otherwise it
// returns the joined video row.
func (s *Server) videoVisibleForRead(c *echo.Context, videoID uuid.UUID) (sqlcgen.GetVideoByIDRow, error) {
	v, err := s.videoReadBase(c, videoID)
	if err != nil {
		return sqlcgen.GetVideoByIDRow{}, err
	}
	// A password-protected video is gated to owner/moderators or a valid playback
	// token; everyone else gets 401 password_required (CORE-17 / W1.C2). This is
	// the deliberate exception to the 404-for-invisible rule so the watch page can
	// render an unlock prompt.
	if err := s.passwordGate(c, v.ID, v.Privacy, v.ShortCode, v.OwnerID); err != nil {
		return sqlcgen.GetVideoByIDRow{}, err
	}
	return v, nil
}

// videoVisibleForMedia adds a publication-state gate to ordinary metadata
// visibility. Draft/processing/failed public rows may remain readable as
// metadata for compatibility, but their stored bytes must never be public by
// UUID. Owners and moderation staff may inspect non-published media.
func (s *Server) videoVisibleForMedia(c *echo.Context, videoID uuid.UUID) (sqlcgen.GetVideoByIDRow, error) {
	v, err := s.videoVisibleForRead(c, videoID)
	if err != nil {
		return sqlcgen.GetVideoByIDRow{}, err
	}
	if v.State == "published" {
		return v, nil
	}
	userID, role, ok := principalFromContext(c)
	if ok && (userID == v.OwnerID || isStaff(role)) {
		return v, nil
	}
	// This refusal is TEMPORARY in a way the others are not: the same URL
	// answers 200 the moment the video (re)publishes. A shared cache that
	// stores a 404 would keep answering it after that — and after the purge a
	// re-upload fires, since the purge runs before the video is public again.
	// Set here, once, so every media route behind this gate inherits it; the
	// status and the body are the ordinary not-found, unchanged.
	c.Response().Header().Set("Cache-Control", "private, no-store")
	return sqlcgen.GetVideoByIDRow{}, echo.NewHTTPError(http.StatusNotFound, "video not found")
}

// videoReadBase applies the base read visibility (unknown id → 404; private →
// owner only; internal → any signed-in account, else 401 sign_in_required;
// blocked → moderators only; quarantined → owner + moderators;
// scheduled → owner) WITHOUT the password gate. GET /embed-privacy uses it so the
// embed page can read a password video's embed policy pre-unlock; every other
// read path wraps it via videoVisibleForRead (which adds the password gate).
func (s *Server) videoReadBase(c *echo.Context, videoID uuid.UUID) (sqlcgen.GetVideoByIDRow, error) {
	v, err := s.videosvc.GetByID(c.Request().Context(), videoID)
	if err != nil {
		if errors.Is(err, video.ErrNotFound) {
			return sqlcgen.GetVideoByIDRow{}, echo.NewHTTPError(http.StatusNotFound, "video not found")
		}
		return sqlcgen.GetVideoByIDRow{}, err
	}
	// A video behind the sensitive sign-in wall is read on the video-access
	// cookie too, for the reason an internal one is: a <video> or <img> cannot
	// send the bearer.
	gated := s.sensitiveGated(v.IsSensitive)
	if v.Privacy == "private" || v.Privacy == video.PrivacyInternal || v.State != "published" || gated || v.OwnerInactive {
		s.restoreVideoReadPrincipal(c)
	}
	// An internal video refused to an anonymous caller is answered LAST, after
	// the moderation gates below: a blocked or held internal video must stay the
	// same indistinguishable 404 as any other hidden one.
	signInRequired := false
	if userID, _, ok := principalFromContext(c); !video.PrivacyAdmits(v.Privacy, ok, userID == v.OwnerID) {
		if v.Privacy != video.PrivacyInternal {
			return sqlcgen.GetVideoByIDRow{}, echo.NewHTTPError(http.StatusNotFound, "video not found")
		}
		signInRequired = true
	}
	if hidden, err := s.videoHiddenByBlock(c, videoID); err != nil {
		return sqlcgen.GetVideoByIDRow{}, err
	} else if hidden {
		return sqlcgen.GetVideoByIDRow{}, echo.NewHTTPError(http.StatusNotFound, "video not found")
	}
	if ownerHidden(c, v.OwnerInactive, v.OwnerID) {
		return sqlcgen.GetVideoByIDRow{}, echo.NewHTTPError(http.StatusNotFound, "video not found")
	}
	if quarantineHidesVideo(c, v.State, v.OwnerID) {
		return sqlcgen.GetVideoByIDRow{}, echo.NewHTTPError(http.StatusNotFound, "video not found")
	}
	if scheduledHidesVideo(c, v.State, v.OwnerID) {
		return sqlcgen.GetVideoByIDRow{}, echo.NewHTTPError(http.StatusNotFound, "video not found")
	}
	if transcodingHidesVideo(c, v.State, v.OwnerID) {
		return sqlcgen.GetVideoByIDRow{}, echo.NewHTTPError(http.StatusNotFound, "video not found")
	}
	if rejectedHidesVideo(c, v.State, v.OwnerID) {
		return sqlcgen.GetVideoByIDRow{}, echo.NewHTTPError(http.StatusNotFound, "video not found")
	}
	// The sensitive sign-in wall is answered here too, after the same gates and
	// for the same reason: the 401 admits the video exists.
	if _, _, ok := principalFromContext(c); signInRequired || (gated && !ok) {
		return sqlcgen.GetVideoByIDRow{}, &SignInRequiredError{}
	}
	return v, nil
}

// rejectedHidesVideo keeps a REJECTED upload (quarantine sets state 'failed',
// not privacy) hidden from everyone but its owner and moderation staff. The
// detail route has always applied this rule in videoVisibleForDetail; it lives
// here too because GET /videos/{id}/embed-privacy reaches the row through
// videoReadBase, which knew about blocks, quarantine, scheduled and transcoding
// and not about 'failed' — so it answered 200 to an anonymous caller for a video
// the moderation queue had just refused (A16 slice 2, finding 5).
//
// Deliberately NOT extended to 'draft'/'processing': those stay readable as
// metadata by the compatibility rule videoVisibleForMedia documents, and the
// detail route answers 200 for them too. The two routes must agree, which is the
// whole point of the fix.
func rejectedHidesVideo(c *echo.Context, state string, ownerID uuid.UUID) bool {
	if state != "failed" {
		return false
	}
	userID, role, ok := principalFromContext(c)
	return !ok || (userID != ownerID && !isStaff(role))
}

// blockVideoRequest is the optional POST /admin/videos/{id}/block body; the reason
// is recorded for the audit trail (it may be empty).
type blockVideoRequest struct {
	Reason string `json:"reason"`
}

func (r blockVideoRequest) Validate() []FieldError {
	if len(r.Reason) > maxReportReasonLen {
		return []FieldError{{Field: "reason", Message: "must be at most 2000 characters"}}
	}
	return nil
}

// handleBlockVideo blocks a video so it disappears from public surfaces. Behind
// requireRole(admin, moderator). An unknown video is 404. Idempotent. Emits an
// audit event.
func (s *Server) handleBlockVideo(c *echo.Context) error {
	userID, _, err := mustPrincipal(c)
	if err != nil {
		return err
	}
	id, err := pathUUID(c, "id", "video not found")
	if err != nil {
		return err
	}
	var in blockVideoRequest
	if err := bindAndValidate(c, &in); err != nil {
		return err
	}
	// A block changes neither privacy nor state, so nothing about the row says
	// the edge must be evicted — but a blocked video that keeps streaming from a
	// CDN is not blocked. Snapshot before, invalidate after (media_purge.go).
	purge := s.videoEdgePurgeSnapshot(c.Request().Context(), id)
	// Read the owner BEFORE the block lands: afterwards every ordinary read path
	// (this one included) answers 404, so a lookup after the fact would find
	// nobody to notify. A miss here is not fatal — the block still applies and
	// the notification is best-effort, like every other Notify* call site.
	owner, ownerKnown := uuid.Nil, false
	if v, verr := s.videosvc.GetByID(c.Request().Context(), id); verr == nil {
		owner, ownerKnown = v.OwnerID, true
	}
	if err := s.moderationsvc.BlockVideo(c.Request().Context(), userID, id, strings.TrimSpace(in.Reason)); err != nil {
		if errors.Is(err, moderation.ErrVideoNotFound) {
			s.audit(c, observability.ActionVideoBlock, observability.ResultFailure, userID.String(), "not_found")
			return echo.NewHTTPError(http.StatusNotFound, "video not found")
		}
		return err
	}
	// A block changes no column the video service writes, so it is the one
	// takedown that has to tell the anonymous list cache itself.
	s.videosvc.InvalidateAnonymous()
	// THE MIRROR (2026-09-09 ruling; A31 clause 5). A block makes a video 404 on
	// every Vidra surface, but it changes neither privacy nor state, so nothing the
	// mirror's eligibility fence reads could see one: the video's ledger rows stayed
	// 'pinned' and its CIDs stayed retrievable from the public gateway — measured.
	// The ruling is that a block unpins exactly as a privacy flip does, so this is
	// the SAME seam a privacy flip uses (SyncVideoCounted → Route → unpin all),
	// reference-count-guarded in the worker like every other unpin. Best-effort: the
	// block itself has already landed, the eligibility sweep converges the ledger on
	// the next reconcile tick regardless, and a mirror hiccup must not fail a
	// takedown.
	unpinned := s.syncVideoMirror(c.Request().Context(), id, "block")
	s.auditEvent(c, audit.Event{
		Action: observability.ActionVideoBlock, Result: observability.ResultSuccess,
		ActorID: userID.String(), ResourceType: "video", ResourceID: id.String(),
		Metadata: []audit.MetadataField{{Key: "ipfs_unpinned", Value: strconv.Itoa(unpinned.Unpinned)}},
	})
	// Tell the creator. Before this, a block was invisible to the person it was
	// aimed at: the video 404'd for them too, it left every public surface, and
	// their own management listing still read "published". The notification is
	// deliberately neutral — no moderator, no reason — because whether a creator
	// may read the block reason is an open product ruling and the reason is
	// staff-only until it is settled.
	if ownerKnown && s.notifsvc != nil {
		if nerr := s.notifsvc.NotifyVideoBlocked(c.Request().Context(), owner, userID, id); nerr != nil {
			s.logger.WarnContext(c.Request().Context(), "notify video block failed", "error", nerr, "video_id", id)
		}
	}
	// Search: suppress the doc (search-service W4). Best-effort.
	s.searchEvents.EnqueueVideoSuppress(c.Request().Context(), id, searchevents.SuppressBlocked)
	// Federation: retract the video from remote followers (Delete + tombstone).
	// Best-effort — the block has landed and a delivery failure never undoes it.
	if s.videoFed != nil {
		if ferr := s.videoFed.UnfederateBlockedVideo(c.Request().Context(), id); ferr != nil {
			s.logger.WarnContext(c.Request().Context(), "federation unfederate on block failed", "error", ferr, "video_id", id)
		}
	}
	s.purgeVideoEdgeCopies(c.Request().Context(), id, purge)
	return c.NoContent(http.StatusNoContent)
}

// handleUnblockVideo lifts a video's block. Behind requireRole(admin, moderator).
// Idempotent (unblocking a video that is not blocked still succeeds). Emits an
// audit event.
func (s *Server) handleUnblockVideo(c *echo.Context) error {
	userID, _, err := mustPrincipal(c)
	if err != nil {
		return err
	}
	id, err := pathUUID(c, "id", "video not found")
	if err != nil {
		return err
	}
	lifted, err := s.moderationsvc.UnblockVideo(c.Request().Context(), id)
	if err != nil {
		return err
	}
	s.videosvc.InvalidateAnonymous()
	// Re-arm the mirror. This is the half A31 said "needs a path that does not
	// exist today": the ledger rows a block flipped to 'unpinning' end up
	// 'unpinned', which is terminal, so nothing would ever re-publish the video
	// without an explicit re-arm. SyncVideoCounted is that path — the same routing
	// call the publish hook makes — and it is the dead-letter re-arm route A31 did
	// verify works, reached from a different trigger.
	//
	// Guarded on `lifted` for the same reason the notification is: this route is
	// idempotent, and a second DELETE must not re-arm a mirror nothing changed.
	var rearmed ipfsmirror.SyncResult
	if lifted {
		rearmed = s.syncVideoMirror(c.Request().Context(), id, "unblock")
	}
	s.auditEvent(c, audit.Event{
		Action: observability.ActionVideoUnblock, Result: observability.ResultSuccess,
		ActorID: userID.String(), ResourceType: "video", ResourceID: id.String(),
		Metadata: []audit.MetadataField{{Key: "ipfs_rearmed", Value: strconv.Itoa(rearmed.Rearmed)}},
	})
	// Tell the creator their video is back. The block notice opened a loop this
	// closes: they were told their video had been taken down and then nothing at
	// all when it returned, so the only way to find out was to keep checking.
	//
	// Two details are load-bearing. The owner is read AFTER the unblock, the
	// mirror image of the block path — while the block stands every ordinary
	// read answers 404, so a lookup before the delete would find nobody. And it
	// fires only when a block was actually LIFTED: this route is idempotent, and
	// a second DELETE must not deliver a second "it's back". Best-effort, like
	// every other Notify* call site.
	if lifted && s.notifsvc != nil {
		if v, verr := s.videosvc.GetByID(c.Request().Context(), id); verr == nil {
			if nerr := s.notifsvc.NotifyVideoUnblocked(c.Request().Context(), v.OwnerID, userID, id); nerr != nil {
				s.logger.WarnContext(c.Request().Context(), "notify video unblock failed", "error", nerr, "video_id", id)
			}
		}
	}
	// Search: re-index the doc; the service recomputes eligibility from it
	// (search-service W4). Best-effort.
	s.searchEvents.EnqueueVideoUpsert(c.Request().Context(), id)
	// Federation: peers dropped the video on the block's Delete; re-announce it
	// (only when a block was actually lifted). Best-effort.
	if lifted && s.videoFed != nil {
		if ferr := s.videoFed.RefederateUnblockedVideo(c.Request().Context(), id); ferr != nil {
			s.logger.WarnContext(c.Request().Context(), "federation re-announce on unblock failed", "error", ferr, "video_id", id)
		}
	}
	return c.NoContent(http.StatusNoContent)
}

// videoFederator is the federation seam moderation blocks use: retract a blocked
// video from followers, re-announce it on unblock. *federation.Service satisfies
// it; nil (federation disabled) is a clean no-op.
type videoFederator interface {
	UnfederateBlockedVideo(ctx context.Context, videoID uuid.UUID) error
	RefederateUnblockedVideo(ctx context.Context, videoID uuid.UUID) error
}

// WithVideoFederation wires block/unblock federation. Pass it only when
// FEDERATION_ENABLED is on.
func WithVideoFederation(f videoFederator) Option {
	return func(s *Server) { s.videoFed = f }
}

// ipfsVideoSyncer is the mirror's re-evaluate-one-video seam, with the tally the
// moderation audit rows carry. *ipfsmirror.Service satisfies it; asserted rather
// than added to ipfsMirrorProvider so every existing fake keeps compiling and an
// install with no mirror is a clean no-op.
type ipfsVideoSyncer interface {
	SyncVideoCounted(ctx context.Context, videoID uuid.UUID) (ipfsmirror.SyncResult, error)
}

// syncVideoMirror re-runs the mirror's eligibility fence for one video and
// reports what it did. Best-effort by design: every caller has already committed
// the moderation decision, and the periodic eligibility sweep converges the ledger
// on the same facts whether or not this call lands, so a mirror error is logged
// and swallowed rather than failing a takedown or a release.
func (s *Server) syncVideoMirror(ctx context.Context, videoID uuid.UUID, trigger string) ipfsmirror.SyncResult {
	syncer, ok := s.ipfsmirrorsvc.(ipfsVideoSyncer)
	if !ok || s.ipfsmirrorsvc == nil {
		return ipfsmirror.SyncResult{}
	}
	res, err := syncer.SyncVideoCounted(ctx, videoID)
	if err != nil {
		s.logger.WarnContext(ctx, "ipfs mirror moderation sync failed",
			"error", err, "video_id", videoID, "trigger", trigger)
	}
	return res
}

// blockedVideoView is the moderation block-list projection of a blocked video.
type blockedVideoView struct {
	VideoID            string    `json:"video_id"`
	Title              string    `json:"title"`
	Privacy            string    `json:"privacy"`
	State              string    `json:"state"`
	ChannelHandle      string    `json:"channel_handle"`
	ChannelDisplayName string    `json:"channel_display_name"`
	Reason             string    `json:"reason"`
	BlockedBy          string    `json:"blocked_by,omitempty"`
	BlockedAt          time.Time `json:"blocked_at"`
}

// blockedVideoListResponse is the paginated moderation block-list.
type blockedVideoListResponse struct {
	Videos []blockedVideoView `json:"videos"`
	pageMeta
}

// handleListBlockedVideos returns currently-blocked videos (newest block first)
// for the moderation block-list. Behind requireRole(admin, moderator).
// Pagination via ?limit (1–100, default 20) and ?offset.
func (s *Server) handleListBlockedVideos(c *echo.Context) error {
	page := parsePage(c, defaultVideoFeedLimit, maxVideoFeedLimit)
	items, total, err := s.moderationsvc.ListBlocked(c.Request().Context(), page.Limit32(), page.Offset32())
	if err != nil {
		return err
	}
	views := make([]blockedVideoView, 0, len(items))
	for _, it := range items {
		views = append(views, blockedVideoView{
			VideoID:            it.VideoID.String(),
			Title:              it.Title,
			Privacy:            it.Privacy,
			State:              it.State,
			ChannelHandle:      it.ChannelHandle,
			ChannelDisplayName: it.ChannelDisplayName,
			Reason:             it.Reason,
			BlockedBy:          it.BlockedByUsername,
			BlockedAt:          it.BlockedAt,
		})
	}
	return c.JSON(http.StatusOK, blockedVideoListResponse{Videos: views, pageMeta: page.meta(total)})
}

// videoError maps video service sentinels to HTTP error envelopes. A non-owner
// sees 404 (not 403) so a private video's existence is not leaked; an owned but
// missing video is also 404.
func videoError(err error) error {
	var rre *video.ReplaceRejectedError
	if errors.As(err, &rre) {
		// A refused replacement source (malware scan / probe, W14): the video
		// and its current source are untouched; the reason is client-safe.
		return echo.NewHTTPError(http.StatusUnprocessableEntity, rre.Reason)
	}
	switch {
	case errors.Is(err, video.ErrReplaceConflict):
		return &ReplaceConflictError{}
	case errors.Is(err, video.ErrMoveRefused):
		return echo.NewHTTPError(http.StatusNotFound, "channel not found")
	case errors.Is(err, video.ErrNotFound):
		return echo.NewHTTPError(http.StatusNotFound, "video not found")
	case errors.Is(err, video.ErrForbidden):
		return echo.NewHTTPError(http.StatusNotFound, "video not found")
	case errors.Is(err, video.ErrUnsupportedMedia):
		return echo.NewHTTPError(http.StatusUnsupportedMediaType, "unsupported media type")
	case errors.Is(err, video.ErrPasswordRequired):
		return echo.NewHTTPError(http.StatusBadRequest, "a password-protected video needs at least one password")
	case errors.Is(err, video.ErrLastPassword):
		return echo.NewHTTPError(http.StatusConflict, "cannot remove the last password of a password-protected video")
	case errors.Is(err, video.ErrPasswordNotFound):
		return echo.NewHTTPError(http.StatusNotFound, "password not found")
	case errors.Is(err, video.ErrNoProcessedOriginal):
		return echo.NewHTTPError(http.StatusConflict, "the video has no processed original yet")
	case errors.Is(err, video.ErrThumbnailOutOfRange):
		return echo.NewHTTPError(http.StatusUnprocessableEntity, "at_seconds is outside the video duration")
	case errors.Is(err, video.ErrThumbnailUnavailable):
		return echo.NewHTTPError(http.StatusServiceUnavailable, "server-side frame extraction is not available")
	default:
		return err
	}
}

// validateSensitiveFlags rejects an unknown flag (silently dropping it would
// hide a typo that leaves the video unflagged).
func validateSensitiveFlags(flags []string) []FieldError {
	for _, f := range flags {
		if !video.IsSensitiveFlag(f) {
			return []FieldError{{Field: "sensitive_flags", Message: "must contain only violent, shocking, sex"}}
		}
	}
	return nil
}

// splitLanguages parses ?language: one id or a comma-separated list, trimmed,
// empties dropped.
func splitLanguages(raw string) []string {
	var out []string
	for _, l := range strings.Split(raw, ",") {
		if l = strings.TrimSpace(l); l != "" {
			out = append(out, l)
		}
	}
	return out
}
