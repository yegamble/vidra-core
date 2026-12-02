package httpapi

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/labstack/echo/v5"

	"github.com/vidra/vidra-core/internal/delivery"
	"github.com/vidra/vidra-core/internal/mediaroute"
)

// The poster route's ?v= policy.
//
// A poster is long-lived at exactly ONE URL: mediaroute.VideoThumbnail(id,
// version), the string a purge names, for the row the route is serving. The
// test is string equality on the request URI rather than "v parses to the
// current version" because a shared cache keys on the URL as sent: `?v=<V>&`,
// a percent-encoded `v`, or `v` beside another parameter all reach the same
// bytes under a key no purge will ever name, so none of them may outlive the
// short window.

type posterVersionState int

const (
	// posterVersionNone: no usable claim — serve exactly as the bare URL does.
	posterVersionNone posterVersionState = iota
	// posterVersionCurrent: the request URI is the canonical URL of this row.
	posterVersionCurrent
	// posterVersionStale: v is the only parameter and is not this row's
	// version; the caller is sent to the canonical URL.
	posterVersionStale
)

// posterVersionVerdict classifies a poster request against sha256, the digest
// of the row the handler is about to serve — "current" is that row and no
// other, so the comparison and the bytes cannot come from different rows.
//
// The returned location is set for posterVersionStale only, and can never be
// the URL that was requested: Stale requires the request URI to differ from the
// canonical one, and the canonical one classifies as Current. A row with no
// usable digest has no canonical URL and is never redirected at all.
func (s *Server) posterVersionVerdict(c *echo.Context, id uuid.UUID, sha256Hex string, eligible bool) (posterVersionState, string) {
	current := mediaroute.ThumbnailVersion(sha256Hex)
	// A long lifetime is for bytes an anonymous public visitor may hold, asked
	// for without a credential. Everything else keeps the policy it had —
	// including no redirect, which would tell a caller nothing they may cache.
	if current == "" || !eligible || credentialedMediaRequest(c) {
		return posterVersionNone, ""
	}
	uri := c.Request().URL.RequestURI()
	fromEdge := s.edgeOriginRequest(c)
	if fromEdge {
		// The edge's own fetch is the viewer's URL plus the marker the api
		// minted LAST; anywhere else in the query it is just another parameter.
		uri = strings.TrimSuffix(uri, "&"+delivery.EdgeOriginParam+"="+delivery.EdgeOriginValue)
	}
	canonical := mediaroute.VideoThumbnail(id, current)
	if uri == canonical {
		return posterVersionCurrent, ""
	}
	_, rawQuery, _ := strings.Cut(uri, "?")
	q, err := url.ParseQuery(rawQuery)
	if err != nil || len(q) != 1 || len(q[mediaroute.ThumbnailVersionParam]) != 1 {
		// No v, v beside other parameters, or a query that does not parse:
		// not a version claim this route understands.
		return posterVersionNone, ""
	}
	if fromEdge {
		// A relative Location would resolve against the edge's own base.
		canonical = s.webOrigin() + canonical
	}
	return posterVersionStale, canonical
}

// maxPinnedPosterBytes bounds the read that verifies a poster. A poster larger
// than this is simply not verified, and so not long-lived.
const maxPinnedPosterBytes = 8 << 20

// pinnedObject returns the object at key when its bytes hash to wantSHA256.
//
// The row's word is not enough: a poster is overwritten at one stable key, by
// a write that shares no transaction with its row, so a concurrent replacement
// can leave the newest row describing bytes the key no longer holds. Serving
// those for a year under another poster's version is the cache poisoning the
// version exists to prevent.
func (s *Server) pinnedObject(ctx context.Context, key, wantSHA256 string) ([]byte, bool) {
	if s.media == nil {
		return nil, false
	}
	rc, err := s.media.Open(ctx, key)
	if err != nil {
		return nil, false
	}
	defer func() { _ = rc.Close() }()
	body, err := io.ReadAll(io.LimitReader(rc, maxPinnedPosterBytes+1))
	if err != nil || len(body) > maxPinnedPosterBytes {
		return nil, false
	}
	sum := sha256.Sum256(body)
	return body, hex.EncodeToString(sum[:]) == wantSHA256
}

// servePinnedObject writes verified bytes with their digest as a strong
// validator. The Cache-Control already on the response rides on the 304 and
// the 206 too, so a revalidation cannot shorten what the 200 granted.
func servePinnedObject(c *echo.Context, body []byte, sha256Hex, contentType string) error {
	header := c.Response().Header()
	if contentType != "" {
		header.Set("Content-Type", contentType)
	}
	header.Set("ETag", `"`+sha256Hex+`"`)
	http.ServeContent(c.Response(), c.Request(), "", time.Time{}, bytes.NewReader(body))
	return nil
}
