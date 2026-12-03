package httpapi

import (
	"context"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/labstack/echo/v5"

	"github.com/vidra/vidra-core/internal/imagenorm"
	"github.com/vidra/vidra-core/internal/media"
	"github.com/vidra/vidra-core/internal/profileimage"
)

// Identity images (account, channel and instance avatars, banners and logos)
// are re-encoded before they are stored. What an uploader sends is decoded,
// bounded to the size its slot is ever shown at, and written out as a fresh
// JPEG or PNG — so the stored object is an image this server produced, with no
// metadata, at a known size and of a known type, rather than whatever bytes
// arrived under an image-looking filename.
//
// imagenorm bounds the memory of a decode; what it asks of its caller is here:
// a byte cap applied before the body is buffered, a bounded wait for its shared
// decode budget, one decode in flight per account, and a count of refusals.

const (
	// identityImageWait bounds the wait for the shared decode budget. Past it
	// the upload is told to come back (503 + Retry-After) rather than holding a
	// connection and its buffered body for as long as the queue lasts.
	identityImageWait = 3 * time.Second
	// identityImageFormOverhead is the room the multipart framing (boundaries,
	// part headers) gets on top of the image cap in the request-body limit.
	identityImageFormOverhead = 64 << 10
	// identityImageRetryAfter is the Retry-After (seconds) on a busy refusal.
	identityImageRetryAfter = 5
)

type identityImageNorm struct {
	// normalize is imagenorm.Normalize; a field so tests can stand in for the
	// decoder's verdicts.
	normalize func(ctx context.Context, class imagenorm.Class, src []byte) (imagenorm.Result, error)
	wait      time.Duration
	// busy holds the accounts with a decode in flight (one each); mu guards it.
	// Per process: with several API replicas an account can hold one per replica.
	mu   sync.Mutex
	busy map[uuid.UUID]struct{}
}

func newIdentityImageNorm() *identityImageNorm {
	return &identityImageNorm{normalize: imagenorm.Normalize, wait: identityImageWait, busy: map[uuid.UUID]struct{}{}}
}

// admit takes the account's single slot; the returned func releases it.
func (n *identityImageNorm) admit(account uuid.UUID) (release func(), ok bool) {
	n.mu.Lock()
	defer n.mu.Unlock()
	if _, held := n.busy[account]; held {
		return nil, false
	}
	n.busy[account] = struct{}{}
	return func() {
		n.mu.Lock()
		delete(n.busy, account)
		n.mu.Unlock()
	}, true
}

// identityImageBodyLimit caps the request body of an identity-image upload at
// the image cap plus multipart framing, BEFORE the multipart parser reads it:
// the general body limit is an operator setting and may be far larger, and the
// parser buffers a part in memory before any per-part check can run.
func identityImageBodyLimit() echo.MiddlewareFunc {
	return limitBodyTo(func() int64 { return maxIdentityImageBytes + identityImageFormOverhead })
}

// identityImageNormClass picks the size bound for a slot. kind is the scan/audit
// kind ("user_avatar", "channel_banner", "instance_favicon", ...).
func identityImageNormClass(kind string) imagenorm.Class {
	switch {
	case strings.HasSuffix(kind, "_"+profileimage.KindBanner):
		return imagenorm.Banner
	case strings.HasSuffix(kind, "_"+profileimage.KindAvatar):
		return imagenorm.Avatar
	case strings.HasSuffix(kind, "_"+profileimage.KindLogoOpengraph):
		// The share-card image is shown wide (1200x630 is the norm); the square
		// logo bound would shrink it to half that.
		return imagenorm.Poster
	default:
		return imagenorm.Logo
	}
}

// normalizeIdentityImage re-encodes one scanned upload for account. It returns
// the stored filename (its extension is what the image service derives the
// object key and content type from) and the bytes to store.
func (s *Server) normalizeIdentityImage(c *echo.Context, account uuid.UUID, kind string, data []byte) (string, []byte, error) {
	n := s.imageNorm
	release, ok := n.admit(account)
	if !ok {
		// 429, not 503: the limit is this account's own, as with
		// too_many_active_uploads; 503 is kept for the server being full.
		return "", nil, s.refuseIdentityImage(c, "account_in_flight", http.StatusTooManyRequests, true,
			"an image upload for this account is already being processed; try again in a moment")
	}
	defer release()

	reqCtx := c.Request().Context()
	ctx, cancel := context.WithTimeout(reqCtx, n.wait)
	defer cancel()
	res, err := n.normalize(ctx, identityImageNormClass(kind), data)
	// The messages below are fixed: the decoder's error text describes the
	// upload's internals and is never sent to the client.
	switch {
	case err == nil:
	case reqCtx.Err() != nil:
		return "", nil, reqCtx.Err() // the client went away; nothing was refused
	case errors.Is(err, imagenorm.ErrBusy), errors.Is(err, context.DeadlineExceeded):
		return "", nil, s.refuseIdentityImage(c, "busy", http.StatusServiceUnavailable, true,
			"the server is busy processing images; try again shortly")
	case errors.Is(err, imagenorm.ErrTooLarge):
		return "", nil, s.refuseIdentityImage(c, "too_large", http.StatusRequestEntityTooLarge, false,
			"the image dimensions are too large")
	case errors.Is(err, imagenorm.ErrUnsupported):
		return "", nil, s.refuseIdentityImage(c, "unsupported", http.StatusUnsupportedMediaType, false,
			"unsupported media type")
	default:
		return "", nil, s.refuseIdentityImage(c, "error", http.StatusInternalServerError, false,
			"the image could not be processed")
	}
	// The image service names the object and its content type from the
	// extension, so the two must agree with what was actually encoded.
	if ct, ok := media.ContentTypeForImageExt(res.Ext); !ok || ct != res.ContentType {
		return "", nil, s.refuseIdentityImage(c, "error", http.StatusInternalServerError, false,
			"the image could not be processed")
	}
	return "image" + res.Ext, res.Data, nil
}

// refuseIdentityImage counts a refusal (reason is one of a fixed set, never
// request-derived) and builds its envelope.
func (s *Server) refuseIdentityImage(c *echo.Context, reason string, status int, retry bool, msg string) error {
	if s.metrics != nil {
		s.metrics.IncImageNormalizeRefused(reason)
	}
	if retry {
		c.Response().Header().Set("Retry-After", strconv.Itoa(identityImageRetryAfter))
	}
	return echo.NewHTTPError(status, msg)
}
