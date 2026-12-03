package httpapi

import (
	"errors"
	"net/http"

	"github.com/labstack/echo/v5"

	"github.com/vidra/vidra-core/internal/delivery"
)

// This file classifies routes by SHAPE rather than by feature, because two
// pieces of middleware need the same distinction and must never drift apart:
//
//   - the rate limiter (rateLimit): a media GET is a cheap, cacheable blob read
//     that a single page view fans out ~20 of, so it cannot share the API's
//     per-minute budget;
//   - the request deadline (requestDeadline): a media GET or an upload PUT is
//     bounded by the CLIENT'S LINK SPEED, not by server work, so it cannot share
//     the API's 30s deadline.
//
// The sets hold Echo route TEMPLATES (c.Path()), never raw URLs — matching on
// the template is exact and allocation-free, and it cannot be fooled by a
// crafted path. Every entry must correspond to a live registration in routes();
// TestMediaRouteTemplatesAreRegistered proves that, so a renamed route fails the
// gate instead of silently losing its exemption.

// mediaRouteTemplates are the GET routes that stream stored blobs: thumbnails
// and other page-fan-out images, HLS playlists/segments, storyboards, captions,
// originals and downloads. They get the media rate-limit budget and the long
// request deadline.
//
// Deliberately EXCLUDED: GET /api/v1/videos/:id/download (a JSON listing of the
// available downloads, not a blob) and every write route.
var mediaRouteTemplates = map[string]struct{}{
	"/api/v1" + referencePlaybackRoute: {},
	// Page-fan-out images. A feed render requests one per card, plus the
	// channel/instance branding on every page.
	"/api/v1/videos/:id/thumbnail":        {},
	"/api/v1/playlists/:id/thumbnail":     {},
	"/api/v1/remote-videos/:id/thumbnail": {},
	"/api/v1/users/:id/avatar":            {},
	"/api/v1/users/:id/banner":            {},
	"/api/v1/channels/:handle/avatar":     {},
	"/api/v1/channels/:handle/banner":     {},
	"/api/v1/instance/avatar":             {},
	"/api/v1/instance/banner":             {},
	"/api/v1/instance/logo/:type":         {},

	// Gateway checks occur once per media request and share the media budget.
	"/api/v1/ipfs/gateway/authorize": {},

	// Playback. HLS adds roughly ten segment GETs a minute per viewer on top of
	// the playlist reads, and the player prefetches in bursts.
	"/api/v1/videos/:id/hls/master.m3u8":      {},
	"/api/v1/videos/:id/hls/:rendition/:file": {},
	"/api/v1/videos/:id/storyboard.jpg":       {},
	"/api/v1/videos/:id/storyboard.vtt":       {},
	"/api/v1/videos/:id/captions/:lang":       {},
	"/api/v1/videos/:id/original":             {},
	"/api/v1/live/:id/hls/master.m3u8":        {},
	"/api/v1/live/:id/hls/:file":              {},

	// Downloads: a single response can be the whole source file, so these are the
	// ones the 30s deadline was truncating outright.
	"/api/v1/videos/:id/download/original":        {},
	"/api/v1/videos/:id/download/webm":            {},
	"/api/v1/videos/:id/download/audio":           {},
	"/api/v1/videos/:id/download/hls/:height":     {},
	"/api/v1/videos/:id/download/subtitles/:lang": {},
	"/api/v1/me/export/download":                  {},
	"/api/v1/attachments/:id":                     {},
}

// uploadRouteTemplates are the routes that receive raw media bytes. They get the
// long request deadline but NOT the media rate-limit budget: an upload is
// expensive, already bounded by UPLOAD_MAX_SIZE and the per-user active-session
// cap, and has no reason to be exempted from the API budget.
//
// Resumable chunks are 8 MiB, which needs a sustained ~2.2 Mbit/s to land inside
// the general 30s deadline — below that, a client retried the same chunk forever.
var uploadRouteTemplates = map[string]struct{}{
	uploadChunkRoutePath:      {}, // PUT  /api/v1/uploads/:upload_id/chunks/:n
	uploadRoutePath:           {}, // POST /api/v1/videos/:id/file
	replaceRoutePath:          {}, // POST /api/v1/videos/:id/replace
	attachmentUploadRoutePath: {}, // POST /api/v1/conversations/:id/attachments
	peertubeImportRoutePath:   {}, // POST /api/v1/me/import/peertube
}

// isMediaRoute reports whether the matched route is a media GET (or its HEAD). The method
// check matters: POST /videos/:id/thumbnail shares its template with the GET but
// is an owner-only write that belongs on the API budget.
func isMediaRoute(c *echo.Context) bool {
	if m := c.Request().Method; m != http.MethodGet && m != http.MethodHead {
		return false
	}
	_, ok := mediaRouteTemplates[c.Path()]
	return ok
}

// isStreamingRoute reports whether the matched route streams bytes in either
// direction, and therefore takes HTTPStreamRequestTimeout instead of
// HTTPRequestTimeout.
func isStreamingRoute(c *echo.Context) bool {
	if isMediaRoute(c) {
		return true
	}
	_, ok := uploadRouteTemplates[c.Path()]
	return ok
}

// mediaGET registers a media read for GET and HEAD. The CORS preflight already
// advertises HEAD for these routes; without a registration a HEAD (download
// helpers send one per segment) fell to the group's not-found handler on the API
// budget, so such a viewer 429'd their own search and page loads.
//
// Every media read also goes through unstorableErrors.
func mediaGET(g *echo.Group, path string, h echo.HandlerFunc, m ...echo.MiddlewareFunc) {
	h = unstorableErrors(h)
	g.GET(path, h, m...)
	g.HEAD(path, headOf(h), m...)
}

// unstorableErrors marks a media route's error answer "private, no-store" when
// the handler stated no cache policy for it.
//
// The object-missing 404 already says so (mediaObjectNotFound). The ones that
// did not are the errors raised BEFORE any object is looked for: an unknown id,
// a video held for its transcode, a scheduled, quarantined or private one, a
// rendition that does not exist yet. Each went out with no Cache-Control at
// all, which leaves the lifetime to the cache — and a shared cache that stores
// negative answers by default then hides the media behind that 404 after the
// video publishes or the transcode lands. It fills a gap and never overrides:
// a handler that chose a policy for its error keeps it.
func unstorableErrors(h echo.HandlerFunc) echo.HandlerFunc {
	return func(c *echo.Context) error {
		err := h(c)
		// ANY error, not only *echo.HTTPError: the typed errors the renderer
		// turns into 403 (downloads disabled) and 503 (download busy), storage
		// errors and plain ones all reach the client as an error status.
		if err != nil && c.Response().Header().Get("Cache-Control") == "" {
			c.Response().Header().Set("Cache-Control", delivery.CacheNoStore)
		}
		return err
	}
}

// headOf runs the GET handler with a body-refusing writer: headers and status
// go out as for GET, and the first body write fails fast — as net/http does for
// HEAD — so a stored object is never read just to be thrown away.
func headOf(h echo.HandlerFunc) echo.HandlerFunc {
	return func(c *echo.Context) error {
		c.SetResponse(headWriter{c.Response()})
		if err := h(c); err != nil && !errors.Is(err, http.ErrBodyNotAllowed) {
			return err
		}
		return nil
	}
}

type headWriter struct{ http.ResponseWriter }

// Unwrap keeps echo.UnwrapResponse (status / committed tracking) working.
func (w headWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

func (headWriter) Write([]byte) (int, error) { return 0, http.ErrBodyNotAllowed }
