package httpapi

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"runtime/debug"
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
	// busy holds the accounts with a decode in flight (one each), mapped to the
	// holder's token; mu guards it. Per process: with several API replicas an
	// account can hold one per replica.
	mu   sync.Mutex
	busy map[uuid.UUID]*slotHolder
}

// slotHolder identifies one admission, so a release frees only its own slot.
type slotHolder struct{ once sync.Once }

func newIdentityImageNorm() *identityImageNorm {
	return &identityImageNorm{normalize: imagenorm.Normalize, wait: identityImageWait, busy: map[uuid.UUID]*slotHolder{}}
}

// admit takes the account's single slot; the returned func releases it. The
// release is idempotent and frees only the slot it was issued for: calling it
// again, even after the account has been admitted anew, is a no-op rather than
// an over-free that would let a second upload run beside the current one.
func (n *identityImageNorm) admit(account uuid.UUID) (release func(), ok bool) {
	n.mu.Lock()
	defer n.mu.Unlock()
	if _, held := n.busy[account]; held {
		return nil, false
	}
	h := &slotHolder{}
	n.busy[account] = h
	return func() {
		h.once.Do(func() {
			n.mu.Lock()
			if n.busy[account] == h {
				delete(n.busy, account)
			}
			n.mu.Unlock()
		})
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

// imageBusyKey marks a request refused for a full decode budget, so
// requestLogger logs the 503 as the expected backpressure it is (WARN) rather
// than as a server error.
const imageBusyKey = "image_busy"

// normalizeIdentityImage re-encodes one scanned upload for account. It returns
// the stored filename (its extension is what the image service derives the
// object key and content type from), the bytes to store, and the release of the
// account's slot.
//
// The caller releases the slot only once the image is STORED, not when the
// decode returns: the stored key's extension depends on the content, so two
// overlapping replaces by one account would each start from the same old key
// and put different new ones, and the loser's object would be referenced by
// nothing. On an error the slot is already released and release is nil.
func (s *Server) normalizeIdentityImage(c *echo.Context, account uuid.UUID, kind string, data []byte) (name string, out []byte, release func(), err error) {
	return s.normalizeUploadedImage(c, account, identityImageNormClass(kind), data)
}

// normalizeUploadedImage is the one re-encode seam every image upload goes
// through (identity images, creator-uploaded video posters, playlist covers):
// the per-account slot, the bounded wait, the refusal codes and the metric are
// decided here once. class picks the size bound. The release contract is
// normalizeIdentityImage's: nil on error, otherwise the caller releases it only
// once the image is stored.
func (s *Server) normalizeUploadedImage(c *echo.Context, account uuid.UUID, class imagenorm.Class, data []byte) (name string, out []byte, release func(), err error) {
	n := s.imageNorm
	held, ok := n.admit(account)
	if !ok {
		// 429, not 503: the limit is this account's own, as with
		// too_many_active_uploads; 503 is kept for the server being full.
		return "", nil, nil, s.refuseIdentityImage(c, "account_in_flight", &ImageUploadInFlightError{})
	}
	// Every refusal below releases here, so none can lock the account out. A
	// panic before the slot is handed back to the caller (imagenorm recovers its
	// own decoder panics; this is defence in depth for anything outside that
	// recover) also releases it and becomes the generic could-not-process
	// answer. Because it is recovered here, Echo's Recover middleware never sees
	// it, so it is logged once at ERROR with the panic value's TYPE and a stack,
	// and counted under its own reason. The value is never logged or returned:
	// it can quote the upload's bytes.
	defer func() {
		if r := recover(); r != nil {
			name, out, release = "", nil, nil
			s.logger.ErrorContext(c.Request().Context(), "image normalise panicked",
				"panic_type", fmt.Sprintf("%T", r), "stack", string(debug.Stack()))
			err = s.refuseIdentityImage(c, "panic", errIdentityImageFailed)
		}
		if err != nil {
			held()
		}
	}()

	reqCtx := c.Request().Context()
	ctx, cancel := context.WithTimeout(reqCtx, n.wait)
	defer cancel()
	res, err := n.normalize(ctx, class, data)
	// The messages below are fixed: the decoder's error text describes the
	// upload's internals and is never sent to the client.
	switch {
	case err == nil:
	case reqCtx.Err() != nil:
		return "", nil, nil, reqCtx.Err() // the client went away; nothing was refused
	case errors.Is(err, imagenorm.ErrBusy), errors.Is(err, context.DeadlineExceeded):
		c.Set(imageBusyKey, true)
		return "", nil, nil, s.refuseIdentityImage(c, "busy", &ImageBusyError{})
	case errors.Is(err, imagenorm.ErrTooLarge):
		return "", nil, nil, s.refuseIdentityImage(c, "too_large",
			echo.NewHTTPError(http.StatusRequestEntityTooLarge, "the image dimensions are too large"))
	case errors.Is(err, imagenorm.ErrUnsupported):
		return "", nil, nil, s.refuseIdentityImage(c, "unsupported",
			echo.NewHTTPError(http.StatusUnsupportedMediaType, "unsupported media type"))
	default:
		return "", nil, nil, s.refuseIdentityImage(c, "error", errIdentityImageFailed)
	}
	// The image service names the object and its content type from the
	// extension, so the two must agree with what was actually encoded.
	if ct, ok := media.ContentTypeForImageExt(res.Ext); !ok || ct != res.ContentType {
		return "", nil, nil, s.refuseIdentityImage(c, "error", errIdentityImageFailed)
	}
	return "image" + res.Ext, res.Data, held, nil
}

var errIdentityImageFailed = echo.NewHTTPError(http.StatusInternalServerError, "the image could not be processed")

// refuseIdentityImage counts a refusal (reason is one of a fixed set, never
// request-derived) and returns refusal, with Retry-After on the two answers a
// retry can change.
func (s *Server) refuseIdentityImage(c *echo.Context, reason string, refusal error) error {
	if s.metrics != nil {
		s.metrics.IncImageNormalizeRefused(reason)
	}
	switch refusal.(type) {
	case *ImageBusyError, *ImageUploadInFlightError:
		c.Response().Header().Set("Retry-After", strconv.Itoa(identityImageRetryAfter))
	}
	return refusal
}
