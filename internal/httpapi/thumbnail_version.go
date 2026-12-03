package httpapi

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/labstack/echo/v5"

	"github.com/vidra/vidra-core/internal/delivery"
	"github.com/vidra/vidra-core/internal/mediaroute"
	"github.com/vidra/vidra-core/internal/storage"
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

// maxPinnedPosterReads is how many posters may be read for verification at
// once. Verifying is a whole read and a hash for a request anyone may send, so
// it is bounded rather than queued: a request that finds no slot is served on
// the short policy, which is always a correct answer.
const maxPinnedPosterReads = 4

// maxPinnedPosterEntries bounds what verification remembers.
const maxPinnedPosterEntries = 1024

// pinnedPosterVerifier bounds poster verification and remembers its results.
// The zero value is ready to use.
type pinnedPosterVerifier struct {
	mu      sync.Mutex
	reading int
	// verified maps a storage key to the object version last shown to hold a
	// digest. One entry per key, so a replaced poster displaces its own.
	verified map[string]pinnedPoster
}

// pinnedPoster is one verification: the store's validator and length for the
// object version that was read, and the digest those bytes had. The length is
// a second, independent witness: a validator is the store's say-so, and some
// stores derive it from less than the whole content.
type pinnedPoster struct {
	validator, sha256 string
	size              int64
}

// verifiedOnlyWriter (also used for identity images, see serveMediaAsset) stands between http.ServeContent and the client. The
// lifetimes are set before ServeContent decides what to answer, and it answers
// some requests with an error of its own (a Range nothing satisfies, a failed
// precondition) without clearing headers it did not set. Only the verified
// bytes, a part of them, or a 304 vouching for them may be kept by anyone.
type verifiedOnlyWriter struct{ http.ResponseWriter }

func (w verifiedOnlyWriter) WriteHeader(code int) {
	switch code {
	case http.StatusOK, http.StatusPartialContent, http.StatusNotModified:
	default:
		w.Header().Del(delivery.EdgeCacheControlHeader)
		w.Header().Set("Cache-Control", delivery.CacheNoStore)
	}
	w.ResponseWriter.WriteHeader(code)
}

// Unwrap keeps http.ResponseController (flush, deadlines) working through it.
func (w verifiedOnlyWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

func (p *pinnedPosterVerifier) acquire() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.reading >= maxPinnedPosterReads {
		return false
	}
	p.reading++
	return true
}

func (p *pinnedPosterVerifier) release() {
	p.mu.Lock()
	p.reading--
	p.mu.Unlock()
}

func (p *pinnedPosterVerifier) known(key string, want pinnedPoster) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.verified[key] == want
}

func (p *pinnedPosterVerifier) remember(key string, got pinnedPoster) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.verified == nil {
		p.verified = make(map[string]pinnedPoster)
	}
	if _, ok := p.verified[key]; !ok && len(p.verified) >= maxPinnedPosterEntries {
		// Any one entry: forgetting a verification only costs repeating it.
		for k := range p.verified {
			delete(p.verified, k)
			break
		}
	}
	p.verified[key] = got
}

// servePinnedObject serves a.key with the long lifetime if, and only if, its
// bytes are shown to hash to a.pinnedSHA256. It reports whether it wrote the
// response; on false nothing has been written and the caller serves the object
// on the unversioned policy.
//
// The row's word is not enough: a poster is overwritten at one stable key, by
// a write that shares no transaction with its row, so a concurrent replacement
// can leave the newest row describing bytes the key no longer holds. Serving
// those for a year under another poster's version is the cache poisoning the
// version exists to prevent.
//
// The digest is the response's strong validator, and the Cache-Control already
// on the response rides on the 304 and the 206 too, so a revalidation cannot
// shorten what the 200 granted. edgeCacheControl is set here and nowhere else,
// and verifiedOnlyWriter takes it (and the day) back off any answer that is
// not the verified bytes: the edge's year leaves only on a 200, 206 or 304.
func (s *Server) servePinnedObject(c *echo.Context, a mediaAsset, edgeCacheControl string) bool {
	header := c.Response().Header()
	etag := `"` + a.pinnedSHA256 + `"`
	grant := func() {
		if a.contentType != "" {
			header.Set("Content-Type", a.contentType)
		}
		if edgeCacheControl != "" {
			header.Set(delivery.EdgeCacheControlHeader, edgeCacheControl)
		}
		header.Set("ETag", etag)
	}
	// A caller presenting this exact validator already holds bytes this route
	// verified, under a URL that is still current: there is nothing to read.
	if c.Request().Header.Get("If-None-Match") == etag {
		grant()
		c.Response().WriteHeader(http.StatusNotModified)
		return true
	}
	if s.media == nil {
		return false
	}
	rc, err := s.media.Open(c.Request().Context(), a.key)
	if err != nil {
		return false
	}
	defer func() { _ = rc.Close() }()
	// A store whose reader names the object version it opened (the remote one
	// does) lets a verification be remembered: the same version is the same
	// bytes, and THIS reader is pinned to it, so it is streamed as it is. A
	// reader with no validator — the local backend's — proves nothing about
	// what it opened, so it is verified every time.
	// It is remembered only with a length beside the validator, which the
	// remote reader already has from the call that opened it. (Size is what
	// is still to be read, so it is asked here, before a byte has been.)
	version := pinnedPoster{sha256: a.pinnedSHA256, size: storage.SizeUnknown}
	if v, ok := rc.(storage.ObjectValidators); ok {
		version.validator = v.ETag()
	}
	if sized, ok := rc.(storage.SizedReader); ok {
		version.size = sized.Size()
	}
	memorable := version.validator != "" && version.size >= 0
	w := verifiedOnlyWriter{c.Response()}
	if rs, ok := rc.(io.ReadSeeker); ok && memorable && s.pinnedPosters.known(a.key, version) {
		grant()
		http.ServeContent(w, c.Request(), "", time.Time{}, rs)
		return true
	}
	if !s.pinnedPosters.acquire() {
		return false
	}
	body, err := func() ([]byte, error) {
		// Deferred, so a read that panics still gives the slot back: a leaked
		// slot is never recovered, and four of them demote every poster.
		defer s.pinnedPosters.release()
		return io.ReadAll(io.LimitReader(rc, maxPinnedPosterBytes+1))
	}()
	if err != nil || len(body) > maxPinnedPosterBytes {
		return false
	}
	if sum := sha256.Sum256(body); hex.EncodeToString(sum[:]) != a.pinnedSHA256 {
		return false
	}
	if memorable && version.size == int64(len(body)) {
		s.pinnedPosters.remember(a.key, version)
	}
	grant()
	http.ServeContent(w, c.Request(), "", time.Time{}, bytes.NewReader(body))
	return true
}
