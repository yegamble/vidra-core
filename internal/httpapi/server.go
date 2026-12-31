// Package httpapi wires the Echo HTTP server: routing, middleware, and
// request/response handling. Handlers are intentionally thin; application
// logic lives in service packages.
package httpapi

import (
	"context"
	"log/slog"
	"net/http"
	"os/exec"
	"sync"
	"sync/atomic"
	"time"

	echootel "github.com/labstack/echo-otel/v5"
	"github.com/labstack/echo/v5"
	"github.com/labstack/echo/v5/middleware"
	"go.opentelemetry.io/otel/trace"

	"github.com/vidra/vidra-core/internal/account"
	"github.com/vidra/vidra-core/internal/admin"
	"github.com/vidra/vidra-core/internal/atproto"
	"github.com/vidra/vidra-core/internal/audit"
	"github.com/vidra/vidra-core/internal/auth"
	"github.com/vidra/vidra-core/internal/authoredremotecomment"
	"github.com/vidra/vidra-core/internal/block"
	"github.com/vidra/vidra-core/internal/blocklistsub"
	"github.com/vidra/vidra-core/internal/captionjob"
	"github.com/vidra/vidra-core/internal/cdnpurge"
	"github.com/vidra/vidra-core/internal/channel"
	"github.com/vidra/vidra-core/internal/channelsync"
	"github.com/vidra/vidra-core/internal/comment"
	"github.com/vidra/vidra-core/internal/config"
	"github.com/vidra/vidra-core/internal/delivery"
	"github.com/vidra/vidra-core/internal/diskspace"
	"github.com/vidra/vidra-core/internal/donation"
	"github.com/vidra/vidra-core/internal/drm"
	"github.com/vidra/vidra-core/internal/e2ee"
	"github.com/vidra/vidra-core/internal/federation"
	"github.com/vidra/vidra-core/internal/feedtoken"
	"github.com/vidra/vidra-core/internal/instancedocs"
	"github.com/vidra/vidra-core/internal/instancemod"
	"github.com/vidra/vidra-core/internal/instancesettings"
	"github.com/vidra/vidra-core/internal/jobstatus"
	"github.com/vidra/vidra-core/internal/live"
	"github.com/vidra/vidra-core/internal/mediagc"
	"github.com/vidra/vidra-core/internal/messaging"
	"github.com/vidra/vidra-core/internal/moderation"
	"github.com/vidra/vidra-core/internal/mute"
	"github.com/vidra/vidra-core/internal/notification"
	"github.com/vidra/vidra-core/internal/observability"
	"github.com/vidra/vidra-core/internal/peertubearchive"
	"github.com/vidra/vidra-core/internal/peertubefollows"
	"github.com/vidra/vidra-core/internal/playback"
	"github.com/vidra/vidra-core/internal/playersettings"
	"github.com/vidra/vidra-core/internal/playlist"
	"github.com/vidra/vidra-core/internal/profileimage"
	"github.com/vidra/vidra-core/internal/pseudonym"
	"github.com/vidra/vidra-core/internal/qoe"
	"github.com/vidra/vidra-core/internal/quota"
	"github.com/vidra/vidra-core/internal/ratelimit"
	"github.com/vidra/vidra-core/internal/rating"
	"github.com/vidra/vidra-core/internal/remotevideo"
	"github.com/vidra/vidra-core/internal/searchevents"
	"github.com/vidra/vidra-core/internal/storage"
	"github.com/vidra/vidra-core/internal/storagemigration"
	"github.com/vidra/vidra-core/internal/transcode"
	"github.com/vidra/vidra-core/internal/unsubscribe"
	"github.com/vidra/vidra-core/internal/upload"
	"github.com/vidra/vidra-core/internal/uploadfinalize"
	"github.com/vidra/vidra-core/internal/video"
	"github.com/vidra/vidra-core/internal/videoimport"
	"github.com/vidra/vidra-core/internal/viewerprefs"
	"github.com/vidra/vidra-core/internal/watchword"
)

// Pinger is satisfied by dependencies that can report liveness (store, cache).
type Pinger interface {
	Ping(ctx context.Context) error
}

// Server holds the Echo instance and its dependencies.
type Server struct {
	echo      *echo.Echo
	httpSrv   *http.Server
	cfg       *config.Config
	db        Pinger
	rdb       Pinger
	startedAt time.Time
	logger    *slog.Logger
	limiter   *ratelimit.Limiter
	authLimit *ratelimit.Limiter
	// mediaLimit is the (much larger) budget for media GETs — see
	// mediaRouteTemplates. Derived in New(): the wired limiter
	// (WithMediaRateLimiter) when present, else the general limiter, so an
	// unwired server behaves exactly as it did before media routes were split
	// out. Non-nil only when s.limiter is.
	mediaLimit *ratelimit.Limiter
	// unlockLimit throttles POST /videos/{id}/unlock (a password-guessing
	// surface). Derived in New(): the configured auth limiter when present
	// (WithAuthRateLimiter), else a built-in, always-on in-memory default so the
	// endpoint is never left unthrottled — even on a single-node deployment
	// running without Redis. Always non-nil after New().
	unlockLimit *ratelimit.Limiter
	// bulkVideosLimit throttles POST /me/videos/bulk PER USER (see ratelimit.go).
	bulkVideosLimit *ratelimit.Limiter
	// remoteRatingLimit throttles remote-video vote changes PER USER.
	remoteRatingLimit *ratelimit.Limiter
	// remoteViewLimit throttles remote-video view pings PER CLIENT IP.
	remoteViewLimit *ratelimit.Limiter
	// peertubeImportLimit throttles POST /me/import/peertube PER USER.
	peertubeImportLimit *ratelimit.Limiter
	// identityImageLimit throttles identity-image uploads PER USER; nil (off)
	// when RATE_LIMIT_ENABLED is false.
	identityImageLimit *ratelimit.Limiter
	// ptSpool admits PeerTube archive uploads to local disk (process-wide).
	ptSpool *peertubeSpool
	// hlsMuxer builds video+audio downloads for split-audio imported HLS on
	// request (WithHLSMuxer); nil when the host has no ffmpeg. muxSlots bounds
	// how many run at once (maxConcurrentHLSMuxes).
	hlsMuxer HLSMuxer
	muxSlots chan struct{}
	// muxClients holds the clients with a mux in flight (one each); muxMu guards it.
	muxMu      sync.Mutex
	muxClients map[string]struct{}
	// imageNorm re-encodes uploaded identity images (identity_image_normalize.go).
	imageNorm *identityImageNorm
	// playbackStats + playbackLimit back the watch-time beacon and its owner
	// report (playback_stats.go). Nil playbackStats leaves both routes unmounted.
	playbackStats playbackStatsService
	playbackLimit *ratelimit.Limiter
	// playbackStartLimit bounds how often one client can count a new play.
	playbackStartLimit *ratelimit.Limiter
	attachmentLimit    *ratelimit.Limiter
	// contactLimit throttles the public contact form (POST /instance/contact) —
	// its own fixed-window budget, 1 request/IP/hour in production (wired in
	// cmd/api via WithContactRateLimiter). Nil (e.g. unit tests) mounts the
	// route unthrottled beyond the general limiter.
	contactLimit *ratelimit.Limiter
	// mailTestLimit throttles the admin mail probe (POST /admin/mail/test) per
	// ADMIN USER — 10 per hour in production wiring (cmd/api). The endpoint
	// cannot be pointed at an arbitrary address, so this is not an anti-relay
	// control; it protects the instance's own sending reputation, since a stuck
	// retry loop in a browser tab is enough to get a domain rate-limited by its
	// relay. Nil (e.g. unit tests) mounts the route unthrottled beyond the
	// general limiter.
	mailTestLimit *ratelimit.Limiter
	// searchResolveLimit throttles remote-URI search resolution (config-parity
	// W13): the outbound WebFinger/object fetches triggered by URI/handle-
	// shaped search queries, budgeted PER CALLER (user id, else client IP).
	// Derived in New(): the wired limiter (WithSearchResolveRateLimiter,
	// Redis-backed in cmd/api for multi-node correctness) when present, else a
	// built-in in-memory default so resolution is never unthrottled. An
	// exhausted budget degrades that search to local-only — it never fails the
	// request. Always non-nil after New().
	searchResolveLimit *ratelimit.Limiter
	// reportMessageLimit is the per-USER budget for posting to report threads:
	// every reporter message notifies all staff. Always non-nil after New().
	reportMessageLimit *ratelimit.Limiter
	// groupChangeLimit is the per-USER budget for putting people into groups
	// (creating one, adding to one): nobody agrees to being added.
	groupChangeLimit *ratelimit.Limiter
	// e2eeClaimLimit is the budget for claiming one-time keys, per caller AND
	// per target: each claim spends the target's single-use keys.
	e2eeClaimLimit *ratelimit.Limiter
	// contactMailer delivers contact-form messages to the operator (spec
	// instance-platform-info). Nil when the deployment has no outbound mail
	// path — the contact form then reports unavailable (409 / effective
	// contact_form_enabled=false).
	contactMailer     auth.Mailer
	authsvc           *auth.Service
	authTTL           time.Duration
	accountsvc        *account.Service
	oauthsvc          *auth.OAuthService
	atprotologinsvc   *auth.ATProtoOAuthService
	channelsvc        *channel.Service
	donationsvc       *donation.Service
	videosvc          *video.Service
	commentsvc        *comment.Service
	ratingsvc         *rating.Service
	notifsvc          *notification.Service
	unsubscribeSigner *unsubscribe.Signer
	playersettingssvc *playersettings.Service
	peertubeArchive   *peertubearchive.Importer
	peertubeFollows   *peertubefollows.Service
	viewerprefssvc    *viewerprefs.Service
	playlistsvc       *playlist.Service
	moderationsvc     *moderation.Service
	mutesvc           *mute.Service
	blocksvc          *block.Service
	watchwordsvc      *watchword.Service
	adminsvc          *admin.Service
	auditLog          *audit.Service
	// filescanner scans the SMALL user-supplied files that never go through the
	// video pipeline — posters, avatars, banners, playlist covers, caption
	// tracks, account-import archives. Nil means no scanner is wired at all, in
	// which case requireScanner has already refused the request (or the operator
	// opted out).
	filescanner       FileScanner
	messagingsvc      *messaging.Service
	e2eesvc           *e2ee.Service
	livesvc           *live.Service
	imagesvc          *profileimage.Service
	quotasvc          *quota.Service
	transcodesvc      *transcode.Service
	uploadsvc         *upload.Service
	uploadfinalizesvc *uploadfinalize.Service
	importsvc         *videoimport.Service
	channelsyncsvc    *channelsync.Service
	captionjobsvc     *captionjob.Service
	fedsvc            *federation.Service
	videoFed          videoFederator
	atprotosvc        *atproto.Service
	remotevideosvc    *remotevideo.Service
	authoredrcsvc     *authoredremotecomment.Service
	instancemodsvc    *instancemod.Service
	blocklistsvc      *blocklistsub.Service
	// blocklistSyncLimit throttles the admin "sync now" action (it fetches an
	// admin-supplied URL).
	blocklistSyncLimit *ratelimit.Limiter
	settingssvc        *instancesettings.Service
	// settingsSync is the settings-version poller's health record (core#115),
	// read by the admin status page's settings_sync component. An interface so
	// the page depends on the one question it asks, and nil — unit tests,
	// single-process embedders, worker-role processes — reports not_configured
	// rather than inventing a poller that does not exist.
	settingsSync settingsSyncHealth
	// processFleet reads the per-process heartbeat rows (migration 0133) so the
	// settings_sync component and the status page's process list answer for the
	// whole deployment rather than for whichever process served the request.
	// Nil — unit tests, embedders, any process without the table — omits the
	// process list and leaves settings_sync exactly as it was.
	processFleet processFleetReader
	// storageWrite is the object store's WRITE verdict (storage.WriteHealth),
	// or nil when no monitor was wired — unit tests, embedders, any process
	// built without a blob backend. It is a cached record rather than a probe:
	// /readyz reads it several times a minute and must not turn that into a PUT
	// against the store, so the monitor refreshes it on its own five-minute
	// ticker and this is a memory read.
	storageWrite storageWriteHealth
	// storageMigrationTargetWrite is the MIGRATION TARGET's write verdict. It
	// degrades the same `storage` component rather than downing it: an instance
	// whose migration target went read-only is fully able to do its job, and it
	// is the MOVE that has stopped.
	storageMigrationTargetWrite storageWriteHealth
	// mfaKEK is the boot-time MFA-KEK sample (A37-2), or nil when the check was
	// not run — unit tests, embedders, any process without an auth service. A
	// SNAPSHOT on purpose: the question it answers ("is the configured KEK the
	// one that sealed this database?") cannot change while the process lives,
	// and re-reading user_mfa on every status page would spend a query to
	// re-derive a constant.
	mfaKEK *auth.MFAKEKReport
	// searchClient talks to the vidra-search internal API (search-service W4/W9).
	// Nil when SEARCH_SERVICE_URL is unset — every search surface then degrades
	// to local behaviour. searchEnabled() gates on it; useSearchService() folds in
	// the admin runtime toggle and the client's active-health signal. It is the
	// searchGateway interface (not the concrete client) so unit tests inject a fake
	// with a programmable health flag and call log.
	searchClient searchGateway
	// searchEvents durably enqueues search domain/behavioural events to the
	// search_outbox (best-effort, never on the request path). Wired in cmd/api
	// only when the search service is enabled; nil in unit tests / when disabled,
	// where every Enqueue* is a safe no-op.
	searchEvents *searchevents.Enqueuer
	// searchWatchThrottle rate-limits video.watch_progress emission to at most one
	// event per (user,video) per 30s window (Redis SETNX). Returns true when the
	// event may be emitted. Nil (tests / no Redis) suppresses watch_progress
	// emission entirely (it is a low-value signal).
	searchWatchThrottle func(ctx context.Context, key string) bool
	sitePages           sitePageRepository
	instancedocssvc     *instancedocs.Service
	feedtokensvc        *feedtoken.Service
	mediagcsvc          *mediagc.Service
	storagemigrationsvc *storagemigration.Service
	jobStatusSvc        jobStatusProvider
	jobOperationsSvc    jobOperationsProvider
	peertubeimportsvc   peerTubeImportProvider
	ipfscontrolsvc      ipfsControlProvider
	// mailconfigsvc owns the admin-configurable outbound-mail document
	// (internal/mailconfig). Nil in tests that predate it, in which case every
	// mail capability read falls back to the boot facts it replaced.
	mailconfigsvc mailConfigProvider
	// oidcprovsvc owns the admin-managed OIDC login providers (0182).
	oidcprovsvc   oidcProviderManager
	ipfsmirrorsvc ipfsMirrorProvider
	// ipfsHealth is the mirror's cached gateway/node probe record (system_ipfs.go).
	// It is set from the SAME option that wires ipfsmirrorsvc, by type assertion,
	// so the page and the redirect decision can never be answered from different
	// sources — and so every existing fake that predates the probe keeps compiling
	// and keeps its pre-probe behaviour.
	ipfsHealth        ipfsHealthReader
	referencePlayback *referencePlayback
	// referencePins reads the verified-IPFS ledger for playback sessions
	// (ipfs_verified.go); nil, or IPFS_VERIFIED_PLAYBACK off, offers nothing.
	referencePins referencePinReader
	// referenceLedgerStatus reads the ledger summary for the admin status
	// page's ipfs_reference_ledger component (system_ipfs_reference_ledger.go).
	referenceLedgerStatus referenceLedgerStatusReader
	// referenceLedgerWarn rate-limits the ledger-failure warning.
	referenceLedgerWarn warnGate
	metrics             *observability.Metrics
	media               storage.Backend
	// pinnedPosters bounds and remembers poster verification (thumbnail_version.go).
	pinnedPosters pinnedPosterVerifier
	// mediaPresigner is the RAW primary storage backend when it can mint signed
	// URLs, and nil otherwise — including, deliberately, whenever a storage
	// migration is in flight (see WithDeliveryPresigner). It is NOT `media`:
	// `media` may be a storage.Fallback dual-read view, which cannot honestly
	// presign for either store.
	mediaPresigner storage.Presigner
	// mediaCDNEdge / mediaCDNPurge are the configured CDN, passed as opaque
	// funcs so neither this package nor internal/delivery learns the name of a
	// provider (phase-4 item 2). Both nil — the default — means no CDN source.
	mediaCDNEdge delivery.CDNLookup
	// mediaCDNMaxObject is the largest object the edge is offered; 0 is no
	// limit. See WithDeliveryCDNMaxObjectBytes.
	mediaCDNMaxObject int64
	edgeSizes         edgeSizeCache
	// hlsVirtualSegments rewrites an imported variant playlist's byte ranges
	// into slice URLs. See WithHLSVirtualSegments.
	hlsVirtualSegments bool
	// hlsSlices signs the slice URLs those playlists emit and verifies them on
	// the way back in (hls_slice_sig.go); nil without a server secret.
	hlsSlices     *hlsSliceSigner
	mediaCDNPurge delivery.CDNPurge
	// cdnPurgeAvailable reports whether that CDN has an invalidation path
	// (WithCDNPurgeAvailable); nil = no.
	cdnPurgeAvailable func() bool
	// cdnpurgesvc is the DURABLE half of the invalidation seam (migration
	// 0137): it persists whatever an immediate pass could not purge and owns
	// the account-deletion snapshot and the downloads-revocation walk. Nil when
	// no CDN is configured, and every method on it is nil-safe, so the call
	// sites never branch.
	cdnpurgesvc *cdnpurge.Service
	// deliverysvc decides where each media request's bytes come from
	// (api-proxy / presigned / cdn / ipfs-gateway). Built in New() after the
	// options have been applied; never nil, so no handler needs a nil check.
	deliverysvc delivery.Resolver
	// lookPath is exec.LookPath, indirected so the admin status page's ffmpeg
	// component can be tested on a machine that does — or does not — have ffmpeg
	// installed. A probe whose answer depends on the developer's laptop is not a
	// probe the suite can assert on. Set in New().
	lookPath func(file string) (string, error)
	// measureDisk is diskspace.Measure, indirected for the same reason as
	// lookPath: the infrastructure page's capacity block must be assertable
	// without statfs-ing the developer's real filesystem. Set in New().
	measureDisk func(path string) (diskspace.Usage, error)
	// schemaLedger reads the golang-migrate ledger for GET /schemaz. It is the
	// server's OWN pool (cmd/api passes store.Pool). Nil — unit tests, and any
	// embedder that does not wire it — reports the ledger as unread; it never
	// reports "fresh install", which would be a different and much worse lie.
	schemaLedger schemaLedgerReader
	// dbPoolStats samples this process's PostgreSQL pool for the admin status
	// page. A FUNC rather than the pool itself, and the same one the Prometheus
	// gauges pull: cmd/api owns the single translation of pgx's Stat type, so
	// neither this package nor internal/observability grows a driver import.
	// Nil — unit tests, and any embedder that wires nothing — omits the block
	// rather than reporting a pool of zeroes, which reads as a saturated pool.
	dbPoolStats func() observability.DBPoolStats
	// federationHealth reads the outbound delivery queue for the admin status
	// page's `federation` component. Nil = federation is not wired and the
	// component is absent (A29-F10, system_federation.go).
	federationHealth func(context.Context) (FederationHealth, error)
	// playbackSigner mints/verifies the short-lived, video-scoped playback tokens
	// that unlock password-protected videos (CORE-17 / W1.C2). Derived in New()
	// from the JWT secret via domain separation, so it is always present.
	playbackSigner *playback.Signer
	// drmProvider answers "is this video protected, and where does a license
	// come from" (interfaces.md §10, phase-5). Nil — every unit test, and any
	// embedder that wires nothing — is read through drm.NoDRM by drmOrNone(),
	// so there is one code path and no nil check at any call site.
	drmProvider drm.Provider
	// qoesvc records playback quality measurements (phase-4 delivery item 4).
	// Nil in unit tests and on any install without a database, where the beacon
	// route is simply absent. qoeHealthSvc is the same object seen through the
	// admin read seam.
	qoesvc       qoeRecorder
	qoeHealthSvc qoeHealthProvider
	// qoeDigester turns a request principal into the keyed, day-scoped viewer
	// digest stored on a QoE row. Nil yields an empty digest rather than an
	// unkeyed hash — see internal/qoe/digest.go for why that is the safe
	// degradation.
	qoeDigester *qoe.Digester
	// searchSubjects derives the anonymous aggregation subject (subject_id) put
	// on behavioural search events. Nil (no JWT secret) yields no subject rather
	// than an unkeyed hash — see search_subject.go for why the field exists.
	searchSubjects *pseudonym.Digester
	// liveViewers derives the keyed, day-scoped digest that distinguishes one
	// live viewer from another in the concurrent-viewer count. Its OWN domain
	// label, so a live digest and a QoE digest for the same person on the same
	// day are unrelated values and the two datasets cannot be joined. Nil yields
	// no digest, which makes the count degrade to absent rather than to a count
	// of unkeyed hashes.
	liveViewers *pseudonym.Digester
	// liveIngest is the cached RTMP-ingest probe behind the `live_ingest`
	// component. Nil on an install with no ingest control surface, which the
	// component reports as not_configured rather than ok — see system_live.go.
	liveIngest *liveIngestHealth
	// qoeClassifier maps the origin a client reports having fetched from onto
	// the closed delivery-source vocabulary. Nil classifies everything as
	// 'other', which is honest for an instance that configured no origins.
	qoeClassifier *qoe.Classifier
	// devMailCapture, when set (DEV_MAIL_CAPTURE_ENABLED only), exposes captured
	// account-security tokens via GET /api/v1/dev/email-token. Nil in production.
	devMailCapture *auth.CaptureMailer

	// userCount caches the total-account count for the registration_user_limit
	// gate and the /instance effective registration_enabled flag (config-parity
	// W7). The count is only consulted while a limit is set (default 0 keeps the
	// hot paths DB-free) and is refreshed at most every userCountTTL —
	// approximate under concurrent signups by design (race-tolerant per spec).
	// A successful signup invalidates it so the limit engages promptly.
	userCountMu      sync.Mutex
	userCount        int64
	userCountFetched time.Time

	// ownerClaimSettled latches the /instance owner_claim_pending signal once
	// it has been observed false: pending is monotone within a process (claim
	// tokens are minted only at boot, so it can go true→false but never back),
	// so a settled instance never pays the DB reads again and the hot
	// /instance path stays DB-free for the post-claim life of the process.
	ownerClaimMu      sync.Mutex
	ownerClaimSettled bool

	// draining is set by Drain() when the process has decided to stop serving,
	// and is what makes /readyz answer 503 BEFORE the listener closes. It is the
	// only signal a load balancer polling readiness can act on: a listener that
	// is already closed produces connection refusals on requests the balancer
	// had no reason not to send. Never cleared — a process that has begun
	// shutting down does not come back.
	draining atomic.Bool

	// The /readyz result cache. Readiness is polled by every load balancer,
	// orchestrator and uptime check in front of the instance, several times a
	// minute forever, and each uncached probe spends a pooled DB connection plus
	// a Redis round trip. Caching for readinessCacheTTL makes the cost
	// independent of how many things are watching, at the price of reporting a
	// dependency's state up to two seconds late — which is well inside the
	// several-consecutive-failures threshold every balancer applies anyway.
	readinessMu     sync.Mutex
	readinessCached *readinessSnapshot
}

// uploadRoutePath is the Echo route template for the original-file upload. It is
// exempted from the default body limit (which gets its own larger one).
const uploadRoutePath = "/api/v1/videos/:id/file"

// replaceRoutePath is the Echo route template for the direct video-file
// replacement upload (config-parity W14). Exempted from the default JSON body
// limit exactly like uploadRoutePath (it carries the same media payload and
// gets the same dynamic UploadMaxSize limit at registration).
const replaceRoutePath = "/api/v1/videos/:id/replace"

// uploadChunkRoutePath is the Echo route template for a resumable-upload chunk
// PUT. Like uploadRoutePath it is exempted from the default JSON body limit —
// the upload service bounds each chunk at the fixed chunk size itself.
const uploadChunkRoutePath = "/api/v1/uploads/:upload_id/chunks/:n"

// attachmentUploadRoutePath is the Echo route template for a DM attachment
// upload. Exempted from the default JSON body limit; the messaging service caps
// each attachment at 100 MiB itself (messaging-v2.md D6).
const attachmentUploadRoutePath = "/api/v1/conversations/:id/attachments"

// peertubeImportRoutePath is the Echo route template for the PeerTube archive
// import. It is exempt from the global body limit and gets its own
// PEERTUBE_IMPORT_MAX_SIZE cap (a real export bundles the video files).
const peertubeImportRoutePath = "/api/v1/me/import/peertube"

// adminJobEventsPath is the admin job-events SSE stream. It is the one route
// that gets neither a request context deadline nor a socket write deadline — it
// owns a bounded, token-expiry-capped lifetime inside its own handler.
const adminJobEventsPath = "/api/v1/admin/jobs/events"

// idleTimeout bounds how long an idle keep-alive connection is held open. It is
// deliberately independent of HTTP_READ_TIMEOUT (which http.Server would
// otherwise inherit here): a player polling an HLS playlist every few seconds
// should reuse its connection, while an abandoned one must not be held forever.
const idleTimeout = 2 * time.Minute

// Option customises the Server during construction.
type Option func(*Server)

// WithRateLimiter mounts fixed-window rate limiting (per client IP) on the API
// surface. When nil or unset, no rate limiting is applied — handy for unit tests.
func WithRateLimiter(l *ratelimit.Limiter) Option {
	return func(s *Server) { s.limiter = l }
}

// WithMediaRateLimiter gives the media GETs (mediaRouteTemplates) their own,
// much larger budget — MEDIA_RATE_LIMIT_REQUESTS per RATE_LIMIT_WINDOW, wired in
// cmd/api. Without it, media shares the general API budget, which one ordinary
// viewer exhausts in their first minute (a home page is one feed call plus ~20
// thumbnails, and HLS playback adds segments on top). It keys independently
// ("media:" + client IP) so a burst of segment reads never spends the budget the
// caller needs for real API calls.
func WithMediaRateLimiter(l *ratelimit.Limiter) Option {
	return func(s *Server) { s.mediaLimit = l }
}

// WithAuthService mounts the auth endpoints (register/login). ttl is the access
// token lifetime, reported to clients as expires_in. When unset, the auth routes
// are not registered.
func WithAuthService(svc *auth.Service, ttl time.Duration) Option {
	return func(s *Server) {
		s.authsvc = svc
		s.authTTL = ttl
	}
}

// WithAccountService mounts the account lifecycle endpoints: the §1 hard
// delete (self-service DELETE /auth/me + the admin variant), the P4 account
// export (request/status/download), and the import foundation. The self-delete
// re-confirms the password through the auth service, so these routes register
// only when both are wired.
func WithAccountService(svc *account.Service) Option {
	return func(s *Server) { s.accountsvc = svc }
}

// WithOAuthService mounts the OIDC login endpoints (begin/callback per
// provider) and the linked-identity management routes. The flow routes need
// the auth service too (it issues the resulting session); when either is
// unset, none are registered. With zero configured providers the routes exist
// but every provider name 404s.
func WithOAuthService(svc *auth.OAuthService) Option {
	return func(s *Server) { s.oauthsvc = svc }
}

// WithATProtoLoginService mounts the ATProto identity-login endpoints
// (start/callback + the public client-metadata document). The routes ARE part of
// the REST OpenAPI contract and mount whenever the service is wired; the
// service's Enabled() flag (ATPROTO_LOGIN_ENABLED) gates start/callback at
// request time (503 when off), so the documented surface is stable regardless of
// the toggle. Distinct from WithATProtoService (app-password cross-posting).
func WithATProtoLoginService(svc *auth.ATProtoOAuthService) Option {
	return func(s *Server) { s.atprotologinsvc = svc }
}

// WithAuthRateLimiter mounts a stricter, dedicated limiter on the sensitive auth
// endpoints (login, register, password-reset/verify confirmations). It is keyed
// independently of the general API limiter and emits an audit event on denial.
// When nil/unset, those routes fall back to the general limiter only.
func WithAuthRateLimiter(l *ratelimit.Limiter) Option {
	return func(s *Server) { s.authLimit = l }
}

// WithAttachmentRateLimiter mounts a per-USER limiter on the DM attachment upload
// route (messaging-v2.md D6). DM attachments do not count against the storage
// quota, so this per-user upload budget is the compensating anti-abuse control.
// It is keyed by authenticated user id (not IP) and layered over the general
// per-IP limiter. When nil/unset, the upload route is not extra-throttled.
func WithAttachmentRateLimiter(l *ratelimit.Limiter) Option {
	return func(s *Server) { s.attachmentLimit = l }
}

// WithContactRateLimiter mounts a dedicated per-IP limiter on the public
// contact form (POST /instance/contact): 1 request per IP per hour in
// production wiring. Keyed independently of the general/auth limiters. When
// nil/unset, the route falls back to the general limiter only.
func WithContactRateLimiter(l *ratelimit.Limiter) Option {
	return func(s *Server) { s.contactLimit = l }
}

// WithMailTestRateLimiter mounts a dedicated per-ADMIN-USER limiter on the mail
// probe (POST /admin/mail/test): 10 per admin per hour in production wiring. It
// is keyed by user id rather than IP because the endpoint is admin-only and a
// shared office address should not make two admins fight over one budget. When
// nil/unset, the route falls back to the general limiter only.
func WithMailTestRateLimiter(l *ratelimit.Limiter) Option {
	return func(s *Server) { s.mailTestLimit = l }
}

// WithReportMessageRateLimiter overrides the per-user report-message budget
// (cmd/api wires a Redis-backed one for multi-node correctness).
func WithReportMessageRateLimiter(l *ratelimit.Limiter) Option {
	return func(s *Server) { s.reportMessageLimit = l }
}

// WithGroupChangeRateLimiter overrides the per-user budget for putting people
// into groups (cmd/api wires the shared counter; unset → an in-memory default).
func WithGroupChangeRateLimiter(l *ratelimit.Limiter) Option {
	return func(s *Server) { s.groupChangeLimit = l }
}

// WithE2EEClaimRateLimiter overrides the per-caller, per-target budget for
// claiming one-time keys (cmd/api wires the shared counter; unset → an
// in-memory default).
func WithE2EEClaimRateLimiter(l *ratelimit.Limiter) Option {
	return func(s *Server) { s.e2eeClaimLimit = l }
}

// WithSearchResolveRateLimiter overrides the per-caller budget applied to
// remote-URI search resolution (config-parity W13). cmd/api wires a
// Redis-backed limiter when rate limiting is enabled (multi-node correctness);
// when nil/unset, New() installs an in-memory default so the outbound-fetch
// surface is never unthrottled.
func WithSearchResolveRateLimiter(l *ratelimit.Limiter) Option {
	return func(s *Server) { s.searchResolveLimit = l }
}

// WithContactMailer wires the outbound mail path the public contact form
// delivers through (the same effective mailer the auth flows use: dev capture
// wins over SMTP). When unset, the contact form is reported unavailable
// (effective contact_form_enabled=false; POST answers 409).
func WithContactMailer(m auth.Mailer) Option {
	return func(s *Server) { s.contactMailer = m }
}

// WithChannelService mounts the channel endpoints (create/list-own/get-by-handle).
// When unset, the channel routes are not registered.
func WithChannelService(svc *channel.Service) Option {
	return func(s *Server) { s.channelsvc = svc }
}

// WithDonationService mounts the simple, NON-CUSTODIAL crypto donation-address
// endpoints (P14): the caller's CRUD under /me/donation-addresses, the
// signed-challenge verification flow, and the public per-user/per-channel
// reads. The public channel read resolves a handle, so it registers only when
// the channel service is also present. When unset, none are registered.
func WithDonationService(svc *donation.Service) Option {
	return func(s *Server) { s.donationsvc = svc }
}

// WithVideoService mounts the video endpoints (create draft, get by id). Video
// creation also needs the channel service (for ownership); when either is unset
// the video routes are not registered.
func WithVideoService(svc *video.Service) Option {
	return func(s *Server) { s.videosvc = svc }
}

// WithCommentService mounts the comment endpoints. Comments are scoped to videos,
// so the comment routes register only when the video service is also present.
func WithCommentService(svc *comment.Service) Option {
	return func(s *Server) { s.commentsvc = svc }
}

// WithRatingService mounts the video rating endpoints. Ratings are scoped to
// videos, so the routes register only when the video service is also present.
func WithRatingService(svc *rating.Service) Option {
	return func(s *Server) { s.ratingsvc = svc }
}

// WithNotificationService mounts the notification endpoints and enables the
// follow/comment notification side effects. When unset, the routes are not
// registered and no notifications are created.
func WithNotificationService(svc *notification.Service) Option {
	return func(s *Server) { s.notifsvc = svc }
}

// WithViewerPrefsService mounts GET/PUT /me/content-preferences and makes the
// sensitive-content resolution honour the viewer's per-flag overrides.
func WithViewerPrefsService(svc *viewerprefs.Service) Option {
	return func(s *Server) { s.viewerprefssvc = svc }
}

// WithPlayerSettingsService mounts the per-user player-settings endpoints
// (GET/PUT /me/player-settings, PLAY-07). When unset, the routes are not
// registered.
func WithPlayerSettingsService(svc *playersettings.Service) Option {
	return func(s *Server) { s.playersettingssvc = svc }
}

// WithPlaylistService mounts the playlist endpoints (create/list/get/update/
// delete + add/remove item). Adding an item validates the video via the video
// service, so playlist routes register only when both are present.
func WithPlaylistService(svc *playlist.Service) Option {
	return func(s *Server) { s.playlistsvc = svc }
}

// WithModerationService mounts the abuse-report endpoints: reporting a video or
// comment, and the admin/moderator queue (list + resolve). Reporting a video
// needs the video service (for the public-video guard), so the report routes
// register only when both are present.
func WithModerationService(svc *moderation.Service) Option {
	return func(s *Server) { s.moderationsvc = svc }
}

// WithMuteService mounts the account-mute endpoints (mute / unmute / list the
// accounts the caller has muted). When unset, the routes are not registered.
func WithMuteService(svc *mute.Service) Option {
	return func(s *Server) { s.mutesvc = svc }
}

// WithBlockService mounts the account-block endpoints (block / unblock / list the
// accounts the caller has blocked). When unset, the routes are not registered.
// The messaging service is given this same service as its Blocker in cmd/api so
// a block gates direct messaging in both directions.
func WithBlockService(svc *block.Service) Option {
	return func(s *Server) { s.blocksvc = svc }
}

// WithWatchWordService mounts the moderation watched-words endpoints (add / list /
// delete instance-wide watched terms). When unset, the routes are not registered.
func WithWatchWordService(svc *watchword.Service) Option {
	return func(s *Server) { s.watchwordsvc = svc }
}

// WithAdminService mounts the admin user-management endpoints (list/search users,
// edit role + active flag). When unset, the routes are not registered.
func WithAdminService(svc *admin.Service) Option {
	return func(s *Server) { s.adminsvc = svc }
}

// WithMessagingService mounts the direct-messaging endpoints (start/list
// conversations, send/list messages). When unset, the routes are not registered.
func WithMessagingService(svc *messaging.Service) Option {
	return func(s *Server) { s.messagingsvc = svc }
}

// WithE2EEService mounts the E2EE endpoints (device registry, one-time-key
// upload/count/claim) and enables the encrypted branch of the conversation
// endpoints (start {encrypted:true}, envelope send/read). When unset, none of
// that surface exists and plaintext messaging behaves exactly as before.
func WithE2EEService(svc *e2ee.Service) Option {
	return func(s *Server) { s.e2eesvc = svc }
}

// WithLiveService mounts the live-stream endpoints (create/list/get/delete +
// stream-key regeneration). When unset, the routes are not registered.
func WithLiveService(svc *live.Service) Option {
	return func(s *Server) { s.livesvc = svc }
}

// WithProfileImageService mounts the avatar/banner endpoints: upload/delete for
// the caller's own account, owner-only upload/delete per channel, and the
// public serving routes. The channel routes additionally need the channel
// service (for handle resolution + ownership); when unset, none are registered.
func WithProfileImageService(svc *profileimage.Service) Option {
	return func(s *Server) { s.imagesvc = svc }
}

// WithQuotaService wires per-user storage quotas: GET /api/v1/me/quota (the
// caller's usage + effective cap) and enforcement on the original-file upload
// and URL import (422 quota_exceeded when the incoming file would not fit).
// When unset, no quota route is registered and uploads are never quota-checked.
func WithQuotaService(svc *quota.Service) Option {
	return func(s *Server) { s.quotasvc = svc }
}

// WithTranscodeService wires the HLS transcoding read side: the video detail's
// hls_url/renditions fields and the /videos/{id}/hls/* serving routes (which
// register only when the video service is also present). The write side (the
// enqueue hook + worker) is wired in cmd/api, gated by TRANSCODING_ENABLED.
func WithTranscodeService(svc *transcode.Service) Option {
	return func(s *Server) { s.transcodesvc = svc }
}

// WithMediaGCService mounts the admin media garbage-collection endpoint
// (POST /admin/media/gc). The scheduled daily sweep is wired separately in
// cmd/api.
func WithMediaGCService(svc *mediagc.Service) Option {
	return func(s *Server) { s.mediagcsvc = svc }
}

// WithStorageMigrationService mounts the admin storage-migration endpoints. It
// is wired unconditionally in cmd/api — including when no target backend is
// configured — so the read and CANCEL surfaces always exist: the one campaign an
// operator most needs to be able to stop is one left behind by a configuration
// that has since changed. Start itself answers 503 without a target.
func WithStorageMigrationService(svc *storagemigration.Service) Option {
	return func(s *Server) { s.storagemigrationsvc = svc }
}

// WithJobStatusService mounts the compatibility queue overview plus the unified
// individual-run/detail/SSE read side. The source queues remain authoritative;
// job_runs/job_events are a transactionally maintained sanitized projection.
func WithJobStatusService(svc jobStatusProvider) Option {
	return func(s *Server) {
		s.jobStatusSvc = svc
		if operations, ok := svc.(jobOperationsProvider); ok {
			s.jobOperationsSvc = operations
		}
	}
}

// WithQoEService mounts the playback-quality beacon and the admin
// playback-health read (phase-4 delivery item 4).
//
// digester and classifier are separate arguments rather than fields on the
// service because they are REQUEST-side concerns: one turns a request principal
// into a stored digest, the other turns a client-reported origin into a delivery
// source, and neither has anything to do with rolling up or pruning. Keeping
// them out of qoe.Service is what lets the rollup worker run in a process that
// never sees a request.
//
// Either may be nil and degrades safely: no digester means events carry no
// viewer field, and no classifier means every origin is 'other'.
func WithQoEService(svc qoeRecorder, digester *qoe.Digester, classifier *qoe.Classifier) Option {
	return func(s *Server) {
		s.qoesvc = svc
		if health, ok := svc.(qoeHealthProvider); ok {
			s.qoeHealthSvc = health
		}
		s.qoeDigester = digester
		s.qoeClassifier = classifier
	}
}

// WithLiveViewerDigester wires the live concurrent-viewer digester. Without it
// the viewer count is simply absent from every projection — see
// internal/live/viewers.go for why absent and not zero.
func WithLiveViewerDigester(d *pseudonym.Digester) Option {
	return func(s *Server) { s.liveViewers = d }
}

// WithLiveIngestProber wires the RTMP ingest probe behind the `live_ingest`
// health component. A nil prober leaves the component reporting
// not_configured — see system_live.go for why that is not "ok".
func WithLiveIngestProber(p liveIngestProber) Option {
	return func(s *Server) {
		if p == nil {
			return
		}
		s.liveIngest = &liveIngestHealth{prober: p}
	}
}

// WithPeerTubeImportService mounts the admin PeerTube-import endpoints (launch a
// dry-run/run, list runs, poll one run). The routes are ALWAYS registered when
// the service is wired (stable contract for the vidra-user admin "Import from
// PeerTube" UI); the launch endpoint answers 503 when no source is configured on
// the server. The source connection is server-config-only — the browser never
// sends a DSN or credential. When unset, the routes are not registered.
func WithPeerTubeImportService(svc peerTubeImportProvider) Option {
	return func(s *Server) { s.peertubeimportsvc = svc }
}

// WithIPFSMirrorService wires the hybrid IPFS media-mirror service (fix_plan
// P19). It backs the real GET /api/v1/ipfs/status payload and the unlisted-toggle
// re-evaluation. The routes are always mounted (stable contract); when this is
// unset but IPFS_ENABLED, status answers an honest 501. When unset, the re-eval
// hook is skipped.
func WithIPFSMirrorService(svc ipfsMirrorProvider) Option {
	return func(s *Server) {
		s.ipfsmirrorsvc = svc
		// The real *ipfsmirror.Service carries the probe record; a fake need not.
		// Asserting rather than widening the provider interface keeps the delivery
		// gate honest (health and redirect read one object) without making every
		// existing test fake implement a probe it has nothing to say about.
		if h, ok := svc.(ipfsHealthReader); ok {
			s.ipfsHealth = h
		}
	}
}

// WithIPFSHealth wires ONLY the mirror's probe record. It exists for the tests
// that assert the component and the redirect gate against a staged gateway
// verdict, without standing up a whole mirror service to do it.
func WithIPFSHealth(h ipfsHealthReader) Option {
	return func(s *Server) { s.ipfsHealth = h }
}

// WithDeliveryPresigner wires the backend that mints signed object URLs for
// direct delivery (phase-2 storage item 6). Unset — the local backend, or a
// deployment mid-storage-migration — means media is always served by the API
// byte proxy, which is the shipped behaviour.
//
// The argument must be the RAW primary backend. A storage.Fallback deliberately
// implements no optional capability precisely because a URL signed against one
// store, for an object that currently lives in the other, is a 404 the API can
// no longer fall back from; cmd/api therefore passes nothing at all while a
// migration target is configured.
//
// Wiring a presigner does NOT turn presigned delivery on: that is the
// delivery_presign_enabled admin setting, default off.
func WithDeliveryPresigner(p storage.Presigner) Option {
	return func(s *Server) { s.mediaPresigner = p }
}

// WithDeliveryCDN wires the configured CDN as the edge source and the purge
// hook behind it (phase-4 delivery item 2). Unset — the default, and every
// install that has set no DELIVERY_CDN_BASE_URL — means no CDN source exists at
// all, which is the shipped behaviour.
//
// Both arguments are FUNCS, not a provider type, and that is load-bearing
// rather than stylistic: it is what keeps every CDN vendor out of this package
// and out of internal/delivery. cmd/api constructs internal/cdn and passes its
// two methods through; nothing on this side of the seam can name a provider.
//
// Wiring a CDN does NOT turn CDN delivery on: that is the delivery_cdn_enabled
// admin setting, default off, read per request. purge is deliberately live
// regardless of that setting — switching delivery off does not evict what the
// edge is already holding.
func WithDeliveryCDN(edge delivery.CDNLookup, purge delivery.CDNPurge) Option {
	return func(s *Server) {
		s.mediaCDNEdge = edge
		s.mediaCDNPurge = purge
	}
}

// WithDeliveryCDNMaxObjectBytes sets the largest object a viewer is redirected
// to the edge for (DELIVERY_CDN_MAX_OBJECT_BYTES). An edge will not STORE an
// object past its own limit, and a redirect to one buys nothing but a second
// hop — see delivery.WithCDNMaxObjectBytes for what it was measured to cost.
// n <= 0 is no limit.
func WithDeliveryCDNMaxObjectBytes(n int64) Option {
	return func(s *Server) { s.mediaCDNMaxObject = n }
}

// WithHLSVirtualSegments makes an imported rendition's playlist address each
// segment as a URL of its own (?br=) instead of a byte range of one file
// (HLS_VIRTUAL_SEGMENTS). A rendition file is routinely larger than an edge
// will store, so as byte ranges every segment crosses this instance; a slice
// is small enough for the edge to hold, for a short revalidated window. Off
// by default so an upgrade changes no playlist on its own.
func WithHLSVirtualSegments(on bool) Option {
	return func(s *Server) { s.hlsVirtualSegments = on }
}

// WithCDNPurgeAvailable tells the server whether the wired CDN can invalidate
// what it holds. The purge func above is always present; whether it reaches
// anything is the provider's configuration, and a change that depends on being
// able to recall cached bytes (raising the sensitive sign-in wall) has to know.
func WithCDNPurgeAvailable(f func() bool) Option {
	return func(s *Server) { s.cdnPurgeAvailable = f }
}

// WithCDNPurgeQueue wires the durable purge queue (internal/cdnpurge). Unset —
// every install with no CDN — leaves a nil service, which every caller in
// media_purge.go handles by doing exactly what it did before this queue
// existed: one immediate pass and one warning.
//
// It is a SEPARATE option from WithDeliveryCDN because the queue needs a
// database and the edge does not, and because a worker-only process wires the
// queue with no HTTP server at all.
func WithCDNPurgeQueue(svc *cdnpurge.Service) Option {
	return func(s *Server) { s.cdnpurgesvc = svc }
}

// WithDRM wires the configured content-protection provider (interfaces.md §10,
// phase-5). Unset — every install that has set no DRM_PROVIDER — is read as
// drm.NoDRM, which reports clear media for every video, so the routes and the
// session response are unchanged from before the seam existed.
//
// A PROVIDER, not opaque funcs, unlike WithDeliveryCDN. That option takes funcs
// because internal/delivery's import list is the enforcement of "no CDN vendor
// in core media logic". Here the vendor-neutrality is enforced INSIDE
// internal/drm — nothing in that package imports or names a vendor — so
// consuming its interface directly couples this package to a Vidra abstraction
// rather than to a vendor, and three opaque funcs would only obscure that the
// three calls are one object.
//
// Wiring a provider does NOT protect anything: content protection is a property
// of a video that has been packaged with keys, and the packaging half of the
// seam has not landed.
func WithDRM(p drm.Provider) Option {
	return func(s *Server) { s.drmProvider = p }
}

// WithDBPoolStats wires a sampler for this process's PostgreSQL pool, so the
// admin status page can report live saturation (phase-5 multi-node floor).
//
// It takes the SAME func cmd/api hands observability.RegisterDBPoolSource, and
// that sharing is the point: pool saturation was invisible before phase 5, and
// the fix that landed was Prometheus-only — so an operator with no metrics
// stack, which is the default, still could not answer "is my pool the
// bottleneck". The admin page is where they already are when they ask.
//
// Unset means the block is ABSENT from the response, not zero: a pool reported
// as 0 of 0 is indistinguishable from a pool that is fully checked out.
func WithDBPoolStats(sample func() observability.DBPoolStats) Option {
	return func(s *Server) { s.dbPoolStats = sample }
}

// WithFederationHealth mounts the `federation` component on GET /admin/system:
// the outbound delivery backlog, its dead letters, and when a delivery last
// succeeded (A29-F10).
//
// Unset means the component is ABSENT rather than "ok", on the same doctrine as
// the pool block above: an instance with federation switched off has no
// federation health, and claiming it is fine would be a claim about something
// that is not running.
func WithFederationHealth(read func(context.Context) (FederationHealth, error)) Option {
	return func(s *Server) { s.federationHealth = read }
}

// WithMetrics attaches the Prometheus RED-metrics registry. When set AND
// cfg.MetricsEnabled is true, the request choke point records per-request
// counters/histograms and GET /metrics serves the scrape. Mirrors the echo-otel
// gating: off by default, zero cost. When nil, no metrics are recorded and the
// scrape route is absent.
func WithMetrics(m *observability.Metrics) Option {
	return func(s *Server) { s.metrics = m }
}

// WithUploadService mounts the resumable/chunked upload endpoints (open session,
// PUT chunk, GET progress, complete, cancel). Completion runs the assembled file
// through the same video pipeline as a direct upload, so the routes register
// only when the video service is also present. When unset, the routes are absent
// (direct multipart upload still works).
func WithUploadService(svc *upload.Service) Option {
	return func(s *Server) { s.uploadsvc = svc }
}

// WithUploadFinalizeService wires the queue that carries an accepted completion
// (migration 0120). It is what makes POST /uploads/{id}/complete a 202 rather
// than a request that assembles, re-uploads, hashes and probes the whole file
// inline — work that cannot fit a 30s deadline, or a CDN's origin-response cap,
// on any real video. Without it the complete route answers 503: refusing is the
// only honest response, since the synchronous path it replaced is exactly the
// bug being fixed.
func WithUploadFinalizeService(svc *uploadfinalize.Service) Option {
	return func(s *Server) { s.uploadfinalizesvc = svc }
}

// WithVideoImportService mounts the asynchronous URL-import endpoints (enqueue +
// status). The enqueue authorises the video via the video service, so the routes
// register only when the video service is also present. When unset, the import
// routes are not registered.
func WithVideoImportService(svc *videoimport.Service) Option {
	return func(s *Server) { s.importsvc = svc }
}

// WithChannelSyncService mounts the channel auto-sync endpoints (W2.C4): create /
// list / delete / sync-now. The service's Enabled() flag (CHANNEL_SYNC_ENABLED +
// yt-dlp import) gates the create/sync-now handlers (503 when off); the routes
// themselves are always registered when the service is present so the contract is
// stable. When unset, the routes are not registered.
func WithChannelSyncService(svc *channelsync.Service) Option {
	return func(s *Server) { s.channelsyncsvc = svc }
}

// WithCaptionJobService mounts the auto-caption (Whisper) endpoints (request +
// status). The routes are always registered when the service is present — even
// when auto-captioning is disabled, in which case the request endpoint answers
// 503 — so the documented contract surface stays stable. The enqueue authorises
// the video via the video service.
func WithCaptionJobService(svc *captionjob.Service) Option {
	return func(s *Server) { s.captionjobsvc = svc }
}

// WithFederationService wires the ActivityPub federation service. The AP root
// routes (NodeInfo/WebFinger/actors/inboxes/collections) are mounted only when
// this is set AND cfg.FederationEnabled is true — so they are absent by default
// and never appear in the REST OpenAPI contract. The REST remote-follow routes
// (/api/v1/me/remote-follows, remote-content §3) mount whenever the service is
// wired and ARE part of the OpenAPI contract. See .ralph/specs/federation.md.
func WithFederationService(svc *federation.Service) Option {
	return func(s *Server) { s.fedsvc = svc }
}

// WithATProtoService mounts the ATProto / Bluesky link/status/unlink endpoints
// (/api/v1/me/atproto, P10.2 — a Vidra extension). The routes ARE part of the
// REST OpenAPI contract and mount whenever the service is wired; the service's
// own Enabled() flag (ATPROTO_ENABLED) gates them at request time (503 when off),
// so the documented surface is stable regardless of the toggle. See
// .ralph/specs/atproto.md.
func WithATProtoService(svc *atproto.Service) Option {
	return func(s *Server) { s.atprotosvc = svc }
}

// WithRemoteVideoService mounts the remote-video read endpoints (metadata +
// cached thumbnail of federated videos ingested by the inbox). These are REST
// contract surface (documented in api/openapi.yaml), unlike the AP root routes.
// When unset, the routes are not registered.
func WithRemoteVideoService(svc *remotevideo.Service) Option {
	return func(s *Server) { s.remotevideosvc = svc }
}

// WithAuthoredRemoteCommentService mounts the WRITE side of comments on remote
// videos (migration 0147): POST /remote-videos/{id}/comments plus PATCH/DELETE of
// the author's own comment. REST contract surface. When unset, only the read/
// mirror thread is served and authoring is unavailable.
func WithAuthoredRemoteCommentService(svc *authoredremotecomment.Service) Option {
	return func(s *Server) { s.authoredrcsvc = svc }
}

// WithInstanceModerationService mounts instance-level moderation: the caller's
// per-user instance mutes and the admin instance blocklist. When unset, the
// routes are not registered.
func WithInstanceModerationService(svc *instancemod.Service) Option {
	return func(s *Server) { s.instancemodsvc = svc }
}

// WithSettingsService wires the DB-backed instance-settings overlay (fix_plan
// P10). When set, GET /api/v1/instance and the registration/upload/import/
// live-create/comment-create gates consult the effective value (DB override, else
// config default) instead of the static config, and the admin GET/PATCH
// /api/v1/admin/instance-settings routes are registered. When unset, those gates
// fall back to the static config and the admin routes are not mounted.
func WithSettingsService(svc *instancesettings.Service) Option {
	return func(s *Server) {
		s.settingssvc = svc
		// Register the instance taxonomy so video.IsCategory validates against
		// what this instance actually offers. The provider is a function, so a
		// category added or removed by an admin applies on the next request
		// rather than at the next restart. Without this, an instance whose
		// categories came from a PeerTube import would reject every one of them.
		video.SetCategoryProvider(svc.Categories)
	}
}

// WithSettingsPoller wires the settings-version poller's health record into
// the admin status page (GET /api/v1/admin/system, component settings_sync).
// The poller keeps this replica's in-memory instance settings in agreement
// with the fleet's; without this its only failure signal is a log line, and a
// replica whose every tick fails serves the settings it booted with, silently,
// until restart — the same invisible-staleness class the poller itself closes.
func WithSettingsPoller(p settingsSyncHealth) Option {
	return func(s *Server) { s.settingsSync = p }
}

// WithProcessFleet wires the per-process heartbeat reader (migration 0133) into
// the admin status page. With it, settings_sync stops being a report on the
// process that served the request and becomes a report on the DEPLOYMENT: a
// worker that has stopped checking in, or one whose settings poll is failing,
// degrades the page and is named on it. Without it the page behaves exactly as
// it did before — this replica's own poller and nothing else.
func WithProcessFleet(f processFleetReader) Option {
	return func(s *Server) { s.processFleet = f }
}

// WithStorageWriteHealth wires the object store's write verdict into the
// storage component of /readyz and the admin status page.
//
// Without it an instance whose credential can read but not write boots green and
// stays green: every other storage probe in this codebase is a read
// (EnsureBucket is a HeadBucket, the ownership-marker read is a GET, the
// emptiness check is a list), and A24 measured exactly that instance serving
// every page and failing every upload with a bare 500.
func WithStorageWriteHealth(h storageWriteHealth) Option {
	return func(s *Server) { s.storageWrite = h }
}

// WithStorageMigrationTargetWriteHealth wires the MIGRATION TARGET's write
// verdict into the same storage component.
//
// It is a DEGRADE and never a down, and the distinction is the whole ruling A34
// produced. A target that stops accepting writes used to take the process down
// at boot; now it pauses the campaign, and the instance carries on serving every
// read and every page. Reporting that as `down` would replace one lie with
// another — the storage this instance serves from is fine — while reporting it
// as nothing at all would leave an operator watching a campaign that has quietly
// stopped making progress, which is the shape of the other finding in the same
// list.
func WithStorageMigrationTargetWriteHealth(h storageWriteHealth) Option {
	return func(s *Server) { s.storageMigrationTargetWrite = h }
}

// WithMFAKEKReport records the boot-time MFA-KEK sample (A37-2) so /readyz and
// the admin status page can report a KEK that decrypts nothing this database
// holds.
//
// Without it the fault has no surface at all: the key is only ever validated for
// shape, so an api restored with the wrong MFA_KEY_KEK boots, probes healthy and
// serves everything except a second-factor login — and nobody learns that until
// the first person with TOTP tries to sign in.
func WithMFAKEKReport(r auth.MFAKEKReport) Option {
	return func(s *Server) { s.mfaKEK = &r }
}

// WithSearchClient wires the vidra-search internal-API gateway (search-service
// W4/W9). When set — and the admin toggle is on and the client reports Healthy() —
// GET /search/suggestions, the recommendation rails, the search-history proxy, and
// handleSearchVideos route to vidra-search (each degrading silently to local
// behaviour on any per-request error); when unset/off/unhealthy, all of those use
// their local backups. The parameter is the searchGateway interface: the concrete
// *searchclient.Client satisfies it, and tests pass a fake.
func WithSearchClient(c searchGateway) Option {
	return func(s *Server) { s.searchClient = c }
}

// WithSearchEvents wires the search-event outbox enqueuer (search-service W4).
// When set, publish/edit/delete/moderation/settings/watch hooks and the public
// event endpoint enqueue search events to the durable search_outbox. When unset,
// every Enqueue* is a no-op (the enqueuer is a nil-safe receiver).
func WithSearchEvents(e *searchevents.Enqueuer) Option {
	return func(s *Server) { s.searchEvents = e }
}

// WithSearchWatchThrottle wires the video.watch_progress emission throttle
// (search-service W4): a Redis SETNX gate that admits at most one progress event
// per (user,video) per 30s window. When unset, watch_progress events are not
// emitted.
func WithSearchWatchThrottle(fn func(ctx context.Context, key string) bool) Option {
	return func(s *Server) { s.searchWatchThrottle = fn }
}

// WithInstanceDocumentsService wires the instance-document store (config-parity
// W1): the admin GET/PUT /admin/instance-documents/{name} editor surface and
// the public delivery routes (/instance/homepage, /instance/custom.css,
// /instance/custom.js), plus the customization/homepage hashes on GET
// /instance. When unset, none of those routes are registered and the hashes
// report empty.
func WithInstanceDocumentsService(svc *instancedocs.Service) Option {
	return func(s *Server) { s.instancedocssvc = svc }
}

// WithAuditLog wires the durable audit-log service. When set, s.audit persists
// each security-audit event (best-effort) in addition to logging it, and the
// GET /api/v1/admin/audit-log endpoint is registered. When unset, audit events
// are slog-only and the endpoint is not mounted.
func WithAuditLog(svc *audit.Service) Option {
	return func(s *Server) { s.auditLog = svc }
}

// WithFileScanner wires the malware scanner used for the small user-supplied
// files that do not go through the video pipeline (posters, avatars, banners,
// playlist covers, caption tracks, account-import archives). Those are scanned
// in memory BEFORE they are stored, so a rejected file never reaches the object
// store. When unset those routes store unscanned — which requireScanner only
// permits under the explicit MALWARE_SCAN_MODE=disabled opt-out.
func WithFileScanner(sc FileScanner) Option {
	return func(s *Server) { s.filescanner = sc }
}

// WithMediaStorage gives the server the blob backend used to stream stored media
// (the original-file endpoint). It should be the same backend the video service
// writes uploads to. When unset, the streaming route serves 503.
func WithMediaStorage(b storage.Backend) Option {
	return func(s *Server) { s.media = b }
}

// WithSchemaLedger gives GET /schemaz a reader for the migration ledger. Pass
// the pool the server is already using — the surface answers a probe, and
// opening a connection per call (what dbmigrate.Version does, on top of creating
// the ledger table when it is absent) is the wrong shape for one. When unset,
// /schemaz still answers 200 and says the ledger could not be read.
func WithSchemaLedger(r schemaLedgerReader) Option {
	return func(s *Server) { s.schemaLedger = r }
}

// WithLogger overrides the structured logger (default: slog.Default()). Used to
// route request/error/audit logs to a specific destination — and by tests to
// capture audit events.
func WithLogger(l *slog.Logger) Option {
	return func(s *Server) {
		if l != nil {
			s.logger = l
		}
	}
}

// WithDevMailCapture wires the DEVELOPMENT-ONLY mail-capture reader. When set,
// GET /api/v1/dev/email-token exposes the most recent captured account-security
// token for an email so end-to-end tests can complete the reset/verify flows.
// The route is registered ONLY when this option is provided (i.e. when
// DEV_MAIL_CAPTURE_ENABLED is on), so production never carries it. It is
// intentionally absent from api/openapi.yaml — a test seam, not a public
// contract surface — so the OpenAPI drift test does not mount it.
func WithDevMailCapture(c *auth.CaptureMailer) Option {
	return func(s *Server) { s.devMailCapture = c }
}

// New constructs the HTTP server with middleware and routes registered. db and
// rdb may be nil (e.g. in unit tests); readiness reports them as unconfigured.
// It uses the process-wide slog default logger for request and error logging.
func New(cfg *config.Config, db, rdb Pinger, opts ...Option) *Server {
	e := echo.New()
	// Client-IP extraction. Echo's DEFAULT RealIP() takes the FIRST entry of
	// X-Forwarded-For from ANY caller, so without this every per-IP budget on the
	// instance — the auth limiter, the contact-form limiter, the video-password
	// unlock limiter — is defeated by one attacker-supplied header, and there is
	// no per-account lockout behind them. ExtractIPFromXFFHeader instead walks the
	// chain from the RIGHT and returns the nearest UNTRUSTED hop, so:
	//   - a direct public client that invents an XFF is keyed on its real address
	//     (its own socket address is untrusted, so the header is ignored);
	//   - a request relayed by the reverse proxy or by the Next.js SSR container
	//     (both loopback/private, hence trusted) is keyed on the real visitor's
	//     address that they appended — which is what stops every server-rendered
	//     page view from sharing the frontend container's single bucket.
	// Trust is therefore exactly "loopback + RFC1918/ULA + link-local", i.e. the
	// compose network and anything on the host — PLUS whatever TRUSTED_PROXY_CIDRS
	// names. That variable is the answer to the case this comment used to only
	// describe: a deployment that terminates TLS on a PUBLIC address (a cloud LB, a
	// CDN, the operator-run proxy of VIDRA_TLS_MODE=external) has a hop that is
	// untrusted by default, which is fail-safe rather than fail-open — the proxy
	// itself becomes the client for limiting purposes — but it means one shared
	// bucket for every visitor behind it. Adding the terminator's network here is
	// the deliberate act that fixes it; see config.TrustedProxyCIDRs for why it is
	// never inferred.
	// This must be set before routes() so every limiter sees the same key.
	trustOptions := []echo.TrustOption{
		echo.TrustLoopback(true),
		echo.TrustPrivateNet(true),
		echo.TrustLinkLocal(true),
	}
	for _, network := range cfg.TrustedProxyNets() {
		trustOptions = append(trustOptions, echo.TrustIPRange(network))
	}
	e.IPExtractor = echo.ExtractIPFromXFFHeader(trustOptions...)
	// Server-level socket timeouts. HTTP_READ_TIMEOUT / HTTP_WRITE_TIMEOUT were
	// parsed but never applied before this (echo.Start used the zero-valued
	// default http.Server), which left the process with NO slow-loris backstop at
	// all — the per-request context deadline cannot interrupt a blocking socket
	// read or write.
	//
	// The split matters. ReadHeaderTimeout is the one that can be tight: it bounds
	// the header phase only, which is independent of body size, and it is the
	// actual slow-loris vector. ReadTimeout and WriteTimeout are hard socket
	// deadlines covering the request BODY and the whole RESPONSE, so applying the
	// configured 15s/30s to them unconditionally would truncate precisely the
	// traffic this change exists to fix: an 8 MiB resumable chunk PUT and a 2 GiB
	// download. requestDeadline therefore EXTENDS both to
	// HTTP_STREAM_REQUEST_TIMEOUT on the streaming routes (and clears them for the
	// admin SSE stream, which must outlive any write deadline); everywhere else
	// the tight values stand.
	//
	// IdleTimeout is set explicitly because http.Server silently inherits
	// ReadTimeout when it is zero — leaving it unset would quietly turn
	// HTTP_READ_TIMEOUT into the keep-alive idle budget too, which is a different
	// decision with different consequences (connection churn for HLS players
	// polling a playlist).
	httpSrv := &http.Server{
		Addr:              cfg.HTTPAddr(),
		Handler:           e,
		ReadHeaderTimeout: cfg.HTTPReadTimeout,
		ReadTimeout:       cfg.HTTPReadTimeout,
		WriteTimeout:      cfg.HTTPWriteTimeout,
		IdleTimeout:       idleTimeout,
	}

	s := &Server{echo: e, httpSrv: httpSrv, cfg: cfg, db: db, rdb: rdb, startedAt: time.Now(), logger: slog.Default(), lookPath: exec.LookPath, measureDisk: diskspace.Measure}
	// Playback-token signer for password-protected videos (CORE-17). Its key is
	// derived from the JWT secret via domain separation, so a playback token is
	// cryptographically independent of an account access token.
	s.playbackSigner = playback.NewSigner([]byte(cfg.JWTSecret))
	// Anonymous aggregation subject for behavioural search events. Keyed from the
	// same JWT secret under its OWN domain-separation label (no new env var: the
	// secret always has a value, and production validate() already requires >= 32
	// bytes), so nothing to configure and no deployment to break. An install with
	// no secret yields a nil digester and simply no subject_id — see
	// search_subject.go.
	// One-click List-Unsubscribe verifier, keyed from the same JWT secret under
	// its own label (internal/unsubscribe); nil without a secret.
	s.unsubscribeSigner = unsubscribe.New([]byte(cfg.JWTSecret))
	s.searchSubjects = pseudonym.New([]byte(cfg.JWTSecret), searchSubjectDomainSeparation)
	s.hlsSlices = newHLSSliceSigner([]byte(cfg.JWTSecret))
	for _, opt := range opts {
		opt(s)
	}
	// The unlock endpoint is a password-guessing surface, so it is ALWAYS
	// rate-limited: a configured auth limiter (shared with login) takes
	// precedence, otherwise a built-in in-memory default engages so the endpoint
	// is never unthrottled on a deployment without Redis (W1 audit).
	if s.authLimit != nil {
		s.unlockLimit = s.authLimit
	} else {
		s.unlockLimit = ratelimit.NewLimiter(ratelimit.NewMemoryCounter(), defaultUnlockRateLimit, defaultUnlockRateWindow)
	}
	// Bulk video actions each run the full delete/update pipeline up to 100
	// times, so they always carry a per-user budget, wired in-process like unlock.
	s.bulkVideosLimit = ratelimit.NewLimiter(ratelimit.NewMemoryCounter(), defaultBulkVideosRateLimit, defaultBulkVideosRateWindow)
	s.remoteRatingLimit = ratelimit.NewLimiter(ratelimit.NewMemoryCounter(), defaultRemoteRatingRateLimit, defaultRemoteRatingRateWindow)
	s.remoteViewLimit = ratelimit.NewLimiter(ratelimit.NewMemoryCounter(), defaultRemoteViewRateLimit, defaultRemoteViewRateWindow)
	s.peertubeImportLimit = ratelimit.NewLimiter(ratelimit.NewMemoryCounter(), defaultPeerTubeImportRateLimit, defaultPeerTubeImportRateWindow)
	s.ptSpool = newPeerTubeSpool()
	s.imageNorm = newIdentityImageNorm()
	if cfg.RateLimitEnabled {
		s.identityImageLimit = ratelimit.NewLimiter(ratelimit.NewMemoryCounter(), defaultIdentityImageRateLimit, defaultIdentityImageRateWindow)
	}
	s.muxSlots = make(chan struct{}, maxConcurrentHLSMuxes)
	if s.peertubeArchive != nil {
		// A process killed mid-import leaves its spool file behind; reclaim it.
		sweepStalePeerTubeSpools(s.peertubeSpoolDir(), 2*time.Hour, time.Now(), s.logger)
	}
	s.playbackLimit = ratelimit.NewLimiter(ratelimit.NewMemoryCounter(), defaultPlaybackRateLimit, defaultPlaybackRateWindow)
	s.playbackStartLimit = ratelimit.NewLimiter(ratelimit.NewMemoryCounter(), defaultPlaybackStartLimit, defaultPlaybackStartWindow)
	// Remote-URI search resolution (config-parity W13) triggers outbound
	// fetches, so it always carries a per-caller budget: the wired limiter
	// (Redis-backed in cmd/api) when present, else an in-memory default.
	if s.searchResolveLimit == nil {
		s.searchResolveLimit = ratelimit.NewLimiter(ratelimit.NewMemoryCounter(), defaultSearchResolveRateLimit, defaultSearchResolveRateWindow)
	}
	s.blocklistSyncLimit = ratelimit.NewLimiter(ratelimit.NewMemoryCounter(), blocklistSyncRateLimit, blocklistSyncRateWindow)
	if s.reportMessageLimit == nil {
		s.reportMessageLimit = ratelimit.NewLimiter(ratelimit.NewMemoryCounter(), defaultReportMessageRateLimit, time.Hour)
	}
	if s.groupChangeLimit == nil {
		s.groupChangeLimit = ratelimit.NewLimiter(ratelimit.NewMemoryCounter(), defaultGroupChangeRateLimit, time.Hour)
	}
	if s.e2eeClaimLimit == nil {
		s.e2eeClaimLimit = ratelimit.NewLimiter(ratelimit.NewMemoryCounter(), defaultE2EEClaimRateLimit, time.Hour)
	}
	// Media falls back to the general limiter when no dedicated one was wired, so
	// a server built without WithMediaRateLimiter (unit tests, embedders) behaves
	// exactly as it did before the split.
	if s.mediaLimit == nil {
		s.mediaLimit = s.limiter
	}
	e.HTTPErrorHandler = s.httpErrorHandler

	e.Use(middleware.Recover())
	// Security response headers on every response (incl. recovered 5xx). HSTS
	// follows the instance's public ORIGIN rather than VIDRA_ENV: pinning HTTPS on
	// a deployment that deliberately has none (VIDRA_ALLOW_PLAIN_HTTP) is how a lab
	// instance becomes unreachable from a browser that once visited it, and the
	// same predicate decides Secure cookies, so the two cannot disagree.
	e.Use(secureHeaders(cfg.PublicOriginIsHTTPS()))
	e.Use(middleware.RequestID())
	// correlationID runs after RequestID (to mint from it) and before the request
	// logger (so `correlation_id` is present on the emitted line).
	e.Use(correlationID())
	// OpenTelemetry HTTP instrumentation (only when enabled — zero cost off). It
	// runs before the request logger so the active span's trace_id/span_id are in
	// context when the line is emitted, and it accepts inbound W3C traceparent.
	if cfg.OTelEnabled {
		e.Use(echootel.NewMiddleware(cfg.OTelServiceName))
	}
	e.Use(s.requestLogger())
	// Cookie-mode auth sessions need credentialed CORS so the browser attaches
	// the vidra_refresh cookie cross-origin. Allow-Credentials is only ever
	// granted to the explicit allow-list — never combined with a wildcard
	// origin (echoing "*" with credentials is unsafe; the browser rejects it).
	// Public-media preflight (A29 remediation). Registered BEFORE the CORS
	// middleware on purpose: it pre-seeds the wildcard answer for the media
	// routes, and the CORS middleware overwrites it with the credentialed
	// answer whenever the browser's Origin is on the operator's allow-list.
	// See mediaPreflight.
	e.Use(s.mediaPreflight())
	corsAllowCredentials := true
	for _, o := range cfg.CORSAllowedOrigins {
		if o == "*" {
			corsAllowCredentials = false
		}
	}
	e.Use(middleware.CORSWithConfig(middleware.CORSConfig{
		// An EDGE ORIGIN FETCH is skipped entirely, so it can never be answered
		// with an allow-listed origin, Access-Control-Allow-Credentials or the
		// Vary: Origin this middleware stamps on everything it sees. Its answer
		// is the constant wildcard setMediaCORS writes, because that response
		// becomes ONE shared cache entry served to every viewer behind the edge
		// — see edgeMediaRequest in media_cors.go. Every other request,
		// including a viewer's own cross-origin media read, is unchanged.
		Skipper:          s.edgeMediaRequest,
		AllowOrigins:     cfg.CORSAllowedOrigins,
		AllowMethods:     []string{http.MethodGet, http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete, http.MethodOptions},
		AllowCredentials: corsAllowCredentials,
	}))
	e.Use(requestDeadline(cfg.HTTPRequestTimeout, cfg.HTTPStreamRequestTimeout))
	// The default body limit keeps the JSON API small. The original-file upload
	// route is exempted here and gets its own (larger) UploadMaxSize limit at
	// registration, so media uploads have headroom without widening the rest.
	e.Use(middleware.BodyLimitWithConfig(middleware.BodyLimitConfig{
		Skipper: func(c *echo.Context) bool {
			r := c.Request()
			if r.Method == http.MethodPost && (c.Path() == uploadRoutePath || c.Path() == replaceRoutePath) {
				return true
			}
			// DM attachment uploads carry a bounded (100 MiB) media body.
			if r.Method == http.MethodPost && c.Path() == attachmentUploadRoutePath {
				return true
			}
			if r.Method == http.MethodPost && c.Path() == peertubeImportRoutePath {
				return true
			}
			// Resumable chunk PUTs carry raw media bytes (up to the chunk size);
			// the upload service bounds each chunk itself.
			return r.Method == http.MethodPut && c.Path() == uploadChunkRoutePath
		},
		LimitBytes: httpBodyLimitBytes(cfg.HTTPBodyLimit),
	}))

	// Delivery-source resolver (interfaces.md §4). Built AFTER the options so it
	// closes over the final wiring, and BEFORE routes() so every media handler
	// can rely on it being present.
	s.deliverysvc = s.newDeliveryResolver()

	// While federation is off, an ActivityPub fetch of an actor or object is 503,
	// not the unmounted route's 404 — a peer deletes its copy on 404. See
	// federation_off.go.
	e.Use(s.federationOff())

	s.routes()
	return s
}

// requestLogger emits one structured slog line per request via Echo's
// RequestLogger middleware. Level escalates with status class so 5xx responses
// surface as errors. Request bodies and headers are never logged.
func (s *Server) requestLogger() echo.MiddlewareFunc {
	return middleware.RequestLoggerWithConfig(middleware.RequestLoggerConfig{
		LogStatus:    true,
		LogMethod:    true,
		LogLatency:   true,
		LogRequestID: true,
		HandleError:  true,
		LogValuesFunc: func(c *echo.Context, v middleware.RequestLoggerValues) error {
			level := slog.LevelInfo
			switch {
			case v.Status >= 500 && c.Get(federationOffKey) == nil && c.Get(imageBusyKey) == nil:
				level = slog.LevelError
			case v.Status == statusClientClosedRequest:
				// A viewer aborting a request is routine, not a warning.
			case v.Status >= 400:
				level = slog.LevelWarn
			}
			attrs := []any{
				"method", v.Method,
				// Log the bounded route template, never the raw URI/query. Query values
				// can carry OAuth codes/state, playback tokens, searches, signed URLs,
				// email addresses, or future secrets whose names we do not yet know.
				"path", requestLogPath(c),
				"status", v.Status,
				"latency_ms", v.Latency.Milliseconds(),
				"request_id", v.RequestID,
			}
			if cid := correlationIDFromContext(c.Request().Context()); cid != "" {
				attrs = append(attrs, "correlation_id", cid)
			}
			// When a trace is active (OTel enabled), correlate the log to it.
			if sc := trace.SpanContextFromContext(c.Request().Context()); sc.HasTraceID() {
				attrs = append(attrs, "trace_id", sc.TraceID().String(), "span_id", sc.SpanID().String())
			}
			if v.Error != nil {
				if v.Status == statusClientClosedRequest {
					// A wrapped storage error can carry an object key; redact it
					// as the 5xx path in the error handler does.
					attrs = append(attrs, "error", jobstatus.RedactDetail(v.Error.Error()))
				} else {
					attrs = append(attrs, "error", v.Error)
				}
			}
			s.logger.Log(c.Request().Context(), level, "request", attrs...)
			// RED metrics ride this same choke point (gated by METRICS_ENABLED, like
			// echo-otel is gated by OTEL_ENABLED): Echo's RequestLogger runs the error
			// handler first (HandleError:true), so v.Status is the FINAL status here.
			// c.Path() is the bounded route TEMPLATE — never the raw URL — so label
			// cardinality stays small.
			if s.metrics != nil {
				s.metrics.ObserveRequest(v.Method, c.Path(), v.Status, v.Latency)
			}
			return nil
		},
	})
}

func requestLogPath(c *echo.Context) string {
	if path := c.Path(); path != "" {
		return path
	}
	// Unmatched routes have no Echo template. URL.Path excludes RawQuery.
	return c.Request().URL.Path
}

// requestDeadline attaches a timeout to each request's context so handlers and
// the DB/Redis/outbound calls they make observe a deadline and abort cleanly.
// It does not forcibly interrupt a handler that ignores its context — the
// server's WriteTimeout is the hard backstop for that. Handlers that honour the
// context should return ctx.Err() (or a wrapped error), which the central error
// handler renders as a 503 envelope.
//
// Two budgets, because two kinds of request are bounded by different things:
//
//   - d (HTTP_REQUEST_TIMEOUT, 30s) for API work, which is bounded by the
//     SERVER: a request still running after 30s is wedged, not slow.
//   - stream (HTTP_STREAM_REQUEST_TIMEOUT, 1h) for the byte-streaming routes
//     (isStreamingRoute), which are bounded by the CLIENT'S LINK: an 8 MiB
//     resumable chunk needs ~2.2 Mbit/s sustained to land inside 30s, so the
//     API budget made typical residential and mobile uploads retry forever, and
//     truncated long downloads mid-stream (videos.go honours the same context).
//
// The streaming routes keep a deadline rather than being exempted outright: an
// unbounded request lets one stalled peer pin a goroutine and a pooled DB
// connection indefinitely, and that is the failure mode of a slow-loris. Only
// the admin job-events SSE stream is truly exempt — it owns a bounded,
// token-expiry-capped lifetime inside its own handler.
func requestDeadline(d, stream time.Duration) echo.MiddlewareFunc {
	// Config.validate() guarantees a positive stream budget for anything built by
	// Load(), but a hand-built Config (tests, embedders) can leave it zero — and
	// context.WithTimeout(ctx, 0) yields an ALREADY-EXPIRED context, which would
	// break exactly the routes this exists to protect. Degrade to the general
	// budget instead: no worse than the old behaviour.
	if stream <= 0 {
		stream = d
	}
	return func(next echo.HandlerFunc) echo.HandlerFunc {
		return func(c *echo.Context) error {
			// SSE owns a bounded (and token-expiry-capped) lifetime in its handler.
			// Exempt only this exact path; every REST request keeps a deadline and
			// the stream still reconnects/re-authenticates periodically. The socket
			// deadlines must be cleared as well, or HTTP_WRITE_TIMEOUT would sever
			// the stream 30s in (before this change no socket deadline was set at
			// all, so the stream survived by accident).
			if c.Request().URL.Path == adminJobEventsPath {
				setSocketDeadlines(c, time.Time{})
				return next(c)
			}
			timeout := d
			if isStreamingRoute(c) {
				timeout = stream
				// Push the socket deadlines out to match. Without this the context
				// deadline would be generous while the connection was still cut at
				// HTTP_READ_TIMEOUT / HTTP_WRITE_TIMEOUT — the very truncation this
				// exemption exists to prevent.
				setSocketDeadlines(c, time.Now().Add(stream))
			}
			// Remember the CLIENT's context: this middleware's own cancel() fires
			// on return, i.e. BEFORE the central error handler (which runs in the
			// request logger, further out), so the derived context always reads
			// as cancelled by then. See clientCancelled.
			c.Set(clientContextKey, c.Request().Context())
			ctx, cancel := context.WithTimeout(c.Request().Context(), timeout)
			defer cancel()
			c.SetRequest(c.Request().WithContext(ctx))
			return next(c)
		}
	}
}

// setSocketDeadlines overrides this connection's read and write deadlines for
// the current request (the zero time means "no deadline"). It is how a single
// route escapes the server-wide HTTP_READ_TIMEOUT / HTTP_WRITE_TIMEOUT without
// weakening them for everything else.
//
// Errors are deliberately ignored: http.ResponseController reports
// ErrNotSupported for any writer that cannot carry a deadline — notably
// httptest.ResponseRecorder, which every handler test uses — and a missing
// deadline extension must never fail a request. On a real connection the
// underlying *http.response implements both setters.
func setSocketDeadlines(c *echo.Context, t time.Time) {
	rc := http.NewResponseController(c.Response())
	_ = rc.SetReadDeadline(t)
	_ = rc.SetWriteDeadline(t)
}

// requireMessaging and requireE2EE are the instance-owner feature gates on the
// direct-messaging surface: 403 feature_disabled while the operator has the
// matching instance setting off. Both are registered AFTER requireAuth on each
// route so an anonymous caller still gets 401 — a disabled feature must not
// become an authentication oracle — and both re-read the setting per request,
// so flipping the toggle takes effect without a restart.
func (s *Server) requireMessaging(next echo.HandlerFunc) echo.HandlerFunc {
	return func(c *echo.Context) error {
		if !s.messagingEnabled() {
			return &FeatureDisabledError{Feature: "messaging"}
		}
		return next(c)
	}
}

func (s *Server) requireE2EE(next echo.HandlerFunc) echo.HandlerFunc {
	return func(c *echo.Context) error {
		if !s.messagingE2EEEnabled() {
			return &FeatureDisabledError{Feature: "messaging_e2ee"}
		}
		return next(c)
	}
}

func (s *Server) routes() {
	s.echo.GET("/healthz", s.handleLive)
	s.echo.GET("/readyz", s.handleReady)
	s.echo.GET("/version", s.handleVersion)
	s.echo.GET("/schemaz", s.handleSchema)

	// Prometheus RED-metrics scrape (request rate/errors/duration + queue-depth
	// gauge), gated behind METRICS_ENABLED (s.metrics is nil otherwise). This is
	// an OPERATIONS surface intentionally EXCLUDED from the OpenAPI REST contract —
	// same treatment as the federation/AP root routes and the dev-only routes.
	// It lives at the root (not under /api/v1), so it is unthrottled like the
	// health probes; operators should network-scope it, not expose it publicly.
	// Documented in README.md and .ralph/specs/observability.md.
	if s.metrics != nil {
		s.echo.GET("/metrics", echo.WrapHandler(s.metrics.Handler()))
	}

	// Generic anti-adblock ad-tag proxy (AD_ANTIADBLOCK_PROVIDERS). Root-mounted,
	// outside the /api/v1 OpenAPI contract like /metrics; mounts nothing when unset.
	s.registerAdProxy()

	// Not federation features: both only need the public base URL.
	if s.cfg.PublicBaseURL != "" {
		s.echo.GET("/.well-known/security.txt", s.handleSecurityTxt)
		s.echo.GET("/.well-known/change-password", s.handleWellKnownChangePassword)
	}

	// Fediverse discovery (NodeInfo) lives at the root, outside /api/v1, and is a
	// federation contract — not part of the REST OpenAPI. Mounted only when
	// federation is enabled and wired, so the REST drift guard never sees it and
	// it 404s by default. See .ralph/specs/federation.md §4-5.
	if s.cfg.FederationEnabled && s.fedsvc != nil {
		s.echo.GET("/.well-known/nodeinfo", s.handleNodeInfoDiscovery)
		s.echo.GET("/nodeinfo/2.1", s.handleNodeInfo21)
		s.echo.GET("/.well-known/webfinger", s.handleWebFinger)
		s.echo.GET("/.well-known/host-meta", s.handleHostMeta)
		s.echo.GET("/.well-known/host-meta.json", s.handleHostMetaJSON)
		s.echo.GET("/accounts/:handle", s.handleAccountActor)
		s.echo.GET("/video-channels/:handle", s.handleChannelActor)
		// Inbound activities. The shared inbox plus per-actor inboxes advertised in
		// the actor documents; all share one signature-verifying handler.
		s.echo.POST("/inbox", s.handleInbox)
		s.echo.POST("/accounts/:handle/inbox", s.handleInbox)
		s.echo.POST("/video-channels/:handle/inbox", s.handleInbox)
		// Actor collections advertised in the actor documents (read-only). Followers
		// and following are summaries; the channel outbox is paged (?page=N).
		for _, kind := range []string{"followers", "following"} {
			s.echo.GET("/video-channels/:handle/"+kind, s.channelCollection(kind))
			s.echo.GET("/accounts/:handle/"+kind, s.accountCollection(kind))
		}
		s.echo.GET("/video-channels/:handle/outbox", s.channelOutbox)
		s.echo.GET("/accounts/:handle/outbox", s.accountOutbox)
		// The OBJECT ids vidra mints (A29-F2). They live on frontend paths, so
		// they are reachable here only when the operator's proxy
		// content-negotiates an ActivityPub Accept to the api — which the
		// shipped Caddy config now does. A non-AP Accept is 406, like every
		// other document in this block.
		s.echo.GET("/videos/:id", s.handleVideoObject)
		// The icon a video object names when the video has no poster this
		// instance can size. Under /api so the proxy sends it here.
		s.echo.GET(federation.FallbackPosterPath, s.handleFallbackPoster)
		// The id a video carried before /videos/{uuid}: this instance's own older
		// form, or a PeerTube-imported video's id at the source. Redirects.
		s.echo.GET("/videos/watch/:id", s.handleLegacyVideoObject)
		s.echo.GET("/comments/:id", s.handleNoteObject)
		// The object id for a locally-authored comment ON A REMOTE video
		// (migration 0147). Distinct path from /comments/ so the two id spaces
		// never collide; same AP-only negotiation as the other object ids.
		if s.authoredrcsvc != nil {
			s.echo.GET("/remote-comments/:id", s.handleRemoteCommentObject)
		}
	} else if s.cfg.PublicBaseURL != "" {
		// PeerTube also used actor URLs as browser links during a migration.
		if s.authsvc != nil {
			s.echo.GET("/accounts/:handle", s.legacyBrowserProfile("/users/"))
		}
		if s.channelsvc != nil {
			s.echo.GET("/video-channels/:handle", s.legacyBrowserProfile("/channels/"))
		}
	}

	// Distribution surfaces (audit Wave E): RSS 2.0 feed, oEmbed provider, and an
	// XML sitemap. Root-mounted PUBLIC endpoints (like /healthz and the fediverse
	// discovery routes above), deliberately OUTSIDE the REST OpenAPI contract and
	// the frontend generated client — see internal/httpapi/distribution.go. They
	// build absolute watch/channel URLs from the public origin, so they mount only
	// when PUBLIC_BASE_URL is configured; that same condition keeps them out of the
	// OpenAPI drift guard (its testConfig leaves the origin empty), exactly like the
	// federation/metrics root routes. They sit at the root (no rate limiting), like
	// the health probes and nodeinfo discovery.
	if s.cfg.PublicBaseURL != "" && s.videosvc != nil && s.channelsvc != nil {
		s.echo.GET("/feeds/videos.xml", s.handleVideosFeed)
		s.echo.GET("/feeds/podcast/videos.xml", s.handlePodcastFeed, s.feedRateLimit())
		s.echo.GET("/services/oembed", s.handleOEmbed)
		s.echo.GET("/sitemap.xml", s.handleSitemap)
		if s.feedtokensvc != nil {
			s.echo.GET("/feeds/subscriptions.xml", s.handleSubscriptionsFeed, s.feedRateLimit())
		}
	}

	api := s.echo.Group(apiBasePath)
	// Rate limiting guards the API surface only; liveness/readiness/version/schema
	// are root-mounted above and so exempt, which is what keeps an orchestrator
	// probe — or `vidra update` asking the same question twice — from being
	// throttled. One mount, two budgets:
	// media GETs are routed to the much larger media budget (see rateLimit).
	if s.limiter != nil {
		api.Use(s.rateLimit(s.limiter))
	}
	api.GET("/nodeinfo", s.handleNodeInfo)
	api.GET("/instance", s.handleInstance)
	// Public platform information (spec instance-platform-info): the about-page
	// markdown document and the operator contact form. The contact form gets its
	// own hard per-IP budget when wired (1/hour in production).
	api.GET("/instance/about", s.handleInstanceAbout)
	var contactMW []echo.MiddlewareFunc
	if s.contactLimit != nil {
		contactMW = append(contactMW, s.contactRateLimit(s.contactLimit))
	}
	api.POST("/instance/contact", s.handleInstanceContact, contactMW...)

	// Instance documents (config-parity W1): public delivery of the
	// admin-authored homepage (markdown JSON) and the custom CSS/JS as
	// same-origin external files (hash-busted via GET /instance's
	// customization block), plus the admin editor surface.
	s.registerSitePages(api)
	if s.instancedocssvc != nil {
		api.GET("/instance/homepage", s.handleGetInstanceHomepage)
		api.GET("/instance/custom.css", s.handleGetInstanceCustomCSS)
		api.GET("/instance/custom.js", s.handleGetInstanceCustomJS)
		api.GET("/admin/instance-documents/:name", s.handleGetInstanceDocumentAdmin, s.requireAuth, s.requireRole(admin.RoleAdmin))
		api.PUT("/admin/instance-documents/:name", s.handlePutInstanceDocument, s.requireAuth, s.requireRole(admin.RoleAdmin))
	}

	if s.authsvc != nil {
		authGroup := api.Group("/auth", withClient)
		// A stricter limiter throttles credential stuffing / token guessing on the
		// sensitive endpoints, layered over the general per-IP limiter. Optional:
		// when unset (e.g. unit tests), these behave like any other route.
		var authMW []echo.MiddlewareFunc
		if s.authLimit != nil {
			authMW = append(authMW, s.authRateLimit(s.authLimit))
		}
		authGroup.POST("/register", s.handleRegister, authMW...)
		authGroup.POST("/login", s.handleLogin, authMW...)
		// Self-service reactivation of an account its owner deactivated. A
		// password-guessing surface exactly like login, so behind the same
		// strict limiter; it issues no session (the owner signs in afterwards).
		authGroup.POST("/reactivate", s.handleReactivateAccount, authMW...)
		// Appeals by people who cannot sign in. The signed token from their mail or
		// refused login is the credential, sent in the body so no API log keeps it.
		if s.adminsvc != nil {
			authGroup.POST("/appeals/lookup", s.handleLookupAppealToken, authMW...)
			authGroup.POST("/appeals", s.handleAppealWithToken, authMW...)
		}
		// First-run owner claim (0104): redeems the boot-logged setup token for
		// THE admin account. Unauthenticated by design (the token is the
		// credential) and behind the strict auth limiter — it is a
		// token-guessing surface exactly like login.
		api.POST("/setup/claim-owner", s.handleClaimOwner, authMW...)
		authGroup.POST("/refresh", s.handleRefresh)
		authGroup.POST("/logout", s.handleLogout)
		authGroup.POST("/password-reset", s.handleRequestPasswordReset, authMW...)
		authGroup.POST("/password-reset/confirm", s.handleConfirmPasswordReset, authMW...)
		authGroup.POST("/verify-email", s.handleRequestEmailVerification, s.requireAuth)
		// The ANONYMOUS resend (A05 defect 2). It cannot sit behind requireAuth
		// like its neighbour above: with the verification gate on, the account
		// that needs the message is the one whose login answers 403
		// email_verification_required. Enumeration-safe 202 for every input,
		// and behind the strict auth limiter like every other unauthenticated
		// credential endpoint.
		authGroup.POST("/verify-email/resend", s.handleResendEmailVerification, authMW...)
		authGroup.POST("/verify-email/confirm", s.handleConfirmEmailVerification, authMW...)
		authGroup.GET("/me", s.handleMe, s.requireAuth)
		authGroup.PATCH("/me", s.handleUpdateMe, s.requireAuth)

		// Search history (search-service W4): the caller reads/clears their
		// stored vidra-search history. Proxied to the search service; 503
		// search_unavailable when it is disabled/unreachable (never a fake empty
		// history or a silent no-op delete).
		api.GET("/me/search-history", s.handleGetSearchHistory, s.requireAuth)
		api.DELETE("/me/search-history", s.handleClearSearchHistory, s.requireAuth)
		api.DELETE("/me/search-history/:query", s.handleDeleteSearchHistoryQuery, s.requireAuth)
		// Self-service password change (AUTH-05). Authenticated AND behind the
		// strict auth limiter: supplying the current password makes it a
		// password-guessing surface exactly like login, and the limiter is keyed
		// per IP so an attacker holding one stolen access token cannot brute
		// force the current password from it.
		authGroup.POST("/me/password", s.handleChangePassword, append(append([]echo.MiddlewareFunc{}, authMW...), s.requireAuth)...)
		// Set a FIRST password on a password-less (provider-created) account,
		// authorised by a step-up assertion instead of a current password
		// (auth_step_up.go). Same middleware as the change above: authenticated
		// and behind the strict auth limiter, because the assertion is a
		// guessing surface even though a thin one.
		authGroup.POST("/me/password/set", s.handleSetPassword, append(append([]echo.MiddlewareFunc{}, authMW...), s.requireAuth)...)
		// Start a step-up challenge. Authenticated (the assertion binds to the
		// caller's session) AND behind the strict auth limiter, like every other
		// route in the credential family.
		authGroup.POST("/step-up/start", s.handleStepUpStart, append(append([]echo.MiddlewareFunc{}, authMW...), s.requireAuth)...)
		// Two-step email change (AUTH-05). The three write steps that either
		// take a password or spend a token sit behind the SAME strict auth
		// limiter as login and the password change — the request re-verifies the
		// current password, and the confirmation consumes a single-use token, so
		// both are guessing surfaces. The pending-state READ and the cancel are
		// deliberately not in that 10/min bucket: a settings page load must not
		// be able to exhaust a budget shared with sign-in.
		emailChangeMW := append(append([]echo.MiddlewareFunc{}, authMW...), s.requireAuth)
		authGroup.POST("/me/email-change", s.handleRequestEmailChange, emailChangeMW...)
		authGroup.POST("/me/email-change/resend", s.handleResendEmailChange, emailChangeMW...)
		authGroup.POST("/me/email-change/confirm", s.handleConfirmEmailChange, emailChangeMW...)
		authGroup.GET("/me/email-change", s.handleGetEmailChange, s.requireAuth)
		authGroup.DELETE("/me/email-change", s.handleCancelEmailChange, s.requireAuth)
		authGroup.POST("/me/deactivate", s.handleDeactivateAccount, s.requireAuth)
		authGroup.POST("/logout-all", s.handleLogoutAll, s.requireAuth)

		// TOTP two-factor authentication (P4). Enrollment/status/disable act on
		// the authenticated account; the challenge is the second half of an MFA
		// login — public, and behind the strict auth limiter like login itself
		// (it is a code-guessing surface).
		authGroup.GET("/devices", s.handleListDevices, s.requireAuth)
		authGroup.DELETE("/devices/:id", s.handleForgetDevice, s.requireAuth)
		authGroup.PATCH("/security-prefs", s.handleUpdateSecurityPrefs, s.requireAuth)
		authGroup.GET("/mfa", s.handleGetMFAStatus, s.requireAuth)
		authGroup.POST("/mfa/totp", s.handleBeginTOTPEnrollment, s.requireAuth)
		authGroup.POST("/mfa/totp/verify", s.handleVerifyTOTPEnrollment, s.requireAuth)
		authGroup.DELETE("/mfa/totp", s.handleDisableTOTP, s.requireAuth)
		authGroup.POST("/mfa/challenge", s.handleMFAChallenge, authMW...)

		// OIDC login/link (P4/P15). Browser-navigation flow: begin 302s to the
		// provider, the callback issues a cookie-mode session. The auth limiter
		// throttles both (they are unauthenticated credential endpoints).
		if s.oauthsvc != nil {
			authGroup.GET("/oauth/:provider", s.handleOAuthBegin, authMW...)
			authGroup.GET("/oauth/:provider/callback", s.handleOAuthCallback, authMW...)
			// Connect a provider to the account you are already signed in to
			// (A05 ruling 3). Authenticated — the attempt binds to the caller's
			// session — and behind the strict auth limiter like every other
			// route in the credential family, because it starts a flow whose
			// callback writes a sign-in method.
			authGroup.POST("/oauth/:provider/link/start", s.handleOAuthLinkStart,
				append(append([]echo.MiddlewareFunc{}, authMW...), s.requireAuth)...)
			api.GET("/me/oauth-identities", s.handleListOAuthIdentities, s.requireAuth)
			api.DELETE("/me/oauth-identities/:provider", s.handleUnlinkOAuthIdentity, s.requireAuth)
		}

		// ATProto identity login (Bluesky / any PDS). The start + callback are
		// unauthenticated credential endpoints (behind the strict auth limiter);
		// the client-metadata document is public. Always mounted when the service
		// is wired (stable contract); ATPROTO_LOGIN_ENABLED gates start/callback at
		// request time (503 when off).
		if s.atprotologinsvc != nil {
			authGroup.POST("/atproto/start", s.handleATProtoLoginStart, authMW...)
			authGroup.GET("/atproto/callback", s.handleATProtoLoginCallback, authMW...)
			// The link twin of /oauth/:provider/link/start, same middleware and
			// same reasons.
			authGroup.POST("/atproto/link/start", s.handleATProtoLinkStart,
				append(append([]echo.MiddlewareFunc{}, authMW...), s.requireAuth)...)
			authGroup.GET("/atproto/client-metadata.json", s.handleATProtoClientMetadata)
		}

		// Registration approval queue (admin-only). Present whenever auth is wired;
		// only meaningful when REGISTRATION_REQUIRE_APPROVAL is on.
		api.GET("/admin/registration-requests", s.handleListRegistrationRequests, s.requireAuth, s.requireRole(admin.RoleAdmin, admin.RoleModerator))
		api.POST("/admin/registration-requests/:id/approve", s.handleApproveRegistration, s.requireAuth, s.requireRole(admin.RoleAdmin, admin.RoleModerator))
		api.POST("/admin/registration-requests/:id/reject", s.handleRejectRegistration, s.requireAuth, s.requireRole(admin.RoleAdmin, admin.RoleModerator))
	}

	// Account lifecycle (P4 export/import + §1 hard delete). The self-delete
	// re-confirms the password via the auth service; the admin variant is
	// admin-only and self-guarded. Export is a durable job: request → status →
	// download (archives expire after 7 days).
	if s.accountsvc != nil && s.authsvc != nil {
		api.DELETE("/auth/me", s.handleDeleteAccount, s.requireAuth)
		api.DELETE("/admin/users/:id", s.handleAdminDeleteUser, s.requireAuth, s.requireRole(admin.RoleAdmin))
		api.POST("/me/export", s.handleRequestAccountExport, s.requireAuth)
		api.GET("/me/export", s.handleGetAccountExport, s.requireAuth)
		mediaGET(api, "/me/export/download", s.handleDownloadAccountExport, s.requireAuth)
		api.POST("/me/import", s.handleImportAccount, s.requireAuth, s.requireScannerGate)
		if s.peertubeArchive != nil {
			api.POST("/me/import/peertube", s.handlePeerTubeArchiveImport, s.requireAuth, s.peertubeImportRateLimit(), s.peertubeImportBodyLimit())
		}
		if s.peertubeFollows != nil {
			api.GET("/me/import/peertube/follows/:id", s.handlePeerTubeFollowStatus, s.requireAuth)
		}
	}

	// DEV-ONLY: expose captured account-security tokens so e2e tests can complete
	// the reset/verify flows. Intentionally not in openapi.yaml.
	//
	// This route has NO auth middleware and returns a live password-reset token
	// for ANY address — it is a complete account-takeover primitive, so it is
	// gated twice: config.validate() refuses DEV_MAIL_CAPTURE_ENABLED in
	// production (a boot failure), and the registration itself is refused here.
	// The double gate matters because the two can be reached independently: a
	// future caller could construct a Server with WithDevMailCapture without
	// going through Load(), and validate() can be bypassed by anything that
	// builds a Config literal.
	if s.devMailCapture != nil && s.cfg.Environment != "production" {
		api.GET("/dev/email-token", s.handleDevEmailToken)
	}

	if s.channelsvc != nil {
		api.POST("/channels", s.handleCreateChannel, s.requireAuth)
		// optionalAuth: anonymous callers get the public projection; a signed-in
		// caller additionally gets their own follow state + notification bell.
		api.GET("/channels/:handle", s.handleGetChannel, s.optionalAuth)
		api.PATCH("/channels/:handle", s.handleUpdateChannel, s.requireAuth)
		api.DELETE("/channels/:handle", s.handleDeleteChannel, s.requireAuth)
		api.POST("/channels/:handle/follow", s.handleFollowChannel, s.requireAuth)
		api.DELETE("/channels/:handle/follow", s.handleUnfollowChannel, s.requireAuth)
		api.PUT("/channels/:handle/follow/notifications", s.handleSetFollowNotifications, s.requireAuth)
		api.GET("/me/channels", s.handleListMyChannels, s.requireAuth)
		api.GET("/me/subscriptions", s.handleListFollowedChannels, s.requireAuth)
		// Channel collaborators (migration 0097): owner manages members; owner +
		// members may view the roster.
		api.GET("/channels/:handle/members", s.handleListChannelMembers, s.requireAuth)
		api.POST("/channels/:handle/members", s.handleAddChannelMember, s.requireAuth)
		api.DELETE("/channels/:handle/members/:userId", s.handleRemoveChannelMember, s.requireAuth)
		// Channel search: a LOCAL trigram search, not a vidra-search surface —
		// the index knows a channel only through the videos it published, so a
		// channel with none is invisible there. Rides the channel block because
		// that is the service it needs.
		api.GET("/search/channels", s.handleSearchChannels, s.optionalAuth)
		if s.authsvc != nil {
			api.GET("/users/:username/profile", s.handleGetUserProfile, s.optionalAuth)
			if s.videosvc != nil {
				api.GET("/users/:username/videos", s.handleListUserVideos, s.optionalAuth)
			}
			// Account search. Mounted with the profile endpoint on purpose: they
			// share one visibility rule, and the list must never outlive the
			// single lookup's gate.
			api.GET("/search/accounts", s.handleSearchAccounts, s.optionalAuth)
		}
	}

	// Simple crypto donation addresses (P14): the owner manages their own
	// (account-level or channel-scoped) addresses and optionally proves control
	// via a signed challenge; anyone may read a user's or channel's addresses.
	// NON-CUSTODIAL and display-only — Vidra never holds funds or processes
	// payments. The public channel read needs the channel service (handle → id).
	if s.donationsvc != nil {
		api.POST("/me/donation-addresses", s.handleAddDonationAddress, s.requireAuth)
		api.GET("/me/donation-addresses", s.handleListMyDonationAddresses, s.requireAuth)
		api.DELETE("/me/donation-addresses/:id", s.handleDeleteDonationAddress, s.requireAuth)
		api.POST("/me/donation-addresses/:id/challenge", s.handleChallengeDonationAddress, s.requireAuth)
		api.POST("/me/donation-addresses/:id/verify", s.handleVerifyDonationAddress, s.requireAuth)
		api.GET("/users/:id/donation-addresses", s.handleListUserDonationAddresses)
		if s.channelsvc != nil {
			api.GET("/channels/:handle/donation-addresses", s.handleListChannelDonationAddresses, s.optionalAuth)
		}
	}

	// Avatars/banners: the caller manages their own account images; a channel
	// owner manages the channel's (non-owner → 404); serving is public with the
	// content type recorded at upload time. Uploads are re-encoded before
	// storage and capped by identityImageBodyLimit, whatever the general body
	// limit is set to; identityImageRateLimit puts them on one per-user budget.
	if s.imagesvc != nil {
		for _, kind := range []string{profileimage.KindAvatar, profileimage.KindBanner} {
			api.POST("/me/"+kind, s.handleSetMyImage(kind), s.requireAuth, s.requireScannerGate, s.identityImageRateLimit(), identityImageBodyLimit())
			api.DELETE("/me/"+kind, s.handleDeleteMyImage(kind), s.requireAuth)
			mediaGET(api, "/users/:id/"+kind, s.handleGetUserImage(kind))
			if s.channelsvc != nil {
				api.POST("/channels/:handle/"+kind, s.handleSetChannelImage(kind), s.requireAuth, s.requireScannerGate, s.identityImageRateLimit(), identityImageBodyLimit())
				api.DELETE("/channels/:handle/"+kind, s.handleDeleteChannelImage(kind), s.requireAuth)
				mediaGET(api, "/channels/:handle/"+kind, s.handleGetChannelImage(kind))
			}
		}

		// Instance branding assets (config-parity W1): admin pick/delete for the
		// instance avatar/banner + the four typed logo slots (mirroring PeerTube's
		// dedicated asset API — these are not registry keys), plus public serving.
		// URLs are referenced from the GET /instance branding block.
		api.POST("/admin/instance-avatar", s.handleSetInstanceImage(profileimage.KindAvatar), s.requireAuth, s.requireRole(admin.RoleAdmin), s.requireScannerGate, s.identityImageRateLimit(), identityImageBodyLimit())
		api.DELETE("/admin/instance-avatar", s.handleDeleteInstanceImage(profileimage.KindAvatar), s.requireAuth, s.requireRole(admin.RoleAdmin))
		api.POST("/admin/instance-banner", s.handleSetInstanceImage(profileimage.KindBanner), s.requireAuth, s.requireRole(admin.RoleAdmin), s.requireScannerGate, s.identityImageRateLimit(), identityImageBodyLimit())
		api.DELETE("/admin/instance-banner", s.handleDeleteInstanceImage(profileimage.KindBanner), s.requireAuth, s.requireRole(admin.RoleAdmin))
		api.POST("/admin/instance-logo/:type", s.handleSetInstanceLogo, s.requireAuth, s.requireRole(admin.RoleAdmin), s.requireScannerGate, s.identityImageRateLimit(), identityImageBodyLimit())
		api.DELETE("/admin/instance-logo/:type", s.handleDeleteInstanceLogo, s.requireAuth, s.requireRole(admin.RoleAdmin))
		mediaGET(api, "/instance/avatar", s.handleGetInstanceImage(profileimage.KindAvatar))
		mediaGET(api, "/instance/banner", s.handleGetInstanceImage(profileimage.KindBanner))
		mediaGET(api, "/instance/logo/:type", s.handleGetInstanceLogo)
	}

	// Video creation needs both the video and channel services (channel for
	// ownership); the public get applies optional auth so owners can see their
	// own private drafts.
	if s.videosvc != nil && s.channelsvc != nil {
		api.POST("/channels/:handle/videos", s.handleCreateVideo, s.requireAuth)
		api.GET("/channels/:handle/videos", s.handleListChannelVideos, s.optionalAuth)
		api.GET("/videos", s.handleListPublicVideos, s.optionalAuth)
		api.GET("/me/subscriptions/videos", s.handleListSubscriptionVideos, s.requireAuth)
		if s.feedtokensvc != nil {
			api.GET("/me/feed-token", s.handleGetFeedToken, s.requireAuth)
			api.POST("/me/feed-token", s.handleRotateFeedToken, s.requireAuth)
			api.DELETE("/me/feed-token", s.handleRevokeFeedToken, s.requireAuth)
		}
		api.GET("/me/videos", s.handleListMyVideos, s.requireAuth)
		api.POST("/me/videos/bulk", s.handleBulkMyVideos, s.requireAuth, s.bulkVideosRateLimit())
		api.GET("/me/saved", s.handleListSavedVideos, s.requireAuth)
		api.POST("/videos/:id/save", s.handleSaveVideo, s.requireAuth)
		api.DELETE("/videos/:id/save", s.handleUnsaveVideo, s.requireAuth)
		api.GET("/me/history", s.handleListHistory, s.requireAuth)
		api.DELETE("/me/history", s.handleClearHistory, s.requireAuth)
		api.DELETE("/me/history/:id", s.handleDeleteHistoryEntry, s.requireAuth)
		api.GET("/videos/:id/watch-progress", s.handleGetWatchProgress, s.requireAuth)
		// Ownership changes (T21): give a video to another local user.
		api.GET("/admin/videos/:id/move-targets", s.handleVideoMoveTargets, s.requireAuth, s.requireRole(admin.RoleAdmin, admin.RoleModerator))
		api.POST("/admin/videos/:id/move", s.handleDirectVideoMove, s.requireAuth, s.requireRole(admin.RoleAdmin, admin.RoleModerator))
		api.POST("/videos/:id/give-ownership", s.handleGiveVideoOwnership, s.requireAuth)
		api.DELETE("/videos/:id/give-ownership", s.handleCancelVideoOwnership, s.requireAuth)
		api.GET("/me/video-ownership-changes", s.handleListVideoOwnershipChanges, s.requireAuth)
		api.POST("/me/video-ownership-changes/:id/accept", s.handleAcceptVideoOwnership, s.requireAuth)
		api.POST("/me/video-ownership-changes/:id/refuse", s.handleRefuseVideoOwnership, s.requireAuth)
		api.PUT("/videos/:id/watch-progress", s.handleRecordWatchProgress, s.requireAuth)
		api.GET("/videos/config", s.handleVideoConfig)
		api.GET("/videos/search", s.handleSearchVideos, s.optionalAuth)
		// Resolves the two PUBLIC identifiers that are not a video's uuid (short
		// code, legacy uuid). A static sibling of config/search, deliberately not
		// /videos/by-code/{code} — that shape is ambiguous with
		// /videos/{id}/{subresource} in the OpenAPI contract.
		api.GET("/videos/resolve", s.handleResolveVideo, s.optionalAuth)
		// Discovery (search-service W4): autocomplete + recommendation rails +
		// behavioural events. Always mounted (they degrade to empty/fallback when
		// vidra-search is disabled, so the contract surface is stable); each
		// hydrates/relates through the video service, so they ride this block.
		api.GET("/search/suggestions", s.handleSearchSuggestions, s.optionalAuth)
		api.GET("/recommendations/home", s.handleHomeRecommendations, s.optionalAuth)
		api.GET("/videos/:id/recommendations", s.handleVideoRecommendations, s.optionalAuth)
		api.POST("/search/events", s.handleSearchEvents, s.optionalAuth)
		api.GET("/videos/:id", s.handleGetVideo, s.optionalAuth)
		mediaGET(api, "/videos/:id/original", s.handleStreamVideoOriginal, s.optionalAuth)
		api.GET("/videos/:id/download", s.handleGetVideoDownloads, s.optionalAuth)
		mediaGET(api, "/videos/:id/download/original", s.handleDownloadVideoOriginal, s.optionalAuth)
		mediaGET(api, "/videos/:id/download/webm", s.handleDownloadVideoWebM, s.optionalAuth)
		mediaGET(api, "/videos/:id/download/audio", s.handleDownloadHLSAudio, s.optionalAuth)
		mediaGET(api, "/videos/:id/download/hls/:height", s.handleDownloadHLSRendition, s.optionalAuth)
		mediaGET(api, "/videos/:id/download/subtitles/:lang", s.handleDownloadVideoSubtitle, s.optionalAuth)

		// HLS playback (transcoded ladder): the master playlist plus per-rendition
		// variant playlists/segments, same visibility as /original. Registered only
		// when the transcode read side is wired.
		if s.transcodesvc != nil {
			mediaGET(api, referencePlaybackRoute, s.handleReferenceFile)
			mediaGET(api, "/videos/:id/hls/master.m3u8", s.handleGetHLSMaster, s.optionalAuth)
			mediaGET(api, "/videos/:id/hls/:rendition/:file", s.handleGetHLSFile, s.optionalAuth)
		}
		mediaGET(api, "/videos/:id/thumbnail", s.handleGetVideoThumbnail, s.optionalAuth)
		api.POST("/videos/:id/thumbnail", s.handleSetVideoThumbnail, s.requireAuth, s.requireScannerGate, identityImageBodyLimit())
		// Seek-preview storyboard (sprite sheet + WebVTT map), same visibility as
		// the detail endpoint. detail exposes has_storyboard.
		mediaGET(api, "/videos/:id/storyboard.jpg", s.handleGetVideoStoryboardImage, s.optionalAuth)
		mediaGET(api, "/videos/:id/storyboard.vtt", s.handleGetVideoStoryboardVTT, s.optionalAuth)
		// Seek-bar chapters (CORE-15): public read with the detail's visibility;
		// owner-only whole-set replace. detail exposes has_chapters.
		api.GET("/videos/:id/chapters", s.handleGetVideoChapters, s.optionalAuth)
		api.PUT("/videos/:id/chapters", s.handleSetVideoChapters, s.requireAuth)

		// Video passwords + unlock (CORE-17 / W1.C2). The unlock endpoint is a
		// password-guessing surface, so it is ALWAYS rate-limited (optional auth: an
		// anonymous viewer may unlock): the configured auth limiter when present
		// (shared with login), else the built-in in-memory default derived in New().
		// s.unlockLimit is always non-nil. The owner CRUD endpoints never return a
		// plaintext or hash.
		unlockMW := []echo.MiddlewareFunc{s.optionalAuth, s.authRateLimit(s.unlockLimit)}
		api.POST("/videos/:id/unlock", s.handleUnlockVideo, unlockMW...)

		// Playback session (interfaces.md §5, phase-4 item 1): the one call a
		// player makes before it plays. optionalAuth, and authorized through the
		// same videoVisibleForMedia the media routes use, so it answers 404/401
		// exactly as they do. NOT rate-limited alongside unlock: unlock is a
		// password-GUESSING surface, this endpoint refuses everyone unlock
		// refuses and mints nothing a caller could not already obtain.
		api.POST("/videos/:id/playback-session", s.handleCreatePlaybackSession, s.optionalAuth)
		// ClearKey license (interfaces.md §10, phase-5). Registered
		// UNCONDITIONALLY so the documented route surface does not change with
		// DRM_PROVIDER: with no provider (the default) it answers 404 for every
		// video, which is the same answer a provider that has protected nothing
		// gives, and neither reveals which it was. Authorised through
		// videoVisibleForMedia, so a license request clears exactly the gate the
		// segments do.
		api.POST("/videos/:id/license/clearkey", s.handleClearKeyLicense, s.optionalAuth)
		api.GET("/videos/:id/passwords", s.handleListVideoPasswords, s.requireAuth)
		api.POST("/videos/:id/passwords", s.handleAddVideoPassword, s.requireAuth)
		api.PUT("/videos/:id/passwords", s.handleReplaceVideoPasswords, s.requireAuth)
		api.DELETE("/videos/:id/passwords/:passwordId", s.handleDeleteVideoPassword, s.requireAuth)

		// Embed privacy (CORE-17): read is optional-auth with the detail's BASE
		// visibility (no password gate, so the embed page can read the policy
		// pre-unlock); write is owner-only.
		api.GET("/videos/:id/embed-privacy", s.handleGetVideoEmbedPrivacy, s.optionalAuth)
		api.PUT("/videos/:id/embed-privacy", s.handleSetVideoEmbedPrivacy, s.requireAuth)
		// Progressive VP9/WebM alternate (TRANSCODING_VP9_ENABLED); 404 when absent.
		// Not mediaGET (it is not in the media route class), but its errors
		// are the same hazard at the edge.
		api.GET("/videos/:id/webm", unstorableErrors(s.handleStreamVideoWebM), s.optionalAuth)
		api.POST("/videos/:id/view", s.handleRecordVideoView, s.optionalAuth)
		// Creator statistics (owner-only; non-owners get 404).
		api.GET("/videos/:id/stats", s.handleGetVideoStats, s.requireAuth)
		api.GET("/channels/:handle/stats", s.handleGetChannelStats, s.requireAuth)
		if s.playbackStats != nil {
			api.POST("/videos/:id/playback", s.handlePlaybackBeacon, s.optionalAuth, s.playbackRateLimit())
			api.GET("/videos/:id/playback-stats", s.handleGetPlaybackStats, s.requireAuth)
		}
		// Account-level rollup across all channels the caller owns (studio
		// "All channels" analytics scope). Owner-scoped by construction.
		api.GET("/me/stats", s.handleGetAccountStats, s.requireAuth)
		api.PATCH("/videos/:id", s.handleUpdateVideo, s.requireAuth)
		api.DELETE("/videos/:id", s.handleDeleteVideo, s.requireAuth)
		api.POST("/videos/:id/file", s.handleUploadVideoFile, s.requireAuth, s.requireScannerGate, s.dynamicBodyLimit())
		// Video file replacement (config-parity W14): the direct multipart
		// shape. Gated at runtime by video_replace_enabled (403 while off).
		api.POST("/videos/:id/replace", s.handleReplaceVideoFile, s.requireAuth, s.requireScannerGate, s.dynamicBodyLimit())

		// Resumable/chunked upload (P6.1): open a session, PUT fixed-size chunks
		// (each bounded by the upload service, hence exempt from the JSON body
		// limit), GET progress, complete (→ the same AttachOriginal → Process
		// pipeline as a direct upload), or cancel.
		if s.uploadsvc != nil {
			api.POST("/videos/:id/upload-session", s.handleCreateUploadSession, s.requireAuth, s.requireScannerGate)
			// Replace-purpose session (W14): identical chunk/complete/cancel
			// machinery; completion routes through the replacement flow.
			api.POST("/videos/:id/replace-session", s.handleCreateReplaceSession, s.requireAuth, s.requireScannerGate)
			api.GET("/me/uploads", s.handleListMyUploads, s.requireAuth)
			api.PUT("/uploads/:upload_id/chunks/:n", s.handlePutUploadChunk, s.requireAuth)
			api.POST("/uploads/:upload_id/parts/:n/sign", s.handleSignUploadPart, s.requireAuth, s.requireScannerGate)
			api.GET("/uploads/:upload_id", s.handleGetUploadSession, s.requireAuth)
			api.POST("/uploads/:upload_id/complete", s.handleCompleteUploadSession, s.requireAuth, s.requireScannerGate)
			api.DELETE("/uploads/:upload_id", s.handleCancelUploadSession, s.requireAuth)
		}

		// Asynchronous URL import (P2.2): enqueue → 202, then poll the job status.
		if s.importsvc != nil {
			api.POST("/videos/:id/import", s.handleImportVideoFile, s.requireAuth, s.requireScannerGate)
			api.GET("/videos/:id/import", s.handleGetVideoImport, s.requireAuth)
		}

		// Auto-caption / Whisper (P13): request an auto-generated caption track
		// (202, or 503 when auto-captioning is disabled) and poll its status.
		if s.captionjobsvc != nil {
			api.POST("/videos/:id/captions/auto", s.handleRequestAutoCaption, s.requireAuth)
			api.GET("/videos/:id/captions/auto", s.handleGetAutoCaption, s.requireAuth)
		}

		// Captions: the owner uploads/removes WebVTT tracks (any state); anyone
		// lists/downloads them on a public, published video.
		api.GET("/videos/:id/captions", s.handleListCaptions, s.optionalAuth)
		mediaGET(api, "/videos/:id/captions/:lang", s.handleDownloadCaption, s.optionalAuth)
		api.POST("/videos/:id/captions", s.handleUploadCaption, s.requireAuth, s.requireScannerGate)
		api.DELETE("/videos/:id/captions/:lang", s.handleDeleteCaption, s.requireAuth)

		// Comments are scoped to a (public, published) video.
		if s.commentsvc != nil {
			api.GET("/videos/:id/comments", s.handleListComments, s.optionalAuth)
			api.POST("/videos/:id/comments", s.handleCreateComment, s.requireAuth)
			// Comment approval (0161): a video manager releases a held comment.
			api.POST("/videos/:id/comments/:commentId/approve", s.handleApproveComment, s.requireAuth)
			api.GET("/me/videos/comments", s.handleListManagedComments, s.requireAuth)
			api.PATCH("/comments/:id", s.handleUpdateComment, s.requireAuth)
			api.DELETE("/comments/:id", s.handleDeleteComment, s.requireAuth)
			// Creator pin + heart (0099): the video owner/editor (or staff) pins at
			// most one top-level comment and hearts any number. Local metadata only.
			api.PUT("/comments/:id/pin", s.handlePinComment, s.requireAuth)
			api.DELETE("/comments/:id/pin", s.handleUnpinComment, s.requireAuth)
			api.PUT("/comments/:id/heart", s.handleHeartComment, s.requireAuth)
			api.DELETE("/comments/:id/heart", s.handleUnheartComment, s.requireAuth)
			api.GET("/admin/comments", s.handleListAdminComments, s.requireAuth, s.requireRole(admin.RoleAdmin, admin.RoleModerator))
			api.POST("/admin/comments/bulk-remove", s.handleBulkRemoveComments, s.requireAuth, s.requireRole(admin.RoleAdmin, admin.RoleModerator))
		}

		// Ratings (like/dislike) are scoped to a (public, published) video.
		if s.ratingsvc != nil {
			api.GET("/videos/:id/rating", s.handleGetVideoRating, s.optionalAuth)
			api.PUT("/videos/:id/rating", s.handlePutVideoRating, s.requireAuth)
			api.DELETE("/videos/:id/rating", s.handleDeleteVideoRating, s.requireAuth)
		}
	}

	// Channel auto-sync (W2.C4, UPLOAD-13): manage the bindings that mirror an
	// external channel's uploads into a local channel via `ytdlp` imports. Owner-
	// scoped and self-contained (no dependency on the video service), so it mounts
	// independently; the create/sync-now handlers 503 when the feature is disabled.
	if s.channelsyncsvc != nil {
		api.POST("/channel-syncs", s.handleCreateChannelSync, s.requireAuth, s.requireScannerGate)
		api.GET("/channel-syncs", s.handleListChannelSyncs, s.requireAuth)
		api.DELETE("/channel-syncs/:id", s.handleDeleteChannelSync, s.requireAuth)
		api.POST("/channel-syncs/:id/sync-now", s.handleSyncChannelNow, s.requireAuth, s.requireScannerGate)
	}

	// Storage quota: the caller's own usage + effective cap. The same service
	// gates the upload/import handlers above (422 quota_exceeded).
	if s.quotasvc != nil {
		api.GET("/me/quota", s.handleGetMyQuota, s.requireAuth)
	}

	// Notifications are the caller's own inbox; independent of the other feature
	// services (their rows are written as a side effect of the follow/comment flows).
	if s.notifsvc != nil {
		api.GET("/me/notifications", s.handleListNotifications, s.requireAuth)
		api.GET("/me/notifications/unread-count", s.handleUnreadNotificationCount, s.requireAuth)
		api.POST("/me/notifications/read-all", s.handleMarkAllNotificationsRead, s.requireAuth)
		api.POST("/me/notifications/:id/read", s.handleMarkNotificationRead, s.requireAuth)
		// Per-type delivery preferences (all types default enabled; the Notify*
		// side effects consult them at create time).
		api.GET("/me/notification-prefs", s.handleGetNotificationPrefs, s.requireAuth)
		api.PATCH("/me/notification-prefs", s.handleUpdateNotificationPrefs, s.requireAuth)
		// One-click unsubscribe from notification email (RFC 8058). Deliberately
		// NO auth: a mailbox provider presses it without a session; the signed
		// token in the URL is the credential. GET never changes state.
		api.POST(notificationUnsubscribePath, s.handleNotificationUnsubscribe)
		api.GET(notificationUnsubscribePath, s.handleNotificationUnsubscribePage)
	}

	// Per-user player settings (PLAY-07): the signed-in user's playback defaults
	// (speed, autoplay-next, quality, captions/theater). GET always returns the
	// full effective object (defaults for a fresh user); PUT is a merge.
	if s.viewerprefssvc != nil {
		api.GET("/me/content-preferences", s.handleGetContentPrefs, s.requireAuth)
		api.PUT("/me/content-preferences", s.handleUpdateContentPrefs, s.requireAuth)
	}
	if s.playersettingssvc != nil {
		api.GET("/me/player-settings", s.handleGetPlayerSettings, s.requireAuth)
		api.PUT("/me/player-settings", s.handleUpdatePlayerSettings, s.requireAuth)
	}

	// Named playlists. The public get applies optional auth so owners can see
	// their own private playlists.
	if s.playlistsvc != nil {
		api.POST("/playlists", s.handleCreatePlaylist, s.requireAuth)
		api.GET("/me/playlists", s.handleListMyPlaylists, s.requireAuth)
		if s.channelsvc != nil {
			api.GET("/channels/:handle/playlists", s.handleListChannelPlaylists, s.optionalAuth)
		}
		api.GET("/playlists/:id", s.handleGetPlaylist, s.optionalAuth)
		api.PATCH("/playlists/:id", s.handleUpdatePlaylist, s.requireAuth)
		api.DELETE("/playlists/:id", s.handleDeletePlaylist, s.requireAuth)
		api.POST("/playlists/:id/videos", s.handleAddPlaylistItem, s.requireAuth)
		api.PUT("/playlists/:id/videos", s.handleReorderPlaylistItems, s.requireAuth)
		api.DELETE("/playlists/:id/videos/:videoId", s.handleRemovePlaylistItem, s.requireAuth)
		api.POST("/playlists/:id/videos/:videoId/move", s.handleMovePlaylistItem, s.requireAuth)
		// Playlist cover image: owner upload/remove + public (visibility-gated) get.
		mediaGET(api, "/playlists/:id/thumbnail", s.handleGetPlaylistThumbnail, s.optionalAuth)
		api.POST("/playlists/:id/thumbnail", s.handleSetPlaylistThumbnail, s.requireAuth, s.requireScannerGate, identityImageBodyLimit())
		api.DELETE("/playlists/:id/thumbnail", s.handleDeletePlaylistThumbnail, s.requireAuth)
	}

	// Media garbage collection: admin-triggered sweep of orphaned storage blobs,
	// plus the explicit adoption that re-enables destructive sweeps against a
	// bucket this install has not been shown to own.
	if s.mediagcsvc != nil {
		api.GET("/admin/media/gc", s.handleAdminMediaGCConfig, s.requireAuth, s.requireRole(admin.RoleAdmin))
		api.POST("/admin/media/gc", s.handleAdminMediaGC, s.requireAuth, s.requireRole(admin.RoleAdmin))
		api.POST("/admin/media/gc/adopt-bucket", s.handleAdminAdoptBucket, s.requireAuth, s.requireRole(admin.RoleAdmin))
	}
	if s.storagemigrationsvc != nil {
		api.POST("/admin/storage/migrations", s.handleAdminStartStorageMigration, s.requireAuth, s.requireRole(admin.RoleAdmin))
		api.GET("/admin/storage/migrations", s.handleAdminListStorageMigrations, s.requireAuth, s.requireRole(admin.RoleAdmin))
		api.GET("/admin/storage/migrations/:id", s.handleAdminGetStorageMigration, s.requireAuth, s.requireRole(admin.RoleAdmin))
		api.POST("/admin/storage/migrations/:id/cancel", s.handleAdminCancelStorageMigration, s.requireAuth, s.requireRole(admin.RoleAdmin))
		// The rest of the controls (A34: the admin surface was a read-only
		// campaign list, so both writes were API-only). Every one is admin-only
		// and audited, and every one answers a typed 409 naming the campaign's
		// actual state when the transition is not legal — the commonest cause is
		// a stale page, and an operator driving a move must be told what changed
		// under them rather than getting a silent no-op.
		api.POST("/admin/storage/migrations/:id/pause", s.handleAdminPauseStorageMigration, s.requireAuth, s.requireRole(admin.RoleAdmin))
		api.POST("/admin/storage/migrations/:id/resume", s.handleAdminResumeStorageMigration, s.requireAuth, s.requireRole(admin.RoleAdmin))
		api.POST("/admin/storage/migrations/:id/abort", s.handleAdminAbortStorageMigration, s.requireAuth, s.requireRole(admin.RoleAdmin))
		api.POST("/admin/storage/migrations/:id/switch", s.handleAdminSwitchStorageMigration, s.requireAuth, s.requireRole(admin.RoleAdmin))
		api.POST("/admin/storage/migrations/:id/release", s.handleAdminReleaseStorageMigrationSource, s.requireAuth, s.requireRole(admin.RoleAdmin))
	}

	if s.videosvc != nil && s.transcodesvc != nil {
		api.POST("/admin/videos/:id/transcoding", s.handleRunVideoTranscoding,
			s.requireAuth, s.requireRole(admin.RoleAdmin, admin.RoleModerator))
	}

	// Abuse reports: any authed user can file one; the queue + resolution are
	// restricted to moderators/admins. Reporting a video needs the video service.
	if s.moderationsvc != nil && s.videosvc != nil {
		api.POST("/videos/:id/report", s.handleReportVideo, s.requireAuth)
		api.POST("/comments/:id/report", s.handleReportComment, s.requireAuth)
		api.POST("/users/:id/report", s.handleReportAccount, s.requireAuth)
		// A report's message thread: its local reporter and staff (404 to anyone
		// else, so a report's existence never leaks).
		api.GET("/reports/:id/messages", s.handleListReportMessages, s.requireAuth)
		api.POST("/reports/:id/messages", s.handleCreateReportMessage, s.requireAuth, s.reportMessageRateLimit())
		api.GET("/me/reports", s.handleListMyReports, s.requireAuth)
		api.GET("/me/reports/:id", s.handleGetMyReport, s.requireAuth)
		api.GET("/admin/reports", s.handleListReports, s.requireAuth, s.requireRole(admin.RoleAdmin, admin.RoleModerator))
		api.GET("/admin/reports/:id", s.handleGetReport, s.requireAuth, s.requireRole(admin.RoleAdmin, admin.RoleModerator))
		api.POST("/admin/reports/:id/resolve", s.handleResolveReport, s.requireAuth, s.requireRole(admin.RoleAdmin, admin.RoleModerator))
		// Hard-delete is admin-only: moderators resolve, admins can purge.
		api.DELETE("/admin/reports/:id", s.handleDeleteReport, s.requireAuth, s.requireRole(admin.RoleAdmin))
		api.GET("/admin/videos", s.handleListAdminVideos, s.requireAuth, s.requireRole(admin.RoleAdmin, admin.RoleModerator))
		api.GET("/admin/videos/blocked", s.handleListBlockedVideos, s.requireAuth, s.requireRole(admin.RoleAdmin, admin.RoleModerator))
		api.POST("/admin/videos/:id/block", s.handleBlockVideo, s.requireAuth, s.requireRole(admin.RoleAdmin, admin.RoleModerator))
		api.DELETE("/admin/videos/:id/block", s.handleUnblockVideo, s.requireAuth, s.requireRole(admin.RoleAdmin, admin.RoleModerator))
		// Upload quarantine review (§11): the queue plus approve (→ published,
		// hooks fire) / reject (→ failed, owner notified).
		// Live termination (admin + moderator). The A16 role model, the same
		// pair every other content-moderation route above takes: a moderator
		// exists to stop content, and a broadcast is the one kind of content
		// they could not stop.
		api.POST("/admin/live/:id/terminate", s.handleTerminateLiveStream, s.requireAuth, s.requireRole(admin.RoleAdmin, admin.RoleModerator))
		api.GET("/admin/videos/quarantined", s.handleListQuarantinedVideos, s.requireAuth, s.requireRole(admin.RoleAdmin, admin.RoleModerator))
		api.POST("/admin/videos/:id/approve", s.handleApproveQuarantinedVideo, s.requireAuth, s.requireRole(admin.RoleAdmin, admin.RoleModerator))
		api.POST("/admin/videos/:id/reject", s.handleRejectQuarantinedVideo, s.requireAuth, s.requireRole(admin.RoleAdmin, admin.RoleModerator))
	}

	// Account mutes: a signed-in user mutes/unmutes another account and lists
	// the accounts they have muted.
	if s.mutesvc != nil {
		api.GET("/me/mutes/accounts", s.handleListMutedAccounts, s.requireAuth)
		api.POST("/me/mutes/accounts/:id", s.handleMuteAccount, s.requireAuth)
		api.DELETE("/me/mutes/accounts/:id", s.handleUnmuteAccount, s.requireAuth)
	}

	// Instance-level moderation (remote-content §8): per-user instance mutes plus
	// the admin instance blocklist (drops inbound activities, hides remote
	// content, cancels outbound deliveries).
	if s.instancemodsvc != nil {
		api.GET("/me/mutes/instances", s.handleListMutedInstances, s.requireAuth)
		api.POST("/me/mutes/instances/:domain", s.handleMuteInstance, s.requireAuth)
		api.DELETE("/me/mutes/instances/:domain", s.handleUnmuteInstance, s.requireAuth)
		api.GET("/admin/instances/blocked", s.handleListBlockedInstances, s.requireAuth, s.requireRole(admin.RoleAdmin, admin.RoleModerator))
		api.POST("/admin/instances/blocked", s.handleBlockInstance, s.requireAuth, s.requireRole(admin.RoleAdmin, admin.RoleModerator))
		api.DELETE("/admin/instances/blocked/:domain", s.handleUnblockInstance, s.requireAuth, s.requireRole(admin.RoleAdmin, admin.RoleModerator))
	}

	// Blocklist subscriptions: shared denylists synced into the instance
	// blocklist, plus the allowlist that exempts a domain from all of them.
	// ADMIN-only (not moderator): subscribing makes the server fetch a URL and
	// can add thousands of blocks.
	if s.blocklistsvc != nil {
		const bl = "/admin/instances/blocklist-subscriptions"
		api.GET(bl, s.handleListBlocklistSubscriptions, s.requireAuth, s.requireRole(admin.RoleAdmin))
		api.POST(bl, s.handleCreateBlocklistSubscription, s.requireAuth, s.requireRole(admin.RoleAdmin))
		api.PATCH(bl+"/:id", s.handleUpdateBlocklistSubscription, s.requireAuth, s.requireRole(admin.RoleAdmin))
		api.DELETE(bl+"/:id", s.handleDeleteBlocklistSubscription, s.requireAuth, s.requireRole(admin.RoleAdmin))
		api.POST(bl+"/:id/sync", s.handleSyncBlocklistSubscription, s.requireAuth, s.requireRole(admin.RoleAdmin))
		api.GET("/admin/instances/blocklist-allowlist", s.handleListBlocklistAllow, s.requireAuth, s.requireRole(admin.RoleAdmin))
		api.POST("/admin/instances/blocklist-allowlist", s.handleAddBlocklistAllow, s.requireAuth, s.requireRole(admin.RoleAdmin))
		api.DELETE("/admin/instances/blocklist-allowlist/:domain", s.handleRemoveBlocklistAllow, s.requireAuth, s.requireRole(admin.RoleAdmin))
	}

	// Per-remote-account blocks (A29-F7). Mounted with the federation service,
	// because the identity a viewer supplies is resolved through the same
	// WebFinger + SSRF-guarded machinery the follow flow uses.
	if s.fedsvc != nil {
		// Outbound remote interaction: an anonymous visitor's home-server
		// subscribe URL, found via the SSRF-guarded WebFinger.
		api.GET("/remote-interaction/resolve", s.handleResolveRemoteInteraction, s.optionalAuth, s.remoteInteractionLimit())
		api.GET("/me/blocks/remote", s.handleListRemoteBlocks, s.requireAuth)
		api.POST("/me/blocks/remote", s.handleBlockRemoteActor, s.requireAuth)
		api.DELETE("/me/blocks/remote", s.handleUnblockRemoteActor, s.requireAuth)
		// The ADMIN scope of the same control: one remote ACCOUNT blocked for
		// everyone, instead of defederating the whole server it lives on
		// (A29 parity). It mounts HERE and not with the instance blocklist
		// because it resolves its identity through the same WebFinger +
		// SSRF-guarded machinery the viewer surface does.
		api.GET("/admin/federation/blocked-actors", s.handleAdminListBlockedRemoteActors, s.requireAuth, s.requireRole(admin.RoleAdmin, admin.RoleModerator))
		api.POST("/admin/federation/blocked-actors", s.handleAdminBlockRemoteActor, s.requireAuth, s.requireRole(admin.RoleAdmin, admin.RoleModerator))
		api.DELETE("/admin/federation/blocked-actors", s.handleAdminUnblockRemoteActor, s.requireAuth, s.requireRole(admin.RoleAdmin, admin.RoleModerator))
	}

	// Remote videos (federated, metadata-only): the remote-watch surface + the
	// locally cached thumbnail. Public reads; content from blocked instances or
	// the per-video remote block-list is excluded at the query.
	if s.remotevideosvc != nil {
		api.GET("/remote-videos/:id", s.handleGetRemoteVideo)
		mediaGET(api, "/remote-videos/:id/thumbnail", s.handleGetRemoteVideoThumbnail)
		// The MIRRORED comment thread (A29-F8). Read-only by design — see
		// remote_video_comments.go — and mounted with the federation service
		// because that is what stores it. optionalAuth so a signed-in viewer's
		// instance mutes and remote-account blocks filter the thread.
		if s.fedsvc != nil {
			api.GET("/remote-videos/:id/comments", s.handleListRemoteVideoComments, s.optionalAuth)
			// A local user's vote on a remote video (0179), federated to the
			// origin as Like/Dislike/Undo; the origin owns the counts.
			api.GET("/remote-videos/:id/rating", s.handleGetRemoteVideoRating, s.requireAuth)
			api.PUT("/remote-videos/:id/rating", s.handlePutRemoteVideoRating, s.requireAuth, s.remoteRatingRateLimit())
			api.DELETE("/remote-videos/:id/rating", s.handleDeleteRemoteVideoRating, s.requireAuth, s.remoteRatingRateLimit())
			// A view of a remote video, federated to the origin as a View from
			// the instance actor (remote_video_views.go).
			api.POST("/remote-videos/:id/view", s.handleRecordRemoteVideoView, s.optionalAuth, s.remoteViewRateLimit())
		}
		// The WRITE side (migration 0147, the home-instance-hosts-and-federates
		// ruling): a signed-in local user authors a comment ON a remote video, and
		// edits/deletes their own. The home instance hosts + moderates it and
		// federates a Create/Update/Delete{Note} to the origin.
		if s.authoredrcsvc != nil {
			api.POST("/remote-videos/:id/comments", s.handleCreateRemoteVideoComment, s.requireAuth)
			api.PATCH("/remote-video-comments/:id", s.handleUpdateRemoteVideoComment, s.requireAuth)
			api.DELETE("/remote-video-comments/:id", s.handleDeleteRemoteVideoComment, s.requireAuth)
		}
	}

	// Remote-video moderation (remote-content §8): local reports of federated
	// remote videos plus the admin per-video hide, mirroring the video_blocks
	// endpoints. Audited.
	if s.moderationsvc != nil {
		api.POST("/remote-videos/:id/report", s.handleReportRemoteVideo, s.requireAuth)
		api.GET("/admin/remote-videos/blocked", s.handleListBlockedRemoteVideos, s.requireAuth, s.requireRole(admin.RoleAdmin, admin.RoleModerator))
		api.POST("/admin/remote-videos/:id/block", s.handleBlockRemoteVideo, s.requireAuth, s.requireRole(admin.RoleAdmin, admin.RoleModerator))
		api.DELETE("/admin/remote-videos/:id/block", s.handleUnblockRemoteVideo, s.requireAuth, s.requireRole(admin.RoleAdmin, admin.RoleModerator))
	}

	// Outbound remote-channel follows (remote-content §3). REST contract
	// surface, mounted whenever the federation service is wired (like the
	// remote-video reads — unlike the AP root routes, which additionally need
	// FEDERATION_ENABLED); the POST itself refuses with 503 while federation
	// is disabled so no outbound fetches happen on a non-federating instance.
	if s.fedsvc != nil {
		api.POST("/me/remote-follows", s.handleCreateRemoteFollow, s.requireAuth)
		api.GET("/me/remote-follows", s.handleListRemoteFollows, s.requireAuth)
		api.DELETE("/me/remote-follows/:id", s.handleDeleteRemoteFollow, s.requireAuth)
		// Federation follower-approval queue (config-parity W12,
		// federation_follower_approval): pending inbound channel Follows await
		// an admin decision; approve delivers the Accept, reject a Reject.
		// Modeled on /admin/registration-requests. ActivityPub inbox only.
		api.GET("/admin/federation/follower-requests", s.handleListFederationFollowerRequests, s.requireAuth, s.requireRole(admin.RoleAdmin))
		api.POST("/admin/federation/follower-requests/:id/approve", s.handleApproveFederationFollowerRequest, s.requireAuth, s.requireRole(admin.RoleAdmin))
		api.POST("/admin/federation/follower-requests/:id/reject", s.handleRejectFederationFollowerRequest, s.requireAuth, s.requireRole(admin.RoleAdmin))
		// Instance follows (migration 0166): the instances following ours —
		// PeerTube's /server/followers. Admin only, like the queue above.
		api.GET("/admin/federation/instance-followers", s.handleListInstanceFollowers, s.requireAuth, s.requireRole(admin.RoleAdmin))
		api.POST("/admin/federation/instance-followers/:id/accept", s.instanceFollowDecision(s.fedsvc.AcceptInstanceFollower, observability.ActionFederationInstanceFollowerAccept), s.requireAuth, s.requireRole(admin.RoleAdmin))
		api.POST("/admin/federation/instance-followers/:id/reject", s.instanceFollowDecision(s.fedsvc.RejectInstanceFollower, observability.ActionFederationInstanceFollowerReject), s.requireAuth, s.requireRole(admin.RoleAdmin))
		api.DELETE("/admin/federation/instance-followers/:id", s.instanceFollowDecision(s.fedsvc.RemoveInstanceFollower, observability.ActionFederationInstanceFollowerRemove), s.requireAuth, s.requireRole(admin.RoleAdmin))
		// ...and the instances ours follows — PeerTube's /server/following.
		api.GET("/admin/federation/instance-following", s.handleListInstanceFollowing, s.requireAuth, s.requireRole(admin.RoleAdmin))
		api.POST("/admin/federation/instance-following", s.handleFollowInstance, s.requireAuth, s.requireRole(admin.RoleAdmin))
		api.DELETE("/admin/federation/instance-following/:id", s.instanceFollowDecision(s.fedsvc.UnfollowInstance, observability.ActionFederationInstanceUnfollow), s.requireAuth, s.requireRole(admin.RoleAdmin))
	}

	// ATProto / Bluesky link (P10.2 extension): the caller links/inspects/unlinks
	// their Bluesky account for outbound auto cross-posting. Always mounted when
	// the service is wired (stable contract); the handlers answer 503 while
	// ATPROTO_ENABLED is off.
	if s.atprotosvc != nil {
		api.PUT("/me/atproto", s.handleLinkATProto, s.requireAuth)
		api.GET("/me/atproto", s.handleGetATProto, s.requireAuth)
		api.DELETE("/me/atproto", s.handleUnlinkATProto, s.requireAuth)
	}

	// Account blocks: a signed-in user blocks/unblocks another account (cutting
	// off direct messaging in both directions) and lists who they have blocked.
	if s.blocksvc != nil {
		api.GET("/me/blocks", s.handleListBlockedUsers, s.requireAuth)
		api.POST("/me/blocks/:id", s.handleBlockUser, s.requireAuth)
		api.DELETE("/me/blocks/:id", s.handleUnblockUser, s.requireAuth)
	}

	// Watched words: moderators/admins maintain the instance-wide watched-terms list.
	if s.watchwordsvc != nil {
		api.GET("/admin/watched-words", s.handleListWatchedWords, s.requireAuth, s.requireRole(admin.RoleAdmin, admin.RoleModerator))
		api.POST("/admin/watched-words", s.handleAddWatchedWord, s.requireAuth, s.requireRole(admin.RoleAdmin, admin.RoleModerator))
		api.DELETE("/admin/watched-words/:id", s.handleDeleteWatchedWord, s.requireAuth, s.requireRole(admin.RoleAdmin, admin.RoleModerator))
		api.GET("/admin/watched-word-lists", s.handleAdminListWordLists, s.requireAuth, s.requireRole(admin.RoleAdmin, admin.RoleModerator))
		api.POST("/admin/watched-word-lists", s.handleAdminCreateWordList, s.requireAuth, s.requireRole(admin.RoleAdmin, admin.RoleModerator))
		api.GET("/admin/watched-word-lists/:id", s.handleAdminGetWordList, s.requireAuth, s.requireRole(admin.RoleAdmin, admin.RoleModerator))
		api.PATCH("/admin/watched-word-lists/:id", s.handleAdminUpdateWordList, s.requireAuth, s.requireRole(admin.RoleAdmin, admin.RoleModerator))
		api.DELETE("/admin/watched-word-lists/:id", s.handleAdminDeleteWordList, s.requireAuth, s.requireRole(admin.RoleAdmin, admin.RoleModerator))
		// A creator's own lists (0172): applied to comments on their own videos only.
		api.GET("/me/watched-word-lists", s.handleMyListWordLists, s.requireAuth)
		api.POST("/me/watched-word-lists", s.handleMyCreateWordList, s.requireAuth)
		api.GET("/me/watched-word-lists/:id", s.handleMyGetWordList, s.requireAuth)
		api.PATCH("/me/watched-word-lists/:id", s.handleMyUpdateWordList, s.requireAuth)
		api.DELETE("/me/watched-word-lists/:id", s.handleMyDeleteWordList, s.requireAuth)
		api.GET("/admin/watched-word-matches", s.handleListWatchedWordMatches, s.requireAuth, s.requireRole(admin.RoleAdmin, admin.RoleModerator))
		api.POST("/admin/watched-word-matches/:id/resolve", s.handleResolveWatchedWordMatch, s.requireAuth, s.requireRole(admin.RoleAdmin, admin.RoleModerator))
	}

	// Admin user management is admin-only, except listing and ban/unban of
	// ordinary accounts, which moderators share (per-action rule in the service).
	if s.adminsvc != nil {
		api.GET("/admin/users", s.handleListUsers, s.requireAuth, s.requireRole(admin.RoleAdmin, admin.RoleModerator))
		// Admin-created account (PeerTube POST /users): no admin-chosen password,
		// the holder gets a set-password link. Caller-password step-up + strict
		// limiter, exactly like the reset-link route below.
		api.POST("/admin/users", s.handleAdminCreateUser, s.adminPasswordStepUpMW()...)
		// Moderators reach PATCH too, but only to ban/unban ordinary accounts:
		// the service enforces that per action (PeerTube MANAGE_USERS).
		api.PATCH("/admin/users/:id", s.handleUpdateUser, s.requireAuth, s.requireRole(admin.RoleAdmin, admin.RoleModerator))
		// Notes, warnings, suspensions and bans, with their history. Same
		// moderator rule: ordinary accounts only, enforced in the service.
		api.GET("/admin/users/:id/sanctions", s.handleListSanctions, s.requireAuth, s.requireRole(admin.RoleAdmin, admin.RoleModerator))
		api.POST("/admin/users/:id/sanctions", s.handleCreateSanction, s.requireAuth, s.requireRole(admin.RoleAdmin, admin.RoleModerator))
		api.DELETE("/admin/users/:id/suspension", s.handleLiftSuspension, s.requireAuth, s.requireRole(admin.RoleAdmin, admin.RoleModerator))
		// Accounts that seem to belong to the same person (0222), and what staff
		// decided about each pair (0223). Same moderator rule, for both accounts.
		api.GET("/admin/users/:id/investigation", s.handleInvestigateAccount, s.requireAuth, s.requireRole(admin.RoleAdmin, admin.RoleModerator))
		// Whom automatic restrictions would affect. Report only: nothing applies them.
		api.GET("/admin/restriction-preview", s.handlePreviewRestrictions, s.requireAuth, s.requireRole(admin.RoleAdmin, admin.RoleModerator))
		api.PUT("/admin/users/:id/links/:otherId", s.handleReviewAccountLink, s.requireAuth, s.requireRole(admin.RoleAdmin, admin.RoleModerator))
		api.DELETE("/admin/users/:id/links/:otherId", s.handleClearAccountLinkReview, s.requireAuth, s.requireRole(admin.RoleAdmin, admin.RoleModerator))
		// The account holder's own record, and appeals against it (0220).
		api.GET("/me/sanctions", s.handleListMySanctions, s.requireAuth)
		api.POST("/me/sanctions/:id/acknowledge", s.handleAcknowledgeWarning, s.requireAuth)
		api.POST("/me/sanctions/:id/appeal", s.handleAppealSanction, s.requireAuth)
		api.GET("/me/staff-messages", s.handleListStaffMessages, s.requireAuth)
		api.POST("/me/staff-messages/:id/read", s.handleReadStaffMessages, s.requireAuth)
		api.GET("/admin/appeals", s.handleListAppeals, s.requireAuth, s.requireRole(admin.RoleAdmin, admin.RoleModerator))
		api.POST("/admin/appeals/:id/decision", s.handleDecideAppeal, s.requireAuth, s.requireRole(admin.RoleAdmin, admin.RoleModerator))
		// Administrator removal of a user's second factor (A05 ruling 2): the
		// operator answer to a lost authenticator AND lost recovery codes,
		// which self-service cannot reach by construction. Admin-only, and it
		// re-verifies the CALLER's password, so it also sits behind the strict
		// auth limiter — supplying a password makes it a guessing surface
		// exactly like login.
		adminMFAMW := s.adminPasswordStepUpMW()
		api.DELETE("/admin/users/:id/mfa", s.handleAdminRemoveUserMFA, adminMFAMW...)
		// Clear a failed-login lockout (admin-only, audited). It only removes a
		// brake, so no password step-up.
		api.DELETE("/admin/users/:id/login-lockout", s.handleAdminClearLoginLockout, s.requireAuth, s.requireRole(admin.RoleAdmin))
		// One-time reset link for a locked-out ordinary user on an instance with
		// no working mail. Same step-up (caller's own password) and strict limiter.
		api.POST("/admin/users/:id/password-reset-link", s.handleAdminPasswordResetLink, adminMFAMW...)
		// Instance-wide overview counts for the admin dashboard cards. Read-only
		// aggregate; admin-only (this is the vidra-user admin-overview binding).
		api.GET("/admin/stats", s.handleAdminStats, s.requireAuth, s.requireRole(admin.RoleAdmin))
		// Ownership transfer (0131 + the A16 ruling). requireRole(admin) is the
		// coarse gate — every possible owner is an admin — and the OWNER-only
		// rule is enforced in the service, because Vidra has no owner ROLE for a
		// router gate to name. The password confirmation is in the body.
		api.POST("/admin/owner/transfer", s.handleTransferOwnership, s.requireAuth, s.requireRole(admin.RoleAdmin))
	}

	// Suggestion bans (search-service moderation): the write path for
	// vidra-search's query_aggregates.banned, which three read paths honour and
	// nothing in the product could set. Moderator/admin, NOT admin-only — this
	// is the same lever class as blocking a video (see /admin/videos/:id/block
	// above), and an abusive autosuggest string is exactly what the person on
	// shift needs to remove at the time they notice it.
	//
	// Always mounted so the contract surface is stable; the handlers answer 403
	// feature_disabled when smart search is switched off and 503
	// search_unavailable when it is unwired or unreachable.
	if s.authsvc != nil {
		api.GET("/admin/search/suggestion-bans", s.handleListSuggestionBans,
			s.requireAuth, s.requireRole(admin.RoleAdmin, admin.RoleModerator))
		api.PUT("/admin/search/suggestion-bans/:query", s.handleBanSuggestion,
			s.requireAuth, s.requireRole(admin.RoleAdmin, admin.RoleModerator))
		api.DELETE("/admin/search/suggestion-bans/:query", s.handleUnbanSuggestion,
			s.requireAuth, s.requireRole(admin.RoleAdmin, admin.RoleModerator))
	}

	// Durable audit trail (admin-only), when the audit-log service is wired.
	if s.auditLog != nil {
		api.GET("/admin/audit-log", s.handleListAuditLog, s.requireAuth, s.requireRole(admin.RoleAdmin))
	}

	// Playback quality telemetry (phase-4 delivery item 4). The beacon is
	// optionalAuth — anonymous playback is the common case and is exactly the
	// playback worth measuring — and the read is admin-only.
	if s.qoesvc != nil {
		api.POST("/qoe/events", s.handleQoEEvents, s.optionalAuth)
	}
	if s.qoeHealthSvc != nil {
		api.GET("/admin/qoe/playback-health", s.handleQoEPlaybackHealth, s.requireAuth, s.requireRole(admin.RoleAdmin))
	}

	// Admin operational status. Depends only on core wiring; auth guards it.
	if s.authsvc != nil {
		api.GET("/admin/system", s.handleSystemStatus, s.requireAuth, s.requireRole(admin.RoleAdmin))
		// The deploy-time shape beside the runtime health: what this instance
		// IS (storage backend, public origin, wired subsystems, backup story),
		// which otherwise takes an SSH session and an env file to find out.
		api.GET("/admin/infrastructure", s.handleInfrastructure, s.requireAuth, s.requireRole(admin.RoleAdmin))
		// Outbound mail probe. Always mounted (stable contract) and 503 inside
		// when the deployment has no mail path — an admin needs to be told that
		// is why, not find the button missing. A caller-named recipient needs a
		// fresh password, so the chain takes the strict auth limiter like every
		// password-verifying admin route; the per-admin budget is about the
		// instance's sending reputation.
		api.POST("/admin/mail/test", s.handleMailTest,
			append(s.adminPasswordStepUpMW(), s.mailTestRateLimit())...)
	}

	// Admin-configurable outbound email (migration 0151). A dedicated document
	// with dedicated endpoints rather than instance-settings keys, because it
	// holds a CREDENTIAL and that registry's doctrine forbids one — see
	// internal/mailconfig. Admin-only; the GET never returns a stored secret.
	if s.mailconfigsvc != nil {
		api.GET("/admin/mail-config", s.handleGetMailConfig, s.requireAuth, s.requireRole(admin.RoleAdmin))
		// The PUT re-verifies the caller's password, so it takes the strict auth
		// limiter too — otherwise a stolen admin token is a password oracle at the
		// general limiter's rate.
		api.PUT("/admin/mail-config", s.handleUpdateMailConfig, s.adminPasswordStepUpMW()...)
		api.DELETE("/admin/mail-config", s.handleDeleteMailConfig, s.requireAuth, s.requireRole(admin.RoleAdmin))
	}

	// Admin-managed OIDC login providers (0182). Writes take a fresh credential
	// and the strict auth limiter, like the mail document: a login provider
	// decides who can sign in. GET never returns a client secret.
	if s.oidcprovsvc != nil {
		adminOnly := []echo.MiddlewareFunc{s.requireAuth, s.requireRole(admin.RoleAdmin)}
		api.GET("/admin/oidc-providers", s.handleListOIDCProviders, adminOnly...)
		api.POST("/admin/oidc-providers", s.handleCreateOIDCProvider, s.adminPasswordStepUpMW()...)
		api.PUT("/admin/oidc-providers/:name", s.handleUpdateOIDCProvider, s.adminPasswordStepUpMW()...)
		api.DELETE("/admin/oidc-providers/:name", s.handleDeleteOIDCProvider, s.adminPasswordStepUpMW()...)
	}

	// Admin operations: durable-queue depth snapshot + recent failures (P17.4).
	if s.jobStatusSvc != nil {
		api.GET("/admin/jobs", s.handleListJobs, s.requireAuth, s.requireRole(admin.RoleAdmin))
	}
	if s.jobOperationsSvc != nil {
		api.GET("/admin/jobs/runs", s.handleListJobRuns, s.requireAuth, s.requireRole(admin.RoleAdmin))
		api.GET("/admin/jobs/runs/:id", s.handleGetJobRun, s.requireAuth, s.requireRole(admin.RoleAdmin))
		api.GET("/admin/jobs/events", s.handleJobEvents, s.requireAuth, s.requireRole(admin.RoleAdmin))
	}

	// DB-backed instance settings overlay (fix_plan P10): admins read the
	// effective values + overrides and PATCH the mutable subset. Admin-only.
	if s.settingssvc != nil {
		api.GET("/admin/instance-settings", s.handleGetInstanceSettings, s.requireAuth, s.requireRole(admin.RoleAdmin))
		api.PATCH("/admin/instance-settings", s.handleUpdateInstanceSettings, s.requireAuth, s.requireRole(admin.RoleAdmin))
		// Dry run: the same body, validated and thrown away. It is what lets the
		// admin config form check a field on blur against the SERVER's rules
		// instead of a hand-copied TypeScript duplicate of them.
		api.POST("/admin/instance-settings/validate", s.handleValidateInstanceSettings, s.requireAuth, s.requireRole(admin.RoleAdmin))
	}

	// PeerTube import / migration (fix_plan P18). Admin-only: launch a
	// dry-run/run, list runs, poll one run. The source connection is taken from
	// SERVER CONFIG only — the browser never sends a DSN or credential. Always
	// mounted when the service is wired (stable contract); the launch answers 503
	// when no source is configured. This is the vidra-user admin import UI contract.
	if s.peertubeimportsvc != nil {
		api.POST("/admin/peertube-import", s.handleLaunchPeerTubeImport, s.requireAuth, s.requireRole(admin.RoleAdmin), s.requireScannerGate)
		api.GET("/admin/peertube-import", s.handleListPeerTubeImports, s.requireAuth, s.requireRole(admin.RoleAdmin))
		api.GET("/admin/peertube-import/:id", s.handleGetPeerTubeImport, s.requireAuth, s.requireRole(admin.RoleAdmin))
	}

	// Hybrid IPFS media mirroring (fix_plan P19). Admin-only, always mounted
	// (stable contract): status + kick a reconcile. Both answer 503 ipfs_disabled
	// when neither the public nor private tier is enabled. Config-gated inside the
	// handler, so no service wiring is needed when both tiers are off.
	mediaGET(api, "/ipfs/gateway/authorize", s.handleIPFSGatewayAuthorize)
	api.GET("/ipfs/status", s.handleIPFSStatus, s.requireAuth, s.requireRole(admin.RoleAdmin))
	api.GET("/admin/ipfs/config", s.handleGetIPFSConfig, s.requireAuth, s.requireRole(admin.RoleAdmin))
	api.PATCH("/admin/ipfs/config", s.handleUpdateIPFSConfig, s.requireAuth, s.requireRole(admin.RoleAdmin))
	api.POST("/admin/ipfs/apply", s.handleApplyIPFS, s.requireAuth, s.requireRole(admin.RoleAdmin))
	api.POST("/admin/ipfs/restart", s.handleRestartIPFS, s.requireAuth, s.requireRole(admin.RoleAdmin))
	api.POST("/admin/ipfs/reconcile", s.handleIPFSReconcile, s.requireAuth, s.requireRole(admin.RoleAdmin))
	api.POST("/admin/ipfs/repin-playback-only", s.handleStartIPFSRepin, s.requireAuth, s.requireRole(admin.RoleAdmin))
	api.GET("/admin/ipfs/repin-playback-only", s.handleGetIPFSRepin, s.requireAuth, s.requireRole(admin.RoleAdmin))
	api.DELETE("/admin/ipfs/repin-playback-only", s.handleCancelIPFSRepin, s.requireAuth, s.requireRole(admin.RoleAdmin))

	// Direct messaging (1:1 conversations + messages). All behind requireAuth;
	// non-participants get 404 so a conversation's existence is not leaked.
	// Every route additionally carries requireMessaging, the instance owner's
	// off switch (403 feature_disabled): DMs ship attachments, link previews and
	// an encrypted variant, so an operator who cannot moderate them needs a way
	// to close the surface without forking. Default ON — nothing changes for an
	// instance that leaves the setting alone.
	if s.messagingsvc != nil {
		api.POST("/conversations", s.handleStartConversation, s.requireAuth, s.requireMessaging)
		api.GET("/me/conversations", s.handleListConversations, s.requireAuth, s.requireMessaging)
		api.GET("/conversations/:id", s.handleGetConversation, s.requireAuth, s.requireMessaging)
		api.GET("/conversations/:id/messages", s.handleListMessages, s.requireAuth, s.requireMessaging)
		api.POST("/conversations/:id/messages", s.handleSendMessage, s.requireAuth, s.requireMessaging)
		// DM completeness (product-decisions.md §14): read receipts, per-message
		// delete/report, and the read-receipts privacy toggle.
		api.POST("/conversations/:id/read", s.handleMarkConversationRead, s.requireAuth, s.requireMessaging)
		api.POST("/conversations/:id/members", s.handleAddConversationMember, s.requireAuth, s.requireMessaging, s.groupChangeRateLimit())
		api.DELETE("/conversations/:id/members/:userId", s.handleRemoveConversationMember, s.requireAuth, s.requireMessaging)
		api.PUT("/conversations/:id/mute", s.handleMuteConversation, s.requireAuth, s.requireMessaging)
		api.DELETE("/messages/:id", s.handleDeleteMessage, s.requireAuth, s.requireMessaging)
		api.POST("/messages/:id/report", s.handleReportMessage, s.requireAuth, s.requireMessaging)
		api.GET("/me/messaging-prefs", s.handleGetMessagingPrefs, s.requireAuth, s.requireMessaging)
		api.PATCH("/me/messaging-prefs", s.handleUpdateMessagingPrefs, s.requireAuth, s.requireMessaging)
		// Attachments: the upload route carries a bounded (100 MiB) media body
		// (exempted from the JSON body limit above) and is per-user rate limited
		// (the no-quota compensating control, messaging-v2.md D6; a no-op when the
		// attachment limiter is unset). Both endpoints return 503 when blob
		// storage is not configured.
		api.POST("/conversations/:id/attachments", s.handleUploadAttachment, s.requireAuth, s.requireMessaging, s.requireScannerGate, s.attachmentUploadRateLimit())
		mediaGET(api, "/attachments/:id", s.handleDownloadAttachment, s.requireAuth, s.requireMessaging)
	}

	// E2EE key directory (ciphertext-only encrypted messaging, P11.2): own
	// device registry + one-time prekey upload/count, and the participant-gated
	// peer endpoints (device listing, atomic key claim). The encrypted
	// conversation/envelope surface itself rides the /conversations routes
	// above, branched by the conversation's immutable encrypted flag — so the
	// encrypted-conversation and envelope WRITE paths carry the same gate inside
	// handleStartConversation/handleSendMessage. requireE2EE is the nested
	// switch: messaging_e2ee_enabled AND messaging_enabled, because a device
	// directory with no conversations to serve is meaningless.
	if s.e2eesvc != nil {
		api.POST("/e2ee/devices", s.handleRegisterE2EEDevice, s.requireAuth, s.requireE2EE)
		api.POST("/e2ee/history-transfers", s.historyTransfer(false), s.requireAuth, s.requireE2EE)
		api.POST("/e2ee/recovery", s.handleRecovery, s.requireAuth, s.requireE2EE)
		api.POST("/e2ee/history-sync", s.handleHistorySync, s.requireAuth, s.requireE2EE)
		api.POST("/e2ee/history-transfers/claim", s.historyTransfer(true), s.requireAuth, s.requireE2EE)
		api.GET("/e2ee/devices", s.handleListMyE2EEDevices, s.requireAuth, s.requireE2EE)
		api.DELETE("/e2ee/devices/:id", s.handleDeleteE2EEDevice, s.requireAuth, s.requireE2EE)
		api.POST("/e2ee/devices/:id/one-time-keys", s.handleUploadOneTimeKeys, s.requireAuth, s.requireE2EE)
		api.GET("/e2ee/devices/:id/one-time-keys/count", s.handleCountOneTimeKeys, s.requireAuth, s.requireE2EE)
		api.GET("/users/:id/e2ee/devices", s.handleListUserE2EEDevices, s.requireAuth, s.requireE2EE)
		api.POST("/users/:id/e2ee/claim", s.handleClaimOneTimeKeys, s.requireAuth, s.requireE2EE, s.e2eeClaimRateLimit())
	}

	// Live streams: a channel owner manages live streams + their stream keys.
	// Reading one live stream's metadata is public (privacy-gated); RTMP ingestion
	// / HLS output is a later integration boundary.
	if s.livesvc != nil {
		api.POST("/channels/:handle/live", s.handleCreateLiveStream, s.requireAuth)
		api.GET("/channels/:handle/live", s.handleListLiveStreams, s.requireAuth)
		// Public "Live now" listing (home rail): currently-live PUBLIC streams
		// across all channels. Public read; unlisted/private never listed.
		api.GET("/live", s.handleListLivePublicStreams, s.optionalAuth)
		// Public "Upcoming" listing (scheduled lives, migration 0168). Static
		// segment, registered beside /live/:id — Echo prefers the static route.
		api.GET("/live/upcoming", s.handleListUpcomingLiveStreams, s.optionalAuth)
		api.GET("/live/:id", s.handleGetLiveStream, s.optionalAuth)
		api.PATCH("/live/:id", s.handleUpdateLiveStream, s.requireAuth)
		api.POST("/live/:id/key", s.handleRegenerateLiveStreamKey, s.requireAuth)
		api.DELETE("/live/:id", s.handleDeleteLiveStream, s.requireAuth)
		// The CREATOR's own "end stream". There was no way to end a broadcast in
		// progress at all before this: the only exits were stopping the encoder
		// (which leaves the row live until the stop hook or the duration
		// watchdog catches up) or DELETE, which takes the stream and its replay
		// with it. Owner-scoped like every route above it, so a stranger gets
		// 404, not 403.
		api.POST("/live/:id/end", s.handleEndOwnLiveStream, s.requireAuth)
		// Live playback session (phase-4 item 7): the one call a player makes
		// before it plays a live stream, answering with the same session object
		// the VOD endpoint does — and, for a PRIVATE stream, the expiring
		// live-scoped token that gives live a private-but-shareable tier.
		api.POST("/live/:id/playback-session", s.handleCreateLivePlaybackSession, s.optionalAuth)
		// Live HLS serving: the media server writes segments into LIVE_HLS_ROOT
		// keyed by stream ID; the api serves them privacy/state-gated (404 when
		// LIVE_HLS_ROOT is unset). Mirrors the VOD /hls routes.
		mediaGET(api, "/live/:id/hls/master.m3u8", s.handleGetLiveHLSMaster, s.optionalAuth)
		mediaGET(api, "/live/:id/hls/:file", s.handleGetLiveHLSFile, s.optionalAuth)
		// RTMP ingest boundary (media-server-facing): authenticated by the ingest
		// shared secret, not a user token. 404 unless LIVE_INGEST_SECRET is set.
		api.POST("/live/ingest/start", s.handleLiveIngestStart)
		api.POST("/live/ingest/stop", s.handleLiveIngestStop)
	}
}

// Handler exposes the underlying http.Handler for tests.
func (s *Server) Handler() *echo.Echo { return s.echo }

// Start begins listening on the configured address. It blocks until the server
// is shut down.
func (s *Server) Start() error {
	return s.httpSrv.ListenAndServe()
}

// Drain marks this process as going away WITHOUT closing the listener: from
// here on GET /readyz answers 503 while every other route keeps working
// normally.
//
// It is the first half of a two-phase shutdown, and the half that only matters
// when something in front of the instance is making routing decisions. A load
// balancer learns that a replica is leaving by polling readiness, so between the
// last successful health check and the moment the socket closes it is still
// sending real user requests to a process that is about to stop accepting them.
// Drain opens that gap deliberately: readiness goes red, the balancer notices
// over the next HTTP_DRAIN_DELAY, and only then does the listener close on
// traffic nobody is routing any more.
//
// It is idempotent and one-way. A process that has begun shutting down does not
// change its mind, so there is no Undrain.
func (s *Server) Drain() {
	s.draining.Store(true)
}

// Draining reports whether Drain has been called.
func (s *Server) Draining() bool { return s.draining.Load() }

// Shutdown gracefully drains in-flight requests, bounded by ctx.
func (s *Server) Shutdown(ctx context.Context) error {
	return s.httpSrv.Shutdown(ctx)
}
