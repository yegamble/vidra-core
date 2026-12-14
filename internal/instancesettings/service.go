// Package instancesettings implements the DB-backed dynamic instance-settings
// overlay (fix_plan P10 admin instance configuration + feature toggles).
//
// A defined MUTABLE subset of instance settings — the instance name/description
// and legal-contact metadata, the registration gates, the upload-quarantine
// gate, and the uploads/imports/live/comments/downloads feature toggles — can be changed
// at runtime by an admin and takes effect without a restart. Every other
// setting (the database DSN, the KEKs, the JWT signing secret, the storage
// backend) is boot-time-only and STAYS in config: those are either unsafe to
// change without a restart or are secrets that must never live in a queryable
// table.
//
// The service loads every override row from instance_settings at boot and
// caches them in memory. A typed accessor per key returns the DB override or
// the config default (supplied at construction via Defaults). A write validates
// the incoming values per key, persists them, and invalidates + reloads the
// cache so subsequent reads see the change. The overlay is read on the hot path
// (the GET /instance document and the upload/import/live/comment/registration
// gates), so reads are lock-guarded map lookups with no per-request DB round
// trip.
package instancesettings

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/vidra/vidra-core/internal/branding"
	"github.com/vidra/vidra-core/internal/media"
	"github.com/vidra/vidra-core/internal/store/sqlcgen"
	"github.com/vidra/vidra-core/internal/video"
)

// Setting keys. These are the stable, snake_case identifiers stored in the
// instance_settings.key column and accepted by PATCH /admin/instance-settings.
const (
	KeyInstanceName        = "instance_name"
	KeyInstanceDescription = "instance_description"
	KeyTermsURL            = "terms_url"
	KeyPrivacyURL          = "privacy_url"
	// KeyTermsVersion / KeyPrivacyVersion are the operator's labels for the
	// documents behind terms_url / privacy_url ("2026-11-12", "v3"). A signup
	// records the label it accepted, so changing the document means changing
	// the label. Typed by the operator; never derived from the page.
	KeyTermsVersion                = "terms_version"
	KeyPrivacyVersion              = "privacy_version"
	KeyContactEmail                = "contact_email"
	KeyRegistrationEnabled         = "registration_enabled"
	KeyRegistrationRequireApproval = "registration_require_approval"
	KeyQuarantineNewUploads        = "quarantine_new_uploads"
	KeyUploadsEnabled              = "uploads_enabled"
	KeyImportsEnabled              = "imports_enabled"
	KeyLiveEnabled                 = "live_enabled"
	KeyCommentsEnabled             = "comments_enabled"
	KeyDownloadsEnabled            = "downloads_enabled"
	// The two audience switches under downloads_enabled. Both default ON so an
	// instance upgrading past this change keeps serving exactly who it served.
	KeyDownloadsAnonymousEnabled = "downloads_anonymous_enabled"
	KeyDownloadsUsersEnabled     = "downloads_users_enabled"

	// Direct messaging (1:1 DMs) and its end-to-end-encrypted variant. Both
	// default ON — the shipped behaviour — so an instance upgrading past this
	// change sees no difference. They exist because an operator running a small
	// community, or one in a jurisdiction where hosting unmoderatable encrypted
	// messaging is a liability, previously had no off switch short of forking:
	// DMs carry file attachments and link previews, and the encrypted variant is
	// ciphertext the operator cannot moderate by construction.
	// messaging_enabled is the MASTER switch — the E2EE device directory and
	// envelope store exist only to serve conversations, so turning messaging off
	// turns E2EE off with it (the nesting is applied at the gates, not here, so
	// the operator's own E2EE choice survives a messaging off/on cycle).
	KeyMessagingEnabled     = "messaging_enabled"
	KeyMessagingE2EEEnabled = "messaging_e2ee_enabled"

	// Platform-information keys (spec instance-platform-info). All are pure
	// key-value overlay rows with HARDCODED defaults (no config/env backing):
	// zero values, except default_language ("en") and sensitive_content_policy
	// ("hide"). The markdown keys store/serve raw markdown text.
	KeyInstanceShortDescription = "instance_short_description"
	KeyServerCountry            = "server_country"
	KeySupportText              = "support_text"
	KeyWebsiteLink              = "website_link"
	KeyMastodonLink             = "mastodon_link"
	KeyXLink                    = "x_link"
	KeyBlueskyLink              = "bluesky_link"
	KeyTerms                    = "terms" // markdown body; distinct from terms_url
	KeyCodeOfConduct            = "code_of_conduct"
	KeyModerationInfo           = "moderation_info"
	KeyAdministratorInfo        = "administrator_info"
	KeyCreationReason           = "creation_reason"
	KeyMaintenanceLifetime      = "maintenance_lifetime"
	KeyBusinessModel            = "business_model"
	KeyHardwareInfo             = "hardware_info"
	KeyDefaultLanguage          = "default_language"
	KeyContactFormEnabled       = "contact_form_enabled"
	KeyReportEmailAlertsEnabled = "report_email_alerts_enabled"
	KeyInstanceIsSensitive      = "instance_is_sensitive"
	KeySensitiveContentPolicy   = "sensitive_content_policy"
	// KeySensitiveAnonymousAccess decides whether a visitor WITHOUT an account
	// may open a video flagged sensitive: "open" (the default; today's
	// behaviour) or "sign_in" (every read of such a video — metadata and bytes —
	// answers 401 sign_in_required to them). A sign-in wall, not age
	// verification: it proves an account, not an age.
	KeySensitiveAnonymousAccess = "sensitive_anonymous_access"
	// KeyAgeGateEnabled asks a visitor WITHOUT an account to confirm they are
	// at least registration_minimum_age before the frontend shows any page or
	// embed. Self-declared and enforced in the browser: it refuses no API or
	// media request, so it is not age verification. Effective only while a
	// minimum age is set; the admin PATCH refuses a batch that would leave it
	// on without one.
	KeyAgeGateEnabled     = "age_gate_enabled"
	KeyInstanceCategories = "instance_categories"
	// KeyInstanceCustomCategories REPLACES the built-in video category taxonomy
	// when it is non-empty. Entries are "<numeric id>:<label>".
	//
	// The built-in list exists because its ids match PeerTube's, which is what
	// makes an import carry a video's category across unchanged. But a PeerTube
	// instance can replace that taxonomy wholesale — peertube-plugin-categories
	// does exactly that, deleting the stock entries and adding its own at higher
	// ids — and an instance that has done so imports videos whose category ids
	// mean nothing here. Every one of them fails validation and the taxonomy is
	// silently lost, which is the opposite of import compatibility.
	//
	// Replace rather than extend, deliberately: an instance that has defined its
	// own categories does not want the stock eighteen offered alongside them, and
	// "add" plus "delete" is the shape the ecosystem already uses.
	KeyInstanceCustomCategories = "instance_custom_categories"
	KeyModeratorLanguages       = "moderator_languages"

	// Operational-limit keys (config-parity slice). Group-A overlays on already
	// enforced env knobs: each default comes from config and each value is read
	// on the request/job hot path, so an admin can retune caps without a restart.
	KeyDefaultUserQuotaBytes          = "default_user_quota_bytes"
	KeyUploadMaxSizeBytes             = "upload_max_size_bytes"
	KeyUploadMaxActiveSessionsPerUser = "upload_max_active_sessions_per_user"
	KeyImportMaxHeight                = "import_max_height"

	// Core-config-surface keys (config-parity W1). Registered NOW with their
	// kinds/defaults/validators so GET /instance can expose effective values;
	// ENFORCEMENT/consumption lands in later waves (W3 broadcast banner, W4
	// branding/social, W5 browse/landing/player defaults, W6 customization +
	// email, W9 publish defaults). All are pure overlay rows with HARDCODED
	// defaults — no config/env backing by design.
	KeyBroadcastEnabled     = "broadcast_enabled"
	KeyBroadcastMessage     = "broadcast_message" // markdown body (short; document-scale content lives in instance_documents)
	KeyBroadcastLevel       = "broadcast_level"
	KeyBroadcastDismissable = "broadcast_dismissable"

	// Public GA4 browser configuration, disabled unless explicitly configured.
	KeyAnalyticsGoogleEnabled       = "analytics_google_enabled"
	KeyAnalyticsGoogleMeasurementID = "analytics_google_measurement_id"
	// Default true: visitors are asked before GA4 loads. false lets the
	// frontend treat analytics as granted without a banner.
	KeyAnalyticsGoogleConsentRequired = "analytics_google_consent_required"

	// Public browser advertising configuration; the server never fetches these URLs.
	KeyPlayerVASTEnabled                   = "player_vast_enabled"
	KeyPlayerVASTTagURL                    = "player_vast_tag_url"
	KeyPlayerVASTMidrollTagURL             = "player_vast_midroll_tag_url"
	KeyPlayerVASTMidrollOffsetSeconds      = "player_vast_midroll_offset_seconds"
	KeyPlayerVASTPostrollTagURL            = "player_vast_postroll_tag_url"
	KeyPlayerVASTPrerollEnabled            = "player_vast_preroll_enabled"
	KeyPlayerVASTMidrollEnabled            = "player_vast_midroll_enabled"
	KeyPlayerVASTPostrollEnabled           = "player_vast_postroll_enabled"
	KeyPlayerVASTMidrollMinDurationSeconds = "player_vast_midroll_min_duration_seconds"
	KeyPlayerVASTCooldownSeconds           = "player_vast_cooldown_seconds"
	KeyPlayerVASTEmbedEnabled              = "player_vast_embed_enabled"
	KeyPlayerVASTControls                  = "player_vast_controls"
	KeyPlayerVASTSkipAfterSeconds          = "player_vast_skip_after_seconds"
	KeyPlayerVASTMidrollOffsetPercent      = "player_vast_midroll_offset_percent"
	KeyPlayerVASTMidrollIntervalSeconds    = "player_vast_midroll_interval_seconds"
	KeyPlayerVASTSkipCountdown             = "player_vast_skip_countdown"
	KeyPlayerVASTSkipLabel                 = "player_vast_skip_label"
	KeyPlayerVASTRemainingMessage          = "player_vast_remaining_message"

	// Featured-banner keys (home-featured-banner). An admin-controlled YouTube-
	// masthead-style slot on the homepage: a toggle, one picked LOCAL video, and
	// presentation overrides. All pure overlay rows with HARDCODED defaults (no
	// config/env backing). The frontend fetches the picked video server-side and
	// renders the banner only when featured_enabled AND the video resolves
	// public+published (fail-safe: silently absent otherwise). Deferred v2 knobs
	// (schedule, targeting, custom image/CTA URL, autoplay, carousel, analytics)
	// are deliberately NOT registered.
	KeyFeaturedEnabled     = "featured_enabled"
	KeyFeaturedVideoID     = "featured_video_id" // empty = no pick; else a video UUID
	KeyFeaturedTitle       = "featured_title"    // override; empty = use the video's title
	KeyFeaturedDescription = "featured_description"
	KeyFeaturedCTALabel    = "featured_cta_label"
	KeyFeaturedLabel       = "featured_label" // featured|sponsored

	KeyDefaultFeedSort  = "default_feed_sort"
	KeyDefaultFeedScope = "default_feed_scope"
	// KeyBrowseScrollMode: how a browse list advances past its first page —
	// "button" (an explicit Load more / pager, the shipped behaviour) or "auto"
	// (infinite scroll). Operator-level because it is an accessibility and
	// data-usage decision, not a per-render one.
	KeyBrowseScrollMode                 = "browse_scroll_mode"
	KeyDefaultLandingPage               = "default_landing_page"
	KeyDefaultTheme                     = "default_theme"
	KeyDefaultPlayerAutoplay            = "default_player_autoplay"
	KeyMiniaturePreferAuthorDisplayName = "miniature_prefer_author_display_name"

	KeyDefaultVideoPrivacy    = "default_video_privacy"
	KeyDefaultVideoLicence    = "default_video_licence" // 0 = no default licence (mirrors PeerTube null)
	KeyDefaultCommentPolicy   = "default_comment_policy"
	KeyDefaultDownloadEnabled = "default_download_enabled"

	KeyThemePrimaryColor         = "theme_primary_color" // "#rrggbb" or "" (no override)
	KeySocialMetaTwitterUsername = "social_meta_twitter_username"
	KeyHeaderHideInstanceName    = "header_hide_instance_name"
	// KeyBrandingHideSoftwareName white-labels the instance: it hides the
	// software's name (branding.SoftwareName) and every "Powered by"
	// attribution on PUBLIC and SIGNED-IN surfaces, so an operator can present
	// the deployment as their own product rather than as somebody else's
	// software they happen to run. That includes the public documents that
	// describe the build — GET /version, the GET /instance software block and
	// NodeInfo stop naming it too (httpapi.publicBuildIdentity). What stays is
	// protocol: the vidra_* cookies, the X-Vidra-* headers, the JWT iss/aud
	// defaults (renaming them breaks live sessions and clients), and /schemaz,
	// which is read on loopback and not published by the edge. Default FALSE
	// because that is what every existing instance already does: an upgrade
	// past this key changes nothing until an admin asks for it.
	KeyBrandingHideSoftwareName = "branding_hide_software_name"
	KeyEmailSubjectPrefix       = "email_subject_prefix" // supports {instance_name} substitution at the mail seam (W6)
	KeyEmailBodySignature       = "email_body_signature"

	// Shipped-feature toggle batch (config-parity W8): runtime knobs over
	// features that already exist, applied through provider-func seams (or
	// handler gates) so an admin can flip them without a restart. Boot
	// capabilities stay env-only (yt-dlp binary/proxy, WHISPER_ENDPOINT): a runtime toggle can never conjure a dependency
	// the deployment lacks — the effective value is settingAND(boot).
	KeyImportHTTPEnabled               = "import_http_enabled"                 // yt-dlp platform-URL import path; imports_enabled stays the master
	KeyChannelSyncEnabled              = "channel_sync_enabled"                // channel auto-sync create + ticker pickup
	KeyChannelSyncMaxPerUser           = "channel_sync_max_per_user"           // 0 = unlimited
	KeyChannelSyncIntervalMinutes      = "channel_sync_interval_minutes"       // re-list cadence, 5..10080
	KeyChannelSyncBatch                = "channel_sync_batch"                  // newest uploads imported per sync pass, 1..100
	KeyChannelSyncCooldownMinutes      = "channel_sync_cooldown_minutes"       // minimum spacing between manual sync-now triggers, 1..1440
	KeyChannelSyncBackoffMaxHours      = "channel_sync_backoff_max_hours"      // cap on the failure backoff of a failing sync, 1..720
	KeyLiveRecordingRetentionHours     = "live_recording_retention_hours"      // session-recording retention; 0 = delete on replay publish, else sweep past N hours
	KeyAuditLogRetentionDays           = "audit_log_retention_days"            // audit-trail retention FLOOR-bounded: >= AUDIT_LOG_RETENTION, 0 = forever
	KeyStoryboardsEnabled              = "storyboards_enabled"                 // seek-preview sprite generation at publish
	KeyVideoCardPreviewsEnabled        = "video_card_previews_enabled"         // master gate for signed-in users' hover-preview preference
	KeyVideoCardPreviewsDefaultEnabled = "video_card_previews_default_enabled" // inherited preference until a user explicitly chooses
	KeyTranscriptionEnabled            = "transcription_enabled"               // Whisper auto-captions; effective only with WHISPER_ENDPOINT
	KeyAutoTranscribeNewUploads        = "auto_transcribe_new_uploads"         // Whisper-caption every newly published video; needs transcription_enabled
	KeyUserImportEnabled               = "user_import_enabled"                 // POST /me/import
	KeyUserExportEnabled               = "user_export_enabled"                 // POST /me/export
	KeyUserExportExpirationHours       = "user_export_expiration_hours"        // 0 = archives never expire
	KeyUserExportMaxQuotaBytes         = "user_export_max_quota_bytes"         // refuse export gen above this usage; 0 = unlimited
	KeyMaxChannelsPerUser              = "max_channels_per_user"               // 0 = unlimited

	// VOD transcoding runtime knobs & worker pools (config-parity W10). Every
	// key is read through a provider-func seam at job/request time — never at
	// worker construction (the boot-baked-worker gotcha) — so changes apply
	// without a restart. transcoding_enabled gates job enqueue AND worker
	// pickup; the boot capability (ffmpeg/ffprobe on PATH) stays env-side and
	// is ANDed in at the seams.
	KeyTranscodingEnabled            = "transcoding_enabled"             // default from TRANSCODING_ENABLED
	KeyTranscodingResolutions        = "transcoding_resolutions"         // ladder rung heights (canonical set; no 0p audio-only rung in v1)
	KeyTranscodingMaxFPS             = "transcoding_max_fps"             // 0 = no cap, else 24..240 (applied only when the source rate exceeds it)
	KeyTranscodingThreads            = "transcoding_threads"             // 0 = ffmpeg default, else 1..64 (per-job -threads)
	KeyTranscodingConcurrency        = "transcoding_concurrency"         // parallel transcode jobs per tick, 1..16
	KeyImportJobsConcurrency         = "import_jobs_concurrency"         // parallel URL-import jobs per tick, 1..16
	KeyTranscodingOriginalResolution = "transcoding_original_resolution" // extra HLS rung at source size above the ladder max
	// Upload container policy (rides the transcoding wave; PT groups it under
	// transcoding too). Default ON — vidra's shipped allow-list already
	// included the extended set (documented deviation from PT's off default).
	KeyUploadAdditionalExtensionsEnabled = "upload_additional_extensions_enabled"

	// Video file replacement (config-parity W14, PT video_file.update.enabled):
	// lets a video's owner upload a new source for an already-published video —
	// same URLs/id/metadata, re-transcoded through the pipeline. Default OFF: a
	// NEW capability, not shipped behaviour (matching PeerTube's off default).
	KeyVideoReplaceEnabled = "video_replace_enabled"

	// Live streaming enforcement knobs (config-parity W11). Every key has a
	// real enforcement point today: the replay pipeline gate, the live-create
	// default seed, the secret-handled nginx-rtmp publish-callback caps, and
	// the duration watchdog. The unbuilt live-transcoding cluster (ladder/DVR/
	// latency) is deliberately NOT registered — dormant keys mislead admins
	// (architecture note 7; see the parity ledger).
	KeyLiveAllowReplay       = "live_allow_replay"        // master replay gate; off = no replay produced regardless of per-stream save_replay
	KeyLiveDefaultSaveReplay = "live_default_save_replay" // seeds the live-create replay flag when the client omits it; no effect while allow_replay is off (PT parity)
	KeyLiveMaxInstanceLives  = "live_max_instance_lives"  // simultaneous live sessions across the instance; 0 = unlimited
	KeyLiveMaxUserLives      = "live_max_user_lives"      // simultaneous live sessions per user; 0 = unlimited
	KeyLiveMaxDurationSecs   = "live_max_duration_secs"   // watchdog force-closes sessions over this; 0 = no limit

	// Federation policy gates (config-parity W12). PROTOCOL LABELING: every one
	// of these keys governs the ActivityPub INBOX (federation.HandleInbox) —
	// vidra's only inbound federation surface. The ATProto integration
	// (ATPROTO_ENABLED) is OUTBOUND cross-posting only and has no inbound path,
	// so these keys are explicitly out of scope for it. None are retroactive:
	// flipping a gate never touches already-ingested comments or existing
	// followers. Defaults preserve the shipped behaviour (comments ingested,
	// channel follows auto-accepted, no approval queue, no follow-back).
	KeyFederationAcceptRemoteComments  = "federation_accept_remote_comments"  // off = inbound Create/Update{Note} dropped after the blocked-domain check
	KeyFederationAllowChannelFollowers = "federation_allow_channel_followers" // off = inbound channel Follows answered with a Reject
	KeyFederationFollowerApproval      = "federation_follower_approval"       // on = new channel Follows wait PENDING in the admin queue (Accept sent on approval)
	KeyFederationAutoFollowBack        = "federation_auto_follow_back"        // on = an accepted channel Follow triggers a follow-back FROM THAT CHANNEL'S ACTOR (instance followers are not followed back yet)

	// Remote-URI search gates (config-parity W13). A URI- or handle-shaped
	// search query ("https://…", "@user@host", "user@host") is resolved through
	// the EXISTING federation resolution machinery (WebFinger/actor/object
	// fetches, always SSRF-guarded) and the resolved remote video/channel/
	// account rides the search response as a typed `remote` item. The two keys
	// gate that resolution per auth state; both are moot while federation
	// itself is off (the /instance search block reports the EFFECTIVE values).
	// Anonymous defaults FALSE, matching PeerTube — anonymous traffic is the
	// SSRF/abuse surface.
	KeySearchRemoteURIUsers     = "search_remote_uri_users"
	KeySearchRemoteURIAnonymous = "search_remote_uri_anonymous"

	// Sign-up & new-user keys (config-parity W7).
	//
	// registration_require_email_verification holds new registrations behind a
	// verification link; EFFECTIVE only while an outbound mail path exists
	// (features.mail — a runtime toggle can never conjure a missing mailer).
	// Accounts created while the gate is off are never retroactively locked
	// (the pending flag is stamped at creation — the grandfather clause).
	// registration_user_limit refuses signups once the instance holds that
	// many accounts (0 = unlimited; the count is approximate under concurrent
	// signups by design). registration_minimum_age (0 = disabled) requires the
	// PeerTube-style signup ATTESTATION checkbox — no birthdate is collected.
	// default_user_daily_quota_bytes caps bytes uploaded per ROLLING 24h
	// window (0 = unlimited; internal/quota keeps the ledger).
	// new_user_history_enabled seeds the per-user watch-history preference at
	// account creation (existing accounts are untouched).
	KeyRegistrationRequireEmailVerification = "registration_require_email_verification"
	KeyRegistrationUserLimit                = "registration_user_limit"
	KeyRegistrationMinimumAge               = "registration_minimum_age"
	KeyDefaultUserDailyQuotaBytes           = "default_user_daily_quota_bytes"
	KeyNewUserHistoryEnabled                = "new_user_history_enabled"

	// Search & recommendations (search-service W4). None have env/config
	// backing: the runtime settings are the operator controls, defaults preserve
	// the shipped (fully-on, simple-mode) behaviour. A change to ANY of these
	// pushes a search.config_updated event to the search service. search_mode
	// picks the ranking family (simple heuristics vs advanced learned/behavioural);
	// the personalization/history gates are the INSTANCE half of the two-factor
	// per-request gate (instance setting AND user pref AND signed-in). All live on
	// the advanced admin page, section 'search' (the frontend mirrors the id).
	KeySearchMode                         = "search_mode"
	KeySearchSuggestionsEnabled           = "search_suggestions_enabled"
	KeyPersonalizedSearchEnabled          = "personalized_search_enabled"
	KeyPersonalizedRecommendationsEnabled = "personalized_recommendations_enabled"
	KeySearchHistoryEnabled               = "search_history_enabled"
	KeySearchEventRetentionDays           = "search_event_retention_days"
	KeySearchMinQueryUserCount            = "search_min_query_user_count"

	// KeySearchServiceEnabled is the admin runtime toggle that makes vidra-search
	// the authoritative search path (search-service W9). Default true: when the
	// service is wired it is ALWAYS used unless an admin flips this off (then every
	// gateway surface takes its local backup path WITHOUT calling the service) or
	// the active health prober detects it down. Unlike the other search keys this
	// is CORE-SIDE ROUTING POLICY, not search-service config: a change is
	// deliberately NOT pushed on search.config_updated (it is absent from
	// SearchSettingKeys) so that contract stays stable.
	KeySearchServiceEnabled = "search_service_enabled"

	// KeyDeliveryPresignEnabled is the direct-object-delivery toggle (phase-2
	// storage, item 6): when on, media requests that are already servable to an
	// anonymous public visitor are answered with a 307 to a short-lived signed
	// object-store URL instead of proxying every byte through the API.
	//
	// It is the FIRST storage-area key in this registry, and it is deliberately
	// a lone non-secret boolean. The env-vs-DB doctrine (interfaces.md §1) keeps
	// storage credentials, endpoints and buckets on the env side where they are
	// boot-validated and never queryable; what belongs here is exactly this —
	// an operational posture an admin needs to flip at 3am without a restart,
	// e.g. to shed egress cost, or to fall back to API-proxied serving while
	// diagnosing an object store. Default OFF: presigned delivery is a NEW
	// capability, not shipped behaviour, and turning it on changes where a
	// viewer's bytes come from.
	//
	// EFFECTIVE availability is this AND a backend that can presign — the local
	// filesystem backend has no HTTP surface, so on a local install the setting
	// is inert rather than broken.
	KeyDeliveryPresignEnabled = "delivery_presign_enabled"

	// KeyDeliveryCDNEnabled is the CDN-delivery toggle (phase-4 delivery, item
	// 2): when on, a media request that is already servable to an anonymous
	// public visitor is answered with a 307 to the configured CDN edge instead
	// of being proxied byte-for-byte through the API.
	//
	// It is the presign toggle's exact twin, for the same reason and with the
	// same default. A CDN you cannot turn off without a restart is not
	// shippable: the incidents this exists for — an edge serving stale or wrong
	// bytes, a purge that did not take, a bill running away, a provider outage
	// that answers slowly rather than failing — all want the same 30-second
	// response, which is "stop sending viewers there, keep serving". Flipping
	// this back to false does exactly that on the next request; it does not
	// evict what the edge already holds, which is what Purge is for.
	//
	// EFFECTIVE availability is this AND a configured DELIVERY_CDN_BASE_URL. On
	// an install with no CDN the setting is inert rather than broken, exactly
	// as delivery_presign_enabled is on a local-filesystem install.
	KeyDeliveryCDNEnabled = "delivery_cdn_enabled"

	// KeyDeliveryIPFSEnabled is the peer-mirror delivery toggle: when on, a media
	// request that is already servable to an anonymous public visitor may be
	// answered with a 307 to the configured IPFS gateway, and the watch page is
	// offered the `ipfs` object that draws its "Use IPFS" control.
	//
	// It is the third of three siblings and the last to arrive, which is the whole
	// point. A31 measured the asymmetry: presign and the CDN each had a runtime
	// kill switch, and the mirror — the source that shipped FIRST — had none. Its
	// only lever was cfg.IPFSEnabled, an env var, so an operator whose gateway was
	// serving nothing had exactly one response available to them, a restart, while
	// every `Cache-Control: public, max-age=300` redirect already minted kept
	// pointing viewers at it for another five minutes. "Stop sending viewers there,
	// keep serving" is the same 30-second response the other two exist for.
	//
	// Its DEFAULT is the difference from those two, and it is deliberate. They
	// default OFF because each was a new capability that changed where bytes come
	// from. This one defaults to whatever IPFS_ENABLED says, because redirecting to
	// the gateway is ALREADY the shipped behaviour of an instance with the mirror
	// on: defaulting it off would silently turn the mirror off for every existing
	// deployment on upgrade, which is a behaviour change disguised as a safety
	// default.
	//
	// Gateway redirects also require a configured public mirror and a healthy
	// gateway. Native reference playback uses the same delivery switch with
	// a separately configured bridge that checks each approved generation.
	KeyDeliveryIPFSEnabled = "delivery_ipfs_enabled"

	// KeyQoECollectionEnabled is the playback-telemetry collection switch
	// (phase-4 delivery item 4): when on, the batched QoE beacon records TTFF,
	// rebuffering, bitrate switches and playback errors per delivery source.
	//
	// Unlike the two delivery toggles above it defaults ON, and the difference
	// is the point rather than an oversight. Those two send a viewer's request
	// to a third party and cost money; this one writes bounded, keyed, locally
	// retained rows and involves no external service at all — a basic install
	// needs no analytics provider for it to work. An instance that measures
	// nothing cannot answer the one question the whole delivery phase exists to
	// make answerable ("is the CDN actually faster for my viewers?"), and a
	// default that has to be discovered on a settings page is a default that is
	// discovered after the incident.
	//
	// It is a runtime switch rather than an env key for the usual reason: an
	// operator who wants collection to stop — a privacy request, an unexpected
	// write load — wants it to stop now, not at the next restart. Turning it off
	// stops collection on the very next beacon and leaves the rollups already
	// written intact; retention still ages them out on its own schedule.
	KeyQoECollectionEnabled = "qoe_collection_enabled"

	// The verified IPFS playback knobs (owner rulings of 2026-12-05). In this
	// design every byte is served by the instance's own reference node reading
	// the instance's own storage: it moves no load off the instance and saves
	// no bandwidth, so nothing here may be described as peer-to-peer delivery.
	// They are registered before anything reads them so the defaults are fixed
	// in one place; the enroller, origin and instance endpoint consume them.

	// KeyIPFSReferenceHoldbackDays is K: a video is enrolled only after it has
	// been public and published for K days with no open report (ruling 2).
	// 0 enrols on the next pass.
	KeyIPFSReferenceHoldbackDays = "ipfs_reference_holdback_days"

	// KeyIPFSReferenceDailyBudgetBytes caps the bytes the reference node may
	// read from storage per day for enrolment and for other IPFS nodes
	// (rulings 4 and 6). Viewer reads through this site's gateway are NOT
	// counted: they replace regular HLS bytes one for one, so they get the
	// throughput ceiling below instead of a daily cap.
	KeyIPFSReferenceDailyBudgetBytes = "ipfs_reference_daily_budget_bytes"

	// KeyIPFSReferenceGatewayBytesPerSecond is the total throughput ceiling,
	// across all viewers, for verified playback through this site's gateway
	// (ruling 12: 100 Mbit/s).
	KeyIPFSReferenceGatewayBytesPerSecond = "ipfs_reference_gateway_bytes_per_second"

	// KeyPlayerIPFSVerifiedDefault makes verified IPFS playback the player's
	// default instead of a viewer opt-in (ruling 7). Off: viewers choose it.
	KeyPlayerIPFSVerifiedDefault = "player_ipfs_verified_default"
)

// Defaults for the verified IPFS playback knobs, as ruled.
const (
	DefaultIPFSReferenceHoldbackDays          int64 = 7
	DefaultIPFSReferenceDailyBudgetBytes      int64 = 25 << 30        // 25 GiB
	DefaultIPFSReferenceGatewayBytesPerSecond int64 = 100_000_000 / 8 // 100 Mbit/s
)

// SearchSettingKeys are the settings whose change pushes a search.config_updated
// event to the search service (search-service W4). Order is irrelevant.
var SearchSettingKeys = []string{
	KeySearchMode,
	KeySearchSuggestionsEnabled,
	KeyPersonalizedSearchEnabled,
	KeyPersonalizedRecommendationsEnabled,
	KeySearchHistoryEnabled,
	KeySearchEventRetentionDays,
	KeySearchMinQueryUserCount,
}

// searchSettingKeySet is the membership set for IsSearchSettingKey.
var searchSettingKeySet = func() map[string]bool {
	m := make(map[string]bool, len(SearchSettingKeys))
	for _, k := range SearchSettingKeys {
		m[k] = true
	}
	return m
}()

// IsSearchSettingKey reports whether key is one of the search settings whose
// change must be pushed to the search service.
func IsSearchSettingKey(key string) bool { return searchSettingKeySet[key] }

// Search-mode enum (KeySearchMode). Simple = deterministic heuristics that work
// with zero behavioural data; advanced layers learned/behavioural signals.
var SearchModeOptions = []string{"simple", "advanced"}

// DefaultSearchMode keeps the shipped, always-available ranking family.
const DefaultSearchMode = "simple"

// Kind is a setting's value type, reported to clients and used to validate the
// incoming PATCH payload.
type Kind string

const (
	KindString Kind = "string"
	KindBool   Kind = "bool"
	// KindEnum is a string constrained to a fixed option set; the admin view
	// exposes the options so a client can render a picker.
	KindEnum Kind = "enum"
	// KindList is a list of strings. The TEXT value column stores the canonical
	// JSON array; the API value is a JSON array of strings.
	KindList Kind = "list"
	// KindInt is a bounded integer (operational limits/quotas). The TEXT value
	// column stores the canonical decimal string; the API value is a JSON number.
	// Values are capped at maxSafeInt so they round-trip exactly through a JS
	// double.
	KindInt Kind = "int"
)

// MinutesCeil converts a Go duration to whole minutes, rounding UP and never
// below 1, for env-backed defaults of minute-denominated int settings.
func MinutesCeil(d time.Duration) int64 {
	if d <= 0 {
		return 1
	}
	return int64((d + time.Minute - 1) / time.Minute)
}

// HoursCeil converts a Go duration to whole hours, rounding UP, for env-backed
// defaults of hour-denominated int settings. Unlike MinutesCeil, 0 stays 0:
// for a retention window that is a distinct mode (delete on publish), not "one
// hour", and a default must never delete sooner than the env said.
func HoursCeil(d time.Duration) int64 {
	if d <= 0 {
		return 0
	}
	return int64((d + time.Hour - 1) / time.Hour)
}

// DaysCeil converts a Go duration to whole days, rounding UP, for the env-backed
// default of a day-denominated retention setting. 0 stays 0 (keep forever, a
// distinct mode — not "one day"), and rounding up means the default never
// deletes sooner than the env said.
func DaysCeil(d time.Duration) int64 {
	if d <= 0 {
		return 0
	}
	const day = 24 * time.Hour
	return int64((d + day - 1) / day)
}

// EffectiveAuditRetention is the audit-trail retention to enforce: the larger of
// the AUDIT_LOG_RETENTION env value and the audit_log_retention_days setting,
// where 0 on either side means "keep forever" (the longest window there is).
// The env value is the operator's floor and the setting can only lengthen it.
//
// While the setting still equals the env-derived default this returns the env
// duration EXACTLY, so an operator's 36h does not silently become 48h merely
// because the overlay exists. The clamp is also enforced here, not only at write
// time: an override stored before the operator raised the env value must not
// resume deleting sooner than the env now says.
func EffectiveAuditRetention(env time.Duration, days int64) time.Duration {
	if env <= 0 || days <= 0 {
		return 0
	}
	if days == DaysCeil(env) {
		return env
	}
	if d := time.Duration(days) * 24 * time.Hour; d > env {
		return d
	}
	return env
}

// maxSafeInt is JavaScript's Number.MAX_SAFE_INTEGER (2^53 - 1): the largest
// integer a client can hold without silent precision loss. Every int-kind value
// is bounded to it so GET/PATCH round-trips are exact.
const maxSafeInt int64 = 1<<53 - 1

// Sensitive-content policy values (KeySensitiveContentPolicy). "hide" is
// enforced server-side (sensitive videos drop out of the public browse/search
// surfaces); the others are presentation-only, applied by the frontend.
const (
	SensitiveContentPolicyHide    = "hide"
	SensitiveContentPolicyWarn    = "warn"
	SensitiveContentPolicyBlur    = "blur"
	SensitiveContentPolicyDisplay = "display"
)

// sensitive_anonymous_access values (KeySensitiveAnonymousAccess).
const (
	SensitiveAnonymousAccessOpen   = "open"
	SensitiveAnonymousAccessSignIn = "sign_in"
)

// SensitiveAnonymousAccessOptions is the option order for the admin view.
var SensitiveAnonymousAccessOptions = []string{SensitiveAnonymousAccessOpen, SensitiveAnonymousAccessSignIn}

// SensitiveContentPolicyOptions is the canonical option order for the
// sensitive_content_policy enum (also the admin-view/OpenAPI order).
var SensitiveContentPolicyOptions = []string{
	SensitiveContentPolicyHide,
	SensitiveContentPolicyWarn,
	SensitiveContentPolicyBlur,
	SensitiveContentPolicyDisplay,
}

// IsSensitiveContentPolicy reports whether v is one of the four sensitive-content
// policy values (hide|warn|blur|display). Used to validate the per-user override
// (0100) as well as the instance setting.
func IsSensitiveContentPolicy(v string) bool {
	for _, o := range SensitiveContentPolicyOptions {
		if o == v {
			return true
		}
	}
	return false
}

// Hardcoded defaults for the keys with a non-zero default and no config/env
// backing (spec instance-platform-info: no new env vars).
const (
	DefaultDefaultLanguage        = "en"
	DefaultSensitiveContentPolicy = SensitiveContentPolicyHide
)

// Enum option sets for the core-config-surface keys (config-parity W1), in
// canonical display order. Exposed so the admin view and OpenAPI stay in sync.
var (
	// BroadcastLevelOptions styles the W3 broadcast banner (PT parity).
	BroadcastLevelOptions = []string{"info", "warning", "error"}
	// FeaturedLabelOptions styles the admin featured-banner chip (home-featured-
	// banner): an editorial "featured" pick or a "sponsored" placement.
	FeaturedLabelOptions = []string{"featured", "sponsored"}
	// FeedSortOptions is vidra's 3-way sort universe (deliberate deviation from
	// PeerTube's seven sort strings — vidra's feed supports exactly these).
	FeedSortOptions = []string{"recent", "popular", "trending"}
	// FeedScopeOptions: local (this instance) or all (adds federated content).
	FeedScopeOptions = []string{"local", "all"}
	// BrowseScrollModeOptions: "button" advances a list with an explicit
	// control, "auto" loads the next page on scroll. Default "button" — it is
	// the shipped behaviour, and it is the accessible one (infinite scroll
	// strands keyboard users and anything below the list).
	BrowseScrollModeOptions = []string{"button", "auto"}
	// LandingPageOptions: what "/" shows anonymous visitors. "home" is the
	// admin-authored homepage document and only takes effect once one is set
	// (W6); the frontend falls back to home-recent until then.
	LandingPageOptions = []string{"home-recent", "trending", "local", "home"}
	// ThemeOptions over the shipped light-dark() token architecture (vidra has
	// no plugin themes — deliberate deviation).
	ThemeOptions = []string{"system", "light", "dark"}
	// VideoPrivacyOptions for the publish default. "password" is deliberately
	// absent: a password-protected video needs a password, so it cannot be a
	// seeded default.
	VideoPrivacyOptions = []string{"public", "unlisted", "private"}
	// CommentPolicyOptions for the per-video comment-policy default (W9 builds
	// the per-video field; requires_approval holds comments for review, 0161).
	CommentPolicyOptions = []string{"enabled", "disabled", "requires_approval"}
)

// Default values for the core-config-surface keys.
const (
	DefaultBroadcastLevel = "info"
	DefaultFeaturedLabel  = "featured"
	DefaultFeedSort       = "recent"
	DefaultFeedScope      = "local"
	// DefaultBrowseScrollMode reproduces today's behaviour exactly: lists page
	// with a control, nothing loads on scroll.
	DefaultBrowseScrollMode = "button"
	DefaultLandingPage      = "home-recent"
	DefaultTheme            = "system"
	// DefaultVideoPrivacy keeps the pre-W9 shipped behaviour (an omitted
	// privacy on create means private) — silently loosening third-party API
	// clients' drafts to public is not acceptable as a side effect of adding
	// the knob. Admins who want PeerTube's public-by-default set it here.
	DefaultVideoPrivacy                  = "private"
	DefaultCommentPolicy                 = "enabled"
	defaultPlayerAutoplay                = true
	DefaultVASTMidrollOffsetSeconds      = 300
	DefaultVASTMidrollMinDurationSeconds = 600
	DefaultVASTMidrollIntervalSeconds    = 0
	MinVASTMidrollIntervalSeconds        = 60
	DefaultVASTCooldownSeconds           = 300
	DefaultVASTSkipAfterSeconds          = 5
	DefaultVASTSkipCountdown             = "Skip in {seconds}…"
	DefaultVASTSkipLabel                 = "Skip ad"
	DefaultVASTRemainingMessage          = "This ad will end in {seconds}"

	// DefaultUserExportExpirationHours is how long a finished account-export
	// archive stays downloadable (W8; mirrors account.ExportTTL's 7 days —
	// a deliberate deviation from PeerTube's 2). 0 = never expires.
	DefaultUserExportExpirationHours = 168
)

// Admin-page identifiers for the registry's page/section metadata (config-
// parity W1): every setting is placed on one of the admin-config IA pages so
// the metadata-driven admin UI auto-renders new keys into the right place.
const (
	PageGeneral       = "general"
	PageVOD           = "vod"
	PageLive          = "live"
	PageFederation    = "federation"
	PageCustomization = "customization"
	PageHomepage      = "homepage"
	PageAdvanced      = "advanced"
)

// Pages is the canonical page order (the admin UI's left rail).
var Pages = []string{PageGeneral, PageVOD, PageLive, PageFederation, PageCustomization, PageHomepage, PageAdvanced}

// Defaults are the config-derived fallbacks for every mutable setting: when a
// key has no override row, its accessor returns the matching Defaults field.
// cmd/api builds this from the parsed *config.Config.
type Defaults struct {
	InstanceName                string
	InstanceDescription         string
	TermsURL                    string
	PrivacyURL                  string
	ContactEmail                string
	RegistrationEnabled         bool
	RegistrationRequireApproval bool
	QuarantineNewUploads        bool
	UploadsEnabled              bool
	ImportsEnabled              bool
	LiveEnabled                 bool
	CommentsEnabled             bool

	// Operational limits (int kinds). Defaults come from the parsed config: the
	// per-user storage quota (bytes; 0 = unlimited), the max single-upload size
	// (bytes; 0 = no cap), the max concurrent active upload sessions per user
	// (0 = unlimited), and the URL-import resolution cap (0 = no cap).
	DefaultUserQuotaBytes          int64
	UploadMaxSizeBytes             int64
	UploadMaxActiveSessionsPerUser int64
	ImportMaxHeight                int64

	// Shipped-feature toggles (config-parity W8) whose defaults come from
	// existing env knobs. ChannelSyncEnabled mirrors CHANNEL_SYNC_ENABLED and
	// ChannelSyncMaxPerUser CHANNEL_SYNC_MAX_PER_USER (0 = unlimited);
	// TranscriptionEnabled mirrors WHISPER_ENABLED (effective only while
	// WHISPER_ENDPOINT is configured — the boot capability stays env-only).
	ChannelSyncEnabled    bool
	ChannelSyncMaxPerUser int64
	// ChannelSyncIntervalMinutes mirrors CHANNEL_SYNC_INTERVAL in whole minutes
	// (MinutesCeil of the env duration).
	ChannelSyncIntervalMinutes int64
	// ChannelSyncBatch mirrors CHANNEL_SYNC_BATCH (newest uploads per pass).
	ChannelSyncBatch int64
	// ChannelSyncCooldownMinutes mirrors CHANNEL_SYNC_COOLDOWN in whole minutes
	// (MinutesCeil of the env duration).
	ChannelSyncCooldownMinutes int64
	// ChannelSyncBackoffMaxHours mirrors CHANNEL_SYNC_BACKOFF_MAX in whole hours
	// (HoursCeil of the env duration).
	ChannelSyncBackoffMaxHours int64
	TranscriptionEnabled       bool

	// AuditLogRetentionDays mirrors AUDIT_LOG_RETENTION in whole days (DaysCeil:
	// 0 = keep forever stays 0, anything else rounds UP). It is also the FLOOR the
	// audit_log_retention_days validator enforces.
	AuditLogRetentionDays int64

	// LiveRecordingRetentionHours mirrors LIVE_RECORDING_RETENTION in whole
	// hours (HoursCeil of the env duration: 0 stays 0, anything else rounds UP).
	LiveRecordingRetentionHours int64

	// TranscodingEnabled mirrors TRANSCODING_ENABLED (config-parity W10): the
	// runtime master toggle's default. The boot capability (ffmpeg/ffprobe on
	// PATH) stays env-side — effective availability is settingAND(boot).
	TranscodingEnabled bool

	// IPFSEnabled mirrors IPFS_ENABLED and is delivery_ipfs_enabled's default. The
	// boot capability — a configured node, a configured gateway, a worker that can
	// reach them — stays env-side and is probed at runtime, so effective
	// availability is settingAND(boot)AND(the gateway answers).
	IPFSEnabled bool
}

// spec describes one setting: its key, value kind, how to resolve its default
// from Defaults, how to validate a candidate override value (a normalised
// string — "true"/"false" for bool keys, a canonical JSON array for list keys),
// for enum kinds the allowed option set, and the admin-IA placement (page +
// in-page section) the metadata-driven admin UI renders it into.
type spec struct {
	key       string
	kind      Kind
	defString func(Defaults) string
	defBool   func(Defaults) bool
	defInt    func(Defaults) int64 // int kinds only
	options   []string             // enum kinds only: the allowed values, in display order
	validate  func(string) error
	// validateIn, when set, adds a check that needs the boot-time Defaults (a
	// bound derived from env). Only Service.Validate runs it; the package-level
	// Validate has no Defaults and checks the static rule alone.
	validateIn func(Defaults, string) error
	page       string // one of the Page* identifiers
	section    string // in-page section label (stable, snake_case)
}

// hardcoded wraps a config-independent default (the platform-information keys
// carry no config/env backing; their defaults are fixed by the spec).
func hardcoded(v string) func(Defaults) string { return func(Defaults) string { return v } }

// specs is the ordered, canonical registry of mutable settings. The order is
// stable so the GET response and tests are deterministic. Every entry carries
// its admin-IA placement (page + section, config-parity W1) so the
// metadata-driven admin UI auto-renders keys into the right page.
var specs = []spec{
	{key: KeyInstanceName, kind: KindString, defString: func(d Defaults) string { return d.InstanceName }, validate: validateInstanceName,
		page: PageGeneral, section: "identity"},
	{key: KeyInstanceDescription, kind: KindString, defString: func(d Defaults) string { return d.InstanceDescription }, validate: validateDescription,
		page: PageGeneral, section: "identity"},
	{key: KeyTermsURL, kind: KindString, defString: func(d Defaults) string { return d.TermsURL }, validate: validateOptionalURL,
		page: PageGeneral, section: "about"},
	{key: KeyPrivacyURL, kind: KindString, defString: func(d Defaults) string { return d.PrivacyURL }, validate: validateOptionalURL,
		page: PageGeneral, section: "about"},
	{key: KeyTermsVersion, kind: KindString, defString: func(Defaults) string { return "" }, validate: validateDocumentVersion,
		page: PageGeneral, section: "about"},
	{key: KeyPrivacyVersion, kind: KindString, defString: func(Defaults) string { return "" }, validate: validateDocumentVersion,
		page: PageGeneral, section: "about"},
	{key: KeyContactEmail, kind: KindString, defString: func(d Defaults) string { return d.ContactEmail }, validate: validateOptionalEmail,
		page: PageGeneral, section: "contact"},
	{key: KeyRegistrationEnabled, kind: KindBool, defBool: func(d Defaults) bool { return d.RegistrationEnabled }, validate: validateBool,
		page: PageGeneral, section: "signup"},
	{key: KeyRegistrationRequireApproval, kind: KindBool, defBool: func(d Defaults) bool { return d.RegistrationRequireApproval }, validate: validateBool,
		page: PageGeneral, section: "signup"},
	{key: KeyQuarantineNewUploads, kind: KindBool, defBool: func(d Defaults) bool { return d.QuarantineNewUploads }, validate: validateBool,
		page: PageGeneral, section: "moderation"},
	{key: KeyUploadsEnabled, kind: KindBool, defBool: func(d Defaults) bool { return d.UploadsEnabled }, validate: validateBool,
		page: PageVOD, section: "uploads"},
	{key: KeyImportsEnabled, kind: KindBool, defBool: func(d Defaults) bool { return d.ImportsEnabled }, validate: validateBool,
		page: PageVOD, section: "imports"},
	{key: KeyLiveEnabled, kind: KindBool, defBool: func(d Defaults) bool { return d.LiveEnabled }, validate: validateBool,
		page: PageLive, section: "streaming"},
	{key: KeyCommentsEnabled, kind: KindBool, defBool: func(d Defaults) bool { return d.CommentsEnabled }, validate: validateBool,
		page: PageVOD, section: "comments"},
	// Downloads are enabled by default and intentionally have no env/config
	// backing: the runtime admin setting is the single operator control.
	{key: KeyDownloadsEnabled, kind: KindBool, defBool: func(Defaults) bool { return true }, validate: validateBool,
		page: PageVOD, section: "downloads"},
	// Who may download while downloads_enabled is on: logged-out visitors and
	// signed-in regular users are switched separately; moderators and admins
	// are not switched at all. downloads_enabled off stops everyone.
	{key: KeyDownloadsAnonymousEnabled, kind: KindBool, defBool: func(Defaults) bool { return true }, validate: validateBool,
		page: PageVOD, section: "downloads"},
	{key: KeyDownloadsUsersEnabled, kind: KindBool, defBool: func(Defaults) bool { return true }, validate: validateBool,
		page: PageVOD, section: "downloads"},

	// Direct messaging. Like downloads these have no env/config backing — the
	// runtime settings are the single operator control — and both default ON,
	// which is the shipped behaviour: this change gives the operator a switch,
	// it does not change what a new or upgraded instance does.
	{key: KeyMessagingEnabled, kind: KindBool, defBool: func(Defaults) bool { return true }, validate: validateBool,
		page: PageGeneral, section: "messaging"},
	{key: KeyMessagingE2EEEnabled, kind: KindBool, defBool: func(Defaults) bool { return true }, validate: validateBool,
		page: PageGeneral, section: "messaging"},

	// Platform information (spec instance-platform-info). Defaults are hardcoded
	// (empty, except default_language and sensitive_content_policy) — these keys
	// have no config/env backing by design.
	{key: KeyInstanceShortDescription, kind: KindString, defString: hardcoded(""), validate: maxLen(250),
		page: PageGeneral, section: "identity"},
	{key: KeyServerCountry, kind: KindString, defString: hardcoded(""), validate: maxLen(100),
		page: PageGeneral, section: "identity"},
	{key: KeySupportText, kind: KindString, defString: hardcoded(""), validate: maxLen(5000),
		page: PageGeneral, section: "about"},
	{key: KeyWebsiteLink, kind: KindString, defString: hardcoded(""), validate: validateOptionalURL,
		page: PageGeneral, section: "social"},
	{key: KeyMastodonLink, kind: KindString, defString: hardcoded(""), validate: validateOptionalURL,
		page: PageGeneral, section: "social"},
	{key: KeyXLink, kind: KindString, defString: hardcoded(""), validate: validateOptionalURL,
		page: PageGeneral, section: "social"},
	{key: KeyBlueskyLink, kind: KindString, defString: hardcoded(""), validate: validateOptionalURL,
		page: PageGeneral, section: "social"},
	{key: KeyTerms, kind: KindString, defString: hardcoded(""), validate: maxLen(10000),
		page: PageGeneral, section: "about"},
	{key: KeyCodeOfConduct, kind: KindString, defString: hardcoded(""), validate: maxLen(10000),
		page: PageGeneral, section: "about"},
	{key: KeyModerationInfo, kind: KindString, defString: hardcoded(""), validate: maxLen(10000),
		page: PageGeneral, section: "about"},
	{key: KeyAdministratorInfo, kind: KindString, defString: hardcoded(""), validate: maxLen(5000),
		page: PageGeneral, section: "about"},
	{key: KeyCreationReason, kind: KindString, defString: hardcoded(""), validate: maxLen(5000),
		page: PageGeneral, section: "about"},
	{key: KeyMaintenanceLifetime, kind: KindString, defString: hardcoded(""), validate: maxLen(5000),
		page: PageGeneral, section: "about"},
	{key: KeyBusinessModel, kind: KindString, defString: hardcoded(""), validate: maxLen(5000),
		page: PageGeneral, section: "about"},
	{key: KeyHardwareInfo, kind: KindString, defString: hardcoded(""), validate: maxLen(5000),
		page: PageGeneral, section: "about"},
	{key: KeyDefaultLanguage, kind: KindString, defString: hardcoded(DefaultDefaultLanguage), validate: validateLanguageID,
		page: PageGeneral, section: "identity"},
	{key: KeyContactFormEnabled, kind: KindBool, defBool: func(Defaults) bool { return false }, validate: validateBool,
		page: PageGeneral, section: "contact"},
	// report_email_alerts_enabled gates the operator email sent when a user
	// files an abuse report. Default ON: the email only ever goes out when an
	// outbound mail path AND a contact email are configured, so a stock
	// mail-less deploy sends nothing either way — but an operator who set up
	// mail almost certainly wants to hear about reports without polling /admin.
	{key: KeyReportEmailAlertsEnabled, kind: KindBool, defBool: func(Defaults) bool { return true }, validate: validateBool,
		page: PageGeneral, section: "contact"},
	{key: KeyInstanceIsSensitive, kind: KindBool, defBool: func(Defaults) bool { return false }, validate: validateBool,
		page: PageGeneral, section: "moderation"},
	{key: KeySensitiveContentPolicy, kind: KindEnum, defString: hardcoded(DefaultSensitiveContentPolicy),
		options: SensitiveContentPolicyOptions, validate: enumOf(SensitiveContentPolicyOptions),
		page: PageGeneral, section: "moderation"},
	{key: KeySensitiveAnonymousAccess, kind: KindEnum, defString: hardcoded(SensitiveAnonymousAccessOpen),
		options: SensitiveAnonymousAccessOptions, validate: enumOf(SensitiveAnonymousAccessOptions),
		page: PageGeneral, section: "moderation"},
	{key: KeyAgeGateEnabled, kind: KindBool, defBool: func(Defaults) bool { return false }, validate: validateBool,
		page: PageGeneral, section: "moderation"},
	{key: KeyInstanceCategories, kind: KindList, defString: hardcoded(emptyList),
		validate: listOf(video.IsCategory, "category"),
		page:     PageGeneral, section: "identity"},
	{key: KeyInstanceCustomCategories, kind: KindList, defString: hardcoded(emptyList),
		validate: validateCustomCategories,
		page:     PageGeneral, section: "identity"},
	{key: KeyModeratorLanguages, kind: KindList, defString: hardcoded(emptyList),
		validate: listOf(video.IsLanguage, "language"),
		page:     PageGeneral, section: "identity"},

	// Operational limits (config-parity slice). Bounds mirror the config
	// validators exactly (config.go) so a runtime override can never set a value
	// the boot-time config would have rejected.
	{key: KeyDefaultUserQuotaBytes, kind: KindInt,
		defInt: func(d Defaults) int64 { return d.DefaultUserQuotaBytes }, validate: intMin(0),
		page: PageVOD, section: "uploads"},
	{key: KeyUploadMaxSizeBytes, kind: KindInt,
		defInt: func(d Defaults) int64 { return d.UploadMaxSizeBytes }, validate: intZeroOrRange(1<<20, maxSafeInt),
		page: PageVOD, section: "uploads"},
	{key: KeyUploadMaxActiveSessionsPerUser, kind: KindInt,
		defInt: func(d Defaults) int64 { return d.UploadMaxActiveSessionsPerUser }, validate: intRange(0, 10000),
		page: PageVOD, section: "uploads"},
	{key: KeyImportMaxHeight, kind: KindInt,
		defInt: func(d Defaults) int64 { return d.ImportMaxHeight }, validate: intZeroOrRange(144, 4320),
		page: PageVOD, section: "imports"},

	// Core config surface (config-parity W1). Registered now so GET /instance
	// exposes effective values; enforcement/consumption lands in later waves.
	// Broadcast banner (W3 consumes).
	{key: KeyBroadcastEnabled, kind: KindBool, defBool: func(Defaults) bool { return false }, validate: validateBool,
		page: PageGeneral, section: "broadcast"},
	{key: KeyBroadcastMessage, kind: KindString, defString: hardcoded(""), validate: maxLen(10000),
		page: PageGeneral, section: "broadcast"},
	{key: KeyBroadcastLevel, kind: KindEnum, defString: hardcoded(DefaultBroadcastLevel),
		options: BroadcastLevelOptions, validate: enumOf(BroadcastLevelOptions),
		page: PageGeneral, section: "broadcast"},
	{key: KeyBroadcastDismissable, kind: KindBool, defBool: func(Defaults) bool { return false }, validate: validateBool,
		page: PageGeneral, section: "broadcast"},
	// Featured banner (home-featured-banner). Admin-controlled homepage masthead
	// slot; the frontend fetches the picked video server-side and renders the
	// banner only when it resolves public+published.
	{key: KeyFeaturedEnabled, kind: KindBool, defBool: func(Defaults) bool { return false }, validate: validateBool,
		page: PageHomepage, section: "featured"},
	{key: KeyFeaturedVideoID, kind: KindString, defString: hardcoded(""), validate: validateOptionalUUID,
		page: PageHomepage, section: "featured"},
	{key: KeyFeaturedTitle, kind: KindString, defString: hardcoded(""), validate: maxLen(120),
		page: PageHomepage, section: "featured"},
	{key: KeyFeaturedDescription, kind: KindString, defString: hardcoded(""), validate: maxLen(500),
		page: PageHomepage, section: "featured"},
	{key: KeyFeaturedCTALabel, kind: KindString, defString: hardcoded(""), validate: maxLen(40),
		page: PageHomepage, section: "featured"},
	{key: KeyFeaturedLabel, kind: KindEnum, defString: hardcoded(DefaultFeaturedLabel),
		options: FeaturedLabelOptions, validate: enumOf(FeaturedLabelOptions),
		page: PageHomepage, section: "featured"},
	// Landing & browse defaults (W5 consumes).
	{key: KeyDefaultFeedSort, kind: KindEnum, defString: hardcoded(DefaultFeedSort),
		options: FeedSortOptions, validate: enumOf(FeedSortOptions),
		page: PageGeneral, section: "browse"},
	{key: KeyDefaultFeedScope, kind: KindEnum, defString: hardcoded(DefaultFeedScope),
		options: FeedScopeOptions, validate: enumOf(FeedScopeOptions),
		page: PageGeneral, section: "browse"},
	{key: KeyBrowseScrollMode, kind: KindEnum, defString: hardcoded(DefaultBrowseScrollMode),
		options: BrowseScrollModeOptions, validate: enumOf(BrowseScrollModeOptions),
		page: PageGeneral, section: "browse"},
	{key: KeyDefaultLandingPage, kind: KindEnum, defString: hardcoded(DefaultLandingPage),
		options: LandingPageOptions, validate: enumOf(LandingPageOptions),
		page: PageGeneral, section: "browse"},
	{key: KeyMiniaturePreferAuthorDisplayName, kind: KindBool, defBool: func(Defaults) bool { return false }, validate: validateBool,
		page: PageGeneral, section: "browse"},
	// Publish defaults (W9 builds the per-video fields + seeding).
	{key: KeyDefaultVideoPrivacy, kind: KindEnum, defString: hardcoded(DefaultVideoPrivacy),
		options: VideoPrivacyOptions, validate: enumOf(VideoPrivacyOptions),
		page: PageVOD, section: "publish_defaults"},
	{key: KeyDefaultVideoLicence, kind: KindInt,
		defInt: func(Defaults) int64 { return 0 }, validate: validateLicenceID,
		page: PageVOD, section: "publish_defaults"},
	{key: KeyDefaultCommentPolicy, kind: KindEnum, defString: hardcoded(DefaultCommentPolicy),
		options: CommentPolicyOptions, validate: enumOf(CommentPolicyOptions),
		page: PageVOD, section: "publish_defaults"},
	// Default ON, preserving the shipped behaviour (every video downloadable
	// while the instance downloads_enabled gate is on) and matching PeerTube's
	// defaults.publish default. W9 corrects the placeholder false registered in
	// W1 before enforcement existed.
	{key: KeyDefaultDownloadEnabled, kind: KindBool, defBool: func(Defaults) bool { return true }, validate: validateBool,
		page: PageVOD, section: "publish_defaults"},
	// Customization: theme, header, player, email (W4/W5/W6 consume).
	{key: KeyDefaultTheme, kind: KindEnum, defString: hardcoded(DefaultTheme),
		options: ThemeOptions, validate: enumOf(ThemeOptions),
		page: PageCustomization, section: "theme"},
	{key: KeyThemePrimaryColor, kind: KindString, defString: hardcoded(""), validate: validateOptionalHexColor,
		page: PageCustomization, section: "theme"},
	{key: KeyHeaderHideInstanceName, kind: KindBool, defBool: func(Defaults) bool { return false }, validate: validateBool,
		page: PageCustomization, section: "header"},
	// The white-label switch (what it hides, and what it deliberately leaves
	// alone, is spelled out on the key itself). It sits on the GENERAL page
	// under "branding", not beside header_hide_instance_name in
	// Customization/header: an operator hunting for "how do I put my own name
	// on this" looks at branding, and the section id MIRRORS the frontend's
	// existing client-only "branding" section so the metadata-driven admin UI
	// auto-places the toggle alongside the logo/asset panel.
	{key: KeyBrandingHideSoftwareName, kind: KindBool, defBool: func(Defaults) bool { return false }, validate: validateBool,
		page: PageGeneral, section: "branding"},
	{key: KeyDefaultPlayerAutoplay, kind: KindBool, defBool: func(Defaults) bool { return defaultPlayerAutoplay }, validate: validateBool,
		page: PageCustomization, section: "player"},
	{key: KeyPlayerVASTEnabled, kind: KindBool, defBool: func(Defaults) bool { return false }, validate: validateBool,
		page: PageVOD, section: "advertising"},
	{key: KeyPlayerVASTTagURL, kind: KindString, defString: hardcoded(""), validate: validateOptionalVASTTagURL,
		page: PageVOD, section: "advertising"},
	{key: KeyPlayerVASTMidrollTagURL, kind: KindString, defString: hardcoded(""), validate: validateOptionalVASTTagURL,
		page: PageVOD, section: "advertising"},
	{key: KeyPlayerVASTMidrollOffsetSeconds, kind: KindInt, defInt: func(Defaults) int64 { return DefaultVASTMidrollOffsetSeconds }, validate: intRange(1, 86400),
		page: PageVOD, section: "advertising"},
	{key: KeyPlayerVASTPostrollTagURL, kind: KindString, defString: hardcoded(""), validate: validateOptionalVASTTagURL,
		page: PageVOD, section: "advertising"},
	{key: KeyPlayerVASTPrerollEnabled, kind: KindBool, defBool: func(Defaults) bool { return true }, validate: validateBool,
		page: PageVOD, section: "advertising"},
	{key: KeyPlayerVASTMidrollEnabled, kind: KindBool, defBool: func(Defaults) bool { return true }, validate: validateBool,
		page: PageVOD, section: "advertising"},
	{key: KeyPlayerVASTPostrollEnabled, kind: KindBool, defBool: func(Defaults) bool { return true }, validate: validateBool,
		page: PageVOD, section: "advertising"},
	{key: KeyPlayerVASTMidrollMinDurationSeconds, kind: KindInt, defInt: func(Defaults) int64 { return DefaultVASTMidrollMinDurationSeconds }, validate: intRange(0, 86400),
		page: PageVOD, section: "advertising"},
	{key: KeyPlayerVASTCooldownSeconds, kind: KindInt, defInt: func(Defaults) int64 { return DefaultVASTCooldownSeconds }, validate: intRange(0, 86400),
		page: PageVOD, section: "advertising"},
	{key: KeyPlayerVASTEmbedEnabled, kind: KindBool, defBool: func(Defaults) bool { return true }, validate: validateBool,
		page: PageVOD, section: "advertising"},
	{key: KeyPlayerVASTControls, kind: KindBool, defBool: func(Defaults) bool { return true }, validate: validateBool,
		page: PageVOD, section: "advertising"},
	{key: KeyPlayerVASTSkipAfterSeconds, kind: KindInt, defInt: func(Defaults) int64 { return DefaultVASTSkipAfterSeconds }, validate: intRange(0, 300),
		page: PageVOD, section: "advertising"},
	{key: KeyPlayerVASTMidrollOffsetPercent, kind: KindInt, defInt: func(Defaults) int64 { return 0 }, validate: intRange(0, 100),
		page: PageVOD, section: "advertising"},
	{key: KeyPlayerVASTMidrollIntervalSeconds, kind: KindInt, defInt: func(Defaults) int64 { return DefaultVASTMidrollIntervalSeconds }, validate: intZeroOrRange(MinVASTMidrollIntervalSeconds, 86400),
		page: PageVOD, section: "advertising"},
	{key: KeyPlayerVASTSkipCountdown, kind: KindString, defString: hardcoded(DefaultVASTSkipCountdown), validate: maxLen(200),
		page: PageVOD, section: "advertising"},
	{key: KeyPlayerVASTSkipLabel, kind: KindString, defString: hardcoded(DefaultVASTSkipLabel), validate: maxLen(80),
		page: PageVOD, section: "advertising"},
	{key: KeyPlayerVASTRemainingMessage, kind: KindString, defString: hardcoded(DefaultVASTRemainingMessage), validate: maxLen(200),
		page: PageVOD, section: "advertising"},
	{key: KeyAnalyticsGoogleEnabled, kind: KindBool, defBool: func(Defaults) bool { return false }, validate: validateBool,
		page: PageGeneral, section: "analytics"},
	{key: KeyAnalyticsGoogleMeasurementID, kind: KindString, defString: hardcoded(""), validate: validateOptionalGoogleMeasurementID,
		page: PageGeneral, section: "analytics"},
	{key: KeyAnalyticsGoogleConsentRequired, kind: KindBool, defBool: func(Defaults) bool { return true }, validate: validateBool,
		page: PageGeneral, section: "analytics"},
	{key: KeyEmailSubjectPrefix, kind: KindString, defString: hardcoded(""), validate: maxLen(128),
		page: PageCustomization, section: "email"},
	{key: KeyEmailBodySignature, kind: KindString, defString: hardcoded(""), validate: maxLen(5000),
		page: PageCustomization, section: "email"},
	// Social link-card metadata (W4 consumes; distinct from the x_link
	// About-page key — twitter:site wants a handle, not a profile URL).
	{key: KeySocialMetaTwitterUsername, kind: KindString, defString: hardcoded(""), validate: validateOptionalTwitterUsername,
		page: PageGeneral, section: "social"},

	// Shipped-feature toggle batch (config-parity W8). Every key gates a
	// feature that already exists; enforcement is a provider-func seam or a
	// handler 403 feature_disabled gate at the documented apply point.
	// The yt-dlp platform-URL import path (imports_enabled stays the master
	// switch above it). Default ON: with no override the path is governed by
	// the boot capability alone (YTDLP_IMPORT_ENABLED wiring the resolver).
	{key: KeyImportHTTPEnabled, kind: KindBool, defBool: func(Defaults) bool { return true }, validate: validateBool,
		page: PageVOD, section: "imports"},
	{key: KeyChannelSyncEnabled, kind: KindBool, defBool: func(d Defaults) bool { return d.ChannelSyncEnabled }, validate: validateBool,
		page: PageVOD, section: "imports"},
	{key: KeyChannelSyncMaxPerUser, kind: KindInt,
		defInt: func(d Defaults) int64 { return d.ChannelSyncMaxPerUser }, validate: intRange(0, 10000),
		page: PageVOD, section: "imports"},
	// Whole minutes (there is no duration kind). The floor stops a typo from
	// re-listing every synced external channel more than every 5 minutes —
	// that load lands on someone else's platform — and the ceiling (7 days)
	// stops one from parking every sync. The default is the env value
	// (CHANNEL_SYNC_INTERVAL) and is not itself bound-checked, so an operator
	// who deliberately booted a faster cadence keeps it until they override.
	{key: KeyChannelSyncIntervalMinutes, kind: KindInt,
		defInt: func(d Defaults) int64 { return d.ChannelSyncIntervalMinutes }, validate: intRange(5, 10080),
		page: PageVOD, section: "imports"},
	// Same 1..100 as the CHANNEL_SYNC_BATCH boot validation, so a runtime write
	// can never reach a value the process would have refused to start with. The
	// ceiling bounds how many third-party uploads one pass can draft, enqueue
	// and charge against quota; 0 is rejected because it would list nothing.
	{key: KeyChannelSyncBatch, kind: KindInt,
		defInt: func(d Defaults) int64 { return d.ChannelSyncBatch }, validate: intRange(1, 100),
		page: PageVOD, section: "imports"},
	// Whole minutes. Every manual sync-now makes this instance re-list an
	// EXTERNAL channel, so the floor keeps the throttle on (1 minute; "off" is
	// CHANNEL_SYNC_COOLDOWN=0 at boot only) and the ceiling (one day) stops a
	// typo from locking every owner out of sync-now for weeks. The default is
	// the env value and is not itself bound-checked.
	{key: KeyChannelSyncCooldownMinutes, kind: KindInt,
		defInt: func(d Defaults) int64 { return d.ChannelSyncCooldownMinutes }, validate: intRange(1, 1440),
		page: PageVOD, section: "imports"},
	// Whole hours. The cap bounds the exponential backoff of a source that keeps
	// failing. The floor of 1 keeps a zero cap (which would reschedule a failing
	// source "now", every worker tick, against somebody else's server) out of
	// reach; the ceiling (30 days) stops a typo from parking a failing sync
	// effectively forever. The default is the env value and is not itself
	// bound-checked.
	{key: KeyChannelSyncBackoffMaxHours, kind: KindInt,
		defInt: func(d Defaults) int64 { return d.ChannelSyncBackoffMaxHours }, validate: intRange(1, 720),
		page: PageVOD, section: "imports"},
	// Storyboards default ON and have no env backing: the runtime setting is
	// the single operator control (generation additionally needs ffmpeg).
	{key: KeyStoryboardsEnabled, kind: KindBool, defBool: func(Defaults) bool { return true }, validate: validateBool,
		page: PageVOD, section: "storyboards"},
	// Video-card previews are a NEW playback capability and therefore both the
	// global gate and the default for users without an explicit preference start
	// OFF. The default never bypasses the global gate.
	{key: KeyVideoCardPreviewsEnabled, kind: KindBool, defBool: func(Defaults) bool { return false }, validate: validateBool,
		page: PageVOD, section: "playback"},
	{key: KeyVideoCardPreviewsDefaultEnabled, kind: KindBool, defBool: func(Defaults) bool { return false }, validate: validateBool,
		page: PageVOD, section: "playback"},
	{key: KeyTranscriptionEnabled, kind: KindBool, defBool: func(d Defaults) bool { return d.TranscriptionEnabled }, validate: validateBool,
		page: PageVOD, section: "transcription"},
	// Opt-in: transcription costs real compute, so auto-running it on every
	// upload is an operator decision. Effective only while transcription is.
	{key: KeyAutoTranscribeNewUploads, kind: KindBool, defBool: func(Defaults) bool { return false }, validate: validateBool,
		page: PageVOD, section: "transcription"},
	// User data portability (shipped internal/account flows). Both default ON
	// with no env backing — the runtime settings are the operator controls.
	{key: KeyUserImportEnabled, kind: KindBool, defBool: func(Defaults) bool { return true }, validate: validateBool,
		page: PageAdvanced, section: "user_data"},
	{key: KeyUserExportEnabled, kind: KindBool, defBool: func(Defaults) bool { return true }, validate: validateBool,
		page: PageAdvanced, section: "user_data"},
	{key: KeyUserExportExpirationHours, kind: KindInt,
		defInt: func(Defaults) int64 { return DefaultUserExportExpirationHours }, validate: intZeroOrRange(1, 8760),
		page: PageAdvanced, section: "user_data"},
	{key: KeyUserExportMaxQuotaBytes, kind: KindInt,
		defInt: func(Defaults) int64 { return 0 }, validate: intMin(0),
		page: PageAdvanced, section: "user_data"},
	// Channel cap (distinct from channel_sync_max_per_user — this caps
	// CHANNELS, that caps sync bindings). 0 = unlimited, the shipped default.
	{key: KeyMaxChannelsPerUser, kind: KindInt,
		defInt: func(Defaults) int64 { return 0 }, validate: intRange(0, 10000),
		page: PageGeneral, section: "channels"},

	// VOD transcoding runtime knobs & worker pools (config-parity W10).
	{key: KeyTranscodingEnabled, kind: KindBool, defBool: func(d Defaults) bool { return d.TranscodingEnabled }, validate: validateBool,
		page: PageVOD, section: "transcoding"},
	{key: KeyTranscodingResolutions, kind: KindList, defString: hardcoded(defaultTranscodingResolutions),
		validate: validateTranscodingResolutions,
		page:     PageVOD, section: "transcoding"},
	{key: KeyTranscodingMaxFPS, kind: KindInt,
		defInt: func(Defaults) int64 { return 0 }, validate: intZeroOrRange(24, 240),
		page: PageVOD, section: "transcoding"},
	{key: KeyTranscodingThreads, kind: KindInt,
		defInt: func(Defaults) int64 { return 0 }, validate: intZeroOrRange(1, 64),
		page: PageVOD, section: "transcoding"},
	{key: KeyTranscodingConcurrency, kind: KindInt,
		defInt: func(Defaults) int64 { return 1 }, validate: intRange(1, 16),
		page: PageVOD, section: "transcoding"},
	{key: KeyTranscodingOriginalResolution, kind: KindBool, defBool: func(Defaults) bool { return false }, validate: validateBool,
		page: PageVOD, section: "transcoding"},
	{key: KeyImportJobsConcurrency, kind: KindInt,
		defInt: func(Defaults) int64 { return 1 }, validate: intRange(1, 16),
		page: PageVOD, section: "imports"},
	// Default ON: the shipped allow-list already included the extended
	// container set (documented deviation from PeerTube's off default).
	{key: KeyUploadAdditionalExtensionsEnabled, kind: KindBool, defBool: func(Defaults) bool { return true }, validate: validateBool,
		page: PageVOD, section: "uploads"},
	// Default OFF: replacement is a NEW capability (W14), not shipped
	// behaviour (PT parity: video_file.update.enabled defaults off too).
	{key: KeyVideoReplaceEnabled, kind: KindBool, defBool: func(Defaults) bool { return false }, validate: validateBool,
		page: PageVOD, section: "uploads"},

	// Live streaming enforcement knobs (config-parity W11). None have env
	// backing: the runtime settings are the operator controls. Replay defaults
	// ON (the shipped behaviour — replay has always been available when a
	// stream opts in); the save-replay default and every limit default to the
	// shipped "off"/unlimited state.
	{key: KeyLiveAllowReplay, kind: KindBool, defBool: func(Defaults) bool { return true }, validate: validateBool,
		page: PageLive, section: "replay"},
	{key: KeyLiveDefaultSaveReplay, kind: KindBool, defBool: func(Defaults) bool { return false }, validate: validateBool,
		page: PageLive, section: "replay"},
	{key: KeyLiveMaxInstanceLives, kind: KindInt,
		defInt: func(Defaults) int64 { return 0 }, validate: intRange(0, 10000),
		page: PageLive, section: "limits"},
	{key: KeyLiveMaxUserLives, kind: KindInt,
		defInt: func(Defaults) int64 { return 0 }, validate: intRange(0, 10000),
		page: PageLive, section: "limits"},
	// 0 = no limit; otherwise 1 minute .. 30 days (the watchdog sweeps every
	// ~30s, so sub-minute limits would be noise).
	{key: KeyLiveMaxDurationSecs, kind: KindInt,
		defInt: func(Defaults) int64 { return 0 }, validate: intZeroOrRange(60, 2592000),
		page: PageLive, section: "limits"},
	// Session-recording retention (LIVE_RECORDING_RETENTION), whole hours — the
	// worker sweeps hourly, so finer units would promise precision it cannot
	// deliver. 0 stays legal: it is the documented delete-on-publish mode, and
	// the sweep does nothing there. Ceiling one year. THIS IS A DELETE KNOB:
	// lowering it (or raising it from 0) makes the next sweep delete every
	// recording older than the new window, including originals kept as the only
	// copy of a failed or replay-disabled broadcast. The default is the env
	// value, rounded up, and is not itself bound-checked.
	{key: KeyLiveRecordingRetentionHours, kind: KindInt,
		defInt: func(d Defaults) int64 { return d.LiveRecordingRetentionHours }, validate: intRange(0, 8760),
		page: PageLive, section: "replay"},

	// Audit-trail retention (AUDIT_LOG_RETENTION), whole days. The env value is a
	// FLOOR: validateIn refuses anything that would delete sooner (see
	// validateAuditRetentionFloor), so an admin can lengthen the trail and never
	// shorten what the operator set. 0 = keep forever, legal on its own because it
	// is the longest window. When the env is 0 the setting is inert (only 0 passes).
	{key: KeyAuditLogRetentionDays, kind: KindInt,
		defInt: func(d Defaults) int64 { return d.AuditLogRetentionDays }, validate: intRange(0, 36500),
		validateIn: validateAuditRetentionFloor,
		page:       PageAdvanced, section: "audit"},

	// Federation policy gates (config-parity W12). None have env backing: the
	// runtime settings are the operator controls, defaults keep the shipped
	// behaviour. All gate the ActivityPub inbox only (ATProto is outbound-only;
	// see the key-constant comments).
	{key: KeyFederationAcceptRemoteComments, kind: KindBool, defBool: func(Defaults) bool { return true }, validate: validateBool,
		page: PageFederation, section: "comments"},
	{key: KeyFederationAllowChannelFollowers, kind: KindBool, defBool: func(Defaults) bool { return true }, validate: validateBool,
		page: PageFederation, section: "followers"},
	{key: KeyFederationFollowerApproval, kind: KindBool, defBool: func(Defaults) bool { return false }, validate: validateBool,
		page: PageFederation, section: "followers"},
	{key: KeyFederationAutoFollowBack, kind: KindBool, defBool: func(Defaults) bool { return false }, validate: validateBool,
		page: PageFederation, section: "followers"},

	// Remote-URI search gates (config-parity W13). No env backing: the runtime
	// settings are the operator controls. Logged-in resolution defaults ON
	// (PT parity), anonymous defaults OFF (SSRF/abuse surface).
	{key: KeySearchRemoteURIUsers, kind: KindBool, defBool: func(Defaults) bool { return true }, validate: validateBool,
		page: PageFederation, section: "search"},
	{key: KeySearchRemoteURIAnonymous, kind: KindBool, defBool: func(Defaults) bool { return false }, validate: validateBool,
		page: PageFederation, section: "search"},

	// Sign-up & new users (config-parity W7). None have env backing: the
	// runtime settings are the operator controls, defaults keep the shipped
	// behaviour (no verification hold, no user limit, no age attestation, no
	// daily quota, history on for new accounts).
	{key: KeyRegistrationRequireEmailVerification, kind: KindBool, defBool: func(Defaults) bool { return false }, validate: validateBool,
		page: PageGeneral, section: "signup"},
	{key: KeyRegistrationUserLimit, kind: KindInt,
		defInt: func(Defaults) int64 { return 0 }, validate: intMin(0),
		page: PageGeneral, section: "signup"},
	// 0 = disabled; otherwise a plausible human age (PT's own default is 16).
	{key: KeyRegistrationMinimumAge, kind: KindInt,
		defInt: func(Defaults) int64 { return 0 }, validate: intZeroOrRange(1, 150),
		page: PageGeneral, section: "signup"},
	{key: KeyNewUserHistoryEnabled, kind: KindBool, defBool: func(Defaults) bool { return true }, validate: validateBool,
		page: PageGeneral, section: "signup"},
	// The daily quota lives with the other storage limits on the VOD page.
	{key: KeyDefaultUserDailyQuotaBytes, kind: KindInt,
		defInt: func(Defaults) int64 { return 0 }, validate: intMin(0),
		page: PageVOD, section: "uploads"},

	// Search & recommendations (search-service W4). Defaults preserve the shipped
	// behaviour: fully on, simple mode. A change to any of these enqueues a
	// search.config_updated (handled in the admin settings handler).
	{key: KeySearchMode, kind: KindEnum, defString: hardcoded(DefaultSearchMode),
		options: SearchModeOptions, validate: enumOf(SearchModeOptions),
		page: PageAdvanced, section: "search"},
	{key: KeySearchSuggestionsEnabled, kind: KindBool, defBool: func(Defaults) bool { return true }, validate: validateBool,
		page: PageAdvanced, section: "search"},
	{key: KeyPersonalizedSearchEnabled, kind: KindBool, defBool: func(Defaults) bool { return true }, validate: validateBool,
		page: PageAdvanced, section: "search"},
	{key: KeyPersonalizedRecommendationsEnabled, kind: KindBool, defBool: func(Defaults) bool { return true }, validate: validateBool,
		page: PageAdvanced, section: "search"},
	{key: KeySearchHistoryEnabled, kind: KindBool, defBool: func(Defaults) bool { return true }, validate: validateBool,
		page: PageAdvanced, section: "search"},
	{key: KeySearchEventRetentionDays, kind: KindInt,
		defInt: func(Defaults) int64 { return 90 }, validate: intRange(1, 365),
		page: PageAdvanced, section: "search"},
	{key: KeySearchMinQueryUserCount, kind: KindInt,
		defInt: func(Defaults) int64 { return 3 }, validate: intRange(1, 100),
		page: PageAdvanced, section: "search"},

	// search_service_enabled: the W9 routing-policy toggle. Default true (use the
	// smart search service whenever it is wired). Same advanced/search placement as
	// the W4 keys, but deliberately NOT in SearchSettingKeys — flipping it changes
	// core-side routing only, never the search service's own config.
	{key: KeySearchServiceEnabled, kind: KindBool, defBool: func(Defaults) bool { return true }, validate: validateBool,
		page: PageAdvanced, section: "search"},

	// Direct object delivery (phase-2 storage item 6). Advanced page, its own
	// 'delivery' section — the metadata-driven admin UI auto-renders it, so this
	// entry is the whole admin surface.
	{key: KeyDeliveryPresignEnabled, kind: KindBool, defBool: func(Defaults) bool { return false }, validate: validateBool,
		page: PageAdvanced, section: "delivery"},

	// CDN delivery (phase-4 delivery item 2). Same page, same section and same
	// default-off posture as the presign toggle above — the two are the same
	// kind of decision about the same requests, and an operator triaging "where
	// are my bytes coming from" should find both levers in one place.
	{key: KeyDeliveryCDNEnabled, kind: KindBool, defBool: func(Defaults) bool { return false }, validate: validateBool,
		page: PageAdvanced, section: "delivery"},

	// Peer-mirror (IPFS gateway) delivery. Same page and section as its two
	// siblings — an operator triaging "where are my bytes coming from" finds all
	// three levers together — but its default is DERIVED from IPFS_ENABLED rather
	// than hardcoded false, because gateway redirects are already what an
	// IPFS-enabled instance does. See the key's comment.
	{key: KeyDeliveryIPFSEnabled, kind: KindBool, defBool: func(d Defaults) bool { return d.IPFSEnabled }, validate: validateBool,
		page: PageAdvanced, section: "delivery"},

	// Playback quality telemetry (phase-4 delivery item 4). Same page and same
	// section as the two delivery toggles: an operator asking "where are my
	// bytes coming from" and an operator asking "and is it any good" are the
	// same operator, in the same minute. Default ON — see the key's comment.
	{key: KeyQoECollectionEnabled, kind: KindBool, defBool: func(Defaults) bool { return true }, validate: validateBool,
		page: PageAdvanced, section: "delivery"},

	// Verified IPFS playback (see the keys' comment). One section, so the four
	// knobs the owner was promised are found together. Floors: a daily budget
	// under 1 GiB cannot enrol a typical video, and a viewer ceiling under
	// 1 Mbit/s cannot play the lowest rendition.
	{key: KeyIPFSReferenceHoldbackDays, kind: KindInt,
		defInt: func(Defaults) int64 { return DefaultIPFSReferenceHoldbackDays }, validate: intRange(0, 365),
		page: PageAdvanced, section: "ipfs_reference"},
	{key: KeyIPFSReferenceDailyBudgetBytes, kind: KindInt,
		defInt: func(Defaults) int64 { return DefaultIPFSReferenceDailyBudgetBytes }, validate: intMin(1 << 30),
		page: PageAdvanced, section: "ipfs_reference"},
	{key: KeyIPFSReferenceGatewayBytesPerSecond, kind: KindInt,
		defInt: func(Defaults) int64 { return DefaultIPFSReferenceGatewayBytesPerSecond }, validate: intMin(125_000),
		page: PageAdvanced, section: "ipfs_reference"},
	{key: KeyPlayerIPFSVerifiedDefault, kind: KindBool, defBool: func(Defaults) bool { return false }, validate: validateBool,
		page: PageAdvanced, section: "ipfs_reference"},
}

var specByKey = func() map[string]spec {
	m := make(map[string]spec, len(specs))
	for _, sp := range specs {
		m[sp.key] = sp
	}
	return m
}()

// KindOf reports a key's value kind and whether the key is a recognised mutable
// setting. The HTTP layer uses it to shape/validate the PATCH payload.
func KindOf(key string) (Kind, bool) {
	sp, ok := specByKey[key]
	if !ok {
		return "", false
	}
	return sp.kind, true
}

// Validate answers "would this value be accepted for this key?" WITHOUT writing
// anything, against the one registry Apply enforces. It is the exported half of
// the rule the admin UI used to keep a hand-copied second copy of: a frontend
// that re-implements "a hex colour looks like this" drifts from the server the
// first time either side is edited, and the operator finds out through a 422 on
// save. Everything that validates a candidate value — the dry-run endpoint, the
// PATCH, a wizard — goes through here.
//
// value is the NORMALISED string form the overlay stores ("true"/"false" for
// bool keys, a decimal for int keys, a compact JSON array for list keys), which
// is what the HTTP layer's type-coercion switch already produces. An unknown key
// is a *ValidationError like any other rejection, so a caller has one shape to
// render.
func Validate(key, value string) error {
	sp, ok := specByKey[key]
	if !ok {
		return &ValidationError{Key: key, Message: "unknown setting"}
	}
	if err := sp.validate(value); err != nil {
		return &ValidationError{Key: key, Message: err.Error()}
	}
	return nil
}

// Validate is the package-level Validate plus the rules that depend on this
// instance's boot config (an env-derived floor, today audit_log_retention_days).
// Apply and the dry-run endpoint go through it so the answer to "would this be
// accepted?" is the answer the write gives.
func (s *Service) Validate(key, value string) error {
	if err := Validate(key, value); err != nil {
		return err
	}
	if sp := specByKey[key]; sp.validateIn != nil {
		if err := sp.validateIn(s.defaults, value); err != nil {
			return &ValidationError{Key: key, Message: err.Error()}
		}
	}
	return nil
}

// validateAuditRetentionFloor REJECTS (422) rather than clamps a value below the
// AUDIT_LOG_RETENTION floor. Clamping would answer 200 and report a window the
// system is not enforcing: an admin who types 30 believing the trail is now kept
// 30 days would be told it worked while the operator's longer window silently
// stayed in force. Refusing tells them the truth and names the floor. The
// effective value is clamped again at read time (EffectiveAuditRetention) for
// overrides stored before the operator raised the env value.
func validateAuditRetentionFloor(d Defaults, v string) error {
	n, err := parseIntValue(v)
	if err != nil {
		return err
	}
	if n == 0 {
		return nil // keep forever: never shorter than any floor
	}
	if d.AuditLogRetentionDays == 0 {
		return errors.New("AUDIT_LOG_RETENTION=0 keeps the audit trail forever, which no number of days can lengthen; this setting has no effect (0 is the only accepted value)")
	}
	if n < d.AuditLogRetentionDays {
		return fmt.Errorf("must be 0 (keep forever) or at least %d days: AUDIT_LOG_RETENTION is the floor and can only be lengthened here", d.AuditLogRetentionDays)
	}
	return nil
}

// ValidationError is a per-key validation failure the HTTP layer maps to a 422
// field error (Field = Key). A batch that breaks several keys returns one of
// these PER KEY, joined — errors.As still finds the first, and a caller that
// wants them all walks Unwrap() []error (the config package's shape).
type ValidationError struct {
	Key     string
	Message string
}

func (e *ValidationError) Error() string { return e.Key + ": " + e.Message }

// Repository is the data access the settings service needs. *sqlcgen.Queries
// satisfies it directly; tests substitute an in-memory fake.
type Repository interface {
	ListInstanceSettings(ctx context.Context) ([]sqlcgen.InstanceSetting, error)
	UpsertInstanceSetting(ctx context.Context, arg sqlcgen.UpsertInstanceSettingParams) error
	DeleteInstanceSetting(ctx context.Context, key string) (int64, error)
}

// Option customises the Service.
type Option func(*Service)

// WithVersionBump wires the cross-replica invalidation seam (see
// internal/settingsversion). This service's cache is reloaded after its own
// writes, which is correct for one process and WRONG for N: without this hook
// an admin change takes effect on the single replica that served the PATCH and
// the rest keep serving their boot-time values until restart. bump advances a
// shared counter every other replica polls. A nil bump (single-process wiring,
// unit fakes) disables the announcement.
func WithVersionBump(bump func(ctx context.Context) error) Option {
	return func(s *Service) { s.bump = bump }
}

// Service resolves effective instance settings from the config defaults + the
// DB overlay. It is safe for concurrent use.
type Service struct {
	repo     Repository
	defaults Defaults
	bump     func(ctx context.Context) error

	mu    sync.RWMutex
	cache map[string]string // key -> raw override value; absent = use default
}

// NewService builds the settings service with its config-derived defaults. Call
// Load once at boot (and it reloads itself after each write) to populate the
// override cache.
func NewService(repo Repository, defaults Defaults, opts ...Option) *Service {
	s := &Service{repo: repo, defaults: defaults, cache: map[string]string{}}
	for _, o := range opts {
		o(s)
	}
	return s
}

// Load (re)reads every override row into the in-memory cache. It is called once
// at boot and again after each successful write (cache invalidation + reload).
func (s *Service) Load(ctx context.Context) error {
	rows, err := s.repo.ListInstanceSettings(ctx)
	if err != nil {
		return err
	}
	m := make(map[string]string, len(rows))
	for _, r := range rows {
		if _, ok := specByKey[r.Key]; !ok {
			continue // ignore unknown/legacy keys defensively
		}
		m[r.Key] = r.Value
	}
	s.mu.Lock()
	s.cache = m
	s.mu.Unlock()
	return nil
}

// override returns the raw override value for key and whether one is set.
func (s *Service) override(key string) (string, bool) {
	s.mu.RLock()
	v, ok := s.cache[key]
	s.mu.RUnlock()
	return v, ok
}

// Overridden reports whether an admin has SET this key, as opposed to it
// resolving to its config-derived default.
//
// It exists for the keys whose default is derived from an env var, where "the
// admin has not touched this" and "the admin set it to the same value the env
// says" must be told apart by the caller. delivery_ipfs_enabled is the case that
// forced it: its default is IPFS_ENABLED, and that default is resolved from a
// Defaults struct EVERY caller of NewService has to populate by hand — cmd/api
// and the httpapi test overlay each build their own. One of them forgetting a
// field silently turns a feature off, which is the same shape as a compose
// `:-` fallback shadowing a Go default. Reading this instead lets the caller
// fall back to ITS OWN config, which it cannot forget to have.
func (s *Service) Overridden(key string) bool {
	if _, ok := specByKey[key]; !ok {
		return false
	}
	_, set := s.override(key)
	return set
}

// Bool returns the effective boolean value for a bool-kind key: the DB override
// if present, else the config default. An unknown key returns false.
func (s *Service) Bool(key string) bool {
	sp, ok := specByKey[key]
	if !ok || sp.kind != KindBool {
		return false
	}
	if raw, set := s.override(key); set {
		return raw == "true"
	}
	return sp.defBool(s.defaults)
}

// OverrideRaw returns the stored override text for key, exactly as persisted
// (including values Bool would read as false because they are not "true").
// Callers whose safe default is the opposite of false use it to fail closed.
func (s *Service) OverrideRaw(key string) (string, bool) {
	return s.override(key)
}

// String returns the effective string value for a string- or enum-kind key:
// the DB override if present, else the config default. An unknown key (or a
// bool/list key) returns "".
func (s *Service) String(key string) string {
	sp, ok := specByKey[key]
	if !ok || (sp.kind != KindString && sp.kind != KindEnum) {
		return ""
	}
	if raw, set := s.override(key); set {
		return raw
	}
	return sp.defString(s.defaults)
}

// Int returns the effective value for an int-kind key: the DB override if
// present and parseable, else the config default. An unknown or non-int key
// returns 0. A stored value that fails to parse (only reachable via a manual DB
// edit — Apply validates every write) falls back to the default, mirroring the
// defensive posture of Strings.
func (s *Service) Int(key string) int64 {
	sp, ok := specByKey[key]
	if !ok || sp.kind != KindInt {
		return 0
	}
	if raw, set := s.override(key); set {
		if v, err := strconv.ParseInt(raw, 10, 64); err == nil {
			return v
		}
	}
	return sp.defInt(s.defaults)
}

// SoftwareNameHidden reports the white-label gate
// (KeyBrandingHideSoftwareName): true when no surface a visitor, a signed-in
// user or a mail recipient reads may name the software or attribute itself to
// it. It is the single place that key is spelled outside the registry, so every
// gate — the HTTP layer's effective accessor and the donation service's seam —
// asks the same question of the same overlay.
func (s *Service) SoftwareNameHidden() bool {
	return s.Bool(KeyBrandingHideSoftwareName)
}

// AttributionName is the name to show a reader who has to be told WHOSE
// software or service they are dealing with — today the client_name on the
// ATProto/Bluesky consent screen, which a third party renders for a user who is
// about to grant this deployment access to their account.
//
// Normally that is the software's own name. When the operator white-labels the
// instance (KeyBrandingHideSoftwareName) the EFFECTIVE instance name stands in:
// such a surface has to name somebody, and the instance is who the user is
// actually authorising. The final fallback is unreachable in practice
// (instance_name validates non-empty and defaults to INSTANCE_NAME) and only
// guards against naming nobody at all.
func (s *Service) AttributionName() string {
	if !s.SoftwareNameHidden() {
		return branding.SoftwareName
	}
	if name := strings.TrimSpace(s.String(KeyInstanceName)); name != "" {
		return name
	}
	return branding.SoftwareName
}

// Strings returns the effective value for a list-kind key: the DB override
// (stored as a canonical JSON array) if present, else the default. An unknown
// or non-list key — or an unparseable stored value — returns an empty list.
// Always non-nil, so callers marshal [] rather than null.
func (s *Service) Strings(key string) []string {
	sp, ok := specByKey[key]
	if !ok || sp.kind != KindList {
		return []string{}
	}
	raw, set := s.override(key)
	if !set {
		raw = sp.defString(s.defaults)
	}
	items, err := parseList(raw)
	if err != nil {
		return []string{}
	}
	return items
}

// Effective is one setting's resolved state for the admin GET response: the
// effective value (string, bool, or []string per kind), the config default,
// whether the DB currently overrides it, and — for enum kinds — the allowed
// option set.
type Effective struct {
	Key        string
	Kind       Kind
	Value      any // string (KindString/KindEnum), bool (KindBool), or []string (KindList)
	Default    any // same type as Value
	Overridden bool
	Options    []string // enum kinds only; nil otherwise
	// Page/Section are the admin-IA placement metadata (config-parity W1): the
	// admin-config page this key renders on and its in-page section.
	Page    string
	Section string
}

// Snapshot returns every mutable setting's effective state, in the canonical
// registry order (deterministic for clients + tests).
func (s *Service) Snapshot() []Effective {
	out := make([]Effective, 0, len(specs))
	for _, sp := range specs {
		_, overridden := s.override(sp.key)
		e := Effective{Key: sp.key, Kind: sp.kind, Overridden: overridden, Options: sp.options,
			Page: sp.page, Section: sp.section}
		switch sp.kind {
		case KindBool:
			e.Value = s.Bool(sp.key)
			e.Default = sp.defBool(s.defaults)
		case KindInt:
			e.Value = s.Int(sp.key)
			e.Default = sp.defInt(s.defaults)
		case KindList:
			e.Value = s.Strings(sp.key)
			def, err := parseList(sp.defString(s.defaults))
			if err != nil {
				def = []string{}
			}
			e.Default = def
		default:
			e.Value = s.String(sp.key)
			e.Default = sp.defString(s.defaults)
		}
		out = append(out, e)
	}
	return out
}

// sortedKeys returns a batch's keys in lexical order, so the collected
// validation errors come back in the same order on every run — Go's map
// iteration is randomised, and a form that renders its errors in a different
// sequence each save looks broken.
func sortedKeys(updates map[string]Update) []string {
	keys := make([]string, 0, len(updates))
	for k := range updates {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

// Update is one setting change: Value is the normalised string to store
// ("true"/"false" for bool keys), or Delete=true to remove the override and
// fall back to the config default.
type Update struct {
	Value  string
	Delete bool
}

// Apply validates and applies a batch of setting changes, then reloads the
// cache so the overlay reflects them. Validation runs across the whole batch
// first (all-or-nothing on validation) and reports EVERY offending key, joined,
// rather than the first one the map iteration happened to reach — a form that
// submits eight fields and gets one error back, at random, is a form the
// operator has to save eight times. A persisted write that fails surfaces its
// raw error. An empty batch is a no-op. updatedBy is the acting admin (stamped
// on each row).
func (s *Service) Apply(ctx context.Context, updates map[string]Update, updatedBy uuid.UUID) error {
	if len(updates) == 0 {
		return nil
	}
	// Validate the entire batch before persisting anything. Keys are visited in
	// sorted order so a multi-key failure reads the same way twice.
	var invalid []error
	for _, key := range sortedKeys(updates) {
		if updates[key].Delete {
			// Clearing an override needs the key to exist, not the value to be
			// valid — there is no value.
			if _, ok := specByKey[key]; !ok {
				invalid = append(invalid, &ValidationError{Key: key, Message: "unknown setting"})
			}
			continue
		}
		if err := s.Validate(key, updates[key].Value); err != nil {
			invalid = append(invalid, err)
		}
	}
	if len(invalid) > 0 {
		return errors.Join(invalid...)
	}
	// Persist. updated_by survives the admin's later deletion (ON DELETE SET NULL).
	by := pgtype.UUID{Bytes: updatedBy, Valid: updatedBy != uuid.Nil}
	for key, u := range updates {
		if u.Delete {
			if _, err := s.repo.DeleteInstanceSetting(ctx, key); err != nil {
				return err
			}
			continue
		}
		if err := s.repo.UpsertInstanceSetting(ctx, sqlcgen.UpsertInstanceSettingParams{
			Key:       key,
			Value:     u.Value,
			UpdatedBy: by,
		}); err != nil {
			return err
		}
	}
	// Tell the other replicas. This is deliberately NOT best-effort: the rows
	// have landed, but a bump that failed means every other api process keeps
	// serving the previous values with nothing to notice — the silent 1-of-N
	// staleness the counter exists to remove. Surfacing it lets the admin
	// retry, and re-submitting the same batch is idempotent.
	//
	// Not folded into a transaction with the writes above because there is no
	// transaction to fold it into: Apply persists key by key. A bump that
	// lands without its writes is harmless (one redundant reload everywhere);
	// the ordering here — writes first — is what matters, so a poller that
	// sees the new number always finds the new rows.
	if s.bump != nil {
		if err := s.bump(ctx); err != nil {
			return err
		}
	}
	return s.Load(ctx)
}

// --- value validators (operate on the normalised string form) ---

func validateBool(v string) error {
	if v != "true" && v != "false" {
		return errors.New("must be a boolean")
	}
	return nil
}

// parseIntValue decodes the normalised decimal string form of an int-kind value
// and enforces the shared upper bound (maxSafeInt) so it round-trips through a
// client's JS double without precision loss.
func parseIntValue(v string) (int64, error) {
	n, err := strconv.ParseInt(v, 10, 64)
	if err != nil {
		return 0, errors.New("must be an integer")
	}
	if n > maxSafeInt {
		return 0, fmt.Errorf("must be at most %d", maxSafeInt)
	}
	return n, nil
}

// intMin returns a validator accepting any integer >= min.
func intMin(min int64) func(string) error {
	msg := fmt.Sprintf("must be an integer >= %d", min)
	return func(v string) error {
		n, err := parseIntValue(v)
		if err != nil {
			return err
		}
		if n < min {
			return errors.New(msg)
		}
		return nil
	}
}

// intRange returns a validator accepting an integer in [min, max].
func intRange(min, max int64) func(string) error {
	msg := fmt.Sprintf("must be an integer between %d and %d", min, max)
	return func(v string) error {
		n, err := parseIntValue(v)
		if err != nil {
			return err
		}
		if n < min || n > max {
			return errors.New(msg)
		}
		return nil
	}
}

// intZeroOrRange returns a validator accepting 0 (the "unlimited"/"no cap"
// sentinel used by the operational limits) or an integer in [min, max].
func intZeroOrRange(min, max int64) func(string) error {
	msg := fmt.Sprintf("must be 0 or an integer between %d and %d", min, max)
	return func(v string) error {
		n, err := parseIntValue(v)
		if err != nil {
			return err
		}
		if n == 0 {
			return nil
		}
		if n < min || n > max {
			return errors.New(msg)
		}
		return nil
	}
}

// validateInstanceName bounds the instance name and rejects the invisible
// characters that turn a display name into a spoofing tool.
//
// This matters more than it did: the name now reaches surfaces this instance does
// not render. A white-labelled instance puts it in the ATProto/Bluesky consent
// screen's client_name (see Service.AttributionName), i.e. a THIRD PARTY's
// security-relevant UI, where a bidi override or a zero-width joiner can make one
// name read as another and a control character can break the layout around it.
// Rejecting them at the write is the only place the whole system agrees on.
//
// Internal whitespace is deliberately NOT collapsed — "My   Tube" is a legal, if
// odd, choice — and the 100-BYTE cap is kept as-is.
func validateInstanceName(v string) error {
	v = strings.TrimSpace(v)
	if v == "" {
		return errors.New("must not be empty")
	}
	if len(v) > 100 {
		return errors.New("must be at most 100 characters")
	}
	for _, r := range v {
		switch {
		// C0 and C1 controls. Trim already removed the leading/trailing ones;
		// these are the embedded newlines, NULs and escapes.
		case r < 0x20, r == 0x7f, r >= 0x80 && r <= 0x9f:
			return errors.New("must not contain control characters")
		// Zero-width and directional-marker characters: invisible, so two
		// different names can render identically.
		case r >= 0x200b && r <= 0x200f:
			return errors.New("must not contain zero-width or direction-marking characters")
		// Bidi embedding/override controls (LRE…RLO, PDF) and the isolates
		// (LRI…PDI): these reorder the text around them, which is how a name is
		// made to read as something else entirely.
		case r >= 0x202a && r <= 0x202e, r >= 0x2066 && r <= 0x2069:
			return errors.New("must not contain bidirectional formatting characters")
		}
	}
	return nil
}

// validateDescription bounds the long (markdown) instance description.
func validateDescription(v string) error { return maxLen(10000)(v) }

// MaxDocumentVersionLen bounds terms_version / privacy_version; the same bound
// is a CHECK on user_consents.version, where every accepted label is stored.
const MaxDocumentVersionLen = 64

// validateDocumentVersion accepts a short printable label, or empty for none.
func validateDocumentVersion(v string) error {
	if len(v) > MaxDocumentVersionLen {
		return fmt.Errorf("must be at most %d characters", MaxDocumentVersionLen)
	}
	for _, r := range v {
		if !unicode.IsPrint(r) {
			return errors.New("must not contain control characters or line breaks")
		}
	}
	return nil
}

// maxLen returns a validator accepting any string up to n characters (bytes,
// like the other length limits here). Empty is always fine — it clears the
// text back to nothing.
func maxLen(n int) func(string) error {
	msg := fmt.Sprintf("must be at most %d characters", n)
	return func(v string) error {
		if len(v) > n {
			return errors.New(msg)
		}
		return nil
	}
}

// validateLanguageID requires a known taxonomy language id (the GET
// /videos/config source). Clearing back to the default is done via null, not
// an empty string, so empty is invalid here.
func validateLanguageID(v string) error {
	if !video.IsLanguage(v) {
		return errors.New("must be a known language id")
	}
	return nil
}

// enumOf returns a validator accepting exactly one of options.
func enumOf(options []string) func(string) error {
	msg := "must be one of " + strings.Join(options, ", ")
	return func(v string) error {
		for _, o := range options {
			if v == o {
				return nil
			}
		}
		return errors.New(msg)
	}
}

// listOf returns a validator for a list-kind value: the normalised string must
// be a canonical JSON array of strings, each item passing the taxonomy check.
func listOf(valid func(string) bool, itemName string) func(string) error {
	return func(v string) error {
		items, err := parseList(v)
		if err != nil {
			return errors.New("must be an array of strings")
		}
		for _, it := range items {
			if !valid(it) {
				return fmt.Errorf("unknown %s %q", itemName, it)
			}
		}
		return nil
	}
}

// parseCustomCategory reads one "<id>:<label>" entry of
// KeyInstanceCustomCategories. The id is numeric so it can carry a PeerTube
// category id across an import unchanged; the label is everything after the
// FIRST colon, so a label may itself contain one.
func parseCustomCategory(entry string) (video.ConfigOption, error) {
	id, label, found := strings.Cut(entry, ":")
	id, label = strings.TrimSpace(id), strings.TrimSpace(label)
	if !found || id == "" || label == "" {
		return video.ConfigOption{}, fmt.Errorf("category %q must be \"<id>:<label>\"", entry)
	}
	for _, r := range id {
		if r < '0' || r > '9' {
			return video.ConfigOption{}, fmt.Errorf("category id %q must be numeric", id)
		}
	}
	return video.ConfigOption{ID: id, Label: label}, nil
}

// validateCustomCategories checks every entry parses and that no id repeats — a
// duplicate id would make the effective taxonomy depend on iteration order.
func validateCustomCategories(v string) error {
	items, err := parseList(v)
	if err != nil {
		return errors.New("must be an array of strings")
	}
	seen := make(map[string]struct{}, len(items))
	for _, it := range items {
		opt, err := parseCustomCategory(it)
		if err != nil {
			return err
		}
		if _, dup := seen[opt.ID]; dup {
			return fmt.Errorf("duplicate category id %q", opt.ID)
		}
		seen[opt.ID] = struct{}{}
	}
	return nil
}

// Categories returns the taxonomy this instance actually offers: the
// operator-defined set when one is configured, otherwise the built-in list.
// A nil Service answers with the built-ins so callers without settings wired
// (tests, one-shot tools) behave as they did before this setting existed.
func (s *Service) Categories() []video.ConfigOption {
	if s == nil {
		return video.Categories
	}
	custom := s.Strings(KeyInstanceCustomCategories)
	if len(custom) == 0 {
		return video.Categories
	}
	out := make([]video.ConfigOption, 0, len(custom))
	for _, it := range custom {
		// Validation ran at write time; a malformed entry here would mean the
		// stored value was edited around it. Skip it rather than fail closed —
		// dropping the whole taxonomy would take every category with it.
		if opt, err := parseCustomCategory(it); err == nil {
			out = append(out, opt)
		}
	}
	if len(out) == 0 {
		return video.Categories
	}
	return out
}

// IsCategory reports whether id belongs to the taxonomy this instance offers.
// Prefer this over video.IsCategory anywhere an instance is in scope: the
// package-level function only knows the built-ins.
func (s *Service) IsCategory(id string) bool {
	for _, o := range s.Categories() {
		if o.ID == id {
			return true
		}
	}
	return false
}

// emptyList is the canonical stored form of an empty list value.
const emptyList = "[]"

// parseList decodes a stored list value (a JSON array of strings). The result
// is always non-nil on success.
func parseList(raw string) ([]string, error) {
	var items []string
	if err := json.Unmarshal([]byte(raw), &items); err != nil {
		return nil, err
	}
	if items == nil {
		items = []string{}
	}
	return items, nil
}

// FormatList normalises a list value to its canonical stored form (a compact
// JSON array of strings). Exported for the HTTP layer, which shapes the PATCH
// payload into Updates.
func FormatList(items []string) string {
	if items == nil {
		items = []string{}
	}
	b, err := json.Marshal(items)
	if err != nil {
		return emptyList // unreachable for []string; defensive
	}
	return string(b)
}

// validateOptionalURL accepts the empty string (clears the link) or a bounded
// absolute http(s) URL with a host.
func validateOptionalURL(v string) error {
	if strings.TrimSpace(v) == "" {
		return nil
	}
	if len(v) > 2000 {
		return errors.New("must be at most 2000 characters")
	}
	u, err := url.Parse(v)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return errors.New("must be an absolute http(s) URL")
	}
	return nil
}

// validateOptionalVASTTagURL validates public browser configuration, never a server fetch target.
func validateOptionalVASTTagURL(v string) error {
	if v == "" {
		return nil
	}
	if len(v) > 2000 || strings.Contains(v, "#") || strings.IndexFunc(v, unicode.IsSpace) >= 0 {
		return errors.New("must be at most 2000 bytes without whitespace or fragments")
	}
	u, err := url.Parse(v)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Hostname() == "" || u.User != nil {
		return errors.New("must be an absolute HTTP(S) URL without credentials")
	}
	return nil
}

// validateOptionalUUID accepts the empty string (no video picked / clears the
// pick) or a well-formed UUID — the featured banner's video reference. The
// referenced video's existence and public+published visibility are enforced at
// render time (fail-safe), not here, so a picked-then-deleted video is not a
// validation error.
func validateOptionalUUID(v string) error {
	if v == "" {
		return nil
	}
	if _, err := uuid.Parse(v); err != nil {
		return errors.New("must be a valid video id (UUID) or empty")
	}
	return nil
}

// hexColorRe matches a 6-digit CSS hex color ("#rrggbb").
var hexColorRe = regexp.MustCompile(`^#[0-9a-fA-F]{6}$`)

var googleMeasurementIDRe = regexp.MustCompile(`^G-[A-Z0-9]{4,20}$`)

func validateOptionalGoogleMeasurementID(v string) error {
	if v != "" && !googleMeasurementIDRe.MatchString(v) {
		return errors.New("must be empty or G- followed by 4–20 uppercase letters or digits")
	}
	return nil
}

// validateOptionalHexColor accepts the empty string (no primary-color
// override) or a strict 6-digit hex color.
func validateOptionalHexColor(v string) error {
	if v == "" {
		return nil
	}
	if !hexColorRe.MatchString(v) {
		return errors.New(`must be a hex color like "#0f62fe"`)
	}
	return nil
}

// twitterUsernameRe matches an X/Twitter handle with an optional leading @
// (1-15 word characters, the platform's own constraint).
var twitterUsernameRe = regexp.MustCompile(`^@?[A-Za-z0-9_]{1,15}$`)

// validateOptionalTwitterUsername accepts the empty string (no twitter:site
// card attribution) or a well-formed handle.
func validateOptionalTwitterUsername(v string) error {
	if v == "" {
		return nil
	}
	if !twitterUsernameRe.MatchString(v) {
		return errors.New(`must be an X/Twitter username like "@vidra"`)
	}
	return nil
}

// defaultTranscodingResolutions is the canonical stored form of the shipped
// HLS ladder (media.DefaultHLSResolutionHeights), computed once so the
// registry default can never drift from the transcoder's.
var defaultTranscodingResolutions = FormatList(rungHeightsToStrings(media.DefaultHLSResolutionHeights))

// rungHeightsToStrings renders ladder rung heights as the registry's list-item
// strings ("1080", "720", …).
func rungHeightsToStrings(heights []int) []string {
	out := make([]string, 0, len(heights))
	for _, h := range heights {
		out = append(out, strconv.Itoa(h))
	}
	return out
}

// ParseRungHeights maps a transcoding_resolutions list value to integer rung
// heights, dropping anything non-numeric (unreachable through Apply, which
// validates every item). Exported for cmd/api's encode-settings provider.
func ParseRungHeights(items []string) []int {
	out := make([]int, 0, len(items))
	for _, it := range items {
		if n, err := strconv.Atoi(strings.TrimSpace(it)); err == nil {
			out = append(out, n)
		}
	}
	return out
}

// validateTranscodingResolutions requires a non-empty, duplicate-free list of
// canonical ladder rung heights (media.HLSCanonicalRungHeights; there is
// deliberately no 0p audio-only rung in v1). An empty list is refused — it
// would disable every rung while transcoding stays on; use transcoding_enabled
// for that.
func validateTranscodingResolutions(v string) error {
	items, err := parseList(v)
	if err != nil {
		return errors.New("must be an array of strings")
	}
	if len(items) == 0 {
		return errors.New("must enable at least one resolution (use transcoding_enabled to turn transcoding off)")
	}
	seen := map[int]bool{}
	for _, it := range items {
		n, err := strconv.Atoi(strings.TrimSpace(it))
		if err != nil || !media.IsHLSRungHeight(n) {
			return fmt.Errorf("unknown resolution %q (valid: %s)", it, strings.Join(rungHeightsToStrings(media.HLSCanonicalRungHeights), ", "))
		}
		if seen[n] {
			return fmt.Errorf("duplicate resolution %q", it)
		}
		seen[n] = true
	}
	return nil
}

// validateLicenceID accepts 0 (no default licence, mirroring PeerTube's null)
// or a known taxonomy licence id (the GET /videos/config source; ids are
// PT-compatible ints).
func validateLicenceID(v string) error {
	n, err := parseIntValue(v)
	if err != nil {
		return err
	}
	if n == 0 {
		return nil
	}
	if !video.IsLicense(strconv.FormatInt(n, 10)) {
		return errors.New("must be 0 or a known licence id")
	}
	return nil
}

// validateOptionalEmail accepts the empty string (clears the contact) or a
// minimally well-formed, bounded address.
func validateOptionalEmail(v string) error {
	if strings.TrimSpace(v) == "" {
		return nil
	}
	if len(v) > 254 {
		return errors.New("must be at most 254 characters")
	}
	at := strings.IndexByte(v, '@')
	if at <= 0 || at == len(v)-1 || strings.ContainsAny(v, " \t\r\n") || strings.Contains(v[at+1:], "@") {
		return errors.New("must be a valid email address")
	}
	return nil
}

// FormatBool normalises a Go bool to the stored string form. Exported for the
// HTTP layer, which shapes the PATCH payload into Updates.
func FormatBool(b bool) string { return strconv.FormatBool(b) }

// FormatInt normalises a Go int64 to the stored decimal-string form. Exported
// for the HTTP layer, which shapes the PATCH payload into Updates.
func FormatInt(v int64) string { return strconv.FormatInt(v, 10) }
