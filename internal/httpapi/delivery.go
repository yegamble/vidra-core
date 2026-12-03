package httpapi

import (
	"context"
	"net/http"
	"path"
	"strings"
	"sync"
	"time"

	"github.com/labstack/echo/v5"

	"github.com/vidra/vidra-core/internal/delivery"
	"github.com/vidra/vidra-core/internal/instancesettings"
	"github.com/vidra/vidra-core/internal/ipfsmirror"
	"github.com/vidra/vidra-core/internal/mediaroute"
	"github.com/vidra/vidra-core/internal/storage"
)

// This file is the ONE seam between the media routes and internal/delivery
// (docs/productionization/interfaces.md §4). Every route that streams a stored
// object goes through serveMediaAsset, which asks the resolver where this
// viewer should fetch the object from and then either redirects or streams the
// authoritative bytes.
//
// What the handlers keep, and must keep, is authorization. The resolver is
// handed one boolean — Eligible — meaning "this request has already cleared
// every gate, and these exact bytes are servable to an anonymous public
// visitor". Nothing downstream re-derives it, so a route that computes it
// wrongly is the only way a private object can be redirected. Each call site
// therefore computes it from the row it already fetched for the auth check
// (videoVisibleForMedia / videoForDownload / the playlist visibility check),
// never from a second lookup.

// mediaAsset describes one stored object a media route is about to serve.
type mediaAsset struct {
	// key is the storage key; contentType the media type the API proxy sets.
	key         string
	contentType string
	class       delivery.Class
	// filename, when set, makes this an attachment download with that name.
	filename string
	// mirrorClass is the IPFS pin-ledger class for this asset, or "" for routes
	// with no mirror concept (HLS segments, originals, downloads). Empty
	// suppresses the gateway source entirely — it is not a lookup that returns
	// nothing, it is a lookup that never happens.
	mirrorClass ipfsmirror.MediaClass
	// size is the object's byte length when the route already holds it (a
	// video_files row), else 0. serveMediaAsset measures the rest itself — see
	// edgeObjectSize.
	size int64
	// slice, when set, serves only that byte range of the object, as a
	// complete response (hlsByteSliceParam). It is honoured by the api-proxy
	// source alone: a presigned URL addresses the whole object, so a slice is
	// never offered one.
	slice *objectSlice
	// eligible is the caller's public-and-published assertion. See above.
	eligible bool
	// versioned reports a request URL that names one generation of the bytes
	// (an HLS generation, or a poster's ?v=).
	versioned bool
	// pinnedSHA256, when set, is the digest the versioned URL promises. The
	// long lifetime is then granted only to bytes shown to hash to it — see
	// servePinnedObject.
	pinnedSHA256 string
	// notFound is the 404 message for this route ("video not found",
	// "playlist not found", "avatar not found", …).
	notFound string
}

// newDeliveryResolver builds the resolver from the seams the options already
// wired. It is constructed once per server, after options are applied, so the
// mirror closure and the presigner reflect the final wiring — and both switches
// it consults (the IPFS master switch, the presign admin toggle) are read per
// request, never baked in here.
func (s *Server) newDeliveryResolver() delivery.Resolver {
	opts := []delivery.Option{
		delivery.WithLogger(s.logger),
		delivery.WithMirror(func(ctx context.Context, objectKey, class string) (string, bool, error) {
			if s.ipfsmirrorsvc == nil {
				return "", false, nil
			}
			return s.ipfsmirrorsvc.PublicAssetURL(ctx, objectKey, ipfsmirror.MediaClass(class))
		}, s.ipfsDeliveryEnabled),
	}
	// No CDN configured (no DELIVERY_CDN_BASE_URL — the default) means the CDN
	// source simply does not exist. The purge hook rides along with the edge
	// lookup: they are the same provider, and a resolver that could redirect to
	// an edge it cannot invalidate is precisely the pairing this seam exists to
	// make impossible to assemble by accident.
	if s.mediaCDNEdge != nil {
		opts = append(opts, delivery.WithCDN(s.mediaCDNEdge, s.mediaCDNPurge, s.cdnDeliveryEnabled))
		opts = append(opts, delivery.WithCDNMaxObjectBytes(s.mediaCDNMaxObject))
	}
	// No presigner wired (local storage, or a migration fallback is active —
	// see cmd/api) means the presigned source simply does not exist.
	if s.mediaPresigner != nil {
		opts = append(opts, delivery.WithPresign(s.mediaPresigner, delivery.PresignTTL, s.presignedDeliveryEnabled))
	}
	return delivery.New(opts...)
}

// presignedDeliveryEnabled reports the runtime direct-delivery toggle
// (delivery_presign_enabled). Default OFF, and off for every unit-test server
// (which wires no settings service) — so adding the resolver changed nothing
// about how bytes are served until an operator says so.
func (s *Server) presignedDeliveryEnabled() bool {
	return s.settingBool(instancesettings.KeyDeliveryPresignEnabled, false)
}

// cdnDeliveryEnabled reports the runtime CDN toggle (delivery_cdn_enabled).
// Default OFF, off for every unit-test server, and read PER REQUEST — flipping
// it stops the next viewer being sent to the edge without a restart, which is
// the only incident response worth having for a delivery path a third party
// operates.
func (s *Server) cdnDeliveryEnabled() bool {
	return s.settingBool(instancesettings.KeyDeliveryCDNEnabled, false)
}

// edgeOriginRequest reports whether this request is the CDN edge fetching from
// its origin, rather than a viewer talking to the api.
//
// It is the marker the api itself minted into the edge URL
// (delivery.EdgeOriginParam), gated on a CDN being configured at all so that a
// stray parameter on an install with no edge means nothing. See that constant
// for why a minted parameter rather than a trusted header — and for why it
// grants the sender nothing: all it can do is decline a redirect and take the
// authoritative path, which every media route authorises exactly as it always
// did.
func (s *Server) edgeOriginRequest(c *echo.Context) bool {
	return s.cdnConfigured() && c.QueryParam(delivery.EdgeOriginParam) == delivery.EdgeOriginValue
}

// credentialedMediaRequest reports whether the request carried a credential: a
// playback token in ?pt= (password-protected media, CORE-17) or an
// Authorization header, or a video-read cookie actually used for restricted
// media. Merely carrying the cookie on public media changes nothing.
// A credentialed response is never stored anywhere and is never
// answered with a signed URL — a redirect would hand out a second, longer-lived
// credential in exchange for the first, and ?pt= tokens must not reach an
// intermediary's access log (risks.md §6).
func credentialedMediaRequest(c *echo.Context) bool {
	return c.Get(ctxVideoCookieUsed) == true || c.QueryParam(playbackTokenParam) != "" || c.Request().Header.Get("Authorization") != ""
}

// serveMediaAsset serves one stored object through the delivery resolver.
//
// The loop is the fail-open contract in code: optional sources are tried in
// order and the api-proxy source — always present, always last — ends it by
// streaming the authoritative bytes. A source the resolver could not build
// simply is not in the list, so there is no error path here that could turn an
// optional delivery hop into a failed media request.
func (s *Server) serveMediaAsset(c *echo.Context, a mediaAsset) error {
	// FILL A MISSING CONTENT TYPE FROM THE KEY. Not every media row carries
	// one: the resumable upload path stores an original with an EMPTY
	// content_type, and every PeerTube-era row predates the column being
	// populated. The api-proxy path hides that, because http.ServeContent
	// sniffs the first 512 bytes when no header is set — and sniffing is
	// exactly what a redirect target cannot do. Without this the presigned
	// URL carried no response-content-type and the object answered with its
	// own stored type, so a redirect of an original delivered
	// `application/octet-stream` where the byte path delivered `video/mp4`.
	//
	// Derived from the KEY, never from anything a client said (see
	// storage.ContentTypeForKey), and only when the database has nothing —
	// a recorded type always wins.
	if a.contentType == "" {
		a.contentType = storage.ContentTypeForKey(a.key)
	}
	req := delivery.Request{
		ObjectKey: a.key,
		// THE EDGE IS ADDRESSED BY THIS REQUEST'S OWN URL, because the CDN's
		// origin is this api. RequestURI() is the path and query exactly as the
		// client sent them — which is what makes the ?v= generation tag and a
		// ?audio=false variant part of the edge's cache key rather than
		// something the redirect quietly drops.
		Path:         c.Request().URL.RequestURI(),
		Class:        a.class,
		Eligible:     a.eligible,
		Versioned:    a.versioned,
		Credentialed: credentialedMediaRequest(c),
		FromEdge:     s.edgeOriginRequest(c),
		MirrorClass:  string(a.mirrorClass),
		ContentType:  a.contentType,
	}
	if a.slice != nil {
		// A signed URL and a mirror address the whole object, so a slice has
		// neither. It may be held by the edge, but the purge
		// (expandEdgePurgePaths) does not name slice URLs — one video's run to
		// thousands, at one third-party call each — so an edge copy is bounded
		// by a short lifetime instead of an eviction.
		req.ObjectKey, req.MirrorClass, req.Unpurgeable = "", "", true
	}
	if a.slice != nil {
		// What the edge would hold is the slice, not the file it is cut from.
		req.Size = a.slice.length
	} else {
		req.Size = s.edgeObjectSize(c.Request().Context(), a, req)
	}
	if a.filename != "" {
		req.ContentDisposition = attachmentHeader(a.filename)
	}
	header := c.Response().Header()
	sources := s.deliverysvc.Resolve(c.Request().Context(), req)
	if len(sources) > 0 {
		src := sources[0]
		if src.Kind != delivery.SourceAPIProxy {
			header.Set("Cache-Control", src.CacheControl)
			return c.Redirect(http.StatusTemporaryRedirect, src.URL)
		}
		if src.CacheControl != "" {
			header.Set("Cache-Control", src.CacheControl)
		}
		// Cross-origin readability travels with the cache policy, from the same
		// two inputs, on the byte response only — never on the 307 above (a
		// browser re-runs the CORS check against the redirect's TARGET, so the
		// header that decides is the bucket's or the edge's). See media_cors.go.
		setMediaCORS(c, a.eligible)
		if req.ContentDisposition != "" {
			header.Set(echo.HeaderContentDisposition, req.ContentDisposition)
		}
		if a.pinnedSHA256 != "" {
			if s.servePinnedObject(c, a, src.EdgeCacheControl) {
				return nil
			}
			// The key does not hold what the URL names, or that could not be
			// established right now: serve what it holds, under the policy the
			// unversioned URL would have had.
			req.Versioned = false
			demoted := s.deliverysvc.Resolve(c.Request().Context(), req)
			header.Set("Cache-Control", demoted[len(demoted)-1].CacheControl)
		}
		if src.EdgeCacheControl != "" && a.pinnedSHA256 == "" {
			// The edge-only lifetime is for the verified bytes, a part of
			// them, or a 304; verifiedOnlyWriter takes it back off any other
			// status ServeContent chooses (a 416, a failed precondition).
			header.Set(delivery.EdgeCacheControlHeader, src.EdgeCacheControl)
			orig := c.Response()
			c.SetResponse(verifiedOnlyWriter{orig})
			defer c.SetResponse(orig)
		}
		err := s.serveStoredObjectSlice(c, a.key, a.contentType, a.notFound, a.slice)
		if err != nil {
			// A failure after the lifetime was stamped (a store error, no
			// store at all) is not an answer anyone may remember.
			header.Del(delivery.EdgeCacheControlHeader)
			header.Set("Cache-Control", delivery.CacheNoStore)
		}
		return err
	}
	// Unreachable: Resolve always terminates with the api-proxy source. Serving
	// the bytes is the only safe interpretation if that contract were ever
	// broken, so say so rather than 500.
	return s.serveStoredObjectSlice(c, a.key, a.contentType, a.notFound, a.slice)
}

// edgeObjectSize is the size the resolver's edge fence compares against the
// configured limit, or 0 for "not known, and not worth finding out".
//
// A row's size wins. Everything else is measured in the store, but ONLY when the
// answer could change the outcome: a limit is configured, the request is one
// the edge could be offered at all, and the object is a whole media file. The
// last test is the one that keeps this off the hot path — a transcoder segment
// (.ts, .m4s, and the CMAF init and I-frame .mp4 files) and every image are
// small by construction, and one metadata call per segment request would cost
// more than the fence saves. What is left is the
// download and progressive files and the imported single-file renditions, which
// are exactly the objects that run to gigabytes.
//
// A failed or impossible measurement is 0: the edge is offered, as it was
// before this fence existed. It is also not remembered, so a store that is
// failing is asked again by the next request rather than trusted for the TTL.
func (s *Server) edgeObjectSize(ctx context.Context, a mediaAsset, req delivery.Request) int64 {
	if a.size > 0 {
		return a.size
	}
	if s.mediaCDNMaxObject <= 0 || s.mediaCDNEdge == nil || req.FromEdge || !req.Eligible || req.Credentialed {
		return 0
	}
	// The packager's own init and I-frame files end in .mp4 and are a few
	// kilobytes; every player start fetches one per rendition.
	if mediaroute.HLSCMAFFileName.MatchString(path.Base(a.key)) {
		return 0
	}
	switch strings.ToLower(path.Ext(a.key)) {
	case ".mp4", ".webm", ".m4a", ".mkv", ".mov":
	default:
		return 0
	}
	// Last of the free tests, because it reads a setting: with CDN delivery
	// switched off (the default) the resolver never reaches the fence.
	if !s.cdnDeliveryEnabled() {
		return 0
	}
	if size, ok := s.edgeSizes.get(a.key); ok {
		return size
	}
	size, ok, err := s.downloadObjectSize(ctx, a.key)
	// A size of 0 is a store that can only say "exists" (a migration-time
	// fallback pair), not a measurement: remembering it would switch the fence
	// off for this object until the entry expired.
	if err != nil || !ok || size <= 0 {
		return 0
	}
	s.edgeSizes.put(a.key, size)
	return size
}

// edgeSizeCache remembers measured object sizes so the fence costs one metadata
// call per object rather than one per request — a player walks a single-file
// rendition in dozens of ranged requests, each of which arrives here.
//
// Entries expire (a key can be overwritten by a replace) and the map is simply
// dropped when full: it is a cost optimisation, and losing it costs one
// metadata call per object, never a wrong answer for longer than the TTL.
type edgeSizeCache struct {
	mu sync.Mutex
	m  map[string]edgeSizeEntry
}

type edgeSizeEntry struct {
	size int64
	at   time.Time
}

const (
	edgeSizeCacheTTL = 10 * time.Minute
	edgeSizeCacheMax = 16384
)

func (c *edgeSizeCache) get(key string) (int64, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	e, ok := c.m[key]
	if !ok || time.Since(e.at) > edgeSizeCacheTTL {
		return 0, false
	}
	return e.size, true
}

func (c *edgeSizeCache) put(key string, size int64) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.m == nil || len(c.m) >= edgeSizeCacheMax {
		c.m = make(map[string]edgeSizeEntry)
	}
	c.m[key] = edgeSizeEntry{size: size, at: time.Now()}
}

// mediaObjectNotFound is the 404 for a media route whose object is absent from
// the store.
//
// It RESETS the cache policy the route already stamped on the response. Media
// routes set Cache-Control before they open the object, and returning an error
// does not undo a header that is already set — so a versioned HLS URL, whose
// policy is "max-age=31536000, immutable", used to hand the client a 404 under a
// one-year immutable directive. Repairing the missing object then changed
// nothing for any browser that had already cached the failure, which is how a
// transient gap becomes a permanently unplayable video. The BYTES behind a
// versioned URL are immutable; their ABSENCE is not, and must never be cached.
func mediaObjectNotFound(c *echo.Context, msg string) error {
	c.Response().Header().Set("Cache-Control", delivery.CacheNoStore)
	return echo.NewHTTPError(http.StatusNotFound, msg)
}

// setMediaCacheControl applies the class cache policy — and the public-media
// CORS header — to a route that streams its bytes without going through the
// resolver (the caption routes, which read through video.Service and never see
// a storage key, and the live HLS spool). eligible carries the same meaning it
// does everywhere else: "these bytes are servable to an anonymous public
// visitor".
func setMediaCacheControl(c *echo.Context, class delivery.Class, eligible bool) {
	// shared=false unconditionally: these routes never expose a storage key, so
	// they are never handed to the edge and an edge can never be the caller.
	c.Response().Header().Set("Cache-Control",
		delivery.CacheControl(class, false, credentialedMediaRequest(c), false))
	setMediaCORS(c, eligible)
}
