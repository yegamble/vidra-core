package httpapi

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"time"

	"github.com/google/uuid"
	"github.com/labstack/echo/v5"

	"github.com/vidra/vidra-core/internal/delivery"
	"github.com/vidra/vidra-core/internal/profileimage"
	"github.com/vidra/vidra-core/internal/store/sqlcgen"
)

// profileImageView is the public projection of a stored avatar/banner. The
// storage key is internal and deliberately not exposed.
type profileImageView struct {
	Kind        string    `json:"kind"`
	ContentType string    `json:"content_type"`
	SizeBytes   int64     `json:"size_bytes"`
	CreatedAt   time.Time `json:"created_at"`
	UpdatedAt   time.Time `json:"updated_at"`
}

func newProfileImageView(img profileimage.Image) profileImageView {
	return profileImageView{
		Kind:        img.Kind,
		ContentType: img.ContentType,
		SizeBytes:   img.SizeBytes,
		CreatedAt:   img.CreatedAt,
		UpdatedAt:   img.UpdatedAt,
	}
}

// handleSetMyImage stores the caller's own avatar/banner (multipart form field
// "file"; a JPEG, PNG or still WebP by content → otherwise 415), re-encoded
// before it is stored and replacing any previous one. Behind requireAuth and
// identityImageBodyLimit.
func (s *Server) handleSetMyImage(kind string) echo.HandlerFunc {
	return func(c *echo.Context) error {
		userID, _, err := mustPrincipal(c)
		if err != nil {
			return err
		}
		in, cleanup, err := s.imageUploadInput(c, "user_"+kind)
		if err != nil {
			return err
		}
		defer cleanup()
		ctx := c.Request().Context()
		// Snapshot the OLD key before the write (media_purge.go): a same-
		// extension re-upload overwrites that very key in place, and an
		// extension change deletes its blob — either way it is the key the
		// edge cached, and after the service call the row no longer names it.
		oldPath := s.userImageEdgePath(ctx, userID, kind)
		img, err := s.imagesvc.SetUserImage(ctx, userID, kind, in)
		if err != nil {
			return profileImageError(err, kind)
		}
		s.purgeEdgePath(ctx, kind, userID, oldPath)
		return c.JSON(http.StatusCreated, newProfileImageView(img))
	}
}

// handleDeleteMyImage removes the caller's own avatar/banner (row + stored
// object). Behind requireAuth; 404 when none is set.
func (s *Server) handleDeleteMyImage(kind string) echo.HandlerFunc {
	return func(c *echo.Context) error {
		userID, _, err := mustPrincipal(c)
		if err != nil {
			return err
		}
		ctx := c.Request().Context()
		// Snapshot before the delete removes row and blob (media_purge.go).
		oldPath := s.userImageEdgePath(ctx, userID, kind)
		if err := s.imagesvc.DeleteUserImage(ctx, userID, kind); err != nil {
			return profileImageError(err, kind)
		}
		s.purgeEdgePath(ctx, kind, userID, oldPath)
		return c.NoContent(http.StatusNoContent)
	}
}

// handleGetUserImage serves a user's avatar/banner publicly, with the content
// type derived at upload time. 404 when the user is unknown or has none set.
func (s *Server) handleGetUserImage(kind string) echo.HandlerFunc {
	return func(c *echo.Context) error {
		id, err := pathUUID(c, "id", kind+" not found")
		if err != nil {
			return err
		}
		img, err := s.imagesvc.UserImage(c.Request().Context(), id, kind)
		if err != nil {
			return unsetIdentityImage(c, err, kind)
		}
		// Identity images have no privacy dimension: the route is public by
		// construction (an unknown user or an unset image is 404 before we get
		// here), so eligibility is unconditional — matching the unconditional
		// IPFS redirect this replaces.
		return s.serveMediaAsset(c, mediaAsset{
			key:         img.StorageKey,
			contentType: img.ContentType,
			class:       identityImageClass(kind),
			mirrorClass: identityIPFSClass("user", kind),
			eligible:    true,
			notFound:    kind + " not found",
		})
	}
}

// handleSetChannelImage stores a channel's avatar/banner (owner only). A
// non-owner or unknown handle is 404 so the route does not reveal whether the
// caller could act on it. Same multipart/type gate as the user routes.
func (s *Server) handleSetChannelImage(kind string) echo.HandlerFunc {
	return func(c *echo.Context) error {
		ch, err := s.ownedChannel(c)
		if err != nil {
			return err
		}
		in, cleanup, err := s.imageUploadInput(c, "channel_"+kind)
		if err != nil {
			return err
		}
		defer cleanup()
		ctx := c.Request().Context()
		// Same pre-write snapshot as the user path (media_purge.go).
		oldPath := s.channelImageEdgePath(ctx, ch.ID, ch.Handle, kind)
		img, err := s.imagesvc.SetChannelImage(ctx, ch.ID, kind, in)
		if err != nil {
			return profileImageError(err, kind)
		}
		s.purgeEdgePath(ctx, kind, ch.ID, oldPath)
		return c.JSON(http.StatusCreated, newProfileImageView(img))
	}
}

// handleDeleteChannelImage removes a channel's avatar/banner (owner only;
// non-owner/unknown handle → 404). 404 when none is set.
func (s *Server) handleDeleteChannelImage(kind string) echo.HandlerFunc {
	return func(c *echo.Context) error {
		ch, err := s.ownedChannel(c)
		if err != nil {
			return err
		}
		ctx := c.Request().Context()
		// Snapshot before the delete removes row and blob (media_purge.go).
		oldPath := s.channelImageEdgePath(ctx, ch.ID, ch.Handle, kind)
		if err := s.imagesvc.DeleteChannelImage(ctx, ch.ID, kind); err != nil {
			return profileImageError(err, kind)
		}
		s.purgeEdgePath(ctx, kind, ch.ID, oldPath)
		return c.NoContent(http.StatusNoContent)
	}
}

// handleGetChannelImage serves a channel's avatar/banner publicly. 404 when
// the channel is unknown or has none set.
func (s *Server) handleGetChannelImage(kind string) echo.HandlerFunc {
	return func(c *echo.Context) error {
		ch, err := s.channelsvc.GetByHandle(c.Request().Context(), c.Param("handle"))
		if err != nil {
			return channelError(err) // ErrNotFound -> 404
		}
		img, err := s.imagesvc.ChannelImage(c.Request().Context(), ch.ID, kind)
		if err != nil {
			return unsetIdentityImage(c, err, kind)
		}
		return s.serveMediaAsset(c, mediaAsset{
			key:         img.StorageKey,
			contentType: img.ContentType,
			class:       identityImageClass(kind),
			mirrorClass: identityIPFSClass("channel", kind),
			eligible:    true,
			notFound:    kind + " not found",
		})
	}
}

// unsetIdentityImage is profileImageError for the two public image routes, with
// one addition: "no image is set" is given the cache window the image itself
// would have had.
//
// A page asks for these without knowing the answer — a video card has its
// channel's handle, not its has_avatar flag — so on an instance where most
// channels never set an avatar, 404 is what most of those requests get, and
// with no policy on it every card on every page view asked again.
//
// This is NOT mediaObjectNotFound's case, which must stay uncached: there a row
// says the bytes exist and the store disagrees, a gap that should heal the
// moment it is repaired. Here the row's absence IS the state. It changes when
// the owner uploads, and an image that is replaced is already allowed to be
// stale for exactly this long.
//
// Two limits on that. Only a lookup that FOUND NO ROW is cached — a lookup that
// failed is not an answer (profileimage keeps the two apart). And on the user
// route an id nobody holds gets the same cached 404, since the image table is
// all this handler consults; the policy is private, so that costs one browser
// one entry and tells it nothing the uncached 404 did not.
func unsetIdentityImage(c *echo.Context, err error, kind string) error {
	if errors.Is(err, profileimage.ErrNotFound) {
		c.Response().Header().Set("Cache-Control",
			delivery.CacheControl(identityImageClass(kind), false, credentialedMediaRequest(c), false))
	}
	return profileImageError(err, kind)
}

// identityImageClass maps the avatar/banner route kind onto its delivery class
// (they share a cache policy today, but they are distinct assets and the CDN
// wave will want to tell them apart).
func identityImageClass(kind string) delivery.Class {
	if kind == profileimage.KindBanner {
		return delivery.ClassBanner
	}
	return delivery.ClassAvatar
}

// ownedChannel resolves the :handle channel and requires the caller to own it.
// Unknown handle AND non-owner both yield 404 (mirroring the videos convention:
// a mutating route does not reveal whether the caller could act on the target).
func (s *Server) ownedChannel(c *echo.Context) (sqlcgen.Channel, error) {
	userID, _, err := mustPrincipal(c)
	if err != nil {
		return sqlcgen.Channel{}, err
	}
	ch, err := s.channelsvc.GetByHandle(c.Request().Context(), c.Param("handle"))
	if err != nil || ch.OwnerID != userID {
		return sqlcgen.Channel{}, echo.NewHTTPError(http.StatusNotFound, "channel not found")
	}
	return ch, nil
}

// imageUploadInput reads the multipart "file" part into an UploadInput, SCANNED
// and then RE-ENCODED (identity_image_normalize.go). The returned cleanup
// releases the account's one upload slot; the caller defers it so the slot is
// held until the image is stored and the old one purged.
//
// The part is read fully into memory and scanned before it becomes a reader: an
// identity image is small, and — unlike the video path, which stores first and
// deletes a rejected original afterwards — there is no reason to let a refused
// avatar touch the object store at all. A28 found every one of these routes
// storing unscanned. The scan sees the bytes as uploaded; only the re-encoded
// image is stored, and its filename (hence object key and content type) comes
// from the encoder, not from the upload.
func (s *Server) imageUploadInput(c *echo.Context, kind string) (profileimage.UploadInput, func(), error) {
	account, _, err := mustPrincipal(c)
	if err != nil {
		return profileimage.UploadInput{}, nil, err
	}
	fh, err := c.FormFile("file")
	if errors.Is(err, echo.ErrStatusRequestEntityTooLarge) {
		return profileimage.UploadInput{}, nil, echo.ErrStatusRequestEntityTooLarge // identityImageBodyLimit, mid-read
	}
	if err != nil {
		return profileimage.UploadInput{}, nil, echo.NewHTTPError(http.StatusBadRequest, `multipart form field "file" is required`)
	}
	f, err := fh.Open()
	if err != nil {
		return profileimage.UploadInput{}, nil, err
	}
	defer func() { _ = f.Close() }()
	data, err := readScannable(f, maxIdentityImageBytes)
	if err != nil {
		return profileimage.UploadInput{}, nil, err
	}
	if err := s.scanBeforeStore(c.Request().Context(), kind, data); err != nil {
		return profileimage.UploadInput{}, nil, err
	}
	name, out, release, err := s.normalizeIdentityImage(c, account, kind, data)
	if err != nil {
		return profileimage.UploadInput{}, nil, err
	}
	return profileimage.UploadInput{Filename: name, Reader: bytes.NewReader(out)}, release, nil
}

// maxIdentityImageBytes bounds an avatar/banner/logo upload, for every slot.
// identityImageBodyLimit applies it (plus multipart framing) to the request
// body before the form is parsed; the per-part check in imageUploadInput is the
// exact figure.
const maxIdentityImageBytes = 8 << 20 // 8 MiB

// profileImageError maps profile-image service sentinels to HTTP error
// envelopes. kind names the asset in the 404 message ("avatar not found").
func profileImageError(err error, kind string) error {
	switch {
	case errors.Is(err, profileimage.ErrNotFound):
		return echo.NewHTTPError(http.StatusNotFound, kind+" not found")
	case errors.Is(err, profileimage.ErrUnsupportedMedia):
		return echo.NewHTTPError(http.StatusUnsupportedMediaType, "unsupported media type")
	case errors.Is(err, profileimage.ErrStorageUnavailable):
		return echo.NewHTTPError(http.StatusServiceUnavailable, "media storage not configured")
	default:
		return err
	}
}

// attachUserImageFlags populates a user view's has_avatar/has_banner when the
// profile-image service is wired (nil-safe: the flags stay omitted otherwise).
func (s *Server) attachUserImageFlags(ctx context.Context, v *userView, userID uuid.UUID) {
	if s.imagesvc == nil {
		return
	}
	avatar := s.imagesvc.HasUserImage(ctx, userID, profileimage.KindAvatar)
	banner := s.imagesvc.HasUserImage(ctx, userID, profileimage.KindBanner)
	v.HasAvatar, v.HasBanner = &avatar, &banner
}

// channelViewFor builds a channel view, decorated with has_avatar/has_banner
// when the profile-image service is wired (the flags stay omitted otherwise).
func (s *Server) channelViewFor(ctx context.Context, ch sqlcgen.Channel, followerCount int64) channelView {
	v := newChannelView(ch, followerCount)
	if s.imagesvc == nil {
		return v
	}
	avatar := s.imagesvc.HasChannelImage(ctx, ch.ID, profileimage.KindAvatar)
	banner := s.imagesvc.HasChannelImage(ctx, ch.ID, profileimage.KindBanner)
	v.HasAvatar, v.HasBanner = &avatar, &banner
	return v
}

// channelViewsFor is channelViewFor for a page of channels: the same views with
// the same has_avatar/has_banner flags, resolved in one query for the page
// instead of two per channel. followerCount(i) is the count for chans[i].
func (s *Server) channelViewsFor(ctx context.Context, chans []sqlcgen.Channel, followerCount func(i int) int64) []channelView {
	views := make([]channelView, len(chans))
	for i, ch := range chans {
		views[i] = newChannelView(ch, followerCount(i))
	}
	if s.imagesvc == nil || len(chans) == 0 {
		return views
	}
	ids := make([]uuid.UUID, len(chans))
	for i, ch := range chans {
		ids[i] = ch.ID
	}
	flags := s.imagesvc.ChannelImageFlags(ctx, ids)
	for i, ch := range chans {
		f := flags[ch.ID]
		views[i].HasAvatar, views[i].HasBanner = &f.Avatar, &f.Banner
	}
	return views
}
