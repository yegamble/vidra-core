package delivery

import (
	"context"
	"errors"
	"log/slog"
	"time"

	"github.com/vidra/vidra-core/internal/jobstatus"
	"github.com/vidra/vidra-core/internal/storage"
)

// PresignTTL is how long a delivery redirect's signed URL stays valid.
//
// One hour is chosen against two opposing failure modes. Too short and a long
// download or a paused video dies mid-transfer with a 403 the API cannot
// rescue, because the viewer is no longer talking to the API. Too long and the
// URL — which is a bearer credential for that object, guessable-key doctrine or
// not — outlives the authorization that minted it by more than the window in
// which an operator could plausibly react to a privacy flip. An hour also
// bounds the damage of the header this cannot control: a signed URL that lands
// in a viewer's browser history or an intermediary's access log.
const PresignTTL = time.Hour

// MirrorLookup resolves an object key to a public peer-mirror (IPFS gateway)
// URL. ok=false means "not mirrored"; an error means the ledger could not
// answer. Both degrade to the authoritative source.
//
// It is a function rather than an interface so this package keeps no dependency
// on internal/ipfsmirror: the caller passes the mirror's media class through
// Request.MirrorClass as an opaque token and converts it back here.
type MirrorLookup func(ctx context.Context, objectKey, mirrorClass string) (string, bool, error)

// CDNLookup resolves a MEDIA ROUTE PATH to the CDN edge URL a viewer should
// fetch it from. ok=false means "the edge cannot serve this path"; an error
// means the provider could not answer. Both degrade to the next source.
//
// Like MirrorLookup it is a FUNCTION rather than an interface, and for a
// stronger reason: this package must not learn the name of a single CDN. It
// imports context, errors, log/slog, time and internal/storage, and that list
// is the structural enforcement of "no CDN vendor in core media logic"
// (phase-4-delivery.md item 2). The provider — the thing that knows about base
// URLs, purge endpoints, HTTP and auth headers — lives in internal/cdn and
// reaches this package only through these two func types.
//
// THE LOOKUP IS HANDED A ROUTE PATH, NOT AN OBJECT KEY, AND THAT FIXES THE
// TOPOLOGY: the CDN's origin is this API, not the object store. Four things
// follow, and each of them was a measured defect of the key-addressed model
// (docs/release-readiness.md, "A32/A33 delivery"):
//
//   - The bucket stays private. A key-addressed origin has to be readable by
//     the edge, and the obvious way to grant that makes every object in the
//     bucket world-readable — private videos included, since public and private
//     media share the same key prefixes. An api origin re-runs the route's own
//     authorization on every miss and every revalidation.
//   - The response the edge caches is the API's: its Content-Type, its
//     Content-Disposition (so a redirected official download keeps the
//     creator's filename) and its Cache-Control. A stored object carries none
//     of those.
//   - The generation version travels. A ?v= tag is part of the path's query, so
//     a new transcode generation is a NEW URL at the edge rather than the same
//     key with different bytes behind it.
//   - Purge names URLs, which is what an edge holds entries under.
type CDNLookup func(ctx context.Context, mediaPath string) (string, bool, error)

// CDNPurge invalidates every edge copy of one media route path. nil means the
// URL is gone from the shared cache (or was never in it); an error means the
// caller must assume a stale copy survives.
type CDNPurge func(ctx context.Context, mediaPath string) error

// errNoResponseOverrides is the internal "this backend can presign but cannot
// reproduce the response headers the API proxy sets" signal. It is a
// fall-through, not a failure.
var errNoResponseOverrides = errors.New("delivery: backend cannot override presigned response headers")

// errPurgeUnwired is what a purge asked of a configured-but-uninvalidatable CDN
// answers with. It is an error rather than a nil because the two states are not
// the same postcondition: "no shared cache holds this object" is true with no
// CDN and unknown with an unpurgeable one, and the caller that will eventually
// promote a cache header is entitled to tell them apart.
var errPurgeUnwired = errors.New("delivery: a CDN is configured but no purge endpoint is; the edge may still hold this object")

// errPurgeNoPath guards the empty path. A purge template rendered with an empty
// path addresses the CDN's ROOT, and "invalidate everything" is not a plausible
// reading of "invalidate nothing".
var errPurgeNoPath = errors.New("delivery: purge requires a media route path")

// chain is the composed resolver: an ordered set of optional source providers
// terminated by the always-present api-proxy source.
type chain struct {
	mirror        MirrorLookup
	mirrorEnabled func() bool

	cdn          CDNLookup
	cdnPurge     CDNPurge
	cdnEnabled   func() bool
	cdnMaxObject int64

	presigner      storage.Presigner
	presignEnabled func() bool
	presignTTL     time.Duration

	logger *slog.Logger
}

// Option configures New.
type Option func(*chain)

// WithMirror wires the peer-mirror (IPFS gateway) source.
//
// enabled is consulted PER REQUEST, and what it now reads is three things ANDed:
// the master env switch (IPFS_ENABLED), the runtime admin toggle
// (delivery_ipfs_enabled) and the cached gateway health probe. A nil enabled
// means always on.
//
// THE COMMENT THIS REPLACES WAS FALSE, and A31 caught it. It said the per-request
// read "lets an operator turn the mirror off without a restart" — but the switch
// it read was cfg.IPFSEnabled, an environment variable, which no instance setting
// overrode and which nothing could change while the process lived. Reading an
// immutable value once per request buys exactly nothing. The claim is true now
// because there is finally something behind it: presign and the CDN each had a
// runtime kill switch and the mirror, the source that shipped first, had none,
// so an operator whose gateway was serving nothing had one response available —
// a restart — while every `max-age=300` redirect already minted kept pointing
// viewers at it.
//
// The health term is the other half, and it closes the failure the toggle cannot:
// a gateway does not usually die at a moment an operator is watching. See
// httpapi.ipfsDeliveryEnabled and internal/ipfsmirror/health.go for the probe and
// for the window it narrows rather than closes.
func WithMirror(lookup MirrorLookup, enabled func() bool) Option {
	return func(c *chain) {
		c.mirror = lookup
		c.mirrorEnabled = enabled
	}
}

// WithCDN wires the CDN edge source and the purge hook behind it.
//
// enabled is consulted PER REQUEST — it is the runtime kill switch
// (delivery_cdn_enabled), and reading it here rather than at construction is
// what makes turning a misbehaving edge off a settings change instead of a
// restart. A nil enabled means always on.
//
// purge is deliberately NOT gated by enabled: see Resolver.Purge. A nil purge
// with a non-nil edge means "a CDN is configured and cannot be invalidated",
// which Purge reports as an error rather than as success.
func WithCDN(edge CDNLookup, purge CDNPurge, enabled func() bool) Option {
	return func(c *chain) {
		c.cdn = edge
		c.cdnPurge = purge
		c.cdnEnabled = enabled
	}
}

// WithCDNMaxObjectBytes sets the largest object the edge is offered. n <= 0
// means no limit.
//
// An edge has a largest object it will STORE, and an object past it gains
// nothing from the hop and can lose a great deal: an edge that attempts a cache
// fill drops the viewer's Range header to fetch the whole object, finds it
// cannot keep it, and — measured on a shared-plan edge — intermittently answers
// the ranged request 200 with all of it. Every one of those bytes still crosses
// the origin, so the redirect bought a second hop and a broken Range contract.
//
// The fence needs Request.Size, and a request that does not state one is
// offered the edge as before.
func WithCDNMaxObjectBytes(n int64) Option {
	return func(c *chain) { c.cdnMaxObject = n }
}

// WithPresign wires the presigned-URL source.
//
// The presigner MUST be the RAW primary backend, never a storage.Fallback: a
// Fallback is a dual-read view of two stores during a migration, and a URL
// signed against one store for an object that currently lives in the other is a
// 404 the API can no longer fall back from (see storage.Fallback's doc comment
// — it deliberately fails every capability detection for exactly this reason).
// The wiring in cmd/api therefore declines to pass a presigner at all while a
// migration target is configured.
//
// enabled is consulted per request (the runtime admin toggle); a nil enabled
// means always on. ttl <= 0 uses PresignTTL.
func WithPresign(p storage.Presigner, ttl time.Duration, enabled func() bool) Option {
	return func(c *chain) {
		c.presigner = p
		c.presignTTL = ttl
		c.presignEnabled = enabled
	}
}

// WithLogger sets the logger used for the fail-open warnings. A nil logger
// falls back to the default one.
func WithLogger(l *slog.Logger) Option {
	return func(c *chain) { c.logger = l }
}

// New builds the delivery resolver. With no options it is a valid resolver that
// always answers "api-proxy" — which is precisely the behaviour of an install
// with no mirror and no object store, and the behaviour every unit-test server
// gets for free.
func New(opts ...Option) Resolver {
	c := &chain{presignTTL: PresignTTL}
	for _, opt := range opts {
		opt(c)
	}
	if c.logger == nil {
		c.logger = slog.Default()
	}
	if c.presignTTL <= 0 {
		c.presignTTL = PresignTTL
	}
	return c
}

// Resolve returns the ordered sources for req, best first.
//
// The mirror comes before the presigned URL deliberately: an IPFS gateway hit
// is served from an immutable CID and costs the instance neither bandwidth nor
// object-store egress, and it is the behaviour that shipped first — folding
// presign in must not silently demote it.
//
// The CDN lands BETWEEN them, and both halves of that placement are arguments
// rather than taste:
//
//   - After the mirror, by the same non-demotion rule that put presign there.
//     An operator who wants the edge to take thumbnails away from the gateway
//     already has the lever for it: the mirror has its own master switch, and
//     silently reordering a shipped source underneath an install that never
//     asked is the failure mode that rule exists to prevent.
//   - Before presign, because if both can serve the object the presigned URL is
//     strictly the worse of the two. It is a bearer credential, unique per
//     viewer, so it is uncacheable at every layer between here and the object
//     store; it expires, so a redirect that outlives it becomes a 403 the API
//     can no longer rescue; and every viewer's bytes cross the object store's
//     egress meter. The edge URL is stable, shared, unsigned and never expires.
func (c *chain) Resolve(ctx context.Context, req Request) []Source {
	// THE EDGE'S OWN ORIGIN FETCH IS ALWAYS SERVED FROM HERE. Every optional
	// source is a redirect, and a redirect answered to the cache that was sent
	// to fetch these bytes is at best a defeated cache and at worst a loop
	// straight back to the edge. It also re-exposes the object store: a 307 to
	// a presigned URL hands the bucket to the very hop the api-as-origin model
	// exists to keep away from it. One source, and it carries the shared cache
	// policy that governs what the edge does with the answer.
	if req.FromEdge {
		return []Source{{
			Kind:             SourceAPIProxy,
			CacheControl:     responseCacheControl(req, c.sharedCache(req)),
			EdgeCacheControl: edgeCacheControl(req, c.sharedCache(req)),
		}}
	}
	sources := make([]Source, 0, 4)
	if src, ok := c.mirrorSource(ctx, req); ok {
		sources = append(sources, src)
	}
	if src, ok := c.cdnSource(ctx, req); ok {
		sources = append(sources, src)
	}
	if src, ok := c.presignedSource(ctx, req); ok {
		sources = append(sources, src)
	}
	return append(sources, Source{
		Kind:         SourceAPIProxy,
		CacheControl: responseCacheControl(req, false),
	})
}

// responseCacheControl is CacheControl for a request, with the one override a
// class cannot express: a URL no purge can name (Request.Unpurgeable) is never
// cached for longer than the short window, by the edge or by a browser.
func responseCacheControl(req Request, shared bool) string {
	if !req.Unpurgeable || req.Credentialed {
		return CacheControl(req.Class, req.Versioned, req.Credentialed, shared)
	}
	if shared {
		return CacheSharedShortLived
	}
	return CacheShortLived
}

// edgeCacheControl is the lifetime addressed to the edge alone, for the
// responses that have one: a versioned poster, and an identity image, the
// edge may hold at all. It is
// granted on exactly the conditions the shared Cache-Control is, so the two
// headers can never disagree about whether the response is storable.
func edgeCacheControl(req Request, shared bool) string {
	switch req.Class {
	case ClassThumbnail:
		if responseCacheControl(req, shared) == CacheSharedVersionedPoster {
			return CacheEdgeVersionedPoster
		}
	case ClassAvatar, ClassBanner, ClassPlaylistCover:
		// Only a URL a purge can name, so the lifetime is bounded by eviction.
		if shared && !req.Unpurgeable {
			return CacheEdgeIdentityImage
		}
	}
	return ""
}

// sharedCache decides whether THIS response may be stored by a shared cache.
//
// Three conditions, and all three are about the same question — is there a
// cache Vidra can invalidate holding bytes it is still allowed to serve:
// the request is the edge's own origin fetch, the caller has declared the
// bytes servable to an anonymous public visitor, and the request carries no
// credential. A false on any of them is the `private` policy, which is what
// every media response was before the CDN's origin became this API.
func (c *chain) sharedCache(req Request) bool {
	return req.FromEdge && req.Eligible && !req.Credentialed
}

// Purge invalidates every edge copy of one object. See Resolver.Purge for why
// the three outcomes are what they are: no CDN is nil (nothing to invalidate),
// a CDN with no purge path is an error (something to invalidate and no way to),
// and the kill switch is not consulted (switching delivery off evicts nothing).
func (c *chain) Purge(ctx context.Context, mediaPath string) error {
	if c.cdn == nil && c.cdnPurge == nil {
		return nil
	}
	if mediaPath == "" {
		return errPurgeNoPath
	}
	if c.cdnPurge == nil {
		return errPurgeUnwired
	}
	return c.cdnPurge(ctx, mediaPath)
}

// cdnSource asks the provider for the edge URL of this object.
//
// The fences are presign's, for presign's reasons, minus the two that are about
// signatures: a provider at all, a class whose relative references survive being
// served from elsewhere, the caller's public-and-published assertion, no
// credential on the request (a ?pt= or Authorization request is scoped to one
// caller's authorization and an edge cache is by definition not), and the
// runtime toggle. Every failure yields "no source", so a broken or unreachable
// CDN degrades to the next source and never to a failed media request.
func (c *chain) cdnSource(ctx context.Context, req Request) (Source, bool) {
	if c.cdn == nil || req.Path == "" {
		return Source{}, false
	}
	if !Redirectable(req.Class) || !req.Eligible || req.Credentialed {
		return Source{}, false
	}
	if c.cdnMaxObject > 0 && req.Size > c.cdnMaxObject {
		return Source{}, false
	}
	if c.cdnEnabled != nil && !c.cdnEnabled() {
		return Source{}, false
	}
	u, ok, err := c.cdn(ctx, req.Path)
	if err != nil {
		// Class only, never the path or the URL — the same rule presign follows:
		// the path names one viewer's media and a purge-endpoint template can
		// carry a token, so neither belongs in a log line about a failure.
		c.logger.WarnContext(ctx, "cdn delivery URL unavailable; serving authoritative storage",
			"error", err, "media_class", string(req.Class))
		return Source{}, false
	}
	if !ok || u == "" {
		return Source{}, false
	}
	return Source{Kind: SourceCDN, URL: u, CacheControl: CacheCDNRedirect}, true
}

// mirrorSource asks the pin ledger for a public gateway URL. Every failure mode
// — mirror off, no mirror class for this route, not eligible, lookup error, not
// pinned — returns "no source", so the caller serves the authoritative bytes.
func (c *chain) mirrorSource(ctx context.Context, req Request) (Source, bool) {
	if c.mirror == nil || req.ObjectKey == "" || req.MirrorClass == "" || !req.Eligible {
		return Source{}, false
	}
	if !Redirectable(req.Class) {
		return Source{}, false
	}
	if c.mirrorEnabled != nil && !c.mirrorEnabled() {
		return Source{}, false
	}
	u, ok, err := c.mirror(ctx, req.ObjectKey, req.MirrorClass)
	if err != nil {
		c.logger.WarnContext(ctx, "ipfs asset lookup failed; serving authoritative storage",
			"error", jobstatus.RedactError(err), "media_class", req.MirrorClass, "object_key", jobstatus.RedactDetail(req.ObjectKey))
		return Source{}, false
	}
	if !ok {
		return Source{}, false
	}
	return Source{Kind: SourceIPFSGateway, URL: u, CacheControl: CacheMirrorRedirect}, true
}

// presignedSource mints a signed object-store URL when every fence passes.
//
// The fences, in the order they are cheapest to check: a backend that can
// presign at all (the local backend cannot — it has no HTTP surface), a class
// whose relative references survive being served from elsewhere, the caller's
// public-and-published eligibility assertion, no credential on the request, and
// the runtime toggle. A presign failure is logged WITHOUT the URL (it is a
// credential) and degrades to the authoritative path.
func (c *chain) presignedSource(ctx context.Context, req Request) (Source, bool) {
	if c.presigner == nil || req.ObjectKey == "" {
		return Source{}, false
	}
	if !Redirectable(req.Class) || !req.Eligible || req.Credentialed {
		return Source{}, false
	}
	if c.presignEnabled != nil && !c.presignEnabled() {
		return Source{}, false
	}
	overrides := storage.PresignResponse{
		ContentType:        req.ContentType,
		ContentDisposition: req.ContentDisposition,
		// The object store must not hand the BODY to a shared cache either. The
		// stored objects carry no cache metadata of their own, so without this
		// the redirect target answers with no directives at all.
		CacheControl: CachePresignedRedirect,
	}
	u, err := presign(ctx, c.presigner, req.ObjectKey, c.presignTTL, overrides)
	if err != nil {
		// The key names media and the error may not; log the class only. Never
		// the URL — it is a signed credential.
		c.logger.WarnContext(ctx, "presigned delivery URL unavailable; serving authoritative storage",
			"error", err, "media_class", string(req.Class))
		return Source{}, false
	}
	return Source{Kind: SourcePresigned, URL: u, CacheControl: CachePresignedRedirect}, true
}

// presign picks the richest presign the backend supports.
//
// Response-header overrides are not a nicety here. Vidra uploads objects with
// no Content-Type, and derives download filenames from the video row rather
// than from the key — so a backend that can only sign a bare GET would turn an
// inline MP4 into an octet-stream download and "My Holiday.mp4" into
// "<uuid>.mp4". A redirect that is not header-equivalent to the byte path is
// not a delivery of the same resource, so this declines rather than degrades.
func presign(ctx context.Context, p storage.Presigner, key string, ttl time.Duration, o storage.PresignResponse) (string, error) {
	if o.IsZero() {
		return p.PresignGet(ctx, key, ttl)
	}
	rp, ok := p.(storage.ResponsePresigner)
	if !ok {
		return "", errNoResponseOverrides
	}
	return rp.PresignGetAs(ctx, key, ttl, o)
}
