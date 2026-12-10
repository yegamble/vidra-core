package httpapi

import (
	"net/http"
	"os/exec"
	"strings"

	"github.com/labstack/echo/v5"

	"github.com/vidra/vidra-core/internal/drm"
	"github.com/vidra/vidra-core/internal/mailconfig"
)

// --- GET /api/v1/admin/infrastructure ---
//
// The admin status page answers "is it up". This answers "what is it" — the
// deploy-time shape an operator cannot see from inside the product: which
// storage backend is in force, whether the public origin is really https,
// which optional subsystems are wired, and where their backups come from.
// Without it the only way to check any of that is to SSH to the host and read
// an env file, which is exactly the gap phase-1 item 20 exists to close.
//
// EVERY field here is hand-picked and carries a comment saying why it is safe
// to show. That is deliberate: a struct that mirrors config.Config
// automatically would leak the next secret somebody adds to config. The
// never-list is absolute — no DSN (DATABASE_URL, REDIS_URL,
// PEERTUBE_SOURCE_DATABASE_URL), no S3 access/secret key, no SMTP username or
// password, no JWT_SECRET, no *_KEK, no LIVE_INGEST_SECRET, no
// SEARCH_INTERNAL_SECRET, no IPFS cluster token. A test asserts none of them
// appears in the body.
//
// It reads BOOT CONFIG, never the instance-settings overlay: this page is about
// what the deployment is, and an admin toggle that says "live streaming on"
// while no RTMP ingest exists is the sentence this page has to be able to
// contradict. The runtime toggles live on /admin/config and GET /instance.
//
// The following rows also report runtime settings.
//
//   - ipfs, for an API wired to a reference playback bridge. Its delivery switch
//     controls access to approved generations independently of the pinning worker.
//   - cdn, for its ENABLED half. A CDN has no env spelling of "on" —
//     DELIVERY_CDN_BASE_URL is the wiring and delivery_cdn_enabled is the
//     posture (config.go, phase-4 item 2) — so a boot-config-only reading could
//     report nothing but "off" forever, on an instance actively serving through
//     an edge. That is the lie this page exists to prevent, so the toggle is
//     read. The rule survives where it earns its keep: the CONFIGURED half
//     still comes from boot config, which is what lets the row contradict a
//     toggle switched on with nothing behind it.
//   - object_storage, for its NOTE only. On an s3 install with
//     delivery_presign_enabled off, the API proxies every media byte, and the
//     note's whole message is "this runtime switch exists and is off" — a
//     sentence boot config cannot write about a switch whose state lives in the
//     overlay. Both of the row's COLUMNS stay boot config.
//   - mail, for BOTH halves. Outbound email is configurable from the admin
//     panel (migration 0151), and the stored transport OVERRIDES
//     MAIL_ENABLED/SMTP_* rather than supplementing them — so reading boot
//     config here would report "not configured" on an instance that has been
//     sending mail since the admin saved a transport. That is the page
//     contradicting the product instead of the other way round, which is the
//     opposite of what the rule is for.

// infraServer is the process's own shape: the environment it believes it is in,
// the request deadlines and size caps it enforces, and whether the two
// observability surfaces are mounted. All of it is operational metadata an
// operator sets themselves — nothing here is a credential.
type infraServer struct {
	// Environment is VIDRA_ENV (development|test|production). It decides a
	// dozen fail-secure defaults, so an operator who thinks they deployed
	// production and did not needs to see it in one place.
	Environment string `json:"environment"`
	// Role is VIDRA_ROLE (all|api|worker): boot-baked, and it decides whether
	// this process runs the background workers and whether it serves HTTP. Not
	// a credential — it is topology the operator chose. It is here because a
	// fleet accidentally deployed all-role=api runs ZERO workers (no
	// transcodes, no media GC, no search outbox) and looks identical to a
	// healthy all-in-one install from inside the product; this page's whole job
	// is to be the place that difference shows.
	//
	// It reports the role of the process ANSWERING this request — which is the
	// honest limit of the page: a worker-only process never serves it, so a
	// fleet's worker roles are confirmed by their absence of a listener, not
	// here.
	Role string `json:"role"`
	// RequestTimeoutSeconds / StreamRequestTimeoutSeconds are the per-request
	// deadlines. The stream one applies to uploads and media reads, which are
	// bounded by the client's link speed rather than server work — a slow
	// upload that keeps failing is usually this number, not a bug.
	RequestTimeoutSeconds       int64 `json:"request_timeout_seconds"`
	StreamRequestTimeoutSeconds int64 `json:"stream_request_timeout_seconds"`
	// BodyLimit is HTTP_BODY_LIMIT verbatim (an Echo size string, e.g. "8M"):
	// the point where a request is refused with 413.
	BodyLimit string `json:"body_limit"`
	// UploadMaxBytes is the single-upload cap the resumable upload route
	// enforces, in bytes (0 = no cap): the upload_max_size_bytes setting after
	// the scan-limit clamp, not the boot-time UPLOAD_MAX_SIZE. The most-asked
	// operator question about a rejected upload.
	UploadMaxBytes int64 `json:"upload_max_bytes"`
	// MetricsEnabled reports whether GET /metrics is mounted. It is worth
	// showing precisely because that endpoint has NO authentication of its own:
	// an operator who did not expect it to be on needs to know it is.
	MetricsEnabled bool `json:"metrics_enabled"`
	// TracingEnabled reports whether OpenTelemetry export is on, and
	// TracingProtocol which wire format it uses (grpc | http/protobuf). The
	// exporter ENDPOINT is deliberately absent: it is an internal address, and
	// naming internal hosts in an admin page is free reconnaissance.
	TracingEnabled  bool   `json:"tracing_enabled"`
	TracingProtocol string `json:"tracing_protocol"`
	// DBMaxConns / DBMinConns are this PROCESS's slice of PostgreSQL's
	// server-wide max_connections budget (phase-5 multi-node floor). Read-only
	// here for the same reason the rate limits are read-only on /admin/system:
	// pool sizing is a deploy-time capacity decision, not a runtime knob.
	//
	// They are on this page because the arithmetic that decides whether a second
	// replica fits is not visible from either end otherwise — the database sees
	// connections but not which process owns them, and a replica sees its own
	// pool but not how many replicas exist. DB_MAX_CONNS is the multiplicand an
	// operator needs before scaling, and this is where they read it.
	DBMaxConns int `json:"db_max_conns"`
	DBMinConns int `json:"db_min_conns"`
	// The two churn knobs, in seconds. A pool that retires connections faster
	// than the workload reuses them pays a fresh handshake per burst, which
	// shows up as latency nobody can attribute — so the numbers behind it are
	// worth being able to read without an SSH session.
	DBConnMaxLifetimeSeconds int64 `json:"db_conn_max_lifetime_seconds"`
	DBConnMaxIdleTimeSeconds int64 `json:"db_conn_max_idle_time_seconds"`
	// DrainDelaySeconds is HTTP_DRAIN_DELAY: how long this process keeps serving
	// after SIGTERM, once /readyz has started answering 503, before the listener
	// closes. 0 — the single-node default — is correct when nothing is routing
	// to this process, and is a source of user-visible connection resets on
	// every deploy when a load balancer is. Whether it is set is invisible from
	// inside the product until the resets show up in somebody else's graph.
	DrainDelaySeconds int64 `json:"drain_delay_seconds"`
}

// infraStorage is where media bytes actually live. The bucket's LOCATION is
// operational (an operator has to know which bucket they are filling); the
// credentials that open it are not, and STORAGE_S3_ACCESS_KEY /
// STORAGE_S3_SECRET_KEY are absent from this struct on purpose.
type infraStorage struct {
	// Backend is "local" or "s3".
	Backend string `json:"backend"`
	// LocalRoot is the container path media is written to on the local backend
	// ("" on s3). It is a path inside the api container, not a host secret, and
	// it is what an operator maps to a volume.
	LocalRoot string `json:"local_root"`
	// S3Endpoint/S3Bucket/S3Region identify the object store ("" on local).
	// These are the coordinates an operator already has in their provider
	// console — they identify the bucket, they do not open it.
	S3Endpoint string `json:"s3_endpoint"`
	S3Bucket   string `json:"s3_bucket"`
	S3Region   string `json:"s3_region"`
	// S3UseSSL / S3ForcePathStyle are the two transport switches that most
	// often explain "the bucket is right there and it still will not connect".
	S3UseSSL         bool `json:"s3_use_ssl"`
	S3ForcePathStyle bool `json:"s3_force_path_style"`
	// Disk is the capacity of the filesystem holding LocalRoot. ABSENT — not
	// zeroed — on s3 (the bucket's capacity is the provider's to report) and
	// when the measurement fails: a zero here would render as "0 bytes free",
	// which is the loudest false alarm this page could raise.
	Disk *infraDisk `json:"disk,omitempty"`
}

// infraDisk is the statfs reading for the local media root, taken per request
// (one syscall) so the number is never staler than the page load.
//
// Inside a container statfs reports the filesystem BACKING the mounted volume,
// not the container's writable layer — which is the number that matters, since
// it is that disk which fills and takes Postgres down with it on a single-disk
// host. FreeBytes is what an unprivileged process can still write (Bavail, not
// Bfree), the same definition `vidra doctor` and the transcode scratch guard
// use. Deliberately no verdict or threshold here: the warn/fail tiers live in
// `vidra doctor` and are unexported, and a second copy in the api would be the
// two diagnostics drifting apart that internal/diskspace exists to prevent.
type infraDisk struct {
	TotalBytes int64 `json:"total_bytes"`
	FreeBytes  int64 `json:"free_bytes"`
}

// infraNetworking is how the outside world reaches this instance. Every field
// is already observable from a browser (the origin, whether it is TLS, which
// origins are allowed) except the trusted-proxy list, which is included because
// getting it wrong is invisible and severe: an unnamed public edge makes every
// visitor share one rate-limit bucket, and a WRONGLY named one hands everybody
// behind it the ability to forge a client address.
type infraNetworking struct {
	// PublicBaseURL is the canonical public origin ("" when unset).
	PublicBaseURL string `json:"public_base_url"`
	// HTTPSEffective is PublicOriginIsHTTPS() — the ONE predicate Secure
	// cookies and HSTS both hang off. It can disagree with the origin's scheme
	// only when the origin is unset, which is precisely the case worth showing.
	HTTPSEffective bool `json:"https_effective"`
	// AllowPlainHTTP is the operator's explicit consent to a plain-http
	// production origin (a lab/LAN/air-gapped install). True on a public
	// deployment is a finding, so it is shown rather than inferred.
	AllowPlainHTTP bool `json:"allow_plain_http"`
	// TrustedProxyCIDRs are the EXTRA networks whose X-Forwarded-For is
	// believed, on top of the built-in loopback/private set. Never nil.
	TrustedProxyCIDRs []string `json:"trusted_proxy_cidrs"`
	// CORSAllowedOrigins is the browser-origin allow-list. Never nil.
	CORSAllowedOrigins []string `json:"cors_allowed_origins"`
	// FederationEnabled / ATProtoEnabled / ATProtoLoginEnabled are the three
	// switches that decide whether this instance talks to other networks at
	// all. They belong here rather than in features because they are also
	// answers to "what can reach me": federation opens an inbound ActivityPub
	// inbox, the ATProto pair does not.
	FederationEnabled   bool `json:"federation_enabled"`
	ATProtoEnabled      bool `json:"atproto_enabled"`
	ATProtoLoginEnabled bool `json:"atproto_login_enabled"`
}

// infraBackups is GUIDANCE, not state — and the distinction is the whole design
// of this block.
//
// The api runs in a container that has no view of the deploy directory: the
// backup script writes to ./backups on the HOST, which is not mounted here and
// must not be (mounting the backup directory into the public-facing service is
// how a compromised api deletes the backups). So this endpoint provably cannot
// report when the last dump ran or how big it was. `vidra doctor`, which runs
// on the host beside the files, can — and says so.
//
// What the api CAN do is tell the operator what is supposed to be happening and
// where to look, which is most of the value: the commonest backup failure is
// not a corrupt dump, it is nobody having set one up.
type infraBackups struct {
	// ExternalPostgres is VIDRA_EXTERNAL_POSTGRES: the operator's declaration
	// that the database is somebody else's to snapshot. It flips which advice
	// below applies, and nothing else in the api reads it.
	ExternalPostgres bool `json:"external_postgres"`
	// ScheduleNote, StalenessNote and ArtifactsNote are the documented backup
	// contract in the operator's words: the cadence, the age at which a backup
	// counts as stale, and what a complete backup consists of.
	ScheduleNote  string `json:"schedule_note"`
	StalenessNote string `json:"staleness_note"`
	ArtifactsNote string `json:"artifacts_note"`
	// LiveStateNote names the one tool that can answer "did it actually run".
	LiveStateNote string `json:"live_state_note"`
}

// infraFeature is one optional subsystem's honest state.
//
// Enabled is "the operator turned this on"; Configured is "the deployment
// supplies what it needs to work". The pair exists because they come apart, and
// the gap is the interesting case: WHISPER_ENABLED with no endpoint, ATPROTO
// with no sealing key, MAIL_ENABLED behind a relay nobody set. A single
// boolean would have to pick one of those to lie about.
//
// Note is present when there is something to say — usually "this exists and you
// are not using it", which is the discovery half of the page: an operator
// cannot turn on a feature they never knew shipped.
type infraFeature struct {
	Key        string `json:"key"`
	Enabled    bool   `json:"enabled"`
	Configured bool   `json:"configured"`
	Note       string `json:"note,omitempty"`
}

// infraDelivery is how media bytes leave the deployment when this process is
// not the one serving them. One field today, and the block earns its existence
// by what it is NOT allowed to grow: the purge endpoint template and its token
// (an invalidation API routinely carries the credential in the URL) are never
// reported, which is why the CDN pair cannot ride on the storage block's
// "coordinates, not credentials" rows unexamined.
type infraDelivery struct {
	// CDNBaseURL is DELIVERY_CDN_BASE_URL verbatim. Definitionally public —
	// every viewer's player fetches segments from it — so the only thing
	// hiding it protected was the operator's ability to confirm WHICH edge is
	// wired without an SSH session.
	CDNBaseURL string `json:"cdn_base_url"`
}

// infraLive is the live ingest plane's coordinates, shown for the same reason
// the storage block shows the bucket's: an operator debugging "streams never
// start" needs to see what the deployment actually points at. RTMPURL is
// already handed verbatim to every streamer on stream creation; HLSRoot is a
// container path in the same sensitivity class as storage.local_root. The
// ingest SECRET is on the file-header never-list and stays absent.
type infraLive struct {
	RTMPURL string `json:"rtmp_url"`
	// RTMPSURL is LIVE_RTMPS_URL, absent when RTMPS is not offered.
	RTMPSURL string `json:"rtmps_url,omitempty"`
	HLSRoot  string `json:"hls_root"`
}

// infrastructureResponse is the admin infrastructure document. Delivery and
// Live are ABSENT rather than zeroed when unwired/off — the same doctrine as
// the /admin/system database block: an empty-string coordinate renders as a
// value, and "no CDN" must not look like "a CDN at the empty URL".
type infrastructureResponse struct {
	Server     infraServer     `json:"server"`
	Storage    infraStorage    `json:"storage"`
	Delivery   *infraDelivery  `json:"delivery,omitempty"`
	Live       *infraLive      `json:"live,omitempty"`
	Networking infraNetworking `json:"networking"`
	Backups    infraBackups    `json:"backups"`
	Features   []infraFeature  `json:"features"`
}

// The backup guidance, kept as constants so the copy an operator reads here is
// the same sentence the docs and `vidra doctor` use.
const (
	backupScheduleNote  = "deploy/backup.sh runs nightly at 03:15 local time via the vidra-backup systemd timer (with up to 15 minutes of jitter, so the whole fleet does not dump at once). It keeps 14 daily plus 8 weekly generations."
	backupStalenessNote = "A successful backup older than 26 hours means the schedule stopped. The window is deliberately generous — a daily run plus jitter plus clock drift all fit inside it — so anything past it is a real failure, not a late night."
	backupArtifactsNote = "One run writes TWO artifacts, and a restore needs both: the Postgres dump (vidra-*.dump.gz) and the configuration archive (vidra-config-*.tar.gz — the env file and the generated Caddyfile, which hold JWT_SECRET and the KEKs in plaintext and are therefore written mode 600). MEDIA is not in either one: on the local backend snapshot the media volume on the same cadence, and on object storage rely on the bucket's own versioning or lifecycle rules."
	backupLiveStateNote = "Run `vidra doctor` on the host to see whether the last backup actually ran, how old it is, and whether the timer is even installed. This page cannot answer that: the api container has no view of the deploy directory, and mounting the backups into the public-facing service is how a compromised api deletes them."
	backupExternalNote  = "This instance declares an EXTERNAL Postgres (VIDRA_EXTERNAL_POSTGRES=true), so the stack's own dump does not run — deploy/backup.sh execs pg_dump inside the bundled container and refuses without one. Your provider's automated snapshots are the backup: confirm they are enabled, confirm point-in-time restore, and confirm somebody has actually restored one at least once."
)

// handleInfrastructure returns the deploy-time shape of this instance. Behind
// requireRole(admin). Read-only and always 200: every value is already in memory except the
// local disk reading, whose failure drops that one field rather than the page.
func (s *Server) handleInfrastructure(c *echo.Context) error {
	cfg := s.cfg
	uploadMax := cfg.UploadLimit(s.configuredUploadMaxSizeBytes(), true)

	backups := infraBackups{
		ExternalPostgres: cfg.ExternalPostgres,
		ScheduleNote:     backupScheduleNote,
		StalenessNote:    backupStalenessNote,
		ArtifactsNote:    backupArtifactsNote,
		LiveStateNote:    backupLiveStateNote,
	}
	if cfg.ExternalPostgres {
		backups.ScheduleNote = backupExternalNote
	}

	// Present only when wired: see the response struct's absent-not-zeroed note.
	var deliveryBlock *infraDelivery
	if strings.TrimSpace(cfg.DeliveryCDNBaseURL) != "" {
		deliveryBlock = &infraDelivery{CDNBaseURL: cfg.DeliveryCDNBaseURL}
	}
	// Keyed on the TOGGLE, not the coordinates: enabled with empty coordinates
	// is the dead-stream trap, and the empty strings are the finding.
	var liveBlock *infraLive
	if cfg.LiveEnabled {
		liveBlock = &infraLive{RTMPURL: cfg.LiveRTMPURL, RTMPSURL: cfg.LiveRTMPSURL, HLSRoot: cfg.LiveHLSRoot}
	}

	var disk *infraDisk
	if cfg.StorageBackend == "local" {
		if u, err := s.measureDisk(cfg.StorageLocalRoot); err != nil {
			// Degrade the one field, never the page: a missing mount must not
			// hide the other forty settings an operator opened it to read.
			s.logger.Warn("infrastructure: could not measure local storage", "path", cfg.StorageLocalRoot, "error", err)
		} else {
			// A filesystem over 8 EiB does not exist, so the narrowing is safe.
			disk = &infraDisk{TotalBytes: int64(u.TotalBytes), FreeBytes: int64(u.FreeBytes)} //nolint:gosec // see above.
		}
	}

	return c.JSON(http.StatusOK, infrastructureResponse{
		Server: infraServer{
			Environment:                 cfg.Environment,
			Role:                        cfg.Role.String(),
			RequestTimeoutSeconds:       int64(cfg.HTTPRequestTimeout.Seconds()),
			StreamRequestTimeoutSeconds: int64(cfg.HTTPStreamRequestTimeout.Seconds()),
			BodyLimit:                   cfg.HTTPBodyLimit,
			UploadMaxBytes:              uploadMax,
			MetricsEnabled:              cfg.MetricsEnabled,
			TracingEnabled:              cfg.OTelEnabled,
			TracingProtocol:             cfg.OTelExporterProtocol,
			DBMaxConns:                  cfg.DBMaxConns,
			DBMinConns:                  cfg.DBMinConns,
			DBConnMaxLifetimeSeconds:    int64(cfg.DBConnMaxLifetime.Seconds()),
			DBConnMaxIdleTimeSeconds:    int64(cfg.DBConnMaxIdleTime.Seconds()),
			DrainDelaySeconds:           int64(cfg.HTTPDrainDelay.Seconds()),
		},
		Storage: infraStorage{
			Backend:          cfg.StorageBackend,
			LocalRoot:        cfg.StorageLocalRoot,
			S3Endpoint:       cfg.StorageS3Endpoint,
			S3Bucket:         cfg.StorageS3Bucket,
			S3Region:         cfg.StorageS3Region,
			S3UseSSL:         cfg.StorageS3UseSSL,
			S3ForcePathStyle: cfg.StorageS3ForcePathStyle,
			Disk:             disk,
		},
		Delivery: deliveryBlock,
		Live:     liveBlock,
		Networking: infraNetworking{
			PublicBaseURL:       cfg.PublicBaseURL,
			HTTPSEffective:      cfg.PublicOriginIsHTTPS(),
			AllowPlainHTTP:      cfg.AllowPlainHTTP,
			TrustedProxyCIDRs:   nonNilStrings(cfg.TrustedProxyCIDRs),
			CORSAllowedOrigins:  nonNilStrings(cfg.CORSAllowedOrigins),
			FederationEnabled:   cfg.FederationEnabled,
			ATProtoEnabled:      cfg.ATProtoEnabled,
			ATProtoLoginEnabled: cfg.ATProtoLoginEnabled,
		},
		Backups:  backups,
		Features: s.infraFeatures(),
	})
}

// infraFeatures is the discovery list: every optional subsystem this build
// ships, whether it is on, and whether the deployment gave it what it needs.
//
// It is computed from BOOT FLAGS the api owns, because that is the only honest
// signal available from inside the container — compose profiles, host cron
// entries and the reverse proxy are all invisible here, and a page that guessed
// at them would be confidently wrong. The list is fixed and ordered, so the
// admin UI renders a stable page rather than one that reshuffles per request.
//
// DASH is deliberately ABSENT, and it is the one entry whose absence needs
// defending, because vidra DOES produce DASH: the default cmaf packager writes
// one set of CMAF/fMP4 segments addressed by both an MPEG-DASH manifest and HLS
// playlists (config.TranscodingPackager). It is not a row because it is not an
// optional subsystem — there is no switch, nothing to configure and nothing
// that can be half-wired. Packaging format is a property of each VIDEO, boot-
// baked at the moment its tree was written and recorded on the row, so an
// instance is routinely serving both formats at once and no single (enabled,
// configured) pair could describe it without lying. The honest report of the
// ladder belongs beside the videos, not in a feature list.
//
// (An earlier version of this comment claimed there was no DASH and no CDN at
// all. Both shipped — phase 3 and phase 4 — and the claim outlived them by two
// phases, which is the whole argument for pinning the vocabulary in a test.)
func (s *Server) infraFeatures() []infraFeature {
	cfg := s.cfg
	transcodeCapable := s.transcodesvc != nil && s.transcodesvc.Capable()
	// Read once: the CDN row consults both halves three times between its
	// columns and its note, and a page whose pill and whose sentence disagreed
	// because a toggle flipped between two reads would be worse than either.
	cdnEnabled := s.cdnDeliveryEnabled()
	cdnWired := strings.TrimSpace(cfg.DeliveryCDNBaseURL) != ""
	ipfsPinning := s.ipfsConfigured()
	referenceWired := s.referencePlayback != nil
	// The presign toggle decides the object_storage row's note.
	onS3 := cfg.StorageBackend == "s3"
	presignOn := s.presignedDeliveryEnabled()
	// Hoisted for the same reason as the CDN pair: the drm row's columns and its
	// note read the same two facts, and they must be one read.
	drmEnabled := cfg.DRMProvider != "" && cfg.DRMProvider != drm.ProviderNone
	drmConfigured := strings.TrimSpace(cfg.DRMKeyKEK) != ""
	// Same discipline for url_imports: the column and the note read one fact.
	// "Configured" is the question cmd/api/main.go only WARNS about at boot —
	// is the extractor actually there — so the page can say what the log said.
	urlImportsEnabled := cfg.YtdlpImportEnabled
	urlImportsConfigured := urlImportsEnabled && ytdlpResolvable(cfg.YtdlpPath)

	features := []infraFeature{
		{
			Key: "object_storage",
			// An s3 backend cannot boot without endpoint, bucket and both keys
			// (config validates it), so "in force" and "configured" are the
			// same question here.
			Enabled:    onS3,
			Configured: onS3,
			// The Active state has its own discovery to do — see
			// objectStorageProxyNote.
			Note: objectStorageProxyNote(onS3, presignOn),
		},
		{
			Key: "mail",
			// THE THIRD ROW THAT BREAKS THE BOOT-CONFIG RULE, and for the same
			// underlying reason as cdn and the row below it: a posture whose
			// real spelling is no longer an environment variable. Outbound mail
			// is configurable from the admin panel now (migration 0151), so
			// reading cfg.MailEnabled here would report "not configured" on an
			// instance that has been sending mail happily since the admin saved
			// a transport — the page would be contradicting the product rather
			// than the other way round.
			//
			// Enabled is the live capability: ANY outbound path (a relay, an
			// API provider, or the dev capture seam). Configured is the narrower
			// "a real delivery route is set", which excludes capture.
			Enabled:    s.mailPathConfigured(),
			Configured: s.mailDeliveryConfigured(),
			// Mail is the one feature whose note cannot be written from
			// (enabled, configured) alone — see mailSourceNote. Empty in
			// every ordinary case, which leaves the generic notes in charge.
			Note: mailSourceNote(s.mailSource()),
		},
		{
			Key:        "search",
			Enabled:    s.searchClient != nil,
			Configured: cfg.SearchServiceEnabled(),
		},
		{
			Key:        "federation",
			Enabled:    cfg.FederationEnabled,
			Configured: cfg.FederationEnabled,
		},
		{
			Key:     "atproto",
			Enabled: cfg.ATProtoEnabled,
			// Linked Bluesky app passwords are sealed with a KEK. Without one
			// the feature runs unsealed in development and refuses to boot in
			// production, so the key IS the configured question.
			Configured: cfg.ATProtoKEK() != "",
		},
		{
			Key:     "atproto_login",
			Enabled: cfg.ATProtoLoginEnabled,
			// Identity-only: it keeps no PDS tokens and needs no key, so there
			// is nothing further to configure.
			Configured: cfg.ATProtoLoginEnabled,
		},
		{
			Key: "malware_scan",
			// "Enabled" is the operator's INTENT to ingest at all: an instance
			// that has not opted out means to scan, whether or not it managed
			// to configure a daemon. That is what puts the no-scanner-no-opt-out
			// state in the enabled-but-unconfigured quadrant, where the finding
			// copy lives — under the old shape it read "off, and that's fine"
			// while every upload was being refused.
			Enabled:    !cfg.MalwareScanOptedOut(),
			Configured: strings.TrimSpace(cfg.ClamAVAddr) != "",
		},
		{
			Key:        "captions",
			Enabled:    cfg.WhisperEnabled,
			Configured: strings.TrimSpace(cfg.WhisperEndpoint) != "",
		},
		{
			Key:     "live",
			Enabled: cfg.LiveEnabled,
			// A live plane needs somewhere for the RTMP media server to write
			// HLS segments and a URL to hand streamers. The toggle alone
			// produces streams nobody can publish to.
			Configured: strings.TrimSpace(cfg.LiveHLSRoot) != "" && s.liveIngestConfigured(),
		},
		{
			Key:        "ipfs",
			Enabled:    ipfsPinning || (referenceWired && s.ipfsDeliverySettingOn()),
			Configured: ipfsPinning || referenceWired,
		},
		{
			Key: "cdn",
			// One of the two overlay-reading rows — see the file header.
			// delivery_cdn_enabled is the operator's switch
			// (default off, read per request so an incident can turn the edge
			// off without a restart); DELIVERY_CDN_BASE_URL is the wiring that
			// makes a CDN source exist at all. Neither alone serves a byte from
			// an edge, which is exactly the pair this column shape is for.
			Enabled:    cdnEnabled,
			Configured: cdnWired,
			// The wired-but-off quadrant is the SHIPPED posture immediately
			// after configuring a CDN, not a mistake — see cdnWiredButOffNote.
			Note: cdnWiredButOffNote(cdnEnabled, cdnWired),
		},
		{
			Key: "drm",
			// DRM_PROVIDER is a CLOSED set validated at boot, so anything that
			// is not the default is a provider this build knows. Configured is
			// the PRESENCE of DRM_KEY_KEK and never its value: it seals content
			// keys at rest and has no fallback to any other KEK, so it is a
			// secret of its own trust domain (config.go, validateDRM).
			Enabled:    drmEnabled,
			Configured: drmConfigured,
			// The ACTIVE quadrant is the one the generic notes leave silent, and
			// for the test provider that silence is the dishonest case — see
			// drmTestProviderNote.
			Note: drmTestProviderNote(drmEnabled, drmConfigured, cfg.DRMProvider),
		},
		{
			Key:        "tracing",
			Enabled:    cfg.OTelEnabled,
			Configured: strings.TrimSpace(cfg.OTelExporterEndpoint) != "",
		},
		{
			Key:        "metrics",
			Enabled:    cfg.MetricsEnabled,
			Configured: cfg.MetricsEnabled,
		},
		{
			Key:     "vp9_alternates",
			Enabled: cfg.TranscodingVP9Enabled,
			// VP9 alternates are produced by the HLS pipeline, so they need the
			// same ffmpeg the ladder does.
			Configured: transcodeCapable,
		},
		{
			Key: "url_imports",
			// BOOT config on purpose, not the overlay. import_http_enabled and
			// channel_sync_enabled (runtime settings) can only PAUSE a path
			// the boot wired: the yt-dlp resolver and the channel-sync worker
			// both hang off YTDLP_IMPORT_ENABLED, so with it off an admin can
			// save either toggle "on" and nothing happens. This row is the
			// one place the page can contradict those switches.
			Enabled: urlImportsEnabled,
			// A wired resolver whose binary is missing still enqueues jobs and
			// fails each one (main.go only logs a warning), so "usable" is the
			// binary resolving, not merely the flag.
			Configured: urlImportsConfigured,
		},
	}

	// The notes are attached separately so the table above stays a table: what
	// each feature IS, then what to say about it. An entry that already carries
	// a note said something only it could say, and keeps it.
	for i := range features {
		if features[i].Note != "" {
			continue
		}
		features[i].Note = infraFeatureNote(features[i])
	}
	return features
}

// ytdlpResolvable reports whether the configured yt-dlp executable can be
// found, the same lookup cmd/api/main.go does at wiring time. It reports only a
// boolean: the path is operator config and stays out of the response.
func ytdlpResolvable(path string) bool {
	path = strings.TrimSpace(path)
	if path == "" {
		return false
	}
	_, err := exec.LookPath(path)
	return err == nil
}

// mailSourceNote covers the two quadrants the generic notes get wrong, both of
// which are a consequence of mail having THREE possible origins rather than one
// environment variable.
//
// The dev capture seam is a real outbound path — it is how the local and e2e
// stacks "send" — so enabled is true while nothing is delivered. That lands in
// the enabled-but-unconfigured slot, whose generic note reads "MAIL_ENABLED is
// set but the relay is not fully configured": both halves wrong. Reporting
// enabled=false instead would be the other lie, since messages really are being
// handled.
//
// A DATABASE-configured transport is the mirror image: enabled and configured
// are both true while MAIL_ENABLED may well be unset, and an operator reading
// this page to find out where their mail goes needs to be told it is the panel,
// not the env file they are about to edit.
//
// Every other case returns "" — an environment relay that is half-configured is
// a genuinely incomplete relay and the generic misconfigured note is exactly
// right for it.
func mailSourceNote(source string) string {
	switch source {
	case mailconfig.SourceDevCapture:
		return "Mail is CAPTURED, not delivered: this deployment runs the development mail seam, so password resets and verification links are held in memory for the local test harness and never leave the process. That is correct for a developer machine and wrong everywhere else — configure a transport on the admin email page (or set MAIL_ENABLED=true with SMTP_HOST, SMTP_PORT and SMTP_FROM) before anybody outside it relies on email."
	case mailconfig.SourceDatabase:
		return "Mail is configured from the ADMIN PANEL, not this deployment's environment: the transport, sender and credential are stored in the database and take effect without a restart, and they override MAIL_ENABLED/SMTP_* whatever those say. Change them on the admin email configuration page; editing the env file will not move them."
	}
	return ""
}

// mailSource is the live origin of the active mail path — database, environment,
// dev capture or none. It is one read of the mail-configuration service, with a
// fallback to the boot config for a deployment (or a test) that wires none.
func (s *Server) mailSource() string {
	if s.mailconfigsvc != nil {
		return s.mailconfigsvc.Source()
	}
	switch {
	case s.contactMailer != nil && !s.cfg.MailEnabled:
		return mailconfig.SourceDevCapture
	case s.contactMailer != nil:
		return mailconfig.SourceEnvironment
	}
	return mailconfig.SourceNone
}

// mailDeliveryConfigured is "a real delivery route is STORED", as opposed to
// mailPathConfigured's "something will handle a message". The two differ on
// exactly one deployment shape: dev capture, which handles messages and
// delivers none.
//
// It asks about storage rather than about the ACTIVE source on purpose. On a
// developer machine with both a saved transport and the capture seam on, the
// active source is capture, and answering "no delivery route is configured"
// would be false — the operator has one, it is simply not in use here.
func (s *Server) mailDeliveryConfigured() bool {
	if s.mailconfigsvc != nil {
		st := s.mailconfigsvc.Status()
		return st.Config != nil || st.Environment.Configured
	}
	return s.cfg.MailEnabled && strings.TrimSpace(s.cfg.SMTPHost) != "" && strings.TrimSpace(s.cfg.SMTPFrom) != ""
}

// cdnWiredButOffNote covers the CDN's own wrong quadrant: configured, not
// enabled.
//
// For every other feature "off" means "you have not set it up", and the generic
// discovery note names the variable to set. For a CDN that variable is already
// set — the operator did the deploy-time half and stopped at the runtime
// switch, which is the SHIPPED sequence, not a mistake: wiring a CDN
// deliberately does not turn it on, and the boot log says so in as many words.
// Telling that operator to set DELIVERY_CDN_BASE_URL is advice they already
// took, which is how a page loses the reader it needs on the row below.
//
// Returns "" in the other three quadrants, where the generic notes are right.
func cdnWiredButOffNote(enabled, configured bool) string {
	if enabled || !configured {
		return ""
	}
	return "A CDN is WIRED BUT NOT IN USE: DELIVERY_CDN_BASE_URL points at an edge and the delivery_cdn_enabled setting is off, so every byte is still served by this instance. That is the deliberate shipped sequence — configuring an edge never starts using it, because nothing here can verify that the base URL actually fronts these object keys. Turn on delivery_cdn_enabled (Advanced → delivery) when you are ready; only public, published, uncredentialed media is ever handed to an edge, and switching it back off takes effect on the next request without a restart."
}

// objectStorageProxyNote covers object storage's quiet quadrant: on and
// complete, which for every other feature means there is nothing left to say.
// Here the success pill hides a scaling fact: with delivery_presign_enabled off
// (the shipped default), every media byte an s3 install serves streams THROUGH
// the api process, so viewer bandwidth is api bandwidth — and nothing in the
// product tells a scaling operator the switch exists. The feature vocabulary
// has no presign row (direct delivery is a posture of this feature, not a
// subsystem), so the discovery half of the page's job lands on this note.
//
// The CORS sentence is not decoration: flipping the switch without the
// bucket's CORS allowing this site's origin turns a bandwidth problem into an
// every-request playback failure, which is a strictly worse Tuesday.
//
// Returns "" off s3 (nothing is proxied that could be redirected — local
// storage cannot presign) and with presign on (the advice is already taken —
// the reader-losing failure cdnWiredButOffNote documents).
func objectStorageProxyNote(onS3, presignOn bool) string {
	if !onS3 || presignOn {
		return ""
	}
	return "Media bytes are proxied through the API: the bucket stores them, but every viewer's request streams through this process, so viewer bandwidth is this instance's bandwidth. Direct object delivery (the delivery_presign_enabled setting, Advanced page) can redirect public media requests straight to the bucket — the bucket's CORS policy must allow this site's origin first."
}

// drmTestProviderNote covers DRM's wrong quadrant: enabled AND configured.
//
// For every other feature that quadrant is the success case and rightly says
// nothing. For DRM it is the one state the page must not stay quiet about,
// because the only shipping provider is test-grade: a green "Active — DRM
// content protection" pill with no caveat is a sentence an operator repeats to
// somebody else (a rights holder, usually), and it would be false twice over —
// the key is handed to every authorised viewer in the clear, and no media byte
// is encrypted anyway.
//
// The gate is the PROVIDER CONSTANT, not "any provider": a future real provider
// must never inherit the test warning, and matching on drm.ProviderClearKeyTest
// is what guarantees the note dies with the provider it describes. Keep the
// sentence in step with the boot-log warning in cmd/api (the "drm provider
// enabled" warn) — they are the same message in two places an operator reads at
// different times.
func drmTestProviderNote(enabled, configured bool, provider string) string {
	if !enabled || !configured || provider != drm.ProviderClearKeyTest {
		return ""
	}
	return "DRM is running the ClearKey TEST provider: the license path is live end to end, but it hands the content key to any authorised viewer in the clear over TLS, and no media is encrypted yet (the packaging step that would mint content keys has not landed). Treat this as a license-path proving rig, not content protection."
}

// infraFeatureNote is the operator-facing sentence for one feature: what the
// gap is and what closing it would buy. A fully-configured, switched-on feature
// gets no note — the success pill already says everything.
func infraFeatureNote(f infraFeature) string {
	switch {
	case f.Key == "ipfs" && f.Configured && !f.Enabled:
		return "The reference playback bridge is configured. Turn on delivery_ipfs_enabled to offer approved videos through IPFS."
	case f.Enabled && f.Configured:
		return ""
	case f.Enabled && !f.Configured:
		// The dangerous half: the switch says yes and the dependency is
		// missing, so the feature is on paper only.
		return infraFeatureMisconfiguredNotes[f.Key]
	default:
		return infraFeatureOffNotes[f.Key]
	}
}

// infraFeatureOffNotes is the discovery copy: "this ships, you are not using
// it, here is what it would do". Every entry names the variable to set, because
// a note an operator cannot act on is decoration.
var infraFeatureOffNotes = map[string]string{
	"object_storage": "Media is stored on the api container's filesystem, which is bounded by the host's disk and does not survive re-creating the volume. Connect object storage (STORAGE_BACKEND=s3 plus endpoint, bucket and keys) before the library outgrows the disk.",
	"mail":           "This deployment cannot send email, so password resets, address verification and operator alerts are silently dropped. Set MAIL_ENABLED=true with SMTP_HOST, SMTP_PORT and SMTP_FROM.",
	"search":         "Search falls back to a local database query: it works, but there is no ranking, no typo tolerance and no cross-instance results. Run the vidra-search service and point SEARCH_SERVICE_URL at it.",
	"federation":     "This instance is not on the fediverse: nobody on Mastodon or PeerTube can follow its channels, and its videos do not appear on other instances. Set FEDERATION_ENABLED=true with PUBLIC_BASE_URL and FEDERATION_KEY_KEK.",
	"atproto":        "Creators cannot cross-post to Bluesky. Set ATPROTO_ENABLED=true (and ATPROTO_KEY_KEK, which seals their linked app passwords at rest).",
	"atproto_login":  "Visitors cannot sign in with a Bluesky or other atproto account. Set ATPROTO_LOGIN_ENABLED=true — it is identity-only and needs no key.",
	"malware_scan":   "This instance runs with MALWARE_SCAN_MODE=disabled, so every user-supplied file — uploads, imports, posters, avatars, banners, playlist covers, caption tracks and account archives — is stored without being scanned. Point CLAMAV_ADDR at a ClamAV daemon and drop the disabled mode to scan everything before it goes live.",
	"captions":       "Videos get no automatic captions, so they are unsearchable by spoken content and inaccessible to viewers who need subtitles. Run a Whisper-compatible service and set WHISPER_ENABLED=true with WHISPER_ENDPOINT.",
	"live":           "Live streaming is off. Turning it on needs an RTMP media server as well as the toggle: LIVE_RTMP_URL for streamers to publish to and LIVE_HLS_ROOT for the segments it writes.",
	"ipfs":           "Media is served only from this instance's storage. Enabling the IPFS mirror (IPFS_ENABLED with IPFS_API_URL and IPFS_GATEWAY_URL) replicates public media to a content-addressed network so it survives this server.",
	"tracing":        "There are no distributed traces, so a slow request can only be investigated from logs. Set OTEL_ENABLED=true with OTEL_EXPORTER_OTLP_ENDPOINT to export spans to a collector.",
	"metrics":        "No Prometheus metrics are exposed. METRICS_ENABLED=true mounts GET /metrics — note that endpoint has NO authentication of its own, so the reverse proxy must block it before you expose this instance publicly.",
	"vp9_alternates": "Only H.264 is produced. TRANSCODING_VP9_ENABLED=true additionally emits a VP9/WebM download alternate, which is smaller at the same quality but costs a second encode of every upload.",
	"cdn":            "Every media byte is served by this instance, so viewer bandwidth is your bandwidth and a distant viewer's segments cross the whole network on each request. Point DELIVERY_CDN_BASE_URL at a CDN whose origin is the media bucket — the edge URL is that base plus the object key, so the origin must be KEY-addressed (the bucket, or a server rooted at the media directory) and NOT this API, which addresses media by route and would 404 every request. Then turn on the delivery_cdn_enabled setting to start using it.",
	"url_imports":    "Importing a video from a URL (YouTube and other platforms) and channel auto-sync are not available: both need the yt-dlp resolver, which exists only when YTDLP_IMPORT_ENABLED=true is set at boot (and yt-dlp is installed). Until then the import_http_enabled and channel_sync_enabled settings save but have no effect.",
	"drm":            "Media is served unencrypted, which is the right default: encryption costs a packaging pass and locks playback to browsers with a working CDM. The only provider this build ships is DRM_PROVIDER=clearkey-test, a TEST key system that hands the content key to any authorised viewer in the clear over TLS — it exists to prove the license path end to end, not to protect anything, and it encrypts nothing yet (the packaging step that would mint content keys has not landed). Do not read it as content protection.",
}

// infraFeatureMisconfiguredNotes is the other half: the switch is on and the
// dependency is not there, so the feature is quietly inert. These are findings,
// not suggestions.
//
// There is deliberately no "mail" entry. config refuses to BOOT with
// MAIL_ENABLED and an incomplete relay (SMTP_HOST and SMTP_FROM are both
// required), so a running instance can only be enabled-but-unconfigured for
// mail via the dev capture seam — which mailDevCaptureNote owns. A note here
// for a state that cannot exist would be copy nobody ever reads and nobody ever
// checks, which is how it becomes wrong.
//
// There is no "drm" entry for the same reason: validateDRM refuses to boot with
// a provider and no DRM_KEY_KEK, because a content key that was never sealed is
// a content key stored in plaintext. The quadrant is unreachable on a running
// instance, so the row's two columns can only agree.
var infraFeatureMisconfiguredNotes = map[string]string{
	"search":         "A search client is wired but SEARCH_SERVICE_URL is empty, so every query is falling back to the local database.",
	"atproto":        "ATPROTO_ENABLED is set with no ATPROTO_KEY_KEK or FEDERATION_KEY_KEK, so linked Bluesky app passwords would be stored unsealed. Production refuses to boot in this state; fix it before promoting this instance.",
	"malware_scan":   "No malware scanner is configured and MALWARE_SCAN_MODE is not 'disabled', so EVERY upload, import and image upload is being refused with 503 scanner_not_configured. Set CLAMAV_ADDR, or set MALWARE_SCAN_MODE=disabled to ingest unscanned on purpose.",
	"captions":       "WHISPER_ENABLED is set with no WHISPER_ENDPOINT, so caption requests answer 503.",
	"live":           "Live streaming is on but the ingest plane is incomplete: LIVE_RTMP_URL tells streamers where to publish and LIVE_HLS_ROOT is where the media server writes segments. Without both, streams can be created and never started.",
	"tracing":        "OTEL_ENABLED is set with no OTEL_EXPORTER_OTLP_ENDPOINT, so spans are produced and discarded.",
	"cdn":            "The delivery_cdn_enabled setting is on and DELIVERY_CDN_BASE_URL is empty, so no CDN source exists and every byte is still served by this instance. The toggle is the runtime half of the pair; the base URL is the deploy-time half and needs a restart to take effect.",
	"url_imports":    "YTDLP_IMPORT_ENABLED is set but the yt-dlp executable named by YTDLP_PATH cannot be found, so URL imports and channel auto-sync enqueue and then fail every job. Install yt-dlp in the api image or point YTDLP_PATH at it.",
	"vp9_alternates": "VP9 alternates are enabled but the transcoding pipeline is not available (ffmpeg/ffprobe missing, or TRANSCODING_ENABLED is off), so no alternate is ever produced.",
}

// nonNilStrings returns a slice that marshals as [] rather than null, so a
// client never has to distinguish "no entries" from "field missing".
func nonNilStrings(in []string) []string {
	if in == nil {
		return []string{}
	}
	return in
}
